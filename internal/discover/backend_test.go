package discover

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func backendsOf(t *testing.T, tofu bool, files map[string]string) ([]Backend, error) {
	t.Helper()
	repo := t.TempDir()
	for name, src := range files {
		path := filepath.Join(repo, "root", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return Backends(repo, "root", tofu)
}

const (
	s3Block = "terraform {\n  backend \"s3\" {\n    bucket = \"b\"\n    key    = \"k\"\n  }\n}\n"
	s3JSON  = `{"terraform": {"backend": {"s3": {"key": "k", "bucket": "b"}}}}`
)

func TestBackendsAreTheSame(t *testing.T) {
	base := map[string]string{"main.tf": s3Block}
	varied := func(def string) map[string]string {
		return map[string]string{"main.tf": "terraform {\n  backend \"local\" { path = local.p }\n}\nlocals { p = \"${var.p}.x\" }\nvariable \"p\" { default = \"" + def + "\" }"}
	}
	with := func(files map[string]string, more ...string) map[string]string {
		out := map[string]string{}
		for name, src := range files {
			out[name] = src
		}
		for i := 0; i < len(more); i += 2 {
			out[more[i]] = more[i+1]
		}
		return out
	}
	fromFile := map[string]string{"main.tf": `terraform {
  backend "local" { path = file("${path.module}/p.txt") }
}`, "p.txt": "one"}
	nested := func(blocks string) map[string]string {
		return map[string]string{"main.tf": "terraform {\n  backend \"remote\" {\n" + blocks + "\n  }\n}"}
	}
	for name, tt := range map[string]struct {
		from, to map[string]string
		same     bool
		engine   string // only this one; both without
	}{
		"moved, reformatted, commented, and in another order": {from: base, same: true, to: map[string]string{
			"main.tf": "", "z.tf": "# c\nterraform {\n\n  backend \"s3\" { // c\n    key=\"k\" /* c */\n    bucket =    \"b\"\n  }\n}"}},
		"the rest of the terraform block":                   {from: base, to: with(base, "v.tf", "terraform {\n  required_version = \">= 1.6\"\n}"), same: true},
		"in JSON syntax":                                    {from: base, to: map[string]string{"main.tf.json": s3JSON}, same: true},
		"another value":                                     {from: base, to: map[string]string{"main.tf": strings.Replace(s3Block, `"k"`, `"k2"`, 1)}},
		"another value in JSON":                             {from: base, to: map[string]string{"main.tf.json": strings.Replace(s3JSON, `"k"`, `"k2"`, 1)}},
		"another type of value":                             {from: base, to: map[string]string{"main.tf.json": strings.Replace(s3JSON, `"k"`, `1`, 1)}},
		"an argument more":                                  {from: base, to: map[string]string{"main.tf": strings.Replace(s3Block, "bucket", "region = \"r\"\n bucket", 1)}},
		"another type":                                      {from: base, to: map[string]string{"main.tf": strings.Replace(s3Block, `"s3"`, `"gcs"`, 1)}},
		"removed":                                           {from: base, to: map[string]string{"main.tf": "terraform {}"}},
		"added":                                             {from: map[string]string{"main.tf": ""}, to: base},
		"twice":                                             {from: base, to: with(base, "again.tf", s3Block)},
		"a cloud block":                                     {from: nil, to: map[string]string{"main.tf.json": `{"terraform": {"cloud": {"organization": "o"}}}`}},
		"a state store":                                     {from: nil, to: map[string]string{"main.tf": "terraform {\n  state_store \"x_y\" {\n    provider \"x\" {}\n  }\n}"}},
		"a state store of another provider":                 {from: map[string]string{"main.tf": "terraform {\n  state_store \"x_y\" {\n    provider \"x\" {}\n  }\n}"}, to: map[string]string{"main.tf": "terraform {\n  state_store \"x_y\" {\n    provider \"x\" { a = 1 }\n  }\n}"}},
		"an override file":                                  {from: base, to: with(base, "override.tf", "terraform {\n  backend \"local\" {}\n}")},
		"a .tofu file":                                      {from: base, to: with(base, "x.tofu", s3Block), engine: "tofu"},
		"a .tofu file, which Terraform skips":               {from: base, to: with(base, "x.tofu", s3Block), same: true, engine: "terraform"},
		"a .tofu file in place of the .tf file":             {from: base, to: with(base, "main.tofu", ""), engine: "tofu"},
		"the same, which Terraform skips":                   {from: base, to: with(base, "main.tofu", ""), same: true, engine: "terraform"},
		"the file of an editor":                             {from: base, to: with(base, ".x.tf", s3Block, "x.tf~", s3Block), same: true},
		"a nested block":                                    {from: nested("workspaces { name = \"a\" }"), to: nested("workspaces { name = \"b\" }")},
		"a nested block, reformatted":                       {from: nested("workspaces { name = \"a\" }"), to: nested("workspaces {\n name=\"a\"\n}"), same: true},
		"nested blocks of two types, reordered":             {from: nested("x {}\ny {}"), to: nested("y {}\nx {}"), same: true},
		"nested blocks of one type, reordered":              {from: nested("x { a = 1 }\nx { a = 2 }"), to: nested("x { a = 2 }\nx { a = 1 }")},
		"a value behind a local and a variable":             {from: varied("one"), to: varied("two")},
		"a value behind them that stays":                    {from: varied("one"), to: with(varied("one"), "o.tf", "locals { other = 1 }"), same: true},
		"a value in a variable file":                        {from: varied("one"), to: with(varied("one"), "x.auto.tfvars", `p = "two"`)},
		"another value in a variable file":                  {from: with(varied("one"), "terraform.tfvars.json", `{"p": "one"}`), to: with(varied("one"), "terraform.tfvars.json", `{"p": "two"}`)},
		"another variable in a variable file":               {from: varied("one"), to: with(varied("one"), "terraform.tfvars", `q = "two"`), same: true},
		"the content of a file":                             {from: fromFile, to: with(fromFile, "p.txt", "two")},
		"a file that stays":                                 {from: fromFile, to: with(fromFile, "q.txt", "two"), same: true},
		"a template in JSON, which is no constant":          {from: map[string]string{"main.tf": "terraform {\n  backend \"local\" { path = \"x\" }\n}"}, to: map[string]string{"main.tf.json": `{"terraform": {"backend": {"local": {"path": "${\"x\"}"}}}}`}},
		"a template in JSON, and its text in native syntax": {from: map[string]string{"main.tf": "terraform {\n  backend \"local\" { path = \"$${1}\" }\n}"}, to: map[string]string{"main.tf.json": `{"terraform": {"backend": {"local": {"path": "${1}"}}}}`}},
		"a variable in a template in JSON":                  {from: map[string]string{"main.tf.json": `{"terraform": {"backend": {"local": {"path": "${var.p}"}}}}`, "v.tf": `variable "p" { default = "a" }`}, to: map[string]string{"main.tf.json": `{"terraform": {"backend": {"local": {"path": "${var.p}"}}}}`, "v.tf": `variable "p" { default = "b" }`}},
	} {
		for _, engine := range []string{"terraform", "tofu"} {
			if tt.engine != "" && tt.engine != engine {
				continue
			}
			t.Run(engine+"/"+name, func(t *testing.T) {
				from, err := backendsOf(t, engine == "tofu", with(tt.from, "z0.tf", ""))
				if err != nil {
					t.Fatal(err)
				}
				to, err := backendsOf(t, engine == "tofu", tt.to)
				if err != nil {
					t.Fatal(err)
				}
				b, _, differ := OtherBackend(from, to)
				if differ == tt.same {
					t.Errorf("they differ: %t (%s block in %s)", differ, b.Kind, b.File)
				}
				if _, _, back := OtherBackend(to, from); back != differ {
					t.Error("the comparison depends on the direction")
				}
				if strings.Contains(fmt.Sprintf("%+v", from), `"b"`) {
					t.Errorf("a value of the block is kept: %+v", from)
				}
			})
		}
	}
}

// What cannot be read is an error that names the file, and never no block.
func TestBackendsThatCannotBeRead(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"no type":                        {"x.tf": "terraform {\n  backend {}\n}"},
		"two types":                      {"x.tf": "terraform {\n  backend \"a\" \"b\" {}\n}"},
		"a label on terraform":           {"x.tf": "terraform \"x\" {}"},
		"JSON that is no object":         {"x.tf.json": `{"terraform": {"backend": "local"}}`},
		"no JSON":                        {"x.tf.json": `{`},
		"no HCL":                         {"x.tf": "terraform {"},
		"a path that is not known":       {"x.tf": "terraform {\n  backend \"local\" { path = file(var.p) }\n}"},
		"a template file":                {"x.tf": "terraform {\n  backend \"local\" { path = templatefile(\"${path.module}/t\", {}) }\n}", "t": "x"},
		"a function of a provider":       {"x.tf": "terraform {\n  backend \"local\" { path = local.p }\n}\nlocals { p = provider::a::b() }"},
		"a local in JSON syntax":         {"b.tf": "terraform {\n  backend \"local\" { path = local.p }\n}", "x.tf.json": `{"locals": {"p": "a"}}`},
		"a variable in an override file": {"b.tf": "terraform {\n  backend \"local\" { path = var.p }\n}\nvariable \"p\" { default = \"a\" }", "x.tf_override.tf": "variable \"p\" { default = \"b\" }"},
		"a name that is not defined":     {"x.tf": "terraform {\n  backend \"local\" { path = var.p }\n}"},
		"a template as a nested name":    {"x.tf.json": `{"terraform": {"backend": {"local": {"path": {"${var.p}": 1}}}}}`},
		"a directory":                    {"x.tf": "terraform {\n  backend \"local\" { path = file(\"${path.module}/d\") }\n}", "d/f": ""},
	} {
		t.Run(name, func(t *testing.T) {
			blocks, err := backendsOf(t, true, files)
			var bad *UnreadableBackend
			if !errors.As(err, &bad) || !strings.HasPrefix(bad.File, "x.tf") || bad.Detail == "" {
				t.Errorf("%+v, %v", blocks, err)
			}
		})
	}
}

// Where the block stays and something behind it does not, that is named.
func TestOtherBackendNamesWhatIsBehind(t *testing.T) {
	block := "terraform {\n  backend \"local\" { path = \"${var.p}${local.q}\" }\n}\nlocals { q = file(\"q.txt\") }\n"
	variable := "variable \"p\" { default = \"a\" }"
	base := map[string]string{"b.tf": block, "v.tf": variable, "q.txt": "q"}
	for change, want := range map[[2]string][2]string{
		{"v.tf", strings.Replace(variable, `"a"`, `"b"`, 1)}: {"var.p", "root/v.tf"},
		{"x.auto.tfvars", `p = "b"`}:                         {"value of var.p in x.auto.tfvars", "root/x.auto.tfvars"},
		{"q.txt", "r"}:                                       {"file root/q.txt", "root/q.txt"},
	} {
		files := map[string]string{"b.tf": block, "v.tf": variable, "q.txt": "q"}
		files[change[0]] = change[1]
		from, err := backendsOf(t, true, base)
		if err != nil {
			t.Fatal(err)
		}
		to, err := backendsOf(t, true, files)
		if err != nil {
			t.Fatal(err)
		}
		for _, sides := range [][2][]Backend{{from, to}, {to, from}} {
			if b, _, differ := OtherBackend(sides[0], sides[1]); !differ || b.File != "b.tf" || b.Behind != want[0] || b.BehindFile != want[1] {
				t.Errorf("%s: %t, %+v", change[0], differ, b)
			}
		}
	}
}

// The blocks that are refused in native syntax are refused in JSON as well.
func TestUnsupportedInJSON(t *testing.T) {
	for src, want := range map[string]string{
		`{"terraform": {"encryption": {"key_provider": {}}}}`:         "encryption",
		`{"terraform": [{"cloud": {"organization": "o"}}]}`:           "cloud",
		`{"terraform": {"required_version": ">= 1.6"}, "locals": {}}`: "",
	} {
		repo := t.TempDir()
		if err := os.WriteFile(filepath.Join(repo, "x.tf.json"), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		if why, err := Unsupported(repo, ".", true); err != nil || !strings.Contains(why, want) || (why == "") != (want == "") {
			t.Errorf("%s: %q, %v", src, why, err)
		}
	}
}

// Backends is BackendsIn for a directory that is its own work tree.
func Backends(repo, root string, tofu bool) ([]Backend, error) {
	return BackendsIn(repo, root, tofu, WorkTree{Repo: repo})
}
