package discover

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/typeexpr"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/convert"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"
)

// This file is about the paths of the files that a provider block reads. A path
// is evaluated as far as the configuration says it, and everything else in it is
// an unknown value, so that its beginning is still known.

// maxConstant is how much text goes into a value and comes out of it at most: no
// system takes a longer path, and an expression that names another twice, which
// names a third one twice, must not grow without an end.
const maxConstant = 4096

// A target is what a path comes to.
type target struct {
	how  int
	name string // relative to the repository
}

const (
	nothing = iota // the path is null: no file is read
	outside        // it is not in the repository, whatever its name is
	inside         // name is the file
	below          // only the beginning is known: every path that begins with name
)

// A frame is what stands for the directories of a run. The real ones are not
// known, and the engines give path.module relative and path.cwd absolute. So a
// path is evaluated in two frames, and counts as known only if it is the same
// file in both: with basename(path.module) it is not, nor with lower(path.cwd).
type frame struct {
	repo, home string
	relative   bool // path.module and path.root are, as in the engines
}

var frames = [2]frame{
	{repo: "/tfbraid-repository", home: "/tfbraid-home"},
	{repo: "/another/Place", home: "/Users/another", relative: true},
}

// target evaluates the path of a file that a definition of the module at a path
// reads.
func (r *settingsReader) target(module string, expr hclsyntax.Expression) target {
	var in [len(frames)]target
	for i, f := range frames {
		r.frame = i
		in[i] = f.target(r.eval(module, expr), path.Join(f.repo, filepath.ToSlash(r.side.Root)))
	}
	if in[0] != in[1] {
		return target{how: below}
	}
	return in[0]
}

func (f frame) target(v cty.Value, cwd string) target {
	v, err := convert.Convert(v, cty.String)
	switch {
	case err != nil:
		return target{how: below}
	case v.IsNull():
		return target{how: nothing}
	case v.IsKnown():
		return f.resolve(v.AsString(), cwd, inside)
	}
	begin := strings.TrimRight(v.Range().StringPrefix(), ".") // what follows can make ".." of a dot
	if begin == "" {
		return target{how: below}
	}
	t := f.resolve(begin+"x", cwd, below) // the x keeps a slash at the end
	t.name = strings.TrimSuffix(t.name, "x")
	return t
}

func (f frame) resolve(p, cwd string, how int) target {
	if strings.HasPrefix(p, "~") || filepath.VolumeName(p) != "" { // the functions that read a file know ~
		return target{how: outside}
	}
	if !path.IsAbs(p) {
		p = path.Join(cwd, p)
	}
	if p = path.Clean(p); p == f.repo {
		return target{how, "."}
	}
	name, ok := strings.CutPrefix(p, f.repo+"/")
	if !ok {
		return target{how: outside}
	}
	return target{how, name}
}

// eval evaluates an expression of the module at a path. What is not known here is
// unknown in the result: the value of a resource, a function that is not in pure,
// an expression with a loop, whose work its text does not say, and what is too
// much.
func (r *settingsReader) eval(at string, expr hclsyntax.Expression) cty.Value {
	module := r.side.Config[at]
	if module == nil || module.JSON || expr == nil {
		return cty.DynamicVal
	}
	loop, functions := false, map[string]function.Function{}
	hclsyntax.VisitAll(expr, func(n hclsyntax.Node) hcl.Diagnostics {
		switch n := n.(type) {
		case *hclsyntax.ForExpr:
			loop = true
		case *hclsyntax.FunctionCallExpr:
			functions[n.Name] = r.function(strings.TrimPrefix(n.Name, "core::"))
		}
		return nil
	})
	size, roots := expr.Range().End.Byte-expr.Range().Start.Byte, map[string]map[string]cty.Value{}
	names := map[string]cty.Value{}
	for _, t := range expr.Variables() { // each time that it is named
		ref := toRef(t)
		if names[t.RootName()] = cty.DynamicVal; len(ref.Path) == 0 {
			continue
		}
		v := r.constant(at, module, ref.Root, ref.Path[0])
		if roots[ref.Root] == nil {
			roots[ref.Root] = map[string]cty.Value{}
		}
		roots[ref.Root][ref.Path[0]] = v
		size += weight(v)
	}
	if loop || size > maxConstant {
		return cty.DynamicVal
	}
	for _, root := range []string{"path", "local", "var", "terraform", "tofu"} {
		if roots[root] != nil {
			names[root] = cty.ObjectVal(roots[root])
		}
	}
	v, diags := expr.Value(&hcl.EvalContext{Variables: names, Functions: functions})
	if diags.HasErrors() || weight(v) > maxConstant {
		return cty.DynamicVal
	}
	return v
}

// weight is how much text is in a value, and how many parts it has.
func weight(v cty.Value) (n int) {
	cty.Walk(v, func(_ cty.Path, part cty.Value) (bool, error) {
		if n++; part.Type() == cty.String && part.IsKnown() && !part.IsNull() {
			n += len(part.AsString())
		}
		return true, nil
	})
	return n
}

// constant returns the value of a name in a module, as far as it is known. Each
// is evaluated once in a frame, and one that goes in a circle is not known.
func (r *settingsReader) constant(module string, m *Module, root, name string) cty.Value {
	key := constantKey{r.frame, at(module, root+"."+name)}
	v, done := r.constants[key]
	if !done {
		r.constants[key] = cty.DynamicVal
		v = r.evaluate(module, m, root, name)
		r.constants[key] = v
	}
	return v
}

type constantKey struct {
	frame int
	name  string
}

func (r *settingsReader) evaluate(at string, module *Module, root, name string) cty.Value {
	sym := module.Symbols[root+"."+name]
	switch {
	case root == "path":
		if dirs := frames[r.frame].directories(module.Dir, filepath.ToSlash(r.side.Root)); dirs.Type().HasAttribute(name) {
			return dirs.GetAttr(name)
		}
		return cty.DynamicVal
	case (root == "terraform" || root == "tofu") && name == "workspace" && r.side.Workspace != "":
		return cty.StringVal(r.side.Workspace)
	case root == "local" && sym != nil:
		return r.eval(at, sym.Expr)
	case root != "var" || sym == nil || sym.Value == nil:
		return cty.DynamicVal
	}
	v, given := r.handed(at, name, sym.Value)
	if initial := sym.Value.Expr; initial != nil {
		standard := r.eval(at, initial)
		if !given {
			v = standard
		} else if v.IsNull() && !standard.IsNull() {
			return cty.DynamicVal // with nullable = false it is the default
		}
	} else if !given {
		return cty.DynamicVal
	}
	return typed(v, sym.Value.Type)
}

// typed returns a value as a variable of a type has it.
func typed(v cty.Value, constraint hclsyntax.Expression) cty.Value {
	if constraint == nil {
		return v
	}
	typ, defaults, diags := typeexpr.TypeConstraintWithDefaults(constraint)
	if diags.HasErrors() {
		return cty.DynamicVal
	}
	if defaults != nil && !v.IsNull() {
		if !v.IsWhollyKnown() {
			return cty.DynamicVal
		}
		v = defaults.Apply(v)
	}
	v, err := convert.Convert(v, typ)
	if err != nil {
		return cty.DynamicVal
	}
	return v
}

// handed returns the value that a variable gets from outside of its module.
func (r *settingsReader) handed(at, name string, variable *Symbol) (v cty.Value, given bool) {
	if at != "" {
		i := strings.LastIndex("."+at, ".module.")
		parent, call := strings.TrimSuffix(at[:max(0, i-1)], "."), at[i:]
		above := r.side.Config[parent]
		if above == nil || above.Symbols[call] == nil {
			return cty.DynamicVal, true
		}
		if arg := above.Symbols[call].Args[name]; arg != nil {
			return r.eval(parent, arg.Expr), true
		}
		return cty.NilVal, false
	}
	if r.value(name); r.side.UnreadVars || slices.Contains(r.side.GivenVars, name) {
		return cty.DynamicVal, true
	}
	if v, given := r.given[name]; given {
		return v, true
	}
	// The environment counts before a default and after every file.
	text, set := os.LookupEnv("TF_VAR_" + name)
	if set && variable.Type != nil && hcl.ExprAsKeyword(variable.Type) != "string" {
		return cty.DynamicVal, true // the engine makes something else of the text
	}
	return cty.StringVal(text), set
}

// directories returns path.module of the module in dir, and the others.
func (f frame) directories(dir, root string) cty.Value {
	is := func(dir string) cty.Value {
		if rel, err := filepath.Rel(filepath.FromSlash(root), filepath.FromSlash(dir)); f.relative && err == nil {
			return cty.StringVal(filepath.ToSlash(rel))
		}
		return cty.StringVal(path.Join(f.repo, dir))
	}
	return cty.ObjectVal(map[string]cty.Value{"module": is(dir), "root": is(root), "cwd": cty.StringVal(path.Join(f.repo, root))})
}

// pure are functions that paths are made with, that read nothing, and that are
// the same in the engines. Any other one gives an unknown value.
var pure = map[string]function.Function{
	"format": plainFormat, "join": stdlib.JoinFunc, "lower": stdlib.LowerFunc,
	"trimprefix": stdlib.TrimPrefixFunc, "trimsuffix": stdlib.TrimSuffixFunc,
	"basename": onPath(path.Base), "dirname": onPath(path.Dir),
}

func onPath(do func(string) string) function.Function {
	return function.New(&function.Spec{
		Params: []function.Parameter{{Name: "path", Type: cty.String}},
		Type:   function.StaticReturnType(cty.String),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			return cty.StringVal(do(args[0].AsString())), nil
		},
	})
}

// plainFormat is format where each verb is a sign and a letter. A width makes a
// text of any length, and an index takes an argument many times.
var plainFormat = function.New(&function.Spec{
	Params: stdlib.FormatFunc.Params(), VarParam: stdlib.FormatFunc.VarParam(),
	Type: function.StaticReturnType(cty.String),
	Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		verbs := strings.Split(strings.ReplaceAll(args[0].AsString(), "%%", ""), "%")[1:]
		if slices.ContainsFunc(verbs, func(v string) bool { return v == "" || !strings.Contains("sdv", v[:1]) }) {
			return cty.UnknownVal(cty.String), nil
		}
		return stdlib.FormatFunc.Call(args)
	},
})

// notKnown takes the place of a function that is not evaluated.
var notKnown = function.New(&function.Spec{
	VarParam: &function.Parameter{Name: "any", Type: cty.DynamicPseudoType, AllowNull: true, AllowUnknown: true, AllowDynamicType: true},
	Type:     function.StaticReturnType(cty.DynamicPseudoType),
	Impl:     func([]cty.Value, cty.Type) (cty.Value, error) { return cty.DynamicVal, nil },
})

// function returns what stands for a function of the engines.
func (r *settingsReader) function(name string) function.Function {
	if name == "pathexpand" {
		return onPath(func(p string) string {
			if p == "~" || strings.HasPrefix(p, "~/") {
				return frames[r.frame].home + p[1:]
			}
			return p // one that begins with ~ is outside in any case
		})
	}
	if f, ok := pure[name]; ok {
		return bounded(f)
	}
	return notKnown
}

// bounded is a function that gives an unknown value where its arguments are too
// much. A few calls in each other could else make a text without an end.
func bounded(f function.Function) function.Function {
	open := func(p function.Parameter) function.Parameter {
		p.AllowUnknown, p.AllowDynamicType = true, true
		return p
	}
	spec := &function.Spec{Type: function.StaticReturnType(cty.DynamicPseudoType)}
	for _, p := range f.Params() {
		spec.Params = append(spec.Params, open(p))
	}
	if p := f.VarParam(); p != nil {
		all := open(*p)
		spec.VarParam = &all
	}
	spec.Impl = func(args []cty.Value, _ cty.Type) (cty.Value, error) {
		size := 0
		for _, a := range args {
			size += weight(a)
		}
		if size > maxConstant {
			return cty.DynamicVal, nil
		}
		return f.Call(args)
	}
	return function.New(spec)
}

// linked reports whether there is a link on the way to a name in the checkout, or
// under it: what is read is then a file of another name.
func (r *settingsReader) linked(name string) bool {
	for i := range len(name) + 1 {
		if i < len(name) && name[i] != '/' {
			continue
		}
		info, err := os.Lstat(filepath.Join(r.side.Checkout, filepath.FromSlash(name[:i])))
		if i > 0 && err == nil && info.Mode()&fs.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// linkedBelow reports whether one of the paths that begin with name is a link.
func (r *settingsReader) linkedBelow(name string) bool {
	found := false
	dir := name[:strings.LastIndex(name, "/")+1]
	err := filepath.WalkDir(filepath.Join(r.side.Checkout, filepath.FromSlash(dir)), func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(r.side.Checkout, p)
		rel = filepath.ToSlash(rel)
		switch {
		case e.Type()&fs.ModeSymlink != 0 && strings.HasPrefix(rel, name):
			found = true
			return fs.SkipAll
		case e.IsDir() && (e.Name() == ".terraform" || e.Name() == ".git" || // no file of a commit
			rel != "." && !strings.HasPrefix(rel, name) && !strings.HasPrefix(name, rel+"/")):
			return fs.SkipDir
		}
		return nil
	})
	return found || err != nil && !os.IsNotExist(err)
}
