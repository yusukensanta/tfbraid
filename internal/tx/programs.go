package tx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/regular"
)

// settingsVariables are the variables of the environment by which the engine
// that reads the shared state, or tfbraid when it reads the coordinator, finds
// a file with settings that can name a program.
var settingsVariables = append(slices.Clone(awsVariables),
	"GOOGLE_BACKEND_CREDENTIALS", "GOOGLE_CREDENTIALS", "GOOGLE_APPLICATION_CREDENTIALS",
	"KUBE_CONFIG_PATH", "KUBE_CONFIG_PATHS", "KUBECONFIG",
	"TF_CLI_CONFIG_FILE", "TERRAFORM_CONFIG",
)

// The settings of AWS say with which account tfbraid reads a coordinator in S3
// and the engine a state there, and they can name a program. They are found by
// these variables, or at these places in the home directory.
var (
	awsVariables = []string{"AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE"}
	awsAtHome    = []string{".aws/config", ".aws/credentials"}
)

// settingsFile is a file with settings, and what leads a reader to it.
type settingsFile struct{ name, by string }

func filesBy(names []string, by string) []settingsFile {
	out := make([]settingsFile, len(names))
	for i, name := range names {
		out[i] = settingsFile{name, by}
	}
	return out
}

// namedBy returns the files that the variables lead to, for tfbraid, which
// runs here, and for the engine, which runs in the root module at.
func namedBy(variables []string, at config.Location, here, home string) []settingsFile {
	var out []settingsFile
	for _, v := range variables {
		// Only some of them are lists, and a path can have the separator in it.
		value := os.Getenv(v)
		for _, name := range append(filepath.SplitList(value), value) {
			out = append(out, filesBy(leadsTo(name, at, here, home), "the variable "+v)...)
		}
	}
	return out
}

// leadsTo returns the files that a name in the settings leads to, for tfbraid,
// which runs here, and for the engine, which runs in the root module at.
func leadsTo(name string, at config.Location, here, home string) []string {
	switch {
	case name == "":
		return nil
	case filepath.IsAbs(name):
		return []string{name}
	}
	var names []string
	// Not every reader takes ~ for the home directory: to the others it is
	// the name of a directory.
	if rest, ofHome := strings.CutPrefix(name, "~/"); ofHome {
		names = append(names, home+"/"+rest) // not made shorter either
	}
	// tfbraid runs elsewhere than the engine.
	for _, dir := range []string{filepath.Join(at.Repo, at.Dir), here} {
		if path, ok := from(dir, name); ok {
			names = append(names, path)
		}
	}
	return names
}

// atHome returns the places in the home directory, as files. A home directory
// that is no whole path is another one for tfbraid, which runs here, than for
// the engine, which runs in the root module at.
func atHome(home string, places []string, at config.Location, here string) []settingsFile {
	homes := []string{home}
	switch {
	case home == "":
		return nil
	case !filepath.IsAbs(home):
		homes = []string{filepath.Join(at.Repo, at.Dir) + "/" + home, here + "/" + home}
	}
	var names []string
	for _, home := range homes {
		for _, place := range places {
			// Nothing is made shorter: a link can be on the way.
			names = append(names, home+"/"+place)
		}
	}
	return filesBy(names, "the home directory")
}

// CheckSettingsOfAWS refuses, for every command, a file with settings of AWS
// that the repository of the root module has, unless the commit base has the
// same file in its place (DESIGN.md 13.10). A change says what its own code
// does, and not with which account tfbraid and the engine work, or which
// program gives them their credentials. It is asked before the coordinator is
// opened, and base is the commit that .tfbraid/config.yaml is read from.
//
// A file that only lies in the checkout, as one that a step of the job wrote,
// is not of the repository, and neither is one that another repository has.
//
// The same goes for a file that these settings name in turn, by a variable
// or in a file, wherever that one is: a token that is exchanged for
// credentials, certificates, and what a command reads (awspaths.go).
func CheckSettingsOfAWS(ctx context.Context, dir, base string) error {
	at, err := config.Locate(ctx, dir)
	if errors.Is(err, config.ErrNoRepository) {
		return nil // no commit, and so no change
	} else if err != nil {
		return err
	}
	here, err := os.Getwd()
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	if err := toldByVariables(); err != nil {
		return err
	}
	files := append(namedBy(awsVariables, at, here, home), atHome(home, awsAtHome, at, here)...)
	if err := asTheBaseHas(ctx, at.Repo, base, append(slices.Clone(files), namedBy(awsFileVariables, at, here, home)...), false); err != nil {
		return err
	}
	// As the base has it, such a file can still name a program that is of the
	// change, or that reads files of it.
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.name
	}
	if err := programsOfTheBase(ctx, at.Repo, base, names, "a variable of the environment or the home directory"); err != nil {
		return err
	}
	if err := filesOfSettings(ctx, at.Repo, base, files, func(name string) []string { return leadsTo(name, at, here, home) }); err != nil {
		return err
	}
	// The files that the backend of the root module names, also those outside
	// of the repository: the engine reads them when it reads the shared state.
	return filesOfBackend(ctx, at.Repo, at.Dir, base)
}

// programsOfTheBase refuses each of the files that the repository of the work
// tree tracks, or that lies in one in it, and that names a program, where
// another commit than base is checked out, or a tracked file of the work tree
// is not as the commit has it (anotherCommit): the file can be as the base has
// it, and the program, or what it reads, of the change. A file that git does
// not track is of the job, and nothing is asked of it. Where the checkout is
// the base, nothing is of a change. base is the commit of the base branch, also
// where the plan has another base that was made for it (PlanOptions.branch).
func programsOfTheBase(ctx context.Context, repo, base string, names []string, by string) error {
	top, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return err
	}
	var tracked []string
	for _, name := range names {
		if info, err := os.Stat(name); err != nil || info.IsDir() {
			continue
		}
		if config.NotInRepositoryBelow(ctx, name, top) != nil {
			tracked = append(tracked, name)
		}
	}
	if len(tracked) == 0 {
		return nil
	}
	if another, err := anotherCommit(ctx, repo, base); err != nil || !another {
		return err
	}
	return startNothing(tracked, by, false, top)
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
	files := namedBy(settingsVariables, at, here, home)
	// Where settings are found without being told, and the directories of which
	// the engines read all of them. Extensions of az are code, so of its
	// directory nothing may be of a repository.
	clouds, engines := []string{os.Getenv("AZURE_CONFIG_DIR")}, []string{}
	if home != "" {
		files = append(files, atHome(home, append(slices.Clone(awsAtHome), ".kube/config", ".terraformrc", ".tofurc",
			".config/opentofu/tofurc", ".config/gcloud/application_default_credentials.json"), at, here)...)
		clouds = append(clouds, filepath.Join(home, ".azure"))
		engines = append(engines, filepath.Join(home, ".terraform.d"), filepath.Join(home, ".config", "opentofu"))
	}
	if in := os.Getenv("XDG_CONFIG_HOME"); in != "" {
		files = append(files, settingsFile{filepath.Join(in, "opentofu", "tofurc"), "the variable XDG_CONFIG_HOME"})
		engines = append(engines, filepath.Join(in, "opentofu"))
	}
	if in := os.Getenv("CLOUDSDK_CONFIG"); in != "" {
		files = append(files, settingsFile{filepath.Join(in, "application_default_credentials.json"), "the variable CLOUDSDK_CONFIG"})
	}
	for _, in := range clouds {
		if err := config.NothingInRepository(ctx, in); err != nil {
			return fmt.Errorf("-isolate: settings of az: %w", err)
		}
	}
	for _, in := range engines {
		files = append(files, filesBy(ofCLI(in), "a directory with settings of the engine")...)
	}
	if base != "" {
		if err := asTheBaseHas(ctx, at.Repo, base, files, true); err != nil {
			return err
		}
	}
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.name
	}
	inRepo, err := discover.WorkTree{Repo: at.Repo}.Named(at.Dir, names)
	if err != nil {
		return err
	}
	return startNothing(inRepo, "a variable of the environment", true, "")
}

// asTheBaseHas refuses each of the files that a repository has, or that a link of
// one leads to, unless the commit base has the same file in its place. What a
// change can have altered is not read for what it says: the readers of these
// files know more ways to write a name than tfbraid does.
//
// isolated says that it is asked for a plan with Isolate. Then a file of any
// repository counts, since nothing tells that no change alters it, and the
// error is about the isolation. Without it, only the repository of the work
// tree counts, with what is under it.
func asTheBaseHas(ctx context.Context, repo, base string, files []settingsFile, isolated bool) error {
	top, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return err
	}
	sha := ""
	for _, f := range files {
		name := f.name
		if info, err := os.Stat(name); err != nil || info.IsDir() {
			continue // nobody can read it, or no reader of these takes one. A variable can also have the credentials themselves
		}
		if isolated && config.NotInRepository(ctx, name) == nil || !isolated && config.NotInRepositoryBelow(ctx, name, top) == nil {
			continue
		}
		if sha == "" {
			if sha, err = config.ResolveCommit(ctx, repo, base); err != nil {
				return err
			}
		}
		// The way there has to be the one of the base as well: a link that a
		// repository has can lead to another file than it did.
		real, links, err := config.Way(name)
		same := err == nil
		for _, link := range links {
			if !same {
				break
			}
			is, err := config.Tracked(ctx, link)
			if err != nil {
				return err
			}
			if !is || !isolated && !config.Under(top, filepath.Dir(link)) {
				continue // of the machine, or of a repository around the checkout: no change moves it
			}
			to, errLink := os.Readlink(link)
			rel, errRel := filepath.Rel(top, link)
			if same = errLink == nil && errRel == nil && filepath.IsLocal(rel); !same {
				break
			}
			entry, errEntry := git(ctx, repo, "ls-tree", "-z", sha, "--", filepath.ToSlash(rel))
			has, errBase := git(ctx, repo, "cat-file", "blob", sha+":"+filepath.ToSlash(rel))
			// git (the function) leaves out a last line break, which the text of a link can have.
			size, errSize := git(ctx, repo, "cat-file", "-s", sha+":"+filepath.ToSlash(rel))
			same = errEntry == nil && errBase == nil && errSize == nil && strings.HasPrefix(entry, "120000 blob ") && has == to && size == strconv.Itoa(len(to))
		}
		if same {
			same = false
			if rel, err := filepath.Rel(top, real); err == nil && filepath.IsLocal(rel) {
				has, errBase := git(ctx, repo, "cat-file", "blob", sha+":"+filepath.ToSlash(rel))
				is, errFile := regular.ReadPath(real)
				// git (the function) leaves out the last line break, and git can write others.
				text := strings.TrimSuffix(strings.ReplaceAll(string(is), "\r\n", "\n"), "\n")
				same = errBase == nil && errFile == nil && text == strings.TrimSuffix(strings.ReplaceAll(has, "\r\n", "\n"), "\r")
			}
		}
		if !same && !isolated {
			return ofRepository(errtext.Errorf("the file %s, to which %s leads, is of the repository or of one in the checkout, or a link on the way to it is, and the base does not have it as it is here: "+
				"a change, a filter of git, or a newer base made the difference. It has settings of AWS or of the backend, or is a file that they name. These say with which account tfbraid and the engine work "+
				"and which server they trust, and can name a program that gives them their credentials, so a change may not alter it. Run tfbraid in a checkout of the base, where plan and apply take the change by -head, "+
				"or write such settings to a file outside of the repository in a step of the job", errtext.Name(name), f.by), top, name, real, false)
		}
		if !same {
			return errtext.Errorf("-isolate: the file %s, to which %s leads, is of a repository, "+
				"and the base does not have it as it is here: a change, a filter of git, or a newer base made the difference. It has settings that can name a program, which would run outside of the isolation, "+
				"with the credentials of the job, so a change may not alter it. Plan from a checkout of the base, or write such settings to a file outside of the repository in a step of the job", errtext.Name(name), f.by)
		}
	}
	return nil
}

// startNothing refuses files that name a program. isolated says that it is
// asked for a plan with Isolate, which the error is then about. Without it,
// top is the repository of the work tree, with no link on the way, and the
// error is one that a report has as a finding (settingsOfRepository).
func startNothing(files []string, by string, isolated bool, top string) error {
	for _, file := range files {
		if info, err := os.Stat(file); err == nil && info.IsDir() {
			continue // no reader of these takes one
		}
		data, err := regular.ReadPath(file)
		if err != nil {
			if !isolated {
				return errtext.Errorf("the file %s, which %s names, cannot be read: %w", errtext.Name(file), by, err)
			}
			return errtext.Errorf("-isolate: the file %s, which %s names, cannot be read: %w", errtext.Name(file), by, err)
		}
		if namesProgram.Match(data) && !isolated {
			return ofRepository(errtext.Errorf("the file %s is in the repository, %s names it, and it names a program (credential_process). "+
				"That program would give tfbraid and the engine their credentials, and it, or a file that it reads, can be of the change. "+
				"Get the credentials in a step before this one, and keep such settings outside of the repository", errtext.Name(file), by), top, file, "", true)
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
