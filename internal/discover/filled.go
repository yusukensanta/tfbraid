package discover

import (
	"slices"
	"strings"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// This file is about an argument that a configuration sets to nothing, as shared
// modules do with
//
//	name        = var.use_name_prefix ? null : var.name
//	name_prefix = var.use_name_prefix ? "${var.name}-" : null
//
// The plan of a new object then has a name that is not known, like one whose
// expression nobody can evaluate yet, and does not tell the two apart. What does is
// the rule that an engine holds a provider to: a value that is known and not null
// is planned as it is. So if everything that the expression reads is certain to be
// known, and the planned value is not, the expression came to null, or to
// something empty that the provider takes for it (DESIGN.md 13.5).

// filled reports whether the unknown value of an argument, in a write that makes a
// new object, can only come from the provider although the configuration has the
// argument.
func filled(cfg Config, final *tfjson.Plan, w Write, attribute string) bool {
	if w.Action != "create" && w.Action != "replace" || w.Change.Importing != nil || w.Previous != "" || w.Deposed != "" {
		return false
	}
	inst, rest, err := splitAddress(w.Address)
	if err != nil || len(rest) < 2 {
		return false
	}
	module := cfg[static(inst)]
	if module == nil || module.Symbols[rest[0]+"."+rest[1]] == nil {
		return false
	}
	exprs := module.Symbols[rest[0]+"."+rest[1]].Exprs
	k := certain{cfg: cfg, final: final, seen: map[string]bool{}}
	return exprs[attribute] != nil && k.expr(scope{inst, exprs["for_each"]}, exprs[attribute])
}

// certain answers whether the value of an expression is known for sure when the
// plan is made. It is a list of what is allowed, and everything else is a no: a
// wrong yes would take an unknown name for one that nobody else can have.
type certain struct {
	cfg   Config
	final *tfjson.Plan
	seen  map[string]bool // definitions that are being looked at, or were found certain
}

// scope is where an expression stands: a module instance, and the for_each that
// each.value comes from there, or nil.
type scope struct {
	inst []string
	each hclsyntax.Expression
}

// known are the functions whose result is known if the arguments are, and which
// read nothing else. Not here are, among others, timestamp, uuid, and bcrypt, whose
// result a plan does not know, the functions that read a file or a template, which
// can call these, sensitive, and every function of a provider.
var known = []string{
	"abs", "alltrue", "anytrue", "base64encode", "can", "ceil", "chomp", "chunklist", "coalesce", "coalescelist", "compact", "concat",
	"contains", "distinct", "element", "endswith", "flatten", "floor", "format", "formatlist", "index", "join", "jsonencode", "keys", "length",
	"lookup", "lower", "max", "md5", "merge", "min", "one", "range", "regex", "regexall", "replace", "reverse", "setintersection", "setsubtract",
	"setunion", "sha1", "sha256", "slice", "sort", "split", "startswith", "strcontains", "strrev", "substr", "sum", "title", "tobool", "tolist",
	"tomap", "tonumber", "toset", "tostring", "trim", "trimprefix", "trimspace", "trimsuffix", "try", "upper", "values", "zipmap",
}

func (k certain) expr(at scope, expr hclsyntax.Expression) bool {
	if expr == nil {
		return false
	}
	ok := true
	hclsyntax.VisitAll(expr, func(n hclsyntax.Node) hcl.Diagnostics {
		switch n := n.(type) {
		case *hclsyntax.LiteralValueExpr, *hclsyntax.TemplateExpr, *hclsyntax.TemplateWrapExpr, *hclsyntax.ScopeTraversalExpr,
			*hclsyntax.ParenthesesExpr, *hclsyntax.ConditionalExpr, *hclsyntax.BinaryOpExpr, *hclsyntax.UnaryOpExpr,
			*hclsyntax.TupleConsExpr, *hclsyntax.ObjectConsExpr, *hclsyntax.ObjectConsKeyExpr:
		case *hclsyntax.ForExpr, hclsyntax.ChildScope:
			// A loop is known if all that it reads is: what it goes over, its
			// condition, and its result. Its own variables are parts of the
			// first, and Variables leaves them out, whatever else has their name.
		case *hclsyntax.FunctionCallExpr:
			ok = ok && slices.Contains(known, strings.TrimPrefix(n.Name, "core::"))
		default: // a splat, an index that is computed, or what came later
			ok = false
		}
		return nil
	})
	for _, t := range expr.Variables() {
		ok = ok && k.ref(at, t)
	}
	return ok
}

// ref answers for one reference.
func (k certain) ref(at scope, t hcl.Traversal) bool {
	ref, path := toRef(t), static(at.inst)
	module := k.cfg[path]
	// A step that is no name and no constant index ends a Ref early.
	if module == nil || module.JSON || t.RootName() != ref.Root || len(ref.Path) != len(t)-1 || len(ref.Path) == 0 {
		return false
	}
	name, rest := ref.Path[0], ref.Path[1:]
	switch ref.Root {
	case "path":
		return true
	case "count":
		return name == "index"
	case "terraform", "tofu":
		return name == "workspace"
	case "each":
		return name == "key" || name == "value" && k.expr(scope{inst: at.inst}, at.each)
	case "local":
		sym := module.Symbols["local."+name]
		return sym != nil && k.once(at.inst, "local."+name, func() bool { return k.expr(scope{inst: at.inst}, sym.Expr) })
	case "var":
		return k.variable(at.inst, module, name)
	case "module":
		return k.output(at.inst, module, name, rest)
	case "data", "ephemeral", "self", "resource":
		return false
	}
	return module.Symbols[ref.Root+"."+name] != nil && k.unchanged(at.inst, ref.Root+"."+name, rest)
}

// once answers for a definition in a module instance. One that goes in a circle is
// asked about while it is looked at, and no engine takes it.
func (k certain) once(inst []string, name string, answer func() bool) bool {
	at := strings.Join(inst, ".") + "\x00" + name
	if yes, asked := k.seen[at]; asked {
		return yes
	}
	k.seen[at] = false
	k.seen[at] = answer()
	return k.seen[at]
}

// variable answers for a variable. One of the root module is given from outside
// and known. A default is a constant, and so are those of optional() in its type.
func (k certain) variable(inst []string, module *Module, name string) bool {
	sym := module.Symbols["var."+name]
	if sym == nil || sym.Veiled || sym.Value == nil {
		return false
	}
	if len(inst) == 0 {
		return true
	}
	parent := inst[:len(inst)-1]
	call, _, _ := strings.Cut(inst[len(inst)-1], "[")
	above := k.cfg[static(parent)]
	if above == nil || above.JSON || above.Symbols[call] == nil {
		return false
	}
	arg := above.Symbols[call].Args[name]
	if arg == nil {
		return sym.Value.Expr != nil
	}
	return k.once(inst, "var."+name, func() bool {
		return k.expr(scope{parent, above.Symbols[call].Exprs["for_each"]}, arg.Expr)
	})
}

// output answers for an output of a called module, which the reference must name.
func (k certain) output(inst []string, module *Module, name string, path []string) bool {
	child := "module." + name
	if isIndex(path) {
		child, path = child+path[0], path[1:]
	}
	if module.Symbols["module."+name] == nil || len(path) == 0 || isIndex(path) {
		return false
	}
	inside := append(slices.Clone(inst), child)
	called := k.cfg[static(inside)]
	if called == nil || called.JSON {
		return false
	}
	sym := called.Symbols["output."+path[0]]
	return sym != nil && !sym.Veiled && sym.Value != nil &&
		k.once(inside, "output."+path[0], func() bool { return k.expr(scope{inst: inside}, sym.Value.Expr) })
}

// unchanged answers for an attribute of a resource: every instance that the
// reference can mean is in the plan, and the plan leaves it as it is, so that all
// of its values are known. A value that is marked sensitive is none to rely on.
func (k certain) unchanged(inst []string, resource string, path []string) bool {
	address := strings.TrimPrefix(strings.Join(inst, ".")+"."+resource, ".")
	if isIndex(path) {
		address, path = address+path[0], path[1:]
	}
	if len(path) == 0 || isIndex(path) {
		return false
	}
	found := false
	for _, rc := range managed(k.final) {
		if rc.Address != address && !strings.HasPrefix(rc.Address, address+"[") {
			continue
		}
		if a, err := action(rc); err != nil || a != "" || rc.DeposedKey != "" || rc.PreviousAddress != "" && rc.PreviousAddress != rc.Address {
			return false
		}
		marks, _ := rc.Change.AfterSensitive.(map[string]any)
		if marked := marks[path[0]]; rc.Change.AfterSensitive == true || marked != nil && marked != false {
			return false
		}
		found = true
	}
	return found
}
