// Package metrics computes the rates of DESIGN.md 13.9 from the log of a
// coordination scope, and writes them as JSON and for Prometheus. It is pure:
// the caller reads the log. What it returns has counts and times only, and no
// ID, address, or name (13.10).
package metrics

import (
	"math"
	"slices"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// SchemaVersion is the version of the JSON of an Export:
// docs/spec/export.schema.json.
const SchemaVersion = "1"

// Export is what `tfbraid export` prints.
type Export struct {
	SchemaVersion string `json:"schema_version"`
	Window        Window `json:"window"`
	// Rates are those of 13.9: over the transactions of kind change.
	Rates Rates `json:"rates"`
	// Kinds has the numbers for every kind of transaction, change included.
	Kinds map[string]Kind `json:"kinds"`
	// Mode is the mode that reservations are made in: aggressive or strict.
	// Compute leaves it empty; it is no number of the log.
	Mode string `json:"mode,omitempty"`
	// Reconcile has what the runs of reconcile in the window found and no rate
	// counts.
	Reconcile Reconcile `json:"reconcile"`
}

// Reconcile counts the differences that the runs of reconcile put down to a
// change from outside. Two transactions that no rule relates show as that
// (DESIGN.md 13.9), so the number can mean a gap in the rules. It is only
// printed: the switch to strict mode does not read it.
type Reconcile struct {
	// Outside is the sum over Runs.
	Outside int `json:"outside"`
	// Runs are the runs that recorded a verification in the window, the
	// oldest first. A log position has one verification, so a run that found
	// the log where an earlier run had left it is not among them.
	Runs []ReconcileRun `json:"runs"`
}

// ReconcileRun is one run of reconcile: when, and how many of the instances
// with a difference it put down to a change from outside.
type ReconcileRun struct {
	At      time.Time `json:"at"`
	Outside int       `json:"outside"`
}

// Window is the time that an export covers. What happened after From and not
// after To is in it, so windows that follow each other count nothing twice.
type Window struct {
	From    time.Time `json:"from"`
	To      time.Time `json:"to"`
	Seconds float64   `json:"seconds"`
}

func (w Window) has(t time.Time) bool { return t.After(w.From) && !t.After(w.To) }

// Rates are the three rates of 13.9.
type Rates struct {
	Block       Rate `json:"block"`
	Conflict    Rate `json:"conflict"`
	DriftRepair Rate `json:"drift_repair"`
}

// Rate is a share with what it was computed from.
type Rate struct {
	Numerator   int `json:"numerator"`
	Denominator int `json:"denominator"`
	// Rate is nil if the denominator is 0: nothing happened, which is not the
	// same as nothing went wrong.
	Rate *float64 `json:"rate"`
}

func rate(numerator, denominator int) Rate {
	r := Rate{Numerator: numerator, Denominator: denominator}
	if denominator > 0 {
		share := float64(numerator) / float64(denominator)
		r.Rate = &share
	}
	return r
}

// Kind has the numbers for the transactions of one kind.
type Kind struct {
	Rates    Rates `json:"rates"`
	Attempts int   `json:"attempts"`
	// Outcomes and Actors count the attempts by how they ended and by the kind
	// of who asked. Every possible value is there, also with 0.
	Outcomes map[string]int `json:"outcomes"`
	Actors   map[string]int `json:"actors"`
	// Queue is over the attempts that waited, Plan over all, and Apply over
	// those for which the engine was started.
	Queue Durations `json:"queue_seconds"`
	Plan  Durations `json:"plan_seconds"`
	Apply Durations `json:"apply_seconds"`
	// NotReconciled of the landed transactions landed after the last position
	// that reconcile has compared up to: no difference can have been put down
	// to them yet, so they make the drift repair rate look better than it is.
	NotReconciled int `json:"not_reconciled"`
	// WholeState is the share of the attempts whose transaction holds, or
	// held, the whole state (HoldsWholeState): nothing said what its change
	// can touch, so nothing else ran beside it.
	WholeState Rate `json:"whole_state"`
}

// Durations summarizes some durations, in seconds.
type Durations struct {
	Count int     `json:"count"`
	Sum   float64 `json:"sum"`
	// Median is the middle one, or the mean of the two in the middle. P95 is
	// the smallest one that at least 95% are not above. Both are nil if there
	// are none.
	Median *float64 `json:"median"`
	P95    *float64 `json:"p95"`
}

func summarize(list []time.Duration) Durations {
	n := len(list)
	if n == 0 {
		return Durations{}
	}
	sorted := slices.Sorted(slices.Values(list))
	var sum float64
	for _, d := range sorted {
		sum += d.Seconds()
	}
	median := (sorted[(n-1)/2].Seconds() + sorted[n/2].Seconds()) / 2
	p95 := sorted[(95*n+99)/100-1].Seconds()
	// To the nanosecond, as they were measured: the sums of fractions of two
	// have more digits than that, and none of them mean anything.
	return Durations{Count: n, Sum: math.Round(sum*1e9) / 1e9, Median: &median, P95: &p95}
}

// Blocked reports whether an attempt counts for the block rate: another
// transaction made it wait, or it was refused for one.
func Blocked(a coord.Attempt) bool { return a.Queued > 0 || a.Outcome == coord.AttemptBlocked }

// Conflicted reports whether an attempt counts for the conflict rate: a plan
// of it was invalidated after it was made.
func Conflicted(a coord.Attempt) bool {
	return a.Replans > 0 || a.Outcome == coord.AttemptStale || a.Outcome == coord.AttemptPlanChanged
}

// HoldsWholeState reports whether a transaction reserved the whole state: its
// footprint has a write of the key of everything (DESIGN.md 13.1). It is read
// from the transaction as the log has it, because an attempt records the size
// of its footprint and no key. So an attempt that was refused before its
// first reservation, which leaves no transaction, holds nothing here, whatever
// it asked for; and a retry counts with what its transaction holds from the
// attempts before it.
func HoldsWholeState(tx registry.Tx) bool {
	return slices.ContainsFunc(tx.Claims, func(c footprint.Claim) bool { return c.Key == footprint.All && c.Mode == footprint.Write })
}

// Compute returns the numbers for the time after from and up to to. What the
// lists have outside of it does not count, but for the verifications: a
// transaction that landed in the window counts as the cause of a difference
// whenever that was found. So txs must have every transaction that landed in
// the window, whenever it began, and verifications should be all of the log.
// The attempts that hold the whole state are those whose transaction txs has:
// so txs should also have each transaction that an attempt of the window
// worked on, whenever its status changed last, as the export command adds
// them.
// The differences from outside are those of the verifications of the window.
func Compute(from, to time.Time, attempts []coord.Attempt, txs []registry.Tx, verifications []coord.Verification) Export {
	window := Window{From: from.UTC(), To: to.UTC(), Seconds: to.Sub(from).Seconds()}
	causes := map[string]bool{}
	var compared int64 // the last position that was compared
	for _, v := range verifications {
		compared = max(compared, v.Seq)
		for _, id := range v.Transactions {
			causes[id] = true
		}
	}
	out := Export{SchemaVersion: SchemaVersion, Window: window, Kinds: map[string]Kind{}, Reconcile: Reconcile{Runs: []ReconcileRun{}}}
	for _, v := range verifications {
		if window.has(v.At) {
			out.Reconcile.Outside += v.ByOutside
			out.Reconcile.Runs = append(out.Reconcile.Runs, ReconcileRun{At: v.At.UTC(), Outside: v.ByOutside})
		}
	}
	slices.SortStableFunc(out.Reconcile.Runs, func(a, b ReconcileRun) int { return a.At.Compare(b.At) })
	whole := map[string]bool{}
	for _, tx := range txs {
		if HoldsWholeState(tx) {
			whole[tx.ID] = true
		}
	}
	for _, kind := range coord.Kinds {
		k := Kind{Outcomes: map[string]int{}, Actors: map[string]int{}}
		for _, o := range coord.Outcomes {
			k.Outcomes[o] = 0
		}
		for _, a := range coord.ActorKinds {
			k.Actors[a] = 0
		}
		var blocked, conflicted, holding int
		var queue, plan, apply []time.Duration
		for _, a := range attempts {
			if a.Kind != kind || !window.has(a.EndedAt) {
				continue
			}
			k.Attempts++
			k.Outcomes[a.Outcome]++
			k.Actors[a.ActorKind]++
			if Blocked(a) {
				blocked++
			}
			if Conflicted(a) {
				conflicted++
			}
			if whole[a.TxID] {
				holding++
			}
			plan = append(plan, a.Planning)
			if a.Queued > 0 {
				queue = append(queue, a.Queued)
			}
			if a.Applying > 0 {
				apply = append(apply, a.Applying)
			}
		}
		landed, drifted := landings(kind, window, txs, causes)
		for _, tx := range landed {
			if tx.ReleasedSeq > compared {
				k.NotReconciled++
			}
		}
		k.Rates = Rates{Block: rate(blocked, k.Attempts), Conflict: rate(conflicted, k.Attempts), DriftRepair: rate(len(drifted), len(landed))}
		k.WholeState = rate(holding, k.Attempts)
		k.Queue, k.Plan, k.Apply = summarize(queue), summarize(plan), summarize(apply)
		out.Kinds[kind] = k
	}
	out.Rates = out.Kinds["change"].Rates
	return out
}

// landings returns the transactions of a kind that landed in the window, and
// the IDs of those that are the cause of a difference: the numbers of the drift
// repair rate, for the export and for the switch to strict mode alike.
func landings(kind string, window Window, txs []registry.Tx, causes map[string]bool) (landed []registry.Tx, drifted []string) {
	for _, tx := range txs {
		// Nothing changes a transaction after it has landed, so its last
		// change is the landing.
		if tx.Kind != kind || tx.Status != registry.Landed || !window.has(tx.UpdatedAt) {
			continue
		}
		landed = append(landed, tx)
		if causes[tx.ID] {
			drifted = append(drifted, tx.ID)
		}
	}
	return landed, drifted
}
