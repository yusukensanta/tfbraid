//go:build unix

package tx

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/metrics"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// These tests are about a state that has an object in another form than its
// provider reads it: null where the provider reads an empty collection. With a
// real provider that is tags that were never set (e2e/aws.sh). The built-in
// resource reads back what the state has, so the stand-in for a provider of
// replan_test.go makes the difference: the state has a null output, and reading
// gives {}. The engine is the real one, and a configuration can tell the two
// apart, as it can with a real provider.

// nullable is a configuration in which t and r read whether the output of q is
// null, and t reads the output of a as well. As long as q is what the state
// says, r does not depend on the local.
func nullable() map[string]string {
	return map[string]string{
		"q.tf": `resource "terraform_data" "q" {}`,
		"a.tf": `resource "terraform_data" "a" { input = "a0" }`,
		"l.tf": `locals { l = "v0" }`,
		"t.tf": `resource "terraform_data" "t" { input = "${terraform_data.q.output == null ? "null" : "empty"}-${terraform_data.a.output}-${local.l}" }`,
		"r.tf": `resource "terraform_data" "r" { input = terraform_data.q.output == null ? "same" : local.l }`,
	}
}

// attributeJSON returns the value of an attribute of a root resource in a
// state, as JSON. The state has an attribute of any type as an object of value
// and type, or as null.
func attributeJSON(t *testing.T, data []byte, name, attribute string) string {
	t.Helper()
	var st struct {
		Resources []struct {
			Name      string
			Instances []struct{ Attributes map[string]json.RawMessage }
		}
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	for _, r := range st.Resources {
		if r.Name != name {
			continue
		}
		raw := r.Instances[0].Attributes[attribute]
		var typed struct{ Value json.RawMessage }
		if json.Unmarshal(raw, &typed) == nil && typed.Value != nil {
			raw = typed.Value
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			t.Fatal(err)
		}
		return compact.String()
	}
	t.Fatalf("the state has no resource %s", name)
	return ""
}

// The change sets a local that t reads. The state has q with a null output,
// and the provider reads an empty collection: nobody changed q, but r reads
// the local only if the output is null, so with what was read r changes, too.
// The plan is made again from what was read, as for any difference, and it
// says nowhere that q was changed outside.
func TestPlanAgainForADifferenceOfRepresentationOnly(t *testing.T) {
	f := newFixture(t, ".", "", nullable())
	f.branch("change", map[string]string{"l.tf": `locals { l = "v1" }`})
	before := f.sharedState()
	if got := attributeJSON(t, before, "q", "output"); got != "null" {
		t.Fatalf("the test assumes a null output in the state, and it is %s", got)
	}

	commands := f.provider(reality{Empty: map[string][]string{"terraform_data.q": {"output"}}})
	var log bytes.Buffer
	rep, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, PRRef: "o/r#change", Log: &log})
	if err != nil {
		t.Fatal(err)
	}
	if got := writes(rep); got != "r update diff, t update diff" {
		t.Errorf("writes %q: the write of r, which reads the value that was read again, is missing", got)
	}
	if !has(rep, "r", "addr:terraform_data.q#output") {
		t.Errorf("the test assumes that the footprint names q: %+v", rep.Footprint)
	}
	// No finding: the plan is in line, and nothing was changed outside.
	if rep.Result != report.OK || rep.ExitCode() != 0 || len(rep.Findings) != 0 {
		t.Errorf("%+v %+v", rep, rep.Findings)
	}
	// The engine did list q, the state was refreshed once, and the second
	// plan with refresh found nothing: such a difference does not come back.
	if got, want := commands(), "4 plans, 2 with refresh, 1 refreshes; changed: q"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	for _, want := range []string{
		"1 resources that the plan depends on read back in another form than the state has them",
		"planning again from what was read (round 2 of 3)",
		"1 resources were read again and are as they were",
		"The plan depends on 1 of them",
	} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, log.String())
		}
	}
	if strings.Contains(log.String(), "changed outside") || strings.Contains(string(must(json.Marshal(rep))), "outside") {
		t.Errorf("something is said to be changed outside:\n%s\n%s", log.String(), must(json.Marshal(rep)))
	}
	if !bytes.Equal(f.sharedState(), before) {
		t.Error("the plan changed the shared state")
	}

	// The apply plans the same way and reports no drift either. What it only
	// read stays in the shared state as it was: that is for reconciliation.
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	applied, err := Apply(ctx, ApplyOptions{
		PlanOptions: PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, Coordinator: c, PRRef: "o/r#change"},
		Actor:       registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if applied.Result != report.OK || applied.Transaction.Status != "COMMITTED" || writes(applied) != "r update diff, t update diff" || len(applied.Findings) != 0 {
		t.Fatalf("apply: %+v %+v", applied, applied.Findings)
	}
	if got, want := inputs(t, f.sharedState()), "a=a0 q= r=v1 t=empty-a0-v1"; got != want {
		t.Errorf("shared state: %s, want %s", got, want)
	}
	if got := attributeJSON(t, f.sharedState(), "q", "output"); got != "null" {
		t.Errorf("the apply wrote q, which it only read: output %s", got)
	}
}

// Both kinds at once: q reads back in another form, and a was changed outside.
// Only a is reported as changed outside, and the plan is made from both.
func TestPlanReportsOnlyWhatWasReallyChangedOutside(t *testing.T) {
	f := newFixture(t, ".", "", nullable())
	f.branch("change", map[string]string{"l.tf": `locals { l = "v1" }`})
	before := f.sharedState()
	commands := f.provider(reality{
		Empty:   map[string][]string{"terraform_data.q": {"output"}},
		Objects: map[string]map[string]string{"terraform_data.a": {"output": "moved"}},
	})
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	check := func(what string, rep report.Report, log string) {
		t.Helper()
		if got := writes(rep); got != "r update diff, t update diff" || rep.Result != report.OK {
			t.Errorf("%s: writes %q, %+v", what, got, rep)
		}
		want := report.Finding{Code: "DRIFT_IN_RANGE", Addresses: []string{"terraform_data.a"}}
		if len(rep.Findings) != 1 {
			t.Fatalf("%s: findings %+v", what, rep.Findings)
		}
		want.Message = rep.Findings[0].Message
		if got := must(json.Marshal(rep.Findings[0])); !strings.Contains(want.Message, "changed outside tfbraid") || string(got) != string(must(json.Marshal(want))) {
			t.Errorf("%s: finding = %s\n     want %s", what, got, must(json.Marshal(want)))
		}
		if doc := string(must(json.Marshal(rep.Findings))); strings.Contains(doc, "terraform_data.q") {
			t.Errorf("%s: a finding names q, which nobody changed: %s", what, doc)
		}
		// One repeat for both, and each kind has its own line.
		for _, line := range []string{
			"1 resources that the plan depends on were changed outside tfbraid: planning again from what they are now (round 2 of 3)",
			"1 resources that the plan depends on read back in another form than the state has them",
			"1 resources were read again and are as they were",
		} {
			if !strings.Contains(log, line) {
				t.Errorf("%s: the log lacks %q:\n%s", what, line, log)
			}
		}
		if got, want := commands(), "4 plans, 2 with refresh, 1 refreshes; changed: a q"; got != want {
			t.Errorf("%s: %s, want %s", what, got, want)
		}
	}
	var log bytes.Buffer
	opt := PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, Coordinator: c, PRRef: "o/r#change", Log: &log}
	rep, err := Plan(ctx, opt)
	if err != nil {
		t.Fatal(err)
	}
	check("plan", rep, log.String())
	if !bytes.Equal(f.sharedState(), before) {
		t.Error("the plan changed the shared state")
	}
	log.Reset()
	applied, err := Apply(ctx, ApplyOptions{PlanOptions: opt, Actor: registry.Actor{Kind: "agent", Name: "test"}, Digest: rep.Transaction.PlanDigest})
	if err != nil {
		t.Fatal(err)
	}
	check("apply", applied, log.String())
	if applied.Transaction.Status != "COMMITTED" {
		t.Fatalf("apply: %+v", applied)
	}
	if got, want := inputs(t, f.sharedState()), "a=a0 q= r=v1 t=empty-moved-v1"; got != want {
		t.Errorf("shared state: %s, want %s", got, want)
	}
}

// An object that the refresh reaches and whose values the plan did not use, as
// in TestPlanLeavesDriftThatNothingReads, and whose difference is one of
// representation: no repeat, no finding, and it is not counted among what was
// changed outside.
func TestPlanLeavesARepresentationThatNothingReads(t *testing.T) {
	f := newFixture(t, ".", "", map[string]string{
		"p.tf": `resource "terraform_data" "p" {}`,
		"a.tf": `resource "terraform_data" "a" { input = "a0" }`,
		"b.tf": `resource "terraform_data" "b" { input = "${terraform_data.p.id}-${terraform_data.a.id}" }`,
		"t.tf": `resource "terraform_data" "t" { input = "${terraform_data.b.output}-t0" }`,
	})
	f.branch("change", map[string]string{"t.tf": `resource "terraform_data" "t" { input = "${terraform_data.b.output}-t1" }`})
	before := f.sharedState()
	commands := f.provider(reality{
		Empty:   map[string][]string{"terraform_data.p": {"output"}},
		Objects: map[string]map[string]string{"terraform_data.a": {"output": "moved"}},
	})
	var log bytes.Buffer
	rep, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, PRRef: "o/r#change", Log: &log})
	if err != nil {
		t.Fatal(err)
	}
	if got := writes(rep); got != "t update diff" || rep.Result != report.OK || len(rep.Findings) != 0 {
		t.Errorf("writes %q, %+v", got, rep)
	}
	if has(rep, "r", "addr:terraform_data.p") || has(rep, "r", "addr:terraform_data.p#output") || has(rep, "r", "addr:terraform_data.a#output") {
		t.Errorf("the test assumes that the footprint names neither p nor a: %+v", rep.Footprint)
	}
	if got, want := commands(), "2 plans, 1 with refresh, 0 refreshes; changed: a p"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	// One of the two was changed outside, and the log counts one.
	for _, want := range []string{
		"1 resources were changed outside tfbraid, and nothing in this plan depends on them",
		"1 resources were read again and are as they were",
		"The plan depends on 0 of them",
	} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, log.String())
		}
	}
	if !bytes.Equal(f.sharedState(), before) {
		t.Error("the plan changed the shared state")
	}
}

// After a round whose difference was one of representation, a write at that
// address keeps the label of a write that came from reading the object only if
// the round had it as such. A write that the base branch had planned before
// stays pending.
func TestBroughtBack(t *testing.T) {
	found := discover.Result{
		Drift:              []string{"t.changed", "t.form", "t.form_pending", "t.form_written"},
		RepresentationOnly: []string{"t.form", "t.form_pending", "t.form_written"},
		Writes: []discover.Write{
			{Address: "t.form_pending", Origin: "pending"}, {Address: "t.form_written", Origin: "drift"},
			{Address: "t.other", Origin: "drift"}, {Address: "t.own", Origin: "diff"},
		},
	}
	if got, want := broughtBack(found), []string{"t.changed", "t.form_written"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestRepresentationOnlyOfAPlan(t *testing.T) {
	entry := func(address string, before, after map[string]any, actions ...tfjson.Action) *tfjson.ResourceChange {
		return &tfjson.ResourceChange{Mode: tfjson.ManagedResourceMode, Address: address, Change: &tfjson.Change{Actions: actions, Before: before, After: after}}
	}
	null, empty, set := map[string]any{"tags": nil}, map[string]any{"tags": map[string]any{}}, map[string]any{"tags": map[string]any{"k": "v"}}
	moved := entry("t.moved", null, null, tfjson.ActionNoop)
	moved.PreviousAddress = "t.old"
	data := entry("data.t.read", null, empty, tfjson.ActionUpdate)
	data.Mode = tfjson.DataResourceMode
	plan := &tfjson.Plan{ResourceDrift: []*tfjson.ResourceChange{
		entry("t.form", null, empty, tfjson.ActionUpdate),
		entry("t.back", empty, null, tfjson.ActionUpdate),
		entry("t.changed", null, set, tfjson.ActionUpdate),
		entry("t.gone", empty, nil, tfjson.ActionDelete),
		// Two objects of one address, and one of them was changed.
		entry("t.both", null, empty, tfjson.ActionUpdate), entry("t.both", empty, set, tfjson.ActionUpdate),
		// A move beside it says nothing about the object.
		entry("t.form_moved", null, empty, tfjson.ActionUpdate), entry("t.form_moved", null, null, tfjson.ActionNoop),
		moved, data, entry("t.bare", nil, nil, tfjson.ActionUpdate), {Mode: tfjson.ManagedResourceMode, Address: "t.empty"},
	}}
	if got, want := representationOnly(plan), []string{"t.back", "t.form", "t.form_moved"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	// They are among the differences all the same: the state is behind there.
	found := planDifferences(plan)
	for _, a := range []string{"t.back", "t.form", "t.form_moved", "t.changed", "t.gone", "t.both", "t.bare"} {
		if !found[a].drift {
			t.Errorf("%s is not among what differs", a)
		}
	}
}

// reconciling is a fixture with a coordinator for the stand-in of a provider.
func reconciling(t *testing.T, files map[string]string) *applyFixture {
	t.Helper()
	f := newFixture(t, ".", "", files)
	db := filepath.Join(t.TempDir(), "log.db")
	c, err := sqlite.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &applyFixture{f, c, db}
}

// Both kinds at once, through the engine. The state has q and s with a null
// output where the provider reads an empty collection, and b was changed
// outside. Reconcile brings the state up to date at all three, and reports,
// attributes, and counts only b.
func TestReconcileTellsRepresentationFromDrift(t *testing.T) {
	f := reconciling(t, map[string]string{
		"q.tf":   `resource "terraform_data" "q" {}`,
		"s.tf":   `resource "terraform_data" "s" {}`,
		"b.tf":   `resource "terraform_data" "b" { input = "b0" }`,
		"out.tf": `output "q_unset" { value = terraform_data.q.output == null }`,
	})
	before := f.raw()
	var header struct{ Serial int64 }
	if err := json.Unmarshal([]byte(before), &header); err != nil {
		t.Fatal(err)
	}
	unset := func() string {
		return strings.TrimSpace(f.run(f.root, engineBinary(t), "output", "-json", "q_unset"))
	}
	if unset() != "true" {
		t.Fatalf("the test assumes that the output of q is null: %s", unset())
	}
	commands := f.provider(reality{
		Empty:   map[string][]string{"terraform_data.q": {"output"}, "terraform_data.s": {"output"}},
		Objects: map[string]map[string]string{"terraform_data.b": {"output": "moved"}},
	})

	// A dry run says the same and writes nothing.
	var log bytes.Buffer
	dry := f.reconcile(ReconcileOptions{Engine: f.bin, DryRun: true, Log: &log})
	if dry.Result != report.NeedsAttention || dry.ExitCode() != 4 || codes(dry) != "STATE_DRIFT b" || !dry.Findings[0].Blocking || dry.Transaction != nil {
		t.Fatalf("dry run: %+v %+v", dry, dry.Findings)
	}
	if rc := *dry.Reconciliation; rc != (report.Reconciliation{Serial: header.Serial, DryRun: true, Checked: 3, Drifted: 1, RepresentationOnly: 2}) {
		t.Errorf("dry run: %+v", rc)
	}
	if !strings.Contains(log.String(), "the state had 2 resources in another form than the provider reads them") ||
		!strings.Contains(log.String(), "A run without -dry-run brings it up to date") {
		t.Errorf("the log of the dry run:\n%s", log.String())
	}
	if reg, _, _ := f.c.Load(ctx); len(reg.Txs) != 0 || len(f.verifications()) != 0 || f.raw() != before {
		t.Errorf("a dry run reserved, recorded, or wrote: %+v %+v", reg.Txs, f.verifications())
	}
	if got, want := commands(), "0 plans, 1 with refresh, 0 refreshes; changed: b q s"; got != want {
		t.Errorf("dry run: %s, want %s", got, want)
	}

	log.Reset()
	rep := f.reconcile(ReconcileOptions{Engine: f.bin, Log: &log})
	if rep.Result != report.OK || codes(rep) != "STATE_DRIFT b" || rep.Findings[0].Blocking || *rep.Findings[0].Cause != (report.Cause{Kind: "outside"}) {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if rc := *rep.Reconciliation; rc != (report.Reconciliation{
		Serial: header.Serial, Checked: 3, Drifted: 1, Repaired: 1, RepresentationOnly: 2, Recorded: true, StateRepairTx: rep.Transaction.ID,
	}) {
		t.Errorf("%+v", rc)
	}
	doc := string(must(json.Marshal(rep)))
	if strings.Contains(doc, "terraform_data.q") || strings.Contains(doc, "terraform_data.s") || !strings.Contains(doc, `"representation_only":2`) {
		t.Errorf("the report names what nobody changed, or lacks its count: %s", doc)
	}
	if !strings.Contains(log.String(), "the state had 2 resources in another form than the provider reads them") ||
		!strings.Contains(log.String(), "It is up to date now") || !strings.Contains(log.String(), "they are no drift") {
		t.Errorf("the log:\n%s", log.String())
	}
	// The state has all three as they were read: nothing is left behind.
	now := []byte(f.raw())
	if q, s, b := attributeJSON(t, now, "q", "output"), attributeJSON(t, now, "s", "output"), attributeJSON(t, now, "b", "output"); q != "{}" || s != "{}" || b != `"moved"` {
		t.Errorf("the state was not brought up to date: the outputs are q %s, s %s, b %s", q, s, b)
	}
	// One transaction read all three again, and it has ended.
	reg, _, _ := f.c.Load(ctx)
	if len(reg.Txs) != 1 {
		t.Fatalf("%+v", reg.Txs)
	}
	tx := reg.Txs[0]
	if tx.Kind != "repair" || tx.Status != registry.Landed ||
		!reflect.DeepEqual(writtenAddresses(tx), []string{"terraform_data.b", "terraform_data.q", "terraform_data.s"}) {
		t.Errorf("%+v", tx)
	}
	// The record has the one change from outside, and nothing for the others.
	want := coord.Verification{Seq: 0, Serial: header.Serial, CommitSHA: rep.BaseSHA, Checked: 3, Drifted: 1, Repaired: 1, ByOutside: 1, At: rep.GeneratedAt}
	if all := f.verifications(); len(all) != 1 || !all[0].Same(want) {
		t.Errorf("verifications: %+v, want %+v", all, want)
	}
	// The output that reads q follows, as after any repair of the state.
	if unset() != "false" {
		t.Errorf("the output that reads q was not settled: %s", unset())
	}
	// The objects were read again once, in the private workspace.
	got := commands()
	if _, shared, _ := strings.Cut(got, "; in the shared directory: "); !strings.Contains(got, "1 with refresh, 1 refreshes; changed: b q s") ||
		strings.Contains(shared, "-refresh-only") {
		t.Errorf("%s", got)
	}

	// The next run finds nothing: what was read is what the state has.
	again := f.reconcile(ReconcileOptions{Engine: f.bin})
	if again.Result != report.OK || len(again.Findings) != 0 || again.Transaction != nil ||
		again.Reconciliation.RepresentationOnly != 0 || again.Reconciliation.Drifted != 0 || again.Reconciliation.Checked != 3 {
		t.Errorf("%+v %+v %+v", again, again.Findings, again.Reconciliation)
	}
}

// With nothing but such differences, a run finds no drift at all: the result
// is ok, also for a dry run, and the record of the run has none.
func TestReconcileOfRepresentationAloneFindsNoDrift(t *testing.T) {
	f := reconciling(t, map[string]string{
		"q.tf": `resource "terraform_data" "q" {}`,
		"b.tf": `resource "terraform_data" "b" { input = "b0" }`,
	})
	before := f.raw()
	f.provider(reality{Empty: map[string][]string{"terraform_data.q": {"output"}}})
	dry := f.reconcile(ReconcileOptions{Engine: f.bin, DryRun: true})
	if dry.Result != report.OK || dry.ExitCode() != 0 || len(dry.Findings) != 0 || dry.Transaction != nil ||
		dry.Reconciliation.RepresentationOnly != 1 || dry.Reconciliation.Drifted != 0 || f.raw() != before {
		t.Fatalf("dry run: %+v %+v %+v", dry, dry.Findings, dry.Reconciliation)
	}
	rep := f.reconcile(ReconcileOptions{Engine: f.bin})
	if rep.Result != report.OK || rep.ExitCode() != 0 || len(rep.Findings) != 0 || rep.Transaction == nil || rep.Transaction.Kind != "repair" ||
		rep.Transaction.Status != "LANDED" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	rc := *rep.Reconciliation
	if rc.Checked != 2 || rc.Drifted != 0 || rc.Repaired != 0 || rc.RepresentationOnly != 1 || !rc.Recorded || rc.StateRepairTx != rep.Transaction.ID {
		t.Errorf("%+v", rc)
	}
	if got := attributeJSON(t, []byte(f.raw()), "q", "output"); got != "{}" {
		t.Errorf("the state was not brought up to date: %s", got)
	}
	all := f.verifications()
	if len(all) != 1 || all[0].Checked != 2 || all[0].Drifted+all[0].Repaired+all[0].ByOutside+all[0].ByTransaction+all[0].ByUnknown != 0 || len(all[0].Transactions) != 0 {
		t.Errorf("verifications: %+v", all)
	}
}

// noRecords is a coordinator that has lost what transactions wrote, so that
// the position decides the cause of a difference (DESIGN.md 13.9, step 6).
type noRecords struct{ coord.Coordinator }

func (noRecords) Writes(context.Context, string) ([]coord.Write, error) { return nil, nil }

// The drift repair rate is made from the transactions that a run names as the
// cause of a difference. Two changes have landed. What the one wrote reads
// back in another form, and what the other wrote was really not as the state
// had it. By position, each would be put down to its transaction: only the
// real one is, and only it enters the rate.
func TestRepresentationIsNoCauseForTheDriftRepairRate(t *testing.T) {
	f := newApplyFixture(t)
	ids := map[string]string{}
	for _, name := range []string{"d", "e"} {
		ids[name] = f.apply(f.options(name)).Transaction.ID
		f.landed(ids[name], name, name)
	}
	idD := f.attribute("d", "id")
	c := noRecords{f.c}
	reality := &fakeReality{form: []string{"terraform_data.d"}, drifted: []string{"terraform_data.e"}}
	run := func(opt ReconcileOptions) report.Report {
		t.Helper()
		opt.Dir, opt.Base, opt.Engine, opt.Coordinator, opt.fake = f.root, "main", f.bin, c, reality
		rep, err := Reconcile(ctx, opt)
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	causes := func(rep report.Report) string {
		var out []string
		for _, fd := range rep.Findings {
			out = append(out, fd.Code+" "+strings.Join(fd.Addresses, ",")+" "+fd.Cause.Kind+" "+fd.Cause.Tx+" "+fd.Cause.By)
		}
		return strings.Join(out, "; ")
	}
	want := "STATE_DRIFT terraform_data.e transaction " + ids["e"] + " footprint"
	dry := run(ReconcileOptions{DryRun: true})
	if got := causes(dry); got != want || dry.Reconciliation.RepresentationOnly != 1 || dry.Reconciliation.Drifted != 1 {
		t.Fatalf("dry run: %s, want %s; %+v", got, want, dry.Reconciliation)
	}
	reality.refreshed = seen("seen-again", "d", "e")
	rep := run(ReconcileOptions{})
	if got := causes(rep); got != want || rep.Result != report.OK {
		t.Fatalf("%s, want %s; %+v", got, want, rep)
	}
	if rc := rep.Reconciliation; rc.RepresentationOnly != 1 || rc.Drifted != 1 || rc.Repaired != 1 {
		t.Errorf("%+v", rc)
	}
	// Both were read again and are in the state as they were read.
	if f.attribute("d", "id") != "seen-again" || f.attribute("e", "id") != "seen-again" || idD == "seen-again" {
		t.Errorf("IDs: d %q, e %q", f.attribute("d", "id"), f.attribute("e", "id"))
	}
	all := f.verifications()
	if len(all) != 1 || all[0].Drifted != 1 || all[0].Repaired != 1 || all[0].ByTransaction != 1 || all[0].ByOutside != 0 || all[0].ByUnknown != 0 ||
		!slices.Equal(all[0].Transactions, []string{ids["e"]}) {
		t.Fatalf("verifications: %+v", all)
	}
	// One of the two landed changes is behind a difference, not both.
	txs, err := f.c.Transactions(ctx, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	export := metrics.Compute(time.Now().Add(-time.Hour), time.Now().Add(time.Hour), nil, txs, all)
	if got := export.Rates.DriftRepair; got.Numerator != 1 || got.Denominator != 2 {
		t.Errorf("drift repair rate: %d of %d, want 1 of 2", got.Numerator, got.Denominator)
	}
}
