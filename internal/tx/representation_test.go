//go:build unix

package tx

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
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
	"github.com/yusukensanta/tfbraid/internal/footprint"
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
//
// The tags of a real provider have a fixed type, and a state writes their null
// and their empty map as a plan does. The output of the built-in resource has
// none: the engine writes its null without a type, and any other value as an
// object of value and type. So the tests first write the null with a type
// (typedNull), which the engine reads and keeps, and which then differs from an
// empty collection as the null of a fixed type does.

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

// typedNull writes the output of root resources into the shared state as the
// null of a map of strings: what a provider leaves of an attribute of that
// type that was never set.
func (f *fixture) typedNull(names ...string) {
	f.t.Helper()
	file := statePath(f.root, cmpOr(f.workspace, "default"))
	data, err := os.ReadFile(file)
	if err != nil {
		f.t.Fatal(err)
	}
	var st map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&st); err != nil {
		f.t.Fatal(err)
	}
	done := 0
	for _, res := range st["resources"].([]any) {
		res := res.(map[string]any)
		if res["mode"] == "managed" && res["module"] == nil && slices.Contains(names, res["name"].(string)) {
			attributes := res["instances"].([]any)[0].(map[string]any)["attributes"].(map[string]any)
			if attributes["output"] != nil {
				f.t.Fatalf("the output of %s is not null", res["name"])
			}
			attributes["output"] = map[string]any{"value": nil, "type": []any{"map", "string"}}
			done++
		}
	}
	if done != len(names) {
		f.t.Fatalf("the state has %d of %q", done, names)
	}
	serial, err := st["serial"].(json.Number).Int64()
	if err != nil {
		f.t.Fatal(err)
	}
	st["serial"] = serial + 1
	if err := os.WriteFile(file, must(json.MarshalIndent(st, "", "  ")), 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.run(f.root, engineBinary(f.t), "plan", "-detailed-exitcode") // the engine takes it, and nothing differs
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
	f.typedNull("q")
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
		"planning again from what is read now (round 2 of 3)",
		"1 resources were read again and are as they were",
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
	f.typedNull("q")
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
	opt.Head = rep.HeadSHA // an approval names the commit of the plan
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
	f.typedNull("p")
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

// An address of representation only is among the differences of a plan all the
// same: the state is behind there.
func TestRepresentationIsAmongTheDifferences(t *testing.T) {
	entry := func(address string, before, after map[string]any) *tfjson.ResourceChange {
		return &tfjson.ResourceChange{
			Mode: tfjson.ManagedResourceMode, Address: address,
			Change: &tfjson.Change{Actions: tfjson.Actions{tfjson.ActionUpdate}, Before: before, After: after},
		}
	}
	null, empty, set := map[string]any{"tags": nil}, map[string]any{"tags": map[string]any{}}, map[string]any{"tags": map[string]any{"k": "v"}}
	plan := &tfjson.Plan{ResourceDrift: []*tfjson.ResourceChange{entry("t.form", null, empty), entry("t.changed", null, set)}}
	if got := discover.RepresentationOnlyAddresses(plan.ResourceDrift); !slices.Equal(got, []string{"t.form"}) {
		t.Errorf("of representation only: %q", got)
	}
	found := planDifferences(plan)
	if !found["t.form"].drift || !found["t.changed"].drift {
		t.Errorf("%+v", found)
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
	f.typedNull("q", "s")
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
	f.typedNull("q")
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

// causes returns the findings of a report with their causes.
func causes(rep report.Report) string {
	var out []string
	for _, fd := range rep.Findings {
		cause := "-"
		if fd.Cause != nil {
			cause = strings.TrimSpace(fd.Cause.Kind + " " + fd.Cause.Tx + " " + fd.Cause.By)
		}
		out = append(out, fd.Code+" "+strings.ReplaceAll(strings.Join(fd.Addresses, ","), "terraform_data.", "")+" "+cause)
	}
	return strings.Join(out, "; ")
}

// unended is a coordinator that does not know how a write ended.
type unended struct{ coord.Coordinator }

func (u unended) Writes(ctx context.Context, id string) ([]coord.Write, error) {
	writes, err := u.Coordinator.Writes(ctx, id)
	for i := range writes {
		writes[i].Outcome, writes[i].AfterDigest = "", ""
	}
	return writes, err
}

// The drift repair rate is made from the transactions that a run names as the
// at fault for a difference. Two changes have landed: one created q, and one
// changed e. q reads back in another form than its creation left in the state,
// and e was really not as the state had it. By position, each would be put
// down to its transaction: only the real one is, and only it enters the rate.
// The log has the writes of both without how they ended, so no digest decides.
func TestRepresentationIsNoCauseForTheDriftRepairRate(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("q", map[string]string{"q.tf": `resource "terraform_data" "q" {}`})
	ids := map[string]string{}
	for _, name := range []string{"q", "e"} {
		ids[name] = f.apply(f.options(name)).Transaction.ID
		f.landed(ids[name], name, name)
	}
	f.typedNull("q")
	f.provider(reality{
		Empty:   map[string][]string{"terraform_data.q": {"output"}},
		Objects: map[string]map[string]string{"terraform_data.e": {"output": "moved"}},
	})
	c := unended{f.c}
	run := func(opt ReconcileOptions) report.Report {
		t.Helper()
		opt.Dir, opt.Base, opt.Engine, opt.Coordinator = f.root, "main", f.bin, c
		rep, err := Reconcile(ctx, opt)
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	want := "STATE_DRIFT e transaction " + ids["e"] + " writes"
	dry := run(ReconcileOptions{DryRun: true})
	if got := causes(dry); got != want || dry.Reconciliation.RepresentationOnly != 1 || dry.Reconciliation.Drifted != 1 {
		t.Fatalf("dry run: %s, want %s; %+v", got, want, dry.Reconciliation)
	}
	rep := run(ReconcileOptions{})
	if got := causes(rep); got != want || rep.Result != report.OK {
		t.Fatalf("%s, want %s; %+v", got, want, rep)
	}
	if rc := rep.Reconciliation; rc.RepresentationOnly != 1 || rc.Drifted != 1 || rc.Repaired != 1 {
		t.Errorf("%+v", rc)
	}
	// Both were read again and are in the state as they were read.
	now := []byte(f.raw())
	if q, e := attributeJSON(t, now, "q", "output"), attributeJSON(t, now, "e", "output"); q != "{}" || e != `"moved"` {
		t.Errorf("the outputs in the state are q %s, e %s", q, e)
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

// The plan of reconcile reads the objects, and the repair reads them a second
// time and writes what it reads. q is null in the state and an empty
// collection when the plan reads it: a difference of representation. Before
// the repair reads it again, someone sets a tag on it outside. What is written
// to the state is that change, so it is drift, with a cause and in every
// count, whatever the plan called it.
func TestReconcileReportsWhatWasChangedBeforeItWasReadAgain(t *testing.T) {
	f := reconciling(t, map[string]string{
		"q.tf": `resource "terraform_data" "q" {}`,
		"s.tf": `resource "terraform_data" "s" {}`,
		"b.tf": `resource "terraform_data" "b" { input = "b0" }`,
	})
	f.typedNull("q", "s")
	before := f.raw()
	var header struct{ Serial int64 }
	if err := json.Unmarshal([]byte(before), &header); err != nil {
		t.Fatal(err)
	}
	// The first read is that of the plan, and the second that of the repair.
	commands := f.provider(reality{
		Empty: map[string][]string{"terraform_data.q": {"output"}, "terraform_data.s": {"output"}},
		Later: map[string]map[string]any{"terraform_data.q": {"output": map[string]any{"owner": "someone"}}}, From: 2,
	})
	var log bytes.Buffer
	rep := f.reconcile(ReconcileOptions{Engine: f.bin, Log: &log})
	if got, want := causes(rep), "STATE_DRIFT q outside"; got != want || rep.Result != report.OK || rep.Findings[0].Blocking {
		t.Fatalf("%s, want %s; %+v", got, want, rep)
	}
	if rc := *rep.Reconciliation; rc != (report.Reconciliation{
		Serial: header.Serial, Checked: 3, Drifted: 1, Repaired: 1, RepresentationOnly: 1, Recorded: true, StateRepairTx: rep.Transaction.ID,
	}) {
		t.Errorf("%+v", rc)
	}
	// The plan had listed both as null against empty, and nothing else.
	if got := commands(); !strings.Contains(got, "1 with refresh, 1 refreshes; changed: q s") {
		t.Errorf("%s", got)
	}
	if !strings.Contains(log.String(), "1 resources that the plan found in another form only are not what the state had when they were read again: they are drift") ||
		!strings.Contains(log.String(), "the state had 1 resources in another form than the provider reads them") {
		t.Errorf("the log:\n%s", log.String())
	}
	now := []byte(f.raw())
	if q, s := attributeJSON(t, now, "q", "output"), attributeJSON(t, now, "s", "output"); q != `{"owner":"someone"}` || s != "{}" {
		t.Errorf("the outputs in the state are q %s, s %s", q, s)
	}
	want := coord.Verification{Seq: 0, Serial: header.Serial, CommitSHA: rep.BaseSHA, Checked: 3, Drifted: 1, Repaired: 1, ByOutside: 1, At: rep.GeneratedAt}
	if all := f.verifications(); len(all) != 1 || !all[0].Same(want) {
		t.Errorf("verifications: %+v, want %+v", all, want)
	}
	// Nothing is left for the next run to find.
	again := f.reconcile(ReconcileOptions{Engine: f.bin})
	if len(again.Findings) != 0 || again.Reconciliation.RepresentationOnly != 0 || again.Reconciliation.Drifted != 0 {
		t.Errorf("%+v %+v", again.Findings, again.Reconciliation)
	}
}

// gone takes a root resource out of a private state: what reading the real
// objects again leaves of one that was deleted outside.
func gone(name string) func(string) error {
	return func(file string) error {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		var st map[string]json.RawMessage
		var resources []map[string]json.RawMessage
		if err := json.Unmarshal(data, &st); err != nil {
			return err
		}
		if err := json.Unmarshal(st["resources"], &resources); err != nil {
			return err
		}
		resources = slices.DeleteFunc(resources, func(r map[string]json.RawMessage) bool { return string(r["name"]) == `"`+name+`"` })
		st["resources"], _ = json.Marshal(resources)
		return os.WriteFile(file, must(json.Marshal(st)), 0o600)
	}
}

// The same when the object is gone at the second read: the state loses it,
// and that is reported as drift. The transaction that wrote d recorded what it
// left, the state still had that, and the object is no longer as that: a change
// from outside, told by the digest of the log as for any drift.
func TestReconcileReportsWhatWasDeletedBeforeItWasReadAgain(t *testing.T) {
	f := newApplyFixture(t)
	id := f.apply(f.options("d")).Transaction.ID
	f.landed(id, "d", "d")
	rep := f.reconcile(ReconcileOptions{Engine: f.bin, fake: &fakeReality{form: []string{"terraform_data.d"}, refreshed: gone("d")}})
	if got, want := causes(rep), "STATE_DRIFT d outside"; got != want {
		t.Fatalf("%s, want %s; %+v", got, want, rep)
	}
	if rc := rep.Reconciliation; rc.Drifted != 1 || rc.Repaired != 1 || rc.RepresentationOnly != 0 {
		t.Errorf("%+v", rc)
	}
	if got := f.state(); strings.Contains(got, "d=") {
		t.Errorf("the state still has d: %s", got)
	}
	if all := f.verifications(); len(all) != 1 || all[0].Drifted != 1 || all[0].Repaired != 1 || all[0].ByOutside != 1 || all[0].ByTransaction != 0 {
		t.Errorf("verifications: %+v", all)
	}
	// A dry run reads once: it goes by what the plan says.
	g := newApplyFixture(t)
	dry := g.reconcile(ReconcileOptions{Engine: g.bin, DryRun: true, fake: &fakeReality{
		form: []string{"terraform_data.d"}, refreshed: func(string) error { t.Error("a dry run read the resources again"); return nil },
	}})
	if dry.Result != report.OK || len(dry.Findings) != 0 || dry.Reconciliation.RepresentationOnly != 1 {
		t.Errorf("dry run: %+v %+v", dry.Findings, dry.Reconciliation)
	}
}

// The null of an attribute without a fixed type has another shape in a state
// than its empty collection: plain null against an object of value and type.
// The plan lists it as null against empty, so a dry run counts it as a
// difference of representation. The run that reads it again compares what the
// state has and reports it as drift, as before the two were told apart: a
// doubtful case counts as a change (DESIGN.md 13.9, limits).
func TestANullWithoutATypeIsReportedAsDrift(t *testing.T) {
	f := reconciling(t, map[string]string{"q.tf": `resource "terraform_data" "q" {}`})
	f.provider(reality{Empty: map[string][]string{"terraform_data.q": {"output"}}})
	dry := f.reconcile(ReconcileOptions{Engine: f.bin, DryRun: true})
	if len(dry.Findings) != 0 || dry.Reconciliation.RepresentationOnly != 1 {
		t.Errorf("dry run: %+v %+v", dry.Findings, dry.Reconciliation)
	}
	rep := f.reconcile(ReconcileOptions{Engine: f.bin})
	if got, want := causes(rep), "STATE_DRIFT q outside"; got != want || rep.Reconciliation.RepresentationOnly != 0 || rep.Reconciliation.Repaired != 1 {
		t.Errorf("%s, want %s; %+v", got, want, rep.Reconciliation)
	}
}

// Where the configuration differs as well at an address of representation
// only, that difference has a cause, and for it the real object counts as what
// the state had. The change of d was applied and never merged: the state has
// what its transaction left, so the transaction is the cause. Were the object
// taken for changed, the same records would say that it was changed outside.
func TestConfigDifferenceWhereOnlyTheRepresentationDiffers(t *testing.T) {
	f := newApplyFixture(t)
	x := f.apply(f.options("d")).Transaction.ID
	f.land(LandOptions{TxID: x, SkipOutputs: true, Unmerged: true}) // landed, and never merged
	reality := &fakeReality{form: []string{"terraform_data.d"}}
	want := "CONFIG_DRIFT d transaction " + x + " writes"
	dry := f.reconcile(ReconcileOptions{Engine: f.bin, DryRun: true, fake: reality})
	if got := causes(dry); got != want || dry.Reconciliation.RepresentationOnly != 1 || dry.Reconciliation.Drifted != 0 {
		t.Fatalf("dry run: %s, want %s; %+v", got, want, dry.Reconciliation)
	}
	// The run reads d again and finds it as the state has it.
	rep := f.reconcile(ReconcileOptions{Engine: f.bin, fake: reality})
	if got := causes(rep); got != want || rep.Reconciliation.RepresentationOnly != 1 || rep.Reconciliation.Drifted != 0 {
		t.Fatalf("%s, want %s; %+v", got, want, rep.Reconciliation)
	}
	if all := f.verifications(); len(all) != 1 || all[0].ByTransaction != 1 || all[0].ByOutside != 0 || !slices.Equal(all[0].Transactions, []string{x}) {
		t.Errorf("verifications: %+v", all)
	}
}

// A difference of representation at an address that a transaction holds, or
// that cannot be reserved, is left alone like any other and is in no count
// but that of what was skipped.
func TestRepresentationWhereATransactionIsInTheWay(t *testing.T) {
	f := newApplyFixture(t)
	// The change of a is applied and not landed. Its plan read b, so its
	// transaction holds b as well, where nothing differs but the form.
	held := f.apply(f.options("a")).Transaction.ID
	if tx := f.tx(held); !slices.ContainsFunc(tx.Claims, func(c footprint.Claim) bool {
		return c.Key == "addr:terraform_data.b#output" && c.Mode == footprint.Read
	}) {
		t.Fatalf("the test assumes that the transaction reads b: %+v", tx.Claims)
	}
	// Another change has waited for e so long that nothing may overtake it:
	// the reservation of the repair is refused there.
	now := time.Now()
	if _, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
		reg.Tickets = append(reg.Tickets, registry.Ticket{
			TxID: "QUEUED", PRRef: "o/r#e", Claims: []footprint.Claim{claim("w", "addr:terraform_data.e")},
			Since: now.Add(-time.Hour), Until: now.Add(time.Hour),
		})
		return reg, nil
	}); err != nil {
		t.Fatal(err)
	}
	form := []string{"terraform_data.b", "terraform_data.d", "terraform_data.e"}
	// notSettled returns which of b, d, and e the one finding names. It names
	// a as well, which the base branch plans to change back, and with some
	// engines c, whose plan is not known while that of a is open.
	notSettled := func(rep report.Report) string {
		t.Helper()
		if len(rep.Findings) != 1 || rep.Findings[0].Code != "NOT_SETTLED" || !slices.Contains(rep.Findings[0].Addresses, "terraform_data.a") {
			t.Fatalf("findings: %+v", rep.Findings)
		}
		return strings.Join(filter(rep.Findings[0].Addresses, func(a string) bool { return slices.Contains(form, a) }), " ")
	}
	dry := f.reconcile(ReconcileOptions{Engine: f.bin, DryRun: true, fake: &fakeReality{form: form}})
	if got := notSettled(dry); got != "terraform_data.b" || dry.Reconciliation.RepresentationOnly != 2 {
		t.Errorf("dry run: not settled %s; %+v", got, dry.Reconciliation)
	}
	rep := f.reconcile(ReconcileOptions{Engine: f.bin, fake: &fakeReality{form: form}})
	if got := notSettled(rep); got != "terraform_data.b terraform_data.e" || rep.Result != report.OK {
		t.Fatalf("not settled %s; %+v", got, rep)
	}
	// Only d was read again and written.
	if rc := rep.Reconciliation; rc.RepresentationOnly != 1 || rc.Drifted != 0 || rc.Repaired != 0 || rc.Skipped != len(rep.Findings[0].Addresses) {
		t.Errorf("%+v", rc)
	}
	reg, _, _ := f.c.Load(ctx)
	if tx, ok := reg.Find(rep.Transaction.ID); !ok || !reflect.DeepEqual(writtenAddresses(tx), []string{"terraform_data.d"}) {
		t.Errorf("the repair: %+v", tx)
	}
}

// The plan reads q as null against empty and plans again. Before the refresh
// of the repeat reads q a second time, someone sets a tag on it outside. The
// next round finds the private state in line with the object and lists
// nothing, so the refresh is where the change is seen: q is named as changed
// outside, and the plan is made from what it is.
func TestPlanNamesWhatWasChangedBeforeItWasReadAgain(t *testing.T) {
	f := newFixture(t, ".", "", nullable())
	f.typedNull("q")
	f.branch("change", map[string]string{"l.tf": `locals { l = "v1" }`})
	before := f.sharedState()
	// The first read is the plan with refresh, the second the refresh.
	commands := f.provider(reality{
		Empty: map[string][]string{"terraform_data.q": {"output"}},
		Later: map[string]map[string]any{"terraform_data.q": {"output": map[string]any{"owner": "someone"}}}, From: 2,
	})
	var log bytes.Buffer
	rep, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, PRRef: "o/r#change", Log: &log})
	if err != nil {
		t.Fatal(err)
	}
	if got := writes(rep); got != "r update diff, t update diff" || rep.Result != report.OK {
		t.Errorf("writes %q, %+v", got, rep)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Code != "DRIFT_IN_RANGE" || rep.Findings[0].Blocking ||
		!slices.Equal(rep.Findings[0].Addresses, []string{"terraform_data.q"}) {
		t.Errorf("findings: %+v", rep.Findings)
	}
	// The engine listed q once, as null against empty; the second round found
	// nothing.
	if got, want := commands(), "4 plans, 2 with refresh, 1 refreshes; changed: q"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	if !strings.Contains(log.String(), "1 resources that read back in another form only were changed outside tfbraid before they were read again") ||
		strings.Contains(log.String(), "are as they were") {
		t.Errorf("the log:\n%s", log.String())
	}
	if !bytes.Equal(f.sharedState(), before) {
		t.Error("the plan changed the shared state")
	}
}

// One round finds q in another form only, and the next finds it changed:
// someone set a tag on it after the refresh. An address that any round found
// changed counts as changed: it is named, and it is not among what was read
// again and is as it was.
func TestAnAddressThatALaterRoundFindsChangedCountsAsChanged(t *testing.T) {
	f := newFixture(t, ".", "", nullable())
	f.typedNull("q")
	f.branch("change", map[string]string{"l.tf": `locals { l = "v1" }`})
	// The reads: plan, refresh, plan, refresh, plan.
	commands := f.provider(reality{
		Empty: map[string][]string{"terraform_data.q": {"output"}},
		Later: map[string]map[string]any{"terraform_data.q": {"output": map[string]any{"owner": "someone"}}}, From: 3,
	})
	var log bytes.Buffer
	rep, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, PRRef: "o/r#change", Log: &log})
	if err != nil {
		t.Fatal(err)
	}
	if got := writes(rep); got != "r update diff, t update diff" || rep.Result != report.OK {
		t.Errorf("writes %q, %+v", got, rep)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Code != "DRIFT_IN_RANGE" || rep.Findings[0].Blocking ||
		!slices.Equal(rep.Findings[0].Addresses, []string{"terraform_data.q"}) {
		t.Errorf("findings: %+v", rep.Findings)
	}
	if got, want := commands(), "6 plans, 3 with refresh, 2 refreshes; changed: q, q"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	for _, want := range []string{
		"1 resources that the plan depends on read back in another form than the state has them",
		"1 resources that the plan depends on were changed outside tfbraid: planning again from what they are now (round 3 of 3)",
	} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, log.String())
		}
	}
	if strings.Contains(log.String(), "are as they were") {
		t.Errorf("the log counts q among what nobody changed:\n%s", log.String())
	}
}

// The base branch has a change of q that is not applied yet, and q reads back
// in another form. The plan repeats, and the base plan of the second round has
// the write of q as the first had it: it waits on the base branch, and no
// reading of the object brought it. It stays pending.
func TestAPendingWriteStaysPendingAfterARepeatForARepresentation(t *testing.T) {
	f := newFixture(t, ".", "", map[string]string{
		"q.tf": `resource "terraform_data" "q" {}`,
		"l.tf": `locals { l = "v0" }`,
		"t.tf": `resource "terraform_data" "t" { input = "${terraform_data.q.output == null ? "null" : "set"}-${local.l}" }`,
	})
	f.typedNull("q")
	f.commit(map[string]string{"q.tf": `resource "terraform_data" "q" { input = "x" }`}) // merged, and not applied
	f.branch("change", map[string]string{"l.tf": `locals { l = "v1" }`})
	commands := f.provider(reality{Empty: map[string][]string{"terraform_data.q": {"output"}}})
	var log bytes.Buffer
	rep, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, PRRef: "o/r#change", Log: &log})
	if err != nil {
		t.Fatal(err)
	}
	if got := writes(rep); got != "q update pending, t update diff" || rep.Result != report.OK || len(rep.Findings) != 0 {
		t.Errorf("writes %q, %+v %+v", got, rep, rep.Findings)
	}
	// It did repeat, for q, which the footprint names as a write.
	if got, want := commands(), "4 plans, 2 with refresh, 1 refreshes; changed: q"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	if !strings.Contains(log.String(), "1 resources that the plan depends on read back in another form than the state has them") {
		t.Errorf("the log:\n%s", log.String())
	}
}
