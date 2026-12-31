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
	own.Kind, own.Actor, own.PlanDigest = "repair", reconcileActor, refreshDigest([]string{"t.a"})
	// A repair that applied the base branch wrote a resource, like any change.
	applied := tx("APPLIED", registry.Landed, 10, claim("w", "addr:t.repaired"))
	applied.Kind, applied.PlanDigest = "repair", "sha256:of-a-plan"
	reg := registry.Registry{Seq: 12, Txs: []registry.Tx{
		tx("OLD", registry.Landed, 4, claim("w", "addr:t.a"), claim("w", "addr:t.old")),
		tx("FIRST", registry.Landed, 5, claim("w", "addr:t.a"), claim("w", "addr:t.b")),
		tx("SECOND", registry.Landed, 7, claim("w", "addr:t.a"), claim("r", "addr:t.b#id"), claim("r", "addr:t.c")),
		own,
		tx("MODULE", registry.Landed, 9, claim("w", "addr:module.m"), claim("w", "cfg:file:m.tf")),
		tx("GAVEUP", registry.Aborted, 10, claim("w", "addr:t.a")),
		applied,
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
	if got := strings.Join(ids, " "); got != "APPLIED MODULE SECOND FIRST" {
		t.Fatalf("candidates = %s", got)
	}
	for address, want := range map[string]report.Cause{
		"t.a":          {Kind: "transaction", Tx: "SECOND", PRRef: "o/r#SECOND", By: "writes"}, // the latest of two that wrote it
		"t.b":          {Kind: "transaction", Tx: "FIRST", PRRef: "o/r#FIRST", By: "writes"},   // who wrote it, not who read it later
		"t.c":          {Kind: "transaction", Tx: "SECOND", PRRef: "o/r#SECOND", By: "read"},   // nobody wrote it
		"t.unclaimed":  {Kind: "transaction", Tx: "FIRST", PRRef: "o/r#FIRST", By: "writes"},   // in the record of writes only
		"module.m.t.x": {Kind: "transaction", Tx: "MODULE", PRRef: "o/r#MODULE", By: "footprint"},
		"t.repaired":   {Kind: "transaction", Tx: "APPLIED", PRRef: "o/r#APPLIED", By: "footprint"},
		"t.old":        {Kind: "outside"}, // its transaction ended before the verified position
		"t.free":       {Kind: "outside"},
	} {
		got, err := attribute(address, candidates, false, nil)
		if err != nil || got != want {
			t.Errorf("%s: %+v, %v; want %+v", address, got, err, want)
		}
	}
	// The log has forgotten transactions since the verified position: then
	// nobody can say that the change came from outside.
	if got, _ := attribute("t.free", candidates, true, nil); got != (report.Cause{Kind: "unknown"}) {
		t.Errorf("%+v", got)
	}
	if got, _ := attribute("t.a", candidates, true, nil); got.Tx != "SECOND" {
		t.Errorf("%+v", got)
	}

	kind := report.Finding{Code: "CONFIG_DRIFT", Blocking: true, Message: "m", NextActions: []report.Action{{Action: "repair_config"}}}
	unseen := func(string) *stateAt { return nil }
	addresses := []string{"t.a", "t.b", "t.c", "t.free", "t.old"}
	findings := byCause(kind, addresses, attributeAll(addresses, candidates, false, unseen))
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
	if byCause(kind, nil, nil) != nil {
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

// The apply of a repair that fails part way says what a repair does then: it
// is landed, and the next run is another one of reconcile and not an apply.
func TestARepairThatFailsPartWay(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{"n.tf": `resource "terraform_data" "n" {
  input = "n1"
  provisioner "local-exec" { command = "exit 1" }
}`})
	rep := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true, AutoApprove: true, Actor: registry.Actor{Kind: "human", Name: "ops"}})
	fd := finding(rep, "PARTIAL_APPLY")
	if rep.Result != report.NeedsAttention || !ended(rep) || !strings.HasSuffix(fd.Message, "until it is retried or landed. Reconcile lands it all the same: "+
		"what it applied is the base branch, which waits for no merge. The next run finds what still differs.") {
		t.Errorf("%+v %+v", rep, fd)
	}
	if want := []report.Action{{Action: "retry", Command: []string{"tfbraid", "reconcile", "-apply"}}}; !reflect.DeepEqual(fd.NextActions, want) {
		t.Errorf("%+v", fd.NextActions)
	}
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
	if rc := *rep.Reconciliation; rc != (report.Reconciliation{Serial: serial, Checked: 7, Drifted: 1, Repaired: 1, Recorded: true, StateRepairTx: rep.Transaction.ID}) {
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
	want := coord.Verification{Seq: 0, Serial: serial, CommitSHA: rep.BaseSHA, Checked: 7, Drifted: 1, Repaired: 1, ByOutside: 1, At: rep.GeneratedAt}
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
	if rc != (report.Reconciliation{Checked: 5, Drifted: 2, Repaired: 1, Skipped: 2, Recorded: true, StateRepairTx: rep.Transaction.ID}) {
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

// What a transaction holds that is RESERVED and has changed nothing is left
// alone as well, and the report says from when another run is worth it: the
// end of the lease of that transaction, as the registry has it.
func TestReconcileSaysWhenToRunAgain(t *testing.T) {
	f := newApplyFixture(t)
	held := registry.Tx{
		ID: "HELD", Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "x"}, PRRef: "o/r#b",
		BaseSHA: "b", HeadSHA: "h", PlanDigest: "d", Engine: "e", Claims: []footprint.Claim{claim("w", "addr:terraform_data.b")},
	}
	if _, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
		next, d, err := registry.Reserve(reg, held, false, time.Now(), registry.DefaultOptions())
		if err == nil && d.Outcome != registry.Granted {
			t.Fatal(d)
		}
		return next, err
	}); err != nil {
		t.Fatal(err)
	}
	until := leaseEnd(t, f.c, "HELD")
	rep := f.reconcile(ReconcileOptions{Engine: f.bin, fake: &fakeReality{
		drifted:   []string{"terraform_data.b"},
		refreshed: func(string) error { t.Error("the resources were read again"); return nil },
	}})
	if rep.Result != report.OK || codes(rep) != "NOT_SETTLED b" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	want := []report.Action{{Action: "wait", AfterTx: []string{"HELD"}, Command: []string{"tfbraid", "reconcile"}, NotBefore: until}}
	if got := rep.Findings[0].NextActions; !reflect.DeepEqual(got, want) || !until.After(rep.GeneratedAt) {
		t.Errorf("%+v, want %+v", got, want)
	}
	validReport(t, rep)
}

// A resource is not as the configuration of the base branch wants it:
// reconcile says so, says who did it, and applies nothing.
func TestReconcileReportsWhatTheConfigurationLacks(t *testing.T) {
	f := newApplyFixture(t)
	// A change of d was applied and its transaction ended, and the pull
	// request was never merged.
	applied := f.apply(f.options("d")).Transaction.ID
	f.land(LandOptions{TxID: applied, SkipOutputs: true, Unmerged: true})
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
		if *fd.Cause != want || !fd.Blocking || !reflect.DeepEqual(fd.NextActions, []report.Action{
			{Action: "repair_config"}, {Action: "apply_base", Command: []string{"tfbraid", "reconcile", "-apply"}},
		}) {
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
	// The record has what the rates are computed from: what was compared and
	// found, and which transaction a difference was put down to.
	want := coord.Verification{
		Seq: rep.Reconciliation.Seq, Serial: rep.Reconciliation.Serial, CommitSHA: rep.BaseSHA, Checked: 7, ConfigDifferences: 2,
		ByTransaction: 1, ByOutside: 1, Transactions: []string{applied}, At: rep.GeneratedAt,
	}
	if all := f.verifications(); len(all) != 1 || all[0].Seq == 0 || !all[0].Same(want) {
		t.Errorf("verifications: %+v, want %+v", all, want)
	}
}

// The log has what a transaction left at an address, as a digest. Compared
// with what the state has, it tells a difference that the transaction made
// from one that came afterwards.
func TestAttributionByDigest(t *testing.T) {
	const left, other, older = "hmac-sha256:left", "hmac-sha256:other", "hmac-sha256:older"
	tx := func(id string, released int64, writes ...coord.Write) candidate {
		var claims []footprint.Claim
		for _, w := range writes {
			claims = append(claims, claim("w", "addr:"+w.Address))
		}
		fp, err := footprint.New(claims)
		if err != nil {
			t.Fatal(err)
		}
		return candidate{tx: registry.Tx{ID: id, PRRef: "o/r#" + id, Status: registry.Landed, ReleasedSeq: released}, writes: writes, fp: fp}
	}
	wrote := func(address, outcome, after string) coord.Write {
		return coord.Write{Address: address, Action: "update", Outcome: outcome, AfterDigest: after}
	}
	// The latest first, as attributable returns them.
	candidates := []candidate{
		tx("LATE", 9, wrote("t.a", "applied", left), wrote("t.failed", "failed", left), wrote("t.doubt", "in_doubt", left),
			wrote("t.never", "not_started", ""), wrote("t.open", "", ""), wrote("t.gone", "applied", "")),
		tx("EARLY", 7, wrote("t.a", "applied", older), wrote("t.never", "applied", left), wrote("t.early", "applied", left)),
	}
	late := report.Cause{Kind: "transaction", Tx: "LATE", PRRef: "o/r#LATE", By: "writes"}
	early := report.Cause{Kind: "transaction", Tx: "EARLY", PRRef: "o/r#EARLY", By: "writes"}
	outside, unknown := report.Cause{Kind: "outside"}, report.Cause{Kind: "unknown"}
	for name, tt := range map[string]struct {
		address string
		st      stateAt
		want    report.Cause
	}{
		// The state has what the transaction left, and the object is no
		// longer as that: it was changed afterwards.
		"changed after the transaction": {"t.a", stateAt{digest: left, drift: true}, outside},
		// State and object are as the transaction left them: what it applied
		// is what the configuration lacks.
		"as the transaction left it": {"t.a", stateAt{digest: left}, late},
		// Something wrote the state since, and recorded nothing.
		"the state has what nobody left":            {"t.a", stateAt{digest: other}, unknown},
		"the state has what nobody left, and drift": {"t.a", stateAt{digest: other, drift: true}, unknown},
		// The state has what an earlier transaction left, though a later one
		// wrote the address: the records do not tell, and the position does.
		"the state has what an earlier one left": {"t.a", stateAt{digest: older, drift: true}, late},
		// A write that failed or is in doubt may have left the object unlike
		// the state. That is the transaction's doing.
		"after a failed write":   {"t.failed", stateAt{digest: left, drift: true}, late},
		"after a write in doubt": {"t.doubt", stateAt{digest: left, drift: true}, late},
		// LATE never got to the address: what EARLY left counts.
		"the later one never started": {"t.never", stateAt{digest: left, drift: true}, outside},
		"the earlier one alone":       {"t.early", stateAt{digest: left}, early},
		// No object is a digest, too: the transaction deleted it, and it is
		// there again.
		"deleted, and back":         {"t.gone", stateAt{digest: "", drift: true}, outside},
		"deleted, and in the state": {"t.gone", stateAt{digest: other}, unknown},
		// No record of what was left: by position, as before.
		"an apply that recorded no end":  {"t.open", stateAt{digest: left, drift: true}, late},
		"an address that nobody touched": {"t.free", stateAt{digest: left, drift: true}, outside},
	} {
		if got, err := attribute(tt.address, candidates, false, &tt.st); err != nil || got != tt.want {
			t.Errorf("%s: %+v, %v; want %+v", name, got, err, tt.want)
		}
	}
	// Without the state, the position decides alone.
	if got, _ := attribute("t.a", candidates, false, nil); got != late {
		t.Errorf("without digests: %+v", got)
	}
	// The log has forgotten transactions: an address that no record names is
	// not known to be changed from outside. One that a record explains is.
	if got, _ := attribute("t.free", candidates, true, &stateAt{digest: left}); got != unknown {
		t.Errorf("pruned: %+v", got)
	}
	if got, _ := attribute("t.a", candidates, true, &stateAt{digest: left, drift: true}); got != outside {
		t.Errorf("pruned, with a record: %+v", got)
	}
	causes := attributeAll([]string{"t.a", "t.early", "t.free"}, candidates, false, func(a string) *stateAt {
		return &stateAt{digest: left, drift: a == "t.a"}
	})
	if !reflect.DeepEqual(causes, map[string]report.Cause{"t.a": outside, "t.early": early, "t.free": outside}) {
		t.Errorf("%+v", causes)
	}
}

func TestRefreshOnly(t *testing.T) {
	repair := registry.Tx{Kind: "repair", Claims: []footprint.Claim{claim("w", "addr:t.b"), claim("w", "addr:t.a")}}
	repair.PlanDigest = refreshDigest([]string{"t.a", "t.b"})
	applied := repair
	applied.PlanDigest = "sha256:of-a-plan"
	change := repair
	change.Kind = "change"
	if !refreshOnly(repair) || refreshOnly(applied) || refreshOnly(change) {
		t.Errorf("%t %t %t", refreshOnly(repair), refreshOnly(applied), refreshOnly(change))
	}
}

func TestReconcileRefusesOptionsThatExcludeEachOther(t *testing.T) {
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for want, opt := range map[string]ReconcileOptions{
		"-apply and -dry-run": {Apply: true, DryRun: true, AutoApprove: true},
		"-apply is not given": {Digest: "sha256:x"},
		"and -apply is not":   {AutoApprove: true},
	} {
		opt.Dir, opt.Base, opt.Coordinator = t.TempDir(), "HEAD", c
		if _, err := Reconcile(ctx, opt); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", want, err)
		}
	}
}

// reconcile -apply makes the resources follow the base branch, as one
// transaction with the approval, the record, and the commit of any apply.
func TestReconcileAppliesTheBaseBranch(t *testing.T) {
	f := newApplyFixture(t)
	// The change of d is applied and neither merged nor landed.
	held := f.apply(f.options("d")).Transaction.ID
	// Someone applied changes of e and f with the engine alone. Nothing reads
	// these two, so no engine plans a change of anything else with them.
	f.write(map[string]string{"e.tf": `resource "terraform_data" "e" { input = "e9" }`, "f.txt": "v9"})
	f.run(f.root, f.bin, "apply", "-auto-approve", "-target=terraform_data.e", "-target=terraform_data.f")
	f.run(f.repo, "git", "checkout", "-q", "--", "e.tf", "f.txt")
	before := map[string]string{"e": f.digest("e"), "f": f.digest("f")}
	raw := f.raw()
	// inputOfF is what the state has as the input of f, which state() leaves out.
	inputOfF := func() string {
		t.Helper()
		var st struct {
			Resources []struct {
				Name      string
				Instances []struct {
					Attributes struct{ Input struct{ Value string } }
				}
			}
		}
		if err := json.Unmarshal([]byte(f.raw()), &st); err != nil {
			t.Fatal(err)
		}
		for _, r := range st.Resources {
			if r.Name == "f" {
				return r.Instances[0].Attributes.Input.Value
			}
		}
		t.Fatal("the state has no f")
		return ""
	}
	if inputOfF() != "v9" {
		t.Fatalf("the input of f is %q", inputOfF())
	}
	actor := registry.Actor{Kind: "human", Name: "ops"}

	// Without an approval the repair is planned and nothing else: the report
	// has the digest to approve.
	planned := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true, Actor: actor})
	if planned.Result != report.Blocked || planned.ExitCode() != 3 || codes(planned) != "CONFIG_DRIFT e,f; NOT_SETTLED d; PLAN_CHANGED " {
		t.Fatalf("%+v %+v", planned, planned.Findings)
	}
	// The report of the repair names the type of its writes that the policy
	// has no rule for, as the report of a plan does.
	if !slices.Equal(planned.TypesWithoutRule, []string{"terraform_data"}) || !strings.Contains(planned.Markdown(), "`terraform_data`. ") {
		t.Errorf("types without a rule %q\n%s", planned.TypesWithoutRule, planned.Markdown())
	}
	digest := planned.Transaction.PlanDigest
	if tx := planned.Transaction; tx.Kind != "repair" || tx.Status != "PLANNED" || !strings.HasPrefix(digest, "sha256:") {
		t.Errorf("%+v", tx)
	}
	var writes []string
	for _, w := range planned.Writes {
		writes = append(writes, w.Address+" "+w.Action+" "+w.Origin)
	}
	if got := strings.Join(writes, ", "); got != "terraform_data.e update pending, terraform_data.f update pending" {
		t.Errorf("writes: %s", got)
	}
	drift := planned.Findings[0]
	if !drift.Blocking || !reflect.DeepEqual(drift.NextActions, []report.Action{
		{Action: "repair_config"}, {Action: "apply_base", Command: []string{"tfbraid", "reconcile", "-apply", "-digest", digest}},
	}) {
		t.Errorf("%+v", drift)
	}
	if last := planned.Findings[2]; !last.Blocking || last.NextActions[0].Action != "reapprove" || !strings.Contains(last.Message, "nothing of it is reserved or applied") {
		t.Errorf("%+v", last)
	}
	if reg, _, _ := f.c.Load(ctx); len(reg.Txs) != 1 || f.raw() != raw {
		t.Errorf("a repair without approval reserved or wrote: %+v", reg.Txs)
	}
	if rc := planned.Reconciliation; rc.ConfigDifferences != 2 || rc.Applied != 0 || rc.Skipped != 1 || !rc.Recorded {
		t.Errorf("%+v", rc)
	}
	// Another plan than the approved one is not applied either.
	wrong := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true, Actor: actor, Digest: "sha256:" + strings.Repeat("0", 64)})
	if wrong.Result != report.Blocked || wrong.Transaction.Status != "PLANNED" || f.raw() != raw ||
		!strings.Contains(wrong.Findings[2].Message, "not the one that was approved") {
		t.Fatalf("%+v %+v", wrong, wrong.Findings)
	}

	// With the approval it is applied: e and f, and not d, which a
	// transaction holds.
	bin, commands := recording(t, f.bin)
	rep := f.reconcile(ReconcileOptions{Engine: bin, Apply: true, Actor: actor, Digest: digest})
	if rep.Result != report.OK || codes(rep) != "CONFIG_DRIFT e,f; NOT_SETTLED d" || rep.Findings[0].Blocking || len(rep.Findings[0].NextActions) != 0 {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if !slices.Equal(rep.TypesWithoutRule, []string{"terraform_data"}) || !strings.Contains(rep.Markdown(), "`terraform_data`. ") {
		t.Errorf("types without a rule %q\n%s", rep.TypesWithoutRule, rep.Markdown())
	}
	// The output waits for d, as at any landing.
	if got, _, _ := strings.Cut(f.state(), " both="); got != "a=a0 b=b0 d=d1 e=e0" || inputOfF() != "v1" {
		t.Errorf("state: %s, and the input of f is %q", got, inputOfF())
	}
	if rc := rep.Reconciliation; rc.ConfigDifferences != 2 || rc.Applied != 2 || rc.Skipped != 1 || rc.StateRepairTx != "" {
		t.Errorf("%+v", rc)
	}
	// The engine applied one saved plan.
	var applies []string
	for _, line := range commands() {
		if strings.HasPrefix(line, "apply") {
			applies = append(applies, line)
		}
	}
	if len(applies) != 1 || strings.Contains(applies[0], "-refresh-only") {
		t.Errorf("applies: %q", applies)
	}
	// It was a transaction like any other, and it has ended: what it applied
	// is the base branch.
	reg, _, _ := f.c.Load(ctx)
	tx, ok := reg.Find(rep.Transaction.ID)
	if !ok || tx.Kind != "repair" || tx.Actor != actor || tx.Status != registry.Landed || tx.PlanDigest != digest ||
		tx.BaseSHA != rep.BaseSHA || tx.HeadSHA != rep.BaseSHA || refreshOnly(tx) ||
		!reflect.DeepEqual(writtenAddresses(tx), []string{"terraform_data.e", "terraform_data.f"}) {
		t.Errorf("%+v", tx)
	}
	if got := rep.Transaction; got.Kind != "repair" || got.Status != "LANDED" || got.PlanDigest != digest {
		t.Errorf("%+v", got)
	}
	records := f.recorded(tx.ID)
	if len(records) != 2 {
		t.Errorf("records: %+v", records)
	}
	for name, w := range records {
		if w.Action != "update" || w.Outcome != "applied" || w.BeforeDigest != before[name] || w.AfterDigest != f.digest(name) || w.AfterDigest == w.BeforeDigest {
			t.Errorf("%s: %+v", name, w)
		}
	}
	if events, err := f.c.Events(ctx, tx.ID); err != nil || len(events) < 4 {
		t.Errorf("journal: %+v, %v", events, err)
	}
	if f.status(held) != registry.Committed {
		t.Errorf("the transaction that holds d is %s", f.status(held))
	}

	// When the change of d is merged and landed, nothing is left to do, and
	// the next run finds nothing. The repair is a transaction that wrote e
	// and f, so a later difference there could be put down to it.
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	f.land(LandOptions{TxID: held})
	f.run(f.root, f.bin, "plan", "-detailed-exitcode")
	clean := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true, Actor: actor, AutoApprove: true})
	if clean.Result != report.OK || len(clean.Findings) != 0 || clean.Transaction != nil || len(clean.Writes) != 0 {
		t.Fatalf("%+v %+v", clean, clean.Findings)
	}
	candidates, err := attributable(ctx, f.c, reg, 0, reg.Seq)
	if err != nil || len(candidates) != 1 || candidates[0].tx.ID != tx.ID {
		t.Errorf("candidates: %+v, %v", candidates, err)
	}
}

// The state is behind and the configuration differs at the same address: one
// run with -apply repairs the state first, and then applies the base branch
// from what is really there.
func TestReconcileAppliesAfterRepairingTheState(t *testing.T) {
	f := newApplyFixture(t)
	f.write(map[string]string{"e.tf": `resource "terraform_data" "e" { input = "e9" }`})
	f.run(f.root, f.bin, "apply", "-auto-approve", "-target=terraform_data.e")
	f.run(f.repo, "git", "checkout", "-q", "--", "e.tf")
	rep := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true, AutoApprove: true, fake: &fakeReality{
		drifted: []string{"terraform_data.e"}, refreshed: seen("seen-outside", "e"),
	}})
	if rep.Result != report.OK || codes(rep) != "CONFIG_DRIFT e; STATE_DRIFT e" || rep.Findings[0].Blocking {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	rc := rep.Reconciliation
	if rc.Drifted != 1 || rc.Repaired != 1 || rc.ConfigDifferences != 1 || rc.Applied != 1 || rc.StateRepairTx == "" || rc.StateRepairTx == rep.Transaction.ID {
		t.Errorf("%+v", rc)
	}
	// Two transactions: the repair of the state, which changes no resource,
	// and the one that applied the base branch.
	reg, _, _ := f.c.Load(ctx)
	refresh, _ := reg.Find(rc.StateRepairTx)
	applied, _ := reg.Find(rep.Transaction.ID)
	if len(reg.Txs) != 2 || !refreshOnly(refresh) || refreshOnly(applied) || refresh.Status != registry.Landed || applied.Status != registry.Landed ||
		applied.Actor != reconcileActor || applied.SnapshotSeq < refresh.ReleasedSeq {
		t.Errorf("%+v", reg.Txs)
	}
	if got := f.state(); got != "a=a0 b=b0 d=d0 e=e0 both=d0+e0" || f.attribute("e", "id") != "seen-outside" {
		t.Errorf("state: %s, ID of e %q", got, f.attribute("e", "id"))
	}
	f.run(f.root, f.bin, "plan", "-detailed-exitcode")
	all := f.verifications()
	want := coord.Verification{
		Seq: 0, Serial: rc.Serial, CommitSHA: rep.BaseSHA, Checked: 7, Drifted: 1, Repaired: 1, ConfigDifferences: 1, ByOutside: 1, At: rep.GeneratedAt,
	}
	if len(all) != 1 || !all[0].Same(want) {
		t.Errorf("verifications: %+v, want %+v", all, want)
	}
}

// An output that reads a repaired resource follows, as at a landing.
func TestReconcileSettlesOutputs(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{"ids.tf": `output "id_of_a" { value = terraform_data.a.id }`})
	f.run(f.root, f.bin, "apply", "-auto-approve")
	output := func(name string) string {
		t.Helper()
		var st struct {
			Outputs map[string]struct{ Value string }
		}
		if err := json.Unmarshal([]byte(f.raw()), &st); err != nil {
			t.Fatal(err)
		}
		return st.Outputs[name].Value
	}
	was := output("id_of_a")
	if was == "" || was != f.attribute("a", "id") {
		t.Fatalf("the output is %q", was)
	}

	// A dry run leaves the output as it leaves the state.
	fake := &fakeReality{drifted: []string{"terraform_data.a"}, refreshed: seen("seen-outside", "a")}
	f.reconcile(ReconcileOptions{Engine: f.bin, DryRun: true, fake: &fakeReality{drifted: fake.drifted}})
	if output("id_of_a") != was {
		t.Errorf("a dry run wrote the output: %q", output("id_of_a"))
	}
	rep := f.reconcile(ReconcileOptions{Engine: f.bin, fake: fake})
	if rep.Result != report.OK || codes(rep) != "STATE_DRIFT a" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got := output("id_of_a"); got != "seen-outside" || f.attribute("a", "id") != "seen-outside" {
		t.Errorf("the output is %q, and the ID of a %q", got, f.attribute("a", "id"))
	}
	if got := f.state(); got != "a=a0 b=b0 d=d0 e=e0 both=d0+e0" {
		t.Errorf("state: %s", got)
	}
	f.run(f.root, f.bin, "plan", "-detailed-exitcode") // the output is no change any more

	// A change of e was applied and landed without its outputs, and is not
	// merged yet. While the configuration differs there, the output stays
	// behind: the plan that settles it would change the resource.
	landed := f.apply(f.options("e")).Transaction.ID
	f.land(LandOptions{TxID: landed, SkipOutputs: true, Unmerged: true})
	var log strings.Builder
	rep = f.reconcile(ReconcileOptions{Engine: f.bin, Log: &log, fake: &fakeReality{drifted: []string{"terraform_data.e"}, refreshed: seen("seen-outside", "e")}})
	if rep.Result != report.NeedsAttention || codes(rep) != "CONFIG_DRIFT e; STATE_DRIFT e" || !strings.Contains(log.String(), "outputs are left as they are: terraform_data.e") {
		t.Fatalf("%+v %+v\n%s", rep, rep.Findings, log.String())
	}
	if got := f.state(); got != "a=a0 b=b0 d=d0 e=e1 both=d0+e0" {
		t.Errorf("state: %s", got)
	}
	// Then the pull request is merged. No transaction lands for that any
	// more. The next run finds no difference of a resource, and settles the
	// output that its plan shows as behind.
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "e")
	bin, commands := recording(t, f.bin)
	rep = f.reconcile(ReconcileOptions{Engine: bin})
	if rep.Result != report.OK || len(rep.Findings) != 0 || rep.Transaction != nil {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got := f.state(); got != "a=a0 b=b0 d=d0 e=e1 both=d0+e1" {
		t.Errorf("state: %s", got)
	}
	var applies int
	for _, line := range commands() {
		if strings.HasPrefix(line, "apply") {
			applies++
		}
	}
	if applies != 1 {
		t.Errorf("%d applies to settle the output", applies)
	}
	f.run(f.root, f.bin, "plan", "-detailed-exitcode")

	// In a work tree that is not at the commit that is compared, the outputs
	// are left: the plan that settles them is made with what is checked out.
	f.run(f.repo, "git", "checkout", "-q", "-b", "elsewhere")
	f.commit(map[string]string{"ids.tf": `output "id_of_a" { value = "x-${terraform_data.a.id}" }`})
	log.Reset()
	rep = f.reconcile(ReconcileOptions{Engine: f.bin, Log: &log, fake: &fakeReality{drifted: []string{"terraform_data.a"}, refreshed: seen("seen-again", "a")}})
	if rep.Result != report.OK || f.attribute("a", "id") != "seen-again" || output("id_of_a") != "seen-outside" ||
		!strings.Contains(log.String(), "the work tree is not at the commit that was compared") {
		t.Errorf("%+v: ID of a %q, output %q\n%s", rep, f.attribute("a", "id"), output("id_of_a"), log.String())
	}
}

// What the log recorded as left by a transaction tells whether a difference
// is its doing.
func TestReconcileTellsTheCauseByDigest(t *testing.T) {
	f := newApplyFixture(t)
	// Changes of d, e, and g were applied and their transactions ended, and
	// the pull requests were never merged.
	f.branch("g", map[string]string{"l.tf": "locals { l = \"v1\" }\nresource \"terraform_data\" \"g\" { input = local.l }"})
	ids := map[string]string{}
	for _, name := range []string{"d", "e", "g"} {
		ids[name] = f.apply(f.options(name)).Transaction.ID
		f.land(LandOptions{TxID: ids[name], SkipOutputs: true, Unmerged: true})
	}
	// Afterwards someone wrote g with the engine alone: the state has what no
	// transaction left there.
	f.write(map[string]string{"l.tf": "locals { l = \"v9\" }\nresource \"terraform_data\" \"g\" { input = local.l }"})
	f.run(f.root, f.bin, "apply", "-auto-approve", "-target=terraform_data.g")
	f.run(f.repo, "git", "checkout", "-q", "--", "l.tf")

	// And the real object of d is no longer what its transaction left, while
	// the state still has that. e is as its transaction left it.
	rep := f.reconcile(ReconcileOptions{Engine: f.bin, fake: &fakeReality{drifted: []string{"terraform_data.d"}, refreshed: seen("seen-outside", "d")}})
	var got []string
	for _, fd := range rep.Findings {
		got = append(got, fd.Code+" "+strings.ReplaceAll(strings.Join(fd.Addresses, ","), "terraform_data.", "")+" "+fd.Cause.Kind+" "+fd.Cause.Tx)
	}
	want := []string{"CONFIG_DRIFT d outside ", "CONFIG_DRIFT e transaction " + ids["e"], "CONFIG_DRIFT g unknown ", "STATE_DRIFT d outside "}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	all := f.verifications()
	if len(all) != 1 || all[0].ByTransaction != 1 || all[0].ByOutside != 1 || all[0].ByUnknown != 1 || !reflect.DeepEqual(all[0].Transactions, []string{ids["e"]}) {
		t.Errorf("verifications: %+v", all)
	}
}
