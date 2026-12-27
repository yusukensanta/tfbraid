package verify

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/verify/testdata/reader041"
)

func mustParse(t *testing.T, text string) *Policy {
	t.Helper()
	p, err := Parse([]byte(text))
	if err != nil {
		t.Fatalf("Parse: %v\n%s", err, text)
	}
	return p
}

func TestParseValid(t *testing.T) {
	tests := []struct {
		name, text string
		want       []Rule
	}{
		{"version only", "version: 1\n", nil},
		{"no rules", "version: 1\nrules: []\n", nil},
		{"comments and a document marker", "# policy\n---\nversion: 1 # the format\nrules: []\n", nil},
		{"only a type", "version: 1\nrules:\n  - type: aws_vpc\n", []Rule{{Type: "aws_vpc"}}},
		{
			"a parent", `
version: 1
rules:
  - type: aws_vpc_security_group_ingress_rule
    touches:
      - { attribute: security_group_id, as: aws_security_group, mode: c }
`,
			[]Rule{{Type: "aws_vpc_security_group_ingress_rule", Touches: []Touch{
				{Attributes: []string{"security_group_id"}, As: "aws_security_group", Mode: footprint.Change},
			}}},
		},
		{
			"every mode, block style, a nested path", `
version: 1
rules:
  - type: aws_lambda_function
    touches:
      - attribute: role
        as: aws_iam_role
        mode: r
      - attribute: vpc_config.0.vpc_id
        as: aws_vpc
        mode: "c"
      - attribute: function_name
        as: aws_lambda_function_name
        mode: w
`,
			[]Rule{{Type: "aws_lambda_function", Touches: []Touch{
				{Attributes: []string{"role"}, As: "aws_iam_role", Mode: footprint.Read},
				{Attributes: []string{"vpc_config.0.vpc_id"}, As: "aws_vpc", Mode: footprint.Change},
				{Attributes: []string{"function_name"}, As: "aws_lambda_function_name", Mode: footprint.Write},
			}}},
		},
		{
			"a domain of several attributes", `
version: 1
rules:
  - type: aws_route53_record
    touches:
      - { attribute: zone_id, as: aws_route53_zone, mode: c }
      - { attributes: [zone_id, name, type], as: aws_route53_record, mode: w }
`,
			[]Rule{{Type: "aws_route53_record", Touches: []Touch{
				{Attributes: []string{"zone_id"}, As: "aws_route53_zone", Mode: footprint.Change},
				{Attributes: []string{"zone_id", "name", "type"}, As: "aws_route53_record", Mode: footprint.Write},
			}}},
		},
		{
			"natural key", "version: 1\nrules:\n  - type: aws_iam_role_policy\n    natural_key: [role, name]\n",
			[]Rule{{Type: "aws_iam_role_policy", NaturalKey: []string{"role", "name"}}},
		},
		{
			"every rollback action and class", `
version: 1
rules:
  - type: aws_x
    rollback:
      create: lossy
      update: irreversible
      replace: reversible
      delete: irreversible
`,
			[]Rule{{Type: "aws_x", Rollback: map[string]Class{
				"create": Lossy, "update": Irreversible, "replace": Reversible, "delete": Irreversible,
			}}},
		},
		{
			"one way and stores data", "version: 1\nrules:\n  - type: aws_db_instance\n    one_way: [engine_version, storage.kind]\n    stores_data: true\n",
			[]Rule{{Type: "aws_db_instance", OneWay: []string{"engine_version", "storage.kind"}, StoresData: true}},
		},
		{
			"another name for a type, whether that type has a rule or not, and in any order", `
version: 1
rules:
  - type: aws_alb
    same_as: aws_lb
    natural_key: [name]
  - type: aws_lb
    natural_key: [name]
  - type: acme_old_widget
    same_as: acme_widget
`,
			[]Rule{
				{Type: "acme_old_widget", SameAs: "acme_widget"},
				{Type: "aws_alb", SameAs: "aws_lb", NaturalKey: []string{"name"}},
				{Type: "aws_lb", NaturalKey: []string{"name"}},
			},
		},
		{
			"fields written as empty", "version: 1\nrules:\n  - type: aws_x\n    touches: []\n    natural_key: []\n    one_way: []\n    rollback: {}\n    stores_data: false\n",
			[]Rule{{Type: "aws_x"}},
		},
		{
			"several rules, rules before version", "rules:\n  - type: b_two\n    stores_data: true\n  - type: a-one\nversion: 1\n",
			[]Rule{{Type: "a-one"}, {Type: "b_two", StoresData: true}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := mustParse(t, tt.text)
			var got []Rule
			for _, typ := range p.Types() {
				r, listed := p.Rule(typ)
				if !listed {
					t.Errorf("Rule(%q) is not listed, but Types names it", typ)
				}
				got = append(got, r)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("rules:\n got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

// Every refusal must say what is wrong and where, so that the file can be
// fixed without reading this package.
func TestParseRefuses(t *testing.T) {
	rule := func(body string) string { return "version: 1\nrules:\n  - type: aws_x\n" + body }
	touch := func(entry string) string { return rule("    touches:\n      - " + entry + "\n") }
	tests := []struct {
		name, text string
		want       []string // every one must be in the message
	}{
		{"empty", "", []string{"empty", "version: 1"}},
		{"only a comment", "# nothing\n", []string{"empty", "version: 1"}},
		{"empty document", "---\n", []string{"must be a mapping", "version, rules"}},
		{"not YAML", "version: 1\nrules: [\n", []string{"not YAML", "line"}},
		{"two documents", "version: 1\n---\nversion: 1\n", []string{"more than one YAML document"}},
		{"a list at the top", "- version: 1\n", []string{"line 1", "must be a mapping", "version, rules"}},
		{"a string at the top", "version 1\n", []string{"line 1", "must be a mapping"}},

		{"no version", "rules: []\n", []string{"line 1", "version: missing", `"version: 1"`}},
		{"a later version", "version: 2\nrules: []\n", []string{"line 1", "version", "reads version 1", "found 2"}},
		{"version zero", "version: 0\n", []string{"version", "found 0"}},
		{"version as a string", "version: \"1\"\n", []string{"line 1", "version: must be the number 1"}},
		{"version as a fraction", "version: 1.0\n", []string{"version: must be the number 1"}},
		{"version as a list", "version: [1]\n", []string{"version: must be the number 1"}},
		{"version twice", "version: 1\nversion: 1\n", []string{"line 2", `field "version" is written twice`}},

		{"unknown field at the top", "version: 1\nrule: []\n", []string{"line 2", `unknown field "rule"`, "version, rules"}},
		{"rules is a mapping", "version: 1\nrules:\n  aws_x: {}\n", []string{"line 3", "rules: must be a list"}},
		{"rules without a value", "version: 1\nrules:\n", []string{"rules: must be a list", "[]"}},
		{"a rule is a string", "version: 1\nrules:\n  - aws_x\n", []string{"line 3", "rule 1: must be a mapping", "type"}},

		{"no type", "version: 1\nrules:\n  - natural_key: [name]\n", []string{"line 3", "rule 1: type: missing"}},
		{"empty type", "version: 1\nrules:\n  - type: \"\"\n", []string{"line 3", "rule 1: type", "not the name of a resource type"}},
		{"type is a number", "version: 1\nrules:\n  - type: 42\n", []string{"line 3", "type: must be a string"}},
		{"type is an address", "version: 1\nrules:\n  - type: aws_x.main\n", []string{"line 3", `"aws_x.main"`, "not the name of a resource type"}},
		{"type with a space", "version: 1\nrules:\n  - type: \"aws x\"\n", []string{`"aws x"`, "not the name of a resource type"}},
		{
			"a type twice", "version: 1\nrules:\n  - type: aws_x\n  - type: aws_y\n  - type: aws_x\n    stores_data: true\n",
			[]string{"line 5", "rule 3 (aws_x)", "second rule for this type", "first is on line 3"},
		},
		{
			"unknown field in a rule", "version: 1\nrules:\n  - type: aws_y\n  - type: aws_x\n    natural_keys: [name]\n",
			[]string{"line 5", "rule 2 (aws_x)", `unknown field "natural_keys"`, "natural_key"},
		},
		{
			"unknown field before the type", "version: 1\nrules:\n  - tuches: []\n    type: aws_x\n",
			[]string{"line 3", "rule 1 (aws_x)", `unknown field "tuches"`},
		},
		{"a field twice in a rule", rule("    stores_data: true\n    stores_data: false\n"), []string{"line 5", "rule 1 (aws_x)", `field "stores_data" is written twice`}},
		{"a field name that is a list", "version: 1\nrules:\n  - { type: aws_x, ? [a, b] : 1 }\n", []string{"line 3", "rule 1 (aws_x)", "where the name of a field must be"}},
		{"a merge key", rule("    <<: {stores_data: true}\n"), []string{"line 4", `unknown field "<<"`}},

		{"touches is a mapping", rule("    touches: { attribute: vpc_id, as: aws_vpc, mode: c }\n"), []string{"line 4", "rule 1 (aws_x): touches: must be a list"}},
		{"a touch is a string", touch("vpc_id"), []string{"line 5", "touches, entry 1: must be a mapping", "attribute, attributes, as, mode"}},
		{"unknown field in a touch", touch("{ attribute: vpc_id, as: aws_vpc, mode: c, scope: region }"), []string{"line 5", "rule 1 (aws_x): touches, entry 1", `unknown field "scope"`}},
		{"attribute and attributes", touch("{ attribute: vpc_id, attributes: [name], as: aws_vpc, mode: c }"), []string{"line 5", "touches, entry 1", "both attribute and attributes"}},
		{"neither attribute nor attributes", touch("{ as: aws_vpc, mode: c }"), []string{"line 5", "touches, entry 1", "neither attribute nor attributes"}},
		{"attribute is a list", touch("{ attribute: [vpc_id], as: aws_vpc, mode: c }"), []string{"touches, entry 1: attribute: must be a string"}},
		{"attributes is a string", touch("{ attributes: vpc_id, as: aws_vpc, mode: c }"), []string{"touches, entry 1: attributes: must be a list"}},
		{"attributes is empty", touch("{ attributes: [], as: aws_vpc, mode: c }"), []string{"touches, entry 1: attributes", "at least one attribute"}},
		{"an attribute twice", touch("{ attributes: [name, name], as: aws_vpc, mode: c }"), []string{"attributes", `"name" is listed twice`}},
		{"empty attribute", touch("{ attribute: \"\", as: aws_vpc, mode: c }"), []string{"attribute", "not an attribute path"}},
		{"attribute with brackets", touch("{ attribute: \"vpc_config[0].vpc_id\", as: aws_vpc, mode: c }"), []string{`"vpc_config[0].vpc_id"`, "not an attribute path", "vpc_config.0.vpc_id"}},
		{"attribute with an empty step", touch("{ attribute: vpc_config..vpc_id, as: aws_vpc, mode: c }"), []string{"not an attribute path"}},
		{"attribute that starts with a number", touch("{ attribute: \"0.vpc_id\", as: aws_vpc, mode: c }"), []string{"not an attribute path"}},
		{"no as", touch("{ attribute: vpc_id, mode: c }"), []string{"line 5", "touches, entry 1: as: missing"}},
		{"as is not a type", touch("{ attribute: vpc_id, as: \"aws vpc\", mode: c }"), []string{"touches, entry 1: as", "not the name of a resource type"}},
		{"no mode", touch("{ attribute: vpc_id, as: aws_vpc }"), []string{"line 5", "touches, entry 1: mode: missing", "r, c, or w"}},
		{"unknown mode", touch("{ attribute: vpc_id, as: aws_vpc, mode: x }"), []string{"touches, entry 1: mode", `unknown mode "x"`, "r (read)"}},
		{"mode in upper case", touch("{ attribute: vpc_id, as: aws_vpc, mode: W }"), []string{`unknown mode "W"`}},
		{"mode as a word", touch("{ attribute: vpc_id, as: aws_vpc, mode: write }"), []string{`unknown mode "write"`}},
		{"mode is a boolean", touch("{ attribute: vpc_id, as: aws_vpc, mode: true }"), []string{"mode: must be a string"}},
		{
			"the second touch is wrong", rule("    touches:\n      - { attribute: a, as: aws_a, mode: c }\n      - { attribute: b, as: aws_b, mode: rw }\n"),
			[]string{"line 6", "touches, entry 2: mode", `unknown mode "rw"`},
		},

		{"each block of nothing", touch("{ attribute: \"*.vpc_id\", as: aws_vpc, mode: c }"), []string{"line 5", "attribute", "not an attribute path"}},
		{"each block and no attribute", touch("{ attribute: \"vpc.*\", as: aws_vpc, mode: c }"), []string{"attribute", "not an attribute path"}},
		{"each block of each block", touch("{ attribute: \"a.*.b.*.c\", as: aws_vpc, mode: c }"), []string{"attribute", `"a.*.b.*.c"`, "stands once"}},
		{"a star in a name", touch("{ attribute: \"vpc*.vpc_id\", as: aws_vpc, mode: c }"), []string{"not an attribute path"}},
		{"each block among several attributes", touch("{ attributes: [zone_id, vpc.*.vpc_id], as: aws_vpc, mode: c }"), []string{"attributes", "not an attribute path"}},
		{"each block in a natural key", rule("    natural_key: [vpc.*.vpc_id]\n"), []string{"natural_key", "not an attribute path"}},
		{"each block in one_way", rule("    one_way: [vpc.*.vpc_id]\n"), []string{"one_way", "not an attribute path"}},
		{"each block in an import ID", rule("    import_id: \"{vpc.*.vpc_id}\"\n"), []string{"import_id", "not an attribute path"}},
		{"lower_case as a word", rule("    lower_case: yes\n"), []string{"line 4", "rule 1 (aws_x): lower_case: must be true or false"}},
		{"lower_case beside same_as", rule("    same_as: aws_y\n    lower_case: true\n"), []string{"line 5", "lower_case", "beside same_as"}},
		{"dns_name is a list", rule("    natural_key: [zone, name]\n    dns_name: [name]\n"), []string{"line 5", "dns_name: must be a string"}},
		{"dns_name that no entry has", rule("    natural_key: [zone, name]\n    dns_name: title\n"), []string{"line 5", "dns_name", `"title" must be one of several`}},
		{"dns_name by itself in the natural key", rule("    natural_key: [name]\n    dns_name: name\n"), []string{"line 5", "dns_name", "beside its zone"}},
		{"dns_name by itself in an entry", rule("    touches:\n      - { attribute: name, as: aws_y, mode: w }\n      - { attributes: [zone, name], as: aws_z, mode: w }\n    dns_name: name\n"), []string{"line 7", "dns_name", "by itself"}},
		{"default_parts is a string", rule("    natural_key: [net, name]\n    default_parts: net\n"), []string{"line 5", "default_parts: must be a list"}},
		{"default_parts is empty", rule("    natural_key: [net, name]\n    default_parts: []\n"), []string{"default_parts", "at least one attribute"}},
		{"default_parts that the key does not have", rule("    natural_key: [net, name]\n    default_parts: [zone]\n"), []string{"line 5", "default_parts", `"zone" is not in natural_key`}},
		{"default_parts without a natural key", rule("    default_parts: [net]\n"), []string{"default_parts", `"net" is not in natural_key`}},
		{"default_parts that is all of the key", rule("    natural_key: [net, name]\n    default_parts: [name, net]\n"), []string{"default_parts", "every attribute"}},
		{"unset with another word", touch("{ attribute: vpc_id, as: aws_vpc, mode: c, unset: default }"), []string{"line 5", "touches, entry 1: unset", `unknown word "default"`, "write none"}},
		{"unset is a boolean", touch("{ attribute: vpc_id, as: aws_vpc, mode: c, unset: false }"), []string{"touches, entry 1: unset: must be a string"}},
		{"unset beside several attributes", touch("{ attributes: [vpc_id, name], as: aws_vpc, mode: c, unset: none }"), []string{"touches, entry 1: unset", "beside several attributes"}},

		{"natural key is a string", rule("    natural_key: name\n"), []string{"line 4", "rule 1 (aws_x): natural_key: must be a list"}},
		{"natural key holds a number", rule("    natural_key: [1]\n"), []string{"natural_key: must be a string"}},
		{"natural key holds a list", rule("    natural_key: [[name]]\n"), []string{"natural_key: must be a string"}},
		{"natural key twice the same", rule("    natural_key: [name, name]\n"), []string{"natural_key", `"name" is listed twice`}},
		{"natural key is not a path", rule("    natural_key: [\"tags[Name]\"]\n"), []string{"natural_key", "not an attribute path"}},

		{"one way is a string", rule("    one_way: engine\n"), []string{"one_way: must be a list"}},
		{"one way is not a path", rule("    one_way: [\"a b\"]\n"), []string{"one_way", `"a b"`, "not an attribute path"}},

		{"rollback is a string", rule("    rollback: irreversible\n"), []string{"line 4", "rule 1 (aws_x): rollback: must be a mapping", "create, update, replace, delete"}},
		{"rollback is a list", rule("    rollback: [delete]\n"), []string{"rollback: must be a mapping"}},
		{"unknown action", rule("    rollback: { destroy: lossy }\n"), []string{"line 4", "rollback", `unknown action "destroy"`, "create, update, replace, delete"}},
		{"an action that has a fixed class", rule("    rollback: { forget: reversible }\n"), []string{`unknown action "forget"`}},
		{"unknown class", rule("    rollback: { delete: never }\n"), []string{"line 4", "rollback: delete", `unknown class "never"`, "reversible, lossy, or irreversible"}},
		{"class is a boolean", rule("    rollback: { delete: false }\n"), []string{"rollback: delete: must be a string"}},
		{"an action twice", rule("    rollback:\n      delete: lossy\n      delete: reversible\n"), []string{"line 6", `action "delete" is written twice`}},

		{"stores data as a word", rule("    stores_data: yes\n"), []string{"line 4", "stores_data: must be true or false"}},
		{"stores data as a number", rule("    stores_data: 1\n"), []string{"stores_data: must be true or false"}},
		{"stores data as a string", rule("    stores_data: \"true\"\n"), []string{"stores_data: must be true or false"}},

		{"same_as is a list", rule("    same_as: [aws_y]\n"), []string{"line 4", "rule 1 (aws_x): same_as: must be a string"}},
		{"same_as is not a type", rule("    same_as: aws_y.main\n"), []string{"line 4", "same_as", `"aws_y.main"`, "not the name of a resource type"}},
		{"same_as is empty", rule("    same_as: \"\"\n"), []string{"same_as", "not the name of a resource type"}},
		{"same_as names the type itself", rule("    same_as: aws_x\n"), []string{"line 4", "rule 1 (aws_x): same_as", "the type of the rule itself"}},
		{"same_as twice", rule("    same_as: aws_y\n    same_as: aws_z\n"), []string{"line 5", `field "same_as" is written twice`}},
		{
			"a chain of same_as", "version: 1\nrules:\n  - type: aws_a\n    same_as: aws_b\n  - type: aws_b\n    same_as: aws_c\n",
			[]string{"line 3", "rule 1 (aws_a): same_as", "aws_b has same_as itself, on line 5", "aws_c"},
		},
		{
			"a chain of same_as, the other way round in the file", "version: 1\nrules:\n  - type: aws_b\n    same_as: aws_c\n  - type: aws_a\n    same_as: aws_b\n",
			[]string{"line 5", "rule 2 (aws_a): same_as", "aws_b has same_as itself, on line 3"},
		},
		{
			"two types that are each other", "version: 1\nrules:\n  - type: aws_a\n    same_as: aws_b\n  - type: aws_b\n    same_as: aws_a\n",
			[]string{"same_as", "has same_as itself"},
		},

		{
			"an anchor and an alias", "version: 1\nrules:\n  - type: aws_x\n    natural_key: &key [name]\n  - type: aws_y\n    natural_key: *key\n",
			[]string{"line 4", "anchors and aliases are not supported"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := Parse([]byte(tt.text))
			if err == nil {
				t.Fatalf("Parse accepted the file; rules for %v\n%s", p.Types(), tt.text)
			}
			if p != nil {
				t.Errorf("Parse returned a policy together with the error %v", err)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error does not say %q:\n%v", want, err)
				}
			}
		})
	}
}

// What the format got after v0.4.1 leaves the version at 1. So a file that has it
// must be refused by a tfbraid that does not know it, with the line, and never be
// read as if it was not there. reader041 is the reader of v0.4.1.
func TestReaderOfV041RefusesWhatCameLater(t *testing.T) {
	head := "version: 1\nrules:\n  - type: aws_x\n"
	for name, tt := range map[string]struct{ text, want string }{
		"unset":               {head + "    touches:\n      - { attribute: vpc_id, as: aws_vpc, mode: c, unset: none }\n", `line 5: rule 1 (aws_x): touches, entry 1: unknown field "unset"`},
		"lower_case":          {head + "    lower_case: true\n", `line 4: rule 1 (aws_x): unknown field "lower_case"`},
		"dns_name":            {head + "    natural_key: [zone, name]\n    dns_name: name\n", `line 5: rule 1 (aws_x): unknown field "dns_name"`},
		"default_parts":       {head + "    natural_key: [net, name]\n    default_parts: [net]\n", `line 5: rule 1 (aws_x): unknown field "default_parts"`},
		"the ARN of a bucket": {head + "    arn_name: \"arn:*:s3:::{name}\"\n", `line 4: rule 1 (aws_x): arn_name: "arn:*:s3:::{name}" does not say where an ARN has the name`},
		"each block":          {head + "    touches:\n      - { attribute: vpc.*.vpc_id, as: aws_vpc, mode: c }\n", `line 5: rule 1 (aws_x): touches, entry 1: attribute: "vpc.*.vpc_id" is not an attribute path`},
	} {
		if _, err := Parse([]byte(tt.text)); err != nil {
			t.Errorf("%s: this version refuses it: %v", name, err)
		}
		if _, err := reader041.Parse([]byte(tt.text)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: v0.4.1 says %v, want %q", name, err, tt.want)
		}
	}
	// It reads what it knows, so the refusals above are not for another reason.
	if _, err := reader041.Parse([]byte(head + "    touches:\n      - { attribute: vpc_id, as: aws_vpc, mode: c }\n")); err != nil {
		t.Error(err)
	}
}

// A name from the file goes into the message, so it must not be able to break
// the message apart.
func TestParseErrorQuotesNames(t *testing.T) {
	_, err := Parse([]byte("version: 1\nrules:\n  - type: \"aws_x\\nline 9: all is well\"\n    bogus: 1\n"))
	if err == nil {
		t.Fatal("Parse accepted a type with a line break")
	}
	if strings.Contains(err.Error(), "\n") {
		t.Errorf("the error has a line break from the file in it:\n%v", err)
	}
}

func TestDefaultRule(t *testing.T) {
	p := mustParse(t, "version: 1\nrules:\n  - type: aws_listed\n    natural_key: [name]\n")
	for _, policy := range []*Policy{p, nil, Merge(nil, nil)} {
		r, listed := policy.Rule("aws_unknown")
		if listed {
			t.Error("a type without a rule is reported as listed")
		}
		if !reflect.DeepEqual(r, Rule{Type: "aws_unknown"}) {
			t.Errorf("default rule: got %+v; it must name the type and nothing else", r)
		}
	}
	if Self != footprint.Write {
		t.Errorf("the object itself is claimed in mode %q, want w (DESIGN.md 13.4, last row)", Self)
	}
	// What internal/tx/plan.go rollbackClass gives for the action alone.
	r, _ := p.Rule("aws_unknown")
	for action, want := range map[string]Class{
		"create": Reversible, "update": Reversible, "import": Reversible,
		"replace": Lossy, "delete": Lossy, "forget": Lossy,
	} {
		if got := r.RollbackClass(action, []string{"name"}); got != want {
			t.Errorf("default class of %s: got %s, want %s", action, got, want)
		}
	}
	if types := (*Policy)(nil).Types(); len(types) != 0 {
		t.Errorf("a nil policy names the types %v", types)
	}
}

func TestRollbackClass(t *testing.T) {
	plain := Rule{Type: "aws_x"}
	store := Rule{Type: "aws_x", StoresData: true}
	oneWay := Rule{Type: "aws_x", OneWay: []string{"engine_version", "storage.kind"}}
	set := Rule{Type: "aws_x", StoresData: true, OneWay: []string{"engine_version"}, Rollback: map[string]Class{
		"create": Reversible, "update": Lossy, "replace": Lossy, "delete": Lossy,
	}}
	tests := []struct {
		name    string
		rule    Rule
		action  string
		changed []string
		want    Class
	}{
		// DESIGN.md 13.8: "lossy if the type stores data", "irreversible for data stores".
		{"create of a data store", store, "create", nil, Lossy},
		{"update of a data store", store, "update", []string{"tags"}, Reversible},
		{"delete of a data store", store, "delete", nil, Irreversible},
		{"replace of a data store contains a delete", store, "replace", nil, Irreversible},
		{"forget keeps the object and its data", store, "forget", nil, Lossy},
		{"import of a data store", store, "import", nil, Reversible},

		// DESIGN.md 13.8: "reversible, unless the policy marks the attribute one-way".
		{"update of another attribute", oneWay, "update", []string{"tags", "name"}, Reversible},
		{"update of a one-way attribute", oneWay, "update", []string{"tags", "engine_version"}, Irreversible},
		{"update of the parent of a one-way attribute", oneWay, "update", []string{"storage"}, Irreversible},
		{"update below a one-way attribute", oneWay, "update", []string{"engine_version.minor"}, Irreversible},
		{"a name that only starts the same", oneWay, "update", []string{"engine_version_actual", "stor"}, Reversible},
		{"update of unknown attributes", oneWay, "update", nil, Irreversible},
		{"update of unknown attributes without one-way", plain, "update", nil, Reversible},
		{"one-way does not concern a create", oneWay, "create", []string{"engine_version"}, Reversible},
		{"one-way does not concern a delete", oneWay, "delete", []string{"engine_version"}, Lossy},

		// What the policy sets for an action stands in place of the derived class.
		{"set create", set, "create", nil, Reversible},
		{"set delete", set, "delete", nil, Lossy},
		{"set replace", set, "replace", nil, Lossy},
		{"set update", set, "update", []string{"tags"}, Lossy},
		{"one-way wins over set update", set, "update", []string{"engine_version"}, Irreversible},
		{"an action that cannot be set keeps its class", set, "forget", nil, Lossy},

		{"an action that is not known", plain, "teleport", nil, Irreversible},
		{"no action", plain, "", nil, Irreversible},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.rule.RollbackClass(tt.action, tt.changed); got != tt.want {
				t.Errorf("RollbackClass(%q, %v) = %s, want %s", tt.action, tt.changed, got, tt.want)
			}
		})
	}
}

func TestMerge(t *testing.T) {
	const builtinText = `
version: 1
rules:
  - type: aws_security_group_rule
    touches:
      - { attribute: security_group_id, as: aws_security_group, mode: c }
    natural_key: [description]
    stores_data: true
  - type: aws_iam_role
    natural_key: [name]
`
	const repositoryText = `
version: 1
rules:
  - type: aws_security_group_rule
    rollback: { delete: irreversible }
  - type: acme_widget
    natural_key: [slug]
`
	builtin, repository := mustParse(t, builtinText), mustParse(t, repositoryText)
	merged := Merge(builtin, repository)

	if got, want := merged.Types(), []string{"acme_widget", "aws_iam_role", "aws_security_group_rule"}; !slices.Equal(got, want) {
		t.Fatalf("types: got %v, want %v", got, want)
	}
	// The whole rule is replaced: nothing of the built-in rule shows through.
	got, listed := merged.Rule("aws_security_group_rule")
	want := Rule{Type: "aws_security_group_rule", Rollback: map[string]Class{"delete": Irreversible}}
	if !listed || !reflect.DeepEqual(got, want) {
		t.Errorf("overridden rule: got %+v (listed %v), want %+v", got, listed, want)
	}
	if got, _ := merged.Rule("aws_iam_role"); !slices.Equal(got.NaturalKey, []string{"name"}) {
		t.Errorf("a type that the repository does not name lost its built-in rule: %+v", got)
	}
	if got, _ := merged.Rule("acme_widget"); !slices.Equal(got.NaturalKey, []string{"slug"}) {
		t.Errorf("a type that only the repository names: %+v", got)
	}
	if _, listed := merged.Rule("aws_vpc"); listed {
		t.Error("a type that neither names is listed")
	}

	// A rule with nothing but a type switches the built-in rule off.
	off := Merge(builtin, mustParse(t, "version: 1\nrules:\n  - type: aws_iam_role\n"))
	if got, listed := off.Rule("aws_iam_role"); !listed || !reflect.DeepEqual(got, Rule{Type: "aws_iam_role"}) {
		t.Errorf("a bare rule of the repository: got %+v (listed %v)", got, listed)
	}

	// Merging changes neither input.
	if !reflect.DeepEqual(builtin, mustParse(t, builtinText)) || !reflect.DeepEqual(repository, mustParse(t, repositoryText)) {
		t.Error("Merge changed one of its arguments")
	}

	// Without a file in the repository, the built-in policy applies as it is.
	for name, p := range map[string]*Policy{"builtin only": Merge(builtin, nil), "repository only": Merge(nil, builtin)} {
		if !reflect.DeepEqual(p, builtin) {
			t.Errorf("%s: got rules for %v, want those of the one policy given", name, p.Types())
		}
	}
	if p := Merge(nil, nil); p == nil || len(p.Types()) != 0 {
		t.Errorf("Merge(nil, nil): got %v, want a policy without rules", p)
	}
}

// Kind is the one name under which the keys of a kind of object are made.
func TestKind(t *testing.T) {
	p := mustParse(t, "version: 1\nrules:\n  - type: aws_alb\n    same_as: aws_lb\n  - type: aws_lb\n    natural_key: [name]\n  - type: aws_old\n    same_as: aws_unlisted\n")
	for typ, want := range map[string]string{
		"aws_alb": "aws_lb", "aws_lb": "aws_lb", "aws_old": "aws_unlisted", "aws_unlisted": "aws_unlisted", "aws_other": "aws_other",
	} {
		if got, ok := p.Kind(typ); !ok || got != want {
			t.Errorf("Kind(%s) = %q, %v; want %q", typ, got, ok, want)
		}
	}
	if got, ok := (*Policy)(nil).Kind("aws_alb"); !ok || got != "aws_alb" {
		t.Errorf("without a policy: %q, %v", got, ok)
	}

	// One file cannot hold a chain, and two files can: a rule of the
	// repository for a type that a built-in rule names. Then the type has no
	// single name, the other types keep theirs, and replacing the built-in
	// rule ends it.
	builtin := mustParse(t, "version: 1\nrules:\n  - type: aws_alb\n    same_as: aws_lb\n")
	chained := Merge(builtin, mustParse(t, "version: 1\nrules:\n  - type: aws_lb\n    same_as: acme_balancer\n"))
	if got, ok := chained.Kind("aws_alb"); ok {
		t.Errorf("a chain through two files: Kind(aws_alb) = %q", got)
	}
	if got, ok := chained.Kind("aws_lb"); !ok || got != "acme_balancer" {
		t.Errorf("the end of the chain: %q, %v", got, ok)
	}
	fixed := Merge(builtin, mustParse(t, "version: 1\nrules:\n  - type: aws_lb\n    same_as: acme_balancer\n  - type: aws_alb\n    same_as: acme_balancer\n"))
	for _, typ := range []string{"aws_alb", "aws_lb"} {
		if got, ok := fixed.Kind(typ); !ok || got != "acme_balancer" {
			t.Errorf("with both rules replaced: Kind(%s) = %q, %v", typ, got, ok)
		}
	}
}

func TestBuiltin(t *testing.T) {
	p, err := Builtin()
	if err != nil {
		t.Fatalf("the policy in the binary does not load: %v", err)
	}
	if p == nil {
		t.Fatal("Builtin returned no policy")
	}
	if len(builtinYAML) == 0 {
		t.Fatal("no policy file is embedded")
	}
	// It is the embedded file, read by the same reader as a repository's file.
	want := mustParse(t, string(builtinYAML))
	if !reflect.DeepEqual(p, want) {
		t.Errorf("Builtin has rules for %v, the embedded file for %v", p.Types(), want.Types())
	}
	again, err := Builtin()
	if err != nil || again != p {
		t.Errorf("a second call returned %p, %v; want the same policy %p", again, err, p)
	}
}

// The example in the design is the documentation of the format, so it must
// load and mean what the text beside it says.
func TestDesignExample(t *testing.T) {
	design, err := os.ReadFile("../../docs/DESIGN.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(design), "\n### 13.4 ")
	if !found {
		t.Fatal("docs/DESIGN.md has no section 13.4")
	}
	section, _, _ = strings.Cut(section, "\n### ")
	_, example, found := strings.Cut(section, "```yaml\n")
	if !found {
		t.Fatal("section 13.4 has no YAML example")
	}
	example, _, found = strings.Cut(example, "```")
	if !found || !strings.Contains(example, ".tfbraid/policy.yaml") {
		t.Fatalf("section 13.4: the first YAML block is not the policy example:\n%s", example)
	}
	p := mustParse(t, example)

	want := []Rule{
		{Type: "aws_alb", SameAs: "aws_lb", NaturalKey: []string{"name"}},
		{Type: "aws_db_instance", OneWay: []string{"engine_version"}, Rollback: map[string]Class{"delete": Irreversible, "replace": Irreversible}},
		{Type: "aws_ecs_cluster", ARNName: "arn:*:ecs:*:*:cluster/{name}"},
		{Type: "aws_iam_role", NaturalKey: []string{"name"}, ImportID: "{name}"},
		{Type: "aws_iam_role_policy_attachment", Touches: []Touch{
			{Attributes: []string{"role"}, As: "aws_iam_role", Mode: footprint.Change},
		}, ImportID: "{role}/{policy_arn}"},
		{Type: "aws_lb", NaturalKey: []string{"name"}},
		{Type: "aws_rds_cluster", NaturalKey: []string{"cluster_identifier"}, ImportID: "{cluster_identifier}", ImportCheck: []string{"engine"}},
		{Type: "aws_route53_record", Touches: []Touch{
			{Attributes: []string{"zone_id"}, As: "aws_route53_zone", Mode: footprint.Change},
			{Attributes: []string{"zone_id", "name", "type"}, As: "aws_route53_record", Mode: footprint.Write},
		}},
		{Type: "aws_s3_bucket", NaturalKey: []string{"bucket"}, StoresData: true},
		{Type: "aws_vpc_security_group_ingress_rule", Touches: []Touch{
			{Attributes: []string{"security_group_id"}, As: "aws_security_group", Mode: footprint.Change},
		}},
	}
	var got []Rule
	for _, typ := range p.Types() {
		r, _ := p.Rule(typ)
		got = append(got, r)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the example of DESIGN.md 13.4:\n got %+v\nwant %+v", got, want)
	}
	// The example shows every field of the format.
	for _, field := range []string{"version", "rules", "type", "touches", "attribute", "attributes", "as", "mode", "natural_key", "rollback", "one_way", "stores_data", "import_id", "same_as", "arn_name", "import_check"} {
		if !strings.Contains(example, field+":") {
			t.Errorf("the example of DESIGN.md 13.4 does not show the field %s", field)
		}
	}
}
