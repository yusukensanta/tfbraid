package tx

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// The tests in this file are about objects that a plan moves to another
// address (DESIGN.md 13.7, "Moves"), as far as they need no engine. Those
// that run one are in moved_test.go.

// An approval is of the moves of a plan as well: they change the state, and a
// move that changes nothing else is among no writes.
func TestPlanDigestCoversMoves(t *testing.T) {
	key := []byte("key")
	w := discover.Write{Address: "t.new", Action: "update", Changed: []string{"input"}, Previous: "t.old",
		Change: &tfjson.Change{After: map[string]any{"input": "1"}, AfterUnknown: map[string]any{}}}
	move := func(from, to string) []discover.Move { return []discover.Move{{From: from, To: to}} }
	plans := map[string]discover.Result{
		"nothing":                    {},
		"a write":                    {Writes: []discover.Write{w}},
		"a move":                     {Moves: move("t.old", "t.new")},
		"a move from t.else":         {Moves: move("t.else", "t.new")},
		"a move to t.else":           {Moves: move("t.old", "t.else")},
		"the other way":              {Moves: move("t.new", "t.old")},
		"a write and a move":         {Writes: []discover.Write{w}, Moves: move("t.old", "t.new")},
		"a write, moved from t.else": {Writes: []discover.Write{w}, Moves: move("t.else", "t.new")},
	}
	seen := map[string]string{}
	for name, found := range plans {
		digest := planDigest(key, found.Writes, bound{moves: found.Moves})
		if other, twice := seen[digest]; twice {
			t.Errorf("%q and %q have one digest", name, other)
		}
		seen[digest] = name
	}
	// A plan without a move has the digest that it had before moves counted:
	// an approval from before stands.
	values := hmac.New(sha256.New, key)
	json.NewEncoder(values).Encode([]any{w.Change.After, w.Change.AfterUnknown})
	sum := sha256.New()
	json.NewEncoder(sum).Encode([]any{w.Address, w.Deposed, w.Action, w.Changed, hex.EncodeToString(values.Sum(nil))})
	if got, want := planDigest(key, plans["a write"].Writes, bound{}), "sha256:"+hex.EncodeToString(sum.Sum(nil)); got != want {
		t.Errorf("a plan without a move: %s, was %s", got, want)
	}
	// The moves are bound beside the commit and what init fetched, and each
	// of the three makes another plan of it.
	with := func(more bound) string { return planDigest(key, plans["a write"].Writes, more) }
	all := []string{
		with(bound{}), with(bound{tree: "t"}), with(bound{fetched: "f"}), with(bound{moves: move("t.old", "t.new")}),
		with(bound{tree: "t", moves: move("t.old", "t.new")}), with(bound{tree: "t", fetched: "f", moves: move("t.old", "t.new")}),
		with(bound{tree: "t", fetched: "f", moves: move("t.old", "t.else")}),
	}
	if sorted := slices.Sorted(slices.Values(all)); len(slices.Compact(sorted)) != len(all) {
		t.Errorf("two of these plans have one digest: %v", all)
	}
}

// Where an apply commits nothing at the new address of an object, it commits
// nothing at the old one either.
func TestWithOrigins(t *testing.T) {
	moves := []discover.Move{{From: "t.old", To: "t.new"}, {From: "t.a", To: "t.a[0]"}, {From: "t.other", To: "t.done"}}
	for _, tt := range []struct{ open, want string }{
		{"", ""},
		{"t.created", "t.created"},
		{"t.new", "t.new t.old"},
		{"t.a[0] t.created t.new", "t.a[0] t.created t.new t.old t.a"},
		{"t.old", "t.old"}, // the address that an object left is no reason to hold back where it went
	} {
		if got := strings.Join(withOrigins(strings.Fields(tt.open), moves), " "); got != tt.want {
			t.Errorf("open at %q: %q, want %q", tt.open, got, tt.want)
		}
	}
	if got := withOrigins([]string{"t.new"}, nil); !slices.Equal(got, []string{"t.new"}) {
		t.Errorf("without moves: %q", got)
	}
}

// An address to which a plan moves an object had an object before the apply:
// the engine has the old one there from its start. So where an engine that
// did not end by itself replaced a moved object and did not name the new one,
// an object at the new address says nothing about it.
func TestMovedBefore(t *testing.T) {
	before := map[string]string{"t.old": "o0", "t.x": "x0", "t.new": "", "t.taken": "t0", "t.other": "p0"}
	moves := []discover.Move{{From: "t.old", To: "t.new"}, {From: "t.none", To: "t.fresh"}, {From: "t.other", To: "t.taken"}}
	got := movedBefore(before, moves)
	want := map[string]string{"t.old": "o0", "t.x": "x0", "t.new": "o0", "t.taken": "t0", "t.other": "p0"}
	for _, a := range []string{"t.old", "t.x", "t.new", "t.taken", "t.other", "t.fresh", "t.none"} {
		if got[a] != want[a] {
			t.Errorf("%s: %q, want %q", a, got[a], want[a])
		}
	}
	if before["t.new"] != "" {
		t.Error("the digests by address were changed")
	}

	// The state of an engine that was killed has t.new, and the engine
	// reported a creation there that ended without an ID. Before the apply
	// the state had the object under t.old.
	killed, ours := errors.New("signal: killed"), tfstate(3, "new=o1")
	var c creations
	c.note(engine.ApplyEvent{Type: "apply_start", Address: "t.new", Action: "create"})
	c.note(engine.ApplyEvent{Type: "apply_complete", Address: "t.new", Action: "create"})
	byAddress := map[string]string{"t.old": "o0"}
	if open, err := c.unknownTo(ours, movedBefore(byAddress, moves), killed); err != nil || !slices.Equal(open, []string{"t.new"}) {
		t.Errorf("the replacement of a moved object, not named: open at %q, %v", open, err)
	}
	// Without the move, the same events are of a creation where there was
	// nothing, and the object is the new one.
	if open, err := c.unknownTo(ours, movedBefore(byAddress, nil), killed); err != nil || len(open) != 0 {
		t.Errorf("a creation where nothing was: open at %q, %v", open, err)
	}
}

// Undoing a change of an object that a moved block brought to its address
// loses the object: the configuration from before the change does not move it
// back. A move that the engine makes by itself goes back by itself.
func TestRollbackClassOfAMovedWrite(t *testing.T) {
	for _, tt := range []struct {
		w    discover.Write
		want string
	}{
		{discover.Write{Address: "t.new", Action: "update", Previous: "t.old"}, "lossy"},
		{discover.Write{Address: "module.m.t.a", Action: "import", Previous: "t.a"}, "lossy"},
		{discover.Write{Address: `t.a["k"]`, Action: "update", Previous: "t.a[0]"}, "lossy"},
		{discover.Write{Address: "t.a[0]", Action: "update", Previous: "t.a"}, "reversible"},
		{discover.Write{Address: "t.a", Action: "update", Previous: "t.a[0]"}, "reversible"},
		{discover.Write{Address: "t.new", Action: "update"}, "reversible"},
		{discover.Write{Address: "t.new", Action: "delete", Previous: "t.old"}, "lossy"},
		{discover.Write{Address: "t.new", Action: "update", Previous: "t.old", Opaque: true}, "irreversible"},
	} {
		if got := rollbackClass(nil, tt.w); got != tt.want {
			t.Errorf("%s %s, moved from %q: %s, want %s", tt.w.Address, tt.w.Action, tt.w.Previous, got, tt.want)
		}
	}
}

// The journal of an attempt says what the attempt found at each address that
// it is about to write. Where its plan moves an object to the address, that
// is the object, by the digest that it has wherever it is.
func TestPlannedBefore(t *testing.T) {
	key, snapshot := []byte("0123456789abcdef"), tfstate(3, "old=o1", "other=p1", "kept=k1")
	moves := []discover.Move{{From: "t.old", To: "t.new[0]"}, {From: "t.other", To: "t.taken"}, {From: "t.none", To: "t.fresh"}}
	objects, err := movedObjects(snapshot, key, moves)
	if err != nil {
		t.Fatal(err)
	}
	was, err := state.ObjectDigests(snapshot, key, []string{"t.old", "t.other"})
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 3 || objects["t.new[0]"] != was["t.old"] || was["t.old"] == "" || objects["t.taken"] != was["t.other"] || objects["t.fresh"] != "" {
		t.Errorf("the objects that are moved: %v, and the state has %v", objects, was)
	}
	p := &prepared{movedObjects: objects}
	before := map[string]string{"t.new[0]": "", "t.taken": "t0", "t.kept": "k0"}
	got := p.plannedBefore(before)
	want := map[string]string{"t.new[0]": was["t.old"], "t.taken": "t0", "t.kept": "k0", "t.fresh": ""}
	if !maps.Equal(got, want) || before["t.new[0]"] != "" {
		t.Errorf("the journal gets %v, want %v; the digests by address are %v", got, want, before)
	}
	if _, err := movedObjects([]byte("no state"), key, moves); err == nil {
		t.Error("a state that cannot be read")
	}
}
