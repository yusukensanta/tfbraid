//go:build unix

package tx

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// lateAfterTheFirstLine is a log that says when its first line was written:
// from then on the clock of the test is an hour ahead.
type lateAfterTheFirstLine struct{ late *atomic.Bool }

func (w lateAfterTheFirstLine) Write(p []byte) (int, error) {
	w.late.Store(true)
	return len(p), nil
}

// An apply is told to continue a transaction (-tx) that another apply has:
// it is APPLYING, and its lease is alive, so the answer for a QUARANTINED
// transaction from before the plan does not come. That other apply falls
// silent, and its lease runs out while this one plans. The reservation finds
// the transaction QUARANTINED. The apply ends as it would have before the
// plan: blocked (exit code 3), with IN_DOUBT and recover as the next action,
// and not with the error of a registry that refuses the step. Nothing is
// reserved or applied, and the registry and the journal are as they were.
func TestLeaseRunsOutWhileTheRetryIsPlanned(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	touch := func() {
		t.Helper()
		if err := os.WriteFile(ready, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, wait := range []time.Duration{0, time.Second} {
		touch()
		f := newAlikeFixture(t, replaced(ready, "t0"))
		f.branch("pr", map[string]string{"bad.tf": replaced(ready, "t1")["bad.tf"]})
		if err := os.Remove(ready); err != nil {
			t.Fatal(err)
		}
		id := f.partial("pr").Transaction.ID
		// Another apply goes on with it, and has it for 30 seconds more.
		if _, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
			reg.Txs = append([]registry.Tx(nil), reg.Txs...)
			for i := range reg.Txs {
				if reg.Txs[i].ID == id {
					reg.Txs[i].Status, reg.Txs[i].LeaseUntil = registry.Applying, time.Now().Add(30*time.Second)
				}
			}
			return reg, nil
		}); err != nil {
			t.Fatal(err)
		}
		touch() // the apply would go through, if it were let
		var late atomic.Bool
		opt := f.options("pr")
		opt.PRRef, opt.TxID, opt.Wait = "", id, wait
		opt.Log = lateAfterTheFirstLine{&late}
		opt.Now = func() time.Time {
			if late.Load() {
				return time.Now().Add(time.Hour)
			}
			return time.Now()
		}
		state, stored, attempts := f.raw(), f.txs(), len(f.attempts())
		events, err := f.c.Events(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		rep, err := Apply(ctx, opt)
		if !late.Load() {
			t.Fatalf("wait %s: the apply logged nothing, so its clock never moved", wait)
		}
		if err != nil || rep.Command != "apply" || rep.Result != report.Blocked || rep.ExitCode() != 3 || len(rep.Findings) != 1 ||
			rep.Transaction == nil || rep.Transaction.ID != id || rep.Transaction.Status != "QUARANTINED" || len(rep.Writes)+len(rep.Footprint) != 0 {
			t.Fatalf("wait %s: %+v %+v, %v", wait, rep, rep.Findings, err)
		}
		fd := rep.Findings[0]
		if fd.Code != "IN_DOUBT" || !fd.Blocking ||
			!reflect.DeepEqual(fd.NextActions, []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", id}}}) ||
			!reflect.DeepEqual(fd.ConflictsWith, []report.TxRef{{Tx: id, Status: "QUARANTINED", PRRef: "o/r#pr"}}) ||
			fd.Message != "Transaction "+id+" is QUARANTINED: its apply was cut off, and nobody knows yet what it changed. "+
				"A plan was made, and nothing was reserved or applied. "+
				`"tfbraid recover `+id+`" finds out what it did and brings the state up to date; then run this command again.` {
			t.Errorf("wait %s: %+v", wait, fd)
		}
		validReport(t, rep)
		// Nothing was reserved: the registry is as it was, without a place
		// in the queue, and nothing was applied or journalled.
		reg, _, err := f.c.Load(ctx)
		if err != nil || !reflect.DeepEqual(reg.Txs, stored) || len(reg.Tickets) != 0 {
			t.Errorf("wait %s: the registry changed: %+v, %v", wait, reg, err)
		}
		if after, err := f.c.Events(ctx, id); err != nil || !reflect.DeepEqual(after, events) {
			t.Errorf("wait %s: the journal changed: %s, %v", wait, eventsOf(after[min(len(events), len(after)):], ""), err)
		}
		if f.raw() != state {
			t.Errorf("wait %s: the state changed", wait)
		}
		// The run is in the log as one that was blocked.
		if all := f.attempts(); len(all) != attempts+1 || all[len(all)-1].Outcome != coord.AttemptBlocked || all[len(all)-1].TxID != id {
			t.Errorf("wait %s: the runs: %+v", wait, all[attempts:])
		}
		// Recover is what goes on from here, as the finding says.
		if _, err := f.recover(id, time.Hour); err != nil || f.status(id) == registry.Quarantined || strings.Contains(string(f.status(id)), "APPLYING") {
			t.Errorf("wait %s: recover: %v; the transaction is %s", wait, err, f.status(id))
		}
	}
}

// atTheFirstLine is a log that runs a function when its first line is
// written, which is after the apply has read the registry for the first
// time and before it reserves.
type atTheFirstLine struct {
	once *sync.Once
	do   func()
}

func (w atTheFirstLine) Write(p []byte) (int, error) {
	w.once.Do(w.do)
	return len(p), nil
}

// Only QUARANTINED is translated where an apply that continues a transaction
// (-tx) reserves. Whatever else the transaction is at that moment, the
// registry answers the step as before, with its error: an apply that
// another one has with a live lease, one that was reserved and never begun,
// whose lease ran out, so that it is ABORTED, and one that is COMMITTED,
// LANDED or ABORTED. None of them gets the report of a transaction that is
// cut off, which would send the caller to recover for nothing. Nothing is
// reserved or applied, and the registry and the journal are as they were.
func TestOnlyAQuarantinedTransactionIsAnsweredWhereTheRetryReserves(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	touch := func() {
		t.Helper()
		if err := os.WriteFile(ready, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	touch()
	f := newAlikeFixture(t, replaced(ready, "t0"))
	f.branch("pr", map[string]string{"bad.tf": replaced(ready, "t1")["bad.tf"]})
	if err := os.Remove(ready); err != nil {
		t.Fatal(err)
	}
	id := f.partial("pr").Transaction.ID
	touch() // the apply would go through, if it were let
	set := func(status registry.Status, lease time.Time) {
		t.Helper()
		if _, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
			reg.Txs = append([]registry.Tx(nil), reg.Txs...)
			for i := range reg.Txs {
				if reg.Txs[i].ID == id {
					reg.Txs[i].Status, reg.Txs[i].LeaseUntil = status, lease
				}
			}
			return reg, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name   string
		status registry.Status
		lease  time.Duration
		// now is what the reservation takes the transaction for.
		now registry.Status
	}{
		{"APPLYING, with a live lease", registry.Applying, time.Hour, registry.Applying},
		{"RESERVED, its lease ran out", registry.Reserved, -time.Hour, registry.Aborted},
		{"COMMITTED", registry.Committed, 0, registry.Committed},
		{"LANDED", registry.Landed, 0, registry.Landed},
		{"ABORTED", registry.Aborted, 0, registry.Aborted},
	} {
		// Another apply has it while this one is asked, so the plan is made.
		set(registry.Applying, time.Now().Add(time.Hour))
		var stored []registry.Tx
		opt := f.options("pr")
		opt.PRRef, opt.TxID = "", id
		opt.Log = atTheFirstLine{new(sync.Once), func() {
			lease := time.Time{}
			if tt.lease != 0 {
				lease = time.Now().Add(tt.lease)
			}
			set(tt.status, lease)
			stored = f.txs()
		}}
		state := f.raw()
		events, err := f.c.Events(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		rep, err := Apply(ctx, opt)
		if stored == nil {
			t.Fatalf("%s: the apply logged nothing, so the transaction was never changed", tt.name)
		}
		if now, _ := registry.Expire(registry.Registry{Txs: stored}, time.Now()).Find(id); now.Status != tt.now {
			t.Fatalf("%s: the reservation takes the transaction for %s, want %s", tt.name, now.Status, tt.now)
		}
		// The error of the registry, which names the status that it found.
		if want := "reserve: reserve " + id + " in " + string(tt.now) + ": status does not allow this step"; err == nil || err.Error() != want || !errors.Is(err, registry.ErrTransition) {
			t.Errorf("%s: %+v %+v, %v", tt.name, rep, rep.Findings, err)
		}
		if finding(rep, "IN_DOUBT").Code != "" || rep.Result == report.Blocked || rep.Transaction != nil && rep.Transaction.Status == "QUARANTINED" {
			t.Errorf("%s: the report of a transaction that is cut off: %+v %+v", tt.name, rep, rep.Findings)
		}
		reg, _, err := f.c.Load(ctx)
		if err != nil || !reflect.DeepEqual(reg.Txs, stored) || len(reg.Tickets) != 0 {
			t.Errorf("%s: the registry changed: %+v, %v", tt.name, reg, err)
		}
		if after, err := f.c.Events(ctx, id); err != nil || !reflect.DeepEqual(after, events) {
			t.Errorf("%s: the journal changed: %s, %v", tt.name, eventsOf(after[min(len(events), len(after)):], ""), err)
		}
		if f.raw() != state {
			t.Errorf("%s: the state changed", tt.name)
		}
	}
}
