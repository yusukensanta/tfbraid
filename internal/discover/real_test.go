package discover

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// groups is a configuration of "groups" and "rules": the input of a rule
// names the group that it belongs to, by ID.
const groups = `
resource "t" "group" { input = "g" }
resource "t" "rule" { input = t.group.id }
resource "t" "other" { input = t.group.id }

resource "t" "new_group" { input = "n" }
resource "t" "new_rule" { input = t.new_group.id }
locals { gid = t.new_group.id }
resource "t" "via_local" { input = local.gid }
module "m" {
  source = "./m"
  gid    = t.new_group.id
}

resource "t" "set" {
  count = 2
  input = "s"
}
resource "t" "of_set" { input = t.set[*].id }
resource "t" "of_both" { list = [t.group.id, t.new_group.id] }

resource "t" "mixed" { input = "${t.new_group.id}-${t.group.output}" }
data "d" "x" { arg = t.new_group.id }
resource "t" "via_data" { input = data.d.x.id }
resource "t" "each" {
  for_each = { a = t.new_group.id }
  input    = each.value
}
resource "t" "computed" {}
resource "t" "made_up" { input = uuid() }
resource "t" "named" { name = uuid() }
resource "t" "named" { name = "one" }
`

const groupPolicy = `
version: 1
rules:
  - type: t
    touches:
      - { attribute: input, as: t, mode: c }
      - { attribute: list, as: t, mode: c }
    natural_key: [name]
`

func realInput(t *testing.T, policy string, final ...*tfjson.ResourceChange) Input {
	t.Helper()
	cfg := config(t, "main.tf", groups, "m/main.tf", "variable \"gid\" {}\nresource \"t\" \"inner\" { input = var.gid }",
		".terraform/modules/modules.json", `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"}]}`)
	in := Input{Base: plan(), Head: plan(final), Final: plan(final), BaseConfig: cfg, HeadConfig: cfg}
	for _, rc := range final {
		if a, _ := action(rc); a != "" {
			in.Delta.Targets = append(in.Delta.Targets, rc.Address)
		}
	}
	slices.Sort(in.Delta.Targets)
	in.Delta.Targets = slices.Compact(in.Delta.Targets) // a deposed object has the address of the current one
	if policy != "" {
		p, err := verify.Parse([]byte(policy))
		if err != nil {
			t.Fatal(err)
		}
		in.Policy = p
	}
	return in
}

// values are the attributes of an instance of the test type. What the
// configuration does not set is null, as in a plan.
func values(set attrs) attrs {
	out := attrs{"input": nil, "list": nil, "name": nil}
	for k, v := range set {
		out[k] = v
	}
	return out
}

// create is a planned create. Attributes named in unknown are left out of the
// object and marked, as a plan does it; the ID is always among them.
func create(address string, set attrs, unknown ...string) *tfjson.ResourceChange {
	after, marks := values(set), attrs{"id": true}
	for _, name := range unknown {
		delete(after, name)
		marks[name] = true
	}
	c := change(address, nil, after)
	c.Change.AfterUnknown = marks
	return c
}

func existing(address, id string, set attrs) *tfjson.ResourceChange {
	v := values(set)
	v["id"] = id
	return change(address, v, v)
}

func realClaims(t *testing.T, in Input) []string {
	t.Helper()
	res, err := Footprint(in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := footprint.New(res.Claims); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range res.Claims {
		if c.Key == footprint.All {
			t.Fatalf("exclusive: %s", c.Reason)
		}
		if strings.HasPrefix(string(c.Key), "real:") {
			out = append(out, string(c.Mode)+" "+string(c.Key))
		}
	}
	return out
}

func TestFootprintRealKeys(t *testing.T) {
	group := existing("t.group", "g-1", attrs{"input": "g"})
	t.Run("a rule claims its group, in the mode of the policy", func(t *testing.T) {
		got := realClaims(t, realInput(t, groupPolicy, group, create("t.rule", attrs{"input": "g-1"})))
		if !slices.Equal(got, []string{"c real:test/t/g-1"}) {
			t.Errorf("%q", got)
		}
	})
	t.Run("two rules of one group, and the group itself, in one change", func(t *testing.T) {
		update := change("t.group", values(attrs{"id": "g-1", "input": "g"}), values(attrs{"id": "g-1", "input": "g2"}))
		got := realClaims(t, realInput(t, groupPolicy, update, create("t.rule", attrs{"input": "g-1"}), create("t.other", attrs{"input": "g-1"})))
		// The inputs of the group are values like any other to the test policy.
		want := []string{"c real:test/t/g", "c real:test/t/g-1", "w real:test/t/g-1", "c real:test/t/g2"}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%q, want %q", got, want)
		}
	})
	t.Run("without a rule a write claims itself, and its type once", func(t *testing.T) {
		update := change("t.rule", values(attrs{"id": "r-1", "input": "g-1"}), values(attrs{"id": "r-1", "input": "g-2"}))
		another := change("t.other", values(attrs{"id": "r-2", "input": "g-1"}), values(attrs{"id": "r-2", "input": "g-2"}))
		if got := realClaims(t, realInput(t, "", group, update, another)); !slices.Equal(got, []string{"c real:test/t/*", "w real:test/t/r-1", "w real:test/t/r-2"}) {
			t.Errorf("%q", got)
		}
	})
	t.Run("natural key", func(t *testing.T) {
		got := realClaims(t, realInput(t, groupPolicy, create("t.named", attrs{"name": "one"})))
		if !slices.Equal(got, []string{"w real:test/t/name=one"}) {
			t.Errorf("%q", got)
		}
	})
	t.Run("what does not change is not claimed", func(t *testing.T) {
		if got := realClaims(t, realInput(t, groupPolicy, group, existing("t.rule", "r-1", attrs{"input": "g-1"}))); len(got) != 0 {
			t.Errorf("%q", got)
		}
	})
}

// A claim on a real object says which writes make it, for the report of a
// conflict (13.5): every one of them, whatever the order of the plan. Claims
// on addresses and on what is read say nothing of the kind.
func TestFootprintRealKeysNameTheirWrites(t *testing.T) {
	update := change("t.group", values(attrs{"id": "g-1", "input": "g"}), values(attrs{"id": "g-1", "input": "g2"}))
	// A second address for the object of the first: both claim it for writing.
	twin := change("t.new_group", values(attrs{"id": "g-1"}), values(attrs{"id": "g-1", "name": "n"}))
	rules := []*tfjson.ResourceChange{create("t.rule", attrs{"input": "g-1"}), create("t.other", attrs{"input": "g-1"})}
	for _, final := range [][]*tfjson.ResourceChange{
		{update, twin, rules[0], rules[1]}, {rules[1], twin, rules[0], update},
	} {
		res, err := Footprint(realInput(t, groupPolicy, final...))
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, c := range res.Claims {
			if strings.HasPrefix(string(c.Key), "real:") {
				got[string(c.Mode)+" "+string(c.Key)] = strings.Join(c.Addresses, " ")
			} else if c.Addresses != nil {
				t.Errorf("%s %s names the writes %q", c.Mode, c.Key, c.Addresses)
			}
		}
		want := map[string]string{
			"w real:test/t/g-1":    "t.group t.new_group",
			"c real:test/t/g-1":    "t.other t.rule",
			"c real:test/t/g":      "t.group",
			"c real:test/t/g2":     "t.group",
			"w real:test/t/name=n": "t.new_group",
		}
		if len(got) != len(want) {
			t.Errorf("claims %q, want %q", got, want)
		}
		for key, addresses := range want {
			if got[key] != addresses {
				t.Errorf("%s is the claim of %q, want %q", key, got[key], addresses)
			}
		}
	}
	// They are not part of what a coordinator stores.
	doc, err := json.Marshal(footprint.Claim{Key: "real:test/t/g-1", Mode: footprint.Write, Addresses: []string{"t.group"}})
	if err != nil || strings.Contains(string(doc), "t.group") {
		t.Errorf("%s, %v", doc, err)
	}
}

// A value that the plan does not know needs no key only if nothing but the
// plan's own creates and replacements decides it (13.5). Everything else
// takes the whole state.
func TestFootprintRealKeysUnknown(t *testing.T) {
	group := existing("t.group", "g-1", attrs{"input": "g"})
	newGroup := create("t.new_group", attrs{"input": "n"})
	set := []*tfjson.ResourceChange{create("t.set[0]", attrs{"input": "s"}), create("t.set[1]", attrs{"input": "s"})}
	updated := change("t.group", values(attrs{"id": "g-1", "input": "g", "output": "g"}), values(attrs{"id": "g-1", "input": "g2"}))
	updated.Change.AfterUnknown = attrs{"output": true}
	replaced := change("t.new_group", values(attrs{"id": "n-1", "input": "n"}), values(attrs{"input": "n2"}))
	replaced.Change.Actions = tfjson.Actions{tfjson.ActionDelete, tfjson.ActionCreate}
	replaced.Change.AfterUnknown = attrs{"id": true}
	// The same, of an object whose ID the plan does not have, or must not show.
	replace := func(before attrs) *tfjson.ResourceChange {
		c := change("t.new_group", values(before), values(attrs{"input": "n2"}))
		c.Change.Actions = tfjson.Actions{tfjson.ActionCreate, tfjson.ActionDelete}
		c.Change.AfterUnknown = attrs{"id": true}
		return c
	}
	hidden := replace(attrs{"id": "n-1", "input": "n"})
	hidden.Change.BeforeSensitive = attrs{"id": true}
	// A rule that exists and moves with its group to the new object.
	moved := change("t.new_rule", values(attrs{"id": "r-1", "input": "n-1"}), values(attrs{"id": "r-1"}))
	moved.Change.AfterUnknown = attrs{"input": true}
	deposed := change("t.new_group", values(attrs{"id": "n-0", "input": "n"}), nil)
	deposed.DeposedKey = "00000001"
	partly := create("t.of_both", attrs{"list": []any{"g-1", nil}})
	partly.Change.AfterUnknown = attrs{"id": true, "list": []any{false, true}}

	for _, tt := range []struct {
		name  string
		final []*tfjson.ResourceChange
		want  []string // the real keys beside those of t.new_group and t.set
	}{
		{"the group is created by the same plan", []*tfjson.ResourceChange{newGroup, create("t.new_rule", nil, "input")}, nil},
		{"through a local", []*tfjson.ResourceChange{newGroup, create("t.via_local", nil, "input")}, nil},
		{"through a module variable", []*tfjson.ResourceChange{newGroup, create("module.m.t.inner", nil, "input")}, nil},
		{"every instance is created", append(slices.Clone(set), create("t.of_set", nil, "input")), nil},
		{"a list: the known element is claimed", []*tfjson.ResourceChange{group, newGroup, partly}, []string{"c real:test/t/g-1"}},
		// A replacement makes a new object, too, and holds the old one: the
		// group claims its old ID for writing, and the rule nothing.
		{"the group is replaced by the same plan", []*tfjson.ResourceChange{replaced, create("t.new_rule", nil, "input")}, []string{"w real:test/t/n-1"}},
		{"through a module variable, of a replaced group", []*tfjson.ResourceChange{replaced, create("module.m.t.inner", nil, "input")}, []string{"w real:test/t/n-1"}},
		{"a rule that exists claims the group that it leaves", []*tfjson.ResourceChange{replaced, moved},
			[]string{"c real:test/t/n-1", "w real:test/t/n-1", "w real:test/t/r-1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := slices.DeleteFunc(realClaims(t, realInput(t, groupPolicy, tt.final...)), func(c string) bool {
				return c == "c real:test/t/n" || c == "c real:test/t/n2" || c == "c real:test/t/s"
			})
			if !slices.Equal(got, tt.want) {
				t.Errorf("%q, want %q", got, tt.want)
			}
		})
	}

	for _, tt := range []struct {
		name  string
		final []*tfjson.ResourceChange
		want  string
	}{
		{"the source is not in the plan", []*tfjson.ResourceChange{create("t.new_rule", nil, "input")}, "t.new_rule: input is not known"},
		// A replacement counts only while its own write holds the old
		// object: without an ID that the plan knows, nothing does.
		{"the source is replaced and has no ID", []*tfjson.ResourceChange{replace(attrs{"input": "n"}), create("t.new_rule", nil, "input")}, "t.new_rule: input is not known"},
		{"the source is replaced and its ID is empty", []*tfjson.ResourceChange{replace(attrs{"id": "", "input": "n"}), create("t.new_rule", nil, "input")},
			"t.new_rule: input is not known"},
		{"the source is replaced and its ID is sensitive", []*tfjson.ResourceChange{hidden, create("t.new_rule", nil, "input")}, "t.new_group: id is sensitive"},
		{"the source is replaced, and an older object of it is deleted", []*tfjson.ResourceChange{replaced, deposed, create("t.new_rule", nil, "input")},
			"t.new_rule: input is not known"},
		{"one source is replaced, one is updated", []*tfjson.ResourceChange{replaced, updated, create("t.mixed", nil, "input")}, "t.mixed: input is not known"},
		{"one source is created, one is updated", []*tfjson.ResourceChange{newGroup, updated, create("t.mixed", nil, "input")}, "t.mixed: input is not known"},
		{"one instance exists", []*tfjson.ResourceChange{set[0], existing("t.set[1]", "s-1", attrs{"input": "s"}), create("t.of_set", nil, "input")}, ""},
		{"one instance is deleted", []*tfjson.ResourceChange{set[0], change("t.set[1]", values(attrs{"id": "s-1"}), nil), create("t.of_set", nil, "input")},
			"t.of_set: input is not known"},
		{"through a data source", []*tfjson.ResourceChange{newGroup, create("t.via_data", nil, "input")}, "t.via_data: input is not known"},
		{"through each.value", []*tfjson.ResourceChange{newGroup, create(`t.each["a"]`, nil, "input")}, `t.each["a"]: input is not known`},
		{"the configuration does not set it", []*tfjson.ResourceChange{newGroup, create("t.computed", nil, "input")}, "t.computed: input is not known"},
		{"a function makes it up", []*tfjson.ResourceChange{newGroup, create("t.made_up", nil, "input")}, "t.made_up: input is not known"},
		// The provider makes such a name up, so it is new: no key is needed.
		{"a natural key that nothing sets", []*tfjson.ResourceChange{create("t.computed", nil, "name")}, ""},
		{"a natural key that the configuration sets to what nobody knows", []*tfjson.ResourceChange{create("t.named", nil, "name")}, "t.named: name is not known"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := realInput(t, groupPolicy, tt.final...)
			res, err := Footprint(in)
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == "" {
				// An instance that the plan leaves alone has known values, so
				// the unknown one comes from the instance that is created.
				if res.Claims[0].Key == footprint.All {
					t.Errorf("exclusive: %s", res.Claims[0].Reason)
				}
				return
			}
			if len(res.Claims) == 0 || res.Claims[0].Key != footprint.All || res.Claims[0].Mode != footprint.Write ||
				!strings.Contains(res.Claims[0].Reason, tt.want) {
				t.Fatalf("claims = %+v, want the whole state because %q", res.Claims, tt.want)
			}
			// Beside the whole state only the addresses that are written.
			var rest []string
			for _, c := range res.Claims[1:] {
				rest = append(rest, string(c.Key))
			}
			slices.Sort(rest)
			var want []string
			for _, a := range in.Delta.Targets {
				want = append(want, "addr:"+a)
			}
			if !slices.Equal(rest, want) {
				t.Errorf("beside the whole state: %q, want %q", rest, want)
			}
			if _, err := footprint.New(res.Claims); err != nil {
				t.Error(err)
			}
		})
	}
}

// Two types for one kind of object (13.4, `same_as`): a create of the second
// type runs beside others, and a change of it meets a child of the first.
func TestFootprintRealKeysSameAs(t *testing.T) {
	const sameAs = groupPolicy + "  - type: u\n    same_as: t\n"
	// What the rules said before the field: a touch on the type's own ID.
	const byTouch = groupPolicy + "  - type: u\n    touches:\n      - { attribute: id, as: t, mode: w }\n"
	created := create("u.alias", nil)
	if got := realClaims(t, realInput(t, sameAs, created)); len(got) != 0 {
		t.Errorf("a create claims %q; its object has no identity yet", got)
	}
	res, err := Footprint(realInput(t, byTouch, created))
	if err != nil {
		t.Fatal(err)
	}
	if res.Claims[0].Key != footprint.All || !strings.Contains(res.Claims[0].Reason, "u.alias: id is not known") {
		t.Errorf("with a touch on its own ID a create must take the whole state: %+v", res.Claims)
	}

	update := change("u.alias", values(attrs{"id": "g-1", "input": "a"}), values(attrs{"id": "g-1", "input": "b"}))
	for _, policy := range []string{sameAs, byTouch} {
		if got := realClaims(t, realInput(t, policy, update)); !slices.Contains(got, "w real:test/t/g-1") {
			t.Errorf("an update does not claim the object under the other type: %q", got)
		}
	}
	// Under its own name as well, for what was reserved before the field.
	if got := realClaims(t, realInput(t, sameAs, update)); !slices.Contains(got, "w real:test/u/g-1") {
		t.Errorf("no key under the type's own name: %q", got)
	}
	mine, err := Footprint(realInput(t, sameAs, update))
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := Footprint(realInput(t, sameAs, existing("t.group", "g-1", attrs{"input": "g"}), create("t.rule", attrs{"input": "g-1"})))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := footprint.New(mine.Claims)
	b, _ := footprint.New(theirs.Claims)
	if cs := footprint.Conflicts(a, b); len(cs) != 1 || cs[0].Code != footprint.RealResource || cs[0].Mine.Key != "real:test/t/g-1" {
		t.Errorf("an update of the second type and a rule of the object under the first: %+v", cs)
	}
}

// A rule of a group that the same change replaces needs no key for the new
// group. Whoever touches the old group still meets the change, because the
// replacement holds the old group for writing (13.5).
func TestFootprintRealKeysOfAReplacedParent(t *testing.T) {
	replaced := change("t.new_group", values(attrs{"id": "n-1", "input": "n"}), values(attrs{"input": "n2"}))
	replaced.Change.Actions = tfjson.Actions{tfjson.ActionDelete, tfjson.ActionCreate}
	replaced.Change.AfterUnknown = attrs{"id": true}
	mine, err := Footprint(realInput(t, groupPolicy, replaced, create("t.new_rule", nil, "input")))
	if err != nil {
		t.Fatal(err)
	}
	if mine.Claims[0].Key == footprint.All {
		t.Fatalf("exclusive: %s", mine.Claims[0].Reason)
	}
	a, err := footprint.New(mine.Claims)
	if err != nil {
		t.Fatal(err)
	}
	old := existing("t.new_group", "n-1", attrs{"input": "n"})
	for name, tt := range map[string]struct {
		final []*tfjson.ResourceChange
		want  string
	}{
		// Planned on the base branch, where the group is not replaced.
		"another rule of the old group":       {[]*tfjson.ResourceChange{old, create("t.via_local", attrs{"input": "n-1"})}, "c real:test/t/n-1"},
		"a change of the old group itself":    {[]*tfjson.ResourceChange{change("t.new_group", values(attrs{"id": "n-1", "input": "n"}), values(attrs{"id": "n-1", "input": "n3"}))}, "w real:test/t/n-1"},
		"the old group under another address": {[]*tfjson.ResourceChange{old, change("t.computed", values(attrs{"id": "n-1"}), values(attrs{"id": "n-1", "name": "x"}))}, "w real:test/t/n-1"},
	} {
		theirs, err := Footprint(realInput(t, groupPolicy, tt.final...))
		if err != nil {
			t.Fatal(err)
		}
		b, err := footprint.New(theirs.Claims)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, c := range footprint.Conflicts(b, a) {
			if c.Code == footprint.RealResource && string(c.Mine.Mode)+" "+string(c.Mine.Key) == tt.want && c.Theirs.Key == "real:test/t/n-1" && c.Theirs.Mode == footprint.Write {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: no conflict of %s with the replacement, which holds the old group", name, tt.want)
		}
	}
	// A rule of another group runs beside it.
	other, err := Footprint(realInput(t, groupPolicy, existing("t.group", "g-1", attrs{"input": "g"}), create("t.rule", attrs{"input": "g-1"})))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := footprint.New(other.Claims)
	if cs := footprint.Conflicts(b, a); len(cs) != 0 {
		t.Errorf("a rule of another group: %+v", cs)
	}
}

// A sensitive value is not made into a key, and the reason does not show it.
func TestFootprintRealKeysSensitive(t *testing.T) {
	const secret = "hunter2-secret"
	rule := create("t.rule", attrs{"input": secret})
	rule.Change.AfterSensitive = attrs{"input": true}
	other := create("t.named", attrs{"name": "one"})
	res, err := Footprint(realInput(t, groupPolicy, rule, other))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Claims) != 3 || res.Claims[0].Key != footprint.All || !strings.Contains(res.Claims[0].Reason, "t.rule: input is sensitive") {
		t.Fatalf("claims = %+v", res.Claims)
	}
	for _, c := range res.Claims {
		if strings.Contains(string(c.Key)+c.Reason, secret) {
			t.Errorf("the value is in the claim %+v", c)
		}
	}
	// Several writes without keys: one reason, and how many more.
	second := create("t.other", attrs{"input": secret})
	second.Change.AfterSensitive = attrs{"input": true}
	res, err = Footprint(realInput(t, groupPolicy, rule, second))
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Claims[0].Reason; got != "t.other: input is sensitive, and keys are published, and 1 more" {
		t.Errorf("reason = %q", got)
	}
}

// A rule that names what the planned objects of its type do not have: the
// change takes the whole state, as before, and the result says which rule
// and attribute, once, for every write that it was found for (13.5).
func TestFootprintUnfitRules(t *testing.T) {
	const policy = `
version: 1
rules:
  - type: t
    touches:
      - { attribute: input, as: t, mode: c }
      - { attribute: parent_id, as: t, mode: c }
    natural_key: [title]
  - type: u
    touches:
      - { attribute: input, as: t, mode: c }
`
	rule, other := create("t.rule", attrs{"input": "g-1"}), create("t.other", attrs{"input": "g-1"})
	fits := create("u.alias", attrs{"input": "g-1"})
	res, err := Footprint(realInput(t, policy, rule, fits, other))
	if err != nil {
		t.Fatal(err)
	}
	if res.Claims[0].Key != footprint.All || !strings.Contains(res.Claims[0].Reason, "is named by the policy, and the planned object does not fit that path") {
		t.Fatalf("claims = %+v, want the whole state because the rule does not fit", res.Claims)
	}
	want := []Unfit{
		{Type: "t", Attribute: "parent_id", Addresses: []string{"t.other", "t.rule"}},
		{Type: "t", Attribute: "title", Addresses: []string{"t.other", "t.rule"}},
	}
	if !reflect.DeepEqual(res.Unfit, want) {
		t.Errorf("unfit = %+v, want %+v", res.Unfit, want)
	}

	for name, in := range map[string]Input{
		"a policy that fits":          realInput(t, groupPolicy, rule, other),
		"no policy":                   realInput(t, "", rule),
		"a value that is not known":   realInput(t, groupPolicy, create("t.new_rule", nil, "input")),
		"only a type whose rule fits": realInput(t, policy, fits),
	} {
		res, err := Footprint(in)
		if err != nil {
			t.Fatal(err)
		}
		if res.Unfit != nil {
			t.Errorf("%s: unfit = %+v", name, res.Unfit)
		}
	}
	// A change that is exclusive for a reason of its own is not looked at:
	// its reason is told already, and the rule is found once that is gone.
	in := realInput(t, policy, rule)
	in.Delta.Exclusive = "provider block changed"
	if res, err := Footprint(in); err != nil || res.Unfit != nil || res.Claims[0].Reason != "provider block changed" {
		t.Errorf("%+v, %v", res, err)
	}
}

// A change that needs the whole state for another reason gets no real keys.
func TestFootprintRealKeysBesideExclusive(t *testing.T) {
	in := realInput(t, groupPolicy, create("t.rule", attrs{"input": "g-1"}))
	in.Delta.Exclusive = "provider block changed"
	res, err := Footprint(in)
	if err != nil {
		t.Fatal(err)
	}
	if got := keys(res.Claims); !slices.Equal(got, []string{"w *", "w addr:t.rule"}) || res.Claims[0].Reason != "provider block changed" {
		t.Errorf("%q, %q", got, res.Claims[0].Reason)
	}
}

// The references of a resource are kept by argument and block.
func TestLoadAttributes(t *testing.T) {
	cfg := config(t, "main.tf", `
resource "t" "r" {
  a          = "${t.x.id}-${local.l}"
  b          = "literal"
  depends_on = [t.y]
  nested {
    c = t.z.id
  }
  dynamic "made" {
    for_each = t.w
    content {
      d = made.value.id
    }
  }
}`)
	sym := cfg[""].Symbols["t.r"]
	got := map[string]string{}
	for name, list := range sym.Attrs {
		var parts []string
		for _, r := range list {
			parts = append(parts, r.Root+"."+strings.Join(r.Path, "."))
		}
		slices.Sort(parts)
		got[name] = strings.Join(parts, " ")
	}
	want := map[string]string{"a": "local.l t.x.id", "b": "", "nested": "t.z.id", "made": "made.value.id t.w"}
	if len(got) != len(want) {
		t.Errorf("attributes = %q, want %q", got, want)
	}
	for name, w := range want {
		if g, ok := got[name]; !ok || g != w {
			t.Errorf("%s: %q, want %q", name, g, w)
		}
	}
}

// A name that the configuration sets to nothing, as `name = var.x ? null : ...`
// does, is one that the provider makes up, and a creation needs no key for it.
// That is certain only if everything that the expression reads is certain to be
// known. Every other form takes the whole state, as before.
func TestFootprintNameThatComesToNothing(t *testing.T) {
	const child = `
variable "name" { default = null }
variable "known" { default = null }
variable "changed" { default = null }
variable "each" { default = null }
variable "from_default" { default = null }
variable "needed" {}
variable "secret" {
  default   = null
  sensitive = true
}
variable "options" {
  type    = object({ name = optional(string), prefix = optional(bool, true) })
  default = {}
}
resource "t" "a" { name = var.name }
resource "t" "b" { name = var.known }
resource "t" "c" { name = var.changed }
resource "t" "d" { name = var.each }
resource "t" "e" { name = var.from_default }
resource "t" "f" { name = var.options.prefix ? null : var.options.name }
resource "t" "g" { name = var.secret }
resource "t" "h" { name = var.needed }
output "known" { value = var.name }
output "changed" { value = var.changed }
output "secret" {
  value     = var.name
  sensitive = true
}
`
	const root = `
variable "x" { default = true }
variable "secret" {
  default   = true
  sensitive = true
}
variable "passing" {
  default   = true
  ephemeral = true
}
variable "list" { default = [] }
locals {
  none   = var.x ? null : "n"
  deep   = local.none
  late   = var.x ? null : uuid()
  circle = local.circle
}
resource "t" "known" { input = "k" }
resource "t" "source" { input = "s" }
resource "t" "veiled" { input = "v" }
resource "t" "null" { name = null }
resource "t" "empty" { name = "" }
resource "t" "cond" { name = var.x ? null : "n" }
resource "t" "local" { name = local.deep }
resource "t" "function" { name = var.x ? null : lower(format("%s-%s", "a", terraform.workspace)) }
resource "t" "reads_known" { name = t.known.input == "k" ? null : "n" }
resource "t" "each" {
  for_each = { a = var.x ? null : "n" }
  name     = each.value
}
resource "t" "each_key" {
  for_each = { a = t.source.output }
  name     = each.key == "a" ? null : "n"
}
resource "t" "counted" {
  count = 1
  name  = count.index == 0 ? null : "n"
}
resource "t" "output" { name = module.one.known }
resource "t" "keyed_output" { name = module.m["k"].known }

resource "t" "reads_changed" { name = t.source.input == "s" ? null : "n" }
resource "t" "reads_missing" { name = t.gone.input == "s" ? null : "n" }
resource "t" "gone" { input = "g" }
resource "t" "reads_whole" { name = t.known == null ? null : "n" }
resource "t" "reads_veiled" { name = t.veiled.input == "v" ? null : "n" }
resource "t" "reads_data" { name = data.d.x.id }
resource "t" "timestamp" { name = var.x ? null : timestamp() }
resource "t" "uuid" { name = local.late }
resource "t" "bcrypt" { name = var.x ? null : bcrypt("a") }
resource "t" "template" { name = templatefile("${path.module}/t.tftpl", {}) }
resource "t" "file" { name = var.x ? null : file("${path.module}/t.tftpl") }
resource "t" "provider_function" { name = provider::p::f(1) }
resource "t" "sensitive_function" { name = var.x ? null : sensitive("n") }
resource "t" "secret_variable" { name = var.secret ? null : "n" }
resource "t" "ephemeral_variable" { name = var.passing ? null : "n" }
resource "t" "ephemeral_resource" { name = ephemeral.e.x.id }
resource "t" "splat" { name = length(t.known[*].input) == 1 ? null : "n" }
resource "t" "loop" { name = length([for v in var.list : v if v != var.x]) == 0 ? null : "n" }
resource "t" "nested_loop" { name = length([for v in var.list : [for w in v : "${v}-${w}" if local.none == null]]) == 0 ? null : "n" }
resource "t" "shadowed" { name = length({ for t, local in var.list : t => local.late if local.source != null }) == 0 ? null : "n" }
resource "t" "each_of_a_loop" {
  for_each = { for k, v in { a = { kind = "x" } } : k => v if var.x }
  name     = try(each.value.kind, "y") == "x" ? lookup(each.value, "name", null) : null
}
resource "t" "loop_over_changed" { name = length([for v in t.source.output : 1]) == 0 ? null : "n" }
resource "t" "loop_if_changed" { name = length([for v in var.list : v if t.source.output == v]) == 0 ? null : "n" }
resource "t" "loop_of_changed" { name = length([for v in var.list : t.source.output]) == 0 ? null : "n" }
resource "t" "loop_with_uuid" { name = length({ for v in var.list : uuid() => v }) == 0 ? null : "n" }
resource "t" "loop_in_changed" { name = length([for v in var.list : [for w in t.source.output : w]]) == 0 ? null : "n" }
resource "t" "outside_its_loop" { name = length([for t in var.list : t]) == 0 && t.source.output == "s" ? null : "n" }
resource "t" "each_of_a_changed_loop" {
  for_each = { for k, v in { a = "x" } : k => t.source.output }
  name     = each.value
}
resource "t" "computed_index" { name = { a = null }[var.x ? "a" : "b"] }
resource "t" "circle" { name = local.circle }
resource "t" "undefined" { name = local.nowhere }
resource "t" "each_changed" {
  for_each = { a = t.source.output }
  name     = each.value
}
resource "t" "changed_output" { name = module.m["k"].changed }
resource "t" "secret_output" { name = module.one.secret }
resource "t" "whole_module" { name = module.one == null ? null : "n" }
resource "t" "no_output" { name = module.one.nowhere }
data "d" "x" { arg = "a" }
module "one" {
  source = "./m"
  needed = null
}
module "m" {
  source   = "./m"
  for_each = { k = t.source.output }
  name     = var.x ? null : "n"
  known    = t.known.input == "k" ? null : "n"
  changed  = t.source.output
  each     = each.value
}
`
	cfg := config(t, "main.tf", root, "m/main.tf", child, "t.tftpl", "${timestamp()}",
		".terraform/modules/modules.json", `{"Modules":[{"Key":"","Dir":"."},{"Key":"one","Dir":"m"},{"Key":"m","Dir":"m"}]}`)
	policy, err := verify.Parse([]byte("version: 1\nrules:\n  - type: t\n    natural_key: [name]\n"))
	if err != nil {
		t.Fatal(err)
	}
	known := existing("t.known", "k-1", attrs{"input": "k"})
	source := change("t.source", values(attrs{"id": "s-1", "input": "s"}), values(attrs{"id": "s-1", "input": "s2"}))
	source.Change.AfterUnknown = attrs{"output": true}
	hidden := existing("t.veiled", "v-1", attrs{"input": "v"})
	hidden.Change.AfterSensitive = attrs{"input": true}
	whole := func(rc *tfjson.ResourceChange) (bool, string) {
		t.Helper()
		if after, ok := rc.Change.After.(attrs); ok {
			after["name_prefix"] = nil // the type has it
		}
		final := []*tfjson.ResourceChange{known, source, hidden, rc}
		in := Input{Base: plan(), Head: plan(final), Final: plan(final), BaseConfig: cfg, HeadConfig: cfg, Policy: policy}
		in.Delta.Targets = []string{"t.source", rc.Address}
		slices.Sort(in.Delta.Targets)
		res, err := Footprint(in)
		if err != nil {
			t.Fatalf("%s: %v", rc.Address, err)
		}
		return res.Claims[0].Key == footprint.All, res.Claims[0].Reason
	}
	for want, addresses := range map[bool][]string{
		false: {
			"t.null", "t.empty", "t.cond", "t.local", "t.function", "t.reads_known", `t.each["a"]`, `t.each_key["a"]`, "t.counted[0]", "t.output",
			"t.loop", "t.nested_loop", "t.shadowed", `t.each_of_a_loop["a"]`, "t.keyed_output",
			`module.m["k"].t.a`, `module.m["k"].t.b`, `module.m["k"].t.e`, `module.m["k"].t.f`, "module.one.t.a", "module.one.t.h",
		},
		true: {
			"t.reads_changed", "t.reads_missing", "t.reads_whole", "t.reads_veiled", "t.reads_data", "t.timestamp", "t.uuid", "t.bcrypt", "t.template", "t.file",
			"t.provider_function", "t.sensitive_function", "t.secret_variable", "t.ephemeral_variable", "t.ephemeral_resource", "t.splat",
			"t.loop_over_changed", "t.loop_if_changed", "t.loop_of_changed", "t.loop_with_uuid", "t.loop_in_changed", "t.outside_its_loop",
			`t.each_of_a_changed_loop["a"]`,
			"t.computed_index", "t.circle", "t.undefined", `t.each_changed["a"]`, "t.changed_output", "t.secret_output", "t.whole_module", "t.no_output",
			`module.m["k"].t.c`, `module.m["k"].t.d`, `module.m["k"].t.g`, `module.m["k"].t.h`,
		},
	} {
		for _, address := range addresses {
			if got, why := whole(create(address, nil, "name")); got != want {
				t.Errorf("%s: the whole state: %t (%s), want %t", address, got, why, want)
			}
		}
	}
	// What makes no new object, or one that is there already.
	update := change("t.cond", values(attrs{"id": "c-1", "name": "n"}), values(attrs{"id": "c-1"}))
	update.Change.AfterUnknown = attrs{"name": true}
	imported := create("t.cond", nil, "name")
	imported.Change.Importing = &tfjson.Importing{ID: "c-1"}
	for name, rc := range map[string]*tfjson.ResourceChange{"an update": update, "an import": imported} {
		if got, _ := whole(rc); !got {
			t.Errorf("%s: the name counts as made up", name)
		}
	}
	replaced := change("t.cond", values(attrs{"id": "c-1", "name": "n"}), values(nil))
	replaced.Change.Actions = tfjson.Actions{tfjson.ActionDelete, tfjson.ActionCreate}
	replaced.Change.AfterUnknown = attrs{"id": true, "name": true}
	if got, why := whole(replaced); got {
		t.Errorf("a replacement: %s", why)
	}
}

// The usual module for VPC endpoints: an interface endpoint has no route tables,
// which its configuration says with a loop and a condition. Its creation is as
// narrow as it was before the rule named them, and a gateway endpoint claims them.
func TestFootprintOfAModuleForEndpoints(t *testing.T) {
	const child = `
variable "endpoints" { default = {} }
resource "aws_vpc_endpoint" "this" {
  for_each        = { for k, v in var.endpoints : k => v if lookup(v, "create", true) }
  vpc_id          = "vpc-1"
  route_table_ids = try(each.value.service_type, "Interface") == "Gateway" ? lookup(each.value, "route_table_ids", null) : null
}
`
	load := func(tables string) Config {
		return config(t, "main.tf", `
module "endpoints" {
  source = "./m"
  endpoints = {
    s3  = { service_type = "Gateway", route_table_ids = `+tables+` }
    ec2 = { service_type = "Interface" }
  }
}
data "d" "x" {}
`, "m/main.tf", child, ".terraform/modules/modules.json", `{"Modules":[{"Key":"","Dir":"."},{"Key":"endpoints","Dir":"m"}]}`)
	}
	policy, err := verify.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	endpoint := func(key string, after attrs, unknown attrs) *tfjson.ResourceChange {
		rc := change(`module.endpoints.aws_vpc_endpoint.this["`+key+`"]`, nil, after)
		rc.Change.AfterUnknown = unknown
		return rc
	}
	claims := func(cfg Config, final ...*tfjson.ResourceChange) string {
		in := Input{Base: plan(), Head: plan(final), Final: plan(final), BaseConfig: cfg, HeadConfig: cfg, Policy: policy}
		for _, rc := range final {
			in.Delta.Targets = append(in.Delta.Targets, rc.Address)
		}
		res, err := Footprint(in)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range res.Claims {
			if c.Key == footprint.All {
				return c.Reason
			}
			if strings.HasPrefix(string(c.Key), "real:") {
				out = append(out, string(c.Mode)+" "+string(c.Key)[len("real:test/"):])
			}
		}
		return strings.Join(out, ", ")
	}
	none := endpoint("ec2", attrs{"vpc_id": "vpc-1"}, attrs{"id": true, "arn": true, "route_table_ids": true})
	if got := claims(load(`["rtb-1"]`), none); got != "c aws_vpc/vpc-1" {
		t.Errorf("an interface endpoint: %s", got)
	}
	gateway := endpoint("s3", attrs{"vpc_id": "vpc-1", "route_table_ids": []any{"rtb-1"}}, attrs{"id": true, "arn": true})
	if got := claims(load(`["rtb-1"]`), gateway); got != "c aws_route_table/rtb-1, c aws_vpc/vpc-1" {
		t.Errorf("a gateway endpoint: %s", got)
	}
	// A replacement in either order leaves the tables that it had, and names none.
	for _, order := range []tfjson.Actions{{tfjson.ActionDelete, tfjson.ActionCreate}, {tfjson.ActionCreate, tfjson.ActionDelete}} {
		replaced := change(none.Address, attrs{"id": "vpce-1", "arn": nil, "vpc_id": "vpc-1", "route_table_ids": []any{"rtb-9"}}, attrs{"vpc_id": "vpc-1"})
		replaced.Change.Actions, replaced.Change.AfterUnknown = order, attrs{"id": true, "arn": true, "route_table_ids": true}
		if got := claims(load(`["rtb-1"]`), replaced); got != "c aws_route_table/rtb-9, c aws_vpc/vpc-1, w aws_vpc_endpoint/vpce-1" {
			t.Errorf("a replacement, %v: %s", order, got)
		}
	}
	update := change(none.Address, attrs{"id": "vpce-1", "arn": nil, "vpc_id": "vpc-1", "route_table_ids": []any{"rtb-9"}}, attrs{"id": "vpce-1", "arn": nil, "vpc_id": "vpc-1"})
	update.Change.AfterUnknown = attrs{"route_table_ids": true}
	if got := claims(load(`["rtb-1"]`), update); !strings.Contains(got, "route_table_ids is not known") {
		t.Errorf("an update that does not know the tables: %s", got)
	}
	// Where the tables come from a data source, nobody can say what is unknown.
	if got := claims(load("data.d.x.ids"), endpoint("ec2", attrs{"vpc_id": "vpc-1"}, attrs{"id": true, "arn": true, "route_table_ids": true})); !strings.Contains(got, "route_table_ids is not known") {
		t.Errorf("tables from a data source: %s", got)
	}
}
