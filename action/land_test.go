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
