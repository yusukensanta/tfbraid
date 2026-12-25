package tx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/verify"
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
		// A type whose objects have nothing that the engine takes for an ID.
		e("apply_start", "nameless", "create", ""), e("apply_complete", "nameless", "create", ""),
		// A retry that began to create again what an earlier attempt created.
		e("apply_start", "again", "create", ""), e("apply_complete", "again", "create", "first"), e("apply_start", "again", "create", ""),
	})
	want := map[string]journalled{
		"created": {started: true, idKey: "id", id: "new", created: true}, "creating": {started: true, doubt: true},
		"failed": {started: true, doubt: true, errored: true}, "updated": {started: true}, "updating": {started: true},
		"deleted": {started: true}, "replaced": {started: true, idKey: "id", id: "new", created: true},
		"replacing": {started: true, doubt: true}, "created first": {started: true, idKey: "id", id: "new", created: true},
		"nameless": {started: true, doubt: true, created: true},
		"again":    {started: true, idKey: "id", id: "first", doubt: true},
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

func TestTypeOf(t *testing.T) {
	for address, want := range map[string]string{
		"aws_s3_bucket.b": "aws_s3_bucket", `aws_s3_bucket.b["k"]`: "aws_s3_bucket", "aws_s3_bucket.b[0]": "aws_s3_bucket",
		`module.m["a.b"].module.n[1].aws_iam_role.r["x.y[0]"]`: "aws_iam_role", "module.m.terraform_data.d": "terraform_data",
		"": "", "b": "", `b["k`: "",
	} {
		if got := typeOf(address); got != want {
			t.Errorf("%s: %q, want %q", address, got, want)
		}
	}
}

// lookupPolicy gives terraform_data a name, as a type has whose objects the
// cloud tells apart by it, and says by which ID an object is imported.
func lookupPolicy(template string) string {
	return "version: 1\nrules:\n  - type: terraform_data\n    natural_key: [input]\n    import_id: \"" + template + "\"\n"
}

// planOf is a plan with one resource change, as the plan JSON has it.
func planOf(t *testing.T, change string) func() (*tfjson.Plan, error) {
	t.Helper()
	var plan tfjson.Plan
	plan.UseJSONNumber(true)
	doc := `{"format_version": "1.2", "resource_changes": [{"address": "aws_s3_object.o", "mode": "managed", "type": "aws_s3_object", "name": "o", "change": ` + change + `}]}`
	if err := json.Unmarshal([]byte(doc), &plan); err != nil {
		t.Fatal(err)
	}
	return func() (*tfjson.Plan, error) { return &plan, nil }
}

// The ID that an object is imported by: the journalled one, or the template
// of its type with planned values, and with what the journal tells.
func TestImportID(t *testing.T) {
	policy := func(template string) *verify.Policy {
		return must(verify.Parse([]byte("version: 1\nrules:\n  - type: aws_s3_object\n    import_id: \"" + template + "\"\n")))
	}
	const create = `{"actions": ["create"], "before": null,
		"after": {"bucket": "b1", "key": "dir/file", "version": 7, "kms": "hunter2", "tags": {"a": "b"}},
		"after_unknown": {"id": true, "etag": true}, "after_sensitive": {"kms": true}}`
	made := journalled{started: true, idKey: "id", id: "the-id", created: true}
	tests := []struct {
		name, template string
		j              journalled
		plan           func() (*tfjson.Plan, error)
		want, err      string
	}{
		{"planned values", "{bucket}/{key}", made, planOf(t, create), "b1/dir/file", ""},
		{"a number", "{bucket}#{version}", made, planOf(t, create), "b1#7", ""},
		{"the ID of the journal, which no plan knows", "{bucket}:{id}", made, planOf(t, create), "b1:the-id", ""},
		{"the journal alone needs no plan", "x/{id}", made, func() (*tfjson.Plan, error) { t.Error("a plan was made"); return nil, nil }, "x/the-id", ""},
		{"another attribute that the journal names", "{name}", journalled{idKey: "name", id: "n1"}, planOf(t, create), "n1", ""},
		{"nothing journalled", "{bucket}:{id}", journalled{}, planOf(t, create), "", "id is not known before the apply"},
		{"not known before the apply", "{bucket}/{etag}", made, planOf(t, create), "", "etag is not known before the apply"},
		{"sensitive", "{bucket}/{kms}", made, planOf(t, create), "", "kms is sensitive"},
		{"no such attribute", "{bukket}", made, planOf(t, create), "", "bukket is not an attribute of the planned object"},
		{"not a single value", "{tags}", made, planOf(t, create), "", "tags is not an attribute of the planned object"},
		{"the plan fails", "{bucket}", made, func() (*tfjson.Plan, error) { return nil, errors.New("hunter2 is wrong") }, "", "bucket has no value to take: the change could not be planned"},
		{
			"the plan does not create it", "{bucket}", made,
			planOf(t, `{"actions": ["update"], "before": {"bucket": "b0"}, "after": {"bucket": "b1"}, "after_unknown": {}}`),
			"", "bucket has no value to take: a plan of the change does not create the resource",
		},
		{
			"the plan does not have it", "{bucket}", made,
			func() (*tfjson.Plan, error) { return &tfjson.Plan{}, nil }, "", "bucket has no value to take: a plan of the change does not have the resource",
		},
	}
	for _, tt := range tests {
		l := &lookup{policy: policy(tt.template), plan: tt.plan, logf: func(string, ...any) {}}
		got, err := l.importID("aws_s3_object.o", tt.j)
		if got != tt.want || (err == nil) != (tt.err == "") || err != nil && err.Error() != tt.err {
			t.Errorf("%s: %q, %v; want %q, %q", tt.name, got, err, tt.want, tt.err)
		}
	}
	// A type without a template is imported by the journalled ID, as ever.
	l := &lookup{policy: must(verify.Parse([]byte("version: 1\n"))), plan: func() (*tfjson.Plan, error) { t.Error("a plan was made"); return nil, nil }}
	if got, err := l.importID("aws_s3_object.o", made); got != "the-id" || err != nil {
		t.Errorf("without a template: %q, %v", got, err)
	}
	if got := l.templated([]string{"aws_s3_object.o"}); len(got) != 0 {
		t.Errorf("templated without a template: %v", got)
	}
	l.policy = policy("{key}")
	if got := l.templated([]string{"aws_s3_bucket.b", `module.m.aws_s3_object.o["k"]`}); !reflect.DeepEqual(got, []string{`module.m.aws_s3_object.o["k"]`}) {
		t.Errorf("templated: %v", got)
	}
}

// Whether the object that the state has at an address is the one that the
// configuration names.
func TestNamed(t *testing.T) {
	rule := verify.Rule{Type: "aws_x", NaturalKey: []string{"name", "vpc_id"}}
	change := func(doc string) *tfjson.Change {
		t.Helper()
		var c tfjson.Change
		if err := json.Unmarshal([]byte(doc), &c); err != nil {
			t.Fatal(err)
		}
		return &c
	}
	tests := []struct{ name, change, err string }{
		{"the same name", `{"before": {"name": "n", "vpc_id": "v", "size": 1}, "after": {"name": "n", "vpc_id": "v", "size": 2}}`, ""},
		{"another name", `{"before": {"name": "old", "vpc_id": "v"}, "after": {"name": "n", "vpc_id": "v"}}`, "its name is not the planned one"},
		{"another second part", `{"before": {"name": "n", "vpc_id": "v0"}, "after": {"name": "n", "vpc_id": "v"}}`, "its vpc_id is not the planned one"},
		{"an object that was read without its name", `{"before": {"name": null, "vpc_id": "v"}, "after": {"name": "n", "vpc_id": "v"}}`, "its name has no value"},
		{"a name that the plan does not know", `{"before": {"name": "n", "vpc_id": "v"}, "after": {"vpc_id": "v"}, "after_unknown": {"name": true}}`, "the planned name is not known before the apply"},
		{"a sensitive name", `{"before": {"name": "hunter2", "vpc_id": "v"}, "after": {"name": "hunter2", "vpc_id": "v"}, "before_sensitive": {"name": true}, "after_sensitive": {"name": true}}`, "its name is sensitive"},
		{"an object that the plan deletes", `{"before": {"name": "n", "vpc_id": "v"}, "after": null}`, "the planned name has no value"},
	}
	for _, tt := range tests {
		err := named(change(tt.change), rule)
		if (err == nil) != (tt.err == "") || err != nil && err.Error() != tt.err {
			t.Errorf("%s: %v, want %q", tt.name, err, tt.err)
		}
	}
}

// Recover looks only where the policy says that at most one object has the
// name and how to find it, and not for an object whose creation failed: that
// one can be incomplete, and an import would bring it back unmarked.
func TestLookupNeedsARuleAndACreateThatDidNotFail(t *testing.T) {
	rules := func(fields string) *verify.Policy {
		return must(verify.Parse([]byte("version: 1\nrules:\n  - type: aws_x\n" + fields)))
	}
	begun := journalled{started: true, doubt: true}
	failed := journalled{started: true, doubt: true, errored: true}
	tests := []struct {
		name   string
		policy *verify.Policy
		j      journalled
	}{
		{"no rule", must(verify.Parse([]byte("version: 1\n"))), begun},
		{"a natural key and no import ID", rules("    natural_key: [name]\n"), begun},
		{"an import ID and no natural key", rules("    import_id: \"{name}\"\n"), begun},
		{"a creation that failed", rules("    natural_key: [name]\n    import_id: \"{name}\"\n"), failed},
	}
	for _, tt := range tests {
		// Without an engine and without a plan: neither may be asked.
		l := &lookup{policy: tt.policy, plan: func() (*tfjson.Plan, error) {
			t.Errorf("%s: a plan was made", tt.name)
			return nil, errors.New("no plan")
		}}
		for _, exists := range []bool{false, true} {
			if seen, why := l.forDoubt("aws_x.a", tt.j, exists); seen != unsure || why != "" {
				t.Errorf("%s, in the state %t: %d %q", tt.name, exists, seen, why)
			}
		}
	}
}

// lossy loses the record of the end of some creations, as when the
// coordinator cannot be reached at that moment, and of others the ID that the
// end tells, as for a type whose objects have none that the engine knows.
type lossy struct {
	coord.Coordinator
	lost, blank []string
}

func (l *lossy) AppendEvent(ctx context.Context, id string, e coord.Event) error {
	if e.Type == "apply_complete" && e.Action == "create" {
		if slices.Contains(l.lost, e.Address) {
			return errors.New("not reachable")
		}
		if slices.Contains(l.blank, e.Address) {
			e.IDKey, e.IDValue = "", ""
		}
	}
	return l.Coordinator.AppendEvent(ctx, id, e)
}

// What the engines print on standard error, before they end with status 1,
// when the provider of an import has prepared it and then finds no object
// with the ID. Captured in December 2026 from Terraform 1.6.6 to 1.17.3 and
// OpenTofu 1.6.3 to 1.13.11, with a provider that was written for the
// purpose; the tests of package engine have the texts of all of them.
const (
	noObjectTerraform = `
Error: Cannot import non-existent remote object

While attempting to import an existing object to "%s", the
provider detected that no object exists with the given id. Only pre-existing
objects can be imported; check that the id is correct and that it is
associated with the provider's configured region or endpoint, or use
"terraform apply" to create a new remote object for this resource.

`
	noObjectOpenTofu = `
Error: Cannot import non-existent remote object

While attempting to import an existing object to "%s", the
provider detected that no object exists with the given id or identity. Only
pre-existing objects can be imported; check that the id or identity is
correct and that it is associated with the provider's configured region or
endpoint, or use "tofu apply" to create a new remote object for this
resource.

`
)

// noObject is what the engine of the test says about an import at address
// when no object has the ID.
func (f *applyFixture) noObject(address string) string {
	f.t.Helper()
	d, err := engine.Open(ctx, engineBinary(f.t), f.t.TempDir())
	if err != nil {
		f.t.Fatal(err)
	}
	if d.Kind == engine.OpenTofu {
		return fmt.Sprintf(noObjectOpenTofu, address)
	}
	return fmt.Sprintf(noObjectTerraform, address)
}

// answering puts a program in front of the engine of f. It notes every
// command and passes it on, except an import at one of the addresses in
// answers: that ends with status 1 and the given text on standard error, and
// the engine is not asked. terraform_data has no real object, so the engine
// itself finds whatever it is asked to import.
func (f *applyFixture) answering(answers map[string]string) (commands func() []string) {
	f.t.Helper()
	dir := f.t.TempDir()
	log := filepath.Join(dir, "commands")
	script := "#!/bin/sh\necho \"$*\" >> '" + log + "'\n"
	n := 0
	for address, text := range answers {
		n++
		file := filepath.Join(dir, fmt.Sprintf("answer%d", n))
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			f.t.Fatal(err)
		}
		script += fmt.Sprintf("if [ \"$1\" = import ]; then for a in \"$@\"; do if [ \"$a\" = '%s' ]; then cat '%s' >&2; exit 1; fi; done; fi\n", address, file)
	}
	script += "exec '" + f.bin + "' \"$@\"\n"
	f.bin = filepath.Join(dir, "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
	return func() []string {
		data, _ := os.ReadFile(log)
		os.Remove(log)
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

// readsOnly fails the test if the engine was asked for anything that can
// change a real resource. It returns the IDs that objects were imported by,
// by address, and how many plans were made.
func readsOnly(t *testing.T, commands []string) (imports map[string]string, plans int) {
	t.Helper()
	imports = map[string]string{}
	for _, line := range commands {
		switch args := strings.Fields(line); {
		case len(args) == 0:
		case args[0] == "import":
			if _, twice := imports[args[len(args)-2]]; twice {
				t.Errorf("a second import at one address: %s", line)
			}
			imports[args[len(args)-2]] = args[len(args)-1]
		case args[0] == "plan":
			plans++
		case args[0] == "apply" && slices.Contains(args, "-refresh-only"):
		case args[0] == "state" && (args[1] == "pull" || args[1] == "push"):
		case slices.Contains([]string{"version", "workspace", "init", "show"}, args[0]):
		default:
			t.Errorf("the engine was asked to: %s", line)
		}
	}
	return imports, plans
}

// recoverLogged runs recover on a dead transaction and returns what it
// printed, too.
func (f *applyFixture) recoverLogged(id string) (report.Report, string) {
	f.t.Helper()
	var log strings.Builder
	rep, err := Recover(ctx, RecoverOptions{
		Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Log: &log, Now: func() time.Time { return time.Now().Add(10 * time.Minute) },
	})
	if err != nil {
		f.t.Fatalf("recover: %v\n%s", err, log.String())
	}
	return rep, log.String()
}

// logged returns what the log has about a transaction: its entry in the
// registry, its journal, and the records of its writes.
func (f *applyFixture) logged(id string) (registered, history string) {
	f.t.Helper()
	events, err := f.c.Events(ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	writes, err := f.c.Writes(ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	reg, _, err := f.c.Load(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(must(json.Marshal(reg))), string(must(json.Marshal([]any{events, writes})))
}

// DESIGN.md 13.7: a create without a recorded end, of a type that has a
// natural key and an import ID. The object exists: recover finds it by the ID
// that the template gives, and nothing is left to a person.
func TestRecoverLooksForWhatWasBeingCreated(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{policyFile: lookupPolicy("found-{input}")})
	// d is replaced by an object of the same name.
	f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" {
  input            = "d0"
  triggers_replace = "again"
}`})
	opt := f.options("pr")
	opt.Coordinator = &lossy{Coordinator: f.c, lost: []string{"terraform_data.bad", "terraform_data.d"}}
	id := f.dies(opt)
	created := createdID(t, f.c, id, "terraform_data.ok")
	events, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if j := journal(events); !j["terraform_data.bad"].doubt || !j["terraform_data.d"].doubt || j["terraform_data.ok"].doubt {
		t.Fatalf("the journal: %+v", j)
	}

	commands := f.answering(nil)
	rep, log := f.recoverLogged(id)
	if rep.Result != report.NeedsAttention || rep.Transaction.Status != "PARTIAL" || len(rep.Findings) != 1 || rep.Findings[0].Code != "PARTIAL_APPLY" ||
		f.status(id) != registry.Partial {
		t.Fatalf("%+v %+v\n%s", rep, rep.Findings, log)
	}
	// The object in doubt is in the state, found by the ID of the template.
	// So is the one whose creation ended: its type is not imported by the ID
	// that the journal has.
	if got := f.attribute("bad", "id"); got != "found-bad1" {
		t.Errorf("bad has ID %q", got)
	}
	if got := f.attribute("ok", "id"); got != "found-ok1" || got == created {
		t.Errorf("ok has ID %q, and the journal has %q", got, created)
	}
	// Recover changed no real resource: it read, and it imported.
	imports, _ := readsOnly(t, commands())
	if want := map[string]string{"terraform_data.bad": "found-bad1", "terraform_data.ok": "found-ok1"}; !reflect.DeepEqual(imports, want) {
		t.Errorf("imported %v, want %v", imports, want)
	}
	// d has the planned name in the state already: at most one object has
	// it, so no other can be behind the create.
	for name, w := range f.recorded(id) {
		if w.Outcome != "applied" || w.AfterDigest != f.digest(name) || w.AfterDigest == "" {
			t.Errorf("%s: recorded %+v, the state has %q", name, w, f.digest(name))
		}
	}
	// The journal keeps what it has, and an import ID is in no log, report,
	// or message.
	if after, err := f.c.Events(ctx, id); err != nil || !reflect.DeepEqual(after, events) {
		t.Errorf("the journal changed: %+v, %v", after, err)
	}
	registered, history := f.logged(id)
	for where, text := range map[string]string{"the registry": registered, "the log": history, "the report": string(must(json.Marshal(rep))), "the output": log} {
		if strings.Contains(text, "found-") {
			t.Errorf("%s has an import ID: %s", where, text)
		}
	}
	if !strings.Contains(log, "terraform_data.bad exists") {
		t.Errorf("the output does not say what was found: %s", log)
	}

	// The retry finishes the same transaction and creates nothing.
	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	for _, w := range again.Writes {
		if w.Action == "create" {
			t.Errorf("the retry creates %s", w.Address)
		}
	}
	if got := f.state(); f.attribute("bad", "id") != "found-bad1" || !strings.Contains(got, "ok=ok1") || !strings.Contains(got, "bad=bad1") {
		t.Errorf("state: %s, bad has ID %q", got, f.attribute("bad", "id"))
	}
}

// The object was never created. The engine says of the import that there is
// no such object, and that is certain: nothing is left to a person, nothing
// is imported, and the retry creates the object, once.
func TestRecoverFindsThatNothingWasCreated(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{policyFile: lookupPolicy("found-{input}")})
	f.branch("pr", map[string]string{"new.tf": twoNew})
	opt := f.options("pr")
	opt.Coordinator = &lossy{Coordinator: f.c, lost: []string{"terraform_data.bad"}}
	id := f.dies(opt)

	commands := f.answering(map[string]string{"terraform_data.bad": f.noObject("terraform_data.bad")})
	rep, log := f.recoverLogged(id)
	if rep.Transaction.Status != "PARTIAL" || len(rep.Findings) != 1 || rep.Findings[0].Code != "PARTIAL_APPLY" ||
		!slices.Contains(rep.Findings[0].Addresses, "terraform_data.bad") || f.status(id) != registry.Partial {
		t.Fatalf("%+v %+v\n%s", rep, rep.Findings, log)
	}
	if got := f.attribute("bad", "id"); got != "" {
		t.Errorf("bad is in the state, with ID %q", got)
	}
	if got := f.attribute("ok", "id"); got != "found-ok1" {
		t.Errorf("ok has ID %q", got)
	}
	imports, _ := readsOnly(t, commands())
	if want := map[string]string{"terraform_data.bad": "found-bad1", "terraform_data.ok": "found-ok1"}; !reflect.DeepEqual(imports, want) {
		t.Errorf("asked to import %v, want %v", imports, want)
	}
	if !strings.Contains(log, "terraform_data.bad does not exist") || strings.Contains(log, "found-") {
		t.Errorf("the output: %s", log)
	}
	// The log says that the write did not happen, not that nobody knows.
	recorded := f.recorded(id)
	if w := recorded["bad"]; w.Outcome != "not_started" || w.AfterDigest != "" || w.BeforeDigest != "" {
		t.Errorf("bad: recorded %+v", w)
	}
	if w := recorded["ok"]; w.Outcome != "applied" || w.AfterDigest != f.digest("ok") {
		t.Errorf("ok: recorded %+v", w)
	}

	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	var creates []string
	for _, w := range again.Writes {
		if w.Action == "create" {
			creates = append(creates, w.Address)
		}
	}
	if !reflect.DeepEqual(creates, []string{"terraform_data.bad"}) {
		t.Errorf("the retry creates %v", creates)
	}
	// The new object has an ID of its own: it was created, not imported.
	if got := f.attribute("bad", "id"); got == "" || got == "found-bad1" || got != createdID(t, f.c, id, "terraform_data.bad") {
		t.Errorf("bad has ID %q", got)
	}
	if w := f.recorded(id)["bad"]; w.Outcome != "applied" || w.AfterDigest != f.digest("bad") || w.BeforeDigest != "" {
		t.Errorf("bad after the retry: recorded %+v", w)
	}
	for _, line := range commands() {
		if args := strings.Fields(line); args[0] == "import" {
			t.Errorf("the retry imports: %s", line)
		}
	}
	// Nothing is left to create: the configuration and the state agree.
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "pr")
	f.land(LandOptions{PRRef: "o/r#pr"})
	f.run(f.root, engineBinary(t), "plan", "-detailed-exitcode")
}

// Whatever is not certain stays with a person. None of these is a reason to
// believe that the object exists, or that it does not.
func TestRecoverDoesNotGuess(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{policyFile: lookupPolicy("{input}")})
	taken := f.attribute("e", "id")
	resource := func(name, input string) string {
		return `resource "terraform_data" "` + name + `" { input = ` + input + " }\n"
	}
	f.branch("pr", map[string]string{"new.tf": resource("ok", `"ok1"`) +
		// The name is not known before the apply.
		resource("late", "terraform_data.ok.id") +
		// The name must not be looked at.
		resource("secret", `sensitive("s3cr3t-name")`) +
		// The object of that name is in the state already, as e.
		resource("twin", `"`+taken+`"`) +
		// The import fails for another reason.
		resource("broken", `"broken1"`) +
		// The engine reports a second error beside the missing object.
		resource("both", `"both1"`) +
		// The journal says that the object was created, and none is found.
		resource("gone", `"gone1"`),
		// d is replaced by an object of another name, and the state still has
		// the old one: it is not the object that was being created.
		"d.tf": `resource "terraform_data" "d" {
  input            = "d1"
  triggers_replace = "again"
}`,
	})
	doubtful := []string{
		"terraform_data.both", "terraform_data.broken", "terraform_data.d", "terraform_data.gone", "terraform_data.late", "terraform_data.secret", "terraform_data.twin",
	}
	opt := f.options("pr")
	opt.Coordinator = &lossy{Coordinator: f.c, lost: slices.DeleteFunc(slices.Clone(doubtful), func(a string) bool { return a == "terraform_data.gone" }), blank: []string{"terraform_data.gone"}}
	id := f.dies(opt)

	commands := f.answering(map[string]string{
		"terraform_data.broken": "\nError: reading the object: AccessDenied: broken1 is not yours\n\n",
		"terraform_data.both":   f.noObject("terraform_data.both") + "\nError: Failed to save state\n\nThe state lock was lost.\n\n",
		"terraform_data.gone":   f.noObject("terraform_data.gone"),
	})
	rep, log := f.recoverLogged(id)
	if rep.Result != report.NeedsAttention || len(rep.Findings) != 1 || rep.Findings[0].Code != "IN_DOUBT" ||
		!reflect.DeepEqual(rep.Findings[0].Addresses, doubtful) || rep.Findings[0].NextActions[0].Action != "ask_human" || f.status(id) != registry.Quarantined {
		t.Fatalf("%+v %+v\n%s", rep, rep.Findings, log)
	}
	// The report says for each what stood in the way, without a value.
	message := rep.Findings[0].Message
	for _, want := range []string{
		"terraform_data.late: its creation began and no end is recorded, and looking for the object gave no certain answer: the ID that its type is imported by could not be made: input is not known before the apply",
		"terraform_data.secret: its creation began and no end is recorded, and looking for the object gave no certain answer: the ID that its type is imported by could not be made: input is sensitive",
		"terraform_data.twin: its creation began and no end is recorded, and looking for the object gave no certain answer: the object that was found is in the state already, as terraform_data.e",
		"terraform_data.broken: its creation began and no end is recorded, and looking for the object gave no certain answer: engine import: exit status 1;",
		"terraform_data.both: its creation began and no end is recorded, and looking for the object gave no certain answer: engine import: exit status 1;",
		"terraform_data.gone: its creation began and no end is recorded, and looking for the object gave no certain answer: the journal has the end of its creation, and no object was found.",
		"terraform_data.d: its creation began and no end is recorded, and looking for the object gave no certain answer: the state has an object at the address, and its input is not the planned one;",
	} {
		if !strings.Contains(message, want) {
			t.Errorf("the report does not say %q:\n%s", want, message)
		}
	}
	// What is known was recovered all the same, and nothing else is in the
	// state: not the object that was found a second time, either.
	if got := f.attribute("ok", "id"); got != "ok1" {
		t.Errorf("ok has ID %q", got)
	}
	for _, name := range []string{"both", "broken", "gone", "late", "secret", "twin"} {
		if got := f.attribute(name, "id"); got != "" {
			t.Errorf("%s is in the state, with ID %q", name, got)
		}
	}
	asked := commands()
	if strings.Contains(strings.Join(asked, "\n"), "s3cr3t") {
		t.Errorf("the engine was given the sensitive value: %v", asked)
	}
	imports, _ := readsOnly(t, asked)
	want := map[string]string{
		"terraform_data.ok": "ok1", "terraform_data.twin": taken, "terraform_data.broken": "broken1", "terraform_data.both": "both1", "terraform_data.gone": "gone1",
	}
	if !reflect.DeepEqual(imports, want) {
		t.Errorf("asked to import %v, want %v", imports, want)
	}
	if got := f.state(); !strings.Contains(got, "d=d0") {
		t.Errorf("state: %s", got)
	}
	recorded := f.recorded(id)
	if len(recorded) != 8 {
		t.Errorf("recorded %+v", recorded)
	}
	for name, w := range recorded {
		if want := map[bool]string{true: "applied", false: "in_doubt"}[name == "ok"]; w.Outcome != want {
			t.Errorf("%s: recorded %+v, want %s", name, w, want)
		}
	}
	// No value of a resource is in the report, the output, or the history of
	// the transaction: not the sensitive one, and not an ID that an import
	// was asked for. (The names are in the keys of the reservation, as the
	// natural key of every write is; the sensitive one is not.)
	registered, history := f.logged(id)
	for where, text := range map[string]string{"the log": history, "the report": string(must(json.Marshal(rep))), "the output": log} {
		for _, value := range []string{"s3cr3t", "broken1", "both1", "gone1", taken} {
			if strings.Contains(text, value) {
				t.Errorf("%s has the value %s:\n%s", where, value, text)
			}
		}
	}
	if strings.Contains(registered, "s3cr3t") {
		t.Errorf("the registry has the sensitive value: %s", registered)
	}
}

// A type that is imported by another ID than the one in the journal, and has
// no natural key: what was created is imported by the ID of the template,
// and a create without a recorded end is left to a person, as it is for a
// type without a rule.
// The template needs a value that no plan has: the output of a terraform_data
// is known only after the apply, as a name is that the provider makes up. An
// object whose creation ended is then imported by the ID in the journal.
func TestRecoverFallsBackToTheRecordedID(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{policyFile: "version: 1\nrules:\n  - type: terraform_data\n    import_id: \"by-{output}\"\n"})
	f.branch("pr", map[string]string{"new.tf": twoNew})
	opt := f.options("pr")
	opt.Coordinator = &lossy{Coordinator: f.c, lost: []string{"terraform_data.bad"}}
	id := f.dies(opt)
	created := createdID(t, f.c, id, "terraform_data.ok")

	commands := f.answering(nil)
	rep, log := f.recoverLogged(id)
	if !strings.Contains(log, "terraform_data.ok: the ID that its type is imported by could not be made") {
		t.Errorf("the output does not say that the template could not be filled: %s", log)
	}
	if got := f.attribute("ok", "id"); got != created {
		t.Errorf("ok has ID %q, the journal has %q\n%+v", got, created, rep.Findings)
	}
	imports, _ := readsOnly(t, commands())
	if want := map[string]string{"terraform_data.ok": created}; !reflect.DeepEqual(imports, want) {
		t.Errorf("imported %v, want %v", imports, want)
	}
	if recorded := f.recorded(id); recorded["ok"].Outcome != "applied" {
		t.Errorf("recorded %+v", recorded)
	}
}

func TestRecoverImportsByTheIDOfTheType(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{policyFile: "version: 1\nrules:\n  - type: terraform_data\n    import_id: \"by-{id}\"\n"})
	f.branch("pr", map[string]string{"new.tf": twoNew})
	opt := f.options("pr")
	opt.Coordinator = &lossy{Coordinator: f.c, lost: []string{"terraform_data.bad"}}
	id := f.dies(opt)
	created := createdID(t, f.c, id, "terraform_data.ok")

	commands := f.answering(nil)
	rep, log := f.recoverLogged(id)
	fd := rep.Findings[0]
	if rep.Result != report.NeedsAttention || fd.Code != "IN_DOUBT" || strings.Join(fd.Addresses, " ") != "terraform_data.bad" || f.status(id) != registry.Quarantined {
		t.Fatalf("%+v %+v\n%s", rep, rep.Findings, log)
	}
	if !strings.Contains(fd.Message, "terraform_data.bad: its creation began and no end is recorded.") || strings.Contains(fd.Message, "looking for") {
		t.Errorf("the report: %s", fd.Message)
	}
	if got := f.attribute("ok", "id"); got != "by-"+created || f.attribute("bad", "id") != "" {
		t.Errorf("state: ok has ID %q, the journal has %q; bad has ID %q", got, created, f.attribute("bad", "id"))
	}
	// Nothing was looked for, and the template needs no planned value: the
	// only plan is the one that says what is left of the change.
	imports, plans := readsOnly(t, commands())
	if want := map[string]string{"terraform_data.ok": "by-" + created}; !reflect.DeepEqual(imports, want) || plans != 1 {
		t.Errorf("imported %v, want %v; %d plans", imports, want, plans)
	}
	recorded := f.recorded(id)
	if recorded["bad"].Outcome != "in_doubt" || recorded["ok"].Outcome != "applied" {
		t.Errorf("recorded %+v", recorded)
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

// Recover sets the final status of a transaction at the epoch that it holds
// it at. If another process took the transaction over or retried it since,
// the status is that one's to set (DESIGN.md 13.2, "Leases", and 13.3). The
// release of a person is the exception: it takes a QUARANTINED transaction
// over in the swap that ends it.
func TestFinishIsBoundToTheEpoch(t *testing.T) {
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ropt := registry.DefaultOptions()
	t0 := time.Now()
	late := t0.Add(ropt.Lease + time.Minute)
	opt := RecoverOptions{Coordinator: c, Now: func() time.Time { return late }}
	update := func(id string, change func(registry.Registry) (registry.Registry, error)) registry.Tx {
		t.Helper()
		reg, err := coord.Update(ctx, c, change)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		tx, _ := reg.Find(id)
		return tx
	}
	// died is a transaction whose process stopped during the apply: it is
	// QUARANTINED at epoch 1.
	died := func(id string) registry.Tx {
		t.Helper()
		return update(id, func(reg registry.Registry) (registry.Registry, error) {
			tx := registry.Tx{
				ID: id, Kind: "change", Actor: registry.Actor{Kind: "human", Name: "x"},
				Claims: []footprint.Claim{{Key: footprint.Addr("terraform_data." + strings.ToLower(id)), Mode: footprint.Write}},
			}
			reg, d, err := registry.Reserve(reg, tx, false, t0, ropt)
			if err != nil || d.Outcome != registry.Granted {
				t.Fatalf("reserve %s: %+v, %v", id, d, err)
			}
			if reg, err = registry.Advance(reg, id, 1, registry.Applying, t0, ropt); err != nil {
				return reg, err
			}
			return registry.Expire(reg, late), nil
		})
	}
	// takenOver is what a run of recover holds after its first step.
	takenOver := func(id string) registry.Tx {
		t.Helper()
		return update(id, func(reg registry.Registry) (registry.Registry, error) {
			next, _, err := registry.TakeOver(reg, id, late)
			return next, err
		})
	}
	now := func(id string) registry.Tx {
		t.Helper()
		return update(id, func(reg registry.Registry) (registry.Registry, error) { return reg, nil })
	}
	finish := func(tx registry.Tx, to registry.Status) (string, error) {
		rep := txReport("recover", late, tx)
		err := opt.finish(ctx, &rep, tx, to)
		return rep.Transaction.Status, err
	}
	is := func(id string, status registry.Status, epoch int64) {
		t.Helper()
		if tx := now(id); tx.Status != status || tx.Epoch != epoch {
			t.Errorf("%s is %s at epoch %d, want %s at epoch %d", id, tx.Status, tx.Epoch, status, epoch)
		}
	}

	t.Run("recover holds the transaction to the end", func(t *testing.T) {
		mine := takenOver(died("A").ID)
		if reported, err := finish(mine, registry.Committed); err != nil || reported != "COMMITTED" {
			t.Fatalf("%s, %v", reported, err)
		}
		is("A", registry.Committed, 2)
	})
	t.Run("another recover took the transaction over", func(t *testing.T) {
		mine := takenOver(died("B").ID)
		theirs := takenOver("B")
		if mine.Epoch != 2 || theirs.Epoch != 3 {
			t.Fatalf("epochs %d and %d", mine.Epoch, theirs.Epoch)
		}
		for _, to := range []registry.Status{registry.Committed, registry.Partial} {
			reported, err := finish(mine, to)
			if !errors.Is(err, registry.ErrStaleEpoch) || !strings.Contains(err.Error(), "taken over") || reported != "QUARANTINED" {
				t.Errorf("a recover that lost the transaction set it to %s: reported %s, %v", to, reported, err)
			}
			is("B", registry.Quarantined, 3)
		}
		// The one that holds it ends it, and the first cannot change that.
		if reported, err := finish(theirs, registry.Partial); err != nil || reported != "PARTIAL" {
			t.Fatalf("%s, %v", reported, err)
		}
		if _, err := finish(mine, registry.Landed); !errors.Is(err, registry.ErrStaleEpoch) {
			t.Errorf("a recover that lost the transaction landed it: %v", err)
		}
		is("B", registry.Partial, 3)
	})
	t.Run("a person releases a quarantined transaction", func(t *testing.T) {
		seen := died("C")
		if reported, err := finish(seen, registry.Landed); err != nil || reported != "LANDED" {
			t.Fatalf("%s, %v", reported, err)
		}
		is("C", registry.Landed, 2) // taken over on the way
	})
	t.Run("a person releases what a recover holds", func(t *testing.T) {
		seen := died("D")
		recovering := takenOver("D")
		if reported, err := finish(seen, registry.Landed); err != nil || reported != "LANDED" {
			t.Fatalf("%s, %v", reported, err)
		}
		is("D", registry.Landed, 3)
		if _, err := finish(recovering, registry.Committed); !errors.Is(err, registry.ErrStaleEpoch) {
			t.Errorf("the recover that was shut out set the status: %v", err)
		}
		is("D", registry.Landed, 3)
	})
	t.Run("a person releases a partial transaction", func(t *testing.T) {
		if _, err := finish(takenOver(died("E").ID), registry.Partial); err != nil {
			t.Fatal(err)
		}
		if reported, err := finish(now("E"), registry.Landed); err != nil || reported != "LANDED" {
			t.Fatalf("%s, %v", reported, err)
		}
		is("E", registry.Landed, 2)
	})
	t.Run("a partial transaction was retried before its release", func(t *testing.T) {
		if _, err := finish(takenOver(died("F").ID), registry.Partial); err != nil {
			t.Fatal(err)
		}
		seen := now("F")
		// A retry reserves it again, at a new epoch, and commits.
		retried := update("F", func(reg registry.Registry) (registry.Registry, error) {
			again := seen
			again.Continues = seen.Epoch // planned after the attempt that recover ended
			reg, d, err := registry.Reserve(reg, again, false, late, ropt)
			if err != nil || d.Outcome != registry.Granted {
				t.Fatalf("reserve again: %+v, %v", d, err)
			}
			for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed} {
				if reg, err = registry.Advance(reg, "F", seen.Epoch+1, to, late, ropt); err != nil {
					return reg, err
				}
			}
			return reg, nil
		})
		if reported, err := finish(seen, registry.Landed); !errors.Is(err, registry.ErrStaleEpoch) || reported != "PARTIAL" {
			t.Errorf("the release ended an attempt that the person has not seen: reported %s, %v", reported, err)
		}
		is("F", registry.Committed, retried.Epoch)
	})
}

// overtaking is a coordinator at which another process takes a transaction
// over right after the records of its writes are stored, which is the last
// thing that recover does before it sets the final status.
type overtaking struct {
	coord.Coordinator
	now   func() time.Time
	epoch int64 // the epoch of the other process
}

func (c *overtaking) RecordWrites(ctx context.Context, id string, epoch int64, writes []coord.Write) error {
	if err := c.Coordinator.RecordWrites(ctx, id, epoch, writes); err != nil {
		return err
	}
	_, err := coord.Update(ctx, c.Coordinator, func(reg registry.Registry) (next registry.Registry, err error) {
		next, c.epoch, err = registry.TakeOver(reg, id, c.now())
		return next, err
	})
	return err
}

// Two runs of recover on one transaction: the second takes it over while the
// first works. The first then has no say about how the transaction ended
// (DESIGN.md 13.3, "Bound to the epoch").
func TestRecoverThatWasOvertakenSetsNoStatus(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	id := f.dies(f.options("pr"))
	later := func() time.Time { return time.Now().Add(10 * time.Minute) }

	store := &overtaking{Coordinator: f.c, now: later}
	rep, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: store, TxID: id, Now: later})
	if !errors.Is(err, registry.ErrStaleEpoch) || !strings.Contains(err.Error(), "taken over") {
		t.Fatalf("recover ended a transaction that it no longer held: %+v, %v", rep.Transaction, err)
	}
	if rep.Transaction.Status != "QUARANTINED" {
		t.Errorf("the report says %s", rep.Transaction.Status)
	}
	if tx := f.tx(id); tx.Status != registry.Quarantined || tx.Epoch != store.epoch || store.epoch < 3 {
		t.Errorf("the transaction is %s at epoch %d, and the other process took it over at epoch %d", tx.Status, tx.Epoch, store.epoch)
	}
	// The run that holds it now ends it.
	if rep, err := f.recover(id, 10*time.Minute); err != nil || rep.Transaction.Status != "PARTIAL" || f.status(id) != registry.Partial {
		t.Fatalf("%+v %+v, %v", rep, rep.Findings, err)
	}
}

// unplannable returns the engine of the fixture, except that it cannot make
// the plan by which recover asks what is left of a change.
func (f *applyFixture) unplannable() string {
	f.t.Helper()
	if runtime.GOOS == "windows" {
		f.t.Skip("the engine that fails a plan is a shell script")
	}
	wrapper := filepath.Join(f.t.TempDir(), "engine")
	script := "#!/bin/sh\nif [ \"$1\" = plan ]; then for a in \"$@\"; do case \"$a\" in -out=*/check.plan)\n" +
		"  echo 'Error: the provider does not answer' >&2\n  exit 1;;\nesac; done; fi\nexec '" + f.bin + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
	return wrapper
}

// Recover cannot plan the change again, so nothing says what is left of it.
// The transaction becomes PARTIAL, and the report says that it needs
// attention, with what to do: exit code 4 (DESIGN.md 13.7, 13.11).
func TestRecoverNeedsAttentionWhenItCannotPlan(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	id := f.dies(f.options("pr"))
	created := createdID(t, f.c, id, "terraform_data.ok")

	working := f.bin
	f.bin = f.unplannable()
	rep, log := f.recoverLogged(id)
	f.bin = working
	if !strings.Contains(log, "could not plan the change again") {
		t.Fatalf("the plan of what is left was made:\n%s", log)
	}
	if rep.Transaction.Status != "PARTIAL" || f.status(id) != registry.Partial {
		t.Fatalf("the report says %s, the registry %s", rep.Transaction.Status, f.status(id))
	}
	if rep.Result != report.NeedsAttention || rep.ExitCode() != 4 || len(rep.Findings) != 1 {
		t.Fatalf("a PARTIAL transaction with result %s, exit code %d: %+v", rep.Result, rep.ExitCode(), rep.Findings)
	}
	finding := rep.Findings[0]
	want := report.Finding{
		Code: "PARTIAL_APPLY", Blocking: true, Message: finding.Message,
		NextActions: []report.Action{{Action: "retry", Command: []string{"tfbraid", "apply", "-tx", id}}},
	}
	if got := must(json.Marshal(finding)); string(got) != string(must(json.Marshal(want))) {
		t.Errorf("finding = %s\n     want %s", got, must(json.Marshal(want)))
	}
	for _, part := range []string{"could not be planned again", "the provider does not answer", "retry"} {
		if !strings.Contains(finding.Message, part) {
			t.Errorf("the message does not say %q: %s", part, finding.Message)
		}
	}
	// The state was made safe all the same, and the log says how the writes
	// went as far as the journal tells.
	if got := f.attribute("ok", "id"); got != created {
		t.Errorf("ok has ID %q, the created object has %q", got, created)
	}
	for name, w := range f.recorded(id) {
		if w.Outcome == "" || w.AfterDigest != f.digest(name) {
			t.Errorf("%s after recover: recorded %+v, the state has %q", name, w, f.digest(name))
		}
	}

	// The retry, which the finding names, finds out what is left and does it.
	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	if got := f.attribute("ok", "id"); got != created {
		t.Errorf("ok was created again: ID %q, was %q", got, created)
	}
}
