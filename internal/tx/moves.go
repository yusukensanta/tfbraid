package tx

import (
	"maps"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/state"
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

// toCommit sorts the addresses that the plan touches by what an apply does
// with them once its engine has ended with applyErr. open are those at which
// it commits nothing: the state of the engine, ours, does not say what a
// creation left there (creations.unknownTo). written are the rest, which it
// commits. private has the digests of that state from before the apply, by
// address (recordPlanned). An apply and a rollback end by this one step.
//
// Both lists go by the moves of the plan. Whether the state has the new
// object of a creation is asked with the address of a moved object counted
// as one that had an object before (movedBefore). And where nothing is
// committed at the new address of a moved object, nothing is committed at
// the address that it came from (withOrigins).
//
// Nor is anything committed where the plan was to create an object in place of
// one that was not found, and nothing was created (notMade). Nothing is in
// doubt there, so these are in neither list, and p keeps them (unmade).
//
// If the state of the engine cannot be read, the error says so, nothing is
// left out, and the caller commits nothing.
//
// The log of the run gets what the report cannot have: at which addresses
// nothing is committed, and what showed that the engine did not end by
// itself. A report names the addresses in a list and gives no reason for
// each.
func (p *prepared) toCommit(created creations, ours []byte, private map[string]string, applyErr error, logf func(string, ...any)) (open, written []string, err error) {
	written = p.found.Touched()
	if err := created.foundMarked(p.private, p.found.Moves); err != nil {
		return nil, written, err
	}
	if open, err = created.unknownTo(ours, movedBefore(private, p.found.Moves), applyErr); err != nil {
		return nil, written, err
	}
	if why := created.stopped(applyErr); len(why) > 0 {
		logf("the engine did not end by itself: %s", strings.Join(why, "; "))
	}
	if late := slices.Sorted(maps.Keys(created.late)); len(late) > 0 {
		logf("the engine had been told to stop when the creation failed at %s", strings.Join(late, ", "))
	}
	if p.unmade, err = p.notMade(ours, open); err != nil {
		return nil, written, err
	}
	if len(p.unmade) > 0 {
		logf("nothing was created at %s, and the object that the state has there was not found before: its entry stays", strings.Join(p.unmade, ", "))
	}
	stay := withOrigins(p.unmade, p.found.Moves)
	out := withOrigins(open, p.found.Moves)
	if len(out) > 0 {
		logf("nothing is committed at %s: the state of the engine does not say what a creation left there", strings.Join(out, ", "))
	}
	return open, without(without(written, out), stay), nil
}

// movedObjects returns, for each address to which a plan moves an object, the
// digest of that object as snapshot has it under the address that it comes
// from, without the key of its instance (state.ObjectDigests): the digest that
// the object has under the new address as well, as long as nothing but its
// place changes.
func movedObjects(snapshot, key []byte, moves []discover.Move) (map[string]string, error) {
	var from []string
	for _, m := range moves {
		from = append(from, m.From)
	}
	objects, err := state.ObjectDigests(snapshot, key, from)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, m := range moves {
		out[m.To] = objects[m.From]
	}
	return out, nil
}

// changedAt reports whether an apply changed what the state of its engine
// has at an address: private and after are the digests of that state before
// and after the apply, by address, and objects those after it without the
// keys of the instances.
//
// By address, an object that the plan moved always looks changed: the state
// had nothing under the new address before the apply, and has the object
// there afterwards, whether the engine did anything to it or not. What tells
// is the object, which is as it was under the address that it came from
// (movedPrivate), or is not. While the state has nothing under the new
// address, the move is not in it, and nothing changed there.
func (p *prepared) changedAt(address string, private, after, objects map[string]string) bool {
	was, now := private[address], after[address]
	if moved := p.movedPrivate[address]; moved != "" && was == "" && now != "" {
		return objects[address] != moved
	}
	return now != was
}

// plannedBefore returns what the journal of an attempt says that the state
// had at each address that the attempt is about to write (write_planned):
// before, the digests of its snapshot by address, and for an address to which
// the plan moves an object, where the snapshot has nothing, the digest of
// that object (movedObjects).
//
// The record of a write is by address, and for a write to a moved object it
// says that the state had nothing there. That is true, and it does not say
// what was replaced. Recover takes a replacement for done when the state has
// another object than the attempt found (settledByState): with "nothing" for
// what the attempt found, the old object under its new address, put there by
// anything but the replacement, would pass for the new one.
func (p *prepared) plannedBefore(before map[string]string) map[string]string {
	out := maps.Clone(before)
	for to, object := range p.movedObjects {
		if out[to] == "" {
			out[to] = object
		}
	}
	return out
}
