package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// DefaultWorkspace is the workspace that every root module has.
const DefaultWorkspace = "default"

// Workspace returns the workspace that is selected in the root module dir, the
// way the engines find it: the environment variable TF_WORKSPACE, else the
// file .terraform/environment, else "default". No engine runs for it, because
// the coordinator is chosen before one does.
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
	data, err := os.ReadFile(filepath.Join(dir, ".terraform", "environment"))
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
