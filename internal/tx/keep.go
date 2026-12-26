package tx

import (
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/config"
)

// keepPlace is the directory that a state may be kept in, and how it is
// reached.
type keepPlace struct {
	// dir is the directory as it was named, made absolute.
	dir string
	// tree is the work tree if the directory is inside it, with rel as the
	// way from there; else both are empty, and the place is all the user's.
	tree, rel string
}

// keepStatePlace checks the directory that the user named for a state that
// the backend does not take (ApplyOptions.KeepState, DESIGN.md 13.7).
//
// A path of the option is relative to where the command runs, and one of the
// file to the root module: both are then places in the work tree, which in
// the job of an apply is the checkout of the change. A link of that checkout
// on the way would send the state, with every secret in it, to where the
// link points. So no part of the path that lies in the work tree may be a
// symbolic link, whether it leads out of the work tree or stays in it. What
// lies outside the work tree is the user's own: a directory that is named
// there is taken as it is, links included.
//
// workDir is the root module. Without a repository around it there is no
// checkout to guard against.
func keepStatePlace(ctx context.Context, workDir, keep string) (keepPlace, error) {
	dir, err := filepath.Abs(keep)
	if err != nil {
		return keepPlace{}, err
	}
	place := keepPlace{dir: dir}
	tree := ""
	if workDir != "" {
		at, err := config.Locate(ctx, workDir)
		if err == nil {
			tree, err = filepath.EvalSymlinks(at.Repo)
		}
		if err != nil && !errors.Is(err, config.ErrNoRepository) {
			return place, err
		}
	}
	if tree == "" {
		return place, nil
	}
	within := func(path string) bool {
		return path == tree || strings.HasPrefix(path, tree+string(filepath.Separator))
	}
	// From the top down: where each part really is, and whether it is a link
	// that the work tree holds.
	volume := filepath.VolumeName(dir)
	real := volume + string(filepath.Separator)
	parts := strings.Split(strings.TrimPrefix(dir, real), string(filepath.Separator))
	for i, part := range parts {
		if part == "" {
			continue
		}
		at := filepath.Join(real, part)
		info, err := os.Lstat(at)
		if errors.Is(err, fs.ErrNotExist) {
			// The rest is made when a state is kept, as directories.
			real = filepath.Join(append([]string{real}, parts[i:]...)...)
			break
		}
		if err != nil {
			return place, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			if within(real) {
				// The link is a file of the checkout: the report names it as
				// the commit has it, and the log says where it points.
				link, _ := filepath.Rel(tree, at)
				target, _ := os.Readlink(at)
				return place, unsupported{
					file: filepath.ToSlash(link), detail: "the directory for a kept state is " + strconv.Quote(dir) + ", and the link points to " + strconv.Quote(target),
					what: "a symbolic link in the work tree on the way to the directory that a state is kept in (-keep-state, or keep_state of the file): " +
						"the state would be written to where a file of the repository points. " +
						"Name a directory outside of the checkout, by its whole path, or one in it that no link leads to",
				}
			}
			if at, err = filepath.EvalSymlinks(at); err != nil {
				return place, err
			}
		}
		real = at
	}
	if within(real) {
		place.tree = tree
		if place.rel, err = filepath.Rel(tree, real); err != nil {
			return place, err
		}
	}
	return place, nil
}

// open makes the directory if it is missing, for its owner only, and returns
// it as a root: what is written through it stays in it. A place in the work
// tree is reached from the work tree, so that no link there leads out of it.
func (p keepPlace) open() (*os.Root, error) {
	if p.tree == "" {
		if err := os.MkdirAll(p.dir, 0o700); err != nil {
			return nil, err
		}
		return os.OpenRoot(p.dir)
	}
	tree, err := os.OpenRoot(p.tree)
	if err != nil {
		return nil, err
	}
	defer tree.Close()
	if err := tree.MkdirAll(filepath.ToSlash(p.rel), 0o700); err != nil {
		return nil, err
	}
	return tree.OpenRoot(filepath.ToSlash(p.rel))
}

// writeOwnerOnly writes a file that only its owner can read, whatever was at
// the path before: a file of an earlier attempt, with any mode, or a link,
// which is replaced and not followed.
func writeOwnerOnly(path string, data []byte) error {
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return writeOwnerOnlyIn(dir, filepath.Base(path), data)
}

// writeOwnerOnlyIn is writeOwnerOnly for a file of an open directory: the
// content goes into a new file beside it, which then takes the name.
func writeOwnerOnlyIn(dir *os.Root, name string, data []byte) error {
	fresh := ".tfbraid-" + rand.Text() + ".tmp"
	if err := writeNew(dir, fresh, data); err != nil {
		dir.Remove(fresh)
		return err
	}
	if err := dir.Rename(fresh, name); err != nil {
		dir.Remove(fresh)
		return err
	}
	return nil
}
