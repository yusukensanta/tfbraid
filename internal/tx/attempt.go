package tx

import (
	"context"
	"slices"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// measured collects what the log keeps of one run of Apply or Rollback, its
// attempt (DESIGN.md 13.3). It is for the rates of 13.9 only: nothing that a
// run does depends on it.
type measured struct {
	opt PlanOptions // the clock, the log, and the coordinator
	a   coord.Attempt
	// asked says that the run got as far as asking for its reservation, or
	// was refused for its digest. Only such a run is recorded.
	asked bool
	// queued is when another transaction was first in the way, or zero while
	// the run does not wait.
	queued time.Time
}

func (opt PlanOptions) measure() *measured {
	return &measured{opt: opt, a: coord.Attempt{BeganAt: opt.now()}}
}

// during starts a clock, and adds the time to the given sum when the returned
// function is called.
func (m *measured) during(sum *time.Duration) (stop func()) {
	start := m.opt.now()
	return func() { *sum += max(0, m.opt.now().Sub(start)) }
}

// refused starts the time in the queue, if it does not run yet. All of the
// time until the way is free counts, and not only the pauses: with a slow
// store, asking again takes longer than they do.
func (m *measured) refused() {
	if m.queued.IsZero() {
		m.queued = m.opt.now()
	}
}

// unqueued ends the time in the queue, if there was any.
func (m *measured) unqueued() {
	if !m.queued.IsZero() {
		m.a.Queued += max(0, m.opt.now().Sub(m.queued))
		m.queued = time.Time{}
	}
}

// planned notes what is about to be reserved. digest is the approved digest,
// if there is one, and approved says that this plan may be applied. A plan
// that has no approval because nobody gave one, as the first run of a
// rollback, is a question and not an attempt.
func (m *measured) planned(tx registry.Tx, writes int, digest string, approved bool) {
	m.a.TxID, m.a.Kind, m.a.ActorKind = tx.ID, tx.Kind, tx.Actor.Kind
	m.a.Claims, m.a.Writes = len(tx.Claims), writes
	m.asked = m.asked || approved && len(tx.Claims) > 0 || !approved && digest != ""
}

// record stores the attempt when the run has ended. The run is over by then,
// and a measurement must not fail it, so a failure is a warning. The warning
// is the only trace of the run: the export cannot know of an attempt that no
// log has. So it says what is lost and that the numbers will be too small.
func (m *measured) record(ctx context.Context, rep report.Report, err error) {
	if !m.asked {
		return
	}
	m.unqueued() // the store failed while the run waited
	m.a.EndedAt = m.opt.now()
	if m.a.EndedAt.Before(m.a.BeganAt) {
		m.a.EndedAt = m.a.BeganAt // the clock was set back
	}
	m.a.ID, m.a.Outcome = newID(m.a.EndedAt), attemptOutcome(rep, err)
	if rep.Transaction != nil {
		m.a.TxID = rep.Transaction.ID // the PARTIAL one, if the run continued it
	}
	// Also after an interrupt: the run counts.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := m.opt.Coordinator.RecordAttempt(ctx, m.a); err != nil {
		m.opt.logf(attemptLost, m.a.Kind, m.a.Outcome, err)
	}
}

// attemptLost is the warning of a run whose attempt no log has. The kind and
// the outcome are words of tfbraid; no name of the change is in it.
const attemptLost = "warning: this run is missing in the measurements. Its attempt, of kind %s with the outcome %s, could not be recorded: " +
	"tfbraid export counts one attempt less than there was, and its block rate and conflict rate are computed without this run: %v"

// attemptOutcome says how a run ended that asked for its reservation. The
// status of the transaction comes before the error: a rollback that is
// committed and then cannot be compared is committed.
func attemptOutcome(rep report.Report, err error) string {
	has := func(code string) bool {
		return slices.ContainsFunc(rep.Findings, func(f report.Finding) bool { return f.Code == code && f.Blocking })
	}
	status := registry.Status("")
	if rep.Transaction != nil {
		status = registry.Status(rep.Transaction.Status)
	}
	switch {
	case rep.Result == report.NeedsAttention && err == nil && status == registry.Partial:
		return coord.AttemptPartial
	case rep.Result == report.NeedsAttention:
		return coord.AttemptNeedsAttention
	case status == registry.Committed && rep.Result != report.Blocked:
		return coord.AttemptCommitted
	case err != nil:
		return coord.AttemptError
	case rep.Result == report.OK:
		return coord.AttemptNothingToDo // only after the plan was made again
	case has("PLAN_CHANGED"):
		return coord.AttemptPlanChanged
	case has("STALE_SNAPSHOT"):
		return coord.AttemptStale
	case has("DEPENDENT_TX"):
		return coord.AttemptBlocked
	case rep.Result == report.Blocked && status != "" && status != "PLANNED":
		// It left the queue without a reservation (gaveUp): a transaction was
		// in its way to the end. The status is what the transaction has from
		// then on, which is ABORTED, PARTIAL for a retry, or, if another run
		// of the pull request went on with it meanwhile, whatever that run
		// made of it: this run committed nothing.
		return coord.AttemptBlocked
	}
	// The plan was made again and could not go on, as when it does not merge
	// any more. No transaction was in the way.
	return coord.AttemptError
}
