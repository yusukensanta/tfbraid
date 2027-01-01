package tx

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
	"github.com/yusukensanta/tfbraid/internal/trace"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// reservedApply is what an apply and a rollback do alike once the footprint is
// reserved (DESIGN.md 3.0, 13.7): the record of what is about to be written,
// the journal with the approval, the engine, the commit, and the outcome. A
// rollback is an apply of another configuration, so the steps are written
// once, here. What the two do differently in them is in the fields below
// "what differs", and nowhere else.
type reservedApply struct {
	opt ApplyOptions
	key []byte
	p   *prepared
	tmp string // the private workspace
	m   *measured

	// What differs.
	what   string   // what a finding says was run: "apply" or "rollback"
	noun   string   // whose record an error is about: "transaction" or "rollback"
	holder string   // who held what somebody else wrote: "this transaction" or "the rollback"
	doing  string   // what the log of the approval says is done: "applying", or "rolling back" with an ID
	as     string   // what the log adds to the ID of the transaction: nothing, or what it rolls back
	failed string   // what the log says when the engine fails
	keeps  string   // what a partial apply says about its footprint
	retry  []string // the command that goes on after a partial apply
	digest string   // the digest that was given, for the log
	// begin makes the transaction APPLYING. A rollback takes over in the same
	// step what the transaction that it undoes still holds.
	begin func(*holder) error
}

// run applies the plan of tx, which reserved holds as granted, commits what
// that wrote, and records how each write ended. rep gets the status of the
// transaction, the result, and the findings. ours is the state that the
// engine left, and written the addresses that were committed. With an error,
// rep says how far it came.
func (a reservedApply) run(ctx context.Context, rep *report.Report, reserved registry.Registry, tx registry.Tx) (ours []byte, written []string, err error) {
	opt, key, p, tmp, c := a.opt, a.key, a.p, a.tmp, a.opt.Coordinator
	held, stop, err := opt.hold(reserved, tx.ID)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		stop()
		// The lease is not renewed any more: where the state was not
		// committed, its end is the time from which recover takes over. An
		// interrupt does not end the read, and its own bound does.
		opt.recoverFrom(context.WithoutCancel(ctx), rep, tx.ID)
	}()
	status := func() { rep.Transaction.Status = string(held.status) }
	status()

	// What will be written goes to the log first, with digests of what is
	// there now: after a crash nothing else has them.
	records, private, before, err := opt.recordPlanned(ctx, key, tx.ID, held.epoch, p)
	if err != nil {
		held.giveUp()
		status()
		return nil, nil, fmt.Errorf("record what the %s writes: %w", a.noun, err)
	}
	// The journal of this attempt begins here, with what the attempt is about
	// to write, and nothing is applied if it cannot: recover tells the
	// attempts apart by these events.
	log := opt.journal(tx.ID, held.epoch)
	if err := log.begin(ctx); err != nil {
		held.giveUp()
		status()
		return nil, nil, fmt.Errorf("begin the journal of the %s: %w", a.noun, err)
	}
	// On whose word it goes on where an object may be in another place: on
	// record before anything is applied.
	for _, address := range p.bound.lost {
		who := opt.lossAccepted(address, opt.Actor)
		if err := c.AppendEvent(ctx, tx.ID, who); err != nil {
			held.giveUp()
			status()
			return nil, nil, fmt.Errorf("record who accepted that objects may stay in another place; nothing was applied: %w", err)
		}
		opt.logf("%s: going on although its object may be where its provider looked before, on the word of %s", address, who.IDValue)
	}
	// What this attempt was approved for and runs with: in the log of the
	// run, and in the journal, where it has to be before anything is applied.
	record := opt.approvalOf(key, held.epoch, rep.BaseSHA, rep.HeadSHA, tx.PlanDigest, p)
	opt.logApproval(tx.ID, a.doing, record, a.digest, p)
	if err := log.approved(ctx, record); err != nil {
		held.giveUp()
		status()
		return nil, nil, fmt.Errorf("record what the %s was approved for: %w", a.noun, err)
	}
	if err := log.planned(ctx, p.found.Writes, p.plannedBefore(before)); err != nil {
		held.giveUp()
		status()
		return nil, nil, fmt.Errorf("say in the journal what the %s is about to write: %w", a.noun, err)
	}
	// With "proxy: observe-writes" or "enforce", the engine of the apply goes through
	// a proxy (DESIGN.md 13.5, layer 3). This is the one place that wires it.
	watch, guard, err := opt.guardApply(tmp, reserved, tx.ID, held.epoch, p)
	if err != nil {
		held.giveUp()
		status()
		return nil, nil, fmt.Errorf("nothing was applied: %w", err)
	}
	if watch != nil {
		defer watch.proxy.Close()
		p.head = watch.engine(p.head)
	}
	crash("apply:reserved")
	// From here on, cloud APIs are called. Whatever happens, the log and the
	// state must follow reality, so nothing below stops for a cancelled ctx.
	if err := a.begin(held); err != nil {
		// The lease ran out while we waited. Nothing was done, and a
		// transaction that was to be taken over keeps what it holds.
		status()
		return nil, nil, fmt.Errorf("the reservation was lost before the apply started: %w", err)
	}
	status()
	crash("apply:applying")
	var failed []string
	seen, created := map[string]progress{}, creations{}
	var applyErr error
	if p.planFile != "" {
		opt.logf("applying %d changes as transaction %s%s", len(p.found.Writes), tx.ID, a.as)
		if n := len(p.found.Rebound); n > 0 {
			opt.logf("%d resources can get another provider configuration: the state takes the name of it from the engine", n)
		}
		applied := a.m.during(&a.m.a.Applying)
		spans := trace.Start(ctx, "apply").Resources(verify.Shown{Secret: key}.InstanceKey)
		applyErr = p.engineApply(ctx, opt.logf, func(e engine.ApplyEvent) {
			if e.Type == "apply_errored" {
				failed = append(failed, e.Address)
			}
			seen[e.Address] = seen[e.Address].with(e.Type)
			created.note(e)
			spans.Event(e.Type, e.Address, e.Action)
			log.record(context.WithoutCancel(ctx), e)
			crash("apply:" + e.Type + ":" + e.Action)
		})
		if applyErr != nil {
			spans.Fail()
		}
		spans.End()
		applied()
	}
	log.complete(context.WithoutCancel(ctx), applyErr)
	if applyErr != nil {
		// Here, and in no report: see failedApply.
		opt.logf("%s: %v", a.failed, applyErr)
	}
	crash("apply:applied")
	if opt.died != nil {
		opt.died()
	}
	after := context.WithoutCancel(ctx)

	// What the engine did is committed, except where its state does not say
	// what a creation left: the engine was killed.
	var open []string
	written = p.found.Touched()
	cut := errors.Is(applyErr, engine.ErrOutputCut)
	left, readErr := p.leftState(applyErr)
	ours = left.data
	created.lostState = left.lost
	// The state that the engine left is asked for what to commit also where
	// the plan was to write nothing, and one that cannot be read is reported
	// there as anywhere: the engine ran, or the code of the change did, and
	// nothing else says what that left. A state that can be read has nothing
	// to commit then, and nothing is pushed.
	commitErr := readErr
	if readErr == nil {
		if open, written, commitErr = p.toCommit(created, ours, private, applyErr, opt.logf); commitErr == nil && len(written) > 0 {
			span := trace.Start(ctx, "commit")
			if commitErr = commit(after, p.shared, tmp, p.snapshot, ours, written); commitErr != nil {
				span.Fail()
			}
			span.End()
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
			Message:     "These resources changed in the shared state while " + a.holder + " held them. Its changes are applied but not in the state.",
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
		rep.Findings = append(rep.Findings, leftToRecover(a.what, tx.ID, slices.Concat(doubt, open), left.unwritten))
	case applyErr != nil:
		// What did happen is committed. The rest needs a retry.
		err = held.advance(registry.Partial)
		rep.Result = report.NeedsAttention
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "PARTIAL_APPLY", Blocking: true, Addresses: failed,
			Message:     failedApply(a.what, failed) + " What was changed is in the state. " + a.keeps,
			NextActions: []report.Action{{Action: "retry", Command: a.retry}},
		})
	default:
		err = held.advance(registry.Applied, registry.Committed)
	}
	if guard != nil {
		seen := watch.proxy.Seen()
		opt.logf("proxy: %d write calls of the apply were seen, of which %d could not be decoded and were sent on, and %d connections "+
			"to other hosts were passed on unread", seen.Writes, seen.UnknownWrites, seen.Tunnels)
		if died := watch.proxy.Err(); died != nil {
			opt.logf("warning: proxy: the proxy stopped during the apply: %v", died)
		}
		// Without an answer, the holders are said as they were at the refusal.
		current, _, loadErr := c.Load(context.WithoutCancel(ctx))
		guard.unread = loadErr != nil
		findings, refused := guard.findings(current, verify.Shown{Policy: p.policy, Secret: key}, a.retry)
		rep.Findings = append(rep.Findings, findings...)
		// An apply that did not end may not have come to its calls.
		if applyErr == nil && guard.blind == "" {
			rep.Findings = append(rep.Findings, unseenWrites(p.found.Writes, seen.Wrote)...)
		}
		if refused && rep.Result == report.OK {
			// The engine went on past a refusal.
			rep.Result = report.NeedsAttention
		}
	}
	status()
	if err != nil {
		rep.Result = report.NeedsAttention
		return ours, written, fmt.Errorf("the transaction log could not be updated: %w", err)
	}
	return ours, written, nil
}

// reserveOrQueue reserves the footprint of an apply or of a rollback, or
// queues for it and waits, for as long as Wait says (DESIGN.md 3.0, 13.2). An
// apply and a rollback differ in what the step in the registry does, which is
// reserve, and wait alike. Neither waits where a transaction in the way is
// QUARANTINED, alone or beside others: the attempt ends blocked at once, as
// one without Wait does, with recover as the first next action.
//
//   - reserve is that step. It can run more than once, and returns the
//     registry to store with the decision of the reservation.
//   - id returns the ID of the transaction, which reserve can change: a
//     retry goes on under the ID of the transaction that it continues.
//   - refuse, if there is one, is asked after each step whether reserve found
//     a reason to end that is no decision of the registry. It then writes the
//     report.
//
// ended says that the attempt is over with rep as it is: blocked, refused, or
// out of time. again says that the plan is stale and to be made again, which
// is asked for unless this attempt is the last. Otherwise reserved is the
// registry with the reservation as it was granted.
func (opt ApplyOptions) reserveOrQueue(ctx context.Context, rep *report.Report, m *measured, p *prepared, last bool, id func() string,
	reserve func(registry.Registry) (registry.Registry, registry.Decision, error), refuse func() bool) (reserved registry.Registry, ended, again bool, err error) {
	span := trace.Start(ctx, "reserve") // with the time in the queue
	defer func() {
		if err != nil {
			span.Fail()
		}
		span.End()
	}()
	deadline := opt.now().Add(opt.Wait)
	var decision registry.Decision
	for {
		reserved, err = coord.Update(ctx, opt.Coordinator, func(reg registry.Registry) (registry.Registry, error) {
			next, d, err := reserve(reg)
			decision = d
			return next, err
		})
		if err != nil {
			if opt.Wait > 0 {
				// It may stand in the queue from an earlier round: a place
				// that nobody comes for is in the way of others.
				opt.leave([]string{id()})
			}
			return reserved, true, false, fmt.Errorf("reserve: %w", err)
		}
		if err := noteMode(rep, reserved, opt.Strict); err != nil {
			return reserved, true, false, err
		}
		if refuse != nil && refuse() {
			return reserved, true, false, nil
		}
		if decision.Outcome != registry.Blocked {
			break
		}
		// Only recover moves a QUARANTINED transaction, so nothing is
		// waited for where one is in the way: the answer comes now, and the
		// reservation has kept no place in the queue (registry.Reserve).
		// The time in the queue ends here, if an earlier round began it.
		atOnce := opt.Wait > 0 && decision.NeedsRecover()
		if atOnce {
			opt.logf("not waiting: %s, which no waiting ends; \"tfbraid recover\" does", quarantinedIn(decision))
		} else {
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
		}
		if atOnce || err != nil || !opt.now().Before(deadline) {
			m.unqueued()
			rep.Transaction.ID = id()
			rep.Result = report.Blocked
			if atOnce {
				rep.Transaction.Status = statusIn(reserved, id())
			} else {
				rep.Transaction.Status = opt.gaveUp(id(), reserved)
			}
			// For a rollback this is forecast: it is of no pull request.
			rep.Findings = append(rep.Findings, opt.refusedIn(reserved, decision, rep.Writes, p.shown)...)
			return reserved, true, false, err
		}
	}
	m.unqueued()

	rep.Transaction.ID = id()
	if decision.Outcome == registry.Stale {
		if !last {
			return reserved, false, true, nil
		}
		rep.Result = report.Blocked
		rep.Findings = append(rep.Findings, opt.refusedIn(reserved, decision, rep.Writes, p.shown)...)
		return reserved, true, false, nil
	}
	return reserved, false, false, nil
}

// guardApply starts the proxy of an apply, or returns nil where the
// configuration asks for none: then nothing of the apply is different.
func (opt ApplyOptions) guardApply(tmp string, reserved registry.Registry, id string, epoch int64, p *prepared) (*observation, *writeGuard, error) {
	if !opt.ObserveWrites || p.planFile == "" {
		return nil, nil, nil
	}
	tx, ok := reserved.Find(id)
	if !ok {
		return nil, nil, fmt.Errorf("transaction %s: %w", id, registry.ErrNotFound)
	}
	guard := newWriteGuard(opt.Coordinator, opt.now, tx, epoch, opt.Enforce, p.policy, p.sensitive)
	watch, err := opt.startProxy(tmp, applyCAFile, guard)
	if err != nil {
		return nil, nil, fmt.Errorf("the proxy of the apply: %w", err)
	}
	guard.strict, guard.logf = opt.Strict, opt.logf
	if watch.hidden {
		if opt.Enforce {
			watch.proxy.Close()
			return nil, nil, errtext.Errorf("proxy: enforce: NO_PROXY of the job keeps calls to AWS from the proxy, so no write can be " +
				"guarded: take the entry that covers AWS out of NO_PROXY, or set another value of proxy")
		}
		guard.blind = "NO_PROXY of the job keeps calls to AWS from the proxy"
	}
	return watch, guard, nil
}

// unseenWrites is the note that the plan writes resources of a service to which
// no write call came through the proxy of the apply, as with endpoints or a
// proxy of the provider's own, so that nothing of them was claimed or checked.
func unseenWrites(writes []discover.Write, wrote map[string]int) []report.Finding {
	var unseen []string
	for _, w := range writes {
		service := serviceOfType(w.Type)
		calls := w.Action == "create" || w.Action == "update" || w.Action == "delete" || w.Action == "replace"
		if service != "" && calls && verify.Scope(w.Provider) == "aws" && wrote[service] == 0 {
			unseen = append(unseen, service)
		}
	}
	if len(unseen) == 0 {
		return nil
	}
	slices.Sort(unseen)
	return []report.Finding{{
		Code: "UNPREDICTED_CALL", NextActions: []report.Action{{Action: "ask_human"}},
		Message: "The plan writes resources of " + strings.Join(slices.Compact(unseen), " and ") + ", and no write call to " +
			"them came through the proxy, so nothing of those writes was claimed or checked. Endpoints over plain HTTP, on this " +
			"machine, or of another form than those of AWS, and NO_PROXY, or https_proxy or no_proxy in a provider block, lead " +
			"around it.",
	}}
}
