package tx

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"strings"
	"testing"
)

// What an apply and a rollback both do after the reservation is written once,
// in reservedApply.run. A second place that calls one of these steps is a
// second apply, which the next correction reaches or does not.
func TestTheStepsOfAnApplyAreWrittenOnce(t *testing.T) {
	steps := map[string][]string{
		"recordPlanned": nil, "begin": nil, "approved": nil, "planned": nil, "engineApply": nil, "complete": nil,
		"leftState": nil, "toCommit": nil, "recordOutcomes": nil, "notCommitted": nil,
		"gaveUp": nil, // the wait for a reservation, which has one place as well (reserveOrQueue)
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
	for step, in := range steps {
		if len(in) != 1 || in[0] != "reserved.go" {
			t.Errorf("%s is called in %v: want one call, in reserved.go", step, in)
		}
	}
}
