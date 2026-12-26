package registry

import (
	"strings"
	"testing"
)

func TestValidID(t *testing.T) {
	for id, want := range map[string]bool{
		"01KD4N7C3W5X8Y0Z2A4B6D8F9G": true, "a1": true, strings.Repeat("A", 40): true,
		"": false, strings.Repeat("A", 41): false, "a b": false, "a-b": false, "a/b": false, "a\n": false, "\u00e4": false, "../x": false,
	} {
		if got := ValidID(id); got != want {
			t.Errorf("%q: %t", id, got)
		}
	}
}

// Every place of a registry that has the ID of a transaction is looked at, and
// the status of each.
func TestCheckFormOfARegistry(t *testing.T) {
	const bad = "no ID"
	for what, reg := range map[string]Registry{
		"a transaction":          {Txs: []Tx{{ID: "A", Status: Landed}, {ID: bad}}},
		"what a rollback undoes": {Txs: []Tx{{ID: "A", Reverts: bad, Status: Landed}}},
		"a status":               {Txs: []Tx{{ID: "A", Status: bad}}},
		"a ticket":               {Tickets: []Ticket{{TxID: bad}}},
		"a forgotten landing":    {ForgottenBase: Landing{TxID: bad, SHA: "1"}},
		"a cause of drift":       {ModeChanges: []ModeChange{{Drift: &DriftCount{Causes: []string{"A", bad}}}}},
	} {
		if err := reg.CheckForm(); err == nil || !strings.Contains(err.Error(), bad) {
			t.Errorf("%s: %v", what, err)
		}
	}
	good := Registry{Txs: []Tx{{ID: "A", Status: Landed}, {ID: "B", Reverts: "A", Status: Reserved}}, Tickets: []Ticket{{TxID: "C"}},
		ForgottenBase: Landing{TxID: "D"}, ModeChanges: []ModeChange{{}, {Drift: &DriftCount{Causes: []string{"A"}}}}}
	if err := good.CheckForm(); err != nil {
		t.Error(err)
	}
	if err := New().CheckForm(); err != nil {
		t.Error(err)
	}
}

// Every status that a transaction can get is one that a store takes.
func TestStatusesAreAll(t *testing.T) {
	for from, all := range transitions {
		for _, s := range append(all, from) {
			if err := (Tx{ID: "A", Status: s}).CheckForm(); err != nil {
				t.Error(err)
			}
		}
	}
	if err := (Tx{ID: "A"}).CheckForm(); err == nil {
		t.Error("no status is none")
	}
}
