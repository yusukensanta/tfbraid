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
		Code        string
		Blocking    bool
		Message     string
		NextActions []struct {
			Action  string
			Command []string
		} `json:"next_actions"`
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

// With -checked, the landing of a rollback of a merged change is refused in a
// clone that does not have the commit of the rollback, and nothing changes in
// the coordinator: such a clone cannot tell whether the base branch has the
// revert. The finding names the fetch of the branch that the report of the
// rollback pushes the commit to. With that branch fetched, the clone can
// tell: the landing is refused while the base branch lacks the revert, and
// done after the squash that merges it.
func TestLandCheckedOfARollbackOfAMergedChange(t *testing.T) {
	s := newLandScene(t)
	change := s.tfbraid(s.dir, exitOK, "apply", "-base", "main", "-auto-approve", "-pr", "o/r#1").Transaction.ID
	s.sh(s.dir, "git checkout -q main && git merge -q pr")
	s.tfbraid(s.dir, exitOK, "land", "-checked", change)
	rolledBack := s.tfbraid(s.dir, exitOK, "rollback", "-base", "main", "-auto-approve", change)
	revert, id := rolledBack.Rollback.RevertCommit, rolledBack.Transaction.ID
	if rolledBack.Result != "ok" || rolledBack.Transaction.Status != "COMMITTED" || len(revert) != 40 {
		t.Fatalf("%s", s.stdout.String())
	}
	held := func(when string) {
		t.Helper()
		if s.tfbraid(s.dir, exitOK, "status"); !strings.Contains(s.stdout.String(), id) {
			t.Errorf("%s the rollback holds nothing: %s", when, s.stdout.String())
		}
		if commit := s.landed(id); commit != "" {
			t.Errorf("%s the rollback has landed, at %s", when, commit)
		}
	}

	// The clone of a landing job: every branch of origin, and the commit of
	// the rollback is on none of them.
	clone := t.TempDir()
	s.sh(clone, "git clone -q file://"+s.dir+" . && \"$TF\" init >/dev/null")
	land := []string{"land", "-checked", "-base", "refs/remotes/origin/main", "-skip-outputs", id}
	got := s.tfbraid(clone, 3, land...)
	branch := "tfbraid-rollback-" + change
	if got.Result != "blocked" || got.Transaction.Status != "COMMITTED" || len(got.Findings) != 1 || got.Findings[0].Code != "NOT_MERGED" || !got.Findings[0].Blocking ||
		!strings.Contains(got.Findings[0].Message, "could not be checked") || !strings.Contains(got.Findings[0].Message, "Nothing was landed") || !strings.Contains(got.Findings[0].Message, "-unmerged") {
		t.Fatalf("-checked without the commit of the rollback: %s", s.stdout.String())
	}
	next := got.Findings[0].NextActions
	fetch := []string{"git", "fetch", "origin", "+refs/heads/" + branch + ":refs/remotes/origin/" + branch}
	if len(next) != 3 || next[0].Action != "fetch" || strings.Join(next[0].Command, " ") != strings.Join(fetch, " ") || next[1].Action != "retry" || next[2].Action != "ask_human" || next[2].Command != nil {
		t.Errorf("next actions %+v", next)
	}
	held("after the refusal")
	// Both words together land nothing either.
	s.stdout.Reset()
	if code := run(context.Background(), append(land, "-unmerged", "-json", "-dir", clone, "-coordinator", s.log), &s.stdout, &s.stderr); code != 1 || !strings.Contains(s.stdout.String(), "-checked and -unmerged") {
		t.Errorf("-checked with -unmerged: exit code %d\n%s", code, s.stdout.String())
	}
	held("after both words")

	// The commit is pushed to the branch that the report names, as the step
	// of the example does, and the clone fetches it as the finding says.
	// Now it can tell, and the base branch does not have the revert.
	s.sh(s.dir, "git push -q . "+revert+":refs/heads/"+branch)
	s.sh(clone, strings.Join(fetch, " ")+" 2>/dev/null")
	got = s.tfbraid(clone, 3, land...)
	if got.Result != "blocked" || len(got.Findings) != 1 || got.Findings[0].Code != "NOT_MERGED" || !got.Findings[0].Blocking ||
		strings.Contains(got.Findings[0].Message, "could not be checked") || !strings.Contains(got.Findings[0].Message, "does not have the change") {
		t.Errorf("-checked with the branch fetched, before the merge: %s", s.stdout.String())
	}
	held("before the merge")

	// The pull request of that branch is squashed, and a later commit follows.
	s.sh(s.dir, "git merge -q --squash "+branch+" && git commit -q -m 'the revert, squashed' && git commit -q --allow-empty -m later")
	merged := s.sh(s.dir, "git rev-parse main")
	s.sh(clone, "git fetch -q origin")
	got = s.tfbraid(clone, exitOK, land...)
	if got.Result != "ok" || got.Transaction.Status != "LANDED" || len(got.Findings) != 0 {
		t.Errorf("-checked after the merge: %s", s.stdout.String())
	}
	if commit := s.landed(id); commit != merged {
		t.Errorf("the landing recorded %q, want the base branch with the revert, %s", commit, merged)
	}
}

// -checked changes nothing for a landing that the clone can check: a change
// whose merge is there lands, and so does a rollback that applied the base
// branch as it is; in a clone of the base branch alone that one lands with a
// note about the change that it undid. And it refuses the
// landing of an ordinary change, too, where the clone lacks its commit, as
// after a squash whose branch is gone.
func TestLandCheckedOfWhatCanBeChecked(t *testing.T) {
	s := newLandScene(t)
	change := s.tfbraid(s.dir, exitOK, "apply", "-base", "main", "-auto-approve", "-pr", "o/r#1").Transaction.ID
	s.sh(s.dir, "git checkout -q main && git merge -q --squash pr && git commit -q -m squashed")
	without := t.TempDir()
	s.sh(without, "git clone -q --single-branch --branch main file://"+s.dir+" . && \"$TF\" init >/dev/null")
	got := s.tfbraid(without, 3, "land", "-checked", "-skip-outputs", change)
	if got.Result != "blocked" || got.Transaction.Status != "COMMITTED" || len(got.Findings) != 1 || got.Findings[0].Code != "NOT_MERGED" || !got.Findings[0].Blocking ||
		!strings.Contains(got.Findings[0].Message, "could not be checked") || strings.Contains(got.Findings[0].Message, "It is a rollback") {
		t.Errorf("-checked without the commit of the change: %s", s.stdout.String())
	}
	if commit := s.landed(change); commit != "" {
		t.Errorf("the change has landed, at %s", commit)
	}
	// Where everything is there, the landing is what it is without the option.
	got = s.tfbraid(s.dir, exitOK, "land", "-checked", change)
	if got.Result != "ok" || got.Transaction.Status != "LANDED" || len(got.Findings) != 0 {
		t.Errorf("-checked with the merge: %s", s.stdout.String())
	}

	// A second change is applied and not merged, and rolled back.
	s.sh(s.dir, `git checkout -q -b second
echo 'resource "terraform_data" "m" { input = "more" }' > m.tf
git add -A && git commit -q -m second`)
	second := s.tfbraid(s.dir, exitOK, "apply", "-base", "main", "-auto-approve", "-pr", "o/r#2").Transaction.ID
	s.sh(s.dir, "git checkout -q main")
	rolledBack := s.tfbraid(s.dir, exitOK, "rollback", "-base", "main", "-auto-approve", second)
	if rolledBack.Result != "ok" || rolledBack.Transaction.Status != "COMMITTED" || rolledBack.Rollback.RevertCommit != "" {
		t.Fatalf("%s", s.stdout.String())
	}
	// The clone has the base branch alone, and not the commits of the change
	// that was undone, and its origin does not give them: whether the base
	// branch got that change since cannot be told. The rollback lands, and
	// the report says what was not checked, as a note, in its JSON and in
	// its markdown.
	s.sh(without, "git fetch -q origin && git remote set-url origin file://"+filepath.Join(t.TempDir(), "gone"))
	file := filepath.Join(t.TempDir(), "land.md")
	got = s.tfbraid(without, exitOK, "land", "-checked", "-base", "refs/remotes/origin/main", "-skip-outputs", "-markdown", file, rolledBack.Transaction.ID)
	if got.Result != "ok" || got.Transaction.Status != "LANDED" || len(got.Findings) != 1 || got.Findings[0].Code != "NOT_MERGED" || got.Findings[0].Blocking ||
		!strings.Contains(got.Findings[0].Message, "rollback of transaction "+second) ||
		!strings.Contains(got.Findings[0].Message, "could not be checked: this clone does not have the commits of that change") ||
		!strings.Contains(got.Findings[0].Message, "origin did not give commit") {
		t.Errorf("-checked for a rollback that applied the base branch, in a clone without the change: %s", s.stdout.String())
	}
	if text, err := os.ReadFile(file); err != nil || !strings.Contains(string(text), "**Note: NOT_MERGED.**") || !strings.Contains(string(text), "does not have the commits of that change") {
		t.Errorf("the markdown of the landing: %v\n%s", err, text)
	}
	// In a clone that has those commits, the answer is plain, and there is
	// nothing to say: the base branch does not have the change.
	s.sh(s.dir, "git checkout -q second")
	third := s.tfbraid(s.dir, exitOK, "apply", "-base", "main", "-auto-approve", "-pr", "o/r#2").Transaction.ID
	s.sh(s.dir, "git checkout -q main")
	again := s.tfbraid(s.dir, exitOK, "rollback", "-base", "main", "-auto-approve", third)
	got = s.tfbraid(s.dir, exitOK, "land", "-checked", "-base", "main", "-skip-outputs", again.Transaction.ID)
	if got.Result != "ok" || got.Transaction.Status != "LANDED" || len(got.Findings) != 0 {
		t.Errorf("-checked for a rollback that applied the base branch: %s", s.stdout.String())
	}
}

// A change is applied and rolled back, and its pull request is merged all the
// same, with a squash, and its branch deleted (issue 261). The clone of the
// landing has the base branch and no commit of the change. With -checked the
// head of the change is fetched from origin by its ID, which a server gives
// while a ref has it, as GitHub does under refs/pull/N/head. The base branch
// has what the rollback undid: nothing lands.
func TestLandCheckedOfARollbackWhoseChangeWasSquashedSince(t *testing.T) {
	s := newLandScene(t)
	change := s.tfbraid(s.dir, exitOK, "apply", "-base", "main", "-auto-approve", "-pr", "o/r#1").Transaction.ID
	s.sh(s.dir, "git checkout -q main")
	rolledBack := s.tfbraid(s.dir, exitOK, "rollback", "-base", "main", "-auto-approve", change)
	if rolledBack.Result != "ok" || rolledBack.Transaction.Status != "COMMITTED" || rolledBack.Rollback.RevertCommit != "" {
		t.Fatalf("%s", s.stdout.String())
	}
	head := s.sh(s.dir, "git rev-parse pr")
	s.sh(s.dir, "git merge -q --squash pr && git commit -q -m squashed && git update-ref refs/pull/1/head pr && git branch -q -D pr")
	clone := t.TempDir()
	s.sh(clone, "git clone -q file://"+s.dir+" . && \"$TF\" init >/dev/null")
	if out := s.sh(clone, "git cat-file -e "+strings.TrimSpace(head)+"^{commit} 2>/dev/null || echo missing"); strings.TrimSpace(out) != "missing" {
		t.Fatalf("the clone has the head of the change: %s", out)
	}
	got := s.tfbraid(clone, 3, "land", "-checked", "-base", "refs/remotes/origin/main", "-skip-outputs", rolledBack.Transaction.ID)
	if got.Result != "blocked" || got.Transaction.Status != "COMMITTED" || len(got.Findings) != 1 || got.Findings[0].Code != "NOT_MERGED" || !got.Findings[0].Blocking ||
		!strings.Contains(got.Findings[0].Message, "rollback of transaction "+change) || !strings.Contains(got.Findings[0].Message, "it was merged since") {
		t.Errorf("-checked after a squash whose branch is gone: %s", s.stdout.String())
	}
	if commit := s.landed(rolledBack.Transaction.ID); commit != "" {
		t.Errorf("the rollback has landed, at %s", commit)
	}
	// The change is taken out of the base branch again, and the rollback lands.
	s.sh(s.dir, "git revert --no-edit HEAD >/dev/null")
	s.sh(clone, "git fetch -q origin")
	got = s.tfbraid(clone, exitOK, "land", "-checked", "-base", "refs/remotes/origin/main", "-skip-outputs", rolledBack.Transaction.ID)
	if got.Result != "ok" || got.Transaction.Status != "LANDED" || len(got.Findings) != 0 {
		t.Errorf("-checked after the change was taken out again: %s", s.stdout.String())
	}
}
