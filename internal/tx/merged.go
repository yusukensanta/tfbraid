package tx

import (
	"context"
	"fmt"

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
	// inFlight is a transaction of the pull request that has not ended. What
	// a plan or an apply does about it is not changed by the merge. continued
	// says that it is PARTIAL in the registry as it is, so that an apply goes
	// on with it.
	inFlight  *registry.Tx
	continued bool
	// short says why the newest transaction of the pull request that came
	// near is no record that this commit was applied; empty if there is none.
	short string
}

// merged deals with a head commit that the base branch has already: merged
// into the base commit, it changes no file. That is a pull request that is
// merged, by a merge commit or a fast-forward, after which the base commit
// contains the head commit, or by a squash or a rebase, after which it has
// other commits that make the same change (DESIGN.md 13.1, "A head that the
// base has already"). The plans of base and head are then the same, and show
// nothing, whether the change was ever applied or not.
//
// So the answer comes from the log. With a transaction of the pull request
// that applied this commit, nothing is left to do, and a line of the log says
// so: applied is that transaction, and no finding is returned. With one that
// has not ended, the plan goes on as it would without the merge. Without
// either, the change is merged and nothing says that it is in a resource:
// the finding MERGED_NOT_APPLIED is returned, for the caller to block an
// apply with and to add to a plan as a note.
func (opt PlanOptions) merged(ctx context.Context, repo string, reg registry.Registry, base, head string) (applied *registry.Tx, finding *report.Finding, err error) {
	rec, err := opt.recordOf(ctx, reg, head)
	if err != nil {
		return nil, nil, err
	}
	switch tx := rec.inFlight; {
	case rec.applied != nil:
		opt.logf("the change is in the base branch already, and transaction %s applied it (%s): nothing is left to apply", rec.applied.ID, rec.applied.Status)
		return rec.applied, nil, nil
	case tx != nil && rec.continued:
		opt.logf("the change is in the base branch already, and transaction %s applied a part of it (PARTIAL): an apply goes on with that transaction", tx.ID)
		if tx.HeadSHA != head {
			opt.logf("warning: transaction %s was planned for commit %s, and this is commit %s: an apply goes on with what was planned then, "+
				"and \"tfbraid reconcile\" shows what the base branch has beyond that", tx.ID, tx.HeadSHA, head)
		}
		return nil, nil, nil
	case tx != nil && tx.Status == registry.Quarantined:
		opt.logf("the change is in the base branch already, and transaction %s of it is QUARANTINED: nothing is planned beside it, and \"tfbraid recover %s\" has to end it", tx.ID, tx.ID)
		return nil, nil, nil
	case tx != nil:
		opt.logf("the change is in the base branch already, and transaction %s of it is %s: another apply of the pull request has it, and nothing is planned beside it", tx.ID, tx.Status)
		return nil, nil, nil
	}
	// Only for the wording: the two ways in which a head gets into its base.
	how := fmt.Sprintf("The head commit %.12s is in the base branch already: the base commit %.12s contains it, as after the merge of a pull request.", head, base)
	if code, err := gitStatus(ctx, repo, "merge-base", "--is-ancestor", head, base); err != nil {
		return nil, nil, err
	} else if code != 0 {
		how = fmt.Sprintf("The change of the head commit %.12s is in the base branch already: merged into the base commit %.12s it changes no file, "+
			"as after a pull request was squashed or rebased into the base branch.", head, base)
	}
	record := "tfbraid has no record that the change was applied: no transaction of the pull request that applied this commit is committed or has landed."
	switch {
	case rec.short != "":
		record = "tfbraid has no record that the change was applied: " + rec.short + "."
	case opt.Coordinator == nil:
		record = "No coordinator was given, so tfbraid has no record of whether the change was applied."
	case opt.PRRef == "" && opt.retry == "":
		record = "No pull request was named (-pr), so tfbraid has no record of whether the change was applied."
	}
	return nil, &report.Finding{
		Code: "MERGED_NOT_APPLIED", NextActions: []report.Action{{Action: "apply_base", Command: applyBaseCommand}},
		Message: how + " So there is nothing left to compare it with, and a plan of it shows no change whether the change was applied or not. " + record +
			" If it was applied by other means, nothing is to be done. Otherwise it is in no resource: " +
			"\"tfbraid reconcile\", in a checkout of the base branch, shows what differs, and \"tfbraid reconcile -apply\" applies the base branch there.",
	}, nil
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
// Whatever is in doubt is no record: the finding then sends a person to
// reconcile, which compares the resources themselves.
func (opt PlanOptions) recordOf(ctx context.Context, reg registry.Registry, head string) (mergedRecord, error) {
	var rec mergedRecord
	if opt.PRRef == "" && opt.retry == "" {
		return rec, nil // nothing names the transactions of the change
	}
	mine := func(tx registry.Tx) bool {
		return tx.Kind == "change" && (opt.PRRef != "" && tx.PRRef == opt.PRRef || opt.retry != "" && tx.ID == opt.retry)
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
			why = fmt.Sprintf("transaction %s of the pull request applied another commit of it, %.12s, and what the pull request got since is not covered by it", tx.ID, tx.HeadSHA)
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
