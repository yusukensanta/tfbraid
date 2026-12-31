package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/isolate"
)

// What -isolate cannot do ends the command before anything is run or made: no
// engine, and no log of transactions.
func TestIsolateEndsBeforeAnythingRuns(t *testing.T) {
	plainEnvironment(t)
	repo := gitRepository(t, `echo '# nothing' > a.tf; git add -A && git commit -q -m base`)
	ran, log := filepath.Join(t.TempDir(), "ran"), filepath.Join(t.TempDir(), "log.db")
	engine := filepath.Join(t.TempDir(), "engine")
	if err := os.WriteFile(engine, []byte("#!/bin/sh\necho >'"+ran+"'\necho 'OpenTofu v1.13.11'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		args []string
		want string
	}{
		"a file without -isolate":     {[]string{"-isolate-file", "/usr"}, "only for -isolate"},
		"a variable without -isolate": {[]string{"-isolate-env", "X"}, "only for -isolate"},
		"a value for a name":          {[]string{"-isolate", "-isolate-env", "X=1"}, "not the name of a variable"},
		"a file that is not there":    {[]string{"-isolate", "-isolate-file", filepath.Join(repo, "missing")}, "missing"},
		"a file of the kernel":        {[]string{"-isolate", "-isolate-file", "/proc"}, "of its own"},
	} {
		t.Run(name, func(t *testing.T) {
			if runtime.GOOS != "linux" && tt.args[0] == "-isolate" && len(tt.args) == 3 && tt.args[1] == "-isolate-file" {
				t.Skip("there is no isolation, and the system says so first or not")
			}
			var out bytes.Buffer
			var errs lockedBuffer
			args := append([]string{"plan", "-dir", repo, "-base", "main", "-engine", engine, "-coordinator", "sqlite:" + log}, tt.args...)
			if code := run(context.Background(), args, &out, &errs); code != exitError || !strings.Contains(errs.String(), tt.want) {
				t.Errorf("exit %d: %s", code, errs.String())
			}
			for _, made := range []string{ran, log} {
				if _, err := os.Stat(made); err == nil {
					t.Errorf("%s was made", made)
				}
			}
		})
	}
}

// A plan by the command, with a real engine: it says what the engine is not
// given, by name and never with a value.
func TestIsolateCommand(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	if runtime.GOOS != "linux" {
		t.Skip("there is no isolation")
	}
	if err := (&isolate.Settings{}).Ready(); err != nil {
		t.Fatal(err)
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		t.Fatal(err)
	}
	plainEnvironment(t)
	repo := gitRepository(t, `
printf '.terraform/\nterraform.tfstate*\n' > .gitignore
echo 'resource "terraform_data" "a" { input = "0" }' > a.tf
git add -A && git commit -q -m base
'`+bin+`' init >/dev/null && '`+bin+`' apply -auto-approve >/dev/null
git checkout -q -b change
echo 'resource "terraform_data" "a" { input = "1" }' > a.tf
git commit -q -a -m change`)
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "the-value")
	t.Setenv("GITHUB_SOMETHING", "the-value")
	// A file of the job, outside of the repository: one that the change
	// alters would not be taken (tx.CheckSettingsOfAWS).
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("the-value"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", token)
	var out bytes.Buffer
	var errs lockedBuffer
	args := []string{"plan", "-dir", repo, "-base", "main", "-engine", bin, "-coordinator", "sqlite:" + filepath.Join(t.TempDir(), "log.db"), "-isolate", "-isolate-env", "GITHUB_SOMETHING"}
	if code := run(context.Background(), args, &out, &errs); code != exitOK || !strings.Contains(out.String(), "terraform_data.a") {
		t.Fatalf("exit %d: %s\n%s", code, out.String(), errs.String())
	}
	log := errs.String()
	for want, there := range map[string]bool{
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN": true, "AWS_WEB_IDENTITY_TOKEN_FILE": true, "GITHUB_SOMETHING": false, "the-value": false,
	} {
		if strings.Contains(log, want) != there {
			t.Errorf("%q in the log: %t; want %t:\n%s", want, !there, there, log)
		}
	}
}

// The help of -isolate-env names every prefix whose variables an engine is
// given, in the order of the list that decides. It left out GCLOUD_*.
func TestHelpOfIsolateEnvNamesWhatTheEngineIsGiven(t *testing.T) {
	var stdout bytes.Buffer
	var stderr lockedBuffer
	if code := run(context.Background(), []string{"plan", "-help"}, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code %d", code)
	}
	if want := "and TF_*, AWS_*, GOOGLE_*, GCLOUD_*, CLOUDSDK_*, ARM_*, and AZURE_*; the log names the others"; !strings.Contains(stderr.String(), want) {
		t.Errorf("the help of plan does not have %q:\n%s", want, stderr.String())
	}
	for _, family := range isolate.Families() {
		if !strings.Contains(stderr.String(), family) {
			t.Errorf("the help leaves out %s", family)
		}
	}
}
