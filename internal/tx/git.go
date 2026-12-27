package tx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// errMergeConflict means that base and head change the same lines.
var errMergeConflict = errors.New("merge conflict")

// git runs a git command in dir and returns its output without the final line
// break.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	return gitWith(ctx, dir, nil, args...)
}

// gitWith is git with more variables in the environment of the command.
func gitWith(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := config.GitCommand(ctx, dir, args...)
	cmd.Env = append(cmd.Env, env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out), errtext.Errorf("git %s: %w: %s", args[0], err, errtext.Printed(strings.TrimSpace(stderr.String())))
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// mergedTree returns the tree of head merged into base, without touching the
// work tree or any branch. The head configuration of a change is always this
// merge (DESIGN.md 13.1).
//
// The attributes that steer a merge, such as merge=union for a path, are read
// from the base commit. By itself git reads .gitattributes from the work
// tree, which in the job of an apply is the checkout of the change: the
// change would then say how it is merged. Git 2.41 and newer take the source
// from GIT_ATTR_SOURCE; an older git does not know the variable and reads the
// work tree.
func mergedTree(ctx context.Context, repo, base, head string) (string, error) {
	out, err := gitWith(ctx, repo, attributesOf(base), "merge-tree", "--write-tree", "--no-messages", base, head)
	// Status 1 is a conflict only if git still printed a tree: it reports some
	// errors, such as an unknown commit, with the same status.
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && out != "" {
		return "", errMergeConflict
	}
	if err != nil {
		return "", err
	}
	tree, _, _ := strings.Cut(out, "\n")
	return tree, nil
}

// attributesOf makes a git command read its attributes from a commit.
func attributesOf(commit string) []string { return []string{"GIT_ATTR_SOURCE=" + commit} }

// changedFiles lists the files that differ between two trees.
func changedFiles(ctx context.Context, repo, from, to string) ([]string, error) {
	out, err := git(ctx, repo, "diff-tree", "-r", "-z", "--name-only", "--no-renames", from, to)
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(out, "\x00"), "\x00"), nil
}

// extract writes the files of a commit or tree to the directory dest, as a
// checkout with all submodules has them: with the filters of git applied and
// with the content of files that Git LFS keeps (filters). A file whose content
// cannot be had is an error. It is not what git archive does: a file marked
// export-ignore is written, and a submodule has the files of the commit that
// the tree records. repo is the work tree: the repositories of the submodules
// are found in it.
func extract(ctx context.Context, repo, tree, dest string) error {
	return extractTree(ctx, repo, tree, dest, parts{submodules: true})
}

// parts says what a checkout needs. A job that lands need not have checked
// out the submodules, and need not reach the server of Git LFS.
type parts struct {
	submodules bool
	// apart is for a plan with -isolate: settings of git that a submodule has
	// are refused, as CheckSettings refuses those of the repository.
	apart bool
	// leave says of a file, by its path in the whole checkout, that it stays
	// as it is if it is a pointer of Git LFS. Nil: none does.
	leave func(file string) bool
	left  *int // counts those, if it is not nil
	// converted gets the files that are not as the commit has them, if it is
	// not nil.
	converted *[]converted
	// lineEnds gets the settings by which the git configuration makes a
	// checkout write CR LF (crlf), if it is not nil.
	lineEnds *[]string
}

// allPointers leaves every file of Git LFS a pointer.
func allPointers(string) bool { return true }

func extractTree(ctx context.Context, repo, tree, dest string, need parts) error {
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	// A root keeps every path inside dest, whatever the tree says.
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	return checkout(ctx, repo, tree, root, "", need)
}

// treeEntry is a file, a link, or a submodule in a tree.
type treeEntry struct {
	mode, kind, object, path string
	size                     int64 // of a blob, as git stores it
}

// listTree returns what a tree holds, with the trees below it resolved.
func listTree(ctx context.Context, repo, tree string) ([]treeEntry, error) {
	out, err := git(ctx, repo, "ls-tree", "-r", "-l", "-z", "--full-tree", tree)
	if err != nil {
		return nil, err
	}
	var entries []treeEntry
	for line := range strings.SplitSeq(out, "\x00") {
		if line == "" {
			continue
		}
		// <mode> SP <type> SP <object> SP <size> TAB <path>, with "-" for the
		// size of what is no blob
		meta, name, _ := strings.Cut(line, "\t")
		fields := strings.Fields(meta)
		// Git itself refuses to create such paths, but a tree can be written
		// by other means.
		if len(fields) != 4 || !fs.ValidPath(name) || name == "." {
			return nil, errtext.Errorf("git ls-tree %s: unexpected entry %q", tree, errtext.Name(line))
		}
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil && fields[1] == "blob" {
			return nil, errtext.Errorf("git ls-tree %s: unexpected entry %q", tree, errtext.Name(line))
		}
		entries = append(entries, treeEntry{mode: fields[0], kind: fields[1], object: fields[2], path: name, size: size})
	}
	return entries, nil
}

// checkout writes a tree of the repository in the directory repo below prefix
// in root, and the trees of its submodules below that if they are wanted.
func checkout(ctx context.Context, repo, tree string, root *os.Root, prefix string, need parts) error {
	entries, err := listTree(ctx, repo, tree)
	if err != nil {
		return err
	}
	var files, links, submodules []treeEntry
	for _, e := range entries {
		switch {
		case e.kind == "blob" && e.mode == linkMode && path.Base(e.path) == ".gitattributes":
			// Git takes no attributes from a link in a work tree, and would
			// take the name in it for attributes in a tree.
			return unsupported{file: path.Join(prefix, e.path), what: "a file .gitattributes that is a symbolic link"}
		case e.kind == "blob" && e.mode == linkMode:
			links = append(links, e)
		case e.kind == "blob":
			files = append(files, e)
		case e.kind == "commit":
			submodules = append(submodules, e)
		default:
			return errtext.Errorf("git ls-tree %s: %s is a %s", tree, errtext.Name(e.path), e.kind)
		}
	}
	write := func(e treeEntry, content io.Reader) error {
		name := path.Join(prefix, e.path)
		if err := writeEntry(root, name, e.mode, content); err != nil {
			return errtext.Errorf("the file %s of the commit cannot be written in the checkout: %w", errtext.Name(name), err)
		}
		return nil
	}
	if err := writeFiltered(ctx, repo, tree, files, root, prefix, need, write); err != nil {
		return err
	}
	// The filters are for files: a link has the name that it was given.
	if err := catFiles(ctx, repo, links, write); err != nil || !need.submodules {
		return err
	}
	for _, e := range submodules {
		// The tree records a commit of another repository. Its work tree is
		// where a checkout of the submodule puts it.
		name, dir := path.Join(prefix, e.path), filepath.Join(repo, filepath.FromSlash(e.path))
		const fix = "run `git submodule update --init --recursive`"
		// By the same rule as for the repository around it, before git is asked
		// for anything of it.
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			if _, err := config.OwnRepository(ctx, real); err != nil && !errors.Is(err, config.ErrNoRepository) {
				return errtext.Errorf("submodule %s: %w", errtext.Name(name), err)
			}
			if need.apart {
				if err := config.GitSettingsNotInRepository(ctx, real); err != nil {
					return errtext.Errorf("-isolate: submodule %s: %w", errtext.Name(name), err)
				}
			}
		}
		// The directory of a submodule that is not checked out is missing, or
		// it is an empty directory of the repository around it.
		if at, err := git(ctx, dir, "rev-parse", "--is-inside-work-tree", "--show-prefix"); err != nil || at != "true\n" {
			return errtext.Errorf("submodule %s is not checked out in the work tree: %s", errtext.Name(name), fix)
		}
		if _, err := git(ctx, dir, "cat-file", "-e", e.object+"^{commit}"); err != nil {
			return errtext.Errorf("submodule %s lacks commit %s: %s, or fetch the commit in the submodule", errtext.Name(name), e.object, fix)
		}
		if err := checkout(ctx, dir, e.object, root, name, need); err != nil {
			return err
		}
	}
	return nil
}

// writeFiltered calls write with the files of a tree as a checkout has them.
// The work tree that git is told of is made beside the checkout and not in it.
func writeFiltered(ctx context.Context, repo, tree string, files []treeEntry, checkout *os.Root, prefix string, need parts, write func(treeEntry, io.Reader) error) error {
	at, err := filepath.Abs(checkout.Name())
	if err != nil {
		return err
	}
	workTree, err := os.MkdirTemp(filepath.Dir(at), "git-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workTree)
	f, err := newFilters(ctx, repo, tree, files, workTree, prefix, need)
	if err != nil {
		return err
	}
	return f.checkout(ctx, checkout, files, write)
}

// catFiles calls write with the content of each blob as git stores it, in
// order. One process serves them all.
func catFiles(ctx context.Context, repo string, blobs []treeEntry, write func(treeEntry, io.Reader) error) error {
	if len(blobs) == 0 {
		return nil
	}
	var ids strings.Builder
	for _, e := range blobs {
		ids.WriteString(e.object + "\n")
	}
	cmd := config.GitCommand(ctx, repo, "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(ids.String())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	err = func() error {
		out := bufio.NewReader(stdout)
		for _, e := range blobs {
			// <object> SP <type> SP <size> LF <content> LF
			header, err := out.ReadString('\n')
			if err != nil {
				return fmt.Errorf("git cat-file: %w", err)
			}
			fields := strings.Fields(header)
			if len(fields) != 3 || fields[1] != "blob" {
				return errtext.Errorf("git cat-file: %s: %s", errtext.Name(e.path), errtext.Printed(strings.TrimSpace(header)))
			}
			size, err := strconv.ParseInt(fields[2], 10, 64)
			if err != nil {
				return errtext.Errorf("git cat-file: %s: %w", errtext.Name(e.path), err)
			}
			content := io.LimitReader(out, size)
			if err := write(e, content); err != nil {
				return err
			}
			if _, err := io.Copy(io.Discard, content); err != nil {
				return err
			}
			if _, err := out.Discard(1); err != nil {
				return fmt.Errorf("git cat-file: %w", err)
			}
		}
		return nil
	}()
	io.Copy(io.Discard, stdout)
	if waitErr := cmd.Wait(); waitErr != nil {
		return errtext.Errorf("git cat-file: %w: %s", waitErr, errtext.Printed(strings.TrimSpace(stderr.String())))
	}
	return err
}

// linkMode is the mode of a symbolic link in a tree.
const linkMode = "120000"

// writeEntry writes a file or a symbolic link of a tree.
func writeEntry(root *os.Root, name, mode string, content io.Reader) error {
	if err := root.MkdirAll(path.Dir(name), 0o700); err != nil {
		return err
	}
	if mode == linkMode {
		target, err := io.ReadAll(content)
		if err != nil {
			return err
		}
		return root.Symlink(string(target), name)
	}
	// Keep the executable bit: scripts of external data sources need it.
	perm := os.FileMode(0o600)
	if mode == "100755" {
		perm = 0o700
	}
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, content)
	return errors.Join(err, f.Close())
}
