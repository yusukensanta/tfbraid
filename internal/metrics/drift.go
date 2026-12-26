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
// missing is how many positions of the log the history has lost, and txs must
// have every other transaction that a verification of the window can name. A
// cause that txs does not have was lost, too: it counts as a change that landed
// and drifted. So what is lost can bring a switch forward, not prevent it.
func CountDrift(from, to time.Time, after int64, txs []registry.Tx, missing int, verifications []coord.Verification) registry.DriftCount {
	window, causes, lost := Window{From: from, To: to}, map[string]bool{}, []string(nil)
	for _, v := range verifications {
		for _, id := range v.Transactions {
			known := slices.ContainsFunc(txs, func(tx registry.Tx) bool { return tx.ID == id })
			if !known && !causes[id] && window.has(v.At) && v.Seq > after {
				lost = append(lost, id)
			}
			causes[id] = true
		}
	}
	later := slices.DeleteFunc(slices.Clone(txs), func(tx registry.Tx) bool { return tx.ReleasedSeq <= after })
	landed, drifted := landings("change", window, later, causes)
	drifted = append(drifted, lost...)
	slices.Sort(drifted)
	return registry.DriftCount{
		From: from.UTC(), To: to.UTC(), Landed: len(landed) + len(lost), Drifted: len(drifted), Missing: missing,
		Causes: drifted[:min(len(drifted), maxCauses)],
	}
}

// TooMuchDrift reports whether the numbers ask for strict mode. Lost positions
// count for the minimum of landed changes and not for the rate.
func TooMuchDrift(d registry.DriftCount) bool {
	return d.Landed+d.Missing >= MinLanded && d.Drifted > 0 && 100*d.Drifted >= d.Landed
}
