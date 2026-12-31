// Command awsschema writes internal/verify/testdata/aws-schema.json: for
// every resource type that the built-in policy names, in a rule or in `as`,
// the attributes that the provider hashicorp/aws has for it. A test compares
// the policy with that file, so that a rule cannot name a type or an attribute
// that does not exist.
//
// Run it after a change of builtin.yaml that names a new type, and to move to
// a newer provider. It needs the schema of the provider as the engine prints
// it, and the lock file that says which version that was:
//
//	mkdir /tmp/aws && cd /tmp/aws
//	echo 'terraform { required_providers { aws = { source = "hashicorp/aws" } } }' > main.tf
//	tofu init && tofu providers schema -json > schema.json
//	cd <repository>
//	go run ./internal/verify/testdata/awsschema -dir /tmp/aws > internal/verify/testdata/aws-schema.json
//
// It stops without output if the policy names a type that the provider does
// not have. It never guesses: what is not in the schema is not written.
//
// With -provider hashicorp/azurerm it writes azurerm-schema.json, from the
// schema and the lock file that testdata/azureplan writes with an engine. That
// extract also has what is inside an attribute that is a list or a set of
// objects: the provider writes blocks so, and a rule names one (`subnet.*.id`).
//
// With -provider hashicorp/google it writes google-schema.json, for the types
// whose names begin with "google_". The schema of that provider was not
// printed by an engine: testdata/googleplan says how it was written, and
// -version says which provider it is of where there is no lock file.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/verify"
)

func main() {
	dir := flag.String("dir", ".", "directory with schema.json and .terraform.lock.hcl")
	provider := flag.String("provider", "hashicorp/aws", "the provider whose types are written")
	version := flag.String("version", "", "the version of the provider, where the directory has no .terraform.lock.hcl")
	flag.Parse()
	objects = *provider == "hashicorp/azurerm"
	out, err := run(*dir, *provider, *version)
	if err != nil {
		fmt.Fprintln(os.Stderr, "awsschema:", err)
		os.Exit(1)
	}
	os.Stdout.Write(out)
}

// block is a block of a schema as `providers schema -json` prints it. An
// attribute has either a type, in the JSON form of the type system, or a
// nested type with attributes of its own.
type block struct {
	Attributes map[string]struct {
		Type       json.RawMessage `json:"type"`
		NestedType *nested         `json:"nested_type"`
	} `json:"attributes"`
	BlockTypes map[string]struct {
		NestingMode string `json:"nesting_mode"`
		Block       block  `json:"block"`
	} `json:"block_types"`
}

type nested struct {
	NestingMode string `json:"nesting_mode"`
	block
}

func run(dir, provider, version string) ([]byte, error) {
	policy, err := verify.Builtin()
	if err != nil {
		return nil, err
	}
	if version == "" {
		if version, err = lockedVersion(filepath.Join(dir, ".terraform.lock.hcl"), provider); err != nil {
			return nil, err
		}
	}
	// A provider names its types after itself: aws_, google_, azurerm_.
	prefix := provider[strings.LastIndex(provider, "/")+1:] + "_"
	data, err := os.ReadFile(filepath.Join(dir, "schema.json"))
	if err != nil {
		return nil, err
	}
	var schema struct {
		ProviderSchemas map[string]struct {
			ResourceSchemas map[string]struct {
				Block block `json:"block"`
			} `json:"resource_schemas"`
		} `json:"provider_schemas"`
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		return nil, fmt.Errorf("schema.json: %w", err)
	}
	// The address has the registry of the engine in front: OpenTofu and
	// Terraform name the same provider differently.
	var address string
	for a := range schema.ProviderSchemas {
		if strings.HasSuffix(a, "/"+provider) {
			address = a
		}
	}
	if address == "" {
		return nil, errors.New("schema.json has no provider " + provider)
	}
	resources := schema.ProviderSchemas[address].ResourceSchemas

	var missing []string
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "{\n%s,\n%s,\n%s,\n\"resources\": {\n",
		field("note", "Written by internal/verify/testdata/awsschema. Do not edit: run it again."),
		field("provider", provider), field("version", version))
	types := named(policy, prefix)
	for i, typ := range types {
		r, ok := resources[typ]
		if !ok {
			missing = append(missing, typ)
			continue
		}
		kinds := map[string]string{}
		flatten(r.Block, "", kinds)
		// One type on one line: a change of the policy shows as whole lines.
		line, err := json.Marshal(byKind(kinds))
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&buf, "%q: %s", typ, line)
		if i < len(types)-1 {
			buf.WriteString(",")
		}
		buf.WriteString("\n")
	}
	buf.WriteString("}\n}\n")
	if len(missing) > 0 {
		return nil, fmt.Errorf("the policy names types that %s %s does not have: %s",
			provider, version, strings.Join(missing, ", "))
	}
	return buf.Bytes(), nil
}

func field(name, value string) string { return fmt.Sprintf("%q: %q", name, value) }

// named returns every type of the provider that the policy names: those with
// a rule, those that a rule touches, and those that a rule is another name
// for. The policy has the rules of other providers as well, which begin with
// another prefix.
func named(policy *verify.Policy, prefix string) []string {
	set := map[string]bool{}
	for _, typ := range policy.Types() {
		if !strings.HasPrefix(typ, prefix) {
			continue
		}
		set[typ] = true
		rule, _ := policy.Rule(typ)
		if rule.SameAs != "" {
			set[rule.SameAs] = true
		}
		for _, touch := range rule.Touches {
			set[touch.As] = true
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// flatten writes one entry for each attribute and block, by its path. The
// path of something inside a block has no index: "vpc_config.vpc_id".
func flatten(b block, prefix string, out map[string]string) {
	for name, a := range b.Attributes {
		if a.NestedType != nil {
			out[prefix+name] = "block " + a.NestedType.NestingMode
			flatten(a.NestedType.block, prefix+name+".", out)
			continue
		}
		out[prefix+name] = typeName(a.Type)
		if objects {
			for inner, t := range objectsOf(a.Type) {
				out[prefix+name+"."+inner] = typeName(t)
			}
		}
	}
	for name, bt := range b.BlockTypes {
		out[prefix+name] = "block " + bt.NestingMode
		flatten(bt.Block, prefix+name+".", out)
	}
}

// objects says that the extract also has what is inside an attribute that is a
// list or a set of objects. Only the rules for hashicorp/azurerm name such a
// path, and the extracts of the other providers stay as they are.
var objects bool

// objectsOf returns the attributes of the objects that a list or a set of
// objects holds, by name. Some providers write a block as such an attribute,
// as hashicorp/azurerm does for the subnets of a virtual network, and a rule
// can name what is inside (`subnet.*.id`). It is nil for any other type.
func objectsOf(raw json.RawMessage) map[string]json.RawMessage {
	var parts []json.RawMessage
	var kind string
	if json.Unmarshal(raw, &parts) != nil || len(parts) != 2 || json.Unmarshal(parts[0], &kind) != nil || kind != "list" && kind != "set" {
		return nil
	}
	var element []json.RawMessage
	if json.Unmarshal(parts[1], &element) != nil || len(element) < 2 || json.Unmarshal(element[0], &kind) != nil || kind != "object" {
		return nil
	}
	var attributes map[string]json.RawMessage
	if json.Unmarshal(element[1], &attributes) != nil {
		return nil
	}
	return attributes
}

// byKind turns path to kind into kind to paths, sorted and joined by spaces,
// which is a third shorter: most attributes of a type are strings.
func byKind(kinds map[string]string) map[string]string {
	out := map[string]string{}
	for _, path := range slices.Sorted(maps.Keys(kinds)) {
		kind := kinds[path]
		if out[kind] != "" {
			out[kind] += " "
		}
		out[kind] += path
	}
	return out
}

// typeName turns a type of the schema into words: "string", "set of string",
// "list of object". What is inside an object is not written.
func typeName(raw json.RawMessage) string {
	var simple string
	if json.Unmarshal(raw, &simple) == nil {
		return simple
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil || len(parts) == 0 {
		return "unknown"
	}
	var kind string
	if json.Unmarshal(parts[0], &kind) != nil {
		return "unknown"
	}
	if len(parts) == 1 || kind == "object" || kind == "tuple" {
		return kind
	}
	return kind + " of " + typeName(parts[1])
}

// lockedVersion reads the version of the provider from the dependency lock
// file, which is what the engine used to print the schema.
func lockedVersion(path, provider string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	locked := regexp.MustCompile(`(?s)provider\s+"[^"]*/` + regexp.QuoteMeta(provider) + `"\s*\{[^}]*?version\s*=\s*"([^"]+)"`)
	m := locked.FindSubmatch(data)
	if m == nil {
		return "", fmt.Errorf("%s names no version of %s", path, provider)
	}
	return string(m[1]), nil
}
