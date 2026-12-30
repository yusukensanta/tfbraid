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

// Which files of Git LFS may stay pointers is said by the base branch, for
// every command that makes a checkout, and never by the change or by the work
// tree (DESIGN.md 13.7, "Filters").
func TestLeaveLFSCommand(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		t.Fatal(err)
	}
	if bin, err = filepath.Abs(bin); err != nil {
		t.Fatal(err)
	}
	plainEnvironment(t)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	const setting = "mkdir -p .tfbraid && echo 'lfs: {leave: [media]}' > .tfbraid/config.yaml\n"
	repo := gitRepository(t, `
printf '.terraform/\nterraform.tfstate*\n' > .gitignore; mkdir media
printf 'version https://git-lfs.github.com/spec/v1\noid sha256:%064d\nsize 1\n' 0 > media/a.mp4
echo 'resource "terraform_data" "a" { input = "0" }' > a.tf
git add -A && git commit -q -m base
'`+bin+`' init >/dev/null && '`+bin+`' apply -auto-approve >/dev/null
git checkout -q -b pr
echo 'resource "terraform_data" "a" { input = "1" }' > a.tf
`+setting+`git add -A && git commit -q -m change`)
	type result struct {
		Result, Error string
		Transaction   struct{ ID string }
	}
	log := "sqlite:" + filepath.Join(t.TempDir(), "log.db")
	var logged string // what the last command wrote to its log
	tfbraid := func(args ...string) result {
		t.Helper()
		var stdout bytes.Buffer
		var stderr lockedBuffer
		defer func() { logged = stderr.String() }()
		run(context.Background(), append(args, "-dir", repo, "-coordinator", log, "-engine", bin, "-base", "main", "-json"), &stdout, &stderr)
		var r result
		if err := json.Unmarshal(stdout.Bytes(), &r); err != nil || r.Result == "error" {
			t.Fatalf("%v: %v\n%s%s", args, err, stdout.String(), stderr.String())
		}
		return r
	}
	plan := []string{"plan", "-head", "pr"}
	apply := []string{"apply", "-head", "pr", "-auto-approve", "-pr", "o/r#1"}
	reconcile := []string{"reconcile", "-dry-run"}
	for _, args := range [][]string{plan, apply, reconcile} {
		if r := tfbraid(args...); r.Result != "unsupported" {
			t.Errorf("%v with the setting in the change only: %+v", args, r)
		}
		// The report names the file by a key only. The log of the run has
		// one line that says what is refused and which file
		// it is: of reconcile as of a plan and an apply.
		if line := "tfbraid: not supported: a file that Git LFS keeps"; strings.Count(logged, line) != 1 || !strings.Contains(logged, `"media/a.mp4"`) {
			t.Errorf("%v: the log does not say once which file is refused:\n%s", args, logged)
		}
	}
	cmd := exec.Command("sh", "-ec", "git checkout -q main\n"+setting+"echo 'resource \"terraform_data\" \"b\" { input = \"1\" }' > b.tf; git add -A && git -c user.name=t -c user.email=t@example.invalid commit -q -m setting")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if r := tfbraid(plan...); r.Result != "ok" {
		t.Errorf("plan: %+v", r)
	}
	applied := tfbraid(apply...)
	if applied.Result != "ok" {
		t.Errorf("apply: %+v", applied)
	}
	// The base branch wants something that is not applied: the repair plans it.
	for _, args := range [][]string{reconcile, {"rollback", applied.Transaction.ID}, {"reconcile", "-apply", "-auto-approve"}} {
		if r := tfbraid(args...); r.Result == "unsupported" {
			t.Errorf("%v: %+v", args, r)
		}
	}
}
