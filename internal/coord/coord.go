// Package coord defines how tfbraid processes agree on one registry.
//
// A coordinator only stores values and compares versions. Every decision is
// made by package registry, so all implementations behave the same; package
// coordtest checks that they do. See DESIGN.md 13.6.
package coord

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"regexp"
	"slices"
	"time"

	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// Version identifies one stored value of the registry. It is opaque.
type Version string

var (
	// ErrConflict means that the registry changed since it was loaded.
	ErrConflict = errors.New("registry changed since it was loaded")
	// ErrStaleEpoch means that the transaction is no longer held at the given
	// epoch: its lease ran out, or another process took it over.
	ErrStaleEpoch = errors.New("transaction is no longer held at this epoch")
	// ErrReadOnly means that the coordinator was opened without the right to
	// write, and the call would have to write.
	ErrReadOnly = errors.New("coordinator is read-only")
	// ErrDamaged means that stored records could not be decoded. A list that
	// fails with it returns the others with it: a command that must have all
	// of them fails as for any error, and `tfbraid show` goes on and says so.
	ErrDamaged = errors.New("stored records are damaged")
	// ErrNoLog means that a coordinator that was opened only to read has
	// nothing to read: nothing was ever recorded at its place, which may also
	// be another place than the one that was meant.
	ErrNoLog = errors.New("nothing was ever recorded there")
)

// Event is an entry in a transaction's journal.
type Event struct {
	At      time.Time `json:"at"`
	Type    string    `json:"type"`
	Address string    `json:"address,omitempty"`
	Action  string    `json:"action,omitempty"` // create, update, or delete
	IDKey   string    `json:"id_key,omitempty"`
	IDValue string    `json:"id_value,omitempty"`
}

// The events that say who ran a command that takes a transaction over or ends
// it (DESIGN.md 13.3). Their ID key is EventActor and their ID value the kind
// and the name of the actor, as "kind:name". They are a record of who asked,
// written before the command acts, and nothing is decided by them.
const (
	EventRecoverRun = "recover_run" // tfbraid recover
	EventReleaseRun = "release_run" // tfbraid recover -release
	EventLandRun    = "land_run"    // tfbraid land, for a transaction that it is about to end
	// EventAcceptLoss is about one address: -accept-loss of tfbraid reconcile
	// and tfbraid apply.
	EventAcceptLoss = "accept_loss"
	EventActor      = "actor"
)

// Asked reports whether an event of this type says who ran a command, and
// nothing about what an attempt did.
func Asked(typ string) bool {
	return typ == EventRecoverRun || typ == EventReleaseRun || typ == EventLandRun || typ == EventAcceptLoss
}

// Numbered is an event with the number that the journal has it under.
type Numbered struct {
	N int64 `json:"n"`
	Event
}

// Lease is a renewal by Heartbeat, stored apart from the registry.
type Lease struct {
	Epoch int64     `json:"epoch"`
	Until time.Time `json:"until"`
}

// Renew returns tx with its lease extended by l. A renewal counts only for the
// epoch it was made in, and only while tx still has a lease.
func (l Lease) Renew(tx registry.Tx) registry.Tx {
	if l.Epoch == tx.Epoch && !tx.LeaseUntil.IsZero() && l.Until.After(tx.LeaseUntil) {
		tx.LeaseUntil = l.Until
	}
	return tx
}

// Write is what a transaction does to one resource instance: the record that
// rollback compares with and that reconciliation attributes drift by
// (DESIGN.md 13.3). It holds no attribute value, only paths and keyed digests.
type Write struct {
	Address string `json:"address"`
	Action  string `json:"action"` // create, update, delete, replace, forget, or import
	// BeforeDigest and AfterDigest are keyed digests of the objects at the
	// address before the transaction and after its apply: "hmac-sha256:" and
	// hex. Empty means that there was no object.
	BeforeDigest  string   `json:"before_digest,omitempty"`
	AfterDigest   string   `json:"after_digest,omitempty"`
	ChangedPaths  []string `json:"changed_paths,omitempty"`
	RollbackClass string   `json:"rollback_class"` // reversible, lossy, or irreversible
	// Outcome is applied, failed, not_started, or in_doubt. It is empty until
	// the apply has ended.
	Outcome string `json:"outcome,omitempty"`
}

var (
	actions         = []string{"create", "update", "delete", "replace", "forget", "import"}
	rollbackClasses = []string{"reversible", "lossy", "irreversible"}
	outcomes        = []string{"", "applied", "failed", "not_started", "in_doubt"}
	digest          = regexp.MustCompile(`^(hmac-sha256:[0-9a-f]{64})?$`)
)

// CheckWrites says why a list of writes cannot be recorded. Every
// implementation calls it, so that all refuse the same. A digest in any other
// form is refused, too: nothing but a keyed digest may stand for a value in
// the log (DESIGN.md 13.10).
func CheckWrites(writes []Write) error {
	seen := map[string]bool{}
	for _, w := range writes {
		switch {
		case w.Address == "":
			return errors.New("a write has no address")
		case seen[w.Address]:
			return errtext.Errorf("%s is written twice", errtext.Name(w.Address))
		case !slices.Contains(actions, w.Action):
			return errtext.Errorf("%s: invalid action %q", errtext.Name(w.Address), w.Action)
		case !slices.Contains(rollbackClasses, w.RollbackClass):
			return errtext.Errorf("%s: invalid rollback class %q", errtext.Name(w.Address), w.RollbackClass)
		case !slices.Contains(outcomes, w.Outcome):
			return errtext.Errorf("%s: invalid outcome %q", errtext.Name(w.Address), w.Outcome)
		case !digest.MatchString(w.BeforeDigest) || !digest.MatchString(w.AfterDigest):
			return errtext.Errorf("%s: a digest is not a keyed digest", errtext.Name(w.Address))
		}
		seen[w.Address] = true
	}
	return nil
}

// Verification says that reconciliation found state and reality to agree up to
// a position of the log, and what it found on the way (DESIGN.md 13.9). The
// counts are resource instances. A record that an older tfbraid wrote lacks
// all but Drifted and Repaired, and reads as zero there.
type Verification struct {
	Seq       int64  `json:"seq"` // log position proven clean
	Serial    int64  `json:"serial"`
	CommitSHA string `json:"commit_sha"`
	// Checked were compared. Drifted were not in the state as they really
	// are, and Repaired of those are now. ConfigDifferences of the checked
	// ones were not as the configuration wants them. Skipped differed and
	// were left alone, because a transaction was in flight; they are not
	// among Checked. A drifted instance whose repair was refused for such a
	// transaction is among Drifted and Skipped.
	Checked           int `json:"checked"`
	Drifted           int `json:"drifted"`
	Repaired          int `json:"repaired"`
	ConfigDifferences int `json:"config_differences"`
	Skipped           int `json:"skipped"`
	// The instances with a difference of either kind, by what it was put down
	// to: a transaction that is at fault, a change from outside, or nothing
	// that can be told. A transaction that only touched an address last, and
	// whose change the base branch has, is not at fault for a configuration
	// that differs there: that counts among ByUnknown (DESIGN.md 13.9).
	ByTransaction int `json:"by_transaction"`
	ByOutside     int `json:"by_outside"`
	ByUnknown     int `json:"by_unknown"`
	// Transactions are the IDs of the transactions that ByTransaction is
	// about, sorted and once each. No address is recorded with them.
	Transactions []string  `json:"transactions,omitempty"`
	At           time.Time `json:"at"`
}

// Check says why a verification cannot be recorded.
func (v Verification) Check() error {
	counts := []int{v.Checked, v.Drifted, v.Repaired, v.ConfigDifferences, v.Skipped, v.ByTransaction, v.ByOutside, v.ByUnknown}
	switch {
	case v.Seq < 0 || v.Serial < 0 || slices.Min(counts) < 0:
		return fmt.Errorf("verification of position %d: negative number", v.Seq)
	case v.CommitSHA == "":
		return fmt.Errorf("verification of position %d has no commit", v.Seq)
	case v.At.IsZero():
		return fmt.Errorf("verification of position %d has no time", v.Seq)
	case slices.Contains(v.Transactions, "") || !slices.IsSorted(v.Transactions) || len(slices.Compact(slices.Clone(v.Transactions))) != len(v.Transactions):
		return fmt.Errorf("verification of position %d: the transactions are not sorted IDs, once each", v.Seq)
	case len(v.Transactions) > v.ByTransaction || len(v.Transactions) == 0 && v.ByTransaction > 0:
		return fmt.Errorf("verification of position %d: %d differences are put down to %d transactions", v.Seq, v.ByTransaction, len(v.Transactions))
	}
	return nil
}

// Same reports whether two verifications say the same.
func (v Verification) Same(o Verification) bool {
	a, b := v, o
	a.At, b.At, a.Transactions, b.Transactions = time.Time{}, time.Time{}, nil, nil
	return reflect.DeepEqual(a, b) && slices.Equal(v.Transactions, o.Transactions) && v.At.Equal(o.At)
}

// Coordinator stores the registry and the journals of one coordination scope.
type Coordinator interface {
	// Load returns the registry, with leases as last renewed by Heartbeat, and
	// the version to pass to Swap. A new store holds an empty registry.
	Load(ctx context.Context) (registry.Registry, Version, error)
	// Swap replaces the registry if it is still at version v, durably and
	// atomically. Otherwise it changes nothing and returns ErrConflict. After
	// any other error, next may or may not have been stored.
	Swap(ctx context.Context, v Version, next registry.Registry) error
	// Heartbeat extends a lease without a Swap, so that it never makes other
	// processes retry. It returns ErrStaleEpoch if the lease is already lost.
	Heartbeat(ctx context.Context, txID string, epoch int64, until time.Time) error
	// AppendEvent durably adds to the journal of a transaction.
	AppendEvent(ctx context.Context, txID string, e Event) error
	// DigestKey returns the secret of this scope that keys digests of attribute
	// values, so that a published digest does not allow guessing a value
	// (DESIGN.md 13.10). The first call creates it.
	DigestKey(ctx context.Context) ([]byte, error)
	// Events returns the journal of a transaction in order.
	Events(ctx context.Context, txID string) ([]Event, error)
	// Journal returns what Events returns, each event with the number that
	// the store has it under: n of tx_events, or the name of its object. A
	// person finds the event in the store by it. The numbers grow, and a
	// store may leave some out; nothing is decided by them. A transaction
	// that is not known has no events, which is no error.
	Journal(ctx context.Context, txID string) ([]Numbered, error)
	// RecordWrites replaces what is recorded as written by a transaction. The
	// holder calls it before the apply, with before-digests, and again after
	// it, with after-digests and outcomes; recover calls it for a transaction
	// that it took over. A repeated call changes nothing. It fails for a
	// transaction that is not known, and for writes that CheckWrites refuses.
	//
	// epoch is the epoch that the caller holds the transaction at. If the
	// transaction has another one, the call changes nothing and returns
	// ErrStaleEpoch: a process that lost the transaction must not replace what
	// its successor recorded. Where the store cannot compare and write in one
	// step, a list that a stale caller still gets stored is never returned by
	// Writes once the successor has stored its own.
	RecordWrites(ctx context.Context, txID string, epoch int64, writes []Write) error
	// Writes returns what RecordWrites stored last, ordered by address. After
	// a take-over that is the list of the earlier holder, until the new one
	// records its own.
	Writes(ctx context.Context, txID string) ([]Write, error)
	// RecordVerification stores a verification. A position has one: recording
	// another one for it fails, and the same one again changes nothing.
	RecordVerification(ctx context.Context, v Verification) error
	// Verifications returns all verifications, ordered by position.
	Verifications(ctx context.Context) ([]Verification, error)
	// RecordAttempt stores how a run ended. Recording the same attempt again
	// changes nothing; another one with its ID is refused.
	RecordAttempt(ctx context.Context, a Attempt) error
	// Attempts returns the attempts that ended at since or later, to the
	// millisecond, ordered by ID.
	Attempts(ctx context.Context, since time.Time) ([]Attempt, error)
	// Transactions returns the transactions whose status changed last at since
	// or later, ordered by ID: those of the registry and those that it has
	// forgotten, each as History gives it.
	Transactions(ctx context.Context, since time.Time) ([]registry.Tx, error)
	// Transaction returns one transaction, also if the registry has forgotten
	// it, as History gives it. The error is registry.ErrNotFound if neither
	// the registry nor the history has it.
	Transaction(ctx context.Context, txID string) (registry.Tx, error)
	Close() error
}

const (
	minBackoff = 5 * time.Millisecond
	maxBackoff = time.Second
)

// Update applies change to the current registry, starting over with a fresh
// value whenever another process gets in between. change may run many times and
// must not have side effects. If it fails, nothing is stored.
func Update(ctx context.Context, c Coordinator, change func(registry.Registry) (registry.Registry, error)) (registry.Registry, error) {
	for backoff := minBackoff; ; backoff = min(2*backoff, maxBackoff) {
		reg, v, err := c.Load(ctx)
		if err != nil {
			return registry.Registry{}, fmt.Errorf("load registry: %w", err)
		}
		next, err := change(reg)
		if err != nil {
			return registry.Registry{}, err
		}
		if reflect.DeepEqual(next, reg) {
			return reg, nil
		}
		err = c.Swap(ctx, v, next)
		if err == nil {
			return next, nil
		}
		if !errors.Is(err, ErrConflict) {
			return registry.Registry{}, fmt.Errorf("store registry: %w", err)
		}
		// Random waits keep competing processes from retrying in step.
		select {
		case <-ctx.Done():
			return registry.Registry{}, ctx.Err()
		case <-time.After(rand.N(backoff)):
		}
	}
}
