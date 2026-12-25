package tx

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// A retry of a PARTIAL transaction reserves it again, at a new epoch. Two
// processes can do that one after the other, if the first pauses for longer
// than its lease. The first must then neither start its apply beside the
// second nor report the second's final status as its own: DESIGN.md 13.2,
// "Leases", and 13.3.
func TestLateRetryIsRefused(t *testing.T) {
	ctx := context.Background()
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ropt := registry.DefaultOptions()
	now := time.Now()
	tx := registry.Tx{
		ID: newID(now), Kind: "change", Actor: registry.Actor{Kind: "human", Name: "x"},
		Claims: []footprint.Claim{{Key: footprint.Addr("terraform_data.a"), Mode: footprint.Write}},
	}
	// reserve retries the transaction and returns the registry that the
	// reservation stored, which is all that a process knows of it.
	reserve := func() registry.Registry {
		t.Helper()
		var d registry.Decision
		reserved, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
			// A retry, planned after the attempt that the registry shows.
			again := tx
			if old, ok := reg.Find(tx.ID); ok {
				again.Continues = old.Epoch
			}
			next, dec, err := registry.Reserve(reg, again, false, now, ropt)
			d = dec
			return next, err
		})
		if err != nil || d.Outcome != registry.Granted {
			t.Fatalf("reserve: %v %v", d, err)
		}
		return reserved
	}
	hold := func(reserved registry.Registry) *holder {
		t.Helper()
		h, err := holderOf(ApplyOptions{
			PlanOptions: PlanOptions{Coordinator: c, Now: func() time.Time { return now }},
			Registry:    ropt,
		}, reserved, tx.ID)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}

	// The first try fails part way.
	if err := hold(reserve()).advance(registry.Applying, registry.Partial); err != nil {
		t.Fatal(err)
	}
	// A retries and pauses for longer than its lease, right after its
	// reservation. B retries and starts. Only then does A go on: what it holds
	// is the epoch of its own reservation, not the one that the registry has
	// by now, which is B's.
	mine := reserve()
	now = now.Add(ropt.Lease + time.Minute)
	b := hold(reserve())
	a := hold(mine)
	if a.epoch == b.epoch {
		t.Fatalf("both retries have epoch %d", a.epoch)
	}
	if err := b.advance(registry.Applying); err != nil {
		t.Fatal(err)
	}
	// The same step again, as after an answer that was lost, is no error for B.
	if err := b.advance(registry.Applying); err != nil {
		t.Fatalf("B repeats its step: %v", err)
	}

	if err := a.advance(registry.Applying); !errors.Is(err, registry.ErrStaleEpoch) {
		t.Fatalf("A started beside B: %v", err)
	}
	if err := b.advance(registry.Applied, registry.Committed); err != nil {
		t.Fatal(err)
	}
	if err := a.advance(registry.Applied, registry.Committed); !errors.Is(err, registry.ErrStaleEpoch) {
		t.Fatalf("A reported what B committed as its own: %v", err)
	}
	if a.status == registry.Committed {
		t.Fatal("A believes that it committed")
	}
}

// A reservation step expires leases and forgets old transactions in one swap.
// What expires in the step ended now, whatever the time to keep is: with one
// reading of the clock for both it is never forgotten in the same step, and
// the stores can rely on a forgotten transaction having ended in an earlier
// one.
func TestWhatExpiresInAStepIsNotForgottenInIt(t *testing.T) {
	ropt := registry.DefaultOptions()
	ropt.Retention = 0
	start := time.Now()
	claim := func(address string) []footprint.Claim {
		return []footprint.Claim{{Key: footprint.Addr(address), Mode: footprint.Write}}
	}
	actor := registry.Actor{Kind: "human", Name: "x"}
	lost := registry.Tx{ID: newID(start), Kind: "change", Actor: actor, Claims: claim("terraform_data.a")}
	reg, d, err := registry.Reserve(registry.Registry{}, lost, false, start, ropt)
	if err != nil || d.Outcome != registry.Granted {
		t.Fatalf("reserve: %v %v", d, err)
	}

	now := start.Add(ropt.Lease + time.Minute)
	next := registry.Tx{ID: newID(now), Kind: "change", Actor: actor, Claims: claim("terraform_data.b")}
	reg, d, err = registry.Reserve(reg, next, false, now, ropt)
	if err != nil || d.Outcome != registry.Granted {
		t.Fatalf("reserve: %v %v", d, err)
	}
	reg = reserveAndForget(reg, d, now, ropt)
	tx, ok := reg.Find(lost.ID)
	if !ok {
		t.Fatal("the transaction whose lease ran out in this step was forgotten in it")
	}
	if tx.Status.Holds() {
		t.Fatalf("the lease ran out, and the transaction is %s", tx.Status)
	}
	// In a later step it is old enough.
	if reg = registry.Prune(reg, now.Add(time.Second), ropt); len(reg.Txs) != 1 {
		t.Fatalf("after a later step the registry has %d transactions, not 1", len(reg.Txs))
	}
}
