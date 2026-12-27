package discover

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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

// with returns the files and others, given as names and contents in turn.
func with(files map[string]string, over ...string) map[string]string {
	out := maps.Clone(files)
	for i := 0; i < len(over); i += 2 {
		out[over[i]] = over[i+1]
	}
	return out
}

// A commit chooses what is under the name of a file. A pipe is not read, nor
// what is not in the checkout, or is too large.
func TestSettingsReadRegularFilesOnly(t *testing.T) {
	files := map[string]string{"main.tf": "provider \"t\" {\n  credentials = \"key\"\n  region = var.r\n}\nvariable \"r\" {}\n"}
	outside := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(outside, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"key", "terraform.tfvars"} {
		for what, make := range map[string]func(string) error{
			"a pipe":             func(at string) error { return exec.Command("mkfifo", at).Run() },
			"a link to a device": func(at string) error { return os.Symlink("/dev/zero", at) },
			"a link out":         func(at string) error { return os.Symlink(outside, at) },
			"a link to itself":   func(at string) error { return os.Symlink(name, at) },
			"a file that is too large": func(at string) error {
				return errors.Join(os.WriteFile(at, nil, 0o600), os.Truncate(at, maxSettingsFile+1))
			},
		} {
			s := side(t, files)
			if err := make(filepath.Join(s.Checkout, "infra", name)); err != nil {
				t.Skipf("%s: %v", what, err)
			}
			if _, all := s.Settings(Provider{Source: "registry.terraform.io/hashicorp/t"}, false); all {
				t.Errorf("%s as %s was read", what, name)
			}
		}
		s := side(t, files, "real", "r = 1\n")
		if err := os.Symlink("real", filepath.Join(s.Checkout, "infra", name)); err != nil {
			t.Skip(err)
		}
		if _, all := s.Settings(Provider{Source: "registry.terraform.io/hashicorp/t"}, false); !all {
			t.Errorf("a link in the checkout as %s was not read", name)
		}
	}
}

// What a path comes to is not told, and that it is of another directory is: a
// plan goes by what is known to differ.
func TestSettingsUnderAnotherDirectory(t *testing.T) {
	files := map[string]string{"main.tf": "provider \"t\" { config = module.m.dir }\nmodule \"m\" { source = \"./a\" }\n",
		"a/m.tf": "output \"dir\" { value = path.module }\n", "b/m.tf": "output \"dir\" { value = path.module }\n"}
	told := func(dir string) map[string]string {
		// The call says the same, as for a module that is fetched anew.
		s := side(t, files, manifestAt, `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"`+dir+`"}]}`)
		told, _ := s.Settings(Provider{Source: "registry.terraform.io/hashicorp/t"}, false)
		return told
	}
	if a, b := told("a"), told("b"); maps.Equal(a, b) || !maps.Equal(a, told("a")) {
		t.Errorf("%v\n%v", a, b)
	}
}

// Files of values that the engine is told to read.
func TestSettingsOfVarFiles(t *testing.T) {
	files := map[string]string{"main.tf": "provider \"t\" { region = var.r }\nvariable \"r\" {}\n", "terraform.tfvars": "r = \"x\"\n", "envs/prod.tfvars": "r = \"us\"\n"}
	told := func(s Side) (map[string]string, bool) {
		return s.Settings(Provider{Source: "registry.terraform.io/hashicorp/t"}, false)
	}
	a, b := side(t, files), side(t, files, "envs/prod.tfvars", "r = \"eu\"\n")
	if x, _ := told(a); true {
		if y, all := told(b); !all || !maps.Equal(x, y) {
			t.Errorf("a file that nobody names counts: %v %v", x, y)
		}
	}
	a.VarFiles, b.VarFiles = []string{"envs/prod.tfvars"}, []string{"envs/prod.tfvars"}
	x, all := told(a)
	if y, too := told(b); !all || !too || maps.Equal(x, y) {
		t.Errorf("%v %v, %t %t", x, y, all, too)
	}
	for _, file := range []string{filepath.Join(a.Checkout, "infra", "envs", "prod.tfvars"), "gone.tfvars", "../../x.tfvars"} {
		if a.VarFiles = []string{file}; true {
			if _, all := told(a); all {
				t.Errorf("%s is told", file)
			}
		}
	}
	// A value that is given by itself, whatever the files say. That of another
	// variable is nothing to the provider.
	for given, want := range map[string]bool{"r": false, "other": true} {
		if b.GivenVars = []string{given}; true {
			if _, all := told(b); all != want {
				t.Errorf("with a value for %s: %t", given, all)
			}
		}
	}
	if b.GivenVars, b.UnreadVars = nil, true; true {
		if _, all := told(b); all {
			t.Error("a file that nobody can name is told")
		}
	}
}

// A change of what a block reads is one of the block. What cannot be told is
// none, and neither is what no block reads.
func TestSettingsDiffer(t *testing.T) {
	files := map[string]string{
		"main.tf": "provider \"t\" { region = local.r }\nlocals {\n  r = \"us\"\n  n = 1\n}\nresource \"t_x\" \"x\" { n = 1 }\n" +
			"provider \"u\" {\n  alias = \"a\"\n  key = t_x.x.key\n  region = local.s\n  zone = data.t_y.d.zone\n}\nlocals { s = 1 }\ndata \"t_y\" \"d\" { ask = 1 }\n",
	}
	change := func(from, to string) Side {
		return side(t, files, "main.tf", strings.Replace(files["main.tf"], from, to, 1))
	}
	base := side(t, files)
	for name, tt := range map[string]struct {
		head Side
		want bool
	}{
		"nothing":                            {side(t, files), false},
		"a local that a block reads":         {change(`r = "us"`, `r = "eu"`), true},
		"a local that no block reads":        {change("n = 1\n}", "n = 2\n}"), false},
		"the resource that a block reads":    {change("{ n = 1 }", "{ n = 2 }"), false},
		"what a data source is asked with":   {side(t, files, "main.tf", strings.Replace(files["main.tf"], "ask = 1", "ask = 2", 1)), true},
		"what is told beside what is not":    {change("s = 1", "s = 2"), true},
		"a block that is gone":               {change("provider \"t\" { region = local.r }", ""), true},
		"a module that is new, with a block": {side(t, files, "m/m.tf", "provider \"t\" { region = \"x\" }\n"), false},
	} {
		if got := SettingsDiffer(base, tt.head, false); got != tt.want {
			t.Errorf("%s: %t", name, got)
		}
		if got := exclusive(Input{BaseConfig: base.Config, HeadConfig: tt.head.Config, Resettled: tt.want}); (got != "") != tt.want {
			t.Errorf("%s: exclusive for %q", name, got)
		}
	}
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
	count := func(n int) map[string]string {
		return module(block("on = length(module.m) > 0")+fmt.Sprintf("module \"m\" {\n  source = \"./m\"\n  count  = %d\n}\n", n), "output \"x\" { value = 1 }\n")
	}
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
		{"another variable of the same file", p, values, []string{"terraform.tfvars", "r = \"us\" # same\nn = 2\n"}, same},
		{"a file of values that nobody reads", p, values, []string{"prod.tfvars", "r = \"eu\"\n"}, same},
		{"a file of values that a later one overrules", p, with(values, "z.auto.tfvars", "r = \"us\"\n"), []string{"terraform.tfvars", "r = \"eu\"\n"}, same},
		{"a file of values that cannot be parsed", p, with(values, "terraform.tfvars", "r = = 1\n"), []string{"terraform.tfvars", "r = = 2\n"}, other},
		{"values in JSON", p, with(root("region = var.r", "variable \"r\" {}\n"), "terraform.tfvars.json", `{"r": "us", "n": 1}`), []string{"terraform.tfvars.json", `{"n": 2, "r": "us"}`}, same},
		{"a file", p, file, []string{"region.txt", "eu"}, other},
		{"a file that the provider reads", p, with(root(`credentials = "key.json"`, ""), "key.json", "1"), []string{"key.json", "2"}, other},
		{"one that is new", p, root(`credentials = "key.json"`, ""), []string{"key.json", "2"}, other},
		{"one that a variable names", p, with(values, "terraform.tfvars", "r = \"kube/a\"\n", "kube/a", "1"), []string{"kube/a", "2"}, other},
		{"one in a list of values", p, with(values, "terraform.tfvars", "r = [\"x\", \"kube/a\"]\n", "kube/a", "1"), []string{"kube/a", "2"}, other},
		{"one in an object of values", p, with(values, "terraform.tfvars", "r = { a = [{ path = \"kube/a\" }] }\n", "kube/a", "1"), []string{"kube/a", "2"}, other},
		{"one in a list in JSON", p, with(root("region = var.r", "variable \"r\" {}\n"), "terraform.tfvars.json", `{"r": ["kube/a"]}`, "kube/a", "1"), []string{"kube/a", "2"}, other},
		{"one in an object in JSON", p, with(root("region = var.r", "variable \"r\" {}\n"), "terraform.tfvars.json", `{"r": {"a": [{"path": "kube/a"}]}}`, "kube/a", "1"), []string{"kube/a", "2"}, other},
		{"a path of the module", p, root(`config = "${path.module}/x"`, ""), nil, untold},
		{"a path beside a file that is read", p, with(root(`region = "${file("${path.module}/region.txt")}${path.root}"`, ""), "region.txt", "us"), nil, untold},
		{"the function of a provider", p, root(`region = provider::x::read("a")`, ""), nil, untold},
		{"a text that is the name of a directory", p, with(root(`region = "us"`, ""), "us/x", "1"), []string{"us/x", "2"}, same},
		{"a file that stays", p, file, nil, same},
		{"a file that is not there", p, root(`region = fileexists("${path.module}/gone") ? "eu" : "us"`, ""), nil, untold},
		{"a path that is computed", p, root(`region = file(local.f)`, "locals { f = \"infra/region.txt\" }\n"), nil, untold},
		{"a path that a local, a variable, and a value make", p, with(root(`region = file("${path.module}/env/${local.e}-${var.v}.txt")`, "locals { e = \"${var.w}\" }\nvariable \"v\" { default = \"a\" }\nvariable \"w\" {}\n"),
			"terraform.tfvars", "w = \"prod\"\n", "env/prod-a.txt", "us"), []string{"env/prod-a.txt", "eu"}, other},
		{"another file beside that", p, with(root(`region = file("${path.module}/env/${local.e}.txt")`, "locals { e = \"prod\" }\n"), "env/prod.txt", "us", "env/dev.txt", "us"), []string{"env/dev.txt", "eu"}, same},
		{"a path that an argument makes", inM, module("module \"m\" {\n  source = \"./m\"\n  e = local.e\n}\nlocals { e = \"prod\" }\n", "provider \"t\" { region = file(\"${path.root}/${var.e}.txt\") }\nvariable \"e\" {}\n"),
			[]string{"prod.txt", "eu"}, untold},
		{"a path that a resource makes", p, root("region = file(\"${t_x.r.id}\")", "resource \"t_x\" \"r\" {}\n"), nil, untold},
		{"a path that goes in a circle", p, root("region = file(local.a)", "locals {\n a = local.b\n b = local.a\n}\n"), nil, untold},
		{"the description and the checks of a variable", p, root("region = var.r", "variable \"r\" { default = \"us\" }\n"),
			[]string{"main.tf", block("region = var.r") + "variable \"r\" {\n  default = \"us\"\n  description = \"x\"\n  sensitive = true\n  validation {\n    condition = var.r != local.x\n    error_message = \"no\"\n  }\n}\nlocals { x = 1 }\n"}, same},
		{"the type of a variable", p, root("region = var.r", "variable \"r\" { default = \"us\" }\n"), []string{"main.tf", block("region = var.r") + "variable \"r\" {\n  default = \"us\"\n  type = string\n}\n"}, other},
		{"a resource", p, root("region = t_x.r.region", "resource \"t_x\" \"r\" {}\n"), nil, untold},
		{"what a data source is asked with", p, root("region = data.t_x.r.region", "data \"t_x\" \"r\" { of = local.o }\nlocals { o = 1 }\n"), nil, untold},
		{"a data source", p, root("region = data.t_x.r.region", "data \"t_x\" \"r\" {}\n"), nil, untold},
		{"an ephemeral resource", p, root("token = ephemeral.t_x.r.token", ""), nil, untold},
		{"what is not defined", p, root("region = local.gone", ""), nil, untold},
		{"the variable of a loop", p, root("ids = [for x in [\"a\"] : x.y]", ""), nil, same},
		{"an output", p, output, nil, same},
		{"the value behind an output", p, output, []string{"main.tf", strings.Replace(output["main.tf"], `a = "us"`, `a = "eu"`, 1)}, other},
		{"another argument beside an output", p, output, []string{"main.tf", strings.Replace(output["main.tf"], `"x"`, `"y"`, 1)}, same},
		{"the output itself", p, output, []string{"m/main.tf", strings.Replace(output["m/main.tf"], "value = var.in", "value = \"eu\"", 1)}, other},
		{"the description of an output", p, output, []string{"m/main.tf", strings.Replace(output["m/main.tf"], "{ value = var.in }", "{\n  value = var.in\n  description = \"x\"\n}", 1)}, same},
		{"how many instances", p, count(0), []string{"main.tf", count(1)["main.tf"]}, other},
		{"another module", p, output, []string{"main.tf", strings.Replace(output["main.tf"], "\"./m\"", "\"./m/\"", 1)}, other},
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

// Which resources the settings come from, and what else is left open.
func TestPlace(t *testing.T) {
	p := Provider{Source: "registry.terraform.io/hashicorp/t"}
	inM := Provider{Module: "module.m", Source: p.Source}
	call := "module \"m\" {\n  source = \"./m\"\n  r = local.r\n}\nresource \"t_x\" \"a\" {}\nlocals { r = t_x.a.id }\n"
	inside := "provider \"t\" { region = var.r }\nvariable \"r\" {}\n"
	const calls = `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"}]}`
	for name, tt := range map[string]struct {
		p     Provider
		files map[string]string
		reads []string
		want  Place
	}{
		"nothing":  {p, map[string]string{"main.tf": "provider \"t\" { region = \"us\" }\n"}, nil, Place{All: true}},
		"argument": {inM, map[string]string{"main.tf": call, "m/main.tf": inside, manifestAt: calls}, []string{"t_x.a"}, Place{}},
		"in a module": {inM, map[string]string{"main.tf": "module \"m\" { source = \"./m\" }\n", "m/main.tf": "provider \"t\" { region = t_x.b[0].id }\nresource \"t_x\" \"b\" { count = 1 }\n", manifestAt: calls},
			[]string{"module.m.t_x.b"}, Place{}},
		"data source": {p, map[string]string{"main.tf": "provider \"t\" { region = data.t_y.d.r }\ndata \"t_y\" \"d\" { of = [t_x.a.id, data.t_y.d.r] }\nresource \"t_x\" \"a\" {}\n"}, []string{"t_x.a"}, Place{}},
		"JSON":        {p, map[string]string{"main.tf": "provider \"t\" { region = \"us\" }\n", "x.tf.json": "{}"}, nil, Place{Vague: true, Unseen: true}},
	} {
		got := side(t, tt.files).Place(tt.p, false)
		if !slices.Equal(got.Reads, tt.reads) || got.All != tt.want.All || got.Vague != tt.want.Vague || got.Unseen != tt.want.Unseen {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// The modules that are in the repository are found without init, and a module
// that only init brings is said to be missing.
func TestLoadFiles(t *testing.T) {
	files := map[string]string{
		"main.tf": "module \"m\" { source = \"./m\" }\n", "m/main.tf": "module \"n\" { source = \"../n\" }\n", "n/main.tf": "locals { x = 1 }\n",
		manifestAt: `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"},{"Key":"m.n","Dir":"n"}]}`,
	}
	initialized := side(t, files)
	cfg, all, err := LoadFiles(initialized.Checkout, "infra", false)
	if err != nil || !all || !slices.Equal(slices.Sorted(maps.Keys(cfg)), slices.Sorted(maps.Keys(initialized.Config))) || cfg["module.m.module.n"].Dir != "infra/n" {
		t.Errorf("%v, %t, %v", cfg, all, err)
	}
	for name, change := range map[string]string{
		"a registry":          "module \"m\" { source = \"a/b/c\" }\n",
		"no constant":         "module \"m\" { source = local.x }\n",
		"out of the checkout": "module \"m\" { source = \"../../x\" }\n",
		"itself":              "module \"m\" { source = \"./\" }\n",
	} {
		if _, all, err := LoadFiles(side(t, map[string]string{"main.tf": change}).Checkout, "infra", false); err != nil || all {
			t.Errorf("%s: %t, %v", name, all, err)
		}
	}
}

// Two local names for one source count where the provider passes, and nowhere
// else.
func TestNamedTwice(t *testing.T) {
	const once, twice = "terraform {\n  required_providers {\n    t = { source = \"hashicorp/t\" }\n  }\n}\n",
		"terraform {\n  required_providers {\n    t = { source = \"hashicorp/t\" }\n    u = { source = \"hashicorp/t\" }\n  }\n}\n"
	calls := `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"},{"Key":"m.n","Dir":"n"},{"Key":"o","Dir":"o"}]}`
	p := Provider{Source: "registry.terraform.io/hashicorp/t"}
	for name, tt := range map[string]struct {
		at   string // the file with two names
		p    Provider
		want map[string]bool
	}{
		"root":            {"main.tf", p, map[string]bool{"t_x.a": true, `module.m["k"].module.n.t_x.a`: true}},
		"middle":          {"m/main.tf", p, map[string]bool{"t_x.a": false, `module.m["k"].t_x.a`: true, `module.m["k"].module.n.t_x.a[0]`: true, "module.o.t_x.a": false}},
		"above the block": {"main.tf", Provider{Module: "module.m", Source: p.Source}, map[string]bool{`module.m["k"].module.n.t_x.a`: false}},
		"another source":  {"main.tf", Provider{Source: "registry.terraform.io/hashicorp/u"}, map[string]bool{"t_x.a": false}},
	} {
		files := map[string]string{"main.tf": once, "m/main.tf": once, "n/main.tf": once, "o/main.tf": once, manifestAt: calls}
		files[tt.at] = twice
		cfg := side(t, files).Config
		for address, want := range tt.want {
			if got := cfg.NamedTwice(tt.p, address, false); got != want {
				t.Errorf("%s, %s: %t", name, address, got)
			}
		}
	}
}

// Where a module cannot be read, a resource counts only if an expression of its
// module names it.
func TestMayRead(t *testing.T) {
	files := map[string]string{
		"main.tf": "module \"m\" { source = \"./m\" }\nresource \"t_x\" \"in-hcl\" {}\nresource \"t_x\" \"alone\" {}\nlocals { l = t_x.in-hcl.id }\n",
		"x.tf.json": `{"locals": {"a": "${ t_x . spaced.id }", "a": "%{ if t_x.twice.on }1%{ endif }", "b": ["${values(t_x.keyed)[0].r}"], "${t_x.key.id}": 1, "c": "\u0024{t_x.escaped.id}",
			"d": "t_x.text", "e": "${data.t_x.data.id}${t_x.longer_name.id}", "f": "${resource.t_x.prefixed.id}${data.resource.t_x.no.id}${my_resource.t_x.neither.id}"}, "resource": {"t_x": {"json": {"n": 1}}}, "output": {"o": {"value": "${module.m.o}"}}}`,
		"m/main.tf": "output \"o\" { value = [for k, v in t_x.inner : v.id] }\nresource \"t_x\" \"inner\" {}\nresource \"t_x\" \"other\" {}\n",
		manifestAt:  `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"}]}`,
	}
	place := side(t, files).Place(Provider{Source: "registry.terraform.io/hashicorp/t"}, false)
	for resource, want := range map[string]bool{
		"t_x.in-hcl": true, "t_x.alone": false, "t_x.spaced": true, "t_x.twice": true, "t_x.keyed": true, "t_x.key": true, "t_x.escaped": true,
		"t_x.prefixed": true, "t_x.no": false, "t_x.neither": false, "t_x.text": false, "t_x.data": false, "t_x.longer": false, "t_x.longer_name": true, "t_x.json": false,
		"module.m.t_x.inner": true, "module.m.t_x.other": false, "module.gone.t_x.a": true,
	} {
		if got := place.MayRead(resource); got != want {
			t.Errorf("%s: %t", resource, got)
		}
	}
	if place := side(t, map[string]string{"x.tf.json": `{}`}).Place(Provider{}, false); place.MayRead("t_x.a") {
		t.Error("an empty file names a resource")
	}
}

// A few lines that name each other again and again are given up at once.
func TestPathThatGrows(t *testing.T) {
	for name, expr := range map[string]string{
		"text":    `"${local.%[1]s}${local.%[1]s}${local.%[1]s}"`,
		"a list":  `[local.%[1]s, local.%[1]s, local.%[1]s]`,
		"a loop":  `[for a in [1, 2, 3, 4] : [for b in local.%[1]s : [for c in local.%[1]s : [b, c]]]]`,
		"a chain": `local.%s`,
		"replace": `replace(local.%[1]s, "", local.%[1]s)`,
		"join":    `join(local.%[1]s, ["", "", "", ""])`,
		"nested":  strings.Repeat("join(", 200) + "local.%s" + strings.Repeat(`, ["", "", ""])`, 200),
		"width":   `format("%%99999999s", local.%s)`,
		"format":  `format("%%[1]s%%[1]s%%[1]s", local.%s)`,
	} {
		config := "provider \"t\" { region = file(\"${local.x0}\") }\nlocals {\n"
		for i := range 60 {
			config += fmt.Sprintf("  x%d = ", i) + fmt.Sprintf(expr, fmt.Sprintf("x%d", i+1)) + "\n"
		}
		s := side(t, map[string]string{"main.tf": config + "  x60 = \"key\"\n}\n", "key": "us"})
		done := make(chan Place, 1)
		go func() { done <- s.Place(Provider{Source: "registry.terraform.io/hashicorp/t"}, false) }()
		select {
		case place := <-done:
			if place.All != (name == "a chain") || (len(place.Somewhere) > 0) == place.All {
				t.Errorf("%s: %+v", name, place)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: it does not end", name)
		}
	}
}

// The environment gives a variable of the root module its value, before the
// default and after the files.
func TestPathFromTheEnvironment(t *testing.T) {
	t.Setenv("TF_VAR_e", "prod")
	config := "provider \"t\" { region = file(\"${path.module}/${var.e}\") }\nvariable \"e\" {%s}\n"
	for name, tt := range map[string]struct {
		variable, values, reads string
	}{
		"a default": {`default = "dev"`, "", "prod"},
		"a value":   {`default = "dev"`, `e = "dev"`, "dev"},
		"a string":  {"type = string", "", "prod"},
		"a number":  {"type = number", "", ""},
	} {
		files := map[string]string{"main.tf": fmt.Sprintf(config, tt.variable), "terraform.tfvars": tt.values, "prod": "us", "dev": "us"}
		p := Provider{Source: "registry.terraform.io/hashicorp/t"}
		place := side(t, files).Place(p, false)
		if _, reads := place.Told["\x00file infra/"+tt.reads]; reads != (tt.reads != "") || (len(place.Somewhere) > 0) != (tt.reads == "") {
			t.Errorf("%s: %+v", name, place)
		}
	}
}

// Which files from outside git can change where a provider looks.
func TestInputCounts(t *testing.T) {
	const module = `{"Modules":[{"Key":"","Source":"","Dir":"."},{"Key":"m","Source":"./m","Dir":"m"}]}`
	told := map[string]string{"main.tf": "provider \"t\" { region = \"us\" }\n"}
	for name, tt := range map[string]struct {
		files map[string]string
		input string
		vars  []string
		want  bool
	}{
		"nothing reads it":              {told, "in.txt", nil, false},
		"a directory":                   {told, "in", nil, false},
		"a file of the configuration":   {told, "x.tf", nil, true},
		"a file of values":              {told, "x.auto.tfvars", nil, true},
		"a directory with such a file":  {told, "in", []string{"in/x.tfvars"}, true},
		"the provider reads it":         {map[string]string{"main.tf": "provider \"t\" { key = file(\"${path.module}/in/key\") }\n"}, "in/key", nil, true},
		"the provider reads what is in": {map[string]string{"main.tf": "provider \"t\" { key = file(\"${path.module}/in/key\") }\n"}, "in", nil, true},
		"a setting that is not told":    {map[string]string{"main.tf": "provider \"t\" { region = data.external.r.result.r }\ndata \"external\" \"r\" { program = [\"sh\", \"r.sh\"] }\n"}, "in.txt", nil, true},
		"the directory of a module":     {map[string]string{"main.tf": told["main.tf"] + "module \"m\" { source = \"./m\" }\n", "m/m.tf": "", ".terraform/modules/modules.json": module}, "m", nil, true},
	} {
		s := side(t, tt.files)
		s.VarFiles = tt.vars
		if got := s.InputCounts("infra/"+tt.input, false); got != tt.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}
