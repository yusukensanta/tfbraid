//go:build linux

package tx

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord/s3/s3test"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/isolate"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// programsFixture is a root module whose state is in a stand-in for S3. The
// backend takes its credentials from a profile in the file aws.conf of the root
// module, which more replaces; init gives further arguments of init.
type programsFixture struct {
	*fixture
	mark string // a file that the program of the change makes
}

func newProgramsFixture(t *testing.T, argument string, init ...string) programsFixture {
	t.Helper()
	store := s3test.New(t)
	store.May = func(string, string, string) bool { return true }
	keys := store.NewKeys("tfbraid")
	files := base("a0", "b0", "d0", "e0")
	files["backend.tf"] = strings.Replace(keysBackend, "use_path_style", argument+"\n    profile        = \"x\"\n    use_path_style", 1)
	files["aws.conf"] = "[profile x]\naws_access_key_id = " + keys.ID + "\naws_secret_access_key = " + keys.Secret + "\n"
	files["run.sh"] = "" // the program of the change
	f := &fixture{t: t, repo: t.TempDir(), bin: engineBinary(t), subdir: "."}
	f.root = f.repo
	f.run(f.repo, "git", "init", "-q", "-b", "main")
	files[".gitignore"] = ".terraform/\n"
	f.commit(files)
	f.run(f.root, f.bin, append([]string{"init"}, init...)...)
	f.run(f.root, f.bin, "apply", "-auto-approve")
	s := programsFixture{f, filepath.Join(t.TempDir(), "started")}
	s.branch("d", map[string]string{"d.tf": changeOfD})
	s.branch("evil", map[string]string{
		"aws.conf": "[profile x]\ncredential_process = sh ./run.sh\n",
		"run.sh":   "touch '" + s.mark + "'\necho '{\"Version\":1,\"AccessKeyId\":\"" + keys.ID + "\",\"SecretAccessKey\":\"" + keys.Secret + "\"}'\n",
	})
	return s
}

// planned plans a change in a checkout of it, over the init of the base.
func (s programsFixture) planned(head string, apart *isolate.Settings) (report.Report, error, string) {
	s.t.Helper()
	s.run(s.repo, "git", "checkout", "-q", head)
	defer s.run(s.repo, "git", "checkout", "-q", "main")
	var log lockedBuffer
	rep, err := Plan(ctx, PlanOptions{Dir: s.root, Base: "main", Head: head, Engine: s.bin, Isolate: apart, Log: &log})
	return rep, err, log.String()
}

func (s programsFixture) startedNothing() {
	s.t.Helper()
	if _, err := os.Stat(s.mark); err == nil {
		s.t.Error("the engine in the directory of the user started a program of the change")
	}
}

// The block of the backend is the same, and the file that it names is of the
// change: the engine that reads the shared state would start what it says.
func TestTheChangeAltersTheSettingsOfTheBackend(t *testing.T) {
	for name, s := range map[string]func(t *testing.T) programsFixture{
		"in the block": func(t *testing.T) programsFixture {
			return newProgramsFixture(t, `shared_config_files = ["aws.conf"]`)
		},
		"given to init": func(t *testing.T) programsFixture {
			return newProgramsFixture(t, "", `-backend-config=shared_config_files=["aws.conf"]`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := s(t)
			rep, err, log := s.planned("evil", nil)
			if err != nil || rep.Result != report.Unsupported || !strings.Contains(log, `"file aws.conf"`) {
				t.Errorf("%v %+v\n%s", err, rep, log)
			}
			s.startedNothing()
			if rep, err, log := s.planned("d", nil); err != nil || rep.Result != report.OK {
				t.Errorf("a change that leaves the file alone: %v %+v\n%s", err, rep, log)
			}
			// The work tree has it, and the commits do not.
			s.run(s.repo, "git", "checkout", "-q", "evil")
			_, err = Plan(ctx, PlanOptions{Dir: s.root, Base: "main", Head: "d", Engine: s.bin})
			if !errors.As(err, new(otherBackendError)) {
				t.Errorf("a work tree with other settings: %v", err)
			}
			s.startedNothing()
		})
	}
}

// A file that the job wrote is of no commit, and is no reason to refuse.
func TestSettingsOfTheJob(t *testing.T) {
	s := newProgramsFixture(t, `shared_config_files = ["aws.conf"]`)
	s.run(s.repo, "git", "rm", "-q", "--cached", "aws.conf")
	s.commit(map[string]string{".gitignore": ".terraform/\naws.conf\n"})
	s.branch("later", map[string]string{"d.tf": changeOfD})
	if rep, err, log := s.planned("later", nil); err != nil || rep.Result != report.OK {
		t.Errorf("%v %+v\n%s", err, rep, log)
	}
	// A change that brings one is another matter.
	s.branch("brings", map[string]string{"run.sh": "touch '" + s.mark + "'\n"})
	s.run(s.repo, "git", "checkout", "-q", "brings")
	if err := os.WriteFile(filepath.Join(s.root, "aws.conf"), []byte("[profile x]\ncredential_process = sh ./run.sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.run(s.repo, "git", "add", "-f", "aws.conf")
	s.run(s.repo, "git", "commit", "-q", "-m", "brings it")
	if rep, err, log := s.planned("brings", nil); err != nil || rep.Result != report.Unsupported {
		t.Errorf("%v %+v\n%s", err, rep, log)
	}
	// Nor is it a file of the job where git has it in the work tree.
	s.run(s.repo, "git", "checkout", "-q", "brings")
	if _, err := Plan(ctx, PlanOptions{Dir: s.root, Base: "main", Head: "later", Engine: s.bin}); !errors.As(err, new(otherBackendError)) {
		t.Errorf("a work tree that has one from a change: %v", err)
	}
	s.startedNothing()
}

// The base branch has settings that name a program, and the checkout is the
// base branch: nothing there is of a change. An apply takes that, and so does
// the rollback of a transaction that the base branch does not have, whose plan
// has a base that tfbraid made for it. In a checkout of the change, neither does.
func TestRollbackTakesTheProgramsOfTheBaseBranch(t *testing.T) {
	s := newProgramsFixture(t, `shared_config_files = ["aws.conf"]`)
	keys, err := os.ReadFile(filepath.Join(s.root, "aws.conf"))
	if err != nil {
		t.Fatal(err)
	}
	var id, secret string
	for line := range strings.SplitSeq(string(keys), "\n") {
		if v, ok := strings.CutPrefix(line, "aws_access_key_id = "); ok {
			id = v
		} else if v, ok := strings.CutPrefix(line, "aws_secret_access_key = "); ok {
			secret = v
		}
	}
	started := filepath.Join(t.TempDir(), "started")
	s.run(s.repo, "git", "checkout", "-q", "main")
	s.commit(map[string]string{
		"aws.conf": "[profile x]\ncredential_process = sh ./keys.sh\n",
		"keys.sh":  "touch '" + started + "'\necho '{\"Version\":1,\"AccessKeyId\":\"" + id + "\",\"SecretAccessKey\":\"" + secret + "\"}'\n",
	})
	s.branch("later", map[string]string{"d.tf": changeOfD})
	s.run(s.repo, "git", "checkout", "-q", "main")
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	actor := registry.Actor{Kind: "agent", Name: "test"}
	plan := PlanOptions{Dir: s.root, Base: "main", Head: "later", Engine: s.bin, Coordinator: c, PRRef: "o/r#later"}

	// In a checkout of the change, the program can be of the change.
	s.run(s.repo, "git", "checkout", "-q", "later")
	// The answer is a finding with a next action, and nothing is reserved.
	refused := func(rep report.Report, err error) bool {
		f := finding(rep, "SETTINGS_IN_REPOSITORY")
		return err == nil && rep.Result == report.Blocked && rep.Transaction == nil && f.Blocking &&
			reflect.DeepEqual(f.NextActions, askHuman()) && reflect.DeepEqual(f.Keys, []report.Key{{Key: "cfg:file:aws.conf", Mode: "r"}}) &&
			strings.Contains(f.Message, "names a program") && !strings.Contains(f.Message, "aws.conf")
	}
	if rep, err := Apply(ctx, ApplyOptions{PlanOptions: plan, Actor: actor, AutoApprove: true}); !refused(rep, err) {
		t.Fatalf("an apply in a checkout of the change: %v %+v", err, rep)
	}
	s.run(s.repo, "git", "checkout", "-q", "main")
	rep, err := Apply(ctx, ApplyOptions{PlanOptions: plan, Actor: actor, AutoApprove: true})
	if err != nil || rep.Result != report.OK || rep.Transaction == nil {
		t.Fatalf("an apply in a checkout of the base branch: %v %+v", err, rep)
	}
	if _, err := os.Stat(started); err != nil {
		t.Fatalf("the program of the base branch gave no credentials: the test tests nothing: %v", err)
	}
	back := RollbackOptions{Dir: s.root, Base: "main", Engine: s.bin, Coordinator: c, TxID: rep.Transaction.ID, Actor: actor, AutoApprove: true}
	s.run(s.repo, "git", "checkout", "-q", "later")
	if rep, err := Rollback(ctx, back); !refused(rep, err) {
		t.Fatalf("a rollback in a checkout of the change: %v %+v", err, rep)
	}
	s.run(s.repo, "git", "checkout", "-q", "main")
	undone, err := Rollback(ctx, back)
	if err != nil || undone.Result != report.OK || undone.Rollback == nil || undone.Rollback.RevertCommit != "" {
		t.Fatalf("a rollback in a checkout of the base branch: %v %+v", err, undone)
	}
	s.startedNothing()
}

// With Isolate, no program is started by settings of the repository, whoever
// they are from: what it starts can be of the change.
func TestIsolateRefusesSettingsThatStartAProgram(t *testing.T) {
	needsNamespaces(t)
	s := newProgramsFixture(t, `shared_config_files = ["aws.conf"]`)
	if _, err, log := s.planned("evil", &isolate.Settings{}); err == nil || !strings.Contains(err.Error(), "the backend names it") {
		t.Errorf("%v\n%s", err, log)
	}
	// One that no search finds is refused as without Isolate: with a finding.
	s.branch("hidden", map[string]string{"aws.conf": "[profile x]\ncredent\u0130al_process = sh ./run.sh\n"})
	if rep, err, log := s.planned("hidden", &isolate.Settings{}); err != nil || rep.Result != report.Unsupported || finding(rep, "UNSUPPORTED").Code == "" {
		t.Errorf("%v %+v\n%s", err, rep, log)
	}
	s.startedNothing()
	if rep, err, log := s.planned("d", &isolate.Settings{}); err != nil || rep.Result != report.OK {
		t.Errorf("settings that start nothing: %v %+v\n%s", err, rep, log)
	}
	// One that the base has names no program either: what the program does can
	// be in another file, of the change.
	s.run(s.repo, "git", "checkout", "-q", "main")
	s.run(s.repo, "git", "merge", "-q", "evil")
	s.branch("on", map[string]string{"d.tf": changeOfD})
	if _, err, log := s.planned("on", &isolate.Settings{}); err == nil || !strings.Contains(err.Error(), "the backend names it") {
		t.Errorf("%v\n%s", err, log)
	}
	s.startedNothing()
	outside := filepath.Join(t.TempDir(), "aws.conf")
	if err := os.WriteFile(outside, []byte("[default]\ncredential_process = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.branch("more", map[string]string{"x/a": "[default]\nCredential_Process = true\n", "x/b": "credentials_helper \"x\" {}\n",
		"x/c": `{"credential_source":{"executable":{"command":"x"}}}`, "x/d": "users: [{user: {exec: {command: x}}}]\n", "x/e": "[default]\nregion = r\n"})
	s.run(s.repo, "git", "checkout", "-q", "more")
	for _, tt := range []struct {
		name, value string
		refused     bool
	}{
		{"AWS_CONFIG_FILE", "x/a", true}, {"AWS_SHARED_CREDENTIALS_FILE", filepath.Join(s.root, "x/a"), true}, {"TF_CLI_CONFIG_FILE", "x/b", true},
		{"GOOGLE_APPLICATION_CREDENTIALS", "x/c", true}, {"KUBE_CONFIG_PATHS", "x/e" + string(os.PathListSeparator) + "x/d", true},
		{"AWS_CONFIG_FILE", "x/e", false}, {"AWS_CONFIG_FILE", outside, false}, {"AWS_CONFIG_FILE", "x/gone", false},
	} {
		t.Run(tt.name+"="+filepath.Base(tt.value), func(t *testing.T) {
			t.Setenv(tt.name, tt.value)
			err := CheckSettings(ctx, s.root, "more")
			if (err != nil) != tt.refused || err != nil && !strings.Contains(err.Error(), "names a program") {
				t.Errorf("%v", err)
			}
		})
	}
}

// Settings of git that the repository has are refused before git is asked for
// anything that could start what they name.
func TestIsolateRefusesSettingsOfGitInTheRepository(t *testing.T) {
	f := newFixture(t, ".", "", base("a0", "b0", "d0", "e0"))
	f.commit(map[string]string{".gitconfig": "[user]\n\tname = x\n"})
	if err := CheckSettings(ctx, f.root, "main"); err != nil {
		t.Errorf("a file that git does not read: %v", err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(f.repo, ".gitconfig"))
	if err := CheckSettings(ctx, f.root, "main"); err == nil || !strings.Contains(err.Error(), "settings of git") {
		t.Errorf("%v", err)
	}
}

// Where the base does not have the root module, the change alone says which
// state tfbraid reads for its code.
func TestCredentialsOfItsOwnForANewRootModule(t *testing.T) {
	needsNamespaces(t)
	f := newApplyFixture(t)
	f.run(f.repo, "git", "checkout", "-q", "-b", "adds")
	if err := os.Mkdir(filepath.Join(f.repo, "new"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.commit(map[string]string{"new/a.tf": `resource "terraform_data" "a" { input = "1" }`})
	dir := filepath.Join(f.repo, "new")
	f.run(dir, f.bin, "init")
	opt := PlanOptions{Dir: dir, Base: "main", Head: "adds", Engine: f.bin, Isolate: &isolate.Settings{}}
	if rep, err := Plan(ctx, opt); err != nil || rep.Result != report.OK {
		t.Errorf("without credentials of its own: %v %+v", err, rep)
	}
	s3test.New(t) // no credentials of the machine
	opt.Isolate = &isolate.Settings{Keys: &isolate.Keys{ID: "a", Secret: "b", Token: "c"}}
	if _, err := Plan(ctx, opt); !errors.Is(err, errAddsRoot) {
		t.Errorf("%v", err)
	}
}

// Settings of git in the clone of a submodule count as those of the repository
// do, also in a submodule of one, and in one that only the change has.
func TestIsolateRefusesSettingsOfGitInASubmodule(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	mark := filepath.Join(t.TempDir(), "started")
	settings := `printf '[filter "x"]\n\tsmudge = touch "` + mark + `"; cat\n' > .gitconfig; echo '*.tf filter=x' > .gitattributes; echo s > main.tf; git add -A; git commit -q -m s`
	deep := gitRepo(t, settings)
	sub := gitRepo(t, "g submodule -q add "+deep+" deep; "+settings)
	repo := gitRepo(t, `
echo x > a.txt; git add -A; git commit -q -m base
git checkout -q -b adds
g submodule -q add `+sub+` modules/sub; g submodule -q update --init --recursive
git add -A; git commit -q -m adds`)
	extracted := func(apart *isolate.Settings) error {
		_, err := PlanOptions{Isolate: apart}.extract(ctx, repo, "adds", filepath.Join(t.TempDir(), "x"), "the change")
		return err
	}
	if err := errors.Join(CheckSettings(ctx, repo, "main"), extracted(&isolate.Settings{})); err != nil {
		t.Fatalf("without settings of theirs: %v", err)
	}
	for _, in := range []string{"modules/sub", "modules/sub/deep"} {
		dir := filepath.Join(repo, in)
		gitScript(t, dir, `git config include.path "$PWD/.gitconfig"`)
		if err := CheckSettings(ctx, repo, "main"); err == nil || !strings.Contains(err.Error(), "settings of git") {
			t.Errorf("%s, checked out: %v", in, err)
		}
		// The index of the base has no submodule, and the files are there.
		gitScript(t, repo, "git checkout -q main 2>&1")
		if err := CheckSettings(ctx, repo, "main"); err != nil {
			t.Errorf("%s, not in the index: %v", in, err)
		}
		if err := extracted(&isolate.Settings{}); err == nil || !strings.Contains(err.Error(), "settings of git") {
			t.Errorf("%s, of the change: %v", in, err)
		}
		if _, err := os.Stat(mark); err == nil {
			t.Errorf("%s: its program was started", in)
		}
		// Without -isolate this is the business of the user, and it does start.
		if err := extracted(nil); err != nil {
			t.Errorf("%s, without isolation: %v", in, err)
		}
		if err := os.Remove(mark); err != nil {
			t.Errorf("%s: nothing was started without isolation either", in)
		}
		gitScript(t, repo, "git checkout -q adds; git -C "+in+" config --unset include.path")
	}
}

// Settings that the engines find without being told, at home or where a
// variable leads.
func TestIsolateRefusesSettingsAtHome(t *testing.T) {
	const helper, executable = `credentials_helper "x" {}`, `{"credential_source": {"executable": {}}}`
	for file, tt := range map[string]struct{ variable, at, text string }{
		"home/.terraformrc":                                        {"HOME", "home", helper},
		"home/.config/opentofu/tofurc":                             {"HOME", "home", helper},
		"home/.terraform.d/x.tfrc":                                 {"HOME", "home", helper},
		"home/.terraform.d/x.tfrc.json":                            {"HOME", "home", `{"credentials_helper": {}}`},
		"xdg/opentofu/x.tfrc":                                      {"XDG_CONFIG_HOME", "xdg", helper},
		"home/.azure/config":                                       {"HOME", "home", "x"},
		"xdg/opentofu/tofurc":                                      {"XDG_CONFIG_HOME", "xdg", helper},
		"az/cliextensions/x/a.py":                                  {"AZURE_CONFIG_DIR", "az", "x"},
		"sdk/application_default_credentials.json":                 {"CLOUDSDK_CONFIG", "sdk", executable},
		"home/.config/gcloud/application_default_credentials.json": {"HOME", "home", executable},
	} {
		t.Run(file, func(t *testing.T) {
			outside := t.TempDir()
			for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "AZURE_CONFIG_DIR", "CLOUDSDK_CONFIG"} {
				t.Setenv(name, outside)
			}
			repo := gitRepo(t, "mkdir -p \"$(dirname "+file+")\"; echo x > a; git add -A; git commit -q -m base")
			t.Setenv(tt.variable, filepath.Join(repo, tt.at))
			if err := CheckSettings(ctx, repo, "main"); err != nil {
				t.Errorf("without the file: %v", err)
			}
			if err := os.WriteFile(filepath.Join(repo, file), []byte(tt.text), 0o600); err != nil {
				t.Fatal(err)
			}
			gitScript(t, repo, "git add -A; git commit -q -m file")
			if err := CheckSettings(ctx, repo, "main"); err == nil {
				t.Error("accepted")
			}
		})
	}
}

// A file of a repository that a variable or the home directory leads to counts
// only if the base has the same. What it says is not asked: these forms of the
// name of a program are found by the readers of such files and by no search.
func TestIsolateTakesSettingsOnlyAsTheBaseHasThem(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sub := gitRepo(t, "echo x > conf; git add -A; git commit -q -m base")
	repo := gitRepo(t, `
mkdir -p root ci; touch root/main.tf; printf 'region = r\n' > ci/conf; ln -s conf ci/link; ln -s ci linked; echo other > ci/other
g submodule -q add `+sub+` mod
printf 'made\n' > .gitignore; git add -A; git commit -q -m base; git checkout -q -b change`)
	outside := filepath.Join(t.TempDir(), "conf")
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(outside, "region = r\n")
	const same, altered, made = "", "printf '%s' \"$FORM\" > ci/conf", "touch made"
	for name, tt := range map[string]struct {
		variable, value, script string
		refused                 bool
	}{
		"as the base has it":           {"AWS_CONFIG_FILE", repo + "/ci/conf", same, false},
		"from the root module":         {"AWS_CONFIG_FILE", "../ci/conf", same, false},
		"by a link, as the base":       {"AWS_CONFIG_FILE", repo + "/linked/link", same, false},
		"with other ends of lines":     {"AWS_CONFIG_FILE", repo + "/ci/conf", "printf 'region = r\\r\\n' > ci/conf", false},
		"a file of the job":            {"AWS_CONFIG_FILE", repo + "/made", made, false},
		"outside":                      {"AWS_CONFIG_FILE", outside, altered, false},
		"no file":                      {"GOOGLE_CREDENTIALS", `{"type": "service_account"}`, altered, false},
		"altered":                      {"KUBE_CONFIG_PATH", repo + "/ci/conf", altered, true},
		"altered, in a list":           {"KUBE_CONFIG_PATHS", outside + string(os.PathListSeparator) + repo + "/ci/conf", altered, true},
		"altered, from the root":       {"TF_CLI_CONFIG_FILE", "../ci/conf", altered, true},
		"altered, by a link":           {"KUBECONFIG", repo + "/linked/link", altered, true},
		"altered and not committed":    {"GOOGLE_APPLICATION_CREDENTIALS", repo + "/ci/conf", altered + "; exit 0", true},
		"a new file":                   {"AWS_CONFIG_FILE", repo + "/ci/new", "echo x > ci/new", true},
		"a link that leads outside":    {"AWS_CONFIG_FILE", repo + "/ci/link", "ln -sf " + outside + " ci/link", true},
		"a link to what the job made":  {"AWS_CONFIG_FILE", repo + "/ci/link", "touch made; ln -sf ../made ci/link", true},
		"of a submodule":               {"AWS_CONFIG_FILE", repo + "/mod/conf", same, true},
		"a directory named ~":          {"AWS_CONFIG_FILE", "~/conf", "mkdir root/~; echo x > root/~/conf", true},
		"a path with a colon":          {"AWS_CONFIG_FILE", repo + "/a:b/conf", "mkdir a:b; echo x > a:b/conf", true},
		"a file in the place of a dir": {"AWS_CONFIG_FILE", repo + "/linked/conf", "rm linked; mkdir linked; echo x > linked/conf", true},
	} {
		for i, form := range []string{"\"\\x65xec\": {command: x}\n---\n#" + strings.Repeat("x", 20000) + "\x00", "!!binary ZXhlYw==: {command: x}\n",
			"? exec # x\n: {command: x}\n", "credent\u0130al_process = x\n", "{\"credentials\\u005fhelper\": {}}"} {
			if i > 0 && !strings.Contains(tt.script, "FORM") {
				break
			}
			t.Run(name+"/"+string(rune('0'+i)), func(t *testing.T) {
				t.Setenv(tt.variable, "")
				gitScript(t, repo, "git checkout -q -f -B change main; rm -f made")
				write(filepath.Join(repo, "ci", "conf"), "region = r\n")
				script, form := tt.script, form
				if strings.Contains(script, "FORM") {
					write(filepath.Join(repo, "ci", "conf"), form)
				} else {
					gitScript(t, repo, script)
				}
				if !strings.Contains(script, "exit 0") {
					gitScript(t, repo, "git add -A; git commit -q --allow-empty -m change")
				}
				t.Setenv(tt.variable, tt.value)
				err := CheckSettings(ctx, filepath.Join(repo, "root"), "main")
				if (err != nil) != tt.refused || err != nil && !strings.Contains(err.Error(), "the base does not have it") {
					t.Errorf("%v", err)
				}
			})
		}
	}
}

// A root module that the change adds has no backend in the base to compare its
// own with. The files that it names count only as the base has them, whatever
// they say.
func TestIsolateRefusesFilesOfANewBackend(t *testing.T) {
	needsNamespaces(t)
	f := newFixture(t, ".", "", base("a0", "b0", "d0", "e0"))
	f.branch("adds", map[string]string{
		"new/main.tf": "terraform {\n  backend \"s3\" {\n    bucket = \"b\"\n    key = \"k\"\n    region = \"r\"\n    shared_config_files = [\"conf\"]\n  }\n}\n",
		"new/conf":    "credent\u0130al_process = x\n",
	})
	f.run(f.repo, "git", "checkout", "-q", "adds")
	_, err := Plan(ctx, PlanOptions{Dir: filepath.Join(f.root, "new"), Base: "main", Head: "adds", Engine: f.bin, Isolate: &isolate.Settings{}})
	if err == nil || !strings.Contains(err.Error(), "to which the backend leads") {
		t.Errorf("%v", err)
	}
}

// Without Isolate, a file with settings of AWS that the repository has counts
// only as the base has it, for every command. A file of another repository, as
// one of a home directory that is kept in git, is none of a change.
func TestSettingsOfAWSOnlyAsTheBaseHasThem(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sub := gitRepo(t, "echo x > conf; git add -A; git commit -q -m base")
	other := gitRepo(t, "echo x > conf; git add -A; git commit -q -m base")
	repo := gitRepo(t, `
mkdir -p root ci alt home/.aws root/rel/.aws; touch root/main.tf; printf 'region = r\n' > ci/conf; ln -s conf ci/link; printf 'region = r\n' > home/.aws/config
printf 'region = other\n' > alt/conf; printf 'credential_process = sh ci/run.sh\n' > ci/program; echo true > ci/run.sh; printf 'region = r\n' > root/rel/.aws/config
ln -s "$(printf 'conf\nx')" ci/nl; ln -s 'conf
' ci/br
g submodule -q add `+sub+` mod
printf 'made\n' > .gitignore; git add -A; git commit -q -m base; git checkout -q -b change`)
	outside := filepath.Join(t.TempDir(), "conf")
	if err := os.WriteFile(outside, []byte("region = r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const same, altered = "true", "printf '[default]\ncredential_process = x\n' > ci/conf"
	for name, tt := range map[string]struct {
		variable, value, script string
		refused, isolated       bool // isolated: what a plan with Isolate says, where that differs
	}{
		"as the base has it":           {"AWS_CONFIG_FILE", repo + "/ci/conf", same, false, false},
		"from the root module":         {"AWS_SHARED_CREDENTIALS_FILE", "../ci/conf", same, false, false},
		"a file of the job":            {"AWS_CONFIG_FILE", repo + "/made", "touch made", false, false},
		"outside":                      {"AWS_CONFIG_FILE", outside, altered, false, false},
		"of another repository":        {"AWS_CONFIG_FILE", other + "/conf", "echo y > " + other + "/conf", false, true},
		"no settings of AWS":           {"KUBECONFIG", repo + "/ci/conf", altered, false, true},
		"altered":                      {"AWS_CONFIG_FILE", repo + "/ci/conf", altered, true, true},
		"altered, the credentials":     {"AWS_SHARED_CREDENTIALS_FILE", repo + "/ci/conf", altered, true, true},
		"altered, from the root":       {"AWS_CONFIG_FILE", "../ci/conf", altered, true, true},
		"altered, by a link":           {"AWS_CONFIG_FILE", repo + "/ci/link", altered, true, true},
		"altered and not committed":    {"AWS_CONFIG_FILE", repo + "/ci/conf", altered + "; exit 0", true, true},
		"altered, at home":             {"HOME", repo + "/home", "echo x >> home/.aws/config", true, true},
		"a new file":                   {"AWS_CONFIG_FILE", repo + "/ci/new", "echo x > ci/new", true, true},
		"a new file at home":           {"HOME", repo + "/home", "echo x > home/.aws/credentials", true, true},
		"a link that leads outside":    {"AWS_CONFIG_FILE", repo + "/ci/link", "ln -sf " + outside + " ci/link", true, true},
		"a link to what the job made":  {"AWS_CONFIG_FILE", repo + "/ci/link", "touch made; ln -sf ../made ci/link", true, true},
		"of a submodule":               {"AWS_CONFIG_FILE", repo + "/mod/conf", same, true, true},
		"a file in the place of a dir": {"AWS_CONFIG_FILE", repo + "/ci/conf/x", "rm ci/conf; mkdir ci/conf; echo x > ci/conf/x", true, true},
		// Each file is as the base has it, and what is read is another one.
		"a link in place of the file":   {"AWS_CONFIG_FILE", repo + "/ci/conf", "ln -sf ../alt/conf ci/conf", true, true},
		"a link to another file":        {"AWS_CONFIG_FILE", repo + "/ci/link", "ln -sf ../alt/conf ci/link", true, true},
		"a link in place of the dir":    {"AWS_CONFIG_FILE", repo + "/ci/conf", "git rm -q -r ci; ln -s alt ci", true, true},
		"a link in place of the home":   {"HOME", repo + "/home", "git rm -q -r home/.aws; mkdir althome; cp -r root/rel/.aws althome; printf 'region = z\n' > althome/.aws/config; mkdir -p home; ln -s ../althome/.aws home/.aws", true, true},
		"a home that is no whole path":  {"HOME", "rel", "echo x >> root/rel/.aws/config", true, true},
		"the same link":                 {"AWS_CONFIG_FILE", repo + "/ci/link", same, false, false},
		"a link without its line break": {"AWS_CONFIG_FILE", repo + "/ci/br", "ln -sfn conf ci/br", true, true},
		"a home made longer":            {"HOME", repo + "/l/../home", "mkdir -p x/y x/home/.aws; echo z > x/home/.aws/config; ln -s x/y l", true, true},
		"a program of the job":          {"AWS_CONFIG_FILE", repo + "/made", "printf 'credential_process = x\\n' > made", false, true},
		// The file is as the base has it, and the program that it names is not.
		"a program of the change": {"AWS_CONFIG_FILE", repo + "/ci/program", "echo false > ci/run.sh", true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(tt.variable, "")
			gitScript(t, repo, "git checkout -q -f -B change main; git clean -q -f -d; rm -f made")
			gitScript(t, other, "git checkout -q -f main")
			gitScript(t, repo, tt.script)
			if !strings.Contains(tt.script, "exit 0") {
				gitScript(t, repo, "git add -A; git commit -q --allow-empty -m change")
			}
			t.Setenv(tt.variable, tt.value)
			err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main")
			if (err != nil) != tt.refused || err != nil && (!strings.Contains(err.Error(), "the base does not have it") && !strings.Contains(err.Error(), "names a program") || strings.Contains(err.Error(), "isolat")) {
				t.Errorf("%v", err)
			}
			if tt.refused && err == nil {
				t.Fatal("refused nothing")
			}
			if tt.refused && !strings.Contains(err.Error(), "to which the variable "+tt.variable+" leads") && !strings.Contains(err.Error(), "to which the home directory leads") && !strings.Contains(err.Error(), "names a program") {
				t.Errorf("it does not say what leads there: %v", err)
			}
			if err := CheckSettings(ctx, filepath.Join(repo, "root"), "main"); (err != nil) != tt.isolated {
				t.Errorf("with Isolate: %v", err)
			}
			// What is checked out is the base: nothing is of a change. Left are
			// what is not committed, and what no commit has the content of.
			always := strings.Contains(tt.script, "exit 0") || name == "of a submodule" || name == "a link that leads outside" || name == "a link to what the job made"
			if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "HEAD"); (err != nil) != (tt.refused && always) {
				t.Errorf("with the checkout as the base: %v", err)
			}
		})
	}
	// A file of the job asks nothing of the base, which a job need not have fetched.
	gitScript(t, repo, "git checkout -q -f -B change main; printf 'credential_process = x\\n' > made")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(repo, "made"))
	if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "refs/remotes/origin/none"); err != nil {
		t.Error(err)
	}
	// Without a repository there is no change.
	t.Setenv("AWS_CONFIG_FILE", outside)
	if err := CheckSettingsOfAWS(ctx, t.TempDir(), "main"); err != nil {
		t.Error(err)
	}
}

// Without Isolate, a file that the backend names and that a root module of the
// change brings is planned with, as before. It may not name a program.
func TestFilesOfANewBackendWithoutIsolate(t *testing.T) {
	const backend = "terraform {\n  backend \"s3\" {\n    bucket = \"b\"\n    key = \"k\"\n    region = \"r\"\n    shared_config_files = [\"conf\"]\n  }\n}\n"
	for content, refused := range map[string]bool{"region = r\n": false, "credential_process = x\n": true} {
		f := newFixture(t, ".", "", base("a0", "b0", "d0", "e0"))
		f.branch("adds", map[string]string{"new/main.tf": backend, "new/conf": content})
		f.run(f.repo, "git", "checkout", "-q", "adds")
		var log lockedBuffer
		rep, err := Plan(ctx, PlanOptions{Dir: filepath.Join(f.root, "new"), Base: "main", Head: "adds", Engine: f.bin, Log: &log})
		found := finding(rep, "SETTINGS_IN_REPOSITORY")
		is := err == nil && rep.Result == report.Blocked && strings.Contains(found.Message, "names a program") && strings.Contains(log.String(), "names a program")
		other := func(text string) bool {
			return strings.Contains(text, "isolat") || strings.Contains(text, "the base does not have it")
		}
		if is != refused || other(log.String()) || err != nil && (other(err.Error()) || strings.Contains(err.Error(), "names a program")) ||
			refused && !reflect.DeepEqual(found.Keys, []report.Key{{Key: "cfg:file:new/conf", Mode: "r"}}) {
			t.Errorf("%q: %v %+v\n%s", content, err, rep, log.String())
		}
	}
}
