package coord

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/registry"
)

// Every constant of an outcome is in Outcomes, once, and Outcomes has nothing
// else. A constant that is added and not listed would be refused by Check,
// and the run that ended so would be missing in the rates (DESIGN.md 13.9).
func TestOutcomesAreTheConstants(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "attempt.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var constants []string
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if !strings.HasPrefix(name.Name, "Attempt") {
				continue
			}
			lit, ok := spec.Values[i].(*ast.BasicLit)
			if !ok {
				t.Fatalf("%s is not a text", name.Name)
			}
			value, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(name.Name, err)
			}
			constants = append(constants, value)
		}
		return true
	})
	if !slices.Equal(constants, Outcomes) || len(constants) == 0 {
		t.Errorf("the constants are %q, and Outcomes is %q", constants, Outcomes)
	}
	for i, o := range Outcomes {
		if slices.Contains(Outcomes[:i], o) {
			t.Errorf("%q is in Outcomes twice", o)
		}
	}
}

// The kinds of an attempt are those of the registry itself, so that an
// attempt of every transaction that can be reserved can be recorded.
func TestKindsAreThoseOfTheRegistry(t *testing.T) {
	if &Kinds[0] != &registry.Kinds[0] || len(Kinds) != len(registry.Kinds) {
		t.Errorf("Kinds = %q is a list of its own; the registry has %q", Kinds, registry.Kinds)
	}
	if &ActorKinds[0] != &registry.ActorKinds[0] || len(ActorKinds) != len(registry.ActorKinds) {
		t.Errorf("ActorKinds = %q is a list of its own; the registry has %q", ActorKinds, registry.ActorKinds)
	}
}
