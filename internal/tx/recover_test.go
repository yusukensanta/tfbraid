package tx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

type fakeEngine bool

func (f fakeEngine) Untested() bool { return bool(f) }
func (f fakeEngine) String() string { return "terraform 9.9.9" }

func TestUntestedEngine(t *testing.T) {
	if untestedEngine(fakeEngine(false), false) != nil || untestedEngine(fakeEngine(true), true) != nil {
		t.Error("a tested or an allowed engine was refused")
	}
	if f := untestedEngine(fakeEngine(true), false); f == nil || f.Code != "UNSUPPORTED" || !strings.Contains(f.Message, "terraform 9.9.9") {
		t.Errorf("%+v", f)
	}
}

func TestJournal(t *testing.T) {
	e := func(typ, address, action, id string) coord.Event {
		ev := coord.Event{Type: typ, Address: address, Action: action, IDValue: id}
		if id != "" {
			ev.IDKey = "id"
		}
		return ev
	}
	got := journal([]coord.Event{
		e("apply_start", "created", "create", ""), e("apply_complete", "created", "create", "new"),
		e("apply_start", "creating", "create", ""),
		e("apply_start", "failed", "create", ""), e("apply_errored", "failed", "create", ""),
		e("apply_start", "updated", "update", "old"), e("apply_complete", "updated", "update", "old"),
		e("apply_start", "updating", "update", "old"),
		e("apply_start", "deleted", "delete", "old"), e("apply_complete", "deleted", "delete", ""),
		e("apply_start", "replaced", "delete", "old"), e("apply_complete", "replaced", "delete", ""),
		e("apply_start", "replaced", "create", ""), e("apply_complete", "replaced", "create", "new"),
		e("apply_start", "replacing", "delete", "old"), e("apply_complete", "replacing", "delete", ""),
		e("apply_start", "replacing", "create", ""),
		e("apply_start", "created first", "create", ""), e("apply_complete", "created first", "create", "new"),
		e("apply_start", "created first", "delete", "old"),
		// A type whose objects have nothing that the engine takes for an ID.
		e("apply_start", "nameless", "create", ""), e("apply_complete", "nameless", "create", ""),
		// A retry that began to create again what an earlier attempt created.
		e("apply_start", "again", "create", ""), e("apply_complete", "again", "create", "first"), e("apply_start", "again", "create", ""),
	})
	want := map[string]journalled{
		"created": {started: true, idKey: "id", id: "new", created: true}, "creating": {started: true, doubt: true},
		"failed": {started: true, doubt: true, errored: true}, "updated": {started: true}, "updating": {started: true},
		"deleted": {started: true}, "replaced": {started: true, idKey: "id", id: "new", created: true},
		"replacing": {started: true, doubt: true}, "created first": {started: true, idKey: "id", id: "new", created: true},
		"nameless": {started: true, doubt: true, created: true},
		"again":    {started: true, idKey: "id", id: "first", doubt: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// begun and complete are the events that the journal has about itself, for
// the attempt at an epoch.
func begun(epoch string) coord.Event {
	return coord.Event{Type: "journal_begun", IDKey: "epoch", IDValue: epoch}
}

func complete(epoch string) coord.Event {
	return coord.Event{Type: "journal_complete", IDKey: "epoch", IDValue: epoch}
}

// Which part of the journal is of the last attempt, and whether that part is
// known to be complete. The mark of one attempt must never count for another.
func TestLastAttempt(t *testing.T) {
	e := func(typ, address, action string) coord.Event {
		return coord.Event{Type: typ, Address: address, Action: action}
	}
	start, end := e("apply_start", "t.a", "create"), e("apply_complete", "t.a", "create")
	other := e("apply_start", "t.b", "create")
	kept := []coord.Event{{Type: "state_base", Address: "t.a", IDValue: "hmac-sha256:00"}, {Type: "state_kept", IDValue: "hmac-sha256:01"}}
	tests := []struct {
		name     string
		events   []coord.Event
		own      int // how many events are of the last attempt
		complete bool
	}{
		{"an empty journal", nil, 0, false},
		// Written by a tfbraid from before the events: nothing says how far
		// it lags behind the engine.
		{"a journal without a beginning", []coord.Event{start, end}, 2, false},
		{"a mark without a beginning", []coord.Event{start, end, complete("1")}, 3, false},
		{"begun, and the process died before any event", []coord.Event{begun("1")}, 0, false},
		{"begun, and the process died during the apply", []coord.Event{begun("1"), start}, 1, false},
		{"begun and complete", []coord.Event{begun("1"), start, end, complete("1")}, 3, true},
		{"complete without an event: the engine had nothing to report", []coord.Event{begun("1"), complete("1")}, 1, true},
		{"complete, and the state was kept afterwards", slices.Concat([]coord.Event{begun("1"), start, end, complete("1")}, kept), 5, true},
		// The retry at epoch 2. The mark of the first attempt says nothing
		// about it, whatever the retry got into the journal.
		{"a retry that died before any event", []coord.Event{begun("1"), start, end, complete("1"), begun("2")}, 0, false},
		{"a retry that died during the apply", []coord.Event{begun("1"), start, end, complete("1"), begun("2"), other}, 1, false},
		{"a retry that is complete", []coord.Event{begun("1"), start, complete("1"), begun("2"), end, complete("2")}, 2, true},
		{"a retry after an attempt that was not complete", []coord.Event{begun("1"), start, begun("3"), end, complete("3")}, 2, true},
		// A process that lost the transaction and is only slow writes its
		// mark after the retry began: it is the mark of its own attempt.
		{"the late mark of an earlier attempt", []coord.Event{begun("1"), start, begun("2"), other, complete("1")}, 2, false},
		{"the late mark of an earlier attempt beside the one of the retry", []coord.Event{begun("1"), begun("2"), complete("2"), complete("1")}, 2, true},
		// Such a process can also open its journal late, and then lose the
		// transaction before it applies anything. Nothing says of which
		// attempt the rest is: not complete.
		{"the late beginning of an earlier attempt", []coord.Event{begun("2"), other, begun("1"), complete("2")}, 1, false},
		// Marks that name no attempt count for none.
		{"a mark without an epoch", []coord.Event{begun("1"), {Type: "journal_complete"}}, 1, false},
		{"marks without an epoch", []coord.Event{{Type: "journal_begun"}, {Type: "journal_complete"}}, 1, false},
		{"a mark with the epoch in another column", []coord.Event{begun("1"), {Type: "journal_complete", IDKey: "id", IDValue: "1"}}, 1, false},
	}
	for _, tt := range tests {
		own, complete := lastAttempt(tt.events)
		if len(own) != tt.own || complete != tt.complete {
			t.Errorf("%s: %d events of the last attempt, complete %t; want %d, %t", tt.name, len(own), complete, tt.own, tt.complete)
		}
	}
}

// settledAt is the event with which recover says that it has settled the
// first n events of a journal, and planned the one with which an attempt says
// that it is about to write an address at which the state has the digest.
func settledAt(n string) coord.Event {
	return coord.Event{Type: "journal_settled", IDKey: "events", IDValue: n}
}

func plannedAt(epoch, address, action, digest string) coord.Event {
	return coord.Event{Type: "write_planned", Address: address, Action: action, IDKey: "before@" + epoch, IDValue: digest}
}

// From which events recover reads what is open: the journal of the last
// attempt, and of the attempts before it the start of a creation that has no
// end, unless a run of recover has settled it since (DESIGN.md 13.7, "The
// last attempt").
func TestUnsettled(t *testing.T) {
	e := func(typ, address, action string) coord.Event {
		return coord.Event{Type: typ, Address: address, Action: action}
	}
	start, update := e("apply_start", "t.a", "create"), e("apply_start", "t.a", "update")
	ended := coord.Event{Type: "apply_complete", Address: "t.a", Action: "create", IDKey: "id", IDValue: "i-1"}
	blank, broke := e("apply_complete", "t.a", "create"), e("apply_errored", "t.a", "create")
	other, failed := e("apply_start", "t.b", "create"), e("apply_errored", "t.b", "create")
	late := e("apply_start", "t.c", "create")
	// What the journal says of an address, as recover takes it.
	open := journalled{started: true, doubt: true}
	created := journalled{started: true, created: true, idKey: "id", id: "i-1"}
	tests := []struct {
		name   string
		events []coord.Event
		want   []coord.Event
		// known is what the journal says of the creations, read from want.
		known map[string]journalled
	}{
		{"an empty journal", nil, nil, nil},
		// From before journal_begun: nothing tells the attempts apart.
		{"a journal without a beginning is read whole", []coord.Event{start, ended, other}, []coord.Event{start, ended, other}, map[string]journalled{"t.a": created, "t.b": open}},
		{
			"such a journal with a mark of recover is read whole, too", []coord.Event{start, settledAt("1"), other}, []coord.Event{start, settledAt("1"), other},
			map[string]journalled{"t.a": open, "t.b": open},
		},
		{
			"what such a tfbraid wrote before the first attempt that opened its journal is read whole",
			[]coord.Event{start, ended, other, begun("2"), late}, []coord.Event{start, ended, other, late}, map[string]journalled{"t.a": created, "t.b": open, "t.c": open},
		},
		{
			"one attempt", []coord.Event{begun("1"), start, other, failed}, []coord.Event{start, other, failed},
			map[string]journalled{"t.a": open, "t.b": {started: true, doubt: true, errored: true}},
		},
		// The first case of issue 100: recover settled the creation that the
		// first attempt began, and the retry updates the object.
		{
			"a retry after recover settled what the first attempt began",
			[]coord.Event{begun("1"), start, settledAt("2"), begun("3"), update}, []coord.Event{settledAt("2"), update}, map[string]journalled{"t.a": {started: true}},
		},
		// No run of recover was in between: the first attempt ended by itself,
		// with a creation that its engine began and never ended. Nobody has
		// looked for that object.
		{
			"a retry after an attempt that ended by itself with a creation open",
			[]coord.Event{begun("1"), start, complete("1"), begun("2"), update}, []coord.Event{start, update}, map[string]journalled{"t.a": open},
		},
		{
			"the same, and the retry did nothing at the address",
			[]coord.Event{begun("1"), start, complete("1"), begun("2"), complete("2")}, []coord.Event{start, complete("2")}, map[string]journalled{"t.a": open},
		},
		// What an earlier attempt ended is in the state as its engine left it,
		// or as recover found it: its ID is not read again, nor its error.
		{
			"a retry after an attempt whose creations ended",
			[]coord.Event{begun("1"), start, ended, other, failed, complete("1"), begun("2"), late}, []coord.Event{late}, map[string]journalled{"t.c": open},
		},
		{
			"a creation that an earlier attempt began again after it had ended",
			[]coord.Event{begun("1"), start, ended, start, begun("2")}, []coord.Event{start}, map[string]journalled{"t.a": open},
		},
		{
			"two attempts that ended by themselves",
			[]coord.Event{begun("1"), start, begun("2"), other, begun("3"), late}, []coord.Event{start, other, late},
			map[string]journalled{"t.a": open, "t.b": open, "t.c": open},
		},
		{
			"recover settled the first of them",
			[]coord.Event{begun("1"), start, settledAt("2"), begun("3"), other, begun("4"), late}, []coord.Event{settledAt("2"), other, late},
			map[string]journalled{"t.b": open, "t.c": open},
		},
		// Only the end of a creation says anything about a creation: the
		// second attempt found the address in the state and updated it.
		{
			"an update of a later attempt does not end the creation that an earlier one left open",
			[]coord.Event{begun("1"), start, begun("2"), update, e("apply_complete", "t.a", "update"), e("apply_errored", "t.a", "update"), begun("3")},
			[]coord.Event{start}, map[string]journalled{"t.a": open},
		},
		// And only a creation that ended with its ID stands in the place of
		// one that an earlier attempt left open: that ID says which object is
		// the new one. A later creation that failed, or ended without an ID,
		// says nothing about what the first one left.
		{
			"a creation of a later attempt that failed does not end the one that an earlier attempt left open",
			[]coord.Event{begun("1"), start, complete("1"), begun("2"), start, broke, complete("2"), begun("3"), complete("3")},
			[]coord.Event{start, complete("3")}, map[string]journalled{"t.a": open},
		},
		{
			"nor does one that ended without an ID",
			[]coord.Event{begun("1"), start, begun("2"), start, blank, begun("3")}, []coord.Event{start}, map[string]journalled{"t.a": open},
		},
		{
			"a creation of a later attempt that ended with its ID stands in its place",
			[]coord.Event{begun("1"), start, begun("2"), start, ended, begun("3")}, nil, nil,
		},
		{
			"the later attempt left its own creation open as well",
			[]coord.Event{begun("1"), start, begun("2"), start, begun("3")}, []coord.Event{start}, map[string]journalled{"t.a": open},
		},
		// The mark says how many events recover had read. What a process that
		// had lost the transaction appended while recover worked, or after
		// it, is not among them, wherever the mark came to stand, and no
		// attempt that ended by itself wrote it: all of it is read.
		{
			"a start that came in while recover worked",
			[]coord.Event{begun("1"), start, late, settledAt("2"), begun("3")}, []coord.Event{late, settledAt("2")}, map[string]journalled{"t.c": open},
		},
		{
			"a start that came in after recover had ended",
			[]coord.Event{begun("1"), start, settledAt("2"), late, begun("3")}, []coord.Event{settledAt("2"), late}, map[string]journalled{"t.c": open},
		},
		// The end of a creation that recover had settled without it, by
		// learning from the provider that there was no object yet: the ID is
		// a fact, and the start is read with its end.
		{
			"an end with an ID that came in after recover had settled its start",
			[]coord.Event{begun("1"), start, settledAt("2"), ended, begun("3"), complete("3")},
			[]coord.Event{start, settledAt("2"), ended, complete("3")}, map[string]journalled{"t.a": created},
		},
		{
			"an error that came in after recover had settled its start",
			[]coord.Event{begun("1"), start, settledAt("2"), broke, begun("3"), complete("3")},
			[]coord.Event{start, settledAt("2"), broke, complete("3")}, map[string]journalled{"t.a": {started: true, doubt: true, errored: true}},
		},
		{
			"a start and its end that came in after recover had ended",
			[]coord.Event{begun("1"), settledAt("1"), start, ended, begun("3"), complete("3")},
			[]coord.Event{settledAt("1"), start, ended, complete("3")}, map[string]journalled{"t.a": created},
		},
		// An end in the journal of an attempt that has no start there is not
		// known to be of that attempt, which would have committed its object.
		{
			"an end with an ID in an attempt that did not begin the creation",
			[]coord.Event{begun("1"), start, settledAt("2"), begun("3"), ended, complete("3"), begun("4")},
			[]coord.Event{start, settledAt("2"), ended}, map[string]journalled{"t.a": created},
		},
		{
			"an end with an ID that closes what an earlier attempt left open, in an attempt that did not begin it",
			[]coord.Event{begun("1"), start, begun("2"), ended, begun("3")}, []coord.Event{start, ended}, map[string]journalled{"t.a": created},
		},
		// Recover wrote its mark and did not get to end the transaction: the
		// next run reads what came after the events of the first.
		{
			"a second run of recover",
			[]coord.Event{begun("1"), start, settledAt("2"), late}, []coord.Event{settledAt("2"), late}, map[string]journalled{"t.c": open},
		},
		{
			"a second run of recover, and the end of what the first settled has come in",
			[]coord.Event{begun("1"), start, settledAt("2"), ended}, []coord.Event{start, settledAt("2"), ended}, map[string]journalled{"t.a": created},
		},
		{"the larger of two marks counts", []coord.Event{begun("1"), start, settledAt("2"), settledAt("1"), begun("3")}, []coord.Event{settledAt("2"), settledAt("1")}, nil},
		// A mark cannot speak of what follows it, and one that names no number
		// of events counts for nothing.
		{"a mark that names more events than precede it", []coord.Event{begun("1"), start, settledAt("9"), begun("3")}, []coord.Event{start}, map[string]journalled{"t.a": open}},
		{"a mark without a number", []coord.Event{begun("1"), start, settledAt(""), begun("3")}, []coord.Event{start}, map[string]journalled{"t.a": open}},
		{"a mark with a negative number", []coord.Event{begun("1"), start, settledAt("-1"), begun("3")}, []coord.Event{start}, map[string]journalled{"t.a": open}},
		{
			"a mark with the number in another column", []coord.Event{begun("1"), start, {Type: "journal_settled", IDKey: "epoch", IDValue: "2"}, begun("3")},
			[]coord.Event{start}, map[string]journalled{"t.a": open},
		},
	}
	for _, tt := range tests {
		got := unsettled(tt.events)
		if len(got) != len(tt.want) || len(got) > 0 && !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s:\ngot  %+v\nwant %+v", tt.name, got, tt.want)
		}
		known := journal(got)
		delete(known, "") // what the journal says about itself
		if len(known) != len(tt.known) || len(known) > 0 && !reflect.DeepEqual(known, tt.known) {
			t.Errorf("%s: the journal says\ngot  %+v\nwant %+v", tt.name, known, tt.known)
		}
	}
}

// What the last attempt said that it was about to write, and when that list
// counts (DESIGN.md 13.7, "The last attempt").
func TestPlanOfLast(t *testing.T) {
	e := func(typ, address, action string) coord.Event {
		return coord.Event{Type: typ, Address: address, Action: action}
	}
	start := e("apply_start", "t.a", "create")
	tests := []struct {
		name   string
		events []coord.Event
		listed bool
		before map[string]string
	}{
		{"an empty journal", nil, false, nil},
		{"a journal without a beginning", []coord.Event{plannedAt("1", "t.a", "create", ""), start}, false, nil},
		// Written by a tfbraid from before the list.
		{"an attempt that says nothing of its plan", []coord.Event{begun("1"), start, complete("1")}, false, nil},
		{
			"an attempt that says what it planned", []coord.Event{begun("1"), plannedAt("1", "t.a", "create", ""), plannedAt("1", "t.r", "replace", "r0"), start},
			true, map[string]string{"t.a": "", "t.r": "r0"},
		},
		{
			"a retry: its own list counts, not the one of the first attempt",
			[]coord.Event{begun("1"), plannedAt("1", "t.a", "create", ""), plannedAt("1", "t.r", "replace", "r0"), start, complete("1"), begun("2"), plannedAt("2", "t.r", "replace", "r1")},
			true, map[string]string{"t.r": "r1"},
		},
		{
			"a retry of a tfbraid from before the list, after an attempt with one",
			[]coord.Event{begun("1"), plannedAt("1", "t.a", "create", ""), start, complete("1"), begun("2"), start}, false, nil,
		},
		// A process that had lost the transaction opened its journal late:
		// the list after it is its own, and the retry may have planned more.
		{
			"the late beginning of an earlier attempt",
			[]coord.Event{begun("2"), plannedAt("2", "t.a", "create", ""), start, begun("1"), plannedAt("1", "t.b", "create", "")}, false, nil,
		},
		{"a second beginning at one epoch", []coord.Event{begun("1"), plannedAt("1", "t.a", "create", ""), begun("1"), plannedAt("1", "t.b", "create", "")}, false, nil},
		{"a beginning that names no epoch", []coord.Event{{Type: "journal_begun"}, plannedAt("1", "t.a", "create", "")}, false, nil},
		// Such a process opened its journal in time and wrote its list late,
		// into the journal of the retry. Its events name its own epoch, and
		// are not of the retry: they give no digest, and put no address on
		// the list.
		{
			"the late list of an earlier attempt",
			[]coord.Event{begun("2"), begun("3"), plannedAt("3", "t.r", "replace", "r1"), plannedAt("2", "t.a", "create", ""), plannedAt("2", "t.r", "replace", "r0")},
			true, map[string]string{"t.r": "r1"},
		},
		{"nothing but the late list of an earlier attempt", []coord.Event{begun("2"), begun("3"), plannedAt("2", "t.a", "create", "")}, false, nil},
		{"an event that names no epoch", []coord.Event{begun("1"), {Type: "write_planned", Address: "t.a", Action: "create", IDKey: "before"}}, false, nil},
		{"an event that names no digest column", []coord.Event{begun("1"), {Type: "write_planned", Address: "t.a", Action: "create"}}, false, nil},
	}
	for _, tt := range tests {
		plan := planOfLast(tt.events)
		if plan.listed != tt.listed || len(plan.before) != len(tt.before) || len(tt.before) > 0 && !reflect.DeepEqual(plan.before, tt.before) {
			t.Errorf("%s: listed %t with %v, want %t with %v", tt.name, plan.listed, plan.before, tt.listed, tt.before)
		}
		for address := range tt.before {
			if !plan.wrote(address) {
				t.Errorf("%s: %s is on the list and was not planned", tt.name, address)
			}
		}
		if plan.wrote("t.none") {
			t.Errorf("%s: an address that is not on the list counts as planned", tt.name)
		}
	}
}

// Which planned creations may have happened although the journal has no
// event of them, given the records, the journal, and the state: DESIGN.md
// 13.7, "A creation without an event".
func TestUnjournalled(t *testing.T) {
	e := func(typ, address, action string) coord.Event {
		return coord.Event{Type: typ, Address: address, Action: action}
	}
	w := func(address, action, before, after, outcome string) coord.Write {
		return coord.Write{Address: address, Action: action, BeforeDigest: before, AfterDigest: after, Outcome: outcome, RollbackClass: "reversible"}
	}
	unknown := journalled{doubt: true, unseen: unseenUnknown}
	applied := journalled{started: true, created: true, doubt: true, unseen: unseenApplied}
	failed := journalled{started: true, doubt: true, errored: true, unseen: unseenFailed}
	doubt := journalled{started: true, doubt: true, unseen: unseenDoubt}
	// What the journal of an attempt has beside the marks: t.seen began,
	// t.done ended, and of t.half only the delete of a replacement is there.
	acted := []coord.Event{
		e("apply_start", "t.seen", "create"), e("apply_complete", "t.done", "create"),
		e("apply_start", "t.half", "delete"), e("apply_complete", "t.half", "delete"),
		e("apply_start", "t.upd", "update"), e("apply_errored", "t.err", "create"),
	}
	died := slices.Concat([]coord.Event{begun("1")}, acted)
	ended := slices.Concat(died, []coord.Event{complete("1")})
	// The state that recover works with: nothing at the addresses of the
	// creations, and the old object where one is replaced.
	state := map[string]string{"t.half": "h0", "t.repl": "r0", "t.upd": "u0", "t.del": "d0"}
	tests := []struct {
		name    string
		records []coord.Write
		events  []coord.Event
		state   map[string]string
		want    map[string]journalled
	}{
		{
			"a process that died: every creation without an event may have begun",
			[]coord.Write{
				w("t.new", "create", "", "", ""), w("t.repl", "replace", "r0", "", ""), w("t.half", "replace", "h0", "", ""),
				w("t.seen", "create", "", "", ""), w("t.done", "create", "", "", ""), w("t.err", "create", "", "", ""),
				// Nothing is created by these, and they are read again.
				w("t.upd", "update", "u0", "", ""), w("t.del", "delete", "d0", "", ""), w("t.gone", "forget", "g0", "", ""), w("t.imp", "import", "", "", ""),
			},
			died, state,
			// The error of a create without its start is no start: the
			// object may exist as after any create that failed.
			map[string]journalled{"t.new": unknown, "t.repl": unknown, "t.half": unknown, "t.err": unknown},
		},
		{
			"the same journal, known to be complete: what has no start was not begun",
			[]coord.Write{w("t.new", "create", "", "", ""), w("t.repl", "replace", "r0", "", ""), w("t.half", "replace", "h0", "", ""), w("t.seen", "create", "", "", "")},
			ended, state, map[string]journalled{},
		},
		{
			"a journal of a tfbraid from before the marks is not known to be complete",
			[]coord.Write{w("t.new", "create", "", "", ""), w("t.seen", "create", "", "", "")},
			acted, state, map[string]journalled{"t.new": unknown},
		},
		{
			"a retry that died: the mark of the first attempt does not count, nor do its events",
			[]coord.Write{
				// The first attempt created t.seen and t.done, and they are in
				// the state. The retry did not plan them again.
				w("t.seen", "create", "", "s1", "applied"), w("t.done", "create", "", "n1", "applied"),
				// It planned these, and its journal has nothing of them.
				w("t.new", "create", "", "", ""), w("t.err", "replace", "", "", ""),
			},
			slices.Concat(ended, []coord.Event{begun("2")}),
			map[string]string{"t.seen": "s1", "t.done": "n1", "t.err": "e1"},
			map[string]journalled{"t.new": unknown, "t.err": unknown},
		},
		{
			"a retry that is complete",
			[]coord.Write{w("t.seen", "create", "", "s1", "applied"), w("t.new", "create", "", "", ""), w("t.err", "replace", "", "", "")},
			slices.Concat(ended, []coord.Event{begun("2"), complete("2")}),
			map[string]string{"t.seen": "s1", "t.err": "e1"}, map[string]journalled{},
		},
		{
			"the state has the object: pushed by the apply, or imported by an earlier run of recover",
			[]coord.Write{w("t.new", "create", "", "", ""), w("t.said", "create", "", "private", "applied"), w("t.doubt", "create", "", "", "in_doubt")},
			[]coord.Event{begun("1")},
			map[string]string{"t.new": "n1", "t.said": "s1", "t.doubt": "d1"}, map[string]journalled{},
		},
		{
			// With a deposed object at the address before, or the old object
			// of a replacement, an object in the state says nothing by
			// itself. What it says about a replacement when it is compared
			// with the digest from before is in TestJournalAndState.
			"an object that the state had before does not settle a creation",
			[]coord.Write{w("t.deposed", "create", "x0", "", ""), w("t.repl", "replace", "r0", "", ""), w("t.moved", "replace", "m0", "", "")},
			[]coord.Event{begun("1")},
			map[string]string{"t.deposed": "x0", "t.repl": "r0", "t.moved": "m1"},
			map[string]journalled{"t.deposed": unknown, "t.repl": unknown, "t.moved": unknown},
		},
		{
			"what the apply recorded stands in for the events, whatever the journal says of itself",
			[]coord.Write{
				// The backend refused the push: the state has not what the
				// apply left.
				w("t.new", "create", "", "private", "applied"), w("t.repl", "replace", "r0", "private", "applied"),
				w("t.broke", "create", "", "marked", "failed"), w("t.open", "create", "", "", "in_doubt"),
				// It saw that these did not begin, or failed without an object.
				w("t.not", "create", "", "", "not_started"), w("t.none", "create", "", "", "failed"),
				// The state has what it left there.
				w("t.there", "replace", "p0", "p1", "applied"), w("t.marked", "replace", "q0", "q1", "failed"),
			},
			[]coord.Event{begun("1"), complete("1")},
			map[string]string{"t.repl": "r0", "t.there": "p1", "t.marked": "q1"},
			map[string]journalled{"t.new": applied, "t.repl": applied, "t.broke": failed, "t.open": doubt},
		},
		{
			"the same records with a journal that is not complete",
			[]coord.Write{
				w("t.new", "create", "", "private", "applied"), w("t.broke", "create", "", "marked", "failed"), w("t.open", "create", "", "", "in_doubt"),
				w("t.not", "create", "", "", "not_started"), w("t.there", "replace", "p0", "p1", "applied"),
			},
			[]coord.Event{begun("1")}, map[string]string{"t.there": "p1"},
			// What an earlier run of recover left in doubt for want of the
			// mark stays so, with the same reason.
			map[string]journalled{"t.new": applied, "t.broke": failed, "t.open": unknown},
		},
		{
			// recover -show does not read the state.
			"without the state, nothing counts as being in it",
			[]coord.Write{
				w("t.new", "create", "", "", ""), w("t.said", "create", "", "private", "applied"), w("t.none", "create", "", "", "failed"),
				w("t.not", "create", "", "", "not_started"), w("t.seen", "create", "", "", ""),
			},
			died, nil, map[string]journalled{"t.new": unknown, "t.said": applied, "t.none": failed},
		},
		{"a transaction without records", nil, died, state, map[string]journalled{}},
		{
			// The third case of issue 100. The first attempt created t.done
			// and t.seen and the transaction was PARTIAL, so the state had
			// them. The retry says what it planned, and they are not on its
			// list: it did nothing there, and an object that the state has no
			// more was deleted since. What the retry did plan is in doubt as
			// before, and so is what was recorded as in doubt before it.
			"a retry that did not plan an address whose object is gone since",
			[]coord.Write{
				w("t.seen", "create", "", "s1", "applied"), w("t.done", "replace", "n0", "n1", "applied"), w("t.err", "create", "", "e1", "failed"),
				w("t.open", "create", "", "", "in_doubt"), w("t.blank", "create", "", "", ""),
				w("t.new", "create", "", "", ""), w("t.again", "create", "", "private", "applied"),
			},
			slices.Concat(ended, []coord.Event{begun("2"), plannedAt("2", "t.new", "create", ""), plannedAt("2", "t.again", "create", "")}),
			map[string]string{},
			map[string]journalled{"t.open": unknown, "t.blank": unknown, "t.new": unknown, "t.again": applied},
		},
		{
			"the same, and the journal of the retry is complete",
			[]coord.Write{
				w("t.seen", "create", "", "s1", "applied"), w("t.done", "replace", "n0", "n1", "applied"), w("t.err", "create", "", "e1", "failed"),
				w("t.open", "create", "", "", "in_doubt"), w("t.blank", "create", "", "", ""),
				w("t.new", "create", "", "", ""), w("t.again", "create", "", "private", "applied"),
			},
			slices.Concat(ended, []coord.Event{begun("2"), plannedAt("2", "t.new", "create", ""), plannedAt("2", "t.again", "create", ""), complete("2")}),
			map[string]string{},
			map[string]journalled{"t.open": doubt, "t.again": applied},
		},
		{
			// Without the list nothing says that the retry did not plan them:
			// it may have lived to record, with a state that was not taken.
			"the same records after a retry of a tfbraid from before the list",
			[]coord.Write{w("t.seen", "create", "", "s1", "applied"), w("t.done", "replace", "n0", "n1", "applied"), w("t.err", "create", "", "e1", "failed")},
			slices.Concat(ended, []coord.Event{begun("2")}), map[string]string{},
			map[string]journalled{"t.seen": applied, "t.done": applied, "t.err": failed},
		},
		{
			// A list after the late beginning of an attempt that had lost the
			// transaction is not the list of the attempt that applied.
			"the same records, and the list is not known to be of the last attempt",
			[]coord.Write{w("t.seen", "create", "", "s1", "applied")},
			slices.Concat([]coord.Event{begun("3")}, acted, []coord.Event{begun("2"), plannedAt("2", "t.new", "create", "")}), map[string]string{},
			map[string]journalled{"t.seen": applied},
		},
		{
			// recover -show does not read the state, and does not list what
			// the last attempt did not plan either.
			"a retry that did not plan an address, and the state was not looked at",
			[]coord.Write{w("t.seen", "create", "", "s1", "applied"), w("t.new", "create", "", "", "")},
			slices.Concat(ended, []coord.Event{begun("2"), plannedAt("2", "t.new", "create", "")}), nil,
			map[string]journalled{"t.new": unknown},
		},
	}
	for _, tt := range tests {
		// A journal with a second beginning is of a transaction that was
		// retried.
		attempts := 0
		for _, e := range tt.events {
			if e.Type == "journal_begun" {
				attempts++
			}
		}
		if got := unjournalled(tt.records, tt.events, tt.state, attempts > 1); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s:\ngot  %+v\nwant %+v", tt.name, got, tt.want)
		}
	}
}

// What the state says about a creation that the journal leaves open, given
// its record and the digest of what the state has at the address: DESIGN.md
// 13.7, "The state decides first".
func TestSettledByState(t *testing.T) {
	w := func(action, before, after, outcome string) coord.Write {
		return coord.Write{Address: "t.x", Action: action, BeforeDigest: before, AfterDigest: after, Outcome: outcome, RollbackClass: "lossy"}
	}
	// What the journal of a retry says that the state had when it began.
	const address = "t.x"
	retry := func(before string) lastPlan {
		return lastPlan{listed: true, before: map[string]string{address: before}}
	}
	// A retry that says what it planned, and did not plan the address; and
	// one by a tfbraid from before that list.
	elsewhere, silent := lastPlan{listed: true, before: map[string]string{"t.other": "o1"}}, lastPlan{}
	tests := []struct {
		name    string
		record  coord.Write
		now     string
		retried bool
		plan    lastPlan
		want    bool
	}{
		{"another object than before the transaction", w("replace", "x0", "", ""), "x1", false, silent, true},
		// The old object is still there. Whether a new one exists beside it,
		// as after create_before_destroy, nobody knows.
		{"the object from before", w("replace", "x0", "", ""), "x0", false, silent, false},
		// The old object is gone, and that says nothing about the new one.
		{"nothing", w("replace", "x0", "", ""), "", false, silent, false},
		// The digest in the record is from before the first attempt, and the
		// state has what an earlier attempt left: here the marked object of a
		// creation that failed, at an address that had nothing before. Without
		// the digest of the retry, nothing says what the state had when the
		// retry began.
		{"a retry of a tfbraid from before the digest of an attempt, and the state has what an earlier attempt left", w("replace", "", "", ""), "x1", true, silent, false},
		{"such a retry, where the state had another object before the transaction", w("replace", "x0", "", ""), "x1", true, silent, false},
		// With it, a retry is settled as a first attempt is, by its own
		// digest and not by the one of the record.
		{"a retry, and the state has what it had when the retry began", w("replace", "", "", ""), "x1", true, retry("x1"), false},
		{"a retry, and the state has another object than when the retry began", w("replace", "", "", ""), "x2", true, retry("x1"), true},
		{"a retry, and the state has what it had before the transaction, which the retry did not find", w("replace", "x0", "", ""), "x0", true, retry("x1"), true},
		{"a retry, and the state has nothing", w("replace", "x0", "", ""), "", true, retry("x1"), false},
		{"a retry that did not plan the address", w("replace", "x0", "", "in_doubt"), "x2", true, elsewhere, false},
		// A first attempt goes by its record, whatever a journal says.
		{"a first attempt goes by its record", w("replace", "x0", "", ""), "x1", false, retry("x1"), true},
		// A run of recover from before it left such an address alone read the
		// old object again, committed what it read, and recorded that.
		{"what an earlier run left in doubt there", w("replace", "x0", "x0-read-again", "in_doubt"), "x0-read-again", false, silent, false},
		{"written since an earlier run left it in doubt", w("replace", "x0", "x0-read-again", "in_doubt"), "x1", false, silent, true},
		{"written since an earlier run left it in doubt with nothing there", w("replace", "x0", "", "in_doubt"), "x1", false, silent, true},
		{"what an earlier run left in doubt there, of a retry", w("replace", "x0", "x1-read-again", "in_doubt"), "x1-read-again", true, retry("x1"), false},
		// The apply lived to record, the backend refused its state, and a
		// person put the new object there.
		{"recorded as applied, and the state has the object from before", w("replace", "x0", "private", "applied"), "x0", false, silent, false},
		{"recorded as applied, and the state has another object", w("replace", "x0", "private", "applied"), "x1", false, silent, true},
		// A create where the state had nothing before the transaction: any
		// object was put there since, by the attempt, by recover, or by a
		// person.
		{"a create, and the state has an object", w("create", "", "", ""), "x1", false, silent, true},
		{"a create, and the state has nothing", w("create", "", "", ""), "", false, silent, false},
		{"a create that was left in doubt, and the state has an object", w("create", "", "", "in_doubt"), "x1", false, silent, true},
		{"a create that the apply recorded, and the state has an object", w("create", "", "private", "applied"), "x1", false, silent, true},
		// A retry that found nothing in the state: the same.
		{"a create of a retry that found nothing, and the state has an object", w("create", "", "", ""), "x1", true, retry(""), true},
		// A retry that found an entry in the state had read its object again
		// and found none, or it would not have planned a creation. If recover
		// reads that object after all, the entry is the one that the retry
		// found, and says nothing about the creation that the retry began.
		{"a create of a retry, and the state has the entry that the retry found", w("create", "", "", ""), "x1", true, retry("x1"), false},
		{"a create of a retry, and the state has another object than the retry found", w("create", "", "", ""), "x2", true, retry("x1"), true},
		// The retry did not plan the address: the creation in doubt is older
		// than the retry, which did nothing there.
		{"a create that the retry did not plan, and the state has an object", w("create", "", "", "in_doubt"), "x1", true, elsewhere, true},
		// A retry by a tfbraid from before the list: nothing says what it
		// found, and nothing settles its creation.
		{"a create of a retry that does not say what it found, and the state has an object", w("create", "", "", ""), "x1", true, silent, false},
		// Only a replacement has an object before and another one after.
		{"a create beside a deposed object", w("create", "x0", "", ""), "x1", false, silent, false},
		{"an update", w("update", "x0", "", ""), "x1", false, silent, false},
		{"a delete", w("delete", "x0", "", ""), "x1", false, silent, false},
	}
	for _, tt := range tests {
		if got := settledByState(tt.record, tt.now, "", originOf(tt.record, tt.plan, tt.retried)); got != tt.want {
			t.Errorf("%s: %t, want %t", tt.name, got, tt.want)
		}
	}
	// A replacement of an object that the plan moved to the address: the row
	// says that the state had nothing there, and the journal of the attempt
	// has the digest of the object that was moved, without the key of its
	// instance. Another object than that one settles it, and the moved object
	// under its new address does not, whoever put it there.
	moved := w("replace", "", "", "")
	for _, tt := range []struct {
		name        string
		record      coord.Write
		now, object string
		retried     bool
		plan        lastPlan
		want        bool
	}{
		{"the state has nothing at the new address", moved, "", "", false, retry("k0"), false},
		{"the state has another object than the one that was moved", moved, "x1", "k1", false, retry("k0"), true},
		{"the state has the object that was moved, under its new key", moved, "x0", "k0", false, retry("k0"), false},
		{"the state has the object that was moved, in an instance without a key", moved, "k0", "k0", false, retry("k0"), false},
		{"a retry whose plan moved the object, and the state has another", moved, "x1", "k1", true, retry("k0"), true},
		{"a retry whose plan moved the object, and the state has that object", moved, "x0", "k0", true, retry("k0"), false},
		{"left in doubt with nothing there, and a person put the new object there", w("replace", "", "", "in_doubt"), "x1", "k1", false, retry("k0"), true},
		// A journal from before the digest of a moved object: nothing says
		// what was replaced, and nothing settles it.
		{"the journal has no list", moved, "x1", "k1", false, silent, false},
		{"the journal says that nothing was there", moved, "x1", "k1", false, retry(""), false},
		{"a retry whose journal says that nothing was there", moved, "x1", "k1", true, retry(""), false},
	} {
		if got := settledByState(tt.record, tt.now, tt.object, originOf(tt.record, tt.plan, tt.retried)); got != tt.want {
			t.Errorf("a replacement of a moved object: %s: %t, want %t", tt.name, got, tt.want)
		}
	}
}

// Where recover leaves a write in doubt at the new address of a moved object
// that still exists, it writes nothing at either address.
func TestHeldBackMoved(t *testing.T) {
	moved := map[string]string{"t.new": "t.old", "t.gone[0]": "t.gone", "t.sure": "t.was"}
	after := []string{"t.new", "t.sure", "t.plain"}
	digests := map[string]string{"t.new": "", "t.gone[0]": "", "t.plain": "p1"}
	held := map[string]string{"t.plain": "p1"}
	origins := heldBackMoved(held, []string{"t.new", "t.gone[0]", "t.plain"}, after, moved, digests)
	if !slices.Equal(origins, []string{"t.old"}) || len(held) != 2 || held["t.plain"] != "p1" {
		t.Errorf("origins %q, held %v", origins, held)
	}
	if d, ok := held["t.new"]; !ok || d != "" {
		t.Errorf("the new address: %q, %t", d, ok)
	}
}

func TestMayMove(t *testing.T) {
	claim := func(key footprint.Key) []footprint.Claim {
		return []footprint.Claim{{Key: footprint.Addr("t.a"), Mode: footprint.Write}, {Key: key, Mode: footprint.Write}}
	}
	for _, tt := range []struct {
		name string
		tx   registry.Tx
		want bool
	}{
		{"a change of the whole state", registry.Tx{Kind: "change", Claims: claim(footprint.All)}, true},
		{"a change beside others", registry.Tx{Kind: "change", Claims: claim(footprint.Addr("t.b"))}, false},
		{"a repair of the state", registry.Tx{Kind: "repair", Claims: claim(footprint.Addr("t.b"))}, true},
		{"a rollback of the whole state", registry.Tx{Kind: "rollback", Claims: claim(footprint.All)}, true},
	} {
		if got := mayMove(tt.tx); got != tt.want {
			t.Errorf("%s: %t", tt.name, got)
		}
	}
}

// What recover knows about the written addresses before it looks at anything
// real: the journal, the planned creations that it has no event of, and what
// the state settles of the replacements among both.
func TestJournalAndState(t *testing.T) {
	e := func(typ, address, action string) coord.Event {
		return coord.Event{Type: typ, Address: address, Action: action}
	}
	w := func(address, action, before, after, outcome string) coord.Write {
		return coord.Write{Address: address, Action: action, BeforeDigest: before, AfterDigest: after, Outcome: outcome, RollbackClass: "lossy"}
	}
	unknown := journalled{doubt: true, unseen: unseenUnknown}
	settled := journalled{settled: true}
	ended := coord.Event{Type: "apply_complete", Address: "t.known", Action: "create", IDKey: "id", IDValue: "i-1"}
	// The journal of an attempt that died: the destroy of t.half ended, the
	// creation of t.open began, that of t.blank ended without telling an ID,
	// and that of t.known ended with one. t.begun is created where there was
	// nothing, and its creation began.
	died := []coord.Event{
		begun("1"),
		e("apply_start", "t.half", "delete"), e("apply_complete", "t.half", "delete"),
		e("apply_start", "t.open", "create"), e("apply_start", "t.begun", "create"),
		e("apply_start", "t.blank", "create"), e("apply_complete", "t.blank", "create"),
		e("apply_start", "t.known", "create"), ended,
	}
	records := []coord.Write{
		w("t.none", "replace", "n0", "", ""), w("t.half", "replace", "h0", "", ""), w("t.open", "replace", "o0", "", ""),
		w("t.blank", "replace", "b0", "", ""), w("t.known", "replace", "k0", "", ""),
		w("t.new", "create", "", "", ""), w("t.begun", "create", "", "", ""), w("t.deposed", "create", "x0", "", ""), w("t.upd", "update", "u0", "", ""),
	}
	// What the journal alone says, whatever the state has.
	half := journalled{started: true}
	open := journalled{started: true, doubt: true}
	blank := journalled{started: true, doubt: true, created: true}
	known := journalled{started: true, created: true, idKey: "id", id: "i-1"}
	tests := []struct {
		name    string
		records []coord.Write
		events  []coord.Event
		state   map[string]string
		retried bool
		want    map[string]journalled
	}{
		{
			"the state has what it had before the transaction: every creation that the journal leaves open stays open",
			records, died,
			map[string]string{"t.none": "n0", "t.half": "h0", "t.open": "o0", "t.blank": "b0", "t.known": "k0", "t.deposed": "x0", "t.upd": "u0"}, false,
			map[string]journalled{
				"t.none": unknown, "t.half": unknown, "t.open": open, "t.blank": blank, "t.known": known,
				"t.new": unknown, "t.begun": open, "t.deposed": unknown,
			},
		},
		{
			"the state has other objects: the creations are settled, whatever the journal has of them short of the ID",
			records, died,
			map[string]string{
				"t.none": "n1", "t.half": "h1", "t.open": "o1", "t.blank": "b1", "t.known": "k1",
				"t.new": "c1", "t.begun": "g1", "t.deposed": "x1", "t.upd": "u1",
			}, false,
			map[string]journalled{
				"t.none": settled, "t.half": settled, "t.open": {started: true, settled: true}, "t.blank": {started: true, settled: true},
				// The journal names the new object, and the ID decides.
				"t.known": known,
				// A create where there was nothing, with a start and no end.
				// The one without an event, t.new, is not listed at all.
				"t.begun": {started: true, settled: true},
				// An address that had an object before is asked about in this
				// way only if it is replaced.
				"t.deposed": unknown,
			},
		},
		{
			"the state has nothing where the old objects were: gone, and nothing is known of the new ones",
			records, died, map[string]string{"t.upd": "u0"}, false,
			map[string]journalled{
				"t.none": unknown, "t.half": unknown, "t.open": open, "t.blank": blank, "t.known": known,
				"t.new": unknown, "t.begun": open, "t.deposed": unknown,
			},
		},
		{
			// The journal does not say what the retry found in the state: a
			// tfbraid from before that list wrote it. The state has what the
			// attempts before left, and nothing says that an object in it is
			// not one of those.
			"a retry that does not say what it found: the state settles neither a replacement nor a creation",
			records, died,
			map[string]string{"t.none": "n1", "t.half": "h1", "t.open": "o1", "t.blank": "b1", "t.known": "k1", "t.new": "c1", "t.begun": "g1"}, true,
			map[string]journalled{
				"t.none": unknown, "t.half": unknown, "t.open": open, "t.blank": blank, "t.known": known,
				"t.new": unknown, "t.begun": open, "t.deposed": unknown,
			},
		},
		{
			// A retry plans a creation where its own reading finds no object.
			// Where the state had nothing either, an object in it now was put
			// there since. Where the state had an entry, which the retry read
			// again and did not find, that entry settles nothing if recover
			// reads the object after all: only another one does.
			"a retry that says what it found: a creation is settled by another object than that",
			[]coord.Write{w("t.new", "create", "", "", ""), w("t.begun", "create", "", "", ""), w("t.flap", "create", "", "", ""), w("t.back", "create", "", "", ""), w("t.swap", "create", "", "", "")},
			[]coord.Event{
				begun("1"), begun("2"), plannedAt("2", "t.new", "create", ""), plannedAt("2", "t.begun", "create", "g1"), plannedAt("2", "t.flap", "create", "f1"),
				plannedAt("2", "t.back", "create", "k1"), plannedAt("2", "t.swap", "create", "s1"),
				e("apply_start", "t.begun", "create"), e("apply_start", "t.swap", "create"),
			},
			map[string]string{"t.new": "c1", "t.begun": "g1", "t.flap": "f1", "t.back": "k2", "t.swap": "s2"}, true,
			map[string]journalled{"t.begun": open, "t.flap": unknown, "t.swap": {started: true, settled: true}},
		},
		{
			// The engine ended, every event is there, and a replacement has
			// none: it was not begun, and another content of the state, such
			// as what the plan of the apply read, does not make it done.
			"a journal that is known to be complete: what has no event was not begun, whatever the state has",
			records[:2], []coord.Event{begun("1"), e("apply_start", "t.half", "delete"), e("apply_complete", "t.half", "delete"), complete("1")},
			map[string]string{"t.none": "n1", "t.half": "h1"}, false,
			map[string]journalled{"t.half": half},
		},
		{
			"what earlier runs recorded",
			[]coord.Write{
				// Left in doubt, and the state has what it had then.
				w("t.none", "replace", "n0", "n0", "in_doubt"), w("t.open", "replace", "o0", "o0-read", "in_doubt"),
				// Left in doubt, and written since.
				w("t.half", "replace", "h0", "h0", "in_doubt"), w("t.blank", "replace", "b0", "", "in_doubt"),
				// Settled by an earlier run, and as it left it.
				w("t.done", "replace", "d0", "d1", "failed"),
			},
			died,
			map[string]string{"t.none": "n0", "t.open": "o0-read", "t.half": "h1", "t.blank": "b1", "t.done": "d1"}, false,
			map[string]journalled{
				"t.none": unknown, "t.open": open, "t.half": settled, "t.blank": {started: true, settled: true},
				"t.known": known, "t.begun": open,
			},
		},
		{
			// Issue 100: a retry has its own digest of what the state had
			// when it began, in its journal. t.none and t.open are replaced
			// by the retry, and the state has other objects than then. t.half
			// has what it had then, t.blank nothing, and t.known was not
			// planned by the retry: its digest is not known.
			"a retry that says what the state had when it began: the state settles a replacement as on a first attempt",
			records[:5],
			slices.Concat([]coord.Event{begun("1"), e("apply_start", "t.none", "create"), settledAt("2"), begun("3"),
				plannedAt("3", "t.none", "replace", "n1"), plannedAt("3", "t.half", "replace", "h1"), plannedAt("3", "t.open", "replace", "o1"), plannedAt("3", "t.blank", "replace", "b1")}, died[1:]),
			map[string]string{"t.none": "n2", "t.half": "h1", "t.open": "o2", "t.known": "k2"}, true,
			map[string]journalled{"t.none": settled, "t.half": unknown, "t.open": {started: true, settled: true}, "t.blank": blank, "t.known": known, "t.begun": open},
		},
		{
			// A process that had lost the transaction wrote its list late,
			// into the journal of the retry. The retry did not plan t.none:
			// the digest of the other attempt is not its own.
			"the late list of an earlier attempt gives no digest",
			records[:1],
			[]coord.Event{begun("1"), e("apply_start", "t.none", "create"), complete("1"), begun("2"), begun("3"), plannedAt("3", "t.upd", "update", "u0"), plannedAt("2", "t.none", "replace", "n1")},
			map[string]string{"t.none": "n2"}, true,
			map[string]journalled{"t.none": unknown},
		},
		{
			"the state was not looked at",
			records[:3], died, nil, false,
			map[string]journalled{"t.none": unknown, "t.half": unknown, "t.open": open, "t.blank": blank, "t.known": known, "t.begun": open},
		},
	}
	for _, tt := range tests {
		got := journalAndState(tt.records, tt.events, tt.state, nil, tt.retried)
		// Without what the journal says about itself, which has no address.
		delete(got, "")
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s:\ngot  %+v\nwant %+v", tt.name, got, tt.want)
		}
	}
}

// When a marked object in the state is what a creation that failed left
// there, so that nothing of that creation is in doubt: DESIGN.md 13.7, "A
// creation without a recorded end".
func TestOwnMark(t *testing.T) {
	w := func(before, after, outcome string) coord.Write {
		return coord.Write{Address: "t.x", Action: "replace", BeforeDigest: before, AfterDigest: after, Outcome: outcome, RollbackClass: "lossy"}
	}
	retry := func(before string) lastPlan { return lastPlan{listed: true, before: map[string]string{"t.x": before}} }
	elsewhere, silent := lastPlan{listed: true, before: map[string]string{"t.other": "o1"}}, lastPlan{}
	tests := []struct {
		name     string
		record   coord.Write
		recorded bool
		retried  bool
		plan     lastPlan
		now      string
		want     bool
	}{
		// A first attempt goes by the digest of its record.
		{"a first attempt, and the state has another object than before the transaction", w("x0", "", ""), true, false, silent, "x1", true},
		{"a first attempt where nothing was before", coord.Write{Address: "t.x", Action: "create", RollbackClass: "reversible"}, true, false, silent, "x1", true},
		// A replacement where nothing was replaced an object that the plan
		// had moved to the address, and a journal from before the digest of
		// such an object does not say which it was.
		{"a first attempt that replaced a moved object, and the journal does not say which", w("", "", ""), true, false, silent, "x1", false},
		{"a first attempt that replaced a moved object, and its journal says nothing was there", w("", "", ""), true, false, retry(""), "x1", false},
		// The object was marked before the transaction, which was to replace
		// it: that mark is not of this creation.
		{"a first attempt, and the state has the marked object from before the transaction", w("x0", "", ""), true, false, silent, "x0", false},
		// A retry goes by the digest in its journal.
		{"a retry, and the state has the marked object that the retry found", w("", "", ""), true, true, retry("x1"), "x1", false},
		{"a retry, and the state has another marked object than the retry found", w("", "", ""), true, true, retry("x1"), "x2", true},
		{"a retry that does not say what it found", w("", "", ""), true, true, silent, "x2", false},
		{"a retry that did not plan the address", w("", "", ""), true, true, elsewhere, "x2", false},
		// The attempt lived to record, after its engine had ended and its
		// state was pushed: the creation failed and left what the state has,
		// which can be what the attempt found.
		{"a retry that recorded the creation as failed, with what the state has", w("", "x1", "failed"), true, true, retry("x1"), "x1", true},
		{"a first attempt that recorded the creation as failed, with what the state has", w("x0", "x0", "failed"), true, false, silent, "x0", true},
		{"a retry that recorded the creation as failed, and the state has not what it recorded", w("", "private", "failed"), true, true, retry("x1"), "x1", false},
		// What an engine that did not end by itself left is recorded as in
		// doubt, and a run of recover that left it in doubt recorded the same.
		{"recorded as in doubt, with what the state has", w("", "x1", "in_doubt"), true, true, retry("x1"), "x1", false},
		{"recorded as applied, with what the state has", w("", "x1", "applied"), true, true, retry("x1"), "x1", false},
		// A transaction without rows, of a tfbraid from before them: nothing
		// says what was there, and the mark decides alone, as it always did.
		{"a transaction without a record", coord.Write{}, false, false, silent, "x1", true},
		{"a retried transaction without a record", coord.Write{}, false, true, silent, "x1", true},
	}
	for _, tt := range tests {
		if got := ownMark(tt.record, tt.recorded, originOf(tt.record, tt.plan, tt.retried), tt.now, ""); got != tt.want {
			t.Errorf("%s: %t, want %t", tt.name, got, tt.want)
		}
	}
	// The journal of the attempt has the digest of the object that its plan
	// moved to the address, without the key of its instance. The state has
	// that object again if it has that digest, by address or without the key.
	for _, tt := range []struct {
		name        string
		retried     bool
		now, object string
		want        bool
	}{
		{"the state has another marked object than the one that was moved", false, "x1", "k1", true},
		{"the state has the object that was moved, under the key of its new instance", false, "x1", "k0", false},
		{"the state has the object that was moved, and the instance has no key", false, "k0", "k0", false},
		{"a retry, and the state has another marked object than the one that it moved", true, "x1", "k1", true},
		{"a retry, and the state has the object that it moved", true, "x1", "k0", false},
	} {
		if got := ownMark(w("", "", ""), true, originOf(w("", "", ""), retry("k0"), tt.retried), tt.now, tt.object); got != tt.want {
			t.Errorf("%s: %t, want %t", tt.name, got, tt.want)
		}
	}
}

// Where recover leaves an address in doubt and the state has an object that
// still exists, it writes nothing (DESIGN.md 13.7).
func TestHeldBack(t *testing.T) {
	digests := map[string]string{"t.old": "o0", "t.gone": "g0", "t.new": "", "t.fine": "f0"}
	before := []string{"t.old", "t.gone", "t.fine"}
	// Reading again found t.gone gone, and t.fine is not in doubt. At t.new
	// the state had nothing, and what was imported there is not in doubt
	// either: only what is committed counts.
	after := []string{"t.old", "t.fine", "t.new"}
	got := heldBack([]string{"t.old", "t.gone", "t.new"}, before, after, digests)
	if want := map[string]string{"t.old": "o0"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := heldBack(nil, before, after, digests); len(got) != 0 {
		t.Errorf("nothing in doubt: %v", got)
	}
}

// recover -show says what the log knows and what it does not: a creation
// without a start is listed unless the journal is known to be complete.
func TestShown(t *testing.T) {
	e := func(typ, address, action string) coord.Event {
		return coord.Event{Type: typ, Address: address, Action: action}
	}
	tx := registry.Tx{ID: "T", Status: registry.Quarantined}
	for _, a := range []string{"t.new", "t.open", "t.done", "t.upd"} {
		tx.Claims = append(tx.Claims, footprint.Claim{Key: footprint.Addr(a), Mode: footprint.Write})
	}
	records := []coord.Write{
		{Address: "t.new", Action: "create"}, {Address: "t.open", Action: "create"}, {Address: "t.done", Action: "create"}, {Address: "t.upd", Action: "update", BeforeDigest: "u0"},
	}
	acted := []coord.Event{
		begun("1"), e("apply_start", "t.open", "create"), e("apply_start", "t.done", "create"),
		{Type: "apply_complete", Address: "t.done", Action: "create", IDKey: "id", IDValue: "i-1"},
	}
	written := writtenAddresses(tx)

	died := shown(tx, written, records, acted)
	if died.Code != "IN_DOUBT" || !died.Blocking || !reflect.DeepEqual(died.Addresses, []string{"t.new", "t.open"}) ||
		!reflect.DeepEqual(died.NextActions, []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", "T"}}}) {
		t.Errorf("%+v", died)
	}
	for _, part := range []string{
		"The transaction is QUARANTINED.", "Of the 4 resources that it was to change, the journal has a start for 2.",
		"The journal is not known to be complete", "a resource without a start may have been changed all the same",
		"for 1 the journal has a start and no end, and for 1 it has no event that says whether the creation began",
	} {
		if !strings.Contains(died.Message, part) {
			t.Errorf("the message lacks %q: %s", part, died.Message)
		}
	}

	ended := shown(tx, written, records, append(slices.Clone(acted), complete("1")))
	if !reflect.DeepEqual(ended.Addresses, []string{"t.open"}) || !strings.Contains(ended.Message, "The apply recorded that its journal is complete: what has no start in it was not begun.") ||
		!strings.Contains(ended.Message, "for 1 the journal has a start and no end.") || strings.Contains(ended.Message, "not known") {
		t.Errorf("%+v", ended)
	}

	// A PARTIAL transaction ended its attempt, and what it did is in the
	// state: nothing is added to what the journal has an open creation of.
	tx.Status = registry.Partial
	partial := shown(tx, written, records, acted)
	if !reflect.DeepEqual(partial.Addresses, []string{"t.open"}) || !strings.Contains(partial.Message, "The transaction is PARTIAL.") ||
		!strings.Contains(partial.Message, "What it did is in the state.") || strings.Contains(partial.Message, "complete") {
		t.Errorf("%+v", partial)
	}
	// A retry that died. What the first attempt created and recorded is not
	// listed for want of an event in the journal of the retry: the journal
	// of the first attempt has its end.
	tx.Status = registry.Quarantined
	retried := append(slices.Clone(acted), complete("1"), begun("2"))
	records[2].Outcome, records[2].AfterDigest = "applied", "hmac-sha256:01"
	if again := shown(tx, written, records, retried); !reflect.DeepEqual(again.Addresses, []string{"t.new", "t.open"}) {
		t.Errorf("%+v", again)
	}
	// Recorded as created, with no end anywhere in the journal: listed.
	records[0].Outcome, records[0].AfterDigest = "applied", "hmac-sha256:02"
	if again := shown(tx, written, records, append(slices.Clone(retried), complete("2"))); !reflect.DeepEqual(again.Addresses, []string{"t.new", "t.open"}) {
		t.Errorf("%+v", again)
	}
	tx.Status = registry.Partial
	// What a run of recover has settled is not listed again: the creation of
	// t.open began in the first attempt, recover settled it, and the journal
	// says so. Without that mark it is listed, after a retry as well.
	records[0].Outcome, records[0].AfterDigest = "", ""
	settled := slices.Concat(acted, []coord.Event{settledAt("4")})
	if after := shown(tx, written, records, settled); after.Addresses != nil || !strings.Contains(after.Message, "the journal has a start for 2.") {
		t.Errorf("%+v", after)
	}
	// Recover recorded that the object exists, and the retry says that it
	// planned t.new only.
	tx.Status = registry.Quarantined
	records[1].Outcome, records[1].AfterDigest = "applied", "hmac-sha256:03"
	if again := shown(tx, written, records, append(settled, begun("3"), plannedAt("3", "t.new", "create", ""))); !reflect.DeepEqual(again.Addresses, []string{"t.new"}) {
		t.Errorf("%+v", again)
	}
	records[1].Outcome, records[1].AfterDigest = "", ""
	if again := shown(tx, written, records, append(slices.Clone(acted), complete("1"), begun("2"))); !reflect.DeepEqual(again.Addresses, []string{"t.new", "t.open"}) {
		t.Errorf("%+v", again)
	}
	tx.Status = registry.Partial
	// A PARTIAL transaction whose apply recorded a creation as in doubt
	// itself, and whose journal has no start of it: an apply of a tfbraid
	// that ended PARTIAL after the output of its engine was cut. What it did
	// is in the state, and this is not.
	cut := []coord.Write{{Address: "t.new", Action: "create", Outcome: "in_doubt"}, {Address: "t.open", Action: "create", Outcome: "not_started"}}
	if listed := shown(tx, written, cut, []coord.Event{begun("1"), plannedAt("1", "t.new", "create", "")}); !reflect.DeepEqual(listed.Addresses, []string{"t.new"}) ||
		!strings.Contains(listed.Message, "for 1 it has no event that says whether the creation began") {
		t.Errorf("%+v", listed)
	}
	// Nothing to list is no list.
	if none := shown(tx, written, records[3:], nil); none.Addresses != nil || !strings.Contains(none.Message, "the journal has a start for 0.") {
		t.Errorf("%+v", none)
	}
}

// dies applies the branch and stops like a process that is killed when the
// engine has ended: nothing is committed, and its private state is gone.
func (f *applyFixture) dies(opt ApplyOptions) (id string) {
	f.t.Helper()
	done := make(chan struct{})
	opt.died = runtime.Goexit
	go func() {
		defer close(done)
		Apply(ctx, opt)
	}()
	<-done
	reg, _, err := f.c.Load(ctx)
	if err != nil || len(reg.Txs) != 1 || reg.Txs[0].Status != registry.Applying {
		f.t.Fatalf("registry after the death: %+v, %v", reg.Txs, err)
	}
	return reg.Txs[0].ID
}

func (f *applyFixture) recover(id string, later time.Duration) (report.Report, error) {
	return Recover(ctx, RecoverOptions{
		Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Now: func() time.Time { return time.Now().Add(later) },
	})
}

// doubtAbout returns what a report of recover says about an address that it
// leaves in doubt, and whether it does. The reasons of a finding are numbered
// in the order of its addresses, and name none: an address is data of a
// report, and no part of a message (DESIGN.md 13.10).
func doubtAbout(rep report.Report, address string) (why string, doubt bool) {
	for _, fd := range rep.Findings {
		at := slices.Index(fd.Addresses, address)
		if fd.Code != "IN_DOUBT" || at < 0 {
			continue
		}
		_, why, _ = strings.Cut(fd.Message, fmt.Sprintf("(%d) ", at+1))
		if next := strings.Index(why, fmt.Sprintf("; (%d) ", at+2)); next >= 0 {
			why = why[:next]
		}
		why, _, _ = strings.Cut(why, ". Look for them")
		return why, true
	}
	return "", false
}

// settledMarks returns how often the journal of a transaction says that
// recover has settled it.
func settledMarks(t *testing.T, c coord.Coordinator, tx string) (n int) {
	t.Helper()
	events, err := c.Events(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Type == "journal_settled" {
			n++
		}
	}
	return n
}

func createdID(t *testing.T, c coord.Coordinator, tx, address string) string {
	t.Helper()
	events, err := c.Events(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Type == "apply_complete" && e.Address == address && e.Action == "create" {
			return e.IDValue
		}
	}
	t.Fatalf("no create of %s in %+v", address, events)
	return ""
}

const twoNew = `resource "terraform_data" "ok" { input = "ok1" }
resource "terraform_data" "bad" { input = "bad1" }
`

func TestRecoverAfterDeath(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	before := f.state()
	id := f.dies(f.options("pr"))
	if got := f.state(); got != before {
		t.Fatalf("the dead process left something in the state: %s", got)
	}
	created := createdID(t, f.c, id, "terraform_data.ok")

	if _, err := f.recover(id, 0); err == nil || !strings.Contains(err.Error(), "APPLYING") {
		t.Errorf("recovering a transaction with a live lease: %v", err)
	}
	planned := f.recorded(id)
	for name, w := range planned {
		if w.Outcome != "" || w.AfterDigest != "" || (w.BeforeDigest == "") != (name != "d") {
			t.Fatalf("%s: the dead process recorded %+v", name, w)
		}
	}
	// If the log cannot take how the writes went, recover says so and does not
	// end the transaction: the state is safe, and it is run again.
	_, err := Recover(ctx, RecoverOptions{
		Dir: f.root, Engine: f.bin, Coordinator: &forgetful{Coordinator: f.c, fails: []int{1}}, TxID: id,
		Now: func() time.Time { return time.Now().Add(10 * time.Minute) },
	})
	if err == nil || !strings.Contains(err.Error(), "could not be recorded") || f.status(id) != registry.Quarantined {
		t.Fatalf("recover without a log for the writes: %v, status %s", err, f.status(id))
	}
	if got := f.attribute("ok", "id"); got != created {
		t.Errorf("the state was not made safe first: ok has ID %q, the created object has %q", got, created)
	}
	if got := f.recorded(id); !reflect.DeepEqual(got, planned) {
		t.Errorf("recorded %+v", got)
	}
	rep, err := f.recover(id, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// The objects that were created are in the state again, under the IDs
	// that the journal recorded. Their attributes come with the retry.
	if got := f.attribute("ok", "id"); got != created {
		t.Errorf("ok has ID %q, the created object has %q", got, created)
	}
	// The log says how the writes went, and what the state has there now.
	// What was there before the transaction stays on record.
	for name, w := range f.recorded(id) {
		if w.Outcome != "applied" || w.AfterDigest != f.digest(name) || w.BeforeDigest != planned[name].BeforeDigest {
			t.Errorf("%s after recover: recorded %+v, the state has %q", name, w, f.digest(name))
		}
	}
	if rep.Transaction.Status != "PARTIAL" || rep.Result != report.NeedsAttention || rep.Findings[0].Code != "PARTIAL_APPLY" ||
		rep.Findings[0].NextActions[0].Action != "retry" {
		t.Errorf("%+v %+v", rep, rep.Findings)
	}
	if f.status(id) != registry.Partial {
		t.Errorf("status = %s", f.status(id))
	}

	// The retry finishes the same transaction, and creates nothing twice.
	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	if got := f.attribute("ok", "id"); got != created {
		t.Errorf("ok was created again: ID %q, was %q", got, created)
	}
	if got := f.state(); !strings.Contains(got, "d=d1") || !strings.Contains(got, "ok=ok1") || !strings.Contains(got, "bad=bad1") {
		t.Errorf("state: %s", got)
	}
	for _, w := range again.Writes {
		if w.Action == "create" {
			t.Errorf("the retry creates %s", w.Address)
		}
	}
	// The retry continues the record. Before the transaction there was no ok
	// and no bad, whatever recover put into the state.
	for name, w := range f.recorded(id) {
		if w.Outcome != "applied" || w.AfterDigest != f.digest(name) || w.BeforeDigest != planned[name].BeforeDigest {
			t.Errorf("%s after the retry: recorded %+v, the state has %q", name, w, f.digest(name))
		}
	}
}

// dropping loses the record of one event, as when the coordinator cannot be
// reached at that moment.
type dropping struct {
	coord.Coordinator
	typ, address string
}

func (d *dropping) AppendEvent(ctx context.Context, id string, e coord.Event) error {
	if e.Type == d.typ && e.Address == d.address {
		return errors.New("not reachable")
	}
	return d.Coordinator.AppendEvent(ctx, id, e)
}

func TestRecoverLeavesDoubtToAPerson(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"new.tf": twoNew})
	opt := f.options("pr")
	opt.Coordinator = &dropping{f.c, "apply_complete", "terraform_data.bad"}
	id := f.dies(opt)

	rep, err := f.recover(id, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	fd := rep.Findings[0]
	if rep.Result != report.NeedsAttention || fd.Code != "IN_DOUBT" || strings.Join(fd.Addresses, " ") != "terraform_data.bad" ||
		fd.NextActions[0].Action != "ask_human" || f.status(id) != registry.Quarantined {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	// The process that held it is shut out, should it wake up: it must not
	// record an end for what a person is now looking at.
	reg, _, _ := f.c.Load(ctx)
	if _, err := registry.Advance(reg, id, 1, registry.Committed, time.Now(), registry.DefaultOptions()); !errors.Is(err, registry.ErrStaleEpoch) {
		t.Errorf("the old holder can still finish the transaction: %v", err)
	}
	// What is known was recovered all the same.
	if got := f.attribute("ok", "id"); got == "" || f.attribute("bad", "id") != "" {
		t.Errorf("state: ok has ID %q, bad has ID %q", got, f.attribute("bad", "id"))
	}
	// The log says which write is in doubt, and how the other one went.
	inDoubt := func(when string) {
		t.Helper()
		recorded := f.recorded(id)
		if w := recorded["bad"]; w.Outcome != "in_doubt" || w.AfterDigest != "" || w.BeforeDigest != "" {
			t.Errorf("%s: bad: recorded %+v", when, w)
		}
		if w := recorded["ok"]; w.Outcome != "applied" || w.AfterDigest == "" || w.AfterDigest != f.digest("ok") {
			t.Errorf("%s: ok: recorded %+v, the state has %q", when, w, f.digest("ok"))
		}
	}
	inDoubt("after recover")
	// A run that leaves something in doubt has not settled the journal, and
	// does not say that it has.
	if n := settledMarks(t, f.c, id); n != 0 {
		t.Errorf("the journal says %d times that it is settled, with a creation in doubt", n)
	}
	// The old holder cannot replace that either, with what it believes.
	believed := []coord.Write{{Address: "terraform_data.bad", Action: "create", RollbackClass: "reversible", Outcome: "applied"}}
	if err := f.c.RecordWrites(ctx, id, 1, believed); !errors.Is(err, coord.ErrStaleEpoch) {
		t.Errorf("the old holder can still record its writes: %v", err)
	}
	inDoubt("after the old holder woke up")
	// Nobody else gets the resource while it is in doubt.
	if rep := f.apply(f.options("pr")); rep.Result != report.Blocked {
		t.Errorf("%+v", rep)
	}
	if rep, err := f.recover(id, 10*time.Minute); err != nil || rep.Findings[0].Code != "IN_DOUBT" {
		t.Errorf("a second run: %+v, %v", rep, err)
	}
	inDoubt("after a second run")
	released, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Release: true})
	if err != nil || released.Transaction.Status != "LANDED" || f.status(id) != registry.Landed {
		t.Errorf("%+v, %v", released, err)
	}
	// The person has dealt with it. tfbraid has not seen how, so the log goes
	// on saying that it does not know.
	inDoubt("after the release")
	if n := settledMarks(t, f.c, id); n != 0 {
		t.Errorf("the journal says %d times that it is settled, after a release", n)
	}
}

// ofEngine reports whether an event is one that the engine reported: the
// start, the end, or the error of an action. The others are what the journal
// says about itself and what an attempt says that it is about to write, both
// stored before the engine starts or after it has ended.
func ofEngine(e coord.Event) bool { return strings.HasPrefix(e.Type, "apply_") }

// ofActions returns the events that describe an action of the engine, without
// those that the journal has about itself and about what an attempt planned.
func ofActions(events []coord.Event) (out []coord.Event) {
	for _, e := range events {
		if ofEngine(e) {
			out = append(out, e)
		}
	}
	return out
}

// deaf takes no event of the engine, as when the coordinator cannot be
// reached while the engine runs, or when the process dies before the first
// event is stored. What the journal says about itself, and about what the
// attempt is about to write, is taken: that is stored before the engine runs.
type deaf struct{ coord.Coordinator }

func (d deaf) AppendEvent(ctx context.Context, id string, e coord.Event) error {
	if ofEngine(e) {
		return errors.New("not reachable")
	}
	return d.Coordinator.AppendEvent(ctx, id, e)
}

// The mark of one attempt says nothing about the next (DESIGN.md 13.7). A
// first attempt fails part way and ends by itself, with a journal that is
// complete. The retry dies, and the journal has no event of it. What the
// retry was to create may exist all the same: recover must not read the
// complete journal of the first attempt as the journal of the retry.
func TestRecoverDoesNotTakeTheMarkOfAnEarlierAttempt(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("bad", map[string]string{"bad.tf": strings.Replace(failing, "%d", "3", 1)})
	first := f.apply(f.options("bad"))
	if first.Transaction.Status != "PARTIAL" {
		t.Fatalf("%+v %+v", first, first.Findings)
	}
	id := first.Transaction.ID
	events, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, complete := lastAttempt(events); !complete {
		t.Fatalf("the journal of an attempt that ended by itself is not complete: %+v", events)
	}
	created := f.attribute("ok", "id")

	// The pull request is fixed, and gets one more resource.
	f.run(f.repo, "git", "checkout", "-q", "bad")
	f.commit(map[string]string{"bad.tf": strings.Replace(failing, "%d", "0", 1) + `resource "terraform_data" "late" { input = "late1" }` + "\n"})
	f.run(f.repo, "git", "checkout", "-q", "main")
	opt := f.options("bad")
	opt.Coordinator = deaf{f.c}
	if again := f.dies(opt); again != id {
		t.Fatalf("the retry is transaction %s, not %s", again, id)
	}
	after, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	// All that the journal has of the retry is that it began, what it was
	// approved for, and what it was about to write: the replacement of the
	// object that the first attempt left marked, with the digest of that
	// object, and the new resource. Nothing of an engine.
	own, complete := lastAttempt(after)
	if len(ofActions(own)) != 0 || len(own) != 3 || own[0].Type != eventApprovalChecked || own[0].Address != "" || complete ||
		!reflect.DeepEqual(after[len(events)], begunAt(after[len(events)], "2")) {
		t.Fatalf("the journal after the retry: %+v", after[len(events):])
	}
	if plan := planOfLast(after); !plan.listed || !reflect.DeepEqual(plan.before, map[string]string{"terraform_data.bad": f.digest("bad"), "terraform_data.late": ""}) || f.digest("bad") == "" {
		t.Fatalf("what the retry said that it was about to write: %+v", plan)
	}
	planned := f.recorded(id)
	if planned["bad"].Action != "replace" || planned["bad"].Outcome != "" || planned["late"].Action != "create" || planned["late"].Outcome != "" || planned["ok"].Outcome != "applied" {
		t.Fatalf("recorded %+v", planned)
	}

	// Both creations of the retry are left to a person: the new resource, and
	// the replacement of the object that the first attempt left marked.
	rep, log := f.recoverLogged(id)
	if rep.Result != report.NeedsAttention || len(rep.Findings) != 1 || rep.Findings[0].Code != "IN_DOUBT" || f.status(id) != registry.Quarantined ||
		!reflect.DeepEqual(rep.Findings[0].Addresses, []string{"terraform_data.bad", "terraform_data.late"}) {
		t.Fatalf("%+v %+v\n%s", rep, rep.Findings, log)
	}
	for _, address := range rep.Findings[0].Addresses {
		if why, _ := doubtAbout(rep, address); !strings.HasPrefix(why, unseenUnknown) || !strings.Contains(log, address+" is in doubt: "+unseenUnknown) {
			t.Errorf("the report does not say why %s is in doubt: %s", address, rep.Findings[0].Message)
		}
	}
	recorded := f.recorded(id)
	if recorded["bad"].Outcome != "in_doubt" || recorded["late"].Outcome != "in_doubt" || recorded["ok"].Outcome != "applied" {
		t.Errorf("recorded %+v", recorded)
	}
	// What the first attempt created is untouched, and nothing of the retry
	// is in the state.
	if got := f.state(); f.attribute("ok", "id") != created || !strings.Contains(got, "bad=ok1tainted") || f.attribute("late", "id") != "" {
		t.Errorf("state: %s, ok has ID %q, was %q", got, f.attribute("ok", "id"), created)
	}
	// The report says what the state has at the address of the replacement,
	// and how another object there settles it: the journal of the retry has
	// the digest of what the state had when the retry began.
	bad, _ := doubtAbout(rep, "terraform_data.bad")
	late, _ := doubtAbout(rep, "terraform_data.late")
	if message := rep.Findings[0].Message; bad != unseenUnknown+stillEarlier || late != unseenUnknown ||
		!strings.Contains(message, "(2) "+unseenUnknown+". Look for them") || !strings.Contains(message, settleAdvice) {
		t.Errorf("the report: %s", message)
	}
	// Nothing was written, so a second run finds what the first found.
	if again, _ := f.recoverLogged(id); len(again.Findings) != 1 || !reflect.DeepEqual(again.Findings[0].Addresses, rep.Findings[0].Addresses) {
		t.Fatalf("a second recover, nothing done: %+v", again.Findings)
	}

	// A person puts an object into the state at the address of the new
	// resource. Where the state had nothing when the retry planned, that
	// settles the creation. The replacement is still in doubt: the state has
	// what it had when the retry began.
	f.byHand("bad", "terraform_data.late", "late-by-hand")
	rep, log = f.recoverLogged(id)
	if len(rep.Findings) != 1 || rep.Findings[0].Code != "IN_DOUBT" || f.status(id) != registry.Quarantined ||
		!reflect.DeepEqual(rep.Findings[0].Addresses, []string{"terraform_data.bad"}) {
		t.Fatalf("after a person put an object at one address: %+v %+v\n%s", rep, rep.Findings, log)
	}
	recorded = f.recorded(id)
	if recorded["bad"].Outcome != "in_doubt" || recorded["late"].Outcome != "applied" || !strings.Contains(f.state(), "bad=ok1tainted") || f.attribute("late", "id") != "late-by-hand" {
		t.Errorf("recorded %+v; the state has %s and %q", recorded, f.state(), f.attribute("late", "id"))
	}

	// The person puts the new object into the state in the place of the
	// marked one. The digest in the record is from before the first attempt,
	// when the state had nothing there, and says nothing about the retry; the
	// one in the journal of the retry does: the state has another object than
	// when the retry began, and that settles the replacement (DESIGN.md 13.7,
	// "The state decides first").
	f.byHand("bad", "terraform_data.bad", "bad-by-hand")
	rep, log = f.recoverLogged(id)
	recorded = f.recorded(id)
	if _, doubt := doubtAbout(rep, "terraform_data.bad"); doubt || f.status(id) != registry.Partial || len(rep.Findings) != 1 || rep.Findings[0].Code != "PARTIAL_APPLY" ||
		recorded["bad"].Outcome == "in_doubt" || recorded["bad"].AfterDigest != f.digest("bad") || recorded["bad"].BeforeDigest != "" ||
		f.attribute("bad", "id") != "bad-by-hand" || f.attribute("late", "id") != "late-by-hand" {
		t.Fatalf("after a person put the new object in the place of the marked one: transaction %s, recorded %+v, %+v\n%s", f.status(id), recorded, rep.Findings, log)
	}
	// The retry finishes the transaction with those objects, and creates
	// nothing.
	again := f.apply(f.options("bad"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("the retry: %+v %+v", again, again.Findings)
	}
	for _, w := range again.Writes {
		if w.Action == "create" || w.Action == "replace" {
			t.Errorf("the retry: %s %s", w.Address, w.Action)
		}
	}
	if f.attribute("bad", "id") != "bad-by-hand" || f.attribute("late", "id") != "late-by-hand" || f.attribute("ok", "id") != created {
		t.Errorf("the objects are not the ones that were there: %q, %q, %q", f.attribute("bad", "id"), f.attribute("late", "id"), f.attribute("ok", "id"))
	}
}

// byHand does what a person does who has found the new object: with the
// configuration of the pull request checked out, the object that the state
// has at the address is taken out of it, and the one with the ID is imported
// in its place. The transaction holds the address meanwhile.
func (f *applyFixture) byHand(head, address, id string) {
	f.t.Helper()
	f.run(f.repo, "git", "checkout", "-q", head)
	if f.attribute(strings.TrimPrefix(address, "terraform_data."), "id") != "" {
		f.run(f.root, f.bin, "state", "rm", address)
	}
	if id != "" {
		f.run(f.root, f.bin, "import", address, id)
	}
	f.run(f.repo, "git", "checkout", "-q", "main")
}

// A person who finds the object of a creation that the journal has no event
// of puts it into the state. The state then has an object where there was
// none before the transaction, which settles the creation: a second run of
// recover no longer leaves it in doubt, and records that it was created.
func TestRecoverTakesWhatAPersonImported(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"new.tf": twoNew})
	opt := f.options("pr")
	opt.Coordinator = deaf{f.c}
	id := f.dies(opt)
	doubtful := func(want ...string) report.Report {
		t.Helper()
		rep, log := f.recoverLogged(id)
		var got []string
		if len(rep.Findings) > 0 && rep.Findings[0].Code == "IN_DOUBT" {
			got = rep.Findings[0].Addresses
		}
		if !reflect.DeepEqual(got, want) || (f.status(id) == registry.Quarantined) != (want != nil) {
			t.Fatalf("in doubt: %v, want %v; status %s\n%+v\n%s", got, want, f.status(id), rep.Findings, log)
		}
		return rep
	}
	// The person imports with the configuration of the pull request, while
	// the transaction holds the address.
	byHand := func(name string) {
		t.Helper()
		f.run(f.repo, "git", "checkout", "-q", "pr")
		f.run(f.root, f.bin, "import", "terraform_data."+name, name+"-by-hand")
		f.run(f.repo, "git", "checkout", "-q", "main")
	}

	doubtful("terraform_data.bad", "terraform_data.ok")
	byHand("bad")
	doubtful("terraform_data.ok")
	recorded := f.recorded(id)
	if w := recorded["bad"]; w.Outcome != "applied" || w.BeforeDigest != "" || w.AfterDigest != f.digest("bad") || w.AfterDigest == "" {
		t.Errorf("bad: recorded %+v", w)
	}
	if w := recorded["ok"]; w.Outcome != "in_doubt" || w.AfterDigest != "" {
		t.Errorf("ok: recorded %+v", w)
	}
	byHand("ok")
	rep := doubtful()
	if rep.Transaction.Status != "PARTIAL" || rep.Findings[0].Code != "PARTIAL_APPLY" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	for name, w := range f.recorded(id) {
		if w.Outcome != "applied" || w.AfterDigest != f.digest(name) {
			t.Errorf("%s: recorded %+v", name, w)
		}
	}
	// The retry gives the objects their attributes and creates nothing.
	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	for _, w := range again.Writes {
		if w.Action == "create" {
			t.Errorf("the retry creates %s", w.Address)
		}
	}
	if f.attribute("bad", "id") != "bad-by-hand" || f.attribute("ok", "id") != "ok-by-hand" {
		t.Errorf("the objects are not the ones that were imported: %s, %s", f.attribute("bad", "id"), f.attribute("ok", "id"))
	}
}

// begunAt returns the event with which the journal of the attempt at an
// epoch begins, at the time of e.
func begunAt(e coord.Event, epoch string) coord.Event {
	b := begun(epoch)
	b.At = e.At
	return b
}

// epochs notes the epochs at which writes are recorded.
type epochs struct {
	coord.Coordinator
	recorded []int64
}

func (c *epochs) RecordWrites(ctx context.Context, id string, epoch int64, writes []coord.Write) error {
	c.recorded = append(c.recorded, epoch)
	return c.Coordinator.RecordWrites(ctx, id, epoch, writes)
}

// A person releases a transaction that nobody recovered. Release looks at
// nothing, so the log says of every write that its end is not known.
func TestReleaseRecordsWhatIsNotResolved(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	id := f.dies(f.options("pr"))
	planned := f.recorded(id)
	if len(planned) != 3 || planned["d"].BeforeDigest == "" {
		t.Fatalf("recorded %+v", planned)
	}
	later := func() time.Time { return time.Now().Add(10 * time.Minute) }

	// Looking records nothing, not even that the lease has run out: it says so,
	// and leaves the record to the next command that writes.
	reg, version, err := f.c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	looked, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Show: true, Now: later})
	if err != nil || looked.Transaction.Status != string(registry.Quarantined) {
		t.Fatalf("-show: %+v, %v", looked.Transaction, err)
	}
	if got, v, err := f.c.Load(ctx); err != nil || v != version || !reflect.DeepEqual(got, reg) {
		t.Errorf("-show changed the registry, version %s to %s: %+v, %v", version, v, got, err)
	}
	if got := f.recorded(id); !reflect.DeepEqual(got, planned) {
		t.Errorf("after -show: recorded %+v", got)
	}

	// Without the record, the transaction is not released.
	_, err = Recover(ctx, RecoverOptions{Coordinator: &forgetful{Coordinator: f.c, fails: []int{1}}, TxID: id, Release: true, Now: later})
	if err == nil || !strings.Contains(err.Error(), "not released") || f.status(id) != registry.Quarantined {
		t.Fatalf("a release without a log for the writes: %v, status %s", err, f.status(id))
	}
	if got := f.recorded(id); !reflect.DeepEqual(got, planned) {
		t.Errorf("recorded %+v", got)
	}

	store := &epochs{Coordinator: f.c}
	released, err := Recover(ctx, RecoverOptions{Coordinator: store, TxID: id, Release: true, Now: later})
	if err != nil || released.Transaction.Status != "LANDED" || f.status(id) != registry.Landed {
		t.Fatalf("%+v, %v", released, err)
	}
	// The process that held it, at epoch 1, was shut out before the record was
	// written, not only when the transaction ended.
	if len(store.recorded) != 1 || store.recorded[0] < 2 {
		t.Errorf("the writes were recorded at the epochs %v", store.recorded)
	}
	want := map[string]coord.Write{}
	for name, w := range planned {
		w.Outcome = "in_doubt"
		want[name] = w
	}
	if got := f.recorded(id); !reflect.DeepEqual(got, want) {
		t.Errorf("after the release:\ngot  %+v\nwant %+v", got, want)
	}
	if err := f.c.RecordWrites(ctx, id, 1, nil); !errors.Is(err, coord.ErrStaleEpoch) {
		t.Errorf("the old holder can still record its writes: %v", err)
	}
	if got := f.recorded(id); !reflect.DeepEqual(got, want) {
		t.Errorf("after the old holder woke up: %+v", got)
	}
}

// unreachable stops accepting changes of the registry at some point.
type unreachable struct {
	coord.Coordinator
	down bool
}

func (c *unreachable) Swap(ctx context.Context, v coord.Version, next registry.Registry) error {
	if c.down {
		return errors.New("not reachable")
	}
	return c.Coordinator.Swap(ctx, v, next)
}

// The state was pushed, and then the log could not be written. Recover finds
// everything in place and records that.
func TestRecoverAfterTheCommit(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	opt := f.options("pr")
	store := &unreachable{Coordinator: f.c}
	opt.Coordinator = store
	opt.died = func() { store.down = true }
	rep, err := Apply(ctx, opt)
	if err == nil || rep.Result != report.NeedsAttention {
		t.Fatalf("%+v, %v", rep, err)
	}
	id := rep.Transaction.ID
	if f.status(id) != registry.Applying || !strings.Contains(f.state(), "d=d1") {
		t.Fatalf("status %s, state %s", f.status(id), f.state())
	}
	created := f.attribute("ok", "id")

	recovered, err := f.recover(id, 10*time.Minute)
	if err != nil || recovered.Result != report.OK || recovered.Transaction.Status != "COMMITTED" || f.status(id) != registry.Committed {
		t.Fatalf("%+v %+v, %v", recovered, recovered.Findings, err)
	}
	if got := f.attribute("ok", "id"); got != created || !strings.Contains(f.state(), "ok=ok1") {
		t.Errorf("recover changed a state that was right: %s", f.state())
	}
	if _, err := f.recover(id, 10*time.Minute); err == nil {
		t.Error("recovering a committed transaction succeeded")
	}
}

func TestTypeOf(t *testing.T) {
	for address, want := range map[string]string{
		"aws_s3_bucket.b": "aws_s3_bucket", `aws_s3_bucket.b["k"]`: "aws_s3_bucket", "aws_s3_bucket.b[0]": "aws_s3_bucket",
		`module.m["a.b"].module.n[1].aws_iam_role.r["x.y[0]"]`: "aws_iam_role", "module.m.terraform_data.d": "terraform_data",
		"": "", "b": "", `b["k`: "",
	} {
		if got := typeOf(address); got != want {
			t.Errorf("%s: %q, want %q", address, got, want)
		}
	}
}

// lookupPolicy gives terraform_data a name, as a type has whose objects the
// cloud tells apart by it, and says by which ID an object is imported.
func lookupPolicy(template string) string {
	return "version: 1\nrules:\n  - type: terraform_data\n    natural_key: [input]\n    import_id: \"" + template + "\"\n"
}

// planOf is a plan with one resource change, as the plan JSON has it.
func planOf(t *testing.T, change string) func() (*tfjson.Plan, error) {
	t.Helper()
	var plan tfjson.Plan
	plan.UseJSONNumber(true)
	doc := `{"format_version": "1.2", "resource_changes": [{"address": "aws_s3_object.o", "mode": "managed", "type": "aws_s3_object", "name": "o", "change": ` + change + `}]}`
	if err := json.Unmarshal([]byte(doc), &plan); err != nil {
		t.Fatal(err)
	}
	return func() (*tfjson.Plan, error) { return &plan, nil }
}

// The ID that an object is imported by: the journalled one, or the template
// of its type with planned values, and with what the journal tells.
func TestImportID(t *testing.T) {
	policy := func(template string) *verify.Policy {
		return must(verify.Parse([]byte("version: 1\nrules:\n  - type: aws_s3_object\n    import_id: \"" + template + "\"\n")))
	}
	const create = `{"actions": ["create"], "before": null,
		"after": {"bucket": "b1", "key": "dir/file", "version": 7, "kms": "hunter2", "tags": {"a": "b"}},
		"after_unknown": {"id": true, "etag": true}, "after_sensitive": {"kms": true}}`
	made := journalled{started: true, idKey: "id", id: "the-id", created: true}
	tests := []struct {
		name, template string
		j              journalled
		plan           func() (*tfjson.Plan, error)
		want, err      string
	}{
		{"planned values", "{bucket}/{key}", made, planOf(t, create), "b1/dir/file", ""},
		{"a number", "{bucket}#{version}", made, planOf(t, create), "b1#7", ""},
		{"the ID of the journal, which no plan knows", "{bucket}:{id}", made, planOf(t, create), "b1:the-id", ""},
		{"the journal alone needs no plan", "x/{id}", made, func() (*tfjson.Plan, error) { t.Error("a plan was made"); return nil, nil }, "x/the-id", ""},
		{"another attribute that the journal names", "{name}", journalled{idKey: "name", id: "n1"}, planOf(t, create), "n1", ""},
		{"nothing journalled", "{bucket}:{id}", journalled{}, planOf(t, create), "", "id is not known before the apply"},
		{"not known before the apply", "{bucket}/{etag}", made, planOf(t, create), "", "etag is not known before the apply"},
		{"sensitive", "{bucket}/{kms}", made, planOf(t, create), "", "kms is sensitive"},
		{"no such attribute", "{bukket}", made, planOf(t, create), "", "bukket is not an attribute of the planned object"},
		{"not a single value", "{tags}", made, planOf(t, create), "", "tags is not an attribute of the planned object"},
		{"the plan fails", "{bucket}", made, func() (*tfjson.Plan, error) { return nil, errors.New("hunter2 is wrong") }, "", "bucket has no value to take: the change could not be planned"},
		{
			"the plan does not create it", "{bucket}", made,
			planOf(t, `{"actions": ["update"], "before": {"bucket": "b0"}, "after": {"bucket": "b1"}, "after_unknown": {}}`),
			"", "bucket has no value to take: a plan of the change does not create the resource",
		},
		{
			"the plan does not have it", "{bucket}", made,
			func() (*tfjson.Plan, error) { return &tfjson.Plan{}, nil }, "", "bucket has no value to take: a plan of the change does not have the resource",
		},
	}
	for _, tt := range tests {
		l := &lookup{policy: policy(tt.template), plan: tt.plan, logf: func(string, ...any) {}}
		got, err := l.importID("aws_s3_object.o", tt.j)
		if got != tt.want || (err == nil) != (tt.err == "") || err != nil && err.Error() != tt.err {
			t.Errorf("%s: %q, %v; want %q, %q", tt.name, got, err, tt.want, tt.err)
		}
	}
	// A type without a template is imported by the journalled ID, as ever.
	l := &lookup{policy: must(verify.Parse([]byte("version: 1\n"))), plan: func() (*tfjson.Plan, error) { t.Error("a plan was made"); return nil, nil }}
	if got, err := l.importID("aws_s3_object.o", made); got != "the-id" || err != nil {
		t.Errorf("without a template: %q, %v", got, err)
	}
	if got := l.templated([]string{"aws_s3_object.o"}); len(got) != 0 {
		t.Errorf("templated without a template: %v", got)
	}
	l.policy = policy("{key}")
	if got := l.templated([]string{"aws_s3_bucket.b", `module.m.aws_s3_object.o["k"]`}); !reflect.DeepEqual(got, []string{`module.m.aws_s3_object.o["k"]`}) {
		t.Errorf("templated: %v", got)
	}
}

// Whether the object that the state has at an address is the one that the
// configuration names.
func TestNamed(t *testing.T) {
	rule := verify.Rule{Type: "aws_x", NaturalKey: []string{"name", "vpc_id"}}
	change := func(doc string) *tfjson.Change {
		t.Helper()
		var c tfjson.Change
		if err := json.Unmarshal([]byte(doc), &c); err != nil {
			t.Fatal(err)
		}
		return &c
	}
	tests := []struct{ name, change, err string }{
		{"the same name", `{"before": {"name": "n", "vpc_id": "v", "size": 1}, "after": {"name": "n", "vpc_id": "v", "size": 2}}`, ""},
		{"another name", `{"before": {"name": "old", "vpc_id": "v"}, "after": {"name": "n", "vpc_id": "v"}}`, "its name is not the planned one"},
		{"another second part", `{"before": {"name": "n", "vpc_id": "v0"}, "after": {"name": "n", "vpc_id": "v"}}`, "its vpc_id is not the planned one"},
		{"an object that was read without its name", `{"before": {"name": null, "vpc_id": "v"}, "after": {"name": "n", "vpc_id": "v"}}`, "its name has no value"},
		{"a name that the plan does not know", `{"before": {"name": "n", "vpc_id": "v"}, "after": {"vpc_id": "v"}, "after_unknown": {"name": true}}`, "the planned name is not known before the apply"},
		{"a sensitive name", `{"before": {"name": "hunter2", "vpc_id": "v"}, "after": {"name": "hunter2", "vpc_id": "v"}, "before_sensitive": {"name": true}, "after_sensitive": {"name": true}}`, "its name is sensitive"},
		{"an object that the plan deletes", `{"before": {"name": "n", "vpc_id": "v"}, "after": null}`, "the planned name has no value"},
	}
	for _, tt := range tests {
		err := named(change(tt.change), rule)
		if (err == nil) != (tt.err == "") || err != nil && err.Error() != tt.err {
			t.Errorf("%s: %v, want %q", tt.name, err, tt.err)
		}
	}
}

// Recover looks only where the policy says that at most one object has the
// name and how to find it, and not for an object whose creation failed: that
// one can be incomplete, and an import would bring it back unmarked.
func TestLookupNeedsARuleAndACreateThatDidNotFail(t *testing.T) {
	rules := func(fields string) *verify.Policy {
		return must(verify.Parse([]byte("version: 1\nrules:\n  - type: aws_x\n" + fields)))
	}
	begun := journalled{started: true, doubt: true}
	failed := journalled{started: true, doubt: true, errored: true}
	tests := []struct {
		name   string
		policy *verify.Policy
		j      journalled
	}{
		{"no rule", must(verify.Parse([]byte("version: 1\n"))), begun},
		{"a natural key and no import ID", rules("    natural_key: [name]\n"), begun},
		{"an import ID and no natural key", rules("    import_id: \"{name}\"\n"), begun},
		{"a creation that failed", rules("    natural_key: [name]\n    import_id: \"{name}\"\n"), failed},
	}
	for _, tt := range tests {
		// Without an engine and without a plan: neither may be asked.
		l := &lookup{policy: tt.policy, plan: func() (*tfjson.Plan, error) {
			t.Errorf("%s: a plan was made", tt.name)
			return nil, errors.New("no plan")
		}}
		for _, exists := range []bool{false, true} {
			if seen, why := l.forDoubt("aws_x.a", tt.j, exists); seen != unsure || why != "" {
				t.Errorf("%s, in the state %t: %d %q", tt.name, exists, seen, why)
			}
		}
	}
}

// lossy loses the record of the end of some creations, as when the
// coordinator cannot be reached at that moment, and of others the ID that the
// end tells, as for a type whose objects have none that the engine knows.
type lossy struct {
	coord.Coordinator
	lost, blank []string
}

func (l *lossy) AppendEvent(ctx context.Context, id string, e coord.Event) error {
	if e.Type == "apply_complete" && e.Action == "create" {
		if slices.Contains(l.lost, e.Address) {
			return errors.New("not reachable")
		}
		if slices.Contains(l.blank, e.Address) {
			e.IDKey, e.IDValue = "", ""
		}
	}
	return l.Coordinator.AppendEvent(ctx, id, e)
}

// What the engines print on standard error, before they end with status 1,
// when the provider of an import has prepared it and then finds no object
// with the ID. Captured in December 2026 from Terraform 1.6.6 to 1.17.3 and
// OpenTofu 1.6.3 to 1.13.11, with a provider that was written for the
// purpose; the tests of package engine have the texts of all of them.
const (
	noObjectTerraform = `
Error: Cannot import non-existent remote object

While attempting to import an existing object to "%s", the
provider detected that no object exists with the given id. Only pre-existing
objects can be imported; check that the id is correct and that it is
associated with the provider's configured region or endpoint, or use
"terraform apply" to create a new remote object for this resource.

`
	noObjectOpenTofu = `
Error: Cannot import non-existent remote object

While attempting to import an existing object to "%s", the
provider detected that no object exists with the given id or identity. Only
pre-existing objects can be imported; check that the id or identity is
correct and that it is associated with the provider's configured region or
endpoint, or use "tofu apply" to create a new remote object for this
resource.

`
)

// noObject is what the engine of the test says about an import at address
// when no object has the ID.
func (f *applyFixture) noObject(address string) string {
	f.t.Helper()
	d, err := engine.Open(ctx, engineBinary(f.t), f.t.TempDir())
	if err != nil {
		f.t.Fatal(err)
	}
	if d.Kind == engine.OpenTofu {
		return fmt.Sprintf(noObjectOpenTofu, address)
	}
	return fmt.Sprintf(noObjectTerraform, address)
}

// answering puts a program in front of the engine of f. It notes every
// command and passes it on, except an import at one of the addresses in
// answers: that ends with status 1 and the given text on standard error, and
// the engine is not asked. terraform_data has no real object, so the engine
// itself finds whatever it is asked to import.
func (f *applyFixture) answering(answers map[string]string) (commands func() []string) {
	f.t.Helper()
	dir := f.t.TempDir()
	log := filepath.Join(dir, "commands")
	script := "#!/bin/sh\necho \"$*\" >> '" + log + "'\n"
	n := 0
	for address, text := range answers {
		n++
		file := filepath.Join(dir, fmt.Sprintf("answer%d", n))
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			f.t.Fatal(err)
		}
		script += fmt.Sprintf("if [ \"$1\" = import ]; then for a in \"$@\"; do if [ \"$a\" = '%s' ]; then cat '%s' >&2; exit 1; fi; done; fi\n", address, file)
	}
	script += "exec '" + f.bin + "' \"$@\"\n"
	f.bin = filepath.Join(dir, "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
	return func() []string {
		data, _ := os.ReadFile(log)
		os.Remove(log)
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

// readsOnly fails the test if the engine was asked for anything that can
// change a real resource. It returns the IDs that objects were imported by,
// by address, and how many plans were made.
func readsOnly(t *testing.T, commands []string) (imports map[string]string, plans int) {
	t.Helper()
	imports = map[string]string{}
	for _, line := range commands {
		switch args := strings.Fields(line); {
		case len(args) == 0:
		case args[0] == "import":
			if _, twice := imports[args[len(args)-2]]; twice {
				t.Errorf("a second import at one address: %s", line)
			}
			imports[args[len(args)-2]] = args[len(args)-1]
		case args[0] == "plan":
			plans++
		case args[0] == "apply" && slices.Contains(args, "-refresh-only"):
		case args[0] == "state" && (args[1] == "pull" || args[1] == "push"):
		case slices.Contains([]string{"version", "workspace", "init", "show"}, args[0]):
		default:
			t.Errorf("the engine was asked to: %s", line)
		}
	}
	return imports, plans
}

// recoverLogged runs recover on a dead transaction and returns what it
// printed, too.
func (f *applyFixture) recoverLogged(id string) (report.Report, string) {
	f.t.Helper()
	var log strings.Builder
	rep, err := Recover(ctx, RecoverOptions{
		Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Log: &log, Now: func() time.Time { return time.Now().Add(10 * time.Minute) },
	})
	if err != nil {
		f.t.Fatalf("recover: %v\n%s", err, log.String())
	}
	return rep, log.String()
}

// logged returns what the log has about a transaction: its entry in the
// registry, its journal, and the records of its writes.
func (f *applyFixture) logged(id string) (registered, history string) {
	f.t.Helper()
	events, err := f.c.Events(ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	writes, err := f.c.Writes(ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	reg, _, err := f.c.Load(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(must(json.Marshal(reg))), string(must(json.Marshal([]any{events, writes})))
}

// DESIGN.md 13.7: a create without a recorded end, of a type that has a
// natural key and an import ID. The object exists: recover finds it by the ID
// that the template gives, and nothing is left to a person.
func TestRecoverLooksForWhatWasBeingCreated(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{policyFile: lookupPolicy("found-{input}")})
	// d is replaced by an object of the same name.
	f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" {
  input            = "d0"
  triggers_replace = "again"
}`})
	opt := f.options("pr")
	opt.Coordinator = &lossy{Coordinator: f.c, lost: []string{"terraform_data.bad", "terraform_data.d"}}
	id := f.dies(opt)
	created := createdID(t, f.c, id, "terraform_data.ok")
	events, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if j := journal(events); !j["terraform_data.bad"].doubt || !j["terraform_data.d"].doubt || j["terraform_data.ok"].doubt {
		t.Fatalf("the journal: %+v", j)
	}

	commands := f.answering(nil)
	rep, log := f.recoverLogged(id)
	if rep.Result != report.NeedsAttention || rep.Transaction.Status != "PARTIAL" || len(rep.Findings) != 1 || rep.Findings[0].Code != "PARTIAL_APPLY" ||
		f.status(id) != registry.Partial {
		t.Fatalf("%+v %+v\n%s", rep, rep.Findings, log)
	}
	// The object in doubt is in the state, found by the ID of the template.
	// So is the one whose creation ended: its type is not imported by the ID
	// that the journal has.
	if got := f.attribute("bad", "id"); got != "found-bad1" {
		t.Errorf("bad has ID %q", got)
	}
	if got := f.attribute("ok", "id"); got != "found-ok1" || got == created {
		t.Errorf("ok has ID %q, and the journal has %q", got, created)
	}
	// Recover changed no real resource: it read, and it imported.
	imports, _ := readsOnly(t, commands())
	if want := map[string]string{"terraform_data.bad": "found-bad1", "terraform_data.ok": "found-ok1"}; !reflect.DeepEqual(imports, want) {
		t.Errorf("imported %v, want %v", imports, want)
	}
	// d has the planned name in the state already: at most one object has
	// it, so no other can be behind the create.
	for name, w := range f.recorded(id) {
		if w.Outcome != "applied" || w.AfterDigest != f.digest(name) || w.AfterDigest == "" {
			t.Errorf("%s: recorded %+v, the state has %q", name, w, f.digest(name))
		}
	}
	// The journal keeps what it has, and says after it who ran recover and
	// that recover has settled the events that it read. An import ID is in no
	// log, report, or message.
	after, err := f.c.Events(ctx, id)
	if n := len(events); err != nil || len(after) != n+2 || !reflect.DeepEqual(after[:n], events) || settledEvents(after) != n ||
		after[n].Type != coord.EventRecoverRun || after[n+1].Type != "journal_settled" || after[n+1].IDKey != "events" ||
		after[n+1].IDValue != strconv.Itoa(n) || after[n+1].Address != "" {
		t.Errorf("the journal changed: %+v, %v", after, err)
	}
	registered, history := f.logged(id)
	for where, text := range map[string]string{"the registry": registered, "the log": history, "the report": string(must(json.Marshal(rep))), "the output": log} {
		if strings.Contains(text, "found-") {
			t.Errorf("%s has an import ID: %s", where, text)
		}
	}
	if !strings.Contains(log, "terraform_data.bad exists") {
		t.Errorf("the output does not say what was found: %s", log)
	}

	// The retry finishes the same transaction and creates nothing.
	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	for _, w := range again.Writes {
		if w.Action == "create" {
			t.Errorf("the retry creates %s", w.Address)
		}
	}
	if got := f.state(); f.attribute("bad", "id") != "found-bad1" || !strings.Contains(got, "ok=ok1") || !strings.Contains(got, "bad=bad1") {
		t.Errorf("state: %s, bad has ID %q", got, f.attribute("bad", "id"))
	}
}

// The object was never created. The engine says of the import that there is
// no such object, and that is certain: nothing is left to a person, nothing
// is imported, and the retry creates the object, once.
func TestRecoverFindsThatNothingWasCreated(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{policyFile: lookupPolicy("found-{input}")})
	f.branch("pr", map[string]string{"new.tf": twoNew})
	opt := f.options("pr")
	opt.Coordinator = &lossy{Coordinator: f.c, lost: []string{"terraform_data.bad"}}
	id := f.dies(opt)

	commands := f.answering(map[string]string{"terraform_data.bad": f.noObject("terraform_data.bad")})
	rep, log := f.recoverLogged(id)
	if rep.Transaction.Status != "PARTIAL" || len(rep.Findings) != 1 || rep.Findings[0].Code != "PARTIAL_APPLY" ||
		!slices.Contains(rep.Findings[0].Addresses, "terraform_data.bad") || f.status(id) != registry.Partial {
		t.Fatalf("%+v %+v\n%s", rep, rep.Findings, log)
	}
	if got := f.attribute("bad", "id"); got != "" {
		t.Errorf("bad is in the state, with ID %q", got)
	}
	if got := f.attribute("ok", "id"); got != "found-ok1" {
		t.Errorf("ok has ID %q", got)
	}
	imports, _ := readsOnly(t, commands())
	if want := map[string]string{"terraform_data.bad": "found-bad1", "terraform_data.ok": "found-ok1"}; !reflect.DeepEqual(imports, want) {
		t.Errorf("asked to import %v, want %v", imports, want)
	}
	if !strings.Contains(log, "terraform_data.bad does not exist") || strings.Contains(log, "found-") {
		t.Errorf("the output: %s", log)
	}
	// The log says that the write did not happen, not that nobody knows.
	recorded := f.recorded(id)
	if w := recorded["bad"]; w.Outcome != "not_started" || w.AfterDigest != "" || w.BeforeDigest != "" {
		t.Errorf("bad: recorded %+v", w)
	}
	if w := recorded["ok"]; w.Outcome != "applied" || w.AfterDigest != f.digest("ok") {
		t.Errorf("ok: recorded %+v", w)
	}

	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	var creates []string
	for _, w := range again.Writes {
		if w.Action == "create" {
			creates = append(creates, w.Address)
		}
	}
	if !reflect.DeepEqual(creates, []string{"terraform_data.bad"}) {
		t.Errorf("the retry creates %v", creates)
	}
	// The new object has an ID of its own: it was created, not imported.
	if got := f.attribute("bad", "id"); got == "" || got == "found-bad1" || got != createdID(t, f.c, id, "terraform_data.bad") {
		t.Errorf("bad has ID %q", got)
	}
	if w := f.recorded(id)["bad"]; w.Outcome != "applied" || w.AfterDigest != f.digest("bad") || w.BeforeDigest != "" {
		t.Errorf("bad after the retry: recorded %+v", w)
	}
	for _, line := range commands() {
		if args := strings.Fields(line); args[0] == "import" {
			t.Errorf("the retry imports: %s", line)
		}
	}
	// Nothing is left to create: the configuration and the state agree.
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "pr")
	f.land(LandOptions{PRRef: "o/r#pr"})
	f.run(f.root, engineBinary(t), "plan", "-detailed-exitcode")
}

// Whatever is not certain stays with a person. None of these is a reason to
// believe that the object exists, or that it does not.
func TestRecoverDoesNotGuess(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{policyFile: lookupPolicy("{input}")})
	taken := f.attribute("e", "id")
	resource := func(name, input string) string {
		return `resource "terraform_data" "` + name + `" { input = ` + input + " }\n"
	}
	f.branch("pr", map[string]string{"new.tf": resource("ok", `"ok1"`) +
		// The name is not known before the apply.
		resource("late", "terraform_data.ok.id") +
		// The name must not be looked at.
		resource("secret", `sensitive("s3cr3t-name")`) +
		// The object of that name is in the state already, as e.
		resource("twin", `"`+taken+`"`) +
		// The import fails for another reason.
		resource("broken", `"broken1"`) +
		// The engine reports a second error beside the missing object.
		resource("both", `"both1"`) +
		// The journal says that the object was created, and none is found.
		resource("gone", `"gone1"`),
		// d is replaced by an object of another name, and the state still has
		// the old one: it is not the object that was being created.
		"d.tf": `resource "terraform_data" "d" {
  input            = "d1"
  triggers_replace = "again"
}`,
	})
	doubtful := []string{
		"terraform_data.both", "terraform_data.broken", "terraform_data.d", "terraform_data.gone", "terraform_data.late", "terraform_data.secret", "terraform_data.twin",
	}
	opt := f.options("pr")
	opt.Coordinator = &lossy{Coordinator: f.c, lost: slices.DeleteFunc(slices.Clone(doubtful), func(a string) bool { return a == "terraform_data.gone" }), blank: []string{"terraform_data.gone"}}
	id := f.dies(opt)

	commands := f.answering(map[string]string{
		"terraform_data.broken": "\nError: reading the object: AccessDenied: broken1 is not yours\n\n",
		"terraform_data.both":   f.noObject("terraform_data.both") + "\nError: Failed to save state\n\nThe state lock was lost.\n\n",
		"terraform_data.gone":   f.noObject("terraform_data.gone"),
	})
	rep, log := f.recoverLogged(id)
	if rep.Result != report.NeedsAttention || len(rep.Findings) != 1 || rep.Findings[0].Code != "IN_DOUBT" ||
		!reflect.DeepEqual(rep.Findings[0].Addresses, doubtful) || rep.Findings[0].NextActions[0].Action != "ask_human" || f.status(id) != registry.Quarantined {
		t.Fatalf("%+v %+v\n%s", rep, rep.Findings, log)
	}
	// The report says for each what stood in the way, without a value, a
	// name of the change, or what the engine printed: the reasons are in the
	// order of the addresses, and the log of the run has the rest.
	const began = "its creation began and no end is recorded, and looking for the object gave no certain answer: "
	for address, want := range map[string]string{
		"terraform_data.late":   began + "the ID that its type is imported by could not be made: input is not known before the apply",
		"terraform_data.secret": began + "the ID that its type is imported by could not be made: input is sensitive",
		"terraform_data.twin":   began + "the object that was found is in the state already, at another address, which the log of this run names" + adviceElsewhere,
		"terraform_data.broken": began + "the import that looks for it failed, and the log of this run says how",
		"terraform_data.both":   began + "the import that looks for it failed, and the log of this run says how",
		"terraform_data.gone":   began + "the journal has the end of its creation, and no object was found.",
		"terraform_data.d":      began + "the state has an object at the address, and its input is not the planned one",
	} {
		if why, doubt := doubtAbout(rep, address); !doubt || !strings.HasPrefix(why, want) {
			t.Errorf("the report says of %s: %q\n     want %q", address, why, want)
		}
	}
	message := rep.Findings[0].Message
	for _, name := range []string{"terraform_data", "AccessDenied", "is not yours", "state lock"} {
		if strings.Contains(message, name) {
			t.Errorf("the message has %q, which is not tfbraid's to say:\n%s", name, message)
		}
	}
	for _, want := range []string{
		"the object that was found for terraform_data.twin is in the state already, as terraform_data.e",
		"looking for terraform_data.broken failed: engine import: exit status 1",
		"looking for terraform_data.both failed: engine import: exit status 1",
		"terraform_data.late is in doubt: " + began + "the ID that its type is imported by could not be made: input is not known before the apply",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log does not say %q:\n%s", want, log)
		}
	}
	// What is known was recovered all the same, and nothing else is in the
	// state: not the object that was found a second time, either.
	if got := f.attribute("ok", "id"); got != "ok1" {
		t.Errorf("ok has ID %q", got)
	}
	for _, name := range []string{"both", "broken", "gone", "late", "secret", "twin"} {
		if got := f.attribute(name, "id"); got != "" {
			t.Errorf("%s is in the state, with ID %q", name, got)
		}
	}
	asked := commands()
	if strings.Contains(strings.Join(asked, "\n"), "s3cr3t") {
		t.Errorf("the engine was given the sensitive value: %v", asked)
	}
	imports, _ := readsOnly(t, asked)
	want := map[string]string{
		"terraform_data.ok": "ok1", "terraform_data.twin": taken, "terraform_data.broken": "broken1", "terraform_data.both": "both1", "terraform_data.gone": "gone1",
	}
	if !reflect.DeepEqual(imports, want) {
		t.Errorf("asked to import %v, want %v", imports, want)
	}
	if got := f.state(); !strings.Contains(got, "d=d0") {
		t.Errorf("state: %s", got)
	}
	recorded := f.recorded(id)
	if len(recorded) != 8 {
		t.Errorf("recorded %+v", recorded)
	}
	for name, w := range recorded {
		if want := map[bool]string{true: "applied", false: "in_doubt"}[name == "ok"]; w.Outcome != want {
			t.Errorf("%s: recorded %+v, want %s", name, w, want)
		}
	}
	// No value of a resource is in the report, the output, or the history of
	// the transaction: not the sensitive one, and not an ID that an import
	// was asked for. (The names are in the keys of the reservation, as the
	// natural key of every write is; the sensitive one is not.)
	registered, history := f.logged(id)
	for where, text := range map[string]string{"the log": history, "the report": string(must(json.Marshal(rep))), "the output": log} {
		for _, value := range []string{"s3cr3t", "broken1", "both1", "gone1", taken} {
			if strings.Contains(text, value) {
				t.Errorf("%s has the value %s:\n%s", where, value, text)
			}
		}
	}
	if strings.Contains(registered, "s3cr3t") {
		t.Errorf("the registry has the sensitive value: %s", registered)
	}
}

// A type that is imported by another ID than the one in the journal, and has
// no natural key: what was created is imported by the ID of the template,
// and a create without a recorded end is left to a person, as it is for a
// type without a rule.
// The template needs a value that no plan has: the output of a terraform_data
// is known only after the apply, as a name is that the provider makes up. An
// object whose creation ended is then imported by the ID in the journal.
func TestRecoverFallsBackToTheRecordedID(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{policyFile: "version: 1\nrules:\n  - type: terraform_data\n    import_id: \"by-{output}\"\n"})
	f.branch("pr", map[string]string{"new.tf": twoNew})
	opt := f.options("pr")
	opt.Coordinator = &lossy{Coordinator: f.c, lost: []string{"terraform_data.bad"}}
	id := f.dies(opt)
	created := createdID(t, f.c, id, "terraform_data.ok")

	commands := f.answering(nil)
	rep, log := f.recoverLogged(id)
	if !strings.Contains(log, "terraform_data.ok: the ID that its type is imported by could not be made") {
		t.Errorf("the output does not say that the template could not be filled: %s", log)
	}
	if got := f.attribute("ok", "id"); got != created {
		t.Errorf("ok has ID %q, the journal has %q\n%+v", got, created, rep.Findings)
	}
	imports, _ := readsOnly(t, commands())
	if want := map[string]string{"terraform_data.ok": created}; !reflect.DeepEqual(imports, want) {
		t.Errorf("imported %v, want %v", imports, want)
	}
	if recorded := f.recorded(id); recorded["ok"].Outcome != "applied" {
		t.Errorf("recorded %+v", recorded)
	}
}

func TestRecoverImportsByTheIDOfTheType(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{policyFile: "version: 1\nrules:\n  - type: terraform_data\n    import_id: \"by-{id}\"\n"})
	f.branch("pr", map[string]string{"new.tf": twoNew})
	opt := f.options("pr")
	opt.Coordinator = &lossy{Coordinator: f.c, lost: []string{"terraform_data.bad"}}
	id := f.dies(opt)
	created := createdID(t, f.c, id, "terraform_data.ok")

	commands := f.answering(nil)
	rep, log := f.recoverLogged(id)
	fd := rep.Findings[0]
	if rep.Result != report.NeedsAttention || fd.Code != "IN_DOUBT" || strings.Join(fd.Addresses, " ") != "terraform_data.bad" || f.status(id) != registry.Quarantined {
		t.Fatalf("%+v %+v\n%s", rep, rep.Findings, log)
	}
	if !strings.Contains(fd.Message, "(1) its creation began and no end is recorded. Look for them") || strings.Contains(fd.Message, "looking for") {
		t.Errorf("the report: %s", fd.Message)
	}
	if got := f.attribute("ok", "id"); got != "by-"+created || f.attribute("bad", "id") != "" {
		t.Errorf("state: ok has ID %q, the journal has %q; bad has ID %q", got, created, f.attribute("bad", "id"))
	}
	// Nothing was looked for, and the template needs no planned value: the
	// only plan is the one that says what is left of the change.
	imports, plans := readsOnly(t, commands())
	if want := map[string]string{"terraform_data.ok": "by-" + created}; !reflect.DeepEqual(imports, want) || plans != 1 {
		t.Errorf("imported %v, want %v; %d plans", imports, want, plans)
	}
	recorded := f.recorded(id)
	if recorded["bad"].Outcome != "in_doubt" || recorded["ok"].Outcome != "applied" {
		t.Errorf("recorded %+v", recorded)
	}
}

// The backend refused the state, and the apply kept none of its own
// (TestApplyKeepsNoStateWhenThePushIsRefused). Recover needs none: it works as
// after the death of the process, from the journal and from reality, for what
// was created, updated, and deleted.
func TestRecoverAfterARefusedPush(t *testing.T) {
	f := newApplyFixture(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	opt := f.options(f.mixed())
	var down string
	opt.Engine, down = f.offline()
	rep := f.apply(opt)
	if rep.Result != report.NeedsAttention || rep.Findings[0].Code != "STATE_NOT_COMMITTED" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	id := rep.Transaction.ID
	created := map[string]string{"ok": createdID(t, f.c, id, "terraform_data.ok"), "bad": createdID(t, f.c, id, "terraform_data.bad")}
	planned := f.recorded(id)

	// Until its lease runs out, the process that applied may still be at work.
	if _, err := f.recover(id, 0); err == nil || !strings.Contains(err.Error(), "APPLIED") {
		t.Errorf("recovering a transaction with a live lease: %v", err)
	}
	// While the backend refuses, recover cannot commit either. It says so, and
	// the transaction stays to be recovered.
	later := func() time.Time { return time.Now().Add(10 * time.Minute) }
	_, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: opt.Engine, Coordinator: f.c, TxID: id, Now: later})
	if err == nil || !strings.Contains(err.Error(), "commit the recovered state") || f.status(id) != registry.Quarantined {
		t.Fatalf("recover without a backend: %v, status %s", err, f.status(id))
	}
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	recovered, err := f.recover(id, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Nothing is in doubt. The objects that were created are in the shared
	// state under the IDs of the journal. terraform_data has no object outside
	// the state, so reading d and f again finds what the state had: their
	// update and delete are left to the retry, like the attributes of what was
	// imported. A resource with a real object is read as it is now.
	if recovered.Result != report.NeedsAttention || len(recovered.Findings) != 1 || recovered.Findings[0].Code != "PARTIAL_APPLY" ||
		recovered.Findings[0].NextActions[0].Action != "retry" || recovered.Transaction.Status != "PARTIAL" || f.status(id) != registry.Partial {
		t.Fatalf("%+v %+v", recovered, recovered.Findings)
	}
	for name, want := range created {
		if got := f.attribute(name, "id"); got != want {
			t.Errorf("%s has ID %q, the created object has %q", name, got, want)
		}
	}
	for name, w := range f.recorded(id) {
		if w.Outcome != "applied" || w.BeforeDigest != planned[name].BeforeDigest || w.AfterDigest != f.digest(name) {
			t.Errorf("%s after recover: recorded %+v, the state has %q", name, w, f.digest(name))
		}
	}

	// The retry finishes the same transaction, and creates nothing twice.
	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	for _, w := range again.Writes {
		if w.Action == "create" {
			t.Errorf("the retry creates %s", w.Address)
		}
	}
	for name, want := range created {
		if got := f.attribute(name, "id"); got != want {
			t.Errorf("%s was created again: ID %q, was %q", name, got, want)
		}
	}
	if got := f.state(); got != "a=a0 b=b0 bad=bad1 d=d1 e=e0 ok=ok1 both=d0+e0" || f.attribute("f", "id") != "" {
		t.Errorf("state: %s, f has ID %q", got, f.attribute("f", "id"))
	}
	// Recover and the retry had the state in private workspaces, too.
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("left in the temporary directory: %v", left)
	}
}

// What recover cannot rebuild once the private state is gone, after a refused
// push as after a crash: the replacement of a resource that has no object
// outside the state, as terraform_data has none. Reading it again finds the
// object that the state has, which the apply destroyed, and the journal names
// the new one. Recover does not choose between them: a person does, with the
// ID in the journal and without the attributes that only the private state had.
func TestRecoverAfterARefusedPushLeavesAReplacementInDoubt(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("replaced", map[string]string{"d.tf": "resource \"terraform_data\" \"d\" {\n  input            = \"d0\"\n  triggers_replace = \"again\"\n}\n"})
	old := f.attribute("d", "id")
	opt := f.options("replaced")
	var down string
	opt.Engine, down = f.offline()
	rep := f.apply(opt)
	if rep.Result != report.NeedsAttention || rep.Findings[0].Code != "STATE_NOT_COMMITTED" || writes(rep) != "d replace diff" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	id := rep.Transaction.ID
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	recovered, log := f.recoverLogged(id)
	fd := recovered.Findings[0]
	if recovered.Result != report.NeedsAttention || fd.Code != "IN_DOUBT" || strings.Join(fd.Addresses, " ") != "terraform_data.d" ||
		fd.NextActions[0].Action != "ask_human" || f.status(id) != registry.Quarantined {
		t.Fatalf("%+v %+v", recovered, recovered.Findings)
	}
	// The state still has the object that is gone. The new one is known by
	// its ID. No rule names the type, so neither the finding nor the log has
	// it, and the log says how to read it.
	created := createdID(t, f.c, id, "terraform_data.d")
	if got := f.attribute("d", "id"); got != old || created == old || strings.Contains(fd.Message, created) ||
		!strings.Contains(fd.Message, "a new object exists beside the one in the state, and the log of this run says how to see its ID") ||
		strings.Contains(log, created) || !strings.Contains(log, "terraform_data.d: a new object exists beside the one in the state") ||
		!strings.Contains(log, "tfbraid show -object-ids "+id) {
		t.Errorf("d has ID %q, had %q, and the journal has %q: %s\n%s", got, old, created, fd.Message, log)
	}
	if w := f.recorded(id)["d"]; w.Outcome != "in_doubt" {
		t.Errorf("recorded %+v", w)
	}
}

// Recover sets the final status of a transaction at the epoch that it holds
// it at. If another process took the transaction over or retried it since,
// the status is that one's to set (DESIGN.md 13.2, "Leases", and 13.3). The
// release of a person is the exception: it takes a QUARANTINED transaction
// over in the swap that ends it.
func TestFinishIsBoundToTheEpoch(t *testing.T) {
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ropt := registry.DefaultOptions()
	t0 := time.Now()
	late := t0.Add(ropt.Lease + time.Minute)
	opt := RecoverOptions{Coordinator: c, Now: func() time.Time { return late }}
	update := func(id string, change func(registry.Registry) (registry.Registry, error)) registry.Tx {
		t.Helper()
		reg, err := coord.Update(ctx, c, change)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		tx, _ := reg.Find(id)
		return tx
	}
	// died is a transaction whose process stopped during the apply: it is
	// QUARANTINED at epoch 1.
	died := func(id string) registry.Tx {
		t.Helper()
		return update(id, func(reg registry.Registry) (registry.Registry, error) {
			tx := registry.Tx{
				ID: id, Kind: "change", Actor: registry.Actor{Kind: "human", Name: "x"},
				Claims: []footprint.Claim{{Key: footprint.Addr("terraform_data." + strings.ToLower(id)), Mode: footprint.Write}},
			}
			reg, d, err := registry.Reserve(reg, tx, false, t0, ropt)
			if err != nil || d.Outcome != registry.Granted {
				t.Fatalf("reserve %s: %+v, %v", id, d, err)
			}
			if reg, err = registry.Advance(reg, id, 1, registry.Applying, t0, ropt); err != nil {
				return reg, err
			}
			return registry.Expire(reg, late), nil
		})
	}
	// takenOver is what a run of recover holds after its first step.
	takenOver := func(id string) registry.Tx {
		t.Helper()
		return update(id, func(reg registry.Registry) (registry.Registry, error) {
			next, _, err := registry.TakeOver(reg, id, late)
			return next, err
		})
	}
	now := func(id string) registry.Tx {
		t.Helper()
		return update(id, func(reg registry.Registry) (registry.Registry, error) { return reg, nil })
	}
	finish := func(tx registry.Tx, to registry.Status) (string, error) {
		rep := txReport("recover", late, tx)
		err := opt.finish(ctx, &rep, tx, to)
		return rep.Transaction.Status, err
	}
	is := func(id string, status registry.Status, epoch int64) {
		t.Helper()
		if tx := now(id); tx.Status != status || tx.Epoch != epoch {
			t.Errorf("%s is %s at epoch %d, want %s at epoch %d", id, tx.Status, tx.Epoch, status, epoch)
		}
	}

	t.Run("recover holds the transaction to the end", func(t *testing.T) {
		mine := takenOver(died("A").ID)
		if reported, err := finish(mine, registry.Committed); err != nil || reported != "COMMITTED" {
			t.Fatalf("%s, %v", reported, err)
		}
		is("A", registry.Committed, 2)
	})
	t.Run("another recover took the transaction over", func(t *testing.T) {
		mine := takenOver(died("B").ID)
		theirs := takenOver("B")
		if mine.Epoch != 2 || theirs.Epoch != 3 {
			t.Fatalf("epochs %d and %d", mine.Epoch, theirs.Epoch)
		}
		for _, to := range []registry.Status{registry.Committed, registry.Partial} {
			reported, err := finish(mine, to)
			if !errors.Is(err, registry.ErrStaleEpoch) || !strings.Contains(err.Error(), "taken over") || reported != "QUARANTINED" {
				t.Errorf("a recover that lost the transaction set it to %s: reported %s, %v", to, reported, err)
			}
			is("B", registry.Quarantined, 3)
		}
		// The one that holds it ends it, and the first cannot change that.
		if reported, err := finish(theirs, registry.Partial); err != nil || reported != "PARTIAL" {
			t.Fatalf("%s, %v", reported, err)
		}
		if _, err := finish(mine, registry.Landed); !errors.Is(err, registry.ErrStaleEpoch) {
			t.Errorf("a recover that lost the transaction landed it: %v", err)
		}
		is("B", registry.Partial, 3)
	})
	t.Run("a person releases a quarantined transaction", func(t *testing.T) {
		seen := died("C")
		if reported, err := finish(seen, registry.Landed); err != nil || reported != "LANDED" {
			t.Fatalf("%s, %v", reported, err)
		}
		is("C", registry.Landed, 2) // taken over on the way
	})
	t.Run("a person releases what a recover holds", func(t *testing.T) {
		seen := died("D")
		recovering := takenOver("D")
		if reported, err := finish(seen, registry.Landed); err != nil || reported != "LANDED" {
			t.Fatalf("%s, %v", reported, err)
		}
		is("D", registry.Landed, 3)
		if _, err := finish(recovering, registry.Committed); !errors.Is(err, registry.ErrStaleEpoch) {
			t.Errorf("the recover that was shut out set the status: %v", err)
		}
		is("D", registry.Landed, 3)
	})
	t.Run("a person releases a partial transaction", func(t *testing.T) {
		if _, err := finish(takenOver(died("E").ID), registry.Partial); err != nil {
			t.Fatal(err)
		}
		if reported, err := finish(now("E"), registry.Landed); err != nil || reported != "LANDED" {
			t.Fatalf("%s, %v", reported, err)
		}
		is("E", registry.Landed, 2)
	})
	t.Run("a partial transaction was retried before its release", func(t *testing.T) {
		if _, err := finish(takenOver(died("F").ID), registry.Partial); err != nil {
			t.Fatal(err)
		}
		seen := now("F")
		// A retry reserves it again, at a new epoch, and commits.
		retried := update("F", func(reg registry.Registry) (registry.Registry, error) {
			again := seen
			again.Continues = seen.Epoch // planned after the attempt that recover ended
			reg, d, err := registry.Reserve(reg, again, false, late, ropt)
			if err != nil || d.Outcome != registry.Granted {
				t.Fatalf("reserve again: %+v, %v", d, err)
			}
			for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed} {
				if reg, err = registry.Advance(reg, "F", seen.Epoch+1, to, late, ropt); err != nil {
					return reg, err
				}
			}
			return reg, nil
		})
		if reported, err := finish(seen, registry.Landed); !errors.Is(err, registry.ErrStaleEpoch) || reported != "PARTIAL" {
			t.Errorf("the release ended an attempt that the person has not seen: reported %s, %v", reported, err)
		}
		is("F", registry.Committed, retried.Epoch)
	})
}

// overtaking is a coordinator at which another process takes a transaction
// over right after the records of its writes are stored, which is the last
// thing that recover does before it sets the final status.
type overtaking struct {
	coord.Coordinator
	now   func() time.Time
	epoch int64 // the epoch of the other process
}

func (c *overtaking) RecordWrites(ctx context.Context, id string, epoch int64, writes []coord.Write) error {
	if err := c.Coordinator.RecordWrites(ctx, id, epoch, writes); err != nil {
		return err
	}
	_, err := coord.Update(ctx, c.Coordinator, func(reg registry.Registry) (next registry.Registry, err error) {
		next, c.epoch, err = registry.TakeOver(reg, id, c.now())
		return next, err
	})
	return err
}

// Two runs of recover on one transaction: the second takes it over while the
// first works. The first then has no say about how the transaction ended
// (DESIGN.md 13.3, "Bound to the epoch").
func TestRecoverThatWasOvertakenSetsNoStatus(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	id := f.dies(f.options("pr"))
	later := func() time.Time { return time.Now().Add(10 * time.Minute) }

	store := &overtaking{Coordinator: f.c, now: later}
	rep, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: store, TxID: id, Now: later})
	if !errors.Is(err, registry.ErrStaleEpoch) || !strings.Contains(err.Error(), "taken over") {
		t.Fatalf("recover ended a transaction that it no longer held: %+v, %v", rep.Transaction, err)
	}
	if rep.Transaction.Status != "QUARANTINED" {
		t.Errorf("the report says %s", rep.Transaction.Status)
	}
	if tx := f.tx(id); tx.Status != registry.Quarantined || tx.Epoch != store.epoch || store.epoch < 3 {
		t.Errorf("the transaction is %s at epoch %d, and the other process took it over at epoch %d", tx.Status, tx.Epoch, store.epoch)
	}
	// The run that holds it now ends it.
	if rep, err := f.recover(id, 10*time.Minute); err != nil || rep.Transaction.Status != "PARTIAL" || f.status(id) != registry.Partial {
		t.Fatalf("%+v %+v, %v", rep, rep.Findings, err)
	}
}

// unplannable returns the engine of the fixture, except that it cannot make
// the plan by which recover asks what is left of a change.
func (f *applyFixture) unplannable() string {
	f.t.Helper()
	if runtime.GOOS == "windows" {
		f.t.Skip("the engine that fails a plan is a shell script")
	}
	wrapper := filepath.Join(f.t.TempDir(), "engine")
	script := "#!/bin/sh\nif [ \"$1\" = plan ]; then for a in \"$@\"; do case \"$a\" in -out=*/check.plan)\n" +
		"  echo 'Error: the provider does not answer' >&2\n  exit 1;;\nesac; done; fi\nexec '" + f.bin + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
	return wrapper
}

// Recover cannot plan the change again, so nothing says what is left of it.
// The transaction becomes PARTIAL, and the report says that it needs
// attention, with what to do: exit code 4 (DESIGN.md 13.7, 13.11).
func TestRecoverNeedsAttentionWhenItCannotPlan(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	id := f.dies(f.options("pr"))
	created := createdID(t, f.c, id, "terraform_data.ok")

	working := f.bin
	f.bin = f.unplannable()
	rep, log := f.recoverLogged(id)
	f.bin = working
	if !strings.Contains(log, "could not plan the change again") {
		t.Fatalf("the plan of what is left was made:\n%s", log)
	}
	if rep.Transaction.Status != "PARTIAL" || f.status(id) != registry.Partial {
		t.Fatalf("the report says %s, the registry %s", rep.Transaction.Status, f.status(id))
	}
	if rep.Result != report.NeedsAttention || rep.ExitCode() != 4 || len(rep.Findings) != 1 {
		t.Fatalf("a PARTIAL transaction with result %s, exit code %d: %+v", rep.Result, rep.ExitCode(), rep.Findings)
	}
	finding := rep.Findings[0]
	want := report.Finding{
		Code: "PARTIAL_APPLY", Blocking: true, Message: finding.Message,
		NextActions: []report.Action{{Action: "retry", Command: []string{"tfbraid", "apply", "-tx", id}}},
	}
	if got := must(json.Marshal(finding)); string(got) != string(must(json.Marshal(want))) {
		t.Errorf("finding = %s\n     want %s", got, must(json.Marshal(want)))
	}
	for _, part := range []string{"could not be planned again", "in the log of this run", "retry"} {
		if !strings.Contains(finding.Message, part) {
			t.Errorf("the message does not say %q: %s", part, finding.Message)
		}
	}
	// Why the plan failed is what the engine printed: the log of the run has
	// it, and the report does not.
	if strings.Contains(finding.Message, "the provider does not answer") || !strings.Contains(log, "the provider does not answer") {
		t.Errorf("what the engine printed: in the message %q, in the log:\n%s", finding.Message, log)
	}
	// The state was made safe all the same, and the log says how the writes
	// went as far as the journal tells.
	if got := f.attribute("ok", "id"); got != created {
		t.Errorf("ok has ID %q, the created object has %q", got, created)
	}
	for name, w := range f.recorded(id) {
		if w.Outcome == "" || w.AfterDigest != f.digest(name) {
			t.Errorf("%s after recover: recorded %+v, the state has %q", name, w, f.digest(name))
		}
	}

	// The retry, which the finding names, finds out what is left and does it.
	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	if got := f.attribute("ok", "id"); got != created {
		t.Errorf("ok was created again: ID %q, was %q", got, created)
	}
}
