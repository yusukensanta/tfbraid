//go:build !windows

package action

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
						lines[i] = stopsHere + "\n" + line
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
	cmd := exec.Command("bash", a.script)
	for name, value := range a.env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	cmd.Env = append(cmd.Env, "STOP_SIG="+sig)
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
	code := 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			a.t.Errorf("the script was ended by the signal %v itself", status.Signal())
		}
	} else if err != nil {
		a.t.Fatal(err)
	}
	return out.String(), code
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
func TestApprovalThatIsStoppedLeavesNoProcessItJustStarted(t *testing.T) {
	for sig, want := range map[string]int{"TERM": 143, "INT": 130} {
		// Every call hangs: a gh that is left would be there for the test to
		// see. A reader that is left waits by itself, for a call that never
		// began, and is started only where the calls before it answer.
		for name, c := range map[string]struct{ line, hangs string }{
			"gh": {"calling=$!", "repos/"}, "the reader of an answer": {"reading=$!", "no call"},
		} {
			t.Run(sig+", "+name, func(t *testing.T) {
				t.Parallel()
				g := newGate(t)
				g.hangsAt(c.hangs)
				g.write("event.json", g.event)
				g.write("pull.json", g.pull)
				g.write("approvals.json", g.approvals)
				g.writePushes()
				out, code := g.stoppedIn("github.sh", c.line, 1, sig, "STOP_NOTES=1")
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
