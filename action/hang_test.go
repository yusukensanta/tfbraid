//go:build !windows

package action

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A call to GitHub that never ends must not hold a job for the hours that
// GitHub gives it. Every call of the scripts that comment and approve has a
// limit, which these tests make short, in a copy of the scripts.

// hangingGh stands before the stand-in of the test: a call that has one of the
// lines of the file hangs in its arguments never answers.
// With a file deaf it does not end when it is asked to, either.
const hangingGh = `#!/usr/bin/env bash
while IFS= read -r part; do
  case "$*" in *"$part"*)
    echo "$*" >>"$FAKE/hung"
    echo "$$" >>"$FAKE/hung-pids"
    if [ -e "$FAKE/deaf" ]; then trap '' TERM; fi
    exec sleep 600 ;;
  esac
done <"$FAKE/hangs"
exec "$FAKE/bin/gh-answers" "$@"
`

// hangsAt has gh hang at every call with one of the parts in its arguments,
// and the script of the test run with limits of two seconds.
func (a *action) hangsAt(parts ...string) {
	a.t.Helper()
	if _, err := exec.LookPath("sleep"); err != nil {
		a.t.Skip("sleep is not installed")
	}
	bin := filepath.Join(a.fake, "bin")
	if err := os.Rename(filepath.Join(bin, "gh"), filepath.Join(bin, "gh-answers")); err != nil {
		a.t.Fatal(err)
	}
	for name, content := range map[string]string{filepath.Join(bin, "gh"): hangingGh, filepath.Join(a.fake, "hangs"): strings.Join(parts, "\n") + "\n"} {
		if err := os.WriteFile(name, []byte(content), 0o700); err != nil {
			a.t.Fatal(err)
		}
	}
	scripts := filepath.Join(a.fake, "scripts")
	if err := os.Mkdir(scripts, 0o700); err != nil {
		a.t.Fatal(err)
	}
	files, err := filepath.Glob("*.sh")
	if err != nil || len(files) == 0 {
		a.t.Fatalf("the scripts: %v, %v", files, err)
	}
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			a.t.Fatal(err)
		}
		if file == "github.sh" {
			short := string(text)
			for _, limit := range []string{"\none_call=30\n", "\nall_pages=120\n"} {
				if strings.Count(short, limit) != 1 {
					a.t.Fatalf("github.sh has another limit than %q", limit)
				}
				short = strings.Replace(short, limit, limit[:strings.Index(limit, "=")+1]+"2\n", 1)
			}
			text = []byte(short)
		}
		if err := os.WriteFile(filepath.Join(scripts, file), text, 0o700); err != nil {
			a.t.Fatal(err)
		}
	}
	a.script = filepath.Join(scripts, a.script)
}

// mustEndSoon runs what ask does, and says how it ended: in time, with the
// call that hung ended as well, and without a file of an answer left.
func (a *action) mustEndSoon(ask func() (string, int)) (string, int) {
	a.t.Helper()
	start := time.Now()
	out, code := ask()
	if took := time.Since(start); took > 30*time.Second {
		a.t.Errorf("it took %s", took)
	}
	if a.read("hung") == "" {
		a.t.Errorf("no call hung: the test asks nothing\n%s", out)
	}
	// The call itself is gone, and not only left behind.
	for _, pid := range strings.Fields(a.read("hung-pids")) {
		n, err := strconv.Atoi(pid)
		if err != nil {
			a.t.Fatal(err)
		}
		if err := syscall.Kill(n, 0); err == nil {
			a.t.Errorf("the call that hung still runs, as process %d", n)
			_ = syscall.Kill(n, syscall.SIGKILL)
		}
	}
	for _, pattern := range []string{"tfbraid-github.*", "tfbraid-approval.*"} {
		if left, _ := filepath.Glob(filepath.Join(a.fake, pattern)); left != nil {
			a.t.Errorf("files that were left: %v", left)
		}
	}
	return out, code
}

const notInTime = "GitHub did not answer in time, and the question was ended. Nothing is approved without the answer: "

// An approval depends on every answer that it asks for: a question that
// GitHub does not answer is a refusal, with one error that says so, and
// nothing is approved.
func TestApprovalRefusesWhereGitHubHangs(t *testing.T) {
	for name, part := range map[string]string{
		"at the approvals": "/approvals", "at the pull request": "/pulls/7", "at who pushed": "/activity?",
	} {
		t.Run("after a review, "+name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			g.hangsAt(part)
			out, code := g.mustEndSoon(g.ask)
			if code != 1 || out != "::error title=tfbraid::"+notInTime+"run the plan again, which makes a new run to approve\n" {
				t.Errorf("exit %d\n%s", code, out)
			}
			if output := g.read("output"); strings.Contains(output, "approver=") || strings.Contains(output, "commit=") {
				t.Errorf("outputs: %q", output)
			}
		})
	}
	for name, part := range map[string]string{
		"at the list": asksList, "at the comment": asksComment, "at the runs": asksRuns, "at the artifacts": asksArtifacts,
		"at the plan": asksZip, "at the pull request": asksPull, "at who pushed": asksPushes,
	} {
		t.Run("by a comment, "+name, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			g.hangsAt(part)
			out, code := g.mustEndSoon(g.ask)
			if code != 1 || out != "::error title=tfbraid::"+notInTime+"write a new comment\n" {
				t.Errorf("exit %d\n%s", code, out)
			}
			if output := g.read("output"); strings.Contains(output, "approver=") || strings.Contains(output, "commit=") || strings.Contains(output, "digest=") {
				t.Errorf("outputs: %q", output)
			}
			g.mustLeaveNothing()
		})
	}
}

// A call that does not end when it is asked to is ended all the same.
func TestApprovalEndsACallThatDoesNotListen(t *testing.T) {
	g := newGate(t)
	g.hangsAt("/pulls/7")
	g.write("deaf", "")
	out, code := g.mustEndSoon(g.ask)
	if code != 1 || out != "::error title=tfbraid::"+notInTime+"run the plan again, which makes a new run to approve\n" || g.read("output") != "" {
		t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
	}
}

// Command comment is there to post. Where GitHub does not say which comments
// there are, it writes a new one; where GitHub does not take the comment, the
// step fails and says that it was the time.
func TestCommentEndsWhereGitHubHangs(t *testing.T) {
	t.Run("at the list", func(t *testing.T) {
		t.Parallel()
		a := newComment(t, planReport(approvedCommit), planComment)
		a.comments([3]string{"4711", bot, markerOfPlan + "of an earlier run"})
		a.hangsAt("--paginate")
		out, code := a.mustEndSoon(a.run)
		if code != 0 || !strings.Contains(a.read("gh"), "-X POST repos/o/r/issues/7/comments") || !strings.HasPrefix(a.read("body"), markerOfPlan) {
			t.Errorf("exit %d, calls %s\n%s", code, a.read("gh"), out)
		}
	})
	for name, c := range map[string]struct{ method, want string }{
		"at a new comment":     {"POST", "could not write the comment: GitHub did not answer in time, and the call was ended"},
		"at one that is there": {"PATCH", "could not update the comment: GitHub did not answer in time, and the call was ended"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newComment(t, planReport(approvedCommit), planComment)
			if c.method == "PATCH" {
				a.comments([3]string{"4711", bot, markerOfPlan + "of an earlier run"})
			}
			a.hangsAt("-X " + c.method)
			out, code := a.mustEndSoon(a.run)
			if code != 1 || !strings.Contains(out, "::error title=tfbraid::"+c.want+"\n") || a.read("body") != "" {
				t.Errorf("exit %d\n%s", code, out)
			}
		})
	}
	// The files that the promise of a merge depends on: without the list, the
	// comment does not say that the run merges.
	t.Run("at the files of the pull request", func(t *testing.T) {
		t.Parallel()
		a := newComment(t, planReport(approvedCommit), planComment)
		changes(t, a, file("main.tf", nil))
		a.env["INPUT_ENVIRONMENT"], a.env["INPUT_MERGE_METHOD"] = "tfbraid-apply", "squash"
		a.env["GITHUB_SERVER_URL"], a.env["GITHUB_RUN_ID"] = "https://github.com", "4242"
		a.hangsAt("/files?")
		out, code := a.mustEndSoon(a.run)
		if code != 0 || !strings.Contains(a.read("body"), "**The run will not merge this pull request,**") || !strings.Contains(a.read("output"), "merge-method=\n") {
			t.Errorf("exit %d, outputs %q, the comment:\n%s\n%s", code, a.read("output"), a.read("body"), out)
		}
	})
}

// A run of tfbraid has ended when it comes to the comment, and the comment
// decides nothing: the step ends as tfbraid did, and the log says why there
// is no comment.
func TestRunEndsWhereGitHubHangs(t *testing.T) {
	blocked := `{"schema_version": "1", "command": "apply", "result": "blocked", "head_sha": "` + approvedCommit + `"}`
	for name, c := range map[string]struct {
		part, want string
		posted     bool
	}{
		"at the list":          {"--paginate", "", true},
		"at a new comment":     {"-X POST", "tfbraid: warning: could not write the comment: GitHub did not answer in time, and the call was ended.", false},
		"at one that is there": {"-X PATCH", "tfbraid: warning: could not update the comment: GitHub did not answer in time, and the call was ended.", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAction(t, "apply")
			a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_HEAD"], a.env["INPUT_DIGEST"] = ".", approvedCommit, approvedDigest
			a.report(blocked)
			if err := os.WriteFile(filepath.Join(a.fake, "tfbraid"), []byte(strings.Replace(a.standIn(), `cat "$FAKE/report"`, `cat "$FAKE/report"; exit 3`, 1)), 0o700); err != nil {
				t.Fatal(err)
			}
			if c.part == "-X PATCH" {
				a.comments([3]string{"4711", bot, "<!-- tfbraid:apply:cdb4ee2aea69 -->\nof an earlier run"})
			}
			a.hangsAt(c.part)
			out, code := a.mustEndSoon(a.run)
			if code != 3 || !strings.Contains(out, c.want) || !strings.Contains(a.read("output"), "result=blocked\nexit-code=3\n") {
				t.Errorf("exit %d, outputs %q\n%s", code, a.read("output"), out)
			}
			if posted := strings.HasPrefix(a.read("body"), "<!-- tfbraid:apply:cdb4ee2aea69 -->\n"); posted != c.posted {
				t.Errorf("posted: %t, want %t\n%s", posted, c.posted, out)
			}
		})
	}
}
