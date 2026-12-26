//go:build !unix

package engine

import "os/exec"

// ownGroup does nothing here. On Windows a process cannot be interrupted by
// another one the way that a terminal does it, so a command that is cancelled
// is killed (exec), and an apply that was killed is left to recover.
func ownGroup(*exec.Cmd) (ended func(), err error) { return func() {}, nil }
