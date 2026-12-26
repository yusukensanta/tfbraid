//go:build !unix

package engine

import (
	"errors"
	"os/exec"
)

// group is not used here. On Windows a process cannot be interrupted by
// another one the way that a terminal does it, so a command that is cancelled
// is killed (exec), and an apply that was killed is left to recover.
type group struct{}

func ownGroup(*exec.Cmd, func()) (*group, error) { return nil, nil }

func (*group) interrupt() error { return errors.ErrUnsupported }
func (*group) release()         {}
func (*group) end()             {}
