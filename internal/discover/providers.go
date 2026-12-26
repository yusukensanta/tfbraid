package discover

import (
	"maps"
	"path"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// This file finds the provider configuration of a resource as the engines do:
// through the maps of providers at the calls of the modules above it. A plan
// does not say it where a module in between does not name the provider
// (DESIGN.md 13.1, "Another provider").

// A Provider is a provider configuration: the module that has its block, the
// source address, and the alias. ForEach reports a block with for_each
// (OpenTofu), of which a resource has one instance.
type Provider struct {
	Module, Source, Alias string
	ForEach               bool
}

// Provider returns the provider configuration of the resource at an address,
// and whether the configuration has the resource. known is false where the
// answer cannot be read from the configuration, as with files in JSON syntax.
func (cfg Config) Provider(address string, tofu bool) (p Provider, has, known bool) {
	inst, rest, err := splitAddress(address)
	if err != nil || len(rest) < 2 {
		return p, false, false
	}
	path := static(inst)
	module := cfg[path]
	if module == nil {
		return p, false, !cfg.json()
	}
	sym := module.Symbols[rest[0]+"."+rest[1]]
	if sym == nil {
		return p, false, !module.JSON
	}
	local, alias, _ := strings.Cut(sym.Provider, ".")
	if local == "" {
		local, _, _ = strings.Cut(rest[0], "_")
	}
	p, known = cfg.climb(path, module.source(local, tofu), alias, tofu)
	return p, true, known
}

// climb looks for the configuration in the module at path, and then in those
// above it: under the name that the call passes, or by the source alone for
// one without an alias, which a module inherits unasked.
func (cfg Config) climb(path, source, alias string, tofu bool) (Provider, bool) {
	for {
		module := cfg[path]
		if module == nil || module.JSON {
			return Provider{}, false
		}
		parent, name := "", ""
		if path != "" {
			i := strings.LastIndex("."+path, ".module.")
			parent, name = strings.TrimSuffix(path[:max(0, i-1)], "."), path[i:]
			above := cfg[parent]
			if above == nil || above.JSON || above.Symbols[name] == nil {
				return Provider{}, false
			}
			// By source and alias, as the module can have two local names for
			// one source.
			passed := map[[2]string]bool{}
			for in, out := range above.Symbols[name].Passes {
				if l, a, _ := strings.Cut(in, "."); a == alias && module.source(l, tofu) == source {
					local, as, _ := strings.Cut(out, ".")
					passed[[2]string{above.source(local, tofu), as}] = true
				}
			}
			if len(passed) > 1 {
				return Provider{}, false // which one counts, nothing says
			}
			if len(passed) == 1 {
				for p := range passed {
					source, alias = p[0], p[1]
				}
				path = parent
				continue
			}
		}
		var blocks []bool // whether each has for_each
		for ref, each := range module.Blocks {
			if l, a, _ := strings.Cut(ref, "."); a == alias && module.source(l, tofu) == source {
				blocks = append(blocks, each)
			}
		}
		if len(blocks) > 0 {
			return Provider{Module: path, Source: source, Alias: alias, ForEach: blocks[0]}, len(blocks) == 1
		}
		if alias != "" {
			return Provider{}, false // only a block or a call can bring it
		}
		if path == "" {
			return Provider{Source: source}, true
		}
		path = parent
	}
}

// ProvidersDiffer reports whether base and head can choose another provider for
// a resource in any place: a "provider" or a map of "providers", a provider
// block or required_providers, or a file in JSON syntax, which is not read. It
// is asked where Config.Provider has no answer.
func ProvidersDiffer(in Input) bool {
	for _, file := range in.ChangedFiles {
		if IsConfigFile(path.Base(file)) && strings.HasSuffix(file, ".json") {
			return true
		}
	}
	for at, head := range in.HeadConfig {
		base := in.BaseConfig[at]
		if base == nil {
			continue // a new module: what is in it has no provider yet
		}
		if !maps.Equal(base.Required, head.Required) || !maps.Equal(base.Blocks, head.Blocks) {
			return true
		}
		for name, h := range head.Symbols {
			if b := base.Symbols[name]; b != nil && b.Providers != h.Providers {
				return true
			}
		}
	}
	return false
}

func (cfg Config) json() bool {
	for _, m := range cfg {
		if m.JSON {
			return true
		}
	}
	return false
}

// Requires reports whether a module names the source address in
// required_providers.
func (cfg Config) Requires(source string, tofu bool) bool {
	for _, m := range cfg {
		for local := range m.Required {
			if m.source(local, tofu) == source {
				return true
			}
		}
	}
	return false
}

// source returns the source address of a provider by its local name.
func (m *Module) source(local string, tofu bool) string {
	host := "registry.terraform.io/"
	if tofu {
		host = "registry.opentofu.org/"
	}
	source := strings.ToLower(m.Required[local])
	switch strings.Count(source, "/") {
	case 2:
		return source
	case 1:
		return host + source
	}
	if source == "" && local == "terraform" {
		return "terraform.io/builtin/terraform"
	}
	if source == "" {
		source = local
	}
	return host + "hashicorp/" + source
}

// requiredProviders reads the sources of a required_providers block.
func requiredProviders(b *hclsyntax.Block, into map[string]string) {
	for local, attr := range b.Body.Attributes {
		into[local] = ""
		object, ok := attr.Expr.(*hclsyntax.ObjectConsExpr)
		if !ok {
			continue // a version alone
		}
		for _, item := range object.Items {
			// The key with or without quotes.
			if k, diags := item.KeyExpr.Value(nil); diags.HasErrors() || !k.IsWhollyKnown() || k.IsNull() || k.Type() != cty.String || k.AsString() != "source" {
				continue
			}
			if v, diags := item.ValueExpr.Value(nil); !diags.HasErrors() && v.IsWhollyKnown() && !v.IsNull() && v.Type() == cty.String {
				into[local] = v.AsString()
			}
		}
	}
}

// providerRef reads a reference to a provider configuration, such as stub,
// stub.eu, or stub.all[each.key], as its local name with the alias.
func providerRef(expr hclsyntax.Expression) string {
	switch e := expr.(type) {
	case *hclsyntax.ObjectConsKeyExpr:
		return providerRef(e.Wrapped)
	case *hclsyntax.ParenthesesExpr:
		return providerRef(e.Expression)
	case *hclsyntax.IndexExpr:
		return providerRef(e.Collection)
	case *hclsyntax.ScopeTraversalExpr:
		ref := e.Traversal.RootName()
		if len(e.Traversal) > 1 {
			if attr, ok := e.Traversal[1].(hcl.TraverseAttr); ok {
				ref += "." + attr.Name
			}
		}
		return ref
	case *hclsyntax.TemplateExpr: // the quoted form of older configurations
		if v, diags := e.Value(nil); !diags.HasErrors() && v.IsWhollyKnown() && v.Type() == cty.String {
			return v.AsString()
		}
	}
	return ""
}

// passes reads the map of providers of a module call.
func passes(expr hclsyntax.Expression) map[string]string {
	object, ok := expr.(*hclsyntax.ObjectConsExpr)
	if !ok {
		return nil
	}
	out := map[string]string{}
	for _, item := range object.Items {
		out[providerRef(item.KeyExpr)] = providerRef(item.ValueExpr)
	}
	return out
}
