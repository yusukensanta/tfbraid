//go:build unix

package tx

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// The tests in this file are about issue 126: a change gives a resource
// another provider configuration.

const (
	stubUS = "provider \"stub\" {\n  alias  = \"us\"\n  region = \"us\"\n}\n"
	// stubY has the instances of local.keys, and what stands for %s.
	stubY = "locals { keys = [\"a\", \"b\"] }\nresource \"stub_object\" \"y\" {\n  for_each = toset(local.keys)\n  name     = each.key\n%s}\n"
	inEU  = "  provider = stub.eu\n"
	inUS  = "  provider = stub.us\n"
)

func stubObject(name, rest string) string {
	return "resource \"stub_object\" \"" + name + "\" {\n  name = \"" + name + "\"\n" + rest + "}\n"
}

func moduleM(rest string) string { return "module \"m\" {\n  source = \"./m\"\n" + rest + "}\n" }

// newAliasFixture has the files on the base branch and in the state, beside
// the three provider configurations of the tests.
func newAliasFixture(t *testing.T, files map[string]string) (*applyFixture, plugin) {
	t.Helper()
	f, p := newProviderFixture(t)
	f.commit(map[string]string{"versions.tf": pluginTF, "a_stub.tf": stubRegion + stubEU + stubUS})
	f.commit(files)
	f.run(f.root, f.bin, "init")
	f.run(f.root, f.bin, "apply", "-auto-approve")
	f.commit(nil) // the lock file
	return f, p
}

// bindings returns the ID and the provider of every object of the test
// provider in a state, as the state has them: that of the instance, and that
// of the resource.
func bindings(t *testing.T, data []byte) string {
	t.Helper()
	var st struct {
		Resources []struct {
			Module, Type, Name, Provider string
			Instances                    []struct {
				IndexKey   any `json:"index_key"`
				Provider   string
				Attributes struct{ ID string }
			}
		}
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range st.Resources {
		for _, i := range r.Instances {
			if r.Type == "stub_object" {
				out = append(out, fmt.Sprintf("%s %s[%v] %s: %s / %s", r.Module, r.Name, i.IndexKey, i.Attributes.ID, r.Provider, i.Provider))
			}
		}
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

// asTheEngine requires that the shared state names what the engine by itself
// would have written, and that something of it is new.
func (f *applyFixture) asTheEngine(before, own string) {
	f.t.Helper()
	if got := bindings(f.t, []byte(f.raw())); got != own || got == before {
		f.t.Errorf("the state has\n%s\nthe engine alone writes\n%s\nbefore it was\n%s", got, own, before)
	}
}

// A change of the provider alone, in each place where one is chosen.
func TestAnotherProvider(t *testing.T) {
	inM := pluginTF + stubObject("in", "")
	for _, tt := range []struct {
		name         string
		files, other map[string]string
		addresses    []string
	}{
		{"a resource", map[string]string{"p.tf": stubObject("p", inUS) + stubObject("q", "")}, map[string]string{"p.tf": stubObject("p", inEU) + stubObject("q", "")}, []string{"stub_object.p"}},
		{"each instance", map[string]string{"p.tf": fmt.Sprintf(stubY, inUS)}, map[string]string{"p.tf": fmt.Sprintf(stubY, inEU)}, []string{`stub_object.y["a"]`, `stub_object.y["b"]`}},
		{"a module call", map[string]string{"p.tf": moduleM(""), "m/m.tf": inM + "module \"n\" { source = \"./n\" }\n", "m/n/n.tf": pluginTF + stubObject("deep", "")},
			map[string]string{"p.tf": moduleM("  providers = { stub = stub.eu }\n")}, []string{"module.m.module.n.stub_object.deep", "module.m.stub_object.in"}},
		{"a change of the whole state", map[string]string{"p.tf": stubObject("p", inUS)}, map[string]string{"p.tf": stubObject("p", inEU), "a_stub.tf": stubEU}, []string{"stub_object.p"}},
		{"with a move", map[string]string{"p.tf": stubObject("p", inUS)},
			map[string]string{"p.tf": strings.Replace(stubObject("p", inEU), `"stub_object" "p"`, `"stub_object" "q"`, 1) + "moved {\n  from = stub_object.p\n  to   = stub_object.q\n}\n"}, []string{"stub_object.q"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, _ := newAliasFixture(t, tt.files)
			f.branch("other", tt.other)
			before, own := bindings(t, []byte(f.raw())), bindings(t, f.engineOwn("other"))
			plan := must(Plan(ctx, f.options("other").PlanOptions))
			if md := plan.Markdown(); strings.Contains(md, "No changes to apply") || !strings.Contains(md, "No resource is created, changed, or destroyed.") {
				t.Errorf("the comment of the plan:\n%s", md)
			}
			rep := f.ok(f.apply(f.options("other")))
			f.asTheEngine(before, own)
			if len(rep.Findings) != 0 {
				t.Errorf("%+v", rep.Findings)
			}
			// They are held, one by one.
			if got := writtenAddresses(f.tx(rep.Transaction.ID)); !slices.Equal(got, tt.addresses) {
				t.Errorf("holds %q, want %q", got, tt.addresses)
			}
		})
	}
}

// The resource is removed when only the new block is left.
func TestRemovalAfterAnotherProvider(t *testing.T) {
	f, p := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
	f.branch("other", map[string]string{"p.tf": stubObject("p", inEU)})
	f.appliedAndLanded("other")
	f.commit(map[string]string{"a_stub.tf": stubEU})
	f.branch("removes", map[string]string{"p.tf": ""})
	f.ok(f.apply(f.options("removes")), "delete stub_object.p")
	if f.hasP() || len(p.objects("p")) != 0 {
		t.Error("the object was not destroyed")
	}
}

// The new provider does not find the object. The engine alone would create
// it there, and so the plan says.
func TestAnotherProviderThatLacksTheObject(t *testing.T) {
	f, p := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
	p.will("eu", "empty")
	f.branch("other", map[string]string{"p.tf": stubObject("p", inEU)})
	rep := f.ok(f.apply(f.options("other")), "create stub_object.p")
	fd := finding(rep, "DRIFT_IN_RANGE")
	if len(rep.Findings) != 1 || fd.Blocking || !slices.Equal(fd.Addresses, []string{"stub_object.p"}) || !strings.Contains(fd.Message, "another provider configuration") || strings.Contains(fd.Message, "stub") {
		t.Errorf("%+v", rep.Findings)
	}
	if rep.Writes[0].Origin != "diff" {
		t.Errorf("the write is not put down to the change: %+v", rep.Writes)
	}
	if got := bindings(t, []byte(f.raw())); len(p.objects("p")) != 2 || !strings.Contains(got, ".eu") {
		t.Errorf("objects %v, state %s", p.objects("p"), got)
	}
}

// The new provider finds the object with another value. The write is of this
// change, although every value of it is known and the base would plan it alike.
func TestAnotherProviderThatReadsAnotherValue(t *testing.T) {
	f, p := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
	p.will("eu", "named")
	f.branch("other", map[string]string{"p.tf": stubObject("p", inEU)})
	rep := must(Plan(ctx, f.options("other").PlanOptions))
	if len(rep.Writes) != 1 || rep.Writes[0].Action != "update" || rep.Writes[0].Origin != "diff" || !slices.Equal(rep.Writes[0].ChangedPaths, []string{"name"}) {
		t.Errorf("%+v", rep.Writes)
	}
}

// The new provider finds another object, and nothing of it is to be changed.
// What the state has of the object goes with the name of the provider.
func TestAnotherProviderWithAnotherObject(t *testing.T) {
	f, p := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
	p.will("eu", "other")
	f.branch("other", map[string]string{"p.tf": stubObject("p", inEU)})
	before, own := bindings(t, []byte(f.raw())), bindings(t, f.engineOwn("other"))
	rep := f.ok(f.apply(f.options("other")))
	if f.asTheEngine(before, own); !strings.Contains(own, "-other") || finding(rep, "DRIFT_IN_RANGE").Code == "" {
		t.Errorf("%s\n%+v", own, rep.Findings)
	}
}

// What the base branch does differently from the state already is not of the
// change.
func TestAnotherProviderOfTheBase(t *testing.T) {
	f, _ := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
	f.commit(map[string]string{"p.tf": stubObject("p", inEU)})
	before := bindings(t, []byte(f.raw()))
	f.branch("d2", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d2" }`})
	rep := f.ok(f.apply(f.options("d2")), "update terraform_data.d")
	if got := bindings(t, []byte(f.raw())); got != before || slices.ContainsFunc(rep.Footprint, func(k report.Key) bool { return strings.Contains(k.Key, "stub_object") }) {
		t.Errorf("%s, want %s; %+v", got, before, rep.Footprint)
	}
}

// Which other changes wait for a change of the provider.
func TestAnotherProviderBlocks(t *testing.T) {
	keys := func(k string) string {
		return strings.Replace(fmt.Sprintf(stubY, inUS), `["a", "b"]`, k, 1)
	}
	plain := pluginTF + stubObject("in", "")
	resource := map[string]string{"p.tf": fmt.Sprintf(stubY, inUS)}
	module := map[string]string{"p.tf": moduleM(""), "m/m.tf": plain}
	intoEU := map[string]string{"p.tf": moduleM("  providers = { stub = stub.eu }\n")}
	for _, tt := range []struct {
		name          string
		files, a, b   map[string]string
		reversedFirst bool // b is applied first
	}{
		{"an instance added through a local", resource, map[string]string{"p.tf": fmt.Sprintf(stubY, inEU)}, map[string]string{"p.tf": keys(`["a", "b", "c"]`)}, false},
		{"two aliases of a resource", resource, map[string]string{"p.tf": fmt.Sprintf(stubY, inEU)}, map[string]string{"p.tf": fmt.Sprintf(stubY, "")}, false},
		{"two aliases of a module", module, intoEU, map[string]string{"p.tf": moduleM("  providers = { stub = stub.us }\n")}, false},
		{"an instance changed in the module", module, intoEU, map[string]string{"m/m.tf": pluginTF + strings.Replace(stubObject("in", ""), `= "in"`, `= "in2"`, 1)}, false},
		{"a resource added to the module", module, intoEU, map[string]string{"m/z.tf": stubObject("z", "")}, false},
		{"a resource added to the module before", module, intoEU, map[string]string{"m/z.tf": stubObject("z", "")}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, _ := newAliasFixture(t, tt.files)
			f.branch("a2", tt.a)
			f.branch("b2", tt.b)
			first, second := "a2", "b2"
			if tt.reversedFirst {
				first, second = second, first
			}
			if rep := f.apply(f.options(first)); rep.Result != report.OK || slices.ContainsFunc(rep.Footprint, func(k report.Key) bool { return k.Key == "*" }) {
				t.Fatalf("%+v %+v", rep, rep.Findings)
			}
			state := f.raw()
			if rep := f.apply(f.options(second)); rep.Result != report.Blocked || f.raw() != state {
				t.Errorf("the second is not told to wait: %+v %+v", rep, rep.Findings)
			}
		})
	}
	t.Run("a change elsewhere", func(t *testing.T) {
		f, _ := newAliasFixture(t, module)
		f.branch("a2", intoEU)
		f.ok(f.apply(f.options("a2")))
		f.ok(f.apply(f.options("d")), "update terraform_data.d")
	})
	t.Run("the repair of the state", func(t *testing.T) {
		f, p := newAliasFixture(t, module)
		f.branch("a2", intoEU)
		f.ok(f.apply(f.options("a2")))
		state := bindings(t, []byte(f.raw()))
		p.will("here", "other")
		rep := f.reconcile(ReconcileOptions{Engine: f.bin})
		if got := bindings(t, []byte(f.raw())); codes(rep) != "NOT_SETTLED module.m.stub_object.in" || got != state {
			t.Errorf("%+v; %s, want %s", rep.Findings, got, state)
		}
	})
}

// The process dies when the engine has ended.
func TestRecoverOfAnotherProvider(t *testing.T) {
	for name, tt := range map[string]struct{ files, other map[string]string }{
		"a resource":                  {map[string]string{"p.tf": stubObject("p", inUS)}, map[string]string{"p.tf": stubObject("p", inEU)}},
		"a module call":               {map[string]string{"p.tf": moduleM(""), "m/m.tf": pluginTF + stubObject("in", "")}, map[string]string{"p.tf": moduleM("  providers = { stub = stub.eu }\n")}},
		"a change of the whole state": {map[string]string{"p.tf": stubObject("p", inUS)}, map[string]string{"p.tf": stubObject("p", inEU), "a_stub.tf": stubEU}},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newAliasFixture(t, tt.files)
			f.branch("other", tt.other)
			before, own := bindings(t, []byte(f.raw())), bindings(t, f.engineOwn("other"))
			id := f.dies(f.options("other"))
			if got := bindings(t, []byte(f.raw())); got != before {
				t.Fatalf("it was committed: %s", got)
			}
			rep, err := f.recover(id, 24*time.Hour)
			if err != nil || rep.Result != report.OK || f.status(id) != registry.Committed {
				t.Fatalf("%v: %+v %+v", err, rep, rep.Findings)
			}
			f.asTheEngine(before, own)
		})
	}
}

// With writes, a rollback brings the old name back. Without any there is no
// record to roll back by.
func TestRollbackOfAnotherProvider(t *testing.T) {
	f, _ := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
	f.branch("both", map[string]string{"p.tf": stubObject("p", inEU), "d.tf": `resource "terraform_data" "d" { input = "d9" }`})
	before := bindings(t, []byte(f.raw()))
	id := f.ok(f.apply(f.options("both")), "update terraform_data.d").Transaction.ID
	if got := bindings(t, []byte(f.raw())); got == before {
		t.Fatal("nothing to bring back")
	}
	if rep := f.rollback(f.rollbackOptions(id)); rep.Result != report.OK || f.status(rep.Transaction.ID) != registry.Committed {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	} else {
		f.land(LandOptions{TxID: rep.Transaction.ID, Unmerged: true, SkipOutputs: true})
	}
	if got := bindings(t, []byte(f.raw())); got != before {
		t.Errorf("%s, want %s", got, before)
	}
	f.branch("alone", map[string]string{"p.tf": stubObject("p", inEU)})
	id = f.ok(f.apply(f.options("alone"))).Transaction.ID
	if rep := f.rollback(f.rollbackOptions(id)); rep.Result != report.Unsupported || finding(rep, "UNSUPPORTED").Code == "" {
		t.Errorf("%+v %+v", rep, rep.Findings)
	}
}

// The apply fails at another resource, and the pull request is merged before
// the retry: base and head are the same then.
func TestRetryOfAnotherProviderAfterTheMerge(t *testing.T) {
	f, p := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS), "q.tf": stubObject("q", "")})
	// p waits for q, which fails: the engine ends without p.
	f.branch("both", map[string]string{"q.tf": strings.Replace(stubObject("q", ""), `= "q"`, `= "q2"`, 1), "p.tf": stubObject("p", inEU+"  depends_on = [stub_object.q]\n")})
	p.will("q2", "fails")
	rep := f.apply(f.options("both"))
	if rep.Result != report.NeedsAttention || f.status(rep.Transaction.ID) != registry.Partial {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	p.wont("q2", "fails")
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "both")
	again := f.ok(f.apply(f.options("both")), "update stub_object.q")
	if got := bindings(t, []byte(f.raw())); again.Transaction.ID != rep.Transaction.ID || !strings.Contains(got, ".eu") {
		t.Errorf("%s", got)
	}
}

// The backend refuses the state of an apply without writes.
func TestKeptStateOfAnotherProvider(t *testing.T) {
	f, _ := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
	f.branch("other", map[string]string{"p.tf": stubObject("p", inEU)})
	before, own := bindings(t, []byte(f.raw())), bindings(t, f.engineOwn("other"))
	dir := t.TempDir()
	opt, down := f.keeping("other", dir)
	rep := f.apply(opt)
	file := keptFile(t, rep, dir)
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	id := rep.Transaction.ID
	if rep, _, err := f.recoverKept(id, file); err != nil || rep.Result != report.OK || f.status(id) != registry.Committed {
		t.Fatalf("%v: %+v %+v", err, rep, rep.Findings)
	}
	f.asTheEngine(before, own)
}

// Someone gives the resource a third provider while the engine runs.
func TestForeignNameOfAProvider(t *testing.T) {
	f, _ := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
	f.branch("other", map[string]string{"p.tf": stubObject("p", inEU)})
	opt := f.options("other")
	opt.died = func() {
		text := strings.Replace(f.raw(), `\"].us"`, `\"].third"`, 1)
		if err := os.WriteFile(filepath.Join(f.root, "terraform.tfstate"), []byte(text), 0o600); err != nil {
			t.Error(err)
		}
	}
	rep := f.apply(opt)
	if fd := finding(rep, "FOREIGN_WRITE"); !slices.Equal(fd.Addresses, []string{"stub_object.p"}) || f.status(rep.Transaction.ID) != registry.Quarantined || !strings.Contains(f.raw(), ".third") {
		t.Errorf("%+v %+v", rep, rep.Findings)
	}
}

// OpenTofu names a provider with for_each at each instance, with its key.
func TestAnotherProviderWithForEach(t *testing.T) {
	all := "provider \"stub\" {\n  alias    = \"all\"\n  for_each = toset([\"a\", \"b\"])\n  region   = each.key\n}\n"
	start := func(t *testing.T, provider string) *applyFixture {
		t.Helper()
		f, _ := newProviderFixture(t)
		dir, err := engine.Open(ctx, f.bin, f.root)
		if err != nil {
			t.Fatal(err)
		}
		if v := dir.Version.Segments(); v[0] == 1 && v[1] < 9 || dir.Kind != engine.OpenTofu {
			t.Skip("needs OpenTofu 1.9 or newer")
		}
		f.commit(map[string]string{"versions.tf": pluginTF, "a_stub.tf": stubRegion + all, "k.tf": "locals { k = \"a\" }\n", "p.tf": fmt.Sprintf(stubY, provider)})
		f.run(f.root, f.bin, "init")
		f.run(f.root, f.bin, "apply", "-auto-approve")
		f.commit(nil)
		return f
	}
	y := func(provider, name string) map[string]string {
		return map[string]string{"p.tf": strings.Replace(fmt.Sprintf(stubY, provider), "each.key\n", name+"\n", 1)}
	}
	const each = "  provider = stub.all[each.key]\n"
	for _, tt := range []struct {
		name, provider string
		files          map[string]string
		writes         []string
	}{
		{"to it", "", y(each, "each.key"), nil},
		{"to it, with one instance written", "", y(each, `each.key == "a" ? "a2" : each.key`), []string{`update stub_object.y["a"]`}},
		{"from it", each, y("", "each.key"), nil},
		{"another instance of it", each, y("  provider = stub.all[\"a\"]\n", "each.key"), nil},
		{"another instance through a local", "  provider = stub.all[local.k]\n", map[string]string{"k.tf": "locals { k = \"b\" }\n"}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := start(t, tt.provider)
			f.branch("other", tt.files)
			before, own := bindings(t, []byte(f.raw())), bindings(t, f.engineOwn("other"))
			f.ok(f.apply(f.options("other")), tt.writes...)
			f.asTheEngine(before, own)
		})
	}
	t.Run("and one instance is removed", func(t *testing.T) {
		f := start(t, "")
		f.branch("other", y(each, `each.key == "a" ? "a2" : each.key`))
		f.appliedAndLanded("other")
		gone := y(each, `each.key == "a" ? "a2" : each.key`)
		gone["p.tf"] = strings.Replace(gone["p.tf"], `["a", "b"]`, `["a"]`, 1)
		f.branch("removes", gone)
		f.ok(f.apply(f.options("removes")), `delete stub_object.y["b"]`)
	})
}

// The base branch got the other provider and another name without an apply. A
// repair writes both, and its approval is of both.
func TestRepairWithAnotherProvider(t *testing.T) {
	f, _ := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
	digest := func(provider string) string {
		f.commit(map[string]string{"p.tf": strings.Replace(stubObject("p", provider), `= "p"`, `= "p2"`, 1)})
		rep := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true})
		if rep.Result != report.Blocked || rep.Transaction == nil || len(rep.Writes) != 1 {
			t.Fatalf("%+v %+v", rep, rep.Findings)
		}
		return rep.Transaction.PlanDigest
	}
	same, other := digest(inUS), digest(inEU)
	if same == other {
		t.Error("the approval does not tell the providers apart")
	}
	rep := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true, Digest: other})
	if got := bindings(t, []byte(f.raw())); rep.Result != report.OK || !strings.Contains(got, ".eu") {
		t.Errorf("%+v %+v; %s", rep, rep.Findings, got)
	}
}

// The digest has the names where no tree says them, and only then.
func TestDigestOfAnotherProvider(t *testing.T) {
	key := []byte("k")
	a, b := rebinding{"s.p", "one", "two"}, rebinding{"s.p", "one", "three"}
	none, with, other := planDigest(key, nil, bound{}), planDigest(key, nil, bound{rebound: []rebinding{a}}), planDigest(key, nil, bound{rebound: []rebinding{b}})
	if none == with || with == other || none != planDigest(key, nil, bound{rebound: []rebinding{}}) {
		t.Errorf("%s %s %s", none, with, other)
	}
}

func TestSameProvider(t *testing.T) {
	f := func(s, a, m string) state.Provider { return state.Provider{Source: s, Alias: a, Module: m} }
	for _, tt := range []struct {
		from, to state.Provider
		want     bool
	}{
		{f("s", "", ""), f("s", "", ""), true},
		{f("s", "", ""), f("s", "", "module.a.module.b"), true},
		{f("s", "", "module.a"), f("s", "", "module.a.module.b"), true},
		{f("s", "", "module.a"), f("s", "", "module.ab"), false},
		{f("s", "", "module.a"), f("s", "", ""), false},
		{f("s", "eu", ""), f("s", "", "module.a"), false},
		{f("s", "", ""), f("s", "eu", ""), false},
		{f("s", "", ""), f("t", "", ""), false},
	} {
		if got := sameProvider(tt.from, tt.to, &tfjson.Plan{Config: &tfjson.Config{}}, false); got != tt.want {
			t.Errorf("%s and %s: %t", tt.from, tt.to, got)
		}
	}
	for address, want := range map[string]bool{"module.m": true, `module.m["a"].module.n`: true, "module.m.t.x": false, "t.x": false, `module.t["module.x"].t.x[0]`: false} {
		if isModule(address) != want {
			t.Errorf("%s: %t", address, !want)
		}
	}
	tx := registry.Tx{Claims: []footprint.Claim{{Key: footprint.Addr("module.m"), Mode: footprint.Write}, {Key: footprint.Addr("module.m.t.x"), Mode: footprint.Write}}}
	if got := writtenAddresses(tx); !slices.Equal(got, []string{"module.m.t.x"}) {
		t.Errorf("%q", got)
	}
}
