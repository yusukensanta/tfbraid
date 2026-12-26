//go:build unix

package engine

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"time"
)

// guardShell runs the guard of a group. It is a variable for the test of what
// happens without one.
var guardShell = "/bin/sh"

// group is the process group that an engine runs in, with what it started
// and a guard, and without tfbraid.
type group struct {
	guard *exec.Cmd
	alive *os.File // the guard kills the group when this end is closed
	over  atomic.Bool
}

// ownGroup makes cmd, which is not started yet, a member of a new process
// group. It returns nil if there is no shell for the guard: cmd then stays as
// it is, in the group of tfbraid. unguarded is called if the guard dies while
// the group is in use.
//
// A Ctrl-C at a terminal is sent to every process of the group that tfbraid
// is in. An engine in that group gets it, and gets it again from tfbraid,
// which passes on what it gets itself; and an engine that is interrupted
// twice gives up the request that is under way (DESIGN.md 13.6, "An
// interrupt").
//
// But whoever kills that group, as the owner of a job does, must still take
// the engine with it: one that lives on would go on changing things for a
// transaction that others recover. So the new group is led by a guard, a
// shell that does nothing but wait for the end of a pipe whose other end only
// this process has. When this process dies, however it dies, the system
// closes that end, and the guard kills its group: the engine, its providers,
// and itself. The guard is there before the engine is, so there is no moment
// at which the engine has no guard.
//
// The group is in the background of the terminal. A process there that asks
// the terminal for input is stopped by the system, and its whole group with
// it, for good: nobody would continue it. So the engine is started with the
// two signals that do it ignored, which what it starts inherits: such a
// question then fails with an error. That is what the second shell is for,
// which becomes the engine.
func ownGroup(cmd *exec.Cmd, unguarded func()) (*group, error) {
	if _, err := os.Stat(guardShell); err != nil {
		return nil, nil
	}
	wait, alive, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	// The guard writes nothing: this output ends when the guard does. It is
	// how its death is noticed without waiting for the process, whose ID, the
	// one of the group, must not be given to another one meanwhile.
	life, held, err := os.Pipe()
	if err != nil {
		wait.Close()
		alive.Close()
		return nil, err
	}
	g := &group{alive: alive}
	// The group is interrupted as a whole (interrupt), and the guard stays.
	g.guard = exec.Command(guardShell, "-c", `trap "" HUP INT QUIT TERM; read -r _; kill -KILL 0`)
	g.guard.Stdin, g.guard.Stdout = wait, held
	g.guard.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = g.guard.Start()
	wait.Close()
	held.Close()
	if err != nil {
		alive.Close()
		life.Close()
		return nil, err
	}
	go func() {
		io.Copy(io.Discard, life)
		life.Close()
		if !g.over.Load() {
			unguarded()
		}
	}()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: g.guard.Process.Pid}
	cmd.Args = append([]string{guardShell, "-c", `trap "" TTIN TTOU; exec "$@"`, guardShell, cmd.Path}, cmd.Args[1:]...)
	cmd.Path = guardShell
	return g, nil
}

// interrupt sends one interrupt to every process of the group, as a terminal
// does. So an engine behind a wrapper script gets it, too. The providers get
// it as well; those made with go-plugin ignore it and leave it to the engine
// to stop them.
func (g *group) interrupt() error { return syscall.Kill(-g.guard.Process.Pid, syscall.SIGINT) }

// release ends the guard alone. What the engine left running is left alone.
func (g *group) release() {
	g.over.Store(true)
	g.guard.Process.Kill()
	g.guard.Wait()
	g.alive.Close()
}

// end kills what is left of the group, and returns when it is gone. A process
// that is dead and that nobody has waited for looks like one that is there,
// so this does not wait for ever.
func (g *group) end() {
	g.over.Store(true)
	pid := g.guard.Process.Pid
	syscall.Kill(-pid, syscall.SIGKILL)
	g.guard.Wait()
	g.alive.Close()
	for start := time.Now(); time.Since(start) < 2*time.Second; time.Sleep(5 * time.Millisecond) {
		if err := syscall.Kill(-pid, 0); errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
			return
		}
	}
}
