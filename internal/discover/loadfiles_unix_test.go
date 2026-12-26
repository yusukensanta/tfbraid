//go:build unix

package discover

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A commit can have a link to a pipe among its files. Reading it for the
// settings of an earlier configuration must end, with an error.
func TestLoadFilesDoesNotWaitForAPipe(t *testing.T) {
	s := side(t, map[string]string{"main.tf": "module \"m\" { source = \"./m\" }\n", "m/main.tf": ""})
	pipe := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Skip(err)
	}
	if err := os.Symlink(pipe, filepath.Join(s.Checkout, "infra", "m", "x.tf")); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := LoadFiles(s.Checkout, "infra", false)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a pipe was read")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("it waits for the pipe")
	}
}
