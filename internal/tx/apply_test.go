package tx

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// hooked is a coordinator in which something happens when the apply of a
// resource is recorded, which is while the engine runs.
type hooked struct {
	coord.Coordinator
	once    sync.Once
	onStart func()
}

func (h *hooked) AppendEvent(ctx context.Context, id string, e coord.Event) error {
	if e.Type == "apply_start" && h.onStart != nil {
		h.once.Do(h.onStart)
	}
	return h.Coordinator.AppendEvent(ctx, id, e)
}

type applyFixture struct {
	*fixture
	c  coord.Coordinator
	db string // the file of c, for another process
}

func newApplyFixture(t *testing.T) *applyFixture {
	t.Helper()
	files := base("a0", "b0", "d0", "e0")
	files["out.tf"] = `output "both" { value = "${terraform_data.d.output}+${terraform_data.e.output}" }`
	f := newFixture(t, ".", "", files)
	db := filepath.Join(t.TempDir(), "log.db")
	c, err := sqlite.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	for _, name := range []string{"a", "b", "d", "e"} {
		f.branch(name, map[string]string{name + ".tf": `resource "terraform_data" "` + name + `" { input = "` + name + `1" }`})
	}
	return &applyFixture{f, c, db}
}

func (f *applyFixture) options(head string) ApplyOptions {
	return ApplyOptions{
		PlanOptions: PlanOptions{Dir: f.root, Base: "main", Head: head, Engine: f.bin, Coordinator: f.c, PRRef: "o/r#" + head},
		Actor:       registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true, Poll: 50 * time.Millisecond,
	}
}

func (f *applyFixture) apply(opt ApplyOptions) report.Report {
	f.t.Helper()
	rep, err := Apply(ctx, opt)
	if err != nil {
		f.t.Fatalf("apply %s: %v", opt.Head, err)
	}
	return rep
}

// state returns "name=input" of every resource in the shared state, and the
// output.
func (f *applyFixture) state() string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "terraform.tfstate"))
	if err != nil {
		f.t.Fatal(err)
	}
	var st struct {
		Outputs   map[string]struct{ Value string }
		Resources []struct {
			Name      string
			Instances []struct {
				Status     string
				Attributes struct{ Input struct{ Value any } }
			}
		}
	}
	if err := json.Unmarshal(data, &st); err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, r := range st.Resources {
		for _, i := range r.Instances {
			if v, ok := i.Attributes.Input.Value.(string); ok && strings.Contains("a b d e ok bad", r.Name) {
				out = append(out, r.Name+"="+v+i.Status)
			}
		}
	}
	return strings.Join(out, " ") + " both=" + st.Outputs["both"].Value
}

// attribute returns a string attribute of a root resource in the shared state.
func (f *applyFixture) attribute(name, attribute string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "terraform.tfstate"))
	if err != nil {
		f.t.Fatal(err)
	}
	value, _, err := state.Attribute(data, "terraform_data."+name, attribute)
	if err != nil {
		f.t.Fatal(err)
	}
	return value
}

func (f *applyFixture) status(id string) registry.Status {
	f.t.Helper()
	reg, _, err := f.c.Load(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	tx, _ := reg.Find(id)
	return tx.Status
}

func (f *applyFixture) land(opt LandOptions) report.Report {
	f.t.Helper()
	opt.Dir, opt.Engine, opt.Coordinator = f.root, f.bin, f.c
	rep, err := Land(ctx, opt)
	if err != nil {
		f.t.Fatal(err)
	}
	return rep
}

func TestApplyInParallelAndLand(t *testing.T) {
	f := newApplyFixture(t)
	reps := make([]report.Report, 2)
	var wg sync.WaitGroup
	for i, head := range []string{"d", "e"} {
		wg.Go(func() {
			var err error
			if reps[i], err = Apply(ctx, f.options(head)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, rep := range reps {
		if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || len(rep.Writes) != 1 {
			t.Fatalf("%+v %+v", rep, rep.Findings)
		}
	}
	// Both are in the shared state; the output that combines them is not yet.
	if got := f.state(); got != "a=a0 b=b0 d=d1 e=e1 both=d0+e0" {
		t.Errorf("state: %s", got)
	}
	st, err := Status(ctx, f.c, time.Now())
	if err != nil || len(st.Transactions) != 2 || st.Transactions[0].Status != "COMMITTED" || st.Transactions[0].Actor != "agent:test" ||
		len(st.Transactions[0].Writes) != 1 {
		t.Errorf("status: %+v, %v", st.Transactions, err)
	}

	// While d is not landed, nobody else may change it.
	f.branch("d2", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d2" }`})
	if rep := f.apply(f.options("d2")); rep.Result != report.Blocked || rep.ExitCode() != 3 || rep.Findings[0].Code != "WRITE_WRITE" {
		t.Errorf("%+v", rep)
	}
	if got := f.state(); !strings.Contains(got, "d=d1") {
		t.Errorf("a blocked apply changed the state: %s", got)
	}

	// The first lands while the change of the second is not merged yet: the
	// output cannot be settled, and must not be touched.
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	if rep := f.land(LandOptions{PRRef: "o/r#d"}); rep.Transaction.Status != "LANDED" {
		t.Errorf("%+v", rep)
	}
	if got := f.state(); !strings.HasSuffix(got, "both=d0+e0") {
		t.Errorf("state: %s", got)
	}
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "e")
	f.land(LandOptions{TxID: reps[1].Transaction.ID})
	if got := f.state(); got != "a=a0 b=b0 d=d1 e=e1 both=d1+e1" {
		t.Errorf("state: %s", got)
	}
	if rep := f.land(LandOptions{TxID: reps[1].Transaction.ID}); rep.Transaction.Status != "LANDED" {
		t.Errorf("landing twice: %+v", rep)
	}
	// Reality, state, and configuration agree: a full plan has nothing to do.
	f.run(f.root, f.bin, "plan", "-detailed-exitcode")
	if st, _ := Status(ctx, f.c, time.Now()); len(st.Transactions) != 0 {
		t.Errorf("status: %+v", st.Transactions)
	}
}

func TestApplyWaitsAndPlansAgain(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("ad", map[string]string{
		"a.tf": `resource "terraform_data" "a" { input = "a1" }`, "d.tf": `resource "terraform_data" "d" { input = "d1" }`,
	})
	first := f.apply(f.options("d"))
	waiting := make(chan report.Report)
	go func() {
		opt := f.options("ad")
		opt.Wait = time.Minute
		rep, err := Apply(ctx, opt)
		if err != nil {
			t.Error(err)
		}
		waiting <- rep
	}()
	for range 400 { // until it is queued
		if reg, _, _ := f.c.Load(ctx); len(reg.Tickets) == 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if st, _ := Status(ctx, f.c, time.Now()); len(st.Transactions) != 2 {
		t.Errorf("status: %+v", st.Transactions)
	}
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	f.land(LandOptions{TxID: first.Transaction.ID})
	// d landed after the snapshot of the waiting plan, so that plan is stale.
	// The new one finds d applied already and changes only a.
	rep := <-waiting
	// The 1.6 engines also plan c, which reads a: see TestPlan.
	if got := strings.TrimSuffix(writes(rep), ", c update diff"); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || got != "a update diff" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got := f.state(); !strings.HasPrefix(got, "a=a1 b=b0 d=d1 e=e0") {
		t.Errorf("state: %s", got)
	}
	if reg, _, _ := f.c.Load(ctx); len(reg.Tickets) != 0 {
		t.Errorf("tickets left: %+v", reg.Tickets)
	}

	t.Run("gives up after the wait", func(t *testing.T) {
		// The change to a is applied but not merged. A plan from the base
		// branch would undo it, so it has to wait for the merge: splitting b
		// could not help.
		opt := f.options("b")
		opt.Wait = 200 * time.Millisecond
		rep := f.apply(opt)
		if rep.Result != report.Blocked || rep.Transaction.Status != "WAITING" || rep.Findings[0].NextActions[0].Action != "wait" {
			t.Errorf("%+v", rep)
		}
		if reg, _, _ := f.c.Load(ctx); len(reg.Tickets) != 0 {
			t.Errorf("tickets left: %+v", reg.Tickets)
		}
	})
}

func TestApplyNeedsTheApprovedPlan(t *testing.T) {
	f := newApplyFixture(t)
	planned := f.plan("d", f.c)
	opt := f.options("d")
	opt.AutoApprove = false
	rep := f.apply(opt)
	if rep.Result != report.Blocked || rep.Findings[0].Code != "PLAN_CHANGED" || rep.Transaction.PlanDigest != planned.Transaction.PlanDigest {
		t.Fatalf("%+v", rep)
	}
	opt.Digest = "sha256:" + strings.Repeat("0", 64)
	if rep := f.apply(opt); rep.Result != report.Blocked {
		t.Fatalf("%+v", rep)
	}
	if got := f.state(); !strings.Contains(got, "d=d0") || f.status(rep.Transaction.ID) != "" {
		t.Errorf("an apply without approval did something: %s", got)
	}
	opt.Digest = planned.Transaction.PlanDigest
	if rep := f.apply(opt); rep.Result != report.OK {
		t.Fatalf("%+v", rep)
	}
	// Nothing to do is fine, too.
	f.branch("docs", map[string]string{"notes.tf": "# only a comment"})
	if rep := f.apply(f.options("docs")); rep.Result != report.OK || rep.Transaction != nil {
		t.Errorf("%+v", rep)
	}
}

const failing = `resource "terraform_data" "ok" { input = "ok1" }
resource "terraform_data" "bad" {
  input = terraform_data.ok.output
  provisioner "local-exec" {
    command = "exit %d"
  }
}
`

func TestApplyPartialAndRetry(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("bad", map[string]string{"bad.tf": strings.Replace(failing, "%d", "3", 1)})
	rep := f.apply(f.options("bad"))
	if rep.Result != report.NeedsAttention || rep.ExitCode() != 4 || rep.Transaction.Status != "PARTIAL" {
		t.Fatalf("%+v", rep)
	}
	if fd := rep.Findings[0]; fd.Code != "PARTIAL_APPLY" || strings.Join(fd.Addresses, " ") != "terraform_data.bad" || fd.NextActions[0].Action != "retry" {
		t.Errorf("%+v", fd)
	}
	// State follows reality: what was created is there, the failed one marked.
	if got := f.state(); !strings.Contains(got, "ok=ok1") || !strings.Contains(got, "bad=ok1tainted") {
		t.Errorf("state: %s", got)
	}
	// It still holds its footprint, the failed resource included.
	f.branch("other", map[string]string{"bad.tf": `resource "terraform_data" "bad" { input = "other" }`})
	if rep := f.apply(f.options("other")); rep.Result != report.Blocked {
		t.Errorf("%+v", rep)
	}
	events, err := f.c.Events(ctx, rep.Transaction.ID)
	if err != nil || len(events) != 4 || events[1].Type != "apply_complete" || events[1].IDKey != "id" || events[3].Type != "apply_errored" {
		t.Errorf("journal: %+v, %v", events, err)
	}

	// The pull request is fixed and applied again: the same transaction goes on.
	f.run(f.repo, "git", "checkout", "-q", "bad")
	f.commit(map[string]string{"bad.tf": strings.Replace(failing, "%d", "0", 1)})
	f.run(f.repo, "git", "checkout", "-q", "main")
	again := f.apply(f.options("bad"))
	if again.Result != report.OK || again.Transaction.ID != rep.Transaction.ID || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	if got := f.state(); !strings.Contains(got, "bad=ok1 ") {
		t.Errorf("state: %s", got)
	}
}

func TestApplyForeignWriteAndRecover(t *testing.T) {
	f := newApplyFixture(t)
	opt := f.options("d")
	// While d is being applied, someone changes d in the shared state.
	opt.Coordinator = &hooked{Coordinator: f.c, onStart: func() { f.run(f.root, f.bin, "taint", "terraform_data.d") }}
	rep := f.apply(opt)
	if rep.Result != report.NeedsAttention || rep.Transaction.Status != "QUARANTINED" || rep.Findings[0].Code != "FOREIGN_WRITE" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got := f.state(); !strings.Contains(got, "d=d0tainted") {
		t.Errorf("the foreign write was overwritten: %s", got)
	}
	id := rep.Transaction.ID
	if rep := f.apply(f.options("d")); rep.Result != report.Blocked {
		t.Errorf("a quarantined transaction must keep its footprint: %+v", rep)
	}

	look, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Show: true})
	if err != nil || look.Result != report.NeedsAttention || look.Findings[0].Code != "IN_DOUBT" || len(look.Findings[0].Addresses) != 0 {
		t.Errorf("%+v, %v", look, err)
	}
	if f.status(id) != registry.Quarantined {
		t.Error("looking must not release")
	}
	released, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Release: true})
	if err != nil || released.Transaction.Status != "LANDED" || f.status(id) != registry.Landed {
		t.Errorf("%+v, %v", released, err)
	}
	if _, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Release: true}); err == nil {
		t.Error("recovering a landed transaction succeeded")
	}
	if _, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: "nope"}); !errors.Is(err, registry.ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

// A process that is slow, not dead, loses its lease and is quarantined by
// others. It still knows what it did, and finishes.
func TestApplyOutlivesItsLease(t *testing.T) {
	f := newApplyFixture(t)
	opt := f.options("d")
	opt.Coordinator = &hooked{Coordinator: f.c, onStart: func() {
		if _, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
			return registry.Expire(reg, time.Now().Add(time.Hour)), nil
		}); err != nil {
			t.Error(err)
		}
		reg, _, _ := f.c.Load(ctx)
		if len(reg.Txs) != 1 || reg.Txs[0].Status != registry.Quarantined {
			t.Errorf("not quarantined: %+v", reg.Txs)
		}
	}}
	rep := f.apply(opt)
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got := f.state(); !strings.Contains(got, "d=d1") {
		t.Errorf("state: %s", got)
	}
}

func TestApplyKeepsItsLease(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("slow", map[string]string{"slow.tf": `resource "terraform_data" "ok" {
  input = "ok1"
  provisioner "local-exec" {
    command = "sleep 1"
  }
}`})
	opt := f.options("slow")
	opt.Registry = registry.Options{Lease: 300 * time.Millisecond, TicketTTL: time.Minute, OvertakeTime: time.Minute}
	var during registry.Tx
	opt.Coordinator = &hooked{Coordinator: f.c, onStart: func() {
		time.Sleep(700 * time.Millisecond) // more than two leases
		reg, _, _ := f.c.Load(ctx)
		during = registry.Expire(reg, time.Now()).Txs[0]
	}}
	if rep := f.apply(opt); rep.Result != report.OK {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if during.Status != registry.Applying {
		t.Errorf("the lease was not renewed: %s until %s", during.Status, during.LeaseUntil)
	}
}
