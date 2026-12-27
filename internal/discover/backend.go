package discover

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	hcljson "github.com/hashicorp/hcl/v2/json"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/regular"
)

// The blocks that say where the state of a root module is kept.
var (
	terraformBlock = &hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{{Type: "terraform"}}}
	stateBlocks    = &hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{
		{Type: "backend", LabelNames: []string{"type"}}, {Type: "cloud"}, {Type: "state_store", LabelNames: []string{"type"}},
	}}
)

func parseFile(src []byte, name string) (*hcl.File, hcl.Diagnostics) {
	if strings.HasSuffix(name, ".json") {
		return hcljson.Parse(src, name)
	}
	return hclsyntax.ParseConfig(src, name, hcl.InitialPos)
}

// Backend is a block of a root module that says where the state is kept.
type Backend struct {
	Kind string // backend, cloud, or state_store
	File string // its name in the module directory
	Line int
	// Behind says what makes the block another one if the block itself is the
	// same (OtherBackend): a definition, a value, or a file that an argument
	// is made of, by name. BehindFile is where that stands, relative to the
	// repository.
	Behind, BehindFile string

	// block is a digest of what is written in the block. The content itself
	// can hold credentials, so it is not kept, and nothing can print it.
	block string
	// behind has what the arguments are made of beside, by name.
	behind map[string]source
}

// source is a definition, a value, or a file: where it stands, relative to
// the repository, and a digest of what it says.
type source struct {
	file, digest string
	// named says that the name of an argument leads to the file, and missing
	// that it is not there (backendfiles.go).
	named, missing bool
}

func (b Backend) same(o Backend) bool {
	return b.block == o.block && maps.EqualFunc(b.behind, o.behind, func(x, y source) bool { return x.digest == y.digest })
}

// UnreadableBackend is the error of a module directory that may say where the
// state is kept in a way that cannot be told from its files.
type UnreadableBackend struct{ File, Detail string }

func (u *UnreadableBackend) Error() string {
	return fmt.Sprintf("where the state is kept cannot be read from %q: %s", u.File, u.Detail)
}

// Brief is the text for a report.
func (u *UnreadableBackend) Brief() string {
	return "where the state is kept cannot be read from a file " + errtext.Named
}

// Backends returns the backend, cloud, and state_store blocks of the root
// module root in the directory repo, from the files that the engine reads.
// It needs no initialized directory.
//
// Two blocks are the same (OtherBackend) if their content is: formatting,
// comments, the order of the arguments, the file, and the place in it do not
// count. A value that is written out counts as the value, so a block in JSON
// syntax can be the same as one in native syntax. OpenTofu also takes
// arguments from variables, locals, and files. What such an argument is made
// of is then part of the content: the definitions behind it, the values that
// the variable files of the directory give, and the files that it reads.
// Values from the environment are not known here. Where it cannot be told
// what an argument is made of, the error is an UnreadableBackend.
//
// A file of the repository that an argument names, such as one with the
// settings of AWS, is part of the content, too, with both engines.
func Backends(repo, root string, tofu bool) ([]Backend, error) {
	return BackendsIn(repo, root, tofu, WorkTree{Repo: repo})
}

// BackendsIn is Backends for the files of a commit, in the directory repo, that
// the engine has in the work tree work.
func BackendsIn(repo, root string, tofu bool, work WorkTree) ([]Backend, error) {
	dir := filepath.ToSlash(root)
	abs := filepath.Join(repo, root)
	names, err := moduleFiles(abs, tofu)
	if err != nil {
		return nil, err
	}
	r := &backendReader{repo: repo, root: root, abs: abs, dir: dir, tofu: tofu, work: work}
	var out []Backend
	for _, name := range names {
		src, err := regular.ReadPath(filepath.Join(abs, name)) // through a link, as the engines
		if err != nil {
			return nil, err
		}
		file, diags := parseFile(src, name)
		if diags.HasErrors() {
			return nil, unreadable(name, diags)
		}
		outer, _, diags := file.Body.PartialContent(terraformBlock)
		if diags.HasErrors() {
			return nil, unreadable(name, diags)
		}
		for _, t := range outer.Blocks {
			inner, _, diags := t.Body.PartialContent(stateBlocks)
			if diags.HasErrors() {
				return nil, unreadable(name, diags)
			}
			for _, b := range inner.Blocks {
				read := Backend{Kind: b.Type, File: name, Line: b.DefRange.Start.Line}
				if err := r.read(&read, src, b); err != nil {
					return nil, err
				}
				out = append(out, read)
			}
		}
	}
	return out, nil
}

// OtherBackend compares the blocks of two root modules. If they are not the
// same, it returns one that only one of the two has: added says that it is
// one of to, and else it is one of from.
func OtherBackend(from, to []Backend) (b Backend, added, differ bool) {
	if b, ok := lacking(from, to); ok {
		return b, true, true
	}
	b, differ = lacking(to, from)
	return b, false, differ
}

// lacking returns the first block of list that have does not have as often.
func lacking(have, list []Backend) (Backend, bool) {
	left := slices.Clone(have)
	for _, b := range list {
		if i := slices.IndexFunc(left, b.same); i >= 0 {
			left = slices.Delete(left, i, i+1)
			continue
		}
		for _, o := range have {
			if o.block == b.block {
				b.Behind, b.BehindFile = differing(b.behind, o.behind)
				break
			}
		}
		return b, true
	}
	return Backend{}, false
}

// differing returns the first name, in order, under which two blocks are made
// of something else.
func differing(a, b map[string]source) (name, file string) {
	all := maps.Clone(b)
	maps.Copy(all, a)
	for _, name := range slices.Sorted(maps.Keys(all)) {
		if a[name].digest != b[name].digest {
			return name, all[name].file
		}
	}
	return "", ""
}

// unreadable has the summary of a diagnostic, which is a text of the parser,
// and not its detail, which can quote the file.
func unreadable(file string, diags hcl.Diagnostics) error {
	d := diags[0]
	if d.Subject == nil {
		return &UnreadableBackend{file, d.Summary}
	}
	return &UnreadableBackend{file, fmt.Sprintf("line %d: %s", d.Subject.Start.Line, d.Summary)}
}

// backendReader makes the digests of blocks.
type backendReader struct {
	repo, root, abs, dir string
	tofu                 bool
	work                 WorkTree
	defined              map[string]definition // read when an argument refers to something
}

// definition is a variable or a local of the module. unread says why it
// cannot be followed.
type definition struct {
	file, unread string
	src          []byte
	at           hcl.Range
	node         hclsyntax.Node
}

// content is the content of a block body in a form that two bodies share if
// they say the same.
type content struct {
	Args   map[string]string
	Blocks []nestedContent
}

type nestedContent struct {
	Type   string
	Labels []string
	Body   content
}

// read fills in the digests of a block.
func (r *backendReader) read(to *Backend, src []byte, b *hcl.Block) error {
	// uses collects what the arguments refer to.
	uses := &Symbol{}
	l := newLoader(&Module{Dir: r.dir}, r.dir)
	l.src = src
	c, err := body(&l, uses, to.File, b.Body)
	if err != nil {
		return err
	}
	text, err := json.Marshal([]any{b.Type, b.Labels, c})
	if err != nil {
		return err
	}
	to.block = hash(string(text))
	if to.behind, err = r.behind(to.File, uses); err != nil {
		return err
	}
	return r.addFiles(to, b.Body)
}

func body(l *loader, uses *Symbol, file string, b hcl.Body) (content, error) {
	c := content{Args: map[string]string{}}
	native, ok := b.(*hclsyntax.Body)
	if !ok {
		// In JSON, a nested block cannot be told from an argument without the
		// schema of the backend. It counts as an argument, so it is never the
		// same as a block in native syntax.
		attrs, diags := b.JustAttributes()
		if diags.HasErrors() {
			return c, unreadable(file, diags)
		}
		for name, attr := range attrs {
			value, err := jsonValue(l, uses, file, attr.Expr)
			if err != nil {
				return c, err
			}
			c.Args[name] = value
		}
		return c, nil
	}
	for name, attr := range native.Attributes {
		value, err := nativeValue(l, uses, file, attr.Expr)
		if err != nil {
			return c, err
		}
		c.Args[name] = value
	}
	for _, nested := range native.Blocks {
		inner, err := body(l, uses, file, nested.Body)
		if err != nil {
			return c, err
		}
		c.Blocks = append(c.Blocks, nestedContent{nested.Type, nested.Labels, inner})
	}
	// The order of blocks counts among those of one type only.
	slices.SortStableFunc(c.Blocks, func(a, b nestedContent) int { return strings.Compare(a.Type, b.Type) })
	return c, nil
}

// nativeValue returns the value of an expression that is written out, and
// else its tokens, with what it refers to added to uses.
func nativeValue(l *loader, uses *Symbol, file string, expr hclsyntax.Expression) (string, error) {
	if v, diags := expr.Value(nil); !diags.HasErrors() {
		if text, ok := literal(v); ok {
			return text, nil
		}
	}
	return "expression " + l.digest(expr.Range()), follow(l, uses, file, expr)
}

// follow adds what an expression refers to. A function that reads more than
// the file it is given, or that nobody here knows, is not followed: a template
// can read further files, and a function of a provider anything.
func follow(l *loader, uses *Symbol, file string, node hclsyntax.Node) error {
	uses.collect(l, node)
	diags := hclsyntax.VisitAll(node, func(n hclsyntax.Node) hcl.Diagnostics {
		if call, ok := n.(*hclsyntax.FunctionCallExpr); ok {
			name := strings.TrimPrefix(call.Name, "core::")
			if strings.Contains(name, "::") || name == "templatefile" || name == "templatestring" || name == "fileset" {
				return hcl.Diagnostics{{Severity: hcl.DiagError, Summary: "it depends on a function that is not followed here (a template, a set of files, or a function of a provider)", Subject: &call.NameRange}}
			}
		}
		return nil
	})
	if diags.HasErrors() {
		return unreadable(file, diags)
	}
	return nil
}

// jsonValue is nativeValue for JSON syntax. A string with a template in it is
// never the same as anything in native syntax: Terraform takes it as it is
// written, and OpenTofu evaluates it.
func jsonValue(l *loader, uses *Symbol, file string, expr hcl.Expression) (string, error) {
	v, diags := expr.Value(nil) // strings as they are written
	if diags.HasErrors() {
		return "", unreadable(file, diags)
	}
	text, ok := literal(v)
	if !ok {
		return "", &UnreadableBackend{file, "an argument has no value"}
	}
	template := false
	err := cty.Walk(v, func(_ cty.Path, v cty.Value) (bool, error) {
		if v.Type().IsObjectType() {
			// The name of an attribute can be a template, too.
			for name := range v.Type().AttributeTypes() {
				if isTemplate(name) {
					return false, &UnreadableBackend{file, "the name of a nested argument is a template"}
				}
			}
		}
		if v.IsNull() || v.Type() != cty.String || !isTemplate(v.AsString()) {
			return true, nil
		}
		template = true
		parsed, diags := hclsyntax.ParseTemplate([]byte(v.AsString()), file, expr.Range().Start)
		if diags.HasErrors() {
			return false, unreadable(file, diags)
		}
		return true, follow(l, uses, file, parsed)
	})
	if template {
		text = "template " + text
	}
	return text, err
}

func isTemplate(s string) bool { return strings.Contains(s, "${") || strings.Contains(s, "%{") }

func literal(v cty.Value) (string, bool) {
	if v.ContainsMarked() || !v.IsWhollyKnown() {
		return "", false
	}
	text, err := ctyjson.Marshal(v, cty.DynamicPseudoType) // with its type
	return "value " + string(text), err == nil
}

// behind returns what decides the arguments that refer to something: by name,
// each definition, variable value, and file that they are made of, directly
// or through others. A block with written out arguments has none.
func (r *backendReader) behind(file string, uses *Symbol) (map[string]source, error) {
	out := map[string]source{}
	for len(uses.Refs) > 0 {
		ref := uses.Refs[0]
		uses.Refs = uses.Refs[1:]
		if ref.Root != "var" && ref.Root != "local" || len(ref.Path) == 0 {
			continue // path, terraform, or a name inside an expression
		}
		key := ref.Root + "." + ref.Path[0]
		if _, seen := out[key]; seen {
			continue
		}
		if err := r.define(); err != nil {
			return nil, err
		}
		def, ok := r.defined[key]
		if !ok {
			return nil, &UnreadableBackend{file, "it depends on a variable or local that the module does not define"}
		}
		if def.unread != "" {
			return nil, &UnreadableBackend{def.file, def.unread}
		}
		l := newLoader(&Module{Dir: r.dir}, r.dir)
		l.src = def.src
		out[key] = source{file: path.Join(r.dir, def.file), digest: l.digest(def.at)}
		if err := follow(&l, uses, def.file, def.node); err != nil {
			return nil, err
		}
		if ref.Root == "var" {
			if err := r.given(ref.Path[0], out); err != nil {
				return nil, err
			}
		}
	}
	for _, name := range uses.Files {
		if name == "" {
			return nil, &UnreadableBackend{file, "it depends on a file whose path cannot be told without evaluating the configuration"}
		}
		data, err := regular.ReadPath(filepath.Join(r.repo, filepath.FromSlash(name)))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			out["file "+name] = source{file: name, digest: "none"}
		case err != nil:
			return nil, &UnreadableBackend{file, "it depends on a path that cannot be read as a file"}
		default:
			out["file "+name] = source{file: name, digest: hash(string(data))}
		}
	}
	return out, nil
}

// define reads the variables and locals of the module, once. What is defined
// in JSON syntax is known by name only. An override file replaces parts of a
// definition, by rules that are those of the engine. Neither can be followed.
func (r *backendReader) define() error {
	if r.defined != nil {
		return nil
	}
	names, err := moduleFiles(r.abs, r.tofu)
	if err != nil {
		return err
	}
	defined := map[string]definition{}
	add := func(key string, d definition) {
		switch old, twice := defined[key]; {
		case d.node == nil:
			d.unread = "it defines in JSON syntax what a backend argument is made of, which is not followed"
		case twice && old.unread != "":
			return
		case twice:
			d.unread = "it defines a second time, as an override file does, what a backend argument is made of"
		}
		defined[key] = d
	}
	schema := &hcl.BodySchema{Blocks: []hcl.BlockHeaderSchema{{Type: "locals"}, {Type: "variable", LabelNames: []string{"name"}}}}
	for _, name := range names {
		src, err := regular.ReadPath(filepath.Join(r.abs, name))
		if err != nil {
			return err
		}
		file, diags := parseFile(src, name)
		if diags.HasErrors() {
			return unreadable(name, diags)
		}
		content, _, diags := file.Body.PartialContent(schema)
		if diags.HasErrors() {
			return unreadable(name, diags)
		}
		for _, b := range content.Blocks {
			native, _ := b.Body.(*hclsyntax.Body)
			if b.Type == "variable" {
				d := definition{file: name, src: src}
				if native != nil {
					d.at, d.node = native.Range(), native
				}
				add("var."+b.Labels[0], d)
				continue
			}
			attrs, diags := b.Body.JustAttributes()
			if diags.HasErrors() {
				return unreadable(name, diags)
			}
			for local, attr := range attrs {
				d := definition{file: name, src: src}
				if native != nil {
					d.at, d.node = attr.Range, native.Attributes[local].Expr
				}
				add("local."+local, d)
			}
		}
	}
	r.defined = defined
	return nil
}

// given adds the values that the variable files which the engines read by
// themselves give to a variable.
func (r *backendReader) given(variable string, out map[string]source) error {
	entries, err := os.ReadDir(r.abs)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".json")
		if e.IsDir() || name != "terraform.tfvars" && !strings.HasSuffix(name, ".auto.tfvars") {
			continue
		}
		src, err := regular.ReadPath(filepath.Join(r.abs, e.Name()))
		if err != nil {
			return err
		}
		file, diags := parseFile(src, e.Name())
		if diags.HasErrors() {
			return unreadable(e.Name(), diags)
		}
		attrs, diags := file.Body.JustAttributes()
		if diags.HasErrors() {
			return unreadable(e.Name(), diags)
		}
		if attr, ok := attrs[variable]; ok {
			v, diags := attr.Expr.Value(nil)
			text, ok := literal(v)
			if diags.HasErrors() || !ok {
				return &UnreadableBackend{e.Name(), "a variable has a value that is not written out"}
			}
			// The file is part of the name: which one wins goes by it.
			out["value of var."+variable+" in "+e.Name()] = source{file: path.Join(r.dir, e.Name()), digest: hash(text)}
		}
	}
	return nil
}
