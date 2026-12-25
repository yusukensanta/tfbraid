package discover

import (
	"maps"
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

// The engines skip a file that an editor left: one whose name starts with a
// dot, ends with a tilde, or starts and ends with a number sign. A name that
// only starts with a number sign is read. And OpenTofu hides a .tf file behind
// the .tofu file of the same name and syntax, not behind the other syntax.
func TestLoadReadsWhatTheEnginesRead(t *testing.T) {
	repo := tree(t, "#a.tf", `locals { hash = 1 }`, "#b.tf#", `locals { autosave = 1 }`, ".c.tf", `locals { hidden = 1 }`, "d.tf~", `locals { backup = 1 }`,
		"e.tf", `locals { e = 1 }`, "e.tofu.json", `{}`, "f.tf.json", `{}`, "f.tofu", `locals { f = 1 }`)
	for _, tofu := range []bool{false, true} {
		cfg, err := Load(repo, ".", tofu)
		if err != nil {
			t.Fatal(err)
		}
		got := slices.Sorted(maps.Keys(cfg[""].Symbols))
		want := []string{"local.e", "local.hash"}
		if tofu {
			want = []string{"local.e", "local.f", "local.hash"}
		}
		if !slices.Equal(got, want) || !cfg[""].JSON {
			t.Errorf("tofu %t: read %v, want %v; JSON %t", tofu, got, want, cfg[""].JSON)
		}
	}
	// A cloud block in a file that the engines read is found there, too.
	if got, err := Unsupported(tree(t, "#a.tf", "terraform {\n  cloud {}\n}", "b.tf", "", "b.tofu.json", "{}"), ".", true); err != nil || got == "" {
		t.Errorf("a cloud block in #a.tf: %q, %v", got, err)
	}
	if got, err := Unsupported(tree(t, "a.tf", "terraform {\n  cloud {}\n}", "a.tofu.json", "{}"), ".", true); err != nil || got == "" {
		t.Errorf("a.tf beside a.tofu.json is read by OpenTofu: %q, %v", got, err)
	}
}

// An override file that says where the state is kept is found in every form
// that an engine reads, and only there (DESIGN.md 13.7).
func TestStateOverride(t *testing.T) {
	const backend = "terraform {\n  backend \"local\" {\n    path = \"/elsewhere/terraform.tfstate\"\n  }\n}\n"
	const backendJSON = `{"terraform": {"backend": {"local": {"path": "/elsewhere/terraform.tfstate"}}}}`
	for name, src := range map[string]string{
		"override.tf":                 backend,
		"zz_override.tf":              backend,
		"zz_override.tofu":            backend,
		"tfbraid_override.tofu":       backend,
		"#zz_override.tf":             backend,
		"override.tf.json":            backendJSON,
		"zz_override.tf.json":         backendJSON,
		"zz_override.tofu.json":       backendJSON,
		"a_override.tf":               "terraform {\n  cloud {\n    organization = \"o\"\n  }\n}\n",
		"b_override.tf":               "terraform {\n  state_store \"x_store\" {}\n}\n",
		"c_override.tf":               "terraform {\n  required_version = \">= 1.6\"\n}\nterraform {\n  backend \"s3\" {}\n}\n",
		"array_override.tf.json":      `{"terraform": [{"required_version": ">= 1.6"}, {"backend": {"s3": {}}}]}`,
		"twice_override.tf.json":      `{"terraform": {"required_version": ">= 1.6"}, "terraform": {"backend": {"s3": {}}}}`,
		"cloud_override.tofu.json":    `{"terraform": {"cloud": {"organization": "o"}}}`,
		"unreadable_override.tf":      "terraform {\n  backend {}\n}\n",
		"unreadable_override.tf.json": `{"terraform": "backend"}`,
	} {
		if got, block, err := StateOverride(tree(t, "main.tf", backend, name, src)); err != nil || got != name || block == "" {
			t.Errorf("%s: found %q (%s), %v", name, got, block, err)
		}
	}
	// A link is read as the engines read it.
	dir := tree(t, "elsewhere/backend", backend)
	if err := os.Symlink(filepath.Join(dir, "elsewhere", "backend"), filepath.Join(dir, "x_override.tf")); err != nil {
		t.Fatal(err)
	}
	if got, block, err := StateOverride(dir); err != nil || got != "x_override.tf" || block != "a backend block" {
		t.Errorf("a link: found %q (%s), %v", got, block, err)
	}
	// Which block it was is said, for the log of the run.
	for src, want := range map[string]string{
		"terraform {\n  cloud {}\n}\n":                   "a cloud block",
		"terraform {\n  state_store \"x_store\" {}\n}\n": "a state_store block",
		"terraform {\n  backend {}\n}\n":                 "a terraform block whose content cannot be read",
	} {
		if _, block, err := StateOverride(tree(t, "x_override.tf", src)); err != nil || block != want {
			t.Errorf("%q: %q, %v, want %q", src, block, err, want)
		}
	}

	for name, src := range map[string]string{
		"main.tf":                backend, // the override of tfbraid replaces it
		"backend.tf.json":        backendJSON,
		"override.txt":           backend,
		"x_override.tfvars":      backend,
		".x_override.tf":         backend, // the engines skip these three
		"x_override.tf~":         backend,
		"#x_override.tf#":        backend,
		"x_override.tftest.hcl":  backend,
		"provider_override.tf":   "provider \"aws\" {\n  region = \"eu-west-1\"\n}\nterraform {\n  required_version = \">= 1.6\"\n}\n",
		"other_override.tf.json": `{"terraform": {"required_version": ">= 1.6"}, "locals": {"backend": {"local": {}}}}`,
		"override/main.tf":       backend, // a directory
	} {
		if got, _, err := StateOverride(tree(t, "a.tf", "", name, src)); err != nil || got != "" {
			t.Errorf("%s: found %q, %v", name, got, err)
		}
	}
	if _, _, err := StateOverride(tree(t, "x_override.tf", "terraform {")); err == nil {
		t.Error("an override file that does not parse was accepted")
	}
	// A file that cannot be read is not passed over: the engine may be able
	// to read what this check could not.
	for name, target := range map[string]string{"a link to nothing": "missing.tf", "a link to a directory": "."} {
		dir := tree(t, "main.tf", "")
		if err := os.Symlink(target, filepath.Join(dir, "x_override.tf")); err != nil {
			t.Fatal(err)
		}
		if got, _, err := StateOverride(dir); err == nil {
			t.Errorf("%s as an override file was passed over: %q", name, got)
		}
	}
}
