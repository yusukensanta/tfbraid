package tx

import (
	"maps"
	"slices"

	"github.com/yusukensanta/tfbraid/internal/discover"
)

// This file is about objects that a plan moves to another address (DESIGN.md
// 13.7, "Moves"). The state of the engine has such an object under its new
// address and nothing under the old one, so a commit takes both addresses
// from it (discover.Result.Touched).

// withOrigins returns the addresses at which an apply commits nothing (open,
// creations.unknownTo), and with each the address that its object was moved
// from. The two go together: where the state of the engine does not say what
// a creation left, the shared state keeps what it had, and that is the object
// under its old address. Taken out there alone, the object would be in the
// shared state under neither.
func withOrigins(open []string, moves []discover.Move) []string {
	out := slices.Clone(open)
	for _, m := range moves {
		if slices.Contains(open, m.To) && !slices.Contains(out, m.From) {
			out = append(out, m.From)
		}
	}
	return out
}

// movedBefore returns the digests of what a state had at each address before
// an apply, as creations.unknownTo asks for them, with one difference: an
// address to which the plan moves an object counts as one that had an object
// before, the one that is moved there, although the state had it under
// another address. before has the digests by address, those of the addresses
// that the moves leave among them (recordPlanned).
//
// The engine has a moved object under its new address from the start of its
// apply. So when it is killed in the replacement of such an object, or
// replaced it without naming the new one, an object at the new address says
// nothing: it can be the old one. Asked by the new address alone, the state
// had nothing there, and any object would pass for the new one.
func movedBefore(before map[string]string, moves []discover.Move) map[string]string {
	out := maps.Clone(before)
	for _, m := range moves {
		if out[m.To] == "" && before[m.From] != "" {
			out[m.To] = before[m.From]
		}
	}
	return out
}
