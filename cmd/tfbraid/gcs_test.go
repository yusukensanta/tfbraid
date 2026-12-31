package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord/gcs/gcstest"
	"github.com/yusukensanta/tfbraid/internal/coord/s3/s3test"
)

const inGCS = "gcs://bucket/team/scope"

func TestAddressesOfGCS(t *testing.T) {
	plainEnvironment(t)
	store := gcstest.New(t)
	store.Use(t)
	t.Chdir(t.TempDir())
	for where, want := range map[string]string{
		"gs://bucket/team/scope": "is written gcs://bucket/prefix, as Terraform calls its backend",
		"gcs:bucket/team":        "want s3://bucket/prefix, gcs://bucket/prefix, azblob://account/container/prefix, postgres://host:port/database/schema, or sqlite:path",
		"gcs://bucket":           "empty prefix",
		"gcs:///team":            "want s3://bucket/prefix",
		"gcs://Bucket/team":      "is no name of a bucket",
		"gcs://mistyped/team":    "404",
		inGCS:                    "nothing was ever recorded at the coordinator " + inGCS,
	} {
		if code, stdout, stderr := runCommand(t, "status", "-coordinator", where); code != exitError || !strings.Contains(stderr, want) || stdout != "" {
			t.Errorf("%s: exit code %d; want %q\n%s%s", where, code, want, stdout, stderr)
		}
	}
	// A server elsewhere is an error, whatever it would answer.
	store.Take()
	t.Setenv("STORAGE_EMULATOR_HOST", "storage.example.com:4443")
	if code, _, stderr := runCommand(t, "status", "-coordinator", inGCS); code != exitError || !strings.Contains(stderr, "on this machine only") {
		t.Errorf("exit code %d\n%s", code, stderr)
	}
	if got := store.Take(); len(got) != 0 {
		t.Errorf("sent: %v", got)
	}
}

// The commands that only read, and a place that lost its registry: as in S3.
func TestReadingCommandsWithGCS(t *testing.T) {
	for name, args := range readingCommands("") {
		for _, deleted := range []bool{false, true} {
			plainEnvironment(t)
			repo := aRepository(t)
			store := gcstest.New(t)
			store.Use(t)
			if deleted {
				store.Put("team/scope/probe.json", []byte("{}"))
			}
			args := append([]string{}, args...)
			args[2] = repo
			code, _, stderr := runCommand(t, append(args, "-coordinator", inGCS)...)
			want := "nothing was ever recorded at the coordinator " + inGCS
			if deleted {
				want = "registry.json was deleted"
			}
			if code != exitError || !strings.Contains(stderr, want) {
				t.Errorf("%s: exit code %d; want %q\n%s", name, code, want, stderr)
			}
			for _, r := range store.Take() {
				if strings.HasPrefix(r, "objects.insert") {
					t.Errorf("%s: %s", name, r)
				}
			}
		}
	}
}

// Credentials are taken from the environment of the job, and never from a file
// that a change can have made: neither one that it named like those that
// google-github-actions/auth writes, nor one that the environment names.
func TestCredentialsForGCSAreNotOfTheChange(t *testing.T) {
	plainEnvironment(t)
	gcstest.NoCredentials(t)
	const file = "gha-creds-0123456789abcdef.json"
	repo := gitRepository(t, `
echo '{"type": "external_account", "token_url": "http://127.0.0.1:1/of-the-change"}' > `+file+`
echo 'resource "terraform_data" "a" {}' > a.tf
git add -A && git commit -q -m base`)
	t.Chdir(repo)
	// The environment names nothing. The server for the metadata of a machine
	// is asked, which has no credentials here, and nothing that the file names.
	asked := 0
	machine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		w.WriteHeader(http.StatusNotFound)
	}))
	defer machine.Close()
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(machine.URL, "http://"))
	code, _, stderr := runCommand(t, "status", "-coordinator", inGCS)
	if code != exitError || asked == 0 || strings.Contains(stderr, "of-the-change") || !strings.Contains(stderr, "no credentials for Google Cloud") {
		t.Errorf("exit code %d\n%s", code, stderr)
	}
	// The login of gcloud, where the home directory is in the checkout.
	gitScript(t, repo, "mkdir -p home/.config/gcloud && cp "+file+" home/.config/gcloud/application_default_credentials.json && git add -A && git commit -q -m home")
	t.Setenv("HOME", filepath.Join(repo, "home"))
	t.Setenv("APPDATA", filepath.Join(repo, "home", ".config"))
	asked = 0
	if code, _, stderr := runCommand(t, "status", "-coordinator", inGCS); code != exitError || asked != 0 || !strings.Contains(stderr, "is one of the repository") {
		t.Errorf("exit code %d\n%s", code, stderr)
	}
	for _, name := range []string{file, filepath.Join(repo, file), "home/../" + file} {
		t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", name)
		code, stdout, stderr := runCommand(t, "status", "-json", "-coordinator", inGCS)
		if code != exitError || !strings.Contains(stderr, "is one of the repository") || strings.Contains(stdout, "gha-creds") {
			t.Errorf("exit code %d\n%s%s", code, stdout, stderr)
		}
	}
}

// The credentials of Google go to the engine as they are, so -isolate-credentials
// would keep the coordinator from nobody. Nothing runs, and nothing is asked.
func TestIsolateCredentialsAreNotForGCS(t *testing.T) {
	plainEnvironment(t)
	needsNamespaces(t)
	amazon, google := s3test.New(t), gcstest.New(t)
	google.Use(t)
	amazon.NewKeys("tfbraid").Set(t, "")
	amazon.NewKeys("engine").Set(t, "TFBRAID_ISOLATED_")
	repo := gitRepository(t, keysRoot)
	bin, calls := fakeEngines(t)
	code, _, stderr := runCommand(t, "plan", "-dir", repo, "-base", "main", "-engine", filepath.Join(bin, "tofu"), "-isolate", "-isolate-credentials", "-coordinator", inGCS)
	if code != exitError || !strings.Contains(stderr, "-isolate-credentials is for AWS alone") {
		t.Errorf("exit code %d\n%s", code, stderr)
	}
	if len(calls()) != 0 || len(google.Take()) != 0 || len(amazon.Take()) != 0 {
		t.Error("something ran, or was asked")
	}
}

// A change from plan to land with the coordinator in GCS and a file of
// credentials in the checkout, as google-github-actions/auth writes it. The
// file gets into no private workspace, no plan, no report, and no log. This is
// about where the file lies: with the emulator nothing reads it.
func TestFlowWithGCS(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the engine that looks around is a shell script")
	}
	bin, err := exec.LookPath(bin)
	if err == nil {
		bin, err = filepath.Abs(bin)
	}
	if err != nil {
		t.Fatal(err)
	}
	plainEnvironment(t)
	store := gcstest.New(t)
	store.Use(t)
	repo := gitRepository(t, `
printf '.terraform/\n.terraform.lock.hcl\nterraform.tfstate*\n' > .gitignore
echo 'resource "terraform_data" "a" { input = "0" }' > a.tf
git add -A && git commit -q -m base
'`+bin+`' init >/dev/null && '`+bin+`' apply -auto-approve >/dev/null
git checkout -q -b change
echo 'resource "terraform_data" "a" { input = "1" }' > a.tf
git commit -q -a -m change`)
	const marker = "of-the-job-0123456789"
	const file = "gha-creds-0123456789abcdef.json"
	if err := os.WriteFile(filepath.Join(repo, file), []byte(`{"type": "external_account", "audience": "`+marker+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(repo, file))
	// Whatever tfbraid makes for the engine is below the directory for
	// temporary files. The engine looks there before and after each command.
	private, found, runs := t.TempDir(), filepath.Join(t.TempDir(), "found"), filepath.Join(t.TempDir(), "runs")
	t.Setenv("TMPDIR", private)
	looking := filepath.Join(t.TempDir(), "engine")
	look := "{ grep -rlF '" + marker + "' '" + private + "'; find '" + private + "' -name 'gha-creds*'; } >> '" + found + "' 2>/dev/null\n"
	script := "#!/bin/sh\necho \"$1 $PWD\" >> '" + runs + "'\n" + look + "'" + bin + "' \"$@\"\ncode=$?\n" + look + "exit $code\n"
	if err := os.WriteFile(looking, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	comment := filepath.Join(t.TempDir(), "comment.md")
	tfbraid := func(args ...string) string {
		t.Helper()
		code, stdout, stderr := runCommand(t, append(args, "-dir", repo, "-coordinator", inGCS)...)
		if code != exitOK {
			t.Fatalf("%v: exit code %d\n%s%s", args, code, stdout, stderr)
		}
		text, _ := os.ReadFile(comment)
		if all := stdout + stderr + string(text); strings.Contains(all, marker) || strings.Contains(all, "gha-creds") {
			t.Errorf("%v: the credentials are in what it says:\n%s", args, all)
		}
		return stdout
	}
	tfbraid("plan", "-base", "main", "-engine", looking, "-json", "-markdown", comment, "-pr", "o/r#1")
	out := tfbraid("apply", "-base", "main", "-engine", looking, "-auto-approve", "-pr", "o/r#1", "-json", "-markdown", comment)
	if !strings.Contains(out, "COMMITTED") {
		t.Errorf("%s", out)
	}
	gitScript(t, repo, "git checkout -q main && git merge -q change")
	tfbraid("land", "-engine", looking, "-pr", "o/r#1")
	if out := tfbraid("status", "-since", "1h", "-pr", "o/r#1", "-json"); !strings.Contains(out, "LANDED") {
		t.Errorf("%s", out)
	}
	if text, err := os.ReadFile(found); err != nil || len(text) != 0 {
		t.Errorf("found in what the engine was given: %s, %v", text, err)
	}
	if text, _ := os.ReadFile(runs); !strings.Contains(string(text), private) {
		t.Errorf("no engine ran where the test looked:\n%s", text)
	}
	for name, o := range store.Objects {
		if strings.Contains(string(o.Body), marker) || strings.Contains(string(o.Body), "gha-creds") {
			t.Errorf("%s has the credentials", name)
		}
	}
}
