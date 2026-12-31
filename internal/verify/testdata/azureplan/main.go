//go:build ignore

// Command azureplan has an engine plan resources of the provider
// hashicorp/azurerm, most of which do not exist yet, and writes what
// internal/verify/testdata/azurerm-plans.json is made of. A test compares
// the built-in rules for Azure with these plans, and with the schema that the
// same run prints.
//
// It is for a machine that cannot reach a provider registry and has no
// subscription. The provider is the released one, from a directory that holds
// its archive (a filesystem mirror), and the engine is a real one. Nothing is
// sent to Azure:
//
//   - The provider asks for a token when it is configured. It gets one from a
//     stand-in for the Azure CLI, a script that this program writes: it
//     answers `az account show` and `az account get-access-token` with
//     made-up values, and asks nobody. The token is no token: its claims are
//     zeros, and nothing signed it.
//   - The provider is told not to register resource providers and not to look
//     up locations, which are its only calls before a plan.
//   - A plan of a new object reads nothing, and the plans of objects that
//     exist are made with -refresh=false, from a state that this program
//     writes from the case.
//   - The engine and the provider are given a proxy that this program runs
//     itself. It lets nothing through and counts who asks. One connection,
//     and the run fails.
//
// What this is not: an apply. Nothing here shows what the provider stores
// after it made an object: the state of a case with `prior` is written by
// hand, from the source of the provider. And the configuration of a case is
// constants: no value comes from another resource.
//
// To run it, get the archive of the provider and an engine:
//
//	mkdir -p mirror/registry.terraform.io/hashicorp/azurerm
//	curl -fLo mirror/registry.terraform.io/hashicorp/azurerm/terraform-provider-azurerm_4.81.0_linux_amd64.zip \
//	    https://releases.hashicorp.com/terraform-provider-azurerm/4.81.0/terraform-provider-azurerm_4.81.0_linux_amd64.zip
//	go run internal/verify/testdata/azureplan/main.go -engine terraform -mirror $PWD/mirror -version 4.81.0 \
//	    -schema schema -plans internal/verify/testdata/azurerm-plans.json > plans.json
//	go run ./internal/verify/testdata/awsschema -dir schema -provider hashicorp/azurerm > internal/verify/testdata/azurerm-schema.json
//	cp plans.json internal/verify/testdata/azurerm-plans.json
//
// Compare the checksum of the archive with the one that HashiCorp publishes
// beside it. The engine checks it against nothing here: the lock file is new.
//
// The plans file is its own input: a run reads the configurations of the
// file and writes them again with what the engine plans for each. To add a
// case, add an entry with `name`, `type`, and `config`, and with `prior` for
// the plan of an update: the attributes of the object in the state. An
// attribute that `prior` leaves out is null there.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

func main() {
	engine := flag.String("engine", "terraform", "the engine that plans: terraform or tofu, or a path to one")
	mirror := flag.String("mirror", "", "a directory with the archive of the provider, laid out as a filesystem mirror")
	version := flag.String("version", "", "the version of the provider in the mirror")
	schemaOut := flag.String("schema", "", "write schema.json and the lock file of the run into this directory, for testdata/awsschema")
	cases := flag.String("plans", "", "read configurations from this file and print them with the plans of each")
	flag.Parse()
	if err := run(*engine, *mirror, *version, *schemaOut, *cases); err != nil {
		fmt.Fprintln(os.Stderr, "azureplan:", err)
		os.Exit(1)
	}
}

type planCase struct {
	Name   string         `json:"name"`
	Type   string         `json:"type"`
	Config map[string]any `json:"config"`
	// Prior holds the attributes of an object that exists, where the case is
	// the plan of an update: what the provider stores is written by hand, from
	// its source. Without it the case is the plan of a new object.
	Prior map[string]any `json:"prior,omitempty"`
	// What the engine answers, as `show -json` has it.
	Actions         []string `json:"actions,omitempty"`
	Before          any      `json:"before,omitempty"`
	After           any      `json:"after,omitempty"`
	AfterUnknown    any      `json:"after_unknown,omitempty"`
	BeforeSensitive any      `json:"before_sensitive,omitempty"`
	AfterSensitive  any      `json:"after_sensitive,omitempty"`
}

// plansFile is azurerm-plans.json.
type plansFile struct {
	Note     string     `json:"note"`
	Provider string     `json:"provider"`
	Version  string     `json:"version"`
	Engine   string     `json:"engine"`
	Plans    []planCase `json:"plans"`
}

// The subscription and the tenant of every case. They are nobody's.
const (
	subscription = "00000000-0000-0000-0000-000000000001"
	tenant       = "00000000-0000-0000-0000-000000000002"
)

// az stands in for the Azure CLI. The provider asks it who is logged in and
// for a token; the claims of the token are all that the provider reads of it.
const az = `#!/bin/sh
b64() { printf '%s' "$1" | base64 | tr -d '=\n' | tr '/+' '_-'; }
account='{"environmentName":"AzureCloud","id":"` + subscription + `","isDefault":true,"name":"none","state":"Enabled","tenantId":"` + tenant + `","user":{"name":"00000000-0000-0000-0000-000000000003","type":"servicePrincipal"}}'
case "$1 $2" in
"version "*) echo '{"azure-cli": "2.70.0", "azure-cli-core": "2.70.0", "extensions": {}}';;
"account show") echo "$account";;
"account list") echo "[$account]";;
"account get-access-token")
  claims='{"aud":"https://management.azure.com/","exp":4102444800,"iat":1,"nbf":1,"oid":"00000000-0000-0000-0000-000000000004","tid":"` + tenant + `","appid":"00000000-0000-0000-0000-000000000003","idtyp":"app","ver":"1.0"}'
  echo "{\"accessToken\":\"$(b64 '{"alg":"none","typ":"JWT"}').$(b64 "$claims").\",\"expiresOn\":\"2099-12-31 00:00:00.000000\",\"expires_on\":4102444800,\"tenant\":\"` + tenant + `\",\"tokenType\":\"Bearer\"}";;
*) echo "the stand-in for az does not answer: $*" >&2; exit 1;;
esac
`

func run(engine, mirror, version, schemaOut, casesFile string) error {
	if mirror == "" || version == "" {
		return errors.New("-mirror and -version must be set")
	}
	mirror, err := filepath.Abs(mirror)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "azureplan")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	work, bin := filepath.Join(dir, "work"), filepath.Join(dir, "bin")
	for _, d := range []string{work, bin, filepath.Join(dir, "home")} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "az"), []byte(az), 0o755); err != nil {
		return err
	}
	rc := filepath.Join(dir, "cli.rc")
	if err := os.WriteFile(rc, fmt.Appendf(nil, "provider_installation {\n  filesystem_mirror {\n    path = %q\n  }\n}\n", mirror), 0o644); err != nil {
		return err
	}
	if engine, err = exec.LookPath(engine); err != nil {
		return err
	}
	proxy, asked, err := deadProxy()
	if err != nil {
		return err
	}
	e := runner{engine: engine, dir: work, env: []string{
		"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + filepath.Join(dir, "home"), "TF_CLI_CONFIG_FILE=" + rc,
		"HTTPS_PROXY=" + proxy, "HTTP_PROXY=" + proxy, "CHECKPOINT_DISABLE=1", "TF_IN_AUTOMATION=1",
	}}

	var file plansFile
	if casesFile != "" {
		data, err := os.ReadFile(casesFile)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &file); err != nil {
			return fmt.Errorf("%s: %w", casesFile, err)
		}
	}
	cases := file.Plans

	// One configuration with every case: the resource of case i is <type>.c<i>.
	resources := map[string]map[string]any{}
	for i, c := range cases {
		if resources[c.Type] == nil {
			resources[c.Type] = map[string]any{}
		}
		resources[c.Type][fmt.Sprintf("c%d", i)] = c.Config
	}
	config := map[string]any{
		"terraform": map[string]any{"required_providers": map[string]any{"azurerm": map[string]any{"source": "hashicorp/azurerm", "version": version}}},
		"provider": map[string]any{"azurerm": map[string]any{
			"subscription_id":                 subscription,
			"resource_provider_registrations": "none",
			"features":                        map[string]any{"enhanced_validation": map[string]any{"locations": false, "resource_providers": false}},
		}},
	}
	if len(resources) > 0 {
		config["resource"] = resources
	}
	if err := writeJSON(filepath.Join(work, "main.tf.json"), config); err != nil {
		return err
	}
	if _, err := e.run("init", "-input=false", "-no-color"); err != nil {
		return err
	}
	schemaJSON, err := e.run("providers", "schema", "-json")
	if err != nil {
		return err
	}
	if schemaOut != "" {
		if err := os.MkdirAll(schemaOut, 0o755); err != nil {
			return err
		}
		lock, err := os.ReadFile(filepath.Join(work, ".terraform.lock.hcl"))
		if err != nil {
			return err
		}
		if err := errors.Join(os.WriteFile(filepath.Join(schemaOut, "schema.json"), schemaJSON, 0o644),
			os.WriteFile(filepath.Join(schemaOut, ".terraform.lock.hcl"), lock, 0o644)); err != nil {
			return err
		}
	}
	if casesFile == "" {
		return nothingAsked(asked)
	}

	var schema struct {
		ProviderSchemas map[string]struct {
			ResourceSchemas map[string]resourceSchema `json:"resource_schemas"`
		} `json:"provider_schemas"`
	}
	if err := json.Unmarshal(schemaJSON, &schema); err != nil {
		return err
	}
	var address string
	var types map[string]resourceSchema
	for a, s := range schema.ProviderSchemas {
		address, types = a, s.ResourceSchemas
	}

	// The state of the objects that exist.
	var state []any
	for i, c := range cases {
		s, ok := types[c.Type]
		if !ok {
			return fmt.Errorf("%s: the provider has no resource type %s", c.Name, c.Type)
		}
		if err := known(s.Block, c.Config, ""); err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
		if c.Prior == nil {
			continue
		}
		if err := known(s.Block, c.Prior, ""); err != nil {
			return fmt.Errorf("%s: prior: %w", c.Name, err)
		}
		state = append(state, map[string]any{
			"mode": "managed", "type": c.Type, "name": fmt.Sprintf("c%d", i), "provider": fmt.Sprintf("provider[%q]", address),
			"instances": []any{map[string]any{"schema_version": s.Version, "attributes": complete(s.Block, c.Prior), "sensitive_attributes": []any{}}},
		})
	}
	if state != nil {
		if err := writeJSON(filepath.Join(work, "terraform.tfstate"), map[string]any{
			"version": 4, "serial": 1, "lineage": "00000000-0000-0000-0000-000000000000", "outputs": map[string]any{}, "resources": state,
		}); err != nil {
			return err
		}
	}
	if _, err := e.run("plan", "-input=false", "-no-color", "-refresh=false", "-out=plan"); err != nil {
		return err
	}
	shown, err := e.run("show", "-json", "plan")
	if err != nil {
		return err
	}
	var plan struct {
		TerraformVersion string `json:"terraform_version"`
		ResourceChanges  []struct {
			Address string `json:"address"`
			Change  struct {
				Actions         []string `json:"actions"`
				Before          any      `json:"before"`
				After           any      `json:"after"`
				AfterUnknown    any      `json:"after_unknown"`
				BeforeSensitive any      `json:"before_sensitive"`
				AfterSensitive  any      `json:"after_sensitive"`
				ReplacePaths    any      `json:"replace_paths"`
			} `json:"change"`
		} `json:"resource_changes"`
	}
	if err := json.Unmarshal(shown, &plan); err != nil {
		return err
	}
	for i := range cases {
		c := &cases[i]
		found := false
		var replace any
		for _, rc := range plan.ResourceChanges {
			if rc.Address != fmt.Sprintf("%s.c%d", c.Type, i) {
				continue
			}
			found, replace = true, rc.Change.ReplacePaths
			c.Actions, c.Before, c.After = rc.Change.Actions, rc.Change.Before, rc.Change.After
			c.AfterUnknown, c.BeforeSensitive, c.AfterSensitive = rc.Change.AfterUnknown, rc.Change.BeforeSensitive, rc.Change.AfterSensitive
			if c.Before == nil {
				c.BeforeSensitive = nil
			}
		}
		want := "create"
		if c.Prior != nil {
			want = "update"
		}
		if !found || len(c.Actions) != 1 || c.Actions[0] != want {
			// A case with `prior` is to show an update in place. A replacement
			// is two plans in one, and a plan without changes shows nothing.
			return fmt.Errorf("%s: the engine plans %v for it, and the case is to show one %s; what asks for a new object: %v", c.Name, c.Actions, want, replace)
		}
	}
	if err := nothingAsked(asked); err != nil {
		return err
	}
	kind := "Terraform"
	if strings.Contains(strings.ToLower(filepath.Base(engine)), "tofu") {
		kind = "OpenTofu"
	}
	// One plan on one line: a change of a case shows as whole lines.
	fmt.Printf("{\n%q: %q,\n%q: %q,\n%q: %q,\n%q: %q,\n%q: [\n",
		"note", "Written by internal/verify/testdata/azureplan: the plans of an engine with the released provider, of new objects and of objects whose state was written by hand. Nothing was sent to Azure. Edit name, type, config, and prior only, and run it again.",
		"provider", "hashicorp/azurerm", "version", version, "engine", kind+" "+plan.TerraformVersion, "plans")
	for i, c := range cases {
		var line bytes.Buffer
		enc := json.NewEncoder(&line)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(c); err != nil {
			return err
		}
		os.Stdout.Write(bytes.TrimSpace(line.Bytes()))
		if i < len(cases)-1 {
			fmt.Print(",")
		}
		fmt.Println()
	}
	fmt.Println("]\n}")
	return nil
}

type runner struct {
	engine, dir string
	env         []string
}

// run runs the engine with nothing of this machine's environment.
func (r runner) run(args ...string) ([]byte, error) {
	cmd := exec.Command(r.engine, args...)
	cmd.Dir, cmd.Env = r.dir, r.env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w\n%s%s", filepath.Base(r.engine), args[0], err, out, stderr.Bytes())
	}
	return out, nil
}

// deadProxy listens where the engine and the provider are told that their
// proxy is. It answers nobody, and remembers the first line of each request.
func deadProxy() (url string, asked func() []string, err error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	var mu sync.Mutex
	var lines []string
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 512)
			n, _ := c.Read(buf)
			line, _, _ := strings.Cut(string(buf[:n]), "\r\n")
			mu.Lock()
			lines = append(lines, line)
			mu.Unlock()
			c.Close()
		}
	}()
	return "http://" + l.Addr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}, nil
}

func nothingAsked(asked func() []string) error {
	if lines := asked(); len(lines) > 0 {
		return fmt.Errorf("the engine or the provider tried to reach the network %d times, first with %q; nothing was let through, and the output is not written", len(lines), lines[0])
	}
	return nil
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

type resourceSchema struct {
	Version int   `json:"version"`
	Block   block `json:"block"`
}

type block struct {
	Attributes map[string]json.RawMessage `json:"attributes"`
	BlockTypes map[string]struct {
		NestingMode string `json:"nesting_mode"`
		Block       block  `json:"block"`
	} `json:"block_types"`
}

// known refuses a configuration with a name that the type does not have.
func known(b block, config map[string]any, at string) error {
	for name, v := range config {
		if _, ok := b.Attributes[name]; ok {
			continue
		}
		bt, ok := b.BlockTypes[name]
		if !ok {
			return fmt.Errorf("the type has no argument %s%s", at, name)
		}
		list, _ := v.([]any)
		if m, ok := v.(map[string]any); ok {
			list = []any{m}
		}
		for _, e := range list {
			if m, ok := e.(map[string]any); ok {
				if err := known(bt.Block, m, at+name+"."); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// complete returns the attributes of an object in the state: those that the
// case gives, null for an attribute that it leaves out, and an empty list for
// a block that it leaves out.
func complete(b block, have map[string]any) map[string]any {
	out := map[string]any{}
	for name := range b.Attributes {
		out[name] = have[name]
	}
	for name, bt := range b.BlockTypes {
		elements := []any{}
		list, _ := have[name].([]any)
		if m, ok := have[name].(map[string]any); ok {
			list = []any{m}
		}
		for _, e := range list {
			if m, ok := e.(map[string]any); ok {
				elements = append(elements, complete(bt.Block, m))
			}
		}
		switch bt.NestingMode {
		case "single", "group":
			if len(elements) > 0 {
				out[name] = elements[0]
			} else {
				out[name] = nil
			}
		default:
			out[name] = elements
		}
	}
	return out
}
