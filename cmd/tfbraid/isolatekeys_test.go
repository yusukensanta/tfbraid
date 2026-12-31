package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord/s3/s3test"
	"github.com/yusukensanta/tfbraid/internal/isolate"
)

const keysRoot = `
printf '.terraform/\n' > .gitignore
cat > a.tf <<'E'
terraform {
  backend "s3" {
    bucket         = "shared"
    key            = "prod/app.tfstate"
    region         = "us-east-1"
    use_path_style = true
  }
}
resource "terraform_data" "a" { input = "0" }
E
git add -A && git commit -q -m base
`

func needsNamespaces(t *testing.T) {
	t.Helper()
	if err := (&isolate.Settings{}).Ready(); err != nil {
		if os.Getenv("TFBRAID_TEST_ENGINE") == "" || runtime.GOOS != "linux" {
			t.Skip(err)
		}
		t.Fatal(err)
	}
}

// Only where the store refuses the credentials of the engine does an engine
// run at all. What cannot be told is no refusal.
func TestIsolateCredentialsAreTriedFirst(t *testing.T) {
	plainEnvironment(t)
	needsNamespaces(t)
	store := s3test.New(t)
	repo := gitRepository(t, keysRoot)
	const place = "shared/tfbraid/v1/prod/app/"
	job := store.NewKeys("tfbraid")
	job.Set(t, "")
	keys := store.NewKeys("engine")
	again := store.NewKeys("tfbraid") // another session of the role of the job
	for name, tt := range map[string]struct {
		args    []string
		keys    s3test.Keys
		only    []string // of the three variables, if not all
		may     func(op, object string) bool
		empty   bool // nothing was ever recorded, and there is no state
		answer  string
		where   string // of the coordinator, if it is given
		want    string
		engines bool
	}{
		"without -isolate":            {args: []string{"-isolate-credentials"}, keys: keys, want: "only for -isolate"},
		"without the option":          {args: []string{"-isolate"}, keys: keys, want: "only -isolate-credentials gives"},
		"without either":              {args: []string{}, keys: keys, want: "only -isolate-credentials gives"},
		"without the variables":       {only: []string{}, want: "not set, or empty: TFBRAID_ISOLATED_AWS_ACCESS_KEY_ID, "},
		"without a session token":     {keys: keys, only: []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"}, want: "not set, or empty: TFBRAID_ISOLATED_AWS_SESSION_TOKEN"},
		"the same keys":               {keys: job, want: "are the same"},
		"a withheld variable":         {args: []string{"-isolate", "-isolate-credentials", "-isolate-env", "AWS_PROFILE"}, keys: keys, want: "does not get this variable"},
		"another session of the role": {keys: again, want: "can read"},
		"may read the registry":       {keys: keys, may: func(op, object string) bool { return object == place+"registry.json" }, want: "registry.json"},
		"may read the digest key":     {keys: keys, may: func(op, object string) bool { return object == place+"digest-key.json" }, want: "digest-key.json"},
		"may read the state":          {keys: keys, may: func(op, object string) bool { return object == "shared/prod/app.tfstate" }, want: "app.tfstate"},
		"nothing yet, and may list":   {keys: keys, empty: true, may: func(op, _ string) bool { return true }, want: "s3:ListBucket"},
		"nothing yet, and may not":    {keys: keys, empty: true, want: "were refused when they tried to read the coordinator and the state", engines: true},
		"keys that do not work":       {keys: keys, answer: "InvalidAccessKeyId", want: "do not work"},
		"refused":                     {keys: keys, want: "were refused when they tried to read the coordinator and the state", engines: true},
		"may list, and not read":      {keys: keys, may: func(op, _ string) bool { return op == "LIST" }, want: "were refused", engines: true},
		"a log in a file":             {keys: keys, where: "sqlite", want: "to read the state. Not tried: the coordinator (there is none in S3)", engines: true},
	} {
		t.Run(name, func(t *testing.T) {
			bin, calls := fakeEngines(t)
			for _, object := range []string{place + "registry.json", place + "probe.json", place + "digest-key.json", "shared/prod/app.tfstate"} {
				store.Delete(object)
				if !tt.empty {
					store.Put(object, []byte(`{"writes":[],"registry":{"version":3}}`))
				}
			}
			store.May = func(who, op, object string) bool {
				return who == "tfbraid" || tt.may != nil && tt.may(op, object)
			}
			store.Answer = func(who, _, _ string) (int, string) {
				if who == "engine" && tt.answer != "" {
					return 403, tt.answer
				}
				return 0, ""
			}
			tt.keys.Set(t, "TFBRAID_ISOLATED_")
			if tt.only != nil {
				for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"} {
					if !slices.Contains(tt.only, name) {
						os.Unsetenv("TFBRAID_ISOLATED_" + name) // Setenv puts it back
					}
				}
			}
			args := []string{"plan", "-json", "-dir", repo, "-base", "main", "-engine", filepath.Join(bin, "tofu")}
			if tt.where != "" {
				args = append(args, "-coordinator", "sqlite:"+filepath.Join(t.TempDir(), "log.db"))
			}
			if tt.args == nil {
				tt.args = []string{"-isolate", "-isolate-credentials"}
			}
			var out bytes.Buffer
			var errs lockedBuffer
			store.Take()
			code := run(context.Background(), append(args, tt.args...), &out, &errs)
			if code != exitError || !strings.Contains(errs.String(), tt.want) { // the engine of the test always fails
				t.Errorf("exit %d; want %q:\n%s", code, tt.want, errs.String())
			}
			if ran := len(calls()) > 0; ran != tt.engines {
				t.Errorf("an engine ran: %t; want %t", ran, tt.engines)
			}
			for _, r := range store.Take() {
				if r.Who == "engine" && r.Op != "GET" {
					t.Errorf("more than read with the credentials of the engine: %+v", r)
				}
			}
			for _, text := range []string{out.String(), errs.String()} {
				for _, k := range []s3test.Keys{job, tt.keys} {
					if k.ID != "" && (strings.Contains(text, k.ID) || strings.Contains(text, k.Secret) || strings.Contains(text, k.Token)) {
						t.Errorf("a credential is printed:\n%s", text)
					}
				}
			}
			if strings.Contains(out.String(), "shared/") {
				t.Errorf("the report names the place: %s", out.String())
			}
		})
	}
}

// The whole command with a real engine: its backend and the coordinator are
// read with the credentials of the job, and the plan is made.
func TestIsolateCredentialsCommand(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		t.Fatal(err)
	}
	needsNamespaces(t)
	plainEnvironment(t)
	store := s3test.New(t)
	store.May = func(who, _, _ string) bool { return who == "tfbraid" }
	store.NewKeys("tfbraid").Set(t, "")
	repo := gitRepository(t, keysRoot+`
'`+bin+`' init >/dev/null && '`+bin+`' apply -auto-approve >/dev/null
git checkout -q -b change
sed -i 's/input = "0"/input = "1"/' a.tf
git commit -q -a -m change`)
	store.NewKeys("engine").Set(t, "TFBRAID_ISOLATED_")
	var out bytes.Buffer
	var errs lockedBuffer
	if code := run(context.Background(), []string{"plan", "-dir", repo, "-base", "main", "-engine", bin, "-isolate", "-isolate-credentials"}, &out, &errs); code != exitOK || !strings.Contains(out.String(), "terraform_data.a") {
		t.Fatalf("exit %d: %s\n%s", code, out.String(), errs.String())
	}
	log := errs.String()
	if !strings.Contains(log, "is not given these variables of the job, which can lead to the credentials of tfbraid: AWS_ACCESS_KEY_ID") || s3test.IDs.MatchString(log+out.String()) {
		t.Errorf("the log:\n%s", log)
	}
}

// tfbraid itself reads the settings of AWS when it opens the coordinator, and
// would start the program that they name.
func TestIsolateSettingsAreLookedAtFirst(t *testing.T) {
	plainEnvironment(t)
	needsNamespaces(t)
	store := s3test.New(t)
	mark := filepath.Join(t.TempDir(), "started")
	repo := gitRepository(t, keysRoot+`
printf '[default]\ncredential_process = sh `+filepath.ToSlash(mark)+`.sh\n' > aws.conf
git add -A && git commit -q -m settings`)
	if err := os.WriteFile(mark+".sh", []byte("touch '"+mark+"'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(repo, "aws.conf"))
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"} {
		os.Unsetenv(name) // Setenv of the store puts it back
	}
	bin, calls := fakeEngines(t)
	for _, apart := range []bool{true, false} {
		os.Remove(mark)
		args := []string{"plan", "-dir", repo, "-base", "main", "-engine", filepath.Join(bin, "tofu")}
		if apart {
			args = append(args, "-isolate")
		}
		var out bytes.Buffer
		var errs lockedBuffer
		run(context.Background(), args, &out, &errs)
		_, err := os.Stat(mark)
		if apart && (err == nil || len(calls()) > 0 || len(store.Take()) > 0 || !strings.Contains(errs.String(), "names a program")) {
			t.Errorf("something ran first: %v\n%s", err, errs.String())
		} else if !apart && err != nil {
			t.Errorf("the program does not start without -isolate, so this shows nothing: %s", errs.String())
		}
	}
}

// The state that is tried is the one that init recorded: with -backend-config
// it can be another than the block says, or the only one that is known.
func TestIsolateCredentialsTryWhatInitRecorded(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		t.Fatal(err)
	}
	needsNamespaces(t)
	for name, tt := range map[string]struct {
		edit     string // of the block
		selected string // a workspace
		where    []string
		object   string
	}{
		"another key than the block":  {edit: "true", object: "shared/prod/real.tfstate"},
		"a key that the block lacks":  {edit: "sed -i '/^ *key /d' a.tf", where: []string{"-coordinator", "s3://shared/log"}, object: "shared/prod/real.tfstate"},
		"a workspace":                 {edit: "true", selected: "w", object: "shared/env:/w/prod/real.tfstate"},
		"a workspace, with no prefix": {edit: `sed -i 's/^ *region .*/&\n    workspace_key_prefix = ""/' a.tf`, selected: "w", where: []string{"-coordinator", "s3://shared/log"}, object: "shared/w/prod/real.tfstate"},
	} {
		t.Run(name, func(t *testing.T) {
			plainEnvironment(t)
			store := s3test.New(t)
			may := false
			store.May = func(who, _, object string) bool {
				return who == "tfbraid" || may && object == tt.object
			}
			store.NewKeys("tfbraid").Set(t, "")
			workspace := "true"
			if tt.selected != "" {
				workspace = "'" + bin + "' workspace new " + tt.selected + " >/dev/null"
			}
			repo := gitRepository(t, keysRoot+tt.edit+`
git commit -q -a -m partial --allow-empty
'`+bin+`' init -backend-config=key=prod/real.tfstate >/dev/null && `+workspace+` && '`+bin+`' apply -auto-approve >/dev/null
git checkout -q -b change
sed -i 's/input = "0"/input = "1"/' a.tf
git commit -q -a -m change`)
			store.NewKeys("engine").Set(t, "TFBRAID_ISOLATED_")
			plan := func() (int, string) {
				var out bytes.Buffer
				var errs lockedBuffer
				code := run(context.Background(), append([]string{"plan", "-dir", repo, "-base", "main", "-engine", bin, "-isolate", "-isolate-credentials"}, tt.where...), &out, &errs)
				return code, errs.String()
			}
			store.Take()
			if code, log := plan(); code != exitOK || !strings.Contains(log, "to read the coordinator and the state. Whether") {
				t.Errorf("refused: exit %d:\n%s", code, log)
			}
			asked := store.Take()
			for _, who := range []string{"engine", "tfbraid"} { // tried, and read: one object
				if !slices.ContainsFunc(asked, func(r s3test.Request) bool { return r.Who == who && r.Op == "GET" && r.Object == tt.object }) {
					t.Errorf("%s did not ask for %s: %+v", who, tt.object, asked)
				}
			}
			may = true
			if code, log := plan(); code != exitError || !strings.Contains(log, "real.tfstate") {
				t.Errorf("may read it: exit %d:\n%s", code, log)
			}
			// A name of the server that only the engines know.
			may = false
			t.Setenv("AWS_S3_ENDPOINT", store.URL)
			os.Unsetenv("AWS_ENDPOINT_URL_S3") // the store has set it, and puts it back
			if code, log := plan(); code != exitOK || !strings.Contains(log, "Not tried: the state (AWS_S3_ENDPOINT") {
				t.Errorf("another server: exit %d:\n%s", code, log)
			}
		})
	}
}

// No command works with settings of AWS that a change brought or altered: the
// coordinator is not opened and no engine runs, with or without -isolate.
func TestSettingsOfAWSAreOfTheBase(t *testing.T) {
	plainEnvironment(t)
	store := s3test.New(t)
	store.May = func(string, string, string) bool { return true }
	store.NewKeys("tfbraid").Set(t, "")
	repo := gitRepository(t, keysRoot+`
printf '[default]\nregion = us-east-1\n' > aws.conf
git add -A && git commit -q -m settings
git checkout -q -b change
printf '[default]\nregion = eu-west-1\n' > aws.conf
git commit -q -a -m change`)
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(repo, "aws.conf"))
	bin, calls := fakeEngines(t)
	where := []string{"-dir", repo, "-coordinator", "s3://shared/log", "-engine", filepath.Join(bin, "tofu")}
	refused := func(t *testing.T, args []string, want bool) {
		t.Helper()
		var out bytes.Buffer
		var errs lockedBuffer
		code := run(context.Background(), append(args, where[:len(where)-2*btoi(args[0] == "status" || args[0] == "show" || args[0] == "export" || args[0] == "mode")]...), &out, &errs)
		is := strings.Contains(errs.String(), "the base does not have it as it is here")
		if is != want || want && (code != exitOfRefusal(args[0]) || len(store.Take()) > 0 || len(calls()) > 0 || !strings.Contains(errs.String(), "the variable AWS_CONFIG_FILE")) {
			t.Errorf("%v: exit %d, refused %v, want %v\n%s", args, code, is, want, errs.String())
		}
		store.Take()
	}
	// A change that is checked out, by the base that the command is given.
	for _, args := range [][]string{
		{"plan", "-base", "main"}, {"apply", "-base", "main", "-auto-approve"}, {"rollback", "tx1", "-base", "main", "-auto-approve"},
		{"reconcile", "-base", "main", "-dry-run"}, {"land", "tx1", "-base", "main"}, {"recover", "tx1", "-base", "main"},
	} {
		refused(t, args, true)
	}
	// In a job for a pull request the change is checked out and committed, and
	// the base is that of the pull request, also where no option names one.
	gitScript(t, repo, "git update-ref refs/remotes/origin/main main")
	t.Setenv("GITHUB_BASE_REF", "main")
	for _, args := range [][]string{{"status"}, {"show", "tx1"}, {"export"}, {"mode"}, {"land", "tx1"}, {"recover", "tx1"}, {"reconcile", "-dry-run"}, {"rollback", "tx1", "-auto-approve"}} {
		refused(t, args, true)
	}
	t.Setenv("GITHUB_BASE_REF", "")
	// Where the base is what is checked out, a file that differs from it.
	if err := os.WriteFile(filepath.Join(repo, "aws.conf"), []byte("[default]\nregion = ap-northeast-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"status"}, {"show", "tx1"}, {"export"}, {"mode"}, {"land", "tx1"}, {"recover", "tx1"}, {"reconcile", "-dry-run"}, {"rollback", "tx1", "-auto-approve"}} {
		refused(t, args, true)
	}
	// As the base has it, the commands go on to the coordinator.
	gitScript(t, repo, "git checkout -q -f main")
	for _, args := range [][]string{{"status"}, {"plan", "-base", "main", "-head", "change"}} {
		refused(t, args, false)
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
