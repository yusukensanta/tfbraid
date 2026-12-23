package tx

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

type fakeEngine bool

func (f fakeEngine) Untested() bool { return bool(f) }
func (f fakeEngine) String() string { return "terraform 9.9.9" }

func TestUntestedEngine(t *testing.T) {
	if untestedEngine(fakeEngine(false), false) != nil || untestedEngine(fakeEngine(true), true) != nil {
		t.Error("a tested or an allowed engine was refused")
	}
	if f := untestedEngine(fakeEngine(true), false); f == nil || f.Code != "UNSUPPORTED" || !strings.Contains(f.Message, "terraform 9.9.9") {
		t.Errorf("%+v", f)
	}
}

func TestJournal(t *testing.T) {
	e := func(typ, address, action, id string) coord.Event {
		ev := coord.Event{Type: typ, Address: address, Action: action, IDValue: id}
		if id != "" {
			ev.IDKey = "id"
		}
		return ev
	}
	got := journal([]coord.Event{
		e("apply_start", "created", "create", ""), e("apply_complete", "created", "create", "new"),
		e("apply_start", "creating", "create", ""),
		e("apply_start", "failed", "create", ""), e("apply_errored", "failed", "create", ""),
		e("apply_start", "updated", "update", "old"), e("apply_complete", "updated", "update", "old"),
		e("apply_start", "updating", "update", "old"),
		e("apply_start", "deleted", "delete", "old"), e("apply_complete", "deleted", "delete", ""),
		e("apply_start", "replaced", "delete", "old"), e("apply_complete", "replaced", "delete", ""),
		e("apply_start", "replaced", "create", ""), e("apply_complete", "replaced", "create", "new"),
		e("apply_start", "replacing", "delete", "old"), e("apply_complete", "replacing", "delete", ""),
		e("apply_start", "replacing", "create", ""),
		e("apply_start", "created first", "create", ""), e("apply_complete", "created first", "create", "new"),
		e("apply_start", "created first", "delete", "old"),
	})
	want := map[string]journalled{
		"created": {started: true, idKey: "id", id: "new"}, "creating": {started: true, doubt: true},
		"failed": {started: true, doubt: true, errored: true}, "updated": {started: true}, "updating": {started: true},
		"deleted": {started: true}, "replaced": {started: true, idKey: "id", id: "new"},
		"replacing": {started: true, doubt: true}, "created first": {started: true, idKey: "id", id: "new"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// dies applies the branch and stops like a process that is killed when the
// engine has ended: nothing is committed, and its private state is gone.
func (f *applyFixture) dies(opt ApplyOptions) (id string) {
	f.t.Helper()
	done := make(chan struct{})
	opt.died = runtime.Goexit
	go func() {
		defer close(done)
		Apply(ctx, opt)
	}()
	<-done
	reg, _, err := f.c.Load(ctx)
	if err != nil || len(reg.Txs) != 1 || reg.Txs[0].Status != registry.Applying {
		f.t.Fatalf("registry after the death: %+v, %v", reg.Txs, err)
	}
	return reg.Txs[0].ID
}

func (f *applyFixture) recover(id string, later time.Duration) (report.Report, error) {
	return Recover(ctx, RecoverOptions{
		Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Now: func() time.Time { return time.Now().Add(later) },
	})
}

func createdID(t *testing.T, c coord.Coordinator, tx, address string) string {
	t.Helper()
	events, err := c.Events(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Type == "apply_complete" && e.Address == address && e.Action == "create" {
			return e.IDValue
		}
	}
	t.Fatalf("no create of %s in %+v", address, events)
	return ""
}

const twoNew = `resource "terraform_data" "ok" { input = "ok1" }
resource "terraform_data" "bad" { input = "bad1" }
`

func TestRecoverAfterDeath(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	before := f.state()
	id := f.dies(f.options("pr"))
	if got := f.state(); got != before {
		t.Fatalf("the dead process left something in the state: %s", got)
	}
	created := createdID(t, f.c, id, "terraform_data.ok")

	if _, err := f.recover(id, 0); err == nil || !strings.Contains(err.Error(), "APPLYING") {
		t.Errorf("recovering a transaction with a live lease: %v", err)
	}
	rep, err := f.recover(id, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// The objects that were created are in the state again, under the IDs
	// that the journal recorded. Their attributes come with the retry.
	if got := f.attribute("ok", "id"); got != created {
		t.Errorf("ok has ID %q, the created object has %q", got, created)
	}
	if rep.Transaction.Status != "PARTIAL" || rep.Result != report.NeedsAttention || rep.Findings[0].Code != "PARTIAL_APPLY" ||
		rep.Findings[0].NextActions[0].Action != "retry" {
		t.Errorf("%+v %+v", rep, rep.Findings)
	}
	if f.status(id) != registry.Partial {
		t.Errorf("status = %s", f.status(id))
	}

	// The retry finishes the same transaction, and creates nothing twice.
	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	if got := f.attribute("ok", "id"); got != created {
		t.Errorf("ok was created again: ID %q, was %q", got, created)
	}
	if got := f.state(); !strings.Contains(got, "d=d1") || !strings.Contains(got, "ok=ok1") || !strings.Contains(got, "bad=bad1") {
		t.Errorf("state: %s", got)
	}
	for _, w := range again.Writes {
		if w.Action == "create" {
			t.Errorf("the retry creates %s", w.Address)
		}
	}
}

// dropping loses the record of one event, as when the coordinator cannot be
// reached at that moment.
type dropping struct {
	coord.Coordinator
	typ, address string
}

func (d *dropping) AppendEvent(ctx context.Context, id string, e coord.Event) error {
	if e.Type == d.typ && e.Address == d.address {
		return errors.New("not reachable")
	}
	return d.Coordinator.AppendEvent(ctx, id, e)
}

func TestRecoverLeavesDoubtToAPerson(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"new.tf": twoNew})
	opt := f.options("pr")
	opt.Coordinator = &dropping{f.c, "apply_complete", "terraform_data.bad"}
	id := f.dies(opt)

	rep, err := f.recover(id, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	fd := rep.Findings[0]
	if rep.Result != report.NeedsAttention || fd.Code != "IN_DOUBT" || strings.Join(fd.Addresses, " ") != "terraform_data.bad" ||
		fd.NextActions[0].Action != "ask_human" || f.status(id) != registry.Quarantined {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	// The process that held it is shut out, should it wake up: it must not
	// record an end for what a person is now looking at.
	reg, _, _ := f.c.Load(ctx)
	if _, err := registry.Advance(reg, id, 1, registry.Committed, time.Now(), registry.DefaultOptions()); !errors.Is(err, registry.ErrStaleEpoch) {
		t.Errorf("the old holder can still finish the transaction: %v", err)
	}
	// What is known was recovered all the same.
	if got := f.attribute("ok", "id"); got == "" || f.attribute("bad", "id") != "" {
		t.Errorf("state: ok has ID %q, bad has ID %q", got, f.attribute("bad", "id"))
	}
	// Nobody else gets the resource while it is in doubt.
	if rep := f.apply(f.options("pr")); rep.Result != report.Blocked {
		t.Errorf("%+v", rep)
	}
	if rep, err := f.recover(id, 10*time.Minute); err != nil || rep.Findings[0].Code != "IN_DOUBT" {
		t.Errorf("a second run: %+v, %v", rep, err)
	}
	released, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Release: true})
	if err != nil || released.Transaction.Status != "LANDED" || f.status(id) != registry.Landed {
		t.Errorf("%+v, %v", released, err)
	}
}

// unreachable stops accepting changes of the registry at some point.
type unreachable struct {
	coord.Coordinator
	down bool
}

func (c *unreachable) Swap(ctx context.Context, v coord.Version, next registry.Registry) error {
	if c.down {
		return errors.New("not reachable")
	}
	return c.Coordinator.Swap(ctx, v, next)
}

// The state was pushed, and then the log could not be written. Recover finds
// everything in place and records that.
func TestRecoverAfterTheCommit(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	opt := f.options("pr")
	store := &unreachable{Coordinator: f.c}
	opt.Coordinator = store
	opt.died = func() { store.down = true }
	rep, err := Apply(ctx, opt)
	if err == nil || rep.Result != report.NeedsAttention {
		t.Fatalf("%+v, %v", rep, err)
	}
	id := rep.Transaction.ID
	if f.status(id) != registry.Applying || !strings.Contains(f.state(), "d=d1") {
		t.Fatalf("status %s, state %s", f.status(id), f.state())
	}
	created := f.attribute("ok", "id")

	recovered, err := f.recover(id, 10*time.Minute)
	if err != nil || recovered.Result != report.OK || recovered.Transaction.Status != "COMMITTED" || f.status(id) != registry.Committed {
		t.Fatalf("%+v %+v, %v", recovered, recovered.Findings, err)
	}
	if got := f.attribute("ok", "id"); got != created || !strings.Contains(f.state(), "ok=ok1") {
		t.Errorf("recover changed a state that was right: %s", f.state())
	}
	if _, err := f.recover(id, 10*time.Minute); err == nil {
		t.Error("recovering a committed transaction succeeded")
	}
}
