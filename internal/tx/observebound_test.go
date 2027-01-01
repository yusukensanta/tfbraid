package tx

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// testBound is how long a test of the proxy that starts an engine may take.
const testBound = 5 * time.Minute

// boundedTest gives a test that starts an engine or a proxy an end of its own. The
// context interrupts what takes it. What is still not back a minute later is
// taken for a hang: the processes under the test are killed and named, and the
// test binary ends with the stacks of what was waiting.
func boundedTest(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testBound)
	name := t.Name()
	hung := time.AfterFunc(testBound+time.Minute, func() {
		left := killDescendants()
		stacks := make([]byte, 1<<20)
		panic(fmt.Sprintf("%s ran past %s; still running under it: %q\n%s", name, testBound, left, stacks[:runtime.Stack(stacks, true)]))
	})
	t.Cleanup(func() {
		hung.Stop()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Errorf("the test ran past %s; still running under it: %q", testBound, killDescendants())
		}
		cancel()
	})
	return ctx
}

// killDescendants kills every process under this one and returns their command
// lines. It reads /proc, and finds nothing where there is none.
func killDescendants() (killed []string) {
	children := map[int][]int{}
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// pid (command) state ppid ...: the command can hold anything.
		fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
		if len(fields) > 1 {
			parent, _ := strconv.Atoi(fields[1])
			children[parent] = append(children[parent], pid)
		}
	}
	for queue := slices.Clone(children[os.Getpid()]); len(queue) > 0; queue = queue[1:] {
		pid := queue[0]
		queue = append(queue, children[pid]...)
		line, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
		if p, err := os.FindProcess(pid); err == nil && p.Kill() == nil && len(line) > 0 {
			killed = append(killed, strings.TrimRight(strings.ReplaceAll(string(line), "\x00", " "), " "))
		}
	}
	return killed
}

func TestTheBoundOfATestKillsWhatIsUnderIt(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	// A child of a child, as the provider of an engine of a wrapper is. It says
	// when it has started it.
	c := exec.Command("/bin/sh", "-c", "sleep 97 & echo started; wait")
	out, err := c.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "started\n" {
		t.Fatalf("%q %v", line, err)
	}
	// The process of the background job is there at once, and has the command
	// line of sleep soon after.
	var killed []string
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if line, _ := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", c.Process.Pid, c.Process.Pid)); strings.TrimSpace(string(line)) != "" {
			cmdline, _ := os.ReadFile("/proc/" + strings.Fields(string(line))[0] + "/cmdline")
			if strings.HasPrefix(string(cmdline), "sleep") {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the shell started no sleep")
		}
	}
	killed = killDescendants()
	if !slices.Contains(killed, "sleep 97") {
		t.Errorf("killed %q", killed)
	}
	out.Close()
	c.Wait()
}

// An observed plan that does not end is stopped, and refused with an error
// that says so.
func TestObservedPlanHasABound(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the engine is wrapped in a shell script")
	}
	ctx := boundedTest(t)
	f := newFixture(t, ".", "", data("a", `input = "1"`))
	f.branch("change", data("a", `input = "2"`))
	old := observedPlanBound
	t.Cleanup(func() { observedPlanBound = old })
	observedPlanBound = 2 * time.Second
	wrapper := wrapped(t, `case "$*" in "plan "*-refresh=true*) exec sleep 120 ;; esac
exec '`+f.bin+`' "$@"`)
	start := time.Now()
	_, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: wrapper, Observe: true})
	if err == nil || !strings.Contains(err.Error(), "did not end in the time") {
		t.Errorf("%v", err)
	}
	if took := time.Since(start); took > 100*time.Second {
		t.Errorf("took %s", took)
	}
}

// wrapped writes a shell script that stands for an engine.
func wrapped(t *testing.T, script string) string {
	t.Helper()
	path := t.TempDir() + "/engine"
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}
