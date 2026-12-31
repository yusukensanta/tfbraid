package tx

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// groupPolicy makes the built-in resource stand for groups and their rules:
// the input of a rule is the ID of its group, which several rules may change
// together, and triggers_replace is the name that an object has before it
// exists.
const groupPolicy = `version: 1
rules:
  - type: terraform_data
    touches:
      - { attribute: input, as: terraform_data, mode: c }
    natural_key: [triggers_replace]
`

func data(name, body string) map[string]string {
	return map[string]string{name + ".tf": `resource "terraform_data" "` + name + `" { ` + body + ` }`}
}

// id returns the ID that a resource of the fixture has in the state.
func (f *fixture) id(name string) string {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.root, "terraform.tfstate"))
	if err != nil {
		f.t.Fatal(err)
	}
	var st struct {
		Resources []struct {
			Name      string
			Instances []struct{ Attributes struct{ ID string } }
		}
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		f.t.Fatal(err)
	}
	for _, r := range st.Resources {
		if r.Name == name && len(r.Instances) == 1 && r.Instances[0].Attributes.ID != "" {
			return r.Instances[0].Attributes.ID
		}
	}
	f.t.Fatalf("the state has no %s", name)
	return ""
}

// realKeys lists the claims of a plan on real objects as "mode key".
func realKeys(rep report.Report) []string {
	var out []string
	for _, k := range rep.Footprint {
		if strings.HasPrefix(k.Key, "real:") {
			out = append(out, k.Mode+" "+k.Key)
		}
	}
	return out
}

// Two changes to one real object under different addresses are found
// (DESIGN.md 13.5, layer 1): the keys come from planned values and the policy
// of the base commit.
func TestPlanRealObjects(t *testing.T) {
	files := map[string]string{policyFile: groupPolicy}
	for _, name := range []string{"group", "other"} {
		files[name+".tf"] = data(name, `input = "`+name+`0"`)[name+".tf"]
	}
	f := newFixture(t, ".", "", files)
	group, other := "real:terraform/terraform_data/"+f.id("group"), "real:terraform/terraform_data/"+f.id("other")

	f.branch("rule1", data("rule1", "input = terraform_data.group.id"))
	f.branch("rule2", data("rule2", "input = terraform_data.group.id"))
	f.branch("elsewhere", data("rule3", "input = terraform_data.other.id"))
	f.branch("group", data("group", `input = "group1"`))
	f.branch("name1", data("name1", `triggers_replace = "the-name"`))
	f.branch("name2", data("name2", `triggers_replace = "the-name"`))
	f.branch("name3", data("name3", `triggers_replace = "another-name"`))
	// A group and its rule in one change: nobody else can refer to the group.
	f.branch("own", map[string]string{"own.tf": `resource "terraform_data" "group2" { input = "group2" }
resource "terraform_data" "rule4" { input = terraform_data.group2.id }`})
	// A rule whose group the plan cannot tell: the output of the group is
	// not known while the group changes.
	f.branch("untold", map[string]string{
		"group.tf": data("group", `input = "group1"`)["group.tf"],
		"rule5.tf": data("rule5", "input = terraform_data.group.output")["rule5.tf"],
	})
	// A pull request that takes the rules away for itself.
	weaker := data("rule6", "input = terraform_data.group.id")
	weaker[policyFile] = "version: 1\nrules:\n  - type: terraform_data\n"
	f.branch("weaker", weaker)

	plans := map[string]report.Report{}
	for _, name := range []string{"rule1", "rule2", "elsewhere", "group", "name1", "name2", "name3", "own", "untold", "weaker"} {
		plans[name] = f.plan(name, nil)
		if plans[name].Result != report.OK {
			t.Fatalf("%s: %+v", name, plans[name])
		}
	}
	const natural = "real:terraform/terraform_data/triggers_replace="
	for name, want := range map[string][]string{
		"rule1":     {"c " + group},
		"rule2":     {"c " + group},
		"elsewhere": {"c " + other},
		"group":     {"w " + group, "c real:terraform/terraform_data/group0", "c real:terraform/terraform_data/group1"},
		"name1":     {"w " + natural + "the-name"},
		"name2":     {"w " + natural + "the-name"},
		"name3":     {"w " + natural + "another-name"},
		"own":       {"c real:terraform/terraform_data/group2"},
		"untold":    nil,
		"weaker":    {"c " + group},
	} {
		got := realKeys(plans[name])
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s: real keys %q, want %q", name, got, want)
		}
	}
	for pair, want := range map[string]string{
		"rule1 rule2":     "",              // one group, and the changes commute
		"rule1 group":     "REAL_RESOURCE", // the rule reads only the ID of the group, which stays
		"rule2 group":     "REAL_RESOURCE",
		"weaker group":    "REAL_RESOURCE", // the rules of the base branch hold
		"elsewhere group": "",
		"elsewhere rule1": "",
		"name1 name2":     "REAL_RESOURCE",
		"name1 name3":     "",
		"own rule1":       "",
		"untold name1":    "EXCLUSIVE_CHANGE",
	} {
		x, y, _ := strings.Cut(pair, " ")
		if got := conflicts(t, plans[x], plans[y]); got != want {
			t.Errorf("%s: conflicts %q, want %q", pair, got, want)
		}
	}
	if p := plans["own"]; has(p, "w", "*") || writes(p) != "group2 create diff, rule4 create diff" {
		t.Errorf("a group and its rule in one change: %+v", p.Footprint)
	}
	if p := plans["untold"]; !has(p, "w", "*") || !has(p, "w", "addr:terraform_data.rule5") ||
		!strings.Contains(p.Footprint[0].Reason, "terraform_data.rule5: input is not known") {
		t.Errorf("a rule of a group that the plan cannot tell: %+v", p.Footprint)
	}
	// The change of the policy is itself a write that others see.
	if p := plans["weaker"]; !has(p, "w", "cfg:file:"+policyFile) {
		t.Errorf("%+v", p.Footprint)
	}

	// The change of the group is being applied. A rule of it waits, and the
	// report names the key; a rule of another group goes ahead.
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	held := registry.Tx{
		ID: "HELD", Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "x"}, PRRef: "o/r#group",
		BaseSHA: "b", HeadSHA: "h", PlanDigest: "d", Engine: "e", Claims: claims(t, plans["group"]),
	}
	if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		next, d, err := registry.Reserve(reg, held, false, time.Now(), registry.DefaultOptions())
		if err == nil && d.Outcome != registry.Granted {
			t.Fatal(d)
		}
		return next, err
	}); err != nil {
		t.Fatal(err)
	}
	if rep := f.plan("elsewhere", c); rep.Result != report.OK || len(rep.Findings) != 0 {
		t.Errorf("a rule of another group is blocked: %+v", rep.Findings)
	}
	rep := f.plan("rule1", c)
	if rep.Result != report.Blocked || rep.ExitCode() != 3 || len(rep.Findings) != 1 {
		t.Fatalf("%+v", rep)
	}
	// The conflict is between two addresses, the rule and the group, and no
	// other finding tells of it. It names the write of this change.
	want := report.Finding{
		Code: "REAL_RESOURCE", Blocking: true, Message: messages[footprint.RealResource],
		Keys:          []report.Key{{Key: group, Mode: "c"}},
		Addresses:     []string{"terraform_data.rule1"},
		ConflictsWith: []report.TxRef{{Tx: "HELD", Status: "RESERVED", PRRef: "o/r#group"}},
		NextActions:   []report.Action{{Action: "wait", AfterTx: []string{"HELD"}, NotBefore: leaseEnd(t, c, "HELD")}},
	}
	if got, _ := json.Marshal(rep.Findings[0]); string(got) != string(must(json.Marshal(want))) {
		t.Errorf("finding = %s\n     want %s", got, must(json.Marshal(want)))
	}

	// A second change of the group itself: one finding, for the address. The
	// real object behind it is the same conflict again.
	if rep := f.plan("group", c); rep.Result != report.Blocked || len(rep.Findings) != 1 || rep.Findings[0].Code != "WRITE_WRITE" ||
		!slices.Equal(rep.Findings[0].Addresses, []string{"terraform_data.group"}) || !has(rep, "w", group) {
		t.Errorf("a second change of the group: %+v", rep.Findings)
	}
	// With a rule beside it, in a change of its own: the rule is not behind
	// that address, so the object is reported for it, and it can be split off.
	f.branch("both", map[string]string{
		"group.tf": data("group", `input = "group2"`)["group.tf"],
		"rule7.tf": data("rule7", "input = terraform_data.group.id")["rule7.tf"],
	})
	both := f.plan("both", c)
	if both.Result != report.Blocked || len(both.Findings) != 2 {
		t.Fatalf("a change of the group and of a rule of it: %+v", both.Findings)
	}
	for i, want := range []report.Finding{
		{Code: "WRITE_WRITE", Keys: []report.Key{{Key: "addr:terraform_data.group", Mode: "w"}}, Addresses: []string{"terraform_data.group"}},
		{Code: "REAL_RESOURCE", Keys: []report.Key{{Key: group, Mode: "c"}}, Addresses: []string{"terraform_data.rule7"}},
	} {
		got := both.Findings[i]
		if got.Code != want.Code || !slices.Equal(got.Keys, want.Keys) || !slices.Equal(got.Addresses, want.Addresses) ||
			len(got.NextActions) != 2 || !slices.Equal(got.NextActions[0].SplitAddresses, want.Addresses) || got.NextActions[1].Action != "wait" {
			t.Errorf("finding %d: %+v", i, got)
		}
	}

	// An apply reserves the key, and is refused like the plan.
	apply := func(head string) report.Report {
		rep, err := Apply(ctx, ApplyOptions{
			PlanOptions: PlanOptions{Dir: f.root, Base: "main", Head: head, Engine: f.bin, Coordinator: c, PRRef: "o/r#" + head},
			Actor:       registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true, Poll: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("apply %s: %v", head, err)
		}
		return rep
	}
	if rep := apply("rule2"); rep.Result != report.Blocked || len(rep.Findings) != 1 || rep.Findings[0].Code != "REAL_RESOURCE" {
		t.Errorf("apply of a rule while its group changes: %+v", rep)
	}
	applied := apply("elsewhere")
	if applied.Result != report.OK || applied.Transaction == nil {
		t.Fatalf("apply of a rule of another group: %+v", applied)
	}
	reg, _, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, ok := reg.Find(applied.Transaction.ID)
	if !ok || !slices.ContainsFunc(tx.Claims, func(c footprint.Claim) bool { return string(c.Key) == other && c.Mode == footprint.Change }) {
		t.Errorf("the reservation lacks the key of the group: %+v", tx.Claims)
	}

	t.Run("a policy of the base branch that cannot be read stops the plan", func(t *testing.T) {
		f.commit(map[string]string{policyFile: groupPolicy + "  - type: terraform_data\n"})
		defer f.run(f.repo, "git", "reset", "-q", "--hard", "HEAD~1")
		_, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "rule1", Engine: f.bin})
		if err == nil || !strings.Contains(err.Error(), policyFile) || !strings.Contains(err.Error(), "a second rule for this type") {
			t.Errorf("err = %v", err)
		}
	})
}

// Two types for one kind of object (DESIGN.md 13.4, `same_as`). The built-in
// resource stands for the second type of a load balancer, and its input for
// the balancer that a listener belongs to.
func TestPlanSameAs(t *testing.T) {
	const sameAs = `version: 1
rules:
  - type: terraform_data
    same_as: load_balancer
    touches:
      - { attribute: input, as: load_balancer, mode: c }
`
	// What the rules said before the field: a touch on the type's own ID.
	const byTouch = `version: 1
rules:
  - type: terraform_data
    touches:
      - { attribute: id, as: load_balancer, mode: w }
      - { attribute: input, as: load_balancer, mode: c }
`
	files := data("balancer", `input = "b0"`)
	files[policyFile] = sameAs
	f := newFixture(t, ".", "", files)
	balancer := "real:terraform/load_balancer/" + f.id("balancer")
	f.branch("create", data("second", `input = "s0"`))
	f.branch("update", data("balancer", `input = "b1"`))
	f.branch("listener", data("listener", "input = terraform_data.balancer.id"))

	// No rule is for load_balancer itself, so each write claims that type, too,
	// under the one name.
	const kind = "c real:terraform/load_balancer/*"
	plans := map[string]report.Report{}
	for _, name := range []string{"create", "update", "listener"} {
		plans[name] = f.plan(name, nil)
		if plans[name].Result != report.OK || len(plans[name].Findings) != 0 {
			t.Fatalf("%s: %+v", name, plans[name])
		}
	}
	// A create makes a new object: it needs no key for an ID that nobody can
	// name yet, and so it does not take the whole state.
	if p := plans["create"]; has(p, "w", "*") || !slices.Equal(realKeys(p), []string{kind, "c real:terraform/load_balancer/s0"}) {
		t.Errorf("a create of the second type: %+v", p.Footprint)
	}
	// The object is claimed under the one type, and once more under its own, for
	// what was reserved before the type had the field.
	own := "w real:terraform/terraform_data/" + f.id("balancer")
	got := realKeys(plans["update"])
	slices.Sort(got)
	if want := []string{kind, "c real:terraform/load_balancer/b0", "c real:terraform/load_balancer/b1", "w " + balancer, own}; !slices.Equal(got, want) {
		t.Errorf("an update of the second type: %q, want %q", got, want)
	}
	if got := realKeys(plans["listener"]); !slices.Equal(got, []string{kind, "c " + balancer}) {
		t.Errorf("a listener: %q", got)
	}
	for pair, want := range map[string]string{
		"listener update": "REAL_RESOURCE", // the child names the first type, the object is of the second
		"create update":   "",
		"create listener": "",
	} {
		x, y, _ := strings.Cut(pair, " ")
		if got := conflicts(t, plans[x], plans[y]); got != want {
			t.Errorf("%s: conflicts %q, want %q", pair, got, want)
		}
	}

	t.Run("with a touch on its own ID a create takes the whole state", func(t *testing.T) {
		f.commit(map[string]string{policyFile: byTouch})
		defer f.run(f.repo, "git", "reset", "-q", "--hard", "HEAD~1")
		p := f.plan("create", nil)
		if p.Result != report.OK || !has(p, "w", "*") || !strings.Contains(p.Footprint[0].Reason, "terraform_data.second: id is not known") {
			t.Errorf("%+v", p.Footprint)
		}
	})
}

// A rule of a group that the same change replaces (DESIGN.md 13.5). The new
// group is an object that nobody else can refer to yet, so the rule needs no
// key for it, and the change does not take the whole state. The old group is
// held by the replacement itself, and whoever touches it conflicts.
func TestPlanReplacedParent(t *testing.T) {
	group := func(input, version string) string {
		return "resource \"terraform_data\" \"group\" {\n  input            = \"" + input + "\"\n  triggers_replace = \"" + version + "\"\n}\n"
	}
	files := map[string]string{
		policyFile: groupPolicy,
		"group.tf": group("g0", "v1"),
		"rule.tf":  data("rule", "input = terraform_data.group.id")["rule.tf"],
		"other.tf": data("other", `input = "o0"`)["other.tf"],
	}
	f := newFixture(t, ".", "", files)
	old, rule := "real:terraform/terraform_data/"+f.id("group"), "real:terraform/terraform_data/"+f.id("rule")

	f.branch("replace", map[string]string{"group.tf": group("g0", "v2")})
	f.branch("second", data("rule2", "input = terraform_data.group.id"))
	f.branch("update", map[string]string{"group.tf": group("g1", "v1")})
	f.branch("elsewhere", data("rule3", "input = terraform_data.other.id"))
	plans := map[string]report.Report{}
	for _, name := range []string{"replace", "second", "update", "elsewhere"} {
		plans[name] = f.plan(name, nil)
		if plans[name].Result != report.OK {
			t.Fatalf("%s: %+v", name, plans[name])
		}
	}
	p := plans["replace"]
	if writes(p) != "group replace diff, rule update diff" {
		t.Fatalf("writes %q", writes(p))
	}
	if has(p, "w", "*") {
		t.Fatalf("the rule of a replaced group makes the change exclusive: %s", p.Footprint[0].Reason)
	}
	const natural = "real:terraform/terraform_data/triggers_replace="
	got := realKeys(p)
	slices.Sort(got)
	want := []string{
		"w " + old, // the replacement holds the group that goes away
		"c " + old, // and the rule leaves it
		"w " + rule,
		"c real:terraform/terraform_data/g0",
		"w " + natural + "v1", "w " + natural + "v2",
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("real keys %q, want %q", got, want)
	}
	for pair, want := range map[string]string{
		"second replace":    "READ_WRITE REAL_RESOURCE", // a new rule of the old group
		"update replace":    "REAL_RESOURCE WRITE_WRITE",
		"elsewhere replace": "",
	} {
		x, y, _ := strings.Cut(pair, " ")
		if got := conflicts(t, plans[x], plans[y]); got != want {
			t.Errorf("%s: conflicts %q, want %q", pair, got, want)
		}
	}
	// The key that the two meet on is the old group, held for writing.
	if !has(plans["second"], "c", old) {
		t.Errorf("a second rule of the old group: %+v", plans["second"].Footprint)
	}
}

// A rule that names an attribute which the planned objects of its type do
// not have, as with a provider that is older than the rule (DESIGN.md 13.5).
// The change takes the whole state, which is the safe side, and the report
// says why in a note: once for the rule and attribute, not once for each
// resource.
func TestPlanUnfitRule(t *testing.T) {
	const policy = `version: 1
rules:
  - type: terraform_data
    touches:
      - { attribute: input, as: terraform_data, mode: c }
      - { attribute: group_id, as: terraform_data, mode: c }
`
	files := map[string]string{policyFile: policy}
	for _, name := range []string{"one", "two"} {
		files[name+".tf"] = data(name, `input = "`+name+`0"`)[name+".tf"]
	}
	f := newFixture(t, ".", "", files)
	f.branch("change", map[string]string{
		"one.tf":   data("one", `input = "one1"`)["one.tf"],
		"two.tf":   data("two", `input = "two1"`)["two.tf"],
		"three.tf": data("three", `input = "three0"`)["three.tf"],
	})
	f.branch("nothing", map[string]string{"README.md": "hello"})

	rep := f.plan("change", nil)
	if rep.Result != report.OK || rep.ExitCode() != 0 || writes(rep) != "one update diff, three create diff, two update diff" {
		t.Fatalf("%+v", rep)
	}
	// As before: the whole state, with one address and attribute as the reason.
	if !has(rep, "w", "*") || len(realKeys(rep)) != 0 || !strings.Contains(rep.Footprint[0].Reason, "group_id is named by the policy") {
		t.Errorf("footprint: %+v", rep.Footprint)
	}
	if len(rep.Findings) != 1 {
		t.Fatalf("want one note for the rule and attribute, got %+v", rep.Findings)
	}
	note := rep.Findings[0]
	want := report.Finding{
		Code: "EXCLUSIVE_CHANGE", Message: note.Message, Keys: []report.Key{{Key: "*", Mode: "w"}},
		Addresses: []string{"terraform_data.one", "terraform_data.three", "terraform_data.two"},
	}
	if got, _ := json.Marshal(note); string(got) != string(must(json.Marshal(want))) {
		t.Errorf("note = %s\n want %s", got, must(json.Marshal(want)))
	}
	if !strings.Contains(note.Message, "terraform_data names the attribute group_id") {
		t.Errorf("message: %s", note.Message)
	}
	if md := rep.Markdown(); strings.Count(md, "**Note: EXCLUSIVE_CHANGE.**") != 1 {
		t.Errorf("comment: %s", md)
	}
	// A change that writes no resource of the type has nothing to say.
	if rep := f.plan("nothing", nil); rep.Result != report.OK || len(rep.Findings) != 0 || has(rep, "w", "*") {
		t.Errorf("a change without writes: %+v %+v", rep.Findings, rep.Footprint)
	}

	// While another change is applied, the plan is blocked by it, and the
	// note is still there beside the conflict.
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	held := registry.Tx{
		ID: "HELD", Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "x"}, PRRef: "o/r#other",
		BaseSHA: "b", HeadSHA: "h", PlanDigest: "d", Engine: "e",
		Claims: []footprint.Claim{{Key: footprint.Addr("terraform_data.elsewhere"), Mode: footprint.Write}},
	}
	if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		next, d, err := registry.Reserve(reg, held, false, time.Now(), registry.DefaultOptions())
		if err == nil && d.Outcome != registry.Granted {
			t.Fatal(d)
		}
		return next, err
	}); err != nil {
		t.Fatal(err)
	}
	blocked := f.plan("change", c)
	if blocked.Result != report.Blocked || len(blocked.Findings) != 2 {
		t.Fatalf("%+v", blocked.Findings)
	}
	if n, b := blocked.Findings[0], blocked.Findings[1]; n.Blocking || n.Code != "EXCLUSIVE_CHANGE" || n.Message != note.Message ||
		!b.Blocking || b.Code != "EXCLUSIVE_CHANGE" || b.Message != messages[footprint.ExclusiveChange] || len(b.ConflictsWith) != 1 {
		t.Errorf("the note and the conflict: %+v", blocked.Findings)
	}
}

// A pull request that brings a policy file does not get it: the base commit
// has none, so the built-in rules hold. Without a rule a delete is lossy.
func TestPlanIgnoresThePolicyOfTheChange(t *testing.T) {
	f := newFixture(t, ".", "", withNamedTypes(data("group", `input = "group0"`)))
	group := "real:terraform/terraform_data/" + f.id("group")
	change := data("name1", `triggers_replace = "the-name"`)
	change[policyFile] = groupPolicy + "    rollback: { delete: irreversible }\n"
	change["group.tf"] = ""
	f.branch("adds", change)
	// The work tree has it, too, as in a checkout of the pull request.
	f.write(map[string]string{policyFile: change[policyFile]})
	defer os.RemoveAll(filepath.Join(f.repo, ".tfbraid"))
	rep := f.plan("adds", nil)
	if rep.Result != report.OK || writes(rep) != "group delete diff, name1 create diff" {
		t.Fatalf("%+v", rep)
	}
	// The group claims itself. Nothing comes from the rules of the change:
	// no natural key, and no claim on what the input names.
	if got := realKeys(rep); !slices.Equal(got, []string{"w " + group}) {
		t.Errorf("real keys by the rules of the change itself: %q", got)
	}
	if w := rep.Writes[0]; w.Action != "delete" || w.RollbackClass != "lossy" {
		t.Errorf("a delete without a rule: %+v", w)
	}
}

// The class of a write comes from the rule of its type (DESIGN.md 13.8): in
// the report, in the comment, and in what the log records.
func TestPlanRollbackClassFromThePolicy(t *testing.T) {
	files := map[string]string{policyFile: "version: 1\nrules:\n  - type: terraform_data\n    rollback: { delete: irreversible }\n"}
	for _, name := range []string{"queue", "kept"} {
		files[name+".tf"] = data(name, `input = "`+name+`0"`)[name+".tf"]
	}
	f := newFixture(t, ".", "", files)
	change := data("kept", `input = "kept1"`)
	change["queue.tf"] = ""
	f.branch("change", change)
	rep := f.plan("change", nil)
	if rep.Result != report.OK || writes(rep) != "kept update diff, queue delete diff" {
		t.Fatalf("%+v", rep)
	}
	if rep.Writes[0].RollbackClass != "reversible" || rep.Writes[1].RollbackClass != "irreversible" {
		t.Errorf("%+v", rep.Writes)
	}
	if md := rep.Markdown(); !strings.Contains(md, "| delete | `terraform_data.queue` |  | this change | irreversible |") {
		t.Errorf("comment: %s", md)
	}
	// The repository has a rule for the type, so no type is without one.
	if len(rep.TypesWithoutRule) != 0 || strings.Contains(rep.Markdown(), "No rule of the policy") {
		t.Errorf("types without a rule: %q\n%s", rep.TypesWithoutRule, rep.Markdown())
	}

	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// The digest does not cover the class: it is that of the plan above.
	digest := f.plan("change", c).Transaction.PlanDigest
	applied, err := Apply(ctx, ApplyOptions{
		PlanOptions: PlanOptions{Dir: f.root, Base: "main", Head: f.sha("change"), Engine: f.bin, Coordinator: c, PRRef: "o/r#change"},
		Actor:       registry.Actor{Kind: "agent", Name: "test"}, Digest: digest, Poll: 50 * time.Millisecond,
	})
	if err != nil || applied.Result != report.OK || applied.Transaction == nil {
		t.Fatalf("apply: %+v, %v", applied, err)
	}
	recorded, err := c.Writes(ctx, applied.Transaction.ID)
	if err != nil {
		t.Fatal(err)
	}
	classes := map[string]string{}
	for _, w := range recorded {
		classes[w.Address] = w.RollbackClass
	}
	if len(classes) != 2 || classes["terraform_data.kept"] != "reversible" || classes["terraform_data.queue"] != "irreversible" {
		t.Errorf("recorded: %+v", recorded)
	}
}

// The policy is read from the base commit with git: never from the work tree,
// and never from what is not a plain file.
func TestPolicyAt(t *testing.T) {
	rule := func(p *verify.Policy) string {
		r, listed := p.Rule("t")
		if !listed {
			return ""
		}
		return strings.Join(r.NaturalKey, ",")
	}
	const policy = "version: 1\nrules:\n  - type: t\n    natural_key: [%s]\n"
	write := func(key string) string {
		return "mkdir -p .tfbraid; printf '" + strings.ReplaceAll(policy, "%s", key) + "' > " + policyFile + "\n"
	}
	repo := gitRepo(t, `
echo x > file; git add -A; git commit -qm none; git tag none
`+write("base")+`git add -A; git commit -qm base; git tag base
git checkout -q -b change
`+write("change")+`git add -A; git commit -qm change
git checkout -q main
`+write("worktree")+`
git checkout -q -b broken base; printf 'version: 1\nrules:\n  - type: t\n    natural: [x]\n' > .tfbraid/policy.yaml; git commit -qam broken
git checkout -q -b beside base; echo 'version: 1' > .tfbraid/config.yaml; git add -A; git commit -qm beside
git checkout -q -b only none; mkdir -p .tfbraid/sub; echo 'version: 1' > .tfbraid/config.yaml; echo x > .tfbraid/sub/policy.yaml; git add -A; git commit -qm only
git checkout -q -b empty base; : > .tfbraid/policy.yaml; git commit -qam empty
git checkout -q -b link base; mv .tfbraid/policy.yaml real.yaml; ln -s ../real.yaml .tfbraid/policy.yaml; git add -A; git commit -qm link
git checkout -q -b directory base; rm .tfbraid/policy.yaml; mkdir .tfbraid/policy.yaml; echo x > .tfbraid/policy.yaml/x; git add -A; git commit -qm directory
git checkout -q -b linkdir base; mv .tfbraid rules; ln -s rules .tfbraid; git add -A; git commit -qm linkdir
git checkout -q -b filedir base; rm -r .tfbraid; echo x > .tfbraid; git add -A; git commit -qm filedir
git checkout -q main
`+write("worktree"))
	// "beside" has another file in the directory, and "only" has no policy
	// there.
	for commit, want := range map[string]string{"base": "base", "change": "change", "none": "", "beside": "base", "only": ""} {
		p, err := policyAt(ctx, repo, commit)
		if err != nil || p == nil || rule(p) != want {
			t.Errorf("%s: natural key %q, %v; want %q", commit, rule(p), err, want)
		}
	}
	for commit, want := range map[string]string{
		"broken":    `.tfbraid/policy.yaml at broken: line 4: rule 1 (t): unknown field "natural"`,
		"empty":     ".tfbraid/policy.yaml at empty: the file is empty",
		"link":      ".tfbraid/policy.yaml at link is not a regular file",
		"directory": ".tfbraid/policy.yaml at directory is not a regular file",
		"linkdir":   ".tfbraid/policy.yaml at linkdir: .tfbraid is not a directory",
		"filedir":   ".tfbraid/policy.yaml at filedir: .tfbraid is not a directory",
	} {
		if p, err := policyAt(ctx, repo, commit); err == nil || !strings.Contains(err.Error(), want) || p != nil {
			t.Errorf("%s: %v, want %q", commit, err, want)
		}
	}
}
