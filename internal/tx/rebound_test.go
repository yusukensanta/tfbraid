//go:build unix

package tx

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/discover"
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
	// A module in between does not name the provider, and one file is in JSON.
	silent := func(json string) map[string]string {
		return map[string]string{"p.tf": moduleM("  providers = { stub = stub.us }\n"), "m/m.tf": pluginTF + "module \"n\" { source = \"./n\" }\n",
			"m/n/n.tf": "module \"o\" { source = \"./o\" }\n", "m/n/o/o.tf": pluginTF + stubObject("deep", ""), json: `{"locals": {"j": 1}}`}
	}
	inJSON := func(alias string) map[string]string {
		files := silent("m/j.tf.json")
		delete(files, "p.tf")
		files["p.tf.json"] = `{"module": {"m": {"source": "./m", "providers": {"stub": "stub.` + alias + `"}}}}`
		return files
	}
	for _, tt := range []struct {
		name         string
		files, other map[string]string
		addresses    []string
	}{
		{"a resource", map[string]string{"p.tf": stubObject("p", inUS) + stubObject("q", "")}, map[string]string{"p.tf": stubObject("p", inEU) + stubObject("q", "")}, []string{"stub_object.p"}},
		{"each instance", map[string]string{"p.tf": fmt.Sprintf(stubY, inUS)}, map[string]string{"p.tf": fmt.Sprintf(stubY, inEU)}, []string{`stub_object.y["a"]`, `stub_object.y["b"]`}},
		{"a module call", map[string]string{"p.tf": moduleM(""), "m/m.tf": inM + "module \"n\" { source = \"./n\" }\n", "m/n/n.tf": pluginTF + stubObject("deep", "")},
			map[string]string{"p.tf": moduleM("  providers = { stub = stub.eu }\n")}, []string{"module.m.module.n.stub_object.deep", "module.m.stub_object.in"}},
		{"a call above silent modules", map[string]string{"p.tf": moduleM("  providers = { stub = stub.us }\n"), "m/m.tf": pluginTF + "module \"n\" { source = \"./n\" }\n",
			"m/n/n.tf": "module \"o\" { source = \"./o\" }\n", "m/n/o/o.tf": pluginTF + stubObject("deep", "")},
			map[string]string{"p.tf": moduleM("  providers = { stub = stub.eu }\n")}, []string{"module.m.module.n.module.o.stub_object.deep"}},
		{"in an override file", map[string]string{"p.tf": stubObject("p", ""), "a_override.tf": stubObject("p", inUS)}, map[string]string{"a_override.tf": stubObject("p", inEU)}, []string{"stub_object.p"}},
		{"JSON in the root", silent("j.tf.json"), map[string]string{"p.tf": moduleM("  providers = { stub = stub.eu }\n")}, []string{"module.m.module.n.module.o.stub_object.deep"}},
		{"JSON in the called module", silent("m/j.tf.json"), map[string]string{"p.tf": moduleM("  providers = { stub = stub.eu }\n")}, []string{"module.m.module.n.module.o.stub_object.deep"}},
		{"in a JSON file", inJSON("us"), map[string]string{"p.tf.json": inJSON("eu")["p.tf.json"]}, []string{"module.m.module.n.module.o.stub_object.deep"}},
		{"JSON beside the resource", silent("m/n/o/j.tf.json"), map[string]string{"p.tf": moduleM("  providers = { stub = stub.eu }\n")}, []string{"module.m.module.n.module.o.stub_object.deep"}},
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
	// The module has a key for each of local.k, and calls another one.
	keyed := func(k string) map[string]string {
		return map[string]string{"k.tf": "locals { k = " + k + " }\n", "p.tf": moduleM("  for_each = toset(local.k)\n  providers = { stub = stub.us, stub.eu = stub.eu }\n")}
	}
	inner := func(provider, call string) string {
		return "terraform {\n  required_providers {\n    stub = {\n      source                = \"example.invalid/test/stub\"\n      configuration_aliases = [stub.eu]\n    }\n  }\n}\n" +
			stubObject("in", provider) + "module \"n\" {\n  source = \"./n\"\n" + call + "}\n"
	}
	keyedM := keyed(`["a"]`)
	keyedM["m/m.tf"], keyedM["m/n/n.tf"] = inner("", ""), pluginTF+stubObject("deep", "")
	none := keyed(`[]`)
	none["m/m.tf"], none["m/n/n.tf"] = keyedM["m/m.tf"], keyedM["m/n/n.tf"]
	reads := func(rest string) map[string]string {
		return map[string]string{"r.tf": "resource \"terraform_data\" \"r\" { input = " + rest + " }\n"}
	}
	overridden := map[string]string{"p.tf": moduleM("  v = \"v1\"\n"), "a_override.tf": "module \"m\" { v = \"w1\" }\n",
		"m/m.tf": "variable \"v\" {}\nresource \"terraform_data\" \"x\" { input = var.v }\n"}
	object := map[string]string{"p.tf": stubObject("p", inUS)}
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
		{"a key of the module above a call", keyedM, map[string]string{"m/m.tf": inner("", "  providers = { stub = stub.eu }\n")}, keyed(`["a", "b"]`), false},
		{"a key of the module around a resource", keyedM, map[string]string{"m/m.tf": inner(inEU, "")}, keyed(`["a", "b"]`), false},
		{"the first key of the module above a call", none, map[string]string{"m/m.tf": inner("", "  providers = { stub = stub.eu }\n")}, keyed(`["b"]`), false},
		{"the first key of the module around a resource", none, map[string]string{"m/m.tf": inner(inEU, "")}, keyed(`["b"]`), false},
		{"a reader of the ID, where a value changes too", object, map[string]string{"p.tf": strings.Replace(stubObject("p", inEU), `= "p"`, `= "p2"`, 1)}, reads("stub_object.p.id"), true},
		{"what an override file replaces, and the file goes", overridden, map[string]string{"a_override.tf": ""}, map[string]string{"p.tf": moduleM("  v = \"zz\"\n")}, false},
		{"what an override file replaces, before the file goes", overridden, map[string]string{"a_override.tf": ""}, map[string]string{"p.tf": moduleM("  v = \"zz\"\n")}, true},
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

// A rollback brings the old name back.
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
	t.Run("the alias gets for_each", func(t *testing.T) {
		f := start(t, "")
		one := "provider \"stub\" {\n  alias  = \"one\"\n  region = \"us\"\n}\n"
		f.commit(map[string]string{"a_stub.tf": stubRegion + one, "p.tf": stubObject("p", "  provider = stub.one\n")})
		f.run(f.root, f.bin, "apply", "-auto-approve")
		f.branch("other", map[string]string{"a_stub.tf": stubRegion + strings.Replace(all, `"all"`, `"one"`, 1), "p.tf": stubObject("p", "  provider = stub.one[\"a\"]\n")})
		before, own := bindings(t, []byte(f.raw())), bindings(t, f.engineOwn("other"))
		f.ok(f.apply(f.options("other")))
		f.asTheEngine(before, own)
	})
	// The attempt that failed chose another instance, and the change does not
	// want it any more: base and head agree, and the alias is the same.
	t.Run("an instance that an earlier attempt chose", func(t *testing.T) {
		f := start(t, "  provider = stub.all[\"a\"]\n")
		p := plugin{t, filepath.Dir(os.Getenv("TF_CLI_CONFIG_FILE"))}
		q := func(name string) string { return strings.Replace(stubObject("q", ""), `= "q"`, `= "`+name+`"`, 1) }
		f.commit(map[string]string{"q.tf": q("q")})
		f.run(f.root, f.bin, "apply", "-auto-approve")
		both := y("  provider = stub.all[\"b\"]\n", "each.key")
		both["q.tf"] = q("q2")
		f.branch("both", both)
		p.will("q2", "fails")
		before := bindings(t, []byte(f.raw()))
		if rep := f.apply(f.options("both")); f.status(rep.Transaction.ID) != registry.Partial || bindings(t, []byte(f.raw())) == before {
			t.Fatalf("%+v %s", rep, f.raw())
		}
		p.wont("q2", "fails")
		f.run(f.repo, "git", "checkout", "-q", "both")
		f.commit(y("  provider = stub.all[\"a\"]\n", "each.key"))
		f.run(f.repo, "git", "checkout", "-q", "main")
		f.ok(f.apply(f.options("both")), "update stub_object.q")
		if got := bindings(t, []byte(f.raw())); got != before {
			t.Errorf("%s, want %s", got, before)
		}
	})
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

// An approval is of the object that the new provider found.
func TestApprovalIsOfTheObjectThatWasRead(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"targets":     {"p.tf": stubObject("p", inEU)},
		"whole state": {"p.tf": stubObject("p", inEU), "a_stub.tf": stubRegion + stubEU},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
			f.branch("other", files)
			approved := must(Plan(ctx, f.options("other").PlanOptions))
			opt := f.options("other")
			opt.AutoApprove, opt.Digest, opt.Head = false, approved.Transaction.PlanDigest, approved.HeadSHA
			before := f.raw()
			p.will("eu", "other")
			if rep := f.apply(opt); rep.Result != report.Blocked || finding(rep, "PLAN_CHANGED").Code == "" || f.raw() != before {
				t.Errorf("another object was committed on the approval: %+v %+v", rep, rep.Findings)
			}
			again := must(Plan(ctx, f.options("other").PlanOptions))
			if opt.Digest = again.Transaction.PlanDigest; opt.Digest == approved.Transaction.PlanDigest {
				t.Fatal("one digest for two objects")
			}
			if f.ok(f.apply(opt)); !strings.Contains(bindings(t, []byte(f.raw())), "-other") {
				t.Errorf("%s", f.raw())
			}
		})
	}
}

// The pull request is closed without a merge: a rollback gives the resource
// its provider back, also without a write.
func TestRollbackOfAnotherProviderAlone(t *testing.T) {
	for name, block := range map[string]string{"the block was there": stubRegion + stubEU + stubUS, "the change brought the block": stubRegion + stubUS} {
		t.Run(name, func(t *testing.T) {
			f, p := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS), "a_stub.tf": block})
			f.branch("other", map[string]string{"p.tf": stubObject("p", inEU), "a_stub.tf": stubRegion + stubEU + stubUS})
			before := bindings(t, []byte(f.raw()))
			id := f.ok(f.apply(f.options("other"))).Transaction.ID
			rep := f.rollback(f.rollbackOptions(id))
			if got := bindings(t, []byte(f.raw())); rep.Result != report.OK || f.status(rep.Transaction.ID) != registry.Committed || got != before {
				t.Fatalf("%+v %+v; %s", rep, rep.Findings, got)
			}
			f.land(LandOptions{TxID: rep.Transaction.ID, Unmerged: true, SkipOutputs: true})
			f.branch("removes", map[string]string{"p.tf": ""})
			if f.ok(f.apply(f.options("removes")), "delete stub_object.p"); len(p.objects("p")) != 0 {
				t.Error("the object was not destroyed")
			}
		})
	}
}

// What a later change planned from what this one read is in the way of its
// rollback, although this one wrote nothing.
func TestRollbackOfAnotherProviderThatWasReadSince(t *testing.T) {
	f, _ := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
	f.branch("other", map[string]string{"p.tf": stubObject("p", inEU)})
	id := f.appliedAndLanded("other")
	f.branch("reads", map[string]string{"r.tf": "resource \"terraform_data\" \"r\" { input = stub_object.p.id }\n"})
	later := f.appliedAndLanded("reads")
	rep := f.rollback(f.rollbackOptions(id))
	if fd := finding(rep, "DEPENDENT_TX"); rep.Result != report.Blocked || len(fd.ConflictsWith) != 1 || fd.ConflictsWith[0].Tx != later {
		t.Errorf("%+v %+v", rep, rep.Findings)
	}
}

// The attempt that failed gave the resource another provider, and the change
// does not want it any more.
func TestRetryWithoutTheOtherProvider(t *testing.T) {
	f, p := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS), "q.tf": stubObject("q", "")})
	q2 := strings.Replace(stubObject("q", ""), `= "q"`, `= "q2"`, 1)
	f.branch("both", map[string]string{"q.tf": q2, "p.tf": stubObject("p", inEU)})
	p.will("q2", "fails")
	before := bindings(t, []byte(f.raw()))
	id := f.apply(f.options("both")).Transaction.ID
	if got := bindings(t, []byte(f.raw())); f.status(id) != registry.Partial || got == before {
		t.Fatalf("%s: %s", f.status(id), got)
	}
	p.wont("q2", "fails")
	f.run(f.repo, "git", "checkout", "-q", "both")
	f.commit(map[string]string{"p.tf": stubObject("p", inUS)})
	f.run(f.repo, "git", "checkout", "-q", "main")
	if rep := f.ok(f.apply(f.options("both")), "update stub_object.q"); rep.Transaction.ID != id {
		t.Errorf("%+v", rep)
	}
	if got := bindings(t, []byte(f.raw())); got != before {
		t.Errorf("%s, want %s", got, before)
	}
}

// Undoing a creation through another provider brings no old object back.
func TestRollbackWhereAnotherProviderCreated(t *testing.T) {
	f, p := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
	p.will("eu", "empty")
	f.branch("other", map[string]string{"p.tf": stubObject("p", inEU)})
	rep := f.ok(f.apply(f.options("other")), "create stub_object.p")
	if rep.Writes[0].RollbackClass != "lossy" {
		t.Errorf("%+v", rep.Writes)
	}
	back := f.rollback(f.rollbackOptions(rep.Transaction.ID))
	if fd := finding(back, "NOT_REVERSIBLE"); back.Result != report.Blocked || !strings.Contains(fd.Message, "the object of before is in no state") {
		t.Errorf("%+v %+v", back, back.Findings)
	}
}

// The change drops an instance as well, and the new provider has none of the
// objects: the dropped one is not destroyed, and the plan names it.
func TestAnotherProviderThatLacksADroppedInstance(t *testing.T) {
	f, p := newAliasFixture(t, map[string]string{"p.tf": fmt.Sprintf(stubY, inUS)})
	p.will("eu", "empty")
	f.branch("other", map[string]string{"p.tf": strings.Replace(fmt.Sprintf(stubY, inEU), `["a", "b"]`, `["a"]`, 1)})
	rep := f.ok(f.apply(f.options("other")), `create stub_object.y["a"]`)
	var named []string
	for _, fd := range rep.Findings {
		if strings.Contains(fd.Message, "nothing destroys them") {
			named = append(named, fd.Addresses...)
		}
	}
	if !slices.Equal(named, []string{`stub_object.y["b"]`}) || len(p.objects("b")) != 1 {
		t.Errorf("%+v", rep.Findings)
	}
	if md := rep.Markdown(); !strings.Contains(md, "2 resources can get another provider configuration") {
		t.Errorf("%s", md)
	}
}

// What does not count as another provider.
func TestNoOtherProvider(t *testing.T) {
	quiet := func(t *testing.T, f *applyFixture, rep report.Report) {
		t.Helper()
		if slices.ContainsFunc(rep.Footprint, func(k report.Key) bool { return strings.HasSuffix(k.Reason, footprint.Rebound) }) {
			t.Errorf("%+v", rep.Footprint)
		}
	}
	const move = "moved {\n  from = stub_object.p\n  to   = stub_object.q\n}\n"
	q := strings.Replace(stubObject("p", inEU), `"stub_object" "p"`, `"stub_object" "q"`, 1) + move
	t.Run("the state has it already", func(t *testing.T) {
		f, _ := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
		f.branch("other", map[string]string{"p.tf": stubObject("p", inEU)})
		f.ok(f.apply(f.options("other")))
		opt := f.options("other").PlanOptions
		opt.Coordinator = nil
		quiet(t, f, must(Plan(ctx, opt)))
	})
	t.Run("the base moves the resource and has it already", func(t *testing.T) {
		f, _ := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
		f.commit(map[string]string{"p.tf": q})
		f.branch("d2", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d2" }`})
		quiet(t, f, must(Plan(ctx, f.options("d2").PlanOptions)))
	})
	t.Run("a move into a module that inherits it, without settings", func(t *testing.T) {
		f, _ := newAliasFixture(t, map[string]string{"p.tf": stubObject("in", ""), "a_stub.tf": "", "m/m.tf": pluginTF})
		f.branch("other", map[string]string{"m/m.tf": pluginTF + stubObject("in", ""), "p.tf": moduleM("") + "moved {\n  from = stub_object.in\n  to   = module.m.stub_object.in\n}\n"})
		quiet(t, f, must(Plan(ctx, f.options("other").PlanOptions)))
	})
	t.Run("all of it in JSON, and an object deleted outside", func(t *testing.T) {
		object := func(input string) string {
			return `{"module": {"m": {"source": "./m"}}, "locals": {"own": "` + input + `"}, "resource": {"terraform_data": {"j": {"input": "${local.own}"}}}}`
		}
		f, p := newAliasFixture(t, map[string]string{"p.tf.json": object("1"), "m/m.tf": pluginTF + "module \"n\" { source = \"./n\" }\n", "m/n/n.tf": stubObject("in", "")})
		f.branch("other", map[string]string{"p.tf.json": object("2")})
		if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("in")[0])); err != nil {
			t.Fatal(err)
		}
		rep := must(Plan(ctx, f.options("other").PlanOptions))
		quiet(t, f, rep)
		for _, w := range rep.Writes {
			if w.Address == "module.m.module.n.stub_object.in" && (w.Origin != "drift" || w.RollbackClass != "reversible") {
				t.Errorf("%+v", w)
			}
		}
		if len(rep.Writes) != 2 {
			t.Errorf("%+v", rep.Writes)
		}
	})
	t.Run("the repair of one instance leaves the other", func(t *testing.T) {
		f, _ := newAliasFixture(t, map[string]string{"p.tf": fmt.Sprintf(stubY, inUS)})
		f.commit(map[string]string{"p.tf": strings.Replace(fmt.Sprintf(stubY, inEU), "each.key\n", "each.key == \"a\" ? \"a2\" : each.key\n", 1)})
		rep := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true})
		if quiet(t, f, rep); len(rep.Writes) != 1 || slices.ContainsFunc(rep.Footprint, func(k report.Key) bool { return k.Key == `addr:stub_object.y["b"]` }) {
			t.Errorf("%+v %+v", rep.Writes, rep.Footprint)
		}
	})
}

// A deposed object is of the provider that the resource has.
func TestAnotherProviderBesideADeposedObject(t *testing.T) {
	object := func(name, provider string) string {
		return strings.Replace(stubObject("p", provider+"  lifecycle {\n    create_before_destroy = true\n    replace_triggered_by  = [terraform_data.t]\n  }\n"), `= "p"`, `= "`+name+`"`, 1) +
			"resource \"terraform_data\" \"t\" { input = \"" + name + "\" }\n"
	}
	f, p := newAliasFixture(t, map[string]string{"p.tf": object("p", inUS)})
	p.will("p", "fails") // to be deleted
	f.commit(map[string]string{"p.tf": object("p2", inUS)})
	cmd := exec.Command(f.bin, "apply", "-auto-approve")
	if cmd.Dir = f.root; cmd.Run() == nil || !strings.Contains(f.raw(), `"deposed"`) {
		t.Fatalf("no deposed object: %s", f.raw())
	}
	f.branch("other", map[string]string{"p.tf": object("p2", inEU)})
	p.wont("p", "fails")
	rep := f.apply(f.options("other"))
	if got := bindings(t, []byte(f.raw())); rep.Result != report.OK || strings.Contains(f.raw(), `"deposed"`) || !strings.Contains(got, ".eu") || len(p.objects("p2")) != 1 || len(p.objects("p")) != 0 {
		t.Errorf("%+v %+v; %s; %v %v", rep, rep.Findings, got, p.objects("p"), p.objects("p2"))
	}
}

// The settings of the provider that a call passes go with the resource, below a
// module that does not name the provider. Those of the default are not its own.
func TestAnotherProviderThatLosesItsSettingsBelowASilentModule(t *testing.T) {
	deep := func(input string) string {
		return pluginTF + "resource \"terraform_data\" \"t\" { input = " + input + " }\n" + stubObject("deep", "  lifecycle { replace_triggered_by = [terraform_data.t] }\n")
	}
	f, p := newAliasFixture(t, map[string]string{"p.tf": moduleM("  providers = { stub = stub.us }\n"), "m/m.tf": pluginTF + "module \"n\" { source = \"./n\" }\n",
		"m/n/n.tf": "module \"o\" { source = \"./o\" }\n", "m/n/o/o.tf": deep("1")})
	const without = stubRegion + stubEU + "provider \"stub\" { alias = \"us\" }\n"
	for name, inner := range map[string]string{"destroyed": pluginTF, "replaced": deep("2")} {
		f.branch(name, map[string]string{"m/n/o/o.tf": inner, "a_stub.tf": without})
		rep := f.apply(f.options(name))
		if fd := finding(rep, "UNSUPPORTED"); rep.Result != report.Unsupported || len(fd.Addresses) != 1 || len(p.objects("deep")) != 1 {
			t.Errorf("%s: %+v %+v", name, rep, rep.Findings)
		}
	}
}

// The provider is given in a way that only the engine's rules find: the change
// takes the object and its settings, and is refused.
func TestAnotherProviderThatLosesItsSettingsInOtherWords(t *testing.T) {
	quoted := strings.Replace(pluginTF, "{ source =", "{ \"source\" =", 1)
	for name, files := range map[string]map[string]string{
		"an override file":          {"p.tf": stubObject("p", ""), "a_override.tf": stubObject("p", inUS)},
		"a quoted key":              {"versions.tf": quoted, "p.tf": stubObject("p", inUS)},
		"the source in an override": {"versions.tf": strings.Replace(pluginTF, "example.invalid/test/stub", "hashicorp/stub", 1), "override.tf": pluginTF, "p.tf": stubObject("p", inUS)},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newAliasFixture(t, files)
			gone := map[string]string{"p.tf": "", "a_stub.tf": stubRegion + stubEU + "provider \"stub\" { alias = \"us\" }\n"}
			if files["a_override.tf"] != "" {
				gone["a_override.tf"] = ""
			}
			f.branch("both", gone)
			if rep := f.apply(f.options("both")); rep.Result != report.Unsupported || len(finding(rep, "UNSUPPORTED").Addresses) != 1 || len(p.objects("p")) != 1 {
				t.Errorf("%+v %+v", rep, rep.Findings)
			}
		})
	}
}

// The old provider does not find the object that the new one gave the state:
// the rollback would create another, and says so before it does.
func TestRollbackThatCreatesAnObject(t *testing.T) {
	f, p := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS)})
	p.will("eu", "other")
	p.will("us", "own")
	f.branch("other", map[string]string{"p.tf": stubObject("p", inEU)})
	id := f.ok(f.apply(f.options("other"))).Transaction.ID
	rep := f.rollback(f.rollbackOptions(id))
	if fd := finding(rep, "NOT_REVERSIBLE"); rep.Result != report.Blocked || !slices.Equal(fd.Addresses, []string{"stub_object.p"}) || len(p.objects("p")) != 1 || f.status(id) != registry.Committed {
		t.Fatalf("%+v %+v; %v", rep, rep.Findings, p.objects("p"))
	}
	opt := f.rollbackOptions(id)
	opt.AcceptLoss = []string{"stub_object.p"}
	rep = f.rollback(opt)
	if rep.Result != report.OK || len(p.objects("p")) != 2 || rep.Rollback.Compared || rep.Rollback.Differing != 1 || !slices.Equal(finding(rep, "NOT_RESTORED").Addresses, []string{"stub_object.p"}) {
		t.Errorf("%+v %+v %+v", rep, rep.Findings, rep.Rollback)
	}
}

// Strict mode changes nothing about it.
func TestAnotherProviderInStrictMode(t *testing.T) {
	f, _ := newAliasFixture(t, map[string]string{"p.tf": stubObject("p", inUS), "q.tf": stubObject("q", "")})
	f.branch("other", map[string]string{"p.tf": stubObject("p", inEU)})
	f.branch("writes", map[string]string{"q.tf": strings.Replace(stubObject("q", ""), `= "q"`, `= "q2"`, 1)})
	before, own := bindings(t, []byte(f.raw())), bindings(t, f.engineOwn("other"))
	opt := f.options("other")
	opt.Strict = true
	id := f.ok(f.apply(opt)).Transaction.ID
	f.asTheEngine(before, own)
	// It wrote no resource of the type, so another write of the type goes on.
	opt = f.options("writes")
	opt.Strict = true
	f.ok(f.apply(opt), "update stub_object.q")
	back := f.rollbackOptions(id)
	back.Strict = true
	if rep := f.rollback(back); rep.Result != report.OK {
		t.Errorf("%+v %+v", rep, rep.Findings)
	}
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

// Either way of finding the provider is enough to refuse a destroy: what the
// plan says, and what the configuration resolves to.
func TestSettingsThatEitherWayMisses(t *testing.T) {
	const source = "example.invalid/test/stub"
	data := []byte(`{"version": 4, "resources": [{"mode": "managed", "type": "stub_object", "name": "p", "provider": "provider[\"` + source + `\"].us", "instances": [{}]}]}`)
	side := func(key, ref string, settings bool) (*tfjson.Plan, discover.Config) {
		us := &tfjson.ProviderConfig{FullName: source, Alias: "us"}
		if settings {
			us.Expressions = map[string]*tfjson.Expression{"region": {}}
		}
		return &tfjson.Plan{
			Config: &tfjson.Config{
				ProviderConfigs: map[string]*tfjson.ProviderConfig{"stub.us": us, "stub.eu": {FullName: source, Alias: "eu", Expressions: map[string]*tfjson.Expression{"region": {}}}},
				RootModule:      &tfjson.ConfigModule{Resources: []*tfjson.ConfigResource{{Mode: tfjson.ManagedResourceMode, Type: "stub_object", Name: "p", ProviderConfigKey: key}}},
			},
			ResourceChanges: []*tfjson.ResourceChange{{Address: "stub_object.p", Mode: tfjson.ManagedResourceMode, Type: "stub_object", Name: "p", ProviderName: source,
				Change: &tfjson.Change{Actions: tfjson.Actions{tfjson.ActionDelete, tfjson.ActionCreate}}}},
		}, discover.Config{"": {
			Symbols: map[string]*discover.Symbol{"stub_object.p": {Provider: ref}}, Required: map[string]string{"stub": source}, Blocks: map[string]bool{"stub.us": false, "stub.eu": false},
		}}
	}
	for _, tt := range []struct {
		name, plan, config string
		want               int
	}{{"both see it", "stub.us", "stub.us", 1}, {"the plan alone", "stub.us", "stub.eu", 1}, {"the configuration alone", "stub.eu", "stub.us", 1}, {"neither", "stub.eu", "stub.eu", 0}} {
		var in discover.Input
		in.Base, in.BaseConfig = side(tt.plan, tt.config, true)
		in.Head, in.HeadConfig = side(tt.plan, tt.config, false)
		if got, err := settingless(in, data, false, nil, nil, []string{"stub_object.p"}); err != nil || len(got) != tt.want {
			t.Errorf("%s: %q, %v", tt.name, got, err)
		}
	}
}

// For recover: which providers may be another one than the state names.
func TestOtherProvider(t *testing.T) {
	const source = "example.invalid/test/stub"
	plan := &tfjson.Plan{Config: &tfjson.Config{
		ProviderConfigs: map[string]*tfjson.ProviderConfig{"stub.all": {FullName: source, Alias: "all"}, "module.m:stub": {FullName: source, ModuleAddress: "module.m"}},
		RootModule: &tfjson.ConfigModule{
			Resources:   []*tfjson.ConfigResource{{Mode: tfjson.ManagedResourceMode, Type: "stub_object", Name: "p", ProviderConfigKey: "stub.all"}},
			ModuleCalls: map[string]*tfjson.ModuleCall{"m": {Module: &tfjson.ConfigModule{Resources: []*tfjson.ConfigResource{{Mode: tfjson.ManagedResourceMode, Type: "stub_object", Name: "p", ProviderConfigKey: "module.m:stub"}}}}},
		},
	}}
	for _, tt := range []struct {
		address string
		made    state.Provider
		want    bool
	}{
		{"stub_object.p", state.Provider{Source: source, Alias: "all"}, false},
		{"stub_object.p", state.Provider{Source: source, Alias: "all", Key: `["a"]`}, true}, // no plan says which
		{"stub_object.p", state.Provider{Source: source, Alias: "us"}, true},
		{"stub_object.p", state.Provider{Source: "example.invalid/test/other", Alias: "all"}, true},
		{"module.m.stub_object.p", state.Provider{Source: source}, true}, // nor from where it is
		{"stub_object.gone", state.Provider{Source: source, Alias: "us"}, false},
	} {
		if got, err := otherProvider(plan, tt.address, tt.made, false); err != nil || got != tt.want {
			t.Errorf("%s of %s: %t, %v", tt.address, tt.made, got, err)
		}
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

func TestAddressesOfModules(t *testing.T) {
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
