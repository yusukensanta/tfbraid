package config

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// DefaultWorkspace is the workspace that every root module has.
const DefaultWorkspace = "default"

// Workspace returns the workspace that is selected in the root module dir, the
// way the engines find it: the environment variable TF_WORKSPACE, else the
// file .terraform/environment, else "default". No engine runs for it, because
// the coordinator is chosen before one does. The file is read as it lies in
// the work tree, where an engine wrote it: whoever derives a coordinator from
// the name asks CheckDataDir first.
//
// The private workspaces of internal/tx get the name from the engine itself
// ("workspace show"). The two must agree, or a transaction would be registered
// for a workspace that it does not apply to: tfbraid runs the engine in dir
// with the same environment and without TF_DATA_DIR, so the engine reads the
// same variable and the same file. A test of cmd/tfbraid compares them.
func Workspace(dir string, getenv func(string) string) (string, error) {
	if name := getenv("TF_WORKSPACE"); name != "" {
		return name, nil
	}
	data, err := os.ReadFile(filepath.Join(dir, dataDir, "environment"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		// The engines go on with "default" here. A guess could be the
		// coordinator of another workspace.
		return "", fmt.Errorf("read the selected workspace: %w", err)
	}
	if name := strings.TrimSpace(string(data)); name != "" {
		return name, nil
	}
	return DefaultWorkspace, nil
}

// dataDir is the directory that an engine makes in a root module for what is
// its own: the workspace that is selected, what init recorded, and, beside a
// local state, the SQLite log of a coordinator that follows from the backend.
const dataDir = ".terraform"

// CheckDataDir refuses a root module whose directory of the engine is an
// entry of the commit that is checked out: a file, a directory, or a link of
// that name. A command asks before it takes the coordinator from the backend,
// for which Workspace reads the file of that directory, and in which the log
// beside a local state lies. What the engine wrote there and git does not
// track is of the job, as after "workspace select", and nothing is asked of
// it; a commit says what its code does, and not which workspace a command
// works on. A coordinator that is named needs none of this.
//
// Letters count whatever their case, as for ReservedName. Where there is no
// repository, no git, or no commit, nothing is tracked.
func CheckDataDir(ctx context.Context, dir string) error {
	at, err := Locate(ctx, dir)
	switch {
	case errors.Is(err, ErrNoRepository), errors.Is(err, exec.ErrNotFound):
		return nil
	case err != nil:
		return err
	}
	if _, err := ResolveCommit(ctx, dir, "HEAD"); err != nil {
		return nil
	}
	// With a path that ends in a slash, git lists what the directory holds.
	args := []string{"ls-tree", "-z", "--name-only", "--full-tree", "HEAD"}
	if prefix := at.prefix(); prefix != "" {
		args = append(args, "--", prefix)
	}
	out, err := gitWith(ctx, dir, literalPaths, args...)
	if err != nil {
		return err
	}
	for name := range strings.SplitSeq(out, "\x00") {
		if strings.EqualFold(path.Base(name), dataDir) && name != "" {
			return errtext.Errorf("%q is in the commit that is checked out. It is the directory of the engine in the root module: "+
				"the workspace that is selected is read from it, and with that the coordinator that follows from the backend. "+
				"A commit must not have a file, a directory, or a link there. Take it out of the repository, or name the coordinator: "+
				"-coordinator, TFBRAID_COORDINATOR, or \"coordinator\" in .tfbraid/config.yaml of the base branch", errtext.Name(name))
		}
	}
	return nil
}

// checkWorkspace says why a workspace name cannot be part of the place of a
// coordinator. The engines take a name that needs no escaping as one segment
// of a URL path, so it has no slash. Two dots are refused as well: the name
// becomes part of a file name and of an object key.
func checkWorkspace(name string) error {
	if name == "" || name != url.PathEscape(name) || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return errtext.Errorf("the workspace name %q cannot be part of the place of a coordinator", errtext.Name(name))
	}
	return nil
}
