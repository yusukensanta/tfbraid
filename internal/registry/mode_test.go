package registry

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

const shared = footprint.Key("real:aws/aws_security_group/sg-1")

func adding(keys ...footprint.Key) []footprint.Claim {
	var cs []footprint.Claim
	for _, k := range keys {
		cs = append(cs, footprint.Claim{Key: k, Mode: footprint.Change})
	}
	return cs
}

func strictly(t *testing.T, reg Registry) Registry {
	t.Helper()
	reg, err := SwitchMode(reg, ModeChange{To: Strict, At: t0, Actor: Actor{Kind: "system", Name: "s"}, Drift: &DriftCount{Landed: 100, Drifted: 1}})
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func aggressively(t *testing.T, reg Registry) Registry {
	t.Helper()
	reg, err := SwitchMode(reg, ModeChange{To: Aggressive, At: t0, Actor: Actor{Kind: "human", Name: "h"}, Reason: "looked at it"})
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func modeOf(t *testing.T, reg Registry, id string, key footprint.Key) footprint.Mode {
	t.Helper()
	for _, c := range mustFind(t, reg, id).Claims {
		if c.Key == key {
			return c.Mode
		}
	}
	return ""
}

// It takes one side that is strict, whichever comes first, and it does not
// matter whether the coordinator or the file says so.
func TestStrictModeMakesSharedChangesExclusive(t *testing.T) {
	first, _ := reserve(t, New(), newTx("A", 0, adding(shared)), t0, Granted)
	reserve(t, first, newTx("B", 0, adding(shared)), t0, Granted)

	stored := strictly(t, first)
	reserve(t, stored, newTx("B", 0, adding(shared)), t0, Blocked)

	byFile := newTx("B", 0, adding(shared))
	byFile.Strict = true
	reserve(t, first, byFile, t0, Blocked)
	other, _ := reserve(t, New(), byFile, t0, Granted)
	if tx := mustFind(t, other, "B"); tx.Strict || modeOf(t, other, "B", shared) != footprint.Write {
		t.Errorf("reserved as %+v", tx)
	}
	reserve(t, other, newTx("A", 0, adding(shared)), t0, Blocked) // that one is aggressive

	// What was reserved in strict mode stays exclusive after a switch back.
	reg, _ := reserve(t, strictly(t, New()), newTx("A", 0, adding(shared)), t0, Granted)
	reserve(t, aggressively(t, reg), newTx("B", 0, adding(shared)), t0, Blocked)
	// And reads are what they were.
	read := []footprint.Claim{{Key: shared, Mode: footprint.Read}}
	reg, _ = reserve(t, strictly(t, New()), newTx("A", 0, read), t0, Granted)
	reserve(t, reg, newTx("B", 0, read), t0, Granted)
}

// Two transactions that hold one key together from before the switch, and both
// failed part way, must both be able to go on: each would wait for the other
// for ever if a retry asked for more than it holds. Nobody else gets in.
func TestRetryKeepsASharedChangeInStrictMode(t *testing.T) {
	const kind, fresh = footprint.Key("real:x/t/*"), footprint.Key("real:aws/aws_vpc/v-1")
	reg := New()
	for _, id := range []string{"A", "B"} {
		reg, _ = reserve(t, reg, newTx(id, 0, append(write(id), adding(shared, kind)...)), t0, Granted)
		reg = advance(t, reg, id, t0, Applying, Partial)
	}
	reg = strictly(t, reg)
	reserve(t, reg, newTx("C", 0, adding(shared)), t0, Blocked)
	reserve(t, reg, newTx("C", 0, adding(kind)), t0, Blocked)
	// The retry of A also adds to something that it does not hold yet.
	reg, _ = reserve(t, reg, after(reg, newTx("A", 0, append(write("A"), adding(shared, kind, fresh)...))), t0, Granted)
	reg, _ = reserve(t, reg, after(reg, newTx("B", 0, append(write("B"), adding(shared, kind)...))), t0, Granted)
	if a, b, f := modeOf(t, reg, "A", shared), modeOf(t, reg, "B", kind), modeOf(t, reg, "A", fresh); a != "c" || b != "c" || f != "w" {
		t.Errorf("held as %s and %s, and the new one as %s", a, b, f)
	}
	reserve(t, reg, newTx("C", 0, adding(shared)), t0, Blocked)
	// A second retry, too.
	reg = advance(t, reg, "A", t0, Applying, Partial)
	reserve(t, reg, after(reg, newTx("A", 0, append(write("A"), adding(shared, kind, fresh)...))), t0, Granted)

	// So it is for a rollback, which takes over what its transaction holds.
	without := reg
	without.Txs = slices.DeleteFunc(slices.Clone(reg.Txs), func(tx Tx) bool { return tx.ID == "B" })
	rb := newTx("RB", 0, append(write("B"), adding(shared, kind)...))
	reserve(t, without, rb, t0, Blocked)
	rb.TakesOver = mustFind(t, reg, "B").Claims
	next, _ := reserve(t, without, rb, t0, Granted)
	if tx := mustFind(t, next, "RB"); tx.TakesOver != nil || modeOf(t, next, "RB", shared) != "c" {
		t.Errorf("%+v", tx)
	}
}

func TestSwitchMode(t *testing.T) {
	reg := New()
	reg.Seq, reg.Version = 7, LandedVersion
	if mode, err := reg.Mode(); mode != Aggressive || err != nil || reg.CountFrom() != 0 {
		t.Errorf("a new registry: %q, %v", mode, err)
	}
	strict := strictly(t, reg)
	if mode, err := strict.Mode(); mode != Strict || err != nil || strict.Version != ModeVersion || strict.ModeChanges[0].Seq != 7 || strict.CountFrom() != 0 {
		t.Errorf("%q, %v, %+v", mode, err, strict)
	}
	if len(reg.ModeChanges) != 0 || reg.Version != LandedVersion {
		t.Error("the input was changed")
	}
	strict.Seq = 9
	back := aggressively(t, strict)
	if mode, err := back.Mode(); mode != Aggressive || err != nil || back.Version != ModeVersion || back.CountFrom() != 9 || back.ModeChanges[1].Reason != "looked at it" {
		t.Errorf("%q, %v, %+v", mode, err, back)
	}
	// Landing and forgetting do not lower the format or lose the record.
	if kept := Prune(back, t0, opt); kept.Version != ModeVersion || len(kept.ModeChanges) != 2 {
		t.Errorf("%+v", kept)
	}
	doc, err := json.Marshal(back)
	var read Registry
	if err != nil || json.Unmarshal(doc, &read) != nil || !reflect.DeepEqual(read.ModeChanges, back.ModeChanges) {
		t.Errorf("%s, %v", doc, err)
	}
	if doc, _ := json.Marshal(New()); strings.Contains(string(doc), "mode") {
		t.Errorf("a registry without a switch has a field for it: %s", doc)
	}

	human := Actor{Kind: "human", Name: "h"}
	for name, tt := range map[string]struct {
		reg    Registry
		change ModeChange
		want   string
	}{
		"aggressive at first":     {reg, ModeChange{To: Aggressive, Actor: human, Reason: "x"}, "aggressive already"},
		"strict twice":            {strict, ModeChange{To: Strict, Actor: human}, "strict already"},
		"another mode":            {reg, ModeChange{To: "careful", Actor: human}, `unknown mode "careful"`},
		"back by an agent":        {strict, ModeChange{To: Aggressive, Actor: Actor{Kind: "agent", Name: "a"}, Reason: "x"}, ErrNotAPerson.Error()},
		"back by the system":      {strict, ModeChange{To: Aggressive, Actor: Actor{Kind: "system", Name: "a"}, Reason: "x"}, ErrNotAPerson.Error()},
		"back by nobody":          {strict, ModeChange{To: Aggressive, Reason: "x"}, ErrNotAPerson.Error()},
		"back by no name":         {strict, ModeChange{To: Aggressive, Actor: Actor{Kind: "human"}, Reason: "x"}, ErrNotAPerson.Error()},
		"back by another kind":    {strict, ModeChange{To: Aggressive, Actor: Actor{Kind: "bot", Name: "a"}, Reason: "x"}, ErrNotAPerson.Error()},
		"by nobody":               {reg, ModeChange{To: Strict}, "invalid actor"},
		"back without a reason":   {strict, ModeChange{To: Aggressive, Actor: human, Reason: " "}, "a reason is required"},
		"a reason of two lines":   {strict, ModeChange{To: Aggressive, Actor: human, Reason: "a\nb"}, "control characters"},
		"a reason with an escape": {strict, ModeChange{To: Aggressive, Actor: human, Reason: "a\x1b[2J"}, "control characters"},
		"a reason that turns":     {strict, ModeChange{To: Aggressive, Actor: human, Reason: "a\u202eb"}, "control characters"},
		"a reason that is long":   {strict, ModeChange{To: Aggressive, Actor: human, Reason: strings.Repeat("ä", 201)}, "at most 200"},
	} {
		if next, err := SwitchMode(tt.reg, tt.change); err == nil || !strings.Contains(err.Error(), tt.want) || !reflect.DeepEqual(next, tt.reg) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, name := range []string{"h\x1b[2J", "h\nx", strings.Repeat("h", 101)} {
		if _, err := SwitchMode(strict, ModeChange{To: Aggressive, Actor: Actor{Kind: "human", Name: name}, Reason: "x"}); err == nil || !strings.Contains(err.Error(), "the name of the actor must") {
			t.Errorf("%q: %v", name, err)
		}
	}
	if err := CheckReason(strings.Repeat("ä", 200)); err != nil {
		t.Error(err)
	}

	// The registry stays small.
	many := reg
	for range maxModeChanges {
		many = aggressively(t, strictly(t, many))
	}
	if mode, err := many.Mode(); len(many.ModeChanges) != maxModeChanges || mode != Aggressive || err != nil {
		t.Errorf("%d switches, %q, %v", len(many.ModeChanges), mode, err)
	}
}

// Only a person may switch strict mode off, and that is asked of a switch
// that is made, not of one that is recorded: a registry in which another
// kind switched, as an older version or another program can have left it, is
// read, obeyed, and switched like any other.
func TestASwitchByAnotherKindIsStillRead(t *testing.T) {
	for _, actor := range []Actor{{Kind: "agent", Name: "a"}, {Kind: "system", Name: "s"}, {Kind: "bot", Name: "b"}, {}} {
		if err := MaySwitchBack(actor); !errors.Is(err, ErrNotAPerson) {
			t.Errorf("%+v may switch back: %v", actor, err)
		}
	}
	if err := MaySwitchBack(Actor{Kind: "human", Name: "h"}); err != nil {
		t.Error(err)
	}
	for name, last := range map[string]string{
		"off by an agent":            `{"to": "aggressive", "seq": 5, "actor": {"kind": "agent", "name": "a"}, "reason": "r"}`,
		"off by the system":          `{"to": "aggressive", "seq": 5, "actor": {"kind": "system", "name": "s"}, "reason": "r"}`,
		"off by a kind that is none": `{"to": "aggressive", "seq": 5, "actor": {"kind": "bot", "name": "b"}, "reason": "r"}`,
	} {
		var reg Registry
		doc := `{"version": 4, "seq": 9, "mode_changes": [{"to": "strict", "seq": 3, "actor": {"kind": "system", "name": "tfbraid reconcile"}}, ` + last + `]}`
		if err := json.Unmarshal([]byte(doc), &reg); err != nil {
			t.Fatal(err)
		}
		if mode, err := reg.Mode(); mode != Aggressive || err != nil || reg.CountFrom() != 5 || reg.CheckForm() != nil {
			t.Errorf("%s: %q, %v, counted from %d, %v", name, mode, err, reg.CountFrom(), reg.CheckForm())
		}
		// It reserves, and the next switches are made on top of it.
		if _, d, err := Reserve(reg, newTx("A", 0, write("a")), true, t0, opt); err != nil || d.Outcome != Granted {
			t.Errorf("%s: %+v, %v", name, d, err)
		}
		back := aggressively(t, strictly(t, reg))
		if mode, err := back.Mode(); mode != Aggressive || err != nil || len(back.ModeChanges) != 4 || back.ModeChanges[1].Actor.Kind == "human" {
			t.Errorf("%s: %q, %v, %+v", name, mode, err, back.ModeChanges)
		}
		out, err := json.Marshal(back)
		if err != nil || !strings.Contains(string(out), `"reason":"r"`) {
			t.Errorf("%s: the record was not kept: %s, %v", name, out, err)
		}
	}
}

// What cannot be read as a mode is not taken for aggressive.
func TestUnreadableModeReservesNothing(t *testing.T) {
	for name, doc := range map[string]string{
		"an unknown mode":         `{"version": 4, "mode_changes": [{"to": "careful"}]}`,
		"no mode":                 `{"version": 4, "mode_changes": [{}]}`,
		"an older one is unknown": `{"version": 4, "mode_changes": [{"to": "?"}, {"to": "aggressive"}]}`,
		"a format without switch": `{"version": 4}`,
		"a switch without format": `{"version": 3, "mode_changes": [{"to": "strict"}]}`,
	} {
		var reg Registry
		if err := json.Unmarshal([]byte(doc), &reg); err != nil {
			t.Fatal(err)
		}
		if next, d, err := Reserve(reg, newTx("A", 0, write("a")), true, t0, opt); err == nil || !strings.Contains(err.Error(), "the stored mode cannot be read") ||
			d.Outcome != "" || len(next.Txs)+len(next.Tickets) != 0 {
			t.Errorf("%s: %+v, %v", name, d, err)
		}
		if _, err := SwitchMode(reg, ModeChange{To: Aggressive, Actor: Actor{Kind: "human", Name: "h"}, Reason: "x"}); err == nil {
			t.Errorf("%s: it was written over", name)
		}
	}
}

// What a type without a rule costs in the registry: one short claim for each
// transaction, whatever it writes.
func TestTypeKey(t *testing.T) {
	key := footprint.Type("random", "random_pet")
	if key != "real:random/random_pet/*" || !key.OfType() {
		t.Errorf("%s", key)
	}
	for _, other := range []footprint.Key{footprint.All, footprint.Opaque, "real:random/random_pet/x*", "addr:a/b/*", "cfg:file:a/b/*", "real:a/*", footprint.AllAttributes, footprint.Attributes("a/b/*")} {
		if other.OfType() {
			t.Errorf("%s is taken for a type", other)
		}
	}
	// Those who only read the attributes of a directory go on together.
	read := []footprint.Claim{{Key: footprint.Attributes("docs"), Mode: footprint.Read}}
	readers, _ := reserve(t, strictly(t, New()), newTx("A", 0, read), t0, Granted)
	reserve(t, readers, newTx("B", 0, read), t0, Granted)

	reg, _ := reserve(t, New(), newTx("A", 0, adding(key)), t0, Granted)
	reserve(t, reg, newTx("B", 0, adding(key)), t0, Granted)
	reserve(t, strictly(t, reg), newTx("B", 0, adding(key)), t0, Blocked)
	reserve(t, strictly(t, reg), newTx("B", 0, adding(footprint.Type("random", "random_id"))), t0, Granted)
}

// A change that waits in strict mode for a type that a transaction holds as a
// shared change from before the switch is in the way of neither its retry nor
// its rollback, however long it has waited.
func TestHolderOfATypeOvertakesWhoWaitsForItInStrictMode(t *testing.T) {
	kind := footprint.Type("random", "random_pet")
	mine := append(write("x"), adding(kind)...)
	reg, _ := reserve(t, New(), newTx("X", 0, mine), t0, Granted)
	reg = strictly(t, advance(t, reg, "X", t0, Applying, Partial))
	now := t0
	for ; now.Sub(t0) <= 2*opt.OvertakeTime; now = now.Add(opt.TicketTTL / 2) {
		reg, _ = reserve(t, reg, newTx("WAITS", reg.Seq, append(write("w"), adding(kind)...)), now, Blocked)
	}
	if len(reg.Tickets) != 1 || reg.Tickets[0].Claims[1].Mode != footprint.Write {
		t.Fatalf("%+v", reg.Tickets)
	}
	next, _ := reserve(t, reg, after(reg, newTx("X", reg.Seq, mine)), now, Granted)
	if got := modeOf(t, next, "X", kind); got != footprint.Change {
		t.Errorf("the retry holds the type as %s", got)
	}
	over := newTx("RB", reg.Seq, mine)
	over.TakesOver = mustFind(t, reg, "X").Claims
	without := reg
	without.Txs = nil // as reserveOver asks
	reserve(t, without, over, now, Granted)
	// Whoever holds nothing queues behind it.
	reserve(t, without, newTx("NEW", reg.Seq, adding(kind)), now, Blocked)
}

// SwitchMode refuses whoever is no person by itself: a caller that asked
// nothing before, as a program that updates a coordinator without the
// command, gets ErrNotAPerson, and the registry that it holds is the one that
// it gave. The same switch by a person is made, so the actor alone decides.
func TestSwitchModeRefusesWhoIsNoPersonByItself(t *testing.T) {
	strict := strictly(t, New())
	change := ModeChange{To: Aggressive, At: t0, Reason: "looked at it"}
	for _, actor := range []Actor{{Kind: "agent", Name: "a"}, {Kind: "system", Name: "s"}, {Kind: "bot", Name: "b"}, {Kind: "human"}, {}} {
		change.Actor = actor
		next, err := SwitchMode(strict, change)
		if !errors.Is(err, ErrNotAPerson) || !reflect.DeepEqual(next, strict) {
			t.Errorf("%+v: %v", actor, err)
		}
		if mode, err := next.Mode(); err != nil || mode != Strict {
			t.Errorf("%+v: the mode is %q, %v", actor, mode, err)
		}
	}
	change.Actor = Actor{Kind: "human", Name: "h"}
	next, err := SwitchMode(strict, change)
	if mode, _ := next.Mode(); err != nil || mode != Aggressive {
		t.Errorf("a person: %q, %v", mode, err)
	}
}
