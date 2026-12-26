package discover

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// This file is about the settings of a provider: where a provider looks for
// the objects of its resources. A state names a provider and none of its
// settings (DESIGN.md 13.7, "The settings of the provider").

// A Side is a configuration and the checkout that it was loaded from. Root is
// the root module in it.
type Side struct {
	Config         Config
	Checkout, Root string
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

// add notes a definition of the module at path, and what it reads.
func (r *settingsReader) add(path, key string, sym *Symbol) {
	if sym == nil {
		r.all = false
		return
	}
	at := path + "\x00" + key
	if _, seen := r.told[at]; seen {
		return
	}
	r.told[at] = sym.Digest
	for _, file := range sym.Files {
		r.file(file)
	}
	for _, ref := range sym.Refs {
		r.ref(path, ref)
	}
}

// file notes the content of a file. One that is not there, a directory, and a
// path that needs an evaluation are not told.
func (r *settingsReader) file(name string) {
	content, err := os.ReadFile(filepath.Join(r.side.Checkout, filepath.FromSlash(name)))
	if name == "" || err != nil {
		r.all = false
		return
	}
	r.told["\x00file "+name] = hash(string(content))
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
	case "each", "count", "path", "terraform", "tofu":
		// What stands for each and count is read where they come from, and
		// the others are the same for both sides.
	case "local":
		r.add(path, "local."+name, module.Symbols["local."+name])
	case "var":
		r.add(path, "var."+name, module.Symbols["var."+name])
		if path == "" {
			r.values()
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
// of them where it does not say which.
func (r *settingsReader) outputs(path string, module *Module, name string, ref []string) {
	at := strings.TrimPrefix(path+".module."+name, ".")
	child := r.module(at)
	if child == nil || module.Symbols["module."+name] == nil {
		r.all = false
		return
	}
	rest := ref[1:]
	if isIndex(rest) {
		rest = rest[1:]
	}
	if len(rest) > 0 {
		r.add(at, "output."+rest[0], child.Symbols["output."+rest[0]])
		return
	}
	for key, sym := range child.Symbols {
		if strings.HasPrefix(key, "output.") {
			r.add(at, key, sym)
		}
	}
}

// values notes the files that give the variables of the root module their
// values: every one that is there, also one that the engine reads only when it
// is told to.
func (r *settingsReader) values() {
	entries, err := os.ReadDir(filepath.Join(r.side.Checkout, r.side.Root))
	if err != nil {
		r.all = false
		return
	}
	for _, e := range entries {
		if name := strings.TrimSuffix(e.Name(), ".json"); strings.HasSuffix(name, ".tfvars") || strings.HasSuffix(name, ".tofuvars") {
			r.file(filepath.ToSlash(filepath.Join(r.side.Root, e.Name())))
		}
	}
}
