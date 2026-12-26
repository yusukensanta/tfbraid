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

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// findInputs returns the files that the paths of -input name, relative to the
// root module dir and with slashes. A path is a file or a directory of the
// root module that git does not track, such as an ignored terraform.tfvars
// (DESIGN.md 13.7). Of a directory, the files that git does not track count.
// Whatever cannot be copied safely is an error here, before anything runs.
func findInputs(ctx context.Context, dir string, paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	for _, given := range paths {
		// The form of a path, as for the paths of .tfbraid/config.yaml.
		if err := config.CheckInput(given); err != nil {
			return nil, err
		}
	}
	// Which files are tracked is asked of git: of the right repository.
	if _, err := config.Locate(ctx, dir); err != nil {
		return nil, err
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
		// Tracked files come from the commits of the plan. Copied from the
		// work tree, a change of the pull request would be in both plans and
		// would not count as its change.
		tracked, err := git(ctx, dir, "ls-files", "-z", "--", ":(literal)"+name)
		if err != nil {
			return nil, err
		}
		inGit := strings.Split(tracked, "\x00")
		if slices.Contains(inGit, name) {
			return nil, errtext.Errorf("input %q is tracked by git: the plan takes it from the commits", errtext.Name(given))
		}
		// Under the name of a link, a path could lead to a tracked file or
		// out of the root module.
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if info, err := src.Lstat(parent); err == nil && info.Mode()&fs.ModeSymlink != 0 {
				return nil, errtext.Errorf("input %q: %s is a symbolic link. Name the path that it leads to", errtext.Name(given), errtext.Name(parent))
			}
		}
		if info, err := src.Lstat(name); err != nil {
			return nil, errtext.Errorf("input %q: %w", errtext.Name(given), err)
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
				return errtext.Errorf("%s is not a file", errtext.Name(file))
			case !slices.Contains(inGit, file):
				files = append(files, file)
			}
			return nil
		})
		if err != nil {
			return nil, errtext.Errorf("input %q: %w", errtext.Name(given), err)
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
			return errtext.Errorf("input %s: a commit of the plan has a file of that name. An input must be a file that git does not track", errtext.Name(file))
		} else if err != nil {
			return errtext.Errorf("input %s: %w", errtext.Name(file), err)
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

// inputPaths returns paths of inputs as a transaction records them: cleaned,
// with slashes, in order, each once. Paths only, never content: inputs may
// hold secrets (DESIGN.md 13.10).
func inputPaths(given []string) []string {
	var paths []string
	for _, p := range given {
		paths = append(paths, filepath.ToSlash(filepath.Clean(p)))
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

// rememberedInputs returns the paths to plan with when the transaction tx is
// continued or recovered. A plan with other inputs than the first one is a
// plan of something else, so tx records its paths (DESIGN.md 13.7):
//
//   - If nobody named inputs for this run, those of tx are used. Nobody did
//     when there are none, and when byDefault says that given holds only what
//     .tfbraid/config.yaml lists: the file may have changed since.
//   - Inputs that were named for this run are used, with a warning if tx
//     recorded others.
//
// A transaction that recorded none is planned with what is given.
func rememberedInputs(given []string, byDefault bool, tx registry.Tx, logf func(string, ...any)) []string {
	switch {
	case len(tx.Inputs) == 0 || slices.Equal(tx.Inputs, inputPaths(given)):
		return given
	case len(given) == 0 || byDefault:
		logf("planning with the inputs that transaction %s recorded: %s", tx.ID, strings.Join(tx.Inputs, ", "))
		return tx.Inputs
	}
	logf("warning: transaction %s was planned with the inputs %s. This run names others and is planned with those: %s",
		tx.ID, strings.Join(tx.Inputs, ", "), strings.Join(inputPaths(given), ", "))
	return given
}

// retryInputs returns the paths of the inputs for this apply: those of the
// options, or those that the PARTIAL transaction which the apply continues
// recorded (rememberedInputs). The transaction is found as the reservation
// finds it: by its ID, else the last one of the pull request.
func (opt ApplyOptions) retryInputs(ctx context.Context) ([]string, error) {
	reg, _, err := opt.Coordinator.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the coordinator: %w", err)
	}
	paths := opt.Inputs
	for _, old := range reg.Txs {
		if old.Status == registry.Partial && (old.ID == opt.TxID || opt.TxID == "" && opt.PRRef != "" && old.PRRef == opt.PRRef) {
			paths = rememberedInputs(opt.Inputs, opt.DefaultInputs, old, opt.logf)
		}
	}
	return paths, nil
}

// inputs returns the files to recover with: those that the paths of the
// options name, or those that the transaction recorded (rememberedInputs).
// It only reads, so that a path that cannot be used is an error before
// anything is done. Show and Release plan nothing and need no input.
func (opt RecoverOptions) inputs(ctx context.Context, logf func(string, ...any)) ([]string, error) {
	if opt.Show || opt.Release {
		return nil, nil
	}
	paths := opt.Inputs
	// Without the transaction, Recover says so itself.
	if reg, _, err := opt.Coordinator.Load(ctx); err != nil {
		return nil, fmt.Errorf("read the coordinator: %w", err)
	} else if tx, ok := reg.Find(opt.TxID); ok {
		paths = rememberedInputs(opt.Inputs, opt.DefaultInputs, tx, logf)
	}
	return findInputs(ctx, opt.Dir, paths)
}

// otherInputs reports whether this run has other inputs than the transaction
// recorded: the content of those that it was applied with is then not here.
func (opt RecoverOptions) otherInputs(tx registry.Tx) bool {
	quiet := func(string, ...any) {}
	return !slices.Equal(inputPaths(rememberedInputs(opt.Inputs, opt.DefaultInputs, tx, quiet)), tx.Inputs)
}
