package tx

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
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
// Next actions that are written as nil or as an empty list are none.
//
// Every declaration of a file is read: a function with what it declares
// inside, and a variable of the package, with a finding or a function that
// it is set to. A literal that no function holds, as in a variable of the
// package, has its next actions in itself.
//
// And a literal of an UNSUPPORTED finding has ask_human and nothing else: a
// person changes the repository, the job, or a setting, and no program goes
// on from it. No finding is made UNSUPPORTED afterwards, where this could not
// see what its next actions are.
//
// This reads the source, since no one place makes the findings. It does not
// follow every path: a function that sets the next actions in one branch only
// passes, and so do actions that are filtered down to none, or that a
// function returns as nothing. The tests of each finding say what its actions
// are, and what leaves the package without any is mended and counted in the
// one place that every report passes (finish), which fails the tests.
func TestNoBlockingFindingIsMadeWithoutNextActions(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var parsed []*ast.File
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		parsed = append(parsed, file)
	}
	problems, literals, unsupported := scanFindings(fset, parsed, actionKinds(t))
	for _, problem := range problems {
		t.Error(problem)
	}
	// The findings are there to be read: if they move or change their form,
	// this test has to follow and must not pass by finding nothing.
	if literals < 30 {
		t.Errorf("only %d literals of blocking findings were found", literals)
	}
	if unsupported < 6 {
		t.Errorf("only %d literals of UNSUPPORTED findings were found", unsupported)
	}
	if got := askHuman(); !reflect.DeepEqual(got, []report.Action{{Action: "ask_human"}}) {
		t.Errorf("askHuman() = %+v", got)
	}
}

// The scan finds what it is for. Each of these was a way past it: a finding
// in a variable of the package, one in a function that such a variable is
// set to, next actions that are written as nil or as an empty list, and an
// UNSUPPORTED finding with another action than ask_human.
func TestTheScanOfFindingsCatches(t *testing.T) {
	kinds := actionKinds(t)
	for name, tt := range map[string]struct{ source, want string }{
		"a variable of the package": {
			`var f = report.Finding{Code: "X", Blocking: true}`, "a finding that blocks is made without next actions in the declaration of f",
		},
		"a pointer in a variable of the package": {
			`var f = &report.Finding{Code: "X", Blocking: true}`, "a finding that blocks is made without next actions in the declaration of f",
		},
		"a function in a variable of the package": {
			`var make = func() report.Finding { return report.Finding{Code: "X", Blocking: true} }`,
			"a finding that blocks is made without next actions in the declaration of make",
		},
		"a function in a variable of the package that sets it later": {
			`var make = func() report.Finding { f := report.Finding{Code: "X"}; f.Blocking = true; return f }`,
			"the declaration of make sets f to blocking and never its next actions",
		},
		"nil": {
			`func make() report.Finding { return report.Finding{Code: "X", Blocking: true, NextActions: nil} }`,
			"a finding that blocks is made without next actions in make",
		},
		"an empty list": {
			`func make() report.Finding { return report.Finding{Code: "X", Blocking: true, NextActions: []report.Action{}} }`,
			"a finding that blocks is made without next actions in make",
		},
		"nil afterwards": {
			`func make() report.Finding { f := report.Finding{Code: "X", Blocking: true}; f.NextActions = nil; return f }`,
			"a finding that blocks is made without next actions in make",
		},
		"nil in the literal of a variable": {
			`func make() report.Finding { f := report.Finding{Code: "X", NextActions: nil}; f.Blocking = true; return f }`,
			"make sets f to blocking and never its next actions",
		},
		"UNSUPPORTED with retry": {
			`func make() report.Finding { return report.Finding{Code: "UNSUPPORTED", Blocking: true, NextActions: []report.Action{{Action: "retry"}}} }`,
			"an UNSUPPORTED finding has other next actions than ask_human alone in make",
		},
		"UNSUPPORTED with a second action": {
			`func make() report.Finding { return report.Finding{Code: "UNSUPPORTED", Blocking: true, NextActions: []report.Action{{Action: "ask_human"}, {Action: "retry"}}} }`,
			"an UNSUPPORTED finding has other next actions than ask_human alone in make",
		},
		"UNSUPPORTED with a command": {
			`func make() report.Finding { return report.Finding{Code: "UNSUPPORTED", Blocking: true, NextActions: []report.Action{{Action: "ask_human", Command: []string{"x"}}}} }`,
			"an UNSUPPORTED finding has other next actions than ask_human alone in make",
		},
		"UNSUPPORTED with what a function returns": {
			`func make() report.Finding { return report.Finding{Code: "UNSUPPORTED", Blocking: true, NextActions: other()} }`,
			"an UNSUPPORTED finding has other next actions than ask_human alone in make",
		},
		"UNSUPPORTED that does not block": {
			`func make() report.Finding { return report.Finding{Code: "UNSUPPORTED", NextActions: []report.Action{{Action: "retry"}}} }`,
			"an UNSUPPORTED finding has other next actions than ask_human alone in make",
		},
		"UNSUPPORTED afterwards": {
			`func make(f report.Finding) report.Finding { f.Code = "UNSUPPORTED"; return f }`,
			"make makes a finding UNSUPPORTED afterwards",
		},
		"an action that the schema does not list": {
			`var a = report.Action{Action: "pray"}`, `the schema does not list the next action "pray"`,
		},
		"": {
			`func both() (report.Finding, error) { f := report.Finding{Code: "X", Blocking: true}; var err error; f.NextActions, err = actions(); return f, err }
var f = report.Finding{Code: "X", Blocking: true, NextActions: []report.Action{{Action: "retry"}}}
var g = func() report.Finding { f := report.Finding{Code: "X"}; f.Blocking, f.NextActions = true, askHuman(); return f }
func make() []report.Finding {
	f := &report.Finding{Code: "X", Blocking: true}
	f.NextActions = append(f.NextActions, report.Action{Action: "wait"})
	note := report.Finding{Code: "X", Blocking: false, NextActions: nil}
	return []report.Finding{*f, note, {Code: "UNSUPPORTED", Blocking: true, NextActions: askHuman()},
		{Code: "UNSUPPORTED", Blocking: true, NextActions: []report.Action{{Action: "ask_human"}}}}
}`, "",
		},
	} {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "x.go", "package tx\n"+tt.source, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		problems, _, _ := scanFindings(fset, []*ast.File{file}, kinds)
		if tt.want == "" {
			if len(problems) != 0 {
				t.Errorf("what is right: %q", problems)
			}
			continue
		}
		if len(problems) != 1 || !strings.HasSuffix(problems[0], ": "+tt.want) {
			t.Errorf("%s: %q", name, problems)
		}
	}
}

// scanFindings reads the declarations of the files and returns what is wrong
// with the findings that they make, each with its place, and how many
// literals of blocking findings and of UNSUPPORTED findings it saw.
func scanFindings(fset *token.FileSet, files []*ast.File, kinds []string) (problems []string, literals, unsupported int) {
	problem := func(n ast.Node, format string, args ...any) {
		problems = append(problems, fset.Position(n.Pos()).String()+": "+fmt.Sprintf(format, args...))
	}
	for _, file := range files {
		for _, decl := range file.Decls {
			// What is read, and what it is called: the body of a function,
			// or all of another declaration, which can hold a finding or a
			// function literal.
			var body ast.Node = decl
			where := "a declaration"
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Body == nil {
					continue
				}
				body, where = d.Body, d.Name.Name
			case *ast.GenDecl:
				var names []string
				for _, spec := range d.Specs {
					if value, ok := spec.(*ast.ValueSpec); ok {
						for _, name := range value.Names {
							names = append(names, name.Name)
						}
					}
				}
				if len(names) > 0 {
					where = "the declaration of " + strings.Join(names, ", ")
				}
			}
			// The variables whose next actions the declaration sets, and
			// those that it makes as a finding with next actions.
			acted := map[string]bool{}
			ast.Inspect(body, func(n ast.Node) bool {
				assign, ok := n.(*ast.AssignStmt)
				if !ok {
					return true
				}
				for i, lhs := range assign.Lhs {
					// One value for each name, or one call for all of them,
					// which is not written as nothing.
					var rhs ast.Expr
					if len(assign.Rhs) == len(assign.Lhs) {
						rhs = assign.Rhs[i]
					}
					if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "NextActions" && (rhs == nil || !noActions(rhs)) {
						acted[rootName(sel.X)] = true
					}
					if lit := literalOf(rhs); lit != nil && hasActions(lit) {
						acted[rootName(lhs)] = true
					}
				}
				return true
			})
			var stack []ast.Node
			ast.Inspect(body, func(n ast.Node) bool {
				if n == nil {
					stack = stack[:len(stack)-1]
					return true
				}
				stack = append(stack, n)
				switch n := n.(type) {
				case *ast.KeyValueExpr:
					if key, ok := n.Key.(*ast.Ident); ok && key.Name == "Action" {
						if value, ok := n.Value.(*ast.BasicLit); ok {
							if kind, _ := strconv.Unquote(value.Value); !slices.Contains(kinds, kind) {
								problem(n, "the schema does not list the next action %q", kind)
							}
						}
					}
				case *ast.CompositeLit:
					if isText(keyOf(n, "Code"), "UNSUPPORTED") {
						unsupported++
						if !onlyAskHuman(keyOf(n, "NextActions")) {
							problem(n, "an UNSUPPORTED finding has other next actions than ask_human alone in %s", where)
							return true
						}
					}
					blocking := keyOf(n, "Blocking")
					if blocking == nil || keyOf(n, "Code") == nil || isFalse(blocking) {
						return true
					}
					literals++
					if hasActions(n) {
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
						problem(n, "a finding that blocks is made without next actions in %s", where)
					}
				case *ast.AssignStmt:
					for i, lhs := range n.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok {
							continue
						}
						var rhs ast.Expr
						if len(n.Rhs) == len(n.Lhs) {
							rhs = n.Rhs[i]
						}
						if sel.Sel.Name == "Code" && isText(rhs, "UNSUPPORTED") {
							problem(n, "%s makes a finding UNSUPPORTED afterwards", where)
						}
						if sel.Sel.Name != "Blocking" || rhs != nil && isFalse(rhs) {
							continue
						}
						name := where
						if fn, ok := decl.(*ast.FuncDecl); ok {
							name = fn.Name.Name
						}
						if held := rootName(sel.X); !acted[held] && madeElsewhere[name+" "+held] == "" {
							problem(n, "%s sets %s to blocking and never its next actions", where, held)
						}
					}
				}
				return true
			})
		}
	}
	return problems, literals, unsupported
}

// noActions reports whether an expression is written as no next action: nil,
// or a list without an element. An expression that is not there is none.
func noActions(e ast.Expr) bool {
	switch x := e.(type) {
	case nil:
		return true
	case *ast.Ident:
		return x.Name == "nil"
	case *ast.CompositeLit:
		return len(x.Elts) == 0
	case *ast.ParenExpr:
		return noActions(x.X)
	}
	return false
}

// hasActions reports whether the literal of a finding names next actions.
func hasActions(lit *ast.CompositeLit) bool { return !noActions(keyOf(lit, "NextActions")) }

// onlyAskHuman reports whether next actions are written as ask_human and
// nothing else: the call of askHuman, or a list of the one action, which has
// nothing but its name.
func onlyAskHuman(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.CallExpr:
		fn, ok := x.Fun.(*ast.Ident)
		return ok && fn.Name == "askHuman" && len(x.Args) == 0
	case *ast.CompositeLit:
		if len(x.Elts) != 1 {
			return false
		}
		action, ok := x.Elts[0].(*ast.CompositeLit)
		return ok && len(action.Elts) == 1 && isText(keyOf(action, "Action"), "ask_human")
	}
	return false
}

// isText reports whether an expression is the string literal of text.
func isText(e ast.Expr, text string) bool {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	got, err := strconv.Unquote(lit.Value)
	return err == nil && got == text
}

func literalOf(e ast.Expr) *ast.CompositeLit {
	if e == nil {
		return nil
	}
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

// A finding that blocks and has no next action does not leave the package
// so: it gets ask_human, and the log says that this is an error of tfbraid.
// These are the ways past the scan of the source: actions that were
// filtered down to none, and a function that returned none. A note, and a
// finding with its actions, are left as they are, and so is the list that
// was given.
func TestABlockingFindingLeavesWithANextAction(t *testing.T) {
	filtered := report.Finding{Code: "WRITE_WRITE", Blocking: true, NextActions: []report.Action{{Action: "wait", AfterTx: []string{"A"}}}}
	filtered.NextActions = slices.DeleteFunc(filtered.NextActions, func(a report.Action) bool { return a.Action == "wait" })
	none := report.Finding{Code: "NOT_SETTLED", Blocking: true, NextActions: afterHolders(nil, nil, nil)}
	note := report.Finding{Code: "NOT_MERGED"}
	whole := report.Finding{Code: "IN_DOUBT", Blocking: true, NextActions: []report.Action{{Action: "recover", Command: recoverCommand("A")}}}
	given := []report.Finding{note, filtered, whole, none}
	before := slices.Clone(given)
	var said lockedBuffer
	got, n := withNextActions(given, PlanOptions{Log: &said}.logf)
	want := []report.Finding{note, filtered, whole, none}
	want[1].NextActions, want[3].NextActions = askHuman(), askHuman()
	if n != 2 || !reflect.DeepEqual(got, want) {
		t.Errorf("%d: %+v", n, got)
	}
	if !reflect.DeepEqual(given, before) || len(given[1].NextActions) != 0 {
		t.Errorf("the list that was given was written to: %+v", given)
	}
	const line = "tfbraid: warning: the finding %s blocks and named nothing to do next, which is an error of tfbraid: please report it. " +
		"The report has ask_human for it: a person reads the finding\n"
	if want := fmt.Sprintf(line, "WRITE_WRITE") + fmt.Sprintf(line, "NOT_SETTLED"); said.String() != want {
		t.Errorf("the log:\n%s", said.String())
	}
	// Nothing to mend: the same list, and nothing is said.
	said = lockedBuffer{}
	fine := []report.Finding{note, whole}
	if got, n := withNextActions(fine, PlanOptions{Log: &said}.logf); n != 0 || &got[0] != &fine[0] || said.String() != "" {
		t.Errorf("%d: %+v, %q", n, got, said.String())
	}
	if got, n := withNextActions(nil, PlanOptions{}.logf); n != 0 || got != nil {
		t.Errorf("no findings: %d, %+v", n, got)
	}
	// finish does that for a report, and counts it, which fails the tests
	// of the package at their end (TestMain). This one takes back what it
	// counted itself.
	rep := report.Report{Result: report.Blocked, Findings: []report.Finding{filtered}}
	finish(&rep, nil)
	if leftWithoutActions.Add(-1) < 0 || !reflect.DeepEqual(rep.Findings[0].NextActions, askHuman()) || rep.Result != report.Blocked {
		t.Errorf("finish: %+v, and it did not count", rep)
	}
	rep = report.Report{Findings: []report.Finding{note, whole}}
	if finish(&rep, nil); !reflect.DeepEqual(rep.Findings, []report.Finding{note, whole}) {
		t.Errorf("finish: %+v", rep)
	}
}

// Every report leaves this package through finish: each exported function
// or method that returns one names the report among its results and defers
// finish for it as the first thing that it does, so that no way out of the
// function passes it by.
func TestEveryReportLeavesThroughFinish(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var found []string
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
			if !ok || !fn.Name.IsExported() || fn.Type.Results == nil || fn.Body == nil {
				continue
			}
			for _, result := range fn.Type.Results.List {
				if !isReport(result.Type) {
					continue
				}
				found = append(found, fn.Name.Name)
				if problem := defersFinish(fn, result); problem != "" {
					t.Errorf("%s: %s %s", fset.Position(fn.Pos()), fn.Name.Name, problem)
				}
			}
		}
	}
	slices.Sort(found)
	// The functions are there to be read: if they move, this follows.
	want := []string{"Apply", "ForgetBase", "Land", "List", "Plan", "Reconcile", "Recover", "RefuseHead", "Refused", "Rollback", "ShowMode", "Status", "SwitchBack"}
	if !slices.Equal(found, want) {
		t.Errorf("the exported functions that return a report are %q, and the test knows %q", found, want)
	}
	// What the check is for: each of these is refused.
	for name, tt := range map[string]struct{ source, want string }{
		"no defer":           {`func Do() (out report.Report, _ error) { return work() }`, "does not defer finish as its first statement"},
		"not first":          {`func Do() (out report.Report, _ error) { if early() { return out, nil }; defer finish(&out, nil); return work() }`, "does not defer finish as its first statement"},
		"no name":            {`func Do() (report.Report, error) { var out report.Report; defer finish(&out, nil); return work() }`, "does not name the report that it returns"},
		"another report":     {`func Do(rep report.Report) (out report.Report, _ error) { defer finish(&rep, nil); return work() }`, "defers finish for something else than the report that it returns"},
		"a pointer":          {`func Do(rep *report.Report) (out report.Report, _ error) { defer finish(rep, nil); return work() }`, "defers finish for something else than the report that it returns"},
		"a field":            {`func Do() (out struct{ r report.Report }, _ error) { defer finish(&out.r, nil); return work() }`, "defers finish for something else than the report that it returns"},
		"a copy":             {`func Do() (out report.Report, _ error) { rep := out; defer finish(&rep, nil); return work() }`, "does not defer finish as its first statement"},
		"another function":   {`func Do() (out report.Report, _ error) { defer finished(&out, nil); return work() }`, "does not defer finish as its first statement"},
		"called, not defer":  {`func Do() (out report.Report, _ error) { finish(&out, nil); return work() }`, "does not defer finish as its first statement"},
		"as it should be":    {`func Do() (out report.Report, _ error) { defer finish(&out, opt.Log); return work() }`, ""},
		"a method, a second": {`func (o T) Do() (out report.Report, _ bool) { defer finish(&out, nil); return work() }`, ""},
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "x.go", "package tx\n"+tt.source, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		fn := file.Decls[0].(*ast.FuncDecl)
		if got := defersFinish(fn, fn.Type.Results.List[0]); got != tt.want {
			t.Errorf("%s: %q, want %q", name, got, tt.want)
		}
	}
}

// isReport reports whether a type is written as report.Report.
func isReport(e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Report" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "report"
}

// defersFinish says what is wrong with a function that returns a report in
// the given result, or "": the result has a name, and the first statement
// of the function is "defer finish(&name, ...)".
func defersFinish(fn *ast.FuncDecl, result *ast.Field) string {
	if len(result.Names) != 1 || result.Names[0].Name == "_" {
		return "does not name the report that it returns"
	}
	const notFirst = "does not defer finish as its first statement"
	if len(fn.Body.List) == 0 {
		return notFirst
	}
	deferred, ok := fn.Body.List[0].(*ast.DeferStmt)
	if !ok {
		return notFirst
	}
	if called, ok := deferred.Call.Fun.(*ast.Ident); !ok || called.Name != "finish" || len(deferred.Call.Args) != 2 {
		return notFirst
	}
	const other = "defers finish for something else than the report that it returns"
	arg, ok := deferred.Call.Args[0].(*ast.UnaryExpr)
	if !ok || arg.Op != token.AND {
		return other
	}
	if name, ok := arg.X.(*ast.Ident); !ok || name.Name != result.Names[0].Name {
		return other
	}
	return ""
}
