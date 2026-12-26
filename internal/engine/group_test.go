//go:build unix

package engine

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// applying is a process that applies with an engine, in a process group of
// its own, as a shell starts a command at a terminal.
type applying struct {
	t                *testing.T
	dir              string
	cmd              *exec.Cmd
	out              strings.Builder
	engine, provider int // process IDs
}

// noShellEnv makes the applier find no shell for the guard.
const noShellEnv = "TFBRAID_TEST_NO_SHELL"

func noGuardShell() {
	if os.Getenv(noShellEnv) != "" {
		guardShell = "/no/such/shell"
	}
}

// dead reports whether a process is gone, or dead with nobody who waited for
// it, which ps tells apart from alive.
func dead(pid int) bool {
	state, _ := exec.Command("ps", "-o", "stat=", "-p", fmt.Sprint(pid)).Output()
	return len(strings.TrimSpace(string(state))) == 0 || strings.HasPrefix(strings.TrimSpace(string(state)), "Z")
}

func startApplying(t *testing.T, env ...string) *applying {
	t.Helper()
	a := &applying{t: t, dir: t.TempDir()}
	a.cmd = exec.Command(os.Args[0])
	a.cmd.Env = append(os.Environ(), applierEnv+"="+a.dir, fakeEnv+"=counts")
	a.cmd.Env = append(a.cmd.Env, env...)
	a.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	a.cmd.Stdout = &a.out
	if err := a.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		syscall.Kill(-a.cmd.Process.Pid, syscall.SIGKILL)
		for _, pid := range []int{a.engine, a.provider} {
			if pid > 0 {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	a.await("the engine to start", func() bool { n, _ := fmt.Sscan(a.read("pids"), &a.engine, &a.provider); return n == 2 })
	return a
}

func (a *applying) read(name string) string {
	data, _ := os.ReadFile(filepath.Join(a.dir, name))
	return string(data)
}

func (a *applying) await(what string, done func() bool) {
	a.t.Helper()
	for start := time.Now(); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			a.t.Fatalf("waited too long for %s", what)
		}
	}
}

// press does what a terminal does for a Ctrl-C, and returns how many
// interrupts the engine has had by a moment later.
func (a *applying) press() int {
	syscall.Kill(-a.cmd.Process.Pid, syscall.SIGINT)
	time.Sleep(300 * time.Millisecond)
	return strings.Count(a.read("interrupts"), "interrupted")
}

// One Ctrl-C reaches the engine once, from tfbraid. The next ones are passed
// on as well, and the error then says that the engine was forced.
func TestAnInterruptReachesTheEngineOnce(t *testing.T) {
	for presses, want := range map[int]string{1: `stopped: ""`, 3: `stopped: "it was interrupted again before it had finished what was under way"`} {
		a := startApplying(t)
		for n := 1; n <= presses; n++ {
			if got := a.press(); got != n {
				t.Errorf("after %d of Ctrl-C the engine has had %d interrupts", n, got)
			}
		}
		if err := os.WriteFile(filepath.Join(a.dir, "end"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := a.cmd.Wait(); err != nil || strings.TrimSpace(a.out.String()) != want {
			t.Errorf("after %d of Ctrl-C: %s, %v; want %s", presses, a.out.String(), err, want)
		}
	}
}

// An engine that is out of the group of tfbraid does not outlive it: neither
// when the whole group is killed, as when a job is, nor when tfbraid alone
// is. What the engine started goes with it.
func TestTheEngineDiesWithItsApplier(t *testing.T) {
	for name, whole := range map[string]bool{"the group is killed": true, "the process is killed": false} {
		a := startApplying(t)
		pid := a.cmd.Process.Pid
		if group, err := syscall.Getpgid(a.engine); err != nil || group == pid {
			t.Fatalf("%s: the engine is in the group %d of its applier, %v", name, group, err)
		}
		if whole {
			pid = -pid
		}
		syscall.Kill(pid, syscall.SIGKILL)
		a.cmd.Wait()
		a.await(name+": the engine and its provider to die", func() bool { return dead(a.engine) && dead(a.provider) })
	}
}

// The engine is in the background of the terminal. What it starts and asks
// the terminal for input there must not be stopped for good.
func TestAQuestionAtTheTerminalDoesNotStopTheEngine(t *testing.T) {
	a := startApplying(t)
	a.await("the question to fail", func() bool { return a.read("asked") == "alive\n" })
}

// end lets the engine end with an error of its own, and waits for the applier.
func (a *applying) end() string {
	a.t.Helper()
	if err := os.WriteFile(filepath.Join(a.dir, "end"), nil, 0o600); err != nil {
		a.t.Fatal(err)
	}
	if err := a.cmd.Wait(); err != nil {
		a.t.Fatal(err)
	}
	return a.out.String()
}

// The whole group is interrupted, and the guard outlives that.
func TestTheGuardOutlivesAnInterrupt(t *testing.T) {
	a := startApplying(t)
	if got := a.press(); got != 1 {
		t.Fatalf("the engine has had %d interrupts", got)
	}
	syscall.Kill(a.cmd.Process.Pid, syscall.SIGKILL)
	a.cmd.Wait()
	a.await("the engine to die", func() bool { return dead(a.engine) && dead(a.provider) })
}

// If the engine alone is killed, its provider is dead before the apply goes
// on: it could still be creating while someone recovers.
func TestTheProviderDiesWithAKilledEngine(t *testing.T) {
	a := startApplying(t)
	syscall.Kill(a.engine, syscall.SIGKILL)
	if err := a.cmd.Wait(); err != nil || !dead(a.provider) || !strings.Contains(a.out.String(), "a signal ended its process") {
		t.Errorf("the provider is dead: %t; %s, %v", dead(a.provider), a.out.String(), err)
	}
}

// What an engine that ended by itself leaves running is left alone.
func TestWhatAnEngineLeavesIsLeftAlone(t *testing.T) {
	a := startApplying(t)
	if err := os.WriteFile(filepath.Join(a.dir, "leave"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a.end()
	time.Sleep(100 * time.Millisecond)
	if dead(a.provider) {
		t.Error("it was killed")
	}
}

// Without a shell for the guard, the engine is in the group of its applier,
// and is interrupted by it.
func TestWithoutAShellForTheGuard(t *testing.T) {
	a := startApplying(t, noShellEnv+"=1")
	if group, err := syscall.Getpgid(a.engine); err != nil || group != a.cmd.Process.Pid {
		t.Fatalf("the engine is in the group %d, %v; its applier in %d", group, err, a.cmd.Process.Pid)
	}
	syscall.Kill(a.cmd.Process.Pid, syscall.SIGINT)
	a.await("the interrupt", func() bool { return a.read("interrupts") != "" })
	if out := a.end(); strings.Contains(out, "warning") {
		t.Error(out)
	}
}

// A guard that dies early is said, and the engine goes on.
func TestAGuardThatDiesIsSaid(t *testing.T) {
	a := startApplying(t)
	guard, err := syscall.Getpgid(a.engine)
	if err != nil || guard == a.cmd.Process.Pid {
		t.Fatal(guard, err)
	}
	syscall.Kill(guard, syscall.SIGKILL)
	time.Sleep(200 * time.Millisecond)
	if dead(a.engine) {
		t.Fatal("the engine died with its guard")
	}
	if out := a.end(); strings.Count(out, "warning: the process that ends the engine") != 1 {
		t.Errorf("no warning: %s", out)
	}
}
