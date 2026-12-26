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
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// This file is about an object that reconcile does not find, or finds changed,
// where the base branch gives its provider other settings than those that the
// object was last read with, as after such a change was merged without an apply
// (DESIGN.md 13.9, "Other settings of a provider"). The provider then looked in
// another place, and what it says there is no reason to take the entry out.

// maxEarlier is how many different trees reconcile compares an address with.
const maxEarlier = 10

// lookBack is what reconcile finds the earlier configurations with.
type lookBack struct {
	from     applications // where they are loaded, and with which state
	base     string       // the commit that is compared, and its tree
	tree     string
	now      discover.Side
	reg      registry.Registry
	seq      int64
	verified []coord.Verification
	// under is the address that the state has an object under, where the base
	// branch moves it.
	under map[string]string
	// again reads the addresses once more as the base branch has them, and
	// returns the state with what was read. It writes nothing that is shared.
	again func(ctx context.Context, addresses []string) ([]byte, error)

	made   map[string]state.Provider
	views  map[int]*view
	writes map[string][]coord.Write
	trees  map[string][]string // by transaction: what earlier returned
	whole  map[string]bool
	// blind are, by address, the trees that say nothing of it (ask).
	blind map[string][]string
}

// view is the log after a verification.
type view struct {
	txs   []registry.Tx
	whole bool // the history has all of them
}

// elsewhere returns those of the drifted addresses whose entries have to stay:
// the object is still there with an earlier configuration, or nobody can tell.
// uncompared are those for which nothing earlier is known at all. They are
// believed.
//
// An earlier configuration is asked in two steps. If it gives the provider the
// settings that the base branch gives it, it looked in the same place. If it
// does not, or if that cannot be told, the object is read with it.
func (l *lookBack) elsewhere(ctx context.Context, drifted []string) (away, uncompared []string, err error) {
	if l.made, _, err = state.Providers(l.from.snapshot); err != nil {
		return nil, nil, err
	}
	l.views, l.writes, l.trees, l.whole = map[int]*view{}, map[string][]coord.Write{}, map[string][]string{}, map[string]bool{}
	l.blind = map[string][]string{}
	keep, asked := map[string]bool{}, map[string][]string{}
	checkouts := 0
	for open := drifted; len(open) > 0; {
		asks := map[string][]string{} // the addresses to ask a tree about
		var order, again []string
		for _, a := range open {
			if made, ok := l.made[l.entry(a)]; !ok || builtIn(made.Source) {
				continue
			}
			trees, known, all, err := l.earlier(ctx, a)
			switch {
			case err != nil:
				return nil, nil, err
			case !all || len(trees) > maxEarlier:
				l.from.plan.logf("%s: not every configuration that it can have been made with is known, or there are more than %d", a, maxEarlier)
				keep[a] = true
				continue
			case !known:
				uncompared = append(uncompared, a)
				continue
			}
			for _, tree := range without(trees, asked[a]) {
				if asks[tree] == nil {
					order = append(order, tree)
				}
				asks[tree] = append(asks[tree], a)
				asked[a] = append(asked[a], tree)
			}
		}
		for _, tree := range order {
			// One reason to keep an entry is enough.
			about := filter(asks[tree], func(a string) bool { return !keep[a] })
			if len(about) == 0 {
				continue
			}
			checkouts++
			stay, silent, err := l.ask(ctx, tree, filepath.Join(l.from.tmp, fmt.Sprintf("earlier-%d", checkouts)), about)
			if err != nil {
				return nil, nil, err
			}
			for _, a := range stay {
				keep[a] = true
			}
			for _, a := range silent {
				l.blind[a] = append(l.blind[a], tree)
				again = union(again, []string{a})
			}
		}
		// Where one said nothing, what was before it is asked in its place.
		open = filter(again, func(a string) bool { return !keep[a] })
	}
	return filter(drifted, func(a string) bool { return keep[a] }), uncompared, nil
}

// entry is the address that the state has an object under.
func (l *lookBack) entry(address string) string { return cmpOr(l.under[address], address) }

// earlier returns the trees of the configurations that the object at an address
// can have been read with last: that of the last run of reconcile that left
// nothing open there, and what the transactions since then applied that wrote
// it, with what they started from. The tree that is compared is left out, and so
// is one that says nothing of the address (blind). known is false if the log has
// nothing about the address, and all is false if there may be more.
//
// A run left nothing open at the address if it repaired all that it found, and
// if no transaction that was in its way then can have hidden the address. One
// that kept an entry did not repair it, and says nothing.
func (l *lookBack) earlier(ctx context.Context, address string) (trees []string, known, all bool, err error) {
	touching := func(txs []registry.Tx, mode footprint.Mode) (out []registry.Tx, err error) {
		for _, tx := range txs {
			fp, err := footprint.New(tx.Claims)
			if err != nil {
				return nil, fmt.Errorf("transaction %s: %w", tx.ID, err)
			}
			for _, a := range []string{address, l.entry(address)} {
				hit, err := touches(fp, a, mode)
				if err != nil {
					return nil, err
				}
				if hit {
					out = append(out, tx)
					break
				}
			}
		}
		return out, nil
	}
	i := len(l.verified) - 1
	for ; i >= 0; i-- {
		v := l.verified[i]
		if v.Drifted != v.Repaired {
			continue
		}
		if tree, ok := l.ofBase(ctx, v.CommitSHA); ok && slices.Contains(l.blind[address], tree) {
			continue
		}
		if v.Skipped == 0 && v.Checked > 0 { // a record without counts says nothing of them
			break
		}
		since, err := l.since(ctx, i)
		if err != nil {
			return nil, false, false, err
		}
		if in, err := touching(since.txs, footprint.Write); err != nil {
			return nil, false, false, err
		} else if len(in) == 0 && since.whole {
			break
		}
	}
	since, err := l.since(ctx, i)
	if err != nil {
		return nil, false, false, err
	}
	all = since.whole
	add := func(more ...string) {
		for _, tree := range without(more, l.blind[address]) {
			known = true
			if tree != l.tree && !slices.Contains(trees, tree) {
				trees = append(trees, tree)
			}
		}
	}
	runs := l.verified // none of them counts for certain, so each may
	if i >= 0 {
		runs = l.verified[i : i+1]
	}
	for _, v := range runs {
		tree, ok := l.ofBase(ctx, v.CommitSHA)
		// A run of the same tree that may have left the address open says no
		// more than this one.
		if ok && (i >= 0 || tree != l.tree) {
			add(tree)
		}
		all = all && ok
	}
	wrote, err := touching(since.txs, footprint.Read)
	if err != nil {
		return nil, false, false, err
	}
	for _, tx := range wrote {
		if tx.Status == registry.Aborted {
			continue // it never started
		}
		own, whole, err := l.applied(ctx, tx)
		if err != nil {
			return nil, false, false, err
		}
		add(own...)
		all = all && whole
	}
	return trees, known, all, ctx.Err()
}

// since returns the transactions that released what they held after the
// verification i, or all that the log has if i is negative.
func (l *lookBack) since(ctx context.Context, i int) (*view, error) {
	if v := l.views[i]; v != nil {
		return v, nil
	}
	p := past{c: l.from.c}
	if i >= 0 {
		p.after, p.since = l.verified[i].Seq, l.verified[i].At.Add(-clockSkew)
	}
	reg, whole, err := p.with(ctx, l.reg)
	if err != nil {
		return nil, err
	}
	v := &view{whole: whole}
	for _, tx := range reg.Txs {
		if !tx.Status.Holds() && tx.ReleasedSeq > p.after && tx.ReleasedSeq <= l.seq {
			v.txs = append(v.txs, tx)
		}
	}
	l.views[i] = v
	return v, nil
}

// ofBase returns the tree of a commit of the base branch. ok is false if the
// clone does not have it, or if it is not in the history of the commit that is
// compared: what a run was given then may be anybody's.
func (l *lookBack) ofBase(ctx context.Context, sha string) (tree string, ok bool) {
	if !fullSHA(sha) {
		return "", false
	}
	if rel, err := relate(ctx, l.from.repo, l.base, sha); err != nil || rel != within {
		return "", false
	}
	tree, err := git(ctx, l.from.repo, "rev-parse", "--verify", sha+"^{tree}")
	return tree, err == nil
}

// applied returns the trees that the attempts of a transaction applied, with
// those of their bases. Only an attempt that was approved counts
// (approval_checked): its configuration has run with the credentials of an
// apply. known is false if there may be more.
//
// The clone of a scheduled job often lacks the commit of a pull request that
// was squashed. The tree that was applied can be there all the same, as that of
// a commit of the base branch. If it is not, the commit that the landing
// recorded stands for it, where that and the base give every provider the same
// settings: then the change gave it no others.
func (l *lookBack) applied(ctx context.Context, tx registry.Tx) (trees []string, known bool, err error) {
	if known, asked := l.whole[tx.ID]; asked {
		return l.trees[tx.ID], known, nil
	}
	defer func() { l.trees[tx.ID], l.whole[tx.ID] = trees, known }()
	if refreshOnly(tx) {
		tree, ok := l.ofBase(ctx, tx.BaseSHA) // it applied nothing, and read with this
		if !ok {
			return nil, false, ctx.Err()
		}
		return []string{tree}, true, nil
	}
	events, err := l.from.c.Events(ctx, tx.ID)
	if err != nil {
		return nil, false, fmt.Errorf("read the journal of transaction %s: %w", tx.ID, err)
	}
	attempts, begun := 0, 0
	known = true
	for _, e := range attemptEvents(events) {
		if e.Type == eventJournalBegun {
			begun++
		}
		var a approval
		if e.Type != eventApprovalChecked || json.Unmarshal([]byte(e.IDValue), &a) != nil || !fullSHA(a.Base) || !fullSHA(a.Head) {
			continue
		}
		attempts++
		if a.Inputs != nil && !slices.Equal(a.Inputs, l.from.inputs) {
			known = false // nothing here has what was in the others
		}
		base, err := git(ctx, l.from.repo, "rev-parse", "--verify", a.Base+"^{tree}")
		if err != nil {
			known = false
			continue
		}
		trees = append(trees, base)
		head, ok := l.head(ctx, tx, a, base)
		if !ok {
			known = false
			continue
		}
		trees = append(trees, head)
	}
	return trees, known && attempts >= max(1, begun), ctx.Err()
}

// head returns the tree that an attempt applied, or one that stands for it.
func (l *lookBack) head(ctx context.Context, tx registry.Tx, a approval, base string) (string, bool) {
	if fullSHA(a.Tree) {
		if code, err := gitStatus(ctx, l.from.repo, "cat-file", "-e", a.Tree+"^{tree}"); err == nil && code == 0 {
			return a.Tree, true
		}
	}
	if tree, err := mergedTree(ctx, l.from.repo, a.Base, a.Head); err == nil {
		return tree, true
	}
	landed, ok := l.ofBase(ctx, tx.LandedSHA)
	if !ok {
		return "", false
	}
	var sides [2]discover.Side
	for i, tree := range []string{base, landed} {
		side, _, err := l.from.load(ctx, tree, filepath.Join(l.from.tmp, fmt.Sprintf("landed-%s-%d-%d", tx.ID, a.Epoch, i)))
		if err != nil {
			return "", false
		}
		sides[i] = withValues(side)
	}
	return landed, !discover.SettingsDiffer(sides[0], sides[1], l.from.tofu)
}

// ask returns those of the addresses whose entries stay for what an earlier
// configuration says, or because it cannot be asked. silent are those of which
// it says nothing: it has neither the resource nor settings for its provider, so
// no object was found with it, and what it would find is not believed
// (notBelieved). Only ctx ending is an error.
func (l *lookBack) ask(ctx context.Context, tree, checkout string, addresses []string) (stay, silent []string, err error) {
	logf := l.from.plan.logf
	side, dir, err := l.from.load(ctx, tree, checkout)
	if err != nil {
		logf("warning: an earlier configuration cannot be read, so nothing says where %d resources were: %v", len(addresses), err)
		return addresses, nil, ctx.Err()
	}
	// By provider, as one that refuses says nothing about the others.
	differ := map[state.Provider][]string{}
	for _, a := range addresses {
		made := l.made[l.entry(a)]
		was, has := l.provider(side, l.entry(a), made)
		is, _ := l.provider(l.now, a, made)
		before, all := withValues(side).Settings(was, l.from.tofu)
		after, too := withValues(l.now).Settings(is, l.from.tofu)
		switch {
		case !has && len(before) == 0:
			silent = append(silent, a)
		case all && too && !was.ForEach && !is.ForEach && maps.Equal(before, after):
			// It looked in the same place.
		default:
			differ[made] = append(differ[made], a)
		}
	}
	for _, made := range slices.SortedFunc(maps.Keys(differ), func(a, b state.Provider) int {
		return slices.Compare([]string{a.String()}, []string{b.String()})
	}) {
		found, err := l.alive(ctx, side, dir, differ[made])
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if err != nil {
			logf("warning: %d resources could not be read with an earlier configuration of their provider, so nothing says whether they are there: %v", len(differ[made]), err)
			found = differ[made]
		}
		stay = append(stay, found...)
	}
	return stay, silent, nil
}

// provider returns the provider configuration that a side reads the object at
// an address with, and whether the side has the resource. One that it does not
// have is read with the provider that the state names.
func (l *lookBack) provider(s discover.Side, address string, made state.Provider) (p discover.Provider, has bool) {
	if p, has, known := s.Config.Provider(address, l.from.tofu); has && known {
		return p, true
	} else if has {
		return discover.Provider{Module: "?"}, true // no side says anything of it
	}
	source := inRegistry(made.Source, l.from.tofu, func(name string) bool { return s.Config.Requires(name, l.from.tofu) })
	return discover.Provider{Module: made.Module, Source: source, Alias: made.Alias, ForEach: made.Key != ""}, false
}

// alive reads the addresses with an earlier configuration, and returns those at
// which that finds an object which the base branch does not find, or finds
// otherwise: there is one in the old place. An object that both read alike is
// one, and somebody changed it.
func (l *lookBack) alive(ctx context.Context, side discover.Side, dir *engine.Dir, addresses []string) ([]string, error) {
	var entries []string
	for _, a := range addresses {
		entries = append(entries, l.entry(a))
	}
	l.from.plan.logf("reading %d resources with the settings that their provider had before", len(entries))
	if err := dir.Refresh(ctx, entries); err != nil {
		return nil, err
	}
	old, err := os.ReadFile(statePath(filepath.Join(side.Checkout, side.Root), cmpOr(l.from.workspace, "default")))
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
		read, err = os.ReadFile(w.stateFile)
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
			"If the base branch is to make others in the new place, \"tfbraid reconcile -apply\" does, and the old ones stay, in no state. " +
			"Only if you have seen that they are gone, take the entries out with the engine (state rm) while no transaction holds the resources.",
	}
}

// createsBeside is what CONFIG_DRIFT says at the addresses of staysElsewhere.
const createsBeside = "The configuration of the base branch and what it finds of these resources differ. The state keeps its entries, for the objects may be " +
	"where the provider looked before: see STATE_DRIFT for the same resources first. \"tfbraid reconcile -apply\" would create others in the new place, or change what " +
	"it finds there, which can be other objects with the same IDs. The old objects would stay, in no state."

// appliedElsewhere is the note of the plan of a repair that writes at the
// addresses of staysElsewhere.
func appliedElsewhere(addresses []string) report.Finding {
	return report.Finding{
		Code: "DRIFT_IN_RANGE", Addresses: addresses,
		Message: "The state has these resources from before their provider got other settings, or they another provider, and the objects may still be where it looked then. " +
			"Where the repair creates a resource, nothing destroys the old object, and it is not in the state any more when the repair is applied. " + anotherObject,
	}
}

// neverCompared is what STATE_DRIFT says beside where entries went out of the
// state and the log had no earlier configuration.
const neverCompared = " The provider did not find these. No earlier run and no transaction says with which settings it found them before, so nothing was compared: " +
	"if the settings of the provider were changed lately, look whether the objects are where it looked before."
