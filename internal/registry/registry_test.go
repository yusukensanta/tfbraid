package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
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

// after returns tx as a retry that was planned after the attempt of its
// transaction that reg shows.
func after(reg Registry, tx Tx) Tx {
	old, _ := reg.Find(tx.ID)
	tx.Continues = old.Epoch
	return tx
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
	retry.Inputs, retry.Continues = []string{"terraform.tfvars"}, mustFind(t, reg, "A").Epoch
	reg, _ = reserve(t, reg, retry, late, Granted)
	if tx := mustFind(t, reg, "A"); !slices.Equal(tx.Inputs, retry.Inputs) {
		t.Errorf("inputs after a retry = %q, want %q", tx.Inputs, retry.Inputs)
	}
}

// Retrying a partial apply must never release what the first attempt changed.
func TestRetryKeepsTheFirstFootprint(t *testing.T) {
	reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
	reg = advance(t, reg, "A", t0, Applying, Partial)
	reg, _ = reserve(t, reg, after(reg, newTx("A", reg.Seq, write("b"))), t0, Granted)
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

// Who waits for what a transaction holds is no reason for that one to wait: it
// would wait for itself.
func TestHolderOvertakesWhoWaitsForIt(t *testing.T) {
	late := t0.Add(2*opt.OvertakeTime + time.Minute)
	// P has failed half way and holds a. W1 waits for that, W2 behind W1 for
	// b, and W3 waits for something else, that X holds.
	waiting := func(t *testing.T) Registry {
		reg, _ := reserve(t, New(), newTx("P", 0, write("a")), t0, Granted)
		reg = advance(t, reg, "P", t0, Applying, Partial)
		reg, _ = reserve(t, reg, newTx("X", reg.Seq, write("x")), t0, Granted)
		reg = advance(t, reg, "X", t0, Applying, Partial)
		for now := t0; !now.After(late); now = now.Add(time.Minute) {
			reg, _ = reserve(t, reg, newTx("W1", reg.Seq, write("a", "b")), now, Blocked)
			reg, _ = reserve(t, reg, newTx("W3", reg.Seq, write("x", "y")), now.Add(time.Second), Blocked)
			if now.Sub(t0) >= opt.OvertakeTime { // from now on W1 may not be overtaken
				reg, _ = reserve(t, reg, newTx("W2", reg.Seq, write("b", "c")), now.Add(2*time.Second), Blocked)
			}
		}
		slices.Reverse(reg.Tickets) // the order is that of their time
		return reg
	}
	late = late.Add(3 * time.Second)
	for _, tt := range []struct {
		name   string
		writes []string
		want   Outcome
		by     string
	}{
		{"what it holds", []string{"a"}, Granted, ""},
		{"also what the one that waits for it wants", []string{"a", "b"}, Granted, ""},
		{"also what one behind that wants", []string{"a", "c"}, Granted, ""},
		{"what one wants that does not wait for it", []string{"a", "y"}, Blocked, "W3"},
		{"what another holds", []string{"a", "x"}, Blocked, "X"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reg := waiting(t)
			_, d := reserve(t, reg, after(reg, newTx("P", reg.Seq, write(tt.writes...))), late, tt.want)
			if tt.by != "" && d.Blockers[0].TxID != tt.by {
				t.Errorf("%+v", d)
			}
		})
	}
	t.Run("one that holds nothing waits", func(t *testing.T) {
		reg := waiting(t)
		reserve(t, reg, newTx("N", reg.Seq, write("c")), late, Blocked)
	})
	t.Run("one that takes over what P holds", func(t *testing.T) {
		reg := waiting(t)
		p, _ := reg.Find("P")
		over := newTx("R", reg.Seq, write("c"))
		over.TakesOver = p.Claims
		reg.Txs = slices.DeleteFunc(slices.Clone(reg.Txs), func(x Tx) bool { return x.ID == "P" })
		reg, _ = reserve(t, reg, over, late, Granted)
		if r := status(t, reg, "R", Reserved); len(r.Claims) != 2 || r.TakesOver != nil {
			t.Errorf("%+v", r)
		}
	})
}

// Two retries want x, and W waits for both. That W stands before B in the
// queue is no reason to overtake B, which waits for x and not for A.
func TestRetryDoesNotOvertakeAnotherRetry(t *testing.T) {
	reg := New()
	for _, name := range []string{"a", "b", "x"} {
		reg, _ = reserve(t, reg, newTx("HAS-"+name, reg.Seq, write(name)), t0, Granted)
		reg = advance(t, reg, "HAS-"+name, t0, Applying, Partial)
	}
	now := t0
	for ; now.Sub(t0) <= 2*opt.OvertakeTime; now = now.Add(time.Minute) {
		reg, _ = reserve(t, reg, newTx("W", reg.Seq, write("a", "b")), now, Blocked)
		reg, _ = reserve(t, reg, after(reg, newTx("HAS-b", reg.Seq, write("x"))), now.Add(time.Second), Blocked)
	}
	reg = advance(t, reg, "HAS-x", now, Landed)
	if _, d := reserve(t, reg, after(reg, newTx("HAS-a", reg.Seq, write("x"))), now, Blocked); len(d.Blockers) != 1 || d.Blockers[0].TxID != "HAS-b" {
		t.Errorf("%+v", d)
	}
	reserve(t, reg, after(reg, newTx("HAS-b", reg.Seq, write("x"))), now, Granted)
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
	if kept := Prune(reg, t0.Add(opt.Retention), opt); len(kept.Txs) != 2 || kept.Floor != 0 {
		t.Errorf("forgotten before the retention is over: %+v", kept)
	} else if kept.Version != FormatVersion {
		t.Errorf("version %d of a registry that has everything, want %d", kept.Version, FormatVersion)
	}
	reg = Prune(reg, t0.Add(opt.Retention+time.Second), opt)
	if _, ok := reg.Find("A"); ok {
		t.Error("A was not forgotten")
	}
	// An older tfbraid must not take this registry for a complete one.
	if reg.Version != PrunedVersion || !Supported(reg.Version) || Supported(ModeVersion+1) || Supported(0) {
		t.Errorf("version %d, want %d", reg.Version, PrunedVersion)
	}
	// A landing that recorded no commit leaves none behind.
	if reg.ForgottenBase != (Landing{}) {
		t.Errorf("forgotten base %+v of a landing without a commit", reg.ForgottenBase)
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

// A backlog goes away over several calls, those that ended first at first, and
// Floor rises only as far as what is gone.
func TestPruneIsBounded(t *testing.T) {
	const ended = 2*maxPrune + 7
	reg := New()
	reg, _ = reserve(t, reg, newTx("HOLDS", 0, write("h")), t0, Granted)
	reg = advance(t, reg, "HOLDS", t0, Applying, Applied, Committed)
	for i := range ended {
		// Each one begins before the one before it ends, and every third gives up.
		id := fmt.Sprintf("T%d", i)
		reg, _ = reserve(t, reg, newTx(id, reg.Seq, write(id)), t0, Granted)
		if i > 0 {
			before := fmt.Sprintf("T%d", i-1)
			if i%3 == 0 {
				reg = advance(t, reg, before, t0, Aborted)
			} else {
				reg = advance(t, reg, before, t0, Applying, Partial, Landed)
			}
		}
	}
	reg = advance(t, reg, fmt.Sprintf("T%d", ended-1), t0, Aborted)
	now, none := t0.Add(time.Hour), Options{}
	for _, left := range []int{ended - maxPrune, ended - 2*maxPrune, 0, 0} {
		before := reg
		reg = Prune(reg, now, none)
		if len(reg.Txs) != left+1 {
			t.Fatalf("%d transactions, want %d and the one that holds", len(reg.Txs), left)
		}
		status(t, reg, "HOLDS", Committed)
		for _, tx := range before.Txs {
			if _, kept := reg.Find(tx.ID); !tx.Status.Holds() && kept != (tx.ReleasedSeq > reg.Floor) {
				t.Errorf("%s released at %d, the floor is %d, kept %t", tx.ID, tx.ReleasedSeq, reg.Floor, kept)
			}
		}
	}
	if reg.Floor != reg.Seq {
		t.Errorf("floor = %d, want that of the last release, %d", reg.Floor, reg.Seq)
	}
	// Retention is by when a transaction ended. A clock that was behind can
	// give a later one the older time, and then it goes first.
	skewed := New()
	for i, at := range []time.Time{t0.Add(time.Hour), t0} {
		id := fmt.Sprintf("S%d", i)
		skewed, _ = reserve(t, skewed, newTx(id, skewed.Seq, write(id)), at, Granted)
		skewed = advance(t, skewed, id, at, Aborted)
	}
	skewed = Prune(skewed, t0.Add(time.Minute), none)
	if s0, ok := skewed.Find("S0"); !ok || len(skewed.Txs) != 1 || skewed.Floor <= s0.ReleasedSeq {
		t.Errorf("%+v", skewed)
	}
	reserve(t, skewed, newTx("B", skewed.Floor-1, write("b")), t0, Stale)
}

// Reserve takes a transaction of every kind and of every kind of actor that
// the lists have, and of no other: it checks against the lists and has no
// list of its own. The words of the lists are those that the log and the
// schemas allow (DESIGN.md 13.3, "The lists of words").
func TestReserveGoesByTheLists(t *testing.T) {
	if len(Kinds) == 0 || len(ActorKinds) == 0 {
		t.Fatal("a list is empty")
	}
	for _, kind := range append(slices.Clone(Kinds), "other") {
		for _, actor := range append(slices.Clone(ActorKinds), "other") {
			tx := newTx("A", 0, write("a"))
			tx.Kind, tx.Actor.Kind = kind, actor
			_, d, err := Reserve(New(), tx, true, t0, opt)
			if listed := kind != "other" && actor != "other"; listed != (err == nil && d.Outcome == Granted) {
				t.Errorf("a %s of a %s: %+v, %v", kind, actor, d, err)
			}
		}
	}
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
				// Most retries were planned after the attempt that they
				// continue. Some were planned before it, or after an older one.
				existing, exists := reg.Find(id)
				if exists && rng.IntN(4) != 0 {
					tx.Continues = existing.Epoch - int64(rng.IntN(8)/7)
				}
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
					if exists && tx.Continues != existing.Epoch {
						t.Fatalf("seed %d: a retry of %s at epoch %d was granted to a plan that continues epoch %d", seed, id, existing.Epoch, tx.Continues)
					}
					if got.Continues != 0 {
						t.Fatalf("seed %d: what the plan of %s continues was stored", seed, id)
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
				if to == Landed && rng.IntN(2) == 0 {
					n, err = Land(reg, id, tx.Epoch, fmt.Sprintf("commit-%d-%s", reg.Seq, id), now, opt)
				}
				if err != nil {
					continue
				}
				next = n
			case op == 8:
				next = Expire(reg, now.Add(time.Duration(rng.IntN(10))*time.Minute))
			default:
				next = Prune(reg, now, Options{Retention: 30 * time.Minute})
			}
			if after, _ := json.Marshal(input); string(after) != string(before) {
				t.Fatalf("seed %d: the input was modified", seed)
			}
			if next.Seq < reg.Seq || next.Floor < reg.Floor || next.ForgottenBase.ReleasedSeq < reg.ForgottenBase.ReleasedSeq {
				t.Fatalf("seed %d: the log went backwards", seed)
			}
			if next.Version < reg.Version || !Supported(next.Version) {
				t.Fatalf("seed %d: version %d after %d", seed, next.Version, reg.Version)
			}
			if next.ForgottenBase.ReleasedSeq > next.Floor {
				t.Fatalf("seed %d: a landing at %d is forgotten, and the floor is %d", seed, next.ForgottenBase.ReleasedSeq, next.Floor)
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

// Two registries go through the same random history, and one of them forgets.
// What it still accepts, the one with the whole memory accepts, too: what was
// forgotten can make a snapshot stale that is not, and never the reverse.
func TestForgettingAcceptsNothingMore(t *testing.T) {
	const runs, steps = 100, 300
	names := []string{"a", "b", "c", "d", "e", "f"}
	forgotten, stale, tooOld, granted, keptCommits := 0, 0, 0, 0, 0
	for seed := range uint64(runs) {
		rng := rand.New(rand.NewPCG(seed, 1))
		whole, reg, now := New(), New(), t0
		for step := range steps {
			now = now.Add(time.Duration(rng.IntN(90)) * time.Second)
			if op := rng.IntN(10); op < 5 || len(reg.Txs) == 0 {
				var claims []footprint.Claim
				for range 1 + rng.IntN(2) {
					claims = append(claims, footprint.Claim{
						Key:  footprint.Addr("t." + names[rng.IntN(len(names))]),
						Mode: []footprint.Mode{footprint.Read, footprint.Write}[rng.IntN(2)],
					})
				}
				tx := newTx(fmt.Sprintf("T%d", step), max(0, reg.Seq-int64(rng.IntN(12))), claims)
				nextWhole, want, err := Reserve(whole, tx, false, now, opt)
				if err != nil {
					t.Fatal(err)
				}
				next, got, err := Reserve(reg, tx, false, now, opt)
				if err != nil {
					t.Fatal(err)
				}
				switch {
				case got.Outcome == want.Outcome:
				case got.Outcome == Stale && want.Outcome == Granted && tx.SnapshotSeq < reg.Floor:
					tooOld++
					continue // refused for its age alone: neither registry has it
				default:
					t.Fatalf("seed %d: %s with what was forgotten, %s without", seed, got.Outcome, want.Outcome)
				}
				switch got.Outcome {
				case Stale:
					stale++
				case Granted:
					granted++
				}
				whole, reg = nextWhole, next
			} else if op < 9 {
				tx := reg.Txs[rng.IntN(len(reg.Txs))]
				if len(transitions[tx.Status]) == 0 {
					continue
				}
				to := transitions[tx.Status][rng.IntN(len(transitions[tx.Status]))]
				// Two landings of three record a commit.
				move := func(reg Registry) (Registry, error) { return Advance(reg, tx.ID, tx.Epoch, to, now, opt) }
				if to == Landed && rng.IntN(3) != 0 {
					move = func(reg Registry) (Registry, error) {
						return Land(reg, tx.ID, tx.Epoch, fmt.Sprintf("commit-%d", step), now, opt)
					}
				}
				next, err := move(reg)
				if err != nil {
					continue
				}
				if whole, err = move(whole); err != nil {
					t.Fatal(err)
				}
				reg = next
			} else {
				next := Prune(reg, now, Options{Retention: time.Duration(rng.IntN(20)) * time.Minute})
				forgotten += len(reg.Txs) - len(next.Txs)
				reg = next
			}
			// All that is gone had ended, at or before the floor, and all
			// that ended after the floor is there.
			if reg.Seq != whole.Seq {
				t.Fatalf("seed %d: the positions differ", seed)
			}
			// The last landing that is gone and had a commit, by the registry
			// that has them all.
			var last Landing
			for _, tx := range whole.Txs {
				kept, ok := reg.Find(tx.ID)
				if !ok && (tx.Status.Holds() || tx.ReleasedSeq > reg.Floor) {
					t.Fatalf("seed %d: %s is %s, released at %d, and gone with the floor at %d", seed, tx.ID, tx.Status, tx.ReleasedSeq, reg.Floor)
				}
				if ok && kept.LandedSHA != tx.LandedSHA {
					t.Fatalf("seed %d: %s landed with %q, and the registry that forgets has %q", seed, tx.ID, tx.LandedSHA, kept.LandedSHA)
				}
				if !ok && tx.LandedSHA != "" && tx.ReleasedSeq > last.ReleasedSeq {
					last = landingOf(tx)
				}
			}
			// The commit of that one is kept, so a base commit that is older
			// than what was forgotten is still told from a fresh one. And the
			// version says that commits are recorded, from the first on.
			if reg.ForgottenBase != last {
				t.Fatalf("seed %d: the forgotten base is %+v, and the last landing with a commit that is gone is %+v", seed, reg.ForgottenBase, last)
			}
			if last.SHA != "" {
				keptCommits++
			}
			recorded := slices.ContainsFunc(whole.Txs, func(tx Tx) bool { return tx.LandedSHA != "" })
			if (reg.Version == LandedVersion) != recorded || (whole.Version == LandedVersion) != recorded {
				t.Fatalf("seed %d: versions %d and %d, a commit is recorded: %t", seed, reg.Version, whole.Version, recorded)
			}
			// Every recorded commit is still checked, by itself or by a later one.
			for _, l := range whole.Landings(whole.Seq) {
				if !slices.Contains(reg.Landings(reg.Seq), l) && l.ReleasedSeq > reg.ForgottenBase.ReleasedSeq {
					t.Fatalf("seed %d: the landing %+v is checked by nothing", seed, l)
				}
			}
		}
	}
	t.Logf("%d forgotten, %d granted, %d stale, %d too old to tell", forgotten, granted, stale, tooOld)
	if forgotten == 0 || granted == 0 || stale == 0 || tooOld == 0 || keptCommits == 0 {
		t.Error("the test did not reach every outcome")
	}
}

// A landing records the commit of the base branch that has the change. The
// first one that does raises the version of the format, which older versions
// of tfbraid refuse: they would write the registry without the commits.
func TestLandRecordsTheCommit(t *testing.T) {
	// What v0.2.0 and v0.2.1 accept.
	older := func(version int) bool { return version == FormatVersion || version == PrunedVersion }
	keys := func(reg Registry) string {
		doc, err := json.Marshal(reg)
		if err != nil {
			t.Fatal(err)
		}
		return string(doc)
	}
	reg := New()
	for _, id := range []string{"A", "B", "C"} {
		reg, _ = reserve(t, reg, newTx(id, reg.Seq, write(id)), t0, Granted)
		reg = advance(t, reg, id, t0, Applying, Applied, Committed)
	}
	// Without a commit a landing is what it was, and so is the format: an
	// older version reads and writes this registry and loses nothing.
	a := mustFind(t, reg, "A")
	reg, err := Land(reg, "A", a.Epoch, "", t0, opt)
	if err != nil {
		t.Fatal(err)
	}
	if got := status(t, reg, "A", Landed); got.LandedSHA != "" || got.ReleasedSeq != reg.Seq {
		t.Errorf("%+v", got)
	}
	if doc := keys(reg); reg.Version != FormatVersion || !older(reg.Version) || strings.Contains(doc, "landed_sha") || strings.Contains(doc, "forgotten_base") {
		t.Errorf("version %d: %s", reg.Version, doc)
	}
	if got := reg.Landings(reg.Seq); len(got) != 0 {
		t.Errorf("landings without a commit: %+v", got)
	}

	before := reg
	b := mustFind(t, reg, "B")
	if reg, err = Land(reg, "B", b.Epoch, "c0ffee", t0, opt); err != nil {
		t.Fatal(err)
	}
	landed := status(t, reg, "B", Landed)
	if landed.LandedSHA != "c0ffee" || reg.Version != LandedVersion || !Supported(reg.Version) || older(reg.Version) {
		t.Errorf("version %d, %+v", reg.Version, landed)
	}
	if doc := keys(reg); !strings.Contains(doc, `"version":3`) || !strings.Contains(doc, `"landed_sha":"c0ffee"`) {
		t.Error(doc)
	}
	if b, _ := before.Find("B"); b.Status != Committed || before.Version != FormatVersion {
		t.Errorf("the input was modified: %+v", before)
	}
	want := []Landing{{TxID: "B", SHA: "c0ffee", ReleasedSeq: landed.ReleasedSeq}}
	if got := reg.Landings(reg.Seq); !slices.Equal(got, want) {
		t.Errorf("landings %+v, want %+v", got, want)
	}
	// A snapshot from before the release: the landing is concurrent with it.
	if got := reg.Landings(landed.ReleasedSeq - 1); len(got) != 0 {
		t.Errorf("landings before the release: %+v", got)
	}
	// The version stays, whatever follows.
	reg = advance(t, reg, "C", t0, Landed)
	if reg.Version != LandedVersion {
		t.Errorf("version %d after a landing without a commit", reg.Version)
	}
	// Only who holds the transaction lands it, and only once.
	if _, err := Land(reg, "B", b.Epoch, "other", t0, opt); !errors.Is(err, ErrTransition) {
		t.Errorf("landing twice: %v", err)
	}
	if _, err := Land(before, "B", b.Epoch+1, "c0ffee", t0, opt); !errors.Is(err, ErrStaleEpoch) {
		t.Errorf("landing at another epoch: %v", err)
	}
}

// What Prune takes out leaves its commit behind: the one of the landing that
// released last among all that are gone.
func TestPruneKeepsTheLastCommit(t *testing.T) {
	reg, none := New(), Options{}
	land := func(id, commit string, at time.Time) Tx {
		t.Helper()
		reg, _ = reserve(t, reg, newTx(id, reg.Seq, write(id)), at, Granted)
		reg = advance(t, reg, id, at, Applying, Applied, Committed)
		var err error
		if reg, err = Land(reg, id, 1, commit, at, opt); err != nil {
			t.Fatal(err)
		}
		return mustFind(t, reg, id)
	}
	land("A", "commit-a", t0)
	// B ended on a machine whose clock was ahead: it is forgotten later.
	late := land("B", "commit-b", t0.Add(2*time.Hour))
	last := land("C", "commit-c", t0)
	land("D", "", t0) // released after all, with no commit
	kept := land("E", "commit-e", t0.Add(3*time.Hour))

	reg = Prune(reg, t0.Add(time.Hour), none)
	if len(reg.Txs) != 2 || reg.ForgottenBase != landingOf(last) || reg.Version != LandedVersion {
		t.Fatalf("version %d, forgotten base %+v, want that of C: %+v", reg.Version, reg.ForgottenBase, reg.Txs)
	}
	// The commits to check, in the order of the releases: that of B, that of
	// C, which stands for A as well, and that of E.
	want := []Landing{landingOf(late), landingOf(last), landingOf(kept)}
	if got := reg.Landings(reg.Seq); !slices.Equal(got, want) {
		t.Errorf("landings %+v, want %+v", got, want)
	}
	// B goes now. It released before C, and C stays the last.
	reg = Prune(reg, t0.Add(2*time.Hour+time.Minute), none)
	if len(reg.Txs) != 1 || reg.ForgottenBase != landingOf(last) {
		t.Fatalf("forgotten base %+v, want that of C still: %+v", reg.ForgottenBase, reg.Txs)
	}
	reg = Prune(reg, t0.Add(4*time.Hour), none)
	if len(reg.Txs) != 0 || reg.ForgottenBase != landingOf(kept) || reg.Floor != kept.ReleasedSeq {
		t.Fatalf("forgotten base %+v, want that of E", reg.ForgottenBase)
	}
	if got := reg.Landings(reg.Seq); !slices.Equal(got, []Landing{landingOf(kept)}) {
		t.Errorf("landings %+v", got)
	}
	// It survives the trip through a coordinator.
	doc, err := json.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	var back Registry
	if err := json.Unmarshal(doc, &back); err != nil || back.ForgottenBase != reg.ForgottenBase || back.Version != LandedVersion {
		t.Errorf("%s: %+v, %v", doc, back, err)
	}
}

// A retry reserves under the ID of a PARTIAL transaction. Its plan must have
// been made after the attempt that left the transaction PARTIAL: an apply that
// waited while another apply of the same pull request failed part way has a
// plan from before what that one wrote, and nothing else would make it stale,
// because a transaction is never in its own way.
func TestRetryMustBePlannedAfterTheAttempt(t *testing.T) {
	reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
	reg = advance(t, reg, "A", t0, Applying, Partial)

	// Planned before the attempt ended, so the plan continues nothing.
	before, _ := json.Marshal(reg)
	next, d, err := Reserve(reg, newTx("A", reg.Seq, write("a")), false, t0, opt)
	if err != nil || d.Outcome != Stale || len(d.Blockers) != 0 {
		t.Fatalf("a plan from before the attempt: %+v, %v", d, err)
	}
	if after, _ := json.Marshal(next); string(after) != string(before) {
		t.Errorf("a refused retry changed the registry:\n%s\n%s", before, after)
	}
	// Queued, it keeps its place while it plans again, as any stale plan does.
	if next, _ := reserve(t, reg, newTx("A", reg.Seq, write("a")), t0, Stale); len(next.Tickets) != 1 {
		t.Errorf("tickets: %+v", next.Tickets)
	}

	// Planned after it.
	reg, _ = reserve(t, reg, after(reg, newTx("A", reg.Seq, write("a"))), t0, Granted)
	if tx := mustFind(t, reg, "A"); tx.Epoch != 2 || tx.Continues != 0 {
		t.Fatalf("%+v", tx)
	}
	// The second attempt fails, too. A plan that was made after the first
	// attempt is from before what the second wrote.
	reg = advance(t, reg, "A", t0, Applying, Partial)
	old := newTx("A", reg.Seq, write("a"))
	old.Continues = 1
	reserve(t, reg, old, t0, Stale)
	reserve(t, reg, after(reg, newTx("A", reg.Seq, write("a"))), t0, Granted)

	// Something in the way is said first: a new plan could not start anyway.
	reg, _ = reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
	reg = advance(t, reg, "A", t0, Applying, Partial)
	reg, _ = reserve(t, reg, newTx("B", reg.Seq, write("b")), t0, Granted)
	reserve(t, reg, newTx("A", reg.Seq, write("a", "b")), t0, Blocked)

	// A first reservation continues nothing, whatever it says.
	first := newTx("C", reg.Seq, write("c"))
	first.Continues = 7
	if reg, _ = reserve(t, reg, first, t0, Granted); mustFind(t, reg, "C").Continues != 0 {
		t.Error("what a plan continues was stored")
	}
}

// The record of a landing can be put right, and all records can be removed:
// the two ways out of a recorded commit that the base branch will not have.
func TestCorrectAndForgetTheRecordedCommit(t *testing.T) {
	reg := New()
	for _, id := range []string{"A", "B", "HOLDS"} {
		reg, _ = reserve(t, reg, newTx(id, reg.Seq, write(id)), t0, Granted)
		reg = advance(t, reg, id, t0, Applying, Applied, Committed)
	}
	var err error
	if reg, err = Land(reg, "A", 1, "wrong", t0, opt); err != nil {
		t.Fatal(err)
	}
	reg = advance(t, reg, "B", t0, Landed) // without a commit
	unchanged := func(when string, before, after Registry) {
		t.Helper()
		a, _ := json.Marshal(before)
		b, _ := json.Marshal(after)
		if string(a) != string(b) {
			t.Errorf("%s: the registry changed\n%s\n%s", when, a, b)
		}
	}
	input, _ := json.Marshal(reg)

	// Only the commit changes: the transaction released where it did, and
	// ended when it did, so it is forgotten when it would have been.
	next, err := LandedAt(reg, "A", 1, "right")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := reg.Find("A")
	want.LandedSHA = "right"
	if got := mustFind(t, next, "A"); fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if next.Seq != reg.Seq || next.Version != LandedVersion || len(next.Txs) != len(reg.Txs) {
		t.Errorf("%+v", next)
	}
	// A landing without a record gets one, and the format says so.
	bare := New()
	bare, _ = reserve(t, bare, newTx("X", 0, write("x")), t0, Granted)
	bare = advance(t, bare, "X", t0, Applying, Applied, Committed, Landed)
	if got, err := LandedAt(bare, "X", 1, "c1"); err != nil || mustFind(t, got, "X").LandedSHA != "c1" || got.Version != LandedVersion || bare.Version != FormatVersion {
		t.Errorf("%+v, %v", got, err)
	}
	// Refused: no commit, an unknown transaction, another epoch, and one that
	// has not landed. Nothing changes then.
	for name, try := range map[string]func() (Registry, error){
		"no commit":     func() (Registry, error) { return LandedAt(reg, "A", 1, "") },
		"unknown":       func() (Registry, error) { return LandedAt(reg, "Z", 1, "c") },
		"another epoch": func() (Registry, error) { return LandedAt(reg, "A", 2, "c") },
		"not landed":    func() (Registry, error) { return LandedAt(reg, "HOLDS", 1, "c") },
	} {
		got, err := try()
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
		unchanged(name, reg, got)
	}
	if _, err := LandedAt(reg, "A", 2, "c"); !errors.Is(err, ErrStaleEpoch) {
		t.Errorf("another epoch: %v", err)
	}
	if _, err := LandedAt(reg, "HOLDS", 1, "c"); !errors.Is(err, ErrTransition) {
		t.Errorf("not landed: %v", err)
	}

	// Forgetting the base takes out every commit, with the one that stands
	// for what Prune took out, and says what it took. Nothing else changes.
	next, _ = reserve(t, next, newTx("C", next.Seq, write("c")), t0, Granted)
	next = advance(t, next, "C", t0, Applying, Applied, Committed)
	if next, err = Land(next, "C", 1, "third", t0.Add(time.Hour), opt); err != nil {
		t.Fatal(err)
	}
	pruned := Prune(next, t0.Add(time.Minute), Options{})
	if pruned.ForgottenBase.SHA != "right" || len(pruned.Txs) != 2 {
		t.Fatalf("%+v", pruned)
	}
	before, _ := json.Marshal(pruned)
	cleared, gone := ForgetBase(pruned)
	if len(gone) != 2 || gone[0].TxID != "A" || gone[0].SHA != "right" || gone[1].TxID != "C" || gone[1].SHA != "third" {
		t.Errorf("removed %+v", gone)
	}
	if got := cleared.Landings(cleared.Seq); len(got) != 0 || cleared.ForgottenBase != (Landing{}) {
		t.Errorf("left: %+v, %+v", got, cleared.ForgottenBase)
	}
	expect := pruned
	expect.ForgottenBase, expect.Txs = Landing{}, slices.Clone(pruned.Txs)
	for i := range expect.Txs {
		expect.Txs[i].LandedSHA = ""
	}
	unchanged("but for the commits", expect, cleared)
	if cleared.Version != LandedVersion || cleared.Floor != pruned.Floor {
		t.Errorf("version %d, floor %d", cleared.Version, cleared.Floor)
	}
	// Again, and on a registry without any record: nothing, and the same value.
	again, gone := ForgetBase(cleared)
	if len(gone) != 0 {
		t.Errorf("removed again: %+v", gone)
	}
	unchanged("a second time", cleared, again)
	if _, gone := ForgetBase(New()); len(gone) != 0 {
		t.Errorf("removed from an empty registry: %+v", gone)
	}
	// None of this changed its input.
	if after, _ := json.Marshal(pruned); string(after) != string(before) {
		t.Error("ForgetBase modified its input")
	}
	if after, _ := json.Marshal(reg); string(after) != string(input) {
		t.Error("LandedAt modified its input")
	}
	// After it the next landing records again, and that is checked.
	cleared, _ = reserve(t, cleared, newTx("D", cleared.Seq, write("d")), t0, Granted)
	cleared = advance(t, cleared, "D", t0, Applying, Applied, Committed)
	if cleared, err = Land(cleared, "D", 1, "fourth", t0, opt); err != nil {
		t.Fatal(err)
	}
	if got := cleared.Landings(cleared.Seq); len(got) != 1 || got[0].SHA != "fourth" {
		t.Errorf("landings %+v", got)
	}
}

// Only a PARTIAL transaction reserves again. One that is QUARANTINED does
// not: its apply was cut off, nobody knows what it changed, and a second
// attempt would plan that again. That is so for one that the registry has as
// QUARANTINED and for one whose lease ran out, which this reservation
// quarantines. The same holds for every other status; the registry is as
// the reservation saw it, with the claims and the epoch of the transaction,
// and no ticket.
func TestOnlyAPartialTransactionReservesAgain(t *testing.T) {
	late := t0.Add(opt.Lease + time.Second)
	for _, tt := range []struct {
		name  string
		steps []Status
		at    time.Time
		is    Status // as the reservation sees it
	}{
		{"reserved", nil, t0, Reserved},
		{"applying", []Status{Applying}, t0, Applying},
		{"applied", []Status{Applying, Applied}, t0, Applied},
		{"committed", []Status{Applying, Applied, Committed}, t0, Committed},
		{"quarantined", []Status{Applying, Applied, Quarantined}, t0, Quarantined},
		{"quarantined long ago", []Status{Applying, Applied, Quarantined}, late, Quarantined},
		{"applying, and the lease has run out", []Status{Applying}, late, Quarantined},
		{"applied, and the lease has run out", []Status{Applying, Applied}, late, Quarantined},
		{"reserved, and the lease has run out", nil, late, Aborted},
		{"landed", []Status{Applying, Applied, Committed, Landed}, t0, Landed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
			for _, to := range tt.steps {
				if to == Landed {
					var err error
					if reg, err = Land(reg, "A", 1, "", t0, opt); err != nil {
						t.Fatal(err)
					}
					continue
				}
				reg = advance(t, reg, "A", t0, to)
			}
			status(t, Expire(reg, tt.at), "A", tt.is)
			for _, queue := range []bool{false, true} {
				got, d, err := Reserve(reg, after(reg, newTx("A", reg.Seq, write("a", "b"))), queue, tt.at, opt)
				if !errors.Is(err, ErrTransition) || d.Outcome != "" || !strings.Contains(err.Error(), "reserve A in "+string(tt.is)) {
					t.Fatalf("queue %t: Reserve = %+v, %v, want ErrTransition for %s", queue, d, err, tt.is)
				}
				before, _ := json.Marshal(Expire(reg, tt.at))
				if now, _ := json.Marshal(got); string(now) != string(before) {
					t.Errorf("queue %t: the registry changed:\n%s\nwas\n%s", queue, now, before)
				}
			}
		})
	}
	// The one that may: PARTIAL, and it keeps what it held.
	reg, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted)
	reg = advance(t, reg, "A", t0, Applying, Partial)
	reg, _ = reserve(t, reg, after(reg, newTx("A", reg.Seq, write("b"))), late, Granted)
	if tx := status(t, reg, "A", Reserved); tx.Epoch != 2 || len(tx.Claims) != 2 {
		t.Errorf("the retry: %+v", tx)
	}
	// And a QUARANTINED one holds: another transaction is blocked by it, at
	// any time.
	cut := advance(t, func() Registry { r, _ := reserve(t, New(), newTx("A", 0, write("a")), t0, Granted); return r }(), "A", t0, Applying, Applied, Quarantined)
	_, d := reserve(t, cut, newTx("B", cut.Seq, write("a")), late.Add(24*time.Hour), Blocked)
	if len(d.Blockers) != 1 || d.Blockers[0].TxID != "A" || d.Blockers[0].Status != Quarantined {
		t.Errorf("%+v", d)
	}
}

// Waiting never ends a QUARANTINED transaction: only recover does. So a
// transaction that such a one is in the way of gets no place in the queue,
// alone or beside one that moves by itself, and loses the place that it took
// while the other still ran. Nothing else of the registry changes, and what
// is blocked by transactions that move is queued as before.
func TestNoPlaceInTheQueueBehindAQuarantinedTransaction(t *testing.T) {
	late := t0.Add(opt.Lease + opt.TicketTTL/4)
	// CUT began to apply and fell silent; LIVE failed half way and holds b.
	held := func(t *testing.T) Registry {
		reg, _ := reserve(t, New(), newTx("CUT", 0, write("a")), t0, Granted)
		reg = advance(t, reg, "CUT", t0, Applying)
		reg, _ = reserve(t, reg, newTx("LIVE", reg.Seq, write("b")), t0, Granted)
		return advance(t, reg, "LIVE", t0, Applying, Partial)
	}
	for _, tt := range []struct {
		name    string
		writes  []string
		at      time.Time
		recover bool
		by      []string
	}{
		{"only a quarantined one", []string{"a", "c"}, late, true, []string{"CUT"}},
		{"a quarantined one and one that moves", []string{"a", "b"}, late, true, []string{"CUT", "LIVE"}},
		{"only one that moves", []string{"b"}, late, false, []string{"LIVE"}},
		{"one that still has its lease", []string{"a"}, t0, false, []string{"CUT"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reg := held(t)
			next, d := reserve(t, reg, newTx("W", reg.Seq, write(tt.writes...)), tt.at, Blocked)
			var by []string
			for _, b := range d.Blockers {
				by = append(by, b.TxID)
			}
			if d.NeedsRecover() != tt.recover || !slices.Equal(by, tt.by) {
				t.Errorf("NeedsRecover = %v by %v, want %v by %v", d.NeedsRecover(), by, tt.recover, tt.by)
			}
			if queued := len(next.Tickets) == 1; queued == tt.recover {
				t.Errorf("tickets = %+v, want one only where waiting helps", next.Tickets)
			}
			if _, ok := next.Find("W"); ok {
				t.Error("a refused transaction is in the registry")
			}
		})
	}
	t.Run("the place that it had is given up", func(t *testing.T) {
		reg := held(t)
		reg, d := reserve(t, reg, newTx("W", reg.Seq, write("a")), t0, Blocked)
		if d.NeedsRecover() || len(reg.Tickets) != 1 {
			t.Fatalf("%+v, tickets %+v", d, reg.Tickets)
		}
		// Another one waits beside it, for what moves: it keeps its place.
		// Both keep asking, as a place in the queue needs it.
		for now := t0; now.Before(late); now = now.Add(opt.TicketTTL / 2) {
			reg, _ = reserve(t, reg, newTx("V", reg.Seq, write("b")), now, Blocked)
			if now.Before(t0.Add(opt.Lease)) {
				reg, _ = reserve(t, reg, newTx("W", reg.Seq, write("a")), now, Blocked)
			}
		}
		if len(reg.Tickets) != 2 {
			t.Fatalf("tickets = %+v, want those of W and V", reg.Tickets)
		}
		reg, d = reserve(t, reg, newTx("W", reg.Seq, write("a")), late, Blocked)
		if !d.NeedsRecover() || d.Blockers[0].Status != Quarantined {
			t.Fatalf("%+v", d)
		}
		if len(reg.Tickets) != 1 || reg.Tickets[0].TxID != "V" {
			t.Errorf("tickets = %+v, want that of V only", reg.Tickets)
		}
		status(t, reg, "CUT", Quarantined)
	})
	t.Run("without a queue nothing is taken away", func(t *testing.T) {
		reg := held(t)
		for now := t0; now.Before(late); now = now.Add(opt.TicketTTL / 2) {
			if now.Before(t0.Add(opt.Lease)) {
				reg, _ = reserve(t, reg, newTx("W", reg.Seq, write("a")), now, Blocked)
			}
		}
		next, d, err := Reserve(reg, newTx("W", reg.Seq, write("a")), false, late, opt)
		if err != nil || d.Outcome != Blocked || !d.NeedsRecover() || len(next.Tickets) != 1 {
			t.Errorf("%+v, %v, tickets %+v", d, err, next.Tickets)
		}
	})
	// A place in the queue is no QUARANTINED transaction, whatever it waits for.
	if (Decision{Outcome: Blocked, Blockers: []Blocker{{TxID: "T"}, {TxID: "C", Status: Committed}}}).NeedsRecover() {
		t.Error("a ticket and a COMMITTED transaction need no recover")
	}
}
