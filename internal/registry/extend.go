package registry

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// This file is the one way in which a footprint grows after its reservation
// (DESIGN.md 13.2): a write that an apply is about to send, which the plan did
// not predict, is claimed before it is sent. A footprint grows only by claims
// that passed the conflict check, only while the transaction is APPLYING, and
// only by its holder.

// errForgotten is of a transaction whose state is older than what the registry
// still knows to have landed.
var errForgotten = errors.New("what has landed since the state was read is not all known any more")

// Conflicting returns the transactions that hold something in conflict with
// claims, other than the transaction id, and those that wrote such a thing and
// landed after the state of that transaction was read: Reserve calls its plan
// stale for them. A ticket in the queue holds nothing and is not looked at.
func Conflicting(reg Registry, id string, claims []footprint.Claim, strict bool) ([]Blocker, error) {
	claims, err := asReserved(reg, id, claims, strict)
	if err != nil {
		return nil, err
	}
	mine, err := footprint.New(claims)
	if err != nil {
		return nil, err
	}
	var snapshot int64
	if i := reg.index(id); i >= 0 {
		snapshot = reg.Txs[i].SnapshotSeq
		if snapshot < reg.Floor {
			return nil, errForgotten
		}
	}
	var out []Blocker
	for _, other := range reg.Txs {
		claimed := other.Claims
		switch {
		case other.ID == id:
			continue
		case other.Status == Landed && other.ReleasedSeq > snapshot:
			// What it only read changed nothing.
			claimed = slices.DeleteFunc(slices.Clone(claimed), func(c footprint.Claim) bool { return c.Mode == footprint.Read })
		case !other.Status.Holds():
			continue
		}
		conflicts, err := against(mine, other.ID, claimed)
		if err != nil {
			return nil, err
		}
		if len(conflicts) > 0 {
			out = append(out, Blocker{TxID: other.ID, PRRef: other.PRRef, Status: other.Status, Conflicts: conflicts})
		}
	}
	return out, nil
}

// asReserved returns claims as Reserve would keep them for the transaction id:
// in strict mode, stored or asked for by the caller, a shared change that the
// transaction does not hold as one already is an exclusive write.
func asReserved(reg Registry, id string, claims []footprint.Claim, strict bool) ([]footprint.Claim, error) {
	mode, err := reg.Mode()
	if err != nil {
		return nil, err
	}
	if !strict && mode != Strict {
		return claims, nil
	}
	var held []footprint.Claim
	if i := reg.index(id); i >= 0 {
		held = reg.Txs[i].Claims
	}
	return exclusive(claims, held), nil
}

// Extend adds claims to the footprint of the transaction id, which is APPLYING
// and held at epoch. If another transaction holds something in conflict with one
// of them, nothing is added, and that transaction is among the blockers. The
// registry is returned as it was given where nothing is added.
func Extend(reg Registry, id string, epoch int64, claims []footprint.Claim, strict bool, now time.Time) (Registry, []Blocker, error) {
	// A lease that ran out is looked at first: its holder is not sure to be
	// the only one any more, and claims nothing further.
	current := Expire(reg, now)
	i := current.index(id)
	if i < 0 {
		return reg, nil, fmt.Errorf("%s: %w", id, ErrNotFound)
	}
	tx := current.Txs[i]
	if tx.Epoch != epoch {
		return reg, nil, fmt.Errorf("%s has epoch %d, not %d: %w", id, tx.Epoch, epoch, ErrStaleEpoch)
	}
	if tx.Status != Applying {
		return reg, nil, fmt.Errorf("claim for %s in %s: %w", id, tx.Status, ErrTransition)
	}
	claims, err := asReserved(current, id, claims, strict)
	if err != nil {
		return reg, nil, err
	}
	blockers, err := Conflicting(current, id, claims, false)
	if err != nil || len(blockers) > 0 {
		return reg, blockers, err
	}
	var added []footprint.Claim
	for _, c := range claims {
		same := func(have footprint.Claim) bool { return have.Key == c.Key && have.Mode == c.Mode }
		if !slices.ContainsFunc(tx.Claims, same) && !slices.ContainsFunc(added, same) {
			added = append(added, c)
		}
	}
	if len(added) == 0 {
		return reg, nil, nil
	}
	tx.Claims = slices.Concat(tx.Claims, added)
	return current.set(i, tx, tx.Status, now), nil, nil
}
