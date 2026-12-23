package tx

import (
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
}

// rounds runs steps 2 to 5 of DESIGN.md 13.1. in has the plans of base and head
// without refresh; rounds computes what differs, plans that with refresh, and
// derives the footprint. If the refresh shows that the plans without refresh
// read values that are out of date, it brings the private state up to what the
// real objects are and starts again from the two plans.
//
// read are the addresses whose real object a round found changed and whose
// values the plan depends on. stale is empty unless the last round allowed was
// out of date, too: then found must not be used.
func (pl planner) rounds(ctx context.Context, in *discover.Input) (found discover.Result, read, stale []string, err error) {
	logf := pl.opt.logf
	final := filepath.Join(pl.tmp, "final.plan")
	var targets, own []string // of the rounds so far
	for round := 1; ; round++ {
		if in.Delta, err = discover.Diff(*in); err != nil {
			return found, nil, nil, err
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
			in.Final, err = pl.plan(ctx, pl.head, final, engine.PlanOptions{Refresh: true})
		case len(in.Delta.Targets) > 0:
			logf("planning %d resources with refresh", len(in.Delta.Targets))
			in.Final, err = pl.plan(ctx, pl.head, final, engine.PlanOptions{Refresh: true, Targets: in.Delta.Targets})
		}
		if err != nil {
			return found, nil, nil, err
		}
		if found, err = discover.Footprint(*in); err != nil {
			return found, nil, nil, err
		}
		var now []string
		if now, err = discover.Stale(found); err != nil {
			return found, nil, nil, err
		}
		for _, address := range now {
			// The others change only in the plan with refresh, and are
			// among its writes.
			if slices.Contains(found.Drift, address) {
				read = union(read, []string{address})
			}
		}
		if len(now) == 0 || in.Delta.Exclusive != "" {
			// In line. A change that needs the whole state is in line as it
			// is: its plan with refresh covers every resource, and nothing
			// that it could have missed is outside its footprint.
			return found, read, nil, nil
		}
		if round == maxRounds {
			return found, read, now, nil
		}
		logf("%d resources that the plan depends on were changed outside tfbraid: planning again from what they are now (round %d of %d)",
			len(now), round+1, maxRounds)
		if err := pl.refresh(ctx, in.Delta.Targets); err != nil {
			return found, nil, nil, err
		}
		in.Drifted = union(in.Drifted, found.Drift)
		if err := pl.withoutRefresh(ctx, in); err != nil {
			return found, nil, nil, err
		}
	}
}

// refresh writes what the real objects at the targets, and at what these
// depend on, are now to the private state of both workspaces. Those are the
// objects that the plan with refresh has read. The shared state is not
// touched: only a commit writes it (DESIGN.md 13.7).
//
// The real objects are read once, in the head workspace, and base gets a copy
// of the result: the two plans must start from one state (3.1), and the base
// configuration may lack a target.
func (pl planner) refresh(ctx context.Context, targets []string) error {
	if err := pl.head.Refresh(ctx, targets); err != nil {
		return fmt.Errorf("read the real resources: %w", err)
	}
	if pl.base == nil {
		return nil
	}
	state, err := os.ReadFile(statePath(pl.head.Path, pl.workspace))
	if errors.Is(err, os.ErrNotExist) {
		return nil // nothing was ever applied, so there was nothing to read
	}
	if err != nil {
		return err
	}
	return os.WriteFile(statePath(pl.base.Path, pl.workspace), state, 0o600)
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
	return planAndShow(ctx, dir, file, opt)
}

// union returns the strings of both lists, sorted and once each.
func union(a, b []string) []string {
	out := slices.Concat(a, b)
	slices.Sort(out)
	return slices.Compact(out)
}
