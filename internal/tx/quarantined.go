package tx

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// recoverCommand is the command of the next action "recover".
func recoverCommand(id string) []string { return []string{"tfbraid", "recover", id} }

// afterHolders returns the next actions that the transactions in the way of
// a command call for, in the order in which they are given: recover with its
// command for each one that is QUARANTINED, which no waiting ends, and then
// one wait for all of them. Every finding that names holders takes its next
// actions from here, so that they answer alike.
//
// The wait has the QUARANTINED ones as well. Recover does not release what
// such a transaction holds: it leaves it COMMITTED or PARTIAL, with its
// footprint, until it has landed (or was rolled back, and that has landed).
// So the command is blocked again right after recover, and then by a
// transaction that moves. Only where recover finds that nothing was applied
// does the transaction end at once, and the wait for it is over.
//
// own says which transactions are not waited for, because they end with the
// merge of the pull request that asks: nil for none. A QUARANTINED one of
// them is recovered all the same. again is the command to run after the
// wait, where it is not the command of the report.
func afterHolders(holders []report.TxRef, own func(report.TxRef) bool, again []string) []report.Action {
	var out []report.Action
	var wait []string
	for _, ref := range holders {
		if ref.Status == string(registry.Quarantined) &&
			!slices.ContainsFunc(out, func(a report.Action) bool { return slices.Equal(a.Command, recoverCommand(ref.Tx)) }) {
			out = append(out, report.Action{Action: "recover", Command: recoverCommand(ref.Tx)})
		}
		if (own == nil || !own(ref)) && !slices.Contains(wait, ref.Tx) {
			wait = append(wait, ref.Tx)
		}
	}
	if len(wait) > 0 {
		out = append(out, report.Action{Action: "wait", AfterTx: wait, Command: again})
	}
	return out
}

// holdsAfterRecover is what a finding says of the QUARANTINED transactions
// among its holders, or "": recover comes first and does not free anything.
//
// own says which of them are of the pull request that asks, as for
// afterHolders: nil for none. Such a one is not waited for after recover, so
// the finding does not say to wait for it, and its next actions have no wait
// for it. For the others the wait is for a landing that is not the asker's
// to do: the pull request of the transaction retries or is merged, and
// lands, by its people or its jobs.
func holdsAfterRecover(holders []report.TxRef, own func(report.TxRef) bool) string {
	var mine, theirs []string
	for _, ref := range holders {
		if ref.Status != string(registry.Quarantined) || slices.Contains(mine, ref.Tx) || slices.Contains(theirs, ref.Tx) {
			continue
		}
		if own != nil && own(ref) {
			mine = append(mine, ref.Tx)
		} else {
			theirs = append(theirs, ref.Tx)
		}
	}
	cut := func(ids []string) string {
		if len(ids) == 1 {
			return fmt.Sprintf(" Transaction %s is QUARANTINED: its apply was cut off, and waiting does not end that. Run \"tfbraid recover %s\" first.", ids[0], ids[0])
		}
		return fmt.Sprintf(" The transactions %s are QUARANTINED: their applies were cut off, and waiting does not end that. "+
			"Run \"tfbraid recover\" for each of them first.", strings.Join(ids, ", "))
	}
	out := ""
	if len(mine) > 0 {
		out += cut(mine)
		if len(mine) == 1 {
			out += " It is of this pull request: recover leaves it COMMITTED or PARTIAL, with what it holds, and nothing waits for it to land, since that follows the merge."
		} else {
			out += " They are of this pull request: recover leaves each COMMITTED or PARTIAL, with what it holds, and nothing waits for them to land, since that follows the merge."
		}
		if len(theirs) == 0 {
			out += " After recover, run this command again: it goes on with the pull request."
		}
	}
	if len(theirs) > 0 {
		the := "the"
		if len(theirs) > 1 {
			the = "a"
		}
		out += cut(theirs) + " Recover does not release what " + the + " transaction holds: " +
			"unless it finds that nothing was applied, the transaction is COMMITTED or PARTIAL then, " +
			"and is in the way until it has landed, or was rolled back and the rollback has landed. " +
			"That landing is for the pull request of the transaction: its people or its jobs retry the apply or merge, and land it, " +
			"so the wait can be one for people. So wait for that after recover, and then run this command again."
	}
	return out
}

// quarantined is the answer of a command that is told to go on with a
// transaction that is QUARANTINED: an apply that continues it, a rollback of
// it, and its landing. Its apply was cut off, so nobody knows what it changed
// until recover has looked (DESIGN.md 13.2, "Leases"). The three answer alike:
// the report is blocked, and the finding names recover as the next action,
// with the command. left says what the command did not do.
func quarantined(rep *report.Report, tx registry.Tx, left string) {
	rep.Result = report.Blocked
	rep.Findings = append(rep.Findings, report.Finding{
		Code: "IN_DOUBT", Blocking: true,
		ConflictsWith: []report.TxRef{{Tx: tx.ID, Status: string(registry.Quarantined), PRRef: tx.PRRef}},
		NextActions:   []report.Action{{Action: "recover", Command: recoverCommand(tx.ID)}},
		Message: fmt.Sprintf("Transaction %s is QUARANTINED: its apply was cut off, and nobody knows yet what it changed. %s "+
			"\"tfbraid recover %s\" finds out what it did and brings the state up to date; then run this command again.", tx.ID, left, tx.ID),
	})
}

// continuesQuarantined answers an apply that is told to continue a
// transaction (-tx) that is QUARANTINED, before anything is planned. Only a
// PARTIAL one is continued, and the registry refuses the reservation of this
// one. The registry is read as the next reservation will see it: an apply
// that fell silent is QUARANTINED. One whose lease runs out only while the
// plan is made gets the same answer when the apply reserves (attempt).
func (opt ApplyOptions) continuesQuarantined(ctx context.Context) (report.Report, bool, error) {
	if opt.TxID == "" {
		return report.Report{}, false, nil
	}
	reg, _, err := opt.Coordinator.Load(ctx)
	if err != nil {
		return report.Report{}, false, fmt.Errorf("read the coordinator: %w", err)
	}
	tx, ok := registry.Expire(reg, opt.now()).Find(opt.TxID)
	if !ok || tx.Status != registry.Quarantined {
		return report.Report{}, false, nil
	}
	rep := txReport("apply", opt.now(), tx)
	quarantined(&rep, tx, "Nothing was planned or applied.")
	return rep, true, nil
}
