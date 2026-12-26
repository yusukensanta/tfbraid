package discover

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	hcljson "github.com/hashicorp/hcl/v2/json"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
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
	// digest is of the content. The content itself can hold credentials, so
	// it is not kept, and nothing can print it.
	digest string
}

// UnreadableBackend is the error of a module directory that may say where the
// state is kept in a way that cannot be told from its files.
type UnreadableBackend struct{ File, Detail string }

func (u *UnreadableBackend) Error() string {
	return fmt.Sprintf("where the state is kept cannot be read from %q: %s", u.File, u.Detail)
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
// Values from the environment are not known here.
func Backends(repo, root string, tofu bool) ([]Backend, error) {
	dir := filepath.ToSlash(root)
	abs := filepath.Join(repo, root)
	names, err := moduleFiles(abs, tofu)
	if err != nil {
		return nil, err
	}
	r := &backendReader{repo: repo, abs: abs, dir: dir, tofu: tofu}
	var out []Backend
	for _, name := range names {
		src, err := os.ReadFile(filepath.Join(abs, name)) // through a link, as the engines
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
				digest, err := r.digest(name, src, b)
				if err != nil {
					return nil, err
				}
				out = append(out, Backend{Kind: b.Type, File: name, Line: b.DefRange.Start.Line, digest: digest})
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
	left := map[string]int{}
	for _, b := range have {
		left[b.digest]++
	}
	for _, b := range list {
		if left[b.digest]--; left[b.digest] < 0 {
			return b, true
		}
	}
	return Backend{}, false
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
	repo, abs, dir string
	tofu           bool
	module         *Module // loaded when an argument refers to something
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

func (r *backendReader) digest(file string, src []byte, b *hcl.Block) (string, error) {
	// uses collects what the arguments refer to.
	uses := &Symbol{}
	l := newLoader(&Module{Dir: r.dir}, r.dir)
	l.src = src
	c, err := body(&l, uses, file, b.Body)
	if err != nil {
		return "", err
	}
	behind, err := r.behind(file, uses)
	if err != nil {
		return "", err
	}
	text, err := json.Marshal([]any{b.Type, b.Labels, c, behind})
	if err != nil {
		return "", err
	}
	return hash(string(text)), nil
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
		c.Args[name] = nativeValue(l, uses, attr.Expr)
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
func nativeValue(l *loader, uses *Symbol, expr hclsyntax.Expression) string {
	if v, diags := expr.Value(nil); !diags.HasErrors() {
		if text, ok := literal(v); ok {
			return text
		}
	}
	uses.collect(l, expr)
	return "expression " + l.digest(expr.Range())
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
		if v.IsNull() || v.Type() != cty.String || !strings.Contains(v.AsString(), "${") && !strings.Contains(v.AsString(), "%{") {
			return true, nil
		}
		template = true
		parsed, diags := hclsyntax.ParseTemplate([]byte(v.AsString()), file, expr.Range().Start)
		if diags.HasErrors() {
			return false, unreadable(file, diags)
		}
		uses.collect(l, parsed)
		return true, nil
	})
	if template {
		text = "template " + text
	}
	return text, err
}

func literal(v cty.Value) (string, bool) {
	if v.ContainsMarked() || !v.IsWhollyKnown() {
		return "", false
	}
	text, err := ctyjson.Marshal(v, cty.DynamicPseudoType) // with its type
	return "value " + string(text), err == nil
}

// behind returns what decides the arguments that refer to something: by name,
// a digest of each definition, variable value, and file that they are made
// of, directly or through others. A block with written out arguments has
// none.
func (r *backendReader) behind(file string, uses *Symbol) (map[string]string, error) {
	out := map[string]string{}
	refs, files := slices.Clone(uses.Refs), slices.Clone(uses.Files)
	for len(refs) > 0 {
		ref := refs[0]
		refs = refs[1:]
		if ref.Root != "var" && ref.Root != "local" || len(ref.Path) == 0 {
			continue // path, terraform, or a name inside an expression
		}
		name := ref.Path[0]
		key := ref.Root + "." + name
		if _, seen := out[key]; seen {
			continue
		}
		if err := r.load(out); err != nil {
			return nil, err
		}
		out[key] = ""
		if sym := r.module.Symbols[key]; sym != nil {
			out[key] = sym.Digest
			refs, files = append(refs, sym.Refs...), append(files, sym.Files...)
		}
		if ref.Root == "var" {
			if err := r.given(name, out); err != nil {
				return nil, err
			}
		}
	}
	for _, name := range files {
		if name == "" {
			return nil, &UnreadableBackend{file, "it depends on a file whose path cannot be told without evaluating the configuration"}
		}
		data, err := os.ReadFile(filepath.Join(r.repo, filepath.FromSlash(name)))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			out["file "+name] = "none"
		case err != nil:
			return nil, &UnreadableBackend{file, "it depends on a path that cannot be read as a file"}
		default:
			out["file "+name] = hash(string(data))
		}
	}
	return out, nil
}

// load reads the definitions of the module, once. Those in JSON syntax are
// not analysed (Module.JSON): any of these files may then define what an
// argument is made of, so all of them count, as they are.
func (r *backendReader) load(out map[string]string) (err error) {
	if r.module == nil {
		if r.module, err = loadModule(r.abs, r.dir, r.dir, r.tofu); err != nil {
			return err
		}
	}
	if !r.module.JSON {
		return nil
	}
	names, err := moduleFiles(r.abs, r.tofu)
	if err != nil {
		return err
	}
	for _, name := range names {
		if strings.HasSuffix(name, ".json") {
			src, err := os.ReadFile(filepath.Join(r.abs, name))
			if err != nil {
				return err
			}
			out["json "+name] = hash(string(src))
		}
	}
	return nil
}

// given adds the values that the variable files which the engines read by
// themselves give to a variable.
func (r *backendReader) given(variable string, out map[string]string) error {
	entries, err := os.ReadDir(r.abs)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".json")
		if e.IsDir() || name != "terraform.tfvars" && !strings.HasSuffix(name, ".auto.tfvars") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(r.abs, e.Name()))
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
			out["value of "+variable+" in "+e.Name()] = hash(text)
		}
	}
	return nil
}
