package tx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/regular"
)

// settingsVariables are the variables of the environment by which the engine
// that reads the shared state, or tfbraid when it reads the coordinator, finds
// a file with settings that can name a program.
var settingsVariables = []string{
	"AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE",
	"GOOGLE_BACKEND_CREDENTIALS", "GOOGLE_CREDENTIALS", "GOOGLE_APPLICATION_CREDENTIALS",
	"KUBE_CONFIG_PATH", "KUBE_CONFIG_PATHS", "KUBECONFIG",
	"TF_CLI_CONFIG_FILE", "TERRAFORM_CONFIG",
}

// namesProgram finds what makes such a file start a program: in the settings of
// AWS, in those of the engines, in a configuration of kubectl, and in
// credentials of Google. It finds too much rather than too little: a comment
// counts.
var namesProgram = regexp.MustCompile(`(?i)credential_process|credentials_helper|\bexec["']?\s*:|\bauth-provider\b|"executable"`)

// CheckSettings refuses, for a plan with Isolate, a file of settings in the
// repository of dir that a variable of the environment names and that starts a
// program (DESIGN.md 13.10). Such a program would run outside of what keeps the
// code of a change apart, and it, or what it starts, can be of the change. It
// has to be asked before the coordinator is opened, which reads the settings
// of AWS.
func CheckSettings(ctx context.Context, dir string) error {
	at, err := config.Locate(ctx, dir)
	if errors.Is(err, config.ErrNoRepository) {
		return nil // whoever needs it says so
	} else if err != nil {
		return err
	}
	var names []string
	for _, v := range settingsVariables {
		for _, name := range filepath.SplitList(os.Getenv(v)) {
			names = append(names, name)
			if whole, err := filepath.Abs(name); err == nil { // tfbraid runs elsewhere than the engine
				names = append(names, whole)
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, name := range []string{".aws/config", ".aws/credentials", ".kube/config", ".terraformrc", ".tofurc"} {
			names = append(names, filepath.Join(home, filepath.FromSlash(name)))
		}
	}
	files, err := discover.WorkTree{Repo: at.Repo}.Named(at.Dir, names)
	if err != nil {
		return err
	}
	return startNothing(files, "a variable of the environment")
}

// startNothing refuses files that name a program.
func startNothing(files []string, by string) error {
	for _, file := range files {
		if info, err := os.Stat(file); err == nil && info.IsDir() {
			continue // no reader of these takes one
		}
		data, err := regular.ReadPath(file)
		if err != nil {
			return errtext.Errorf("-isolate: the file %s, which %s names, cannot be read: %w", errtext.Name(file), by, err)
		}
		if namesProgram.Match(data) {
			return errtext.Errorf("-isolate: the file %s is in the repository, %s names it, and it names a program "+
				"(credential_process, a credentials helper, exec, or executable). That program would run outside of the isolation, with the credentials of the job, "+
				"when the shared state or the coordinator is read, and a change can have altered it. Get the credentials in a step before this one, and keep such settings outside of the repository",
				errtext.Name(file), by)
		}
	}
	return nil
}
