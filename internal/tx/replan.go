package tx

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	tfjson "github.com/hashicorp/terraform-json"
	"golang.org/x/sync/errgroup"

	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// maxRounds is how often a change is planned in all when the plans turn out to
// be made from values that the real objects no longer have: the first time and
// two repeats (DESIGN.md 13.1 step 5).
const maxRounds = 3

// planner makes the plans of a change in its two private workspaces.
type planner struct {
	opt       PlanOptions
	tmp       string
	workspace string
	// base is nil if the base has no such root module.
	base, head *engine.Dir
	// observed is head with its calls sent through the proxy, for the plan that
	// reads the real objects; nil without the proxy.
	observed *engine.Dir
	// rebound are the instances that the change gives another provider
	// configuration (rebound). They are targets in every round.
	rebound []string
}

// readings is what the rounds of planning learned when they read the real
// objects.
type readings struct {
	// read are the addresses whose real object a round found changed and whose
	// values the plan depended on in that round: those of the finding
	// DRIFT_IN_RANGE.
	read []string
	// changed are all that any round found changed, whether the plan depends
	// on them or not. form are all whose object a round found in the state in
	// another form than the provider reads it, a null value against an empty
	// collection (discover.RepresentationOnly). An address can be in both:
	// then it was changed.
	changed, form []string
	// stale is empty unless the last round allowed was out of date, too: then
	// what was found must not be used.
	stale []string
}

// rounds runs steps 2 to 5 of DESIGN.md 13.1. in has the plans of base and head
// without refresh; rounds computes what differs, plans that with refresh, and
// derives the footprint. If the refresh shows that the plans without refresh
// read values that are out of date, it brings the private state up to what the
// real objects are and starts again from the two plans. That holds for a
// difference of representation only as well: a configuration can tell null
// from an empty collection.
func (pl planner) rounds(ctx context.Context, in *discover.Input) (found discover.Result, got readings, err error) {
	logf := pl.opt.logf
	final := filepath.Join(pl.tmp, "final.plan")
	targets, own := pl.rebound, pl.rebound // of the rounds so far
	in.Rebound = pl.rebound
	reading := cmp.Or(pl.observed, pl.head)
	for round := 1; ; round++ {
		if in.Delta, err = discover.Diff(*in); err != nil {
			return found, readings{}, err
		}
		// A repeat never drops a target. When the refreshed state makes the
		// base plan change a resource, what reads it can be planned with a
		// value that is not known yet in base and head alike, and then a
		// change of this pull request looks like the base's. Diff finds such
		// a change where the configuration shows that it is this change's
		// (13.1 step 2); a round that found it by its values is the better
		// witness. So what any round took for this change's own stays that,
		// and only the rest is kept for an earlier attempt's sake.
		targets = union(targets, in.Delta.Targets)
		own = union(own, slices.DeleteFunc(slices.Clone(in.Delta.Targets), func(a string) bool { return slices.Contains(in.Delta.Kept, a) }))
		in.Delta.Targets = targets
		in.Delta.Kept = slices.DeleteFunc(slices.Clone(targets), func(a string) bool { return slices.Contains(own, a) })
		in.Final = nil
		switch {
		case in.Delta.Exclusive != "":
			logf("planning everything with refresh: %s", in.Delta.Exclusive)
			in.Final, err = pl.plan(ctx, reading, final, engine.PlanOptions{Refresh: true})
		case len(in.Delta.Targets) > 0:
			logf("planning %d resources with refresh", len(in.Delta.Targets))
			in.Final, err = pl.plan(ctx, reading, final, engine.PlanOptions{Refresh: true, Targets: in.Delta.Targets})
		}
		if err != nil {
			return found, readings{}, err
		}
		if found, err = discover.Footprint(*in); err != nil {
			return found, readings{}, err
		}
		var now []string
		if now, err = discover.Stale(found); err != nil {
			return found, readings{}, err
		}
		form := func(a string) bool { return slices.Contains(found.RepresentationOnly, a) }
		got.form = union(got.form, found.RepresentationOnly)
		got.changed = union(got.changed, filter(found.Drift, func(a string) bool { return !form(a) }))
		// What makes this round out of date, by what the engine said of it.
		var changed, same, elsewhere, appeared []string
		for _, address := range now {
			switch {
			case !slices.Contains(found.Drift, address):
				// It changes only in the plan with refresh, and is among
				// its writes.
				appeared = append(appeared, address)
			case form(address):
				same = append(same, address)
			case slices.Contains(pl.rebound, address):
				elsewhere = append(elsewhere, address)
			default:
				changed = append(changed, address)
			}
		}
		got.read = union(got.read, union(changed, elsewhere))
		if len(now) == 0 || in.Delta.Exclusive != "" {
			// In line. A change that needs the whole state is in line as it
			// is: its plan with refresh covers every resource, and nothing
			// that it could have missed is outside its footprint.
			return found, got, nil
		}
		if round == maxRounds {
			got.stale = now
			return found, got, nil
		}
		// Each line says what the engine said, and no more. A write that only
		// the plan with refresh has can follow from an object that was changed
		// outside, from one that reads back in another form, or from a data
		// source: it is not said to be changed outside.
		if len(changed) > 0 {
			logf("%d resources that the plan depends on were changed outside tfbraid: planning again from what they are now (round %d of %d)",
				len(changed), round+1, maxRounds)
		}
		if len(elsewhere) > 0 {
			logf("%d resources are not what the state has when they are read through the provider that the change gives them: planning again from what was read (round %d of %d)",
				len(elsewhere), round+1, maxRounds)
		}
		if len(same) > 0 {
			logf("%d resources that the plan depends on read back in another form than the state has them, a null value against an empty collection, "+
				"which a configuration can tell apart: planning again from what is read now (round %d of %d)", len(same), round+1, maxRounds)
		}
		if len(appeared) > 0 {
			logf("%d resources change only in the plan that read the real objects: planning again from what is read now (round %d of %d)",
				len(appeared), round+1, maxRounds)
		}
		// The refresh reads the objects a second time. One that the plan found
		// in another form only can have been changed in between: the next
		// round finds the private state in line with it and lists nothing, so
		// this is where it is seen.
		var late []string
		if late, err = pl.refresh(ctx, in.Delta.Targets, found.RepresentationOnly); err != nil {
			return found, readings{}, err
		}
		if len(late) > 0 {
			logf("%d resources that read back in another form only were changed outside tfbraid before they were read again", len(late))
			got.changed = union(got.changed, late)
			got.read = union(got.read, filter(late, func(a string) bool { return slices.Contains(same, a) }))
		}
		in.Drifted = union(in.Drifted, union(broughtBack(found), late))
		if err := pl.withoutRefresh(ctx, in); err != nil {
			return found, readings{}, err
		}
	}
}

// broughtBack returns the addresses of a round at which a write of a later
// round keeps the label "drift" (discover.Input, "Drifted"): where the real
// object was found changed. Where the difference was one of representation
// only, the address is among them only if this round has a write there that
// came from reading the object, as with a provider that plans a change for
// such a difference. A write that the base branch had planned before stays
// "pending": nothing about the object brought it.
func broughtBack(found discover.Result) []string {
	return filter(found.Drift, func(a string) bool {
		return !slices.Contains(found.RepresentationOnly, a) ||
			slices.ContainsFunc(found.Writes, func(w discover.Write) bool { return w.Address == a && w.Origin == "drift" })
	})
}

// refresh writes what the real objects at the targets, and at what these
// depend on, are now to the private state of both workspaces. Those are the
// objects that the plan with refresh has read. The shared state is not
// touched: only a commit writes it (DESIGN.md 13.7).
//
// The real objects are read once, in the head workspace, and base gets a copy
// of the result: the two plans must start from one state (3.1), and the base
// configuration may lack a target.
//
// form are the addresses at which that plan found a difference of
// representation only. refresh returns those of them at which the state after
// the refresh is not what it was before, null and empty collections apart: the
// object was changed, or is gone, since the plan read it.
func (pl planner) refresh(ctx context.Context, targets, form []string) (changed []string, err error) {
	file := statePath(pl.head.Path, pl.workspace)
	var before []byte
	if len(form) > 0 {
		if before, err = readState(pl.head.Path, file); err != nil {
			return nil, err // the plan found objects in it
		}
	}
	if err := pl.head.Refresh(ctx, targets); err != nil {
		return nil, fmt.Errorf("read the real resources: %w", err)
	}
	after, err := readState(pl.head.Path, file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // nothing was ever applied, so there was nothing to read
	}
	if err != nil {
		return nil, err
	}
	if len(form) > 0 {
		if changed, err = state.Changed(before, after, form, discover.SameButEmpty); err != nil {
			return nil, err
		}
	}
	if pl.base == nil {
		return changed, nil
	}
	return changed, replaceState(pl.base.Path, pl.workspace, after)
}

// withoutRefresh makes the plans of base and head again, from the private
// state as it is now.
func (pl planner) withoutRefresh(ctx context.Context, in *discover.Input) error {
	sides := []struct {
		name string
		dir  *engine.Dir
		plan **tfjson.Plan
	}{{"base", pl.base, &in.Base}, {"head", pl.head, &in.Head}}
	g, gctx := errgroup.WithContext(ctx)
	for _, side := range sides {
		if side.dir == nil {
			continue
		}
		g.Go(func() error {
			pl.opt.logf("planning %s", side.name)
			plan, err := pl.plan(gctx, side.dir, filepath.Join(pl.tmp, side.name+".plan"), engine.PlanOptions{})
			if err != nil {
				return fmt.Errorf("%s: %w", side.name, err)
			}
			*side.plan = plan
			return nil
		})
	}
	return g.Wait()
}

// plan is planAndShow for a file that an earlier round may have written.
func (pl planner) plan(ctx context.Context, dir *engine.Dir, file string, opt engine.PlanOptions) (*tfjson.Plan, error) {
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// Only the plan goes through the proxy: show needs none of it, and what an
	// engine is given is given to what it starts.
	if dir != pl.observed {
		return planAndShow(ctx, dir, file, opt)
	}
	// The plan behind the proxy ends: after this, no certificate of the run is
	// good, and no call of it could succeed.
	bounded, cancel := context.WithTimeout(ctx, observedPlanBound)
	defer cancel()
	plan, err := planThenShow(bounded, dir, pl.head, file, opt)
	if err != nil && ctx.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded) {
		err = errtext.Errorf("proxy: observe: the plan did not end in the time that the certificates of the proxy are good for, and was stopped: %w", err)
	}
	return plan, err
}

// union returns the strings of both lists, sorted and once each.
func union(a, b []string) []string {
	out := slices.Concat(a, b)
	slices.Sort(out)
	return slices.Compact(out)
}
