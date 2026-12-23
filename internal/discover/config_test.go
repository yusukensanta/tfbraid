package discover

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// tree writes files, given as alternating names and contents, below a new
// directory.
func tree(t *testing.T, files ...string) string {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i < len(files); i += 2 {
		name := filepath.Join(dir, files[i])
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(files[i+1]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func refs(sym *Symbol) string {
	var out []string
	for _, r := range sym.Refs {
		out = append(out, strings.Join(append([]string{r.Root}, r.Path...), " "))
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func TestLoad(t *testing.T) {
	repo := tree(t,
		"env/prod/main.tf", `
locals {
  a = var.v
  b = [for k, x in aws_x.many : x.id if k != local.a]
}
resource "aws_x" "one" {
  name       = aws_x.many["k"].tags.Name
  first      = aws_x.many[0].id
  dynamic    = aws_x.many[local.a].id
  all        = aws_x.many[*].id
  body       = templatefile("${path.module}/tpl/a.tpl", { x = module.net.id })
  other      = file("../shared.txt")
  outside    = file("/etc/hosts")
  computed   = file(local.a)
  listing    = fileset(path.root, "*.json")
  depends_on = [aws_x.ordering]
  lifecycle {
    replace_triggered_by = [aws_x.trigger.id]
  }
}
module "net" {
  source   = "../../modules/net"
  for_each = local.b
  cidr     = data.aws_y.z.cidr
}
moved {
  from = aws_x.old
  to   = aws_x.one
}
`,
		"env/prod/.terraform/modules/modules.json",
		`{"Modules":[{"Key":"","Source":"","Dir":"."},{"Key":"net","Source":"../../modules/net","Dir":"../../modules/net"},
		  {"Key":"net.sub","Source":"./sub","Dir":"../../modules/net/sub"}]}`,
		"modules/net/main.tf", `variable "cidr" {}
output "id" { value = file("${path.module}/id.txt") }`,
		"modules/net/sub/x.tf", "",
		"env/prod/a.tofu", `locals { tofu = 1 }`,
		"env/prod/.hidden.tf", `syntax error {`,
		"env/prod/notes.txt", `not configuration`,
	)
	cfg, err := Load(repo, "env/prod", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(func(yield func(string) bool) {
		for k, m := range cfg {
			if !yield(k + "=" + m.Dir) {
				return
			}
		}
	}); !slices.Equal(got, []string{"=env/prod", "module.net.module.sub=modules/net/sub", "module.net=modules/net"}) {
		t.Errorf("modules = %q", got)
	}
	root := cfg[""]
	if _, ok := root.Symbols["local.tofu"]; ok {
		t.Error("Terraform does not read .tofu files")
	}
	one := root.Symbols["aws_x.one"]
	if got, want := refs(one), `aws_x many, aws_x many, aws_x many ["k"] tags Name, aws_x many [0] id, `+
		`aws_x trigger id, local a, local a, module net id, path module, path root`; got != want {
		t.Errorf("refs = %s", got)
	}
	slices.Sort(one.Files)
	if want := []string{"", "", "env/prod", "env/prod/tpl/a.tpl", "env/shared.txt"}; !slices.Equal(one.Files, want) {
		t.Errorf("files = %q, want %q", one.Files, want)
	}
	if got := refs(root.Symbols["local.b"]); got != "aws_x many, k, local a, x id" {
		t.Errorf("refs of local.b = %s", got)
	}
	call := root.Symbols["module.net"]
	if refs(call) != "local b" || refs(call.Args["cidr"]) != "data aws_y z cidr" || len(call.Args) != 1 {
		t.Errorf("module call: %s / %+v", refs(call), call.Args)
	}
	if root.Other["moved"] == "" || len(root.Other) != 1 {
		t.Errorf("other = %v", root.Other)
	}
	if got := cfg["module.net"].Symbols["output.id"].Files; !slices.Equal(got, []string{"modules/net/id.txt"}) {
		t.Errorf("files of the module = %q", got)
	}
}

func TestLoadFileRules(t *testing.T) {
	repo := tree(t, "a.tf", `locals { a = "tf" }`, "a.tofu", `locals { a = "tofu" }`,
		"b.tf", `locals { b = 1 }`, "c.tf.json", `{}`)
	tf, err := Load(repo, ".", false)
	if err != nil {
		t.Fatal(err)
	}
	tofu, err := Load(repo, ".", true)
	if err != nil {
		t.Fatal(err)
	}
	if tf[""].Symbols["local.a"].Digest == tofu[""].Symbols["local.a"].Digest {
		t.Error("OpenTofu must read a.tofu in place of a.tf")
	}
	if tofu[""].Symbols["local.b"] == nil || !tf[""].JSON {
		t.Error("b.tf or c.tf.json was missed")
	}
	if _, err := Load(tree(t, "a.tf", "locals {"), ".", false); err == nil {
		t.Error("a syntax error was accepted")
	}
}

func TestUnsupported(t *testing.T) {
	for src, want := range map[string]string{
		`terraform { required_version = ">= 1.6" }`:                            "",
		"terraform {\n  backend \"s3\" {}\n}":                                  "",
		"terraform {\n  cloud {\n    organization = \"o\"\n  }\n}":             "HCP Terraform",
		"terraform {\n  encryption {\n    key_provider \"x\" \"y\" {}\n  }\n}": "state encryption",
	} {
		got, err := Unsupported(tree(t, "env/main.tf", src), "env", true)
		if err != nil || (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: %q, %v", src, got, err)
		}
	}
}

func TestDigest(t *testing.T) {
	load := func(src string) map[string]*Symbol {
		cfg, err := Load(tree(t, "main.tf", src), ".", false)
		if err != nil {
			t.Fatal(err)
		}
		return cfg[""].Symbols
	}
	digests := func(src string) map[string]string {
		out := map[string]string{}
		for k, s := range load(src) {
			out[k] = s.Digest
			for name, a := range s.Args {
				out[k+" "+name] = a.Digest
			}
		}
		return out
	}
	const src = `
locals {
  a = 1
  b = upper("x")
}
resource "t" "n" {
  x = local.a
}
module "m" {
  source = "./m"
  v      = 1
  w      = 2
}`
	base := digests(src)
	same := digests(strings.NewReplacer("a = 1", "a    =  1 # one", `resource "t" "n" {`, "# why\nresource \"t\" \"n\" {\n\n  /* note */").Replace(src))
	if !reflect.DeepEqual(base, same) {
		t.Errorf("comments or layout changed a digest:\n%v\n%v", base, same)
	}
	for change, want := range map[string]string{
		`upper("x")`:      "local.b",
		"x = local.a":     "t.n",
		"v      = 1":      "module.m v",
		`source = "./m"`:  "module.m",
		`"t" "n"`:         "t.n",
		"a = 1\n  b":      "local.a",
		"w      = 2\n}":   "module.m w",
		"local.a\n}\nmod": "",
	} {
		replacement := map[string]string{
			`upper("x")`: `lower("x")`, "x = local.a": "x = local.b", "v      = 1": "v = 2", `source = "./m"`: `source = "./n"`,
			`"t" "n"`: `"t" "n" /* c */`, "a = 1\n  b": "a = 2\n  b", "w      = 2\n}": "}", "local.a\n}\nmod": "local.a\n}\n\n\nmod",
		}[change]
		got := digests(strings.Replace(src, change, replacement, 1))
		var differ []string
		for k := range base {
			if base[k] != got[k] {
				differ = append(differ, k)
			}
		}
		if change == `"t" "n"` {
			want = "" // only a comment was added
		}
		if strings.Join(differ, ",") != want {
			t.Errorf("after replacing %q, changed: %v, want %q", change, differ, want)
		}
	}
}
