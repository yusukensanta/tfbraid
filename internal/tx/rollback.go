package tx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// RollbackOptions says which transaction to roll back, and on whose word.
type RollbackOptions struct {
	// Dir is the initialized root module, in a git work tree that has the
	// commits of the transaction.
	Dir string
	// Base is the commit of the base branch as it is now.
	Base   string
	Engine string
	// Inputs are the inputs outside git that the plan needs (PlanOptions.Inputs).
	// Without any, and with DefaultInputs (PlanOptions.DefaultInputs), a
	// rollback that is continued uses those that it recorded.
	Inputs        []string
	DefaultInputs bool
	LeaveLFS      []string // PlanOptions.LeaveLFS
	Coordinator   coord.Coordinator
	// TxID is the transaction to roll back.
	TxID  string
	Actor registry.Actor
	// Digest is the digest of the plan of the rollback that was approved, and
	// AutoApprove applies whatever the plan is: a rollback is an apply.
	// Without either, the rollback is planned and reported, and nothing is
	// reserved or applied.
	Digest      string
	AutoApprove bool
	// AcceptLoss names the addresses whose write cannot be undone without a
	// loss, and whose loss is accepted (DESIGN.md 13.8).
	AcceptLoss []string
	// Wait is how long to queue when another transaction is in the way.
	Wait                time.Duration
	AllowUntestedEngine bool
	// KeepState names the directory for the private state if the shared state
	// cannot be written (ApplyOptions.KeepState). Without it nothing is kept.
	KeepState string
	// Strict is PlanOptions.Strict.
	Strict bool
	// Registry holds the time limits and Poll the pause between attempts to
	// reserve; the zero values stand for the defaults.
	Registry registry.Options
	Poll     time.Duration
	Now      func() time.Time
	Log      io.Writer
}

// apply returns the options of the apply that a rollback is. Base and Head
// are set for each plan.
func (opt RollbackOptions) apply() ApplyOptions {
	return ApplyOptions{
		PlanOptions: PlanOptions{Dir: opt.Dir, Engine: opt.Engine, Inputs: opt.Inputs, LeaveLFS: opt.LeaveLFS, Coordinator: opt.Coordinator, Now: opt.Now, Log: opt.Log, Strict: opt.Strict},
		Actor:       opt.Actor, Wait: opt.Wait, Registry: opt.Registry, Poll: opt.Poll, KeepState: opt.KeepState,
	}
}

// Rollback undoes what a transaction wrote (DESIGN.md 13.8). An engine can
// only move toward a configuration, so a rollback is a transaction of its
// own: it applies the configuration that the base branch has without the
// change of the transaction, with the footprint, the reservation, and the
// approval of any apply.
//
//   - It refuses while a later transaction builds on what the transaction
//     wrote, and for writes that cannot be undone.
//   - If the base branch has the change, the configuration is the base branch
//     with the change taken out, and the report names the commit that the
//     base branch then needs. If it does not, the configuration is the base
//     branch as it is.
//   - If the transaction still holds its reservation, the rollback takes it
//     over, and the transaction ends as LANDED.
//   - Afterwards it compares what the state has at each address that the
//     transaction wrote with the digest from before the transaction, and
//     reports what is not as it was.
//
// The rollback keeps its reservation until Land, like an apply.
func Rollback(ctx context.Context, opt RollbackOptions) (report.Report, error) {
	if opt.Coordinator == nil {
		return report.Report{}, errors.New("rollback needs a coordinator")
	}
	if opt.Registry == (registry.Options{}) {
		opt.Registry = registry.DefaultOptions()
	}
	if opt.Poll == 0 {
		opt.Poll = 5 * time.Second
	}
	// As for an apply: before anything is planned.
	keep := opt.apply()
	if rep, refused, err := keep.refuseKeepState(ctx, "rollback"); refused || err != nil {
		return rep, err
	}
	m := opt.apply().measure()
	key, err := opt.Coordinator.DigestKey(ctx)
	if err != nil {
		return report.Report{}, fmt.Errorf("read the coordinator: %w", err)
	}
	// One ID for all attempts, so that the place in the queue is kept.
	id := newID(opt.apply().now())
	var queued []string
	for attempt := 1; ; attempt++ {
		rep, stale, err := opt.attempt(ctx, key, id, attempt == maxStale, m)
		if !stale {
			opt.apply().leave(queued)
			m.record(ctx, rep, err)
			return rep, err
		}
		queued = kept(queued, id, rep)
		m.a.Replans++
		opt.apply().logf("a transaction that conflicts with the rollback landed meanwhile: planning again")
	}
}

// attempt is one run from the checks to the comparison. It returns stale if
// the plan has to be made again on a newer state.
func (opt RollbackOptions) attempt(ctx context.Context, key []byte, id string, last bool, m *measured) (rep report.Report, stale bool, err error) {
	apply := opt.apply()
	c, now, logf := opt.Coordinator, apply.now, apply.logf
	rep = report.New("rollback", now())

	reg, _, err := c.Load(ctx)
	if err != nil {
		return rep, false, fmt.Errorf("read the coordinator: %w", err)
	}
	reg = registry.Expire(reg, now()) // as the next reservation would see it
	x, err := findAnywhere(ctx, c, reg, opt.TxID)
	if err != nil {
		return rep, false, err
	}
	summary := &report.Rollback{Reverts: x.ID, PRRef: x.PRRef}
	rep.Rollback = summary
	switch x.Status {
	case registry.Landed, registry.Committed, registry.Partial:
	case registry.Aborted:
		return rep, false, fmt.Errorf("transaction %s was given up before it changed anything: there is nothing to roll back", x.ID)
	case registry.Quarantined:
		return rep, false, fmt.Errorf("transaction %s is QUARANTINED: nobody knows yet what it changed. Run \"tfbraid recover %s\" first", x.ID, x.ID)
	default:
		return rep, false, fmt.Errorf("transaction %s is %s: it is being applied. Roll it back when it has ended", x.ID, x.Status)
	}
	records, err := c.Writes(ctx, x.ID)
	if err != nil {
		return rep, false, fmt.Errorf("read what transaction %s wrote: %w", x.ID, err)
	}
	given, err := reboundBy(ctx, c, x.ID)
	if err != nil {
		return rep, false, err
	}
	if len(records) == 0 && len(given) == 0 {
		// Nothing says what was there before the transaction, so nothing
		// could say what a rollback has to undo, or whether it did.
		rep.Result = report.Unsupported
		rep.Findings = []report.Finding{{
			Code: "UNSUPPORTED", Blocking: true, NextActions: []report.Action{{Action: "ask_human"}},
			Message: "The log has no record of what transaction " + x.ID + " wrote: it wrote nothing, or it was applied before tfbraid " +
				"recorded writes. Without the digests from before it, a rollback cannot be checked. " +
				"Write the change that undoes it as a pull request, and apply that like any change.",
		}}
		return rep, false, nil
	}

	// A rollback that failed part way is continued, like an apply.
	earlier := continued(reg, x.ID)
	if earlier != nil {
		id = earlier.ID
		apply.Inputs = rememberedInputs(opt.Inputs, opt.DefaultInputs, *earlier, logf)
	}
	probe, err := writeProbe(records, given...)
	if err != nil {
		return rep, false, err
	}
	// 1. Does anything build on what the transaction wrote? The registry
	// forgets transactions, so what ended after this one began is taken from
	// the history as well.
	later := past{c: c, after: x.SnapshotSeq, since: x.CreatedAt.Add(-clockSkew)}
	view, whole, err := later.with(ctx, reg)
	if err != nil {
		return rep, false, err
	}
	if !whole {
		rep.Result, rep.Findings = report.Unsupported, []report.Finding{historyGone(x.ID)}
		return rep, false, nil
	}
	deps, err := dependents(view, x, probe, id)
	if err != nil {
		return rep, false, err
	}
	if len(deps) > 0 {
		rep.Result, rep.Findings = report.Blocked, []report.Finding{dependentTx(x.ID, deps)}
		return rep, false, nil
	}
	// 2. Can every write be undone?
	irreversible, lossy, err := lossOf(x.ID, records, opt.AcceptLoss, given...)
	slip := errors.Is(err, errSlip)
	if err != nil && !slip {
		return rep, false, err
	}
	if f := notReversible(x.ID, irreversible, lossy); len(f) > 0 {
		rep.Result, rep.Findings = report.Blocked, f
		if len(irreversible) > 0 {
			rep.Result = report.Unsupported // no option makes it possible
		}
		return rep, false, nil
	}

	// 3. The configuration without the change of the transaction.
	at, err := config.Locate(ctx, opt.Dir)
	if err != nil {
		return rep, false, err
	}
	repo := at.Repo
	asIs := earlier != nil && earlier.BaseSHA == earlier.HeadSHA // as its first attempt applied
	change, err := changeOf(ctx, c, repo, x)
	if err != nil {
		return rep, false, err
	}
	if change.HeadSHA != x.HeadSHA || change.BaseSHA != x.BaseSHA {
		logf("the last attempt of transaction %s applied the base branch, which had its change already: what is taken out is the change of the attempt before, "+
			"of commit %s on %s", x.ID, change.HeadSHA, change.BaseSHA)
	}
	target, err := revertTarget(ctx, repo, opt.Base, change, asIs)
	if err != nil {
		return rep, false, err
	}
	rep.BaseSHA, rep.HeadSHA = target.recordedBase, target.recordedHead
	if len(target.conflicts) > 0 {
		rep.Result, rep.Findings = report.Blocked, []report.Finding{revertConflict(x.ID, target.conflicts)}
		return rep, false, nil
	}
	summary.RevertCommit = target.revert
	if target.revert != "" {
		logf("the base branch without the change of transaction %s is commit %s", x.ID, target.revert)
	} else {
		logf("the base branch does not have the change of transaction %s: applying the base branch as it is", x.ID)
	}

	// 4. From here on it is an apply of that configuration (DESIGN.md 3.0).
	tmp, err := os.MkdirTemp("", "tfbraid-")
	if err != nil {
		return rep, false, err
	}
	defer removeWorkspace(tmp, logf)
	apply.Base, apply.Head = target.base, target.head
	// The commits of the plan can be made for it. Whether the base branch is
	// as new as the log is asked of the commit that they were made from.
	apply.branch = baseBranch{name: opt.Base, sha: target.recordedBase}
	apply.builds = []string{x.ID}
	if earlier != nil {
		apply.builds = append(apply.builds, earlier.ID)
	}
	made := m.during(&m.a.Planning)
	p, err := prepare(ctx, apply.PlanOptions, tmp, "rollback")
	made()
	// The commits that were planned exist only to plan: the report and the
	// log name the ones that say the same and that others can have.
	p.rep.BaseSHA, p.rep.HeadSHA, p.rep.Rollback = target.recordedBase, target.recordedHead, summary
	rep = p.rep
	if err != nil {
		// The plans are named as for a change. Say what they are here.
		sides := `"base" is the base branch, and "head" is the base branch without the change`
		if target.revert == "" {
			sides = `"base" is the configuration with the change, and "head" is the base branch as it is`
		}
		return rep, false, fmt.Errorf("plan the rollback of transaction %s: %w\n(in this plan, %s)", x.ID, err, sides)
	}
	if rep.Result != report.OK {
		return rep, false, nil
	}
	if f := untestedEngine(p.shared, opt.AllowUntestedEngine); f != nil {
		rep.Result, rep.Findings = report.Unsupported, append(rep.Findings, *f)
		return rep, false, nil
	}
	again, other := madeAgain(p.found.Writes), otherObjects(p.found.Writes)
	if slip {
		// Only the plan says which of the accepted addresses are no slip.
		if _, lossy, err = lossOf(x.ID, records, opt.AcceptLoss, slices.Concat(given, again, other)...); err != nil {
			return rep, false, err
		}
		if len(lossy) > 0 {
			rep.Result, rep.Findings = report.Blocked, append(rep.Findings, notReversible(x.ID, nil, lossy)...)
			return rep, false, nil
		}
	}
	tx := p.tx(apply.PlanOptions, id)
	tx.Kind, tx.Reverts, tx.Actor, tx.PlanDigest = "rollback", x.ID, opt.Actor, planDigest(key, p.found.Writes, p.bound)
	if earlier != nil {
		// The plan was made after that attempt of the rollback, which the
		// registry showed before the state was read. If another run has
		// continued it since, the reservation says to plan again.
		tx.Continues = earlier.Epoch
	}
	rep.Transaction = &report.Transaction{
		ID: tx.ID, Kind: tx.Kind, Status: "PLANNED", BaseSerial: tx.BaseSerial, PlanDigest: tx.PlanDigest,
	}
	if len(tx.Claims) == 0 {
		// The configuration asks for nothing: what the transaction wrote is
		// gone already, or the base branch keeps it. Nothing is reserved.
		rep.Transaction = nil
		if earlier != nil {
			// The first run did all of it before it failed. Its transaction
			// cannot reserve nothing; it ends when it lands.
			rep.Transaction = &report.Transaction{
				ID: earlier.ID, Kind: earlier.Kind, Status: string(earlier.Status), BaseSerial: earlier.BaseSerial, PlanDigest: earlier.PlanDigest,
			}
			logf("nothing is left to do for the rollback %s: land it with -unfinished and -base origin/main to end it", earlier.ID)
		}
		err := opt.compare(key, &rep, records, p.snapshot, nil, p.missed)
		return rep, false, err
	}
	if lost := filter(union(again, other), func(a string) bool { return !slices.Contains(opt.AcceptLoss, a) }); len(lost) > 0 {
		rep.Result, rep.Findings = report.Blocked, append(rep.Findings, notReversible(x.ID, nil, lost)...)
		rep.Transaction = nil
		return rep, false, nil
	}
	approved := opt.AutoApprove || tx.PlanDigest == opt.Digest
	m.planned(tx, len(p.found.Writes), opt.Digest, approved)
	if !approved {
		message := "The plan of the rollback is not the one that was approved. Review it and approve its digest."
		if opt.Digest == "" {
			message = "The rollback is planned, and nothing is reserved or applied. Review what it would write, " +
				"then run it again with -digest and the digest of this plan."
		}
		rep.Result = report.Blocked
		if len(p.found.Opaque) > 0 {
			// As for an apply: this report is the plan that an approval is asked for.
			rep.Findings = append(rep.Findings, opaqueNote(p.found.Opaque, p.unlike))
		}
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "PLAN_CHANGED", Blocking: true, NextActions: []report.Action{{Action: "reapprove"}}, Message: message,
		})
		return rep, false, nil
	}

	// Reserve the whole footprint, or queue for it. A transaction that still
	// holds what it wrote hands it over in the same step.
	var decision registry.Decision
	var late []dependent
	reserve := func(reg registry.Registry) (registry.Registry, error) {
		late, decision = nil, registry.Decision{}
		current, err := findAnywhere(ctx, c, reg, x.ID)
		if err != nil {
			return reg, err
		}
		// Asked again where it counts: a transaction that reserved since the
		// first look is in this registry, or was forgotten by it since.
		if view, whole, err = later.with(ctx, reg); err != nil || !whole {
			return reg, err
		}
		if late, err = dependents(view, current, probe, tx.ID); err != nil || len(late) > 0 {
			return reg, err
		}
		if err := checkLineage(reg, tx.Lineage); err != nil {
			return reg, err
		}
		at := now() // one reading of the clock for both, as in apply
		next, d, err := reserveOver(reg, tx, current, opt.Wait > 0, at, opt.Registry)
		if err != nil {
			return reg, err
		}
		decision = d
		return reserveAndForget(next, d, at, opt.Registry), nil
	}
	deadline := now().Add(opt.Wait)
	var reserved registry.Registry
	for {
		if reserved, err = coord.Update(ctx, c, reserve); err != nil {
			if opt.Wait > 0 {
				apply.leave([]string{tx.ID}) // as in an apply
			}
			return rep, false, fmt.Errorf("reserve: %w", err)
		}
		if err := noteMode(&rep, reserved, opt.Strict); err != nil {
			return rep, false, err
		}
		if len(late) > 0 || !whole {
			apply.update(tx.ID, func(reg registry.Registry) (registry.Registry, error) { return registry.Leave(reg, tx.ID), nil })
			rep.Result, rep.Transaction = report.Blocked, nil
			if !whole {
				rep.Result, rep.Findings = report.Unsupported, append(rep.Findings, historyGone(x.ID))
			} else {
				rep.Findings = append(rep.Findings, dependentTx(x.ID, late))
			}
			return rep, false, nil
		}
		if decision.Outcome != registry.Blocked {
			break
		}
		if opt.Wait > 0 {
			m.refused()
		}
		wait := time.NewTimer(opt.Poll)
		if !now().Before(deadline) {
			wait.Reset(0)
		} else {
			logf("waiting for %s", blockers(decision))
		}
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-wait.C:
		}
		if err != nil || !now().Before(deadline) {
			m.unqueued()
			rep.Result, rep.Transaction.Status = report.Blocked, apply.gaveUp(tx.ID, reserved)
			rep.Findings = append(rep.Findings, forecast(decision, rep.Writes, p.shown)...)
			return rep, false, err
		}
	}
	m.unqueued()

	if decision.Outcome == registry.Stale {
		if !last {
			return rep, true, nil
		}
		rep.Result = report.Blocked
		rep.Findings = append(rep.Findings, forecast(decision, rep.Writes, p.shown)...)
		return rep, false, nil
	}

	held, err := holderOf(apply, reserved, tx.ID)
	if err != nil {
		return rep, false, err
	}
	stop := held.keepAlive()
	defer stop()
	status := func() { rep.Transaction.Status = string(held.status) }
	status()

	// What will be written goes to the log first, as for any apply: the
	// rollback can be rolled back by it.
	planned, private, before, err := apply.recordPlanned(ctx, key, tx.ID, held.epoch, p)
	if err != nil {
		held.giveUp()
		status()
		return rep, false, fmt.Errorf("record what the rollback writes: %w", err)
	}
	// The journal of this attempt begins here, as for any apply.
	log := apply.journal(tx.ID, held.epoch)
	if err := log.begin(ctx); err != nil {
		held.giveUp()
		status()
		return rep, false, fmt.Errorf("begin the journal of the rollback: %w", err)
	}
	// As for any apply: what it was approved for, in the log and the journal.
	apply.AutoApprove = opt.AutoApprove
	record := apply.approvalOf(key, held.epoch, rep.BaseSHA, rep.HeadSHA, tx.PlanDigest, p)
	apply.logApproval(tx.ID, "rolling back "+x.ID, record, opt.Digest, p)
	if err := log.approved(ctx, record); err != nil {
		held.giveUp()
		status()
		return rep, false, fmt.Errorf("record what the rollback was approved for: %w", err)
	}
	if err := log.planned(ctx, p.found.Writes, p.plannedBefore(before)); err != nil {
		held.giveUp()
		status()
		return rep, false, fmt.Errorf("say in the journal what the rollback is about to write: %w", err)
	}
	// From here on, cloud APIs are called. Whatever happens, the log and the
	// state must follow reality, so nothing below stops for a cancelled ctx.
	took, err := opt.start(held, x.ID)
	if err != nil {
		// The lease ran out while we waited. Nothing was done, and the
		// transaction keeps what it holds.
		status()
		return rep, false, fmt.Errorf("the reservation was lost before the apply started: %w", err)
	}
	summary.TookOver = took
	status()
	var failed []string
	seen, created := map[string]progress{}, creations{}
	var applyErr error
	if p.planFile != "" {
		logf("applying %d changes as transaction %s, the rollback of %s", len(p.found.Writes), tx.ID, x.ID)
		applied := m.during(&m.a.Applying)
		applyErr = p.engineApply(ctx, logf, func(e engine.ApplyEvent) {
			if e.Type == "apply_errored" {
				failed = append(failed, e.Address)
			}
			seen[e.Address] = seen[e.Address].with(e.Type)
			created.note(e)
			log.record(context.WithoutCancel(ctx), e)
		})
		applied()
	}
	after := context.WithoutCancel(ctx)
	log.complete(after, applyErr)
	if applyErr != nil {
		logf("the apply of the rollback failed: %v", applyErr) // here, and in no report (failedApply)
	}

	// As for any apply: nothing is committed where the state of the engine
	// does not say what a creation left.
	var open []string
	written, cut := p.found.Touched(), errors.Is(applyErr, engine.ErrOutputCut)
	left, readErr := p.leftState(applyErr)
	ours := left.data
	created.lostState = left.lost
	commitErr := readErr
	if commitErr == nil {
		open, written, commitErr = p.toCommit(created, ours, private, applyErr, logf)
	}
	if commitErr == nil && len(written) > 0 {
		commitErr = commit(after, p.shared, tmp, p.snapshot, ours, written)
	}
	doubt := apply.recordOutcomes(after, key, tx.ID, held.epoch, p, planned, ours, readErr, private, seen, applyErr == nil, cut, open, before)

	rep.Findings = afterApply(rep.Findings, p.unmade)
	retry := []string{"tfbraid", "rollback", x.ID}
	var foreign *state.ForeignWriteError
	switch {
	case errors.As(commitErr, &foreign):
		// Someone wrote what we had reserved. Nothing was pushed; a person has
		// to look at it.
		err = held.advance(registry.Applied, registry.Quarantined)
		rep.Result = report.NeedsAttention
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "FOREIGN_WRITE", Blocking: true, Addresses: foreign.Addresses,
			Message:     "These resources changed in the shared state while the rollback held them. Its changes are applied but not in the state.",
			NextActions: []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", tx.ID}}},
		})
	case commitErr != nil:
		// The transaction stays as it is and keeps its footprint. Its state is
		// kept only where the user said that it may be, as for any apply.
		if applyErr == nil {
			held.advance(registry.Applied)
		}
		rep.Result = report.NeedsAttention
		rep.Findings = append(rep.Findings, apply.notCommitted(after, key, tx.ID, p.snapshot, ours, written, open, commitErr))
	case cut || left.unwritten || len(doubt)+len(open) > 0:
		// The engine did not say how something ended that it had begun, or a
		// provider did not answer it, or its state does not have what it
		// created, or it could not write its state: the rollback is left to
		// recover, as an apply is.
		err = held.advance(registry.Applied, registry.Quarantined)
		rep.Result = report.NeedsAttention
		rep.Findings = append(rep.Findings, leftToRecover("rollback", tx.ID, slices.Concat(doubt, open), left.unwritten))
	case applyErr != nil:
		// What did happen is committed. The rest needs another run.
		err = held.advance(registry.Partial)
		rep.Result = report.NeedsAttention
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "PARTIAL_APPLY", Blocking: true, Addresses: failed,
			Message: failedApply("rollback", failed) + " What was changed is in the state. " +
				"The rollback keeps its footprint until it is run again or landed.",
			NextActions: []report.Action{{Action: "retry", Command: retry}},
		})
	default:
		err = held.advance(registry.Applied, registry.Committed)
	}
	status()
	if err != nil {
		rep.Result = report.NeedsAttention
		return rep, false, fmt.Errorf("the transaction log could not be updated: %w", err)
	}
	if rep.Result != report.OK {
		return rep, false, nil
	}

	// 5. Is everything as it was before the transaction?
	if err := opt.compare(key, &rep, records, ours, again, p.missed); err != nil {
		return rep, false, fmt.Errorf("the rollback is applied and committed, but the result could not be compared with what was there before: %w", err)
	}
	if target.revert != "" {
		// As after any apply before its merge: the base branch does not have
		// what was applied. Here nobody has made the commit yet.
		// With both addresses of an object that the rollback moved back:
		// the base branch wants it under the one that it left, and wants
		// nothing under the one that has it now.
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "CONFIG_DRIFT", Addresses: written,
			Message: "The base branch still has the change of transaction " + x.ID + ", and these resources are no longer as it wants them. " +
				"Commit " + target.revert + " is the base branch without that change, and it is in this repository only: " +
				"put it on the base branch, with a pull request or a push, then fetch it and land the rollback (tfbraid land -base origin/main " + tx.ID + "). " +
				"Until then the rollback holds what it wrote.",
			NextActions: []report.Action{{
				Action: "repair_config", Command: pushRevert(target.revert, x.ID),
			}},
		})
	}
	return rep, false, nil
}

// reserveOver reserves the footprint of the rollback tx. If the transaction
// that it rolls back, reverted, still holds its reservation, that reservation
// is not in the way, and the rollback reserves all of it as well: until the
// apply starts both hold it, so nothing that the transaction reserved is free
// in between. Only a transaction that no process is working on can be taken
// over like this.
func reserveOver(reg registry.Registry, tx, reverted registry.Tx, queue bool, now time.Time, opt registry.Options) (registry.Registry, registry.Decision, error) {
	if !reverted.Status.Holds() {
		return registry.Reserve(reg, tx, queue, now, opt)
	}
	at := slices.IndexFunc(reg.Txs, func(t registry.Tx) bool { return t.ID == reverted.ID })
	if at < 0 {
		return reg, registry.Decision{}, fmt.Errorf("transaction %s: %w", reverted.ID, registry.ErrNotFound)
	}
	if reverted.Status != registry.Committed && reverted.Status != registry.Partial {
		return reg, registry.Decision{}, fmt.Errorf("transaction %s is %s now: it is being applied. Roll it back when it has ended", reverted.ID, reverted.Status)
	}
	view := reg
	view.Txs = slices.Delete(slices.Clone(reg.Txs), at, at+1)
	tx.TakesOver = reverted.Claims
	next, decision, err := registry.Reserve(view, tx, queue, now, opt)
	if err != nil {
		return reg, decision, err
	}
	next.Txs = slices.Insert(slices.Clone(next.Txs), at, reverted)
	return next, decision, nil
}

// start moves the rollback to APPLYING. In the same step the transaction that
// it rolls back, if it still holds its reservation, ends as LANDED: from here
// on the rollback changes what that one wrote, and holds all that it held.
// Before this step a rollback that gives up leaves the transaction as it was.
func (opt RollbackOptions) start(held *holder, reverts string) (took bool, err error) {
	apply := opt.apply()
	_, err = apply.update(held.id, func(reg registry.Registry) (registry.Registry, error) {
		took = false
		var err error
		if tx, _ := reg.Find(held.id); tx.Status != registry.Applying || tx.Epoch != held.epoch {
			if reg, err = registry.Advance(reg, held.id, held.epoch, registry.Applying, apply.now(), opt.Registry); err != nil {
				return reg, err
			}
		}
		old, ok := reg.Find(reverts)
		if !ok || !old.Status.Holds() {
			return reg, nil
		}
		took = true
		return registry.Advance(reg, reverts, old.Epoch, registry.Landed, apply.now(), opt.Registry)
	})
	if err != nil {
		return false, err
	}
	held.status = registry.Applying
	return took, nil
}

// compare says in the report whether each address that the transaction wrote
// is in the given state as it was before the transaction (DESIGN.md 13.8,
// step 5). What differs is a note: the rollback is done all the same.
//
// again are the addresses at which the rollback created an object in place of
// one that the old provider did not find. They differ, whatever the records
// say. A transaction without records left nothing to compare with.
//
// missed are the addresses at which the settings of before, or the provider of
// before, did not find what the state has. That nothing is there now says
// nothing: what the transaction created may be alive where its provider looked.
func (opt RollbackOptions) compare(key []byte, rep *report.Report, records []coord.Write, current []byte, again, missed []string) error {
	var written []string
	for _, r := range records {
		if !untouched(r) {
			written = append(written, r.Address)
		}
	}
	digests, err := state.Digests(current, key, written)
	if err != nil {
		return err
	}
	var differing []string
	for _, r := range records {
		if slices.Contains(written, r.Address) && (digests[r.Address] != r.BeforeDigest || digests[r.Address] == "" && slices.Contains(missed, r.Address)) {
			differing = append(differing, r.Address)
		}
	}
	rep.Rollback.Compared = len(records) > 0
	rep.Rollback.Restored = len(written) - len(differing)
	differing = union(differing, again)
	rep.Rollback.Differing = len(differing)
	if len(differing) > 0 {
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "NOT_RESTORED", Addresses: differing,
			Message: "These resources are not in the state as they were before transaction " + rep.Rollback.Reverts + ". " +
				"An object that was created again has a new ID, and what its provider computes can differ; " +
				"an object that the configuration of the base branch keeps is still there. " +
				"Where the transaction gave the provider other settings, such as another region or account, or gave the resource another provider, " +
				"an object that it created may still be there: the rollback did not find it and did not destroy it.",
		})
	}
	return nil
}

// continued returns the rollback of the transaction id that failed part way
// and holds its footprint, if there is one: another run goes on with it.
func continued(reg registry.Registry, id string) *registry.Tx {
	for _, tx := range reg.Txs {
		if tx.Kind == "rollback" && tx.Reverts == id && tx.Status == registry.Partial {
			return &tx
		}
	}
	return nil
}

// untouched reports whether a record says that the transaction left its
// address alone: the write was not begun, and the state has no object there
// that it did not have before the transaction. Only then is there nothing to
// undo, nothing that another transaction can have built on, and nothing to
// compare.
//
// "Not begun" alone does not say that. It is about the last attempt, and
// about what the engine does to an object. An object can be at the address
// all the same, where the state had none before the transaction: the plan
// moved it there, which is in the state whether the change of the object
// began or not, and which a rollback undoes by destroying it there, if a
// moved block brought it (DESIGN.md 13.8). Or an earlier attempt created it,
// and the retry planned the address again and did not get to it. Either way
// the transaction put it there.
//
// Where the state had an object before, another digest does not tell as
// much, and is not asked: reading an object again changes what the state has
// of it (DESIGN.md 13.1 step 5, and recover), and that is no write.
func untouched(r coord.Write) bool {
	appeared := r.BeforeDigest == "" && r.AfterDigest != ""
	return r.Outcome == "not_started" && !appeared
}

// writeProbe returns a footprint that claims every recorded write of a
// transaction, as the transaction claimed it.
//
// rebound are the instances that it gave another provider: the commit took them
// as they were read through that, so what came later was planned from it.
func writeProbe(records []coord.Write, rebound ...string) (*footprint.Footprint, error) {
	var claims []footprint.Claim
	for _, r := range records {
		if untouched(r) {
			continue // nothing was written there
		}
		claims = append(claims, footprint.Claim{Key: footprint.Addr(r.Address), Mode: footprint.Write, Changed: r.ChangedPaths})
	}
	for _, a := range rebound {
		claims = append(claims, footprint.Claim{Key: footprint.Addr(a), Mode: footprint.Write})
	}
	return footprint.New(claims)
}

// dependent is a transaction that builds on what another one wrote.
type dependent struct {
	tx        registry.Tx
	addresses []string // of the writes that it read or wrote
}

// dependents returns the transactions that read or wrote what x wrote, after
// x wrote it: undoing x under them would take away what they were planned
// from. The newest comes first, which is the order to roll them back in.
// probe claims the recorded writes of x, and self is the rollback that asks.
// reg is the registry with what it has forgotten since x read the state
// (past.with): a dependent transaction counts however long ago it ended.
//
// Later is said by the log, not by a clock: every transaction counts unless
// it released its footprint before x read the state. One that held a
// conflicting footprint while x did cannot exist (DESIGN.md 13.2), so what is
// left came after. Not counted are:
//   - transactions that were given up, which did nothing;
//   - the repairs of reconcile that change no resource: they write to the
//     state what a real object has become, and build on nothing. A repair
//     that applied the base branch (reconcile -apply) wrote resources, and
//     counts like any transaction;
//   - a later transaction that a rollback has undone, and that rollback with
//     it: what the one built on the writes of x, the other took away. A
//     rollback that is itself undone undoes nothing;
//   - a rollback of a dependent transaction that has not ended: the dependent
//     one is listed, and rolling that back goes on with it.
func dependents(reg registry.Registry, x registry.Tx, probe *footprint.Footprint, self string) ([]dependent, error) {
	later, touched := map[string]bool{}, map[string][]string{}
	for _, tx := range reg.Txs {
		earlier := tx.Status == registry.Landed && tx.ReleasedSeq <= x.SnapshotSeq
		if tx.ID == x.ID || tx.ID == self || tx.Status == registry.Aborted || refreshOnly(tx) || earlier {
			continue
		}
		later[tx.ID] = true
		fp, err := footprint.New(tx.Claims)
		if err != nil {
			return nil, fmt.Errorf("transaction %s: %w", tx.ID, err)
		}
		for _, c := range footprint.Conflicts(probe, fp) {
			if a := strings.TrimPrefix(string(c.Mine.Key), "addr:"); !slices.Contains(touched[tx.ID], a) {
				touched[tx.ID] = append(touched[tx.ID], a)
			}
		}
	}
	var out []dependent
	undone := map[string]bool{}
	// A rollback comes after what it reverts: the registry keeps transactions
	// in the order in which they reserved, and past.with orders them by when
	// they ended.
	for i := len(reg.Txs) - 1; i >= 0; i-- {
		tx := reg.Txs[i]
		if !later[tx.ID] || undone[tx.ID] {
			continue
		}
		if tx.Kind == "rollback" && later[tx.Reverts] {
			if tx.Status == registry.Committed || tx.Status == registry.Landed {
				undone[tx.Reverts] = true
			}
			if len(touched[tx.Reverts]) > 0 {
				continue // it mirrors what that one did to the writes of x
			}
		}
		if len(touched[tx.ID]) > 0 {
			out = append(out, dependent{tx: tx, addresses: touched[tx.ID]})
		}
	}
	return out, nil
}

// historyGone is the finding for a rollback of which nobody can tell whether
// later transactions forbid it.
func historyGone(id string) report.Finding {
	return report.Finding{
		Code: "UNSUPPORTED", Blocking: true, NextActions: []report.Action{{Action: "ask_human"}},
		Message: "Transactions that ended after transaction " + id + " began are missing in the history of the coordinator: their records were deleted. " +
			"One of them may have read or changed what the transaction wrote, and undoing it would then take away what that one was planned from. " +
			"tfbraid does not roll this transaction back. Write the change that undoes it as a pull request, and apply that like any change.",
	}
}

// dependentTx is the finding for a rollback that later transactions forbid.
func dependentTx(id string, deps []dependent) report.Finding {
	f := report.Finding{
		Code: "DEPENDENT_TX", Blocking: true,
		Message: "Later transactions read or changed what transaction " + id + " wrote. Undoing it under them would take away " +
			"what they were planned from. Roll them back first, the newest first; they are listed in that order.",
		// The first step only: the next run names the next.
		NextActions: []report.Action{{Action: "rollback", Command: []string{"tfbraid", "rollback", deps[0].tx.ID}}},
	}
	for _, d := range deps {
		f.ConflictsWith = append(f.ConflictsWith, report.TxRef{Tx: d.tx.ID, Status: string(d.tx.Status), PRRef: d.tx.PRRef})
		f.Addresses = union(f.Addresses, d.addresses)
	}
	return f
}

// errSlip marks the error for an accepted address that needs no accepting. It
// adds nothing to the text.
var errSlip = errors.New("")

// lossOf sorts the recorded writes of a transaction by what undoing them
// costs (DESIGN.md 13.8): irreversible are those that nothing can undo, and
// lossy those that can be undone only with a loss that nobody has accepted.
// A write that never started, at an address that the transaction left alone
// (untouched), needs no undoing. An accepted address that is no
// lossy write of the transaction is an error: it is a slip of the pen, and
// consent to a loss has to name what is lost.
//
// rebound are the instances that the transaction gave another provider. Only the
// plan says whether undoing that loses one (madeAgain, otherObjects), so an
// accepted address among them is no slip. An address that only the plan of the
// rollback gives a reason to accept is not known before it: errSlip is in the
// error of a slip, and the caller asks again after the plan.
func lossOf(id string, records []coord.Write, accepted []string, rebound ...string) (irreversible, lossy []string, err error) {
	classes := map[string]string{}
	for _, r := range records {
		if untouched(r) {
			continue
		}
		classes[r.Address] = r.RollbackClass
		switch {
		case r.RollbackClass == "irreversible":
			irreversible = append(irreversible, r.Address)
		case r.RollbackClass != "reversible" && !slices.Contains(accepted, r.Address):
			// Any class that this version does not know counts as a loss.
			lossy = append(lossy, r.Address)
		}
	}
	if len(irreversible) > 0 {
		return irreversible, lossy, nil // refused whatever was accepted
	}
	for _, a := range accepted {
		if slices.Contains(rebound, a) {
			continue
		}
		if class := classes[a]; class == "" {
			return nil, nil, fmt.Errorf("-accept-loss %s: transaction %s wrote no such resource%w", a, id, errSlip)
		} else if class == "reversible" {
			return nil, nil, fmt.Errorf("-accept-loss %s: undoing what transaction %s did there loses nothing%w", a, id, errSlip)
		}
	}
	return nil, lossy, nil
}

// madeAgain returns the addresses at which the plan of a rollback creates an
// object because the provider of before does not find the one that the state
// has (discover.Write.Again). Undoing the change of the provider, or of its
// settings, loses what the
// state has there, and no record of the transaction says so.
func madeAgain(writes []discover.Write) []string {
	var out []string
	for _, w := range writes {
		if w.Again {
			out = append(out, w.Address)
		}
	}
	return out
}

// otherObjects returns the addresses at which the plan of a rollback changes or
// destroys what may be another object than the state has (discover.Write.Other).
func otherObjects(writes []discover.Write) []string {
	var out []string
	for _, w := range writes {
		if w.Other {
			out = append(out, w.Address)
		}
	}
	return out
}

// notReversible returns the findings for writes that the rollback refuses.
func notReversible(id string, irreversible, lossy []string) []report.Finding {
	var out []report.Finding
	if len(irreversible) > 0 {
		out = append(out, report.Finding{
			Code: "NOT_REVERSIBLE", Blocking: true, Addresses: irreversible, NextActions: []report.Action{{Action: "ask_human"}},
			Message: "Nothing can undo what transaction " + id + " did to these resources: a program ran whose effect is in no state, " +
				"or data was deleted that no configuration brings back. tfbraid does not roll this transaction back, with any option. " +
				"Decide what puts things right, and apply that as a change of its own.",
		})
	}
	if len(lossy) > 0 {
		out = append(out, report.Finding{
			Code: "NOT_REVERSIBLE", Blocking: true, Addresses: lossy, NextActions: []report.Action{{Action: "ask_human"}},
			Message: "Undoing what transaction " + id + " did to these resources loses something: an object that is created again " +
				"is empty and has a new identity, and one that is deleted takes its data along. " +
				"Where the transaction gave a resource another provider, or its provider other settings, the one of before may not find what the state has now, and the object of before is in no state: " +
				"the rollback does not find it either, and creates another. " +
				"Or it finds something else than the state has, which may be another object with the same ID in another region or account, " +
				"and changes or destroys that one: look which object it is before you accept it. " +
				"To accept that, name each of them with -accept-loss <address>.",
		})
	}
	return out
}

// revertConflict is the finding for a change that cannot be taken out of the
// base branch by a merge. Nothing is reserved by then.
func revertConflict(id string, files []string) report.Finding {
	f := report.Finding{
		Code: "MERGE_CONFLICT", Blocking: true, NextActions: []report.Action{{Action: "ask_human"}},
		// The files are in the keys: a name from the repository is data, and
		// is kept out of the text (DESIGN.md 13.10).
		Message: "The change of transaction " + id + " cannot be taken out of the base branch: later commits changed the same lines " +
			fmt.Sprintf("in %d files, which the keys name. ", len(files)) +
			"Nothing is reserved or applied. Write the revert by hand as a pull request; it is then applied like any change.",
	}
	for _, file := range files {
		f.Keys = append(f.Keys, report.Key{Key: string(footprint.File(file)), Mode: string(footprint.Write)})
	}
	return f
}

// target is the configuration that a rollback applies, as commits.
type target struct {
	// base and head are what is planned: the configuration to apply is head
	// merged into base, and the plan of base is what the plan of it is
	// compared with (DESIGN.md 13.1). They can be commits that tfbraid made
	// for this plan, which no branch has.
	base, head string
	// recordedBase and recordedHead are what the transaction records. They
	// give the same configuration, and recover can find them.
	recordedBase, recordedHead string
	// revert is the commit that the base branch needs: the base branch
	// without the change. It is empty if the base branch does not have the
	// change, and the configuration to apply is the base branch as it is.
	revert string
	// conflicts are the files in which the change cannot be taken out.
	// Nothing else is set then.
	conflicts []string
}

// errNoChange is why a transaction cannot be rolled back that has no change
// to take out of the base branch, or none that can be told.
var errNoChange = errors.New("nothing to take out of the base branch")

// changeOf returns x with the commits that its change is taken from, for
// revertTarget: mostly those that it records, which are of its last attempt.
//
// An apply that failed part way can be finished after the merge of the pull
// request, and is then applied from the base branch, which has the change
// (DESIGN.md 13.7, "Landing"). What that attempt adds to its base commit is
// nothing. The change is that of the last attempt before that adds something,
// which the journal has (approval_checked, 13.3).
//
// Attempts with different heads may each have written something. The last head
// stands for all if it contains the others, as after a fix that was pushed on
// top: an attempt goes on with every address that one before it wrote (13.7,
// "Retry"), so what an earlier head wrote and the last one no longer has was
// brought back by the attempts since. After a history that was rewritten
// nothing says how the two fit together, and taking both out in turn could
// take out twice what they share: the transaction is refused.
//
// The status of what comes from the journal is LANDED, whatever x has: the
// base branch had that change when the last attempt ran. A conflict then says
// that it cannot be taken out, and not that it was never merged.
func changeOf(ctx context.Context, c coord.Coordinator, repo string, x registry.Tx) (registry.Tx, error) {
	none := func(base, head string) (bool, error) {
		if base == head {
			return true, nil
		}
		applied, err := mergedTree(ctx, repo, base, head)
		if err != nil {
			return false, err
		}
		before, err := git(ctx, repo, "rev-parse", "--verify", base+"^{tree}")
		return err == nil && applied == before, err
	}
	if empty, err := none(x.BaseSHA, x.HeadSHA); err != nil || !empty {
		return x, ctx.Err() // what is wrong with the commits is for revertTarget to say
	}
	events, err := c.Events(ctx, x.ID)
	if err != nil {
		return x, fmt.Errorf("read the journal of transaction %s: %w", x.ID, err)
	}
	var attempts []approval
	for _, e := range attemptEvents(events) {
		var a approval
		if e.Type != eventApprovalChecked || json.Unmarshal([]byte(e.IDValue), &a) != nil || !fullSHA(a.Base) || !fullSHA(a.Head) {
			continue
		}
		empty, err := none(a.Base, a.Head)
		if err != nil {
			return x, fmt.Errorf("the commits of an earlier attempt of transaction %s are needed, %s and %s (for a pull request: git fetch origin pull/N/head): %w", x.ID, a.Base, a.Head, err)
		}
		if !empty {
			attempts = append(attempts, a)
		}
	}
	if len(attempts) == 0 {
		return x, fmt.Errorf("transaction %s applied its base commit as it was and has no change of its own that could be taken out: %w. "+
			"If it is the rollback of another transaction, apply the change of that one again", x.ID, errNoChange)
	}
	last := attempts[len(attempts)-1]
	for _, a := range attempts {
		if code, err := gitStatus(ctx, repo, "merge-base", "--is-ancestor", a.Head, last.Head); err != nil {
			return x, err
		} else if code != 0 {
			return x, fmt.Errorf("transaction %s was applied in attempts of commits that do not follow each other, %s and %s, and then from the base branch: "+
				"which change it stands for cannot be told: %w. Write the change that undoes it as a pull request, and apply that like any change",
				x.ID, a.Head, last.Head, errNoChange)
		}
	}
	x.BaseSHA, x.HeadSHA, x.Status = last.Base, last.Head, registry.Landed
	return x, nil
}

// revertTarget builds the configuration that rolls x back on the base commit
// (DESIGN.md 13.8, step 3): the base branch with the change of x taken out.
//
// The change of x is what it applied, compared with its base commit. Taking
// it out is a merge with what x applied as the common ancestor: the base
// branch on one side, the base commit of x on the other. That is what git
// revert does with one commit.
//
//   - If that differs from the base branch, the base branch has the change.
//     The result is the head, a new commit on top of the base commit, and the
//     plan of the base branch is what its plan is compared with.
//   - If it is the base branch itself, the base branch does not have the
//     change: the transaction was not merged, or the revert is merged
//     already. The configuration is the base branch as it is. Its plan is
//     compared with the plan of the configuration that has the change, and
//     that plays the base: so the difference is what undoes the change, and
//     nothing else that is pending on the base branch.
//   - If the merge has conflicts and x still holds its reservation, it counts
//     as not merged. For a landed one the conflicts are returned.
//
// asIs skips the merge: the base branch is known not to have the change.
//
// Commits and trees are written as objects that no branch or tag names, as
// every plan does for its merge. Nothing else in the repository changes. The
// commits are the same for the same input, whoever makes them.
func revertTarget(ctx context.Context, repo, base string, x registry.Tx, asIs bool) (target, error) {
	baseSHA, err := config.ResolveCommit(ctx, repo, base)
	if err != nil {
		return target{}, err
	}
	baseTree, err := git(ctx, repo, "rev-parse", "--verify", baseSHA+"^{tree}")
	if err != nil {
		return target{}, err
	}
	// The configuration that was applied, as recover builds it.
	applied, err := mergedTree(ctx, repo, x.BaseSHA, x.HeadSHA)
	if err != nil {
		return target{}, fmt.Errorf("the commits of transaction %s are needed (for a pull request: git fetch origin pull/N/head): %w", x.ID, err)
	}
	before, err := git(ctx, repo, "rev-parse", "--verify", x.BaseSHA+"^{tree}")
	if err != nil {
		return target{}, err
	}
	if applied == before {
		return target{}, fmt.Errorf("transaction %s applied its base commit as it was and has no change of its own that could be taken out. "+
			"If it is the rollback of another transaction, apply the change of that one again", x.ID)
	}
	seconds, err := git(ctx, repo, "show", "-s", "--format=%ct", baseSHA)
	if err != nil {
		return target{}, err
	}
	object := objects{repo: repo, date: "@" + seconds + " +0000"}

	// What x applied as a commit, for the merges: its change is from its base
	// commit to this one, whatever the history of the branches is.
	change, err := object.commit(ctx, applied, "tfbraid: the configuration that transaction "+x.ID+" applied", x.BaseSHA)
	if err != nil {
		return target{}, err
	}
	if !asIs {
		tree, conflicts, err := mergeOnto(ctx, repo, baseSHA, change, x.BaseSHA)
		switch {
		case err != nil:
			return target{}, fmt.Errorf("take the change of transaction %s out of the base branch (this needs git 2.40 or newer): %w", x.ID, err)
		case len(conflicts) > 0 && !x.Status.Holds():
			return target{conflicts: conflicts}, nil
		case len(conflicts) == 0 && tree != baseTree:
			message := "Revert the change of tfbraid transaction " + x.ID + "\n\n" +
				"Made by tfbraid rollback: " + baseSHA + " without what the transaction changed\n(" + x.BaseSHA + " to " + x.HeadSHA + ")."
			revert, err := object.commit(ctx, tree, message, baseSHA)
			if err != nil {
				return target{}, err
			}
			return target{base: baseSHA, head: revert, recordedBase: baseSHA, recordedHead: revert, revert: revert}, nil
		}
	}

	// The base branch as it is. What has the change, to compare with: the
	// change on the base branch of now, or if it does not apply there, what
	// the transaction applied.
	with, conflicts, err := mergeOnto(ctx, repo, baseSHA, x.BaseSHA, change)
	if err != nil || len(conflicts) > 0 {
		with = applied
	}
	// The rules of the plan are read from the commit that plays the base.
	// They must be those of the base branch, never those of the change
	// (DESIGN.md 13.10).
	if with, err = object.withRulesOf(ctx, with, baseSHA); err != nil {
		return target{}, err
	}
	had, err := object.commit(ctx, with, "tfbraid: the base branch with the change of transaction "+x.ID)
	if err != nil {
		return target{}, err
	}
	has, err := object.commit(ctx, baseTree, "tfbraid: the base branch as it is", had)
	if err != nil {
		return target{}, err
	}
	return target{base: had, head: has, recordedBase: baseSHA, recordedHead: baseSHA}, nil
}

// mergeOnto returns the tree of the commit base with the change between two
// other commits, from and to, made to it as well, or the files in which that
// change and base disagree. Which commit follows which in the history does
// not count: the change is what differs between the two.
func mergeOnto(ctx context.Context, repo, base, from, to string) (tree string, conflicts []string, err error) {
	// The attributes of the merge are those of the base, as in mergedTree.
	out, err := gitWith(ctx, repo, attributesOf(base), "merge-tree", "--write-tree", "--no-messages", "--name-only", "-z", "--merge-base="+from, base, to)
	// The tree comes first, then the files with conflicts, each ended by NUL.
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	// Status 1 is a conflict only if git still printed a tree: see mergedTree.
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && out != "" {
		files := slices.Clone(fields[1:])
		slices.Sort(files)
		return "", slices.Compact(files), nil
	}
	if err != nil {
		return "", nil, err
	}
	return fields[0], nil, nil
}

// objects writes objects to a repository. They get the name and the date
// given here, not those of whoever runs tfbraid, so that the same content
// has the same ID everywhere and no identity has to be configured.
type objects struct {
	repo, date string
}

func (o objects) run(ctx context.Context, input string, args ...string) (string, error) {
	cmd := config.GitCommand(ctx, o.repo, args...)
	cmd.Env = append(cmd.Env,
		"GIT_AUTHOR_NAME=tfbraid", "GIT_AUTHOR_EMAIL=noreply@tfbraid.invalid", "GIT_AUTHOR_DATE="+o.date,
		"GIT_COMMITTER_NAME=tfbraid", "GIT_COMMITTER_EMAIL=noreply@tfbraid.invalid", "GIT_COMMITTER_DATE="+o.date)
	cmd.Stdin = strings.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", errtext.Errorf("git %s: %w: %s", args[0], err, errtext.Printed(strings.TrimSpace(stderr.String())))
	}
	return strings.TrimSpace(string(out)), nil
}

// commit writes a commit of a tree. No branch gets it.
func (o objects) commit(ctx context.Context, tree, message string, parents ...string) (string, error) {
	args := []string{"commit-tree", "--no-gpg-sign", tree}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	return o.run(ctx, message+"\n", args...)
}

// withRulesOf returns the tree with the directory of tfbraid's files as the
// commit has it.
func (o objects) withRulesOf(ctx context.Context, tree, commit string) (string, error) {
	entries, err := git(ctx, o.repo, "ls-tree", "-z", "--full-tree", tree)
	if err != nil {
		return "", err
	}
	rules, err := git(ctx, o.repo, "ls-tree", "-z", "--full-tree", commit, "--", policyDir)
	if err != nil {
		return "", err
	}
	var input strings.Builder
	for entry := range strings.SplitSeq(entries, "\x00") {
		// <mode> SP <type> SP <object> TAB <path>
		if _, name, _ := strings.Cut(entry, "\t"); entry != "" && name != policyDir {
			input.WriteString(entry + "\x00")
		}
	}
	input.WriteString(rules) // nothing, or the one entry with its NUL
	return o.run(ctx, input.String(), "mktree", "-z")
}
