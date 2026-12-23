package tx

import (
	"context"
	"errors"
	"os"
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
	planned := f.recorded(id)
	for name, w := range planned {
		if w.Outcome != "" || w.AfterDigest != "" || (w.BeforeDigest == "") != (name != "d") {
			t.Fatalf("%s: the dead process recorded %+v", name, w)
		}
	}
	// If the log cannot take how the writes went, recover says so and does not
	// end the transaction: the state is safe, and it is run again.
	_, err := Recover(ctx, RecoverOptions{
		Dir: f.root, Engine: f.bin, Coordinator: &forgetful{Coordinator: f.c, fails: []int{1}}, TxID: id,
		Now: func() time.Time { return time.Now().Add(10 * time.Minute) },
	})
	if err == nil || !strings.Contains(err.Error(), "could not be recorded") || f.status(id) != registry.Quarantined {
		t.Fatalf("recover without a log for the writes: %v, status %s", err, f.status(id))
	}
	if got := f.attribute("ok", "id"); got != created {
		t.Errorf("the state was not made safe first: ok has ID %q, the created object has %q", got, created)
	}
	if got := f.recorded(id); !reflect.DeepEqual(got, planned) {
		t.Errorf("recorded %+v", got)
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
	// The log says how the writes went, and what the state has there now.
	// What was there before the transaction stays on record.
	for name, w := range f.recorded(id) {
		if w.Outcome != "applied" || w.AfterDigest != f.digest(name) || w.BeforeDigest != planned[name].BeforeDigest {
			t.Errorf("%s after recover: recorded %+v, the state has %q", name, w, f.digest(name))
		}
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
	// The retry continues the record. Before the transaction there was no ok
	// and no bad, whatever recover put into the state.
	for name, w := range f.recorded(id) {
		if w.Outcome != "applied" || w.AfterDigest != f.digest(name) || w.BeforeDigest != planned[name].BeforeDigest {
			t.Errorf("%s after the retry: recorded %+v, the state has %q", name, w, f.digest(name))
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
	// The log says which write is in doubt, and how the other one went.
	inDoubt := func(when string) {
		t.Helper()
		recorded := f.recorded(id)
		if w := recorded["bad"]; w.Outcome != "in_doubt" || w.AfterDigest != "" || w.BeforeDigest != "" {
			t.Errorf("%s: bad: recorded %+v", when, w)
		}
		if w := recorded["ok"]; w.Outcome != "applied" || w.AfterDigest == "" || w.AfterDigest != f.digest("ok") {
			t.Errorf("%s: ok: recorded %+v, the state has %q", when, w, f.digest("ok"))
		}
	}
	inDoubt("after recover")
	// The old holder cannot replace that either, with what it believes.
	believed := []coord.Write{{Address: "terraform_data.bad", Action: "create", RollbackClass: "reversible", Outcome: "applied"}}
	if err := f.c.RecordWrites(ctx, id, 1, believed); !errors.Is(err, coord.ErrStaleEpoch) {
		t.Errorf("the old holder can still record its writes: %v", err)
	}
	inDoubt("after the old holder woke up")
	// Nobody else gets the resource while it is in doubt.
	if rep := f.apply(f.options("pr")); rep.Result != report.Blocked {
		t.Errorf("%+v", rep)
	}
	if rep, err := f.recover(id, 10*time.Minute); err != nil || rep.Findings[0].Code != "IN_DOUBT" {
		t.Errorf("a second run: %+v, %v", rep, err)
	}
	inDoubt("after a second run")
	released, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Release: true})
	if err != nil || released.Transaction.Status != "LANDED" || f.status(id) != registry.Landed {
		t.Errorf("%+v, %v", released, err)
	}
	// The person has dealt with it. tfbraid has not seen how, so the log goes
	// on saying that it does not know.
	inDoubt("after the release")
}

// epochs notes the epochs at which writes are recorded.
type epochs struct {
	coord.Coordinator
	recorded []int64
}

func (c *epochs) RecordWrites(ctx context.Context, id string, epoch int64, writes []coord.Write) error {
	c.recorded = append(c.recorded, epoch)
	return c.Coordinator.RecordWrites(ctx, id, epoch, writes)
}

// A person releases a transaction that nobody recovered. Release looks at
// nothing, so the log says of every write that its end is not known.
func TestReleaseRecordsWhatIsNotResolved(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	id := f.dies(f.options("pr"))
	planned := f.recorded(id)
	if len(planned) != 3 || planned["d"].BeforeDigest == "" {
		t.Fatalf("recorded %+v", planned)
	}
	later := func() time.Time { return time.Now().Add(10 * time.Minute) }

	// Looking records nothing.
	if _, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Show: true, Now: later}); err != nil {
		t.Fatal(err)
	}
	if got := f.recorded(id); !reflect.DeepEqual(got, planned) || f.status(id) != registry.Quarantined {
		t.Errorf("after -show: status %s, recorded %+v", f.status(id), got)
	}

	// Without the record, the transaction is not released.
	_, err := Recover(ctx, RecoverOptions{Coordinator: &forgetful{Coordinator: f.c, fails: []int{1}}, TxID: id, Release: true, Now: later})
	if err == nil || !strings.Contains(err.Error(), "not released") || f.status(id) != registry.Quarantined {
		t.Fatalf("a release without a log for the writes: %v, status %s", err, f.status(id))
	}
	if got := f.recorded(id); !reflect.DeepEqual(got, planned) {
		t.Errorf("recorded %+v", got)
	}

	store := &epochs{Coordinator: f.c}
	released, err := Recover(ctx, RecoverOptions{Coordinator: store, TxID: id, Release: true, Now: later})
	if err != nil || released.Transaction.Status != "LANDED" || f.status(id) != registry.Landed {
		t.Fatalf("%+v, %v", released, err)
	}
	// The process that held it, at epoch 1, was shut out before the record was
	// written, not only when the transaction ended.
	if len(store.recorded) != 1 || store.recorded[0] < 2 {
		t.Errorf("the writes were recorded at the epochs %v", store.recorded)
	}
	want := map[string]coord.Write{}
	for name, w := range planned {
		w.Outcome = "in_doubt"
		want[name] = w
	}
	if got := f.recorded(id); !reflect.DeepEqual(got, want) {
		t.Errorf("after the release:\ngot  %+v\nwant %+v", got, want)
	}
	if err := f.c.RecordWrites(ctx, id, 1, nil); !errors.Is(err, coord.ErrStaleEpoch) {
		t.Errorf("the old holder can still record its writes: %v", err)
	}
	if got := f.recorded(id); !reflect.DeepEqual(got, want) {
		t.Errorf("after the old holder woke up: %+v", got)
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

// The backend refused the state, and the apply kept none of its own
// (TestApplyKeepsNoStateWhenThePushIsRefused). Recover needs none: it works as
// after the death of the process, from the journal and from reality, for what
// was created, updated, and deleted.
func TestRecoverAfterARefusedPush(t *testing.T) {
	f := newApplyFixture(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	opt := f.options(f.mixed())
	var down string
	opt.Engine, down = f.offline()
	rep := f.apply(opt)
	if rep.Result != report.NeedsAttention || rep.Findings[0].Code != "STATE_NOT_COMMITTED" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	id := rep.Transaction.ID
	created := map[string]string{"ok": createdID(t, f.c, id, "terraform_data.ok"), "bad": createdID(t, f.c, id, "terraform_data.bad")}
	planned := f.recorded(id)

	// Until its lease runs out, the process that applied may still be at work.
	if _, err := f.recover(id, 0); err == nil || !strings.Contains(err.Error(), "APPLIED") {
		t.Errorf("recovering a transaction with a live lease: %v", err)
	}
	// While the backend refuses, recover cannot commit either. It says so, and
	// the transaction stays to be recovered.
	later := func() time.Time { return time.Now().Add(10 * time.Minute) }
	_, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: opt.Engine, Coordinator: f.c, TxID: id, Now: later})
	if err == nil || !strings.Contains(err.Error(), "commit the recovered state") || f.status(id) != registry.Quarantined {
		t.Fatalf("recover without a backend: %v, status %s", err, f.status(id))
	}
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	recovered, err := f.recover(id, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Nothing is in doubt. The objects that were created are in the shared
	// state under the IDs of the journal. terraform_data has no object outside
	// the state, so reading d and f again finds what the state had: their
	// update and delete are left to the retry, like the attributes of what was
	// imported. A resource with a real object is read as it is now.
	if recovered.Result != report.NeedsAttention || len(recovered.Findings) != 1 || recovered.Findings[0].Code != "PARTIAL_APPLY" ||
		recovered.Findings[0].NextActions[0].Action != "retry" || recovered.Transaction.Status != "PARTIAL" || f.status(id) != registry.Partial {
		t.Fatalf("%+v %+v", recovered, recovered.Findings)
	}
	for name, want := range created {
		if got := f.attribute(name, "id"); got != want {
			t.Errorf("%s has ID %q, the created object has %q", name, got, want)
		}
	}
	for name, w := range f.recorded(id) {
		if w.Outcome != "applied" || w.BeforeDigest != planned[name].BeforeDigest || w.AfterDigest != f.digest(name) {
			t.Errorf("%s after recover: recorded %+v, the state has %q", name, w, f.digest(name))
		}
	}

	// The retry finishes the same transaction, and creates nothing twice.
	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	for _, w := range again.Writes {
		if w.Action == "create" {
			t.Errorf("the retry creates %s", w.Address)
		}
	}
	for name, want := range created {
		if got := f.attribute(name, "id"); got != want {
			t.Errorf("%s was created again: ID %q, was %q", name, got, want)
		}
	}
	if got := f.state(); got != "a=a0 b=b0 bad=bad1 d=d1 e=e0 ok=ok1 both=d0+e0" || f.attribute("f", "id") != "" {
		t.Errorf("state: %s, f has ID %q", got, f.attribute("f", "id"))
	}
	// Recover and the retry had the state in private workspaces, too.
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("left in the temporary directory: %v", left)
	}
}

// What recover cannot rebuild once the private state is gone, after a refused
// push as after a crash: the replacement of a resource that has no object
// outside the state, as terraform_data has none. Reading it again finds the
// object that the state has, which the apply destroyed, and the journal names
// the new one. Recover does not choose between them: a person does, with the
// ID in the journal and without the attributes that only the private state had.
func TestRecoverAfterARefusedPushLeavesAReplacementInDoubt(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("replaced", map[string]string{"d.tf": "resource \"terraform_data\" \"d\" {\n  input            = \"d0\"\n  triggers_replace = \"again\"\n}\n"})
	old := f.attribute("d", "id")
	opt := f.options("replaced")
	var down string
	opt.Engine, down = f.offline()
	rep := f.apply(opt)
	if rep.Result != report.NeedsAttention || rep.Findings[0].Code != "STATE_NOT_COMMITTED" || writes(rep) != "d replace diff" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	id := rep.Transaction.ID
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	recovered, err := f.recover(id, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	fd := recovered.Findings[0]
	if recovered.Result != report.NeedsAttention || fd.Code != "IN_DOUBT" || strings.Join(fd.Addresses, " ") != "terraform_data.d" ||
		fd.NextActions[0].Action != "ask_human" || f.status(id) != registry.Quarantined {
		t.Fatalf("%+v %+v", recovered, recovered.Findings)
	}
	// The state still has the object that is gone. The new one is known by
	// its ID, which the finding names.
	created := createdID(t, f.c, id, "terraform_data.d")
	if got := f.attribute("d", "id"); got != old || created == old || !strings.Contains(fd.Message, created) {
		t.Errorf("d has ID %q, had %q, and the journal has %q: %s", got, old, created, fd.Message)
	}
	if w := f.recorded(id)["d"]; w.Outcome != "in_doubt" {
		t.Errorf("recorded %+v", w)
	}
}
