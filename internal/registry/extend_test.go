package registry

import (
	"errors"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

func realClaim(id string, mode footprint.Mode) footprint.Claim {
	return footprint.Claim{Key: footprint.Real("aws", "aws_iam_role", id), Mode: mode}
}

// applying returns a registry with the transactions in APPLYING, and one that
// is RESERVED, each writing an address of its own name.
func applying(t *testing.T, ids ...string) Registry {
	t.Helper()
	reg := New()
	for _, id := range ids {
		reg, _ = reserve(t, reg, newTx(id, reg.Seq, write(id)), t0, Granted)
		reg = advance(t, reg, id, t0, Applying)
	}
	return reg
}

func TestExtendAddsAClaimThatNobodyHolds(t *testing.T) {
	reg := applying(t, "a", "b")
	claim := []footprint.Claim{realClaim("app", footprint.Write)}
	next, blockers, err := Extend(reg, "a", 1, claim, false, t0)
	if err != nil || len(blockers) != 0 || len(mustFind(t, next, "a").Claims) != 2 {
		t.Fatalf("%v %v %+v", err, blockers, next)
	}
	if len(mustFind(t, reg, "a").Claims) != 1 {
		t.Error("the registry that was given changed")
	}
	// What is added is held like what was reserved: another reservation and
	// another claim meet it.
	taken := newTx("c", next.Seq, []footprint.Claim{realClaim("app", footprint.Read)})
	if _, d := reserve(t, next, taken, t0, Blocked); len(d.Blockers) != 1 || d.Blockers[0].TxID != "a" {
		t.Errorf("a reservation: %+v", d)
	}
	same, blockers, err := Extend(next, "b", 1, claim, false, t0)
	if err != nil || len(blockers) != 1 || blockers[0].TxID != "a" || len(mustFind(t, same, "b").Claims) != 1 {
		t.Errorf("a second claim: %v %+v", err, blockers)
	}
	// Asked again, nothing is added twice, and nothing is to store.
	again, blockers, err := Extend(next, "a", 1, claim, false, t0)
	if err != nil || len(blockers) != 0 || len(mustFind(t, again, "a").Claims) != 2 {
		t.Errorf("twice: %v %+v %+v", err, blockers, again)
	}
	// Two that share an object both hold it, and a third that would write it
	// alone does not get it.
	shared, _, err := Extend(reg, "a", 1, []footprint.Claim{realClaim("p", footprint.Change)}, false, t0)
	if err != nil {
		t.Fatal(err)
	}
	shared, blockers, err = Extend(shared, "b", 1, []footprint.Claim{realClaim("p", footprint.Change)}, false, t0)
	if err != nil || len(blockers) != 0 || len(mustFind(t, shared, "b").Claims) != 2 {
		t.Errorf("shared: %v %+v", err, blockers)
	}
	if _, blockers, _ = Extend(shared, "b", 1, []footprint.Claim{realClaim("p", footprint.Write)}, false, t0); len(blockers) != 1 {
		t.Errorf("a write of what another shares: %+v", blockers)
	}
}

// Only the holder of a transaction that is APPLYING grows its footprint.
func TestExtendIsForTheHolderWhileItApplies(t *testing.T) {
	claim := []footprint.Claim{realClaim("app", footprint.Write)}
	reg := applying(t, "a")
	reg, _ = reserve(t, reg, newTx("r", reg.Seq, write("r")), t0, Granted)
	applied := advance(t, reg, "a", t0, Applied)
	for name, c := range map[string]struct {
		reg   Registry
		id    string
		epoch int64
		at    time.Time
		want  error
	}{
		"another epoch":     {reg, "a", 2, t0, ErrStaleEpoch},
		"reserved":          {reg, "r", 1, t0, ErrTransition},
		"applied":           {applied, "a", 1, t0, ErrTransition},
		"the lease ran out": {reg, "a", 1, t0.Add(opt.Lease + time.Second), ErrTransition},
		"no such one":       {reg, "x", 1, t0, ErrNotFound},
	} {
		next, blockers, err := Extend(c.reg, c.id, c.epoch, claim, false, c.at)
		if !errors.Is(err, c.want) || len(blockers) != 0 {
			t.Errorf("%s: %v %+v", name, err, blockers)
		}
		if tx, ok := next.Find(c.id); ok && len(tx.Claims) != 1 {
			t.Errorf("%s: the footprint grew", name)
		}
	}
}

// A claim stays with the transaction whatever becomes of it: a crash between
// the claim and the call leaves it held like any other, and a retry keeps it.
func TestAClaimOfAnApplyIsHeldLikeTheOthers(t *testing.T) {
	claim := []footprint.Claim{realClaim("app", footprint.Write)}
	reg, _, err := Extend(applying(t, "a"), "a", 1, claim, false, t0)
	if err != nil {
		t.Fatal(err)
	}
	held := func(reg Registry, when time.Time) {
		t.Helper()
		if blockers, err := Conflicting(reg, "other", claim, false); err != nil || len(blockers) != 1 {
			t.Errorf("%s: %v %+v", mustFind(t, reg, "a").Status, err, blockers)
		}
	}
	late := t0.Add(opt.Lease + time.Second)
	held(Expire(reg, late), late) // QUARANTINED
	partial := advance(t, reg, "a", t0, Partial)
	held(partial, t0)
	retried, _ := reserve(t, partial, after(partial, newTx("a", partial.Seq, write("b"))), t0, Granted)
	held(retried, t0)
	committed := advance(t, reg, "a", t0, Applied, Committed)
	held(committed, t0)
}

// What another transaction wrote and landed after the state was read is not
// claimed either: the plan of the claimer does not have it (Reserve calls such
// a plan stale). What it only read, and what landed before the read, is free.
func TestExtendRefusesWhatLandedSinceTheStateWasRead(t *testing.T) {
	claim := []footprint.Claim{realClaim("app", footprint.Write)}
	for _, mode := range []footprint.Mode{footprint.Write, footprint.Change, footprint.Read} {
		reg := applying(t, "early", "a")
		reg, _, err := Extend(reg, "a", 1, []footprint.Claim{realClaim("app", mode)}, false, t0)
		if err != nil {
			t.Fatal(err)
		}
		reg = advance(t, reg, "a", t0, Applied, Committed, Landed)
		next, blockers, err := Extend(reg, "early", 1, claim, false, t0)
		if err != nil {
			t.Fatal(err)
		}
		if want := mode != footprint.Read; (len(blockers) == 1) != want || (len(mustFind(t, next, "early").Claims) == 1) != want {
			t.Errorf("landed %s after the read: %+v", mode, blockers)
		}
		reg, _ = reserve(t, reg, newTx("late", reg.Seq, write("late")), t0, Granted)
		reg = advance(t, reg, "late", t0, Applying)
		if _, blockers, err := Extend(reg, "late", 1, claim, false, t0); err != nil || len(blockers) != 0 {
			t.Errorf("landed %s before the read: %v %+v", mode, err, blockers)
		}
	}
	// What the registry has forgotten cannot be looked at.
	reg := applying(t, "a")
	reg.Floor = mustFind(t, reg, "a").SnapshotSeq + 1
	if _, _, err := Extend(reg, "a", 1, claim, false, t0); !errors.Is(err, errForgotten) {
		t.Errorf("%v", err)
	}
}
