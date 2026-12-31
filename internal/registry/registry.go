// Package registry decides which transactions hold their footprints.
//
// Every operation is a pure function from one Registry value to the next: no
// I/O, no clock, and no change to its input. A coordinator makes a decision
// real by swapping the old value for the new one atomically, and repeats the
// operation on the current value when that fails. See DESIGN.md 13.2 and 13.6.
package registry

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// The versions of the serialized Registry.
const (
	// FormatVersion is that of a registry that has every transaction there was.
	FormatVersion = 1
	// PrunedVersion is that of a registry that has forgotten some. The fields
	// are the same. The number is another one because tfbraid v0.1.0 looks for
	// what depends on a transaction in the registry alone, and would roll one
	// back without seeing the dependents that are gone. It refuses this
	// version.
	PrunedVersion = 2
	// LandedVersion is that of a registry in which a landing has recorded the
	// commit of the base branch that has its change (Tx.LandedSHA,
	// Registry.ForgottenBase). A plan on a base commit without it is refused
	// (DESIGN.md 13.1, "Snapshot order"). tfbraid up to v0.2.1 does not know
	// these fields and would drop them, and the check with them, whenever it
	// writes the registry. It refuses this version. Such a registry may have
	// forgotten transactions or not: Floor says which.
	LandedVersion = 3
)

// Supported reports whether this package can work with a serialized version.
func Supported(version int) bool { return version >= FormatVersion && version <= ModeVersion }

// Status is the state of a transaction. DESIGN.md 8.1 has the diagram. PLANNED
// and WAITING are absent because such transactions hold nothing; a waiting one
// may have a Ticket.
type Status string

const (
	Reserved    Status = "RESERVED"
	Applying    Status = "APPLYING"
	Applied     Status = "APPLIED"
	Committed   Status = "COMMITTED"
	Partial     Status = "PARTIAL"
	Quarantined Status = "QUARANTINED"
	Landed      Status = "LANDED"
	Aborted     Status = "ABORTED"
)

// statuses are all of them. A store refuses a registry with another one
// (CheckForm), so a status that is added here needs a new format of the
// registry: a tfbraid that does not know it has to refuse the format.
var statuses = []Status{Reserved, Applying, Applied, Committed, Partial, Quarantined, Landed, Aborted}

// Holds reports whether a transaction in this status holds its footprint.
func (s Status) Holds() bool { return s != Landed && s != Aborted }

// leased reports whether a live process must be behind this status.
func (s Status) leased() bool { return s == Reserved || s == Applying || s == Applied }

var transitions = map[Status][]Status{
	Reserved:    {Applying, Aborted, Partial}, // PARTIAL only for a retry, ABORTED only for a first try
	Applying:    {Applied, Partial},
	Applied:     {Committed, Quarantined},
	Quarantined: {Committed, Partial},
	Partial:     {Landed},
	Committed:   {Landed},
}

// Kinds are all kinds of a transaction, and ActorKinds all kinds of an actor.
// These are the only lists of them in Go: Reserve and the attempts of the
// log (coord.Attempt) check against them. The log of SQLite and the schemas
// in docs/spec repeat the words, and tests compare each with these lists, so
// a word cannot be added here alone. DESIGN.md 13.3, "The lists of words",
// says what adding one takes.
var (
	Kinds      = []string{"change", "rollback", "repair"}
	ActorKinds = []string{"human", "agent", "system"}
)

// Actor is who asked for a transaction.
type Actor struct {
	Kind string `json:"kind"` // one of ActorKinds
	Name string `json:"name"`
}

// Tx is a transaction. The caller fills the first group of fields; the registry
// maintains the second.
type Tx struct {
	ID          string            `json:"id"`
	Kind        string            `json:"kind"` // change, rollback, or repair
	Actor       Actor             `json:"actor"`
	PRRef       string            `json:"pr_ref,omitempty"`
	BaseSHA     string            `json:"base_sha"`
	HeadSHA     string            `json:"head_sha"`
	Lineage     string            `json:"lineage"`
	BaseSerial  int64             `json:"base_serial"`
	SnapshotSeq int64             `json:"snapshot_seq"` // Registry.Seq read before the snapshot was taken
	PlanDigest  string            `json:"plan_digest"`
	Engine      string            `json:"engine"`
	Reverts     string            `json:"reverts,omitempty"`
	Inputs      []string          `json:"inputs,omitempty"` // paths of the files outside git that it was planned with (DESIGN.md 13.7); never content
	Claims      []footprint.Claim `json:"claims"`

	Status Status `json:"status"`
	// Dirty means that an earlier attempt may have changed something, so the
	// footprint cannot be released by giving up.
	Dirty        bool      `json:"dirty,omitempty"`
	Epoch        int64     `json:"epoch"`
	LeaseUntil   time.Time `json:"lease_until,omitzero"`
	CommittedSeq int64     `json:"committed_seq,omitempty"`
	ReleasedSeq  int64     `json:"released_seq,omitempty"`
	// LandedSHA is the commit of the base branch that had the change when the
	// transaction landed, as Land was told. Empty if the landing knew none. A
	// base commit that does not contain it is older than the landing.
	LandedSHA string    `json:"landed_sha,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// Continues is said to Reserve and never stored. A reservation under the
	// ID of a PARTIAL transaction is a retry, and its plan must have been made
	// after the attempt that left the transaction PARTIAL ended: Continues is
	// the epoch of that attempt, as the planner saw it before it read the
	// state. Zero says that the plan is no retry of any attempt.
	Continues int64 `json:"-"`
	// Strict is said to Reserve and never stored: the configuration of the
	// base branch asks for strict mode, whatever mode is stored.
	Strict bool `json:"-"`
	// TakesOver is said to Reserve and never stored: what the transaction
	// that this one rolls back holds until this one starts. It is reserved
	// as well, as it is held.
	TakesOver []footprint.Claim `json:"-"`
}

// Ticket is a waiting transaction's place in the queue.
type Ticket struct {
	TxID   string            `json:"tx_id"`
	PRRef  string            `json:"pr_ref,omitempty"`
	Claims []footprint.Claim `json:"claims"`
	Since  time.Time         `json:"since"`
	Until  time.Time         `json:"until"` // dropped after this unless renewed
}

// Landing is a landed transaction with the commit that it recorded.
type Landing struct {
	TxID        string `json:"tx_id"`
	PRRef       string `json:"pr_ref,omitempty"`
	SHA         string `json:"sha"`
	ReleasedSeq int64  `json:"released_seq"`
}

// Registry is the shared state of one coordination scope.
type Registry struct {
	Version int `json:"version"`
	// Seq is the log position. It grows with every commit and release.
	Seq int64 `json:"seq"`
	// Floor is the highest released position that Prune has forgotten. A
	// snapshot older than it cannot be validated. Every transaction that
	// released its footprint after it is in Txs.
	Floor int64 `json:"floor"`
	// ForgottenBase is the landing with a recorded commit that released last
	// among those that Prune has forgotten; the zero value if there is none.
	// It is one commit and stands for all of them only where each landing
	// recorded a commit that contains those of the landings before it.
	ForgottenBase Landing `json:"forgotten_base,omitzero"`
	// ModeChanges are the latest switches between aggressive and strict mode,
	// the newest last: that one says which mode is stored. Use Mode.
	ModeChanges []ModeChange `json:"mode_changes,omitempty"`
	Txs         []Tx         `json:"txs"`
	Tickets     []Ticket     `json:"tickets"`
}

// New returns an empty registry.
func New() Registry { return Registry{Version: FormatVersion} }

// Options are the time limits of DESIGN.md 13.2.
type Options struct {
	Lease        time.Duration // how long a holder may be silent
	TicketTTL    time.Duration // how long a waiting transaction may be silent
	OvertakeTime time.Duration // ticket age after which it cannot be overtaken
	Retention    time.Duration // how long Prune leaves a finished transaction in
}

// DefaultOptions returns the documented defaults.
func DefaultOptions() Options {
	return Options{
		Lease: 5 * time.Minute, TicketTTL: 2 * time.Minute, OvertakeTime: 10 * time.Minute,
		// Far longer than a plan or an apply in the queue lives.
		Retention: 24 * time.Hour,
	}
}

var (
	// ErrStaleEpoch means that another process has taken the transaction over.
	ErrStaleEpoch = errors.New("transaction was taken over")
	// ErrNotFound means that the registry does not know the transaction.
	ErrNotFound = errors.New("transaction not found")
	// ErrTransition means that the transaction is not in a status that allows
	// the requested step.
	ErrTransition = errors.New("status does not allow this step")
)

// Outcome is the result of Reserve.
type Outcome string

const (
	// Granted: the footprint is held.
	Granted Outcome = "granted"
	// Blocked: another transaction holds or is queued for part of it. Wait.
	Blocked Outcome = "blocked"
	// Stale: a conflicting transaction landed after the snapshot. Take a new
	// snapshot and plan again; waiting does not help.
	Stale Outcome = "stale"
)

// Blocker is a transaction in the way, with the claims that conflict.
type Blocker struct {
	TxID      string               `json:"tx"`
	PRRef     string               `json:"pr_ref,omitempty"`
	Status    Status               `json:"status,omitempty"` // empty for a queued ticket
	Conflicts []footprint.Conflict `json:"conflicts"`
}

// Decision explains the result of Reserve. A Stale decision has no blockers
// when the snapshot is too old to be checked at all.
type Decision struct {
	Outcome  Outcome   `json:"outcome"`
	Blockers []Blocker `json:"blockers,omitempty"`
}

// NeedsRecover says that a transaction in the way is QUARANTINED. Waiting
// never ends such a one: only recover does. So a blocked transaction is not
// queued behind it, whatever else is in the way: what moves by itself would
// only leave the one that does not.
func (d Decision) NeedsRecover() bool {
	return slices.ContainsFunc(d.Blockers, func(b Blocker) bool { return b.Status == Quarantined })
}

// Reserve claims the whole footprint of tx, or nothing. A PARTIAL transaction
// may reserve again to retry; it then keeps its old claims as well, because its
// first attempt may already have changed what they name.
//
// In strict mode, stored or asked for by the caller, a shared change is reserved
// as an exclusive write, unless the transaction holds the key as a shared one
// already. The mode is read from the same value that the decision is made on.
//
// With queue set, a blocked transaction gets or renews a ticket. It must keep
// calling Reserve to keep its place. It gets none, and loses the one that it
// has, where a transaction in the way is QUARANTINED (Decision.NeedsRecover):
// no place is kept where nothing is waited for, and a place that is old
// enough would be in the way of others.
func Reserve(reg Registry, tx Tx, queue bool, now time.Time, opt Options) (Registry, Decision, error) {
	if tx.ID == "" {
		return reg, Decision{}, errors.New("transaction has no ID")
	}
	if !slices.Contains(Kinds, tx.Kind) {
		return reg, Decision{}, fmt.Errorf("transaction %s: invalid kind %q", tx.ID, tx.Kind)
	}
	if !slices.Contains(ActorKinds, tx.Actor.Kind) {
		return reg, Decision{}, fmt.Errorf("transaction %s: invalid actor kind %q", tx.ID, tx.Actor.Kind)
	}
	if len(tx.Claims) == 0 {
		return reg, Decision{}, fmt.Errorf("transaction %s has no claims", tx.ID)
	}
	if tx.SnapshotSeq > reg.Seq {
		return reg, Decision{}, fmt.Errorf("snapshot position %d is ahead of the log at %d", tx.SnapshotSeq, reg.Seq)
	}
	mode, err := reg.Mode()
	if err != nil {
		return reg, Decision{}, err
	}
	reg = Expire(reg, now)

	prev := reg.index(tx.ID)
	// outdated: the plan was made before the attempt that it would continue
	// had ended, or after another one. That attempt changed the state since,
	// and nothing else makes the plan stale, because a transaction is never
	// in its own way.
	outdated := false
	continues, strict, held := tx.Continues, tx.Strict || mode == Strict, tx.TakesOver
	tx.Continues, tx.Strict, tx.TakesOver = 0, false, nil
	tx.Epoch, tx.CreatedAt, tx.Dirty = 1, now, false
	if prev >= 0 {
		old := reg.Txs[prev]
		if old.Status != Partial {
			return reg, Decision{}, fmt.Errorf("reserve %s in %s: %w", tx.ID, old.Status, ErrTransition)
		}
		outdated = continues != old.Epoch
		tx.Epoch, tx.CreatedAt, tx.Dirty = old.Epoch+1, old.CreatedAt, true
		held = slices.Concat(held, old.Claims)
	}
	if strict {
		tx.Claims = exclusive(tx.Claims, held)
	}
	tx.Claims = slices.Concat(tx.Claims, held)
	mine, err := footprint.New(tx.Claims)
	if err != nil {
		return reg, Decision{}, err
	}

	var active, landed []Blocker
	for _, other := range reg.Txs {
		concurrent := other.Status == Landed && other.ReleasedSeq > tx.SnapshotSeq
		if other.ID == tx.ID || !other.Status.Holds() && !concurrent {
			continue
		}
		conflicts, err := against(mine, other.ID, other.Claims)
		if err != nil {
			return reg, Decision{}, err
		}
		if len(conflicts) == 0 {
			continue
		}
		b := Blocker{TxID: other.ID, PRRef: other.PRRef, Status: other.Status, Conflicts: conflicts}
		if concurrent {
			landed = append(landed, b)
		} else {
			active = append(active, b)
		}
	}
	queued, err := reg.ahead(tx.ID, mine, held, now, opt)
	if err != nil {
		return reg, Decision{}, err
	}

	switch blockers := append(active, queued...); {
	case len(blockers) > 0:
		// Reported before staleness: a new plan could not start yet anyway.
		d := Decision{Outcome: Blocked, Blockers: blockers}
		switch {
		case queue && d.NeedsRecover():
			reg = reg.withoutTicket(tx.ID)
		case queue:
			reg = reg.withTicket(tx, now, opt)
		}
		return reg, d, nil
	case len(landed) > 0 || tx.SnapshotSeq < reg.Floor || outdated:
		if queue {
			reg = reg.withTicket(tx, now, opt) // keep the place while planning again
		}
		return reg, Decision{Outcome: Stale, Blockers: landed}, nil
	}

	tx.Status, tx.UpdatedAt, tx.LeaseUntil = Reserved, now, now.Add(opt.Lease)
	tx.CommittedSeq, tx.ReleasedSeq = 0, 0
	reg = reg.withoutTicket(tx.ID)
	reg.Txs = slices.Clone(reg.Txs)
	if prev >= 0 {
		reg.Txs[prev] = tx
	} else {
		reg.Txs = append(reg.Txs, tx)
	}
	return reg, Decision{Outcome: Granted}, nil
}

func against(mine *footprint.Footprint, id string, claims []footprint.Claim) ([]footprint.Conflict, error) {
	theirs, err := footprint.New(claims)
	if err != nil {
		return nil, fmt.Errorf("transaction %s: %w", id, err)
	}
	return footprint.Conflicts(mine, theirs), nil
}

// ahead returns the waiting transactions that id must not overtake: tickets
// past the age limit that come before its own. Tickets are ordered by time and
// then ID, so two waiting transactions never wait for each other.
//
// held are the claims that id holds already: those of the attempt that it
// continues, or of the transaction that it takes over. A ticket that waits for
// them cannot be granted before id has ended, and neither can one that waits
// behind such a ticket. To overtake those costs them nothing, and to wait for
// them would be to wait for itself. One that is behind and holds something
// itself keeps its place: what is before it waits for that one, too.
func (reg Registry) ahead(id string, mine *footprint.Footprint, held []footprint.Claim, now time.Time, opt Options) ([]Blocker, error) {
	own := Ticket{TxID: id, Since: now}
	for _, t := range reg.Tickets {
		if t.TxID == id {
			own = t
		}
	}
	order := func(a, b Ticket) int { return cmp.Or(a.Since.Compare(b.Since), cmp.Compare(a.TxID, b.TxID)) }
	old := slices.DeleteFunc(slices.Clone(reg.Tickets), func(t Ticket) bool {
		return order(t, own) >= 0 || now.Sub(t.Since) < opt.OvertakeTime
	})
	slices.SortFunc(old, order)
	waited := slices.Clone(held) // what id holds, and what those who wait for it ask for
	var out []Blocker
	for _, t := range old {
		if len(held) > 0 {
			by := waited
			if tx, ok := reg.Find(t.TxID); ok && tx.Status.Holds() {
				by = held
			}
			first, err := footprint.New(by)
			if err != nil {
				return nil, err
			}
			if conflicts, err := against(first, t.TxID, t.Claims); err != nil {
				return nil, err
			} else if len(conflicts) > 0 {
				waited = append(waited, t.Claims...)
				continue
			}
		}
		conflicts, err := against(mine, t.TxID, t.Claims)
		if err != nil {
			return nil, err
		}
		if len(conflicts) > 0 {
			out = append(out, Blocker{TxID: t.TxID, PRRef: t.PRRef, Conflicts: conflicts})
		}
	}
	return out, nil
}

func (reg Registry) withTicket(tx Tx, now time.Time, opt Options) Registry {
	ticket := Ticket{TxID: tx.ID, PRRef: tx.PRRef, Claims: tx.Claims, Since: now, Until: now.Add(opt.TicketTTL)}
	reg.Tickets = slices.Clone(reg.Tickets)
	for i, t := range reg.Tickets {
		if t.TxID == tx.ID {
			ticket.Since = t.Since
			reg.Tickets[i] = ticket
			return reg
		}
	}
	reg.Tickets = append(reg.Tickets, ticket)
	return reg
}

func (reg Registry) withoutTicket(id string) Registry {
	reg.Tickets = slices.DeleteFunc(slices.Clone(reg.Tickets), func(t Ticket) bool { return t.TxID == id })
	return reg
}

// Leave gives up a place in the queue.
func Leave(reg Registry, id string) Registry { return reg.withoutTicket(id) }

// Advance moves a transaction to its next status. The caller proves with epoch
// that it still owns the transaction.
func Advance(reg Registry, id string, epoch int64, to Status, now time.Time, opt Options) (Registry, error) {
	i := reg.index(id)
	if i < 0 {
		return reg, fmt.Errorf("%s: %w", id, ErrNotFound)
	}
	tx := reg.Txs[i]
	if tx.Epoch != epoch {
		return reg, fmt.Errorf("%s has epoch %d, not %d: %w", id, tx.Epoch, epoch, ErrStaleEpoch)
	}
	allowed := slices.Contains(transitions[tx.Status], to)
	if tx.Status == Reserved && to != Applying {
		allowed = to == gaveUp(tx)
	}
	if !allowed {
		return reg, fmt.Errorf("%s from %s to %s: %w", id, tx.Status, to, ErrTransition)
	}
	tx.LeaseUntil = time.Time{}
	if to.leased() {
		tx.LeaseUntil = now.Add(opt.Lease)
	}
	return reg.set(i, tx, to, now), nil
}

// Land releases a transaction whose change the base branch has: Advance to
// LANDED, with the commit of the base branch that has the change, if the caller
// knows one. An empty commit records none, and such a landing is the same as
// Advance.
//
// The first commit that is recorded raises the version of the format, so that
// a tfbraid that does not know the field cannot write the registry without it.
func Land(reg Registry, id string, epoch int64, commit string, now time.Time, opt Options) (Registry, error) {
	reg, err := Advance(reg, id, epoch, Landed, now, opt)
	if err != nil || commit == "" {
		return reg, err
	}
	reg.Txs[reg.index(id)].LandedSHA = commit // Advance made the slice anew
	reg.Version = max(reg.Version, LandedVersion)
	return reg, nil
}

// LandedAt replaces the commit that the landing of a LANDED transaction
// recorded, for a landing that ran in a checkout that was not the base branch
// and is run again in one that is. The caller proves with epoch that it means
// the transaction as it read it. Nothing else changes: the transaction
// released where it did, and ended when it did.
func LandedAt(reg Registry, id string, epoch int64, commit string) (Registry, error) {
	i := reg.index(id)
	switch {
	case commit == "":
		return reg, fmt.Errorf("%s: no commit to record", id)
	case i < 0:
		return reg, fmt.Errorf("%s: %w", id, ErrNotFound)
	case reg.Txs[i].Epoch != epoch:
		return reg, fmt.Errorf("%s has epoch %d, not %d: %w", id, reg.Txs[i].Epoch, epoch, ErrStaleEpoch)
	case reg.Txs[i].Status != Landed:
		return reg, fmt.Errorf("record the commit of %s in %s: %w", id, reg.Txs[i].Status, ErrTransition)
	}
	reg.Txs = slices.Clone(reg.Txs)
	reg.Txs[i].LandedSHA = commit
	reg.Version = max(reg.Version, LandedVersion)
	return reg, nil
}

// ForgetBase takes out every commit that a landing recorded, that of the
// forgotten ones included, and returns what it took out, in the order of the
// releases. Until the next landing records one, no base commit can be told to
// be older than a landing. It is for a person, when a record does not fit the
// base branch and nothing else corrects it (DESIGN.md 13.1). The version of
// the format stays: the fields are known to whoever wrote them.
func ForgetBase(reg Registry) (Registry, []Landing) {
	gone := reg.Landings(reg.Seq)
	if len(gone) == 0 {
		return reg, nil
	}
	reg.ForgottenBase = Landing{}
	reg.Txs = slices.Clone(reg.Txs)
	for i := range reg.Txs {
		reg.Txs[i].LandedSHA = ""
	}
	return reg, gone
}

// Landings returns the landed transactions that recorded a commit and released
// at or before the position seq, in the order of their release. The one that
// stands for those that are forgotten is among them. A base commit that was
// read after the position seq has to contain the commit of each. A transaction
// that released after seq is concurrent with a snapshot at seq, and Reserve
// deals with it.
func (reg Registry) Landings(seq int64) []Landing {
	var out []Landing
	if f := reg.ForgottenBase; f.SHA != "" && f.ReleasedSeq <= seq {
		out = append(out, f)
	}
	for _, tx := range reg.Txs {
		if tx.Status == Landed && tx.LandedSHA != "" && tx.ReleasedSeq <= seq {
			out = append(out, landingOf(tx))
		}
	}
	slices.SortStableFunc(out, func(a, b Landing) int { return cmp.Compare(a.ReleasedSeq, b.ReleasedSeq) })
	return out
}

func landingOf(tx Tx) Landing {
	return Landing{TxID: tx.ID, PRRef: tx.PRRef, SHA: tx.LandedSHA, ReleasedSeq: tx.ReleasedSeq}
}

// gaveUp returns the status of a RESERVED transaction that will not start.
func gaveUp(tx Tx) Status {
	if tx.Dirty {
		return Partial
	}
	return Aborted
}

// TakeOver makes the caller the owner of a quarantined transaction and returns
// its new epoch. The previous owner can no longer advance it.
func TakeOver(reg Registry, id string, now time.Time) (Registry, int64, error) {
	i := reg.index(id)
	if i < 0 {
		return reg, 0, fmt.Errorf("%s: %w", id, ErrNotFound)
	}
	tx := reg.Txs[i]
	if tx.Status != Quarantined {
		return reg, 0, fmt.Errorf("take over %s in %s: %w", id, tx.Status, ErrTransition)
	}
	tx.Epoch++
	return reg.set(i, tx, Quarantined, now), tx.Epoch, nil
}

// Expire applies the lease rules. A silent RESERVED transaction is released,
// because it has not called any API; a retry goes back to PARTIAL instead. One that may have started is quarantined
// and keeps its footprint: its process could still be running.
func Expire(reg Registry, now time.Time) Registry {
	for i, tx := range reg.Txs {
		if !tx.Status.leased() || !now.After(tx.LeaseUntil) {
			continue
		}
		tx.LeaseUntil = time.Time{}
		if tx.Status == Reserved {
			reg = reg.set(i, tx, gaveUp(tx), now)
		} else {
			reg = reg.set(i, tx, Quarantined, now)
		}
	}
	if slices.ContainsFunc(reg.Tickets, func(t Ticket) bool { return now.After(t.Until) }) {
		reg.Tickets = slices.DeleteFunc(slices.Clone(reg.Tickets), func(t Ticket) bool { return now.After(t.Until) })
	}
	return reg
}

// maxPrune is how many transactions one call of Prune forgets. A coordinator
// may have to store a record of each before the swap, so a long backlog goes
// away over many swaps and never makes a single one slow.
const maxPrune = 50

// Prune forgets transactions that hold nothing and finished longer ago than
// the retention: at most maxPrune, those that released first.
//
// What it takes out can no longer be compared with a snapshot, so Floor rises
// to the last position that was taken out, and Reserve refuses every snapshot
// before that. This is sound for any selection: a transaction that is gone
// released at or before Floor, and so did not run beside a snapshot that is
// still accepted. Taking the first ones first keeps Floor as low as it can
// be. An aborted transaction changed nothing and would not need to raise it;
// it does all the same, so that Floor says what is no longer in Txs.
//
// The commit that a landing recorded would go with it, and a base commit from
// before that landing would pass for a fresh one. So ForgottenBase keeps the
// commit of the landing that released last among all that were ever taken
// out. Retention goes by the clock of whoever ended a transaction, so a later
// call can take out one that released before: it does not replace a commit
// from a later release.
func Prune(reg Registry, now time.Time, opt Options) Registry {
	before := now.Add(-opt.Retention)
	old := func(tx Tx) bool { return !tx.Status.Holds() && tx.UpdatedAt.Before(before) }
	var released []int64
	for _, tx := range reg.Txs {
		if old(tx) {
			released = append(released, tx.ReleasedSeq)
		}
	}
	if len(released) == 0 {
		return reg
	}
	slices.Sort(released)
	last := released[min(len(released), maxPrune)-1]
	gone := func(tx Tx) bool { return old(tx) && tx.ReleasedSeq <= last }
	for _, tx := range reg.Txs {
		if gone(tx) && tx.Status == Landed && tx.LandedSHA != "" && tx.ReleasedSeq > reg.ForgottenBase.ReleasedSeq {
			reg.ForgottenBase = landingOf(tx)
		}
	}
	reg.Txs = slices.DeleteFunc(slices.Clone(reg.Txs), gone)
	reg.Floor = max(reg.Floor, last)
	reg.Version = max(reg.Version, PrunedVersion)
	return reg
}

// Find returns the transaction with the given ID.
func (reg Registry) Find(id string) (Tx, bool) {
	if i := reg.index(id); i >= 0 {
		return reg.Txs[i], true
	}
	return Tx{}, false
}

func (reg Registry) index(id string) int {
	return slices.IndexFunc(reg.Txs, func(tx Tx) bool { return tx.ID == id })
}

func (reg Registry) set(i int, tx Tx, to Status, now time.Time) Registry {
	switch to {
	case Committed:
		reg.Seq++
		tx.CommittedSeq = reg.Seq
	case Landed, Aborted:
		reg.Seq++
		tx.ReleasedSeq = reg.Seq
	}
	tx.Status, tx.UpdatedAt = to, now
	reg.Txs = slices.Clone(reg.Txs)
	reg.Txs[i] = tx
	return reg
}
