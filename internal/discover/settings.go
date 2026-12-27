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
	// Workspace is the name of the workspace that it is used in, if it is known.
	Workspace string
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
	// Somewhere are the beginnings of the names of files, relative to the
	// repository, where one is read and it is not known which. An empty one
	// stands for any file.
	Somewhere []string

	// looks are the files that are asked for, whether or not they are there. A
	// name with a slash at the end stands for all below it. linked reports that
	// one of them is a link, or reached through one.
	looks  map[string]bool
	linked bool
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
	r := settingsReader{side: s, told: map[string]string{}, all: true, given: map[string]cty.Value{}, constants: map[constantKey]cty.Value{},
		looks: map[string]bool{}, passed: map[string]string{}}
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
	return Place{Told: r.told, All: r.all, Reads: slices.Compact(r.reads), Vague: r.vague, Unseen: r.unseen, Somewhere: r.somewhere,
		looks: r.looks, linked: r.linkedLook, config: s.Config}
}

// SettingsDiffer reports whether two sides are known to give a provider other
// settings, whether or not a resource uses it: the block of any provider, in a
// module that both have, or something that the block reads. What cannot be told
// does not count (DESIGN.md 13.1, "Another provider").
func SettingsDiffer(base, head Side, tofu bool) bool {
	return anyProvider(base, head, tofu, func(was, is Place) bool { return !maps.Equal(was.Told, is.Told) })
}

// ReadsSomewhere reports whether one of the files that changed can be one that
// the settings of a provider depend on, where nobody can tell here which file
// that is. A file of the configuration does not count, for what it says is
// compared, and neither does a text for people (.md).
func ReadsSomewhere(base, head Side, tofu bool, changed []string) bool {
	changed = slices.DeleteFunc(slices.Clone(changed), func(f string) bool { return IsConfigFile(path.Base(f)) || path.Ext(f) == ".md" })
	return len(changed) > 0 && anyProvider(base, head, tofu, func(was, is Place) bool {
		return slices.ContainsFunc(slices.Concat(was.Somewhere, is.Somewhere), func(begin string) bool {
			// A submodule changes under the name of its directory.
			return slices.ContainsFunc(changed, func(f string) bool { return strings.HasPrefix(f, begin) || strings.HasPrefix(begin, f+"/") })
		})
	})
}

// Touches reports whether a commit on top of this side that changes these files
// can change the settings of a provider: a file of the configuration or of
// values, or one that the settings read. Every module has to be known.
func (s Side) Touches(changed []string, tofu bool) bool {
	for _, f := range changed {
		name := path.Base(f)
		info, err := os.Lstat(filepath.Join(s.Checkout, filepath.FromSlash(f)))
		if IsConfigFile(name) || strings.HasSuffix(name, ".tfvars") || strings.HasSuffix(name, ".tfvars.json") ||
			name == ".gitattributes" || name == ".gitmodules" || err == nil && info.IsDir() || // a submodule
			slices.ContainsFunc(s.VarFiles, func(v string) bool { return path.Join(filepath.ToSlash(s.Root), filepath.ToSlash(v)) == f }) {
			return true
		}
	}
	return ReadsSomewhere(s, s, tofu, changed) || anyProvider(s, s, tofu, func(p, _ Place) bool {
		return slices.ContainsFunc(changed, func(f string) bool {
			if p.looks[f] || p.linked && path.Ext(f) != ".md" {
				return true
			}
			for i, c := range f {
				if c == '/' && p.looks[f[:i+1]] {
					return true
				}
			}
			return false
		})
	})
}

// InputCounts reports whether a file or directory from outside git, by its name
// in the repository, can change where a provider looks. It does not if every
// setting of every provider is told and none of them reads it. A value that is
// not told can come from a program, and nobody knows what that reads. Every
// module has to be known.
func (s Side) InputCounts(name string, tofu bool) bool {
	below := func(f string) bool { return strings.HasPrefix(f, name+"/") } // of a directory
	for _, m := range s.Config {
		if m.Dir == name || below(m.Dir) {
			return true
		}
	}
	return s.Touches([]string{name}, tofu) ||
		slices.ContainsFunc(s.VarFiles, func(v string) bool { return below(path.Join(filepath.ToSlash(s.Root), filepath.ToSlash(v))) }) ||
		anyProvider(s, s, tofu, func(p, _ Place) bool {
			return !p.All || slices.ContainsFunc(slices.Collect(maps.Keys(p.looks)), below)
		})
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
	l.parts(sym, b, "alias", "version")
}

// parts adds what is in a block, without some of its arguments.
func (l *loader) parts(sym *Symbol, b *hclsyntax.Block, without ...string) {
	for _, name := range slices.Sorted(maps.Keys(b.Body.Attributes)) {
		if attr := b.Body.Attributes[name]; !slices.Contains(without, name) {
			sym.Digest = hash(sym.Digest, l.digest(attr.SrcRange))
			sym.collect(l, attr.Expr)
		}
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
	// constants what constant did, by the frame that is evaluated in.
	given     map[string]cty.Value
	constants map[constantKey]cty.Value
	frame     int
	// The others are as in Place.
	reads, somewhere          []string
	vague, unseen, linkedLook bool
	looks                     map[string]bool
	// passed is told for the time that after follows what is waited for.
	passed map[string]string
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
		switch t := r.target(module, expr); t.how {
		case outside: // like the environment, it is in no configuration
			r.all = false
		case inside:
			r.file(t.name)
		case below:
			r.all, r.unseen = false, true
			r.below(t.name)
		}
	}
	for _, text := range sym.Texts {
		r.text(text)
	}
	for _, ref := range sym.Refs {
		r.ref(module, ref)
	}
	for _, ref := range sym.After {
		r.after(module, ref)
	}
}

// after notes the resources that a data source waits for. It can find something
// else once they are written, but what they and the modules around them say is no
// setting.
func (r *settingsReader) after(module string, ref Ref) {
	was := *r
	r.told = r.passed // one for all of them, so that each is followed once
	r.ref(module, ref)
	was.reads, was.vague = r.reads, r.vague
	*r = was
}

// below notes the beginning of the paths of which one is read.
func (r *settingsReader) below(name string) {
	if name = strings.TrimPrefix(name, "./"); name != "" && (r.linked(name) || r.linkedBelow(name)) {
		name = ""
	}
	r.somewhere = append(r.somewhere, name)
}

// file notes the content of a file. One that is not there or cannot be read here
// (read) is not told. Of a directory, what is in it counts.
func (r *settingsReader) file(name string) {
	r.looks[name], r.looks[name+"/"] = true, true
	r.linkedLook = r.linkedLook || r.linked(name)
	if info, err := os.Stat(filepath.Join(r.side.Checkout, filepath.FromSlash(name))); err == nil && info.IsDir() {
		r.below(name + "/")
	}
	content, err := r.read(name)
	if err != nil {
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
	r.looks[name] = true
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

// valueIn returns a digest of the value that a file of values has for a
// variable, the value itself, which from JSON it does for a text only, and every
// text in it, in a list or an object as well.
func valueIn(content []byte, file, variable string) (digest string, given cty.Value, texts []string, has, parsed bool) {
	if strings.HasSuffix(file, ".json") {
		var values map[string]json.RawMessage
		if json.Unmarshal(content, &values) != nil {
			return "", cty.DynamicVal, nil, false, false
		}
		raw, has := values[variable]
		given = cty.DynamicVal
		var value any
		if has && json.Unmarshal(raw, &value) != nil {
			return "", cty.DynamicVal, nil, false, false
		}
		if text, ok := value.(string); ok {
			given = cty.StringVal(text)
		}
		return hash(string(raw)), given, textsIn(value, nil), has, true
	}
	parsedFile, diags := hclsyntax.ParseConfig(content, file, hcl.InitialPos)
	if diags.HasErrors() {
		return "", cty.DynamicVal, nil, false, false
	}
	attr := parsedFile.Body.(*hclsyntax.Body).Attributes[variable]
	if attr == nil {
		return "", cty.DynamicVal, nil, false, true
	}
	v, diags := attr.Expr.Value(nil)
	if diags.HasErrors() {
		return "", cty.DynamicVal, nil, false, false // no value that an engine takes
	}
	cty.Walk(v, func(_ cty.Path, part cty.Value) (bool, error) {
		if part.Type() == cty.String && part.IsKnown() && !part.IsNull() {
			texts = append(texts, part.AsString())
		}
		return true, nil
	})
	return hash(constant(attr.Expr, content)), v, texts, true, true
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
