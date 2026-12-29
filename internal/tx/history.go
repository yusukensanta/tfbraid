package tx

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// reserveAndForget completes the change that a reservation makes to the
// registry: if it was granted, transactions that ended long ago are taken out
// in the same swap (DESIGN.md 13.2, "Forgetting"). Every apply reserves, so
// the registry stays small without a swap that is made for that alone.
func reserveAndForget(next registry.Registry, d registry.Decision, now time.Time, opt registry.Options) registry.Registry {
	if d.Outcome != registry.Granted {
		return next
	}
	return registry.Prune(next, now, opt)
}

// reserveIn is the step in the registry by which every transaction reserves
// that writes to the shared state: a change, a rollback, and both repairs of
// reconcile. reserve is registry.Reserve, or for a rollback what takes the
// transaction that it undoes into account. It queues where there is a time to
// wait.
//
// The registry has to be of the state that the plan was made on. And it is one
// reading of the clock for all of the step: what expires in it must not be old
// enough to be forgotten in it.
func (opt ApplyOptions) reserveIn(reg registry.Registry, tx registry.Tx,
	reserve func(reg registry.Registry, tx registry.Tx, queue bool, now time.Time, opt registry.Options) (registry.Registry, registry.Decision, error)) (registry.Registry, registry.Decision, error) {
	if err := checkLineage(reg, tx.Lineage); err != nil {
		return reg, registry.Decision{}, err
	}
	now := opt.now()
	next, d, err := reserve(reg, tx, opt.Wait > 0, now, opt.Registry)
	if err != nil {
		return reg, registry.Decision{}, err
	}
	return reserveAndForget(next, d, now, opt.Registry), d, nil
}

// findAnywhere returns the transaction with the given ID, from the registry, or
// from the history if the registry has forgotten it.
func findAnywhere(ctx context.Context, c coord.Coordinator, reg registry.Registry, id string) (registry.Tx, error) {
	if tx, ok := reg.Find(id); ok {
		return tx, nil
	}
	tx, err := c.Transaction(ctx, id)
	if errors.Is(err, registry.ErrNotFound) {
		return tx, fmt.Errorf("the coordinator has no transaction %s, among those that hold something or among those that ended: %w", id, registry.ErrNotFound)
	}
	if err != nil {
		return tx, fmt.Errorf("read the history of the coordinator: %w", err)
	}
	return tx, nil
}

// clockSkew is how far the clocks of the machines that write to one
// coordinator may be apart where a time limits what is read of the history.
// If they are further apart, past.with finds that something is missing.
const clockSkew = 24 * time.Hour

// past is what ended after a position of the log. The registry has forgotten
// a part of that if its Floor is beyond the position; the history still has
// it, unless somebody deleted it.
type past struct {
	c     coord.Coordinator
	after int64
	// since is a time before anything after the position ended, by any clock.
	since time.Time
	// incomplete says that a record that cannot be decoded counts as one that
	// is missing. Without it, such a record is an error.
	incomplete bool

	txs   []registry.Tx // the history, as of floor
	floor int64
}

// missing returns how many positions of the log after the given one, and up to
// the Floor of the view, are the commit or the release of no transaction in it.
func missing(view registry.Registry, after int64) (n int) {
	seen := map[int64]bool{}
	for _, tx := range view.Txs {
		seen[tx.CommittedSeq], seen[tx.ReleasedSeq] = true, true
	}
	for seq := after + 1; seq <= view.Floor; seq++ {
		if !seen[seq] {
			n++
		}
	}
	return n
}

// with returns reg with the transactions that it has forgotten and that
// released their footprint after the position, in the order in which they
// ended; those that still hold follow. It reads the history only if there
// are any, and again only if reg has forgotten more since.
//
// whole is false if the history lacks something. That can be told: every
// position of the log is the commit or the release of one transaction, so
// each one up to Floor has to be that of a transaction that is there.
func (p *past) with(ctx context.Context, reg registry.Registry) (view registry.Registry, whole bool, err error) {
	if reg.Floor <= p.after {
		return reg, true, nil
	}
	if reg.Floor > p.floor {
		if p.txs, err = p.c.Transactions(ctx, p.since); err != nil && !(p.incomplete && errors.Is(err, coord.ErrDamaged)) {
			return reg, false, fmt.Errorf("read the history of the coordinator: %w", err)
		}
		p.floor = reg.Floor
	}
	view = reg
	view.Txs = slices.Clone(reg.Txs)
	for _, tx := range p.txs {
		// One that ended after Floor and is not in reg began after reg was
		// read, and is none of its business.
		forgotten := !tx.Status.Holds() && tx.ReleasedSeq > p.after && tx.ReleasedSeq <= reg.Floor
		if _, known := reg.Find(tx.ID); forgotten && !known {
			view.Txs = append(view.Txs, tx)
		}
	}
	whole = missing(view, p.after) == 0
	ended := func(tx registry.Tx) int64 {
		if tx.Status.Holds() {
			return math.MaxInt64
		}
		return tx.ReleasedSeq
	}
	slices.SortStableFunc(view.Txs, func(a, b registry.Tx) int { return cmp.Compare(ended(a), ended(b)) })
	return view, whole, nil
}
