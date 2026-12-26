package report

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/registry"
)

// Wherever the schema of the report lists the kinds of a transaction, the
// list is that of the registry. A kind that is added there alone would make
// the reports of such transactions invalid.
func TestTheSchemaHasTheKindsOfTheRegistry(t *testing.T) {
	text, err := os.ReadFile(schemaFile)
	if err != nil {
		t.Fatal(err)
	}
	var schema any
	if err := json.Unmarshal(text, &schema); err != nil {
		t.Fatal(err)
	}
	want := slices.Sorted(slices.Values(registry.Kinds))
	found := 0
	var walk func(at string, v any)
	walk = func(at string, v any) {
		switch v := v.(type) {
		case []any:
			for _, item := range v {
				walk(at+"[]", item)
			}
		case map[string]any:
			properties, _ := v["properties"].(map[string]any)
			// Of a transaction: it has a status beside it. The cause of a
			// difference has a kind, too, with words of its own.
			if kind, ok := properties["kind"].(map[string]any); ok && properties["status"] != nil {
				found++
				var got []string
				words, _ := kind["enum"].([]any)
				for _, w := range words {
					s, _ := w.(string)
					got = append(got, s)
				}
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("%s: the kinds are %q, and the registry has %q", at, got, want)
				}
			}
			for name, item := range v {
				walk(at+"/"+name, item)
			}
		}
	}
	walk("", schema)
	// The transaction of a report, and those that status lists.
	if found != 2 {
		t.Errorf("the schema lists the kinds of a transaction in %d places, not 2", found)
	}
}
