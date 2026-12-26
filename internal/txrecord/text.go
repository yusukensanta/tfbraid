package txrecord

import (
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/logline"
)

// Text writes the document for a person: the same content as the JSON, each
// record in the order in which its parts came to be: the reservation, the
// journal, the writes with how they ended, the runs, and what reconcile found
// afterwards.
//
// Every line goes through logline.Printf, which is what keeps a name on its
// line in the log (DESIGN.md 13.10): a name is an argument, never part of a
// format, and one that a change chose is written with %q, so that it also
// shows where it ends.
func (d Document) Text(out io.Writer) error {
	w := &sticky{w: out}
	for i, r := range d.Transactions {
		if i > 0 {
			io.WriteString(w, "\n")
		}
		r.text(printer{w})
	}
	return w.err
}

// sticky remembers the first error of a writer and writes nothing after it.
type sticky struct {
	w   io.Writer
	err error
}

func (s *sticky) Write(p []byte) (int, error) {
	if s.err == nil {
		_, s.err = s.w.Write(p)
	}
	return len(p), s.err
}

type printer struct{ w io.Writer }

// line writes one line at a depth. An argument of any string type counts as
// a name, as a string does for logline.
func (p printer) line(depth int, format string, args ...any) {
	for i, a := range args {
		if v := reflect.ValueOf(a); v.Kind() == reflect.String {
			args[i] = v.String()
		}
	}
	logline.Printf(p.w, strings.Repeat("  ", depth), format, args...)
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// quoted writes names as a list, each in quotes.
func quoted(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = strconv.Quote(n)
	}
	return strings.Join(out, ", ")
}

func (r Record) text(p printer) {
	p.line(0, "transaction %q", r.ID)
	for _, n := range r.Notes {
		p.line(1, "note %s: %s", n.Code, n.Message)
	}
	if r.hasWithheld() {
		p.line(1, "IDs of objects are withheld, as they can be secrets: -object-ids prints them")
	}
	if t := r.Transaction; t != nil {
		t.text(p, r.Source)
	}
	if t := r.Ticket; t != nil {
		p.line(1, "waiting in the queue since %s, until %s unless renewed", stamp(t.Since), stamp(t.Until))
		if t.PRRef != "" {
			p.line(2, "pull request %q", t.PRRef)
		}
		footprintText(p, 2, t.Footprint)
	}
	p.line(1, "journal: %s", count(len(r.Events), "event"))
	for _, e := range r.Events {
		e.text(p)
	}
	p.line(1, "writes: %s", count(len(r.Writes), "address"))
	for _, w := range r.Writes {
		writeText(p, w)
	}
	p.line(1, "attempts: %s", count(len(r.Attempts), "run"))
	for _, a := range r.Attempts {
		p.line(2, "%s  %s by %s  ended %s: began %s, ended %s", a.ID, a.Kind, a.ActorKind, a.Outcome, stamp(a.BeganAt), stamp(a.EndedAt))
		p.line(3, "queued %s, planned %s with %d plans made again, applied %s; footprint of %d, plan of %d",
			a.Queued.String(), a.Planning.String(), a.Replans, a.Applying.String(), a.Claims, a.Writes)
	}
	p.line(1, "reconcile put a difference down to it: %s", count(len(r.Verifications), "run"))
	for _, v := range r.Verifications {
		p.line(2, "at %s, up to log position %d, state serial %d, commit %q", stamp(v.At), v.Seq, v.Serial, v.CommitSHA)
		p.line(3, "of the whole run: checked %d, drifted %d, repaired %d, not as configured %d, skipped %d; put down to transactions %d, to outside %d, to nothing known %d",
			v.Checked, v.Drifted, v.Repaired, v.ConfigDifferences, v.Skipped, v.ByTransaction, v.ByOutside, v.ByUnknown)
		p.line(3, "transactions: %s", quoted(v.Transactions))
	}
}

// count writes a number of things; the plural of "address" is the one that
// needs more than an s.
func count(n int, thing string) string {
	switch {
	case n == 0:
		return "none"
	case n == 1:
		return "1 " + thing
	case strings.HasSuffix(thing, "s"):
		return strconv.Itoa(n) + " " + thing + "es"
	}
	return strconv.Itoa(n) + " " + thing + "s"
}

func (t Transaction) text(p printer, source string) {
	p.line(1, "from the %s: kind %s, status %s, epoch %d", source, t.Kind, t.Status, t.Epoch)
	p.line(2, "actor %s %q", t.Actor.Kind, t.Actor.Name)
	if t.PRRef != "" {
		p.line(2, "pull request %q", t.PRRef)
	}
	p.line(2, "base commit %q", t.BaseSHA)
	p.line(2, "head commit %q", t.HeadSHA)
	if t.Reverts != "" {
		p.line(2, "rolls back transaction %q", t.Reverts)
	}
	p.line(2, "plan digest %q", t.PlanDigest)
	p.line(2, "engine %q", t.Engine)
	p.line(2, "state lineage %q, serial %d when it was read; log position %d before that", t.Lineage, t.BaseSerial, t.SnapshotSeq)
	if t.CommittedSeq != 0 {
		p.line(2, "committed at log position %d", t.CommittedSeq)
	}
	if t.ReleasedSeq != 0 {
		p.line(2, "released at log position %d", t.ReleasedSeq)
	}
	if t.LandedSHA != "" {
		p.line(2, "landed with the base commit %q", t.LandedSHA)
	}
	if t.Dirty {
		p.line(2, "an earlier attempt may have changed something (dirty)")
	}
	if len(t.Inputs) > 0 {
		p.line(2, "inputs outside git: %s", quoted(t.Inputs))
	}
	p.line(2, "created %s, last changed %s", stamp(t.CreatedAt), stamp(t.UpdatedAt))
	if t.LeaseUntil != nil {
		p.line(2, "lease until %s", stamp(*t.LeaseUntil))
	}
	footprintText(p, 2, t.Footprint)
}

func footprintText(p printer, depth int, claims []Claim) {
	p.line(depth, "footprint: %s", count(len(claims), "key"))
	for _, c := range claims {
		more := ""
		if len(c.Changed) > 0 {
			more += ", changed " + quoted(c.Changed)
		}
		if c.Reason != "" {
			more += ", reason " + strconv.Quote(c.Reason)
		}
		p.line(depth+1, "%s %q%s", c.Mode, c.Key, more)
	}
}

// text writes an event as it is stored: the type as it is, whatever it is,
// and every field that has something.
func (e Event) text(p printer) {
	fields := ""
	for _, f := range []struct{ name, value string }{
		{"address", e.Address}, {"action", e.Action}, {"id_key", e.IDKey}, {"id_value", e.IDValue},
	} {
		if f.value != "" {
			fields += "  " + f.name + "=" + strconv.Quote(f.value)
		}
	}
	if e.IDWithheld {
		fields += "  id_value=" + Withheld // without quotes: no stored value
	}
	p.line(2, "%d  %s  %q%s", e.N, stamp(e.At), e.Type, fields)
	if a := e.Approval; a != nil {
		p.line(3, "approved by %q for attempt %d: base commit %q, head commit %q, tree %q", a.By, a.Epoch, a.Base, a.Head, a.Tree)
		fetched := "nothing"
		if a.Fetched != "" {
			fetched = "with the keyed digest " + strconv.Quote(a.Fetched)
		}
		p.line(3, "plan digest %q, what init fetched: %s", a.PlanDigest, fetched)
		if len(a.Inputs) > 0 {
			p.line(3, "inputs outside git: %s", quoted(a.Inputs))
		}
	}
}

func writeText(p printer, w coord.Write) {
	outcome := w.Outcome
	if outcome == "" {
		outcome = "no outcome recorded"
	}
	p.line(2, "%q  %s  %s  rollback %s", w.Address, w.Action, outcome, w.RollbackClass)
	if len(w.ChangedPaths) > 0 {
		p.line(3, "changed paths: %s", quoted(w.ChangedPaths))
	}
	p.line(3, "keyed digest before %s, after %s", orNone(w.BeforeDigest), orNone(w.AfterDigest))
}

func orNone(digest string) string {
	if digest == "" {
		return "none (no object)"
	}
	return strconv.Quote(digest)
}

func (r Record) hasWithheld() bool {
	held := func(claims []Claim) bool {
		return slices.ContainsFunc(claims, func(c Claim) bool { return c.IDWithheld })
	}
	return slices.ContainsFunc(r.Events, func(e Event) bool { return e.IDWithheld }) ||
		r.Transaction != nil && held(r.Transaction.Footprint) || r.Ticket != nil && held(r.Ticket.Footprint)
}
