//go:build !linux

package isolate

import "os/exec"

// Check says that there is no isolation here.
func Check(*Settings) error { return ErrSystem }

// Command refuses.
func (s *Settings) Command(*exec.Cmd, Phase, []Bind) (func(error) error, error) {
	return nil, ErrSystem
}

// Inside does nothing: there is no inside.
func Inside() {}
