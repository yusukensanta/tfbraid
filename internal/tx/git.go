package tx

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strings"
)

// errMergeConflict means that base and head change the same lines.
var errMergeConflict = errors.New("merge conflict")

// git runs a git command in dir and returns its output without the final line
// break.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// mergedTree returns the tree of head merged into base, without touching the
// work tree or any branch. The head configuration of a change is always this
// merge (DESIGN.md 13.1).
func mergedTree(ctx context.Context, repo, base, head string) (string, error) {
	out, err := git(ctx, repo, "merge-tree", "--write-tree", "--no-messages", base, head)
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

// changedFiles lists the files that differ between two trees.
func changedFiles(ctx context.Context, repo, from, to string) ([]string, error) {
	out, err := git(ctx, repo, "diff-tree", "-r", "-z", "--name-only", "--no-renames", from, to)
	if err != nil || out == "" {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(out, "\x00"), "\x00"), nil
}

// extract writes the files of a commit or tree to the directory dest. Files
// marked export-ignore in .gitattributes are left out.
func extract(ctx context.Context, repo, tree, dest string) error {
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	// A root keeps every path inside dest, whatever the archive says.
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "archive", "--format=tar", tree)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	err = untar(root, tar.NewReader(stdout))
	io.Copy(io.Discard, stdout)
	if waitErr := cmd.Wait(); waitErr != nil {
		return fmt.Errorf("git archive: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	return err
}

func untar(root *os.Root, files *tar.Reader) error {
	for {
		h, err := files.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := path.Clean(h.Name)
		switch h.Typeflag {
		case tar.TypeDir:
			err = root.MkdirAll(name, 0o700)
		case tar.TypeSymlink:
			if err = root.MkdirAll(path.Dir(name), 0o700); err == nil {
				err = root.Symlink(h.Linkname, name)
			}
		case tar.TypeReg:
			if err = root.MkdirAll(path.Dir(name), 0o700); err != nil {
				break
			}
			var f *os.File
			// Keep the executable bit: scripts of external data sources need it.
			if f, err = root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600|h.FileInfo().Mode().Perm()&0o100); err != nil {
				break
			}
			_, err = io.Copy(f, files)
			err = errors.Join(err, f.Close())
		}
		if err != nil {
			return fmt.Errorf("extract %s: %w", h.Name, err)
		}
	}
}
