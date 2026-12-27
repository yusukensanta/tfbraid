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

// TestRollbackCommand goes the whole way of a rollback with the command: a
// change is applied, merged, and landed; rolled back with an approved plan;
// and the rollback is rolled back in turn. It needs a real engine, which
// TFBRAID_TEST_ENGINE names.
func TestRollbackCommand(t *testing.T) {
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
echo 'resource "terraform_data" "n" { input = "new" }' > n.tf
git add -A && git commit -q -m change`)
	plainEnvironment(t)
	t.Setenv("TFBRAID_ENGINE", bin)
	// No identity is configured: the commit of the rollback needs none.
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	log := "sqlite:" + filepath.Join(t.TempDir(), "log.db")
	var stdout bytes.Buffer
	var stderr lockedBuffer
	tfbraid := func(wantCode int, args ...string) string {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		if code := run(context.Background(), append(args, "-dir", dir, "-coordinator", log), &stdout, &stderr); code != wantCode {
			t.Fatalf("%v: exit code %d\n%s%s", args, code, stdout.String(), stderr.String())
		}
		return stdout.String()
	}
	type result struct {
		Result      string
		Transaction struct {
			ID, Kind, Status string
			PlanDigest       string `json:"plan_digest"`
		}
		Writes   []struct{ Address, Action string }
		Findings []struct {
			Code      string
			Blocking  bool
			Addresses []string
		}
		Rollback struct {
			Reverts      string
			RevertCommit string `json:"revert_commit"`
			Compared     bool
			Restored     int
			Differing    int
		}
	}
	parse := func(doc string) (r result) {
		t.Helper()
		if err := json.Unmarshal([]byte(doc), &r); err != nil {
			t.Fatalf("%v\n%s", err, doc)
		}
		return r
	}
	change := parse(tfbraid(exitOK, "apply", "-base", "main", "-auto-approve", "-pr", "o/r#1", "-json")).Transaction.ID
	sh("git checkout -q main && git merge -q pr")
	tfbraid(exitOK, "land", change)

	// Without approval the rollback is planned and shown.
	planned := parse(tfbraid(3, "rollback", change, "-json"))
	if planned.Result != "blocked" || planned.Findings[0].Code != "PLAN_CHANGED" || len(planned.Writes) != 2 ||
		planned.Rollback.Reverts != change || len(planned.Rollback.RevertCommit) != 40 || planned.Transaction.Kind != "rollback" {
		t.Fatalf("%s", stdout.String())
	}
	if got := tfbraid(exitOK, "status"); !strings.Contains(got, "No transaction holds") {
		t.Errorf("a rollback that was only planned holds something: %s", got)
	}
	comment := filepath.Join(t.TempDir(), "comment.md")
	rolledBack := parse(tfbraid(exitOK, "rollback", "-digest", planned.Transaction.PlanDigest, "-actor", "agent:test", "-markdown", comment, "-json", change))
	if rolledBack.Result != "ok" || rolledBack.Transaction.Status != "COMMITTED" || rolledBack.Rollback.RevertCommit != planned.Rollback.RevertCommit {
		t.Fatalf("%s", stdout.String())
	}
	md, err := os.ReadFile(comment)
	if got := string(md); err != nil || !strings.Contains(got, "### tfbraid rollback: ok") || !strings.Contains(got, "is `COMMITTED`") ||
		!strings.Contains(got, "| delete | `terraform_data.n` |") ||
		!strings.Contains(got, "Rollback of transaction `"+change+"` of `o/r#1`. Of the 2 resources that it wrote, 2 are in the state as they were before it") ||
		!strings.Contains(got, "**Note: CONFIG_DRIFT.**") || !strings.Contains(got, "What can be done: repair config.") {
		t.Errorf("comment: %v\n%s", err, got)
	}
	if !strings.Contains(stderr.String(), "the base branch without the change of transaction "+change+" is commit "+planned.Rollback.RevertCommit) {
		t.Errorf("stderr = %s", stderr.String())
	}
	if held := tfbraid(exitOK, "status"); !strings.Contains(held, "| `"+rolledBack.Transaction.ID+"` | `COMMITTED` |") || !strings.Contains(held, "`agent:test`") {
		t.Errorf("status: %s", held)
	}

	// The base branch gets the commit that the report named, and the rollback
	// lands like an apply.
	sh("git merge -q --ff-only " + planned.Rollback.RevertCommit)
	if got := tfbraid(exitOK, "land", rolledBack.Transaction.ID); !strings.Contains(got, "is `LANDED`") {
		t.Errorf("land: %s", got)
	}
	sh(`"$TF" plan -detailed-exitcode >/dev/null; test ! -e n.tf`)

	// Rolled back in turn. It deleted a resource, and that comes back as
	// another object: only with consent, and the report says so.
	if got := tfbraid(3, "rollback", rolledBack.Transaction.ID, "-auto-approve"); !strings.Contains(got, "**Blocked: NOT_REVERSIBLE.**") ||
		!strings.Contains(got, "- `terraform_data.n`") || !strings.Contains(got, "-accept-loss") {
		t.Errorf("rollback: %s", got)
	}
	tfbraid(exitError, "rollback", rolledBack.Transaction.ID, "-auto-approve", "-accept-loss", "terraform_data.m")
	if !strings.Contains(stderr.String(), "-accept-loss terraform_data.m") {
		t.Errorf("stderr = %s", stderr.String())
	}
	again := parse(tfbraid(exitOK, "rollback", "-json", rolledBack.Transaction.ID, "-auto-approve", "-accept-loss", "terraform_data.n"))
	last := again.Findings[0]
	if again.Result != "ok" || !again.Rollback.Compared || again.Rollback.Restored != 1 || again.Rollback.Differing != 1 ||
		last.Code != "NOT_RESTORED" || last.Blocking || strings.Join(last.Addresses, " ") != "terraform_data.n" {
		t.Errorf("%s", stdout.String())
	}
	tfbraid(exitError, "rollback", "nope")
}
