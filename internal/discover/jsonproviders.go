package discover

import (
	"maps"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	ctyjson "github.com/zclconf/go-cty/cty/json"
)

// jsonProviders returns what a configuration file in JSON syntax says about
// the choice of providers, as one text for each thing: the sources in
// required_providers, the provider blocks by alias and whether they have
// for_each, the "providers" of module calls, and the "provider" of resources.
// The rest of such a file is not analysed (Module.JSON). What cannot be read
// is in the text as it is written, so that a change of it counts.
func jsonProviders(file *hcl.File, src []byte) []string {
	var out []string
	add := func(what string, labels []string, value string) {
		out = append(out, what+"\x00"+strings.Join(labels, "\x00")+"\x00"+value)
	}
	blocks := func(body hcl.Body, schema *hcl.BodySchema) (*hcl.BodyContent, bool) {
		content, _, diags := body.PartialContent(schema)
		if diags.HasErrors() {
			add("unread", nil, string(src))
			return nil, false
		}
		return content, true
	}
	// one adds an argument of a block, if it is there.
	one := func(b *hcl.Block, name string, value bool) {
		content, ok := blocks(b.Body, &hcl.BodySchema{Attributes: []hcl.AttributeSchema{{Name: name}}})
		if !ok || content.Attributes[name] == nil {
			return
		}
		text := ""
		if value {
			text = constant(content.Attributes[name].Expr, src)
		}
		add(b.Type+" "+name, b.Labels, text)
	}
	content, ok := blocks(file.Body, &hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{
		{Type: "terraform"}, {Type: "provider", LabelNames: []string{"name"}},
		{Type: "module", LabelNames: []string{"name"}}, {Type: "resource", LabelNames: []string{"type", "name"}},
	}})
	if !ok {
		return out
	}
	for _, b := range content.Blocks {
		switch b.Type {
		case "terraform":
			inner, ok := blocks(b.Body, &hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{{Type: "required_providers"}}})
			if !ok {
				continue
			}
			for _, required := range inner.Blocks {
				attributes, diags := required.Body.JustAttributes()
				if diags.HasErrors() {
					add("unread", nil, string(src))
				}
				for _, name := range slices.Sorted(maps.Keys(attributes)) {
					add("required", []string{name}, constant(attributes[name].Expr, src))
				}
			}
		case "provider":
			add("block", b.Labels, "")
			one(b, "alias", true)
			one(b, "for_each", false) // with which keys is asked of who reads them
		case "module":
			one(b, "providers", true)
		case "resource":
			one(b, "provider", true)
		}
	}
	return out
}

// constant returns the value of an expression in one form for one value, or
// its text where it is no constant.
func constant(expr hcl.Expression, src []byte) string {
	if v, diags := expr.Value(nil); !diags.HasErrors() && v.IsWhollyKnown() {
		if text, err := (ctyjson.SimpleJSONValue{Value: v}).MarshalJSON(); err == nil {
			return string(text)
		}
	}
	return string(expr.Range().SliceBytes(src))
}
