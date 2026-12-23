package tx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// private workspaces own these names in the root module: an input must not
// bring the real backend or another state with it.
var reservedInputs = []string{".terraform", "terraform.tfstate", "terraform.tfstate.backup", "terraform.tfstate.d", "tfbraid_override.tf"}

// findInputs returns the files that the paths of -input name, relative to the
// root module dir and with slashes. A path is a file or a directory of the
// root module that git does not track, such as an ignored terraform.tfvars
// (DESIGN.md 13.7). Of a directory, the files that git does not track count.
// Whatever cannot be copied safely is an error here, before anything runs.
func findInputs(ctx context.Context, dir string, paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	// A root refuses a path that leaves the root module, also through a link.
	src, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	var files []string
	for _, given := range paths {
		name := filepath.ToSlash(filepath.Clean(given))
		first, _, _ := strings.Cut(name, "/")
		switch {
		case !filepath.IsLocal(given) || name == ".":
			return nil, fmt.Errorf("input %q: want the path of a file or directory inside the root module, relative to it", given)
		case slices.Contains(reservedInputs, first):
			return nil, fmt.Errorf("input %q: tfbraid makes %s itself in a private workspace", given, first)
		}
		// Tracked files come from the commits of the plan. Copied from the
		// work tree, a change of the pull request would be in both plans and
		// would not count as its change.
		tracked, err := git(ctx, dir, "ls-files", "-z", "--", ":(literal)"+name)
		if err != nil {
			return nil, err
		}
		inGit := strings.Split(tracked, "\x00")
		if slices.Contains(inGit, name) {
			return nil, fmt.Errorf("input %q is tracked by git: the plan takes it from the commits", given)
		}
		// Under the name of a link, a path could lead to a tracked file or
		// out of the root module.
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if info, err := src.Lstat(parent); err == nil && info.Mode()&fs.ModeSymlink != 0 {
				return nil, fmt.Errorf("input %q: %s is a symbolic link. Name the path that it leads to", given, parent)
			}
		}
		if info, err := src.Lstat(name); err != nil {
			return nil, fmt.Errorf("input %q: %w", given, err)
		} else if info.Mode()&fs.ModeSymlink != 0 {
			files = append(files, name)
			continue
		}
		err = fs.WalkDir(src.FS(), name, func(file string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir():
			case !d.Type().IsRegular() && d.Type() != fs.ModeSymlink:
				return fmt.Errorf("%s is not a file", file)
			case !slices.Contains(inGit, file):
				files = append(files, file)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("input %q: %w", given, err)
		}
	}
	slices.Sort(files)
	return slices.Compact(files), nil
}

// copyInputs copies files, as findInputs returned them, from the directory
// from to the same places in the directory to. A symbolic link is copied as a
// link, as in a checkout: nothing is read through it here. The directory to
// must be there: inputs do not make a root module out of nothing.
func copyInputs(from, to string, files []string) error {
	if len(files) == 0 {
		return nil
	}
	src, err := os.OpenRoot(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenRoot(to)
	if err != nil {
		return err
	}
	defer dst.Close()
	for _, file := range files {
		if err := copyInput(src, dst, file); errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("input %s: a commit of the plan has a file of that name. An input must be a file that git does not track", file)
		} else if err != nil {
			return fmt.Errorf("input %s: %w", file, err)
		}
	}
	return nil
}

func copyInput(src, dst *os.Root, file string) error {
	info, err := src.Lstat(file)
	if err != nil {
		return err
	}
	if err := dst.MkdirAll(path.Dir(file), 0o700); err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := src.Readlink(file)
		if err != nil {
			return err
		}
		return dst.Symlink(target, file)
	}
	in, err := src.Open(file)
	if err != nil {
		return err
	}
	defer in.Close()
	// Inputs may hold secrets: for the owner only. The executable bit stays,
	// as in a checkout. A file of the commit is never replaced.
	out, err := dst.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600|info.Mode().Perm()&0o100)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}
