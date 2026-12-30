package tx

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// actionKinds returns the next actions that the schema of the report lists.
func actionKinds(t *testing.T) []string {
	t.Helper()
	text, err := os.ReadFile("../../docs/spec/report.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs struct {
			Finding struct {
				Properties struct {
					NextActions struct {
						Items struct {
							Properties struct {
								Action struct{ Enum []string }
							}
						}
					} `json:"next_actions"`
				}
			}
		} `json:"$defs"`
	}
	if err := json.Unmarshal(text, &schema); err != nil {
		t.Fatal(err)
	}
	kinds := schema.Defs.Finding.Properties.NextActions.Items.Properties.Action.Enum
	if len(kinds) == 0 {
		t.Fatal("the schema lists no next action")
	}
	return kinds
}

type untested bool

func (u untested) Untested() bool { return bool(u) }
func (untested) String() string   { return "an engine" }

// The findings that block and that a function makes by itself each say what
// to do next, with an action that the schema lists. UNSUPPORTED was the code
// that had none: nothing told a program that only a person goes on from it.
func TestBlockingFindingsOfConstructorsHaveNextActions(t *testing.T) {
	kinds := actionKinds(t)
	tx := registry.Tx{ID: "X", PRRef: "o/r#1"}
	var cut report.Report
	quarantined(&cut, tx, "Nothing was done.")
	findings := map[string][]report.Finding{
		"a feature that is not supported":       {unsupported{what: "something"}.finding()},
		"a file that is not supported":          {unsupported{what: "something", file: "a.tf", detail: "a block", fix: "Take it out."}.finding()},
		"an engine that was not tested":         {*untestedEngine(untested(true), false)},
		"a state of another version":            {unsupportedState("State format version 3 is not supported.")},
		"a state of another version, reconcile": notSupported(report.Report{}, "State format version 3 is not supported.").Findings,
		"a history with a gap":                  {historyGone("X")},
		"a dependent transaction":               {dependentTx("X", []dependent{{tx: registry.Tx{ID: "LATER"}}})},
		"writes that cannot be undone":          notReversible("X", []string{"t.a"}, []string{"t.b"}),
		"a head that is no commit":              {unnamedCommit()},
		"entries that stay":                     {staysElsewhere([]string{"t.a"})},
		"a foreign write":                       foreignWrite(&state.ForeignWriteError{Addresses: []string{"t.a"}}, report.Action{Action: "ask_human"}),
		"a quarantined transaction":             cut.Findings,
	}
	for name, list := range findings {
		if len(list) == 0 {
			t.Errorf("%s: no finding", name)
		}
		for _, f := range list {
			if !f.Blocking || f.Message == "" {
				t.Errorf("%s: %+v", name, f)
			}
			if len(f.NextActions) == 0 {
				t.Errorf("%s: %s blocks and has no next action", name, f.Code)
			}
			for _, a := range f.NextActions {
				if !slices.Contains(kinds, a.Action) {
					t.Errorf("%s: the schema does not list the next action %q", name, a.Action)
				}
			}
		}
	}
	// Every refusal of a configuration goes through one function, whatever
	// it refuses, and so does an error that wraps one.
	var feature unsupported
	if !errors.As(error(unsupported{what: pointerLeft, fix: pointerFix}), &feature) || feature.finding().NextActions[0].Action != "ask_human" {
		t.Errorf("%+v", feature.finding())
	}
	if untestedEngine(untested(false), false) != nil || untestedEngine(untested(true), true) != nil {
		t.Error("an engine that is tested, or allowed, has a finding")
	}
}

// madeElsewhere are the findings that a function sets to blocking and did not
// make: the variable, by function, and where their next actions come from.
var madeElsewhere = map[string]string{
	"prepare missing": "unapplied makes them, each with a next action (TestMergedNotApplied*)",
}

// No finding in the code of this package blocks without next actions: each
// literal of a finding that sets blocking has next_actions, or is held by a
// variable whose next actions the same function sets; and a function that
// sets blocking on a finding afterwards sets its next actions too, or made
// it with some. And each action that is written out is one of the schema.
//
// This reads the source, since no one place makes the findings. It does not
// follow every path: a function that sets the next actions in one branch only
// passes. The tests of each finding say what its actions are.
func TestNoBlockingFindingIsMadeWithoutNextActions(t *testing.T) {
	kinds := actionKinds(t)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	literals := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			// The variables whose next actions the function sets, and those
			// that it makes as a finding with next actions.
			acted := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				assign, ok := n.(*ast.AssignStmt)
				if !ok {
					return true
				}
				for i, lhs := range assign.Lhs {
					if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "NextActions" {
						acted[rootName(sel.X)] = true
					}
					if i < len(assign.Rhs) {
						if lit := literalOf(assign.Rhs[i]); lit != nil && keyOf(lit, "NextActions") != nil {
							acted[rootName(lhs)] = true
						}
					}
				}
				return true
			})
			var stack []ast.Node
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if n == nil {
					stack = stack[:len(stack)-1]
					return true
				}
				stack = append(stack, n)
				at := fset.Position(n.Pos()).String()
				switch n := n.(type) {
				case *ast.KeyValueExpr:
					if key, ok := n.Key.(*ast.Ident); ok && key.Name == "Action" {
						if value, ok := n.Value.(*ast.BasicLit); ok {
							if kind, _ := strconv.Unquote(value.Value); !slices.Contains(kinds, kind) {
								t.Errorf("%s: the schema does not list the next action %q", at, kind)
							}
						}
					}
				case *ast.CompositeLit:
					blocking := keyOf(n, "Blocking")
					if blocking == nil || keyOf(n, "Code") == nil || isFalse(blocking) {
						return true
					}
					literals++
					if keyOf(n, "NextActions") != nil {
						return true
					}
					// Held by a variable: f := report.Finding{...}, or
					// f = &report.Finding{...}.
					held := ""
					for i := len(stack) - 2; i >= 0 && held == ""; i-- {
						switch parent := stack[i].(type) {
						case *ast.UnaryExpr:
							continue
						case *ast.AssignStmt:
							for j, rhs := range parent.Rhs {
								if literalOf(rhs) == n && j < len(parent.Lhs) {
									held = rootName(parent.Lhs[j])
								}
							}
						}
						break
					}
					if held == "" || !acted[held] {
						t.Errorf("%s: a finding that blocks is made without next actions in %s", at, fn.Name.Name)
					}
				case *ast.AssignStmt:
					for i, lhs := range n.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok || sel.Sel.Name != "Blocking" || i < len(n.Rhs) && isFalse(n.Rhs[i]) {
							continue
						}
						if held := rootName(sel.X); !acted[held] && madeElsewhere[fn.Name.Name+" "+held] == "" {
							t.Errorf("%s: %s sets %s to blocking and never its next actions", at, fn.Name.Name, held)
						}
					}
				}
				return true
			})
		}
	}
	// The findings are there to be read: if they move or change their form,
	// this test has to follow and must not pass by finding nothing.
	if literals < 30 {
		t.Errorf("only %d literals of blocking findings were found", literals)
	}
}

func literalOf(e ast.Expr) *ast.CompositeLit {
	if u, ok := e.(*ast.UnaryExpr); ok {
		e = u.X
	}
	lit, _ := e.(*ast.CompositeLit)
	return lit
}

func keyOf(lit *ast.CompositeLit, name string) ast.Expr {
	for _, e := range lit.Elts {
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			if key, ok := kv.Key.(*ast.Ident); ok && key.Name == name {
				return kv.Value
			}
		}
	}
	return nil
}

func isFalse(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "false"
}

// rootName is the variable that an expression such as f, f.x, f[i], or *f
// begins with.
func rootName(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.Ident:
			return x.Name
		case *ast.SelectorExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		default:
			return ""
		}
	}
}
