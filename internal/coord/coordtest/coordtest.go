// Package coordtest checks that a coord.Coordinator keeps its promises.
package coordtest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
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
		Inputs: []string{"build/out", "terraform.tfvars"},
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
		out, err := Reserve(ctx, lost, Tx("A", "t.a"), later)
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
}
