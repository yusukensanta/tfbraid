//go:build unix

package tx

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// The configuration is read as the engine reads it: what it resolves to is
// what the engine writes into the state.
func TestProviderIsThatOfTheEngine(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	p := newPlugin(t)
	p.install("registry.terraform.io/hashicorp", "1.0.0")
	p.install("registry.opentofu.org/hashicorp", "1.0.0")
	call := func(name, rest string) string {
		return fmt.Sprintf("module %q {\n  source = \"./%s\"\n%s}\n", name, name, rest)
	}
	const inUS, stubby = "  providers = { stub = stub.us }\n", "resource \"stub_object\" \"p\" { name = \"p\" }\n"
	hashicorp := "terraform {\n  required_providers {\n    stub = { source = \"hashicorp/stub\" }\n  }\n}\n"
	renamed := "terraform {\n  required_providers {\n    acme = { source = \"example.invalid/test/stub\" }\n  }\n}\n"
	cases := append(providerCases[:len(providerCases):len(providerCases)], []struct {
		name, addr string
		files      map[string]string
	}{
		{"three deep, one in between is silent", "module.m.module.n.module.o.stub_object.p", map[string]string{"r.tf": pluginTF + stubRegion + stubUS + call("m", inUS),
			"m/m.tf": pluginTF + call("n", ""), "m/n/n.tf": call("o", ""), "m/n/o/o.tf": pluginTF + stubby}},
		{"three deep, declared nowhere", "module.m.module.n.module.o.stub_object.p", map[string]string{"r.tf": stubRegion + stubUS + call("m", inUS),
			"m/m.tf": call("n", ""), "m/n/n.tf": call("o", ""), "m/n/o/o.tf": stubby}},
		{"three deep, declared in two", "module.m.module.n.module.o.stub_object.p", map[string]string{"r.tf": stubRegion + stubUS + call("m", inUS),
			"m/m.tf": hashicorp + call("n", ""), "m/n/n.tf": call("o", ""), "m/n/o/o.tf": hashicorp + stubby}},
		{"passed twice", "module.m.module.n.stub_object.p", map[string]string{"r.tf": pluginTF + stubRegion + stubUS + call("m", inUS),
			"m/m.tf": pluginTF + call("n", "  providers = { stub = stub }\n"), "m/n/n.tf": pluginTF + stubby}},
		{"passed under another name", "module.m.module.n.stub_object.p", map[string]string{"r.tf": pluginTF + stubRegion + stubUS + call("m", "  providers = { acme = stub.us }\n"),
			"m/m.tf": renamed + call("n", ""), "m/n/n.tf": pluginTF + stubby}},
		{"quoted", "stub_object.p", map[string]string{"r.tf": pluginTF + stubUS + "resource \"stub_object\" \"p\" {\n  name     = \"p\"\n  provider = \"stub.us\"\n}\n"}},
		{"an override file, first by name, for a resource", "stub_object.p", map[string]string{"r.tf": pluginTF + stubEU + stubUS + stubObject("p", inEU), "a_override.tf": stubObject("p", "  provider = stub.us\n")}},
		{"an override file for a call", "module.m.stub_object.p", map[string]string{"r.tf": pluginTF + stubEU + stubUS + call("m", "  providers = { stub = stub.eu }\n"), "m/m.tf": pluginTF + stubby,
			"override.tf": "module \"m\" {\n  providers = { stub = stub.us }\n}\n"}},
		{"an override file for a source", "stub_object.p", map[string]string{"r.tf": hashicorp + stubRegion + stubby, "override.tf": pluginTF}},
		{"an override file of something else", "stub_object.p", map[string]string{"r.tf": pluginTF + stubEU + stubObject("p", inEU), "a_override.tf": "resource \"stub_object\" \"p\" {\n  name = \"q\"\n}\n"}},
		{"an override file with an empty map", "module.m.stub_object.p", map[string]string{"r.tf": pluginTF + stubRegion + stubUS + call("m", inUS), "m/m.tf": pluginTF + stubby,
			"override.tf": "module \"m\" {\n  providers = {}\n}\n"}},
		{"a quoted key", "stub_object.p", map[string]string{"r.tf": strings.Replace(pluginTF, "{ source =", "{ \"source\" =", 1) + stubRegion + stubby}},
		{"a quoted name in a call", "module.m.stub_object.p", map[string]string{"r.tf": pluginTF + stubUS + call("m", "  providers = { \"stub\" = stub.us }\n"), "m/m.tf": pluginTF + stubby}},
		{"two sources passed", "module.m.stub_object.p", map[string]string{"r.tf": strings.Replace(pluginTF, "    stub =", "    a = { source = \"hashicorp/stub\" }\n    stub =", 1) + stubUS + "provider \"a\" {\n  alias  = \"eu\"\n  region = \"eu\"\n}\n" +
			call("m", "  providers = {\n    a    = a.eu\n    stub = stub.us\n  }\n"), "m/m.tf": strings.Replace(pluginTF, "    stub =", "    a = { source = \"hashicorp/stub\" }\n    stub =", 1) + stubby}},
		{"built in", "module.m.terraform_data.p", map[string]string{"r.tf": call("m", ""), "m/m.tf": "resource \"terraform_data\" \"p\" {}\n"}},
	}...)
	for _, s := range cases {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			for _, settings := range []bool{true, false} {
				dir := t.TempDir()
				for name, text := range s.files {
					if !settings {
						text = regexp.MustCompile(`region\s*= "\w+"`).ReplaceAllString(text, "")
					}
					if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				d, err := engine.Open(ctx, bin, dir)
				if err != nil {
					t.Fatal(err)
				}
				if err := d.Init(ctx); err != nil {
					t.Fatal(err)
				}
				if err := d.Plan(ctx, filepath.Join(dir, "plan"), engine.PlanOptions{}); err != nil {
					t.Fatal(err)
				}
				if err := d.Apply(ctx, filepath.Join(dir, "plan"), func(engine.ApplyEvent) {}); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(filepath.Join(dir, "terraform.tfstate"))
				if err != nil {
					t.Fatal(err)
				}
				made, _, err := state.Providers(data)
				if err != nil {
					t.Fatal(err)
				}
				tofu := d.Kind == engine.OpenTofu
				cfg, err := discover.Load(dir, ".", tofu)
				if err != nil {
					t.Fatal(err)
				}
				got, has, known := cfg.Provider(s.addr, tofu)
				if want := made[s.addr]; !has || !known || (state.Provider{Source: got.Source, Alias: got.Alias, Module: got.Module}) != want || want.Source == "" {
					t.Errorf("settings %t: %+v, %t, %t; the engine wrote %s", settings, got, has, known, want)
				}
			}
		})
	}
}
