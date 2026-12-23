// Package coordtest checks that a coord.Coordinator keeps its promises.
package coordtest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 678, time.UTC)

// Tx returns a valid transaction that writes the given resource.
func Tx(id, resource string) registry.Tx {
	return registry.Tx{
		ID: id, Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "bot"}, PRRef: "o/r#1",
		BaseSHA: "b", HeadSHA: "h", Lineage: "l", BaseSerial: 3, PlanDigest: "d", Engine: "opentofu 1.13.11",
		Claims: []footprint.Claim{
			{Key: footprint.Addr(resource), Mode: footprint.Write, Changed: []string{"tags"}, Reason: "diff"},
			{Key: footprint.AddrAttr("t.shared", "id"), Mode: footprint.Read},
		},
	}
}

// Reserve reserves tx through c and returns the outcome.
func Reserve(ctx context.Context, c coord.Coordinator, tx registry.Tx, now time.Time) (registry.Outcome, error) {
	var d registry.Decision
	_, err := coord.Update(ctx, c, func(reg registry.Registry) (next registry.Registry, err error) {
		next, d, err = registry.Reserve(reg, tx, false, now, registry.DefaultOptions())
		return next, err
	})
	return d.Outcome, err
}

// Run tests an implementation. newStore creates an empty store and returns a
// function that opens it; each call stands for a separate process.
func Run(t *testing.T, newStore func(t *testing.T) (open func() coord.Coordinator)) {
	ctx := context.Background()
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	reserve := func(t *testing.T, c coord.Coordinator, tx registry.Tx) {
		t.Helper()
		out, err := Reserve(ctx, c, tx, t0)
		check(t, err)
		if out != registry.Granted {
			t.Fatalf("Reserve(%s) = %s", tx.ID, out)
		}
	}

	t.Run("new store is empty", func(t *testing.T) {
		reg, _, err := newStore(t)().Load(ctx)
		check(t, err)
		if !reflect.DeepEqual(reg, registry.New()) {
			t.Errorf("got %+v", reg)
		}
	})

	t.Run("round trip", func(t *testing.T) {
		open := newStore(t)
		a, b := open(), open()
		reg, v, err := a.Load(ctx)
		check(t, err)
		want, d, err := registry.Reserve(reg, Tx("A", "t.a"), false, t0, registry.DefaultOptions())
		check(t, err)
		if d.Outcome != registry.Granted {
			t.Fatal(d)
		}
		check(t, a.Swap(ctx, v, want))
		got, _, err := b.Load(ctx)
		check(t, err)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got  %+v\nwant %+v", got, want)
		}
	})

	t.Run("stale swap is refused", func(t *testing.T) {
		open := newStore(t)
		a, b := open(), open()
		reg, v, err := a.Load(ctx)
		check(t, err)
		reserve(t, b, Tx("B", "t.b"))
		reg.Seq = 99
		if err := a.Swap(ctx, v, reg); !errors.Is(err, coord.ErrConflict) {
			t.Fatalf("err = %v, want ErrConflict", err)
		}
		got, _, err := a.Load(ctx)
		check(t, err)
		if _, ok := got.Find("B"); !ok || got.Seq == 99 {
			t.Errorf("refused swap changed the registry: %+v", got)
		}
	})

	t.Run("a version is good for one swap", func(t *testing.T) {
		c := newStore(t)()
		reg, v, err := c.Load(ctx)
		check(t, err)
		reg.Seq = 1
		check(t, c.Swap(ctx, v, reg))
		// Even storing the same value again must need a new version.
		if err := c.Swap(ctx, v, reg); !errors.Is(err, coord.ErrConflict) {
			t.Errorf("err = %v, want ErrConflict", err)
		}
	})

	t.Run("concurrent updates are not lost", func(t *testing.T) {
		const processes, updates = 6, 15
		open := newStore(t)
		var wg sync.WaitGroup
		for range processes {
			c := open()
			wg.Go(func() {
				for range updates {
					if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
						reg.Seq++
						return reg, nil
					}); err != nil {
						t.Error(err)
					}
				}
			})
		}
		wg.Wait()
		reg, _, err := open().Load(ctx)
		check(t, err)
		if reg.Seq != processes*updates {
			t.Errorf("seq = %d, want %d", reg.Seq, processes*updates)
		}
	})

	t.Run("one of many conflicting reservations wins", func(t *testing.T) {
		const processes = 8
		open := newStore(t)
		outcomes := make(chan registry.Outcome, processes)
		var wg sync.WaitGroup
		for i := range processes {
			c := open()
			wg.Go(func() {
				out, err := Reserve(ctx, c, Tx(fmt.Sprintf("T%d", i), "t.same"), t0)
				if err != nil {
					t.Error(err)
				}
				outcomes <- out
			})
		}
		wg.Wait()
		close(outcomes)
		count := map[registry.Outcome]int{}
		for o := range outcomes {
			count[o]++
		}
		if count[registry.Granted] != 1 || count[registry.Blocked] != processes-1 {
			t.Errorf("outcomes = %v", count)
		}
	})

	t.Run("failed change stores nothing", func(t *testing.T) {
		c := newStore(t)()
		boom := errors.New("boom")
		_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
			reg.Seq = 5
			return reg, boom
		})
		if !errors.Is(err, boom) {
			t.Errorf("err = %v", err)
		}
		reg, _, err := c.Load(ctx)
		check(t, err)
		if reg.Seq != 0 {
			t.Errorf("seq = %d", reg.Seq)
		}
	})

	t.Run("heartbeat", func(t *testing.T) {
		open := newStore(t)
		a, b := open(), open()
		reserve(t, a, Tx("A", "t.a"))
		_, v, err := b.Load(ctx)
		check(t, err)
		until := t0.Add(time.Hour)
		check(t, a.Heartbeat(ctx, "A", 1, until))
		reg, v2, err := b.Load(ctx)
		check(t, err)
		if tx, _ := reg.Find("A"); !tx.LeaseUntil.Equal(until) {
			t.Errorf("lease = %s, want %s", tx.LeaseUntil, until)
		}
		if v != v2 {
			t.Error("a heartbeat must not change the version")
		}
		// An older renewal that arrives late must not shorten the lease.
		check(t, a.Heartbeat(ctx, "A", 1, t0))
		reg, _, err = b.Load(ctx)
		check(t, err)
		if tx, _ := reg.Find("A"); !tx.LeaseUntil.Equal(until) {
			t.Errorf("lease = %s, want %s", tx.LeaseUntil, until)
		}
	})

	t.Run("heartbeat after losing the lease", func(t *testing.T) {
		c := newStore(t)()
		reserve(t, c, Tx("A", "t.a"))
		if err := c.Heartbeat(ctx, "A", 2, t0); !errors.Is(err, coord.ErrStaleEpoch) {
			t.Errorf("wrong epoch: err = %v", err)
		}
		if err := c.Heartbeat(ctx, "missing", 1, t0); !errors.Is(err, coord.ErrStaleEpoch) {
			t.Errorf("unknown transaction: err = %v", err)
		}
		_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
			return registry.Expire(reg, t0.Add(24*time.Hour)), nil
		})
		check(t, err)
		if err := c.Heartbeat(ctx, "A", 1, t0.Add(48*time.Hour)); !errors.Is(err, coord.ErrStaleEpoch) {
			t.Errorf("released transaction: err = %v", err)
		}
	})

	t.Run("digest key", func(t *testing.T) {
		const processes = 6
		open := newStore(t)
		keys := make([][]byte, processes)
		var wg sync.WaitGroup
		for i := range processes {
			c := open()
			wg.Go(func() {
				var err error
				if keys[i], err = c.DigestKey(ctx); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		for _, k := range keys {
			if len(k) != 32 || !reflect.DeepEqual(k, keys[0]) {
				t.Fatalf("keys differ or are short: %x", keys)
			}
		}
		if other, err := newStore(t)().DigestKey(ctx); err != nil || reflect.DeepEqual(other, keys[0]) {
			t.Errorf("another store has the same key (%v)", err)
		}
	})

	t.Run("journal", func(t *testing.T) {
		open := newStore(t)
		a, b := open(), open()
		reserve(t, a, Tx("A", "t.a"))
		reserve(t, a, Tx("B", "t.b"))
		want := []coord.Event{
			{At: t0, Type: "apply_start", Address: "t.a", Action: "create"},
			{At: t0.Add(time.Second), Type: "apply_complete", Address: "t.a", Action: "create", IDKey: "id", IDValue: "i-1"},
		}
		check(t, a.AppendEvent(ctx, "A", want[0]))
		check(t, a.AppendEvent(ctx, "B", coord.Event{At: t0, Type: "apply_start", Address: "t.b"}))
		check(t, a.AppendEvent(ctx, "A", want[1]))
		got, err := b.Events(ctx, "A")
		check(t, err)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got  %+v\nwant %+v", got, want)
		}
		if err := a.AppendEvent(ctx, "missing", want[0]); err == nil {
			t.Error("an event of an unknown transaction was accepted")
		}
	})
}
