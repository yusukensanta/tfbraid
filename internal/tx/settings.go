package tx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// This file is about a change that keeps the provider of a resource and gives
// that provider other settings, such as another region or account (DESIGN.md
// 13.7, "The settings of the provider"). The state names the provider and not
// its settings, so nothing in it says where an object is that was not found.

// settingsOn returns what one side says about the settings of a provider that
// a state names.
func settingsOn(s discover.Side, made state.Provider, tofu bool) (told map[string]string, all bool) {
	source := inRegistry(made.Source, tofu, func(name string) bool { return s.Config.Requires(name, tofu) })
	return s.Settings(discover.Provider{Module: made.Module, Source: source, Alias: made.Alias}, tofu)
}

// sameSettings reports whether two configurations are known to give a provider
// the same settings. Where one of them does not say all of it, they are not.
func sameSettings(a, b discover.Side, made state.Provider, tofu bool) bool {
	x, all := settingsOn(a, made, tofu)
	y, too := settingsOn(b, made, tofu)
	return all && too && maps.Equal(x, y)
}

// applications is where recover finds the configurations that the objects in
// the state can have been made with, as far as the transaction knows them.
type applications struct {
	plan               PlanOptions // the clock, the log, and what is left of Git LFS
	c                  coord.Coordinator
	engine, dir        string
	repo, rootDir, tmp string
	tofu               bool
	inputs             []string
	tx                 registry.Tx
	events             []coord.Event // of tx (attemptEvents)
	applied            string        // the tree that tx applied
	otherInputs        bool          // this run has other inputs than tx recorded
	others             []selection   // for the versions of providers
}

// trees returns the trees of those configurations: for every attempt of the
// transaction its base commit and what it applied, and for a rollback the same
// of the transaction that it takes back, which the state has the objects of.
// The one that the transaction applied last is left out: it is what the others
// are compared with. all is false if there may be more.
func (from applications) trees(ctx context.Context) (trees []string, all bool, err error) {
	all = true
	add := func(tree string, err error) {
		if err != nil {
			from.plan.logf("warning: a commit of an earlier configuration cannot be had: %v", err)
			all = false
		} else if tree != from.applied && !slices.Contains(trees, tree) {
			trees = append(trees, tree)
		}
	}
	of := func(tx registry.Tx, events []coord.Event) {
		attempts, begun := []approval{{Base: tx.BaseSHA, Head: tx.HeadSHA}}, 0
		for _, e := range events {
			if e.Type == eventJournalBegun {
				begun++
			}
			var a approval
			if e.Type == eventApprovalChecked && json.Unmarshal([]byte(e.IDValue), &a) == nil && fullSHA(a.Base) && fullSHA(a.Head) {
				attempts = append(attempts, a)
			}
		}
		if tx.Dirty && len(attempts) <= max(1, begun) {
			all = false // an attempt is from before the journal had its commits
		}
		for _, a := range attempts {
			add(git(ctx, from.repo, "rev-parse", "--verify", a.Base+"^{tree}"))
			add(mergedTree(ctx, from.repo, a.Base, a.Head))
		}
	}
	of(from.tx, from.events)
	if from.tx.Reverts != "" {
		x, err := findAnywhere(ctx, from.c, registry.Registry{}, from.tx.Reverts)
		if err != nil && !errors.Is(err, registry.ErrNotFound) {
			return nil, false, err
		}
		events, eventsErr := from.c.Events(ctx, from.tx.Reverts)
		if eventsErr != nil {
			return nil, false, eventsErr
		}
		if err != nil {
			all = false // the log has forgotten it
		} else {
			of(x, attemptEvents(events))
		}
	}
	return trees, all, ctx.Err()
}

// sides loads those configurations. all is false if one of them is not known
// or cannot be loaded: then nothing is known to be as it was.
func (from applications) sides(ctx context.Context) (sides []discover.Side, all bool, err error) {
	if from.otherInputs {
		from.plan.logf("this run has other inputs than the transaction recorded, so nothing says whether its providers had the settings that they have here")
		return nil, false, nil
	}
	trees, all, err := from.trees(ctx)
	if err != nil || !all {
		return nil, false, err
	}
	for i, tree := range trees {
		side, err := from.load(ctx, tree, filepath.Join(from.tmp, fmt.Sprintf("earlier-%d", i)))
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		} else if err != nil {
			from.plan.logf("warning: an earlier configuration cannot be read, so nothing says whether its providers have other settings: %v", err)
			return nil, false, nil
		}
		sides = append(sides, side)
	}
	return sides, true, nil
}

// load makes a checkout of a configuration as for a plan. Its modules are known
// after init. It gets no state, and nothing is planned in it.
func (from applications) load(ctx context.Context, tree, checkout string) (discover.Side, error) {
	none, root := discover.Side{}, filepath.Join(checkout, from.rootDir)
	files, err := from.plan.extract(ctx, from.repo, tree, checkout, "an earlier configuration")
	if err != nil {
		return none, err
	}
	if err := stagedRoot(checkout, from.rootDir); err != nil {
		return none, err
	}
	if err := copyInputs(from.dir, root, from.inputs); err != nil {
		return none, err
	}
	if err := supported(checkout, from.rootDir, from.tofu); err != nil {
		return none, err
	}
	if err := files.configuration(checkout, from.rootDir); err != nil {
		return none, err
	}
	if _, _, err := private(ctx, from.engine, root, "default", nil, selections{side: "an earlier configuration", others: from.others, logf: from.plan.logf}); err != nil {
		return none, err
	}
	cfg, err := readsPointer(checkout, from.rootDir, from.tofu)
	if err != nil {
		return none, err
	}
	return discover.Side{Config: cfg, Checkout: checkout, Root: from.rootDir}, nil
}

// withOtherSettings returns those of the addresses at which a plan did not read
// what the state has (read) at which the change gives the provider that the state names
// other settings (DESIGN.md 13.1, "Another provider"). Where the plan creates
// an object at one of them, the state has another one that may be alive, and
// the write says so (discover.Write.Again).
//
// Only a difference that the two configurations show counts here. Where they do
// not say all of the settings, as with a value from a resource, an object that
// was not found is taken for one that somebody deleted, as it always was.
func withOtherSettings(found *discover.Result, base, head discover.Side, data []byte, read []string, tofu bool) ([]string, error) {
	made, _, err := state.Providers(data)
	if err != nil {
		return nil, err
	}
	differ := map[state.Provider]bool{}
	other := func(address string) bool {
		p, ok := made[address]
		if !ok || builtIn(p.Source) {
			return false
		}
		if _, asked := differ[p]; !asked {
			before, _ := settingsOn(base, p, tofu)
			after, _ := settingsOn(head, p, tofu)
			differ[p] = !maps.Equal(before, after)
		}
		return differ[p]
	}
	for i, w := range found.Writes {
		if w.Action == "create" && w.Deposed == "" && other(cmpOr(w.Previous, w.Address)) {
			found.Writes[i].Again = true
		}
	}
	at := map[string]string{} // where the state has what moves
	for _, m := range found.Moves {
		at[m.To] = m.From
	}
	return filter(read, func(a string) bool { return other(cmpOr(at[a], a)) }), nil
}

// readWithOtherSettings is the note for withOtherSettings. Nobody need have changed
// anything: the object may be where the provider looked before.
func readWithOtherSettings(addresses []string) report.Finding {
	return report.Finding{
		Code: "DRIFT_IN_RANGE", Addresses: addresses,
		Message: "This change gives the provider of these resources other settings, which can be another region or account, " +
			"and what was read with them is not what the state has. The plan is made from what was read. " +
			"Where it creates a resource, the provider did not find the object: it may still exist where the provider looked before, " +
			"nothing destroys it, and it is not in the state any more when the plan is applied.",
	}
}
