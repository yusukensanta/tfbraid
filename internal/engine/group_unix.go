//go:build unix

package engine

import (
	"os"
	"os/exec"
	"syscall"
)

// ownGroup makes cmd, which is not started yet, a member of a process group
// that has nothing of tfbraid in it, and returns a function to call when the
// command has ended.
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
//
// Without a shell at the usual place, cmd stays as it is, in the group of
// tfbraid.
func ownGroup(cmd *exec.Cmd) (ended func(), err error) {
	const shell = "/bin/sh"
	if _, err := os.Stat(shell); err != nil {
		return func() {}, nil
	}
	wait, alive, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	guard := exec.Command(shell, "-c", `trap "" HUP INT QUIT TERM; read -r _; kill -KILL 0`)
	guard.Stdin = wait
	guard.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = guard.Start()
	wait.Close()
	if err != nil {
		alive.Close()
		return nil, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: guard.Process.Pid}
	cmd.Args = append([]string{shell, "-c", `trap "" TTIN TTOU; exec "$@"`, shell, cmd.Path}, cmd.Args[1:]...)
	cmd.Path = shell
	return func() {
		// The guard alone, and before the pipe is closed: what the engine
		// left running is left alone, as it always was.
		guard.Process.Kill()
		guard.Wait()
		alive.Close()
	}, nil
}
