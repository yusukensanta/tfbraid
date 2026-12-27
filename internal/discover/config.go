// Package discover computes the footprint of a change: what it writes, and what
// its plan depended on. See DESIGN.md 13.1.
package discover

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"

	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/regular"
)

// Ref is a reference in an expression, such as local.tags or aws_vpc.main.id.
type Ref struct {
	Root string   // "var", "local", "module", "data", or a resource type
	Path []string // names and literal index tokens such as ["k"]; ends before anything computed
}

// Symbol is a definition in a module.
type Symbol struct {
	// Digest changes when the definition changes, but not with comments or
	// layout.
	Digest string
	Refs   []Ref
	// Files are the files and directories that the definition reads, relative
	// to the repository. An empty entry stands for a path that cannot be told
	// without evaluating the configuration.
	Files []string
	// Paths are the paths of the empty entries, for whoever can evaluate more.
	// Expr is the value of a local, of an argument, or of what Value is about.
	Paths []hclsyntax.Expression
	Expr  hclsyntax.Expression
	// Value has the part of a variable, an output, or a data source that its
	// value depends on: not a description or a check. Nil for every other definition. Source is
	// where a module call finds its module, if that is a constant.
	Value  *Symbol
	Source string
	// Type is, in the Value of a variable, its type. After are, in the Value of a
	// data source, the references to what it waits for (depends_on), which count
	// nowhere else in it.
	Type  hclsyntax.Expression
	After []Ref
	// Texts are the constant strings in it, any of which can be the path of a
	// file for whoever gets the value. Place reports a path.module, path.root,
	// or path.cwd that is not in the path of Files, and Unread the function of
	// a provider: what either comes to, the definition does not say.
	Texts         []string
	Place, Unread bool
	// Args are the arguments of a module call, which define the variables of
	// the called module. Refs and Digest then cover only count, for_each, and
	// the other arguments that concern the call itself.
	Args map[string]*Symbol
	// Providers is a digest of what chooses a provider here: the argument
	// "providers" of a module call, or "provider" of a resource, with what an
	// override file replaces. Empty without it. Passes is that map of a call: the name in the called module, and the
	// one here, each with its alias as in "stub.eu". Provider is the one that a
	// resource names, in the same form.
	Providers string
	Passes    map[string]string
	Provider  string
	// Attrs are the references of a resource block by the name of the argument
	// or nested block that holds them, for the question where one value comes
	// from. A dynamic block counts under the name of the block it makes.
	Attrs map[string][]Ref
	// Exprs are the arguments of a resource block, and the for_each of a module
	// call, by name. The last definition counts, as for the engines.
	Exprs map[string]hclsyntax.Expression
	// Veiled reports a variable or an output that is declared sensitive or
	// ephemeral, or may be.
	Veiled bool
	// Opaque names what makes an apply of a resource do things that no plan
	// shows: a provisioner, or an action that it triggers. Empty for a resource
	// without one and for every other definition.
	Opaque string
}

// Module is the content of one module directory.
type Module struct {
	Dir string // relative to the repository
	// Symbols are indexed by "local.x", "var.x", "output.x", "module.x",
	// "data.type.name", and "type.name" for a resource.
	Symbols map[string]*Symbol
	// Required has the source of each provider that the module names in
	// required_providers, by its local name, as it is written. Blocks has the
	// provider blocks, by local name and alias, and whether they have for_each.
	Required map[string]string
	Blocks   map[string]bool
	// Settings has what the provider blocks say, under the names of Blocks.
	Settings map[string]*Symbol
	// Other holds a digest for each other type of block, such as "moved".
	Other map[string]string
	// RemovedProvisioner reports a removed block with a provisioner, which runs
	// when the removed resource is destroyed.
	RemovedProvisioner bool
	// JSON reports files in JSON syntax, which are not analysed.
	// JSONProviders is what they say about the choice of providers.
	JSON          bool
	JSONProviders []string
	// jsonNames are the texts in those files that have an expression
	// (templates): a resource can be read there only by its type and name.
	jsonNames []string
	// Unsupported names a feature in use that tfbraid cannot work with.
	Unsupported string
}

// Config is the configuration by static module path: "" for the root module,
// "module.a.module.b" for a module called from module a.
type Config map[string]*Module

const manifestFile = ".terraform/modules/modules.json"

// Load reads the modules of an initialized root module in a private
// workspace. repo is the directory of the repository and root the root module
// directory within it. tofu selects the file name rules of OpenTofu.
func Load(repo, root string, tofu bool) (Config, error) {
	data, err := regular.ReadBelow(filepath.Join(repo, root), manifestFile)
	return load(repo, root, tofu, data, err)
}

// LoadWorkTree is Load for the directory of the user, who may keep .terraform
// elsewhere, behind a link.
func LoadWorkTree(repo, root string, tofu bool) (Config, error) {
	data, err := regular.ReadPath(filepath.Join(repo, root, filepath.FromSlash(manifestFile)))
	return load(repo, root, tofu, data, err)
}

func load(repo, root string, tofu bool, data []byte, err error) (Config, error) {
	var manifest struct{ Modules []struct{ Key, Dir string } }
	switch {
	case errors.Is(err, os.ErrNotExist): // no module calls
		manifest.Modules = append(manifest.Modules, struct{ Key, Dir string }{"", "."})
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, &manifest); err != nil {
			return nil, fmt.Errorf("decode modules.json: %w", err)
		}
	}
	cfg := Config{}
	for _, entry := range manifest.Modules {
		static := ""
		if entry.Key != "" {
			static = "module." + strings.ReplaceAll(entry.Key, ".", ".module.")
		}
		dir := path.Join(filepath.ToSlash(root), filepath.ToSlash(entry.Dir))
		m, err := loadModule(filepath.Join(repo, filepath.FromSlash(dir)), dir, filepath.ToSlash(root), tofu)
		if err != nil {
			return nil, err
		}
		cfg[static] = m
	}
	return cfg, nil
}

// LoadFiles is Load for a root module that is not initialized: it follows the
// module calls with a source in the repository. all is false if there is a call
// that it cannot follow, whose module is then missing, or a file in JSON syntax.
func LoadFiles(repo, root string, tofu bool) (cfg Config, all bool, err error) {
	cfg, all = Config{}, true
	type found struct{ at, dir string }
	for open := []found{{"", filepath.ToSlash(root)}}; len(open) > 0; open = open[1:] {
		at, dir := open[0].at, open[0].dir
		m, err := loadModule(filepath.Join(repo, filepath.FromSlash(dir)), dir, filepath.ToSlash(root), tofu)
		if err != nil {
			return nil, false, err
		}
		cfg[at] = m
		all = all && !m.JSON
		for key, sym := range m.Symbols {
			if !strings.HasPrefix(key, "module.") {
				continue
			}
			inside := path.Join(dir, sym.Source)
			local := strings.HasPrefix(sym.Source, "./") || strings.HasPrefix(sym.Source, "../")
			if !local || !filepath.IsLocal(filepath.FromSlash(inside)) || strings.Count(at, "module.") > maxDepth {
				all = false
				continue
			}
			open = append(open, found{strings.TrimPrefix(at+"."+key, "."), inside})
		}
	}
	return cfg, all, nil
}

// maxDepth is how deep LoadFiles follows module calls. The engines refuse a
// module that calls itself, and a commit need not have passed through one.
const maxDepth = 20

// Unsupported names a feature that the root module uses and tfbraid cannot work
// with, or returns "". It needs no initialized directory.
func Unsupported(repo, root string, tofu bool) (string, error) {
	dir := filepath.ToSlash(root)
	m, err := loadModule(filepath.Join(repo, root), dir, dir, tofu)
	if err != nil {
		return "", err
	}
	if m.Unsupported != "" || !m.JSON {
		return m.Unsupported, nil
	}
	return unsupportedInJSON(filepath.Join(repo, root), tofu)
}

// unsupportedInJSON looks for the same blocks in the files in JSON syntax,
// which are not analysed otherwise.
func unsupportedInJSON(abs string, tofu bool) (string, error) {
	names, err := moduleFiles(abs, tofu)
	if err != nil {
		return "", err
	}
	for _, name := range names {
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		src, err := regular.ReadPath(filepath.Join(abs, name))
		if err != nil {
			return "", err
		}
		file, diags := parseFile(src, name)
		if diags.HasErrors() {
			return "", diags
		}
		outer, _, diags := file.Body.PartialContent(terraformBlock)
		if diags.HasErrors() {
			return "", diags
		}
		for _, t := range outer.Blocks {
			inner, _, diags := t.Body.PartialContent(&hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{{Type: "cloud"}, {Type: "encryption"}}})
			if diags.HasErrors() {
				return "", diags
			}
			for _, b := range inner.Blocks {
				return unsupportedBlock[b.Type], nil
			}
		}
	}
	return "", nil
}

// unsupportedBlock has the blocks of a terraform block that tfbraid cannot
// work with. With cloud, plans and applies run on the other side, and the
// state cannot be moved into a private workspace (DESIGN.md 13.6). For
// encryption, it was not tested whether a merged state survives the round
// trip.
var unsupportedBlock = map[string]string{
	"cloud":      "HCP Terraform (a cloud block)",
	"encryption": "OpenTofu state encryption (an encryption block)",
}

func loadModule(abs, dir, root string, tofu bool) (*Module, error) {
	names, err := moduleFiles(abs, tofu)
	if err != nil {
		return nil, err
	}
	m := &Module{Dir: dir, Symbols: map[string]*Symbol{}, Other: map[string]string{}, Required: map[string]string{}, Blocks: map[string]bool{}, Settings: map[string]*Symbol{}}
	l := newLoader(m, root)
	for _, name := range names {
		if strings.HasSuffix(name, ".json") {
			m.JSON = true
		}
		src, err := regular.ReadPath(filepath.Join(abs, name))
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(name, ".json") {
			m.jsonNames = append(m.jsonNames, templates(src)...)
			if file, diags := parseFile(src, name); diags.HasErrors() {
				m.JSONProviders = append(m.JSONProviders, string(src))
			} else {
				m.JSONProviders = append(m.JSONProviders, jsonProviders(file, src)...)
			}
			continue
		}
		file, diags := hclsyntax.ParseConfig(src, path.Join(dir, name), hcl.InitialPos)
		if diags.HasErrors() {
			return nil, diags
		}
		l.src = src
		for _, b := range file.Body.(*hclsyntax.Body).Blocks {
			l.block(b)
		}
	}
	return m, nil
}

// moduleFiles returns the names of the configuration files in a module
// directory that the engine reads, in the order in which it reads them: the
// override files come last, and what they say replaces what stands before.
func moduleFiles(abs string, tofu bool) ([]string, error) {
	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name()] = !e.IsDir()
	}
	var read []string
	for _, name := range slices.Sorted(maps.Keys(names)) {
		stem, ext := configFile(name)
		rest, isTF := strings.CutPrefix(ext, ".tf") // "" or ".json"
		switch {
		case !names[name], ext == "", !isTF && !tofu:
		case isTF && tofu && names[stem+".tofu"+rest]:
			// OpenTofu prefers the .tofu file of the same name and syntax:
			// a.tofu over a.tf, and a.tofu.json over a.tf.json.
		default:
			read = append(read, name)
		}
	}
	slices.SortStableFunc(read, func(a, b string) int {
		return cmp.Compare(btoi(isOverride(a)), btoi(isOverride(b)))
	})
	return read, nil
}

// isOverride reports whether a configuration file is an override file.
func isOverride(name string) bool {
	stem, _ := configFile(name)
	return stem == "override" || strings.HasSuffix(stem, "_override")
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// configFile splits the name of a file in a module directory as the engines
// do: into what stands before the extension, and the extension, which is .tf,
// .tf.json, .tofu, or .tofu.json. The extension is empty for a file that no
// engine reads as configuration, and for one that they skip as the file of an
// editor: a name that starts with a dot, ends with a tilde, or starts and ends
// with a number sign.
func configFile(name string) (stem, ext string) {
	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, "~") || strings.HasPrefix(name, "#") && strings.HasSuffix(name, "#") {
		return name, ""
	}
	for _, ext := range []string{".tf", ".tf.json", ".tofu", ".tofu.json"} {
		if stem, ok := strings.CutSuffix(name, ext); ok {
			return stem, ext
		}
	}
	return name, ""
}

// IsConfigFile reports whether an engine reads a file of this name in a module
// directory as configuration. Both engines count.
func IsConfigFile(name string) bool {
	_, ext := configFile(name)
	return ext != ""
}

// StateOverride returns the name of an override file in the module directory
// dir that says where the state is kept, or "". The engines read override.tf
// and every file whose name ends in _override.tf after the other files, and
// the .tf.json, .tofu, and .tofu.json forms of both, and a backend, cloud, or
// state_store block in one of them replaces the backend of the module. tfbraid
// gives a private workspace its backend by such a file (DESIGN.md 13.7), and
// a second one could take it away again: an override file that the engines
// read later wins, and under OpenTofu a .tofu file hides the .tf file of the
// same name.
//
// Every file with such a name counts, whichever engine runs and whether
// another file hides it: a doubtful case is refused. So does a terraform
// block whose content cannot be told.
func StateOverride(dir string) (file, block string, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", "", err
	}
	for _, e := range entries {
		stem, ext := configFile(e.Name())
		if e.IsDir() || ext == "" || stem != "override" && !strings.HasSuffix(stem, "_override") {
			continue
		}
		// Through a link, as the engines read it.
		src, err := regular.ReadPath(filepath.Join(dir, e.Name()))
		if err != nil {
			return "", "", err
		}
		parsed, diags := parseFile(src, e.Name())
		if diags.HasErrors() {
			return "", "", diags
		}
		outer, _, diags := parsed.Body.PartialContent(terraformBlock)
		if diags.HasErrors() {
			return e.Name(), "a terraform block that cannot be read", nil
		}
		for _, b := range outer.Blocks {
			inner, _, diags := b.Body.PartialContent(stateBlocks)
			switch {
			case diags.HasErrors():
				return e.Name(), "a terraform block whose content cannot be read", nil
			case len(inner.Blocks) > 0:
				// The type of the block is one of the three of the schema.
				return e.Name(), "a " + inner.Blocks[0].Type + " block", nil
			}
		}
	}
	return "", "", nil
}

type loader struct {
	m    *Module
	src  []byte
	root string // the root module, relative to the repository
}

func newLoader(m *Module, root string) loader {
	return loader{m: m, root: root}
}

// callArgs are the arguments of a module block that concern the call itself.
var callArgs = []string{"source", "version", "count", "for_each", "providers", "depends_on"}

func (l *loader) block(b *hclsyntax.Block) {
	label := func(i int) string {
		if i < len(b.Labels) {
			return b.Labels[i]
		}
		return ""
	}
	switch b.Type {
	case "locals":
		for name, attr := range b.Body.Attributes {
			sym := l.add("local."+name, attr.SrcRange)
			sym.collect(l, attr.Expr)
			sym.Expr = attr.Expr
		}
	case "variable":
		sym := l.add("var."+label(0), b.Range())
		sym.collect(l, b.Body)
		l.value(sym, b, "default", "type", "nullable")
		sym.Veiled = sym.Veiled || veiled(b)
	case "output":
		sym := l.add("output."+label(0), b.Range())
		sym.collect(l, b.Body)
		l.value(sym, b, "value")
		sym.Veiled = sym.Veiled || veiled(b)
	case "data":
		sym := l.add("data."+label(0)+"."+label(1), b.Range())
		sym.collect(l, b.Body)
		if sym.Value == nil {
			sym.Value = &Symbol{}
		}
		l.parts(sym.Value, b, "depends_on")
		if attr := b.Body.Attributes["depends_on"]; attr != nil {
			after := &Symbol{}
			after.collect(l, attr.Expr)
			sym.Value.After = append(sym.Value.After, after.Refs...)
		}
	case "resource":
		sym := l.add(label(0)+"."+label(1), b.Range())
		if sym.Attrs == nil {
			sym.Attrs, sym.Exprs = map[string][]Ref{}, map[string]hclsyntax.Expression{}
		}
		// under notes which references a name holds. A second definition of
		// the name, as in an override file, adds to the first.
		under := func(name string, node hclsyntax.Node) {
			from := len(sym.Refs)
			sym.collect(l, node)
			sym.Attrs[name] = append(sym.Attrs[name], sym.Refs[from:]...)
		}
		for name, attr := range b.Body.Attributes {
			sym.Exprs[name] = attr.Expr
			if name != "depends_on" { // orders execution only
				under(name, attr.Expr)
			}
			if name == "provider" {
				sym.Providers, sym.Provider = hash(sym.Providers, l.digest(attr.SrcRange)), providerRef(attr.Expr)
			}
		}
		for _, nested := range b.Body.Blocks {
			name := nested.Type
			if name == "dynamic" && len(nested.Labels) > 0 {
				name = nested.Labels[0]
			}
			under(name, nested)
			switch {
			case nested.Type == "provisioner":
				sym.Opaque = "a provisioner"
			case nested.Type == "lifecycle" && hasBlock(nested, "action_trigger") && sym.Opaque == "":
				sym.Opaque = "an action trigger"
			}
		}
	case "module":
		call := l.add("module."+label(0), b.DefRange())
		if call.Args == nil {
			call.Args, call.Exprs = map[string]*Symbol{}, map[string]hclsyntax.Expression{}
		}
		if attr := b.Body.Attributes["for_each"]; attr != nil {
			call.Exprs["for_each"] = attr.Expr
		}
		for _, name := range slices.Sorted(func(yield func(string) bool) {
			for name := range b.Body.Attributes {
				if !yield(name) {
					return
				}
			}
		}) {
			attr := b.Body.Attributes[name]
			if slices.Contains(callArgs, name) {
				call.Digest = hash(call.Digest, l.digest(attr.SrcRange))
				if name == "source" {
					call.Source = ""
					if v, diags := attr.Expr.Value(nil); !diags.HasErrors() && v.IsWhollyKnown() && !v.IsNull() && v.Type() == cty.String {
						call.Source = v.AsString()
					}
				}
				if name == "providers" {
					call.Providers = hash(call.Providers, l.digest(attr.SrcRange))
					// The engines leave an empty map of an override file out.
					if p := passes(attr.Expr); len(p) > 0 {
						call.Passes = p
					}
				}
				if name != "depends_on" {
					call.collect(l, attr.Expr)
				}
				continue
			}
			arg := &Symbol{Digest: l.digest(attr.SrcRange), Expr: attr.Expr}
			arg.collect(l, attr.Expr)
			// An override file replaces the argument, and only as long as it is
			// there: another change can take it away. So both count.
			if before := call.Args[name]; before != nil {
				arg.Digest = hash(before.Digest, arg.Digest)
				arg.Refs, arg.Files = append(before.Refs, arg.Refs...), append(before.Files, arg.Files...)
				arg.Texts, arg.Place, arg.Unread = append(before.Texts, arg.Texts...), before.Place || arg.Place, before.Unread || arg.Unread
				arg.Paths = append(before.Paths, arg.Paths...)
			}
			call.Args[name] = arg
		}
	default:
		if b.Type == "terraform" {
			for _, nested := range b.Body.Blocks {
				if why := unsupportedBlock[nested.Type]; why != "" {
					l.m.Unsupported = why
				}
				if nested.Type == "required_providers" {
					requiredProviders(nested, l.m.Required)
				}
			}
		}
		if b.Type == "provider" {
			ref := label(0)
			if attr := b.Body.Attributes["alias"]; attr != nil {
				if v, diags := attr.Expr.Value(nil); !diags.HasErrors() && v.IsWhollyKnown() && !v.IsNull() && v.Type() == cty.String {
					ref += "." + v.AsString()
				}
			}
			l.m.Blocks[ref] = l.m.Blocks[ref] || b.Body.Attributes["for_each"] != nil
			l.settings(ref, b)
		}
		if b.Type == "removed" && hasBlock(b, "provisioner") {
			l.m.RemovedProvisioner = true
		}
		l.m.Other[b.Type] = hash(l.m.Other[b.Type], l.digest(b.Range()))
	}
}

// veiled reports whether a variable or an output is declared sensitive or
// ephemeral with anything but false.
func veiled(b *hclsyntax.Block) bool {
	for _, name := range []string{"sensitive", "ephemeral"} {
		if attr := b.Body.Attributes[name]; attr != nil {
			if v, diags := attr.Expr.Value(nil); diags.HasErrors() || v != cty.False {
				return true
			}
		}
	}
	return false
}

func hasBlock(b *hclsyntax.Block, typ string) bool {
	return slices.ContainsFunc(b.Body.Blocks, func(nested *hclsyntax.Block) bool { return nested.Type == typ })
}

// add returns the symbol with the given key. A second definition, as in an
// override file, is combined with the first.
func (l *loader) add(key string, r hcl.Range) *Symbol {
	sym := l.m.Symbols[key]
	if sym == nil {
		sym = &Symbol{}
		l.m.Symbols[key] = sym
	}
	sym.Digest = hash(sym.Digest, l.digest(r))
	return sym
}

// value notes in a symbol the arguments of its block that say what its value is.
func (l *loader) value(sym *Symbol, b *hclsyntax.Block, names ...string) {
	if sym.Value == nil {
		sym.Value = &Symbol{}
	}
	for _, name := range names {
		attr := b.Body.Attributes[name]
		if attr == nil {
			continue
		}
		sym.Value.Digest = hash(sym.Value.Digest, l.digest(attr.SrcRange))
		if name == "type" { // written like a value, and none
			sym.Value.Type = attr.Expr
		} else {
			sym.Value.collect(l, attr.Expr)
		}
		if name == names[0] {
			sym.Value.Expr = attr.Expr
		}
	}
}

func hash(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// digest hashes the tokens in a range, without comments and line breaks.
func (l *loader) digest(r hcl.Range) string {
	tokens, _ := hclsyntax.LexConfig(l.src[r.Start.Byte:r.End.Byte], "", hcl.InitialPos)
	var parts []string
	for _, t := range tokens {
		if t.Type != hclsyntax.TokenComment && t.Type != hclsyntax.TokenNewline {
			parts = append(parts, string(t.Bytes))
		}
	}
	return hash(parts...)
}

// fileFuncs are the functions that read the path in their first argument.
var fileFuncs = []string{
	"file", "filebase64", "filebase64sha256", "filebase64sha512", "filemd5", "filesha1", "filesha256",
	"filesha512", "fileexists", "fileset", "templatefile",
}

// collect adds the references and file reads in node. It also finds names that
// only look like references, such as the variable of a for expression. They are
// harmless: nothing in the configuration has such a name, or else the claim is
// merely wider than needed.
func (s *Symbol) collect(l *loader, node hclsyntax.Node) {
	var read []hcl.Range // the paths of Files
	hclsyntax.VisitAll(node, func(n hclsyntax.Node) hcl.Diagnostics {
		switch e := n.(type) {
		case *hclsyntax.ScopeTraversalExpr:
			s.Refs = append(s.Refs, toRef(e.Traversal))
			if e.Traversal.RootName() == "path" && !slices.ContainsFunc(read, func(r hcl.Range) bool { return r.ContainsPos(e.SrcRange.Start) }) {
				s.Place = true
			}
		case *hclsyntax.FunctionCallExpr:
			if slices.Contains(fileFuncs, strings.TrimPrefix(e.Name, "core::")) && len(e.Args) > 0 {
				name := l.filePath(e.Args[0])
				s.Files, read = append(s.Files, name), append(read, e.Args[0].Range())
				if name == "" {
					s.Paths = append(s.Paths, e.Args[0])
				}
			}
			s.Unread = s.Unread || strings.HasPrefix(e.Name, "provider::")
		case *hclsyntax.TemplateExpr:
			if e.IsStringLiteral() {
				if v, diags := e.Value(nil); !diags.HasErrors() {
					s.Texts = append(s.Texts, v.AsString())
				}
			}
		}
		return nil
	})
}

// toRef returns what a reference names. The engines read resource.TYPE.NAME as
// TYPE.NAME; the word in front is for a type that is called like something else.
func toRef(t hcl.Traversal) Ref {
	ref := Ref{Root: t.RootName()}
	if ref.Root == "resource" && len(t) > 1 {
		if typ, ok := t[1].(hcl.TraverseAttr); ok {
			ref.Root, t = typ.Name, t[1:]
		}
	}
	for _, step := range t[1:] {
		switch step := step.(type) {
		case hcl.TraverseAttr:
			ref.Path = append(ref.Path, step.Name)
		case hcl.TraverseIndex:
			switch step.Key.Type() {
			case cty.String:
				// As the engines write the key in an address: see InstanceKey.
				ref.Path = append(ref.Path, "["+footprint.InstanceKey(step.Key.AsString())+"]")
			case cty.Number:
				ref.Path = append(ref.Path, "["+step.Key.AsBigFloat().Text('f', -1)+"]")
			default:
				return ref
			}
		default:
			return ref
		}
	}
	return ref
}

// filePath evaluates a path that is built from literals and path.module,
// path.root, or path.cwd. It returns "" for any other path, for one outside the
// repository, and for one that is not the same file in every frame.
func (l *loader) filePath(expr hclsyntax.Expression) string {
	names := map[string]bool{}
	for _, f := range frames {
		value, diags := expr.Value(&hcl.EvalContext{Variables: map[string]cty.Value{"path": f.directories(l.m.Dir, l.root)}})
		if diags.HasErrors() || !value.IsKnown() || value.IsNull() || value.Type() != cty.String {
			return ""
		}
		p := value.AsString()
		if !path.IsAbs(p) {
			p = path.Join(f.repo, l.root, p)
		}
		rel, _ := strings.CutPrefix(path.Clean(p), f.repo+"/")
		if names[rel] = true; path.IsAbs(rel) || len(names) > 1 {
			return ""
		}
	}
	return slices.Collect(maps.Keys(names))[0]
}
