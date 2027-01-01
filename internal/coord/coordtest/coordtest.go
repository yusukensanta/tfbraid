// Package coordtest checks that a coord.Coordinator keeps its promises.
package coordtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
		Inputs: []string{"build/out", "terraform.tfvars"},
		Claims: []footprint.Claim{
			{Key: footprint.Addr(resource), Mode: footprint.Write, Changed: []string{"tags"}, Reason: "diff"},
			{Key: footprint.AddrAttr("t.shared", "id"), Mode: footprint.Read},
		},
	}
}

// Attempt returns a valid attempt that ended at the given time. n tells apart
// those of one millisecond.
func Attempt(ended time.Time, n int) coord.Attempt {
	return coord.Attempt{
		ID: fmt.Sprintf("%s%016d", coord.IDTime(ended), n), TxID: fmt.Sprintf("%s%016d", coord.IDTime(ended.Add(-time.Minute)), n),
		Kind: "change", ActorKind: "agent", BeganAt: ended.Add(-time.Minute), EndedAt: ended, Outcome: coord.AttemptCommitted,
		Queued: 3 * time.Second, Replans: 1, Planning: 20*time.Second + 1, Applying: 5 * time.Second, Claims: 7, Writes: 2,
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

	t.Run("what is no ID of a transaction", func(t *testing.T) {
		c := newStore(t)()
		defer c.Close()
		for _, id := range []string{"no ID", "../A", "A/B", "A\n", ""} {
			if _, err := c.Transaction(ctx, id); !errors.Is(err, registry.ErrNotFound) {
				t.Errorf("%q: %v", id, err)
			}
			journal, err := c.Journal(ctx, id)
			check(t, err)
			writes, err := c.Writes(ctx, id)
			check(t, err)
			if len(journal)+len(writes) != 0 {
				t.Errorf("%q: %v, %v", id, journal, writes)
			}
			if c.AppendEvent(ctx, id, coord.Event{At: t0, Type: "x"}) == nil || c.RecordWrites(ctx, id, 1, nil) == nil || c.Heartbeat(ctx, id, 1, t0) == nil {
				t.Errorf("%q: something was recorded for it", id)
			}
			reg, v, err := c.Load(ctx)
			check(t, err)
			if id == "" {
				continue // no transaction can be made of it
			}
			reg, _, err = registry.Reserve(reg, Tx(id, "t.x"), false, t0, registry.DefaultOptions())
			check(t, err)
			if err := c.Swap(ctx, v, reg); err == nil || errors.Is(err, coord.ErrConflict) {
				t.Errorf("%q: stored in the registry: %v", id, err)
			}
			if reg, _, err := c.Load(ctx); err != nil || len(reg.Txs) != 0 {
				t.Errorf("%q: %+v, %v", id, reg, err)
			}
		}
	})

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

	t.Run("a switch of the mode is stored whole or not at all", func(t *testing.T) {
		open := newStore(t)
		a, b := open(), open()
		toStrict := func(reg registry.Registry) (registry.Registry, error) {
			return registry.SwitchMode(reg, registry.ModeChange{
				To: registry.Strict, At: t0, Actor: registry.Actor{Kind: "system", Name: "s"},
				Drift: &registry.DriftCount{From: t0, To: t0, Landed: 100, Drifted: 1, Causes: []string{"A"}},
			})
		}
		reg, v, err := a.Load(ctx)
		check(t, err)
		reserve(t, b, Tx("B", "t.b"))
		late, err := toStrict(reg)
		check(t, err)
		if err := a.Swap(ctx, v, late); !errors.Is(err, coord.ErrConflict) {
			t.Fatalf("err = %v, want ErrConflict", err)
		}
		got, _, err := b.Load(ctx)
		check(t, err)
		if mode, err := got.Mode(); err != nil || mode != registry.Aggressive || got.Version != registry.FormatVersion {
			t.Errorf("after a lost swap: %q, %v, format %d", mode, err, got.Version)
		}
		want, err := coord.Update(ctx, a, toStrict)
		check(t, err)
		reserve(t, a, Tx("C", "t.c")) // and the next swap keeps it
		got, _, err = b.Load(ctx)
		check(t, err)
		if !reflect.DeepEqual(got.ModeChanges, want.ModeChanges) || len(got.ModeChanges) != 1 || got.Version != registry.ModeVersion {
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

	// A footprint grows during an apply (registry.Extend): of two that claim one
	// object at once, one gets it, and the store and its history keep the claim.
	t.Run("one of many claims of an apply wins", func(t *testing.T) {
		open := newStore(t)
		const n = 6
		first := open()
		defer first.Close()
		for i := range n {
			id := fmt.Sprintf("T%d", i)
			reserve(t, first, Tx(id, fmt.Sprintf("t.r%d", i)))
			_, err := coord.Update(ctx, first, func(reg registry.Registry) (registry.Registry, error) {
				return registry.Advance(reg, id, 1, registry.Applying, t0, registry.DefaultOptions())
			})
			check(t, err)
		}
		claim := footprint.Claim{Key: footprint.Real("aws", "aws_iam_role", "app"), Mode: footprint.Write, Reason: "r"}
		var granted atomic.Int32
		var wg sync.WaitGroup
		for i := range n {
			c := open()
			defer c.Close()
			wg.Add(1)
			go func() {
				defer wg.Done()
				var blockers []registry.Blocker
				_, err := coord.Update(ctx, c, func(reg registry.Registry) (next registry.Registry, err error) {
					next, blockers, err = registry.Extend(reg, fmt.Sprintf("T%d", i), 1, []footprint.Claim{claim}, false, t0)
					return next, err
				})
				if err != nil {
					t.Error(err)
				} else if len(blockers) == 0 {
					granted.Add(1)
				}
			}()
		}
		wg.Wait()
		if granted.Load() != 1 {
			t.Fatalf("%d got the object", granted.Load())
		}
		reg, _, err := first.Load(ctx)
		check(t, err)
		holders := 0
		for _, tx := range reg.Txs {
			if slices.ContainsFunc(tx.Claims, func(c footprint.Claim) bool { return c.Key == claim.Key }) {
				holders++
				stored, err := first.Transaction(ctx, tx.ID)
				check(t, err)
				if !slices.ContainsFunc(stored.Claims, func(c footprint.Claim) bool { return c.Key == claim.Key && c.Mode == claim.Mode }) {
					t.Errorf("the history of %s lacks the claim: %+v", tx.ID, stored.Claims)
				}
			}
		}
		if holders != 1 {
			t.Errorf("%d hold it", holders)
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
		// The events of an action of the engine, between the two that the
		// journal has about itself: they have no address and no action, and
		// name the attempt in the columns of the ID (DESIGN.md 13.3). Recover
		// goes by their order.
		want := []coord.Event{
			{At: t0, Type: "journal_begun", IDKey: "epoch", IDValue: "1"},
			{At: t0, Type: "apply_start", Address: "t.a", Action: "create"},
			{At: t0.Add(time.Second), Type: "apply_complete", Address: "t.a", Action: "create", IDKey: "id", IDValue: "i-1"},
			{At: t0.Add(time.Second), Type: "journal_complete", IDKey: "epoch", IDValue: "1"},
			{At: t0.Add(time.Minute), Type: "journal_begun", IDKey: "epoch", IDValue: "2"},
		}
		check(t, a.AppendEvent(ctx, "A", want[0]))
		check(t, a.AppendEvent(ctx, "A", want[1]))
		check(t, a.AppendEvent(ctx, "B", coord.Event{At: t0, Type: "apply_start", Address: "t.b"}))
		for _, e := range want[2:] {
			check(t, a.AppendEvent(ctx, "A", e))
		}
		got, err := b.Events(ctx, "A")
		check(t, err)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got  %+v\nwant %+v", got, want)
		}
		if err := a.AppendEvent(ctx, "missing", want[0]); err == nil {
			t.Error("an event of an unknown transaction was accepted")
		}
		// The same events with their numbers, which grow. Another journal
		// has numbers of its own, and one that is not there is empty.
		numbered, err := b.Journal(ctx, "A")
		check(t, err)
		if len(numbered) != len(want) {
			t.Fatalf("the journal has %d events, want %d: %+v", len(numbered), len(want), numbered)
		}
		for i, e := range numbered {
			if !reflect.DeepEqual(e.Event, want[i]) || e.N < 1 || i > 0 && e.N <= numbered[i-1].N {
				t.Errorf("event %d of the journal is %+v, after number %d", i, e, numbered[max(i, 1)-1].N)
			}
		}
		if other, err := b.Journal(ctx, "B"); err != nil || len(other) != 1 || other[0].N != numbered[0].N || other[0].Address != "t.b" {
			t.Errorf("the journal of B: %+v, %v", other, err)
		}
		for _, id := range []string{"missing", "A/events", "no such"} {
			if none, err := b.Journal(ctx, id); err != nil || len(none) != 0 {
				t.Errorf("the journal of %q: %+v, %v", id, none, err)
			}
			// Nothing was written under it either, whatever a person typed.
			if none, err := b.Writes(ctx, id); err != nil || len(none) != 0 {
				t.Errorf("the writes of %q: %+v, %v", id, none, err)
			}
		}
	})

	t.Run("writes", func(t *testing.T) {
		open := newStore(t)
		a, b := open(), open()
		reserve(t, a, Tx("A", "t.a"))
		reserve(t, a, Tx("B", "t.b"))
		digest := func(c string) string { return "hmac-sha256:" + strings.Repeat(c, 64) }
		planned := []coord.Write{
			{Address: "t.b", Action: "create", RollbackClass: "reversible"},
			{Address: `t.a["x"]`, Action: "update", BeforeDigest: digest("1"), ChangedPaths: []string{"tags", "name"}, RollbackClass: "reversible"},
			{Address: "t.c", Action: "delete", BeforeDigest: digest("2"), RollbackClass: "lossy"},
		}
		sorted := []coord.Write{planned[1], planned[0], planned[2]}
		stored := func(c coord.Coordinator, txID string, want []coord.Write) {
			t.Helper()
			got, err := c.Writes(ctx, txID)
			check(t, err)
			if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
				t.Errorf("writes of %s:\ngot  %+v\nwant %+v", txID, got, want)
			}
		}
		stored(a, "A", nil)
		check(t, a.RecordWrites(ctx, "A", 1, planned))
		stored(b, "A", sorted)
		// The same again, as after a lost answer, changes nothing.
		check(t, a.RecordWrites(ctx, "A", 1, planned))
		stored(b, "A", sorted)
		stored(b, "B", nil)

		// What cannot be recorded is refused as a whole, and nothing changes.
		refused := map[string]coord.Write{
			"no address":     {Action: "create", RollbackClass: "reversible"},
			"twice":          planned[0],
			"action":         {Address: "t.d", Action: "read", RollbackClass: "reversible"},
			"rollback class": {Address: "t.d", Action: "create", RollbackClass: "easy"},
			"outcome":        {Address: "t.d", Action: "create", RollbackClass: "reversible", Outcome: "done"},
			// Anything but a keyed digest could be a value, or let one be guessed.
			"a value as digest": {Address: "t.d", Action: "create", RollbackClass: "reversible", AfterDigest: "secret"},
			"an unkeyed digest": {Address: "t.d", Action: "create", RollbackClass: "reversible", BeforeDigest: "sha256:" + strings.Repeat("0", 64)},
		}
		for name, w := range refused {
			if err := b.RecordWrites(ctx, "A", 1, append(slices.Clone(planned), w)); err == nil {
				t.Errorf("%s: a write that is not valid was recorded", name)
			}
		}
		stored(a, "A", sorted)
		if err := a.RecordWrites(ctx, "missing", 1, planned); err == nil {
			t.Error("the writes of an unknown transaction were accepted")
		}
		if err := a.RecordWrites(ctx, "missing", 1, nil); err == nil {
			t.Error("an empty list for an unknown transaction was accepted")
		}
		stored(a, "missing", nil)

		// After the apply the holder stores the list again, with what happened.
		// It replaces the first one: a write that is not named is gone.
		done := []coord.Write{
			{Address: "t.b", Action: "create", AfterDigest: digest("3"), RollbackClass: "reversible", Outcome: "applied"},
			{Address: `t.a["x"]`, Action: "update", BeforeDigest: digest("1"), AfterDigest: digest("1"), ChangedPaths: []string{"tags", "name"}, RollbackClass: "reversible", Outcome: "failed"},
		}
		check(t, b.RecordWrites(ctx, "A", 1, done))
		stored(a, "A", []coord.Write{done[1], done[0]})
		for _, outcome := range []string{"not_started", "in_doubt"} {
			done[0].Outcome = outcome
			check(t, b.RecordWrites(ctx, "A", 1, done[:1]))
			stored(a, "A", done[:1])
		}
		check(t, a.RecordWrites(ctx, "B", 1, planned[2:]))
		check(t, a.RecordWrites(ctx, "A", 1, nil))
		stored(b, "A", nil)
		stored(b, "B", planned[2:])
	})

	t.Run("writes are bound to the epoch", func(t *testing.T) {
		open := newStore(t)
		lost, heir := open(), open()
		reserve(t, lost, Tx("A", "t.a"))
		digest := func(c string) string { return "hmac-sha256:" + strings.Repeat(c, 64) }
		planned := []coord.Write{{Address: "t.a", Action: "update", BeforeDigest: digest("1"), RollbackClass: "reversible"}}
		ended := []coord.Write{planned[0]}
		ended[0].AfterDigest, ended[0].Outcome = digest("2"), "applied"
		found := []coord.Write{planned[0]}
		found[0].AfterDigest, found[0].Outcome = digest("1"), "failed"
		stored := func(want []coord.Write) {
			t.Helper()
			for _, c := range []coord.Coordinator{lost, heir} {
				if got, err := c.Writes(ctx, "A"); err != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("writes:\ngot  %+v, %v\nwant %+v", got, err, want)
				}
			}
		}
		refused := func(c coord.Coordinator, epoch int64, writes []coord.Write) {
			t.Helper()
			if err := c.RecordWrites(ctx, "A", epoch, writes); !errors.Is(err, coord.ErrStaleEpoch) {
				t.Errorf("epoch %d: err = %v, want ErrStaleEpoch", epoch, err)
			}
		}
		update := func(change func(registry.Registry) (registry.Registry, error)) {
			t.Helper()
			_, err := coord.Update(ctx, heir, change)
			check(t, err)
		}
		epoch := func(want int64) {
			t.Helper()
			reg, _, err := heir.Load(ctx)
			check(t, err)
			if tx, _ := reg.Find("A"); tx.Epoch != want {
				t.Fatalf("epoch = %d, want %d", tx.Epoch, want)
			}
		}

		check(t, lost.RecordWrites(ctx, "A", 1, planned))
		// An epoch that the transaction has not reached is as wrong as one that
		// it has left.
		refused(lost, 2, ended)
		refused(lost, 0, ended)
		stored(planned)

		// The holder falls silent during the apply, and another process takes
		// the transaction over. Until that one records, what the first holder
		// recorded is what is known.
		later := t0.Add(24 * time.Hour)
		update(func(reg registry.Registry) (registry.Registry, error) {
			reg, err := registry.Advance(reg, "A", 1, registry.Applying, t0, registry.DefaultOptions())
			if err != nil {
				return reg, err
			}
			reg, _, err = registry.TakeOver(registry.Expire(reg, later), "A", later)
			return reg, err
		})
		epoch(2)
		stored(planned)
		// The first holder wakes up. It changes nothing, before the new holder
		// has recorded and after.
		refused(lost, 1, ended)
		refused(lost, 1, nil)
		stored(planned)
		check(t, heir.RecordWrites(ctx, "A", 2, found))
		stored(found)
		refused(lost, 1, ended)
		refused(lost, 1, nil)
		stored(found)
		// The same again, as after a lost answer, changes nothing.
		check(t, heir.RecordWrites(ctx, "A", 2, found))
		stored(found)

		// A retry holds the transaction at a new epoch. It finds the list as it
		// was left, and continues it.
		update(func(reg registry.Registry) (registry.Registry, error) {
			return registry.Advance(reg, "A", 2, registry.Partial, later, registry.DefaultOptions())
		})
		again := Tx("A", "t.a")
		again.Continues = 2 // planned after the attempt that the heir ended
		out, err := Reserve(ctx, lost, again, later)
		check(t, err)
		if out != registry.Granted {
			t.Fatalf("Reserve = %s", out)
		}
		epoch(3)
		stored(found)
		refused(heir, 2, ended)
		stored(found)
		check(t, lost.RecordWrites(ctx, "A", 3, planned))
		stored(planned)
		check(t, lost.RecordWrites(ctx, "A", 3, ended))
		stored(ended)
	})

	t.Run("verifications", func(t *testing.T) {
		open := newStore(t)
		a, b := open(), open()
		if got, err := a.Verifications(ctx); err != nil || len(got) != 0 {
			t.Fatalf("a new store has verifications: %+v, %v", got, err)
		}
		want := []coord.Verification{
			{Seq: 2, Serial: 7, CommitSHA: "c2", At: t0},
			{
				Seq: 5, Serial: 9, CommitSHA: "c5", Checked: 40, Drifted: 3, Repaired: 2, ConfigDifferences: 4, Skipped: 1,
				ByTransaction: 3, ByOutside: 2, ByUnknown: 1, Transactions: []string{"A", "B"}, At: t0.Add(time.Hour),
			},
			{Seq: 10, Serial: 9, CommitSHA: "c5", Checked: 41, At: t0.Add(2 * time.Hour)},
		}
		// Positions are ordered as numbers, in whatever order they arrive.
		for _, i := range []int{2, 0, 1} {
			check(t, a.RecordVerification(ctx, want[i]))
		}
		stored := func() {
			t.Helper()
			got, err := b.Verifications(ctx)
			check(t, err)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got  %+v\nwant %+v", got, want)
			}
		}
		stored()
		// The same again, as after a lost answer, is fine. Another one for a
		// position that has one is not: what was proven does not change.
		again := want[1]
		again.At = again.At.In(time.FixedZone("", 3600))
		check(t, b.RecordVerification(ctx, again))
		for name, change := range map[string]func(*coord.Verification){
			"another count":       func(v *coord.Verification) { v.Drifted = 0 },
			"another new count":   func(v *coord.Verification) { v.Skipped = 0 },
			"another cause":       func(v *coord.Verification) { v.ByOutside, v.ByUnknown = 1, 2 },
			"other transactions":  func(v *coord.Verification) { v.Transactions = []string{"A", "C"} },
			"a transaction fewer": func(v *coord.Verification) { v.Transactions = []string{"A"} },
			"another time":        func(v *coord.Verification) { v.At = v.At.Add(time.Second) },
			"the counts of before": func(v *coord.Verification) {
				*v = coord.Verification{Seq: 5, Serial: 9, CommitSHA: "c5", Drifted: 3, Repaired: 2, At: v.At}
			},
		} {
			other := want[1]
			change(&other)
			if err := b.RecordVerification(ctx, other); err == nil {
				t.Errorf("%s: a second verification of one position was accepted", name)
			}
		}
		for name, v := range map[string]coord.Verification{
			"no commit":                   {Seq: 11, Serial: 9, At: t0},
			"no time":                     {Seq: 11, Serial: 9, CommitSHA: "c"},
			"negative number":             {Seq: 11, Serial: 9, CommitSHA: "c", Drifted: -1, At: t0},
			"negative new number":         {Seq: 11, Serial: 9, CommitSHA: "c", ByUnknown: -1, At: t0},
			"a transaction without an ID": {Seq: 11, Serial: 9, CommitSHA: "c", ByTransaction: 2, Transactions: []string{"", "A"}, At: t0},
			"transactions out of order":   {Seq: 11, Serial: 9, CommitSHA: "c", ByTransaction: 2, Transactions: []string{"B", "A"}, At: t0},
			"a transaction twice":         {Seq: 11, Serial: 9, CommitSHA: "c", ByTransaction: 2, Transactions: []string{"A", "A"}, At: t0},
			"more transactions than differences": {
				Seq: 11, Serial: 9, CommitSHA: "c", ByTransaction: 1, Transactions: []string{"A", "B"}, At: t0,
			},
			"differences of no transaction": {Seq: 11, Serial: 9, CommitSHA: "c", ByTransaction: 1, At: t0},
		} {
			if err := a.RecordVerification(ctx, v); err == nil {
				t.Errorf("%s: a verification that is not valid was recorded", name)
			}
		}
		stored()
	})

	t.Run("attempts", func(t *testing.T) {
		open := newStore(t)
		a, b := open(), open()
		if got, err := a.Attempts(ctx, time.Time{}); err != nil || len(got) != 0 {
			t.Fatalf("a new store has attempts: %+v, %v", got, err)
		}
		day := 24 * time.Hour
		want := []coord.Attempt{Attempt(t0, 1), Attempt(t0, 2), Attempt(t0.Add(day), 1), Attempt(t0.Add(2*day), 1)}
		// Every value of the fields that have a few, and no wait and no apply.
		want[1].Kind, want[1].ActorKind, want[1].Outcome = "rollback", "human", coord.AttemptBlocked
		want[1].Queued, want[1].Replans, want[1].Planning, want[1].Applying, want[1].Claims, want[1].Writes = 0, 0, 0, 0, 0, 0
		want[2].Kind, want[2].ActorKind = "repair", "system"
		for i, outcome := range coord.Outcomes {
			extra := Attempt(t0.Add(3*day), i)
			extra.Outcome = outcome
			want = append(want, extra)
		}
		// In whatever order they arrive. Nothing has to be known of the
		// transaction: one that was refused never was in the registry.
		for i := range want {
			check(t, a.RecordAttempt(ctx, want[len(want)-1-i]))
		}
		stored := func(since time.Time, want []coord.Attempt) {
			t.Helper()
			got, err := b.Attempts(ctx, since)
			check(t, err)
			if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
				t.Errorf("since %s:\ngot  %+v\nwant %+v", since, got, want)
			}
		}
		stored(time.Time{}, want)
		stored(t0, want)
		stored(t0.Add(time.Millisecond), want[2:])
		stored(t0.Add(day), want[2:])
		stored(t0.Add(day).In(time.FixedZone("", -7*3600)), want[2:])
		stored(t0.Add(10*day), nil)

		// The same again, as after a lost answer, is fine. Another one with the
		// same ID is not.
		again := want[0]
		again.BeganAt, again.EndedAt = again.BeganAt.In(time.FixedZone("", 3600)), again.EndedAt.In(time.FixedZone("", 3600))
		check(t, b.RecordAttempt(ctx, again))
		again.Outcome = coord.AttemptError
		if err := b.RecordAttempt(ctx, again); err == nil {
			t.Error("a second attempt with one ID was accepted")
		}
		for name, change := range map[string]func(*coord.Attempt){
			"no ID":                     func(a *coord.Attempt) { a.ID = "" },
			"a name as ID":              func(a *coord.Attempt) { a.ID = "aws_instance.web" },
			"the ID of another time":    func(a *coord.Attempt) { a.EndedAt = a.EndedAt.Add(time.Second) },
			"an address as transaction": func(a *coord.Attempt) { a.TxID = "aws_instance.web" },
			"a pull request as kind":    func(a *coord.Attempt) { a.Kind = "o/r#1" },
			"a named actor":             func(a *coord.Attempt) { a.ActorKind = "agent:claude" },
			"outcome":                   func(a *coord.Attempt) { a.Outcome = "fine" },
			"no beginning":              func(a *coord.Attempt) { a.BeganAt = time.Time{} },
			"an end before the start":   func(a *coord.Attempt) { a.BeganAt = a.EndedAt.Add(time.Second) },
			"a negative wait":           func(a *coord.Attempt) { a.Queued = -1 },
			"a negative count":          func(a *coord.Attempt) { a.Writes = -1 },
		} {
			a9 := Attempt(t0.Add(9*day), 1)
			change(&a9)
			if err := a.RecordAttempt(ctx, a9); err == nil {
				t.Errorf("%s: an attempt that is not valid was recorded", name)
			}
		}
		stored(time.Time{}, want)
		// No decision reads them.
		if reg, _, err := b.Load(ctx); err != nil || !reflect.DeepEqual(reg, registry.New()) {
			t.Errorf("attempts changed the registry: %+v, %v", reg, err)
		}
	})

	t.Run("transactions", func(t *testing.T) {
		open := newStore(t)
		a, b := open(), open()
		if got, err := b.Transactions(ctx, time.Time{}); err != nil || len(got) != 0 {
			t.Fatalf("a new store has transactions: %+v, %v", got, err)
		}
		for _, id := range []string{"C", "A", "D", "B"} {
			reserve(t, a, Tx(id, "t."+id))
		}
		land := func(id string, at time.Time) {
			t.Helper()
			for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed, registry.Landed} {
				_, err := coord.Update(ctx, a, func(reg registry.Registry) (registry.Registry, error) {
					if to == registry.Landed {
						// With the commit of the base branch, as tfbraid land records it.
						return registry.Land(reg, id, 1, "commit-of-"+id, at, registry.DefaultOptions())
					}
					return registry.Advance(reg, id, 1, to, at, registry.DefaultOptions())
				})
				check(t, err)
			}
		}
		// Within one second, with and without a fraction: as texts, these times
		// have another order than as times.
		second := t0.Truncate(time.Second).Add(time.Hour)
		land("A", second)
		land("B", second.Add(500*time.Millisecond))
		land("C", second.Add(time.Hour))
		reg, _, err := a.Load(ctx)
		check(t, err)
		known := map[string]registry.Tx{}
		for _, tx := range reg.Txs {
			known[tx.ID] = coord.History(tx)
		}
		if len(known["A"].Claims) != 2 || known["A"].Inputs != nil || known["A"].PRRef == "" || known["B"].ReleasedSeq != 4 {
			t.Fatalf("%+v", known)
		}
		// The commit of a landing is in the registry, for every process, and
		// the history does not have it.
		if tx, _ := reg.Find("A"); tx.LandedSHA != "commit-of-A" || known["A"].LandedSHA != "" || reg.Version != registry.LandedVersion {
			t.Fatalf("version %d, landed with %q, in the history %q", reg.Version, tx.LandedSHA, known["A"].LandedSHA)
		}
		stored := func(since time.Time, ids ...string) {
			t.Helper()
			got, err := b.Transactions(ctx, since)
			check(t, err)
			var want []registry.Tx
			for _, id := range ids {
				want = append(want, known[id])
			}
			if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
				t.Errorf("since %s:\ngot  %+v\nwant %+v", since, got, want)
			}
		}
		// The same whether the registry still knows them or not.
		for range 2 {
			stored(time.Time{}, "A", "B", "C", "D")
			stored(t0, "A", "B", "C", "D")
			// By the last change, not by when they began: all four began before.
			stored(second, "A", "B", "C")
			stored(second.Add(time.Millisecond), "B", "C")
			stored(second.Add(501*time.Millisecond), "C")
			stored(second.Add(2 * time.Hour))
			// One by its ID, with its claims, whoever still has it.
			for id, want := range known {
				if got, err := b.Transaction(ctx, id); err != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("transaction %s:\ngot  %+v, %v\nwant %+v", id, got, err, want)
				}
			}
			for _, id := range []string{"E", "", "../tx/A", "A/record.json", "A B"} {
				if got, err := b.Transaction(ctx, id); !errors.Is(err, registry.ErrNotFound) {
					t.Errorf("transaction %q: %+v, %v, want ErrNotFound", id, got, err)
				}
			}
			_, err := coord.Update(ctx, a, func(reg registry.Registry) (registry.Registry, error) {
				return registry.Prune(reg, second.Add(time.Minute), registry.Options{}), nil
			})
			check(t, err)
			// What the registry forgot left its last commit there.
			if reg, _, err := a.Load(ctx); err != nil || len(reg.Txs) != 2 || reg.ForgottenBase.SHA != "commit-of-B" {
				t.Fatalf("not pruned: %+v, %+v, %v", reg.Txs, reg.ForgottenBase, err)
			}
		}
	})

	// A retry can be asked for by someone else, of another pull request. The
	// history has who asked last, as the registry does (DESIGN.md 13.6).
	t.Run("a retry by another actor", func(t *testing.T) {
		open := newStore(t)
		a, b := open(), open()
		reserve(t, a, Tx("A", "t.a"))
		advance := func(to registry.Status, epoch int64) {
			_, err := coord.Update(ctx, a, func(reg registry.Registry) (registry.Registry, error) {
				return registry.Advance(reg, "A", epoch, to, t0, registry.DefaultOptions())
			})
			check(t, err)
		}
		advance(registry.Applying, 1)
		advance(registry.Partial, 1)
		again := Tx("A", "t.a")
		again.Actor, again.PRRef, again.Continues = registry.Actor{Kind: "human", Name: "other"}, "o/r#2", 1
		reserve(t, a, again)
		advance(registry.Applying, 2)
		advance(registry.Applied, 2)
		advance(registry.Committed, 2)
		advance(registry.Landed, 2)
		got, err := b.Transaction(ctx, "A")
		check(t, err)
		if got.Actor != again.Actor || got.PRRef != again.PRRef {
			t.Errorf("while the registry has it: %+v of %q", got.Actor, got.PRRef)
		}
		_, err = coord.Update(ctx, a, func(reg registry.Registry) (registry.Registry, error) {
			return registry.Prune(reg, t0.Add(48*time.Hour), registry.DefaultOptions()), nil
		})
		check(t, err)
		got, err = b.Transaction(ctx, "A")
		check(t, err)
		if got.Actor != again.Actor || got.PRRef != again.PRRef {
			t.Errorf("after the registry forgot it: %+v of %q", got.Actor, got.PRRef)
		}
	})

	t.Run("the registry stays small", func(t *testing.T) {
		const txs, hold = 200, 3
		c := newStore(t)()
		opt := registry.DefaultOptions()
		now := t0
		size := func() int {
			t.Helper()
			reg, _, err := c.Load(ctx)
			check(t, err)
			body, err := json.Marshal(reg)
			check(t, err)
			return len(body)
		}
		id := func(i int) string { return fmt.Sprintf("T%04d", i) }
		largest := 0
		for i := range txs {
			// One each hour, as an apply does it: 24 of them are kept.
			now = now.Add(time.Hour)
			_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
				tx := Tx(id(i), "t."+id(i))
				tx.SnapshotSeq = reg.Seq
				next, d, err := registry.Reserve(reg, tx, false, now, opt)
				if err != nil || d.Outcome != registry.Granted {
					return reg, fmt.Errorf("Reserve(%s) = %s, %v", tx.ID, d.Outcome, err)
				}
				return registry.Prune(next, now, opt), nil
			})
			check(t, err)
			path := []registry.Status{registry.Applying, registry.Applied, registry.Committed, registry.Landed}
			if i < hold {
				path = path[:3] // these are never merged, and hold to the end
			}
			_, err = coord.Update(ctx, c, func(reg registry.Registry) (next registry.Registry, err error) {
				next = reg
				for _, to := range path {
					if next, err = registry.Advance(next, id(i), 1, to, now, opt); err != nil {
						return next, err
					}
				}
				return next, nil
			})
			check(t, err)
			largest = max(largest, size())
		}
		one, err := json.Marshal(Tx(id(0), "t."+id(0)))
		check(t, err)
		// Twice what a transaction is without what the registry adds to it.
		if limit := (24 + hold + 2) * 2 * len(one); largest > limit {
			t.Errorf("the registry had up to %d bytes, want at most %d", largest, limit)
		}
		reg, _, err := c.Load(ctx)
		check(t, err)
		for i := range hold {
			if tx, ok := reg.Find(id(i)); !ok || tx.Status != registry.Committed {
				t.Errorf("%s holds and was forgotten: %+v", id(i), tx)
			}
		}
		if n := len(reg.Txs); n > 24+hold+2 || n < 24 {
			t.Errorf("the registry has %d transactions", n)
		}
		// Nothing is lost.
		if all, err := c.Transactions(ctx, time.Time{}); err != nil || len(all) != txs || len(all[txs/2].Claims) != 2 {
			t.Errorf("the history has %d transactions, %v", len(all), err)
		}
	})
}
