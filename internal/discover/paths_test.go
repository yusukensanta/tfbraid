package discover

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zclconf/go-cty/cty"
)

var stubT = Provider{Source: "registry.terraform.io/hashicorp/t"}

// What a path comes to: a file of the repository, nothing that a change can
// touch, or the beginning of a name.
func TestPathOfAFile(t *testing.T) {
	const nowhere, any = "-", "*"
	common := map[string]string{
		"env/prod.yaml": "r: us\n", "README.md": "x", "tofu.tf": "terraform {\n  required_providers {\n    t = { source = \"hashicorp/t\" }\n  }\n}\n",
		"v.tf": `
variable "none" { default = null }
variable "asked" {}
variable "e" { default = "prod" }
variable "home" { default = "/home/x/key.json" }
variable "n" {
  type    = number
  default = 007
}
variable "o" {
  type    = object({ e = optional(string, "prod"), f = optional(string) })
  default = {}
}
variable "strict" {
  default  = "prod"
  nullable = false
}
locals {
  dir   = "${path.module}/env"
  map   = { a = "prod" }
  some  = "env/${t_x.a.id}"
  loop  = local.loop
  long  = join("` + strings.Repeat("x", 70) + `", [` + strings.Repeat(`"", `, 70) + `])
}
resource "t_x" "a" {}
`}
	for expr, want := range map[string]string{
		// a file
		`"env/${terraform.workspace}.yaml"`:                       "infra/env/prod.yaml",
		`"${path.module}/env/${tofu.workspace}.yaml"`:             "infra/env/prod.yaml",
		`"${local.dir}/${var.e}.yaml"`:                            "infra/env/prod.yaml",
		`join("/", [path.module, "env", "prod.yaml"])`:            "infra/env/prod.yaml",
		`format("%s/env/%v.yaml", path.root, var.e)`:              "infra/env/prod.yaml",
		`core::lower("ENV/PROD.yaml")`:                            "infra/env/prod.yaml",
		`"${dirname("env/x/y")}/../${basename("/a/prod.yaml")}"`:  "infra/env/prod.yaml",
		`trimprefix(trimsuffix("./env/prod.yaml.x", ".x"), "./")`: "infra/env/prod.yaml",
		`"env/${var.o.e}.yaml"`:                                   "infra/env/prod.yaml",
		`"env/${var.n}.yaml"`:                                     "infra/env/7.yaml",
		`"${path.module}/../shared/${var.e}"`:                     "shared/prod",

		// nothing in the repository
		`var.none`:                    nowhere,
		`var.none == null ? null : 1`: nowhere,
		`var.home`:                    nowhere,
		`"/etc/${var.e}"`:             nowhere,
		`"/etc/${t_x.a.id}"`:          nowhere,
		`"~/.aws/${t_x.a.id}"`:        nowhere,
		`"~/key.json"`:                "infra/~/key.json",
		`pathexpand("~/key.json")`:    nowhere,
		`"${pathexpand("~")}/x"`:      nowhere,
		`"${path.module}/../../x"`:    nowhere,

		// the beginning of a name
		`"env/${t_x.a.id}.yaml"`:                   "infra/env/*",
		`"${path.module}/env/p-${t_x.a.id}"`:       "infra/env/p-*",
		`"../shared/${t_x.a.id}"`:                  "shared/*",
		`local.some`:                               "infra/env/*",
		`"${path.module}/env/${upper("x")}"`:       "infra/env/*",
		`"env/.${t_x.a.id}"`:                       "infra/env/*",
		`format("env/%s.yaml", t_x.a.id)`:          "infra/env/*",
		`"env/${var.asked}"`:                       "infra/env/*",
		`"env/${local.long}"`:                      "infra/env/*",
		`"env/${terraform.other}"`:                 "infra/env/*",
		`"../${t_x.a.id}"`:                         any,
		`[for f in ["prod"] : "env/${f}.yaml"][0]`: "infra/env/prod.yaml",
		`[for f in [var.e] : "env/${f}.yaml"][0]`:  any,
		`t_x.a.id`:                    any,
		`"${t_x.a.id}/env/prod.yaml"`: any,
		`local.loop`:                  any,
		`var.asked`:                   any,
		`"${path.module}-x/${basename(path.module)}"`:    any,
		`"env/${basename(path.module)}.yaml"`:            any,
		`path.module == "." ? "env/prod.yaml" : "env/x"`: any,
		`path.other`:             any,
		`["env"]`:                any,
		`lower(path.cwd)`:        any,
		`"${lower(path.cwd)}/x"`: any,
		// functions that are not evaluated
		`"env/${coalesce("", var.e)}"`:                "infra/env/*",
		`"env/${replace("pod", "/o/", "ro")}"`:        "infra/env/*",
		`"env/${try(lookup(local.map, "a"), "dev")}"`: "infra/env/*",
		`"env/${can(upper("x")) ? "dev" : "prod"}"`:   "infra/env/*",
		`"env/${trimprefix(abspath("prod"), "/")}"`:   "infra/env/*",
		`"env/${format("%03d", 1)}"`:                  "infra/env/*",
		`"env/${format("%[1]s", "prod")}"`:            "infra/env/*",
		`"env/${format("%*d", 3, 1)}"`:                "infra/env/*",
	} {
		s := side(t, with(common, "main.tf", "provider \"t\" { region = file("+expr+") }\n"))
		s.Workspace = "prod"
		place := s.Place(stubT, false)
		got := s.Config[""].Settings["t"].Files[0]
		if got == "" {
			r := settingsReader{side: s, told: map[string]string{}, given: map[string]cty.Value{}, constants: map[constantKey]cty.Value{}, looks: map[string]bool{}}
			got = map[int]string{nothing: nowhere, outside: nowhere}[r.target("", s.Config[""].Settings["t"].Paths[0]).how]
		}
		for name := range place.looks {
			if got == "" && place.looks[name+"/"] {
				got = name
			}
		}
		for _, begin := range place.Somewhere {
			got = begin + any
		}
		// Where path.module is in a local, that by itself is not told.
		if all := got == "infra/env/prod.yaml" || strings.HasPrefix(expr, "var.none"); got != want || place.All != all && !strings.Contains(expr, "local.dir") {
			t.Errorf("%s: %q, all %t; want %q", expr, got, place.All, want)
		}
	}
}

// A null that a caller gives is the default where the variable is not nullable,
// and the workspace is not known unless somebody says it.
func TestPathOfAFileInAModule(t *testing.T) {
	files := map[string]string{
		"main.tf":  "module \"m\" {\n  source = \"./m\"\n  x      = %s\n}\n",
		"m/m.tf":   "terraform {\n  required_providers {\n    t = { source = \"hashicorp/t\" }\n  }\n}\nprovider \"t\" { region = file(var.x) }\nvariable \"x\" {%s}\n",
		"a":        "us",
		manifestAt: `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"}]}`,
	}
	for name, tt := range map[string]struct {
		arg, variable, file string
		somewhere           bool
	}{
		"a file":                {`"a"`, "", "infra/a", false},
		"none":                  {"null", "default = null", "", false},
		"not nullable, perhaps": {"null", "\n  default  = \"a\"\n  nullable = false\n", "", true},
		"another type":          {`"a"`, "type = list(string)", "", true},
		"no type":               {`"a"`, "type = nonsense", "", true},
		"a workspace":           {`"b${terraform.workspace}"`, "", "", true},
		"of the caller":         {`"${path.module}/a"`, "", "infra/a", false},
	} {
		now := with(files, "main.tf", fmt.Sprintf(files["main.tf"], tt.arg), "m/m.tf", fmt.Sprintf(files["m/m.tf"], tt.variable))
		place := side(t, now).Place(Provider{Module: "module.m", Source: stubT.Source}, false)
		if place.Told["\x00file "+tt.file] == "" && tt.file != "" || (len(place.Somewhere) > 0) != tt.somewhere {
			t.Errorf("%s: %+v", name, place)
		}
	}
}

// Which changed files count where the file is not known.
func TestReadsSomewhere(t *testing.T) {
	link := func(s Side, name, to string) {
		if err := os.Symlink(to, filepath.Join(s.Checkout, "infra", name)); err != nil {
			t.Fatal(err)
		}
	}
	for name, tt := range map[string]struct {
		expr string
		link string // in env, or in the place of a directory
		want map[string]bool
	}{
		"a directory":          {`file("env/${t_x.a.id}")`, "", map[string]bool{"infra/env/a": true, "infra/env/b/c": true, "infra/env": true, "infra": true, "infra/environment": false, "env/a": false, "infra/env/a.md": false, "infra/env/a.tf": false, "app/x.py": false}},
		"any":                  {`file(t_x.a.id)`, "", map[string]bool{"app/x.py": true, "README.md": false, "app/x.tf": false}},
		"a fileset":            {`fileset("env", "*.yaml")`, "", map[string]bool{"infra/env/a": true, "infra/x": false}},
		"a fileset of all":     {`fileset(path.module, "env/*.yaml")`, "", map[string]bool{"infra/env/a": true, "infra/x": true, "app/x.py": false}},
		"each of a fileset":    {`[for f in fileset("env", "*") : file("env/${f}")]`, "", map[string]bool{"infra/env/a": true, "infra/x": false}},
		"a link in it":         {`file("env/${t_x.a.id}")`, "env/l", map[string]bool{"app/x.py": true}},
		"a link with the name": {`file("en${t_x.a.id}")`, "enl", map[string]bool{"app/x.py": true}},
		"a link beside it":     {`file("env/${t_x.a.id}")`, "l", map[string]bool{"app/x.py": false}},
		"a link instead of it": {`file("l/${t_x.a.id}")`, "l", map[string]bool{"app/x.py": true}},
		"a known file":         {`file("env/a")`, "", map[string]bool{"infra/env/a": false, "infra/env/b": false}},
	} {
		if tt.link != "" && runtime.GOOS == "windows" {
			continue
		}
		s := side(t, map[string]string{"main.tf": "provider \"t\" { region = " + tt.expr + " }\nresource \"t_x\" \"a\" {}\n", "env/a": "us"})
		if tt.link != "" {
			link(s, tt.link, "..")
		}
		for file, want := range tt.want {
			if got := ReadsSomewhere(s, s, false, []string{file}); got != want {
				t.Errorf("%s, %s: %t", name, file, got)
			}
		}
	}
}

// Which commits have to be compared.
func TestTouches(t *testing.T) {
	config := "provider \"t\" {\n  region = file(\"env/a\")\n  key    = \"key.json\"\n  x      = fileexists(\"env/gone\")\n  y      = %s\n}\nresource \"t_x\" \"a\" {}\n"
	for _, tt := range []struct {
		y, file string
		want    bool
	}{
		{"1", "app/main.py", false}, {"1", "README.md", false}, {"1", "infra/env/other", false}, {"1", "infra/keys", false},
		{"1", "app/x.tf", true}, {"1", "app/x.tf.json", true}, {"1", "infra/a.tfvars", true}, {"1", "infra/a.auto.tfvars.json", true}, {"1", "vars/prod", true},
		{"1", ".gitattributes", true}, {"1", ".gitmodules", true}, {"1", "infra/env", true},
		{"1", "infra/env/a", true}, {"1", "infra/key.json", true}, // the second is not there
		{"1", "infra/env/gone", true}, {"1", "infra/env/gone/x", true},
		{`file("doc/r.md")`, "infra/doc/r.md", true}, {`file("doc/r.md")`, "infra/doc/s.md", false},
		{`file("some/${t_x.a.id}")`, "infra/some/x", true}, {`file("some/${t_x.a.id}")`, "app/x", false},
	} {
		s := side(t, map[string]string{"main.tf": fmt.Sprintf(config, tt.y), "env/a": "us"})
		s.VarFiles = []string{"../vars/prod"}
		if got := s.Touches([]string{"app/other.py", tt.file}, false); got != tt.want {
			t.Errorf("%s with %s: %t", tt.file, tt.y, got)
		}
	}
	if runtime.GOOS != "windows" {
		s := side(t, map[string]string{"main.tf": "provider \"t\" { region = file(\"a\") }\n", "b": "us"})
		if err := os.Symlink("b", filepath.Join(s.Checkout, "infra", "a")); err != nil {
			t.Fatal(err)
		}
		if !s.Touches([]string{"infra/b"}, false) || s.Touches([]string{"README.md"}, false) {
			t.Error("a link")
		}
	}
}

// What a data source waits for is no setting of a provider that reads the data
// source. The resources in it are still known.
func TestWhatADataSourceWaitsFor(t *testing.T) {
	files := map[string]string{
		"main.tf":  "provider \"t\" { region = data.t_d.d.r }\ndata \"t_d\" \"d\" {\n  name       = \"n\"\n  depends_on = [module.m, t_x.a, data.t_d.e]\n}\n",
		"m.tf":     "module \"m\" {\n  source = \"./m\"\n  size   = 1\n}\nresource \"t_x\" \"a\" { n = 1 }\nresource \"t_x\" \"b\" {}\ndata \"t_d\" \"e\" {\n  depends_on = [t_x.b]\n}\n",
		"m/m.tf":   "variable \"size\" {}\nresource \"t_x\" \"in\" { size = var.size }\noutput \"o\" { value = t_x.in.id }\n",
		manifestAt: `{"Modules":[{"Key":"","Dir":"."},{"Key":"m","Dir":"m"}]}`,
	}
	base := side(t, files)
	if want := []string{"module.m.t_x.in", "t_x.a", "t_x.b"}; !slices.Equal(base.Place(stubT, false).Reads, want) {
		t.Errorf("%q", base.Place(stubT, false).Reads)
	}
	for name, tt := range map[string]struct {
		file, from, to string
		want           bool
	}{
		"an output":   {"m/m.tf", "output \"o\"", "output \"n\" { value = 1 }\noutput \"o\"", false},
		"an argument": {"m.tf", "= 1\n}", "= 2\n}", false},
		"a resource":  {"m.tf", "n = 1", "n = 2", false},
		"the list":    {"main.tf", ", t_x.a", "", false},
		"the query":   {"main.tf", `"n"`, `"o"`, true},
	} {
		head := side(t, with(files, tt.file, strings.Replace(files[tt.file], tt.from, tt.to, 1)))
		if got := SettingsDiffer(base, head, false); got != tt.want {
			t.Errorf("%s: %t", name, got)
		}
	}
	// What is waited for can be a setting as well, and then it counts.
	files["main.tf"] = "provider \"t\" {\n  region = data.t_d.d.r\n  x      = module.m.o\n}\ndata \"t_d\" \"d\" { depends_on = [module.m] }\n"
	if !SettingsDiffer(side(t, files), side(t, with(files, "m.tf", strings.Replace(files["m.tf"], "= 1\n}", "= 2\n}", 1), "m/m.tf", strings.Replace(files["m/m.tf"], "t_x.in.id", "var.size", 1))), false) {
		t.Error("the module that the block reads does not count")
	}
}

// Data sources that wait for two others each are followed once.
func TestDataSourcesThatWaitForManyOthers(t *testing.T) {
	config := "provider \"t\" { region = data.t_d.d0.r }\n"
	for i := range 60 {
		config += fmt.Sprintf("data \"t_d\" \"d%d\" { depends_on = [data.t_d.d%d, data.t_d.e%d] }\ndata \"t_d\" \"e%d\" { depends_on = [data.t_d.d%d, data.t_d.e%d] }\n", i, i+1, i+1, i, i+1, i+1)
	}
	s := side(t, map[string]string{"main.tf": config})
	done := make(chan bool, 1)
	go func() { s.Place(stubT, false); done <- true }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("it does not end")
	}
}
