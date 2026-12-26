//go:build unix

package tx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/report"
)

// Code of the change that ran in an apply puts something else in the place of
// the private state. The other file is a state that says that d was applied
// with another value: nothing of it may get into the shared state, and a pipe
// must not hold tfbraid up.
func TestTheStateOfAnApplyIsReadInItsOwnPlace(t *testing.T) {
	engineBinary(t)
	for name, swap := range map[string]string{
		"a link":                 `mv terraform.tfstate "$ELSEWHERE"; sed -i.old s/d1/forged/ "$ELSEWHERE"; ln -s "$ELSEWHERE" terraform.tfstate`,
		"a link that stays here": `sed s/d1/forged/ terraform.tfstate >x; rm terraform.tfstate; ln -s x terraform.tfstate`,
		"a pipe":                 `rm terraform.tfstate; mkfifo terraform.tfstate`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newApplyFixture(t)
			elsewhere := filepath.Join(t.TempDir(), "state")
			f.wrapped("    \"$engine\" \"$@\" || exit\n    ELSEWHERE='" + elsewhere + "'\n    " + swap + "\n    exit 0\n")
			before := f.state()
			opt := f.options("d")
			var log lockedBuffer
			opt.Log = &log
			done := make(chan report.Report, 1)
			go func() {
				rep, err := Apply(ctx, opt)
				if err != nil {
					t.Errorf("the apply: %v", err)
				}
				done <- rep
			}()
			select {
			case rep := <-done:
				if finding(rep, "STATE_NOT_COMMITTED").Code == "" || !strings.Contains(log.String(), "not a regular file in its own place") {
					t.Errorf("the report: %+v\n%s", rep.Findings, log.String())
				}
			case <-time.After(time.Minute):
				t.Fatal("the apply does not end")
			}
			if after := f.state(); after != before {
				t.Errorf("the shared state is %s, and was %s", after, before)
			}
		})
	}
}

// A retry reads the private state twice more, before and after the refresh;
// the plan reads it for what an approval binds.
func TestTheStateOfAPlanIsReadInItsOwnPlace(t *testing.T) {
	root, elsewhere := t.TempDir(), t.TempDir()
	const workspace = "w"
	if err := os.WriteFile(filepath.Join(elsewhere, stateFile), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, stateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(root, stateDir, workspace)); err != nil {
		t.Fatal(err)
	}
	if data, err := readState(root, statePath(root, workspace)); err == nil {
		t.Errorf("read %q through a directory that is a link", data)
	}
}
