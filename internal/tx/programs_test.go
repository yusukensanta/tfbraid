//go:build linux

package tx

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord/s3/s3test"
	"github.com/yusukensanta/tfbraid/internal/isolate"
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

// With Isolate, no program is started by settings of the repository, whoever
// they are from: what it starts can be of the change.
func TestIsolateRefusesSettingsThatStartAProgram(t *testing.T) {
	needsNamespaces(t)
	s := newProgramsFixture(t, `shared_config_files = ["aws.conf"]`)
	if _, err, log := s.planned("evil", &isolate.Settings{}); err == nil || !strings.Contains(err.Error(), "the backend names it") {
		t.Errorf("%v\n%s", err, log)
	}
	s.startedNothing()
	if rep, err, log := s.planned("d", &isolate.Settings{}); err != nil || rep.Result != report.OK {
		t.Errorf("settings that start nothing: %v %+v\n%s", err, rep, log)
	}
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
			err := CheckSettings(ctx, s.root)
			if (err != nil) != tt.refused || err != nil && !strings.Contains(err.Error(), "names a program") {
				t.Errorf("%v", err)
			}
		})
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
