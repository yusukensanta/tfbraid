package discover

import (
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

const (
	nestedCalls = `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"},{"Key":"m.n","Dir":"m/n"}]}`
	manifestAt  = ".terraform/modules/modules.json"
)

// Another map of providers at a module call is a change of all that is in the
// module or comes into it, under each instance of the module that has the call.
func TestProvidersOfAModule(t *testing.T) {
	cfg := func(root, inner string) Config {
		return config(t, "main.tf", "module \"m\" {\n source = \"./m\"\n for_each = local.k\n"+root+"\n}\nlocals { k = {} }",
			"m/main.tf", "module \"n\" {\n source = \"./n\"\n"+inner+"\n}", "m/n/main.tf", `resource "t" "x" { input = "x" }`, manifestAt, nestedCalls)
	}
	const eu = "providers = { t = t.eu }"
	for _, tt := range []struct {
		name       string
		head       Config
		here, want []string
	}{
		{"the root calls it", cfg(eu, ""), []string{`module.m["a"].module.n.t.x`}, []string{"w addr:module.m"}},
		{"another argument", cfg("depends_on = [t.y]", ""), []string{`module.m["a"].module.n.t.x`}, nil},
		{"a module calls it", cfg("", eu), []string{`module.m["a"].module.n.t.x`, `module.m["b"].module.n.t.x`}, []string{"w addr:module.m"}},
		{"a module calls it that has nothing yet", cfg("", eu), nil, []string{"w addr:module.m"}},
	} {
		p := plan(noop(tt.here...))
		res, err := Footprint(Input{Base: p, Head: p, BaseConfig: cfg("", ""), HeadConfig: tt.head})
		if err != nil {
			t.Fatal(err)
		}
		got := slices.DeleteFunc(keys(res.Claims), func(k string) bool { return !strings.HasPrefix(k, "w addr:") })
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}

// Instances that get another provider are claimed, whatever holds the rest,
// and a commit takes them.
func TestReboundInstances(t *testing.T) {
	cfg := config(t, "main.tf", `resource "t" "x" { input = "x" }`)
	p := plan(noop("t.x", "t.y"), one(change("t.w", attrs{"input": "1"}, attrs{"input": "2"})))
	in := Input{Base: plan(noop("t.x", "t.y")), Head: p, Final: p, BaseConfig: cfg, HeadConfig: cfg, Rebound: []string{"t.w", "t.x"}}
	for exclusive, want := range map[string][]string{"": {"w addr:t.w", "w addr:t.x", "c real:test/t/*"}, "why": {"w *", "w addr:t.w", "w addr:t.x"}} {
		in.Delta = Delta{Targets: []string{"t.w", "t.x"}, Exclusive: exclusive}
		res, err := Footprint(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := keys(res.Claims); !slices.Equal(got, want) || len(res.Writes) != 1 || !slices.Equal(res.Touched(), []string{"t.w", "t.x"}) {
			t.Errorf("exclusive %q: claims %q, want %q; %d writes; touched %q", exclusive, got, want, len(res.Writes), res.Touched())
		}
		if i := slices.IndexFunc(res.Claims, func(c footprint.Claim) bool { return c.Key == "addr:t.x" }); i >= 0 && res.Claims[i].Reason != footprint.Rebound {
			t.Errorf("the reason is %q", res.Claims[i].Reason)
		}
	}
}

// What gets another provider in a module without a word of its own block, as
// through a local that the call reads, holds the module, and all of it where
// another key can bring one more.
func TestReboundInAModule(t *testing.T) {
	cfg := func(provider string) Config {
		return config(t, "main.tf", "module \"m\" { source = \"./m\" }", "m/main.tf", "resource \"t\" \"x\" {\n input = \"x\"\n"+provider+"\n}",
			manifestAt, `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"}]}`)
	}
	for _, tt := range []struct {
		address string
		head    Config
		want    []string
	}{
		{"module.m.t.x", cfg(""), []string{"w addr:module.m", "w addr:module.m.t.x"}},
		{`module.m["a"].t.x`, cfg(""), []string{"w addr:module.m", `w addr:module.m["a"].t.x`}},
		{"module.m.t.x", cfg("provider = t.eu"), []string{"w addr:module.m.t.x"}},
	} {
		p := plan(noop(tt.address))
		res, err := Footprint(Input{Base: p, Head: p, Final: p, BaseConfig: cfg(""), HeadConfig: tt.head, Rebound: []string{tt.address}})
		if err != nil {
			t.Fatal(err)
		}
		if got := keys(res.Claims); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, want %q", tt.address, got, tt.want)
		}
	}
}

// Which instance of a provider with for_each it is, is in no plan.
func TestProviderKeys(t *testing.T) {
	cfg := func(locals, provider, call string) Config {
		return config(t, "main.tf", "locals {\n"+locals+"\n}\nresource \"t\" \"x\" {\n for_each = local.each\n provider = "+provider+
			"\n input = local.other\n}\nmodule \"m\" {\n source = \"./m\"\n "+call+"\n}\n", "m/main.tf", `resource "t" "in" { input = "x" }`,
			manifestAt, `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"}]}`)
	}
	const locals, at, call = "k = \"a\"\neach = {}\nother = 1", "t.all[local.k]", "providers = { t = t.all[local.k] }"
	p := plan(noop(`t.x["a"]`, "module.m.t.in"))
	for name, tt := range map[string]struct {
		head Config
		want []string
	}{
		"nothing":                 {cfg(locals, at, call), nil},
		"what only a value reads": {cfg(strings.Replace(locals, "other = 1", "other = 2", 1), at, call), nil},
		"what both keys read":     {cfg(strings.Replace(locals, `"a"`, `"b"`, 1), at, call), []string{"module.m.t.in", `t.x["a"]`}},
		"what for_each reads":     {cfg(strings.Replace(locals, "each = {}", "each = []", 1), at, call), []string{`t.x["a"]`}},
		"the resource":            {cfg(locals, `t.all["b"]`, call), []string{`t.x["a"]`}},
		"the call":                {cfg(locals, at, `providers = { t = t.all["b"] }`), []string{"module.m.t.in"}},
	} {
		got, err := ProviderKeys(Input{Base: p, Head: p, BaseConfig: cfg(locals, at, call), HeadConfig: tt.head}, []string{`t.x["a"]`, "module.m.t.in"})
		if err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, %v; want %q", name, got, err, tt.want)
		}
	}
}
