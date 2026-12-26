//go:build !windows

package action

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sh runs a script in a directory, with an identity for commits.
func sh(t *testing.T, dir, script string) string {
	t.Helper()
	cmd := exec.Command("bash", "-ec", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// The head of the pull request is fetched before a landing, from the ref that
// GitHub keeps when the branch is gone. The landing goes on, and nothing is
// said, where that is not possible: tfbraid says what it could not check.
func TestRunLandFetchesTheHead(t *testing.T) {
	remote := t.TempDir()
	head := sh(t, remote, `git init -q -b main .
git commit -q --allow-empty -m base
git commit -q --allow-empty -m tip
git checkout -q --detach; git commit -q --allow-empty -m 'the pull request'
git update-ref refs/pull/7/head HEAD; git rev-parse HEAD; git checkout -q main`)
	for name, tt := range map[string]struct {
		clone   string
		pr      string
		fetched bool
	}{
		"the pull request":       {"git clone -q file://" + remote + " .", "o/r#7", true},
		"one without a ref":      {"git clone -q file://" + remote + " .", "o/r#8", false},
		"of another repository":  {"git clone -q file://" + remote + " .", "o/other#7", false},
		"a clone without remote": {"git init -q -b main .", "o/r#7", false},
		"a shallow clone":        {"git clone -q --depth 1 file://" + remote + " .", "o/r#7", false},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, "land")
			dir := t.TempDir()
			sh(t, dir, tt.clone)
			a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_PR"], a.env["INPUT_BASE"] = dir, tt.pr, ""
			out, code := a.run()
			if code != 0 || !strings.HasPrefix(a.read("args"), "land ") {
				t.Fatalf("exit %d, arguments %q\n%s", code, a.read("args"), out)
			}
			if strings.Contains(out, "fatal") || strings.Contains(out, "warning") {
				t.Errorf("the fetch is not quiet:\n%s", out)
			}
			cmd := exec.Command("git", "-C", dir, "cat-file", "-e", head)
			if got := cmd.Run() == nil; got != tt.fetched {
				t.Errorf("the clone has the head: %t, want %t\n%s", got, tt.fetched, out)
			}
		})
	}
}

// The two words of a person reach tfbraid when they are given, and only then.
func TestRunLandPassesTheWordOfAPerson(t *testing.T) {
	for name, tt := range map[string]struct{ set, want string }{
		"none":       {"", ""},
		"unfinished": {"INPUT_UNFINISHED", " -unfinished"},
		"unmerged":   {"INPUT_UNMERGED", " -unmerged"},
	} {
		a := newAction(t, "land")
		a.env["INPUT_BASE"], a.env["INPUT_UNFINISHED"], a.env["INPUT_UNMERGED"] = "", "false", "false"
		if tt.set != "" {
			a.env[tt.set] = "true"
		}
		out, code := a.run()
		args := a.read("args")
		if code != 0 || strings.Count(args, " -un") != strings.Count(tt.want, " -un") || !strings.Contains(args, tt.want) {
			t.Errorf("%s: exit %d, arguments %q\n%s", name, code, args, out)
		}
	}
	data, err := os.ReadFile(filepath.Join("..", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"INPUT_UNFINISHED: ${{ inputs.unfinished }}\n", "INPUT_UNMERGED: ${{ inputs.unmerged }}\n", "\n  unfinished:\n", "\n  unmerged:\n"} {
		if !strings.Contains(string(data), line) {
			t.Errorf("action.yml lacks %q", line)
		}
	}
}

// The checkout of a pull request that is not merged has its head, and would
// pass for merged: the action does not land from it, unless the base branch is
// named.
func TestRunLandRefusesTheCheckoutOfAPullRequest(t *testing.T) {
	const refused = "this is the checkout of a pull request"
	for name, tt := range map[string]struct {
		ref, base string
		// sha is the variable that names what is checked out.
		sha     string
		refused bool
	}{
		"the merge commit of the test":        {"refs/pull/7/merge", "", "GITHUB_SHA", true},
		"the head":                            {"refs/pull/7/merge", "", "PR_HEAD_SHA", true},
		"with the base branch named":          {"refs/pull/7/merge", "main", "GITHUB_SHA", false},
		"another commit is checked out":       {"refs/pull/7/merge", "", "", false},
		"the base branch, as after the merge": {"refs/heads/main", "", "GITHUB_SHA", false},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, "land")
			sh(t, a.dir, "git commit -q --allow-empty -m one")
			a.env["GITHUB_REF"], a.env["INPUT_BASE"], a.env["GITHUB_SHA"] = tt.ref, tt.base, strings.Repeat("1", 40)
			if tt.sha != "" {
				a.env[tt.sha] = sh(t, a.dir, "git rev-parse HEAD")
			}
			out, code := a.run()
			if got := code == 1 && strings.Contains(out, refused) && a.read("args") == ""; got != tt.refused || !tt.refused && code != 0 {
				t.Errorf("refused: %t, exit %d\n%s", got, code, out)
			}
		})
	}
}

// A job that is run again has the checkout of its first run. The landing
// records the pushed branch as it is now, where that contains the checkout.
func TestRunLandAgainRecordsTheBranchOfNow(t *testing.T) {
	remote := t.TempDir()
	sh(t, remote, "git init -q -b main .; git commit -q --allow-empty -m one; git commit -q --allow-empty -m two")
	const named = " -base refs/remotes/origin/main"
	for name, tt := range map[string]struct {
		event, attempt, before string
		want                   bool
		code                   int
	}{
		"run again":                    {"push", "2", "git checkout -q --detach HEAD~1", true, 0},
		"the first run":                {"push", "1", "true", false, 0},
		"another event":                {"workflow_dispatch", "2", "true", false, 0},
		"a history that was rewritten": {"push", "2", "git checkout -q --detach HEAD~1; git commit -q --allow-empty -m aside", false, 1},
		"no remote":                    {"push", "2", "git remote remove origin", false, 0},
		"a shallow clone":              {"push", "2", "git fetch -q --depth 1", false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, "land")
			dir := t.TempDir()
			sh(t, dir, "git clone -q file://"+remote+" .; "+tt.before)
			for k, v := range map[string]string{"INPUT_WORKING_DIRECTORY": dir, "INPUT_BASE": "", "GITHUB_REF": "refs/heads/main", "GITHUB_EVENT_NAME": tt.event, "GITHUB_RUN_ATTEMPT": tt.attempt} {
				a.env[k] = v
			}
			out, code := a.run()
			if got := strings.Contains(a.read("args"), named); code != tt.code || got != tt.want || code != 0 && (!strings.Contains(out, "its history was rewritten") || a.read("args") != "") {
				t.Errorf("exit %d, arguments %q\n%s", code, a.read("args"), out)
			}
		})
	}
}

// A landing that is refused says why it can be, where the step is told not to
// fail for it.
func TestRunSaysWhyALandingIsBlocked(t *testing.T) {
	for command, want := range map[string]string{"land": "blocked: the change is not merged, or its apply is not finished", "apply": "blocked: another transaction is in the way"} {
		a := newAction(t, command)
		a.report(`{"schema_version": "1", "command": "` + command + `", "result": "blocked"}`)
		stub := strings.Replace(fakeTfbraid, `cat "$FAKE/report"`, `cat "$FAKE/report"; exit 3`, 1)
		if err := os.WriteFile(filepath.Join(a.fake, "tfbraid"), []byte(stub), 0o700); err != nil {
			t.Fatal(err)
		}
		a.env["INPUT_FAIL_ON_BLOCKED"] = "false"
		if command == "land" {
			a.env["INPUT_BASE"] = ""
		} else {
			a.env["INPUT_AUTO_APPROVE"] = "true"
		}
		if out, code := a.run(); code != 0 || !strings.Contains(out, want) {
			t.Errorf("%s: exit %d\n%s", command, code, out)
		}
	}
}
