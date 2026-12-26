//go:build unix

package tx

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// The tests in this file are about issue 152: what reconcile does with an entry
// where the base branch gives its provider other settings than those that the
// object was last read with.

const farAlias = "provider \"stub\" {\n  alias  = \"far\"\n  region = \"far\"\n}\n"

// merge puts files on the base branch, as a pull request that nobody applied.
func (f *applyFixture) merge(files map[string]string) {
	f.t.Helper()
	f.commit(files)
}

func (f *applyFixture) compare() report.Report {
	f.t.Helper()
	return f.reconcile(ReconcileOptions{Engine: f.bin})
}

// stays requires that a run kept the entry of stub_object.p as it was, and said so.
func (f *applyFixture) stays(rep report.Report, before string) {
	f.t.Helper()
	i := slices.IndexFunc(rep.Findings, func(fd report.Finding) bool { return fd.Code == "STATE_DRIFT" && fd.Blocking })
	if i < 0 || rep.Result != report.NeedsAttention || rep.ExitCode() != 4 || f.raw() != before {
		f.t.Fatalf("%s %+v; %s", rep.Result, rep.Findings, f.raw())
	}
	fd := rep.Findings[i]
	if !slices.Equal(fd.Addresses, []string{"stub_object.p"}) || fd.Cause.Kind != "unknown" || fd.NextActions[0].Action != "ask_human" || strings.Contains(fd.Message, "stub") {
		f.t.Errorf("%+v", fd)
	}
	if look, take := strings.Index(fd.Message, "Look first"), strings.Index(fd.Message, "state rm"); look < 0 || take < look {
		f.t.Errorf("it says how to take the entry out before it says to look: %s", fd.Message)
	}
	if c := rep.Reconciliation; c.Drifted != 1 || c.Repaired != 0 {
		f.t.Errorf("%+v", c)
	}
}

// moveOn applies and lands a change that has nothing to do with the provider: the
// log has a new position, and the next run records what it finds there.
func (f *applyFixture) moveOn(name string) {
	f.t.Helper()
	f.branch(name, map[string]string{name + ".tf": "resource \"terraform_data\" \"" + name + "\" {}\n"})
	id := f.ok(f.apply(f.options(name)), "create terraform_data."+name).Transaction.ID
	f.run(f.repo, "git", "merge", "-q", name)
	f.land(LandOptions{TxID: id})
}

// repaired requires that a run repaired the state.
func (f *applyFixture) repaired(rep report.Report) {
	f.t.Helper()
	fd := finding(rep, "STATE_DRIFT")
	if fd.Blocking || !slices.Equal(fd.Addresses, []string{"stub_object.p"}) || rep.Reconciliation.Repaired != 1 {
		f.t.Fatalf("%+v; %s", rep.Findings, f.raw())
	}
}

// newPlaceFixture has stub.us that reads a local, and one clean run.
func newPlaceFixture(t *testing.T, files map[string]string) (*applyFixture, plugin) {
	t.Helper()
	all := map[string]string{"l.tf": "locals { r = \"us\" }\n"}
	for name, content := range files {
		all[name] = content
	}
	f, p := newSettingsFixture(t, stubUSWith("local.r"), all)
	p.will("far", "empty")
	if rep := f.compare(); rep.Result != report.OK || !rep.Reconciliation.Recorded {
		t.Fatalf("%+v", rep.Findings)
	}
	return f, p
}

func TestReconcileKeepsWhatIsInTheOldPlace(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"a local":    {"l.tf": "locals { r = \"far\" }\n"},
		"the block":  {"us.tf": stubUSWith(`"far"`)},
		"an alias":   {"far.tf": farAlias, "p.tf": stubObject("p", "  provider = stub.far\n")},
		"and a move": {"l.tf": "locals { r = \"far\" }\n", "p.tf": strings.Replace(stubObject("p", inUS), `"stub_object" "p"`, `"stub_object" "q"`, 1) + "moved {\n  from = stub_object.p\n  to   = stub_object.q\n}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newPlaceFixture(t, nil)
			f.merge(files)
			before := f.raw()
			if name == "and a move" {
				rep := f.compare()
				if !strings.Contains(f.raw(), p.objects("p")[0]) || rep.Result != report.NeedsAttention || rep.Reconciliation.Repaired != 0 {
					t.Errorf("%+v; %s", rep.Findings, f.raw())
				}
				return
			}
			// In every run, and not only in the first one that has the new
			// settings; a dry run says it as well.
			for _, name := range []string{"one", "two"} {
				f.moveOn(name)
				before = f.raw()
				f.stays(f.compare(), before)
			}
			f.stays(f.compare(), before)
			f.stays(f.reconcile(ReconcileOptions{Engine: f.bin, DryRun: true}), before)
			// Counted in each, and never put down to a transaction: nothing here
			// can switch strict mode on.
			runs := f.verifications()
			if len(runs) != 3 {
				t.Errorf("%d runs are recorded", len(runs))
			}
			for _, v := range runs[1:] {
				if v.Drifted != 1 || v.Repaired != 0 || len(v.Transactions) != 0 || v.ByTransaction != 0 || v.ByUnknown == 0 {
					t.Errorf("%+v", v)
				}
			}
			// The object goes where it is: that is the way out.
			if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
				t.Fatal(err)
			}
			f.repaired(f.compare())
			if f.hasP() {
				t.Errorf("the state: %s", f.raw())
			}
		})
	}
}

// An object that is in the old place is alive, whatever became of it there.
// Only one that both configurations read alike is the same object.
func TestReconcileComparesTheTwoPlaces(t *testing.T) {
	far := map[string]string{"l.tf": "locals { r = \"far\" }\n"}
	t.Run("changed in the old place, and not in the new one", func(t *testing.T) {
		f, p := newPlaceFixture(t, nil)
		p.will("us", "named")
		f.merge(far)
		f.stays(f.compare(), f.raw())
	})
	t.Run("another one in the new place", func(t *testing.T) {
		f, p := newPlaceFixture(t, nil)
		p.wont("far", "empty")
		p.will("far", "named")
		f.merge(far)
		f.stays(f.compare(), f.raw())
	})
	t.Run("both read the same", func(t *testing.T) {
		f, p := newPlaceFixture(t, nil)
		p.wont("far", "empty")
		p.will("far", "named")
		p.will("us", "named")
		f.merge(far)
		f.repaired(f.compare())
		if !strings.Contains(f.raw(), "somebody") {
			t.Errorf("the state: %s", f.raw())
		}
	})
	t.Run("the same settings", func(t *testing.T) {
		f, p := newPlaceFixture(t, nil)
		p.will("us", "empty")
		if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
			t.Fatal(err)
		}
		f.merge(map[string]string{"l.tf": "locals {\n  r = \"us\"\n  n = 1\n}\n"})
		f.repaired(f.compare())
	})
}

// An error of the provider in the old place is not the answer that there is no
// object. Nothing that it printed is in the report.
func TestReconcileThatCannotReadTheOldPlace(t *testing.T) {
	f, p := newPlaceFixture(t, map[string]string{"us.tf": strings.Replace(stubUS, "  region = \"us\"\n", "", 1)})
	if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
		t.Fatal(err)
	}
	f.merge(map[string]string{"us.tf": stubUSWith(`"far"`)})
	p.will("settings", "needed") // the old configuration has no region
	before, rep := f.raw(), f.compare()
	f.stays(rep, before)
	if doc, err := json.Marshal(rep); err != nil || strings.Contains(string(doc), "needs a region") {
		t.Errorf("%v: %s", err, doc)
	}
	p.wont("settings", "needed")
	f.repaired(f.compare())
}

// A transaction applied the first change of the settings, and the second was
// merged only: alive in any of the places is alive.
func TestReconcileAsksEveryEarlierPlace(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	p.will("eu", "empty")
	p.will("us", "empty") // where the last run looked, there is another object
	f.branch("eu", map[string]string{"l.tf": "locals { r = \"eu\" }\n"})
	id := f.ok(f.apply(f.options("eu")), "create stub_object.p").Transaction.ID
	f.run(f.repo, "git", "merge", "-q", "eu")
	f.land(LandOptions{TxID: id})
	f.merge(map[string]string{"l.tf": "locals { r = \"far\" }\n"})
	f.stays(f.compare(), f.raw())
	for _, made := range p.objects("p") {
		if data, _ := os.ReadFile(filepath.Join(p.dir, "objects", made)); string(data) == "eu" {
			os.Remove(filepath.Join(p.dir, "objects", made))
		}
	}
	// The object of before is in no state, and has another ID.
	f.repaired(f.compare())
}

// The way to the new place is an approval, and it says what stays behind.
func TestReconcileAppliesInTheNewPlace(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	f.merge(map[string]string{"l.tf": "locals { r = \"far\" }\n"})
	opt := ReconcileOptions{Engine: f.bin, Apply: true, Actor: f.options("main").Actor}
	rep := f.reconcile(opt)
	if rep.Result != report.Blocked || len(rep.Writes) != 1 || rep.Writes[0].RollbackClass != "lossy" || !strings.Contains(finding(rep, "DRIFT_IN_RANGE").Message, "nothing destroys the old object") {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	opt.Digest = rep.Transaction.PlanDigest
	if rep := f.reconcile(opt); rep.Result != report.OK || len(p.objects("p")) != 2 {
		t.Errorf("%s %+v", rep.Result, rep.Findings)
	}
}

// Nothing says with which settings the object was read before: it is believed,
// and the report says so.
func TestReconcileWithoutAnythingEarlier(t *testing.T) {
	f, p := newSettingsFixture(t, stubUS, nil)
	if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
		t.Fatal(err)
	}
	rep := f.compare()
	f.repaired(rep)
	if fd := finding(rep, "STATE_DRIFT"); !strings.Contains(fd.Message, "nothing was compared") {
		t.Errorf("%s", fd.Message)
	}
}

// Which configurations an address is compared with.
func TestEarlierOfAnAddress(t *testing.T) {
	f, _ := newPlaceFixture(t, nil)
	f.merge(map[string]string{"x.tf": "# another tree\n"})
	base := f.sha("main")
	reg, _, err := f.c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	clean := f.verifications()[0]
	old := strings.TrimSpace(f.run(f.repo, "git", "rev-parse", clean.CommitSHA+"^{tree}"))
	kept, busy := clean, clean
	kept.Seq, kept.CommitSHA, kept.Drifted = 1, base, 1
	busy.Seq, busy.CommitSHA, busy.Skipped = 1, base, 1
	// A transaction that reads the address, and released it after that run.
	held := busy
	held.Seq = 0
	reg.Txs = append(reg.Txs, registry.Tx{ID: "x", Status: registry.Landed, ReleasedSeq: 1, Claims: []footprint.Claim{claim(footprint.Read, "addr:stub_object.p")}})
	bare := coord.Verification{Seq: 1, CommitSHA: clean.CommitSHA}
	f.branch("beside", map[string]string{"y.tf": "# not merged\n"})
	beside := clean
	beside.CommitSHA = f.sha("beside")
	gone := clean
	gone.CommitSHA = strings.Repeat("0", 40)
	for _, tt := range []struct {
		name       string
		verified   []coord.Verification
		trees      []string
		known, all bool
	}{
		{"none", nil, nil, false, true},
		{"a clean run", []coord.Verification{clean}, []string{old}, true, true},
		{"one that kept an entry after it", []coord.Verification{clean, kept}, []string{old}, true, true},
		{"one that skipped others after it", []coord.Verification{clean, busy}, nil, true, true},
		{"one that can have skipped this one", []coord.Verification{clean, held}, []string{old}, true, true},
		{"only one that kept an entry", []coord.Verification{kept}, nil, false, true},
		{"one of an old version", []coord.Verification{bare}, []string{old}, true, true},
		{"one of a commit that is not of the base branch", []coord.Verification{beside}, nil, false, false},
		{"one of a commit that is not there", []coord.Verification{gone}, nil, false, false},
	} {
		l := &lookBack{
			from: applications{c: f.c, repo: f.repo, rootDir: "."}, base: base, reg: reg, seq: 9, verified: tt.verified,
			tree:  strings.TrimSpace(f.run(f.repo, "git", "rev-parse", "main^{tree}")),
			views: map[int]*view{}, trees: map[string][]string{}, whole: map[string]bool{},
		}
		trees, known, all, err := l.earlier(ctx, "stub_object.p")
		if err != nil || !slices.Equal(trees, tt.trees) || known != tt.known || all != tt.all {
			t.Errorf("%s: %q, %t, %t, %v", tt.name, trees, known, all, err)
		}
	}
}

// The last run that left nothing open had neither the resource nor its provider
// in the configuration. What that would find says nothing.
func TestReconcileDoesNotAskAProviderWithoutSettings(t *testing.T) {
	f, p := newPlaceFixture(t, map[string]string{"p.tf": stubObject("p", "")})
	p.will("", "empty")
	f.merge(map[string]string{"p.tf": "", "a_stub.tf": ""})
	f.moveOn("one")
	f.compare()
	if v := f.verifications(); len(v) != 2 || v[1].Drifted != v[1].Repaired {
		t.Fatalf("%+v", v)
	}
	f.merge(map[string]string{"p.tf": stubObject("p", ""), "a_stub.tf": strings.Replace(stubRegion, "here", "far", 1)})
	f.stays(f.compare(), f.raw())
}

// A pull request brought the provider with the resource, so its base has
// neither. That is no reason to keep the entry of an object that is gone.
func TestReconcileAfterTheProviderCame(t *testing.T) {
	f, p := newPlaceFixture(t, map[string]string{"p.tf": "", "us.tf": ""})
	f.branch("both", map[string]string{"p.tf": stubObject("p", inUS), "us.tf": stubUS})
	id := f.ok(f.apply(f.options("both")), "create stub_object.p").Transaction.ID
	f.run(f.repo, "git", "merge", "-q", "both")
	f.land(LandOptions{TxID: id})
	if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
		t.Fatal(err)
	}
	f.merge(map[string]string{"x.tf": "# another tree\n"})
	rep := f.compare()
	f.repaired(rep)
	if fd := finding(rep, "STATE_DRIFT"); strings.Contains(fd.Message, "nothing was compared") {
		t.Errorf("%s", fd.Message)
	}
}

func TestTooManyEarlierConfigurations(t *testing.T) {
	f, _ := newPlaceFixture(t, nil)
	var runs []coord.Verification
	for i := range maxEarlier + 1 {
		runs = append(runs, coord.Verification{Seq: int64(i), CommitSHA: f.sha("main"), Checked: 1, Drifted: 1})
		f.merge(map[string]string{"x.tf": strings.Repeat("#", i+1) + "\n"})
	}
	reg, _, err := f.c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	l := &lookBack{
		from: applications{plan: PlanOptions{Log: &log}, c: f.c, repo: f.repo, rootDir: ".", snapshot: []byte(f.raw())}, base: f.sha("main"),
		tree: strings.TrimSpace(f.run(f.repo, "git", "rev-parse", "main^{tree}")), reg: reg, verified: runs,
	}
	// Nothing is loaded: there is no engine here.
	if away, _, err := l.elsewhere(ctx, []string{"stub_object.p"}); err != nil || len(away) != 1 || !strings.Contains(log.String(), "more than 10") {
		t.Errorf("%q, %v: %s", away, err, log.String())
	}
	// And the only complete run was of a commit that the clone does not have.
	l.verified = []coord.Verification{{CommitSHA: strings.Repeat("0", 40), Checked: 1}}
	if away, _, err := l.elsewhere(ctx, []string{"stub_object.p"}); err != nil || len(away) != 1 {
		t.Errorf("%q, %v", away, err)
	}
}

// journalOf answers with the given events, whatever the transaction.
type journalOf struct {
	coord.Coordinator
	events []coord.Event
}

func (c journalOf) Events(context.Context, string) ([]coord.Event, error) { return c.events, nil }

// What a transaction applied, as far as the journal and the clone say it.
func TestAppliedByATransaction(t *testing.T) {
	f, _ := newSettingsFixture(t, stubUSWith("local.r"), map[string]string{"l.tf": "locals { r = \"us\" }\n"})
	base := f.sha("main")
	f.branch("eu", map[string]string{"l.tf": "locals { r = \"eu\" }\n"})
	tree := func(rev string) string {
		return strings.TrimSpace(f.run(f.repo, "git", "rev-parse", rev+"^{tree}"))
	}
	f.merge(map[string]string{"x.tf": "# other\n"})
	other := f.sha("main")
	f.merge(map[string]string{"l.tf": "locals { r = \"far\" }\n"})
	far, nowhere := f.sha("main"), strings.Repeat("0", 40)
	begun := coord.Event{Type: eventJournalBegun}
	approved := func(a approval) coord.Event {
		value, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		return coord.Event{Type: eventApprovalChecked, IDValue: string(value)}
	}
	for _, tt := range []struct {
		name   string
		landed string
		events []coord.Event
		trees  []string
		known  bool
	}{
		{"an attempt", "", []coord.Event{begun, approved(approval{Base: base, Head: f.sha("eu")})}, []string{tree(base), tree("eu")}, true},
		{"its commit is gone, and its tree is not", "", []coord.Event{begun, approved(approval{Base: base, Head: nowhere, Tree: tree("eu")})}, []string{tree(base), tree("eu")}, true},
		{"both are gone, and it landed with the settings of its base", other, []coord.Event{begun, approved(approval{Base: base, Head: nowhere, Tree: nowhere})}, []string{tree(base), tree(other)}, true},
		{"both are gone, and it landed with others", far, []coord.Event{begun, approved(approval{Base: base, Head: nowhere})}, []string{tree(base)}, false},
		{"both are gone, and it landed nowhere", "", []coord.Event{begun, approved(approval{Base: base, Head: nowhere})}, []string{tree(base)}, false},
		{"it landed on another branch", f.sha("eu"), []coord.Event{begun, approved(approval{Base: base, Head: nowhere})}, []string{tree(base)}, false},
		{"with other inputs", "", []coord.Event{begun, approved(approval{Base: base, Head: base, Inputs: []string{"x"}})}, []string{tree(base), tree(base)}, false},
		{"an attempt that nobody approved", other, []coord.Event{begun, approved(approval{Base: base, Head: base}), begun}, []string{tree(base), tree(base)}, false},
		{"no journal", other, nil, nil, false},
	} {
		l := &lookBack{
			from: applications{c: journalOf{f.c, tt.events}, repo: f.repo, rootDir: ".", dir: f.root, binary: f.bin, tmp: t.TempDir()},
			base: far, trees: map[string][]string{}, whole: map[string]bool{},
		}
		trees, known, err := l.applied(ctx, registry.Tx{ID: "x", Kind: "change", BaseSHA: base, LandedSHA: tt.landed, Status: registry.Landed})
		if err != nil || !slices.Equal(trees, tt.trees) || known != tt.known {
			t.Errorf("%s: %q, %t, %v; want %q, %t", tt.name, trees, known, err, tt.trees, tt.known)
		}
	}
}
