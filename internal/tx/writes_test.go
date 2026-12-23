package tx

import (
	"reflect"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
)

func TestPlannedWrites(t *testing.T) {
	writes := []discover.Write{
		{Address: "t.b", Action: "update", Changed: []string{"tags"}},
		{Address: "t.b", Deposed: "abc", Action: "delete"},
		{Address: "t.a", Action: "replace"},
		{Address: "t.new", Action: "create"},
	}
	before := map[string]string{"t.a": "a0", "t.b": "b0", "t.new": ""}
	first := planned(nil, writes, before)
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
	retry := planned(earlier, []discover.Write{{Address: "t.new", Action: "replace"}, {Address: "t.b", Action: "update", Changed: []string{"name"}}},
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

func TestOutcome(t *testing.T) {
	start, end, fail := "apply_start", "apply_complete", "apply_errored"
	tests := []struct {
		name      string
		action    string
		events    []string
		succeeded bool
		changed   bool
		want      string
	}{
		{"the whole plan was applied", "update", []string{start, end}, true, true, "applied"},
		// Not every action reports events, so success of the whole is enough.
		{"applied without events", "forget", nil, true, true, "applied"},
		{"ended although the apply failed elsewhere", "create", []string{start, end}, false, true, "applied"},
		{"errored", "create", []string{start, fail}, false, true, "failed"},
		{"errored and left nothing", "update", []string{start, fail}, false, false, "failed"},
		{"never begun", "create", nil, false, false, "not_started"},
		{"begun and not ended", "create", []string{start}, false, false, "in_doubt"},
		{"replaced", "replace", []string{start, end, start, end}, false, true, "applied"},
		{"deleted, creation errored", "replace", []string{start, end, start, fail}, false, true, "failed"},
		{"deleted, creation begun", "replace", []string{start, end, start}, false, true, "in_doubt"},
		{"deleted, creation never begun", "replace", []string{start, end}, false, true, "failed"},
		{"no events, but the state shows it", "import", nil, false, true, "applied"},
	}
	for _, tt := range tests {
		var p progress
		for _, e := range tt.events {
			p = p.with(e)
		}
		if got := outcome(tt.action, p, tt.succeeded, tt.changed); got != tt.want {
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
