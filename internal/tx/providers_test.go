//go:build unix

package tx

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// The tests in this file are about issue 121: the state has an object of a
// provider that the configuration at hand does not use.

const (
	stubP      = "resource \"stub_object\" \"p\" { name = \"p\" }\n"
	stubRegion = "provider \"stub\" { region = \"here\" }\n"
)

// newProviderFixture has a branch "brings" with the first resource of the
// provider, which nothing names: the engine takes hashicorp/stub for it.
func newProviderFixture(t *testing.T) (*applyFixture, plugin) {
	t.Helper()
	p := newPlugin(t)
	p.install("registry.terraform.io/hashicorp", "1.0.0")
	p.install("registry.opentofu.org/hashicorp", "1.0.0")
	f := newApplyFixture(t)
	f.branch("brings", map[string]string{"p.tf": stubP})
	return f, p
}

// source is the address of the provider of the branch "brings".
func (f *applyFixture) source() string {
	f.t.Helper()
	dir, err := engine.Open(ctx, f.bin, f.root)
	if err != nil {
		f.t.Fatal(err)
	}
	if dir.Kind == engine.OpenTofu {
		return "registry.opentofu.org/hashicorp/stub"
	}
	return "registry.terraform.io/hashicorp/stub"
}

// ok requires that a report of an apply is one of a committed transaction.
func (f *applyFixture) ok(rep report.Report, writes ...string) report.Report {
	f.t.Helper()
	var got []string
	for _, w := range rep.Writes {
		got = append(got, w.Action+" "+w.Address)
	}
	if rep.Result != report.OK || rep.Transaction == nil || f.status(rep.Transaction.ID) != registry.Committed || !slices.Equal(got, writes) {
		f.t.Fatalf("writes %q, want %q: %+v %+v", got, writes, rep, rep.Findings)
	}
	return rep
}

func (f *applyFixture) hasP() bool { return strings.Contains(f.raw(), `"stub_object"`) }

// A pull request brings the first resource of a provider and is applied, and
// not merged. Another change goes on beside it, and leaves the object alone.
// Then it is merged, and the last resource of the provider is removed again.
func TestProviderThatOnlyTheStateNeeds(t *testing.T) {
	f, p := newProviderFixture(t)
	before := f.options("d")
	approved, err := Plan(ctx, before.PlanOptions)
	if err != nil {
		t.Fatal(err)
	}
	brings := f.ok(f.apply(f.options("brings")), "create stub_object.p")
	if slices.ContainsFunc(brings.Footprint, func(k report.Key) bool { return k.Key == "*" }) {
		t.Fatalf("the change holds the whole state: %+v", brings.Footprint)
	}

	// What init fetches for the plan of d has the provider now, so an approval
	// from before is of another plan.
	before.AutoApprove, before.Digest = false, approved.Transaction.PlanDigest
	before.Head = approved.HeadSHA
	if rep := f.apply(before); rep.Result != report.Blocked || finding(rep, "PLAN_CHANGED").Code == "" {
		t.Errorf("an approval from before the provider came: %+v %+v", rep, rep.Findings)
	}
	var said lockedBuffer
	opt := f.options("d")
	opt.Log = &said
	f.ok(f.apply(opt), "update terraform_data.d")
	if !f.hasP() || len(p.objects("p")) != 1 {
		t.Fatal("the object of the other change is gone")
	}
	for _, side := range []string{"base", "head"} {
		if want := side + ": the state has objects of the provider " + f.source() + ", which the configuration does not use"; !strings.Contains(said.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, said.String())
		}
	}

	f.run(f.repo, "git", "merge", "-q", "--no-edit", "brings")
	f.land(LandOptions{TxID: brings.Transaction.ID})
	f.branch("removes", map[string]string{"p.tf": ""})
	f.ok(f.apply(f.options("removes")), "delete stub_object.p")
	if f.hasP() || len(p.objects("p")) != 0 {
		t.Error("the object was not destroyed")
	}
}

// A change that names its provider holds the whole state. The others are told
// to wait for it, also if they cannot be planned at all, because the provider
// needs settings that only that change has.
func TestProviderThatHoldsTheWholeState(t *testing.T) {
	for _, needed := range []bool{false, true} {
		f, p := newProviderFixture(t)
		f.branch("names", map[string]string{"p.tf": pluginTF + stubRegion + stubP})
		if needed {
			p.will("settings", "needed")
		}
		id := f.ok(f.apply(f.options("names")), "create stub_object.p").Transaction.ID
		var said lockedBuffer
		opt := f.options("d")
		opt.Log = &said
		for what, rep := range map[string]report.Report{"plan": must(Plan(ctx, opt.PlanOptions)), "apply": f.apply(opt)} {
			fd := finding(rep, "EXCLUSIVE_CHANGE")
			if rep.Result != report.Blocked || len(rep.Findings) != 1 || !fd.Blocking || len(fd.ConflictsWith) != 1 || fd.ConflictsWith[0].Tx != id ||
				!reflect.DeepEqual(fd.NextActions, []report.Action{{Action: "wait", AfterTx: []string{id}}}) {
				t.Errorf("settings needed %t, %s: %+v %+v", needed, what, rep, rep.Findings)
			}
			doc, err := json.Marshal(rep)
			if err != nil || strings.Contains(string(doc), "stub") || strings.Contains(string(doc), "needs a region") {
				t.Errorf("the report has a name or the words of the engine, %v: %s", err, doc)
			}
		}
		if got := strings.Contains(said.String(), "needs a region"); got != needed {
			t.Errorf("settings needed %t: the log\n%s", needed, said.String())
		}
	}
}

// The transaction that holds the whole state is of the pull request that
// asks, and QUARANTINED: its apply was cut off. A later commit of the pull
// request cannot be planned, because the provider needs settings that the
// state got from that transaction. The answer is no error of the engine but
// a finding with recover for that transaction, and no wait for it; with a
// transaction of another pull request that holds the state as well, the
// wait for that one follows. Another pull request waits for both. Nothing is
// reserved or applied.
func TestWholeStateHeldByAQuarantinedTransactionOfThePullRequest(t *testing.T) {
	for _, needed := range []bool{false, true} {
		f, p := newProviderFixture(t)
		f.branch("names", map[string]string{"p.tf": pluginTF + stubRegion + stubP})
		if needed {
			p.will("settings", "needed")
		}
		id := f.ok(f.apply(f.options("names")), "create stub_object.p").Transaction.ID
		f.cutOff(id)
		recoverIt := report.Action{Action: "recover", Command: []string{"tfbraid", "recover", id}}
		before, txs := f.raw(), len(f.txs())
		asked := func(when, pr string, holders []string, want ...report.Action) {
			t.Helper()
			opt := f.options("d")
			opt.PRRef = pr
			plan, err := Plan(ctx, opt.PlanOptions)
			if err != nil {
				t.Errorf("settings needed %t, %s: the plan ends with an error: %v", needed, when, err)
				return
			}
			applied, err := Apply(ctx, opt)
			if err != nil {
				t.Errorf("settings needed %t, %s: the apply ends with an error: %v", needed, when, err)
				return
			}
			for what, rep := range map[string]report.Report{"plan": plan, "apply": applied} {
				fd := finding(rep, "EXCLUSIVE_CHANGE")
				var got []string
				for _, ref := range fd.ConflictsWith {
					got = append(got, ref.Tx+" "+ref.Status)
				}
				if rep.Result != report.Blocked || rep.ExitCode() != 3 || len(rep.Findings) != 1 || !fd.Blocking || !slices.Equal(got, holders) ||
					!reflect.DeepEqual(fd.NextActions, want) || !strings.Contains(fd.Message, "Transaction "+id+" is QUARANTINED") {
					t.Errorf("settings needed %t, %s, %s: %+v %+v", needed, when, what, rep, rep.Findings)
				}
				doc, err := json.Marshal(rep)
				if err != nil || strings.Contains(string(doc), "stub") || strings.Contains(string(doc), "needs a region") {
					t.Errorf("the report has a name or the words of the engine, %v: %s", err, doc)
				}
			}
		}
		asked("its own, alone", "o/r#names", []string{id + " QUARANTINED"}, recoverIt)
		asked("another pull request", "o/r#d", []string{id + " QUARANTINED"}, recoverIt, report.Action{Action: "wait", AfterTx: []string{id}})
		f.busy("BUSY", "o/r#z", claim("w", "*"))
		asked("its own, and one of another", "o/r#names", []string{id + " QUARANTINED", "BUSY APPLYING"},
			recoverIt, report.Action{Action: "wait", AfterTx: []string{"BUSY"}})
		asked("another pull request, and one of a third", "o/r#d", []string{id + " QUARANTINED", "BUSY APPLYING"},
			recoverIt, report.Action{Action: "wait", AfterTx: []string{id, "BUSY"}})
		if f.raw() != before || len(f.txs()) != txs+1 || f.status(id) != registry.Quarantined {
			t.Errorf("settings needed %t: the state changed (%t), %d transactions, %s", needed, f.raw() != before, len(f.txs()), f.status(id))
		}
	}
}

// Nobody holds the whole state, and the provider needs settings: an error
// that says so, without the words of the engine in what gets into a report.
func TestProviderThatNeedsSettings(t *testing.T) {
	f, p := newProviderFixture(t)
	f.branch("broken", map[string]string{"d.tf": `resource "terraform_data" "d" { input = local.nowhere }`})
	f.ok(f.apply(f.options("brings")), "create stub_object.p")
	_, err := Plan(ctx, f.options("broken").PlanOptions)
	if err == nil || errors.As(err, new(strangeProvider)) {
		t.Errorf("an error in the configuration is put down to the provider: %v", err)
	}
	p.will("settings", "needed")
	_, err = Plan(ctx, f.options("d").PlanOptions)
	if err == nil {
		t.Fatal("the plan went on")
	}
	public := errtext.Public(err)
	if !strings.Contains(public, "had to work without a provider block") || strings.Contains(public, "region\"") || strings.Contains(public, "stub") ||
		strings.Contains(public, "the provider needs a region") {
		t.Errorf("for the report: %s", public)
	}
}

// The provider cannot be installed.
func TestProviderThatCannotBeInstalled(t *testing.T) {
	f, p := newProviderFixture(t)
	f.ok(f.apply(f.options("brings")), "create stub_object.p")
	if err := os.RemoveAll(filepath.Join(p.dir, "mirror", filepath.FromSlash(f.source()))); err != nil {
		t.Fatal(err)
	}
	_, err := Plan(ctx, f.options("d").PlanOptions)
	if err == nil {
		t.Fatal("the plan went on")
	}
	if public := errtext.Public(err); !strings.Contains(public, "init could not install it") || strings.Contains(public, "stub") {
		t.Errorf("for the report: %s", public)
	}
}

// The apply that brought the provider failed in part. Its retry plans the
// base, which does not have the provider.
func TestRetryOfAnApplyThatBroughtAProvider(t *testing.T) {
	for _, named := range []bool{false, true} {
		f, p := newProviderFixture(t)
		files := map[string]string{"p.tf": stubP, "q.tf": "resource \"stub_object\" \"q\" {\n  name       = \"q\"\n  depends_on = [stub_object.p]\n}\n"}
		if named {
			files["p.tf"] = pluginTF + stubRegion + stubP
			files[lockFile] = "provider \"example.invalid/test/stub\" {\n  version = \"1.0.0\"\n}\n"
		}
		f.branch("both", files)
		p.will("q", "fails")
		rep := f.apply(f.options("both"))
		f.partialWithRetry(rep, "stub_object.q")
		p.wont("q", "fails")
		plan := must(Plan(ctx, f.options("both").PlanOptions))
		if plan.Result != report.OK {
			t.Fatalf("named %t: the plan of the retry: %+v", named, plan.Findings)
		}
		again := f.apply(f.options("both"))
		if again.Result != report.OK || again.Transaction.ID != rep.Transaction.ID || len(p.objects("p")) != 1 || len(p.objects("q")) != 1 {
			t.Errorf("named %t: %+v %+v; objects %v %v", named, again, again.Findings, p.objects("p"), p.objects("q"))
		}
	}
}

// Without the settings that made an object, a provider can look for it
// somewhere else. So nothing is destroyed with a provider whose settings the
// change takes away, nor with one of which nobody knows whether it had any.
func TestProviderWhoseSettingsAreGone(t *testing.T) {
	refused := func(t *testing.T, f *applyFixture, p plugin, rep report.Report) {
		t.Helper()
		fd := finding(rep, "UNSUPPORTED")
		if rep.Result != report.Unsupported || !reflect.DeepEqual(fd.Addresses, []string{"stub_object.p"}) || strings.Contains(fd.Message, "stub") {
			t.Errorf("%+v %+v", rep, rep.Findings)
		}
		if !f.hasP() || len(p.objects("p")) != 1 {
			t.Error("the object was destroyed")
		}
	}
	t.Run("the change removes them with the object", func(t *testing.T) {
		f, p := newProviderFixture(t)
		f.branch("names", map[string]string{"p.tf": pluginTF + stubRegion + stubP})
		f.appliedAndLanded("names")
		f.branch("all", map[string]string{"p.tf": ""})
		f.branch("object", map[string]string{"p.tf": pluginTF + stubRegion})
		refused(t, f, p, f.apply(f.options("all")))
		f.ok(f.apply(f.options("object")), "delete stub_object.p")
	})
	t.Run("the rollback of a change that is not merged", func(t *testing.T) {
		f, p := newProviderFixture(t)
		f.branch("names", map[string]string{"p.tf": pluginTF + stubRegion + stubP})
		id := f.apply(f.options("names")).Transaction.ID
		refused(t, f, p, f.rollback(f.rollbackOptions(id)))
		// The way on: the base branch gets the provider without the object.
		f.commit(map[string]string{"p.tf": pluginTF + stubRegion})
		if rep := f.rollback(f.rollbackOptions(id)); rep.Result != report.OK || f.hasP() || len(p.objects("p")) != 0 {
			t.Errorf("%+v %+v", rep, rep.Findings)
		}
	})
	t.Run("the rollback of a change without settings", func(t *testing.T) {
		f, p := newProviderFixture(t)
		id := f.apply(f.options("brings")).Transaction.ID
		if rep := f.rollback(f.rollbackOptions(id)); rep.Result != report.OK || f.hasP() || len(p.objects("p")) != 0 {
			t.Errorf("%+v %+v", rep, rep.Findings)
		}
	})
	t.Run("the base branch lost the provider before", func(t *testing.T) {
		f, p := newProviderFixture(t)
		id := f.apply(f.options("brings")).Transaction.ID
		if rep := f.reconcile(ReconcileOptions{Engine: f.bin}); rep.Result != report.OK || codes(rep) != "NOT_SETTLED stub_object.p" {
			t.Errorf("while the change holds the object: %+v %+v", rep, rep.Findings)
		}
		f.land(LandOptions{TxID: id, Unmerged: true, SkipOutputs: true})
		// Read without settings, the object is not found. It is there: the
		// state must keep it.
		object := filepath.Join(p.dir, "objects", p.objects("p")[0])
		if err := os.Rename(object, object+".elsewhere"); err != nil {
			t.Fatal(err)
		}
		rep := f.reconcile(ReconcileOptions{Engine: f.bin})
		if rep.Result != report.NeedsAttention || codes(rep) != "CONFIG_DRIFT stub_object.p" || rep.Reconciliation.Repaired != 0 || !f.hasP() {
			t.Errorf("%+v %+v", rep, rep.Findings)
		}
		if err := os.Rename(object+".elsewhere", object); err != nil {
			t.Fatal(err)
		}
		refused(t, f, p, f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true, AutoApprove: true}))
		// A change of the whole state plans the object, too.
		f.branch("whole", map[string]string{lockFile: "# nothing\n"})
		refused(t, f, p, f.apply(f.options("whole")))
	})
}

// Recover of a change that has nothing to do with the provider.
func TestRecoverBesideAnObjectOfAnotherProvider(t *testing.T) {
	f, _ := newProviderFixture(t)
	id := f.apply(f.options("brings")).Transaction.ID
	f.land(LandOptions{TxID: id, Unmerged: true, SkipOutputs: true})
	opt := f.options("d")
	done := make(chan struct{})
	opt.died = func() { panic(done) }
	func() {
		defer func() { recover() }()
		Apply(ctx, opt)
	}()
	txs := f.txs()
	died := txs[len(txs)-1].ID
	if f.status(died) != registry.Applying {
		t.Fatalf("%+v", txs)
	}
	rep, err := f.recover(died, 24*time.Hour)
	// The built-in resource cannot be read again: the update is left to a retry.
	if err != nil || f.status(died) != registry.Partial || !f.hasP() {
		t.Errorf("%v: %+v %+v; %s", err, rep, rep.Findings, f.state())
	}
}

// The version of a provider that only the state needs, and what it costs.
func TestVersionOfAProviderOfTheState(t *testing.T) {
	f, p := newProviderFixture(t)
	f.ok(f.apply(f.options("brings")), "create stub_object.p")
	source, state := f.source(), []byte(f.raw())
	for _, v := range []string{"1.1.0", "1.2.0", "2.0.0"} {
		p.install("registry.terraform.io/hashicorp", v)
		p.install("registry.opentofu.org/hashicorp", v)
	}
	pin := func(v string) []byte { return []byte("provider \"" + source + "\" {\n  version = \"" + v + "\"\n}\n") }
	other, used := selection{"the other side", pin("1.1.0")}, selection{"the directory", pin("1.2.0")}
	for _, tt := range []struct {
		name, workspace string
		own             []byte
		from            []selection
		uses            bool // the configuration uses the provider
		want            string
		inits           int
	}{
		{"the lock file of the commit", "default", pin("1.0.0"), []selection{other, used}, false, "1.0.0", 2},
		{"the lock file of the other side", "default", nil, []selection{other, used}, false, "1.1.0", 2},
		{"the directory of the user", "stage", nil, []selection{{}, used}, false, "1.2.0", 2},
		{"the newest", "stage", nil, []selection{{}, {}}, false, "2.0.0", 2},
		{"nothing is missing", "default", pin("1.0.0"), []selection{other, used}, true, "1.0.0", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			files := map[string][]byte{"main.tf": []byte("resource \"terraform_data\" \"a\" {}\n")}
			if tt.uses {
				files["p.tf"] = []byte(stubP)
			}
			if tt.own != nil {
				files[lockFile] = tt.own
			}
			for name, content := range files {
				if err := os.WriteFile(filepath.Join(root, name), content, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			bin, commands := recording(t, f.bin)
			dir, strange, err := private(ctx, bin, root, tt.workspace, state, selections{others: tt.from})
			if err != nil {
				t.Fatal(err)
			}
			inits := 0
			for _, line := range commands() {
				if strings.HasPrefix(line, "init") {
					inits++
				}
			}
			if inits != tt.inits || (len(strange) == 0) != tt.uses {
				t.Errorf("%d inits, want %d; strange: %q", inits, tt.inits, strange)
			}
			set, err := fetchedBy(root)
			if err != nil || !reflect.DeepEqual(set.providers, [][2]string{{source, tt.want}}) || set.digest == "" {
				t.Errorf("fetched %+v, %v; want version %s", set, err, tt.want)
			}
			if got, err := os.ReadFile(statePath(root, tt.workspace)); err != nil || !bytes.Equal(got, state) {
				t.Errorf("the state in the workspace is not what was put there, %v", err)
			}
			if err := dir.Plan(ctx, filepath.Join(root, "plan"), engine.PlanOptions{}); err != nil {
				t.Error(err)
			}
		})
	}
}

// Nothing pins the provider, and a newer one is released after the approval.
func TestNewerProviderOfTheStateAfterAnApproval(t *testing.T) {
	f, p := newProviderFixture(t)
	f.ok(f.apply(f.options("brings")), "create stub_object.p")
	approved := must(Plan(ctx, f.options("d").PlanOptions))
	opt := f.options("d")
	opt.AutoApprove, opt.Digest, opt.Head = false, approved.Transaction.PlanDigest, approved.HeadSHA
	p.install("registry.terraform.io/hashicorp", "2.0.0")
	p.install("registry.opentofu.org/hashicorp", "2.0.0")
	if rep := f.apply(opt); rep.Result != report.Blocked || finding(rep, "PLAN_CHANGED").Code == "" {
		t.Errorf("with a newer provider: %+v %+v", rep, rep.Findings)
	}
	// The directory of the user is initialized with the old one.
	pin := "provider \"" + f.source() + "\" {\n  version = \"1.0.0\"\n}\n"
	if err := os.WriteFile(filepath.Join(f.root, lockFile), []byte(pin), 0o600); err != nil {
		t.Fatal(err)
	}
	f.run(f.root, f.bin, "init")
	f.ok(f.apply(opt), "update terraform_data.d")
}

func TestStrangers(t *testing.T) {
	state := []byte(`{"version": 4, "resources": [
		{"provider": "provider[\"terraform.io/builtin/terraform\"]"},
		{"provider": "provider[\"registry.terraform.io/hashicorp/aws\"].eu"},
		{"provider": "provider[\"registry.opentofu.org/hashicorp/aws\"]"},
		{"provider": "provider.old"}]}`)
	for _, tt := range []struct {
		locked string
		tofu   bool
		want   []string
	}{
		{"", false, []string{"registry.opentofu.org/hashicorp/aws", "registry.terraform.io/hashicorp/aws"}},
		{"registry.opentofu.org/hashicorp/aws", false, []string{"registry.terraform.io/hashicorp/aws"}},
		{"", true, []string{"registry.opentofu.org/hashicorp/aws"}},
		{"registry.opentofu.org/hashicorp/aws", true, nil},
	} {
		got, err := strangers(state, []lockedProvider{{address: tt.locked}}, tt.tofu)
		if err != nil || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("locked %q, OpenTofu %t: %q, %v; want %q", tt.locked, tt.tofu, got, err, tt.want)
		}
	}
}

// The provider stays in required_providers, so that it is in every lock file,
// and only its block goes. That is as good as the provider gone.
func TestProviderThatLosesItsBlock(t *testing.T) {
	start := func(t *testing.T, files map[string]string) (*applyFixture, plugin) {
		f, p := newProviderFixture(t)
		f.commit(map[string]string{"versions.tf": pluginTF})
		f.branch("names", files)
		return f, p
	}
	block := map[string]string{"p.tf": stubRegion + stubP}
	refused := func(t *testing.T, f *applyFixture, p plugin, rep report.Report) {
		t.Helper()
		if fd := finding(rep, "UNSUPPORTED"); rep.Result != report.Unsupported || len(fd.Addresses) != 1 || !f.hasP() || len(p.objects("p")) != 1 {
			t.Errorf("%+v %+v; objects %v", rep, rep.Findings, p.objects("p"))
		}
	}
	gone := map[string]string{"p.tf": ""}
	t.Run("with the resource", func(t *testing.T) {
		f, p := start(t, block)
		f.appliedAndLanded("names")
		f.branch("all", gone)
		refused(t, f, p, f.apply(f.options("all")))
	})
	t.Run("and the resource is replaced", func(t *testing.T) {
		f, p := start(t, block)
		f.appliedAndLanded("names")
		f.branch("all", map[string]string{"p.tf": "resource \"stub_object\" \"p\" {\n  name = \"p\"\n  lifecycle { replace_triggered_by = [terraform_data.a] }\n}\n",
			"a.tf": `resource "terraform_data" "a" { input = "a1" }`})
		refused(t, f, p, f.apply(f.options("all")))
	})
	t.Run("the block of an alias", func(t *testing.T) {
		alias := "provider \"stub\" {\n  alias  = \"eu\"\n  region = \"eu\"\n}\n"
		f, p := start(t, map[string]string{"a_stub.tf": stubRegion + alias,
			"p.tf": "resource \"stub_object\" \"p\" {\n  name     = \"p\"\n  provider = stub.eu\n}\n"})
		f.appliedAndLanded("names")
		// The settings that stay are of another configuration.
		f.branch("all", map[string]string{"p.tf": "", "a_stub.tf": stubRegion + strings.Replace(alias, "  region = \"eu\"\n", "", 1)})
		refused(t, f, p, f.apply(f.options("all")))
		f.branch("resource", gone)
		f.ok(f.apply(f.options("resource")), "delete stub_object.p")
	})
	t.Run("in a module that inherits it", func(t *testing.T) {
		f, p := start(t, map[string]string{"p.tf": stubRegion + "module \"m\" { source = \"./m\" }\n", "m/m.tf": pluginTF + stubP})
		id := f.apply(f.options("names")).Transaction.ID
		f.run(f.repo, "git", "merge", "-q", "--no-edit", "names")
		f.run(f.root, f.bin, "init") // the module
		f.commit(nil)
		f.land(LandOptions{TxID: id})
		f.branch("all", map[string]string{"p.tf": "", "m/m.tf": ""})
		refused(t, f, p, f.apply(f.options("all")))
	})
	t.Run("the rollback", func(t *testing.T) {
		f, p := start(t, block)
		refused(t, f, p, f.rollback(f.rollbackOptions(f.apply(f.options("names")).Transaction.ID)))
	})
	t.Run("a provider that never had one", func(t *testing.T) {
		f, p := start(t, map[string]string{"p.tf": stubP})
		f.appliedAndLanded("names")
		f.branch("all", gone)
		if f.ok(f.apply(f.options("all")), "delete stub_object.p"); len(p.objects("p")) != 0 {
			t.Error("the object is still there")
		}
	})
	t.Run("reconcile does not believe that the object is gone", func(t *testing.T) {
		f, p := start(t, block)
		f.appliedAndLanded("names")
		f.commit(gone)
		object := filepath.Join(p.dir, "objects", p.objects("p")[0])
		if err := os.Rename(object, object+".elsewhere"); err != nil {
			t.Fatal(err)
		}
		rep := f.reconcile(ReconcileOptions{Engine: f.bin})
		if codes(rep) != "CONFIG_DRIFT stub_object.p" || rep.Reconciliation.Drifted != 0 || !f.hasP() {
			t.Errorf("%+v %+v", rep, rep.Findings)
		}
		if !strings.Contains(finding(rep, "CONFIG_DRIFT").Message, "asked without settings") {
			t.Errorf("whoever approves the repair is not told: %s", finding(rep, "CONFIG_DRIFT").Message)
		}
		// If it is really gone, no apply takes it out of the state either: a
		// person does, or puts the settings back, and then it is believed.
		apply := ReconcileOptions{Engine: f.bin, Apply: true, AutoApprove: true}
		if rep := f.reconcile(apply); codes(rep) != "CONFIG_DRIFT stub_object.p" || len(rep.Writes) != 0 || !f.hasP() {
			t.Errorf("%+v %+v", rep, rep.Findings)
		}
		f.commit(map[string]string{"p.tf": stubRegion})
		if rep := f.reconcile(ReconcileOptions{Engine: f.bin}); codes(rep) != "STATE_DRIFT stub_object.p" || f.hasP() {
			t.Errorf("with the settings: %+v %+v", rep, rep.Findings)
		}
	})
}

// The base branch takes a provider from another source, and the state still
// has the old one at a resource that the configuration has.
func TestReconcileAfterAChangeOfSource(t *testing.T) {
	f, p := newProviderFixture(t)
	f.appliedAndLanded("brings")
	f.commit(map[string]string{"p.tf": pluginTF + stubP})
	if rep := f.reconcile(ReconcileOptions{Engine: f.bin}); rep.Result != report.OK || len(rep.Findings) != 0 {
		t.Errorf("nothing differs: %+v %+v", rep, rep.Findings)
	}
	if !strings.Contains(f.raw(), f.source()) {
		t.Fatal("the state does not have the old source any more")
	}
	// A change that writes the resource leaves the new source in the state.
	f.branch("writes", map[string]string{"p.tf": pluginTF + strings.Replace(stubP, `"p" }`, `"q" }`, 1)})
	f.ok(f.apply(f.options("writes")), "update stub_object.p")
	if raw := f.raw(); strings.Contains(raw, f.source()) || !strings.Contains(raw, "example.invalid/test/stub") {
		t.Errorf("the state names the wrong provider:\n%s", raw)
	}
	// Real drift is found: the object is gone.
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "writes")
	f.land(LandOptions{PRRef: "o/r#writes"})
	if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
		t.Fatal(err)
	}
	if rep := f.reconcile(ReconcileOptions{Engine: f.bin}); finding(rep, "STATE_DRIFT").Code == "" {
		t.Errorf("the object is gone: %+v %+v", rep, rep.Findings)
	}
}

// Drift at a resource whose state still has the old source is found, too.
func TestReconcileRepairsAfterAChangeOfSource(t *testing.T) {
	f, p := newProviderFixture(t)
	f.appliedAndLanded("brings")
	f.commit(map[string]string{"p.tf": pluginTF + stubP})
	if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
		t.Fatal(err)
	}
	rep := f.reconcile(ReconcileOptions{Engine: f.bin})
	if finding(rep, "STATE_DRIFT").Code == "" || f.hasP() {
		t.Errorf("%+v %+v", rep, rep.Findings)
	}
}

// OpenTofu names the provider at each instance where a provider block has
// for_each. The change that brought it holds the whole state.
func TestProviderWithForEach(t *testing.T) {
	f, p := newProviderFixture(t)
	dir, err := engine.Open(ctx, f.bin, f.root)
	if err != nil {
		t.Fatal(err)
	}
	if v := dir.Version.Segments(); dir.Kind != engine.OpenTofu || v[0] == 1 && v[1] < 9 {
		t.Skip("needs OpenTofu 1.9 or newer")
	}
	f.branch("each", map[string]string{"p.tf": pluginTF + "provider \"stub\" {\n  for_each = toset([\"x\", \"y\"])\n  alias    = \"all\"\n  region   = each.key\n}\n" +
		"resource \"stub_object\" \"p\" {\n  for_each = toset([\"x\", \"y\"])\n  name     = each.key\n  provider = stub.all[each.key]\n}\n"})
	id := f.ok(f.apply(f.options("each")), `create stub_object.p["x"]`, `create stub_object.p["y"]`).Transaction.ID
	if rep := f.apply(f.options("d")); rep.Result != report.Blocked || !reflect.DeepEqual(finding(rep, "EXCLUSIVE_CHANGE").NextActions, []report.Action{{Action: "wait", AfterTx: []string{id}}}) {
		t.Errorf("%+v %+v", rep, rep.Findings)
	}
	if len(p.objects("x"))+len(p.objects("y")) != 2 {
		t.Error("the objects are gone")
	}
}

// The outputs of a landing are settled in the directory of the user, where
// tfbraid runs no init: the error says that a person has to.
func TestLandWhereTheProviderIsNotInstalled(t *testing.T) {
	f, _ := newProviderFixture(t)
	f.ok(f.apply(f.options("brings")), "create stub_object.p")
	id := f.ok(f.apply(f.options("d")), "update terraform_data.d").Transaction.ID
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	opt := LandOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id}
	_, err := Land(ctx, opt)
	if err == nil {
		t.Fatal("the landing went on without the provider")
	}
	if public := errtext.Public(err); !strings.Contains(public, "Run init there again") || strings.Contains(public, "stub") {
		t.Errorf("for the report: %s", public)
	}
	f.run(f.root, f.bin, "init")
	f.land(LandOptions{TxID: id})
	if got := f.state(); !strings.Contains(got, "both=d1+e0") {
		t.Errorf("state: %s", got)
	}
}

const stubEU = "provider \"stub\" {\n  alias  = \"eu\"\n  region = \"eu\"\n}\n"

// providerCases are the ways in which a resource gets its provider.
var providerCases = []struct {
	name, addr string
	files      map[string]string
}{
	{"inherit", "module.m.stub_object.p", map[string]string{"r.tf": pluginTF + stubRegion + "module \"m\" { source = \"./m\" }\n", "m/m.tf": pluginTF + stubP}},
	{"inherit2", "module.m.module.n.stub_object.p", map[string]string{"r.tf": pluginTF + stubRegion + "module \"m\" { source = \"./m\" }\n", "m/m.tf": "module \"n\" { source = \"./n\" }\n", "m/n/n.tf": pluginTF + stubP}},
	{"inherit2req", "module.m.module.n.stub_object.p", map[string]string{"r.tf": pluginTF + stubRegion + "module \"m\" { source = \"./m\" }\n", "m/m.tf": pluginTF + "module \"n\" { source = \"./n\" }\n", "m/n/n.tf": pluginTF + stubP}},
	{"passed", "module.m.stub_object.p", map[string]string{"r.tf": pluginTF + stubEU + "module \"m\" {\n source = \"./m\"\n providers = { stub = stub.eu }\n}\n", "m/m.tf": pluginTF + stubP}},
	{"passedcount", "module.m[0].stub_object.p", map[string]string{"r.tf": pluginTF + stubEU + "module \"m\" {\n source = \"./m\"\n count = 1\n providers = { stub = stub.eu }\n}\n", "m/m.tf": pluginTF + stubP}},
	{"passed2", "module.m.module.n.stub_object.p", map[string]string{"r.tf": pluginTF + stubEU + "module \"m\" {\n source = \"./m\"\n providers = { stub = stub.eu }\n}\n", "m/m.tf": pluginTF + "module \"n\" { source = \"./n\" }\n", "m/n/n.tf": pluginTF + stubP}},
	{"confalias", "module.m.stub_object.p", map[string]string{"r.tf": pluginTF + stubEU + "module \"m\" {\n source = \"./m\"\n providers = { stub.main = stub.eu }\n}\n",
		"m/m.tf": "terraform {\n required_providers {\n stub = {\n source = \"example.invalid/test/stub\"\n configuration_aliases = [stub.main]\n }\n }\n}\nresource \"stub_object\" \"p\" {\n name = \"p\"\n provider = stub.main\n}\n"}},
	{"confalias2", "module.m.module.n.stub_object.p", map[string]string{"r.tf": pluginTF + stubEU + "module \"m\" {\n source = \"./m\"\n providers = { stub.main = stub.eu }\n}\n",
		"m/m.tf": "terraform {\n required_providers {\n stub = {\n source = \"example.invalid/test/stub\"\n configuration_aliases = [stub.main]\n }\n }\n}\nmodule \"n\" {\n source = \"./n\"\n providers = { stub = stub.main }\n}\n", "m/n/n.tf": pluginTF + stubP}},
	{"othername", "module.m.stub_object.p", map[string]string{"r.tf": "terraform {\n required_providers {\n acme = { source = \"example.invalid/test/stub\" }\n }\n}\nprovider \"acme\" { region = \"here\" }\nmodule \"m\" {\n source = \"./m\"\n providers = { stub = acme }\n}\n", "m/m.tf": pluginTF + stubP}},
	{"othername-implicit", "module.m.stub_object.p", map[string]string{"r.tf": "terraform {\n required_providers {\n acme = { source = \"example.invalid/test/stub\" }\n }\n}\nprovider \"acme\" { region = \"here\" }\nmodule \"m\" {\n source = \"./m\"\n}\n", "m/m.tf": pluginTF + stubP}},
	{"othername-root", "stub_object.p", map[string]string{"r.tf": "terraform {\n required_providers {\n acme = { source = \"example.invalid/test/stub\" }\n }\n}\nprovider \"acme\" { region = \"here\" }\nresource \"stub_object\" \"p\" {\n name = \"p\"\n provider = acme\n}\n"}},
	{"twonames", "stub_object.p", map[string]string{"r.tf": "terraform {\n required_providers {\n stub = { source = \"example.invalid/test/stub\" }\n acme = { source = \"example.invalid/test/stub\" }\n }\n}\nprovider \"acme\" { region = \"here\" }\n" + stubP}},
	{"own", "module.m.stub_object.p", map[string]string{"r.tf": "module \"m\" { source = \"./m\" }\n", "m/m.tf": pluginTF + stubRegion + stubP}},
	{"own2", "module.m.module.n.stub_object.p", map[string]string{"r.tf": "module \"m\" { source = \"./m\" }\n", "m/m.tf": "module \"n\" { source = \"./n\" }\n", "m/n/n.tf": pluginTF + stubRegion + stubP}},
	{"ownthenchild", "module.m.module.n.stub_object.p", map[string]string{"r.tf": "module \"m\" { source = \"./m\" }\n", "m/m.tf": pluginTF + stubRegion + "module \"n\" { source = \"./n\" }\n", "m/n/n.tf": pluginTF + stubP}},
}

// Where a resource has its provider from: the engine's answer is that there
// are settings in each of these, and there are none once the region is gone.
func TestProviderSettings(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	newPlugin(t)
	for _, s := range providerCases {
		t.Run(s.name, func(t *testing.T) {
			for _, settings := range []bool{true, false} {
				dir := t.TempDir()
				for name, text := range s.files {
					if !settings {
						text = regexp.MustCompile(`region\s*= "\w+"`).ReplaceAllString(text, "")
					}
					if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				d, err := engine.Open(ctx, bin, dir)
				if err != nil {
					t.Fatal(err)
				}
				if err := d.Init(ctx); err != nil {
					t.Fatal(err)
				}
				plan, err := planAndShow(ctx, d, filepath.Join(dir, "plan"), engine.PlanOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if got, has, err := providerSettings(plan, s.addr, state.Provider{}, d.Kind == engine.OpenTofu); got != settings || !has || err != nil {
					t.Errorf("settings %v, in the configuration %v, %v; want %v", got, has, err, settings)
				}
			}
		})
	}
}

// The module in between does not name the provider, so the plan names an
// entry without settings for the resource, and the settings are at the root.
func TestProviderThatANestedModuleInherits(t *testing.T) {
	triggered := func(input string) string {
		return "resource \"terraform_data\" \"t\" { input = " + input + " }\n" +
			"resource \"stub_object\" \"p\" {\n  name = \"p\"\n  lifecycle { replace_triggered_by = [terraform_data.t] }\n}\n"
	}
	call, between := "module \"m\" { source = \"./m\" }\n", "module \"n\" { source = \"./n\" }\n"
	t.Run("the block goes with the resource", func(t *testing.T) {
		f, p := newProviderFixture(t)
		f.commit(map[string]string{"versions.tf": pluginTF})
		f.branch("names", map[string]string{"p.tf": stubRegion + call, "m/m.tf": between, "m/n/n.tf": pluginTF + triggered("1")})
		id := f.apply(f.options("names")).Transaction.ID
		f.run(f.repo, "git", "merge", "-q", "--no-edit", "names")
		f.run(f.root, f.bin, "init") // the modules
		f.land(LandOptions{TxID: id})
		for name, files := range map[string]map[string]string{
			"resource": {"p.tf": call, "m/n/n.tf": pluginTF},
			"module":   {"p.tf": ""},
			"replaces": {"p.tf": call, "m/n/n.tf": pluginTF + triggered("2")},
		} {
			f.branch(name, files)
			rep := f.apply(f.options(name))
			if fd := finding(rep, "UNSUPPORTED"); rep.Result != report.Unsupported || len(fd.Addresses) != 1 || !f.hasP() || len(p.objects("p")) != 1 {
				t.Errorf("%s: %+v %+v; objects %v", name, rep, rep.Findings, p.objects("p"))
			}
		}
	})
	t.Run("the block stays, and the resource moves there", func(t *testing.T) {
		f, p := newProviderFixture(t)
		f.commit(map[string]string{"versions.tf": pluginTF + stubRegion, "p.tf": triggered("1")})
		f.run(f.root, f.bin, "init")
		f.run(f.root, f.bin, "apply", "-auto-approve")
		moved := "moved {\n  from = stub_object.p\n  to   = module.m.module.n.stub_object.p\n}\nmoved {\n  from = terraform_data.t\n  to   = module.m.module.n.terraform_data.t\n}\n"
		f.branch("move", map[string]string{"p.tf": call + moved, "m/m.tf": between, "m/n/n.tf": pluginTF + triggered("2")})
		if rep := f.apply(f.options("move")); rep.Result != report.OK || len(p.objects("p")) != 1 {
			t.Errorf("%+v %+v; objects %v", rep, rep.Findings, p.objects("p"))
		}
	})
}

// The state still names the provider that the resource had before the base
// went to another alias, and the base has the resource where it was.
func TestProviderThatLosesItsSettingsWithAMove(t *testing.T) {
	file := func(name, provider, input string) string {
		return "resource \"terraform_data\" \"t\" { input = " + input + " }\nresource \"stub_object\" \"" + name + "\" {\n  name = \"p\"\n" + provider +
			"  lifecycle { replace_triggered_by = [terraform_data.t] }\n}\n"
	}
	const eu, move = "  provider = stub.eu\n", "moved {\n  from = stub_object.p\n  to   = stub_object.q\n}\n"
	f, p := newProviderFixture(t)
	f.commit(map[string]string{"versions.tf": pluginTF, "p.tf": file("p", "", "1"), "a_stub.tf": stubRegion})
	f.run(f.root, f.bin, "init")
	f.run(f.root, f.bin, "apply", "-auto-approve")
	f.commit(map[string]string{"p.tf": file("p", eu, "1"), "a_stub.tf": stubEU})
	f.branch("moves", map[string]string{"p.tf": file("q", eu, "2") + move, "a_stub.tf": "provider \"stub\" { alias = \"eu\" }\n"})
	rep := f.apply(f.options("moves"))
	if fd := finding(rep, "UNSUPPORTED"); rep.Result != report.Unsupported || !slices.Equal(fd.Addresses, []string{"stub_object.q"}) || len(p.objects("p")) != 1 {
		t.Errorf("%+v %+v; objects %v", rep, rep.Findings, p.objects("p"))
	}
}
