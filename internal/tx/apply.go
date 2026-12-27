package tx

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// ApplyOptions says what to apply and on whose word.
type ApplyOptions struct {
	PlanOptions // Coordinator is required
	Actor       registry.Actor
	// Digest is the plan digest that was approved. The plan is made again, and
	// applied only if it still has this digest. AutoApprove applies whatever
	// the plan is.
	Digest      string
	AutoApprove bool
	// Wait is how long to queue when another transaction is in the way.
	Wait time.Duration
	// AllowUntestedEngine applies with an engine that is newer than any that
	// tfbraid was tested with.
	AllowUntestedEngine bool
	// TxID continues the PARTIAL transaction with this ID. Without it, a PARTIAL
	// transaction of the same pull request is continued.
	TxID string
	// KeepState names a directory. An apply whose changes are made and whose
	// state the backend does not take writes its private state there, for
	// recover (DESIGN.md 13.7). The file has every attribute of what was
	// written, secrets included, and is not encrypted: without a directory,
	// nothing is kept (13.10).
	KeepState string

	// Registry holds the time limits and Poll the pause between attempts to
	// reserve; the zero values stand for the defaults.
	Registry registry.Options
	Poll     time.Duration

	// died is for tests: it is called when the engine has ended and nothing is
	// committed yet, and stands for the death of the process if it never
	// returns.
	died func()
}

// maxStale is how often a plan is made again because something landed while
// it was made.
const maxStale = 3

// Apply runs steps 1 to 6 of DESIGN.md 3.0: it plans, reserves the footprint,
// applies in a private workspace, and merges what it wrote into the shared
// state. The reservation stays until Land.
func Apply(ctx context.Context, opt ApplyOptions) (report.Report, error) {
	if opt.Coordinator == nil {
		return report.Report{}, errors.New("apply needs a coordinator")
	}
	if opt.Registry == (registry.Options{}) {
		opt.Registry = registry.DefaultOptions()
	}
	if opt.Poll == 0 {
		opt.Poll = 5 * time.Second
	}
	// Before anything but the repository is read, and before anything is
	// staged or run.
	if rep, refused := opt.RefuseHead(ctx); refused {
		return rep, nil
	}
	opt.exactHead = opt.approvesACommit()
	// A place for the state that cannot be used is said now, and not when
	// the changes are made and the state has nowhere to go.
	if rep, refused, err := opt.refuseKeepState(ctx, "apply"); refused || err != nil {
		return rep, err
	}
	m := opt.measure()
	key, err := opt.Coordinator.DigestKey(ctx)
	if err != nil {
		return report.Report{}, fmt.Errorf("read the coordinator: %w", err)
	}
	// A retry is planned with the inputs of the first attempt.
	if opt.Inputs, err = opt.retryInputs(ctx); err != nil {
		return report.Report{}, err
	}
	// One ID for all attempts, so that the place in the queue is kept.
	id := cmpOr(opt.TxID, newID(opt.now()))
	opt.retry = opt.TxID // the plan keeps what that transaction wrote before
	var queued []string
	for attempt := 1; ; attempt++ {
		rep, stale, err := opt.attempt(ctx, key, id, attempt == maxStale, m)
		if !stale {
			opt.leave(queued)
			m.record(ctx, rep, err)
			return rep, err
		}
		queued = kept(queued, id, rep)
		m.a.Replans++
		opt.logf("a transaction that conflicts with this one landed meanwhile: planning again")
	}
}

// endExpired stores what the leases that have run out mean, before the apply
// plans: a reservation that never began is given up, a retry that never began
// is PARTIAL again, and an apply that fell silent is QUARANTINED (DESIGN.md
// 13.2, "Leases"). A reservation does the same in its own step, so for most
// applies this only comes earlier. It matters for an apply that ends before
// it reserves: the plan is made on the registry as it is stored, and a retry
// of this pull request that reserved and died would stand there as RESERVED
// for ever, with every apply told to wait for it and none going on with it.
func (opt ApplyOptions) endExpired() error {
	if _, err := opt.update("", func(reg registry.Registry) (registry.Registry, error) {
		return registry.Expire(reg, opt.now()), nil
	}); err != nil {
		return fmt.Errorf("read the coordinator: %w", err)
	}
	return nil
}

// kept adds the IDs under which a stale attempt kept its place in the queue:
// the one of all attempts, and the one of the transaction that it went on
// with, if that is another.
func kept(queued []string, id string, rep report.Report) []string {
	if !slices.Contains(queued, id) {
		queued = append(queued, id)
	}
	if rep.Transaction != nil && rep.Transaction.ID != "" && !slices.Contains(queued, rep.Transaction.ID) {
		queued = append(queued, rep.Transaction.ID)
	}
	return queued
}

// leave gives up the places that earlier attempts kept while the plan was
// made again. A reservation has taken its own place already; an attempt that
// ends without one, because the new plan is refused or has nothing to do,
// would leave a place that nobody comes for, and one that is old enough is
// in the way of others until it runs out, the next run of this change among
// them.
func (opt ApplyOptions) leave(queued []string) {
	for _, id := range queued {
		if _, err := opt.update(id, func(reg registry.Registry) (registry.Registry, error) { return registry.Leave(reg, id), nil }); err != nil {
			opt.logf("warning: could not give up the place of %s in the queue; it runs out by itself: %v", id, err)
		}
	}
}

// attempt is one run from plan to commit. It returns stale if the plan has to
// be made again on a newer state.
func (opt ApplyOptions) attempt(ctx context.Context, key []byte, id string, last bool, m *measured) (rep report.Report, stale bool, err error) {
	c := opt.Coordinator
	tmp, err := os.MkdirTemp("", "tfbraid-")
	if err != nil {
		return rep, false, err
	}
	defer removeWorkspace(tmp, opt.logf)
	if err := opt.endExpired(); err != nil {
		return rep, false, err
	}
	made := m.during(&m.a.Planning)
	p, err := prepare(ctx, opt.PlanOptions, tmp, "apply")
	made()
	rep = p.rep
	if err != nil || rep.Result != report.OK {
		return rep, false, err
	}
	if f := untestedEngine(p.shared, opt.AllowUntestedEngine); f != nil {
		rep.Result, rep.Findings = report.Unsupported, append(rep.Findings, *f)
		return rep, false, nil
	}
	tx := p.tx(opt.PlanOptions, id)
	tx.Actor, tx.PlanDigest = opt.Actor, planDigest(key, p.found.Writes, p.bound)
	rep.Transaction = &report.Transaction{
		ID: tx.ID, Kind: tx.Kind, Status: "PLANNED", PRRef: tx.PRRef, BaseSerial: tx.BaseSerial, PlanDigest: tx.PlanDigest,
	}
	approved := opt.AutoApprove || tx.PlanDigest == opt.Digest
	if len(tx.Claims) == 0 && p.appliedDigest != "" && p.appliedDigest == opt.Digest {
		// The pull request is merged, and the plan that was approved is the
		// one that its transaction applied: that nothing is left of it is no
		// change of the plan. Nothing is applied on this approval.
		approved = true
	}
	m.planned(tx, len(p.found.Writes), opt.Digest, approved)
	if !approved {
		rep.Result = report.Blocked
		if p.bound.converted != "" {
			opt.logf("the approval covers files that a filter of git made and whose content the commit does not fix (the log names them above): " +
				"another content of one of them makes the plan another one, also if the base branch changed it")
		}
		if p.bound.lineEnds != "" {
			opt.logf("the approval covers that the git configuration here writes CR LF (%s): a plan that was made without that is another one", p.bound.lineEnds)
		}
		if len(p.found.Opaque) > 0 {
			// This report is the plan that an approval is asked for now.
			rep.Findings = append(rep.Findings, opaqueNote(p.found.Opaque, p.unlike))
		}
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "PLAN_CHANGED", Blocking: true, NextActions: []report.Action{{Action: "reapprove"}},
			Message: "The plan is not the one that was approved: what it writes, what it moves to another address, the content of its commit, " +
				"what the filters of git made of its files, what init fetched for it, or the losses that -accept-loss names are not what the digest was made of, or the digest is of a version of tfbraid that did not cover those. " +
				"Nothing was reserved or applied. Review this plan, and approve its commit and its digest together.",
		})
		return rep, false, nil
	}
	if len(tx.Claims) == 0 {
		rep.Transaction = nil
		if p.continues.id != "" {
			opt.logf("nothing is left to do for transaction %s, which stays PARTIAL and keeps its reservation: "+
				"\"tfbraid land -unfinished -base origin/main\" ends it, after the merge and a fetch", p.continues.id)
		}
		return rep, false, nil // nothing to reserve, nothing to apply
	}

	// Reserve the whole footprint, or queue for it.
	deadline := opt.now().Add(opt.Wait)
	var decision registry.Decision
	var reserved registry.Registry
	for {
		reserved, err = coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
			if _, ok := reg.Find(opt.TxID); opt.TxID != "" && !ok {
				// Reserving would begin another transaction under an ID that
				// the history may have already.
				return reg, fmt.Errorf("transaction %s cannot be continued: %w. It has ended, or there never was one; "+
					"without its ID, the change is applied as a new transaction", opt.TxID, registry.ErrNotFound)
			}
			if opt.TxID == "" && tx.PRRef != "" {
				// Continue what an earlier, failed apply of this pull request began.
				for _, old := range reg.Txs {
					if old.PRRef == tx.PRRef && old.Status == registry.Partial {
						tx.ID = old.ID
					}
				}
			}
			// The plan is a retry of the attempt that it was made after, and
			// of no other: if this apply waited while another apply of the
			// pull request failed part way, its plan is from before what that
			// one wrote, and Reserve says to plan again.
			tx = p.continues.retryOf(tx)
			if err := checkLineage(reg, tx.Lineage); err != nil {
				return reg, err
			}
			// One reading of the clock for both: what expires in this step
			// must not be old enough to be forgotten in it.
			now := opt.now()
			next, d, err := registry.Reserve(reg, tx, opt.Wait > 0, now, opt.Registry)
			decision = d
			return reserveAndForget(next, d, now, opt.Registry), err
		})
		if err != nil {
			if opt.Wait > 0 {
				// It may stand in the queue from an earlier round: a place
				// that nobody comes for is in the way of others.
				opt.leave([]string{tx.ID})
			}
			return rep, false, fmt.Errorf("reserve: %w", err)
		}
		if err := noteMode(&rep, reserved, opt.Strict); err != nil {
			return rep, false, err
		}
		if decision.Outcome != registry.Blocked {
			break
		}
		if opt.Wait > 0 {
			m.refused()
		}
		wait := time.NewTimer(opt.Poll)
		if !opt.now().Before(deadline) {
			wait.Reset(0)
		} else {
			opt.logf("waiting for %s", blockers(decision))
		}
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-wait.C:
		}
		if err != nil || !opt.now().Before(deadline) {
			m.unqueued()
			// A retry goes on under the ID of the transaction that it continues.
			rep.Transaction.ID = tx.ID
			rep.Result, rep.Transaction.Status = report.Blocked, opt.gaveUp(tx.ID, reserved)
			rep.Findings = append(rep.Findings, opt.refusedBy(decision, rep.Writes, p.shown)...)
			return rep, false, err
		}
	}
	m.unqueued()

	rep.Transaction.ID = tx.ID
	if decision.Outcome == registry.Stale {
		if !last {
			return rep, true, nil
		}
		rep.Result = report.Blocked
		rep.Findings = append(rep.Findings, opt.refusedBy(decision, rep.Writes, p.shown)...)
		return rep, false, nil
	}

	held, err := holderOf(opt, reserved, tx.ID)
	if err != nil {
		return rep, false, err
	}
	stop := held.keepAlive()
	defer stop()
	status := func() { rep.Transaction.Status = string(held.status) }
	status()

	// What will be written goes to the log first, with digests of what is
	// there now: after a crash nothing else has them.
	records, private, before, err := opt.recordPlanned(ctx, key, tx.ID, held.epoch, p)
	if err != nil {
		held.giveUp()
		status()
		return rep, false, fmt.Errorf("record what the transaction writes: %w", err)
	}
	// The journal of this attempt begins here, with what the attempt is about
	// to write, and nothing is applied if it cannot: recover tells the
	// attempts apart by these events.
	log := opt.journal(tx.ID, held.epoch)
	if err := log.begin(ctx); err != nil {
		held.giveUp()
		status()
		return rep, false, fmt.Errorf("begin the journal of the transaction: %w", err)
	}
	// On whose word it goes on where an object may be in another place: on
	// record before anything is applied.
	for _, a := range p.bound.lost {
		who := opt.lossAccepted(a, opt.Actor)
		if err := c.AppendEvent(ctx, tx.ID, who); err != nil {
			held.giveUp()
			status()
			return rep, false, fmt.Errorf("record who accepted that objects may stay in another place; nothing was applied: %w", err)
		}
		opt.logf("%s: going on although its object may be where its provider looked before, on the word of %s", a, who.IDValue)
	}
	// What this attempt was approved for and runs with: in the log of the
	// run, and in the journal, where it has to be before anything is applied.
	record := opt.approvalOf(key, held.epoch, rep.BaseSHA, rep.HeadSHA, tx.PlanDigest, p)
	opt.logApproval(tx.ID, "applying", record, opt.Digest, p)
	if err := log.approved(ctx, record); err != nil {
		held.giveUp()
		status()
		return rep, false, fmt.Errorf("record what the transaction was approved for: %w", err)
	}
	if err := log.planned(ctx, p.found.Writes, p.plannedBefore(before)); err != nil {
		held.giveUp()
		status()
		return rep, false, fmt.Errorf("say in the journal what the transaction is about to write: %w", err)
	}
	crash("apply:reserved")
	// From here on, cloud APIs are called. Whatever happens, the log and the
	// state must follow reality, so nothing below stops for a cancelled ctx.
	if err := held.advance(registry.Applying); err != nil {
		// The lease ran out while we waited. Nothing was done.
		status()
		return rep, false, fmt.Errorf("the reservation was lost before the apply started: %w", err)
	}
	status()
	crash("apply:applying")
	var failed []string
	seen, created := map[string]progress{}, creations{}
	var applyErr error
	if p.planFile != "" {
		opt.logf("applying %d changes as transaction %s", len(p.found.Writes), tx.ID)
		if n := len(p.found.Rebound); n > 0 {
			opt.logf("%d resources can get another provider configuration: the state takes the name of it from the engine", n)
		}
		applied := m.during(&m.a.Applying)
		applyErr = p.engineApply(ctx, opt.logf, func(e engine.ApplyEvent) {
			if e.Type == "apply_errored" {
				failed = append(failed, e.Address)
			}
			seen[e.Address] = seen[e.Address].with(e.Type)
			created.note(e)
			log.record(context.WithoutCancel(ctx), e)
			crash("apply:" + e.Type + ":" + e.Action)
		})
		applied()
	}
	log.complete(context.WithoutCancel(ctx), applyErr)
	if applyErr != nil {
		// Here, and in no report: see failedApply.
		opt.logf("the apply failed: %v", applyErr)
	}
	crash("apply:applied")
	if opt.died != nil {
		opt.died()
	}
	after := context.WithoutCancel(ctx)

	// What the engine did is committed, except where its state does not say
	// what a creation left: the engine was killed.
	var open []string
	written, cut := p.found.Touched(), errors.Is(applyErr, engine.ErrOutputCut)
	left, readErr := p.leftState(applyErr)
	ours := left.data
	created.lostState = left.lost
	commitErr := error(nil)
	if len(written) > 0 {
		if readErr != nil {
			commitErr = readErr
		} else if open, written, commitErr = p.toCommit(created, ours, private, applyErr, opt.logf); commitErr == nil && len(written) > 0 {
			commitErr = commit(after, p.shared, tmp, p.snapshot, ours, written)
		}
	}
	crash("apply:pushed")
	doubt := opt.recordOutcomes(after, key, tx.ID, held.epoch, p, records, ours, readErr, private, seen, applyErr == nil, cut, open, before)
	crash("apply:recorded")
	rep.Findings = afterApply(rep.Findings, p.unmade)

	var foreign *state.ForeignWriteError
	switch {
	case errors.As(commitErr, &foreign):
		// Someone wrote what we had reserved. Nothing was pushed; a person has
		// to look at it.
		err = held.advance(registry.Applied, registry.Quarantined)
		rep.Result = report.NeedsAttention
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "FOREIGN_WRITE", Blocking: true, Addresses: foreign.Addresses,
			Message:     "These resources changed in the shared state while this transaction held them. Its changes are applied but not in the state.",
			NextActions: []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", tx.ID}}},
		})
	case commitErr != nil:
		// The transaction stays as it is and keeps its footprint. Our state is
		// kept only where the user said that it may be (notCommitted).
		if applyErr == nil {
			held.advance(registry.Applied)
		}
		rep.Result = report.NeedsAttention
		rep.Findings = append(rep.Findings, opt.notCommitted(after, key, tx.ID, p.snapshot, ours, written, open, commitErr))
	case cut || left.unwritten || len(doubt)+len(open) > 0:
		// The engine ended and did not say how something ended that it had
		// begun, or a provider did not answer it, or its state does not have
		// what it said that it created, or it could not write its state. A
		// retry would plan that again, and create a second object if the
		// first exists: the transaction is left to recover, as after the
		// death of this process.
		err = held.advance(registry.Applied, registry.Quarantined)
		rep.Result = report.NeedsAttention
		rep.Findings = append(rep.Findings, leftToRecover("apply", tx.ID, slices.Concat(doubt, open), left.unwritten))
	case applyErr != nil:
		// What did happen is committed. The rest needs a retry.
		err = held.advance(registry.Partial)
		rep.Result = report.NeedsAttention
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "PARTIAL_APPLY", Blocking: true, Addresses: failed,
			Message:     failedApply("apply", failed) + " What was changed is in the state. The transaction keeps its footprint until it is retried or landed.",
			NextActions: []report.Action{{Action: "retry", Command: []string{"tfbraid", "apply", "-tx", tx.ID}}},
		})
	default:
		err = held.advance(registry.Applied, registry.Committed)
	}
	status()
	if err != nil {
		rep.Result = report.NeedsAttention
		return rep, false, fmt.Errorf("the transaction log could not be updated: %w", err)
	}
	return rep, false, nil
}

// refuseKeepState checks the directory that was named for a kept state
// (keepStatePlace) before anything is planned. A link of the work tree on
// the way is reported like any content of a commit that tfbraid refuses: as
// unsupported, with the link as the file of the finding.
func (opt ApplyOptions) refuseKeepState(ctx context.Context, command string) (report.Report, bool, error) {
	if opt.KeepState == "" {
		return report.Report{}, false, nil
	}
	_, err := keepStatePlace(ctx, opt.Dir, opt.KeepState)
	var feature unsupported
	if !errors.As(err, &feature) {
		return report.Report{}, false, err
	}
	opt.logf("%v", feature)
	rep := report.New(command, opt.now())
	rep.Result, rep.Findings = report.Unsupported, []report.Finding{feature.finding()}
	return rep, true, nil
}

// failedApply is how a finding begins that says that the engine failed while
// it applied. It says what tfbraid knows by itself: that it failed, and
// whether the engine named resources at which it did, which are the
// addresses of the finding. What the engine printed is not in it, and in no
// other part of a report: an engine prints the output of a provisioner that
// failed, and with it whatever secret the provisioner was given, and it
// prints the command, which is text of the pull request. A report becomes a
// comment that nobody masks (DESIGN.md 13.10). The log of the run has it.
func failedApply(what string, failed []string) string {
	where := "The engine named no resource at which it failed."
	if len(failed) > 0 {
		where = "The engine reported the failure at the resources listed here."
	}
	return "The " + what + " failed part way. " + where + " Why it failed is not in this report: " + engine.InTheLog + "."
}

// leftToRecover is the finding of an apply or a rollback whose engine ended
// without the end of something that it had begun, or whose output was not
// read to its end (DESIGN.md 13.7, "An engine that ends without an end"). The
// engine was killed while this process lived, or something that it had
// started held its output. doubt are the addresses whose write is recorded as
// in doubt, which is what began and has no end, and, after a cut output, what
// has no event at all; and those of the creations whose object the state of
// the engine does not have, or of which a provider gave no answer
// (creations.unknownTo). unwritten: the engine could not write its state
// where it belongs (leftState). A creation that failed after the engine had
// been told to stop is among them if the state lacks its object.
//
// The process could go on and call the transaction PARTIAL, as after an error
// of a provider. But an error of a provider is an end, and the state of the
// engine has what it left. Here nothing says what a creation left, and a retry
// plans it again without looking. So the transaction is QUARANTINED, and
// recover does the looking, as it does after the death of the process.
//
// How the engine ended is what the engine or the system said of it, and is in
// the log of the run alone, like every failure of an engine (failedApply).
func leftToRecover(what, id string, doubt []string, unwritten bool) report.Finding {
	slices.Sort(doubt)
	doubt = slices.Compact(doubt)
	message := "The engine of the " + what + " ended before it had reported how the changes listed here ended, or before it had written to its state what it created, " +
		"or it reported a creation as failed because the provider did not answer, or after it had been told to stop. "
	switch {
	case len(doubt) == 0 && unwritten:
		message = "The engine of the " + what + " could not write its state where it belongs. What it left in its place is what was used. "
	case len(doubt) == 0:
		message = "The output of the engine of the " + what + " was not read to its end. Every change that was read has an end, and whether that was all is not known. "
	}
	return report.Finding{
		Code: "IN_DOUBT", Blocking: true, Addresses: doubt,
		Message: message + "How the engine ended is not in this report: " + engine.InTheLog + ". " +
			"What the state of the engine has is in the state. Where the engine was creating, the real object may exist without the state knowing it, " +
			"and nothing was written to the state there. The transaction is QUARANTINED and keeps its footprint: tfbraid recover " + id +
			" reads the resources again, imports what the log has the ID of, and looks for what was being created or leaves it to a person. " +
			"Do not apply the change again before that.",
		NextActions: []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", id}}},
	}
}

// removeWorkspace deletes a private workspace when the command ends. It holds
// the state and the saved plan, so one that stays behind is said aloud
// (DESIGN.md 13.10).
func removeWorkspace(dir string, logf func(format string, args ...any)) {
	if err := os.RemoveAll(dir); err != nil {
		logf("warning: the private workspace %s could not be removed, and it holds the state without encryption. Remove it: %v", dir, err)
	}
}

// What the journal of a transaction says about a state that was kept: one
// event for each address that the apply was to write, with the digest of what
// the snapshot of the apply had there, and then one with the digest of the
// file. Like every digest of the log they are keyed (DESIGN.md 13.10).
const (
	eventStateBase = "state_base"
	eventStateKept = "state_kept"
)

// What the journal says about itself (DESIGN.md 13.3, 13.7). An attempt is one
// run of the engine under one reservation, and its events follow its
// journal_begun. journal_complete says that the engine of the attempt has
// ended and that every event which it reported is in the journal: what has no
// start there was not begun. Both name the attempt by the epoch at which it
// held the transaction (13.2), in the columns of the ID, so that the mark of
// one attempt is never taken for another.
const (
	eventJournalBegun    = "journal_begun"
	eventJournalComplete = "journal_complete"
	epochKey             = "epoch"
)

// journal_settled is what recover says about the journal when it ends with
// nothing in doubt: it has gone through the events that the journal had when
// it began, and no creation among them is open any more (DESIGN.md 13.7, "The
// last attempt"). The event has no address, `events` in the column of the ID
// key, and the number of those events in the column of the ID: the mark says
// nothing about an event that was appended after recover read the journal,
// wherever the mark itself comes to stand.
const (
	eventJournalSettled = "journal_settled"
	eventsKey           = "events"
)

// write_planned is what the journal of an attempt says about its plan
// (DESIGN.md 13.3, 13.7): one event for each address that the attempt is about
// to write, after journal_begun and before the engine is started, with the
// planned action and the keyed digest of what the snapshot of the attempt has
// at the address. No digest says that the snapshot has no object there. For
// an address to which the plan moves an object, it is the digest of that
// object, without the key of its instance (plannedBefore). The
// column of the ID key has `before@` and the epoch of the attempt, as
// journal_begun has it: an event that a process which had lost the
// transaction appends late, into the journal of a later attempt, is then not
// taken for one of that attempt. The record of the writes (tx_writes) keeps
// the digest from before the first attempt and the outcome of whoever wrote
// it last; these events say what the state had when this attempt began, and
// which addresses this attempt planned at all.
const (
	eventWritePlanned = "write_planned"
	beforeKey         = "before@"
)

// attemptJournal writes the journal of one attempt.
type attemptJournal struct {
	c     coord.Coordinator
	id    string
	epoch int64
	now   func() time.Time
	logf  func(format string, args ...any)
	// lost: an event of the engine was not stored.
	lost atomic.Bool
}

func (opt ApplyOptions) journal(id string, epoch int64) *attemptJournal {
	return &attemptJournal{c: opt.Coordinator, id: id, epoch: epoch, now: opt.now, logf: opt.logf}
}

func (j *attemptJournal) mark(typ string) coord.Event {
	return coord.Event{At: j.now(), Type: typ, IDKey: epochKey, IDValue: strconv.FormatInt(j.epoch, 10)}
}

// begin opens the journal of the attempt. It has to succeed before the engine
// is started. Without it a journal that an earlier attempt left complete, and
// that got no event of this one, would look like the complete journal of this
// one, and recover would take what this one created for not begun.
func (j *attemptJournal) begin(ctx context.Context) error {
	return j.c.AppendEvent(ctx, j.id, j.mark(eventJournalBegun))
}

// planned says in the journal what the attempt is about to write: writes are
// those of its plan, and before has the digests of its snapshot. It follows
// begin and the record of the approval (approved), and all of it has to be
// stored before the engine is started.
//
// Recover concludes from the list that the attempt did nothing at an address
// that is not on it (unjournalled): a list that lacked an address of a
// running engine would be worse than none. A list that ends early is of an
// attempt that applied nothing.
func (j *attemptJournal) planned(ctx context.Context, writes []discover.Write, before map[string]string) error {
	listed, epoch := map[string]bool{}, strconv.FormatInt(j.epoch, 10)
	for _, w := range writes {
		if listed[w.Address] {
			continue // one event for an address, with the action of its row (planned)
		}
		listed[w.Address] = true
		event := coord.Event{At: j.now(), Type: eventWritePlanned, Address: w.Address, Action: w.Action, IDKey: beforeKey + epoch, IDValue: before[w.Address]}
		if err := j.c.AppendEvent(ctx, j.id, event); err != nil {
			return errtext.Errorf("%s: %w", errtext.Name(w.Address), err)
		}
	}
	return nil
}

// record stores an event that the engine reported. The action is under way
// by then, so an event that is not stored is a warning, and the apply goes on
// (DESIGN.md 13.3). The journal is then not marked as complete.
func (j *attemptJournal) record(ctx context.Context, e engine.ApplyEvent) {
	event := coord.Event{At: j.now(), Type: e.Type, Address: e.Address, Action: e.Action, IDKey: e.IDKey, IDValue: e.IDValue}
	if err := j.c.AppendEvent(ctx, j.id, event); err != nil {
		j.lost.Store(true)
		j.logf("warning: could not record %s of %s: %v", e.Type, e.Address, err)
	}
}

// complete marks the journal as complete. It is called when the engine has
// ended, however it ended: from then on it reports nothing and begins
// nothing. Without the mark the journal is as good as before; recover then
// counts a creation that has no start in it as one that may have begun.
//
// Nor is there a mark if the engine's output was not read to its end
// (engine.ErrOutputCut): a start that it reported may not have been seen.
func (j *attemptJournal) complete(ctx context.Context, applyErr error) {
	if errors.Is(applyErr, engine.ErrOutputCut) {
		j.lost.Store(true)
	}
	if j.lost.Load() {
		j.logf("warning: the journal of transaction %s lacks an event, so it is not marked as complete", j.id)
		return
	}
	if err := j.c.AppendEvent(ctx, j.id, j.mark(eventJournalComplete)); err != nil {
		j.logf("warning: could not record that the journal of transaction %s is complete: %v", j.id, err)
	}
}

// notCommitted is the finding of an apply whose changes are made and whose
// state the backend did not take; commitErr says why.
//
// Our state has every attribute of what was written, secrets included, and a
// copy of it would outlive the command on the disk of a runner. So it is kept
// only if the user named a directory for it (DESIGN.md 13.7, 13.10). Without
// one, and whenever keeping fails, the journal has the ID of every object that
// was created, and recover rebuilds the rest from reality, as after a crash.
//
// Nor is it kept where it does not say what a creation left (open,
// creations.unknownTo): the engine was killed, and its state is not what the
// apply wrote. Recover with such a file would commit it and look for nothing.
// Without one it works from the log and the real resources, and finds those
// creations as after the death of a process.
func (opt ApplyOptions) notCommitted(ctx context.Context, key []byte, id string, snapshot, ours []byte, written, open []string, commitErr error) report.Finding {
	command := []string{"tfbraid", "recover", id}
	until := opt.now().Add(opt.Registry.Lease).UTC().Format(time.RFC3339)
	// Why, in the log alone: it is what the engine printed, or an error of
	// the file system with a path in it (failedApply).
	opt.logf("the shared state was not written: %v", commitErr)
	message := "The changes are applied, but the shared state was not written: the backend did not take it, or it could not be read. " +
		"Why is not in this report: " + engine.InTheLog + ". "
	rebuild := fmt.Sprintf("When the backend takes a state again, tfbraid recover %s brings the shared state up to date from the log and the real resources. "+
		"It can do so once the lease of the transaction has run out, at %s at the latest.", id, until)
	file, err := "", error(nil)
	if opt.KeepState != "" && len(open) == 0 {
		file, err = opt.keepState(ctx, key, id, snapshot, ours, written)
	}
	// The directory is a path that someone chose, and the errors are those
	// of a file system or a coordinator: the log has them, and the report
	// has the path where it is data, in the command.
	const named = "the directory that was named for it (-keep-state, or keep_state of the file)"
	switch {
	case len(open) > 0:
		// Which resources: in the log. An address is a name of the change.
		opt.logf("the state of the engine does not say what it created at %s: nothing of it is kept on disk", strings.Join(open, ", "))
		message += "The engine ended without its state saying what it had created at some of the resources listed here, " +
			"so nothing of that state was kept on disk: recover looks for those objects, which a file could not tell it. " +
			"The log of this run names them. " + rebuild
	case opt.KeepState == "":
		message += "Nothing of the state of this transaction was kept on disk. " + rebuild
	case file == "":
		opt.logf("the state of transaction %s could not be kept in %s: %v", id, opt.KeepState, err)
		message += "The state of this transaction could not be kept in " + named + "; the log of this run says why. Nothing of it is on disk. " + rebuild
	case err != nil:
		opt.logf("the state of transaction %s is in %s, but the log did not take its digest: %v", id, file, err)
		message += fmt.Sprintf("The state of this transaction is in %s, as the file %s, readable by its owner only and not encrypted, "+
			"but the log did not take its digest; the log of this run says why. "+
			"So recover will not take the file: it is for a person to read, and to delete. ", named, filepath.Base(file)) + rebuild
	default:
		opt.logf("the state of transaction %s is in %s", id, file)
		command = append(command, "-state", file)
		message += fmt.Sprintf("The state of this transaction is in %s, as the file %s, readable by its owner only and not encrypted: "+
			"the command of the next action has its path. "+
			"When the backend takes a state again, tfbraid recover %s with -state and that file writes what the transaction changed from the file to the shared state, and removes the file. "+
			"It can do so once the lease of the transaction has run out, at %s at the latest. "+
			"Without -state, recover rebuilds the state from the log and the real resources, and the file is yours to delete.", named, filepath.Base(file), id, until)
	}
	return report.Finding{
		Code: "STATE_NOT_COMMITTED", Blocking: true, Addresses: written, Message: message,
		NextActions: []report.Action{{Action: "recover", Command: command}},
	}
}

// keepState writes ours, the private state of a transaction, to the directory
// that the user named, and ties the file to the transaction in the log.
//
// Without a file, nothing is on disk. A file with an error is written, but
// the log does not have its digest, so recover refuses it.
//
// The log gets what recover needs to treat the file like the commit that
// failed: for each written address a digest of what the snapshot had there,
// by which a write of someone else is found, and a digest of the file with
// the ID of the transaction, so that no other file is taken for it. The file
// is written first: what only it knows is what the user asked to keep.
func (opt ApplyOptions) keepState(ctx context.Context, key []byte, id string, snapshot, ours []byte, written []string) (file string, err error) {
	if len(ours) == 0 {
		return "", errors.New("the transaction has no state of its own")
	}
	if id == "" || id == "." || id == ".." || id != filepath.Base(id) {
		return "", fmt.Errorf("the ID %q of the transaction cannot be part of a file name", id)
	}
	// Checked before the plan, and again now that engines have run: no link
	// of the work tree leads to the place.
	place, err := keepStatePlace(ctx, opt.Dir, opt.KeepState)
	if err != nil {
		return "", err
	}
	dir, err := place.open()
	if err != nil {
		return "", err
	}
	defer dir.Close()
	name := "tfbraid-" + id + ".tfstate"
	if err := writeOwnerOnlyIn(dir, name, ours); err != nil {
		return "", err
	}
	file = filepath.Join(place.dir, name)
	addresses := slices.Compact(slices.Sorted(slices.Values(written)))
	base, err := state.Digests(snapshot, key, addresses)
	if err != nil {
		return file, err
	}
	events := make([]coord.Event, 0, len(addresses)+1)
	for _, address := range addresses {
		events = append(events, coord.Event{At: opt.now(), Type: eventStateBase, Address: address, IDValue: base[address]})
	}
	// Last, so that a journal with this event has all of the others.
	events = append(events, coord.Event{At: opt.now(), Type: eventStateKept, IDValue: keptDigest(key, id, ours)})
	for _, event := range events {
		if err := opt.Coordinator.AppendEvent(ctx, id, event); err != nil {
			return file, err
		}
	}
	return file, nil
}

// keptDigest is the digest that ties a kept state to its transaction: of the
// bytes of the file and the ID. It is keyed like the digests of instances
// (state.Digests), because the log is read more widely than the state.
func keptDigest(key []byte, id string, data []byte) string {
	sum := hmac.New(sha256.New, key)
	sum.Write([]byte("tfbraid kept state\n" + id + "\n"))
	sum.Write(data)
	return "hmac-sha256:" + hex.EncodeToString(sum.Sum(nil))
}

// untestedEngine refuses an engine that tfbraid was not tested with: what it
// plans, prints, or writes to the state may have changed (DESIGN.md 13.6). A
// plan only warns.
func untestedEngine(e interface {
	Untested() bool
	String() string
}, allow bool) *report.Finding {
	if allow || !e.Untested() {
		return nil
	}
	return &report.Finding{
		Code: "UNSUPPORTED", Blocking: true,
		Message: "tfbraid was not tested with " + e.String() + ". To apply with it all the same, allow untested engines.",
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func firstLine(err error) string {
	lines := strings.Split(err.Error(), "\n")
	return strings.Join(lines[:min(2, len(lines))], ": ")
}

func blockers(d registry.Decision) string {
	var ids []string
	for _, b := range d.Blockers {
		ids = append(ids, cmpOr(b.PRRef, b.TxID))
	}
	return strings.Join(ids, ", ")
}

// update changes the registry without regard to a cancelled context.
func (opt ApplyOptions) update(id string, change func(registry.Registry) (registry.Registry, error)) (registry.Registry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return coord.Update(ctx, opt.Coordinator, change)
}

// gaveUp takes a transaction out of the queue that has waited long enough or
// was interrupted, and returns the status that it has from then on (DESIGN.md
// 8.1): ABORTED, for it reserved nothing and the registry forgets it; or what
// the registry keeps of it, as for a retry, which stays PARTIAL and holds what
// its earlier attempt wrote. asked is the registry as the last, refused
// reservation left it. If the registry cannot be written now, a transaction
// that asked for a place in the queue may still have it, and the status says
// so; one that did not ask is what it was when it was refused.
func (opt ApplyOptions) gaveUp(id string, asked registry.Registry) string {
	left, err := opt.update(id, func(reg registry.Registry) (registry.Registry, error) { return registry.Leave(reg, id), nil })
	if err != nil {
		if opt.Wait > 0 {
			opt.logf("warning: could not give up the place of %s in the queue; it runs out by itself: %v", id, err)
			return "WAITING"
		}
		left = asked
	}
	if tx, ok := left.Find(id); ok {
		return string(tx.Status)
	}
	return string(registry.Aborted)
}

// commit merges the written instances into the shared state and pushes it,
// again if the shared state moves in between (DESIGN.md 13.7). The data source
// instances that the transaction read again go with them, in state.Merge, and
// only with them: whether there is something to push, and whether an earlier
// push got through, is asked of the written instances alone. What a data
// source returned is a cache. It is not worth a push of its own, and another
// transaction may replace it at any time.
func commit(ctx context.Context, shared *engine.Dir, tmp string, snapshot, ours []byte, written []string) error {
	for {
		theirs, err := pullState(ctx, shared)
		if err != nil {
			return err
		}
		if same, err := state.Same(theirs, ours, written); err != nil || same {
			return err // nothing to write: nothing was changed, or it is there already
		}
		merged, err := state.Merge(snapshot, theirs, ours, written)
		if err != nil {
			return err
		}
		// As a new file each time: engines have run beside this directory by
		// now, and whatever is under the name is replaced, not written through.
		file := filepath.Join(tmp, "merged.tfstate")
		if err := writeOwnerOnly(file, merged); err != nil {
			return err
		}
		pushErr := shared.StatePush(ctx, file)
		if pushErr == nil {
			return nil
		}
		// The engine refuses a push when the state moved. Then try again on
		// the new state; any other failure would repeat.
		again, err := pullState(ctx, shared)
		if err != nil {
			return pushErr
		}
		before, _ := state.Serial(theirs)
		if now, _ := state.Serial(again); now == before {
			return pushErr
		}
	}
}

// holder is the transaction that this process holds.
type holder struct {
	opt    ApplyOptions
	id     string
	epoch  int64
	status registry.Status
}

// holderOf returns the holder of the transaction id as the reservation of this
// process left it: reserved is the registry that its granted reservation
// stored. The epoch is taken from there and not read again. A process that
// pauses after its reservation for longer than its lease, while another
// retries the transaction, would otherwise read the epoch of the other and
// go on beside it (DESIGN.md 13.2, "Leases").
func holderOf(opt ApplyOptions, reserved registry.Registry, id string) (*holder, error) {
	tx, ok := reserved.Find(id)
	if !ok {
		return nil, fmt.Errorf("transaction %s: %w", id, registry.ErrNotFound)
	}
	return &holder{opt: opt, id: id, epoch: tx.Epoch, status: tx.Status}, nil
}

// keepAlive renews the lease until the returned function is called.
func (h *holder) keepAlive() (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(h.opt.Registry.Lease / 3)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				err := h.renew(ctx)
				if err != nil && ctx.Err() == nil {
					h.opt.logf("warning: could not renew the lease: %v", err)
				}
			}
		}
	}()
	return func() { cancel(); <-done }
}

// renew renews the lease once. It has a third of the lease for it, however
// patient the coordinator is with its store: the renewals begin after one third
// and after two, so one that gets no answer still leaves the time for another
// before the lease ends.
func (h *holder) renew(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, h.opt.Registry.Lease/3)
	defer cancel()
	return h.opt.Coordinator.Heartbeat(ctx, h.id, h.epoch, h.opt.now().Add(h.opt.Registry.Lease))
}

// advance moves the transaction through the given statuses. If its lease ran
// out during the apply, others have quarantined it. As long as nobody took it
// over, this process is still the one that knows what happened: it skips
// APPLIED and goes on to the final status.
//
// A status that is already there counts as reached only at the epoch of this
// process, which is the case when a step is repeated after a lost answer. At
// another epoch it is the status of whoever took the transaction over or
// retried it, and this process must stop: DESIGN.md 13.2, "Leases".
func (h *holder) advance(path ...registry.Status) error {
	for _, to := range path {
		reg, err := h.opt.update(h.id, func(reg registry.Registry) (registry.Registry, error) {
			tx, _ := reg.Find(h.id)
			if tx.Epoch == h.epoch && (tx.Status == to || tx.Status == registry.Quarantined && to == registry.Applied) {
				return reg, nil
			}
			return registry.Advance(reg, h.id, h.epoch, to, h.opt.now(), h.opt.Registry)
		})
		if err != nil {
			return err
		}
		if tx, ok := reg.Find(h.id); ok {
			h.status = tx.Status
		}
		crash("advance:" + string(to))
	}
	return nil
}

// crashPoint is nil except in tests, which set it to kill the process at a
// named point. The points are where a crash must leave things recoverable:
// DESIGN.md 6, "Commit protocol".
var crashPoint func(point string)

func crash(point string) {
	if crashPoint != nil {
		crashPoint(point)
	}
}

// writtenAddresses returns the addresses of instances that a transaction holds
// for writing. A module, which a change of its providers holds as a whole, is
// none.
func writtenAddresses(tx registry.Tx) []string {
	var out []string
	for _, c := range tx.Claims {
		if address, ok := strings.CutPrefix(string(c.Key), "addr:"); ok && c.Mode == footprint.Write && !isModule(address) {
			out = append(out, address)
		}
	}
	slices.Sort(out)
	return out
}

// isModule reports whether an address is one of a module, and not of a resource
// in it.
func isModule(address string) bool {
	names, err := footprint.SplitAddress(address)
	if err != nil {
		return false
	}
	names = slices.DeleteFunc(slices.Clone(names), func(n string) bool { return strings.HasPrefix(n, "[") })
	for len(names) >= 2 && names[0] == "module" {
		names = names[2:]
	}
	return len(names) == 0
}
