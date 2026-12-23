package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

var (
	t0  = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	opt = DefaultOptions()
)

func write(names ...string) []footprint.Claim {
	var cs []footprint.Claim
	for _, n := range names {
		cs = append(cs, footprint.Claim{Key: footprint.Addr("t." + n), Mode: footprint.Write})
	}
	return cs
}

func newTx(id string, snapshot int64, claims []footprint.Claim) Tx {
	return Tx{ID: id, Kind: "change", Actor: Actor{Kind: "agent", Name: "a"}, SnapshotSeq: snapshot, Claims: claims}
}

func reserve(t *testing.T, reg Registry, tx Tx, now time.Time, want Outcome) (Registry, Decision) {
	t.Helper()
	next, d, err := Reserve(reg, tx, true, now, opt)
	if err != nil {
		t.Fatal(err)
	}
	if d.Outcome != want {
		t.Fatalf("Reserve(%s) = %+v, want %s", tx.ID, d, want)
	}
	return next, d
}

func advance(t *testing.T, reg Registry, id string, now time.Time, steps ...Status) Registry {
	t.Helper()
	for _, to := range steps {
		tx, _ := reg.Find(id)
		var err error
		if reg, err = Advance(reg, id, tx.Epoch, to, now, opt); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

func status(t *testing.T, reg Registry, id string, want Status) Tx {
	t.Helper()
	tx, ok := reg.Find(id)
	if !ok || tx.Status != want {
		t.Fatalf("%s is %q (found %v), want %s", id, tx.Status, ok, want)
	}
	return tx
}

func TestDisjointTransactionsRunTogether(t *testing.T) {
	reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
	reg, _ = reserve(t, reg, newTx("B", 0, write("b")), t0, Granted)
	reg = advance(t, reg, "A", t0, Applying)
	reg = advance(t, reg, "B", t0, Applying, Applied, Committed, Landed)
	status(t, reg, "A", Applying)
	status(t, reg, "B", Landed)
}

func TestConflictBlocksUntilLanded(t *testing.T) {
	reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
	for _, step := range []Status{Applying, Applied, Committed} {
		var d Decision
		reg, d = reserve(t, reg, newTx("B", reg.Seq, write("a", "b")), t0, Blocked)
		if len(d.Blockers) != 1 || d.Blockers[0].TxID != "A" || d.Blockers[0].Conflicts[0].Code != footprint.WriteWrite {
			t.Fatalf("blockers = %+v", d.Blockers)
		}
		reg = advance(t, reg, "A", t0, step)
	}
	before := reg.Seq
	reg = advance(t, reg, "A", t0, Landed)
	// B planned before A landed: its plan could undo A.
	reg, d := reserve(t, reg, newTx("B", before, write("a", "b")), t0, Stale)
	if len(d.Blockers) != 1 || d.Blockers[0].TxID != "A" {
		t.Fatalf("blockers = %+v", d.Blockers)
	}
	reg, _ = reserve(t, reg, newTx("B", reg.Seq, write("a", "b")), t0, Granted)
	if len(reg.Tickets) != 0 {
		t.Errorf("tickets = %+v, want none after the grant", reg.Tickets)
	}
}

func TestUnrelatedLandingDoesNotMakeAPlanStale(t *testing.T) {
	reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
	reg = advance(t, reg, "A", t0, Applying, Applied, Committed, Landed)
	reserve(t, reg, newTx("B", 0, write("b")), t0, Granted)
}

func TestAbortedTransactionDoesNotMakeAPlanStale(t *testing.T) {
	reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
	reg = advance(t, reg, "A", t0, Aborted)
	reserve(t, reg, newTx("B", 0, write("a")), t0, Granted)
}

func TestExpiry(t *testing.T) {
	late := t0.Add(opt.Lease + time.Second)
	tests := []struct {
		steps []Status
		want  Status
	}{
		{nil, Aborted},
		{[]Status{Applying}, Quarantined},
		{[]Status{Applying, Applied}, Quarantined},
		{[]Status{Applying, Partial}, Partial},
		{[]Status{Applying, Applied, Committed}, Committed},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.steps), func(t *testing.T) {
			reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
			reg = advance(t, reg, "A", t0, tt.steps...)
			status(t, Expire(reg, t0.Add(opt.Lease)), "A", mustFind(t, reg, "A").Status)
			status(t, Expire(reg, late), "A", tt.want)
		})
	}
}

func mustFind(t *testing.T, reg Registry, id string) Tx {
	t.Helper()
	tx, ok := reg.Find(id)
	if !ok {
		t.Fatalf("%s not found", id)
	}
	return tx
}

// A process that sleeps past its lease must not start applying.
func TestLateProcessCannotStart(t *testing.T) {
	reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
	late := t0.Add(opt.Lease + time.Second)
	reg, _ = reserve(t, reg, newTx("B", 0, write("a")), late, Granted)
	if _, err := Advance(reg, "A", 1, Applying, late, opt); !errors.Is(err, ErrTransition) {
		t.Errorf("err = %v, want ErrTransition", err)
	}
}

func TestTakeOver(t *testing.T) {
	reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
	reg = advance(t, reg, "A", t0, Applying)
	if _, _, err := TakeOver(reg, "A", t0); !errors.Is(err, ErrTransition) {
		t.Errorf("take over of a live transaction: err = %v", err)
	}
	late := t0.Add(opt.Lease + time.Second)
	reg, epoch, err := TakeOver(Expire(reg, late), "A", late)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Advance(reg, "A", 1, Committed, late, opt); !errors.Is(err, ErrStaleEpoch) {
		t.Errorf("old owner: err = %v, want ErrStaleEpoch", err)
	}
	if _, err := Advance(reg, "A", epoch, Committed, late, opt); err != nil {
		t.Errorf("new owner: %v", err)
	}
}

// A transaction keeps the paths of its inputs through every step, so that a
// retry and a take-over can plan with them. A retry says what it was planned
// with, which replaces them.
func TestInputsAreKept(t *testing.T) {
	first := newTx("A", 0, write("a"))
	first.Inputs = []string{"build", "terraform.tfvars"}
	reg, _ := reserve(t, New(), first, t0, Granted)
	reg = advance(t, reg, "A", t0, Applying)
	late := t0.Add(opt.Lease + time.Second)
	reg, epoch, err := TakeOver(Expire(reg, late), "A", late)
	if err != nil {
		t.Fatal(err)
	}
	reg, err = Advance(reg, "A", epoch, Partial, late, opt)
	if err != nil {
		t.Fatal(err)
	}
	if tx := mustFind(t, reg, "A"); !slices.Equal(tx.Inputs, first.Inputs) {
		t.Errorf("inputs after a take-over = %q, want %q", tx.Inputs, first.Inputs)
	}
	retry := newTx("A", reg.Seq, write("a"))
	retry.Inputs = []string{"terraform.tfvars"}
	reg, _ = reserve(t, reg, retry, late, Granted)
	if tx := mustFind(t, reg, "A"); !slices.Equal(tx.Inputs, retry.Inputs) {
		t.Errorf("inputs after a retry = %q, want %q", tx.Inputs, retry.Inputs)
	}
}

// Retrying a partial apply must never release what the first attempt changed.
func TestRetryKeepsTheFirstFootprint(t *testing.T) {
	reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
	reg = advance(t, reg, "A", t0, Applying, Partial)
	reg, _ = reserve(t, reg, newTx("A", reg.Seq, write("b")), t0, Granted)
	reg, _ = reserve(t, reg, newTx("B", reg.Seq, write("a")), t0, Blocked)

	if tx := mustFind(t, reg, "A"); tx.Epoch != 2 {
		t.Errorf("epoch = %d, want 2", tx.Epoch)
	}
	if _, err := Advance(reg, "A", 2, Aborted, t0, opt); !errors.Is(err, ErrTransition) {
		t.Errorf("abort of a retry: err = %v, want ErrTransition", err)
	}
	status(t, advance(t, reg, "A", t0, Partial), "A", Partial)

	late := t0.Add(opt.Lease + time.Second)
	reg, _ = reserve(t, reg, newTx("B", reg.Seq, write("a")), late, Blocked)
	status(t, reg, "A", Partial)
}

func TestFirstTryCannotBecomePartialWithoutApplying(t *testing.T) {
	reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
	if _, err := Advance(reg, "A", 1, Partial, t0, opt); !errors.Is(err, ErrTransition) {
		t.Errorf("err = %v, want ErrTransition", err)
	}
}

// A stream of small changes must not starve an exclusive one.
func TestWaitingTransactionIsNotStarved(t *testing.T) {
	big := newTx("BIG", 0, []footprint.Claim{{Key: footprint.All, Mode: footprint.Write}})
	reg, prev := New(), ""
	for i := range 100 {
		now := t0.Add(time.Duration(i) * time.Minute)
		id := fmt.Sprintf("S%03d", i)
		// The next small one starts before the previous one lands.
		next, d, err := Reserve(reg, newTx(id, reg.Seq, write(id)), true, now, opt)
		if err != nil {
			t.Fatal(err)
		}
		reg = next
		if prev != "" {
			reg = advance(t, reg, prev, now, Applying, Applied, Committed, Landed)
		}
		prev = ""
		if d.Outcome == Granted {
			prev = id
		}
		big.SnapshotSeq = reg.Seq
		if reg, d, err = Reserve(reg, big, true, now, opt); err != nil {
			t.Fatal(err)
		}
		if d.Outcome == Granted {
			if waited := now.Sub(t0); waited < opt.OvertakeTime || waited > opt.OvertakeTime+5*time.Minute {
				t.Errorf("granted after %s, want about %s", waited, opt.OvertakeTime)
			}
			return
		}
	}
	t.Fatal("the exclusive transaction never ran")
}

func TestSilentTicketLosesItsPlace(t *testing.T) {
	reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
	reg = advance(t, reg, "A", t0, Applying, Partial) // holds without a lease
	reg, _ = reserve(t, reg, newTx("B", 0, write("a", "b")), t0, Blocked)
	later := t0.Add(opt.OvertakeTime + time.Minute)
	reg, _ = reserve(t, reg, newTx("C", 0, write("b")), later, Granted)
	if len(reg.Tickets) != 0 {
		t.Errorf("tickets = %+v, want none", reg.Tickets)
	}
}

func TestPrune(t *testing.T) {
	reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
	reg = advance(t, reg, "A", t0, Applying, Applied, Committed, Landed)
	reg, _ = reserve(t, reg, newTx("H", reg.Seq, write("h")), t0, Granted)
	reg = Prune(reg, t0.Add(time.Hour))
	if _, ok := reg.Find("A"); ok {
		t.Error("A was not forgotten")
	}
	status(t, reg, "H", Reserved)
	// Whether A conflicted can no longer be told, so an old snapshot is refused
	// even for an unrelated footprint.
	_, d := reserve(t, reg, newTx("B", 0, write("b")), t0, Stale)
	if len(d.Blockers) != 0 {
		t.Errorf("blockers = %+v", d.Blockers)
	}
	reserve(t, reg, newTx("B", reg.Seq, write("b")), t0, Granted)
}

func TestReserveRejectsInvalidInput(t *testing.T) {
	valid := newTx("A", 0, write("a"))
	for name, change := range map[string]func(*Tx){
		"no ID":            func(tx *Tx) { tx.ID = "" },
		"no claims":        func(tx *Tx) { tx.Claims = nil },
		"bad claim":        func(tx *Tx) { tx.Claims = []footprint.Claim{{Key: "x", Mode: "w"}} },
		"bad kind":         func(tx *Tx) { tx.Kind = "" },
		"bad actor":        func(tx *Tx) { tx.Actor.Kind = "robot" },
		"future snapshot":  func(tx *Tx) { tx.SnapshotSeq = 1 },
		"already reserved": func(tx *Tx) { tx.ID = "HELD" },
	} {
		t.Run(name, func(t *testing.T) {
			reg, _ := reserve(t, New(), newTx("HELD", 0, write("h")), t0, Granted)
			tx := valid
			change(&tx)
			if _, d, err := Reserve(reg, tx, true, t0, opt); err == nil {
				t.Errorf("got %+v, want an error", d)
			}
		})
	}
	if _, err := Advance(New(), "missing", 1, Applying, t0, opt); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

// Random interleavings of everything a set of processes can do, including
// stalling and taking over. Checks guarantee G1 and the staleness rule against
// a history that the registry itself does not have.
func TestRandomInterleavings(t *testing.T) {
	const runs, steps = 100, 200
	names := []string{"a", "b", "c", "d", "e"}
	granted, stale, retried := 0, 0, 0
	for seed := range uint64(runs) {
		rng := rand.New(rand.NewPCG(seed, 0))
		reg, now := New(), t0
		landed := map[string]Tx{} // everything that ever landed
		dirty := map[string]bool{}
		var ids []string
		conflicts := func(a, b Tx) bool {
			fa, errA := footprint.New(a.Claims)
			fb, errB := footprint.New(b.Claims)
			if errA != nil || errB != nil {
				t.Fatal(errA, errB)
			}
			return len(footprint.Conflicts(fa, fb)) > 0
		}
		for range steps {
			now = now.Add(time.Duration(rng.IntN(90)) * time.Second)
			before, _ := json.Marshal(reg)
			input := reg
			var next Registry
			switch op := rng.IntN(10); {
			case op < 4: // reserve: a new transaction, or a retry of a known one
				id := fmt.Sprintf("T%d", len(ids))
				if len(ids) > 0 && rng.IntN(2) == 0 {
					id = ids[rng.IntN(len(ids))]
				} else {
					ids = append(ids, id)
				}
				var claims []footprint.Claim
				for range 1 + rng.IntN(2) {
					claims = append(claims, footprint.Claim{
						Key:  footprint.Addr("t." + names[rng.IntN(len(names))]),
						Mode: []footprint.Mode{footprint.Read, footprint.Write}[rng.IntN(2)],
					})
				}
				tx := newTx(id, max(0, reg.Seq-int64(rng.IntN(4))), claims)
				n, d, err := Reserve(reg, tx, rng.IntN(2) == 0, now, opt)
				if err != nil {
					if !errors.Is(err, ErrTransition) {
						t.Fatal(err)
					}
					continue
				}
				next = n
				switch d.Outcome {
				case Granted:
					granted++
					got := mustFind(t, next, id)
					if got.Dirty {
						retried++
					}
					for _, l := range landed {
						if l.ReleasedSeq > tx.SnapshotSeq && conflicts(got, l) {
							t.Fatalf("seed %d: %s granted on a snapshot older than %s", seed, id, l.ID)
						}
					}
				case Stale:
					stale++
				}
			case op < 8 && len(ids) > 0: // move a transaction along
				id := ids[rng.IntN(len(ids))]
				tx, ok := reg.Find(id)
				if !ok || len(transitions[tx.Status]) == 0 {
					continue
				}
				to := transitions[tx.Status][rng.IntN(len(transitions[tx.Status]))]
				n, err := Advance(reg, id, tx.Epoch, to, now, opt)
				if err != nil {
					continue
				}
				next = n
			case op == 8:
				next = Expire(reg, now.Add(time.Duration(rng.IntN(10))*time.Minute))
			default:
				next = Prune(reg, now.Add(-30*time.Minute))
			}
			if after, _ := json.Marshal(input); string(after) != string(before) {
				t.Fatalf("seed %d: the input was modified", seed)
			}
			if next.Seq < reg.Seq || next.Floor < reg.Floor {
				t.Fatalf("seed %d: the log went backwards", seed)
			}
			for i, a := range next.Txs {
				switch a.Status {
				case Partial, Applying:
					dirty[a.ID] = true
				case Landed:
					landed[a.ID] = a
					delete(dirty, a.ID) // the model may reuse the ID once it is pruned
				case Aborted:
					if dirty[a.ID] {
						t.Fatalf("seed %d: %s released although it may have changed something", seed, a.ID)
					}
				}
				for _, b := range next.Txs[:i] {
					if a.Status.Holds() && b.Status.Holds() && conflicts(a, b) {
						t.Fatalf("seed %d: %s and %s hold conflicting footprints", seed, a.ID, b.ID)
					}
				}
			}
			for _, old := range reg.Txs {
				if _, ok := next.Find(old.ID); !ok && old.Status.Holds() {
					t.Fatalf("seed %d: %s disappeared while holding", seed, old.ID)
				}
			}
			reg = next
		}
	}
	t.Logf("%d granted (%d retries), %d stale", granted, retried, stale)
	if granted == 0 || stale == 0 || retried == 0 {
		t.Error("the test did not reach every outcome")
	}
}
