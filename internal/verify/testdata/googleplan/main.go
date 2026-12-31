//go:build ignore

// Command googleplan asks the provider hashicorp/google for its schema and for
// the plans of resources, most of which do not exist yet. It writes what
// internal/verify/testdata/google-schema.json and google-plans.json are made
// of, and a test compares the built-in rules for Google Cloud with both.
//
// It is for a machine that cannot reach a provider registry, so that no
// engine can install the provider. The provider is compiled into this program
// from its source, and asked over the plugin protocol as an engine asks it:
// GetProviderSchema, ConfigureProvider, and PlanResourceChange, with no prior
// state or with one that the case gives. Planning sends nothing to Google
// Cloud for the types of the cases. The token that
// the provider is configured with is not one, and the run below gives it a
// proxy that does not exist.
//
// What this is not: a plan of an engine. An engine evaluates expressions, and
// it marks values of the configuration as sensitive; here a configuration is
// JSON with constants. And nothing here shows what the provider stores after
// an apply. With a registry, write the schema with an engine instead
// (testdata/awsschema says how), and make the plans with `plan` and
// `show -json`.
//
// It is not part of the module of tfbraid, which does not depend on the
// provider: the build tag keeps it out. To run it, check the provider out at
// the version that google-schema.json names, and build this file in a module
// of its own beside it:
//
//	git clone --depth 1 --branch v8.12.0 https://github.com/hashicorp/terraform-provider-google provider
//	mkdir googleplan && cp <repository>/internal/verify/testdata/googleplan/main.go googleplan/
//	cd googleplan && sed -i '/^\/\/go:build ignore$/d' main.go
//	printf 'module googleplan\n\ngo 1.26.0\n\nrequire github.com/hashicorp/terraform-provider-google v0.0.0\n\nreplace github.com/hashicorp/terraform-provider-google => ../provider\n' > go.mod
//	go mod tidy && go build -o googleplan .
//	mkdir schema && env -i HTTPS_PROXY=http://127.0.0.1:1 ./googleplan -schema schema/schema.json \
//	    -plans <repository>/internal/verify/testdata/google-plans.json -version 8.12.0 > plans.json
//	cd <repository>
//	go run ./internal/verify/testdata/awsschema -dir <googleplan>/schema -provider hashicorp/google -version 8.12.0 > internal/verify/testdata/google-schema.json
//	cp <googleplan>/plans.json internal/verify/testdata/google-plans.json
//
// The plans file is its own input: a run reads the configurations of the
// file and writes them again with what the provider plans for each. To add a
// case, add an entry with `name`, `type`, `provider`, and `config`, and with
// `prior` for the plan of an update: the state of the object, as the source
// of the provider says that it stores it.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"

	"github.com/hashicorp/terraform-plugin-go/tfprotov5"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-provider-google/google/provider"
)

func main() {
	schemaOut := flag.String("schema", "", "write the schema of every resource type to this file, in the form of `providers schema -json`")
	cases := flag.String("plans", "", "read configurations from this file and print them with the plans of their creation")
	version := flag.String("version", "", "the version of the provider that is compiled in, for the output")
	flag.Parse()
	if err := run(*schemaOut, *cases, *version); err != nil {
		fmt.Fprintln(os.Stderr, "googleplan:", err)
		os.Exit(1)
	}
}

type planCase struct {
	Name     string         `json:"name"`
	Type     string         `json:"type"`
	Provider map[string]any `json:"provider"`
	Config   map[string]any `json:"config"`
	// Prior is the state of an object that exists, where the case is the plan
	// of an update: what the provider stores is written by hand, from its
	// source. Without it the case is the plan of a new object.
	Prior map[string]any `json:"prior,omitempty"`
	// What the provider answers.
	After          any `json:"after,omitempty"`
	AfterUnknown   any `json:"after_unknown,omitempty"`
	AfterSensitive any `json:"after_sensitive,omitempty"`
}

// plansFile is google-plans.json.
type plansFile struct {
	Note     string     `json:"note"`
	Provider string     `json:"provider"`
	Version  string     `json:"version"`
	Plans    []planCase `json:"plans"`
}

func run(schemaOut, casesFile, version string) error {
	ctx := context.Background()
	server := schema.NewGRPCProviderServer(provider.Provider())
	schemas, err := server.GetProviderSchema(ctx, &tfprotov5.GetProviderSchemaRequest{})
	if err != nil {
		return err
	}
	if err := diagnostics(schemas.Diagnostics); err != nil {
		return err
	}
	if schemaOut != "" {
		resources := map[string]any{}
		for typ, s := range schemas.ResourceSchemas {
			resources[typ] = map[string]any{"block": blockJSON(s.Block)}
		}
		data, err := json.Marshal(map[string]any{"provider_schemas": map[string]any{
			"registry.terraform.io/hashicorp/google": map[string]any{"resource_schemas": resources},
		}})
		if err != nil {
			return err
		}
		if err := os.WriteFile(schemaOut, data, 0o644); err != nil {
			return err
		}
	}
	if casesFile == "" {
		return nil
	}
	data, err := os.ReadFile(casesFile)
	if err != nil {
		return err
	}
	var file plansFile
	if err := json.Unmarshal(data, &file); err != nil {
		return fmt.Errorf("%s: %w", casesFile, err)
	}
	if version == "" {
		return fmt.Errorf("-version is not set: the output must say which provider planned")
	}
	cases := file.Plans
	for i := range cases {
		if err := plan(ctx, schemas, &cases[i]); err != nil {
			return fmt.Errorf("%s: %w", cases[i].Name, err)
		}
	}
	// One plan on one line: a change of a case shows as whole lines.
	fmt.Printf("{\n%q: %q,\n%q: %q,\n%q: %q,\n%q: [\n",
		"note", "Written by internal/verify/testdata/googleplan: the plans of the provider itself for new objects, without an engine. Edit name, type, provider, and config only, and run it again.",
		"provider", "hashicorp/google", "version", version, "plans")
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

// plan configures a provider of its own for the case, so that each has its
// project, region, and zone, and asks it to plan the creation.
func plan(ctx context.Context, schemas *tfprotov5.GetProviderSchemaResponse, c *planCase) error {
	server := schema.NewGRPCProviderServer(provider.Provider())
	settings := map[string]any{"access_token": "not-a-token"} // nothing is sent anywhere
	for k, v := range c.Provider {
		settings[k] = v
	}
	providerType := schemas.Provider.Block.ValueType()
	config, err := tfprotov5.NewDynamicValue(providerType, fromBlock(schemas.Provider.Block, settings))
	if err != nil {
		return err
	}
	configured, err := server.ConfigureProvider(ctx, &tfprotov5.ConfigureProviderRequest{Config: &config})
	if err != nil {
		return err
	}
	if err := diagnostics(configured.Diagnostics); err != nil {
		return fmt.Errorf("configure: %w", err)
	}
	s, ok := schemas.ResourceSchemas[c.Type]
	if !ok {
		return fmt.Errorf("the provider has no resource type %s", c.Type)
	}
	if err := known(s.Block, c.Config, ""); err != nil {
		return err
	}
	typ := s.Block.ValueType()
	config, err = tfprotov5.NewDynamicValue(typ, fromBlock(s.Block, c.Config))
	if err != nil {
		return err
	}
	proposed, priorValue := config, tftypes.NewValue(typ, nil)
	if c.Prior != nil {
		if err := known(s.Block, c.Prior, ""); err != nil {
			return fmt.Errorf("prior: %w", err)
		}
		priorValue = fromBlock(s.Block, c.Prior)
		// What an engine proposes: the configuration, and for an attribute
		// that the provider computes and the configuration leaves out, what
		// the state has. Blocks are taken from the configuration as they are.
		merged := map[string]any{}
		for k, v := range c.Config {
			merged[k] = v
		}
		for _, a := range s.Block.Attributes {
			if _, set := c.Config[a.Name]; !set && a.Computed {
				merged[a.Name] = c.Prior[a.Name]
			}
		}
		if proposed, err = tfprotov5.NewDynamicValue(typ, fromBlock(s.Block, merged)); err != nil {
			return err
		}
	}
	prior, err := tfprotov5.NewDynamicValue(typ, priorValue)
	if err != nil {
		return err
	}
	resp, err := server.PlanResourceChange(ctx, &tfprotov5.PlanResourceChangeRequest{
		TypeName: c.Type, PriorState: &prior, ProposedNewState: &proposed, Config: &config,
	})
	if err != nil {
		return err
	}
	if err := diagnostics(resp.Diagnostics); err != nil {
		return err
	}
	planned, err := resp.PlannedState.Unmarshal(typ)
	if err != nil {
		return err
	}
	c.After, c.AfterUnknown = toJSON(planned)
	if c.Prior != nil && len(resp.RequiresReplace) > 0 {
		// An engine plans a replacement again, as a new object. This does not.
		return fmt.Errorf("the provider asks for a new object because of %s; write the case as an update in place, or without prior", resp.RequiresReplace[0])
	}
	c.AfterSensitive = sensitive(s.Block, c.After)
	return nil
}

func diagnostics(ds []*tfprotov5.Diagnostic) error {
	for _, d := range ds {
		if d.Severity == tfprotov5.DiagnosticSeverityError {
			return fmt.Errorf("%s: %s", d.Summary, d.Detail)
		}
	}
	return nil
}

// known refuses a configuration with a name that the type does not have: it
// would be left out in silence.
func known(b *tfprotov5.SchemaBlock, config map[string]any, at string) error {
	names := map[string]*tfprotov5.SchemaBlock{}
	for _, a := range b.Attributes {
		names[a.Name] = nil
	}
	for _, bt := range b.BlockTypes {
		names[bt.TypeName] = bt.Block
	}
	for name, v := range config {
		inner, ok := names[name]
		if !ok {
			return fmt.Errorf("the type has no argument %s%s", at, name)
		}
		if inner == nil {
			continue
		}
		list, _ := v.([]any)
		if m, ok := v.(map[string]any); ok {
			list = []any{m}
		}
		for _, e := range list {
			if m, ok := e.(map[string]any); ok {
				if err := known(inner, m, at+name+"."); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// fromBlock makes the object of a block from a configuration as JSON has it:
// an argument that is left out is null, a block that is left out is an empty
// list or set, or null where the type has at most one.
func fromBlock(b *tfprotov5.SchemaBlock, config map[string]any) tftypes.Value {
	typ := b.ValueType().(tftypes.Object)
	values := map[string]tftypes.Value{}
	for _, a := range b.Attributes {
		values[a.Name] = fromJSON(a.Type, config[a.Name])
	}
	for _, bt := range b.BlockTypes {
		t := typ.AttributeTypes[bt.TypeName]
		var elements []tftypes.Value
		switch v := config[bt.TypeName].(type) {
		case []any:
			for _, e := range v {
				elements = append(elements, fromBlock(bt.Block, e.(map[string]any)))
			}
		case map[string]any:
			elements = append(elements, fromBlock(bt.Block, v))
		}
		switch bt.Nesting {
		case tfprotov5.SchemaNestedBlockNestingModeList, tfprotov5.SchemaNestedBlockNestingModeSet:
			if elements == nil {
				elements = []tftypes.Value{}
			}
			values[bt.TypeName] = tftypes.NewValue(t, elements)
		default:
			if len(elements) == 0 {
				values[bt.TypeName] = tftypes.NewValue(t, nil)
			} else {
				values[bt.TypeName] = elements[0]
			}
		}
	}
	return tftypes.NewValue(typ, values)
}

func fromJSON(t tftypes.Type, v any) tftypes.Value {
	if v == nil {
		return tftypes.NewValue(t, nil)
	}
	switch {
	case t.Is(tftypes.String):
		return tftypes.NewValue(t, v.(string))
	case t.Is(tftypes.Bool):
		return tftypes.NewValue(t, v.(bool))
	case t.Is(tftypes.Number):
		return tftypes.NewValue(t, big.NewFloat(v.(float64)))
	}
	switch t := t.(type) {
	case tftypes.List:
		return tftypes.NewValue(t, elements(t.ElementType, v.([]any)))
	case tftypes.Set:
		return tftypes.NewValue(t, elements(t.ElementType, v.([]any)))
	case tftypes.Map:
		values := map[string]tftypes.Value{}
		for k, e := range v.(map[string]any) {
			values[k] = fromJSON(t.ElementType, e)
		}
		return tftypes.NewValue(t, values)
	case tftypes.Object:
		values := map[string]tftypes.Value{}
		m := v.(map[string]any)
		for k, et := range t.AttributeTypes {
			values[k] = fromJSON(et, m[k])
		}
		return tftypes.NewValue(t, values)
	}
	panic(fmt.Sprintf("no value of type %s from %v", t, v))
}

func elements(t tftypes.Type, vs []any) []tftypes.Value {
	out := []tftypes.Value{}
	for _, v := range vs {
		out = append(out, fromJSON(t, v))
	}
	return out
}

// toJSON returns a planned value as the JSON form of a plan has it: the
// values, without those that are not known, and `true` in the place of each
// value that is not known.
func toJSON(v tftypes.Value) (value, unknown any) {
	if !v.IsKnown() {
		return nil, true
	}
	if v.IsNull() {
		return nil, false
	}
	t := v.Type()
	switch {
	case t.Is(tftypes.String):
		var s string
		must(v.As(&s))
		return s, false
	case t.Is(tftypes.Bool):
		var b bool
		must(v.As(&b))
		return b, false
	case t.Is(tftypes.Number):
		var n big.Float
		must(v.As(&n))
		f, _ := n.Float64()
		return f, false
	}
	switch t.(type) {
	case tftypes.List, tftypes.Set, tftypes.Tuple:
		var vs []tftypes.Value
		must(v.As(&vs))
		values, unknowns := []any{}, []any{}
		for _, e := range vs {
			ev, eu := toJSON(e)
			values, unknowns = append(values, ev), append(unknowns, eu)
		}
		return values, unknowns
	default:
		var vs map[string]tftypes.Value
		must(v.As(&vs))
		values, unknowns := map[string]any{}, map[string]any{}
		for k, e := range vs {
			ev, eu := toJSON(e)
			if eu != true {
				values[k] = ev
			}
			if eu != false {
				unknowns[k] = eu
			}
		}
		return values, unknowns
	}
}

// sensitive marks what the schema calls sensitive, in the shape of the value.
func sensitive(b *tfprotov5.SchemaBlock, value any) any {
	m, ok := value.(map[string]any)
	if !ok {
		return false
	}
	out := map[string]any{}
	for _, a := range b.Attributes {
		if a.Sensitive {
			out[a.Name] = true
		}
	}
	for _, bt := range b.BlockTypes {
		switch v := m[bt.TypeName].(type) {
		case []any:
			marks := []any{}
			for _, e := range v {
				marks = append(marks, sensitive(bt.Block, e))
			}
			out[bt.TypeName] = marks
		case map[string]any:
			out[bt.TypeName] = sensitive(bt.Block, v)
		}
	}
	return out
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

// blockJSON writes a block as `providers schema -json` does, with what the
// extract of the schema reads: the types of the attributes and the nesting
// of the blocks.
func blockJSON(b *tfprotov5.SchemaBlock) map[string]any {
	attributes, blocks := map[string]any{}, map[string]any{}
	for _, a := range b.Attributes {
		t, err := a.Type.MarshalJSON() //nolint:staticcheck // the form of the schema
		must(err)
		attributes[a.Name] = map[string]any{"type": json.RawMessage(t), "optional": a.Optional, "required": a.Required, "computed": a.Computed, "sensitive": a.Sensitive}
	}
	for _, bt := range b.BlockTypes {
		blocks[bt.TypeName] = map[string]any{"nesting_mode": nesting(bt.Nesting), "block": blockJSON(bt.Block)}
	}
	out := map[string]any{}
	if len(attributes) > 0 {
		out["attributes"] = attributes
	}
	if len(blocks) > 0 {
		out["block_types"] = blocks
	}
	return out
}

func nesting(n tfprotov5.SchemaNestedBlockNestingMode) string {
	switch n {
	case tfprotov5.SchemaNestedBlockNestingModeSingle:
		return "single"
	case tfprotov5.SchemaNestedBlockNestingModeList:
		return "list"
	case tfprotov5.SchemaNestedBlockNestingModeSet:
		return "set"
	case tfprotov5.SchemaNestedBlockNestingModeMap:
		return "map"
	case tfprotov5.SchemaNestedBlockNestingModeGroup:
		return "group"
	}
	return "unknown"
}
