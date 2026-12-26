package discover

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// This file is about the settings of a provider: where a provider looks for
// the objects of its resources. A state names a provider and none of its
// settings (DESIGN.md 13.7, "The settings of the provider").

// A Side is a configuration and the checkout that it was loaded from. Root is
// the root module in it.
type Side struct {
	Config         Config
	Checkout, Root string
	// VarFiles are the files of values that the engine is told to read beside
	// those that it reads by itself, relative to Root and in order. GivenVars
	// are the variables that it is told the value of by itself: that value is
	// of one run, and nothing says that an earlier one had it. UnreadVars
	// reports that there is more of either than is named here.
	VarFiles, GivenVars []string
	UnreadVars          bool
}

// Settings returns what the configuration says about the settings of a
// provider, in a form to compare with what another configuration says: digests
// of its block and of all that the block reads, by where each stands. Nothing
// else is to be done with it. A provider without a block has no entries, like
// one with an empty block.
//
// all is false where the configuration does not say all of it: a value comes
// from a resource or a data source, or something cannot be read.
//
// A version is not among the settings. What is in no configuration is not
// either, and nobody is told: the environment and its credentials, and the
// values of variables that come from there.
func (s Side) Settings(p Provider, tofu bool) (told map[string]string, all bool) {
	r := settingsReader{side: s, told: map[string]string{}, all: true}
	module := r.module(p.Module)
	if module == nil {
		return r.told, false
	}
	var blocks []*Symbol
	for ref, sym := range module.Settings {
		if local, alias, _ := strings.Cut(ref, "."); alias == p.Alias && module.source(local, tofu) == p.Source {
			blocks = append(blocks, sym)
		}
	}
	switch {
	case len(blocks) > 1: // two local names for one source: which one counts, nothing says
		return r.told, false
	case len(blocks) == 1 && blocks[0].Digest != "":
		r.add(p.Module, "provider", blocks[0])
	}
	return r.told, r.all
}

// SettingsDiffer reports whether two sides are known to give a provider other
// settings, whether or not a resource uses it: the block of any provider, in a
// module that both have, or something that the block reads. What cannot be told
// does not count (DESIGN.md 13.1, "Another provider").
func SettingsDiffer(base, head Side, tofu bool) bool {
	for path, module := range base.Config {
		after := head.Config[path]
		if after == nil {
			continue
		}
		for ref := range union(module.Settings, after.Settings) {
			local, alias, _ := strings.Cut(ref, ".")
			for _, source := range []string{module.source(local, tofu), after.source(local, tofu)} {
				p := Provider{Module: path, Source: source, Alias: alias}
				was, _ := base.Settings(p, tofu)
				is, _ := head.Settings(p, tofu)
				if !maps.Equal(was, is) {
					return true
				}
			}
		}
	}
	return false
}

// settings notes what a provider block says. The alias names the block, and a
// version says nothing about the place.
func (l *loader) settings(ref string, b *hclsyntax.Block) {
	sym := l.m.Settings[ref]
	if sym == nil {
		sym = &Symbol{}
		l.m.Settings[ref] = sym
	}
	var names []string
	for name := range b.Body.Attributes {
		if name != "alias" && name != "version" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		attr := b.Body.Attributes[name]
		sym.Digest = hash(sym.Digest, l.digest(attr.SrcRange))
		sym.collect(l, attr.Expr)
	}
	for _, nested := range b.Body.Blocks {
		sym.Digest = hash(sym.Digest, l.digest(nested.Range()))
		sym.collect(l, nested)
	}
}

// settingsReader follows what a provider block reads. In contrast to walker it
// ends at the first value that no configuration says.
type settingsReader struct {
	side Side
	told map[string]string
	all  bool
}

// module returns a module that can be read, or nil.
func (r *settingsReader) module(path string) *Module {
	m := r.side.Config[path]
	if m == nil || m.JSON {
		r.all = false
		return nil
	}
	return m
}

// at is where a definition of the module at path stands.
func at(path, key string) string { return path + "\x00" + key }

// add notes a definition of a module, and what it reads.
func (r *settingsReader) add(module, key string, sym *Symbol) {
	if sym == nil {
		r.all = false
		return
	}
	if _, seen := r.told[at(module, key)]; seen {
		return
	}
	r.told[at(module, key)] = sym.Digest
	if sym.Place || sym.Unread {
		r.all = false
	}
	for _, file := range sym.Files {
		r.file(file)
	}
	for _, text := range sym.Texts {
		r.text(text)
	}
	for _, ref := range sym.Refs {
		r.ref(module, ref)
	}
}

// file notes the content of a file. One that is not there or cannot be read
// here (read), and a path that needs an evaluation, are not told.
func (r *settingsReader) file(name string) {
	content, err := r.read(name)
	if name == "" || err != nil {
		r.all = false
		return
	}
	r.told["\x00file "+name] = hash(string(content))
}

// text notes the content of the file that a text names, if it names one: a
// provider reads such a file by itself, from the root module on. A name that
// is no file of the checkout is just a text.
func (r *settingsReader) text(text string) {
	if text == "" || path.IsAbs(text) || len(text) > 4096 || strings.ContainsRune(text, 0) {
		return
	}
	name := path.Join(filepath.ToSlash(r.side.Root), text)
	if info, err := os.Lstat(filepath.Join(r.side.Checkout, filepath.FromSlash(name))); err == nil && !info.IsDir() && filepath.IsLocal(filepath.FromSlash(name)) {
		r.file(name)
	}
}

// maxSettingsFile is the size up to which a file is read for its content.
const maxSettingsFile = 4 << 20

// read returns the content of a file of the checkout. A commit chooses what is
// under the name: reading a pipe may never end, and a device has no end. So
// only a regular file of a reasonable size is read, and a link only if it
// stays in the checkout.
func (r *settingsReader) read(name string) ([]byte, error) {
	root, err := os.OpenRoot(r.side.Checkout)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Stat(filepath.FromSlash(name))
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxSettingsFile {
		return nil, errors.New("not a regular file of a size that is read")
	}
	return root.ReadFile(filepath.FromSlash(name))
}

func (r *settingsReader) ref(path string, ref Ref) {
	module := r.module(path)
	if module == nil {
		return
	}
	name := ""
	if len(ref.Path) > 0 {
		name = ref.Path[0]
	}
	switch ref.Root {
	case "path":
		// The directory of the module, which can differ. In the path of a file
		// that is read it is known (Symbol.Files), and elsewhere not
		// (Symbol.Place).
		r.told[at(path, "path")] = module.Dir
	case "each", "count", "terraform", "tofu":
		// What stands for each and count is read where they come from, and
		// the others are the same for both sides.
	case "local":
		r.add(path, "local."+name, module.Symbols["local."+name])
	case "var":
		r.add(path, "var."+name, module.Symbols["var."+name])
		if path == "" {
			r.value(name)
		} else {
			r.argument(path, name)
		}
	case "module":
		r.outputs(path, module, name, ref.Path)
	case "data", "ephemeral":
		r.all = false
	default:
		if module.Symbols[ref.Root+"."+name] != nil { // a resource, and not the variable of a loop
			r.all = false
		}
	}
}

// argument notes what a module call gives a variable of the module at path.
// Without an argument the variable has its default, which its own block says.
func (r *settingsReader) argument(path, variable string) {
	i := strings.LastIndex("."+path, ".module.")
	parent, name := strings.TrimSuffix(path[:max(0, i-1)], "."), path[i:]
	above := r.module(parent)
	if above == nil {
		return
	}
	call := above.Symbols[name]
	if call == nil {
		r.all = false
		return
	}
	arg := call.Args[variable]
	if arg == nil {
		return
	}
	r.add(parent, name+" "+variable, arg)
	if slices.ContainsFunc(arg.Refs, func(ref Ref) bool { return ref.Root == "each" || ref.Root == "count" }) {
		r.add(parent, name, call)
	}
}

// outputs notes the output of a called module that a reference names, or all
// of them where it does not say which, and the call: how many instances there
// are is a value, too, and its source says which module it is.
func (r *settingsReader) outputs(path string, module *Module, name string, ref []string) {
	inside := strings.TrimPrefix(path+".module."+name, ".")
	child := r.module(inside)
	if child == nil || module.Symbols["module."+name] == nil {
		r.all = false
		return
	}
	r.add(path, "module."+name, module.Symbols["module."+name])
	rest := ref[1:]
	if isIndex(rest) {
		rest = rest[1:]
	}
	if len(rest) > 0 {
		r.add(inside, "output."+rest[0], child.Symbols["output."+rest[0]])
		return
	}
	for key, sym := range child.Symbols {
		if strings.HasPrefix(key, "output.") {
			r.add(inside, key, sym)
		}
	}
}

// value notes the value that the files of values give a variable of the root
// module: those that the engine reads by itself, in its order, and then those
// that it is told to read. The last one counts. A file that cannot be parsed
// counts as a whole.
func (r *settingsReader) value(variable string) {
	entries, err := os.ReadDir(filepath.Join(r.side.Checkout, r.side.Root))
	if err != nil || r.side.UnreadVars || slices.Contains(r.side.GivenVars, variable) {
		r.all = false
	}
	files, auto := []string{}, []string{}
	for _, e := range entries { // by name
		switch name := e.Name(); {
		case name == "terraform.tfvars", name == "terraform.tfvars.json":
			files = append(files, name)
		case strings.HasSuffix(name, ".auto.tfvars"), strings.HasSuffix(name, ".auto.tfvars.json"):
			auto = append(auto, name)
		}
	}
	key := at("", "value "+variable)
	for _, file := range slices.Concat(files, auto, r.side.VarFiles) {
		name := path.Join(filepath.ToSlash(r.side.Root), filepath.ToSlash(file))
		content, err := r.read(name)
		if err != nil || path.IsAbs(filepath.ToSlash(file)) || filepath.IsAbs(file) {
			r.all = false
			continue
		}
		digest, texts, has, parsed := valueIn(content, file, variable)
		switch {
		case !parsed:
			r.file(name)
		case has:
			r.told[key] = digest
			for _, text := range texts {
				r.text(text)
			}
		}
	}
}

// valueIn returns a digest of the value that a file of values has for a
// variable, and every text in the value, in a list or an object as well.
func valueIn(content []byte, file, variable string) (digest string, texts []string, has, parsed bool) {
	if strings.HasSuffix(file, ".json") {
		var values map[string]json.RawMessage
		if json.Unmarshal(content, &values) != nil {
			return "", nil, false, false
		}
		raw, has := values[variable]
		var value any
		if has && json.Unmarshal(raw, &value) != nil {
			return "", nil, false, false
		}
		return hash(string(raw)), textsIn(value, nil), has, true
	}
	parsedFile, diags := hclsyntax.ParseConfig(content, file, hcl.InitialPos)
	if diags.HasErrors() {
		return "", nil, false, false
	}
	attr := parsedFile.Body.(*hclsyntax.Body).Attributes[variable]
	if attr == nil {
		return "", nil, false, true
	}
	v, diags := attr.Expr.Value(nil)
	if diags.HasErrors() {
		return "", nil, false, false // no value that an engine takes
	}
	cty.Walk(v, func(_ cty.Path, part cty.Value) (bool, error) {
		if part.Type() == cty.String && part.IsKnown() && !part.IsNull() {
			texts = append(texts, part.AsString())
		}
		return true, nil
	})
	return hash(constant(attr.Expr, content)), texts, true, true
}

// textsIn adds the texts in a value from JSON.
func textsIn(value any, texts []string) []string {
	switch v := value.(type) {
	case string:
		texts = append(texts, v)
	case []any:
		for _, part := range v {
			texts = textsIn(part, texts)
		}
	case map[string]any:
		for _, part := range v {
			texts = textsIn(part, texts)
		}
	}
	return texts
}
