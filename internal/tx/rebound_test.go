//go:build unix

package tx

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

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
