package tx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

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
// counts. Such a name can also be written so that it is not found, which is why
// a file of the repository has to be as the base has it.
var namesProgram = regexp.MustCompile(`(?i)credential_process|credentials_helper|\bexec["']?\s*:|\bauth-provider\b|"executable"`)

// CheckSettings refuses, for a plan with Isolate, settings that the variables of
// the environment or the home directory lead to and that can start a program of
// a change (DESIGN.md 13.10). Such a program would run outside of what keeps
// the code of a change apart. It has to be asked before the coordinator is
// opened, which reads the settings of AWS.
//
// Settings of git from the repository are refused whatever they say. Any other
// file of a repository has to be what the commit base has, and no file in the
// checkout may name a program. Without base, the files are not compared: that
// is for a caller that runs nothing but git before it asks again.
func CheckSettings(ctx context.Context, dir, base string) error {
	if err := config.GitSettingsNotInRepository(ctx, dir); err != nil {
		return fmt.Errorf("-isolate: %w", err)
	}
	at, err := config.Locate(ctx, dir)
	if errors.Is(err, config.ErrNoRepository) {
		return nil // whoever needs it says so
	} else if err != nil {
		return err
	}
	if err := settingsOfSubmodules(ctx, at.Repo); err != nil {
		return err
	}
	here, err := os.Getwd()
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	var names []string
	for _, v := range settingsVariables {
		// Only some of them are lists, and a path can have the separator in it.
		value := os.Getenv(v)
		for _, name := range append(filepath.SplitList(value), value) {
			if name == "" {
				continue
			}
			if filepath.IsAbs(name) {
				names = append(names, name)
				continue
			}
			// Not every reader takes ~ for the home directory: to the others it is
			// the name of a directory.
			if rest, ofHome := strings.CutPrefix(name, "~/"); ofHome {
				names = append(names, filepath.Join(home, rest))
			}
			// tfbraid runs elsewhere than the engine. Nothing is made shorter: a link can be on the way
			names = append(names, filepath.Join(at.Repo, at.Dir)+"/"+name, here+"/"+name)
		}
	}
	// Where settings are found without being told, and the directories of which
	// the engines read all of them. Extensions of az are code, so of its
	// directory nothing may be of a repository.
	clouds, engines := []string{os.Getenv("AZURE_CONFIG_DIR")}, []string{}
	if home != "" {
		for _, name := range []string{".aws/config", ".aws/credentials", ".kube/config", ".terraformrc", ".tofurc",
			".config/opentofu/tofurc", ".config/gcloud/application_default_credentials.json"} {
			names = append(names, filepath.Join(home, filepath.FromSlash(name)))
		}
		clouds = append(clouds, filepath.Join(home, ".azure"))
		engines = append(engines, filepath.Join(home, ".terraform.d"), filepath.Join(home, ".config", "opentofu"))
	}
	if in := os.Getenv("XDG_CONFIG_HOME"); in != "" {
		names = append(names, filepath.Join(in, "opentofu", "tofurc"))
		engines = append(engines, filepath.Join(in, "opentofu"))
	}
	if in := os.Getenv("CLOUDSDK_CONFIG"); in != "" {
		names = append(names, filepath.Join(in, "application_default_credentials.json"))
	}
	for _, in := range clouds {
		if err := config.NothingInRepository(ctx, in); err != nil {
			return fmt.Errorf("-isolate: settings of az: %w", err)
		}
	}
	for _, in := range engines {
		names = append(names, ofCLI(in)...)
	}
	if base != "" {
		if err := asTheBaseHas(ctx, at.Repo, base, names, "a variable of the environment or the home directory"); err != nil {
			return err
		}
	}
	files, err := discover.WorkTree{Repo: at.Repo}.Named(at.Dir, names)
	if err != nil {
		return err
	}
	return startNothing(files, "a variable of the environment")
}

// asTheBaseHas refuses each of the files that a repository has, or that a link of
// one leads to, unless the commit base has the same file in its place. What a
// change can have altered is not read for what it says: the readers of these
// files know more ways to write a name than tfbraid does.
func asTheBaseHas(ctx context.Context, repo, base string, names []string, by string) error {
	top, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return err
	}
	sha := ""
	for _, name := range names {
		if info, err := os.Stat(name); err != nil || info.IsDir() {
			continue // nobody can read it, or no reader of these takes one. A variable can also have the credentials themselves
		}
		if config.NotInRepository(ctx, name) == nil {
			continue
		}
		if sha == "" {
			if sha, err = config.ResolveCommit(ctx, repo, base); err != nil {
				return err
			}
		}
		same := false
		if real, err := filepath.EvalSymlinks(name); err == nil {
			if rel, err := filepath.Rel(top, real); err == nil && filepath.IsLocal(rel) {
				has, errBase := git(ctx, repo, "cat-file", "blob", sha+":"+filepath.ToSlash(rel))
				is, errFile := regular.ReadPath(real)
				// git (the function) leaves out the last line break, and git can write others.
				text := strings.TrimSuffix(strings.ReplaceAll(string(is), "\r\n", "\n"), "\n")
				same = errBase == nil && errFile == nil && text == strings.TrimSuffix(strings.ReplaceAll(has, "\r\n", "\n"), "\r")
			}
		}
		if !same {
			return errtext.Errorf("-isolate: the file %s, to which %s leads, is of a repository, "+
				"and the base does not have it as it is here: a change, a filter of git, or a newer base made the difference. It has settings that can name a program, which would run outside of the isolation, "+
				"with the credentials of the job, so a change may not alter it. Plan from a checkout of the base, or write such settings to a file outside of the repository in a step of the job", errtext.Name(name), by)
		}
	}
	return nil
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

// ofCLI returns the files with settings of an engine in a directory that it
// reads all of them from.
func ofCLI(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil // the engine does not read it either
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tfrc") || strings.HasSuffix(e.Name(), ".tfrc.json") {
			names = append(names, filepath.Join(dir, e.Name()))
		}
	}
	return names
}

// settingsOfSubmodules asks the same of the settings of git in each submodule
// that is checked out, and in those of it: a command of git in the repository
// can start one there. The change can have others, which are asked for when
// their files are read (checkout).
func settingsOfSubmodules(ctx context.Context, repo string) error {
	out, err := git(ctx, repo, "ls-files", "-z", "--stage")
	if err != nil {
		return err
	}
	for entry := range strings.SplitSeq(out, "\x00") {
		about, name, _ := strings.Cut(entry, "\t")
		if !strings.HasPrefix(about, "160000 ") {
			continue
		}
		dir, err := filepath.EvalSymlinks(filepath.Join(repo, filepath.FromSlash(name)))
		if err != nil {
			continue // not there, which whoever needs it says
		}
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
			continue // not checked out
		}
		if err := config.GitSettingsNotInRepository(ctx, dir); err != nil {
			return errtext.Errorf("-isolate: submodule %s: %w", errtext.Name(name), err)
		}
		if err := settingsOfSubmodules(ctx, dir); err != nil {
			return err
		}
	}
	return nil
}
