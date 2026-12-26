package tx

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

func TestPlannedWrites(t *testing.T) {
	writes := []discover.Write{
		{Address: "t.b", Action: "update", Changed: []string{"tags"}},
		{Address: "t.b", Deposed: "abc", Action: "delete"},
		{Address: "t.a", Action: "replace"},
		{Address: "t.new", Action: "create"},
	}
	before := map[string]string{"t.a": "a0", "t.b": "b0", "t.new": ""}
	first := planned(nil, nil, writes, before)
	want := []coord.Write{
		{Address: "t.a", Action: "replace", BeforeDigest: "a0", RollbackClass: "lossy"},
		// One record for the address, named after the current object.
		{Address: "t.b", Action: "update", BeforeDigest: "b0", ChangedPaths: []string{"tags"}, RollbackClass: "reversible"},
		{Address: "t.new", Action: "create", RollbackClass: "reversible"},
	}
	if !reflect.DeepEqual(first, want) {
		t.Errorf("got  %+v\nwant %+v", first, want)
	}

	// The first attempt replaced a, failed to create new, and never came to
	// b. The retry plans new and b again, on the state as it is by now.
	earlier := []coord.Write{
		{Address: "t.a", Action: "replace", BeforeDigest: "a0", AfterDigest: "a1", RollbackClass: "lossy", Outcome: "applied"},
		{Address: "t.b", Action: "update", BeforeDigest: "b0", AfterDigest: "b0", ChangedPaths: []string{"tags"}, RollbackClass: "reversible", Outcome: "not_started"},
		{Address: "t.new", Action: "create", AfterDigest: "tainted", RollbackClass: "reversible", Outcome: "failed"},
	}
	retry := planned(nil, earlier, []discover.Write{{Address: "t.new", Action: "replace"}, {Address: "t.b", Action: "update", Changed: []string{"name"}}},
		map[string]string{"t.b": "b0", "t.new": "tainted"})
	want = []coord.Write{
		// What the retry does not touch stays on record as it is.
		earlier[0],
		{Address: "t.b", Action: "update", BeforeDigest: "b0", ChangedPaths: []string{"name"}, RollbackClass: "reversible"},
		// Before the transaction there was nothing, whatever its first attempt
		// left behind. How that attempt went no longer says what is there.
		{Address: "t.new", Action: "replace", RollbackClass: "lossy"},
	}
	if !reflect.DeepEqual(retry, want) {
		t.Errorf("retry:\ngot  %+v\nwant %+v", retry, want)
	}
}

// A retry plans an address again, and the class of its record is what undoing
// the whole transaction costs there: the stricter one of what the earlier
// attempt recorded and what this plan gives, unless that attempt left the
// address alone.
func TestPlannedWritesKeepTheStricterClass(t *testing.T) {
	// The first attempt moved an object to t.v with a moved block and did
	// not begin to change it, moved another to t.u and changed it, ran a
	// program at t.run, did not get to t.never, and replaced t.r.
	earlier := []coord.Write{
		{Address: "t.never", Action: "replace", BeforeDigest: "n0", AfterDigest: "n1", RollbackClass: "lossy", Outcome: "not_started"},
		{Address: "t.r", Action: "replace", BeforeDigest: "r0", AfterDigest: "r1", RollbackClass: "lossy", Outcome: "failed"},
		{Address: "t.run", Action: "create", AfterDigest: "x1", RollbackClass: "irreversible", Outcome: "failed"},
		{Address: "t.u", Action: "update", AfterDigest: "u1", RollbackClass: "lossy", Outcome: "applied"},
		{Address: "t.unknown", Action: "update", BeforeDigest: "k0", RollbackClass: "lossy"},
		{Address: "t.v", Action: "update", AfterDigest: "v0", RollbackClass: "lossy", Outcome: "not_started"},
	}
	var writes []discover.Write
	for _, e := range earlier {
		writes = append(writes, discover.Write{Address: e.Address, Action: "update"})
	}
	writes[1].Action = "delete" // lossy by itself
	got := planned(nil, earlier, writes, map[string]string{})
	want := map[string]string{
		"t.never":   "reversible",   // not begun: the object was read again, and the plan of the retry says what will be
		"t.r":       "lossy",        // the later one of two that ask for the same
		"t.run":     "irreversible", // what the program did is still done
		"t.u":       "lossy",
		"t.unknown": "lossy", // no outcome: nothing says that the attempt did not write
		"t.v":       "lossy", // not begun, and the object is there all the same: the move
	}
	for _, r := range got {
		if r.RollbackClass != want[r.Address] || r.Outcome != "" || r.AfterDigest != "" {
			t.Errorf("%s: %+v, want the class %s and nothing of how the earlier attempt went", r.Address, r, want[r.Address])
		}
	}
	if len(got) != len(want) || got[1].Action != "delete" || got[1].BeforeDigest != "r0" {
		t.Errorf("%+v", got)
	}
	for _, tt := range []struct{ earlier, later, want string }{
		{"reversible", "reversible", "reversible"}, {"lossy", "reversible", "lossy"}, {"reversible", "lossy", "lossy"},
		{"irreversible", "lossy", "irreversible"}, {"lossy", "irreversible", "irreversible"},
		// A class that this version does not know is a loss, as for lossOf.
		{"unheard-of", "reversible", "unheard-of"}, {"unheard-of", "lossy", "lossy"}, {"irreversible", "unheard-of", "irreversible"},
	} {
		if got := stricter(tt.earlier, tt.later); got != tt.want {
			t.Errorf("stricter(%s, %s) = %s, want %s", tt.earlier, tt.later, got, tt.want)
		}
	}
}

// The records carry the classes that the policy gives (DESIGN.md 13.8).
func TestPlannedWritesWithAPolicy(t *testing.T) {
	policy, err := verify.Parse([]byte(`version: 1
rules:
  - type: t_store
    stores_data: true
  - type: t_queue
    rollback: { delete: irreversible }
`))
	if err != nil {
		t.Fatal(err)
	}
	got := planned(policy, nil, []discover.Write{
		{Address: "t_store.a", Type: "t_store", Action: "create"},
		{Address: "t_store.b", Type: "t_store", Action: "delete"},
		{Address: "t_queue.c", Type: "t_queue", Action: "delete"},
		{Address: "t_other.d", Type: "t_other", Action: "delete"},
	}, nil)
	want := map[string]string{"t_store.a": "lossy", "t_store.b": "irreversible", "t_queue.c": "irreversible", "t_other.d": "lossy"}
	for _, r := range got {
		if r.RollbackClass != want[r.Address] {
			t.Errorf("%s: %s, want %s", r.Address, r.RollbackClass, want[r.Address])
		}
	}
	if len(got) != len(want) {
		t.Errorf("%+v", got)
	}
}

func TestOutcome(t *testing.T) {
	start, end, fail := "apply_start", "apply_complete", "apply_errored"
	tests := []struct {
		name    string
		action  string
		events  []string
		left    rest
		changed bool
		want    string
	}{
		// An apply: the engine applied the whole plan, or nobody has looked.
		{"the whole plan was applied", "update", []string{start, end}, restNone, true, "applied"},
		// Not every action reports events, so success of the whole is enough.
		{"applied without events", "forget", nil, restNone, true, "applied"},
		{"ended although the apply failed elsewhere", "create", []string{start, end}, restUnknown, true, "applied"},
		{"errored", "create", []string{start, fail}, restUnknown, true, "failed"},
		{"errored and left nothing", "update", []string{start, fail}, restUnknown, false, "failed"},
		{"never begun", "create", nil, restUnknown, false, "not_started"},
		{"begun and not ended", "create", []string{start}, restUnknown, false, "in_doubt"},
		{"replaced", "replace", []string{start, end, start, end}, restUnknown, true, "applied"},
		{"deleted, creation errored", "replace", []string{start, end, start, fail}, restUnknown, true, "failed"},
		{"deleted, creation begun", "replace", []string{start, end, start}, restUnknown, true, "in_doubt"},
		{"deleted, creation never begun", "replace", []string{start, end}, restUnknown, true, "failed"},
		{"no events, but the state shows it", "import", nil, restUnknown, true, "applied"},

		// Recover: the real objects were read again, and a plan says what is left.
		{"read again: as planned, whatever the journal has", "update", []string{start}, restNone, true, "applied"},
		{"read again: as planned although an error was reported", "update", []string{start, fail}, restNone, true, "applied"},
		{"read again: as planned without events", "forget", nil, restNone, true, "applied"},
		{"read again: ended, and something is left all the same", "update", []string{start, end}, restSome, false, "applied"},
		{"read again: errored and not as planned", "create", []string{start, fail}, restSome, true, "failed"},
		// Reading it took the doubt away: it is not what was planned.
		{"read again: begun, not ended, not as planned", "update", []string{start}, restSome, false, "failed"},
		{"read again: begun, not ended, changed in part", "update", []string{start}, restSome, true, "failed"},
		{"read again: never begun", "delete", nil, restSome, false, "not_started"},
		// The before-digest of a retry is from before the first attempt.
		{"read again: never begun in this attempt", "update", nil, restSome, true, "not_started"},
		{"read again: one half of a replacement", "replace", []string{start, end}, restSome, true, "failed"},
	}
	for _, tt := range tests {
		var p progress
		for _, e := range tt.events {
			p = p.with(e)
		}
		if got := outcome(tt.action, p, tt.left, tt.changed); got != tt.want {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
		}
	}
	// Every outcome is one that the log accepts.
	for _, o := range []string{"applied", "failed", "not_started", "in_doubt"} {
		if err := coord.CheckWrites([]coord.Write{{Address: "t.a", Action: "create", RollbackClass: "reversible", Outcome: o}}); err != nil {
			t.Error(err)
		}
	}
}

func TestRecoveredWrites(t *testing.T) {
	e := func(typ, address string) coord.Event { return coord.Event{Type: typ, Address: address} }
	records := []coord.Write{
		{Address: "t.created", Action: "create", RollbackClass: "reversible"},
		{Address: "t.creating", Action: "create", RollbackClass: "reversible"},
		{Address: "t.failed", Action: "update", BeforeDigest: "f0", ChangedPaths: []string{"tags"}, RollbackClass: "reversible"},
		{Address: "t.kept", Action: "delete", BeforeDigest: "k0", RollbackClass: "lossy"},
		{Address: "t.other", Action: "update", BeforeDigest: "o0", RollbackClass: "reversible"},
		// What the lost process said, if it said anything, does not count: it
		// is the state that recover committed that is there now.
		{Address: "t.updated", Action: "update", BeforeDigest: "u0", AfterDigest: "lost", RollbackClass: "reversible", Outcome: "in_doubt"},
	}
	events := []coord.Event{
		e("apply_start", "t.created"), e("apply_complete", "t.created"),
		e("apply_start", "t.creating"),
		e("apply_start", "t.failed"), e("apply_errored", "t.failed"),
		e("apply_start", "t.updated"),
	}
	after := map[string]string{"t.created": "c1", "t.creating": "", "t.failed": "f0", "t.kept": "k0", "t.other": "o0", "t.updated": "u1"}
	// The plan after the recovery covered all but t.other.
	left := map[string]rest{"t.created": restNone, "t.creating": restSome, "t.failed": restSome, "t.kept": restSome, "t.updated": restNone}
	input := slices.Clone(records)
	got := recovered(records, events, after, left, []string{"t.creating"}, nil)
	want := []coord.Write{
		{Address: "t.created", Action: "create", AfterDigest: "c1", RollbackClass: "reversible", Outcome: "applied"},
		{Address: "t.creating", Action: "create", RollbackClass: "reversible", Outcome: "in_doubt"},
		{Address: "t.failed", Action: "update", BeforeDigest: "f0", AfterDigest: "f0", ChangedPaths: []string{"tags"}, RollbackClass: "reversible", Outcome: "failed"},
		{Address: "t.kept", Action: "delete", BeforeDigest: "k0", AfterDigest: "k0", RollbackClass: "lossy", Outcome: "not_started"},
		{Address: "t.other", Action: "update", BeforeDigest: "o0", AfterDigest: "o0", RollbackClass: "reversible", Outcome: "not_started"},
		{Address: "t.updated", Action: "update", BeforeDigest: "u0", AfterDigest: "u1", RollbackClass: "reversible", Outcome: "applied"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if !reflect.DeepEqual(records, input) {
		t.Error("the records that were passed in were changed")
	}
	// What recover leaves to a person is in doubt even if a plan finds nothing
	// to do there, as when an object exists beside the one in the state.
	left["t.creating"] = restNone
	if got := recovered(records, events, after, left, []string{"t.creating"}, nil); got[1].Outcome != "in_doubt" {
		t.Errorf("got %+v", got[1])
	}
	// Recover looked for the object of a create without a recorded end. One
	// that exists stands for the end, whether the plan has something left to
	// do there or not; one that does not exist means that nothing began.
	for _, l := range []rest{restNone, restSome, restUnknown} {
		left["t.creating"] = l
		if got := recovered(records, events, after, left, nil, map[string]bool{"t.creating": true}); got[1].Outcome != "applied" {
			t.Errorf("found, left %d: %+v", l, got[1])
		}
	}
	for _, l := range []rest{restSome, restUnknown} {
		left["t.creating"] = l
		if got := recovered(records, events, after, left, nil, map[string]bool{"t.creating": false}); got[1].Outcome != "not_started" {
			t.Errorf("not found, left %d: %+v", l, got[1])
		}
	}
	// A replacement whose delete ran and whose create did not happen is one
	// half of a replacement, not a write that never began.
	half := []coord.Write{{Address: "t.r", Action: "replace", BeforeDigest: "r0", RollbackClass: "lossy"}}
	halfEvents := []coord.Event{e("apply_start", "t.r"), e("apply_complete", "t.r"), e("apply_start", "t.r")}
	if got := recovered(half, halfEvents, nil, map[string]rest{"t.r": restSome}, nil, map[string]bool{"t.r": false}); got[0].Outcome != "failed" {
		t.Errorf("deleted and not created: %+v", got[0])
	}
	if got := recovered(half, halfEvents, map[string]string{"t.r": "r1"}, map[string]rest{"t.r": restNone}, nil, map[string]bool{"t.r": true}); got[0].Outcome != "applied" {
		t.Errorf("deleted and created: %+v", got[0])
	}
	// What recover leaves to a person stays in doubt whatever was found.
	if got := recovered(records, events, after, left, []string{"t.creating"}, map[string]bool{"t.creating": true}); got[1].Outcome != "in_doubt" {
		t.Errorf("found and in doubt: %+v", got[1])
	}
	// Without a plan, what began and has no end stays in doubt.
	if got := recovered(records, events, after, nil, nil, nil); got[1].Outcome != "in_doubt" || got[5].Outcome != "in_doubt" ||
		got[0].Outcome != "applied" || got[2].Outcome != "failed" || got[3].Outcome != "not_started" {
		t.Errorf("without a plan: %+v", got)
	}
}

// The journal can lack events (DESIGN.md 13.3). What recover found by looking
// counts all the same, and what a record said before is not replaced by less.
func TestRecoveredWritesWithoutEvents(t *testing.T) {
	e := func(typ, address string) coord.Event { return coord.Event{Type: typ, Address: address} }
	record := func(action, before, outcome string) []coord.Write {
		return []coord.Write{{Address: "t.x", Action: action, BeforeDigest: before, AfterDigest: "private", RollbackClass: "reversible", Outcome: outcome}}
	}
	some, none := map[string]rest{"t.x": restSome}, map[string]rest{"t.x": restNone}
	found, absent := map[string]bool{"t.x": true}, map[string]bool{"t.x": false}
	half := []coord.Event{e("apply_start", "t.x"), e("apply_complete", "t.x")} // the delete of a replacement
	tests := []struct {
		name    string
		records []coord.Write
		events  []coord.Event
		after   string
		left    map[string]rest
		doubt   []string
		found   map[string]bool
		want    string
	}{
		// A create that the journal has no event of, and that recover looked
		// for. The object that was imported lacks attributes, so a plan has
		// something left to do there.
		{"found without a start", record("create", "", ""), nil, "x1", some, nil, found, "applied"},
		{"found without a start, nothing left", record("create", "", ""), nil, "x1", none, nil, found, "applied"},
		{"not found without a start", record("create", "", ""), nil, "", some, nil, absent, "not_started"},
		{"not found without a start, and no plan", record("create", "", ""), nil, "", nil, nil, absent, "not_started"},
		{"the create of a replacement, found without its start", record("replace", "x0", ""), half, "x1", some, nil, found, "applied"},
		{"the create of a replacement, not found, after its delete", record("replace", "x0", ""), half, "", some, nil, absent, "failed"},
		// A replacement that the state settles: it has another object at the
		// address than before the transaction, which stands for the create.
		// Nothing stands for the destroy but the journal.
		{"a replacement that the state settles, after its delete", record("replace", "x0", ""), half, "x1", some, nil, found, "applied"},
		{"a replacement that the state settles, with a start of its create", record("replace", "x0", ""), append(slices.Clone(half), e("apply_start", "t.x")), "x1", some, nil, found, "applied"},
		{"a replacement that the state settles, without an event", record("replace", "x0", ""), nil, "x1", some, nil, found, "failed"},
		{"a replacement that the state settles, without an event, and nothing is left", record("replace", "x0", ""), nil, "x1", none, nil, found, "applied"},
		{"a replacement that the state settles after it was in doubt", record("replace", "x0", "in_doubt"), half, "x1", some, nil, found, "applied"},
		{"a replacement that stays in doubt", record("replace", "x0", "in_doubt"), half, "x0", some, []string{"t.x"}, nil, "in_doubt"},
		// No event, and nobody looked: the journal is known to be complete.
		{"not begun", record("create", "", ""), nil, "", some, nil, nil, "not_started"},
		// No event, and the state has an object where there was none: the
		// apply pushed it before it died, or a person imported it.
		{"in the state without an event", record("create", "", ""), nil, "x1", some, nil, nil, "applied"},
		{"in the state after it was in doubt", record("create", "", "in_doubt"), nil, "x1", some, nil, nil, "applied"},
		{"in the state with a start and no end, and left to a person", record("create", "", ""), half[:1], "x1", some, []string{"t.x"}, nil, "in_doubt"},
		// The state settles a create with a start and no end as well.
		{"in the state with a start and no end", record("create", "", ""), half[:1], "x1", some, nil, found, "applied"},
		{"in the state with a start and no end, after it was in doubt", record("create", "", "in_doubt"), half[:1], "x1", some, nil, found, "applied"},
		// That is no rule for an address that had an object before.
		{"an update in the state without an event", record("update", "x0", ""), nil, "x1", some, nil, nil, "not_started"},
		// What the apply itself recorded is not replaced by "not_started" on
		// the word of a journal that has no event.
		{"recorded as applied", record("update", "x0", "applied"), nil, "x0", some, nil, nil, "applied"},
		{"recorded as failed", record("update", "x0", "failed"), nil, "x0", some, nil, nil, "failed"},
		{"recorded as in doubt", record("update", "x0", "in_doubt"), nil, "x0", some, nil, nil, "in_doubt"},
		{"recorded as in doubt, and no plan", record("update", "x0", "in_doubt"), nil, "x0", nil, nil, nil, "in_doubt"},
		{"recorded as not started", record("update", "x0", "not_started"), nil, "x0", some, nil, nil, "not_started"},
		// More than the record said is taken: the object was read again.
		{"recorded as failed, and nothing is left", record("update", "x0", "failed"), nil, "x1", none, nil, nil, "applied"},
		{"recorded as applied, and left to a person", record("create", "", "applied"), nil, "", some, []string{"t.x"}, nil, "in_doubt"},
		// Recover looked and the provider said that there is no object: that
		// is certain, whatever was recorded.
		{"recorded as in doubt, and not found", record("create", "", "in_doubt"), nil, "", some, nil, absent, "not_started"},
		{"recorded as applied, and found", record("create", "", "applied"), nil, "x1", some, nil, found, "applied"},
		// A creation that the apply recorded as in doubt, and nothing has
		// looked: recover took the state that the apply kept, which has what
		// the engine knew. "failed" would say that the state has what
		// happened, and the object may exist without it.
		{"a creation in doubt with a start and no end, and nothing looked", record("create", "", "in_doubt"), half[:1], "", some, nil, nil, "in_doubt"},
		{"the creation of a replacement in doubt after its delete, and nothing looked", record("replace", "x0", "in_doubt"), append(slices.Clone(half), e("apply_start", "t.x")), "", some, nil, nil, "in_doubt"},
		{"a creation in doubt, and the plan has nothing left to do there", record("create", "", "in_doubt"), half[:1], "x1", none, nil, nil, "applied"},
		// The journal has the end of the creation with the ID of the object,
		// and the object is in the state under it: one half of a replacement.
		{
			"a replacement in doubt whose creation ended with an ID", record("replace", "x0", "in_doubt"),
			[]coord.Event{e("apply_start", "t.x"), {Type: "apply_complete", Address: "t.x", Action: "create", IDKey: "id", IDValue: "i-1"}}, "x1", some, nil, nil, "failed",
		},
		// An update in doubt was read again, or is by the next plan.
		{"an update in doubt with a start and no end", record("update", "x0", "in_doubt"), half[:1], "x0", some, nil, nil, "failed"},
	}
	for _, tt := range tests {
		got := recovered(tt.records, tt.events, map[string]string{"t.x": tt.after}, tt.left, tt.doubt, tt.found)
		if len(got) != 1 || got[0].Outcome != tt.want || got[0].AfterDigest != tt.after || got[0].BeforeDigest != tt.records[0].BeforeDigest {
			t.Errorf("%s: %+v, want %s", tt.name, got, tt.want)
		}
	}
}

func TestReleasedWrites(t *testing.T) {
	records := []coord.Write{
		{Address: "t.a", Action: "update", BeforeDigest: "a0", AfterDigest: "a1", RollbackClass: "reversible", Outcome: "applied"},
		{Address: "t.b", Action: "create", RollbackClass: "reversible", Outcome: "in_doubt"},
		{Address: "t.c", Action: "delete", BeforeDigest: "c0", RollbackClass: "lossy"},
	}
	got, changed := released(records)
	want := slices.Clone(records)
	want[2].Outcome = "in_doubt"
	if !changed || !reflect.DeepEqual(got, want) || records[2].Outcome != "" {
		t.Errorf("got %+v, changed %t", got, changed)
	}
	// With an outcome for everything there is nothing to record.
	if again, changed := released(got); changed || !reflect.DeepEqual(again, want) {
		t.Errorf("again: %+v, changed %t", again, changed)
	}
	if got, changed := released(nil); changed || len(got) != 0 {
		t.Errorf("no records: %+v, changed %t", got, changed)
	}
}

// An apply whose engine output was cut did not see every event. What has no
// start for it may have begun: it is recorded as in doubt, and never as not
// started, which recover would keep. The engine failed, so nothing says that
// the plan was applied as a whole (restUnknown).
func TestSeenOutcomeWhenTheOutputWasCut(t *testing.T) {
	var none progress
	started := none.with("apply_start")
	for name, c := range map[string]struct {
		p       progress
		left    rest
		changed bool
		cut     bool
		want    string
	}{
		"no event, all read":        {none, restUnknown, false, false, "not_started"},
		"no event, cut":             {none, restUnknown, false, true, "in_doubt"},
		"begun, no end, all read":   {started, restUnknown, false, false, "in_doubt"},
		"begun, no end, cut":        {started, restUnknown, false, true, "in_doubt"},
		"the engine succeeded":      {none, restNone, true, false, "applied"},
		"the engine succeeded, cut": {none, restNone, true, true, "applied"},
	} {
		if got := seenOutcome("create", c.p, c.left, c.changed, c.cut); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// At which addresses the state of an engine does not say what its creations
// left, when the engine ended with an error: a creation without an end, and
// one that ended and is not in the state (DESIGN.md 13.7, "An engine that
// ends without an end"). An engine that ended by itself has neither.
func TestCreationsUnknownToTheState(t *testing.T) {
	e := func(typ, address, action, id string) engine.ApplyEvent {
		event := engine.ApplyEvent{Type: typ, Address: address, Action: action, IDValue: id}
		if id != "" {
			event.IDKey = "id"
		}
		return event
	}
	named := func(address, key, value string) engine.ApplyEvent {
		return engine.ApplyEvent{Type: "apply_complete", Address: address, Action: "create", IDKey: key, IDValue: value}
	}
	late := func(address string) engine.ApplyEvent {
		event := e("apply_errored", address, "create", "")
		event.Interrupted = true
		return event
	}
	killed := errors.New("signal: killed")
	// An engine that failed by itself says why at its end, and its process
	// ends with a status of its own.
	said := []tfjson.Diagnostic{{Severity: tfjson.DiagnosticSeverityError, Summary: "local-exec provisioner error"}}
	failed := &engine.Error{Command: "tofu apply", Err: errors.New("exit status 1"), Diagnostics: said}
	bad := []engine.ApplyEvent{e("apply_start", "t.bad", "create", ""), e("apply_errored", "t.bad", "create", "")}
	// The state of the engine has t.a, t.b, and t.old, each under the ID
	// "id-" and its name. Before the apply it had t.b and t.old.
	ours := tfstate(3, "a=a1", "b=b1", "old=o1")
	before := map[string]string{"t.b": "b0", "t.old": "o0"}
	tests := []struct {
		name   string
		events []engine.ApplyEvent
		err    error
		want   []string
	}{
		{"nothing was created", []engine.ApplyEvent{e("apply_start", "t.a", "update", "id-a"), e("apply_complete", "t.a", "update", "id-a"), e("apply_start", "t.b", "delete", "id-b")}, killed, nil},
		{"a creation without an end", []engine.ApplyEvent{e("apply_start", "t.new", "create", "")}, killed, []string{"t.new"}},
		{"the creation of a replacement without an end", []engine.ApplyEvent{e("apply_start", "t.old", "delete", "id-old"), e("apply_complete", "t.old", "delete", ""), e("apply_start", "t.old", "create", "")}, killed, []string{"t.old"}},
		{"a creation that ended, and the state has its object", []engine.ApplyEvent{e("apply_start", "t.a", "create", ""), e("apply_complete", "t.a", "create", "id-a")}, killed, nil},
		// The engine was killed before it wrote its state again.
		{"a creation that ended, and the state has no object there", []engine.ApplyEvent{e("apply_start", "t.new", "create", ""), e("apply_complete", "t.new", "create", "id-new")}, killed, []string{"t.new"}},
		{"a replacement that ended, and the state has the old object", []engine.ApplyEvent{e("apply_start", "t.old", "create", ""), e("apply_complete", "t.old", "create", "id-new")}, killed, []string{"t.old"}},
		{"a replacement that ended, and the state has the new object", []engine.ApplyEvent{e("apply_start", "t.old", "create", ""), e("apply_complete", "t.old", "create", "id-old")}, killed, nil},
		// A type whose objects have nothing that the engine takes for an ID,
		// or one that the engine names by something that the state does not
		// have as a string of its own. An object at an address that had none
		// is the new one. At an address that had an object, one object says
		// nothing: the old one, set aside or not, looks the same.
		{"a creation that ended without an ID, and the state has an object", []engine.ApplyEvent{e("apply_start", "t.a", "create", ""), e("apply_complete", "t.a", "create", "")}, killed, nil},
		{"a creation that ended without an ID, and the state has none", []engine.ApplyEvent{e("apply_start", "t.new", "create", ""), e("apply_complete", "t.new", "create", "")}, killed, []string{"t.new"}},
		{"a replacement that ended without an ID", []engine.ApplyEvent{e("apply_start", "t.old", "create", ""), e("apply_complete", "t.old", "create", "")}, killed, []string{"t.old"}},
		{"a creation named by what the state has no string for, and the state has an object", []engine.ApplyEvent{named("t.a", "tags.Name", "a")}, killed, nil},
		{"a creation named by what the state has no string for, and the state has none", []engine.ApplyEvent{named("t.new", "tags.Name", "new")}, killed, []string{"t.new"}},
		{"a replacement named by what the state has no string for", []engine.ApplyEvent{named("t.b", "tags.Name", "b")}, killed, []string{"t.b"}},
		{"a creation named by another attribute that the state has", []engine.ApplyEvent{named("t.a", "secret", "a1"), named("t.b", "secret", "other")}, killed, []string{"t.b"}},
		// An error is an end, and the state of an engine that ended by itself
		// has what it left.
		{"a creation that failed", []engine.ApplyEvent{e("apply_start", "t.new", "create", ""), e("apply_errored", "t.new", "create", "")}, failed, nil},
		{"a creation that failed beside a delete that ended", append(slices.Clone(bad), e("apply_start", "t.b", "delete", "id-b"), e("apply_complete", "t.b", "delete", "")), failed, nil},
		// The engine did not end by itself, and no creation shows it: a
		// delete or an update has no end, a signal ended the process, the
		// engine failed without saying why, or its output was cut. Its state
		// can be from before what the failed creation left, and for a retry
		// it then has the marked object of the attempt before.
		{"a creation that failed, and a delete without an end", append(slices.Clone(bad), e("apply_start", "t.b", "delete", "id-b")), failed, []string{"t.bad"}},
		{"a creation that failed, and an update without an end", append(slices.Clone(bad), e("apply_start", "t.b", "update", "id-b")), failed, []string{"t.bad"}},
		{"a creation that failed, and a delete that began twice and ended once",
			append(slices.Clone(bad), e("apply_start", "t.b", "delete", "id-b"), e("apply_complete", "t.b", "delete", ""), e("apply_start", "t.b", "delete", "id-b")), failed, []string{"t.bad"}},
		{"a creation that failed, in an engine that a signal ended", bad, &engine.Error{Command: "tofu apply", Err: killed, Diagnostics: said, Signaled: true}, []string{"t.bad"}},
		{"a creation that failed, in an engine that did not say why it failed", bad, &engine.Error{Command: "tofu apply", Err: errors.New("exit status 1")}, []string{"t.bad"}},
		{"a creation that failed, in an engine whose output was cut", bad,
			&engine.Error{Command: "tofu apply", Err: errors.Join(errors.New("exit status 1"), engine.ErrOutputCut), Diagnostics: said}, []string{"t.bad"}},
		{"a creation that failed, and an error that is not of an engine", bad, killed, []string{"t.bad"}},
		// A provider that did not answer leaves its own creation in doubt, and
		// no other: the engine ended by itself.
		{"two creations that failed, one without an answer of the provider", append(slices.Clone(bad), e("apply_start", "t.new", "create", ""), e("apply_errored", "t.new", "create", "")),
			&engine.Error{Command: "tofu apply", Err: errors.New("exit status 1"), Diagnostics: []tfjson.Diagnostic{
				{Severity: tfjson.DiagnosticSeverityError, Address: "t.bad", Summary: "denied"}, {Severity: tfjson.DiagnosticSeverityError, Address: "t.new", Summary: "Plugin did not respond"},
			}}, []string{"t.new"}},
		{"an update without an answer of the provider", []engine.ApplyEvent{e("apply_start", "t.b", "update", ""), e("apply_errored", "t.b", "update", "")},
			&engine.Error{Command: "tofu apply", Err: errors.New("exit status 1"), Diagnostics: []tfjson.Diagnostic{{Severity: tfjson.DiagnosticSeverityError, Address: "t.b", Summary: "Plugin did not respond"}}}, nil},
		{"creations that failed, and an error without an answer that names no resource", bad,
			&engine.Error{Command: "tofu apply", Err: errors.New("exit status 1"), Diagnostics: []tfjson.Diagnostic{{Severity: tfjson.DiagnosticSeverityError, Summary: "Plugin did not respond"}}}, []string{"t.bad"}},
		// Told to stop, once: a creation that fails from then on is in doubt
		// unless the state has its object.
		{"a creation that failed when the engine had been told to stop", []engine.ApplyEvent{e("apply_start", "t.new", "create", ""), late("t.new")}, failed, []string{"t.new"}},
		{"the same, beside one that failed before", append(slices.Clone(bad), e("apply_start", "t.new", "create", ""), late("t.new")), failed, []string{"t.new"}},
		{"the same, and the state has an object where it had none", []engine.ApplyEvent{e("apply_start", "t.a", "create", ""), late("t.a")}, failed, nil},
		{"a replacement that failed then, and the state has the old object", []engine.ApplyEvent{e("apply_start", "t.old", "create", ""), late("t.old")}, failed, []string{"t.old"}},
		{"a creation that failed, in an engine whose errors alone say that it was told to stop", bad, &engine.Error{Command: "tofu apply", Err: errors.New("exit status 1"), Diagnostics: said, Halted: true}, []string{"t.bad"}},
		// Without a creation there is nothing whose object the state could
		// lack: the delete without an end is in doubt by its own record.
		{"a delete without an end, and no creation", []engine.ApplyEvent{e("apply_start", "t.b", "delete", "id-b")}, killed, nil},
		// Of an engine that did not end by itself, the state can be from
		// before what a creation that failed left.
		{
			"a creation that failed, in an engine that left another without an end",
			[]engine.ApplyEvent{e("apply_start", "t.bad", "create", ""), e("apply_errored", "t.bad", "create", ""), e("apply_start", "t.new", "create", "")}, killed, []string{"t.bad", "t.new"},
		},
		{
			"a creation that failed and began again and ended",
			[]engine.ApplyEvent{e("apply_errored", "t.a", "create", ""), e("apply_start", "t.a", "create", ""), e("apply_complete", "t.a", "create", "id-a"), e("apply_start", "t.new", "create", "")}, killed, []string{"t.new"},
		},
		{"a creation that began again after it had ended", []engine.ApplyEvent{e("apply_complete", "t.a", "create", "id-a"), e("apply_start", "t.a", "create", "")}, killed, []string{"t.a"}},
		{"several, in order", []engine.ApplyEvent{e("apply_start", "t.z", "create", ""), e("apply_complete", "t.new", "create", "id-new"), e("apply_start", "t.m", "create", "")}, killed, []string{"t.m", "t.new", "t.z"}},
		// An engine that ended without an error has written everything,
		// whatever was seen of it.
		{"an engine that ended without an error", []engine.ApplyEvent{e("apply_start", "t.new", "create", ""), e("apply_complete", "t.x", "create", "id-x")}, nil, nil},
	}
	for _, tt := range tests {
		var c creations
		for _, event := range tt.events {
			c.note(event)
		}
		if got, err := c.unknownTo(ours, before, tt.err); err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("%s: %v, %v; want %v", tt.name, got, err, tt.want)
		}
	}
	if _, err := (creations{}).unknownTo([]byte("no state"), nil, killed); err == nil {
		t.Error("a state that cannot be read says nothing, and that is an error")
	}
}

// A replacement that failed after the engine had been told to stop left its
// object if the state has a marked one there that was not there before.
func TestALateReplacementThatLeftAMarkedObject(t *testing.T) {
	st := func(address, status string) []byte {
		return []byte(`{"version":4,"serial":1,"lineage":"l","resources":[{"mode":"managed","type":"t","name":"` + address + `","provider":"p","instances":[{"status":"` + status + `","attributes":{"id":"i"}}]}]}`)
	}
	failed := &engine.Error{Command: "tofu apply", Err: errors.New("exit status 1"), Diagnostics: []tfjson.Diagnostic{{Severity: tfjson.DiagnosticSeverityError, Summary: "execution halted"}}}
	moves := []discover.Move{{From: "t.from", To: "t.x"}}
	for _, tt := range []struct {
		name          string
		before, after []byte
		moves         []discover.Move
		want          []string
	}{
		{"a new marked object", st("x", ""), st("x", "tainted"), nil, nil},
		{"the old object", st("x", ""), st("x", ""), nil, []string{"t.x"}},
		{"a marked object that was marked before", st("x", "tainted"), st("x", "tainted"), nil, []string{"t.x"}},
		{"one that was marked under the address that it was moved from", st("from", "tainted"), st("x", "tainted"), moves, []string{"t.x"}},
	} {
		var c creations
		c.note(engine.ApplyEvent{Type: "apply_start", Address: "t.x", Action: "create"})
		c.note(engine.ApplyEvent{Type: "apply_errored", Address: "t.x", Action: "create", Interrupted: true})
		if err := c.foundMarked(tt.before, tt.moves); err != nil {
			t.Fatal(err)
		}
		if got, err := c.unknownTo(tt.after, map[string]string{"t.x": "old"}, failed); err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("%s: %v, %v; want %v", tt.name, got, err, tt.want)
		}
	}
}
