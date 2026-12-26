package discover

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// side writes files, given as names and contents in turn, over those of the
// base, and loads them.
func side(t *testing.T, base map[string]string, over ...string) Side {
	t.Helper()
	files := maps.Clone(base)
	for i := 0; i < len(over); i += 2 {
		files[over[i]] = over[i+1]
	}
	dir := t.TempDir()
	for name, content := range files {
		at := filepath.Join(dir, "infra", name)
		if err := os.MkdirAll(filepath.Dir(at), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := Load(dir, "infra", false)
	if err != nil {
		t.Fatal(err)
	}
	return Side{Config: cfg, Checkout: dir, Root: "infra"}
}

// What counts as other settings of a provider, and what cannot be told.
func TestSettings(t *testing.T) {
	const (
		same = iota
		other
		untold
	)
	p := Provider{Source: "registry.terraform.io/hashicorp/t", Alias: "us"}
	inM := Provider{Module: "module.m", Source: p.Source}
	block := func(says string) string { return "provider \"t\" {\n  alias = \"us\"\n  " + says + "\n}\n" }
	const calls = `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"}]}`
	module := func(root, m string) map[string]string {
		return map[string]string{"main.tf": root, "m/main.tf": m, manifestAt: calls}
	}
	root := func(says, rest string) map[string]string { return map[string]string{"main.tf": block(says) + rest} }
	output := module(block("region = module.m[\"a\"].region")+"module \"m\" {\n  source   = \"./m\"\n  for_each = local.all\n  in       = each.value\n  tag      = \"x\"\n}\nlocals {\n  all = { a = \"us\" }\n}\n",
		"variable \"in\" {}\nvariable \"tag\" {}\noutput \"region\" { value = var.in }\noutput \"tag\" { value = var.tag }\n")
	inside := module("module \"m\" {\n  source = \"./m\"\n  region = local.r\n}\nlocals { r = \"us\" }\n", "provider \"t\" { region = var.region }\nvariable \"region\" {}\n")
	values := root("region = var.r", "variable \"r\" {}\n")
	values["terraform.tfvars"] = "r = \"us\"\n"
	file := root(`region = file("${path.module}/region.txt")`, "")
	file["region.txt"] = "us"
	keyed := map[string]string{"main.tf": "provider \"t\" {\n  alias    = \"us\"\n  for_each = local.all\n  region   = each.value\n}\nlocals {\n  all = { a = \"us\" }\n}\n"}
	for _, tt := range []struct {
		name  string
		p     Provider
		files map[string]string
		over  []string
		want  int
	}{
		{"nothing", p, root(`region = "us"`, ""), nil, same},
		{"the block", p, root(`region = "us"`, ""), []string{"main.tf", block(`region = "eu"`)}, other},
		{"a nested block", p, root("role {\n arn = \"a\"\n}", ""), []string{"main.tf", block("role {\n arn = \"b\"\n}")}, other},
		{"layout, order, and place", p, root("region = \"us\"\n  id = 1", ""), []string{"main.tf", "", "other.tf", block("id = 1 # one\n\n  region   =   \"us\"")}, same},
		{"a version", p, root(`region = "us"`, ""), []string{"main.tf", block("version = \"~> 2\"\n  region = \"us\"")}, same},
		{"a version that is required", p, root(`region = "us"`, ""), []string{"v.tf", "terraform {\n  required_providers {\n    t = { version = \"2\" }\n  }\n}\n"}, same},
		{"the block of another alias", p, root(`region = "us"`, ""), []string{"b.tf", strings.Replace(block(`region = "eu"`), `"us"`, `"eu"`, 1)}, same},
		{"an override file", p, root(`region = "us"`, ""), []string{"override.tf", block(`region = "eu"`)}, other},
		{"no block any more", p, root(`region = "us"`, ""), []string{"main.tf", ""}, other},
		{"an empty block for none", p, map[string]string{"main.tf": ""}, []string{"main.tf", block("")}, same},
		{"a local", p, root("region = local.r", "locals { r = \"us\" }\n"), []string{"main.tf", block("region = local.r") + "locals { r = \"eu\" }\n"}, other},
		{"a local behind a local", p, root("region = local.r", "locals {\n r = local.s\n s = \"us\"\n}\n"), []string{"main.tf", block("region = local.r") + "locals {\n r = local.s\n s = \"eu\"\n}\n"}, other},
		{"a local that it does not read", p, root("region = local.r", "locals {\n r = \"us\"\n s = 1\n}\n"), []string{"main.tf", block("region = local.r") + "locals {\n r = \"us\"\n s = 2\n}\n"}, same},
		{"the default of a variable", p, root("region = var.r", "variable \"r\" { default = \"us\" }\n"), []string{"main.tf", block("region = var.r") + "variable \"r\" { default = \"eu\" }\n"}, other},
		{"the value of a variable", p, values, []string{"terraform.tfvars", "r = \"eu\"\n"}, other},
		{"a new file of values", p, values, []string{"z.auto.tfvars.json", `{"r": "eu"}`}, other},
		{"values, and no variable", p, root(`region = "us"`, ""), []string{"terraform.tfvars", "r = \"eu\"\n"}, same},
		{"a file", p, file, []string{"region.txt", "eu"}, other},
		{"a file that stays", p, file, nil, same},
		{"a file that is not there", p, root(`region = fileexists("${path.module}/gone") ? "eu" : "us"`, ""), nil, untold},
		{"a path that is computed", p, root(`region = file(local.f)`, "locals { f = \"infra/region.txt\" }\n"), nil, untold},
		{"a resource", p, root("region = t_x.r.region", "resource \"t_x\" \"r\" {}\n"), nil, untold},
		{"a data source", p, root("region = data.t_x.r.region", "data \"t_x\" \"r\" {}\n"), nil, untold},
		{"an ephemeral resource", p, root("token = ephemeral.t_x.r.token", ""), nil, untold},
		{"what is not defined", p, root("region = local.gone", ""), nil, untold},
		{"the variable of a loop", p, root("ids = [for x in [\"a\"] : x.y]", ""), nil, same},
		{"an output", p, output, nil, same},
		{"the value behind an output", p, output, []string{"main.tf", strings.Replace(output["main.tf"], `a = "us"`, `a = "eu"`, 1)}, other},
		{"another argument beside an output", p, output, []string{"main.tf", strings.Replace(output["main.tf"], `"x"`, `"y"`, 1)}, same},
		{"the output itself", p, output, []string{"m/main.tf", strings.Replace(output["m/main.tf"], "value = var.in", "value = \"eu\"", 1)}, other},
		{"a block in a module", inM, inside, nil, same},
		{"the argument that it reads", inM, inside, []string{"main.tf", strings.Replace(inside["main.tf"], `"us"`, `"eu"`, 1)}, other},
		{"an argument that is new", inM, module("module \"m\" { source = \"./m\" }\n", "provider \"t\" { region = var.region }\nvariable \"region\" { default = \"us\" }\n"),
			[]string{"main.tf", "module \"m\" {\n  source = \"./m\"\n  region = \"eu\"\n}\n"}, other},
		{"a module that is not there", inM, root("", ""), nil, untold},
		{"for_each", p, keyed, []string{"main.tf", strings.Replace(keyed["main.tf"], `a = "us"`, `a = "eu"`, 1)}, other},
		{"a file in JSON syntax", p, root(`region = "us"`, ""), []string{"x.tf.json", `{}`}, untold},
		{"two names for one source", p, map[string]string{"main.tf": block(`region = "us"`) + strings.Replace(block(`region = "eu"`), `"t"`, `"u"`, 1) +
			"terraform {\n  required_providers {\n    t = { source = \"hashicorp/t\" }\n    u = { source = \"hashicorp/t\" }\n  }\n}\n"}, nil, untold},
	} {
		x, all := side(t, tt.files).Settings(tt.p, false)
		y, too := side(t, tt.files, tt.over...).Settings(tt.p, false)
		got := same
		if !all || !too {
			got = untold
		} else if !maps.Equal(x, y) {
			got = other
		}
		if got != tt.want {
			t.Errorf("%s: %d, want %d\n%v\n%v", tt.name, got, tt.want, x, y)
		}
	}
}
