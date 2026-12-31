package tx

import (
	"context"
	"fmt"
	"slices"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// applyBaseCommand is what applies a change that is in the base branch and in
// no resource: the repair of reconcile (DESIGN.md 13.9).
var applyBaseCommand = []string{"tfbraid", "reconcile", "-apply"}

// comparesAChange reports whether a plan is of a change against its base
// branch, so that a head that the base has already means a pull request that
// is merged. The repair of reconcile plans the base branch against itself on
// purpose, and a rollback plans commits that it made (DESIGN.md 13.8, 13.9).
func (opt PlanOptions) comparesAChange(command string) bool {
	return command != "rollback" && len(opt.repair) == 0
}

// mergedRecord is what the log knows of a change whose head commit is in the
// base branch already. At most one of the two transactions is set.
type mergedRecord struct {
	// applied is a transaction of the pull request that applied this head
	// commit, and holds what it wrote or has landed.
	applied *registry.Tx
	// inFlight is a transaction of the pull request that has not ended, as
	// the next reservation will see it. continued says that it is PARTIAL in
	// the registry as it is, so that the plan is the retry of it.
	inFlight  *registry.Tx
	continued bool
	// short says why the newest transaction of the pull request that came
	// near is no record that this commit was applied; empty if there is none.
	short string
}

// open reports whether the log leaves open if the change was applied: no
// transaction applied this commit, and the plan is no retry of one.
func (rec mergedRecord) open() bool { return rec.applied == nil && !rec.continued }

// merged asks the log about a head commit that the base branch has already:
// merged into the base commit, it changes no file. That is a pull request
// that is merged, by a merge commit or a fast-forward, after which the base
// commit contains the head commit, or by a squash or a rebase, after which it
// has other commits that make the same change (DESIGN.md 13.1, "A head that
// the base has already"). The plans of base and head are then the same, and
// their difference shows nothing, whether the change was ever applied or not.
//
// With a transaction of the pull request that applied this commit, nothing
// is left to do. With a PARTIAL one, the plan is its retry, as without the
// merge. A line of the log says which it is. Otherwise the record is open,
// and the plan of the base branch decides (unapplied).
func (opt PlanOptions) merged(ctx context.Context, reg registry.Registry, head string) (mergedRecord, error) {
	rec, err := opt.recordOf(ctx, reg, head)
	if err != nil {
		return rec, err
	}
	const already = "the change is in the base branch already, and "
	switch tx := rec.inFlight; {
	case rec.applied != nil:
		opt.logf(already+"transaction %s applied it (%s): nothing is left to apply", rec.applied.ID, rec.applied.Status)
	case rec.continued:
		opt.logf(already+"transaction %s applied a part of it (PARTIAL): an apply goes on with that transaction", tx.ID)
		if tx.HeadSHA != head {
			opt.logf("warning: transaction %s was planned for commit %s, and this is commit %s: an apply goes on with what was planned then, "+
				"and \"tfbraid reconcile\" shows what the base branch has beyond that", tx.ID, tx.HeadSHA, head)
		}
	case tx != nil:
		opt.logf(already+"transaction %s of it is %s: the plan of the base branch tells whether something is left for it to do", tx.ID, tx.Status)
	case rec.short != "":
		opt.logf(already+"%s: the plan of the base branch tells whether the state has it", rec.short)
	case opt.PRRef == "" && opt.retry == "":
		opt.logf(already + "no pull request was named whose transactions could have applied it: the plan of the base branch tells whether the state has it")
	default:
		opt.logf(already + "no transaction of the pull request applied it: the plan of the base branch tells whether the state has it")
	}
	return rec, nil
}

// unapplied answers what the log left open about a head commit that the base
// branch has already: whether the change is applied. plan is the plan of the
// base commit on the state, without refresh, which prepare makes for every
// change. With such a head it is also the plan of the head, and it changes
// nothing exactly if the state has all that the base branch says.
//
//   - It changes nothing: the pull request changed no resource of this root
//     module, or its change was applied by other means. No finding.
//   - It changes something: MERGED_NOT_APPLIED, with the addresses. They can
//     be of this pull request or of another that was merged without being
//     applied; nothing tells them apart. The next action is to apply the
//     base branch.
//   - What it changes is held by a transaction of the pull request that has
//     not ended: the same code, with that transaction, and the next action
//     is to wait for it, or to recover it if it is QUARANTINED. Applying the
//     base branch would meet its reservation.
//
// A change at an address that a transaction of another pull request holds is
// left to that one, as reconcile leaves it (13.9): the state is ahead of the
// base branch there until that pull request is merged.
//
// The caller blocks an apply with the findings, and adds them to a plan as
// notes.
func (opt PlanOptions) unapplied(ctx context.Context, repo string, reg registry.Registry, seq int64, rec mergedRecord, plan *tfjson.Plan, base, head string) ([]report.Finding, error) {
	// As the next reservation will see them. Only a transaction that still
	// holds counts, and only for what it holds for writing: one that gave up
	// wrote nothing, and one that reads an address does not have the state
	// ahead of the base branch there.
	type holder struct {
		tx registry.Tx
		fp *footprint.Footprint
	}
	var holding []holder
	for _, tx := range registry.Expire(reg, opt.now()).Txs {
		if !tx.Status.Holds() {
			continue
		}
		fp, err := footprint.New(tx.Claims)
		if err != nil {
			return nil, fmt.Errorf("transaction %s: %w", tx.ID, err)
		}
		holding = append(holding, holder{tx, fp})
	}
	var held, free []string // by the transaction in flight of the pull request; by none that the change must wait for
	others := 0
	for _, address := range plannedChanges(plan) {
		mine, theirs := false, false
		for _, h := range holding {
			if rec.inFlight != nil && h.tx.ID == rec.inFlight.ID {
				// Any claim of it on the address: applying the base branch
				// would write there, and meet it.
				claims, err := touches(h.fp, address, footprint.Write)
				if err != nil {
					return nil, err
				}
				mine = mine || claims
				continue
			}
			// The change of another pull request, applied and not merged yet,
			// has the state ahead of the base branch where it writes. A read
			// of the address conflicts with exactly the writes on it. A
			// rollback or a repair is no such change.
			if h.tx.Kind != "change" || opt.own(report.TxRef{Tx: h.tx.ID, PRRef: h.tx.PRRef}) {
				continue
			}
			writes, err := touches(h.fp, address, footprint.Read)
			if err != nil {
				return nil, err
			}
			theirs = theirs || writes
		}
		switch {
		case mine:
			held = append(held, address)
		case theirs:
			others++
		default:
			free = append(free, address)
		}
	}
	if others > 0 {
		opt.logf("the base branch would change %d resources that transactions of other pull requests hold: they are left to those", others)
	}
	if len(held)+len(free) == 0 {
		apart := ""
		if others > 0 {
			apart = "apart from those, "
		}
		opt.logf(apart + "the state has what the base branch says: nothing is left to apply")
		return nil, nil
	}
	// Only for the wording: the two ways in which a head gets into its base.
	how := fmt.Sprintf("The head commit %.12s is in the base branch already: the base commit %.12s contains it, as after the merge of a pull request.", head, base)
	if code, err := gitStatus(ctx, repo, "merge-base", "--is-ancestor", head, base); err != nil {
		return nil, err
	} else if code != 0 {
		how = fmt.Sprintf("The change of the head commit %.12s is in the base branch already: merged into the base commit %.12s it changes no file, "+
			"as after a pull request was squashed or rebased into the base branch.", head, base)
	}
	how += " So there is nothing left to compare it with."
	var out []report.Finding
	if len(held) > 0 {
		tx := rec.inFlight
		f := report.Finding{
			Code: "MERGED_NOT_APPLIED", Addresses: held,
			ConflictsWith: []report.TxRef{{Tx: tx.ID, Status: string(tx.Status), PRRef: tx.PRRef}},
		}
		if tx.Status == registry.Quarantined {
			f.NextActions = []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", tx.ID}}}
			f.Message = fmt.Sprintf("%s The state does not have these resources as the base branch says, and transaction %s of the pull request, which holds them, "+
				"is QUARANTINED: its apply was cut off. \"tfbraid recover %s\" brings the state up to date with what it did; "+
				"then run this command again. Applying the base branch before that would meet its reservation.", how, tx.ID, tx.ID)
		} else {
			f.NextActions = []report.Action{{Action: "wait", AfterTx: []string{tx.ID}}}
			// With the time of its lease where it has changed nothing yet:
			// if it has stopped, it gives up then, and this command says
			// what is left to apply.
			waitFrom(&f, registry.Registry{Txs: []registry.Tx{*tx}})
			f.Message = fmt.Sprintf("%s The state does not have these resources as the base branch says, and transaction %s of the pull request, which holds them, "+
				"is %s: another apply of the pull request has it and has not committed. Wait for it, then run this command again: "+
				"it says whether that transaction applied the change. Applying the base branch before that would meet its reservation.", how, tx.ID, tx.Status)
		}
		out = append(out, f)
	}
	if len(free) > 0 {
		record := "tfbraid has no record that the change was applied: no transaction of the pull request that applied this commit is committed or has landed."
		switch {
		case rec.short != "":
			record = "tfbraid has no record that the change was applied: " + rec.short + "."
		case opt.Coordinator == nil:
			record = "No coordinator was given, so tfbraid has no record of whether the change was applied."
		case opt.PRRef == "" && opt.retry == "":
			record = "No pull request was named (-pr), so tfbraid has no record of whether the change was applied."
		}
		out = append(out, report.Finding{
			Code: "MERGED_NOT_APPLIED", Addresses: free, NextActions: []report.Action{{Action: "apply_base", Command: applyBaseCommand}},
			Message: how + " " + record + " And the state does not have these resources as the base branch says: the base branch would change them. " +
				"They may be of this pull request, or of another one that was merged without being applied: nothing tells them apart. " +
				"\"tfbraid reconcile\", in a checkout of the base branch, compares them with the real resources, and \"tfbraid reconcile -apply\" " +
				"applies the base branch there. A transaction of the pull request that still holds one of them has to land first.",
		})
	}
	return out, nil
}

// own reports whether a transaction is of the change that is planned: of its
// pull request, or the one that an apply was told to continue.
func (opt PlanOptions) own(ref report.TxRef) bool {
	return opt.PRRef != "" && ref.PRRef == opt.PRRef || opt.retry != "" && ref.Tx == opt.retry
}

// plannedChanges returns the addresses of the managed resource instances that
// a plan changes, an import included, in order and each once.
func plannedChanges(plan *tfjson.Plan) []string {
	if plan == nil {
		return nil
	}
	var out []string
	for _, rc := range plan.ResourceChanges {
		if rc.Mode != tfjson.ManagedResourceMode || rc.Change == nil {
			continue
		}
		if !rc.Change.Actions.NoOp() || rc.Change.Importing != nil {
			out = append(out, rc.Address)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// recordOf looks for the transactions of the change in the registry, and in
// the history for one that the registry has forgotten, as a landing by pull
// request does (LandOptions.forgotten). The change is the pull request, or
// the transaction that an apply was told to continue.
//
// A transaction is a record that the head commit was applied if
//   - it is COMMITTED, or LANDED after it was COMMITTED. One that landed
//     while it was PARTIAL, or was released by a person, applied a part at
//     most (DESIGN.md 13.7, "Landing");
//   - its head commit is this one. What a pull request got after its apply
//     is in the base branch as well, and in no resource;
//   - no rollback has taken its change out again.
//
// Whatever is in doubt is no record: the plan of the base branch then says
// whether something is left to apply.
func (opt PlanOptions) recordOf(ctx context.Context, reg registry.Registry, head string) (mergedRecord, error) {
	var rec mergedRecord
	if opt.PRRef == "" && opt.retry == "" {
		return rec, nil // nothing names the transactions of the change
	}
	mine := func(tx registry.Tx) bool {
		return tx.Kind == "change" && opt.own(report.TxRef{Tx: tx.ID, PRRef: tx.PRRef})
	}
	// As the next reservation will see them: a reservation whose lease ran
	// out before anything began has given up, and an apply that fell silent
	// is quarantined (DESIGN.md 13.2, "Leases").
	txs := registry.Expire(reg, opt.now()).Txs
	for _, tx := range txs {
		switch tx.Status {
		case registry.Partial, registry.Reserved, registry.Applying, registry.Applied, registry.Quarantined:
			if mine(tx) {
				rec.inFlight = &tx // the newest: the registry keeps them in the order in which they reserved
			}
		}
	}
	if rec.inFlight != nil {
		// What prepare continues is the transaction as the registry has it.
		stored, _ := reg.Find(rec.inFlight.ID)
		rec.continued = stored.Status == registry.Partial
		return rec, nil
	}
	if rec.applied, rec.short = appliedBy(txs, mine, head); rec.applied != nil || reg.Floor == 0 || opt.Coordinator == nil {
		return rec, nil
	}
	// The registry has forgotten transactions: one that landed long ago is in
	// the history, and so is a rollback of it.
	past, err := opt.Coordinator.Transactions(ctx, opt.now().Add(-landedWindow))
	if err != nil {
		return rec, fmt.Errorf("read the history of the coordinator: %w", err)
	}
	for _, tx := range past {
		if _, known := reg.Find(tx.ID); !known {
			txs = append(txs[:len(txs):len(txs)], tx)
		}
	}
	rec.applied, rec.short = appliedBy(txs, mine, head)
	return rec, nil
}

// appliedBy returns the transaction among txs that is a record that the
// commit head was applied (recordOf), the one that changed last if there are
// several. Without one, short says what the last one that is COMMITTED or
// LANDED lacks, and is empty if there is none.
func appliedBy(txs []registry.Tx, mine func(registry.Tx) bool, head string) (applied *registry.Tx, short string) {
	var near registry.Tx
	for _, tx := range txs {
		if !mine(tx) || tx.Status != registry.Committed && tx.Status != registry.Landed {
			continue
		}
		why := ""
		switch undo := rollbackOf(txs, tx.ID); {
		case tx.Status == registry.Landed && tx.CommittedSeq == 0:
			why = fmt.Sprintf("transaction %s of the pull request landed without having been committed: its apply failed part way (PARTIAL), or a person released it", tx.ID)
		case tx.HeadSHA != head:
			why = fmt.Sprintf("transaction %s of the pull request applied another commit of it, %s, and what the pull request got since is not covered by it", tx.ID, shortSHA(tx.HeadSHA))
		case undo != "":
			why = fmt.Sprintf("transaction %s of the pull request applied it, and the rollback %s has taken that out again", tx.ID, undo)
		}
		switch {
		case why == "" && (applied == nil || tx.UpdatedAt.After(applied.UpdatedAt)):
			applied = &tx
		case why != "" && !tx.UpdatedAt.Before(near.UpdatedAt):
			near, short = tx, why
		}
	}
	if applied != nil {
		return applied, ""
	}
	return nil, short
}

// rollbackOf returns the ID of a rollback of the transaction id that changed
// something or may have: any that did not give up before it began.
func rollbackOf(txs []registry.Tx, id string) string {
	for _, tx := range txs {
		if tx.Kind == "rollback" && tx.Reverts == id && tx.Status != registry.Aborted {
			return tx.ID
		}
	}
	return ""
}
