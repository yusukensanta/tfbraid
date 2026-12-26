package metrics

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord"
)

// The schema of the export names the kinds of a transaction, the outcomes of
// an attempt, and the kinds of an actor: as the properties that an export
// must have. They are the lists in Go. A word that is added to the lists
// alone would be in every export and in no schema, and one that is added to
// the schema alone would make every export invalid.
func TestTheSchemaHasTheWordsOfTheLists(t *testing.T) {
	text, err := os.ReadFile(schemaFile)
	if err != nil {
		t.Fatal(err)
	}
	type object struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	var schema struct {
		Properties struct {
			Kinds object `json:"kinds"`
		} `json:"properties"`
		Defs struct {
			Kind struct {
				Properties struct {
					Outcomes object `json:"outcomes"`
					Actors   object `json:"actors"`
				} `json:"properties"`
			} `json:"kind"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(text, &schema); err != nil {
		t.Fatal(err)
	}
	same := func(name string, got, want []string) {
		t.Helper()
		got, want = slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))
		if !slices.Equal(got, want) {
			t.Errorf("%s of the schema: %q, and the list in Go is %q", name, got, want)
		}
	}
	kinds := schema.Properties.Kinds
	same("the required kinds", kinds.Required, coord.Kinds)
	same("the kinds", slices.Collect(maps.Keys(kinds.Properties)), coord.Kinds)
	same("the outcomes", schema.Defs.Kind.Properties.Outcomes.Required, coord.Outcomes)
	same("the kinds of actors", schema.Defs.Kind.Properties.Actors.Required, coord.ActorKinds)

	// And an export has exactly these, also when nothing happened.
	e := Compute(from, to, nil, nil, nil)
	same("the kinds of an export", slices.Collect(maps.Keys(e.Kinds)), coord.Kinds)
	for kind, k := range e.Kinds {
		same("the outcomes of "+kind, slices.Collect(maps.Keys(k.Outcomes)), coord.Outcomes)
		same("the kinds of actors of "+kind, slices.Collect(maps.Keys(k.Actors)), coord.ActorKinds)
	}
}
