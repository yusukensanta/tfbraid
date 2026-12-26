package tx

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/regular"
)

// lfsPointerSize is what a pointer file of Git LFS is shorter than.
const lfsPointerSize = 1024

// lfsVersions are the first lines that Git LFS takes for that of a pointer.
var lfsVersions = []string{
	"version https://git-lfs.github.com/spec/v1",
	"version https://hawser.github.com/spec/v1",
	"version http://git-media.io/v/2",
}

// pointerLeft is what is wrong with a pointer in a checkout.
const pointerLeft = "a file that Git LFS keeps and whose content is not there, only its pointer"

// pointerFix is what helps against that, for a plan.
const pointerFix = "There are two ways out. Set up Git LFS where tfbraid runs: git lfs install, no setting that leaves content out " +
	"(GIT_LFS_SKIP_SMUDGE, --skip, lfs.fetchexclude), and the file named in .gitattributes. " +
	"Or, if neither the configuration nor a provider reads the file, name it or its directory in lfs.leave of " + config.Path + " on the base branch."

// pointerRead is what is wrong with one that the configuration reads.
const pointerRead = "a file that Git LFS keeps, that the configuration reads, and of which only the pointer is there, " +
	"because it is an input that was copied as a pointer, or is in a directory that lfs.leave of " + config.Path + " on the base branch names"

// lfsPointerRead returns a file that the configuration reads and that is a
// pointer file of Git LFS in the checkout, or "".
//
// The files of a commit are no pointers any more when they are written
// (filters). What can still be one is a file that lfs.leave names, and an
// input, which git does not track and which was copied from the work tree.
// Paths that cannot be told without evaluating the configuration are not
// checked.
func lfsPointerRead(checkout string, cfg discover.Config) string {
	var read []string
	var collect func(sym *discover.Symbol)
	collect = func(sym *discover.Symbol) {
		for _, f := range sym.Files {
			if f != "" {
				read = append(read, f)
			}
		}
		for _, arg := range sym.Args {
			collect(arg)
		}
	}
	for _, module := range cfg {
		for _, sym := range module.Symbols {
			collect(sym)
		}
	}
	slices.Sort(read)
	for _, name := range slices.Compact(read) {
		found := ""
		// A path can be a directory, as for fileset.
		filepath.WalkDir(filepath.Join(checkout, filepath.FromSlash(name)), func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil // missing, a directory, or a link: nothing to check
			}
			if hasLFSPointer(path) {
				found, _ = filepath.Rel(checkout, path)
				return fs.SkipAll
			}
			return nil
		})
		if found != "" {
			return filepath.ToSlash(found)
		}
	}
	return ""
}

// pointerInTree is what is wrong with a pointer in the work tree of the user.
const pointerInTree = "a file of Git LFS in the work tree of which only the pointer is there"

// pointerInTreeFix is what helps against that.
const pointerInTreeFix = "Fetch the content into the work tree (git lfs pull, or lfs: true for actions/checkout) and run \"tfbraid reconcile\" there. " +
	"For a file of a downloaded module, below .terraform/modules, run git lfs install, delete that directory, and run init again. " +
	"Or, if neither the configuration nor a provider reads the file, name it or its directory in lfs.leave of " + config.Path + " on the base branch."

// wholeWorkTree refuses a work tree that has a pointer of Git LFS where a
// plan would have the content: a file that git tracks and leave does not
// name, or one that the configuration reads. Git calls such a work tree
// clean. An output that is computed there would get a value of the pointer.
func wholeWorkTree(ctx context.Context, repo string, cfg discover.Config, leave []string) error {
	tracked, err := git(ctx, repo, "ls-files", "-z", "--recurse-submodules")
	if err != nil {
		return err
	}
	stays := below(leave)
	for _, name := range strings.Split(tracked, "\x00") {
		if name == "" || stays(name) {
			continue
		}
		file := filepath.Join(repo, filepath.FromSlash(name))
		if info, err := os.Lstat(file); err == nil && info.Mode().IsRegular() && hasLFSPointer(file) {
			return unsupported{file: name, what: pointerInTree, fix: pointerInTreeFix}
		}
	}
	if name := lfsPointerRead(repo, cfg); name != "" {
		return unsupported{file: name, what: pointerInTree, fix: pointerInTreeFix}
	}
	return nil
}

// leftByBase returns the directories that lfs.leave names in the file of the
// given commits of the base branch, together. Nothing else is taken from
// them. A file that cannot be read says nothing: then a pointer is refused.
func leftByBase(ctx context.Context, dir string, logf func(string, ...any), commits ...string) []string {
	var dirs []string
	for _, commit := range commits {
		if commit == "" {
			continue
		}
		file, _, err := config.Load(ctx, dir, commit)
		if err != nil {
			logf("warning: lfs.leave of the commit %s does not count: %v", commit, err)
			continue
		}
		dirs = union(dirs, file.LeaveLFS)
	}
	return dirs
}

func hasLFSPointer(path string) bool {
	f, err := regular.FollowedPath(path)
	if err != nil {
		return false
	}
	defer f.Close()
	start := make([]byte, lfsPointerSize)
	n, _ := io.ReadFull(f, start)
	return isLFSPointer(start[:n])
}

// isLFSPointer reports whether a file that begins with start is a pointer. Git
// LFS overlooks blanks before the first line and at its end.
func isLFSPointer(start []byte) bool {
	line, _, _ := strings.Cut(strings.TrimSpace(string(start)), "\n")
	return slices.Contains(lfsVersions, strings.TrimSpace(line))
}
