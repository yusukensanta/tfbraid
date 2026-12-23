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
	"time"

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
