//go:build unix

package tx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// The tests in this file are about a plan that writes nothing and still has a
// footprint: a block changes that no plan shows, so the change holds the whole state. The
// engine runs for it, and what stands where its state belongs afterwards is
// read by an apply and by a rollback alike (issue 226): before, an apply did
// not read it there.

// versionBlock is a file with a block whose change makes a change hold the
// whole state, and for which every plan is made with a refresh and is then
// applied, with whatever it has to write.
const versionBlock = "terraform {\n  required_version = \">= 1.0\"\n}\n"

// aPipeForTheState is what code of a change does in place of the state of
// the engine, after the engine has run.
const aPipeForTheState = "    \"$engine\" \"$@\" || exit\n    rm -f terraform.tfstate; mkfifo terraform.tfstate\n    exit 0\n"

func (f *applyFixture) sharedFile() string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "terraform.tfstate"))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

// notCommittedAndHeld requires the report of a run whose state could not be
// read: nothing is committed, and the transaction is APPLIED and keeps its
// footprint.
func (f *applyFixture) notCommittedAndHeld(rep report.Report, before, log string) {
	f.t.Helper()
	fd := finding(rep, "STATE_NOT_COMMITTED")
	if rep.Result != report.NeedsAttention || rep.ExitCode() != 4 || !fd.Blocking || rep.Transaction == nil || rep.Transaction.Status != "APPLIED" {
		f.t.Fatalf("the report: %+v %+v\n%s", rep, rep.Findings, log)
	}
	if !strings.Contains(log, "not a regular file in its own place") {
		f.t.Errorf("the log does not say why:\n%s", log)
	}
	if f.status(rep.Transaction.ID) != registry.Applied {
		f.t.Errorf("the transaction is %s", f.status(rep.Transaction.ID))
	}
	if after := f.sharedFile(); after != before {
		f.t.Errorf("the shared state was written:\n%s\nwas:\n%s", after, before)
	}
}

func TestReservedApplyThatWritesNothingReadsTheStateOfItsEngine(t *testing.T) {
	engineBinary(t)
	t.Run("a state that cannot be read is reported", func(t *testing.T) {
		f := newApplyFixture(t)
		f.branch("same", map[string]string{"v.tf": versionBlock})
		f.wrapped(aPipeForTheState)
		before := f.sharedFile()
		opt := f.options("same")
		var log lockedBuffer
		opt.Log = &log
		rep := f.apply(opt)
		if len(rep.Writes) != 0 {
			t.Fatalf("the plan writes: %+v", rep.Writes)
		}
		f.notCommittedAndHeld(rep, before, log.String())
	})
	t.Run("one that can be read is committed in silence", func(t *testing.T) {
		f := newApplyFixture(t)
		f.branch("same", map[string]string{"v.tf": versionBlock})
		before := f.sharedFile()
		rep := f.apply(f.options("same"))
		if rep.Result != report.OK || len(rep.Writes) != 0 || len(rep.Findings) != 0 || rep.Transaction == nil || rep.Transaction.Status != "COMMITTED" {
			t.Fatalf("the report: %+v %+v", rep, rep.Findings)
		}
		// Nothing was to be written, so nothing is pushed: the file is the
		// one that was there.
		if after := f.sharedFile(); after != before {
			t.Errorf("the shared state was written:\n%s\nwas:\n%s", after, before)
		}
	})
}

func TestReservedRollbackThatWritesNothingReadsTheStateOfItsEngine(t *testing.T) {
	engineBinary(t)
	// The first run of the rollback does all of it, and its engine says that
	// it failed. The second run has nothing left to write.
	undone := func(t *testing.T) (f *applyFixture, opt RollbackOptions, id string) {
		f = newApplyFixture(t)
		f.branch("x", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" }`, "v.tf": versionBlock})
		x := f.appliedAndLanded("x")
		engine := f.bin
		f.wrapped("    \"$engine\" \"$@\"\n    exit 1\n")
		opt = f.rollbackOptions(x)
		rep := f.rollback(opt)
		if rep.Transaction == nil || rep.Transaction.Status != "PARTIAL" || !strings.Contains(f.state(), "d=d0") {
			t.Fatalf("the first run: %+v %+v, %s", rep, rep.Findings, f.state())
		}
		f.bin = engine
		return f, f.rollbackOptions(x), rep.Transaction.ID
	}
	t.Run("a state that cannot be read is reported", func(t *testing.T) {
		f, _, id := undone(t)
		f.wrapped(aPipeForTheState)
		opt := f.rollbackOptions(f.tx(id).Reverts)
		before := f.sharedFile()
		var log lockedBuffer
		opt.Log = &log
		rep := f.rollback(opt)
		if len(rep.Writes) != 0 || rep.Transaction == nil || rep.Transaction.ID != id {
			t.Fatalf("the second run: %+v %+v", rep, rep.Findings)
		}
		f.notCommittedAndHeld(rep, before, log.String())
	})
	t.Run("one that can be read is committed in silence", func(t *testing.T) {
		f, opt, id := undone(t)
		before := f.sharedFile()
		rep := f.rollback(opt)
		if rep.Result != report.OK || len(rep.Writes) != 0 || finding(rep, "STATE_NOT_COMMITTED").Code != "" ||
			rep.Transaction == nil || rep.Transaction.ID != id || rep.Transaction.Status != "COMMITTED" {
			t.Fatalf("the report: %+v %+v", rep, rep.Findings)
		}
		if after := f.sharedFile(); after != before {
			t.Errorf("the shared state was written:\n%s\nwas:\n%s", after, before)
		}
	})
}
