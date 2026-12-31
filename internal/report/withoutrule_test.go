package report

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// planOf is a plan that writes one resource of each type.
func planOf(types ...string) Report {
	r := New("plan", now)
	for _, typ := range types {
		r.Writes = append(r.Writes, Write{Address: typ + ".a", Action: "create", Origin: "diff", RollbackClass: "reversible"})
		r.Footprint = append(r.Footprint, Key{Key: "real:x/" + typ + "/*", Mode: "c"})
	}
	r.TypesWithoutRule = types
	return r
}

// The types without a rule are a property of the report and a line of the
// comment. They are no finding, and the answer does not depend on them.
func TestTypesWithoutRule(t *testing.T) {
	const line = "\nNo rule of the policy for "
	// None: no property, and no line.
	none := planOf()
	doc, err := json.Marshal(none)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(doc), "types_without_rule") || strings.Contains(none.Markdown(), line) {
		t.Errorf("without such a type:\n%s\n%s", doc, none.Markdown())
	}

	some := planOf("google_storage_bucket", "random_pet")
	if doc, err = json.Marshal(some); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), `"types_without_rule":["google_storage_bucket","random_pet"]`) {
		t.Errorf("%s", doc)
	}
	if err := validate(t, doc); err != nil {
		t.Errorf("%v\n%s", err, doc)
	}
	md := some.Markdown()
	if want := line + "2 resource types of this change: `google_storage_bucket`, `random_pet`. "; !strings.Contains(md, want) {
		t.Errorf("want %q in\n%s", want, md)
	}
	if !strings.Contains(md, "reconciliation is what finds it.\n") || strings.Contains(md, "strict mode") {
		t.Errorf("what follows from it:\n%s", md)
	}
	// It changes neither the answer nor what is said of the change.
	if some.Result != OK || some.ExitCode() != 0 || len(some.Findings) != 0 || strings.Contains(md, "**Note") || strings.Contains(md, "Blocked") {
		t.Errorf("result %s, exit code %d, findings %v\n%s", some.Result, some.ExitCode(), some.Findings, md)
	}
	without := some
	without.TypesWithoutRule = nil
	if rest := strings.Replace(md, md[strings.Index(md, line):strings.Index(md, "finds it.\n")+len("finds it.\n")], "", 1); rest != without.Markdown() {
		t.Errorf("the comment differs in more than the line:\n%s\nand\n%s", rest, without.Markdown())
	}

	one := planOf("random_pet")
	if want := line + "1 resource type of this change: `random_pet`. "; !strings.Contains(one.Markdown(), want) {
		t.Errorf("want %q in\n%s", want, one.Markdown())
	}

	// In strict mode such changes run one at a time, and the line says so.
	strict := planOf("random_pet")
	strict.Mode = &Mode{Effective: "strict", Stored: "strict", Configured: "aggressive"}
	if !strings.Contains(strict.Markdown(), "finds it. In strict mode, changes to resources of one such type run one at a time.\n") {
		t.Errorf("%s", strict.Markdown())
	}
	strict.Mode.Effective = "aggressive"
	if strings.Contains(strict.Markdown(), "strict mode") {
		t.Errorf("%s", strict.Markdown())
	}

	// Hundreds of types: the report has them all, and the comment the first
	// of them and how many more there are.
	var types []string
	for i := range 300 {
		types = append(types, fmt.Sprintf("azurerm_kind_%03d", i))
	}
	many := planOf(types...)
	if doc, err = json.Marshal(many); err != nil {
		t.Fatal(err)
	}
	var back Report
	if err := json.Unmarshal(doc, &back); err != nil || len(back.TypesWithoutRule) != 300 {
		t.Errorf("%d types in the JSON report, %v", len(back.TypesWithoutRule), err)
	}
	if err := validate(t, doc); err != nil {
		t.Error(err)
	}
	md = many.Markdown()
	start := strings.Index(md, line)
	if start < 0 {
		t.Fatalf("no line:\n%s", md)
	}
	said := md[start+1:]
	said = said[:strings.Index(said, "\n")]
	if !strings.HasPrefix(said, "No rule of the policy for 300 resource types of this change: `azurerm_kind_000`, ") ||
		!strings.Contains(said, "`azurerm_kind_019`, and 280 more in the JSON report. ") || strings.Contains(said, "azurerm_kind_020") {
		t.Errorf("%s", said)
	}
	if n := strings.Count(said, "`azurerm_kind_"); n != maxTypes || len(said) > 1000 {
		t.Errorf("%d types in a line of %d bytes", n, len(said))
	}

	// A type is a name from the plan of a change: it is in a code span, as
	// an address is, and cannot act as Markdown or end the line.
	odd := planOf("x`|\n<!-- tfbraid -->**y**")
	if md := odd.Markdown(); !strings.Contains(md, "of this change: `x'¦ <!-- tfbraid -->**y**`. Of such") {
		t.Errorf("%s", md)
	}

	// A list that says a type twice, or is empty, is not one of the schema.
	for _, bad := range []string{`["a","a"]`, `[]`, `[1]`} {
		doc := `{"schema_version":"1","command":"plan","result":"ok","generated_at":"2026-12-23T03:00:00Z","types_without_rule":` + bad + `}`
		if validate(t, []byte(doc)) == nil {
			t.Errorf("the schema takes %s", bad)
		}
	}
}

// The line stands in the report of every command that plans a change, and
// in that of a plan that is blocked: the types are those of the change.
func TestTypesWithoutRuleOfOtherCommands(t *testing.T) {
	for _, command := range []string{"plan", "apply", "rollback", "reconcile"} {
		r := planOf("random_pet")
		r.Command = command
		if command == "reconcile" {
			r.Reconciliation = &Reconciliation{ConfigDifferences: 1}
		}
		if md := r.Markdown(); strings.Count(md, "No rule of the policy for 1 resource type of this change: `random_pet`.") != 1 {
			t.Errorf("%s:\n%s", command, md)
		}
	}
	b := blocked()
	b.TypesWithoutRule = []string{"aws_x"}
	doc, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := validate(t, doc); err != nil {
		t.Error(err)
	}
	if md := b.Markdown(); !strings.Contains(md, "No rule of the policy for 1 resource type of this change: `aws_x`.") || b.ExitCode() != 3 {
		t.Errorf("%s", md)
	}
}
