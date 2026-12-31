package tx

import (
	"context"
	"slices"
	"time"

	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// inQueue is the status that a finding gives a place in the queue, which is
// no transaction of the registry yet.
const inQueue = "WAITING"

// waitsFrom gives the next action wait of each finding the time before which
// the command is not worth running again (not_before of the report, DESIGN.md
// 13.11, "When to try again"), where the registry has such a time, and leaves
// the action as it is where it has none. reg is the registry that the finding
// was made from.
//
// There is a time where waiting alone can end the wait, and only there: every
// transaction of the wait is RESERVED and has changed nothing, or stands in
// the queue. One that falls silent gives up what it holds when its lease ends,
// or loses its place when its ticket does, and the registry has that time. It
// is the time of the last of them, since the command needs all of them gone.
//
// Every other holder has no time. One that is APPLYING or APPLIED becomes
// QUARANTINED when its lease ends, and only recover ends that. A retry that is
// RESERVED falls back to PARTIAL and keeps what it holds. One that is
// COMMITTED or PARTIAL waits for a landing, which people bring about. With
// one such holder among them, the wait has no time at all: the time of the
// others would say nothing of when the command can go on.
//
// A holder that goes on does not give up at that time: it renews its lease,
// and once it applies it is in the way until it has landed. The report that
// is made then says so. So the time says from when a run can tell something
// new, and not that the way is free then.
//
// The finding has to give the transaction the status that the registry has:
// one that moved since the finding was made has no time from this registry.
func waitsFrom(findings []report.Finding, reg registry.Registry) {
	for i := range findings {
		waitFrom(&findings[i], reg)
	}
}

// waitFrom is waitsFrom for one finding.
func waitFrom(f *report.Finding, reg registry.Registry) {
	for j, a := range f.NextActions {
		if a.Action != "wait" || len(a.AfterTx) == 0 {
			continue
		}
		var last time.Time
		known := true
		for _, id := range a.AfterTx {
			until, ok := givesUpAt(reg, f.ConflictsWith, id)
			if known = known && ok; !known {
				break
			}
			if until.After(last) {
				last = until
			}
		}
		if known {
			f.NextActions[j].NotBefore = report.Until(last)
		}
	}
}

// givesUpAt returns the time at which the transaction id is out of the way if
// it stays silent, as the registry has it on record, and whether there is
// such a time (waitsFrom). refs are the transactions that the finding names,
// with the status that it gives each: a transaction can be there as a holder
// and as one that waits, and then both must have a time.
func givesUpAt(reg registry.Registry, refs []report.TxRef, id string) (time.Time, bool) {
	var last time.Time
	named := false
	for _, ref := range refs {
		if ref.Tx != id {
			continue
		}
		named = true
		var until time.Time
		if ref.Status == inQueue {
			i := slices.IndexFunc(reg.Tickets, func(t registry.Ticket) bool { return t.TxID == id })
			if i < 0 {
				return time.Time{}, false
			}
			until = reg.Tickets[i].Until
		} else {
			tx, ok := reg.Find(id)
			if !ok || ref.Status != string(registry.Reserved) || tx.Status != registry.Reserved || tx.Dirty {
				return time.Time{}, false
			}
			until = tx.LeaseUntil
		}
		if until.IsZero() {
			return time.Time{}, false
		}
		if until.After(last) {
			last = until
		}
	}
	return last, named
}

// recoverRead is how long recoverFrom waits for the coordinator: as long as
// the record of an attempt has (measured.record), which is written at the end
// of a run as well, also after an interrupt, and is done without where the
// store does not answer. It is a variable for the test.
var recoverRead = 30 * time.Second

// recoverFrom gives the next action recover of the finding STATE_NOT_COMMITTED
// in rep the time from which recover takes the transaction id: the end of its
// lease, as the coordinator has it (not_before of the report). The apply left
// the transaction APPLIED, or APPLYING, with a lease that nobody renews any
// more, and recover answers that there is nothing to recover yet until that
// lease has run out. It is called when the lease is no longer renewed, so the
// time that is read is the last one.
//
// The time is read and not worked out from the clock of this process, which
// can have renewed the lease last at any moment of its last third. Where the
// coordinator does not answer, or has the transaction otherwise, the action
// gets no time, and the message of the finding still names the latest one.
//
// The read has recoverRead and no longer, whatever ctx allows: it is called
// with a context that an interrupt does not end, and the end of an apply does
// not wait on a store for a time that the report can do without.
func (opt ApplyOptions) recoverFrom(ctx context.Context, rep *report.Report, id string) {
	at := slices.IndexFunc(rep.Findings, func(f report.Finding) bool { return f.Code == "STATE_NOT_COMMITTED" })
	if at < 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, recoverRead)
	defer cancel()
	reg, _, err := opt.Coordinator.Load(ctx)
	if err != nil {
		opt.logf("the report does not say from when recover takes transaction %s: the coordinator could not be read: %v", id, err)
		return
	}
	tx, ok := reg.Find(id)
	if !ok || (tx.Status != registry.Applied && tx.Status != registry.Applying) || tx.LeaseUntil.IsZero() {
		return
	}
	for i, a := range rep.Findings[at].NextActions {
		if a.Action == "recover" {
			rep.Findings[at].NextActions[i].NotBefore = report.Until(tx.LeaseUntil)
		}
	}
}
