package tx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// listed is a coordinator that has a history, a registry, and journals.
type listed struct {
	coord.NoLog
	history []registry.Tx
	damaged error
	reg     registry.Registry
	journal map[string][]coord.Event
	read    *[]string // the journals that were read
}

func (l listed) Load(context.Context) (registry.Registry, coord.Version, error) {
	return l.reg, "", nil
}

func (l listed) Transactions(context.Context, time.Time) ([]registry.Tx, error) {
	return l.history, l.damaged
}

func (l listed) Events(_ context.Context, id string) ([]coord.Event, error) {
	*l.read = append(*l.read, id)
	return l.journal[id], nil
}

var listNow = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

// txAt is a transaction that was created, and changed status last, so many
// hours before listNow.
func txAt(id, actor, pr string, status registry.Status, hours int, set ...func(*registry.Tx)) registry.Tx {
	at := listNow.Add(-time.Duration(hours) * time.Hour)
	kind, name, _ := strings.Cut(actor, ":")
	tx := registry.Tx{ID: id, Kind: "change", Status: status, Actor: registry.Actor{Kind: kind, Name: name}, PRRef: pr, HeadSHA: "head-" + id,
		Epoch: 1, CommittedSeq: 1, CreatedAt: at, UpdatedAt: at}
	for _, f := range set {
		f(&tx)
	}
	return tx
}

func ran(typ, actor string) coord.Event {
	return coord.Event{Type: typ, IDKey: coord.EventActor, IDValue: actor}
}

func listOf(t *testing.T, c coord.Coordinator, actor, pr string) (report.Report, []string) {
	t.Helper()
	rep, err := List(ctx, ListOptions{Coordinator: c, Actor: actor, PRRef: pr, Since: listNow.Add(-24 * time.Hour), Now: listNow, Log: &bytes.Buffer{}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range rep.Transactions {
		got = append(got, strings.TrimSpace(x.ID+" "+x.Status+" "+strings.Join(x.Roles, ",")))
	}
	return rep, got
}

func TestList(t *testing.T) {
	twice := func(tx *registry.Tx) { tx.Epoch = 2 }
	never := func(tx *registry.Tx) { tx.CommittedSeq = 0 }
	const me, you = "agent:me", "human:you"
	held := txAt("HELD", me, "o/r#1", registry.Partial, 100, never) // older than the window, and still in the way
	old := txAt("OLD", me, "o/r#1", registry.Landed, 30)            // ended before the window
	reg := registry.New()
	reg.Txs = []registry.Tx{held, old, txAt("NEW", me, "o/r#2", registry.Committed, 1)}
	reg.Tickets = []registry.Ticket{{TxID: "WAITS", PRRef: "o/r#1", Since: listNow.Add(-time.Minute), Until: listNow.Add(time.Hour)}}
	read := []string{}
	c := listed{
		reg:  reg,
		read: &read,
		history: []registry.Tx{
			// The registry is newer than the history, and wins.
			txAt("NEW", "agent:stale", "o/r#2", registry.Reserved, 1),
			txAt("MINE", me, "o/r#1", registry.Landed, 2),
			txAt("RECOVERED", you, "o/r#1", registry.Committed, 3, twice),
			txAt("RELEASED", you, "o/r#3", registry.Landed, 4, never),
			txAt("BOTH", me, "o/r#3", registry.Landed, 5, twice),
			txAt("UNTOUCHED", you, "o/r#1", registry.Landed, 6),
			// The journal of a transaction that recover cannot have touched
			// is not read, whatever it says.
			txAt("CLEAN", you, "o/r#4", registry.Landed, 7),
		},
		journal: map[string][]coord.Event{
			"RECOVERED": {ran(coord.EventRecoverRun, me)},
			"RELEASED":  {ran(coord.EventRecoverRun, "agent:me2"), ran(coord.EventReleaseRun, me)},
			"BOTH":      {ran(coord.EventReleaseRun, me)},
			"UNTOUCHED": {ran(coord.EventRecoverRun, me)},
			// Neither is a record of who: another type, and another key.
			"HELD": {{Type: "apply_start", IDKey: coord.EventActor, IDValue: me}, {Type: coord.EventRecoverRun, IDKey: "epoch", IDValue: me}},
		},
	}
	rep, got := listOf(t, c, me, "")
	want := []string{"NEW COMMITTED started", "MINE LANDED started", "RECOVERED COMMITTED ran_recover", "RELEASED LANDED ran_release",
		"BOTH LANDED started,ran_release", "HELD PARTIAL started"}
	if !slices.Equal(got, want) {
		t.Errorf("by actor:\ngot  %q\nwant %q", got, want)
	}
	slices.Sort(read)
	if want := []string{"BOTH", "HELD", "RECOVERED", "RELEASED"}; !slices.Equal(read, want) {
		t.Errorf("journals read: %q, want %q", read, want)
	}
	if x := rep.Transactions[0]; x.Actor != me || x.PRRef != "o/r#2" || x.HeadSHA != "head-NEW" || !x.Since.Equal(listNow.Add(-time.Hour)) ||
		x.Updated == nil || !x.Updated.Equal(listNow.Add(-time.Hour)) {
		t.Errorf("%+v", x)
	}
	if q := rep.Query; q.Actor != me || q.PRRef != "" || !q.Since.Equal(listNow.Add(-24*time.Hour)) || q.Incomplete {
		t.Errorf("%+v", q)
	}

	// By pull request: with the run that waits, which has no actor.
	_, got = listOf(t, c, "", "o/r#1")
	if want := []string{"WAITS WAITING", "MINE LANDED", "RECOVERED COMMITTED", "UNTOUCHED LANDED", "HELD PARTIAL"}; !slices.Equal(got, want) {
		t.Errorf("by pull request: %q", got)
	}
	// Both at once narrow each other, and a ticket has no actor to match.
	_, got = listOf(t, c, me, "o/r#1")
	if want := []string{"MINE LANDED started", "RECOVERED COMMITTED ran_recover", "HELD PARTIAL started"}; !slices.Equal(got, want) {
		t.Errorf("by both: %q", got)
	}
	if _, got = listOf(t, c, "agent:m", ""); got != nil {
		t.Errorf("a name is compared as it is: %q", got)
	}

	// A history that could be read in part is listed and said to be a part.
	c.damaged = errors.Join(coord.ErrDamaged, errors.New("decode tx/X/record.json"))
	if rep, got = listOf(t, c, me, ""); !rep.Query.Incomplete || len(got) != 6 || !strings.Contains(rep.Markdown(), "may be incomplete") {
		t.Errorf("%+v %q", rep.Query, got)
	}
	c.damaged = errors.New("no network")
	if _, err := List(ctx, ListOptions{Coordinator: c, Actor: me, Since: listNow, Now: listNow}); err == nil {
		t.Error("an unreadable history was listed as empty")
	}
}

// One journal that cannot be read does not take the list with it; a store that
// cannot be reached does.
type oneBroken struct {
	listed
	err error
}

func (u oneBroken) Events(ctx context.Context, id string) ([]coord.Event, error) {
	if id == "BROKEN" {
		return nil, u.err
	}
	return u.listed.Events(ctx, id)
}

func TestListWithAnUnreadableJournal(t *testing.T) {
	read := []string{}
	never := func(tx *registry.Tx) { tx.CommittedSeq = 0 }
	c := oneBroken{listed: listed{reg: registry.New(), read: &read, journal: map[string][]coord.Event{"GOOD": {ran(coord.EventRecoverRun, "agent:me")}},
		history: []registry.Tx{
			txAt("BROKEN", "agent:me", "o/r#1", registry.Landed, 1, never),
			txAt("GOOD", "human:you", "o/r#1", registry.Landed, 2, never),
		}}, err: fmt.Errorf("%w: decode x", coord.ErrDamaged)}
	rep, got := listOf(t, c, "agent:me", "")
	if want := []string{"BROKEN LANDED started", "GOOD LANDED ran_recover"}; !slices.Equal(got, want) || !rep.Query.Incomplete {
		t.Errorf("%q, incomplete %t", got, rep.Query.Incomplete)
	}
	c.err = errors.New("no network")
	if _, err := List(ctx, ListOptions{Coordinator: c, Actor: "agent:me", Since: listNow.Add(-24 * time.Hour), Now: listNow}); err == nil {
		t.Error("an outage was listed as if nothing were missing")
	}
}

// The names of a list came from outside. In the text they stay on their line.
func TestListKeepsANameOnItsLine(t *testing.T) {
	const hostile = "x\n| 01FORGED | COMMITTED |\x1b[2K\u202e"
	read := []string{}
	c := listed{reg: registry.New(), read: &read, history: []registry.Tx{txAt("A", "agent:"+hostile, hostile, registry.Landed, 1)}}
	rep, got := listOf(t, c, "agent:"+hostile, hostile)
	text := rep.Markdown()
	if len(got) != 1 || strings.ContainsAny(text, "\x1b\u202e") || strings.Contains(text, "\n| 01FORGED") || !strings.Contains(text, `\x1b[2K`) {
		t.Errorf("%q\n%q", got, text)
	}
	if doc, err := json.Marshal(rep); err != nil || !json.Valid(doc) {
		t.Fatal(err)
	}
	for _, f := range rep.Findings {
		t.Errorf("a finding: %+v", f)
	}
}

// unrecorded takes no record of who ran a command.
type unrecorded struct{ coord.Coordinator }

func (d unrecorded) AppendEvent(ctx context.Context, id string, e coord.Event) error {
	if e.Type == coord.EventRecoverRun || e.Type == coord.EventReleaseRun {
		return errors.New("the log takes nothing")
	}
	return d.Coordinator.AppendEvent(ctx, id, e)
}

// Who recovers and who releases is on record before anything is done, and
// what cannot be recorded is not done. Needs an engine.
func TestRecoverAndReleaseAreOnRecord(t *testing.T) {
	for _, release := range []bool{false, true} {
		t.Run(fmt.Sprint("release=", release), func(t *testing.T) {
			f := newApplyFixture(t)
			f.branch("pr", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" }`})
			id := f.dies(f.options("pr"))
			who := registry.Actor{Kind: "human", Name: "operator"}
			run := func(c coord.Coordinator) (report.Report, error) {
				return Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: c, TxID: id, Release: release, Actor: who,
					Now: func() time.Time { return time.Now().Add(10 * time.Minute) }})
			}
			before, _, err := f.c.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			said := "is not taken over"
			typ, role := coord.EventRecoverRun, roleRanRecover
			if release {
				said, typ, role = "is not released", coord.EventReleaseRun, roleRanRelease
			}
			if _, err := run(unrecorded{f.c}); err == nil || !strings.Contains(err.Error(), said) {
				t.Fatalf("without a record: %v", err)
			}
			held, _ := before.Find(id)
			after, _, err := f.c.Load(ctx)
			if got, _ := after.Find(id); err != nil || got.Epoch != held.Epoch || !got.Status.Holds() {
				t.Fatalf("something was done: %+v, %v", got, err)
			}
			if _, err := run(f.c); err != nil {
				t.Fatal(err)
			}
			events, err := f.c.Events(ctx, id)
			if err != nil || !slices.ContainsFunc(events, func(e coord.Event) bool {
				return e.Type == typ && e.IDKey == coord.EventActor && e.IDValue == "human:operator"
			}) {
				t.Fatalf("no %s of the actor: %+v, %v", typ, events, err)
			}
			rep, err := List(ctx, ListOptions{Coordinator: f.c, Actor: "human:operator", Since: time.Now().Add(-time.Hour), Now: time.Now()})
			if err != nil || len(rep.Transactions) != 1 || rep.Transactions[0].ID != id || !slices.Equal(rep.Transactions[0].Roles, []string{role}) {
				t.Errorf("%+v, %v", rep.Transactions, err)
			}
		})
	}
}
