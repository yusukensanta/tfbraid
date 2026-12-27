package discover

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

type attrs = map[string]any

// change builds a planned change of a managed resource. The action is derived:
// nil before is a create, nil after a delete, equal values a no-op.
func change(address string, before, after attrs) *tfjson.ResourceChange {
	c := &tfjson.Change{Actions: tfjson.Actions{tfjson.ActionUpdate}, AfterUnknown: attrs{}}
	switch {
	case before == nil:
		c.Actions = tfjson.Actions{tfjson.ActionCreate}
	case after == nil:
		c.Actions = tfjson.Actions{tfjson.ActionDelete}
	case fmt.Sprint(before) == fmt.Sprint(after):
		c.Actions = tfjson.Actions{tfjson.ActionNoop}
	}
	if before != nil {
		c.Before = before
	}
	if after != nil {
		c.After = after
	}
	// A plan names the type and the provider of every resource.
	typ := "t"
	if _, rest, err := splitAddress(address); err == nil && len(rest) > 0 {
		typ = rest[0]
	}
	return &tfjson.ResourceChange{
		Address: address, Mode: tfjson.ManagedResourceMode, Type: typ, ProviderName: "registry.terraform.io/hashicorp/test", Change: c,
	}
}

func noop(addresses ...string) []*tfjson.ResourceChange {
	var out []*tfjson.ResourceChange
	for _, a := range addresses {
		out = append(out, change(a, attrs{"input": "x"}, attrs{"input": "x"}))
	}
	return out
}

func plan(changes ...[]*tfjson.ResourceChange) *tfjson.Plan {
	return &tfjson.Plan{ResourceChanges: slices.Concat(changes...)}
}

func one(c *tfjson.ResourceChange) []*tfjson.ResourceChange { return []*tfjson.ResourceChange{c} }

func config(t *testing.T, files ...string) Config {
	t.Helper()
	cfg, err := Load(tree(t, files...), ".", false)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// keys lists claims as "mode key" and, for a limited write, its attributes.
func keys(claims []footprint.Claim) []string {
	var out []string
	for _, c := range claims {
		s := string(c.Mode) + " " + string(c.Key)
		if len(c.Changed) > 0 {
			s += " " + strings.Join(c.Changed, ",")
		}
		out = append(out, s)
	}
	return out
}

func check(t *testing.T, in Input, wantWrites string, wantClaims ...string) {
	t.Helper()
	d, err := Diff(in)
	if err != nil {
		t.Fatal(err)
	}
	if in.Delta.Targets == nil {
		in.Delta.Targets = d.Targets
	}
	if !slices.Equal(d.Targets, in.Delta.Targets) {
		t.Errorf("targets = %q, the test assumes %q", d.Targets, in.Delta.Targets)
	}
	in.Delta.Exclusive = cmp.Or(in.Delta.Exclusive, d.Exclusive)
	res, err := Footprint(in)
	if err != nil {
		t.Fatal(err)
	}
	var writes []string
	for _, w := range res.Writes {
		writes = append(writes, w.Address+" "+w.Action+" "+w.Origin)
	}
	if got := strings.Join(writes, "; "); got != wantWrites {
		t.Errorf("writes = %s\n    want  %s", got, wantWrites)
	}
	slices.Sort(wantClaims)
	got := keys(res.Claims)
	slices.Sort(got)
	if !slices.Equal(got, wantClaims) {
		t.Errorf("claims = %q\n    want   %q", got, wantClaims)
	}
	if _, err := footprint.New(res.Claims); err != nil {
		t.Error(err)
	}
}

func TestDiff(t *testing.T) {
	old, d1, d2, e1 := attrs{"input": "0"}, attrs{"input": "d1"}, attrs{"input": "d2"}, attrs{"input": "e1"}
	base := plan(one(change("t.d", old, d1)), noop("t.e", "t.f"))
	tests := []struct {
		name, want string
		head       *tfjson.Plan
	}{
		{"the pending change is not ours", "t.e", plan(one(change("t.d", old, d1)), one(change("t.e", old, e1)))},
		{"same address, other value", "t.d", plan(one(change("t.d", old, d2)))},
		{"same address, other action", "t.d", plan(one(change("t.d", old, nil)))},
		{"nothing of ours", "", plan(one(change("t.d", old, d1)), noop("t.e"))},
		{"dropping the pending change needs no apply", "", plan(noop("t.d", "t.e"))},
	}
	for _, tt := range tests {
		d, err := Diff(Input{Base: base, Head: tt.head})
		if err != nil || strings.Join(d.Targets, " ") != tt.want || d.Exclusive != "" {
			t.Errorf("%s: %+v, %v", tt.name, d, err)
		}
	}
	if d, _ := Diff(Input{Head: plan(one(change("t.d", nil, d1)))}); strings.Join(d.Targets, " ") != "t.d" {
		t.Errorf("no base: %+v", d)
	}
	moved := noop("t.new")[0]
	moved.PreviousAddress = "t.old"
	if d, _ := Diff(Input{Base: base, Head: plan(one(moved))}); d.Exclusive == "" {
		t.Error("a pending move must be exclusive")
	}
	data := change("data.t.x", nil, d1)
	data.Mode, data.Change.Actions = tfjson.DataResourceMode, tfjson.Actions{tfjson.ActionRead}
	if d, _ := Diff(Input{Base: base, Head: plan(one(data))}); len(d.Targets) != 0 {
		t.Errorf("a data source is not a write: %+v", d)
	}
	strange := change("t.d", old, d1)
	strange.Change.Actions = tfjson.Actions{"invent"}
	if _, err := Diff(Input{Base: base, Head: plan(one(strange))}); err == nil {
		t.Error("an unknown action was accepted")
	}
}

const chain = `
locals { l = "v" }
variable "x" { default = "d" }
resource "t" "up" { input = "u1" }
resource "t" "r" { input = t.up.output }
resource "t" "far" { input = t.r.output }
resource "t" "mixed" { input = "${t.up.output}-${local.l}" }
resource "t" "file" { input = "${t.up.output}-${file("${path.module}/f.txt")}" }
resource "t" "var" { input = "${t.up.output}-${var.x}" }
resource "t" "data" { input = data.t.d.out }
data "t" "d" { in = "${t.up.output}-${local.l}" }
resource "t" "lone" { input = "x" }
`

// undecided builds an update whose result the plan does not know.
func undecided(address string) *tfjson.ResourceChange {
	c := change(address, attrs{"input": "0"}, attrs{})
	c.Change.AfterUnknown = attrs{"input": true}
	return c
}

// Both plans show the same change, and it can still be this change's: when
// the plans are alike only because a value is not known yet, and the
// configuration change can alter that value (DESIGN.md 13.1 step 2).
func TestDiffOfChangesThatBothPlansShowAlike(t *testing.T) {
	base := config(t, "main.tf", chain)
	edit := func(old, new string) Config { return config(t, "main.tf", strings.Replace(chain, old, new, 1)) }
	// The base branch changes up, and nothing is applied yet. Everything that
	// reads up is planned with a value that is not known, in base and head.
	up := change("t.up", attrs{"input": "u0"}, attrs{"input": "u1"})
	up.Change.AfterUnknown = attrs{"output": true}
	readers := []string{"t.r", "t.far", "t.mixed", "t.file", "t.var", "t.data"}
	pending := func() *tfjson.Plan {
		p := plan(one(up), noop("t.lone"))
		for _, address := range readers {
			p.ResourceChanges = append(p.ResourceChanges, undecided(address))
		}
		return p
	}
	known := func(address string) *tfjson.Plan {
		p := pending()
		i := slices.IndexFunc(p.ResourceChanges, func(rc *tfjson.ResourceChange) bool { return rc.Address == address })
		p.ResourceChanges[i] = change(address, attrs{"input": "0"}, attrs{"input": "1"})
		return p
	}
	value := func(v string) *tfjson.Plan {
		p := pending()
		p.Variables = map[string]*tfjson.PlanVariable{"x": {Value: []byte(`"` + v + `"`)}}
		return p
	}
	tests := []struct {
		name       string
		base, head *tfjson.Plan
		config     Config
		files      []string
		want       string
	}{
		{"nothing differs: all of it waits on the base branch", pending(), pending(), base, nil, ""},
		{"the block differs, and what reads the resource follows", pending(), pending(),
			edit(`input = t.up.output }`, `input = "${t.up.output}-pr" }`), nil, "t.far t.r"},
		{"only layout and comments of the block differ", pending(), pending(),
			edit(`{ input = t.up.output }`, "{\n  input = t.up.output # as before\n}"), nil, ""},
		{"a local that is read differs, also where a data source reads it", pending(), pending(),
			edit(`l = "v"`, `l = "w"`), nil, "t.data t.mixed"},
		{"a file that is read differs", pending(), pending(), base, []string{"f.txt"}, "t.file"},
		{"a file that nothing reads differs", pending(), pending(), base, []string{"other.txt"}, ""},
		{"the default of a variable differs", pending(), pending(), edit(`default = "d"`, `default = "e"`), nil, "t.var"},
		{"the value of a variable differs", value("a"), value("b"), base, nil, "t.var"},
		{"the block that the base branch changed differs, too", pending(), pending(),
			edit(`"u1"`, `upper("u1")`), nil, "t.data t.far t.file t.mixed t.r t.up t.var"},
		{"a resource that nobody reads differs", pending(), pending(), edit(`input = "x" }`, `input = lower("x") }`), nil, ""},
		// With every value known, applying gives the same with and without
		// this change, whatever the configuration says.
		{"the block differs, and the planned values are known and equal", known("t.r"), known("t.r"),
			edit(`input = t.up.output }`, `input = "${t.up.output}-pr" }`), nil, "t.far"},
		{"known and not equal", pending(), known("t.r"), base, nil, "t.r"},
	}
	for _, tt := range tests {
		d, err := Diff(Input{Base: tt.base, Head: tt.head, BaseConfig: base, HeadConfig: tt.config, ChangedFiles: tt.files})
		if err != nil || strings.Join(d.Targets, " ") != tt.want || len(d.Kept) != 0 || d.Exclusive != "" {
			t.Errorf("%s: %+v, %v; want the targets %s", tt.name, d, err, tt.want)
		}
	}

	t.Run("what is not known is deep in a value", func(t *testing.T) {
		head := edit(`input = t.up.output }`, `input = "${t.up.output}-pr" }`)
		for _, unknown := range []any{
			attrs{"input": attrs{"a": []any{false, attrs{"b": true}}}}, attrs{"list": []any{false, true}}, true,
		} {
			r := undecided("t.r")
			r.Change.AfterUnknown = unknown
			p := plan(one(up), one(r), noop("t.far"))
			if d, err := Diff(Input{Base: p, Head: p, BaseConfig: base, HeadConfig: head}); err != nil || strings.Join(d.Targets, " ") != "t.r" {
				t.Errorf("%v: %+v, %v", unknown, d, err)
			}
		}
		for _, all := range []any{attrs{"input": attrs{"a": []any{false, attrs{"b": false}}}}, attrs{}, false, nil} {
			r := undecided("t.r")
			r.Change.AfterUnknown = all
			p := plan(one(up), one(r), noop("t.far"))
			if d, err := Diff(Input{Base: p, Head: p, BaseConfig: base, HeadConfig: head}); err != nil || len(d.Targets) != 0 {
				t.Errorf("%v: %+v, %v", all, d, err)
			}
		}
	})

	t.Run("its origin", func(t *testing.T) {
		// The change of the base branch comes along because r needs it. It
		// stays pending; r and far are this change's.
		in := Input{Base: pending(), Head: pending(), BaseConfig: base, HeadConfig: edit(`input = t.up.output }`, `input = "${t.up.output}-pr" }`)}
		in.Final = plan(one(up), one(undecided("t.r")), one(undecided("t.far")))
		if got, want := origins(t, in), "t.far update diff, t.r update diff, t.up update pending"; got != want {
			t.Errorf("writes = %s, want %s", got, want)
		}
	})
}

const modular = `
locals {
  l    = "v"
  each = { k = "${t.up.output}-e" }
}
resource "t" "up" { input = "u1" }
module "e" {
  source   = "./m"
  for_each = local.each
  v        = each.value
}
module "m" {
  source = "./m"
  v      = "${t.up.output}-${local.l}"
}
module "n" {
  source = "./m"
  v      = t.up.output
}
resource "t" "reader" { input = module.m.out }
`

func TestDiffOfChangesThatBothPlansShowAlikeInModules(t *testing.T) {
	manifest := `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"},{"Key":"n","Dir":"m"},{"Key":"e","Dir":"m"}]}`
	child := `variable "v" {}
resource "t" "r" { input = var.v }
output "out" { value = t.r.output }`
	load := func(root, child string) Config {
		return config(t, "main.tf", root, "m/main.tf", child, ".terraform/modules/modules.json", manifest)
	}
	base := load(modular, child)
	up := change("t.up", attrs{"input": "u0"}, attrs{"input": "u1"})
	up.Change.AfterUnknown = attrs{"output": true}
	p := plan(one(up), one(undecided("module.m.t.r")), one(undecided("module.n.t.r")), one(undecided("t.reader")), one(undecided(`module.e["k"].t.r`)))
	for name, tt := range map[string]struct {
		head Config
		want string
	}{
		"nothing differs":                {base, ""},
		"a local that an argument reads": {load(strings.Replace(modular, `l    = "v"`, `l    = "w"`, 1), child), "module.m.t.r t.reader"},
		"the argument of one call":       {load(strings.Replace(modular, `v      = t.up.output`, `v      = upper(t.up.output)`, 1), child), "module.n.t.r"},
		"the source of one call":         {load(strings.Replace(modular, "module \"n\" {\n  source = \"./m\"", "module \"n\" {\n  source = \"./m/\"", 1), child), "module.n.t.r"},
		"the block in the module":        {load(modular, strings.Replace(child, "input = var.v", "input = upper(var.v)", 1)), `module.e["k"].t.r module.m.t.r module.n.t.r t.reader`},
		// each.value in an argument comes from the for_each of the call.
		"what the for_each of a call reads":  {load(strings.Replace(modular, `-e" }`, `-pr" }`, 1), child), `module.e["k"].t.r`},
		"the output that the root reads":     {load(modular, strings.Replace(child, "value = t.r.output", "value = upper(t.r.output)", 1)), "t.reader"},
		"the variable that the module reads": {load(modular, strings.Replace(child, `variable "v" {}`, `variable "v" { type = string }`, 1)), `module.e["k"].t.r module.m.t.r module.n.t.r t.reader`},
	} {
		d, err := Diff(Input{Base: p, Head: p, BaseConfig: base, HeadConfig: tt.head})
		if err != nil || strings.Join(d.Targets, " ") != tt.want {
			t.Errorf("%s: %+v, %v; want the targets %s", name, d, err, tt.want)
		}
	}
}

// A retry finishes what an earlier attempt of the transaction wrote, whatever
// the base branch plans there by now (DESIGN.md 13.7).
func TestDiffKeepsWhatAnEarlierAttemptWrote(t *testing.T) {
	cfg := config(t, "main.tf", chain)
	// The earlier attempt left up as an object that every plan replaces.
	replace := func() *tfjson.ResourceChange {
		c := change("t.up", attrs{"input": "u1"}, attrs{"input": "u1"})
		c.Change.Actions, c.Change.AfterUnknown = tfjson.Actions{tfjson.ActionDelete, tfjson.ActionCreate}, attrs{"id": true}
		return c
	}
	both := func() *tfjson.Plan {
		return plan(one(replace()), one(undecided("t.r")), one(undecided("t.far")), one(change("t.lone", attrs{"input": "0"}, attrs{"input": "x"})), noop("t.mixed"))
	}
	tests := []struct {
		name          string
		earlier, head []string
		targets, kept string
	}{
		{"not a retry", nil, nil, "", ""},
		{"what it wrote, and what reads that", []string{"t.up"}, nil, "t.far t.r t.up", "t.far t.r t.up"},
		{"what it wrote reads nothing of the rest", []string{"t.far"}, nil, "t.far", "t.far"},
		{"what it wrote and no plan changes any more", []string{"t.mixed", "t.gone"}, nil, "", ""},
		{"a change with known values that it wrote", []string{"t.lone"}, nil, "t.lone", "t.lone"},
		// What the head plan changes by other values than the base plan is
		// this change's own, as ever.
		{"with a change of its own", []string{"t.up"}, []string{"t.far"}, "t.far t.r t.up", "t.r t.up"},
	}
	for _, tt := range tests {
		head := both()
		for _, address := range tt.head {
			i := slices.IndexFunc(head.ResourceChanges, func(rc *tfjson.ResourceChange) bool { return rc.Address == address })
			head.ResourceChanges[i] = change(address, attrs{"input": "0"}, attrs{"input": "ours"})
		}
		d, err := Diff(Input{Base: both(), Head: head, BaseConfig: cfg, HeadConfig: cfg, Earlier: tt.earlier})
		if err != nil || strings.Join(d.Targets, " ") != tt.targets || strings.Join(d.Kept, " ") != tt.kept {
			t.Errorf("%s: %+v, %v; want the targets %s, kept %s", tt.name, d, err, tt.targets, tt.kept)
		}
	}

	t.Run("origins", func(t *testing.T) {
		// The configuration change did not cause what is kept: the base branch
		// plans it alike. Where the configuration shows that the change can
		// alter the result, it is the change's own all the same.
		in := Input{Base: both(), Head: both(), BaseConfig: cfg, HeadConfig: cfg, Earlier: []string{"t.up"}}
		in.Final = plan(one(replace()), one(undecided("t.r")), one(undecided("t.far")))
		if got, want := origins(t, in), "t.far update pending, t.r update pending, t.up replace pending"; got != want {
			t.Errorf("writes = %s, want %s", got, want)
		}
		in.HeadConfig = config(t, "main.tf", strings.Replace(chain, `input = t.r.output`, `input = upper(t.r.output)`, 1))
		if got, want := origins(t, in), "t.far update diff, t.r update pending, t.up replace pending"; got != want {
			t.Errorf("with a block that differs: writes = %s, want %s", got, want)
		}
		// An object that an earlier round of planning found changed outside
		// is drift, also when it is kept.
		in.Drifted = []string{"t.r"}
		if got, want := origins(t, in), "t.far update diff, t.r update drift, t.up replace pending"; got != want {
			t.Errorf("after a refresh: writes = %s, want %s", got, want)
		}
	})
}

// origins returns the writes of in, with what Diff finds as its targets.
func origins(t *testing.T, in Input) string {
	t.Helper()
	var err error
	if in.Delta, err = Diff(in); err != nil {
		t.Fatal(err)
	}
	res, err := Footprint(in)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, w := range res.Writes {
		out = append(out, w.Address+" "+w.Action+" "+w.Origin)
	}
	return strings.Join(out, ", ")
}

const skew = `
locals { l = "v" }
resource "t" "a" { input = "a0" }
resource "t" "b" { input = "b0" }
resource "t" "c" { input = t.a.output == "a1" && t.b.output == "b1" ? "BOTH" : "ok" }
resource "t" "g" { input = local.l }
resource "t" "u" { input = "unrelated" }
`

func TestFootprintReadsOfReaders(t *testing.T) {
	// Changing a must claim what c reads: another change to b could flip c,
	// although neither change does so alone (A5).
	base := config(t, "main.tf", skew)
	head := config(t, "main.tf", strings.Replace(skew, `"a0"`, `"a1"`, 1))
	update := change("t.a", attrs{"input": "a0", "output": "a0", "id": "1"}, attrs{"input": "a1", "id": "1"})
	update.Change.AfterUnknown = attrs{"output": true, "id": false}
	in := Input{
		Base: plan(noop("t.a", "t.b", "t.c", "t.g", "t.u")), Head: plan(one(update), noop("t.b", "t.c", "t.g", "t.u")),
		Final: plan(one(update)), Delta: Delta{Targets: []string{"t.a"}}, BaseConfig: base, HeadConfig: head,
	}
	// The write also claims its real object, by the ID that the plan has.
	check(t, in, "t.a update diff", "w addr:t.a input,output", "r addr:t.a#output", "r addr:t.b#output", "w real:test/t/1", "c real:test/t/*")
}

func TestFootprintSymbols(t *testing.T) {
	base := config(t, "main.tf", skew)
	t.Run("new reader of a local", func(t *testing.T) {
		head := config(t, "main.tf", skew+`resource "t" "n" { input = local.l }`)
		create := change("t.n", nil, attrs{"input": "v"})
		check(t, Input{
			Base: plan(noop("t.g")), Head: plan(noop("t.g"), one(create)), Final: plan(one(create)),
			Delta: Delta{Targets: []string{"t.n"}}, BaseConfig: base, HeadConfig: head,
		}, "t.n create diff", "w addr:t.n", "r cfg:local.l", "c real:test/t/*")
	})
	// The engines read resource.t.a as t.a.
	for expr, read := range map[string]string{
		"resource.t.a.output": "t.a#output", "resource.t.a[0].output": "t.a[0]#output", "resource.t.a": "t.a", "[for r in resource.t.a[*] : r.output]": "t.a",
	} {
		t.Run("new reader with "+expr, func(t *testing.T) {
			head := config(t, "main.tf", skew+`resource "t" "n" { input = `+expr+` }`)
			create := change("t.n", nil, attrs{"input": "a0"})
			check(t, Input{
				Base: plan(noop("t.a")), Head: plan(noop("t.a"), one(create)), Final: plan(one(create)),
				Delta: Delta{Targets: []string{"t.n"}}, BaseConfig: base, HeadConfig: head,
			}, "t.n create diff", "w addr:t.n", "r addr:"+read, "c real:test/t/*")
		})
	}
	t.Run("changed local", func(t *testing.T) {
		head := config(t, "main.tf", strings.Replace(skew, `"v"`, `"w"`, 1))
		update := change("t.g", attrs{"input": "v"}, attrs{"input": "w"})
		check(t, Input{
			Base: plan(noop("t.g")), Head: plan(one(update)), Final: plan(one(update)),
			Delta: Delta{Targets: []string{"t.g"}}, BaseConfig: base, HeadConfig: head,
		}, "t.g update diff", "w addr:t.g input", "w cfg:local.l", "r cfg:local.l", "c real:test/t/*")
	})
	t.Run("changed definition without a planned change", func(t *testing.T) {
		head := config(t, "main.tf", strings.Replace(skew, `input = local.l`, `input = lower(local.l)`, 1))
		check(t, Input{
			Base: plan(noop("t.g")), Head: plan(noop("t.g", "t.u")), BaseConfig: base, HeadConfig: head,
		}, "", "w addr:t.g", "r cfg:local.l")
	})
	t.Run("variable value", func(t *testing.T) {
		b, h := plan(noop("t.u")), plan(noop("t.u"))
		b.Variables = map[string]*tfjson.PlanVariable{"x": {Value: "1"}, "same": {Value: "s"}}
		h.Variables = map[string]*tfjson.PlanVariable{"x": {Value: "2"}, "same": {Value: "s"}}
		check(t, Input{Base: b, Head: h, BaseConfig: base, HeadConfig: base}, "", "w cfg:var.x")
	})
}

func TestFootprintOrigins(t *testing.T) {
	cfg := config(t, "main.tf", skew)
	old := attrs{"input": "0"}
	final := plan(one(change("t.a", old, attrs{"input": "1"})), one(change("t.b", old, attrs{"input": "2"})),
		one(change("t.u", old, nil)), noop("t.g"))
	final.ResourceDrift = []*tfjson.ResourceChange{{Address: "t.u"}}
	res, err := Footprint(Input{
		Base:  plan(one(change("t.b", old, attrs{"input": "2"})), noop("t.a", "t.u")),
		Head:  plan(noop("t.a", "t.b", "t.u")),
		Final: final, Delta: Delta{Targets: []string{"t.a"}}, BaseConfig: cfg, HeadConfig: cfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range res.Writes {
		got = append(got, w.Address+" "+w.Action+" "+w.Origin)
	}
	if want := "t.a update diff, t.b update pending, t.u delete drift"; strings.Join(got, ", ") != want {
		t.Errorf("writes = %q", got)
	}
	if !slices.Equal(res.Drift, []string{"t.u"}) {
		t.Errorf("drift = %q", res.Drift)
	}
	// The head plan without refresh, as this test has it, changes nothing.
	if !slices.Equal(res.Unforeseen, []string{"t.a", "t.b", "t.u"}) {
		t.Errorf("unforeseen = %q", res.Unforeseen)
	}
}

// When the private state was brought up to a real object that had changed,
// the base plan has the change that brings it back. It is still drift, and not
// a change that waits on the base branch.
func TestFootprintOriginAfterARefresh(t *testing.T) {
	cfg := config(t, "main.tf", skew)
	back := one(change("t.u", attrs{"input": "moved"}, attrs{"input": "unrelated"}))
	ours := one(change("t.a", attrs{"input": "a0"}, attrs{"input": "a1"}))
	in := Input{
		Base: plan(back, noop("t.a")), Head: plan(back, ours), Final: plan(back, ours),
		Delta: Delta{Targets: []string{"t.a"}}, BaseConfig: cfg, HeadConfig: cfg,
	}
	for drifted, want := range map[string]string{"": "t.a update diff, t.u update pending", "t.u": "t.a update diff, t.u update drift"} {
		in.Drifted = strings.Fields(drifted)
		res, err := Footprint(in)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, w := range res.Writes {
			got = append(got, w.Address+" "+w.Action+" "+w.Origin)
		}
		if strings.Join(got, ", ") != want {
			t.Errorf("drifted %q: writes = %q, want %s", drifted, got, want)
		}
		if len(res.Unforeseen) != 0 {
			t.Errorf("drifted %q: the head plan has every change, but unforeseen = %q", drifted, res.Unforeseen)
		}
	}
}

func TestStale(t *testing.T) {
	claim := func(mode footprint.Mode, key string) footprint.Claim {
		return footprint.Claim{Key: footprint.Key(key), Mode: mode}
	}
	claims := []footprint.Claim{
		{Key: "addr:t.w", Mode: footprint.Write, Changed: []string{"input"}},
		claim(footprint.Read, "addr:t.r#output"),
		claim(footprint.Read, "addr:t.each"),
		claim(footprint.Read, "addr:module.m"),
		claim(footprint.Write, "cfg:local.l"),
		claim(footprint.Read, "cfg:file:t.u"),
		claim(footprint.Write, "real:opaque"),
	}
	tests := []struct {
		name              string
		drift, unforeseen []string
		claims            []footprint.Claim
		want              string
	}{
		{"nothing differs", nil, nil, claims, ""},
		{"an object that is written", []string{"t.w"}, nil, claims, "t.w"},
		{"an object of which one attribute is read", []string{"t.r"}, nil, claims, "t.r"},
		{"an instance of a resource that is read whole", []string{`t.each["k"]`}, nil, claims, `t.each["k"]`},
		{"an object in a module that is read whole", []string{"module.m.t.x[0]"}, nil, claims, "module.m.t.x[0]"},
		{"an object that nothing names", []string{"t.u", "t.wr", "module.m2.t.x", "local.l"}, nil, claims, ""},
		{"some named, some not", []string{"t.r", "t.u", "t.w"}, nil, claims, "t.r t.w"},
		{"a change that only the plan with refresh has", nil, []string{"t.new"}, claims, "t.new"},
		{"both, once each", []string{"t.w"}, []string{"t.w", "t.new"}, claims, "t.new t.w"},
		{"no footprint", []string{"t.u"}, nil, nil, ""},
		{"the whole state names everything", []string{"t.u"}, nil, []footprint.Claim{claim(footprint.Write, "*")}, "t.u"},
	}
	for _, tt := range tests {
		got, err := Stale(Result{Claims: tt.claims, Drift: tt.drift, Unforeseen: tt.unforeseen})
		if err != nil || strings.Join(got, " ") != tt.want {
			t.Errorf("%s: %q, %v; want %q", tt.name, got, err, tt.want)
		}
	}
	if _, err := Stale(Result{Drift: []string{"not an address["}}); err == nil {
		t.Error("an address that cannot be read was accepted")
	}
}

const modules = `
resource "t" "src" { input = "s" }
module "m" {
  source   = "./m"
  for_each = toset(["k", "j"])
  v        = t.src.output
}
resource "t" "reader" { input = module.m["k"].out }
resource "t" "all" { input = [for m in module.m : m.out] }
`

func TestFootprintModules(t *testing.T) {
	manifest := `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"}]}`
	child := `variable "v" {}
resource "t" "r" { input = var.v }
resource "t" "other" { input = "o" }
output "out" { value = t.r.id }
output "unused" { value = t.other.id }`
	base := config(t, "main.tf", modules, "m/main.tf", child, ".terraform/modules/modules.json", manifest)
	all := noop("t.src", "t.reader", "t.all", `module.m["k"].t.r`, `module.m["j"].t.r`, `module.m["k"].t.other`, `module.m["j"].t.other`)
	replace := func(old, new string) Config {
		return config(t, "main.tf", strings.Replace(modules, old, new, 1), "m/main.tf", child, ".terraform/modules/modules.json", manifest)
	}

	t.Run("output of one instance", func(t *testing.T) {
		head := replace(`module.m["k"].out`, `upper(module.m["k"].out)`)
		check(t, Input{Base: plan(all), Head: plan(all), BaseConfig: base, HeadConfig: head}, "",
			"w addr:t.reader", `r addr:module.m["k"].t.r#id`, "r cfg:module.m.output.out")
	})
	t.Run("outputs of every instance", func(t *testing.T) {
		head := replace(`[for m in module.m : m.out]`, `[for m in module.m : upper(m.out)]`)
		check(t, Input{Base: plan(all), Head: plan(all), BaseConfig: base, HeadConfig: head}, "",
			"w addr:t.all", `r addr:module.m["k"].t.r#id`, `r addr:module.m["j"].t.r#id`, `r addr:module.m["k"].t.other#id`,
			`r addr:module.m["j"].t.other#id`, "r cfg:module.m.output.out", "r cfg:module.m.output.unused")
	})
	t.Run("argument of the call", func(t *testing.T) {
		// The resources in the module read the variable, which the root sets
		// from t.src.
		head := replace(`v        = t.src.output`, `v        = upper(t.src.output)`)
		update := change(`module.m["k"].t.r`, attrs{"input": "s"}, attrs{"input": "S"})
		rest := noop("t.src", "t.reader", "t.all", `module.m["j"].t.r`, `module.m["k"].t.other`, `module.m["j"].t.other`)
		check(t, Input{
			Base: plan(all), Head: plan(one(update), rest), Final: plan(one(update)),
			Delta: Delta{Targets: []string{`module.m["k"].t.r`}}, BaseConfig: base, HeadConfig: head,
		}, `module.m["k"].t.r update diff`,
			`w addr:module.m["k"].t.r input`, "w cfg:module.m.var.v", "r cfg:module.m.var.v", "r addr:t.src#output", "c real:test/t/*")
	})
	t.Run("for_each of the call", func(t *testing.T) {
		head := replace(`toset(["k", "j"])`, `toset(["k", "j", "i"])`)
		// Everything that reads into or out of the module depends on the call.
		check(t, Input{Base: plan(all), Head: plan(all), BaseConfig: base, HeadConfig: head}, "", "w cfg:module.m",
			"r cfg:module.m.var.v", "r addr:t.src#output", "r cfg:module.m.output.out", "r cfg:module.m.output.unused",
			`r addr:module.m["k"].t.r#id`, `r addr:module.m["j"].t.r#id`, `r addr:module.m["k"].t.other#id`, `r addr:module.m["j"].t.other#id`)
	})
}

func TestFootprintExclusive(t *testing.T) {
	base := config(t, "main.tf", skew)
	in := func(head Config, files ...string) Input {
		return Input{Base: plan(noop("t.u")), Head: plan(noop("t.u")), BaseConfig: base, HeadConfig: head, ChangedFiles: files}
	}
	for name, input := range map[string]Input{
		"provider block":  in(config(t, "main.tf", skew+`provider "aws" { region = "x" }`)),
		"terraform block": in(config(t, "main.tf", skew+`terraform { required_version = ">= 1.6" }`)),
		"moved block":     in(config(t, "main.tf", skew+"moved {\n from = t.x\n to = t.u\n}")),
		"unknown block":   in(config(t, "main.tf", skew+`future "x" {}`)),
		"action block":    in(config(t, "main.tf", skew+`action "aws_lambda_invoke" "x" {}`)),
		"JSON syntax":     in(config(t, "main.tf", skew, "more.tf.json", "{}")),
		"lock file":       in(base, ".terraform.lock.hcl"),
	} {
		t.Run(name, func(t *testing.T) { check(t, input, "", "w *") })
	}
	// What is written is recorded beside the claim on everything.
	update := change("t.u", attrs{"input": "0"}, attrs{"input": "1"})
	withWrite := in(config(t, "main.tf", skew+`provider "aws" { region = "x" }`))
	withWrite.Head, withWrite.Final = plan(one(update)), plan(one(update))
	check(t, withWrite, "t.u update diff", "w *", "w addr:t.u input")

	for name, input := range map[string]Input{
		"check block":  in(config(t, "main.tf", skew+"check \"c\" {\n assert {\n condition = true\n error_message = \"m\"\n }\n}")),
		"import block": in(config(t, "main.tf", skew+"import {\n to = t.u\n id = \"1\"\n}")),
	} {
		t.Run(name, func(t *testing.T) { check(t, input, "") })
	}
}

// A plan that moves objects says which, whatever else it does to them: the
// state changes under the old address and under the new one (DESIGN.md 13.7).
func TestFootprintMoves(t *testing.T) {
	cfg := config(t, "main.tf", `resource "t" "new" { input = "x" }
resource "t" "upd" { input = "1" }
resource "t" "gone" {
  count = 0
  input = "x"
}
resource "t" "u" { input = "x" }`)
	moved := func(rc *tfjson.ResourceChange, from string) *tfjson.ResourceChange {
		rc.PreviousAddress = from
		return rc
	}
	old, x := attrs{"input": "0"}, attrs{"input": "x"}
	same := moved(noop("t.u")[0], "t.u") // an engine may name the address that the object keeps
	deposed := moved(change("t.upd", old, nil), "t.was")
	deposed.DeposedKey = "abc"
	final := plan(
		one(moved(change("t.new", x, x), "t.old")), one(moved(change("t.upd", old, attrs{"input": "1"}), "t.was")), one(deposed),
		one(moved(change("t.gone[0]", x, nil), "t.gone")), one(same), one(change("t.plain", nil, x)),
	)
	in := Input{Base: plan(noop("t.u")), Head: final, Final: final, BaseConfig: cfg, HeadConfig: cfg}
	var err error
	if in.Delta, err = Diff(in); err != nil || in.Delta.Exclusive != "t.gone moves to t.gone[0], and 2 more objects move" {
		t.Fatalf("%+v, %v", in.Delta, err)
	}
	res, err := Footprint(in)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(res.Moves); got != "[{t.gone t.gone[0]} {t.old t.new} {t.was t.upd}]" {
		t.Errorf("moves = %s", got)
	}
	var writes []string
	for _, w := range res.Writes {
		writes = append(writes, strings.TrimSpace(w.Address+" "+w.Action+" "+w.Deposed+" from "+w.Previous))
	}
	if got := strings.Join(writes, "; "); got != "t.gone[0] delete  from t.gone; t.plain create  from; t.upd update  from t.was; t.upd delete abc from t.was" {
		t.Errorf("writes = %s", got)
	}
	// Both addresses of each move, once, and the address of every write.
	if got := strings.Join(res.Touched(), " "); got != "t.gone[0] t.plain t.upd t.gone t.old t.new t.was" {
		t.Errorf("touched = %s", got)
	}
	// The claims are as for any change of the whole state: it and the writes.
	got := keys(res.Claims)
	slices.Sort(got)
	if want := []string{"w *", "w addr:t.gone[0]", "w addr:t.plain", "w addr:t.upd"}; !slices.Equal(got, want) {
		t.Errorf("claims = %q, want %q", got, want)
	}

	// The plans without refresh show every move. Should the plan that is
	// applied move what they did not, the change still holds everything.
	in.Head, in.Delta.Exclusive = plan(noop("t.u")), ""
	if res, err = Footprint(in); err != nil || len(res.Claims) == 0 || res.Claims[0].Key != footprint.All || res.Claims[0].Reason != "t.gone moves to t.gone[0], and 2 more objects move" {
		t.Errorf("a move that only the applied plan has: %+v, %v", res.Claims, err)
	}
	// The reason names the first move and counts the others.
	for n, want := range map[int]string{0: "", 1: "t.a moves to t.b", 2: "t.a moves to t.b, and 1 more object moves", 3: "t.a moves to t.b, and 2 more objects move"} {
		if got := moving([]Move{{"t.a", "t.b"}, {"t.c", "t.d"}, {"t.e", "t.f"}}[:n]); got != want {
			t.Errorf("%d moves: %q, want %q", n, got, want)
		}
	}
	if res, err := Footprint(Input{Base: in.Base, Head: in.Base, BaseConfig: cfg, HeadConfig: cfg}); err != nil || len(res.Moves) != 0 || len(res.Touched()) != 0 {
		t.Errorf("no plan to apply: %+v, %v", res, err)
	}
}

const effects = `
locals { l = data.external.prog.result.v }
data "external" "prog" { program = ["true"] }
data "external" "unread" { program = ["true"] }
resource "t" "prov" {
  input = "x"
  provisioner "local-exec" {
    command = "true"
  }
}
resource "t" "destroy" {
  input = "x"
  provisioner "local-exec" {
    when    = destroy
    command = "true"
  }
}
resource "t" "act" {
  input = "x"
  lifecycle {
    action_trigger {
      events  = [after_create]
      actions = [action.aws_lambda_invoke.x]
    }
  }
}
action "aws_lambda_invoke" "x" {}
resource "t" "plain" { input = "x" }
resource "t" "local" { input = local.l }
module "m" {
  source = "./m"
}
resource "t" "output" { input = module.m.out }
resource "t" "src" { input = "x" }
resource "t" "evaluated" { input = "${t.src.output} ${data.external.prog.result.v}" }
`

// What an apply does beside what the plan shows has one key for the whole
// state (13.4).
func TestFootprintOpaque(t *testing.T) {
	const manifest = `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"}]}`
	const child = `data "external" "inner" { program = ["true"] }
output "out" { value = data.external.inner.result.v }`
	load := func(root string) Config {
		return config(t, "main.tf", root, "m/main.tf", child, ".terraform/modules/modules.json", manifest)
	}
	cfg := load(effects)
	all := []string{"t.prov", "t.destroy", "t.act", "t.plain", "t.local", "t.output", "t.src", "t.evaluated"}
	old := attrs{"input": "x", "output": "x"}
	update := func(address string) *tfjson.ResourceChange {
		c := change(address, old, attrs{"input": "y"})
		c.Change.AfterUnknown = attrs{"output": true}
		return c
	}
	// input is what a change to one address gives, the others being planned
	// as they are.
	input := func(base, head Config, c *tfjson.ResourceChange) Input {
		rest := slices.DeleteFunc(slices.Clone(all), func(a string) bool { return a == c.Address })
		in := Input{
			Base: plan(noop(all...)), Head: plan(one(c), noop(rest...)), Final: plan(one(c)),
			Delta: Delta{Targets: []string{c.Address}}, BaseConfig: base, HeadConfig: head,
		}
		d, err := Diff(in)
		if err != nil {
			t.Fatal(err)
		}
		in.Delta.Exclusive = d.Exclusive
		return in
	}
	// without loads the configuration without a part of it.
	without := func(part string) Config {
		if !strings.Contains(effects, part) {
			t.Fatalf("the configuration has no %q", part)
		}
		return load(strings.Replace(effects, part, "", 1))
	}
	const provisioner = "  provisioner \"local-exec\" {\n    command = \"true\"\n  }\n"
	const block = "resource \"t\" \"prov\" {\n  input = \"x\"\n" + provisioner + "}\n"
	const removed = `
removed {
  from = t.gone
  lifecycle {
    destroy = true
  }
  provisioner "local-exec" {
    when    = destroy
    command = "true"
  }
}`
	tests := []struct {
		name  string
		in    Input
		claim string // the reason of the claim; empty: the key is not claimed
		write bool   // the write itself is opaque
	}{
		{"provisioner", input(cfg, cfg, update("t.prov")), "t.prov has a provisioner", true},
		{"provisioner at destroy time", input(cfg, cfg, update("t.destroy")), "t.destroy has a provisioner", true},
		{"provisioner of a deleted instance", input(cfg, cfg, change("t.prov", old, nil)), "t.prov has a provisioner", true},
		{"provisioner that the change removes", input(cfg, without(provisioner), update("t.prov")), "t.prov has a provisioner", true},
		{"provisioner of a block that the change removes", input(cfg, without(block), change("t.prov", old, nil)),
			"t.prov has a provisioner", true},
		{"action trigger", input(cfg, cfg, update("t.act")), "t.act has an action trigger", true},
		{"provisioners and actions of resources that are not written", input(cfg, cfg, update("t.plain")), "", false},
		{"external data source through a local", input(cfg, cfg, update("t.local")),
			"t.local reads data.external.prog, which runs a program", false},
		{"external data source through a module output", input(cfg, cfg, update("t.output")),
			"t.output reads module.m.data.external.inner, which runs a program", false},
		{"external data source of an unchanged reader of a write", input(cfg, cfg, update("t.src")),
			"t.evaluated reads data.external.prog, which runs a program", false},
		{"delete beside a removed block with a provisioner", input(cfg, load(effects+removed), change("t.plain", old, nil)),
			"t.plain is deleted, and a removed block has a provisioner", true},
		{"update beside a removed block with a provisioner", input(load(effects+removed), load(effects+removed), update("t.plain")), "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.in.Delta.Exclusive != "" {
				t.Fatalf("exclusive: %s", tt.in.Delta.Exclusive)
			}
			res, err := Footprint(tt.in)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, c := range res.Claims {
				if c.Key == footprint.Opaque {
					if c.Mode != footprint.Write {
						t.Errorf("mode %s", c.Mode)
					}
					got = c.Reason
				}
			}
			if got != tt.claim {
				t.Errorf("claim on %s: %q, want %q", footprint.Opaque, got, tt.claim)
			}
			if len(res.Writes) != 1 || res.Writes[0].Opaque != tt.write {
				t.Errorf("writes: %+v, want opaque %t", res.Writes, tt.write)
			}
			if _, err := footprint.New(res.Claims); err != nil {
				t.Error(err)
			}
		})
	}

	t.Run("several reasons", func(t *testing.T) {
		in := input(cfg, cfg, update("t.prov"))
		in.Head.ResourceChanges = append(in.Head.ResourceChanges[1:], update("t.prov"), update("t.act"))
		in.Final = plan(one(update("t.prov")), one(update("t.act")))
		in.Delta.Targets = []string{"t.act", "t.prov"}
		check(t, in, "t.act update diff; t.prov update diff", "w addr:t.act input,output", "w addr:t.prov input,output", "w real:opaque", "c real:test/t/*")
	})
	t.Run("a provisioner that is added to a resource that stays as it is", func(t *testing.T) {
		// Nothing is applied, so nothing runs. The definition is claimed.
		base := without(provisioner)
		check(t, Input{Base: plan(noop(all...)), Head: plan(noop(all...)), BaseConfig: base, HeadConfig: cfg}, "", "w addr:t.prov")
	})
	t.Run("a change that has the whole state needs no second key", func(t *testing.T) {
		in := input(cfg, load(effects+`provider "aws" {}`), update("t.prov"))
		res, err := Footprint(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := keys(res.Claims); !slices.Equal(got, []string{"w *", "w addr:t.prov input,output"}) {
			t.Errorf("claims = %q", got)
		}
		// It is still a write that cannot be undone.
		if !res.Writes[0].Opaque {
			t.Errorf("writes: %+v", res.Writes)
		}
	})
}

func TestFootprintFiles(t *testing.T) {
	base := config(t, "main.tf", skew)
	head := config(t, "main.tf", skew+`resource "t" "f" { input = file("${path.module}/tpl/a.txt") }`)
	create := change("t.f", nil, attrs{"input": "content"})
	check(t, Input{
		Base: plan(), Head: plan(one(create)), Final: plan(one(create)), Delta: Delta{Targets: []string{"t.f"}},
		BaseConfig: base, HeadConfig: head, ChangedFiles: []string{"main.tf", "tpl/a.txt", "README.md"},
	}, "t.f create diff", "w addr:t.f", "r cfg:file:tpl/a.txt", "w cfg:file:tpl/a.txt", "w cfg:file:README.md",
		`r cfg:attributes[""]`, `r cfg:attributes["tpl"]`, "c real:test/t/*")
	// A change that claims nothing goes on claiming nothing.
	check(t, Input{Base: plan(), Head: plan(), BaseConfig: base, HeadConfig: base, ChangedFiles: []string{"main.tf"}}, "")

	var many []string
	for i := range maxFiles + 1 {
		many = append(many, fmt.Sprintf("docs/%d.md", i))
	}
	check(t, Input{Base: plan(), Head: plan(), BaseConfig: base, HeadConfig: base, ChangedFiles: many}, "", "w cfg:file:", `r cfg:attributes[""]`, `r cfg:attributes["docs"]`)
	// Such a change claims the attributes that it writes one by one.
	check(t, Input{Base: plan(), Head: plan(), BaseConfig: base, HeadConfig: base, ChangedFiles: append(many, "a/.gitattributes")}, "",
		"w cfg:file:", `w cfg:attributes["a"]`, `r cfg:attributes[""]`, `r cfg:attributes["a"]`, `r cfg:attributes["docs"]`)
	var deep []string
	for i := range maxFiles + 1 {
		deep = append(deep, fmt.Sprintf("%d/a.md", i))
	}
	check(t, Input{Base: plan(), Head: plan(), BaseConfig: base, HeadConfig: base, ChangedFiles: deep}, "", "w cfg:file:", "r cfg:attributes")
}

func TestOutputTargets(t *testing.T) {
	cfg := config(t, "main.tf", skew+`
locals { both = "${t.a.output}+${t.b.output}" }
output "both" { value = local.both }
output "other" { value = t.u.id }
output "module" { value = module.m["k"].out }
module "m" {
  source   = "./m"
  for_each = toset(["k"])
  v        = t.g.output
}
`, "m/main.tf", "variable \"v\" {}\nresource \"t\" \"r\" { input = var.v }\noutput \"out\" { value = t.r.id }",
		".terraform/modules/modules.json", `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"}]}`)
	instances := []string{"t.a", "t.b", "t.u", "t.g", `module.m["k"].t.r`}
	for written, want := range map[string]string{
		"t.a": "t.a t.b", "t.u": "t.u", "t.c": "", `module.m["k"].t.r`: `module.m["k"].t.r`, "t.a t.u": "t.a t.b t.u",
	} {
		got, err := OutputTargets(cfg, instances, strings.Fields(written))
		if err != nil || strings.Join(got, " ") != want {
			t.Errorf("written %s: targets %q, %v; want %q", written, got, err, want)
		}
	}
}
