package report

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// A next action without a time has no property for it, in JSON and in the
// comment: an action says nothing about when unless tfbraid knows a time.
func TestNextActionWithoutATime(t *testing.T) {
	doc, err := json.Marshal(blocked())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(doc), "not_before") {
		t.Errorf("%s", doc)
	}
	if md := blocked().Markdown(); !strings.Contains(md, "What can be done: split, or wait.\n") || strings.Contains(md, "not before") {
		t.Errorf("%s", md)
	}
}

// A next action with a time has it as RFC 3339 in UTC, follows the schema,
// and the comment says it beside the action that it belongs to.
func TestNextActionNotBefore(t *testing.T) {
	r := blocked()
	// A time of another zone and with a fraction, as a registry can have it.
	lease := time.Date(2026, 12, 23, 12, 4, 10, 500, time.FixedZone("JST", 9*3600))
	r.Findings[0].ConflictsWith[0].Status = "RESERVED"
	r.Findings[0].NextActions[1].NotBefore = Until(lease)
	doc, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"action":"wait","after_tx":["01KD4M2Y1F5G8H0J3K6M9P2R4S"],"not_before":"2026-12-23T03:04:11Z"}`; !strings.Contains(string(doc), want) {
		t.Errorf("want %s in\n%s", want, doc)
	}
	if strings.Count(string(doc), "not_before") != 1 {
		t.Errorf("the action without a time has one: %s", doc)
	}
	if err := validate(t, doc); err != nil {
		t.Errorf("%v\n%s", err, doc)
	}
	if md := r.Markdown(); !strings.Contains(md, "What can be done: split, or wait (not before 2026-12-23 03:04:11Z).\n") {
		t.Errorf("%s", md)
	}
	// It reads back as the same moment.
	var back Report
	if err := json.Unmarshal(doc, &back); err != nil {
		t.Fatal(err)
	}
	if got := back.Findings[0].NextActions[1].NotBefore; !got.Equal(Until(lease)) || !back.Findings[0].NextActions[0].NotBefore.IsZero() {
		t.Errorf("%v", got)
	}

	// With a command, as recover has it.
	r = New("apply", now)
	r.Result = NeedsAttention
	r.Findings = []Finding{{
		Code: "STATE_NOT_COMMITTED", Blocking: true, Message: "Not written.",
		NextActions: []Action{{Action: "recover", Command: []string{"tfbraid", "recover", "01KD4M2Y1F5G8H0J3K6M9P2R4S"}, NotBefore: Until(lease)}},
	}}
	if doc, err = json.Marshal(r); err != nil {
		t.Fatal(err)
	}
	if err := validate(t, doc); err != nil {
		t.Errorf("%v\n%s", err, doc)
	}
	if md := r.Markdown(); !strings.Contains(md, "What can be done: recover (not before 2026-12-23 03:04:11Z).\n") {
		t.Errorf("%s", md)
	}
}

// The time of a report is the first whole second after the time that holds:
// a lease holds up to and including its end, and a report has whole seconds.
func TestUntil(t *testing.T) {
	whole := time.Date(2026, 12, 23, 3, 4, 10, 0, time.UTC)
	for _, tt := range []struct{ in, want time.Time }{
		{whole, whole.Add(time.Second)},
		{whole.Add(time.Nanosecond), whole.Add(time.Second)},
		{whole.Add(999 * time.Millisecond), whole.Add(time.Second)},
		{whole.In(time.FixedZone("x", -5*3600)), whole.Add(time.Second)},
	} {
		got := Until(tt.in)
		if !got.Equal(tt.want) || got.Location() != time.UTC || !got.After(tt.in) {
			t.Errorf("Until(%v) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

// The schema refuses a time that is none, so that an example or a report
// cannot carry a text there.
func TestNotBeforeIsATime(t *testing.T) {
	doc, err := json.Marshal(blocked())
	if err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(string(doc), `"action":"wait"`, `"action":"wait","not_before":"in five minutes"`, 1)
	if bad == string(doc) {
		t.Fatal("the report has no wait")
	}
	if err := validate(t, []byte(bad)); err == nil {
		t.Error("a text was taken for a time")
	}
}

// A time that RFC 3339 cannot carry is no time of a report: the second after
// the last one of the year 9999, which a store can have as the end of a
// lease, would make the whole report fail to encode.
func TestUntilWithoutAYearOfFourDigits(t *testing.T) {
	last := time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
	for _, in := range []time.Time{last, last.Add(500 * time.Millisecond), last.Add(time.Hour), time.Date(-1, 1, 1, 0, 0, 0, 0, time.UTC)} {
		if got := Until(in); !got.IsZero() {
			t.Errorf("Until(%v) = %v, want no time", in, got)
		}
	}
	// The second before is the last time that there is.
	if got, want := Until(last.Add(-time.Second)), last; !got.Equal(want) {
		t.Errorf("%v, want %v", got, want)
	}
	r := blocked()
	r.Findings[0].NextActions = []Action{{Action: "wait", AfterTx: []string{"01HOLDER"}, NotBefore: Until(last)}}
	doc, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(doc), "not_before") {
		t.Errorf("%s", doc)
	}
	if err := validate(t, doc); err != nil {
		t.Error(err)
	}
}
