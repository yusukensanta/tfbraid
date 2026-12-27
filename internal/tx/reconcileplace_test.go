//go:build unix

package tx

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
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
	if look, take := strings.Index(fd.Message, "Look first"), strings.Index(fd.Message, "-accept-loss"); look < 0 || take < look {
		f.t.Errorf("it says how to accept it before it says to look: %s", fd.Message)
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

// What the base branch finds is believed on the word of a person: the entry
// goes, and the repair of the same run makes another object in the new place.
func TestReconcileAcceptsTheLoss(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	f.merge(map[string]string{"l.tf": "locals { r = \"far\" }\n"})
	before := f.raw()
	apply := ReconcileOptions{Engine: f.bin, Apply: true, AutoApprove: true, Actor: f.options("main").Actor}
	var log strings.Builder
	apply.Log = &log
	f.stays(f.reconcile(apply), before) // not by an apply, whatever approves it
	if strings.Contains(log.String(), "planning the base branch for") {
		t.Errorf("a repair was planned: %s", log.String())
	}
	apply.AcceptLoss = []string{"stub_object.q"}
	apply.Dir, apply.Base, apply.Coordinator = f.root, "main", f.c
	if _, err := Reconcile(ctx, apply); err == nil || !strings.Contains(err.Error(), "-accept-loss stub_object.q") || f.raw() != before {
		t.Errorf("an address that the run did not keep: %v", err)
	}
	only := ReconcileOptions{Engine: f.bin, AcceptLoss: []string{"stub_object.p"}, Actor: registry.Actor{Kind: "human", Name: "me"}}
	rep := f.reconcile(only)
	f.repaired(rep)
	if f.hasP() || len(p.objects("p")) != 1 {
		t.Errorf("the state: %s", f.raw())
	}
	events, err := f.c.Events(ctx, rep.Transaction.ID)
	if err != nil || !slices.ContainsFunc(events, func(e coord.Event) bool {
		return e.Type == coord.EventAcceptLoss && e.Address == "stub_object.p" && e.IDValue == "human:me"
	}) {
		t.Errorf("%v: %+v", err, events)
	}
	apply.AcceptLoss = nil
	if rep := f.reconcile(apply); rep.Result != report.OK || len(p.objects("p")) != 2 {
		t.Errorf("%s %+v", rep.Result, rep.Findings)
	}
}

// The repair of another resource takes in what that depends on. Where that is an
// entry that stays, nothing of the repair is reserved.
func TestReconcileDoesNotApplyWhereAnEntryStays(t *testing.T) {
	f, p := newPlaceFixture(t, map[string]string{"q.tf": strings.Replace(stubObject("q", ""), `"q"`+"\n", `"q-${stub_object.p.name}"`+"\n", 1)})
	f.merge(map[string]string{"l.tf": "locals { r = \"far\" }\n"})
	p.will("here", "named") // somebody renamed q
	opt := ReconcileOptions{Engine: f.bin, Apply: true, AutoApprove: true, Actor: f.options("main").Actor}
	rep := f.reconcile(opt)
	if !slices.ContainsFunc(rep.Findings, func(fd report.Finding) bool {
		return fd.Code == "CONFIG_DRIFT" && slices.Contains(fd.Addresses, "stub_object.q") && strings.Contains(fd.Message, "Settle those first")
	}) {
		t.Errorf("nobody is sent to the kept entry first: %+v", rep.Findings)
	}
	i := slices.IndexFunc(rep.Findings, func(fd report.Finding) bool {
		return strings.Contains(fd.Message, "Nothing of the repair was reserved")
	})
	if rep.Result != report.Blocked || i < 0 || !slices.Equal(rep.Findings[i].Addresses, []string{"stub_object.p"}) || len(p.objects("p")) != 1 || !strings.Contains(f.raw(), p.objects("p")[0]) {
		t.Errorf("%s %+v", rep.Result, rep.Findings)
	}
}

// The provider has its region from a resource. The old configuration, read with
// the state of today, gives the new one.
func TestReconcileWhereAResourceSaysThePlace(t *testing.T) {
	region := func(r string) map[string]string {
		return map[string]string{"us.tf": stubUSWith("local.r"), "l.tf": "resource \"terraform_data\" \"cfg\" { input = \"" + r + "\" }\nlocals { r = terraform_data.cfg.output }\n"}
	}
	t.Run("and was written since", func(t *testing.T) {
		f, _ := newPlaceFixture(t, region("us"))
		f.branch("cfg", region("far"))
		id := f.ok(f.apply(f.options("cfg")), "update terraform_data.cfg").Transaction.ID
		before := f.raw()
		f.run(f.repo, "git", "merge", "-q", "cfg")
		f.stays(f.compare(), before) // before it lands, too
		f.land(LandOptions{TxID: id})
		f.stays(f.compare(), f.raw())
		// Also where the base branch does not ask the resource any more.
		f.merge(map[string]string{"us.tf": stubUSWith(`"far"`)})
		f.stays(f.compare(), f.raw())
	})
	// The repair of the base branch wrote it, so every commit that is known has
	// the same configuration.
	t.Run("and a repair wrote it", func(t *testing.T) {
		f, _ := newPlaceFixture(t, region("us"))
		f.merge(region("far"))
		f.moveOn("one")
		if rep := f.compare(); rep.Reconciliation.Drifted != 0 || !rep.Reconciliation.Recorded {
			t.Fatalf("%+v", rep.Findings)
		}
		rep := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true, AutoApprove: true, Actor: f.options("main").Actor})
		if len(rep.Writes) != 1 || rep.Writes[0].Address != "terraform_data.cfg" {
			t.Fatalf("%+v %+v", rep.Writes, rep.Findings)
		}
		f.stays(f.compare(), f.raw())
	})
	t.Run("and was not", func(t *testing.T) {
		f, p := newPlaceFixture(t, region("us"))
		f.moveOn("one")
		if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
			t.Fatal(err)
		}
		f.repaired(f.compare())
	})
}

// Files in JSON syntax are not read: they are never taken for a configuration
// that says nothing of the resource.
func TestReconcileWithAModuleInJSON(t *testing.T) {
	const object = `{"resource": {"stub_object": {"p": {"name": "p", "provider": "stub.us"}}}}`
	for name, files := range map[string]map[string]string{
		"the resource": {"p.tf": "", "p.tf.json": object},
		"another file": {"x.tf.json": `{"locals": {"x": 1}}`},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newPlaceFixture(t, files)
			f.merge(map[string]string{"l.tf": "locals { r = \"far\" }\n"})
			f.stays(f.compare(), f.raw())
			if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
				t.Fatal(err)
			}
			f.repaired(f.compare())
		})
	}
}

// The first run of all, on a log whose transactions did not write the resource.
func TestReconcileFirstOnALog(t *testing.T) {
	f, p := newSettingsFixture(t, stubUSWith("local.r"), map[string]string{"l.tf": "locals { r = \"us\" }\n"})
	p.will("far", "empty")
	f.moveOn("one")
	f.merge(map[string]string{"l.tf": "locals { r = \"far\" }\n"})
	f.moveOn("two")
	f.stays(f.compare(), f.raw())
}

// Another source for the provider, with the same settings, is another place.
func TestReconcileAfterAnotherSource(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	other := t.TempDir()
	for _, d := range []string{"objects", "how"} {
		if err := os.Mkdir(filepath.Join(other, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	(plugin{t, p.dir}).install("example.invalid/fork", "1.0.0")
	scripts, err := filepath.Glob(filepath.Join(p.dir, "mirror/example.invalid/fork/stub/1.0.0/*/*"))
	if err != nil || len(scripts) != 1 {
		t.Fatalf("%q, %v", scripts, err)
	}
	script, err := os.ReadFile(scripts[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scripts[0], []byte(strings.Replace(string(script), p.dir, other, 1)), 0o700); err != nil {
		t.Fatal(err)
	}
	f.merge(map[string]string{"versions.tf": strings.Replace(pluginTF, "test/stub", "fork/stub", 1)})
	f.run(f.root, f.bin, "init", "-upgrade")
	f.merge(nil) // the lock file
	f.stays(f.compare(), f.raw())
}

// An engine reads with either name, and once in a while without the settings.
func TestReconcileWithTwoNamesForAProvider(t *testing.T) {
	f, p := newPlaceFixture(t, map[string]string{"versions.tf": strings.Replace(pluginTF, "    stub =", "    acme = { source = \"example.invalid/test/stub\" }\n    stub =", 1)})
	if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
		t.Fatal(err)
	}
	f.stays(f.compare(), f.raw())
}

// squash applies a branch, merges it as a squash, and lands it.
func (f *applyFixture) squash(name string, files map[string]string) (id string) {
	f.t.Helper()
	f.branch(name, files)
	rep := f.apply(f.options(name))
	if rep.Result != report.OK {
		f.t.Fatalf("%+v", rep.Findings)
	}
	f.run(f.repo, "git", "merge", "-q", "--squash", name)
	f.run(f.repo, "git", "commit", "-q", "--allow-empty", "-m", "squash")
	f.land(LandOptions{TxID: rep.Transaction.ID})
	return rep.Transaction.ID
}

// Many changes of a resource, and none of its provider: what drifted is
// repaired, and no earlier configuration is initialized for it.
func TestReconcileAfterManyChanges(t *testing.T) {
	t.Run("a constant", func(t *testing.T) { afterManyChanges(t, nil) })
	t.Run("a file for the workspace", func(t *testing.T) {
		afterManyChanges(t, map[string]string{"us.tf": stubUSWith(`file("env/${terraform.workspace}")`), "env/default": "us"})
	})
}

func afterManyChanges(t *testing.T, files map[string]string) {
	f, p := newPlaceFixture(t, files)
	for i := range 6 {
		f.merge(map[string]string{"doc.md": strings.Repeat("x", i+1)})
		f.squash("c"+strconv.Itoa(i), map[string]string{"p.tf": renamed(stubObject("p", inUS), "p", "p"+strconv.Itoa(i))})
	}
	if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
		t.Fatal(err)
	}
	bin, commands := recording(t, f.bin)
	f.repaired(f.reconcile(ReconcileOptions{Engine: bin}))
	if n := inits(commands()); n != 1 {
		t.Errorf("%d checkouts were initialized", n)
	}
}

func inits(commands []string) (n int) {
	for _, c := range commands {
		if strings.HasPrefix(c, "init") {
			n++
		}
	}
	return n
}

// While one entry stays, no later run is a reference for any address. Drift of
// another resource, whose provider kept its settings, is repaired all the same,
// and nothing is initialized or read for it.
func TestReconcileRepairsOthersWhileAnEntryStays(t *testing.T) {
	f, p := newPlaceFixture(t, map[string]string{"q.tf": stubObject("q", "")})
	f.merge(map[string]string{"l.tf": "locals { r = \"far\" }\n"})
	for _, name := range []string{"one", "two"} {
		f.moveOn(name)
		f.stays(f.compare(), f.raw())
	}
	f.moveOn("three")
	if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("q")[0])); err != nil {
		t.Fatal(err)
	}
	alone, commands := recording(t, f.bin)
	f.reconcile(ReconcileOptions{Engine: alone, DryRun: true})
	with := inits(commands())
	rep := f.compare()
	if fd := finding(rep, "STATE_DRIFT"); fd.Blocking || !slices.Equal(fd.Addresses, []string{"stub_object.q"}) || rep.Reconciliation.Repaired != 1 || strings.Contains(f.raw(), `"q-`) {
		t.Errorf("%+v; %s", rep.Findings, f.raw())
	}
	// The base branch, and the one earlier configuration that p is read with.
	if with != 2 {
		t.Errorf("%d checkouts were initialized", with)
	}
}

// The commit of the last complete run asks for another version of the engine.
// Its files say that the settings are the same, and it is not initialized.
func TestReconcileWhereTheOldCommitDoesNotInitialize(t *testing.T) {
	f, p := newPlaceFixture(t, nil)
	pin := func(v string) map[string]string {
		return map[string]string{"pin.tf": "terraform {\n  required_version = \"" + v + "\"\n}\n"}
	}
	f.merge(pin("< 1.0.0")) // as if the engine had been that old
	runs := f.verifications()
	runs[0].CommitSHA = f.sha("main")
	f.c = withRuns{f.c, runs}
	f.merge(pin(">= 1.0.0"))
	f.merge(map[string]string{"l.tf": "locals { r = \"far\" }\n"})
	f.stays(f.compare(), f.raw()) // others, and nothing can read with the old ones
	f.merge(map[string]string{"l.tf": "locals { r = \"us\" }\n"})
	if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
		t.Fatal(err)
	}
	f.repaired(f.compare())
}

type withRuns struct {
	coord.Coordinator
	runs []coord.Verification
}

func (c withRuns) Verifications(context.Context) ([]coord.Verification, error) { return c.runs, nil }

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
	reg.Txs = append(reg.Txs, registry.Tx{ID: "x", Status: registry.Landed, ReleasedSeq: 1, BaseSHA: clean.CommitSHA, Claims: []footprint.Claim{claim(footprint.Read, "addr:stub_object.p")}})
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
		{"none, and no transaction", nil, nil, false, true},
		{"none, and a transaction that did not write it", nil, []string{old}, true, true},
		{"a clean run", []coord.Verification{clean}, []string{old}, true, true},
		{"one that kept an entry after it", []coord.Verification{clean, kept}, []string{old}, true, true},
		{"one that skipped others after it", []coord.Verification{clean, busy}, nil, true, true},
		{"one that can have skipped this one", []coord.Verification{clean, held}, []string{old}, true, true},
		{"only one that kept an entry", []coord.Verification{kept}, []string{old}, true, true},
		{"one of an old version", []coord.Verification{bare}, []string{old}, true, true},
		{"one of a commit that is not of the base branch", []coord.Verification{beside}, nil, false, false},
		{"one of a commit that is not there", []coord.Verification{gone}, nil, false, false},
	} {
		log := reg
		if !tt.known && tt.all {
			log.Txs = nil
		}
		l := &lookBack{
			from: applications{c: f.c, repo: f.repo, rootDir: "."}, base: base, reg: log, seq: 9, verified: tt.verified,
			tree: strings.TrimSpace(f.run(f.repo, "git", "rev-parse", "main^{tree}")),
		}
		l.remember()
		trees, _, known, all, err := l.earlier(ctx, "stub_object.p")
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
		f.merge(map[string]string{"l.tf": "locals { r = \"r" + strconv.Itoa(i) + "\" }\n"})
	}
	cfg, err := discover.Load(f.root, ".", false)
	if err != nil {
		t.Fatal(err)
	}
	reg, _, err := f.c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	l := &lookBack{
		from: applications{plan: PlanOptions{Log: &log}, c: f.c, repo: f.repo, rootDir: ".", snapshot: []byte(f.raw()), dir: f.root, tmp: t.TempDir()}, base: f.sha("main"),
		now:  discover.Side{Config: cfg, Checkout: f.root, Root: "."},
		tree: strings.TrimSpace(f.run(f.repo, "git", "rev-parse", "main^{tree}")), reg: reg, verified: runs,
	}
	// Nothing is initialized: there is no engine here.
	if away, _, err := l.elsewhere(ctx, []string{"stub_object.p"}); err != nil || len(away) != 1 || !strings.Contains(log.String(), "more than 10") {
		t.Errorf("%q, %v: %s", away, err, log.String())
	}
	// Many trees with the same settings are one place, and are read once.
	for i := range runs {
		runs[i].CommitSHA = f.sha("main")
		f.merge(map[string]string{"doc.md": strings.Repeat("x", i+1)})
	}
	l.base, l.tree = f.sha("main"), "another"
	l.now.Config[""].Symbols["local.r"].Digest = "another"
	l.from.tmp = t.TempDir()
	l.remember()
	if readings, _, stays, err := l.places(ctx, "stub_object.p"); err != nil || stays != "" || len(readings) != 1 || len(readings[0].trees) != len(runs) {
		t.Errorf("%+v, %s, %v", readings, stays, err)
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
	merged, err := mergedTree(ctx, f.repo, other, f.sha("eu"))
	if err != nil || merged == tree("eu") {
		t.Fatalf("%s, %v", merged, err)
	}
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
		{"on a base that is on no base branch", other, []coord.Event{begun, approved(approval{Base: f.sha("eu"), Head: base})}, nil, false},
		{"an attempt", "", []coord.Event{begun, approved(approval{Base: base, Head: f.sha("eu")})}, []string{tree(base), tree("eu")}, true},
		{"the tree of a head that is behind its base", "", []coord.Event{begun, approved(approval{Base: other, Head: f.sha("eu"), Tree: tree("eu")})}, []string{tree(other), merged}, true},
		{"its commit is gone, and the tree of that is no witness", "", []coord.Event{begun, approved(approval{Base: base, Head: nowhere, Tree: tree("eu")})}, []string{tree(base)}, false},
		{"an earlier attempt had another head, which is gone", other, []coord.Event{begun, approved(approval{Base: base, Head: strings.Repeat("1", 40)}), begun, approved(approval{Base: base, Head: nowhere})}, []string{tree(base), tree(base), tree(other)}, false},
		{"both are gone, and it landed with the settings of its base", other, []coord.Event{begun, approved(approval{Base: base, Head: nowhere, Tree: nowhere})}, []string{tree(base), tree(other)}, true},
		{"both are gone, and it landed with others", far, []coord.Event{begun, approved(approval{Base: base, Head: nowhere})}, []string{tree(base)}, false},
		{"both are gone, and it landed nowhere", "", []coord.Event{begun, approved(approval{Base: base, Head: nowhere})}, []string{tree(base)}, false},
		{"it landed on another branch", f.sha("eu"), []coord.Event{begun, approved(approval{Base: base, Head: nowhere})}, []string{tree(base)}, false},
		{"with other inputs", "", []coord.Event{begun, approved(approval{Base: base, Head: base, Inputs: []string{"x.auto.tfvars"}})}, []string{tree(base), tree(base)}, false},
		{"with other inputs that no setting reads", "", []coord.Event{begun, approved(approval{Base: base, Head: base, Inputs: []string{"x"}})}, []string{tree(base), tree(base)}, true},
		{"an attempt that nobody approved", other, []coord.Event{begun, approved(approval{Base: base, Head: base}), begun}, []string{tree(base), tree(base)}, false},
		{"of an old version, and it landed with the settings of its base", other, []coord.Event{begun}, []string{tree(base), tree(other)}, true},
		{"of an old version, and it landed with others", far, []coord.Event{begun}, []string{tree(base)}, false},
		{"of an old version, with two attempts", other, []coord.Event{begun, begun}, nil, false},
	} {
		l := &lookBack{
			from: applications{c: journalOf{f.c, tt.events}, repo: f.repo, rootDir: ".", dir: f.root, binary: f.bin, tmp: t.TempDir()},
			base: far,
		}
		l.remember()
		trees, known, err := l.applied(ctx, registry.Tx{ID: "x", Kind: "change", BaseSHA: base, HeadSHA: nowhere, LandedSHA: tt.landed, Status: registry.Landed})
		if err != nil || !slices.Equal(trees, tt.trees) || known != tt.known {
			t.Errorf("%s: %q, %t, %v; want %q, %t", tt.name, trees, known, err, tt.trees, tt.known)
		}
	}
}
