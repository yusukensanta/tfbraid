package metrics

import (
	"slices"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// The rule of DESIGN.md 13.9 for the switch to strict mode: a drift repair
// rate of 1% or more over DriftWindow, with at least MinLanded landed changes.
const (
	DriftWindow = 28 * 24 * time.Hour
	MinLanded   = 100
	maxCauses   = 10 // of a DriftCount
)

// CountDrift returns the drift repair rate of 13.9 for the changes that landed
// in the window and after the log position after, as an Export counts them.
//
// missing is how many positions of the log the history has lost. What was there
// is not known, so it is in neither number, and the count only says so.
func CountDrift(from, to time.Time, after int64, txs []registry.Tx, missing int, verifications []coord.Verification) registry.DriftCount {
	causes := map[string]bool{}
	for _, v := range verifications {
		for _, id := range v.Transactions {
			causes[id] = true
		}
	}
	later := slices.DeleteFunc(slices.Clone(txs), func(tx registry.Tx) bool { return tx.ReleasedSeq <= after })
	landed, drifted := landings("change", Window{From: from, To: to}, later, causes)
	slices.Sort(drifted)
	return registry.DriftCount{
		From: from.UTC(), To: to.UTC(), Landed: len(landed), Drifted: len(drifted), Missing: missing,
		Causes: drifted[:min(len(drifted), maxCauses)],
	}
}

// TooMuchDrift reports whether the numbers ask for strict mode.
func TooMuchDrift(d registry.DriftCount) bool {
	return d.Landed >= MinLanded && 100*d.Drifted >= d.Landed
}
