package config

import (
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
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
	terraformSchema = &hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{
		{Type: "backend", LabelNames: []string{"type"}}, {Type: "cloud"}, {Type: "state_store", LabelNames: []string{"type"}},
	}}
	backendSchema = &hcl.BodySchema{Attributes: []hcl.AttributeSchema{{Name: "bucket"}, {Name: "key"}, {Name: "path"}, {Name: "workspace_dir"},
		{Name: "region"}, {Name: "workspace_key_prefix"}, {Name: "endpoint"}, {Name: "endpoints"}}}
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
	b, attrs, err := backendBlock(files)
	if err != nil {
		return "", err
	}
	if b == nil {
		return local(dir, workspace)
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
		return "", errtext.Errorf("tfbraid cannot take the coordinator from the backend %q: name one, with -coordinator, TFBRAID_COORDINATOR, or coordinator in .tfbraid/config.yaml", errtext.Name(kind))
	}
}

// backendBlock finds the one backend block of a root module and its
// arguments, or nil where it has none. It is an error if there is any doubt
// which one counts, and if a cloud or state_store block says where the state
// is: nothing is derived from those.
func backendBlock(files map[string][]byte) (b *hcl.Block, attrs *hcl.BodyContent, err error) {
	if len(files) == 0 {
		return nil, nil, errors.New("the root module has no configuration at that commit")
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
			return nil, nil, errtext.Errorf("%s does not parse: %s", errtext.Name(name), diags[0].Summary)
		}
		root, _, diags := file.Body.PartialContent(rootSchema)
		if diags.HasErrors() {
			return nil, nil, errtext.Errorf("%s: %s", errtext.Name(name), diags[0].Summary)
		}
		for _, terraform := range root.Blocks {
			content, _, diags := terraform.Body.PartialContent(terraformSchema)
			if diags.HasErrors() {
				return nil, nil, errtext.Errorf("%s: %s", errtext.Name(name), diags[0].Summary)
			}
			for _, b := range content.Blocks {
				switch b.Type {
				case "cloud":
					return nil, nil, errors.New("the root module has a cloud block")
				case "state_store":
					// The state is with a provider (pluggable state
					// storage), and not in the directory: without this the
					// module would count as one without a backend, and the
					// coordinator as a file beside a state that is not there.
					return nil, nil, errors.New("the root module has a state_store block, which keeps the state with a provider, " +
						"and tfbraid cannot take the coordinator from it: name one, with -coordinator, TFBRAID_COORDINATOR, or coordinator in .tfbraid/config.yaml")
				}
				backends = append(backends, b)
			}
		}
	}
	switch {
	case len(backends) > 1:
		// The engines take one, or let an override file replace it. Which one
		// wins also depends on the engine: OpenTofu prefers a .tofu file.
		return nil, nil, errtext.Errorf("the root module has more than one backend block (%s and %s)",
			errtext.Name(backends[0].DefRange.Filename), errtext.Name(backends[1].DefRange.Filename))
	case len(backends) == 0:
		return nil, nil, nil
	}
	b = backends[0]
	attrs, _, diags := b.Body.PartialContent(backendSchema)
	if diags.HasErrors() {
		return nil, nil, errtext.Errorf("%s: %s", errtext.Name(b.DefRange.Filename), diags[0].Summary)
	}
	return b, attrs, nil
}

// StateObject is where the s3 backend of a root module keeps the state of a
// workspace. Region is empty where it is left to the environment.
type StateObject struct{ Bucket, Key, Region string }

// argument returns an argument of an s3 backend: whether it is set, and its
// value, or an error if it is set and the value is not known.
type argument func(name string) (value string, set bool, err error)

// stateInBlock reads it from the configuration files of a root module. An error
// says why it is not known: there is no such backend, or something of the block
// that says where the object is, the server included, is not written out.
func stateInBlock(files map[string][]byte, workspace string) (StateObject, error) {
	b, attrs, err := backendBlock(files)
	if err != nil {
		return StateObject{}, err
	}
	if b == nil || b.Labels[0] != "s3" {
		return StateObject{}, errors.New("the root module has no s3 backend")
	}
	return stateObject(func(name string) (string, bool, error) {
		if _, set := attrs.Attributes[name]; !set {
			return "", false, nil
		}
		value, err := literal(attrs, name)
		return value, true, err
	}, workspace)
}

// stateInRecord reads it from what init recorded in the directory of a root
// module, which is what the engine goes by: it has what -backend-config gave,
// and what OpenTofu evaluated. ok is false if nothing is recorded.
func stateInRecord(dir, workspace string) (at StateObject, ok bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, ".terraform", "terraform.tfstate"))
	if errors.Is(err, fs.ErrNotExist) {
		return at, false, nil
	}
	var record struct {
		Backend struct {
			Type   string
			Config map[string]any
		}
	}
	if err != nil || stdjson.Unmarshal(data, &record) != nil { // its error could quote a value
		return at, true, errors.New("what init recorded of the backend, in .terraform, cannot be read")
	}
	if record.Backend.Type != "s3" {
		return at, true, errors.New("init recorded no s3 backend")
	}
	at, err = stateObject(func(name string) (string, bool, error) {
		v := record.Backend.Config[name]
		// The engines join an empty prefix as it is.
		if v == nil || v == "" && name != "workspace_key_prefix" {
			return "", false, nil
		}
		value, isText := v.(string)
		if !isText {
			return "", true, fmt.Errorf("%q of the s3 backend is not a string", name)
		}
		return value, true, nil
	}, workspace)
	return at, true, err
}

func stateObject(get argument, workspace string) (at StateObject, err error) {
	for _, name := range []string{"endpoint", "endpoints"} {
		if _, set, _ := get(name); set {
			return at, fmt.Errorf("the s3 backend sets %q", name)
		}
	}
	for _, a := range []struct {
		name string
		to   *string
	}{{"bucket", &at.Bucket}, {"key", &at.Key}} {
		value, set, err := get(a.name)
		if err != nil {
			return StateObject{}, err
		}
		if !set {
			return StateObject{}, fmt.Errorf("the s3 backend does not set %q", a.name)
		}
		*a.to = value
	}
	if at.Region, _, err = get("region"); err != nil {
		return StateObject{}, err
	}
	if workspace == DefaultWorkspace {
		return at, nil
	}
	if err := checkWorkspace(workspace); err != nil {
		return StateObject{}, err
	}
	prefix, set, err := get("workspace_key_prefix")
	if err != nil {
		return StateObject{}, err
	}
	if !set {
		prefix = "env:"
	}
	at.Key = path.Join(prefix, workspace, at.Key) // as the engines join it
	return at, nil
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
