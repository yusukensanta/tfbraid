//go:build unix

package tx

import (
	"errors"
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

// Recover writes the private state again after an engine ran there. A link
// that was left under the name goes, and what it leads to stays as it is.
func TestTheStateOfARecoverIsWrittenInItsOwnPlace(t *testing.T) {
	for _, workspace := range []string{"default", "w"} {
		for name, data := range map[string][]byte{"a state": []byte("{}"), "none": nil} {
			root, elsewhere := t.TempDir(), filepath.Join(t.TempDir(), "of the job")
			at := statePath(root, workspace)
			if err := errors.Join(os.WriteFile(elsewhere, []byte("mine"), 0o600), os.MkdirAll(filepath.Dir(at), 0o700), os.Symlink(elsewhere, at)); err != nil {
				t.Fatal(err)
			}
			var err error
			if data == nil {
				err = removeState(root, workspace)
			} else {
				err = replaceState(root, workspace, data)
			}
			if err != nil {
				t.Fatal(err)
			}
			if have, err := os.ReadFile(elsewhere); err != nil || string(have) != "mine" {
				t.Errorf("%s, %s: the file of the job has %q, %v", workspace, name, have, err)
			}
			info, err := os.Lstat(at)
			if data == nil && !errors.Is(err, os.ErrNotExist) || data != nil && (err != nil || !info.Mode().IsRegular()) {
				t.Errorf("%s, %s: under the name is %v, %v", workspace, name, info, err)
			}
		}
	}
}

// The same from end to end: after each import, the state is a link to a file
// of the job that holds what the engine wrote. Recover does not take the
// object, wants to write the state from before, and must neither write through
// the link nor take a state that it cannot read for an empty one.
func TestRecoverWritesThroughNoLink(t *testing.T) {
	for name, swap := range map[string]string{
		"a link":  `mv terraform.tfstate "$ELSEWHERE"; ln -s "$ELSEWHERE" terraform.tfstate`,
		"no file": `mv terraform.tfstate "$ELSEWHERE"`,
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newSettingsFixture(t, stubUS, map[string]string{policyFile: importsChecked + "[name]\n"})
			f.branch("other", map[string]string{"q.tf": stubObject("q", inUS)})
			f.c = &lossy{Coordinator: f.c, lost: []string{"stub_object.q"}}
			id := f.dies(f.options("other"))
			p.will("us", "named")
			elsewhere := filepath.Join(t.TempDir(), "state")
			script := "#!/bin/sh\nELSEWHERE='" + elsewhere + "'\n'" + f.bin + "' \"$@\" || exit\nif [ \"$1\" = import ]; then\n  " + swap + "\n  cp \"$ELSEWHERE\" \"$ELSEWHERE.was\"\nfi\n"
			f.bin = filepath.Join(t.TempDir(), "engine")
			if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			before := f.raw()
			_, err := f.recover(id, 24*time.Hour)
			if err == nil || !strings.Contains(err.Error(), "read the private state") {
				t.Errorf("recover: %v", err)
			}
			if f.raw() != before {
				t.Errorf("the shared state was written: %s", f.raw())
			}
			now, err1 := os.ReadFile(elsewhere)
			was, err2 := os.ReadFile(elsewhere + ".was")
			if err := errors.Join(err1, err2); err != nil || string(now) != string(was) {
				t.Errorf("the file of the job was written: %v\n%s", err, now)
			}
		})
	}
}
