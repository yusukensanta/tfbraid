package coord

import (
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/yusukensanta/tfbraid/internal/registry"
)

// Attempt is the record of one run of an apply, a rollback, or a repair with
// approval that asked for its reservation or was refused for its digest
// (DESIGN.md 13.3). It is history for the rates of 13.9 and nothing else: no
// decision reads it, and the registry does not know it. It is written once,
// when the run ends, so a process that is killed leaves none.
//
// It holds IDs, kinds, times, and counts. No address, key, pull request,
// branch, commit, or name of an actor belongs here (13.10).
type Attempt struct {
	ID string `json:"id"` // a ULID of the time EndedAt, so that IDs sort by it
	// TxID is the transaction that the run worked on, or would have made: one
	// that was refused is not known to the registry.
	TxID      string    `json:"tx_id"`
	Kind      string    `json:"kind"`       // of the transaction: one of Kinds
	ActorKind string    `json:"actor_kind"` // one of ActorKinds
	BeganAt   time.Time `json:"began_at"`
	EndedAt   time.Time `json:"ended_at"`
	Outcome   string    `json:"outcome"` // one of Outcomes
	// Queued is how long the run waited for other transactions. It is zero for
	// one that never waited, also if it was refused.
	Queued time.Duration `json:"queued_ns"`
	// Replans is how often the run planned again because a transaction that
	// conflicts with it had landed since its plan was made.
	Replans int `json:"replans"`
	// Planning is the time that all plans of the run took, and Applying that
	// of the apply of the engine, zero if it was not started.
	Planning time.Duration `json:"planning_ns"`
	Applying time.Duration `json:"applying_ns"`
	// Claims and Writes are the sizes of the last footprint that the run was
	// about to reserve, and of its plan.
	Claims int `json:"claims"`
	Writes int `json:"writes"`
}

// How an attempt ended.
const (
	AttemptCommitted      = "committed"
	AttemptPartial        = "partial"         // applied and committed in part
	AttemptNeedsAttention = "needs_attention" // applied, and not committed
	AttemptBlocked        = "blocked"         // another transaction was in the way
	AttemptPlanChanged    = "plan_changed"    // the digest was not the approved one
	AttemptStale          = "stale"           // out of date again at the last try
	AttemptNothingToDo    = "nothing_to_do"   // the plan was made again, and what landed left nothing to change
	AttemptError          = "error"           // ended in any other way, with nothing applied
)

// Outcomes are all values of Attempt.Outcome, and the only list of them in
// Go. Every constant above is in it, and tests compare with it what repeats
// the words: the log of SQLite, the schema of the export, and what an apply
// can record. An outcome that is added here alone is refused by every SQLite
// log there is: DESIGN.md 13.3, "The lists of words", says what it takes.
var Outcomes = []string{
	AttemptCommitted, AttemptPartial, AttemptNeedsAttention, AttemptBlocked,
	AttemptPlanChanged, AttemptStale, AttemptNothingToDo, AttemptError,
}

// Kinds and ActorKinds are all values of the fields of these names: the
// lists of the registry, and not copies of them.
var Kinds, ActorKinds = registry.Kinds, registry.ActorKinds

var ulid = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)

// IDTime returns what every ULID of the time t begins with. IDs that are not
// less than it are of that millisecond or later.
func IDTime(t time.Time) string {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	ms := max(0, t.UnixMilli())
	out := make([]byte, 10)
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = alphabet[ms&31]
		ms >>= 5
	}
	return string(out)
}

// Check says why an attempt cannot be recorded. Every field that is a text is
// an ID of tfbraid or one of a few words, so that no name can get in.
func (a Attempt) Check() error {
	refuse := func(why string) error { return fmt.Errorf("attempt %q: %s", a.ID, why) }
	switch {
	case !ulid.MatchString(a.ID):
		return refuse("the ID is not a ULID")
	case !ulid.MatchString(a.TxID):
		return refuse("the ID of the transaction is not a ULID")
	case !slices.Contains(Kinds, a.Kind):
		return refuse(fmt.Sprintf("invalid kind %q", a.Kind))
	case !slices.Contains(ActorKinds, a.ActorKind):
		return refuse(fmt.Sprintf("invalid kind of actor %q", a.ActorKind))
	case !slices.Contains(Outcomes, a.Outcome):
		return refuse(fmt.Sprintf("invalid outcome %q", a.Outcome))
	case a.BeganAt.IsZero() || a.EndedAt.Before(a.BeganAt):
		return refuse("the times are missing or in the wrong order")
	case a.ID[:10] != IDTime(a.EndedAt):
		return refuse("the ID is not of the time when the run ended")
	case min(a.Queued, a.Planning, a.Applying) < 0 || min(a.Replans, a.Claims, a.Writes) < 0:
		return refuse("negative number")
	}
	return nil
}

// Same reports whether two attempts say the same.
func (a Attempt) Same(o Attempt) bool {
	same := a.BeganAt.Equal(o.BeganAt) && a.EndedAt.Equal(o.EndedAt)
	a.BeganAt, a.EndedAt, o.BeganAt, o.EndedAt = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	return same && a == o
}

// History returns tx as Coordinator.Transactions gives it: with its claims,
// which say what it read and wrote, and without what only a transaction that
// still holds them needs. The commit that a landing recorded is not there
// either: it is checked from the registry alone (registry.Landings), which
// keeps the one that counts when it forgets a transaction.
func History(tx registry.Tx) registry.Tx {
	tx.Inputs, tx.LeaseUntil, tx.Dirty, tx.LandedSHA = nil, time.Time{}, false, ""
	if len(tx.Claims) == 0 {
		tx.Claims = nil
	}
	tx.CreatedAt, tx.UpdatedAt = tx.CreatedAt.UTC(), tx.UpdatedAt.UTC()
	return tx
}
