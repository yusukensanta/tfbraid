//go:build !windows

package action

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A signal can come between any two commands of a script. These tests send
// one at a chosen place: in a copy of the scripts, a line before the line of
// the test has the script send itself the signal, once.
//
// With STOP_ELSEWHERE, the output of the script goes to a file from then on,
// as it does inside a command that writes to one.
//
// With STOP_NOTES, the script first notes the ID of the process that it
// started last, in the file started-pids.
const stopsHere = `[ -e "$FAKE/stop-sent" ] || { echo sent >"$FAKE/stop-sent"; [ -z "${STOP_ELSEWHERE:-}" ] || exec >"$FAKE/elsewhere"; [ -z "${STOP_NOTES:-}" ] || echo "$!" >"$FAKE/started-pids"; kill -"$STOP_SIG" $$; }`

// stopsBefore copies the scripts, and has the script named by file send itself
// a signal before the nth of its lines that begin with the text, not counting
// what a line is indented by. The script of the test is the copy from then on.
func (a *action) stopsBefore(file, begins string, nth int) {
	a.t.Helper()
	a.putsBefore(file, begins, nth, stopsHere)
}

// putsBefore copies the scripts, with the line before the nth line of file
// that begins with the text.
func (a *action) putsBefore(file, begins string, nth int, put string) {
	a.t.Helper()
	scripts := filepath.Join(a.fake, "stop-scripts")
	if err := os.Mkdir(scripts, 0o700); err != nil {
		a.t.Fatal(err)
	}
	// The copy that another helper made, or the scripts themselves.
	from := "."
	if filepath.IsAbs(a.script) {
		from = filepath.Dir(a.script)
	}
	files, err := filepath.Glob(filepath.Join(from, "*.sh"))
	if err != nil || len(files) == 0 {
		a.t.Fatalf("the scripts: %v, %v", files, err)
	}
	found := 0
	for _, path := range files {
		text, err := os.ReadFile(path)
		if err != nil {
			a.t.Fatal(err)
		}
		if filepath.Base(path) == file {
			lines := strings.SplitAfter(string(text), "\n")
			for i, line := range lines {
				if strings.HasPrefix(strings.TrimLeft(line, " "), begins) {
					if found++; found == nth {
						lines[i] = put + "\n" + line
					}
				}
			}
			text = []byte(strings.Join(lines, ""))
		}
		if err := os.WriteFile(filepath.Join(scripts, filepath.Base(path)), text, 0o700); err != nil {
			a.t.Fatal(err)
		}
	}
	if found < nth {
		a.t.Fatalf("%s has %d lines that begin with %q, and the test wants the one numbered %d", file, found, begins, nth)
	}
	a.script = filepath.Join(scripts, filepath.Base(a.script))
}

// stoppedAt runs the script, which sends itself the signal before the line
// that the test names (stopsBefore). It returns what the script printed and
// how it ended, and fails if the script never came to that line.
func (a *action) stoppedAt(begins string, nth int, sig string, more ...string) (string, int) {
	a.t.Helper()
	return a.stoppedIn(filepath.Base(a.script), begins, nth, sig, more...)
}

// stoppedIn is stoppedAt for a line of another file than the script itself,
// one that the script reads.
func (a *action) stoppedIn(file, begins string, nth int, sig string, more ...string) (string, int) {
	a.t.Helper()
	a.stopsBefore(file, begins, nth)
	if slices.Contains(more, oldBash) {
		a.saysNotWhichProcess()
	}
	return a.runsToTheLine(begins, append(more, "STOP_SIG="+sig)...)
}

// oldBash, given to stoppedIn with what the script is to have in its
// environment, has the copy of the script run as under a bash before version
// 4, which does not say which process it is (saysNotWhichProcess).
const oldBash = "STOP_OLD_BASH=1"

// saysNotWhichProcess takes BASHPID from the copy of shared.sh that
// putsBefore made, which has the function that asks: the script reads a
// variable that no bash sets, as it finds none under bash 3.2, which macOS
// has.
func (a *action) saysNotWhichProcess() {
	a.t.Helper()
	path := filepath.Join(filepath.Dir(a.script), "shared.sh")
	text, err := os.ReadFile(path)
	if err != nil {
		a.t.Fatal(err)
	}
	if !bytes.Contains(text, []byte("BASHPID")) {
		a.t.Fatal("shared.sh does not read BASHPID any more: the test shows nothing")
	}
	if err := os.WriteFile(path, bytes.ReplaceAll(text, []byte("BASHPID"), []byte("BASHPID_OF_NO_BASH")), 0o700); err != nil {
		a.t.Fatal(err)
	}
}

// runsToTheLine runs the copy of the script that putsBefore made, and fails if
// the script never came to the line that was put there, which notes that in
// the file stop-sent.
func (a *action) runsToTheLine(begins string, more ...string) (string, int) {
	a.t.Helper()
	out, code, by := a.runsTheCopy(begins, more...)
	if by != 0 {
		a.t.Errorf("the script was ended by the signal %v itself", by)
	}
	return out, code
}

// runsTheCopy is runsToTheLine, and says as well which signal ended the script
// itself, if one did: the script did not take it.
func (a *action) runsTheCopy(begins string, more ...string) (string, int, syscall.Signal) {
	a.t.Helper()
	cmd := exec.Command("bash", a.script)
	for name, value := range a.env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	cmd.Env = append(cmd.Env, more...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		a.t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		a.t.Fatalf("the script did not end:\n%s", out.String())
	}
	if a.read("stop-sent") == "" {
		a.t.Fatalf("no signal was sent: the script did not come to the line %q\n%s", begins, out.String())
	}
	code, by := 0, syscall.Signal(0)
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			by = status.Signal()
		}
	} else if err != nil {
		a.t.Fatal(err)
	}
	return out.String(), code, by
}

const (
	endedWithoutAnswer = "::error title=tfbraid::the approval could not be checked: the script ended before it had an answer. Nothing may be applied\n"
	approvedInLog      = "tfbraid: reviewer approved commit " + approvedCommit + " for pull request 7\n"
)

// A step of an approval has the outputs of an approval and ends with 0, or it
// has the output refusal alone and ends with another code, whenever the
// runner stops it: also between the outputs and the end, and while the script
// ends. It never has both, a part of the outputs, or none.
func TestApprovalThatIsStoppedIsApprovedOrRefused(t *testing.T) {
	// The place is the nth line of approval.sh that begins with the text.
	type point struct {
		name, at string
		nth      int
		// passes: the script is not stopped there any more.
		passes bool
	}
	// In the order in which the script comes to them. The first two are before
	// it writes: the signal comes before the line runs, so also before the
	// one that has the script ignore it.
	approved := []point{
		{"before the approver is known", `approver=$(someone_else "$starters $author")`, 1, false},
		{"before the script ignores it", `trap '' TERM INT`, 4, false},
		{"before the line of the log", `echo "tfbraid: $approver approved`, 1, true},
		{"before the outputs are put together", `outputs="approver=`, 1, true},
		{"before the outputs are written", `printf '%s' "$outputs" >>`, 1, true},
		{"between the outputs and the end", `approved=yes`, 1, true},
		{"as the script begins to end", `trap '' TERM INT`, 1, true},
		{"while the script ends", `trap - EXIT`, 1, true},
		{"before the files are removed", `[ -z "$answer" ] || rm -f`, 1, true},
		{"at the last command", `if [ "$approved" != yes ]; then`, 1, true},
	}
	for _, way := range []string{"after a review", "by a comment"} {
		for _, sig := range []string{"TERM", "INT"} {
			for _, p := range approved {
				t.Run(way+", "+sig+" "+p.name, func(t *testing.T) {
					t.Parallel()
					var g *gate
					outputs := "approver=reviewer\ncommit=" + approvedCommit + "\n"
					if way == "by a comment" {
						c := newCommentGate(t)
						// What ask writes, without the run.
						real := c.script
						c.script = "/dev/null"
						c.ask()
						c.script = real
						g = c.gate
						outputs += "digest=" + approvedDigest + "\n"
					} else {
						g = newGate(t)
						g.write("event.json", g.event)
						g.write("pull.json", g.pull)
						g.write("approvals.json", g.approvals)
						g.writePushes()
					}
					out, code := g.stoppedAt(p.at, p.nth, sig)
					wantOut, wantCode, wantOutputs := approvedInLog, 0, outputs
					if !p.passes {
						wantOut, wantCode, wantOutputs = endedWithoutAnswer, map[string]int{"TERM": 143, "INT": 130}[sig], "refusal=error\n"
					}
					if out != wantOut || code != wantCode || g.read("output") != wantOutputs {
						t.Errorf("exit %d, want %d; outputs %q, want %q\n%s", code, wantCode, g.read("output"), wantOutputs, out)
					}
					if left, _ := filepath.Glob(filepath.Join(g.fake, "tfbraid-approval.*")); left != nil {
						t.Errorf("files that were left: %v", left)
					}
				})
			}
		}
	}
	// A refusal: one error and its word, or, where the signal came before the
	// refusal began, the error and the word of a script that was ended.
	rejected := "::error title=tfbraid::"
	refused := []point{
		{"before the refusal begins", `trap '' TERM INT`, 3, false},
		{"before the error", `echo "::error title=tfbraid::$2"`, 1, true},
		{"before the refusal is noted", `approved=refused`, 1, true},
		{"before the word is noted", `refusal=$1`, 1, true},
		{"before the script ends", `exit 1`, 1, true},
		{"as the script begins to end", `trap '' TERM INT`, 1, true},
		{"before the word is written", `[ -z "${GITHUB_OUTPUT:-}" ] || { echo "refusal=$refusal"`, 1, true},
		{"at the last command", `exit "$ends_with"`, 1, true},
	}
	for _, sig := range []string{"TERM", "INT"} {
		for _, p := range refused {
			t.Run("a refusal, "+sig+" "+p.name, func(t *testing.T) {
				t.Parallel()
				g := newGate(t)
				g.approvals = []any{approvalOf("rejected", gateEnvironment, person(reviewer, "reviewer"))}
				g.write("event.json", g.event)
				g.write("pull.json", g.pull)
				g.write("approvals.json", g.approvals)
				g.writePushes()
				out, code := g.stoppedAt(p.at, p.nth, sig)
				if p.passes {
					if code != 1 || !strings.HasPrefix(out, rejected) || strings.Count(out, "\n") != 1 || out == endedWithoutAnswer || g.read("output") != "refusal=rejected\n" {
						t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
					}
				} else if code != map[string]int{"TERM": 143, "INT": 130}[sig] || out != endedWithoutAnswer || g.read("output") != "refusal=error\n" {
					t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
				}
			})
		}
	}
	// A script that ends for another reason, here without a place for its
	// answers, and is stopped as it begins to end: the signal comes before the
	// script ignores it. The output is written all the same, once. A signal
	// that comes later than that changes nothing.
	for sig, stopped := range map[string]int{"TERM": 143, "INT": 130} {
		for name, c := range map[string]struct {
			at   string
			want int
		}{"as it begins to end": {`trap '' TERM INT`, stopped}, "while it ends": {`[ -z "$answer" ] || rm -f`, 1}} {
			t.Run("a script that ends by itself, "+sig+" "+name, func(t *testing.T) {
				t.Parallel()
				g := newGate(t)
				delete(g.env, "RUNNER_TEMP")
				g.write("event.json", g.event)
				out, code := g.stoppedAt(c.at, 1, sig)
				if code != c.want || strings.Count(out, endedWithoutAnswer) != 1 || strings.Count(out, "::error") != 1 || g.read("output") != "refusal=error\n" {
					t.Errorf("exit %d, want %d, outputs %q\n%s", code, c.want, g.read("output"), out)
				}
			})
		}
	}
}

// The error of a script that is ended is a line of the log of its step,
// wherever the output of the script goes at that moment: not a line of the
// file that a command writes to, which could be the file of the outputs.
func TestApprovalThatIsStoppedWritesItsErrorToTheLog(t *testing.T) {
	g := newGate(t)
	g.write("event.json", g.event)
	g.write("pull.json", g.pull)
	g.write("approvals.json", g.approvals)
	g.writePushes()
	out, code := g.stoppedAt(`approver=$(someone_else "$starters $author")`, 1, "TERM", "STOP_ELSEWHERE=1")
	if code != 143 || out != endedWithoutAnswer || g.read("elsewhere") != "" || g.read("output") != "refusal=error\n" {
		t.Errorf("exit %d, outputs %q, in the file %q\n%s", code, g.read("output"), g.read("elsewhere"), out)
	}
}

// A signal can come when the script has just started gh, or the process that
// reads its answer, and has not yet noted which process that is. It is ended
// all the same: gh would go on, and the reader waits for an answer that
// nobody writes.
//
// What the script has just started is a copy of the script for a moment, and
// is ended in that moment here, now and then: the step has one error and one
// output all the same, also under a bash that does not tell the copy that it
// is one.
func TestApprovalThatIsStoppedLeavesNoProcessItJustStarted(t *testing.T) {
	for sig, want := range map[string]int{"TERM": 143, "INT": 130} {
		// Every call hangs: a gh that is left would be there for the test to
		// see. A reader that is left waits by itself, for a call that never
		// began, and is started only where the calls before it answer.
		for name, c := range map[string]struct{ line, hangs string }{
			"gh": {"calling=$!", "repos/"}, "the reader of an answer": {"reading=$!", "no call"},
		} {
			for bash, more := range map[string][]string{"": {"STOP_NOTES=1"}, ", under a bash that does not say which process it is": {"STOP_NOTES=1", oldBash}} {
				t.Run(sig+", "+name+bash, func(t *testing.T) {
					t.Parallel()
					g := newGate(t)
					g.hangsAt(c.hangs)
					g.write("event.json", g.event)
					g.write("pull.json", g.pull)
					g.write("approvals.json", g.approvals)
					g.writePushes()
					out, code := g.stoppedIn("github.sh", c.line, 1, sig, more...)
					if code != want || out != endedWithoutAnswer || g.read("output") != "refusal=error\n" {
						t.Errorf("exit %d, want %d, outputs %q\n%s", code, want, g.read("output"), out)
					}
					pid, err := strconv.Atoi(strings.TrimSpace(g.read("started-pids")))
					if err != nil || pid <= 1 {
						t.Fatalf("the script noted no process: %q, %v", g.read("started-pids"), err)
					}
					if err := syscall.Kill(pid, 0); err == nil {
						t.Errorf("the process %d that the script had just started still runs", pid)
						_ = syscall.Kill(pid, syscall.SIGKILL)
					}
					if left, _ := filepath.Glob(filepath.Join(g.fake, "tfbraid-approval.*")); left != nil {
						t.Errorf("files that were left: %v", left)
					}
				})
			}
		}
	}
}

// copyEnds has a copy of the script do what the script does when it is told
// to end, and when it ends: as a process does that the script has just
// started, in its first moment, which no test can meet each time. It notes
// how each copy ended, and whether the call of the script still runs.
const copyEnds = `[ -e "$FAKE/stop-sent" ] || { echo sent >"$FAKE/stop-sent"; ( stopped 143 ) || echo "$?" >"$FAKE/copy-stopped"; ( ended; echo "$?" >"$FAKE/copy-ended" ) || true; if kill -0 "$calling" 2>/dev/null; then echo yes >"$FAKE/call-goes-on"; fi; }`

// A copy of the script that is told to end, or ends, is not the script: it
// writes no error and no output, removes no file, and ends no call. The call
// of the script hangs here, and the script ends it when its time is over,
// with the one refusal of the step. So it is under a bash that does not say
// which process it is, where the script asks sh.
func TestCopyOfAnApprovalThatEndsLeavesTheApprovalAlone(t *testing.T) {
	for name, old := range map[string]bool{"bash": false, "a bash that does not say which process it is": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			g.hangsAt("repos/")
			g.write("event.json", g.event)
			g.write("pull.json", g.pull)
			g.write("approvals.json", g.approvals)
			g.writePushes()
			at := `while kill -0 "$calling"`
			g.putsBefore("github.sh", at, 1, copyEnds)
			if old {
				g.saysNotWhichProcess()
			}
			out, code := g.mustEndSoon(func() (string, int) { return g.runsToTheLine(at) })
			if code != 1 || out != "::error title=tfbraid::"+notInTime+"run the plan again, which makes a new run to approve\n" || g.read("output") != "refusal=timeout\n" {
				t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
			}
			if g.read("copy-stopped") != "143\n" || g.read("copy-ended") != "0\n" {
				t.Errorf("the copy that was told to end ended with %q, want 143, and the one that ended with %q, want 0", g.read("copy-stopped"), g.read("copy-ended"))
			}
			if g.read("call-goes-on") != "yes\n" {
				t.Error("the copy ended the call of the script")
			}
		})
	}
}

// A step whose log is closed has nobody who reads what it says: a write to it
// fails, or ends the process that writes. Stopped there, the approval has the
// output of a refusal all the same, since it writes it before it says
// anything, and it leaves no file and no call behind.
func TestApprovalThatIsStoppedWithoutALogHasTheOutputs(t *testing.T) {
	for name, sig := range map[string]syscall.Signal{"TERM": syscall.SIGTERM, "INT": syscall.SIGINT} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			g.hangsAt("/pulls/7")
			g.write("event.json", g.event)
			g.write("pull.json", g.pull)
			g.write("approvals.json", g.approvals)
			g.writePushes()
			cmd := g.asTheRunner("approval")
			log, into, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			cmd.Stdout, cmd.Stderr = into, into
			err = cmd.Start()
			into.Close()
			if err != nil {
				t.Fatal(err)
			}
			for start := time.Now(); g.read("hung-pids") == ""; time.Sleep(10 * time.Millisecond) {
				if time.Since(start) > 30*time.Second {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
					t.Fatal("no call hung")
				}
			}
			// Nobody reads the log from here on.
			log.Close()
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			ended := make(chan error, 1)
			go func() { ended <- cmd.Wait() }()
			select {
			case err = <-ended:
			case <-time.After(30 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("the script did not end: %v", <-ended)
			}
			// By its own code or by the write that failed: it is not a success.
			if err == nil {
				t.Error("the step ended as a success")
			}
			if output := g.read("output"); output != "refusal=error\n" {
				t.Errorf("the script ended with %v, outputs: %q", err, output)
			}
			if left, _ := filepath.Glob(filepath.Join(g.fake, "tfbraid-approval.*")); left != nil {
				t.Errorf("files that were left: %v", left)
			}
			for _, hung := range strings.Fields(g.read("hung-pids")) {
				if n, err := strconv.Atoi(hung); err == nil && syscall.Kill(n, 0) == nil {
					t.Errorf("a call still runs, as process %d", n)
					_ = syscall.Kill(n, syscall.SIGKILL)
				}
			}
		})
	}
}

// An approval whose shared.sh cannot be read, or which is stopped before it
// has read it, has no function own to ask which process it is. It has started
// none then, and writes its refusal.
func TestApprovalBeforeWhatTheScriptsShareIsARefusal(t *testing.T) {
	run := func(t *testing.T, change func(g *gate, scripts string)) {
		g := newGate(t)
		g.write("event.json", g.event)
		scripts := filepath.Join(g.fake, "alone")
		if err := os.Mkdir(scripts, 0o700); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile("approval.sh")
		if err != nil {
			t.Fatal(err)
		}
		g.script = filepath.Join(scripts, "approval.sh")
		if err := os.WriteFile(g.script, data, 0o700); err != nil {
			t.Fatal(err)
		}
		change(g, scripts)
		out, code := g.run()
		// bash says by itself what it could not read.
		if code == 0 || !strings.Contains(out, endedWithoutAnswer) || g.read("output") != "refusal=error\n" {
			t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
		}
	}
	t.Run("it is not there", func(t *testing.T) {
		t.Parallel()
		run(t, func(*gate, string) {})
	})
	for _, sig := range []string{"TERM", "INT"} {
		t.Run(sig+" before it is read", func(t *testing.T) {
			t.Parallel()
			run(t, func(g *gate, scripts string) {
				g.env["STOP_SIG"] = sig
				if err := os.WriteFile(filepath.Join(scripts, "shared.sh"), []byte("kill -\"$STOP_SIG\" $$\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// A script that is named without a directory finds what it reads beside
// itself, and no process is started to find shared.sh, before which a signal
// has no way of its own yet.
func TestApprovalFindsWhatItReadsWithoutAProcess(t *testing.T) {
	g := newGate(t)
	g.write("event.json", g.event)
	g.write("pull.json", g.pull)
	g.write("approvals.json", g.approvals)
	g.writePushes()
	cmd := exec.Command("bash", "approval.sh")
	for name, value := range g.env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), approvedInLog) {
		t.Errorf("%v\n%s", err, out)
	}
	script, err := os.ReadFile("approval.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, after, found := strings.Cut(string(script), "\ntrap ended EXIT\n")
	window, _, read := strings.Cut(after, "/shared.sh\"\n")
	if !found || !read {
		t.Fatal("approval.sh does not set the trap before it reads shared.sh: the test shows nothing")
	}
	for _, line := range strings.Split(window, "\n") {
		if !strings.HasPrefix(line, "#") && (strings.Contains(line, "$(") || strings.Contains(line, "`")) {
			t.Errorf("a process between the trap and shared.sh: %s", line)
		}
	}
}

// A step whose standard output is closed has no log to write to. The script
// approves nothing there, and the output refusal is written all the same: it
// is in place for whatever ends the script before the script opens anything.
func TestApprovalWithoutAStandardOutputIsARefusal(t *testing.T) {
	g := newGate(t)
	g.write("event.json", g.event)
	g.write("pull.json", g.pull)
	g.write("approvals.json", g.approvals)
	g.writePushes()
	cmd := exec.Command("bash", "-c", `exec bash "$0" >&-`, g.script)
	for name, value := range g.env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	out, err := cmd.CombinedOutput()
	exit, failed := err.(*exec.ExitError)
	if !failed || exit.ExitCode() != 1 || g.read("output") != "refusal=error\n" {
		t.Errorf("%v, outputs %q\n%s", err, g.read("output"), out)
	}
	if strings.Contains(string(out), "approved") {
		t.Errorf("the script says that it approved:\n%s", out)
	}
}

// A signal that comes when the script can end as a refusal, and has not yet
// put the log of its step under a number of its own: the error goes to the
// standard output, which is the log there.
func TestApprovalThatIsStoppedBeforeItHasItsLogSaysSo(t *testing.T) {
	for sig, want := range map[string]int{"TERM": 143, "INT": 130} {
		t.Run(sig, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			g.write("event.json", g.event)
			out, code := g.stoppedAt(`exec 9>&1`, 1, sig)
			if code != want || out != endedWithoutAnswer || g.read("output") != "refusal=error\n" {
				t.Errorf("exit %d, want %d, outputs %q\n%s", code, want, g.read("output"), out)
			}
		})
	}
}

// Under a bash that does not say which process it is, the script asks sh.
// Where sh does not say it either, a process that is told to end cannot tell
// whether it is the script or a copy of it, and writes nothing: the step
// fails by the code of the signal, with no output and no approval. What it
// leaves is the file of the answer, in the directory of the runner.
func TestApprovalThatCannotTellWhichProcessItIsWritesNothingWhenStopped(t *testing.T) {
	for name, sh := range map[string]string{"sh fails": "exit 1", "sh says no number": "echo no", "sh says nothing": "exit 0"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			g.write("event.json", g.event)
			g.write("pull.json", g.pull)
			g.write("approvals.json", g.approvals)
			g.writePushes()
			if err := os.WriteFile(filepath.Join(g.fake, "bin", "sh"), []byte("#!/usr/bin/env bash\necho asked >>\"$FAKE/sh-asked\"\n"+sh+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			out, code := g.stoppedAt(`approver=$(someone_else "$starters $author")`, 1, "TERM", oldBash)
			if code != 143 || out != "" || g.read("output") != "" {
				t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
			}
			if g.read("sh-asked") == "" {
				t.Error("sh was not asked: the test shows nothing")
			}
		})
	}
}

// The output refusal is never beside the outputs of an approval. A copy of
// the script that is told to end, where neither bash nor sh says which
// process it is, was taken for the script and wrote the refusal, and the
// script went on and approved. The copy is made here: it does what a signal
// has the script do, before the approver is found. Where the script is not
// stopped and refuses by itself, it writes its refusal as ever.
func TestCopyThatCannotTellWhichProcessItIsWritesNoRefusal(t *testing.T) {
	for name, sh := range map[string]string{"sh fails": "exit 1", "sh says no number": "echo no", "sh says nothing": "exit 0"} {
		prepare := func(t *testing.T) *gate {
			g := newGate(t)
			g.write("event.json", g.event)
			g.write("pull.json", g.pull)
			g.write("approvals.json", g.approvals)
			g.writePushes()
			if err := os.WriteFile(filepath.Join(g.fake, "bin", "sh"), []byte("#!/usr/bin/env bash\necho asked >>\"$FAKE/sh-asked\"\n"+sh+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			return g
		}
		for _, at := range []string{`approver=$(someone_else "$starters $author")`, `who_pushed "$branch" "$head"`} {
			t.Run(name+", an approval, before "+at, func(t *testing.T) {
				t.Parallel()
				g := prepare(t)
				g.putsBefore("approval.sh", at, 1, `( stopped 143 ) || true; echo "$?" >"$FAKE/copy-code"`)
				g.saysNotWhichProcess()
				out, code := g.ask()
				if want := "approver=reviewer\ncommit=" + approvedCommit + "\n"; code != 0 || out != approvedInLog || g.read("output") != want {
					t.Errorf("exit %d, outputs %q, want %q\n%s", code, g.read("output"), want, out)
				}
				if g.read("sh-asked") == "" || g.read("copy-code") != "0\n" {
					t.Errorf("sh was asked %q and the copy ran %q: the test shows nothing", g.read("sh-asked"), g.read("copy-code"))
				}
			})
		}
		t.Run(name+", a refusal", func(t *testing.T) {
			t.Parallel()
			g := prepare(t)
			g.putsBefore("approval.sh", `approver=$(someone_else "$starters $author")`, 1, `( stopped 143 ) || true`)
			g.saysNotWhichProcess()
			g.approvals = []any{}
			out, code := g.ask()
			if code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::") || strings.Count(out, "\n") != 1 || !regexp.MustCompile(`^refusal=[a-z-]+\n$`).MatchString(g.read("output")) {
				t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
			}
		})
	}
}

// A process that a script starts and goes on beside is a copy of the script
// for its first moment, with what the script does at its end. A copy that is
// ended in that moment does it, and bash then says something of its own in
// the name of the script, such as "wait_for: No record of process", wherever
// the errors of the copy go. So every such process is started inside braces
// that send its errors nowhere, before there is a copy.
//
// This reads the scripts: the moment is too short for a test to meet it each
// time. TestApprovalThatIsStoppedLeavesNoProcessItJustStarted meets it
// sometimes, and then says that the log has a line too many.
var startsBeside = regexp.MustCompile(`[^&<>]&( *\}.*)?$`)

func TestScriptsStartNoProcessThatWritesToTheLogAsACopy(t *testing.T) {
	started := 0
	for name, lines := range scriptsOfTheAction(t) {
		for i, line := range lines {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "#") {
				continue
			}
			// A & at the end of a command, which is the end of the line or
			// of what is in braces: not a part of && or of >&-.
			if !startsBeside.MatchString(code) {
				continue
			}
			started++
			if !strings.HasPrefix(code, "{ ") || !strings.HasSuffix(code, " & } 2>/dev/null") {
				t.Errorf("%s:%d: %s\nstarts a process outside of { ... & } 2>/dev/null", name, i+1, code)
			}
		}
	}
	if started < 3 {
		t.Errorf("the scripts start %d processes that they go on beside, and github.sh alone has three: the test reads them in another way", started)
	}
}
