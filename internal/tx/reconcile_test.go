package tx

import (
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
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

func TestPlanDifferences(t *testing.T) {
	rc := func(mode tfjson.ResourceMode, address string, actions ...tfjson.Action) *tfjson.ResourceChange {
		return &tfjson.ResourceChange{Mode: mode, Address: address, Change: &tfjson.Change{Actions: actions}}
	}
	managed, data := tfjson.ManagedResourceMode, tfjson.DataResourceMode
	imported := rc(managed, "t.imported", tfjson.ActionNoop)
	imported.Change.Importing = &tfjson.Importing{ID: "i"}
	got := planDifferences(&tfjson.Plan{
		ResourceChanges: []*tfjson.ResourceChange{
			rc(managed, "t.same", tfjson.ActionNoop), rc(managed, "t.update", tfjson.ActionUpdate),
			rc(managed, "t.both", tfjson.ActionDelete, tfjson.ActionCreate), rc(managed, "t.gone", tfjson.ActionCreate),
			rc(data, "data.t.read", tfjson.ActionRead), imported, {Mode: managed, Address: "t.empty"},
		},
		ResourceDrift: []*tfjson.ResourceChange{
			rc(managed, "t.both", tfjson.ActionUpdate), rc(managed, "t.gone", tfjson.ActionDelete),
			rc(managed, "t.stale", tfjson.ActionUpdate), rc(managed, "t.moved", tfjson.ActionNoop), rc(data, "data.t.read", tfjson.ActionUpdate),
		},
	})
	type d = struct{ drift, change bool }
	want := differences{
		"t.same": d{}, "t.update": d{change: true}, "t.both": d{drift: true, change: true}, "t.gone": d{drift: true, change: true},
		"t.imported": d{change: true}, "t.stale": d{drift: true}, "t.moved": d{},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if got := strings.Join(got.addresses(), " "); got != "t.both t.gone t.imported t.moved t.same t.stale t.update" {
		t.Errorf("addresses = %s", got)
	}
}

func claim(mode footprint.Mode, key string) footprint.Claim {
	return footprint.Claim{Key: footprint.Key(key), Mode: mode}
}

func TestInFlight(t *testing.T) {
	tx := func(id string, status registry.Status, released int64, claims ...footprint.Claim) registry.Tx {
		return registry.Tx{ID: id, PRRef: "o/r#" + id, Status: status, ReleasedSeq: released, Claims: claims}
	}
	reg := registry.Registry{Seq: 9, Txs: []registry.Tx{
		tx("HOLDS", registry.Committed, 0, claim("w", "addr:t.held"), claim("r", "addr:t.read#id"), claim("w", "cfg:file:x.tf")),
		tx("STOPPED", registry.Quarantined, 0, claim("w", "addr:module.m")),
		tx("DURING", registry.Landed, 6, claim("w", `addr:t.each["k"]`)),
		tx("GAVEUP", registry.Aborted, 7, claim("w", "addr:t.never")),
		tx("BEFORE", registry.Landed, 5, claim("w", "addr:t.settled"), claim("w", "addr:t.held")),
	}}
	flying, err := inFlight(reg, 5)
	if err != nil {
		t.Fatal(err)
	}
	for address, want := range map[string]string{
		"t.held":         "HOLDS",   // written by a transaction that holds
		"t.read":         "HOLDS",   // read by it: its plan was made with what the state has
		"module.m.t.x":   "STOPPED", // in a module that is held
		`t.each["k"]`:    "DURING",  // released while the plan was made
		`t.each["j"]`:    "",        // another instance of the same resource
		"t.never":        "GAVEUP",  // released after the position, whatever it did
		"t.settled":      "",        // released before the position
		"t.free":         "",
		"module.n.t.x":   "",
		"module.m.t.y[0": "error",
	} {
		refs, err := flying.holders(address)
		var ids []string
		for _, ref := range refs {
			ids = append(ids, ref.Tx)
		}
		got := strings.Join(ids, " ")
		if err != nil {
			got = "error"
		}
		if got != want {
			t.Errorf("%s: held by %q, want %q", address, got, want)
		}
	}
	if refs, _ := flying.holders("t.held"); refs[0] != (report.TxRef{Tx: "HOLDS", Status: "COMMITTED", PRRef: "o/r#HOLDS"}) {
		t.Errorf("%+v", refs)
	}
	// A transaction that needs the whole state is in the way of everything.
	reg.Txs = append(reg.Txs, tx("ALL", registry.Applying, 0, claim("w", "*")))
	flying, _ = inFlight(reg, 5)
	if refs, _ := flying.holders("t.free"); len(refs) != 1 || refs[0].Tx != "ALL" {
		t.Errorf("%+v", refs)
	}
	reg.Txs = append(reg.Txs, tx("BROKEN", registry.Applying, 0, claim("x", "addr:t.a")))
	if _, err := inFlight(reg, 5); err == nil {
		t.Error("a footprint that cannot be read was taken for no footprint")
	}
}

// written is a coordinator that only knows what transactions wrote.
type written struct {
	coord.Coordinator
	writes map[string][]string
}

func (w written) Writes(_ context.Context, id string) ([]coord.Write, error) {
	var out []coord.Write
	for _, a := range w.writes[id] {
		out = append(out, coord.Write{Address: a})
	}
	return out, nil
}

func TestAttribution(t *testing.T) {
	tx := func(id string, status registry.Status, released int64, claims ...footprint.Claim) registry.Tx {
		return registry.Tx{ID: id, Kind: "change", PRRef: "o/r#" + id, Status: status, ReleasedSeq: released, Claims: claims}
	}
	own := tx("OWN", registry.Landed, 8, claim("w", "addr:t.a"))
	own.Kind, own.Actor = "repair", reconcileActor
	reg := registry.Registry{Seq: 12, Txs: []registry.Tx{
		tx("OLD", registry.Landed, 4, claim("w", "addr:t.a"), claim("w", "addr:t.old")),
		tx("FIRST", registry.Landed, 5, claim("w", "addr:t.a"), claim("w", "addr:t.b")),
		tx("SECOND", registry.Landed, 7, claim("w", "addr:t.a"), claim("r", "addr:t.b#id"), claim("r", "addr:t.c")),
		own,
		tx("MODULE", registry.Landed, 9, claim("w", "addr:module.m"), claim("w", "cfg:file:m.tf")),
		tx("GAVEUP", registry.Aborted, 10, claim("w", "addr:t.a")),
		tx("LATER", registry.Landed, 11, claim("w", "addr:t.a")),
		tx("HOLDS", registry.Committed, 0, claim("w", "addr:t.a")),
	}}
	c := written{writes: map[string][]string{"FIRST": {"t.a", "t.b", "t.unclaimed"}, "SECOND": {"t.a"}}}
	// Position 4 was verified, and this run began at 10.
	candidates, err := attributable(ctx, c, reg, 4, 10)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, cand := range candidates {
		ids = append(ids, cand.tx.ID)
	}
	if got := strings.Join(ids, " "); got != "MODULE SECOND FIRST" {
		t.Fatalf("candidates = %s", got)
	}
	for address, want := range map[string]report.Cause{
		"t.a":          {Kind: "transaction", Tx: "SECOND", PRRef: "o/r#SECOND", By: "writes"}, // the latest of two that wrote it
		"t.b":          {Kind: "transaction", Tx: "FIRST", PRRef: "o/r#FIRST", By: "writes"},   // who wrote it, not who read it later
		"t.c":          {Kind: "transaction", Tx: "SECOND", PRRef: "o/r#SECOND", By: "read"},   // nobody wrote it
		"t.unclaimed":  {Kind: "transaction", Tx: "FIRST", PRRef: "o/r#FIRST", By: "writes"},   // in the record of writes only
		"module.m.t.x": {Kind: "transaction", Tx: "MODULE", PRRef: "o/r#MODULE", By: "footprint"},
		"t.old":        {Kind: "outside"}, // its transaction ended before the verified position
		"t.free":       {Kind: "outside"},
	} {
		got, err := attribute(address, candidates, false)
		if err != nil || got != want {
			t.Errorf("%s: %+v, %v; want %+v", address, got, err, want)
		}
	}
	// The log has forgotten transactions since the verified position: then
	// nobody can say that the change came from outside.
	if got, _ := attribute("t.free", candidates, true); got != (report.Cause{Kind: "unknown"}) {
		t.Errorf("%+v", got)
	}
	if got, _ := attribute("t.a", candidates, true); got.Tx != "SECOND" {
		t.Errorf("%+v", got)
	}

	kind := report.Finding{Code: "CONFIG_DRIFT", Blocking: true, Message: "m", NextActions: []report.Action{{Action: "repair_config"}}}
	findings := byCause(kind, []string{"t.a", "t.b", "t.c", "t.free", "t.old"}, candidates, false)
	var got []string
	for _, f := range findings {
		if f.Code != "CONFIG_DRIFT" || !f.Blocking || len(f.NextActions) != 1 {
			t.Errorf("%+v", f)
		}
		got = append(got, f.Cause.Tx+"/"+f.Cause.By+": "+strings.Join(f.Addresses, " "))
	}
	if want := "SECOND/writes: t.a | FIRST/writes: t.b | SECOND/read: t.c | /: t.free t.old"; strings.Join(got, " | ") != want {
		t.Errorf("findings: %s", strings.Join(got, " | "))
	}
	if byCause(kind, nil, candidates, false) != nil {
		t.Error("a finding without an address")
	}
}

func TestNotSettled(t *testing.T) {
	holds := report.TxRef{Tx: "HOLDS", Status: "COMMITTED", PRRef: "o/r#1"}
	f := notSettled(map[string][]report.TxRef{
		"t.b": {holds, {Tx: "QUEUED", Status: "WAITING"}}, "t.a": {holds}, "t.c": {{Tx: "DONE", Status: "LANDED"}},
	})
	want := report.Finding{
		Code: "NOT_SETTLED", Message: f.Message, Addresses: []string{"t.a", "t.b", "t.c"},
		ConflictsWith: []report.TxRef{{Tx: "DONE", Status: "LANDED"}, holds, {Tx: "QUEUED", Status: "WAITING"}},
		NextActions:   []report.Action{{Action: "wait", AfterTx: []string{"HOLDS"}, Command: []string{"tfbraid", "reconcile"}}},
	}
	if !reflect.DeepEqual(f, want) || f.Message == "" {
		t.Errorf("got  %+v\nwant %+v", f, want)
	}
	// Nobody holds it any more: running again is all there is to do.
	f = notSettled(map[string][]report.TxRef{"t.c": {{Tx: "DONE", Status: "LANDED"}}, "t.d": {}})
	if !reflect.DeepEqual(f.NextActions, []report.Action{{Action: "retry", Command: []string{"tfbraid", "reconcile"}}}) || len(f.Addresses) != 2 {
		t.Errorf("%+v", f)
	}
}

func TestRecordVerification(t *testing.T) {
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	at := time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)
	v := coord.Verification{Seq: 3, Serial: 7, CommitSHA: "c1", Drifted: 2, Repaired: 1, At: at}
	if recorded, err := recordVerification(ctx, c, v); err != nil || !recorded {
		t.Fatalf("%t, %v", recorded, err)
	}
	// A later run at the same position finds it verified. It is not recorded
	// again, and what the first run found stays.
	later := coord.Verification{Seq: 3, Serial: 8, CommitSHA: "c1", At: at.Add(time.Hour)}
	if recorded, err := recordVerification(ctx, c, later); err != nil || recorded {
		t.Errorf("%t, %v", recorded, err)
	}
	if recorded, err := recordVerification(ctx, c, coord.Verification{Seq: 5, Serial: 8, CommitSHA: "c2", At: at}); err != nil || !recorded {
		t.Errorf("%t, %v", recorded, err)
	}
	all, err := c.Verifications(ctx)
	if err != nil || len(all) != 2 || !all[0].Same(v) || all[1].Seq != 5 {
		t.Errorf("%+v, %v", all, err)
	}
	if _, err := recordVerification(ctx, c, coord.Verification{Seq: 6, At: at}); err == nil {
		t.Error("a verification without a commit was recorded")
	}
}

func TestReconcileNeedsACoordinator(t *testing.T) {
	if _, err := Reconcile(ctx, ReconcileOptions{Dir: t.TempDir(), Base: "HEAD"}); err == nil || !strings.Contains(err.Error(), "coordinator") {
		t.Errorf("err = %v", err)
	}
}

// recording returns an engine that notes every command it is asked to run,
// and then runs it.
func recording(t *testing.T, bin string) (wrapper string, commands func() []string) {
	t.Helper()
	dir := t.TempDir()
	log, wrapper := filepath.Join(dir, "commands"), filepath.Join(dir, "engine")
	script := "#!/bin/sh\necho \"$*\" >> '" + log + "'\nexec '" + bin + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return wrapper, func() []string {
		data, _ := os.ReadFile(log)
		os.Remove(log)
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

// onlyReads fails the test if the engine was asked for anything that changes
// a resource, and returns how often it pushed a state.
func onlyReads(t *testing.T, commands []string) (refreshes, pushes int) {
	t.Helper()
	for _, line := range commands {
		switch args := strings.Fields(line); {
		case len(args) == 0:
		case args[0] == "apply" && slices.Contains(args, "-refresh-only"):
			refreshes++
		case args[0] == "state" && args[1] == "push":
			pushes++
		case args[0] == "state" && args[1] == "pull", slices.Contains([]string{"version", "workspace", "init", "plan", "show"}, args[0]):
		default:
			t.Errorf("the engine was asked to: %s", line)
		}
	}
	return refreshes, pushes
}

// seen puts into a private state what reading the real objects again would
// have found: another ID for the resources with the given names.
func seen(id string, names ...string) func(string) error {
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
		for _, r := range resources {
			var name string
			var instances []map[string]json.RawMessage
			var attributes map[string]json.RawMessage
			json.Unmarshal(r["name"], &name)
			if !slices.Contains(names, name) {
				continue
			}
			if err := json.Unmarshal(r["instances"], &instances); err != nil {
				return err
			}
			if err := json.Unmarshal(instances[0]["attributes"], &attributes); err != nil {
				return err
			}
			attributes["id"], _ = json.Marshal(id)
			instances[0]["attributes"], _ = json.Marshal(attributes)
			r["instances"], _ = json.Marshal(instances)
		}
		st["resources"], _ = json.Marshal(resources)
		out, err := json.Marshal(st)
		if err != nil {
			return err
		}
		return os.WriteFile(file, out, 0o600)
	}
}

func (f *applyFixture) reconcile(opt ReconcileOptions) report.Report {
	f.t.Helper()
	opt.Dir, opt.Base, opt.Coordinator = f.root, "main", f.c
	rep, err := Reconcile(ctx, opt)
	if err != nil {
		f.t.Fatalf("reconcile: %v", err)
	}
	doc, err := json.Marshal(rep)
	if err != nil || !json.Valid(doc) {
		f.t.Fatal(err)
	}
	return rep
}

func (f *applyFixture) raw() string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "terraform.tfstate"))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func (f *applyFixture) verifications() []coord.Verification {
	f.t.Helper()
	all, err := f.c.Verifications(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	return all
}

func codes(rep report.Report) string {
	var out []string
	for _, fd := range rep.Findings {
		out = append(out, fd.Code+" "+strings.ReplaceAll(strings.Join(fd.Addresses, ","), "terraform_data.", ""))
	}
	return strings.Join(out, "; ")
}

// The state is not as a resource really is: reconcile brings it up to date
// and changes no resource.
func TestReconcileRepairsTheState(t *testing.T) {
	f := newApplyFixture(t)
	bin, commands := recording(t, f.bin)
	idB, before := f.attribute("b", "id"), f.raw()
	var header struct{ Serial int64 }
	if err := json.Unmarshal([]byte(before), &header); err != nil {
		t.Fatal(err)
	}
	serial := header.Serial

	// A dry run finds it and leaves everything as it is.
	dry := f.reconcile(ReconcileOptions{Engine: bin, DryRun: true, fake: &fakeReality{
		drifted:   []string{"terraform_data.a"},
		refreshed: func(string) error { t.Error("a dry run read the resources again"); return nil },
	}})
	if dry.Result != report.NeedsAttention || dry.ExitCode() != 4 || codes(dry) != "STATE_DRIFT a" || !dry.Findings[0].Blocking ||
		dry.Findings[0].NextActions[0].Action != "retry" || dry.Transaction != nil {
		t.Fatalf("dry run: %+v %+v", dry, dry.Findings)
	}
	if rc := *dry.Reconciliation; rc != (report.Reconciliation{Serial: serial, DryRun: true, Checked: 7, Drifted: 1}) {
		t.Errorf("dry run: %+v", rc)
	}
	if reg, _, _ := f.c.Load(ctx); len(reg.Txs) != 0 || len(f.verifications()) != 0 || f.raw() != before {
		t.Errorf("a dry run reserved, recorded, or wrote: %+v %+v", reg.Txs, f.verifications())
	}
	if refreshes, pushes := onlyReads(t, commands()); refreshes != 0 || pushes != 0 {
		t.Errorf("a dry run: %d refreshes, %d pushes", refreshes, pushes)
	}

	rep := f.reconcile(ReconcileOptions{Engine: bin, fake: &fakeReality{drifted: []string{"terraform_data.a"}, refreshed: seen("seen-outside", "a")}})
	if rep.Result != report.OK || codes(rep) != "STATE_DRIFT a" || rep.Findings[0].Blocking || len(rep.Findings[0].NextActions) != 0 ||
		*rep.Findings[0].Cause != (report.Cause{Kind: "outside"}) {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if rc := *rep.Reconciliation; rc != (report.Reconciliation{Serial: serial, Checked: 7, Drifted: 1, Repaired: 1, Recorded: true}) {
		t.Errorf("%+v", rc)
	}
	// The shared state has what was read, at that address only.
	if got := f.attribute("a", "id"); got != "seen-outside" || f.attribute("b", "id") != idB {
		t.Errorf("a has ID %q, and b %q, was %q", got, f.attribute("b", "id"), idB)
	}
	if got := f.state(); got != "a=a0 b=b0 d=d0 e=e0 both=d0+e0" {
		t.Errorf("state: %s", got)
	}
	// No resource was changed: the engine was only asked to read.
	if refreshes, pushes := onlyReads(t, commands()); refreshes != 1 || pushes != 1 {
		t.Errorf("%d refreshes, %d pushes", refreshes, pushes)
	}
	// It was a transaction of its own, and it has ended.
	reg, _, _ := f.c.Load(ctx)
	if len(reg.Txs) != 1 {
		t.Fatalf("%+v", reg.Txs)
	}
	tx := reg.Txs[0]
	if tx.Kind != "repair" || tx.Actor != reconcileActor || tx.Status != registry.Landed || tx.BaseSHA != rep.BaseSHA ||
		!reflect.DeepEqual(writtenAddresses(tx), []string{"terraform_data.a"}) {
		t.Errorf("%+v", tx)
	}
	if got := rep.Transaction; got == nil || got.ID != tx.ID || got.Kind != "repair" || got.Status != "LANDED" || got.PlanDigest != tx.PlanDigest {
		t.Errorf("%+v", got)
	}
	want := coord.Verification{Seq: 0, Serial: serial, CommitSHA: rep.BaseSHA, Drifted: 1, Repaired: 1, At: rep.GeneratedAt}
	if all := f.verifications(); len(all) != 1 || !all[0].Same(want) {
		t.Errorf("verifications: %+v, want %+v", all, want)
	}
	f.run(f.root, f.bin, "plan", "-detailed-exitcode") // fails if anything is left to do

	// A run that finds nothing records its position all the same.
	clean := f.reconcile(ReconcileOptions{Engine: bin})
	if clean.Result != report.OK || len(clean.Findings) != 0 || clean.Transaction != nil {
		t.Fatalf("%+v %+v", clean, clean.Findings)
	}
	if rc := clean.Reconciliation; rc.Seq != reg.Seq || rc.LastVerifiedSeq == nil || *rc.LastVerifiedSeq != 0 || !rc.Recorded || rc.Checked != 7 || rc.Serial <= serial {
		t.Errorf("%+v", rc)
	}
	// A position has one verification. A second run at it is no error.
	again := f.reconcile(ReconcileOptions{Engine: bin})
	if again.Result != report.OK || again.Reconciliation.Recorded || *again.Reconciliation.LastVerifiedSeq != reg.Seq {
		t.Errorf("%+v", again.Reconciliation)
	}
	if all := f.verifications(); len(all) != 2 || all[1].Seq != reg.Seq || all[1].Drifted != 0 {
		t.Errorf("verifications: %+v", all)
	}
	if refreshes, pushes := onlyReads(t, commands()); refreshes != 0 || pushes != 0 {
		t.Errorf("runs that found nothing: %d refreshes, %d pushes", refreshes, pushes)
	}
}

// What a transaction holds or waits for is left alone, also where it differs.
func TestReconcileLeavesWhatIsInFlight(t *testing.T) {
	f := newApplyFixture(t)
	// The change of d is applied and neither merged nor landed: the base
	// branch still plans to undo it.
	held := f.apply(f.options("d")).Transaction.ID
	// Another change has waited for b so long that nothing may overtake it.
	now := time.Now()
	if _, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
		reg.Tickets = append(reg.Tickets, registry.Ticket{
			TxID: "QUEUED", PRRef: "o/r#b", Claims: []footprint.Claim{claim("w", "addr:terraform_data.b")},
			Since: now.Add(-time.Hour), Until: now.Add(time.Hour),
		})
		return reg, nil
	}); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{"b": f.attribute("b", "id"), "d": f.attribute("d", "id")}
	bin, commands := recording(t, f.bin)

	// The state is behind at a and b, and reading again would find all three
	// changed. Only a may be touched: b cannot be reserved, and d is left out
	// before that, with what the base branch plans for it.
	rep := f.reconcile(ReconcileOptions{Engine: bin, fake: &fakeReality{
		drifted:   []string{"terraform_data.a", "terraform_data.b"},
		refreshed: seen("seen-outside", "a", "b", "d"),
	}})
	if rep.Result != report.OK || codes(rep) != "STATE_DRIFT a; NOT_SETTLED b,d" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	skipped := rep.Findings[1]
	wantRefs := []report.TxRef{{Tx: held, Status: "COMMITTED", PRRef: "o/r#d"}, {Tx: "QUEUED", Status: "WAITING", PRRef: "o/r#b"}}
	slices.SortFunc(wantRefs, func(a, b report.TxRef) int { return strings.Compare(a.Tx, b.Tx) })
	if skipped.Blocking || !reflect.DeepEqual(skipped.ConflictsWith, wantRefs) ||
		!reflect.DeepEqual(skipped.NextActions, []report.Action{{Action: "wait", AfterTx: []string{held}, Command: []string{"tfbraid", "reconcile"}}}) {
		t.Errorf("%+v", skipped)
	}
	rc := *rep.Reconciliation
	rc.Serial, rc.Seq = 0, 0
	if rc != (report.Reconciliation{Checked: 5, Drifted: 2, Repaired: 1, Skipped: 2, Recorded: true}) {
		t.Errorf("%+v", *rep.Reconciliation)
	}
	if f.attribute("a", "id") != "seen-outside" || f.attribute("b", "id") != ids["b"] || f.attribute("d", "id") != ids["d"] {
		t.Errorf("IDs: a %q, b %q, d %q", f.attribute("a", "id"), f.attribute("b", "id"), f.attribute("d", "id"))
	}
	if got := f.state(); got != "a=a0 b=b0 d=d1 e=e0 both=d0+e0" {
		t.Errorf("state: %s", got)
	}
	if f.status(held) != registry.Committed {
		t.Errorf("the transaction that holds d is %s", f.status(held))
	}
	if refreshes, pushes := onlyReads(t, commands()); refreshes != 1 || pushes != 1 {
		t.Errorf("%d refreshes, %d pushes", refreshes, pushes)
	}
	if all := f.verifications(); len(all) != 1 || all[0].Drifted != 2 || all[0].Repaired != 1 {
		t.Errorf("verifications: %+v", all)
	}
	// The repair reserved a alone.
	reg, _, _ := f.c.Load(ctx)
	if tx, ok := reg.Find(rep.Transaction.ID); !ok || tx.Status != registry.Landed || !reflect.DeepEqual(writtenAddresses(tx), []string{"terraform_data.a"}) {
		t.Errorf("%+v", tx)
	}
}

// A resource is not as the configuration of the base branch wants it:
// reconcile says so, says who did it, and applies nothing.
func TestReconcileReportsWhatTheConfigurationLacks(t *testing.T) {
	f := newApplyFixture(t)
	// A change of d was applied and its transaction ended, and the pull
	// request was never merged.
	applied := f.apply(f.options("d")).Transaction.ID
	f.land(LandOptions{TxID: applied, SkipOutputs: true})
	// Someone applied a change of e with the engine alone.
	f.write(map[string]string{"e.tf": `resource "terraform_data" "e" { input = "e9" }`})
	f.run(f.root, f.bin, "apply", "-auto-approve", "-target=terraform_data.e")
	f.run(f.repo, "git", "checkout", "-q", "--", "e.tf")
	before := f.raw()
	bin, commands := recording(t, f.bin)

	rep := f.reconcile(ReconcileOptions{Engine: bin})
	if rep.Result != report.NeedsAttention || rep.ExitCode() != 4 || codes(rep) != "CONFIG_DRIFT d; CONFIG_DRIFT e" || rep.Transaction != nil {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	for i, want := range []report.Cause{{Kind: "transaction", Tx: applied, PRRef: "o/r#d", By: "writes"}, {Kind: "outside"}} {
		fd := rep.Findings[i]
		if *fd.Cause != want || !fd.Blocking || !reflect.DeepEqual(fd.NextActions, []report.Action{{Action: "repair_config"}, {Action: "apply_base"}}) {
			t.Errorf("%+v, cause %+v", fd, *fd.Cause)
		}
	}
	if rc := rep.Reconciliation; rc.Checked != 7 || rc.Drifted != 0 || rc.Repaired != 0 || rc.ConfigDifferences != 2 || rc.Skipped != 0 || !rc.Recorded {
		t.Errorf("%+v", rc)
	}
	// Nothing was applied, pushed, or reserved.
	if refreshes, pushes := onlyReads(t, commands()); refreshes != 0 || pushes != 0 {
		t.Errorf("%d refreshes, %d pushes", refreshes, pushes)
	}
	if f.raw() != before {
		t.Error("the state was written")
	}
	if reg, _, _ := f.c.Load(ctx); len(reg.Txs) != 1 {
		t.Errorf("%+v", reg.Txs)
	}
	if all := f.verifications(); len(all) != 1 || all[0].Seq != rep.Reconciliation.Seq || all[0].Seq == 0 || all[0].Drifted != 0 {
		t.Errorf("verifications: %+v", all)
	}
}
