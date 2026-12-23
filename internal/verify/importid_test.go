package verify

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestParseImportID(t *testing.T) {
	for _, template := range []string{"{name}", "{bucket}/{key}", "{zone_id}_{name}_{type}", "arn:x:{vpc_config.0.vpc_id}:role/{name}", "{a}{b}"} {
		p := mustParse(t, "version: 1\nrules:\n  - type: aws_x\n    natural_key: [name]\n    import_id: \""+template+"\"\n")
		if r, _ := p.Rule("aws_x"); r.ImportID != template || len(r.NaturalKey) != 1 {
			t.Errorf("%s: the rule is %+v", template, r)
		}
	}
	// A rule without the field has no template, and neither has a type
	// without a rule.
	p := mustParse(t, "version: 1\nrules:\n  - type: aws_x\n    natural_key: [name]\n")
	for _, typ := range []string{"aws_x", "aws_y"} {
		if r, _ := p.Rule(typ); r.ImportID != "" {
			t.Errorf("%s: import ID %q", typ, r.ImportID)
		}
	}
	// A rule of the repository replaces the built-in one as a whole, this
	// field included.
	merged := Merge(mustParse(t, "version: 1\nrules:\n  - type: aws_x\n    import_id: \"{name}\"\n"), mustParse(t, "version: 1\nrules:\n  - type: aws_x\n"))
	if r, _ := merged.Rule("aws_x"); r.ImportID != "" {
		t.Errorf("merged: import ID %q", r.ImportID)
	}

	refused := []struct {
		name, value string
		want        []string
	}{
		{"a number", "7", []string{"line 4", "rule 1 (aws_x): import_id: must be a string"}},
		{"a list", "[\"{name}\"]", []string{"import_id: must be a string"}},
		{"empty", `""`, []string{"line 4", "import_id: is empty"}},
		{"no placeholder", `"name"`, []string{"line 4", "import_id", "names no attribute", "{name}"}},
		{"an empty placeholder", `"{}"`, []string{"line 4", "import_id", "empty placeholder"}},
		{"an empty placeholder among others", `"{bucket}/{}"`, []string{"empty placeholder"}},
		{"an unclosed brace", `"{name"`, []string{"line 4", "import_id", "opening brace that is not closed"}},
		{"an unclosed brace after a placeholder", `"{bucket}/{key"`, []string{"opening brace that is not closed"}},
		{"a brace in a placeholder", `"{a{b}}"`, []string{"opening brace that is not closed"}},
		{"a closing brace alone", `"name}"`, []string{"closing brace that closes nothing"}},
		{"two closing braces", `"{name}}"`, []string{"closing brace that closes nothing"}},
		{"a space in a placeholder", `"{na me}"`, []string{`"na me"`, "not an attribute path"}},
		{"brackets in a placeholder", `"{tags[Name]}"`, []string{"not an attribute path"}},
		{"an expression of the configuration language", `"${name}"`, []string{"dollar sign before a brace", "{name}"}},
		{"a dollar sign that is text", `"$-{name}"`, nil},
		{"a placeholder that starts with a number", `"{0.name}"`, []string{"not an attribute path"}},
		{"a line break", `"{name}\n-x"`, []string{"control character"}},
	}
	for _, tt := range refused {
		_, err := Parse([]byte("version: 1\nrules:\n  - type: aws_x\n    import_id: " + tt.value + "\n"))
		if tt.want == nil {
			if err != nil {
				t.Errorf("%s: %v", tt.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: Parse accepted import_id: %s", tt.name, tt.value)
			continue
		}
		for _, want := range tt.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the error does not say %q:\n%v", tt.name, want, err)
			}
		}
		if strings.Contains(err.Error(), "\n") {
			t.Errorf("%s: the error has a line break in it:\n%v", tt.name, err)
		}
	}
	if _, err := Parse([]byte("version: 1\nrules:\n  - type: aws_x\n    import_id: \"{a}\"\n    import_id: \"{b}\"\n")); err == nil || !strings.Contains(err.Error(), `field "import_id" is written twice`) {
		t.Errorf("the field twice: %v", err)
	}
}

func TestFillImportID(t *testing.T) {
	values := map[string]string{"bucket": "b1", "key": "dir/file", "name": "n"}
	value := func(attribute string) (string, error) {
		if v, ok := values[attribute]; ok {
			return v, nil
		}
		return "", errors.New("is not there")
	}
	for template, want := range map[string]string{
		"{name}": "n", "{bucket}/{key}": "b1/dir/file", "s3://{bucket}:{key}!": "s3://b1:dir/file!", "{name}{name}": "nn",
	} {
		if got, err := (Rule{Type: "aws_x", ImportID: template}).FillImportID(value); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", template, got, err, want)
		}
	}
	// The first value that is missing ends it, and the error names the path.
	got, err := Rule{Type: "aws_x", ImportID: "{bucket}/{version}/{other}"}.FillImportID(value)
	if err == nil || got != "" || err.Error() != "version is not there" {
		t.Errorf("a missing value: %q, %v", got, err)
	}
	// A rule without a template has no import ID of its own.
	if got, err := (Rule{Type: "aws_x"}).FillImportID(value); err == nil || got != "" || !strings.Contains(err.Error(), "aws_x") {
		t.Errorf("no template: %q, %v", got, err)
	}
}

// Value reads a planned object as the plan JSON has it.
func TestValue(t *testing.T) {
	var after, unknown, sensitive any
	decode := func(text string, to *any) {
		t.Helper()
		d := json.NewDecoder(strings.NewReader(text))
		d.UseNumber()
		if err := d.Decode(to); err != nil {
			t.Fatal(err)
		}
	}
	decode(`{"name": "n1", "count": 3, "big": 9007199254740993, "on": true, "empty": "", "none": null,
		"secret": "hunter2", "nested": [{"id": "x", "secret": "hunter3"}], "list": ["a", "b"], "block": {"a": "b"}}`, &after)
	decode(`{"arn": true, "nested": [{"later": true}]}`, &unknown)
	decode(`{"secret": true, "nested": [{"secret": true}]}`, &sensitive)
	tests := []struct{ path, want, err string }{
		{"name", "n1", ""}, {"count", "3", ""}, {"big", "9007199254740993", ""}, {"on", "true", ""}, {"nested.0.id", "x", ""},
		{"empty", "", "has no value"}, {"none", "", "has no value"}, {"nested.4.id", "", "has no value"},
		{"arn", "", "is not known before the apply"}, {"nested.0.later", "", "is not known before the apply"},
		{"secret", "", "is sensitive"}, {"nested.0.secret", "", "is sensitive"},
		{"nme", "", "is not an attribute of the planned object"}, {"name.first", "", "is not an attribute of the planned object"},
		{"block", "", "is not an attribute of the planned object"},
		{"list", "", "is not a single value"},
	}
	for _, tt := range tests {
		got, err := Value(after, unknown, sensitive, tt.path)
		if got != tt.want || (err == nil) != (tt.err == "") || err != nil && err.Error() != tt.err {
			t.Errorf("%s: %q, %v; want %q, %q", tt.path, got, err, tt.want, tt.err)
		}
		if err != nil && strings.Contains(err.Error(), "hunter") {
			t.Errorf("%s: the error holds a value: %v", tt.path, err)
		}
	}
	// A whole object that is sensitive or unknown, and no object at all.
	if _, err := Value(after, nil, true, "name"); err == nil || err.Error() != "is sensitive" {
		t.Errorf("all sensitive: %v", err)
	}
	if _, err := Value(after, true, nil, "name"); err == nil || err.Error() != "is not known before the apply" {
		t.Errorf("all unknown: %v", err)
	}
	if _, err := Value(nil, nil, nil, "name"); err == nil || err.Error() != "has no value" {
		t.Errorf("no object: %v", err)
	}
}
