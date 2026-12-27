package tx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// This file is about what the log says of an address: with which configurations
// its object can have been read last, and what was written since (lookBack).

// view is the log after a verification.
type view struct {
	txs   []registry.Tx
	whole bool // the history has all of them
}

// earlier returns the trees of the configurations that the object at an address
// can have been read with last: that of the last run of reconcile that left
// nothing open there, and what the transactions since then applied that wrote
// it, with what they started from. The tree that is compared is left out, and so
// is one that says nothing of the address (blind). since is the log after that
// run. known is false if the log has nothing about the address, and all is false
// if there may be more.
//
// A run left nothing open at the address if it repaired all that it found, and
// if no transaction that was in its way then can have hidden the address. One
// that kept an entry did not repair it, and says nothing.
//
// Without such a run and without a transaction that wrote the address, the
// object is from before the log. What the oldest transaction started from is
// then the oldest configuration that anybody knows.
func (l *lookBack) earlier(ctx context.Context, address string) (trees []string, since *view, known, all bool, err error) {
	stop := func(err error) ([]string, *view, bool, bool, error) { return nil, nil, false, false, err }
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
		if since, err = l.since(ctx, i); err != nil {
			return stop(err)
		}
		if in, err := l.touching(since.txs, address, footprint.Write); err != nil {
			return stop(err)
		} else if len(in) == 0 && since.whole {
			break
		}
	}
	if since, err = l.since(ctx, i); err != nil {
		return stop(err)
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
	wrote, err := l.touching(since.txs, address, footprint.Read)
	if err != nil {
		return stop(err)
	}
	wrote = slices.DeleteFunc(wrote, func(tx registry.Tx) bool { return tx.Status == registry.Aborted }) // it never started
	for _, tx := range wrote {
		own, whole, err := l.applied(ctx, tx)
		if err != nil {
			return stop(err)
		}
		add(own...)
		all = all && whole
	}
	// A claim on a resource covers every instance of it, and says nothing of
	// whether this one was read, or made: only then is what was before the log
	// of no account any more.
	proven := false
	for _, tx := range wrote {
		had, err := l.had(ctx, tx, address)
		if err != nil {
			return stop(err)
		}
		proven = proven || had
	}
	if i < 0 && !proven {
		l.oldest[address] = len(runs) == 0
		for _, tx := range l.oldestFirst(since) {
			// The transaction has the base of its last attempt.
			attempts, begun, err := l.attempts(ctx, tx)
			if err != nil {
				return stop(err)
			}
			said := false
			for _, sha := range append([]string{tx.BaseSHA}, bases(attempts)...) {
				tree, ok := l.ofBase(ctx, sha)
				if ok && !slices.Contains(l.blind[address], tree) {
					said = true
					add(tree)
				}
				all = all && ok
			}
			all = all && (begun <= 1 || len(attempts) >= begun)
			if said || !all {
				break
			}
		}
	}
	return trees, since, known, all, ctx.Err()
}

// touching returns those of the transactions that have a claim which a claim on
// the address in the given mode conflicts with (touches), under either address
// of an object that the base branch moves.
func (l *lookBack) touching(txs []registry.Tx, address string, mode footprint.Mode) (out []registry.Tx, err error) {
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

// since returns the transactions that released what they held after the
// verification i, or all that the log has if i is negative; and those that a plan
// builds on, which can hold it still.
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
		if !tx.Status.Holds() && tx.ReleasedSeq > p.after && tx.ReleasedSeq <= l.seq || slices.Contains(l.own, tx.ID) {
			v.txs = append(v.txs, tx)
		}
	}
	l.views[i] = v
	return v, nil
}

// withHolders returns the transactions of a view and those that have not ended,
// or that ended while this run was under way.
func (l *lookBack) withHolders(v *view) []registry.Tx {
	out := slices.Clone(v.txs)
	for _, tx := range l.reg.Txs {
		if tx.Status.Holds() || tx.ReleasedSeq > l.seq {
			out = append(out, tx)
		}
	}
	return out
}

func (l *lookBack) oldestFirst(v *view) []registry.Tx {
	out := l.withHolders(v)
	slices.SortStableFunc(out, func(a, b registry.Tx) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// unsteady reports whether a resource that the settings of a provider can get
// values from (Place.MayRead) may have got others since: a transaction wrote it,
// reconcile read it anew, or it drifted in this run. An earlier configuration is
// read with the state of today, so it then looks where the base branch does, and
// that nothing is there says nothing.
func (l *lookBack) unsteady(ctx context.Context, place discover.Place, v *view, address string) (bool, error) {
	if len(place.Reads) == 0 && !place.Vague {
		return false, nil
	}
	own := discover.ResourceOf(address)
	read := func(a string) bool {
		resource := discover.ResourceOf(a)
		return resource != own && place.MayRead(resource)
	}
	if slices.ContainsFunc(l.drift, read) {
		return true, nil
	}
	for _, tx := range l.withHolders(v) {
		if tx.Status == registry.Aborted {
			continue
		}
		wrote, recorded, err := l.wrote(ctx, tx)
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(wrote, read) || !recorded && place.Vague {
			return true, nil
		}
		if recorded {
			continue
		}
		for _, resource := range place.Reads {
			if in, err := l.touching([]registry.Tx{tx}, resource, footprint.Read); err != nil || len(in) > 0 {
				return true, err
			}
		}
	}
	return false, nil
}

// had reports whether a transaction is known to have had the object at an
// address: it made or changed it there, or its plan had found the object that it
// was to change or destroy. A creation that is not known to have ended says the
// opposite.
func (l *lookBack) had(ctx context.Context, tx registry.Tx, address string) (bool, error) {
	at := []string{address, l.entry(address)}
	wrote, recorded, err := l.wrote(ctx, tx)
	if err != nil {
		return false, err
	}
	if refreshOnly(tx) || !recorded {
		return refreshOnly(tx) && slices.ContainsFunc(wrote, func(a string) bool { return slices.Contains(at, a) }), nil
	}
	return slices.ContainsFunc(l.writes[tx.ID], func(w coord.Write) bool {
		return slices.Contains(at, w.Address) && (w.Outcome == "applied" || slices.Contains([]string{"update", "replace", "delete"}, w.Action))
	}), nil
}

// wrote returns the addresses at which a transaction changed the state.
// recorded is false for one that has no record of its writes.
func (l *lookBack) wrote(ctx context.Context, tx registry.Tx) (addresses []string, recorded bool, err error) {
	if refreshOnly(tx) {
		return writtenAddresses(tx), true, nil
	}
	records, asked := l.writes[tx.ID]
	if !asked {
		if records, err = l.from.c.Writes(ctx, tx.ID); err != nil {
			return nil, false, fmt.Errorf("read what transaction %s wrote: %w", tx.ID, err)
		}
		l.writes[tx.ID] = records
	}
	for _, w := range records {
		if w.Outcome != "not_started" {
			addresses = append(addresses, w.Address)
		}
	}
	return addresses, len(records) > 0, nil
}

// ofBase returns the tree of a commit of the base branch. ok is false if the
// clone does not have it, or if it is not in the history of the commit that is
// compared: what a run was given then may be anybody's.
func (l *lookBack) ofBase(ctx context.Context, sha string) (tree string, ok bool) {
	if !fullSHA(sha) {
		return "", false
	}
	tree, asked := l.commits[sha]
	if !asked && ctx.Err() == nil {
		if rel, err := relate(ctx, l.from.repo, l.base, sha); err == nil && rel == within {
			tree, _ = git(ctx, l.from.repo, "rev-parse", "--verify", sha+"^{tree}")
		}
		l.commits[sha] = tree
	}
	return tree, tree != ""
}

// applied returns the trees that the attempts of a transaction applied, with
// those of their bases. A base has to be a commit of the base branch, like every
// other. What was merged into it is known only from the journal
// (approval_checked): its configuration has run with the credentials of an
// apply, if the journal can be trusted (DESIGN.md 13.10). whole is false if
// there may be more.
//
// The clone of a scheduled job often lacks the commit of a pull request that was
// squashed, and a transaction of an older version does not say what it was
// approved for. See stands for both.
func (l *lookBack) applied(ctx context.Context, tx registry.Tx) (trees []string, whole bool, err error) {
	if whole, asked := l.whole[tx.ID]; asked {
		return l.trees[tx.ID], whole, nil
	}
	defer func() { l.trees[tx.ID], l.whole[tx.ID] = trees, whole }()
	if refreshOnly(tx) {
		tree, ok := l.ofBase(ctx, tx.BaseSHA) // it applied nothing, and read with this
		if !ok {
			return nil, false, ctx.Err()
		}
		return []string{tree}, true, nil
	}
	attempts, begun, err := l.attempts(ctx, tx)
	if err != nil {
		return nil, false, err
	}
	whole = len(attempts) >= max(1, begun)
	if len(attempts) == 0 && (begun == 1 || begun == 0 && !tx.Dirty) {
		// One attempt, of the commits that the transaction has.
		base, ok := l.ofBase(ctx, tx.BaseSHA)
		if !ok {
			return nil, false, ctx.Err()
		}
		landed, ok := l.stands(ctx, tx.BaseSHA, "", tx.LandedSHA)
		if !ok {
			return []string{base}, false, ctx.Err()
		}
		return []string{base, landed}, true, ctx.Err()
	}
	for _, a := range attempts {
		// Nothing here has what was in other inputs than those of this run.
		var other []string
		if a.Inputs != nil {
			other = slices.Concat(without(a.Inputs, l.from.named), without(l.from.named, a.Inputs))
		}
		base, ok := l.ofBase(ctx, a.Base)
		if !ok {
			whole = false
			continue
		}
		trees = append(trees, base)
		whole = whole && !l.inputsCount(ctx, base, other)
		// Not the tree that the approval has: that is of the head by itself.
		head, err := mergedTree(ctx, l.from.repo, a.Base, a.Head)
		if err != nil {
			// The landing is of the last attempt. An earlier one can have had
			// another head, and nothing says with which settings.
			if head, ok = l.stands(ctx, a.Base, a.Merged, tx.LandedSHA); !ok || a.Head != tx.HeadSHA && head != a.Merged {
				whole = false
				continue
			}
		}
		trees = append(trees, head)
		whole = whole && !l.inputsCount(ctx, head, other)
	}
	return trees, whole, ctx.Err()
}

// inputsCount reports whether one of these inputs, which an attempt had and this
// run does not have, or the other way round, can say where a provider looks in
// the configuration of a tree.
func (l *lookBack) inputsCount(ctx context.Context, tree string, inputs []string) bool {
	if len(inputs) == 0 {
		return false
	}
	e := l.checkout(ctx, tree)
	if e.err != nil || !e.all && l.start(ctx, e) != nil || e.json() {
		return true
	}
	side := withValues(e.side)
	return slices.ContainsFunc(inputs, func(f string) bool {
		return side.InputCounts(path.Join(filepath.ToSlash(l.from.rootDir), f), l.from.tofu)
	})
}

// attempts returns what the attempts of a transaction were approved for, and how
// many the journal has. An attempt of an older version has no approval there.
func (l *lookBack) attempts(ctx context.Context, tx registry.Tx) (out []approval, begun int, err error) {
	events, err := l.from.c.Events(ctx, tx.ID)
	if err != nil {
		return nil, 0, fmt.Errorf("read the journal of transaction %s: %w", tx.ID, err)
	}
	for _, e := range attemptEvents(events) {
		if e.Type == eventJournalBegun {
			begun++
		}
		var a approval
		if e.Type == eventApprovalChecked && json.Unmarshal([]byte(e.IDValue), &a) == nil && fullSHA(a.Base) && fullSHA(a.Head) {
			out = append(out, a)
		}
	}
	return out, begun, nil
}

func bases(attempts []approval) (out []string) {
	for _, a := range attempts {
		out = append(out, a.Base)
	}
	return out
}

// maxBetween is how many commits stands compares.
const maxBetween = 20

// stands returns a tree of the base branch that can stand for what an attempt
// applied on a base, where its own commit is gone. merged is the tree that it
// applied, if the journal has it: a commit between the base and the one that the
// landing recorded can be that very tree. Else it is the tree of the landing, if
// the base and every commit up to there give every provider the same settings.
// The ends alone do not say that: the change can have been taken back between,
// also in a branch that was merged. A landing at the base or before it says
// nothing of what was applied.
func (l *lookBack) stands(ctx context.Context, baseSHA, merged, landedSHA string) (string, bool) {
	base, ok := l.ofBase(ctx, baseSHA)
	landed, too := l.ofBase(ctx, landedSHA)
	if !ok || !too {
		return "", false
	}
	out, err := git(ctx, l.from.repo, "log", "--topo-order", "--reverse", "--format=%H %T %P", baseSHA+".."+landedSHA)
	if err != nil {
		return "", false
	}
	// like has, by commit, a tree with the same settings: its own, or that of
	// its parent if it changes nothing that they depend on.
	like, different := map[string]string{baseSHA: base}, map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 { // no commit at all, or one without a parent: the clone is cut off there
			return "", false
		}
		if f[1] == merged {
			return merged, true
		}
		tree := f[1]
		if parent := like[f[2]]; parent != "" {
			files, err := changedFiles(ctx, l.from.repo, f[2], f[0])
			if err != nil {
				return "", false
			}
			if !l.touches(ctx, parent, files) {
				tree = parent
			}
		}
		if like[f[0]] = tree; tree != base {
			different[tree] = true
		}
	}
	if len(different) > maxBetween {
		return "", false
	}
	for tree := range different {
		if !l.alike(ctx, base, tree) {
			return "", false
		}
	}
	return landed, true
}

// touches reports whether a change of files on top of a tree can change the
// settings of a provider, as far as that can be told without a comparison.
func (l *lookBack) touches(ctx context.Context, tree string, files []string) bool {
	if slices.ContainsFunc(files, func(f string) bool { return discover.IsConfigFile(path.Base(f)) }) || len(files) == 0 {
		return len(files) > 0
	}
	e := l.checkout(ctx, tree)
	if e.err != nil || !e.all && l.start(ctx, e) != nil || e.json() { // a module that only init brings
		return true
	}
	return withValues(e.side).Touches(files, l.from.tofu)
}

// alike reports whether two trees are known to give every provider the same
// settings. A block in a module that only one of them has is a difference.
func (l *lookBack) alike(ctx context.Context, a, b string) bool {
	files, err := changedFiles(ctx, l.from.repo, a, b)
	if err != nil {
		return false
	}
	x, y := l.checkout(ctx, a), l.checkout(ctx, b)
	if x.err != nil || y.err != nil {
		return false
	}
	if (!x.all || !y.all) && (l.start(ctx, x) != nil || l.start(ctx, y) != nil) { // a module that only init brings
		return false
	}
	if x.json() || y.json() {
		return false
	}
	alone := func(c, other discover.Config) bool {
		for at, m := range c {
			if other[at] == nil && len(m.Settings) > 0 {
				return true
			}
		}
		return false
	}
	return !alone(x.side.Config, y.side.Config) && !alone(y.side.Config, x.side.Config) &&
		!discover.SettingsDiffer(withValues(x.side), withValues(y.side), l.from.tofu) &&
		!discover.ReadsSomewhere(withValues(x.side), withValues(y.side), l.from.tofu, files)
}

// earlierSide is the checkout of an earlier configuration.
type earlierSide struct {
	tree, at string
	files    conversions
	side     discover.Side
	all      bool // side has every module, and each can be read
	err      error
	dir      *engine.Dir
}

// json reports a module in JSON syntax, of which the settings are not known.
func (e *earlierSide) json() bool {
	for _, m := range e.side.Config {
		if m.JSON {
			return true
		}
	}
	return false
}

// checkout returns the checkout of a tree, with its modules as far as they are
// in the repository. Nothing has run in it.
func (l *lookBack) checkout(ctx context.Context, tree string) *earlierSide {
	if e := l.sides[tree]; e != nil {
		return e
	}
	e := &earlierSide{tree: tree, at: filepath.Join(l.from.tmp, fmt.Sprintf("earlier-%d", len(l.sides)))}
	l.sides[tree] = e
	if e.files, e.err = l.from.stage(ctx, tree, e.at); e.err != nil {
		return e
	}
	e.side = discover.Side{Checkout: e.at, Root: l.from.rootDir, Workspace: l.from.workspace}
	if e.side.Config, e.all, e.err = discover.LoadFiles(e.at, l.from.rootDir, l.from.tofu); e.err == nil && lfsPointerRead(e.at, e.side.Config) != "" {
		e.err = errors.New("it reads a pointer of Git LFS")
	}
	return e
}

// start initializes a checkout, once.
func (l *lookBack) start(ctx context.Context, e *earlierSide) error {
	if e.err == nil && e.dir == nil {
		if e.side, e.dir, e.err = l.from.start(ctx, e.files, e.at); e.err != nil {
			l.from.plan.logf("warning: an earlier configuration cannot be initialized: %v", e.err)
		}
		e.all = true
	}
	return e.err
}
