package tx

import (
	"encoding/json"
	"fmt"

	"github.com/yusukensanta/tfbraid/internal/registry"
)

// checkLineage refuses to work with a state that is not the one that the
// coordinator is for (DESIGN.md 13.7, "One state for one coordinator"). The
// engines give a state its lineage when they create it, and it stays for the
// life of the state, also when the state moves to another backend. So a
// transaction in the registry that was planned on a state of another lineage
// says that this coordinator holds reservations in another state.
//
// lineage is that of the state as it is now, and empty for no state. No state
// is refused as well where a transaction had one. A transaction without a
// lineage was planned before there was a state, and says nothing. All that
// the registry has count, whatever became of them.
func checkLineage(reg registry.Registry, lineage string) error {
	for _, tx := range reg.Txs {
		if tx.Lineage == "" || tx.Lineage == lineage {
			continue
		}
		what := "it has another lineage than"
		if lineage == "" {
			what = "it is empty, and not"
		}
		return fmt.Errorf("the shared state that this work tree reads is not the one that the coordinator is for: %s "+
			"the state that transaction %s was planned on. Nothing was reserved or written. "+
			"Look first whether this is the right directory, backend, and workspace, and the right coordinator: one coordinator is for one state. "+
			"If the state was created anew on purpose, as with a workspace that was deleted, or if states share the coordinator, "+
			"the state needs a new coordinator of its own: where the coordinator is derived from the backend, remove the old one when nothing is in flight; "+
			"where it is named, name another, for each workspace its own (TFBRAID_COORDINATOR in the job)", what, tx.ID)
	}
	return nil
}

// lineageOf returns the lineage of a state, and none for no state.
func lineageOf(data []byte) (string, error) {
	var header struct{ Lineage string }
	if len(data) == 0 {
		return "", nil
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return "", fmt.Errorf("decode the state: %w", err)
	}
	return header.Lineage, nil
}
