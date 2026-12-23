package tx

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// This file keeps the record of what a transaction writes (DESIGN.md 13.3):
// before the apply, each address with a digest of what the state has there,
// and after it, a digest of what the apply left and how it went.

// planned returns the records for the writes of a plan. before holds the
// digests of the snapshot. earlier are the records of the same transaction if
// this is a retry: an address keeps the before-digest that the first attempt
// found, because that is what was there before the transaction, and an address
// that this plan no longer changes keeps its whole record. What an earlier
// attempt says about an address that is planned again is dropped, since this
// attempt is about to change it.
func planned(earlier []coord.Write, writes []discover.Write, before map[string]string) []coord.Write {
	var out []coord.Write
	for _, w := range writes {
		if slices.ContainsFunc(out, func(r coord.Write) bool { return r.Address == w.Address }) {
			// An address has one record. With a deposed object beside the
			// current one, the current one comes first and names the action;
			// the digests cover both.
			continue
		}
		r := coord.Write{
			Address: w.Address, Action: w.Action, BeforeDigest: before[w.Address],
			ChangedPaths: w.Changed, RollbackClass: rollbackClass(w.Action),
		}
		if i := slices.IndexFunc(earlier, func(e coord.Write) bool { return e.Address == w.Address }); i >= 0 {
			r.BeforeDigest = earlier[i].BeforeDigest
		}
		out = append(out, r)
	}
	for _, e := range earlier {
		if !slices.ContainsFunc(out, func(r coord.Write) bool { return r.Address == e.Address }) {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b coord.Write) int { return strings.Compare(a.Address, b.Address) })
	return out
}

// progress is what the events of an apply say about one address.
type progress struct{ started, ended, errored int }

func (p progress) with(event string) progress {
	switch event {
	case "apply_start":
		p.started++
	case "apply_complete":
		p.ended++
	case "apply_errored":
		p.ended++
		p.errored++
	}
	return p
}

// outcome says how the apply of one address went. succeeded: the engine
// applied the whole plan. changed: the objects at the address are not those of
// the snapshot any more.
func outcome(action string, p progress, succeeded, changed bool) string {
	switch {
	case succeeded:
		return "applied"
	case p.errored > 0:
		return "failed"
	case p.started > p.ended:
		// It began and no end was seen: nobody knows what there is.
		return "in_doubt"
	case p.started == 0 && !changed:
		return "not_started"
	case action == "replace" && p.ended < 2:
		// Only one half of the replacement ran. The state has what happened.
		return "failed"
	}
	// An end without an error, or, for what the engine reports no events of,
	// such as taking an object out of the state, a state that shows it.
	return "applied"
}

func addresses(writes []discover.Write) []string {
	var out []string
	for _, w := range writes {
		out = append(out, w.Address)
	}
	return out
}

// recordPlanned stores what p is about to write, and returns the records.
// Until this has succeeded nothing may be applied: the before-digests are
// what a rollback is checked against (DESIGN.md 13.8), and after a crash only
// the log has them.
func (opt ApplyOptions) recordPlanned(ctx context.Context, key []byte, id string, p *prepared) ([]coord.Write, error) {
	earlier, err := opt.Coordinator.Writes(ctx, id)
	if err != nil {
		return nil, err
	}
	before, err := state.Digests(p.snapshot, key, addresses(p.found.Writes))
	if err != nil {
		return nil, err
	}
	records := planned(earlier, p.found.Writes, before)
	return records, opt.Coordinator.RecordWrites(ctx, id, records)
}

// recordOutcomes completes the records when the apply has ended, from the
// private state and the events that were seen. The apply is done whatever
// happens here, so a failure is only a warning: the records then keep their
// before-digests and have no outcome.
func (opt ApplyOptions) recordOutcomes(ctx context.Context, key []byte, id string, p *prepared, records []coord.Write, seen map[string]progress, succeeded bool) {
	err := func() error {
		ours, err := os.ReadFile(p.headState)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		written := addresses(p.found.Writes)
		before, err := state.Digests(p.snapshot, key, written)
		if err != nil {
			return err
		}
		after, err := state.Digests(ours, key, written)
		if err != nil {
			return err
		}
		for i, r := range records {
			if !slices.Contains(written, r.Address) {
				continue // of an earlier attempt, and not touched by this one
			}
			records[i].AfterDigest = after[r.Address]
			records[i].Outcome = outcome(r.Action, seen[r.Address], succeeded, after[r.Address] != before[r.Address])
		}
		return opt.Coordinator.RecordWrites(ctx, id, records)
	}()
	if err != nil {
		opt.logf("warning: could not record how the writes of transaction %s went: %v", id, err)
	}
}

// giveUp ends a reservation under which nothing was done, so that nobody has
// to wait for its lease to run out. A retry goes back to PARTIAL.
func (h *holder) giveUp() {
	reg, err := h.opt.update(h.id, func(reg registry.Registry) (registry.Registry, error) {
		to := registry.Aborted
		if tx, _ := reg.Find(h.id); tx.Dirty {
			to = registry.Partial
		}
		return registry.Advance(reg, h.id, h.epoch, to, h.opt.now(), h.opt.Registry)
	})
	if err != nil {
		h.opt.logf("warning: could not give up the reservation of %s; it ends with its lease: %v", h.id, err)
		return
	}
	if tx, ok := reg.Find(h.id); ok {
		h.status = tx.Status
	}
}
