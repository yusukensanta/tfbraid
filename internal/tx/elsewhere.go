package tx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// This file is about an object that reconcile does not find, or finds changed,
// where the base branch gives its provider other settings than those that the
// object was last read with, as after such a change was merged without an apply
// (DESIGN.md 13.9, "Other settings of a provider"). The provider then looked in
// another place, and what it says there is no reason to take the entry out.

// maxEarlier is with how many different settings reconcile reads an address.
const maxEarlier = 10

// lookBack is what reconcile finds the earlier configurations with, and a plan
// and recover for an object that they do not find (missing.go).
type lookBack struct {
	from     applications // where they are loaded, and with which state
	base     string       // the commit that is compared, and its tree
	tree     string
	now      discover.Side
	reg      registry.Registry
	seq      int64
	verified []coord.Verification
	own      []string // transactions that count although they hold what they wrote (PlanOptions.builds)
	drift    []string // every address at which this run found drift
	// under is the address that the state has an object under, where the base
	// branch moves it.
	under map[string]string
	// again reads the addresses once more as the base branch has them, and
	// returns the state with what was read. It writes nothing that is shared.
	again func(ctx context.Context, addresses []string) ([]byte, error)

	made   map[string]state.Provider
	views  map[int]*view
	writes map[string][]coord.Write // by transaction, like the next two
	trees  map[string][]string      // what applied returned
	whole  map[string]bool
	sides  map[string]*earlierSide // by tree
	// commits has the tree of a commit of the base branch, and "" for another.
	commits map[string]string
	// blind are, by address, the trees that say nothing of it.
	blind map[string][]string
	// oldest are the addresses of which the log knows no more than what its
	// oldest transaction started from, which can be from after the object was
	// last read (earlier).
	oldest map[string]bool
}

// reading is an address to read with an earlier configuration: with the first of
// the trees that can be initialized, for they all have the same settings.
type reading struct {
	address string
	trees   []string
}

// elsewhere returns those of the drifted addresses whose entries have to stay:
// the object is still there with an earlier configuration, or nobody can tell.
// uncompared are the others of which nothing is known from before the log: they
// are compared with its oldest transaction, if there is one, and believed.
//
// An earlier configuration is asked in two steps. If it gives the provider the
// settings that the base branch gives it, it looked in the same place: its files
// say that, and nothing runs. If it does not, or if that cannot be told, the
// object is read with it.
func (l *lookBack) elsewhere(ctx context.Context, drifted []string) (away, uncompared []string, err error) {
	if l.made, _, err = state.Providers(l.from.snapshot); err != nil {
		return nil, nil, err
	}
	l.remember()
	keep := map[string]bool{}
	var readings []reading
	for _, a := range drifted {
		if made, ok := l.made[l.entry(a)]; !ok || builtIn(made.Source) {
			continue
		}
		more, known, stays, err := l.places(ctx, a)
		switch {
		case err != nil:
			return nil, nil, err
		case stays != "":
			l.from.plan.logf("%s: %s, so nothing says where its object is: its entry stays", a, stays)
			keep[a] = true
		case !known || l.oldest[a]:
			uncompared = append(uncompared, a)
		}
		readings = append(readings, more...)
	}
	// One reason to keep an entry is enough.
	for len(readings) > 0 {
		readings = slices.DeleteFunc(readings, func(r reading) bool { return keep[r.address] })
		if len(readings) == 0 {
			break
		}
		var e *earlierSide
		for _, tree := range readings[0].trees {
			if e = l.checkout(ctx, tree); l.start(ctx, e) == nil {
				break
			}
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if e.err != nil {
			keep[readings[0].address] = true
			continue
		}
		// By provider, as one that refuses says nothing about the others.
		made := l.made[l.entry(readings[0].address)]
		var together []string
		readings = slices.DeleteFunc(readings, func(r reading) bool {
			with := slices.Contains(r.trees, e.tree) && l.made[l.entry(r.address)] == made && !slices.Contains(together, r.address)
			if with {
				together = append(together, r.address)
			}
			return with
		})
		found, err := l.alive(ctx, e, together)
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if err != nil {
			l.from.plan.logf("warning: %d resources could not be read with an earlier configuration of their provider, so nothing says whether they are there: %v", len(together), err)
			found = together
		}
		for _, a := range found {
			keep[a] = true
		}
	}
	return filter(drifted, func(a string) bool { return keep[a] }), filter(uncompared, func(a string) bool { return !keep[a] }), nil
}

func (l *lookBack) remember() {
	l.views, l.writes, l.trees = map[int]*view{}, map[string][]coord.Write{}, map[string][]string{}
	l.whole, l.sides, l.blind = map[string]bool{}, map[string]*earlierSide{}, map[string][]string{}
	l.commits, l.oldest = map[string]string{}, map[string]bool{}
}

// entry is the address that the state has an object under.
func (l *lookBack) entry(address string) string { return cmpOr(l.under[address], address) }

// places returns with which earlier settings an address has to be read, one
// reading for each that is different. known is false if nothing earlier is
// known. stays says why no reading would tell, if that is so: tfbraid's own
// words, for the log.
func (l *lookBack) places(ctx context.Context, address string) (readings []reading, known bool, stays string, err error) {
	here, _ := l.place(l.now, address)
	if here.twice {
		return nil, true, namedTwice, nil
	}
	different := map[string]int{} // by key, the index in readings
	var asked []string
	for {
		trees, since, some, all, err := l.earlier(ctx, address)
		if err != nil {
			return nil, false, "", err
		}
		known = some
		if !all {
			return nil, known, "not every configuration that it can have been read with is known", nil
		}
		if unsteady, err := l.unsteady(ctx, here.Place, since, address); err != nil || unsteady {
			return nil, known, changedSince, err
		}
		silent := false
		for _, tree := range without(trees, asked) {
			asked = append(asked, tree)
			e := l.checkout(ctx, tree)
			there, sure := earlierPlace{}, false
			if e.err == nil {
				if there, sure = l.placeIn(e, address); !sure && l.start(ctx, e) == nil {
					there, _ = l.placeIn(e, address)
				}
			}
			if ctx.Err() != nil {
				return nil, known, "", ctx.Err()
			}
			if e.err != nil {
				l.from.plan.logf("warning: an earlier configuration cannot be read: %v", e.err)
				return nil, known, "an earlier configuration cannot be read", nil
			}
			if there.silent {
				l.blind[address], silent = append(l.blind[address], tree), true
				continue
			}
			if unsteady, err := l.unsteady(ctx, there.Place, since, address); err != nil || unsteady {
				return nil, known, changedSince, err
			}
			if there.sameAs(here) {
				continue
			}
			if there.twice {
				return nil, known, namedTwice, nil
			}
			key := there.key(tree)
			i, seen := different[key]
			if !seen {
				i = len(readings)
				different[key], readings = i, append(readings, reading{address: address})
			}
			readings[i].trees = append(readings[i].trees, tree)
		}
		if silent {
			continue // what was before it is asked in its place
		}
		if len(readings) > maxEarlier {
			return nil, known, fmt.Sprintf("its provider had more than %d different settings", maxEarlier), nil
		}
		return readings, known, "", nil
	}
}

// Why no reading would tell, for the log.
const (
	changedSince = "its provider gets settings from a resource that may have changed since"
	namedTwice   = "a module has two names for the source of its provider in required_providers, and an engine then reads with either"
)

// earlierPlace is where a configuration looks for the object at an address.
type earlierPlace struct {
	discover.Place
	source string
	each   bool // one of the instances of a provider with for_each
	// silent: the configuration has neither the resource nor settings for its
	// provider. No object was found with it, and what it would find is not
	// believed (notBelieved).
	silent bool
	// twice: a module on the way names the provider twice (Config.NamedTwice).
	twice bool
}

// sameAs reports whether two configurations are known to look in one place.
func (p earlierPlace) sameAs(o earlierPlace) bool {
	return p.All && o.All && !p.each && !o.each && p.source == o.source && maps.Equal(p.Told, o.Told)
}

// key is the same for two trees that look in one place, as far as that can be
// told without reading: where a tree has something that cannot be read here, it
// is by itself.
func (p earlierPlace) key(tree string) string {
	if !p.Unseen {
		tree = ""
	}
	told, _ := json.Marshal([]any{p.source, p.each, p.All, p.Told, tree}) // a map in the order of its keys
	return string(told)
}

// placeIn returns where an earlier configuration looks. sure is false where only
// init can tell, for it brings a module.
func (l *lookBack) placeIn(e *earlierSide, address string) (place earlierPlace, sure bool) {
	place, has := l.place(e.side, address)
	return place, e.all || e.dir != nil || has && place.All
}

// place returns where a side looks for the object at an address, and whether it
// is known to have the resource.
func (l *lookBack) place(s discover.Side, address string) (place earlierPlace, has bool) {
	p, has, known := s.Config.Provider(l.entry(address), l.from.tofu)
	if !has && l.entry(address) != address { // the base branch has it under the new one
		p, has, known = s.Config.Provider(address, l.from.tofu)
	}
	switch {
	case !known:
		p = discover.Provider{Module: "?"} // no side says anything of it
	case !has:
		made := l.made[l.entry(address)]
		source := inRegistry(made.Source, l.from.tofu, func(name string) bool { return s.Config.Requires(name, l.from.tofu) })
		p = discover.Provider{Module: made.Module, Source: source, Alias: made.Alias, ForEach: made.Key != ""}
	}
	place = earlierPlace{Place: withValues(s).Place(p, l.from.tofu), source: p.Source, each: p.ForEach}
	// Without the module that has the block, the configuration has nothing of it
	// either: a change brought it.
	came := known && !has && s.Config[p.Module] == nil
	place.silent = !has && place.All && len(place.Told) == 0 || came
	place.twice = known && (s.Config.NamedTwice(p, address, l.from.tofu) || s.Config.NamedTwice(p, l.entry(address), l.from.tofu))
	return place, has && known
}

// alive reads the addresses with an earlier configuration, and returns those at
// which that finds an object which the base branch does not find, or finds
// otherwise: there is one in the old place. An object that both read alike is
// one, and somebody changed it.
func (l *lookBack) alive(ctx context.Context, e *earlierSide, addresses []string) ([]string, error) {
	var entries []string
	for _, a := range addresses {
		entries = append(entries, l.entry(a))
	}
	l.from.plan.logf("reading %d resources with the settings that their provider had before", len(entries))
	if err := e.dir.Refresh(ctx, entries); err != nil {
		return nil, err
	}
	old, err := readState(e.dir.Path, statePath(e.dir.Path, cmpOr(l.from.workspace, "default")))
	if err != nil {
		return nil, err
	}
	there, err := state.Addresses(old)
	if err != nil {
		return nil, err
	}
	left := filter(addresses, func(a string) bool { return slices.Contains(there, l.entry(a)) })
	if len(left) == 0 {
		return nil, nil
	}
	now, err := l.again(ctx, left)
	if err != nil {
		return nil, err
	}
	moved := func(a string) bool { return l.entry(a) != a } // cannot be compared
	differ, err := state.Changed(old, now, filter(left, func(a string) bool { return !moved(a) }), discover.SameButEmpty)
	return append(filter(left, moved), differ...), err
}

// readAgain reads addresses once more in the private workspace of a run, and
// puts its state back: whatever comes after starts from the snapshot, as before.
func (w *reconcileWorkspace) readAgain(ctx context.Context, root, workspace string, addresses []string) ([]byte, error) {
	err := w.private.Refresh(ctx, w.bothAddresses(addresses))
	var read []byte
	if err == nil {
		read, err = readState(w.private.Path, w.stateFile)
	}
	return read, errors.Join(err, replaceState(root, workspace, w.snapshot))
}

// staysElsewhere is the finding for the entries that reconcile keeps
// (lookBack.elsewhere). Every run has it until a person or the object itself
// settles it.
func staysElsewhere(addresses []string) report.Finding {
	return report.Finding{
		Code: "STATE_DRIFT", Blocking: true, Addresses: addresses, Cause: &report.Cause{Kind: "unknown"},
		NextActions: []report.Action{{Action: "ask_human"}},
		Message: "Reading these resources as the base branch says found no object, or not what the state has. But the base branch gives them another provider " +
			"configuration, or their provider other settings, than they were last read with, such as another region or account, or nothing says whether it does. " +
			"With the earlier configuration the objects are still there, or could not be looked for. So the state keeps its entries, and every run reports them until that is settled. " +
			"Look first where the objects are, with the provider and the settings from before. " +
			"If they are there and are to stay, put those settings back, or give the resources a provider configuration that has them. " +
			"If they are gone, or the base branch is to have others in the new place, run reconcile again with -accept-loss <address> for each of them: " +
			"the state then follows what the base branch finds. An object that is still in the old place stays there, in no state.",
	}
}

// keptInConfig is what CONFIG_DRIFT says at the addresses of staysElsewhere.
const keptInConfig = "The configuration of the base branch and what it finds of these resources differ. The state keeps its entries, for the objects may be " +
	"where the provider looked before: see STATE_DRIFT for the same resources. \"tfbraid reconcile -apply\" leaves them alone until that is settled."

// writesAtKept is the finding of a repair whose plan writes where reconcile
// keeps an entry, as for what another resource depends on. Nothing is reserved.
func writesAtKept(addresses []string) report.Finding {
	return report.Finding{
		Code: "STATE_DRIFT", Blocking: true, Addresses: addresses, NextActions: []report.Action{{Action: "ask_human"}},
		Message: "The plan of the repair writes at these resources as well, whose entries the state keeps because the objects may be where their provider looked before. " +
			"It would create others in the new place, or change what is there. Nothing of the repair was reserved or applied. " +
			"Look first where the objects are, and settle that. Or run reconcile again with -accept-loss <address> for each of them.",
	}
}

// refusedLoss is the error for an address that -accept-loss names and that the
// run did not keep.
func refusedLoss(accepted, away []string) error {
	for _, a := range accepted {
		if !slices.Contains(away, a) {
			return fmt.Errorf("-accept-loss %s: this run keeps no entry there, so there is nothing to accept. Give the address as the finding STATE_DRIFT has it. Nothing was changed", a)
		}
	}
	return nil
}

// neverCompared is what STATE_DRIFT says beside where entries went out of the
// state and the log had no earlier configuration.
const neverCompared = " The provider did not find these. Nothing in the log says with which settings it found them before, so nothing was compared, but for what its oldest transaction started from, if there is one: " +
	"if the settings of the provider were changed lately, look whether the objects are where it looked before."
