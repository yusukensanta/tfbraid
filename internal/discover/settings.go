package discover

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/yusukensanta/tfbraid/internal/regular"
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
	place := s.Place(p, tofu)
	return place.Told, place.All
}

// A Place is what a configuration says about where a provider looks.
type Place struct {
	// Told and All are what Settings returns.
	Told map[string]string
	All  bool
	// Reads are the resources that the settings get values from, directly or
	// through other definitions and data sources, without keys. Vague reports
	// that there may be others, by way of a module that cannot be read. MayRead
	// answers for both.
	Reads []string
	Vague bool
	// Unseen reports something in the checkout that could not be read here, so
	// that two checkouts that tell the same can differ in it.
	Unseen bool
	// Somewhere reports that a file is read, and not which.
	Somewhere bool

	config Config
}

// MayRead reports whether the settings can get a value from a resource
// (ResourceOf): it is one of Reads, or, where these may not be all, some
// expression of its module names it.
func (p Place) MayRead(resource string) bool {
	if slices.Contains(p.Reads, resource) || !p.Vague {
		return slices.Contains(p.Reads, resource)
	}
	inst, rest, err := splitAddress(resource)
	return err != nil || len(rest) < 2 || p.config[static(inst)].names(rest[0], rest[1])
}

// NamedTwice reports whether a module on the way from a provider block to the
// resource at an address has two local names for the source of the provider. The
// engines warn of that and then take either: Terraform 1.17.3 read one object
// with its settings in one plan and without in the next.
func (cfg Config) NamedTwice(p Provider, address string, tofu bool) bool {
	inst, _, err := splitAddress(address)
	if err != nil {
		return true
	}
	for n := range len(inst) + 1 {
		at := static(inst[:n])
		if cfg[at] == nil || p.Module != "" && at != p.Module && !strings.HasPrefix(at, p.Module+".") {
			continue
		}
		names := 0
		for local := range cfg[at].Required {
			if cfg[at].source(local, tofu) == p.Source {
				names++
			}
		}
		if names > 1 {
			return true
		}
	}
	return false
}

// Place returns what the configuration says about the settings of a provider,
// and what it leaves open.
func (s Side) Place(p Provider, tofu bool) Place {
	r := settingsReader{side: s, told: map[string]string{}, all: true, given: map[string]fixed{}, constants: map[string]fixed{}}
	if module := r.module(p.Module); module != nil {
		var blocks []*Symbol
		for ref, sym := range module.Settings {
			if local, alias, _ := strings.Cut(ref, "."); alias == p.Alias && module.source(local, tofu) == p.Source {
				blocks = append(blocks, sym)
			}
		}
		switch {
		case len(blocks) > 1: // two local names for one source: which one counts, nothing says
			r.all, r.unseen = false, true
		case len(blocks) == 1 && blocks[0].Digest != "":
			r.add(p.Module, "provider", blocks[0])
		}
	}
	slices.Sort(r.reads)
	return Place{Told: r.told, All: r.all, Reads: slices.Compact(r.reads), Vague: r.vague, Unseen: r.unseen, Somewhere: r.somewhere, config: s.Config}
}

// SettingsDiffer reports whether two sides are known to give a provider other
// settings, whether or not a resource uses it: the block of any provider, in a
// module that both have, or something that the block reads. What cannot be told
// does not count (DESIGN.md 13.1, "Another provider").
func SettingsDiffer(base, head Side, tofu bool) bool {
	return anyProvider(base, head, tofu, func(was, is Place) bool { return !maps.Equal(was.Told, is.Told) })
}

// ReadsSomewhere reports whether the settings of a provider depend on a file of
// which nobody can tell here which it is. A change of any file can then be one of
// the settings.
func ReadsSomewhere(base, head Side, tofu bool) bool {
	return anyProvider(base, head, tofu, func(was, is Place) bool { return was.Somewhere || is.Somewhere })
}

func anyProvider(base, head Side, tofu bool, holds func(was, is Place) bool) bool {
	for path, module := range base.Config {
		after := head.Config[path]
		if after == nil {
			continue
		}
		for ref := range union(module.Settings, after.Settings) {
			local, alias, _ := strings.Cut(ref, ".")
			for _, source := range []string{module.source(local, tofu), after.source(local, tofu)} {
				p := Provider{Module: path, Source: source, Alias: alias}
				if holds(base.Place(p, tofu), head.Place(p, tofu)) {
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
	// given are the values of variables of the root module that value found, and
	// constants what constant did.
	given, constants         map[string]fixed
	reads                    []string
	vague, unseen, somewhere bool
}

// fixed is a constant, and how much text it is made of at most. Without a size,
// the value is not known.
type fixed struct {
	value cty.Value
	size  int
}

// module returns a module that can be read, or nil.
func (r *settingsReader) module(path string) *Module {
	m := r.side.Config[path]
	if m == nil || m.JSON {
		r.all, r.vague, r.unseen = false, true, true
		return nil
	}
	return m
}

// at is where a definition of the module at path stands.
func at(path, key string) string { return path + "\x00" + key }

// add notes a definition of a module, and what it reads.
func (r *settingsReader) add(module, key string, sym *Symbol) {
	if sym == nil {
		r.all, r.unseen = false, true
		return
	}
	if sym.Value != nil {
		sym = sym.Value
	}
	if _, seen := r.told[at(module, key)]; seen {
		return
	}
	r.told[at(module, key)] = sym.Digest
	if sym.Place || sym.Unread {
		r.all, r.unseen = false, true
	}
	for _, file := range sym.Files {
		if file != "" {
			r.file(file)
		}
	}
	for _, expr := range sym.Paths {
		name := r.path(module, expr)
		r.somewhere = r.somewhere || name == ""
		r.file(name)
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
		r.all, r.unseen = false, true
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
	f, err := regular.Followed(root, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxSettingsFile+1))
	if err == nil && len(data) > maxSettingsFile {
		return nil, errors.New("not a file of a size that is read")
	}
	return data, err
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
		// What it finds is in no configuration. What it is asked with is, and
		// counts like the rest.
		r.all = false
		if key := "data." + name + "." + second(ref.Path); module.Symbols[key] != nil {
			r.add(path, key, module.Symbols[key])
		}
	default:
		if module.Symbols[ref.Root+"."+name] != nil { // a resource, and not the variable of a loop
			r.all = false
			r.reads = append(r.reads, strings.TrimPrefix(path+"."+ref.Root+"."+name, "."))
		}
	}
}

func second(path []string) string {
	if len(path) < 2 {
		return ""
	}
	return path[1]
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
		r.all, r.unseen = false, true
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
		r.all, r.unseen = false, true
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
			r.all, r.unseen = false, true
			continue
		}
		digest, given, texts, has, parsed := valueIn(content, file, variable)
		switch {
		case !parsed:
			r.file(name)
		case has:
			r.told[key], r.given[variable] = digest, given
			for _, text := range texts {
				r.text(text)
			}
		}
	}
}

// maxConstant is from how much text a path is made at most: no system takes a
// longer one, and an expression that names another twice, which names a third one
// twice, must not grow without an end.
const maxConstant = 4096

// path evaluates the path of a file that a definition of the module at a path
// reads, with the locals, variables, and arguments that are constants. It is ""
// where that is not enough.
func (r *settingsReader) path(module string, expr hclsyntax.Expression) string {
	names, size := r.names(module, expr)
	if size == 0 {
		return ""
	}
	return pathIn(expr, names, path.Join(repoRoot, filepath.ToSlash(r.side.Root)))
}

// names returns the values of the names in an expression, and the text that it
// is made of. That is 0 if one of them is no constant here, if it is too much, or
// if the expression has a loop, whose work the text does not say.
func (r *settingsReader) names(at string, expr hclsyntax.Expression) (names map[string]cty.Value, size int) {
	module := r.side.Config[at]
	if module == nil || module.JSON || expr == nil {
		return nil, 0
	}
	loop := false
	hclsyntax.VisitAll(expr, func(n hclsyntax.Node) hcl.Diagnostics {
		_, is := n.(*hclsyntax.ForExpr)
		loop = loop || is
		return nil
	})
	if loop {
		return nil, 0
	}
	size = 1 + expr.Range().End.Byte - expr.Range().Start.Byte
	values := map[string]map[string]cty.Value{"local": {}, "var": {}}
	for _, t := range expr.Variables() { // each time that it is named
		ref := toRef(t)
		if ref.Root == "path" {
			continue
		}
		if len(ref.Path) == 0 || values[ref.Root] == nil {
			return nil, 0
		}
		c := r.constant(at, module, ref.Root, ref.Path[0])
		if size += c.size; c.size == 0 || size > maxConstant {
			return nil, 0
		}
		values[ref.Root][ref.Path[0]] = c.value
	}
	return map[string]cty.Value{
		"path":  newLoader(module, filepath.ToSlash(r.side.Root)).pathVars,
		"local": cty.ObjectVal(values["local"]), "var": cty.ObjectVal(values["var"]),
	}, size
}

// constant returns the value of a local or a variable of a module, if it is one.
// Each is evaluated once, and one that goes in a circle is none.
func (r *settingsReader) constant(module string, m *Module, root, name string) fixed {
	key := at(module, root+"."+name)
	c, done := r.constants[key]
	if !done {
		r.constants[key] = fixed{}
		c = r.evaluate(module, m, root, name)
		r.constants[key] = c
	}
	return c
}

func (r *settingsReader) evaluate(at string, module *Module, root, name string) fixed {
	sym := module.Symbols[root+"."+name]
	if sym == nil {
		return fixed{}
	}
	switch {
	case root == "var" && at == "":
		sym = sym.Value
		if r.value(name); r.side.UnreadVars || slices.Contains(r.side.GivenVars, name) {
			return fixed{}
		}
		if given, ok := r.given[name]; ok {
			return given
		}
		// The environment counts before a default and after every file.
		if text, set := os.LookupEnv("TF_VAR_" + name); set && sym.Typed {
			return fixed{} // the engine makes something else of the text
		} else if set {
			return fixed{cty.StringVal(text), 1 + len(text)}
		}
	case root == "var":
		sym = sym.Value
		i := strings.LastIndex("."+at, ".module.")
		parent, call := strings.TrimSuffix(at[:max(0, i-1)], "."), at[i:]
		above := r.side.Config[parent]
		if above == nil || above.Symbols[call] == nil {
			return fixed{}
		}
		if arg := above.Symbols[call].Args[name]; arg != nil {
			sym, at = arg, parent
		}
	}
	names, size := r.names(at, sym.Expr)
	if size == 0 {
		return fixed{}
	}
	v, diags := sym.Expr.Value(&hcl.EvalContext{Variables: names})
	if diags.HasErrors() || !v.IsWhollyKnown() {
		return fixed{}
	}
	return fixed{v, size}
}

// valueIn returns a digest of the value that a file of values has for a
// variable, the value itself, which from JSON it does for a text only, and every
// text in it, in a list or an object as well.
func valueIn(content []byte, file, variable string) (digest string, given fixed, texts []string, has, parsed bool) {
	if strings.HasSuffix(file, ".json") {
		var values map[string]json.RawMessage
		if json.Unmarshal(content, &values) != nil {
			return "", fixed{}, nil, false, false
		}
		raw, has := values[variable]
		var value any
		if has && json.Unmarshal(raw, &value) != nil {
			return "", fixed{}, nil, false, false
		}
		if text, ok := value.(string); ok {
			given = fixed{cty.StringVal(text), 1 + len(text)}
		}
		return hash(string(raw)), given, textsIn(value, nil), has, true
	}
	parsedFile, diags := hclsyntax.ParseConfig(content, file, hcl.InitialPos)
	if diags.HasErrors() {
		return "", fixed{}, nil, false, false
	}
	attr := parsedFile.Body.(*hclsyntax.Body).Attributes[variable]
	if attr == nil {
		return "", fixed{}, nil, false, true
	}
	v, diags := attr.Expr.Value(nil)
	if diags.HasErrors() {
		return "", fixed{}, nil, false, false // no value that an engine takes
	}
	cty.Walk(v, func(_ cty.Path, part cty.Value) (bool, error) {
		if part.Type() == cty.String && part.IsKnown() && !part.IsNull() {
			texts = append(texts, part.AsString())
		}
		return true, nil
	})
	return hash(constant(attr.Expr, content)), fixed{v, len(attr.Expr.Range().SliceBytes(content))}, texts, true, true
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
