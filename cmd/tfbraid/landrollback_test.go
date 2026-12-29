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

// landScene is a repository with a root module whose base branch is applied,
// a change on the branch pr, and a coordinator, for the landing of a rollback
// with the command. It needs a real engine, which TFBRAID_TEST_ENGINE names.
type landScene struct {
	t        *testing.T
	dir, log string
	stdout   bytes.Buffer
	stderr   lockedBuffer
}

type landResult struct {
	Result      string
	Transaction struct{ ID, Kind, Status string }
	Findings    []struct {
		Code     string
		Blocking bool
		Message  string
	}
	Rollback struct {
		RevertCommit string `json:"revert_commit"`
	}
}

func newLandScene(t *testing.T) *landScene {
	t.Helper()
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	s := &landScene{t: t, dir: t.TempDir(), log: "sqlite:" + filepath.Join(t.TempDir(), "log.db")}
	plainEnvironment(t)
	t.Setenv("TFBRAID_ENGINE", bin)
	t.Setenv("TF", bin)
	for name, value := range map[string]string{
		"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_SYSTEM": "/dev/null", "GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.invalid",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.invalid",
	} {
		t.Setenv(name, value)
	}
	s.sh(s.dir, `git init -q -b main
printf '.terraform/\nterraform.tfstate*\n' > .gitignore
echo 'resource "terraform_data" "a" { input = "0" }' > main.tf
git add -A && git commit -q -m base
"$TF" init >/dev/null && "$TF" apply -auto-approve >/dev/null
git checkout -q -b pr
echo 'resource "terraform_data" "a" { input = "1" }' > main.tf
echo 'resource "terraform_data" "n" { input = "new" }' > n.tf
git add -A && git commit -q -m change`)
	return s
}

func (s *landScene) sh(dir, script string) string {
	s.t.Helper()
	cmd := exec.Command("sh", "-ec", script)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("%v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// tfbraid runs the command in dir with -json, and returns its report.
func (s *landScene) tfbraid(dir string, wantCode int, args ...string) (r landResult) {
	s.t.Helper()
	s.stdout.Reset()
	s.stderr.Reset()
	if code := run(context.Background(), append(args, "-json", "-dir", dir, "-coordinator", s.log), &s.stdout, &s.stderr); code != wantCode {
		s.t.Fatalf("%v: exit code %d, want %d\n%s%s", args, code, wantCode, s.stdout.String(), s.stderr.String())
	}
	if err := json.Unmarshal(s.stdout.Bytes(), &r); err != nil {
		s.t.Fatalf("%v\n%s", err, s.stdout.String())
	}
	return r
}

// landed is the commit that the registry has for the landing of a transaction.
func (s *landScene) landed(id string) string {
	s.t.Helper()
	var doc struct {
		Transactions []struct {
			Transaction struct {
				LandedSHA string `json:"landed_sha"`
			}
		}
	}
	s.stdout.Reset()
	if code := run(context.Background(), []string{"show", id, "-json", "-dir", s.dir, "-coordinator", s.log}, &s.stdout, &s.stderr); code != exitOK {
		s.t.Fatalf("show: exit code %d\n%s%s", code, s.stdout.String(), s.stderr.String())
	}
	if err := json.Unmarshal(s.stdout.Bytes(), &doc); err != nil {
		s.t.Fatalf("%v\n%s", err, s.stdout.String())
	}
	if len(doc.Transactions) != 1 {
		s.t.Fatalf("show: %s", s.stdout.String())
	}
	return doc.Transactions[0].Transaction.LandedSHA
}

// A change that was applied and never merged is rolled back: the rollback
// applied the base branch as it is, so there is no commit to merge, and it
// lands in a checkout of the base branch without -unmerged or -unfinished.
// The landing records the commit of the base branch that it was given.
func TestLandOfARollbackOfAChangeThatWasNotMerged(t *testing.T) {
	s := newLandScene(t)
	change := s.tfbraid(s.dir, exitOK, "apply", "-base", "main", "-auto-approve", "-pr", "o/r#1").Transaction.ID
	s.sh(s.dir, "git checkout -q main")
	base := s.sh(s.dir, "git rev-parse main")
	rolledBack := s.tfbraid(s.dir, exitOK, "rollback", "-base", "main", "-auto-approve", change)
	if rolledBack.Result != "ok" || rolledBack.Transaction.Kind != "rollback" || rolledBack.Transaction.Status != "COMMITTED" {
		t.Fatalf("%s", s.stdout.String())
	}
	// A clone of the base branch alone, as a job has it that never saw the
	// branch of the change.
	clone := t.TempDir()
	s.sh(clone, "git clone -q --single-branch --branch main file://"+s.dir+" . && \"$TF\" init >/dev/null")
	got := s.tfbraid(clone, exitOK, "land", "-base", "refs/remotes/origin/main", "-skip-outputs", rolledBack.Transaction.ID)
	if got.Result != "ok" || got.Transaction.Status != "LANDED" || len(got.Findings) != 0 {
		t.Errorf("land: %s", s.stdout.String())
	}
	if commit := s.landed(rolledBack.Transaction.ID); commit != base {
		t.Errorf("the landing recorded %q, want the base branch, %s", commit, base)
	}
	// Nothing holds a reservation any more: not the rollback, and not the
	// change that it undid.
	if s.tfbraid(s.dir, exitOK, "status"); strings.Contains(s.stdout.String(), rolledBack.Transaction.ID) || strings.Contains(s.stdout.String(), change) {
		t.Errorf("after the landing something is held: %s", s.stdout.String())
	}
}

// A change that was merged and landed is rolled back: the rollback applied a
// commit that is the base branch without the change, and it lands only when
// the base branch has that: with the commit itself, or with a commit of the
// same content, as a pull request that is squashed makes it. Before, the
// landing is refused, and no option that the action passes changes that.
func TestLandOfARollbackOfAMergedChange(t *testing.T) {
	s := newLandScene(t)
	change := s.tfbraid(s.dir, exitOK, "apply", "-base", "main", "-auto-approve", "-pr", "o/r#1").Transaction.ID
	s.sh(s.dir, "git checkout -q main && git merge -q pr")
	s.tfbraid(s.dir, exitOK, "land", change)
	rolledBack := s.tfbraid(s.dir, exitOK, "rollback", "-base", "main", "-auto-approve", change)
	revert, id := rolledBack.Rollback.RevertCommit, rolledBack.Transaction.ID
	if rolledBack.Result != "ok" || rolledBack.Transaction.Status != "COMMITTED" || len(revert) != 40 {
		t.Fatalf("%s", s.stdout.String())
	}

	// Not merged: refused, with the base branch named in both forms.
	for _, args := range [][]string{{"land", id}, {"land", "-base", "main", id}, {"land", "-base", "main", "-skip-outputs", id}} {
		got := s.tfbraid(s.dir, 3, args...)
		if got.Result != "blocked" || got.Transaction.Status != "COMMITTED" || len(got.Findings) != 1 || got.Findings[0].Code != "NOT_MERGED" || !got.Findings[0].Blocking {
			t.Errorf("%v before the merge: %s", args, s.stdout.String())
		}
	}

	// A clone that does not have the commit of the rollback cannot tell: the
	// landing is not refused there, and the report says that nothing was
	// checked. So it is tried in a copy of the coordinator.
	s.sh(s.dir, "git branch tfbraid-rollback "+revert)
	without := t.TempDir()
	s.sh(without, "git clone -q --single-branch --branch main file://"+s.dir+" . && \"$TF\" init >/dev/null")
	kept := s.log
	s.log = "sqlite:" + filepath.Join(t.TempDir(), "copy.db")
	s.sh(s.dir, "cp '"+strings.TrimPrefix(kept, "sqlite:")+"' '"+strings.TrimPrefix(s.log, "sqlite:")+"'")
	unchecked := s.tfbraid(without, exitOK, "land", "-base", "refs/remotes/origin/main", "-skip-outputs", id)
	if unchecked.Transaction.Status != "LANDED" || len(unchecked.Findings) != 1 || unchecked.Findings[0].Code != "NOT_MERGED" || unchecked.Findings[0].Blocking ||
		!strings.Contains(unchecked.Findings[0].Message, "could not be checked") {
		t.Errorf("a clone without the commit of the rollback: %s", s.stdout.String())
	}
	s.log = kept

	// A clone with every branch has the commit, as after fetch-depth: 0
	// where the commit was pushed to a branch, and refuses.
	with := t.TempDir()
	s.sh(with, "git clone -q file://"+s.dir+" . && \"$TF\" init >/dev/null")
	if got := s.tfbraid(with, 3, "land", "-base", "refs/remotes/origin/main", "-skip-outputs", id); got.Result != "blocked" || got.Findings[0].Code != "NOT_MERGED" || !got.Findings[0].Blocking {
		t.Errorf("a clone with the commit, before the merge: %s", s.stdout.String())
	}

	// The revert is merged as a squash, and a later commit follows it.
	s.sh(s.dir, "git merge -q --squash "+revert+" && git commit -q -m 'the revert, squashed' && git commit -q --allow-empty -m later")
	merged := s.sh(s.dir, "git rev-parse main")
	s.sh(with, "git fetch -q origin")
	got := s.tfbraid(with, exitOK, "land", "-base", "refs/remotes/origin/main", "-skip-outputs", id)
	if got.Result != "ok" || got.Transaction.Status != "LANDED" || len(got.Findings) != 0 {
		t.Errorf("land after the merge: %s", s.stdout.String())
	}
	if commit := s.landed(id); commit != merged {
		t.Errorf("the landing recorded %q, want the base branch with the revert, %s", commit, merged)
	}
}
