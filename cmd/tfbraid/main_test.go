package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		code           int
		stdout, stderr string
	}{
		{"help", []string{"--help"}, exitOK, "Usage:", ""},
		{"version", []string{"version"}, exitOK, "tfbraid ", ""},
		{"no command", nil, exitError, "", "Usage:"},
		{"unknown command", []string{"aply"}, exitError, "", `unknown command "aply"`},
		{"plan help", []string{"plan", "-help"}, exitOK, "", "-coordinator"},
		{"plan without base", []string{"plan"}, exitError, "", "-base is required"},
		{"plan with a stray argument", []string{"plan", "-base", "main", "now"}, exitError, "", `unexpected argument "now"`},
		{"plan with an unknown option", []string{"plan", "-target", "x"}, exitError, "", "not defined: -target"},
		{"plan with an unknown coordinator", []string{"plan", "-base", "main", "-coordinator", "redis://x"}, exitError, "", "want s3://bucket/prefix"},
		{"plan failure as JSON", []string{"plan", "-json"}, exitError, `"result": "error"`, "-base is required"},
		{"apply without approval", []string{"apply", "-base", "main"}, exitError, "", "-digest, or -auto-approve"},
		{"apply without a coordinator", []string{"apply", "-base", "main", "-auto-approve"}, exitError, "", "-coordinator is required"},
		{"apply with a bad actor", []string{"apply", "-base", "main", "-auto-approve", "-actor", "claude"}, exitError, "", "want kind:name"},
		{"land without a transaction", []string{"land"}, exitError, "", "name the transaction"},
		{"recover without a transaction", []string{"recover"}, exitError, "", "name the transaction"},
		{"status without a coordinator", []string{"status"}, exitError, "", "-coordinator is required"},
		{"apply help", []string{"apply", "-help"}, exitOK, "", "-wait"},
		{"options after the transaction", []string{"recover", "tx1", "-json", "-coordinator", "x://y"}, exitError, `"result": "error"`, "want s3://bucket/prefix"},
		{"two transactions", []string{"land", "tx1", "-skip-outputs", "tx2"}, exitError, "", `unexpected argument "tx2"`},
		{"apply with a short lease", []string{"apply", "-base", "main", "-auto-approve", "-lease", "10ms"}, exitError, "", "at least 1s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			t.Setenv("GITHUB_BASE_REF", "")
			t.Setenv("TFBRAID_COORDINATOR", "")
			if code := run(context.Background(), tt.args, &stdout, &stderr); code != tt.code {
				t.Errorf("exit code = %d, want %d", code, tt.code)
			}
			for _, s := range []struct {
				name, got, want string
			}{{"stdout", stdout.String(), tt.stdout}, {"stderr", stderr.String(), tt.stderr}} {
				if !strings.Contains(s.got, s.want) || (s.want == "" && s.got != "") {
					t.Errorf("%s = %q, want it to contain %q", s.name, s.got, s.want)
				}
			}
		})
	}
}

// TestPlanCommand runs the command in a small repository. It needs a real
// engine, which TFBRAID_TEST_ENGINE names.
func TestPlanCommand(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	dir := t.TempDir()
	sh := func(script string) {
		t.Helper()
		cmd := exec.Command("sh", "-ec", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "TF="+bin, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	sh(`git init -q -b main
printf '.terraform/\nterraform.tfstate*\n' > .gitignore
echo 'resource "terraform_data" "a" { input = "0" }' > main.tf
git add -A && git commit -q -m base
"$TF" init >/dev/null && "$TF" apply -auto-approve >/dev/null
git checkout -q -b pr
echo 'resource "terraform_data" "a" { input = "1" }' > main.tf
git commit -q -a -m change`)
	t.Setenv("TFBRAID_ENGINE", bin)
	comment := filepath.Join(t.TempDir(), "comment.md")
	var stdout, stderr bytes.Buffer
	args := []string{"plan", "-dir", dir, "-base", "main", "-json", "-markdown", comment, "-coordinator", "sqlite:" + filepath.Join(t.TempDir(), "log.db")}
	if code := run(context.Background(), args, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code %d\n%s", code, stderr.String())
	}
	var rep struct {
		Result      string
		Writes      []struct{ Address, Action string }
		Transaction struct{ ID string }
	}
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("%v\n%s", err, stdout.String())
	}
	if rep.Result != "ok" || len(rep.Writes) != 1 || rep.Writes[0].Address != "terraform_data.a" || len(rep.Transaction.ID) != 26 {
		t.Errorf("%s", stdout.String())
	}
	if md, err := os.ReadFile(comment); err != nil || !strings.Contains(string(md), "| update | `terraform_data.a` |") {
		t.Errorf("comment: %v\n%s", err, md)
	}
	if !strings.Contains(stderr.String(), "planning 1 resources with refresh") {
		t.Errorf("stderr = %s", stderr.String())
	}

	// The whole way: apply what was approved, look, merge, land.
	log := "sqlite:" + filepath.Join(t.TempDir(), "log.db")
	tfbraid := func(wantCode int, args ...string) string {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		if code := run(context.Background(), append(args, "-coordinator", log), &stdout, &stderr); code != wantCode {
			t.Fatalf("%v: exit code %d\n%s%s", args, code, stdout.String(), stderr.String())
		}
		return stdout.String()
	}
	var planned struct {
		Transaction struct {
			PlanDigest string `json:"plan_digest"`
		}
	}
	if err := json.Unmarshal([]byte(tfbraid(exitOK, "plan", "-dir", dir, "-base", "main", "-json")), &planned); err != nil {
		t.Fatal(err)
	}
	tfbraid(3, "apply", "-dir", dir, "-base", "main", "-digest", "sha256:"+strings.Repeat("0", 64), "-pr", "o/r#1")
	if got := tfbraid(exitOK, "apply", "-dir", dir, "-base", "main", "-digest", planned.Transaction.PlanDigest, "-pr", "o/r#1", "-actor", "agent:test"); !strings.Contains(got, "is COMMITTED") {
		t.Errorf("apply: %s", got)
	}
	if got := tfbraid(exitOK, "status"); !strings.Contains(got, "| COMMITTED | `o/r#1` | `agent:test` |") {
		t.Errorf("status: %s", got)
	}
	sh("git checkout -q main && git merge -q pr")
	if got := tfbraid(exitOK, "land", "-dir", dir, "-pr", "o/r#1"); !strings.Contains(got, "is LANDED") {
		t.Errorf("land: %s", got)
	}
	if got := tfbraid(exitOK, "status"); !strings.Contains(got, "No transaction holds") {
		t.Errorf("status: %s", got)
	}
	sh(`"$TF" plan -detailed-exitcode >/dev/null`)
	tfbraid(exitError, "recover", "nope")
	sh("git checkout -q pr")

	stdout.Reset()
	if code := run(context.Background(), []string{"plan", "-dir", dir, "-base", "main"}, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code %d\n%s", code, stderr.String())
	}
	// Applied and merged: nothing is left to do.
	if got := stdout.String(); !strings.HasPrefix(got, "### tfbraid plan: ok") || !strings.Contains(got, "No changes to apply.") {
		t.Errorf("stdout = %s", got)
	}
}
