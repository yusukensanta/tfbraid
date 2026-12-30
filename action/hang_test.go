//go:build !windows

package action

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// A call to GitHub that never ends must not hold a job for the hours that
// GitHub gives it. Every call of the scripts that comment and approve has a
// limit, which these tests make short, in a copy of the scripts.

// hangingGh stands before the stand-in of the test: a call that has one of the
// lines of the file hangs in its arguments never answers.
// With a file deaf it does not end when it is asked to, either.
//
// With a file holds, it has started a program that goes on after it and has
// what gh writes to: gh is ended, and that program is not. With a file leaves,
// gh answers and ends, and leaves such a program behind. With a file
// answers-first, it answers and then hangs, as a list does that has given
// some of its pages.
const hangingGh = `#!/usr/bin/env bash
while IFS= read -r part; do
  case "$*" in *"$part"*)
    echo "$*" >>"$FAKE/hung"
    if [ -e "$FAKE/leaves" ]; then
      sleep 600 &
      echo "$!" >>"$FAKE/left-pids"
      exec "$FAKE/bin/gh-answers" "$@"
    fi
    echo "$$" >>"$FAKE/hung-pids"
    if [ -e "$FAKE/answers-first" ]; then "$FAKE/bin/gh-answers" "$@"; fi
    if [ -e "$FAKE/holds" ]; then
      sleep 600 &
      echo "$!" >>"$FAKE/left-pids"
      wait
    fi
    if [ -e "$FAKE/deaf" ]; then trap '' TERM; fi
    exec sleep 600 ;;
  esac
done <"$FAKE/hangs"
exec "$FAKE/bin/gh-answers" "$@"
`

// leftBehind says that the program that gh started was there and still runs:
// the script ended the call, and waited for nothing that held its answer. The
// scripts end gh alone, so the test ends that program, by its ID.
func (a *action) leftBehind() {
	a.t.Helper()
	pids := strings.Fields(a.read("left-pids"))
	if len(pids) == 0 {
		a.t.Error("gh started no program: the test shows nothing")
	}
	for _, pid := range pids {
		n, err := strconv.Atoi(pid)
		if err != nil {
			a.t.Fatal(err)
		}
		if err := syscall.Kill(n, 0); err != nil {
			a.t.Errorf("the program that gh started, process %d, does not run any more: %v", n, err)
		}
	}
}

// endsWhatWasLeft ends the programs that the stand-in of gh started, when the
// test is over, each by its ID.
func (a *action) endsWhatWasLeft() {
	a.t.Cleanup(func() {
		data, _ := os.ReadFile(filepath.Join(a.fake, "left-pids"))
		for _, pid := range strings.Fields(string(data)) {
			if n, err := strconv.Atoi(pid); err == nil && n > 1 {
				_ = syscall.Kill(n, syscall.SIGKILL)
			}
		}
	})
}

// notedHead stands before head, which reads an answer that has a bound: it
// notes which process it is.
const notedHead = `#!/usr/bin/env bash
echo "$$" >>"$FAKE/reader-pids"
exec "REAL" "$@"
`

// readersAreEnded says that no process that read an answer for the script
// still runs: a reader that waits for a program which holds the answer is
// ended by the script when the time of the call is over, and not left behind.
// With must, the script has started such a reader.
func (a *action) readersAreEnded(must bool) {
	a.t.Helper()
	pids := strings.Fields(a.read("reader-pids"))
	if must && len(pids) == 0 {
		a.t.Error("no answer was read up to a bound: the test shows nothing")
	}
	for _, pid := range pids {
		n, err := strconv.Atoi(pid)
		if err != nil {
			a.t.Fatal(err)
		}
		if err := syscall.Kill(n, 0); err == nil {
			a.t.Errorf("the process %d that read an answer still runs", n)
			_ = syscall.Kill(n, syscall.SIGKILL)
		}
	}
}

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
	a.endsWhatWasLeft()
	head, err := exec.LookPath("head")
	if err != nil {
		a.t.Skip("head is not installed")
	}
	if err := os.WriteFile(filepath.Join(bin, "head"), []byte(strings.Replace(notedHead, "REAL", head, 1)), 0o700); err != nil {
		a.t.Fatal(err)
	}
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
	// A call that hangs, and one that has started a program which holds what gh
	// wrote to: the script ends gh, and must not wait for the other.
	for _, holds := range []bool{false, true} {
		how := map[bool]string{false: "", true: ", with a program that holds the answer"}[holds]
		for name, part := range map[string]string{
			"at the approvals": "/approvals", "at the pull request": "/pulls/7", "at who pushed": "/activity?",
		} {
			t.Run("after a review, "+name+how, func(t *testing.T) {
				t.Parallel()
				g := newGate(t)
				g.hangsAt(part)
				if holds {
					g.write("holds", "")
				}
				out, code := g.mustEndSoon(g.ask)
				if code != 1 || out != "::error title=tfbraid::"+notInTime+"run the plan again, which makes a new run to approve\n" {
					t.Errorf("exit %d\n%s", code, out)
				}
				if output := g.read("output"); output != "refusal=timeout\n" {
					t.Errorf("outputs: %q", output)
				}
				if holds {
					g.leftBehind()
				}
				// Who pushed is read up to a bound, by a process of its own.
				g.readersAreEnded(part == "/activity?")
			})
		}
		for name, part := range map[string]string{
			"at the list": asksList, "at the comment": asksComment, "at the runs": asksRuns, "at the artifacts": asksArtifacts,
			"at the plan": asksZip, "at the pull request": asksPull, "at who pushed": asksPushes,
		} {
			t.Run("by a comment, "+name+how, func(t *testing.T) {
				t.Parallel()
				g := newCommentGate(t)
				g.hangsAt(part)
				if holds {
					g.write("holds", "")
				}
				out, code := g.mustEndSoon(g.ask)
				if code != 1 || out != "::error title=tfbraid::"+notInTime+"write a new comment\n" {
					t.Errorf("exit %d\n%s", code, out)
				}
				if output := g.read("output"); output != "refusal=timeout\n" {
					t.Errorf("outputs: %q", output)
				}
				g.mustLeaveNothing()
				if holds {
					g.leftBehind()
				}
				g.readersAreEnded(part == asksZip || part == asksPushes)
			})
		}
	}
}

// gh answers and ends, and a program that it started goes on and holds what
// gh wrote to. An answer that went to a file is whole, and the approval goes
// on. An answer that is read up to a bound comes through a pipe, which that
// program keeps open: nobody can tell that it is whole, so it is a refusal
// when the time of the call is over, and not a step that waits for the program.
func TestApprovalDoesNotWaitForWhatGhLeft(t *testing.T) {
	for name, c := range map[string]struct {
		part   string
		passes bool
	}{
		"at the approvals": {"/approvals", true}, "at the pull request": {"/pulls/7", true}, "at who pushed": {"/activity?", false},
	} {
		t.Run("after a review, "+name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			g.hangsAt(c.part)
			g.write("leaves", "")
			out, code := g.mustEndSoon(g.ask)
			want, outputs := "tfbraid: reviewer approved commit "+approvedCommit+" for pull request 7\n", "approver=reviewer\ncommit="+approvedCommit+"\n"
			if !c.passes {
				want, outputs = "::error title=tfbraid::"+notInTime+"run the plan again, which makes a new run to approve\n", "refusal=timeout\n"
			}
			if passed := code == 0; passed != c.passes || out != want || g.read("output") != outputs {
				t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
			}
			g.leftBehind()
			g.readersAreEnded(c.part == "/activity?")
		})
	}
	for name, c := range map[string]struct {
		part   string
		passes bool
	}{
		"at the list": {asksList, true}, "at the comment": {asksComment, true}, "at the runs": {asksRuns, true}, "at the artifacts": {asksArtifacts, true},
		"at the plan": {asksZip, false}, "at the pull request": {asksPull, true}, "at who pushed": {asksPushes, false},
	} {
		t.Run("by a comment, "+name, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			g.hangsAt(c.part)
			g.write("leaves", "")
			out, code := g.mustEndSoon(g.ask)
			want, outputs := "tfbraid: reviewer approved commit "+approvedCommit+" for pull request 7\n", "approver=reviewer\ncommit="+approvedCommit+"\ndigest="+approvedDigest+"\n"
			if !c.passes {
				want, outputs = "::error title=tfbraid::"+notInTime+"write a new comment\n", "refusal=timeout\n"
			}
			if passed := code == 0; passed != c.passes || out != want || g.read("output") != outputs {
				t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
			}
			g.mustLeaveNothing()
			g.leftBehind()
			g.readersAreEnded(c.part == asksZip || c.part == asksPushes)
		})
	}
}

// A call that does not end when it is asked to is ended all the same.
func TestApprovalEndsACallThatDoesNotListen(t *testing.T) {
	g := newGate(t)
	g.hangsAt("/pulls/7")
	g.write("deaf", "")
	out, code := g.mustEndSoon(g.ask)
	if code != 1 || out != "::error title=tfbraid::"+notInTime+"run the plan again, which makes a new run to approve\n" || g.read("output") != "refusal=timeout\n" {
		t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
	}
}

// notesTheLog stands before gh and before head: it notes that it was started,
// and whether it has the log of the step, which the script keeps under the
// number 9. A head that writes to no file is not the reader of an answer: the
// script waits for that one, in a row of programs, and it may have the log.
const notesTheLog = `#!/usr/bin/env bash
[ NAME != head ] || [ -f /dev/stdout ] || exec "REAL" "$@"
echo NAME >>"$FAKE/started"
if { : >&9; } 2>/dev/null; then echo NAME >>"$FAKE/has-the-log"; fi
exec "REAL" "$@"
`

// The script keeps the log of its step under a number of its own, and starts
// neither gh nor the reader of an answer with it. A program that gh leaves
// behind would hold the log, and the runner waits for a step until its log is
// closed: the step would not end when the script does.
func TestApprovalStartsNothingWithTheLogOfItsStep(t *testing.T) {
	head, err := exec.LookPath("head")
	if err != nil {
		t.Skip("head is not installed")
	}
	for _, way := range []string{"after a review", "by a comment"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			ask := g.ask
			if way == "by a comment" {
				c := newCommentGate(t)
				g, ask = c.gate, c.ask
			}
			bin := filepath.Join(g.fake, "bin")
			if err := os.Rename(filepath.Join(bin, "gh"), filepath.Join(bin, "gh-answers")); err != nil {
				t.Fatal(err)
			}
			for name, real := range map[string]string{"gh": filepath.Join(bin, "gh-answers"), "head": head} {
				script := strings.NewReplacer("NAME", name, "REAL", real).Replace(notesTheLog)
				if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if out, code := ask(); code != 0 {
				t.Fatalf("exit %d\n%s", code, out)
			}
			started := g.read("started")
			if !strings.Contains(started, "gh\n") || !strings.Contains(started, "head\n") {
				t.Errorf("the script started %q, and the test wants gh and head: it shows nothing", started)
			}
			// A call whose answer goes to the standard output, as the one
			// that writes a comment: no approval makes one, so the test does.
			github, err := filepath.Abs("github.sh")
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "-c", `exec 9>&1; token=none; . "$0"; echo direct >>"$FAKE/started"; call repos/none >/dev/null || true`, github)
			for name, value := range g.env {
				cmd.Env = append(cmd.Env, name+"="+value)
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if _, after, _ := strings.Cut(g.read("started"), "direct\n"); after != "gh\n" {
				t.Errorf("after the call of the test, %q was started, and the test wants gh: it shows nothing", after)
			}
			if has := g.read("has-the-log"); has != "" {
				t.Errorf("started with the log of the step:\n%s", has)
			}
		})
	}
}

// Command comment is there to post. Where GitHub does not say which comments
// there are, it writes a new one; where GitHub does not take the comment, the
// step fails and says that it was the time.
func TestCommentEndsWhereGitHubHangs(t *testing.T) {
	for _, holds := range []bool{false, true} {
		commentEndsWhereGitHubHangs(t, holds)
	}
}

func commentEndsWhereGitHubHangs(t *testing.T, holds bool) {
	how := map[bool]string{false: "", true: ", with a program that holds the answer"}[holds]
	// held has the stand-in of gh start a program that goes on after it.
	held := func(a *action) func() {
		if !holds {
			return func() {}
		}
		if err := os.WriteFile(filepath.Join(a.fake, "holds"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return a.leftBehind
	}
	t.Run("at the list"+how, func(t *testing.T) {
		t.Parallel()
		a := newComment(t, planReport(approvedCommit), planComment)
		a.comments([3]string{"4711", bot, markerOfPlan + "of an earlier run"})
		a.hangsAt("--paginate")
		left := held(a)
		out, code := a.mustEndSoon(a.run)
		if code != 0 || !strings.Contains(a.read("gh"), "-X POST repos/o/r/issues/7/comments") || !strings.HasPrefix(a.read("body"), markerOfPlan) {
			t.Errorf("exit %d, calls %s\n%s", code, a.read("gh"), out)
		}
		left()
	})
	// The list was ended after pages of it came: it is no list, as where
	// nothing came. The comment that it names is not taken for the last one of
	// this script, which can be on a page that did not come.
	t.Run("in the middle of the list"+how, func(t *testing.T) {
		t.Parallel()
		a := newComment(t, planReport(approvedCommit), planComment)
		a.comments([3]string{"4711", bot, markerOfPlan + "of an earlier run"})
		a.hangsAt("--paginate")
		if err := os.WriteFile(filepath.Join(a.fake, "answers-first"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		left := held(a)
		out, code := a.mustEndSoon(a.run)
		if calls := a.read("gh"); code != 0 || !strings.Contains(calls, "-X POST repos/o/r/issues/7/comments") || strings.Contains(calls, "-X PATCH") || !strings.HasPrefix(a.read("body"), markerOfPlan) {
			t.Errorf("exit %d, calls %s\n%s", code, calls, out)
		}
		left()
	})
	for name, c := range map[string]struct{ method, want string }{
		"at a new comment":     {"POST", "could not write the comment: GitHub did not answer in time, and the call was ended"},
		"at one that is there": {"PATCH", "could not update the comment: GitHub did not answer in time, and the call was ended"},
	} {
		t.Run(name+how, func(t *testing.T) {
			t.Parallel()
			a := newComment(t, planReport(approvedCommit), planComment)
			if c.method == "PATCH" {
				a.comments([3]string{"4711", bot, markerOfPlan + "of an earlier run"})
			}
			a.hangsAt("-X " + c.method)
			left := held(a)
			out, code := a.mustEndSoon(a.run)
			if code != 1 || !strings.Contains(out, "::error title=tfbraid::"+c.want+"\n") || a.read("body") != "" {
				t.Errorf("exit %d\n%s", code, out)
			}
			left()
		})
	}
	// The files that the promise of a merge depends on: without the list, the
	// comment does not say that the run merges.
	t.Run("at the files of the pull request"+how, func(t *testing.T) {
		t.Parallel()
		a := newComment(t, planReport(approvedCommit), planComment)
		changes(t, a, file("main.tf", nil))
		a.env["INPUT_ENVIRONMENT"], a.env["INPUT_MERGE_METHOD"] = "tfbraid-apply", "squash"
		a.env["GITHUB_SERVER_URL"], a.env["GITHUB_RUN_ID"] = "https://github.com", "4242"
		a.hangsAt("/files?")
		left := held(a)
		out, code := a.mustEndSoon(a.run)
		if code != 0 || !strings.Contains(a.read("body"), "**The run will not merge this pull request,**") || !strings.Contains(a.read("output"), "merge-method=\n") {
			t.Errorf("exit %d, outputs %q, the comment:\n%s\n%s", code, a.read("output"), a.read("body"), out)
		}
		left()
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
		for _, holds := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "", true: ", with a program that holds the answer"}[holds], func(t *testing.T) {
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
				if holds {
					if err := os.WriteFile(filepath.Join(a.fake, "holds"), nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				out, code := a.mustEndSoon(a.run)
				if holds {
					a.leftBehind()
				}
				if code != 3 || !strings.Contains(out, c.want) || !strings.Contains(a.read("output"), "result=blocked\nexit-code=3\n") {
					t.Errorf("exit %d, outputs %q\n%s", code, a.read("output"), out)
				}
				if posted := strings.HasPrefix(a.read("body"), "<!-- tfbraid:apply:cdb4ee2aea69 -->\n"); posted != c.posted {
					t.Errorf("posted: %t, want %t\n%s", posted, c.posted, out)
				}
			})
		}
	}
}

// A sleep that takes whole seconds only, as some systems have it: the script
// asks once whether it takes a fraction, and then waits a second between two
// looks at the call. It must not ask again and again without a rest.
func TestCallWaitsWhereSleepTakesNoFraction(t *testing.T) {
	real, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep is not installed")
	}
	const whole = `#!/usr/bin/env bash
echo "$*" >>"$FAKE/slept"
case "$1" in *[!0-9]*) echo "sleep: invalid time interval" >&2; exit 1 ;; esac
exec "REAL" "$@"
`
	for name, hangs := range map[string]bool{"a call that hangs": true, "calls that answer": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			g.hangsAt("/pulls/7")
			if !hangs {
				g.write("hangs", "no call\n")
			}
			if err := os.WriteFile(filepath.Join(g.fake, "bin", "sleep"), []byte(strings.Replace(whole, "REAL", real, 1)), 0o700); err != nil {
				t.Fatal(err)
			}
			out, code := g.ask()
			if hangs {
				if code != 1 || out != "::error title=tfbraid::"+notInTime+"run the plan again, which makes a new run to approve\n" || g.read("output") != "refusal=timeout\n" {
					t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
				}
			} else if code != 0 || g.read("output") != "approver=reviewer\ncommit="+approvedCommit+"\n" {
				t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
			}
			// One question with a fraction, and then whole seconds: a few for
			// each call, and no more than the limits of the three calls have.
			slept := strings.Fields(g.read("slept"))
			fractions := 0
			for _, asked := range slept {
				if asked != "1" && asked != "600" { // 600 is the call that hangs
					fractions++
				}
			}
			if fractions != 1 || len(slept) > 20 {
				t.Errorf("sleep was asked %d times, %d of them with a fraction: %v", len(slept), fractions, slept)
			}
		})
	}
}

// stepOf returns what action.yml has the runner run for the step with the ID.
func stepOf(t *testing.T, id string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var action struct {
		Runs struct {
			Steps []struct{ ID, Shell, Run string }
		}
	}
	if err := yaml.Unmarshal(data, &action); err != nil {
		t.Fatal(err)
	}
	for _, step := range action.Runs.Steps {
		if step.ID == id {
			if step.Shell != "bash" || step.Run == "" {
				t.Fatalf("the step %s of action.yml: shell %q, run %q", id, step.Shell, step.Run)
			}
			return step.Run
		}
	}
	t.Fatalf("action.yml has no step %s", id)
	return ""
}

// asTheRunner returns the command that a runner starts for the step of
// action.yml with the ID: what the step has under run, in a file, given to
// bash as GitHub documents it for shell: bash. The scripts are those of the
// test. So a signal to the process of that command reaches what the runner
// would reach.
func (a *action) asTheRunner(id string) *exec.Cmd {
	a.t.Helper()
	script, err := filepath.Abs(a.script)
	if err != nil {
		a.t.Fatal(err)
	}
	// The scripts of the test, where the step looks for those of the action.
	path := filepath.Join(a.fake, "action-path")
	if err := os.Mkdir(path, 0o700); err != nil {
		a.t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(script), filepath.Join(path, "action")); err != nil {
		a.t.Fatal(err)
	}
	run := stepOf(a.t, id)
	if !strings.Contains(run, `"$GITHUB_ACTION_PATH/action/`+filepath.Base(script)+`"`) {
		a.t.Fatalf("the step %s of action.yml does not run %s: %q", id, filepath.Base(script), run)
	}
	step := filepath.Join(a.fake, "step.sh")
	if err := os.WriteFile(step, []byte(run+"\n"), 0o600); err != nil {
		a.t.Fatal(err)
	}
	cmd := exec.Command("bash", "--noprofile", "--norc", "-e", "-o", "pipefail", step)
	for name, value := range a.env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	cmd.Env = append(cmd.Env, "GITHUB_ACTION_PATH="+path)
	return cmd
}

// stoppedBy runs the script as the step of action.yml does, waits until a call
// to GitHub hangs, and sends the signal to the process of the step alone, as a
// runner does that ends a step. It returns what the script printed and how it
// ended. With more signals than one, the next is sent a moment after the one
// before it, while the script still ends.
func (a *action) stoppedBy(sig syscall.Signal, more ...syscall.Signal) (string, int) {
	a.t.Helper()
	return a.stepStoppedBy("approval", sig, more...)
}

// stepStoppedBy is stoppedBy for the step of action.yml with the ID.
func (a *action) stepStoppedBy(id string, sig syscall.Signal, more ...syscall.Signal) (string, int) {
	a.t.Helper()
	cmd := a.asTheRunner(id)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	// Should the program that hangs keep the output, the test does not wait for it.
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		a.t.Fatal(err)
	}
	for start := time.Now(); a.read("hung-pids") == ""; time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > 30*time.Second {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			a.t.Fatalf("no call hung:\n%s", out.String())
		}
	}
	if err := cmd.Process.Signal(sig); err != nil {
		a.t.Fatal(err)
	}
	for _, next := range more {
		time.Sleep(300 * time.Millisecond)
		// The script can have ended, which the test sees below.
		_ = cmd.Process.Signal(next)
	}
	err := cmd.Wait()
	exit, ok := err.(*exec.ExitError)
	if !ok {
		a.t.Fatalf("the script ended with %v:\n%s", err, out.String())
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		a.t.Errorf("the script was ended by the signal %v itself, and said nothing", status.Signal())
	}
	return out.String(), exit.ExitCode()
}

// A runner that ends a step sends it a signal. The script then still says
// that nothing is approved, in the log and in its output, ends the call that
// it waits for, which is a process of its own, and leaves no file. The code
// is that of the signal.
func TestApprovalThatIsStoppedSaysSoAndLeavesNothing(t *testing.T) {
	const unexpected = "::error title=tfbraid::the approval could not be checked: the script ended before it had an answer. Nothing may be applied\n"
	for name, c := range map[string]struct {
		sig  syscall.Signal
		code int
	}{"TERM": {syscall.SIGTERM, 143}, "INT": {syscall.SIGINT, 130}} {
		for at, part := range map[string]string{"at an answer in a file": "/pulls/7", "at an answer with a bound": "/activity?"} {
			for _, deaf := range []bool{false, true} {
				t.Run(name+" "+at+map[bool]string{false: "", true: ", and gh does not listen"}[deaf], func(t *testing.T) {
					t.Parallel()
					g := newGate(t)
					g.hangsAt(part)
					if deaf {
						g.write("deaf", "")
					}
					g.write("event.json", g.event)
					g.write("pull.json", g.pull)
					g.write("approvals.json", g.approvals)
					g.writePushes()
					out, code := g.mustEndSoon(func() (string, int) { return g.stoppedBy(c.sig) })
					if code != c.code || out != unexpected || g.read("output") != "refusal=error\n" {
						t.Errorf("exit %d, want %d, outputs %q\n%s", code, c.code, g.read("output"), out)
					}
				})
			}
		}
	}
}

// The step that runs tfbraid is its script, and the signal of a run that is
// cancelled (INT) reaches the script and not tfbraid. The script has nothing
// of its own to do then: bash, which waits for tfbraid at that moment, goes
// on when tfbraid has ended, so the step ends as tfbraid did, with its
// outputs and its comment. docs/usage/upgrading.md says so.
func TestRunThatIsCancelledWhileTfbraidRunsGoesOn(t *testing.T) {
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("sleep is not installed")
	}
	a := newAction(t, "plan")
	a.env["INPUT_WORKING_DIRECTORY"] = "."
	a.report(`{"schema_version": "1", "command": "plan", "result": "ok", "head_sha": "` + approvedCommit + `"}`)
	slow := strings.Replace(a.standIn(), `cat "$FAKE/report"`, `echo began >"$FAKE/tfbraid-began"; sleep 2; echo ended >"$FAKE/tfbraid-ended"; cat "$FAKE/report"`, 1)
	if slow == a.standIn() {
		t.Fatal("the stand-in of tfbraid prints its report in another way")
	}
	if err := os.WriteFile(filepath.Join(a.fake, "tfbraid"), []byte(slow), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := a.asTheRunner("run")
	// Not in the checkout of these tests, which is a shallow one in a job
	// for a pull request.
	cmd.Dir = a.clone
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); a.read("tfbraid-began") == ""; time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > 30*time.Second {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("tfbraid was not started:\n%s", out.String())
		}
	}
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("the step ended with %v:\n%s", err, out.String())
	}
	if a.read("tfbraid-ended") == "" || !strings.Contains(a.read("output"), "result=ok\nexit-code=0\n") {
		t.Errorf("tfbraid ended: %q, outputs %q\n%s", a.read("tfbraid-ended"), a.read("output"), out.String())
	}
}

// The runner ends a step by a signal to the process that it started for the
// step. That process is the script itself, in every step that runs one: a
// shell between them would end, or wait, and the script would not be told.
func TestActionRunsEachScriptAsTheProcessOfItsStep(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var action struct {
		Runs struct {
			Steps []struct{ ID, Run string }
		}
	}
	if err := yaml.Unmarshal(data, &action); err != nil {
		t.Fatal(err)
	}
	scripts := map[string]bool{}
	for _, step := range action.Runs.Steps {
		if !strings.Contains(step.Run, "/action/") {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(step.Run, `exec "$GITHUB_ACTION_PATH/action/`), `.sh"`)
		if step.Run != `exec "$GITHUB_ACTION_PATH/action/`+name+`.sh"` || strings.ContainsAny(name, "/\n \"") {
			t.Errorf("the step %s runs %q: a script is the one command of its step, behind exec", step.ID, step.Run)
		}
		if _, err := os.Stat(name + ".sh"); err != nil {
			t.Errorf("the step %s runs a script that is not there: %v", step.ID, err)
		}
		scripts[name] = true
	}
	for _, name := range []string{"inputs", "install", "run", "comment", "approval", "merge"} {
		if !scripts[name] {
			t.Errorf("no step of action.yml runs %s.sh", name)
		}
	}
}

// A runner that ends a step can send a second signal while the script still
// ends: it takes a second to end a gh that does not listen. The script ends
// once, as the first signal has it: with one error, one output, the code of
// the first signal, and nothing left.
func TestApprovalThatIsStoppedTwiceEndsOnce(t *testing.T) {
	const unexpected = "::error title=tfbraid::the approval could not be checked: the script ended before it had an answer. Nothing may be applied\n"
	for name, c := range map[string]struct {
		first, second syscall.Signal
		code          int
	}{
		"TERM and INT": {syscall.SIGTERM, syscall.SIGINT, 143}, "INT and TERM": {syscall.SIGINT, syscall.SIGTERM, 130},
		"TERM twice": {syscall.SIGTERM, syscall.SIGTERM, 143}, "INT twice": {syscall.SIGINT, syscall.SIGINT, 130},
	} {
		for at, part := range map[string]string{"at an answer in a file": "/pulls/7", "at an answer with a bound": "/activity?"} {
			t.Run(name+" "+at, func(t *testing.T) {
				t.Parallel()
				g := newGate(t)
				g.hangsAt(part)
				// A gh that does not listen: the script is still ending it when
				// the second signal comes.
				g.write("deaf", "")
				g.write("event.json", g.event)
				g.write("pull.json", g.pull)
				g.write("approvals.json", g.approvals)
				g.writePushes()
				start := time.Now()
				out, code := g.mustEndSoon(func() (string, int) { return g.stoppedBy(c.first, c.second) })
				if code != c.code || out != unexpected || g.read("output") != "refusal=error\n" {
					t.Errorf("exit %d, want %d, outputs %q\n%s", code, c.code, g.read("output"), out)
				}
				if took := time.Since(start); took < 600*time.Millisecond {
					t.Errorf("the script ended after %s: the second signal came too late to show anything", took)
				}
				g.readersAreEnded(part == "/activity?")
			})
		}
	}
}
