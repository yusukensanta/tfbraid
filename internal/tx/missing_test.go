//go:build unix

package tx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// The tests in this file are about issue 162: an earlier change gave a provider
// other settings and was merged without an apply, and a later one, which does not
// touch the settings, does not find its object.

var (
	farRegion = map[string]string{"l.tf": "locals { r = \"far\" }\n"}
	renamedP  = map[string]string{"p.tf": renamed(stubObject("p", inUS), "p", "p2")}
	onlyP     = []string{"stub_object.p"}
)

// stopsAtP requires that a plan or an apply stopped at stub_object.p, and that
// nothing was reserved or changed.
func (f *applyFixture) stopsAtP(rep report.Report, before string, txs int) report.Finding {
	f.t.Helper()
	fd := finding(rep, "STATE_DRIFT")
	if rep.Result != report.Blocked || rep.ExitCode() != 3 || len(rep.Findings) != 1 || !fd.Blocking || !slices.Equal(fd.Addresses, onlyP) ||
		rep.Transaction != nil || len(rep.Writes) != 0 || f.raw() != before || len(f.txs()) != txs {
		f.t.Fatalf("%s %+v %+v; %s", rep.Result, rep.Transaction, rep.Findings, f.raw())
	}
	if last := fd.NextActions[len(fd.NextActions)-1]; last.Action != "ask_human" || strings.Contains(fd.Message, "stub") {
		f.t.Errorf("%+v", fd)
	}
	if look, take := strings.Index(fd.Message, "Look first"), strings.Index(fd.Message, "-accept-loss"); look < 0 || take < look {
		f.t.Errorf("it says how to accept it before it says to look: %s", fd.Message)
	}
	return fd
}

// vanish deletes the objects of a name outside tfbraid.
func (p plugin) vanish(name string) {
	p.t.Helper()
	for _, id := range p.objects(name) {
		if err := os.Remove(filepath.Join(p.dir, "objects", id)); err != nil {
			p.t.Fatal(err)
		}
	}
}

func (f *applyFixture) planOf(opt PlanOptions) report.Report {
	f.t.Helper()
	rep, err := Plan(ctx, opt)
	if err != nil {
		f.t.Fatal(err)
	}
	return rep
}

func TestPlanStopsWhereAnObjectMayBeInTheOldPlace(t *testing.T) {
	for name, tt := range map[string]struct{ merged, change map[string]string }{
		"a local":              {farRegion, renamedP},
		"the block":            {map[string]string{"us.tf": stubUSWith(`"far"`)}, renamedP},
		"an alias":             {map[string]string{"far.tf": farAlias, "p.tf": stubObject("p", "  provider = stub.far\n")}, map[string]string{"p.tf": renamed(stubObject("p", "  provider = stub.far\n"), "p", "p2")}},
		"the resource goes":    {farRegion, map[string]string{"p.tf": ""}},
		"what depends on it":   {farRegion, map[string]string{"q.tf": "resource \"terraform_data\" \"q\" { input = stub_object.p.id }\n"}},
		"with the whole state": {farRegion, map[string]string{"p.tf": renamedP["p.tf"], "far.tf": farAlias}},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newPlaceFixture(t, nil)
			f.merge(tt.merged)
			f.branch("next", tt.change)
			before, opt := f.raw(), f.options("next")
			f.stopsAtP(f.planOf(opt.PlanOptions), before, 0)
			f.stopsAtP(f.apply(opt), before, 0)
			if len(p.objects("p")) != 1 || len(p.objects("p2")) != 0 {
				t.Errorf("%v %v", p.objects("p"), p.objects("p2"))
			}
		})
	}
}

// The object is moved as well: the state has it under the old address.
func TestPlanStopsWhereAMovedObjectMayBeInTheOldPlace(t *testing.T) {
	f, _ := newPlaceFixture(t, nil)
	f.merge(farRegion)
	f.branch("next", map[string]string{"p.tf": strings.Replace(renamedP["p.tf"], `"stub_object" "p"`, `"stub_object" "q"`, 1) + "moved {\n  from = stub_object.p\n  to   = stub_object.q\n}\n"})
	rep, before := f.apply(f.options("next")), f.raw()
	if fd := finding(rep, "STATE_DRIFT"); rep.Result != report.Blocked || !slices.Equal(fd.Addresses, []string{"stub_object.q"}) || f.raw() != before || len(f.txs()) != 0 {
		t.Errorf("%s %+v", rep.Result, rep.Findings)
	}
}

// What nobody changed is found, or is really gone: neither stops anything, and no
// earlier configuration is initialized for it.
const (
	wantFound = "map[init:2 plan:3 show:3 state:1 version:3 workspace:1]"
	wantGone  = "map[apply:2 init:2 plan:6 show:6 state:3 version:3 workspace:1]"
)

func TestPlanWhereTheSettingsNeverChanged(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	f.merge(map[string]string{"doc.md": "x"})
	f.branch("next", renamedP)
	bin, record := recording(t, f.bin)
	// What the engine is asked, by command. The numbers are those that v0.4.0 gives.
	commands := func() string {
		count := map[string]int{}
		for _, line := range record() {
			count[strings.Join(strings.Fields(line)[:1], "")]++
		}
		return fmt.Sprint(count)
	}
	opt := f.options("next")
	opt.Engine = bin
	var log strings.Builder
	opt.Log = &log
	if rep := f.planOf(opt.PlanOptions); len(rep.Findings) != 0 || len(rep.Writes) != 1 || rep.Writes[0].Action != "update" || strings.Contains(log.String(), "asking whether") {
		t.Errorf("%+v\n%s", rep, log.String())
	}
	if got := commands(); got != wantFound {
		t.Errorf("where everything is found: %s", got)
	}
	p.vanish("p")
	rep := f.ok(f.apply(opt), "create stub_object.p")
	fd := finding(rep, "DRIFT_IN_RANGE")
	if len(rep.Findings) != 1 || !slices.Equal(fd.Addresses, onlyP) || !strings.Contains(fd.Message, "changed outside tfbraid") || rep.Writes[0].RollbackClass != "reversible" {
		t.Errorf("%+v %+v", rep.Findings, rep.Writes)
	}
	if got := commands(); got != wantGone {
		t.Errorf("where the object is gone: %s", got)
	}
}

// With other settings, and gone from the old place as well.
func TestPlanWhereTheObjectIsGoneFromBothPlaces(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	f.merge(farRegion)
	f.branch("next", renamedP)
	p.vanish("p")
	f.ok(f.apply(f.options("next")), "create stub_object.p")
}

// An error in the old place is no answer, and nothing that the provider printed
// is in the report.
func TestPlanThatCannotReadTheOldPlace(t *testing.T) {
	f, p := newPlaceFixture(t, map[string]string{"us.tf": strings.Replace(stubUS, "  region = \"us\"\n", "", 1)})
	p.vanish("p")
	f.merge(map[string]string{"us.tf": stubUSWith(`"far"`)})
	f.branch("next", renamedP)
	p.will("settings", "needed") // the old configuration has no region
	if fd := f.stopsAtP(f.apply(f.options("next")), f.raw(), 0); strings.Contains(fd.Message, "needs a region") {
		t.Errorf("%+v", fd)
	}
	p.wont("settings", "needed")
	f.ok(f.apply(f.options("next")), "create stub_object.p")
}

func TestPlanAcceptsTheLoss(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	f.merge(farRegion)
	f.branch("next", renamedP)
	before, opt := f.raw(), f.options("next")
	opt.AcceptLoss = []string{"stub_object.other"}
	for _, run := range []func() error{
		func() error { _, err := Plan(ctx, opt.PlanOptions); return err },
		func() error { _, err := Apply(ctx, opt); return err },
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "-accept-loss stub_object.other") || f.raw() != before || len(f.txs()) != 0 {
			t.Errorf("an address that is not kept: %v", err)
		}
	}
	opt.AcceptLoss = onlyP
	planned := f.planOf(opt.PlanOptions)
	fd := finding(planned, "DRIFT_IN_RANGE")
	if planned.Result != report.OK || len(planned.Findings) != 1 || fd.Blocking || !slices.Equal(fd.Addresses, onlyP) || planned.Writes[0].RollbackClass != "lossy" ||
		!slices.Equal(planned.ApplyCommand[4:], []string{"-digest", planned.Transaction.PlanDigest, "-accept-loss", "stub_object.p"}) ||
		!strings.Contains(planned.Markdown(), " -accept-loss stub_object.p\n") {
		t.Fatalf("%+v %+v", planned, planned.Findings)
	}
	// The digest covers it, and the apply has to say it as well.
	apply := f.approved(planned)
	apply.AcceptLoss = nil
	f.stopsAtP(f.apply(apply), before, 0)
	apply.AcceptLoss = onlyP
	rep := f.ok(f.apply(apply), "create stub_object.p")
	events, err := f.c.Events(ctx, rep.Transaction.ID)
	at := func(typ string) int {
		return slices.IndexFunc(events, func(e coord.Event) bool { return e.Type == typ })
	}
	if i := at(coord.EventAcceptLoss); err != nil || i < 0 || i > at("apply_start") || events[i].Address != "stub_object.p" || events[i].IDValue != "agent:test" {
		t.Errorf("%v: %+v", err, events)
	}
	if len(p.objects("p")) != 1 || !strings.Contains(f.raw(), p.objects("p2")[0]) {
		t.Errorf("%s", f.raw())
	}
}

// A digest from before anybody knew of the old place is of a plan with the same
// writes, and approves no loss.
func TestApprovalWithoutTheLossIsNone(t *testing.T) {
	f, p := newSettingsFixture(t, stubUSWith("local.r"), map[string]string{"l.tf": "locals { r = \"us\" }\n"})
	p.will("far", "empty")
	f.merge(farRegion)
	f.branch("next", renamedP)
	planned := f.planOf(f.options("next").PlanOptions)
	if planned.Result != report.OK || planned.Writes[0].Action != "create" {
		t.Fatalf("%+v", planned)
	}
	if _, err := Reconcile(ctx, ReconcileOptions{Dir: f.root, Base: "main~1", Engine: f.bin, Coordinator: f.c}); err != nil {
		t.Fatal(err)
	}
	before, opt := f.raw(), f.approved(planned)
	f.stopsAtP(f.apply(opt), before, 0)
	opt.AcceptLoss = onlyP
	rep := f.apply(opt)
	if fd := finding(rep, "PLAN_CHANGED"); rep.Result != report.Blocked || fd.Code == "" || rep.Transaction.PlanDigest == planned.Transaction.PlanDigest || f.raw() != before || len(f.txs()) != 0 {
		t.Fatalf("%s %+v", rep.Result, rep.Findings)
	}
	opt.Digest = rep.Transaction.PlanDigest // approved now, with the loss
	f.ok(f.apply(opt), "create stub_object.p")
}

func TestDigestHasEveryAcceptedLoss(t *testing.T) {
	seen := map[string]bool{}
	for _, lost := range [][]string{nil, {"a.b"}, {"a.c"}, {"a.b", "a.c"}} {
		seen[planDigest([]byte("key"), nil, bound{lost: lost})] = true
	}
	if len(seen) != 4 || planDigest(nil, nil, bound{}) != planDigest(nil, nil, bound{lost: []string{}}) {
		t.Errorf("%v", seen)
	}
}

// noAccept is a coordinator that cannot record who accepted a loss.
type noAccept struct{ coord.Coordinator }

func (c noAccept) AppendEvent(ctx context.Context, id string, e coord.Event) error {
	if e.Type == coord.EventAcceptLoss {
		return errors.New("no")
	}
	return c.Coordinator.AppendEvent(ctx, id, e)
}

func TestLossThatCannotBeRecordedIsNotAccepted(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	f.merge(farRegion)
	f.branch("next", renamedP)
	before, opt := f.raw(), f.options("next")
	opt.AcceptLoss, opt.Coordinator = onlyP, noAccept{f.c}
	if _, err := Apply(ctx, opt); err == nil || f.raw() != before || len(p.objects("p2")) != 0 || f.txs()[0].Status != registry.Aborted {
		t.Errorf("%v: %+v", err, f.txs())
	}
}

// Without a log there is nothing to compare with, and the plan says so.
func TestPlanWithoutAnythingEarlier(t *testing.T) {
	f, p := newSettingsFixture(t, stubUSWith("local.r"), map[string]string{"l.tf": "locals { r = \"us\" }\n"})
	p.will("far", "empty")
	f.merge(farRegion)
	f.branch("next", renamedP)
	without := f.options("next").PlanOptions
	without.Coordinator = nil
	for _, opt := range []PlanOptions{f.options("next").PlanOptions, without} {
		rep := f.planOf(opt)
		if fd := finding(rep, "DRIFT_IN_RANGE"); rep.Result != report.OK || len(rep.Findings) != 1 || !slices.Equal(fd.Addresses, onlyP) || !strings.Contains(fd.Message, "nothing was compared") {
			t.Errorf("%s %+v", rep.Result, rep.Findings)
		}
	}
}

// onlyReadable refuses every write, as the role of a plan can.
type onlyReadable struct{ coord.Coordinator }

func (onlyReadable) Swap(context.Context, coord.Version, registry.Registry) error {
	return coord.ErrReadOnly
}
func (onlyReadable) AppendEvent(context.Context, string, coord.Event) error { return coord.ErrReadOnly }
func (onlyReadable) DigestKey(context.Context) ([]byte, error)              { return nil, coord.ErrReadOnly }
func (onlyReadable) RecordVerification(context.Context, coord.Verification) error {
	return coord.ErrReadOnly
}

func TestPlanThatMayOnlyReadTheLogAsksIt(t *testing.T) {
	f, _ := newPlaceFixture(t, nil)
	f.merge(farRegion)
	f.branch("next", renamedP)
	opt := f.options("next").PlanOptions
	opt.Coordinator = onlyReadable{f.c}
	f.stopsAtP(f.planOf(opt), f.raw(), 0)
}

// The provider has its region from a resource that the change itself writes, so
// reconcile finds nothing wrong: only the plan can take the word for it.
func TestPlanWhereTheChangeWritesWhatSaysThePlace(t *testing.T) {
	region := func(r string) map[string]string {
		return map[string]string{"us.tf": stubUSWith("local.r"), "l.tf": "resource \"terraform_data\" \"cfg\" { input = \"" + r + "\" }\nlocals { r = terraform_data.cfg.output }\n"}
	}
	f, p := newPlaceFixture(t, region("us"))
	f.branch("cfg", region("far"))
	id := f.ok(f.apply(f.options("cfg")), "update terraform_data.cfg").Transaction.ID
	f.run(f.repo, "git", "merge", "-q", "cfg")
	f.land(LandOptions{TxID: id})
	f.branch("next", renamedP)
	opt := f.options("next")
	f.stopsAtP(f.apply(opt), f.raw(), 1)
	opt.AcceptLoss = onlyP
	f.ok(f.apply(opt), "create stub_object.p")
	if len(p.objects("p")) != 1 {
		t.Error(p.objects("p"))
	}
}

// Another transaction has the resource: how it ends comes first.
func TestPlanNamesWhoHoldsWhatItDoesNotFind(t *testing.T) {
	f, _ := newPlaceFixture(t, nil)
	f.branch("first", renamedP)
	id := f.ok(f.apply(f.options("first")), "update stub_object.p").Transaction.ID
	f.merge(farRegion)
	f.branch("next", map[string]string{"p.tf": renamed(stubObject("p", inUS), "p", "p3")})
	fd := f.stopsAtP(f.planOf(f.options("next").PlanOptions), f.raw(), 1)
	if len(fd.ConflictsWith) != 1 || fd.ConflictsWith[0].Tx != id || fd.NextActions[0].Action != "wait" || !slices.Equal(fd.NextActions[0].AfterTx, []string{id}) {
		t.Errorf("%+v", fd)
	}
	// Of the same pull request, waiting would not help.
	opt := f.options("next").PlanOptions
	opt.PRRef = "o/r#first"
	if fd := f.stopsAtP(f.planOf(opt), f.raw(), 1); len(fd.ConflictsWith) != 1 || len(fd.NextActions) != 1 {
		t.Errorf("%+v", fd)
	}
}

// A retry: its first attempt created the object with settings that the change
// has dropped again. No transaction that has ended, and no run, knows of them.
func TestRetryAsksWithTheSettingsOfItsEarlierAttempt(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	f.branch("next", map[string]string{"l.tf": "locals { r = \"eu\" }\n", "n.tf": stubObject("n", inUS), "z.tf": stubObject("z", "  depends_on = [stub_object.n]\n")})
	p.will("z", "fails")
	id := f.apply(f.options("next")).Transaction.ID
	if f.status(id) != registry.Partial || len(p.objects("n")) != 1 {
		t.Fatalf("%s, %v", f.status(id), p.objects("n"))
	}
	p.wont("z", "fails")
	f.run(f.repo, "git", "checkout", "-q", "next")
	f.commit(map[string]string{"l.tf": "locals { r = \"us\" }\n"})
	f.run(f.repo, "git", "checkout", "-q", "main")
	p.will("us", "empty")
	before, opt := f.raw(), f.options("next")
	rep := f.apply(opt)
	fd := finding(rep, "STATE_DRIFT")
	if rep.Result != report.Blocked || !slices.Equal(fd.Addresses, []string{"stub_object.n"}) || len(fd.ConflictsWith) != 0 || f.raw() != before || f.status(id) != registry.Partial {
		t.Fatalf("%s %+v", rep.Result, rep.Findings)
	}
	opt.AcceptLoss = fd.Addresses
	if rep := f.apply(opt); rep.Result != report.OK || rep.Transaction.ID != id || len(p.objects("n")) != 2 {
		t.Errorf("%s %+v", rep.Result, rep.Findings)
	}
}

// A rollback has its own word for it.
func TestRollbackAsksWhereAnObjectMayBeInTheOldPlace(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	f.branch("next", renamedP)
	id := f.ok(f.apply(f.options("next")), "update stub_object.p").Transaction.ID
	f.run(f.repo, "git", "merge", "-q", "next")
	f.land(LandOptions{TxID: id})
	f.merge(farRegion)
	before, opt := f.raw(), f.rollbackOptions(id)
	rep := f.rollback(opt)
	if fd := finding(rep, "NOT_REVERSIBLE"); rep.Result != report.Blocked || !slices.Equal(fd.Addresses, onlyP) || f.raw() != before {
		t.Fatalf("%s %+v", rep.Result, rep.Findings)
	}
	opt.AcceptLoss = onlyP
	if rep := f.rollback(opt); rep.Result != report.OK || len(p.objects("p")) != 2 {
		t.Errorf("%s %+v", rep.Result, rep.Findings)
	}
}

// The first attempt of the transaction had settings that the second dropped again,
// and the base branch never had them.
func TestRollbackAsksWithTheSettingsOfAnEarlierAttempt(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	f.branch("next", map[string]string{"l.tf": "locals { r = \"eu\" }\n", "p.tf": renamedP["p.tf"], "z.tf": stubObject("z", "  depends_on = [stub_object.p]\n")})
	p.will("z", "fails")
	id := f.apply(f.options("next")).Transaction.ID
	p.wont("z", "fails")
	f.run(f.repo, "git", "checkout", "-q", "next")
	f.commit(map[string]string{"l.tf": "locals { r = \"us\" }\n"})
	f.run(f.repo, "git", "checkout", "-q", "main")
	if rep := f.apply(f.options("next")); rep.Result != report.OK || rep.Transaction.ID != id {
		t.Fatalf("%s %+v", rep.Result, rep.Findings)
	}
	p.will("us", "empty")
	if err := os.WriteFile(filepath.Join(p.dir, "objects", p.objects("p")[0]), []byte("eu"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rep := f.rollback(f.rollbackOptions(id)); rep.Result != report.Blocked || !slices.Contains(finding(rep, "NOT_REVERSIBLE").Addresses, "stub_object.p") {
		t.Errorf("%s %+v", rep.Result, rep.Findings)
	}
}

// A change that drops the resource destroys nothing where it is not found, and the
// state keeps what it knows of the object.
func TestAcceptedDropKeepsTheEntry(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	f.merge(farRegion)
	f.branch("next", map[string]string{"p.tf": ""})
	opt := f.options("next")
	opt.AcceptLoss = onlyP
	rep := f.apply(opt)
	if fd := finding(rep, "DRIFT_IN_RANGE"); rep.Result != report.OK || len(rep.Writes) != 0 || !slices.Equal(fd.Addresses, onlyP) || !strings.Contains(fd.Message, "the state keeps its entry") ||
		len(p.objects("p")) != 1 || !strings.Contains(f.raw(), p.objects("p")[0]) {
		t.Errorf("%s %+v; %s", rep.Result, rep.Findings, f.raw())
	}
}

// The creation that was accepted fails: the entry is still in the state, and no
// note says that it goes.
func TestAcceptedCreationThatFailsKeepsTheEntry(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	f.merge(farRegion)
	f.branch("next", renamedP)
	p.will("p2", "fails")
	opt := f.options("next")
	opt.AcceptLoss = onlyP
	rep := f.apply(opt)
	fd := finding(rep, "DRIFT_IN_RANGE")
	if f.status(rep.Transaction.ID) != registry.Partial || !strings.Contains(f.raw(), p.objects("p")[0]) || !strings.Contains(fd.Message, "did not create the new ones") {
		t.Errorf("%+v; %s", rep.Findings, f.raw())
	}
}

// The process died before the engine had done anything.
func TestRecoverKeepsWhatAnEarlierChangeMoved(t *testing.T) {
	for name, change := range map[string]map[string]string{
		"a change":   renamedP,
		"with moves": {"p.tf": strings.Replace(renamedP["p.tf"], `"stub_object" "p"`, `"stub_object" "q"`, 1) + "moved {\n  from = stub_object.p\n  to   = stub_object.q\n}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newPlaceFixture(t, nil)
			p.wont("far", "empty") // the plan does not notice it
			f.merge(farRegion)
			f.branch("next", change)
			before, id := f.raw(), f.diesBefore(f.options("next"))
			p.will("far", "empty")
			rep, err := f.recover(id, 24*time.Hour)
			at := map[string][]string{"a change": onlyP, "with moves": {"stub_object.q"}}[name]
			if err != nil || f.raw() != before || !slices.Equal(finding(rep, "DRIFT_IN_RANGE").Addresses, at) || f.status(id) != registry.Partial {
				t.Fatalf("%v: %s %+v; %s", err, f.status(id), rep.Findings, f.raw())
			}
			// The retry stops as well, until somebody takes the word for it.
			opt := f.options("next")
			if rep := f.apply(opt); rep.Result != report.Blocked || !slices.Equal(finding(rep, "STATE_DRIFT").Addresses, at) || f.status(id) != registry.Partial {
				t.Fatalf("%s %+v", rep.Result, rep.Findings)
			}
			opt.AcceptLoss = at
			if rep := f.apply(opt); rep.Result != report.OK || rep.Transaction.ID != id || len(p.objects("p")) != 1 {
				t.Errorf("%s %+v", rep.Result, rep.Findings)
			}
		})
	}
}

// An object that is really gone goes out of the state, also with a run of
// reconcile on a newer commit since: the transaction held the address then.
func TestRecoverWhereAnObjectIsGone(t *testing.T) {
	for name, merged := range map[string]map[string]string{"the same settings": {"doc.md": "x"}, "from both places": farRegion} {
		t.Run(name, func(t *testing.T) {
			f, p := newPlaceFixture(t, nil)
			p.wont("far", "empty")
			f.merge(merged)
			f.branch("next", renamedP)
			id := f.diesBefore(f.options("next"))
			f.moveOn("one")
			f.compare()
			p.will("far", "empty")
			p.vanish("p")
			rep, err := f.recover(id, 24*time.Hour)
			if err != nil || f.hasP() || finding(rep, "DRIFT_IN_RANGE").Code != "" {
				t.Errorf("%v: %+v; %s", err, rep.Findings, f.raw())
			}
		})
	}
}

// A directory as an input is one path in the journal and many files here: that is
// no other input.
func TestDirectoryOfInputsIsTheSameInput(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	if err := os.MkdirAll(filepath.Join(f.root, "in"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.repo, ".git", "info", "exclude"), []byte("in/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(f.root, "in", name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.branch("one", renamedP)
	opt := f.options("one")
	opt.Inputs = []string{"in"}
	id := f.ok(f.apply(opt), "update stub_object.p").Transaction.ID
	f.run(f.repo, "git", "merge", "-q", "one")
	f.land(LandOptions{TxID: id})
	p.vanish("p")
	f.branch("next", map[string]string{"p.tf": renamed(stubObject("p", inUS), "p", "p3")})
	opt = f.options("next")
	opt.Inputs = []string{"in"}
	f.ok(f.apply(opt), "create stub_object.p")
}
