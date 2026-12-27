package tx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/isolate"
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
	s = withValues(s)
	source := inRegistry(made.Source, tofu, func(name string) bool { return s.Config.Requires(name, tofu) })
	return s.Settings(discover.Provider{Module: made.Module, Source: source, Alias: made.Alias}, tofu)
}

// withValues returns the side with the values that the environment names to the
// engine.
func withValues(s discover.Side) discover.Side {
	files, vars, known := engine.VarFiles(os.Environ())
	s.VarFiles, s.GivenVars, s.UnreadVars = files, vars, !known
	return s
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
	binary, dir        string
	repo, rootDir, tmp string
	tofu               bool
	inputs             []string
	named              []string // the paths that inputs are from, as an attempt records them
	tx                 registry.Tx
	events             []coord.Event // of tx (attemptEvents)
	applied            string        // the tree that tx applied
	otherInputs        bool          // this run has other inputs than tx recorded
	others             []selection   // for the versions of providers
	// workspace and snapshot are what the checkouts start from. Without a
	// snapshot, they have no state.
	workspace string
	snapshot  []byte
	// apart runs the engines of the checkouts apart from the job, if it is not nil.
	apart *isolate.Settings
}

// trees returns the trees of those configurations: for every attempt of the
// transaction its base commit and what it applied, and for a rollback the same
// of the transaction that it takes back, which the state has the objects of.
// The one that the transaction applied last is left out: it is what the others
// are compared with. all is false if there may be more, or if one of the
// attempts is known to have had other inputs. An event from before attempts said
// their inputs does not count as one that had others.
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
	of := func(tx registry.Tx, events []coord.Event, ended bool) {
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
		if (tx.Dirty || ended) && len(attempts) <= max(1, begun) {
			all = false // an attempt is from before the journal had its commits
		}
		for _, a := range attempts {
			if a.Inputs != nil && !slices.Equal(a.Inputs, from.tx.Inputs) {
				all = false // nothing here has what was in the others
			}
			add(git(ctx, from.repo, "rev-parse", "--verify", a.Base+"^{tree}"))
			add(mergedTree(ctx, from.repo, a.Base, a.Head))
		}
	}
	of(from.tx, from.events, false)
	if from.tx.Reverts != "" {
		reg, _, err := from.c.Load(ctx)
		if err != nil {
			return nil, false, fmt.Errorf("read the coordinator: %w", err)
		}
		x, held := reg.Find(from.tx.Reverts)
		if held && !slices.Equal(x.Inputs, from.tx.Inputs) {
			return nil, false, nil
		}
		if !held {
			if x, err = findAnywhere(ctx, from.c, reg, from.tx.Reverts); errors.Is(err, registry.ErrNotFound) {
				return nil, false, nil
			} else if err != nil {
				return nil, false, err
			}
		}
		events, err := from.c.Events(ctx, x.ID)
		if err != nil {
			return nil, false, err
		}
		events = attemptEvents(events)
		// The history does not have the inputs of a transaction, nor whether it
		// was retried. Its journal says both, if each attempt says its inputs.
		if !held && slices.ContainsFunc(events, func(e coord.Event) bool {
			var a approval
			return e.Type == eventApprovalChecked && (json.Unmarshal([]byte(e.IDValue), &a) != nil || a.Inputs == nil)
		}) {
			return nil, false, nil
		}
		of(x, events, !held)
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
		side, _, err := from.load(ctx, tree, filepath.Join(from.tmp, fmt.Sprintf("earlier-%d", i)))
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
// after init. Nothing is planned in it.
func (from applications) load(ctx context.Context, tree, checkout string) (discover.Side, *engine.Dir, error) {
	files, err := from.stage(ctx, tree, checkout)
	if err != nil {
		return discover.Side{}, nil, err
	}
	return from.start(ctx, files, checkout)
}

// stage makes the checkout, with every check that comes before init.
func (from applications) stage(ctx context.Context, tree, checkout string) (conversions, error) {
	files, err := from.plan.extract(ctx, from.repo, tree, checkout, "an earlier configuration")
	if err != nil {
		return nil, err
	}
	if err := stagedRoot(checkout, from.rootDir); err != nil {
		return nil, err
	}
	if err := copyInputs(from.dir, filepath.Join(checkout, from.rootDir), from.inputs); err != nil {
		return nil, err
	}
	if err := supported(checkout, from.rootDir, from.tofu); err != nil {
		return nil, err
	}
	return files, files.configuration(checkout, from.rootDir)
}

// start initializes a checkout of stage.
func (from applications) start(ctx context.Context, files conversions, checkout string) (discover.Side, *engine.Dir, error) {
	none, root := discover.Side{}, filepath.Join(checkout, from.rootDir)
	var alone *engine.Isolated
	if from.apart != nil {
		alone = &engine.Isolated{Settings: from.apart, Tree: checkout}
	}
	dir, _, err := privateApart(ctx, alone, from.binary, root, cmpOr(from.workspace, "default"), from.snapshot, selections{side: "an earlier configuration", others: from.others, logf: from.plan.logf})
	if err != nil {
		return none, nil, err
	}
	cfg, err := readsPointer(checkout, from.rootDir, from.tofu)
	if err != nil {
		return none, nil, err
	}
	if err := files.configuration(checkout, modules(cfg)...); err != nil {
		return none, nil, err
	}
	return discover.Side{Config: cfg, Checkout: checkout, Root: from.rootDir, Workspace: from.workspace}, dir, nil
}

// withOtherSettings returns those of the addresses at which a plan did not read
// what the state has (read) at which the change gives the provider that the state names
// other settings (DESIGN.md 13.1, "Another provider"). Where the plan creates
// an object at one of them, the state has another one that may be alive, and
// the write says so (discover.Write.Again). Where the plan changes or destroys
// what it read there, that can be another object, and the write says that
// (discover.Write.Other). It does so as well for the instances that the change
// gives another provider.
//
// Only a difference that the two configurations show counts here. Where they do
// not say all of the settings, as with a value from a resource, an object that
// was not found is taken for one that somebody deleted, as it always was. A
// rollback (careful) is not reviewed like a change, and destroys what another
// change made: there a write of what was read counts as Other also where the
// settings are not all said.
func withOtherSettings(found *discover.Result, base, head discover.Side, data []byte, read []string, tofu, careful bool) ([]string, error) {
	made, _, err := state.Providers(data)
	if err != nil {
		return nil, err
	}
	differ, untold := map[state.Provider]bool{}, map[state.Provider]bool{}
	other := func(address string) bool {
		p, ok := made[address]
		if !ok || builtIn(p.Source) {
			return false
		}
		if _, asked := differ[p]; !asked {
			before, all := settingsOn(base, p, tofu)
			after, too := settingsOn(head, p, tofu)
			differ[p], untold[p] = !maps.Equal(before, after), !all || !too
		}
		return differ[p]
	}
	for i, w := range found.Writes {
		was := cmpOr(w.Previous, w.Address)
		away := other(was)
		switch {
		case w.Deposed != "":
		case w.Action == "create":
			found.Writes[i].Again = w.Again || away
		case w.Action == "forget" || !slices.Contains(read, w.Address) && !slices.Contains(read, was):
			// It touches no object, or what was read is what the state has.
		default:
			found.Writes[i].Other = away || careful && untold[made[was]] || slices.Contains(found.Rebound, w.Address)
		}
	}
	at := map[string]string{} // where the state has what moves
	for _, m := range found.Moves {
		at[m.To] = m.From
	}
	return filter(read, func(a string) bool { return other(cmpOr(at[a], a)) }), nil
}

// anotherObject is what the notes of a plan say about an object that was found.
const anotherObject = "Where it changes, replaces, or destroys a resource, look whether that is the right object: " +
	"what was found may be another one with the same ID, in the other region or account."

// readWithOtherSettings is the note for withOtherSettings. Nobody need have changed
// anything: the object may be where the provider looked before.
func readWithOtherSettings(addresses []string) report.Finding {
	return report.Finding{
		Code: "DRIFT_IN_RANGE", Addresses: addresses,
		Message: "This change gives the provider of these resources other settings, which can be another region or account, " +
			"and what was read with them is not what the state has. The plan is made from what was read. " +
			"Where it creates a resource, the provider did not find the object: it may still exist where the provider looked before, " +
			"nothing destroys it, and it is not in the state any more when the plan is applied. " + anotherObject,
	}
}

// notMade returns the addresses at which a plan was to create an object in
// place of one that the state has and that reading did not find, and at which
// the engine left nothing: the creation failed, or the engine did not come to
// it. ours is the state of the engine, and open are the addresses that are left
// out of a commit already. The state is to keep what it has there: the old
// object may be where the provider looked before, no new one takes its place,
// and an entry too many is read again by the next plan (DESIGN.md 13.7, "The
// name of the provider").
func (p *prepared) notMade(ours []byte, open []string) ([]string, error) {
	was, err := state.Addresses(p.snapshot)
	if err != nil {
		return nil, err
	}
	is, err := state.Addresses(ours)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, w := range p.found.Writes {
		if w.Action == "create" && w.Deposed == "" && slices.Contains(was, cmpOr(w.Previous, w.Address)) && !slices.Contains(is, w.Address) && !slices.Contains(open, w.Address) {
			out = append(out, w.Address)
		}
	}
	return out, nil
}

// afterApply returns the findings of a plan as they hold once its apply has
// ended: where nothing was created (unmade), the entry is still in the state,
// and a note that says that it goes would not be true.
func afterApply(findings []report.Finding, unmade []string) []report.Finding {
	if len(unmade) == 0 {
		return findings
	}
	goes := []string{readElsewhere(nil).Message, readWithOtherSettings(nil).Message, goesElsewhere(nil, false).Message, goesElsewhere(nil, true).Message}
	var out []report.Finding
	for _, f := range findings {
		if slices.Contains(goes, f.Message) {
			if f.Addresses = without(f.Addresses, unmade); len(f.Addresses) == 0 {
				continue
			}
		}
		out = append(out, f)
	}
	return append(out, report.Finding{
		Code: "DRIFT_IN_RANGE", Addresses: unmade,
		Message: "Reading these resources before the apply found no object, and the apply did not create the new ones. The state keeps its entries. " +
			"Where the change gives them another provider configuration, or their provider other settings, " +
			"the objects may still be where the provider looked before. " +
			"Where the change is applied again and creates them, the new objects take the place of the entries.",
	})
}

// otherObject is the note for what recover read with another provider, or with
// other settings, and did not take (entries).
func otherObject(addresses []string) report.Finding {
	return report.Finding{
		Code: "DRIFT_IN_RANGE", Addresses: addresses,
		Message: "Reading these resources again found something else than the state has, and the log has no sign that the change began there. The change gives them " +
			"another provider configuration than the state names, or that one other settings, or tfbraid could not tell whether it does. " +
			"So what was found can be another object with the same ID, in another region or account, and the state keeps the entries that it had. " +
			"Where the change is applied again, it is planned from what the provider finds then.",
	}
}
