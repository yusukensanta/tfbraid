package tx

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"slices"
	"strings"
	"testing"
)

// What an apply and a rollback both do is written once: how they reserve and
// wait, in reserveOrQueue, and what follows the reservation, in
// reservedApply.run. A second place that calls one of these steps is a second
// apply, which the next correction reaches or does not.
func TestTheStepsOfAnApplyAreWrittenOnce(t *testing.T) {
	steps := map[string][]string{
		"recordPlanned": nil, "begin": nil, "approved": nil, "planned": nil, "engineApply": nil, "complete": nil,
		"leftState": nil, "toCommit": nil, "recordOutcomes": nil, "notCommitted": nil,
		// The wait for a reservation.
		"gaveUp": nil, "refused": nil,
	}
	journal := map[string]bool{"begin": true, "approved": true, "planned": true, "complete": true}
	files := token.NewFileSet()
	pkgs, err := parser.ParseDir(files, ".", func(info fs.FileInfo) bool { return !strings.HasSuffix(info.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range pkgs {
		for name, file := range pkg.Files {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					// The steps of the journal have short names, which other things
					// have as well: they count as those of a journal named log.
					if of, _ := sel.X.(*ast.Ident); journal[sel.Sel.Name] && (of == nil || of.Name != "log") {
						return true
					}
					if _, is := steps[sel.Sel.Name]; is {
						steps[sel.Sel.Name] = append(steps[sel.Sel.Name], name)
					}
				}
				return true
			})
		}
	}
	// And the two are the only ones that reserve this way.
	callers := map[string][]string{}
	for _, pkg := range pkgs {
		for name, file := range pkg.Files {
			ast.Inspect(file, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "reserveOrQueue" || sel.Sel.Name == "run" && isReservedApply(call)) {
						callers[sel.Sel.Name] = append(callers[sel.Sel.Name], name)
					}
				}
				return true
			})
		}
	}
	for _, name := range []string{"reserveOrQueue", "run"} {
		slices.Sort(callers[name])
		if !slices.Equal(callers[name], []string{"apply.go", "rollback.go"}) {
			t.Errorf("%s is called in %v: want apply.go and rollback.go, once each", name, callers[name])
		}
	}
	for step, in := range steps {
		if len(in) != 1 || in[0] != "reserved.go" {
			t.Errorf("%s is called in %v: want one call, in reserved.go", step, in)
		}
	}
}

// isReservedApply reports whether a call is one of a method of a literal of
// reservedApply.
func isReservedApply(call *ast.CallExpr) bool {
	sel, _ := call.Fun.(*ast.SelectorExpr)
	lit, _ := sel.X.(*ast.CompositeLit)
	if lit == nil {
		return false
	}
	of, _ := lit.Type.(*ast.Ident)
	return of != nil && of.Name == "reservedApply"
}
