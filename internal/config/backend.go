package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/json"
	"github.com/zclconf/go-cty/cty"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

var (
	rootSchema      = &hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{{Type: "terraform"}}}
	terraformSchema = &hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{{Type: "backend", LabelNames: []string{"type"}}, {Type: "cloud"}}}
	backendSchema   = &hcl.BodySchema{Attributes: []hcl.AttributeSchema{{Name: "bucket"}, {Name: "key"}, {Name: "path"}, {Name: "workspace_dir"}}}
)

// IsConfiguration reports whether a file name in a module directory is a
// configuration file of Terraform or OpenTofu.
func IsConfiguration(name string) bool {
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "#") || strings.HasSuffix(name, "~") {
		return false // the engines skip editor files
	}
	name = strings.TrimSuffix(name, ".json")
	return strings.HasSuffix(name, ".tf") || strings.HasSuffix(name, ".tofu")
}

// Derive returns the coordinator that follows from the backend of a root
// module (DESIGN.md 13.11): beside the state. files are the configuration
// files of the root module by name, and dir is where the root module is on
// this machine. workspace is the selected workspace (see Workspace): every
// workspace but "default" has a state of its own, and so a coordinator of its
// own.
//
// An error says that nothing follows. Whatever is in doubt is one: a wrong
// guess would be a coordinator that the other jobs do not use, and then no
// change sees another.
func Derive(files map[string][]byte, dir, workspace string) (string, error) {
	if len(files) == 0 {
		return "", errors.New("the root module has no configuration at that commit")
	}
	var backends []*hcl.Block
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for name := range files {
			if !yield(name) {
				return
			}
		}
	}) {
		var file *hcl.File
		var diags hcl.Diagnostics
		if strings.HasSuffix(name, ".json") {
			file, diags = json.Parse(files[name], name)
		} else {
			file, diags = hclsyntax.ParseConfig(files[name], name, hcl.InitialPos)
		}
		if diags.HasErrors() {
			return "", errtext.Errorf("%s does not parse: %s", errtext.Name(name), diags[0].Summary)
		}
		root, _, diags := file.Body.PartialContent(rootSchema)
		if diags.HasErrors() {
			return "", errtext.Errorf("%s: %s", errtext.Name(name), diags[0].Summary)
		}
		for _, terraform := range root.Blocks {
			content, _, diags := terraform.Body.PartialContent(terraformSchema)
			if diags.HasErrors() {
				return "", errtext.Errorf("%s: %s", errtext.Name(name), diags[0].Summary)
			}
			for _, b := range content.Blocks {
				if b.Type == "cloud" {
					return "", errors.New("the root module has a cloud block")
				}
				backends = append(backends, b)
			}
		}
	}
	switch {
	case len(backends) > 1:
		// The engines take one, or let an override file replace it. Which one
		// wins also depends on the engine: OpenTofu prefers a .tofu file.
		return "", errtext.Errorf("the root module has more than one backend block (%s and %s)",
			errtext.Name(backends[0].DefRange.Filename), errtext.Name(backends[1].DefRange.Filename))
	case len(backends) == 0:
		return local(dir, workspace)
	}
	b := backends[0]
	attrs, _, diags := b.Body.PartialContent(backendSchema)
	if diags.HasErrors() {
		return "", errtext.Errorf("%s: %s", errtext.Name(b.DefRange.Filename), diags[0].Summary)
	}
	switch kind := b.Labels[0]; kind {
	case "local":
		// With a path of its own, the state is not in the directory, and
		// checkouts elsewhere can share it: a file in this directory would
		// not be the same for all of them.
		for _, name := range []string{"path", "workspace_dir"} {
			if _, set := attrs.Attributes[name]; set {
				return "", fmt.Errorf("the local backend sets %q, so the state is not in the directory of the root module", name)
			}
		}
		return local(dir, workspace)
	case "s3":
		bucket, err := literal(attrs, "bucket")
		if err != nil {
			return "", err
		}
		key, err := literal(attrs, "key")
		if err != nil {
			return "", err
		}
		key = strings.TrimSuffix(key, ".tfstate")
		if strings.Contains(bucket, "/") || key == "" {
			return "", errors.New("the bucket and key of the s3 backend give no place for a coordinator")
		}
		if workspace == DefaultWorkspace {
			return "s3://" + bucket + "/tfbraid/v1/" + key, nil
		}
		if err := checkWorkspace(workspace); err != nil {
			return "", err
		}
		return "s3://" + bucket + "/tfbraid/v1/" + key + "/workspaces/" + workspace, nil
	default:
		return "", errtext.Errorf("tfbraid has no coordinator for the backend %q", errtext.Name(kind))
	}
}

// local is the coordinator beside a state in the directory of the root module.
func local(dir, workspace string) (string, error) {
	if workspace == DefaultWorkspace {
		return "sqlite:" + filepath.Join(dir, ".terraform", "tfbraid.db"), nil
	}
	if err := checkWorkspace(workspace); err != nil {
		return "", err
	}
	return "sqlite:" + filepath.Join(dir, ".terraform", "tfbraid-"+workspace+".db"), nil
}

// literal returns an argument of the backend block that is written out in the
// configuration. One that comes from -backend-config, or in OpenTofu from a
// variable, is not known here.
func literal(attrs *hcl.BodyContent, name string) (string, error) {
	attr, ok := attrs.Attributes[name]
	if !ok {
		return "", fmt.Errorf("the s3 backend does not set %q in the configuration", name)
	}
	// An empty context, not none: without one, the JSON syntax takes a
	// template such as "${var.bucket}" for the string itself.
	v, diags := attr.Expr.Value(&hcl.EvalContext{})
	if diags.HasErrors() || v.IsNull() || !v.IsWhollyKnown() || v.Type() != cty.String || v.AsString() == "" {
		return "", fmt.Errorf("%q of the s3 backend is not a literal string", name)
	}
	return v.AsString(), nil
}
