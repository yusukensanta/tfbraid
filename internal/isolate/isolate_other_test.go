//go:build !linux

package isolate

import (
	"errors"
	"testing"
)

func TestNoIsolationElsewhere(t *testing.T) {
	if err := (&Settings{}).Ready(); !errors.Is(err, ErrSystem) {
		t.Errorf("ready: %v", err)
	}
	if _, err := (&Settings{}).Command(nil, Run, nil); !errors.Is(err, ErrSystem) {
		t.Errorf("a command: %v", err)
	}
}
