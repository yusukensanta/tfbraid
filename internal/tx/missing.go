package tx

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// This file is about an object that a plan or a recover does not find although
// the change gives its provider no other settings: an earlier change can have
// done so, and was merged without an apply (DESIGN.md 13.1, "An object that is
// not found"). Where the object may be is asked as reconcile asks it (lookBack).

// notFound returns those of the addresses at which the state (snapshot) has an
// object and the plan with refresh found none. private is the state that this
// plan was made from: a repeat of the plan has taken out there what an earlier
// round did not find. from has the address that the state has an object under,
// where the head moves it.
func notFound(addresses []string, final *tfjson.Plan, snapshot, private []byte, from map[string]string) ([]string, error) {
	had, err := state.Current(snapshot)
	if err != nil {
		return nil, err
	}
	left, err := state.Current(private)
	if err != nil {
		return nil, err
	}
	was, is := setOf(had), setOf(left)
	if final != nil {
		for _, rc := range final.ResourceDrift {
			if rc.Change != nil && rc.DeposedKey == "" && rc.Change.Actions.Delete() {
				is[rc.Address] = false
				if rc.PreviousAddress != "" {
					is[rc.PreviousAddress] = false
				}
			}
		}
	}
	return filter(addresses, func(a string) bool {
		entry := cmpOr(from[a], a)
		return was[entry] && !is[entry] && !is[a]
	}), nil
}

// withoutThem returns a state without the objects at the addresses, which is
// what a reading that did not find them leaves (lookBack.again).
func withoutThem(data []byte, addresses []string, from map[string]string) ([]byte, error) {
	var err error
	for _, a := range addresses {
		if data, err = state.Without(data, cmpOr(from[a], a)); err != nil {
			return nil, err
		}
	}
	return data, nil
}

// lookedBefore asks about objects that a plan did not find. away are those that
// are where their provider looked before, or of which nobody can tell, and
// uncompared those for which nothing earlier is known. Without a coordinator
// that is so for all of them.
func (l *lookBack) lookedBefore(ctx context.Context, missing []string) (away, uncompared []string, err error) {
	if len(missing) == 0 {
		return nil, nil, nil
	}
	if l.from.c == nil {
		made, _, err := state.Providers(l.from.snapshot)
		return nil, filter(missing, func(a string) bool { return !builtIn(made[l.entry(a)].Source) }), err
	}
	if l.verified, err = l.from.c.Verifications(ctx); err != nil {
		return nil, nil, fmt.Errorf("read the coordinator: %w", err)
	}
	// A run after the position that was read had other transactions before it.
	l.verified = slices.DeleteFunc(slices.Clone(l.verified), func(v coord.Verification) bool { return v.Seq > l.seq })
	l.again = func(_ context.Context, addresses []string) ([]byte, error) {
		return withoutThem(l.from.snapshot, addresses, l.under)
	}
	l.from.plan.logf("%d resources that the state has were not found: asking whether their provider had other settings before", len(missing))
	return l.elsewhere(ctx, missing)
}

// notWhereItWas returns those of the addresses, at which reading again found no
// object, whose entries recover keeps because of a change from before the
// transaction. The transaction has held them since its snapshot, so what the log
// got after that says nothing of them.
func (from applications) notWhereItWas(ctx context.Context, now discover.Side, snapshot, ours []byte, moved map[string]string, addresses []string) ([]string, error) {
	if len(addresses) == 0 {
		return nil, nil
	}
	reg, _, err := from.c.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the coordinator: %w", err)
	}
	all, err := state.Addresses(snapshot)
	if err != nil {
		return nil, err
	}
	drift, err := state.Changed(snapshot, ours, all, discover.SameButEmpty)
	if err != nil {
		return nil, err
	}
	from.snapshot, from.named, from.tmp = snapshot, from.tx.Inputs, filepath.Join(from.tmp, "before")
	if err := os.Mkdir(from.tmp, 0o700); err != nil {
		return nil, err
	}
	l := &lookBack{
		from: from, base: from.tx.BaseSHA, tree: from.applied, now: now,
		reg: registry.Expire(reg, from.plan.now()), seq: from.tx.SnapshotSeq, drift: drift, under: moved,
	}
	away, _, err := l.lookedBefore(ctx, addresses)
	return away, err
}

// lossAccepted is the event that says on whose word an entry goes whose object
// may be in another place. It is written before anything is done about it.
func (opt PlanOptions) lossAccepted(address string, by registry.Actor) coord.Event {
	return coord.Event{At: opt.now(), Type: coord.EventAcceptLoss, Address: address, IDKey: coord.EventActor, IDValue: by.Kind + ":" + by.Name}
}

// mayBeElsewhere returns the findings of a plan that is refused for lookedBefore.
// Where a transaction holds one of the addresses, that comes first: what it did
// is not in the log yet.
func (p *prepared) mayBeElsewhere(opt PlanOptions, reg registry.Registry, away []string, under map[string]string) ([]report.Finding, error) {
	f := report.Finding{
		Code: "STATE_DRIFT", Blocking: true, NextActions: []report.Action{{Action: "ask_human"}},
		Message: "The state has these resources, the plan has to change, create, or drop them, and reading them found no object. " +
			"This change does not give their provider other settings, but they were last read with others, or nothing says with which: " +
			"a change that was merged without an apply can have given the provider another region or account, or the resources another provider. " +
			"With the earlier configuration the objects are still there, or could not be looked for. An apply would create others in the new place, " +
			"or destroy nothing where it should. So nothing was reserved or applied. " +
			"Look first where the objects are, with the provider and the settings from before. " +
			"If they are there and are to stay, put those settings back, or give the resources a provider configuration that has them. " +
			"If they are gone, or there are to be others in the new place, run this command again with -accept-loss <address> for each of them. " +
			"An object that is still in the old place stays there, in no state. \"tfbraid reconcile\" names every such resource of the base branch.",
	}
	flying, err := inFlight(registry.Expire(reg, opt.now()), p.seq)
	if err != nil {
		return nil, err
	}
	held := f
	held.NextActions = nil
	var wait []report.TxRef
	for _, a := range away {
		holders, err := flying.holders(a)
		if err == nil && under[a] != "" { // the object is moved, and the state has it there
			var more []report.TxRef
			more, err = flying.holders(under[a])
			holders = append(holders, more...)
		}
		if err != nil {
			return nil, err
		}
		// What this plan continues is not in its way.
		holders = slices.DeleteFunc(holders, func(ref report.TxRef) bool { return ref.Tx == p.continues.id })
		if len(holders) == 0 {
			f.Addresses = append(f.Addresses, a)
			continue
		}
		held.Addresses = append(held.Addresses, a)
		for _, ref := range holders {
			if slices.Contains(held.ConflictsWith, ref) {
				continue
			}
			held.ConflictsWith = append(held.ConflictsWith, ref)
			// One of this pull request waits for the merge, unless it is
			// QUARANTINED: that one waits for recover, whoever asks.
			if !opt.own(ref) || ref.Status == string(registry.Quarantined) {
				wait = append(wait, ref)
			}
		}
	}
	var out []report.Finding
	if len(held.Addresses) > 0 {
		held.NextActions = append(afterHolders(wait, nil), report.Action{Action: "ask_human"})
		held.Message += " Another transaction holds these resources, or released them while this plan was made: see first how it ends."
		out = append(out, held)
	}
	if len(f.Addresses) > 0 {
		out = append(out, f)
	}
	return out, nil
}

// goesElsewhere is the note of a plan that goes on although objects may be where
// their provider looked before.
func goesElsewhere(addresses []string, rollback bool) report.Finding {
	word := "Whoever approves this plan gives those objects up: its digest covers that, and an apply needs -accept-loss for each of these resources, " +
		"as the apply command of the plan has it."
	if rollback {
		word = "The rollback creates one only where -accept-loss names the resource."
	}
	return report.Finding{
		Code: "DRIFT_IN_RANGE", Addresses: addresses,
		Message: "Reading these resources found no object, and theirs may still be where the provider looked before a change that was merged without an apply. " +
			"Where the plan creates a resource, nothing destroys the old object, and it is not in the state any more when the plan is applied. " +
			"Where the change drops one, nothing is destroyed, and the state keeps its entry. " +
			word,
	}
}

// neverLooked is the note for uncompared of lookedBefore.
func neverLooked(addresses []string) report.Finding {
	return report.Finding{
		Code: "DRIFT_IN_RANGE", Addresses: addresses,
		Message: "These resources, which the plan depends on, were changed outside tfbraid. The plan is made from what they are now." + neverCompared,
	}
}
