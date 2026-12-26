package engine

import (
	"os/exec"
	"sync"
)

// Together makes cmd, which is not started yet, end together with everything
// that it starts when its context is cancelled, and when this process dies:
// the way in which the engine of an apply runs (ownGroup). Where there are no
// process groups, as on Windows, the command alone is killed.
//
// The caller calls end when the command was waited for. With kill it ends
// what the command left running, and without, that is left alone.
func Together(cmd *exec.Cmd) (end func(kill bool), err error) {
	own, err := ownGroup(cmd, func() {})
	if err != nil || own == nil {
		return func(bool) {}, err
	}
	// Once: the ID of a group that is gone can be given to another one.
	var once sync.Once
	end = func(kill bool) {
		once.Do(func() {
			if kill {
				own.end()
			} else {
				own.release()
			}
		})
	}
	cmd.Cancel = func() error { end(true); return nil }
	return end, nil
}
