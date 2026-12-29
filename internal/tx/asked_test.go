package tx

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

func isAsked(e coord.Event) bool {
	return e.Type == coord.EventRecoverRun || e.Type == coord.EventReleaseRun || e.Type == coord.EventLandRun
}

// aJournalsFile is a kept state with its file and the key of its digest.
type aJournalsFile struct {
	path, id  string
	key, data []byte
}

func journalsFile(t *testing.T) aJournalsFile {
	t.Helper()
	k := aJournalsFile{path: filepath.Join(t.TempDir(), "kept.tfstate"), id: "01KD4T0000000000000000000E", key: []byte("key"), data: []byte("{}")}
	if err := os.WriteFile(k.path, k.data, 0o600); err != nil {
		t.Fatal(err)
	}
	return k
}

// conclusions is everything that recover draws from a journal, read as recover
// reads it: through attemptEvents.
func (k aJournalsFile) conclusions(all []coord.Event) string {
	events := attemptEvents(all)
	open := unsettled(events)
	// What a kept state is taken for, and what was to be written from it.
	kept := "refused"
	if state, err := readKept(k.path, k.key, k.id, events); err != nil {
		kept = err.Error()
	} else {
		kept = fmt.Sprint(state.written, state.base)
	}
	n := len(events)
	hint := n > 0 && events[n-1].Type == eventStateKept
	last, complete := lastAttempt(events)
	records := []coord.Write{{Address: "t.a", Action: "create", RollbackClass: "lossy"}, {Address: "t.b", Action: "create", RollbackClass: "lossy"},
		{Address: "t.c", Action: "update", RollbackClass: "reversible"}}
	// The lists of events are compared without the events in question, and
	// without the marks of recover, whose count of events grows with them.
	return fmt.Sprintf("%v\n%t\n%v\n%v %t\n%v\n%v\n%v\n%v\n%d\n%v\n%v", kept, hint, journal(events), last, complete, journal(last), planOfLast(events),
		open, journal(open), settledEvents(events), unjournalled(records, events, map[string]string{}, false),
		recovered(records, events, map[string]string{}, map[string]rest{}, nil, map[string]bool{}))
}

// with returns events with an event of who asked at position p. A mark of a
// recover that read the journal after p counts it, as it would have then.
func with(events []coord.Event, p int, typ string) []coord.Event {
	out := slices.Insert(slices.Clone(events), p, coord.Event{Type: typ, IDKey: coord.EventActor, IDValue: "human:x"})
	for i, e := range out {
		if e.Type == eventJournalSettled {
			if n, err := strconv.Atoi(e.IDValue); err == nil && n > p {
				out[i].IDValue = strconv.Itoa(n + 1)
			}
		}
	}
	return out
}

// The events of who asked change nothing that recover concludes, wherever in a
// journal they are: not what began and did not end, not which attempt is the
// last and whether it is complete, not what it planned, and not what an
// earlier recover settled.
func TestAskedEventsChangeNoConclusion(t *testing.T) {
	mark := func(typ, epoch string) coord.Event { return coord.Event{Type: typ, IDKey: epochKey, IDValue: epoch} }
	at := func(typ, address, action, id string) coord.Event {
		return coord.Event{Type: typ, Address: address, Action: action, IDKey: "id", IDValue: id}
	}
	planned := func(address, epoch string) coord.Event {
		return coord.Event{Type: eventWritePlanned, Address: address, Action: "create", IDKey: beforeKey + epoch}
	}
	first := []coord.Event{
		mark(eventJournalBegun, "1"), planned("t.a", "1"), planned("t.b", "1"),
		at("apply_start", "t.a", "create", ""), at("apply_complete", "t.a", "create", "i-1"), at("apply_start", "t.b", "create", ""),
	}
	retried := append(slices.Clone(first),
		coord.Event{Type: eventJournalSettled, IDKey: eventsKey, IDValue: "6"},
		mark(eventJournalBegun, "3"), planned("t.b", "3"), at("apply_start", "t.b", "create", ""), at("apply_errored", "t.b", "create", ""),
		at("apply_start", "t.c", "update", ""), mark(eventJournalComplete, "3"))
	k := journalsFile(t)
	// An apply that the backend refused the state of, and kept it: what it was
	// to write, one event for each address, and then the file.
	refused := append(slices.Clone(first),
		coord.Event{Type: eventStateBase, Address: "t.a", IDValue: "d1"}, coord.Event{Type: eventStateBase, Address: "t.b", IDValue: "d2"},
		coord.Event{Type: eventStateKept, IDValue: keptDigest(k.key, k.id, k.data)})
	if got := k.conclusions(refused); !strings.HasPrefix(got, "[t.a t.b] map[t.a:d1 t.b:d2]\ntrue\n") {
		t.Fatalf("the kept state of the fixture: %s", got)
	}
	// A mark that names more events than are before it counts for nothing, and
	// must go on counting for nothing: to take it for one that names them all
	// would settle what nobody read.
	tooLarge := append(slices.Clone(first), coord.Event{Type: eventJournalSettled, IDKey: eventsKey, IDValue: "100"})
	tooLarge = append(tooLarge, retried[len(first)+1:]...)
	if n := settledEvents(attemptEvents(with(tooLarge, 0, coord.EventRecoverRun))); n != 0 {
		t.Errorf("a mark of 100 events settles %d", n)
	}
	for name, events := range map[string][]coord.Event{"a mark too large": tooLarge, "one attempt": first, "a retry after a recover": retried, "no marks": first[3:], "empty": nil,
		"a kept state": refused} {
		want := k.conclusions(events)
		for p := range len(events) + 1 {
			for _, typ := range []string{coord.EventRecoverRun, coord.EventReleaseRun, coord.EventLandRun} {
				got := with(events, p, typ)
				if c := k.conclusions(got); c != want {
					t.Errorf("%s: %s at %d changes what is concluded:\n%s\nwant\n%s", name, typ, p, c, want)
				}
				// And one of each, one after the other.
				if c := k.conclusions(with(got, p, coord.EventRecoverRun)); c != want {
					t.Errorf("%s: two events at %d change what is concluded", name, p)
				}
			}
		}
	}
}

// Random journals against the plain statement of what a mark means: of the
// events that it settles as they are stored, those that are left are settled.
func TestAskedEventsAndMarksAtRandom(t *testing.T) {
	types := []string{eventJournalBegun, "apply_start", "apply_complete", eventJournalSettled, coord.EventRecoverRun, coord.EventReleaseRun, coord.EventLandRun}
	random := rand.New(rand.NewPCG(42, 7))
	for range 20000 {
		all := make([]coord.Event, random.IntN(12))
		for i := range all {
			all[i] = coord.Event{Type: types[random.IntN(len(types))]}
			if all[i].Type == eventJournalSettled {
				all[i].IDKey, all[i].IDValue = eventsKey, strconv.Itoa(random.IntN(16)-2)
			}
		}
		kept := 0
		for _, e := range all[:max(0, settledEvents(all))] {
			if !coord.Asked(e.Type) {
				kept++
			}
		}
		got := attemptEvents(all)
		if n := settledEvents(got); n != kept || slices.ContainsFunc(got, isAsked) {
			t.Fatalf("%v: %d settled of %v, want %d", all, n, got, kept)
		}
	}
}

// losing records the event and then takes no change of the registry, as when
// the swap is refused.
type losing struct {
	coord.Coordinator
	down bool
}

func (c *losing) AppendEvent(ctx context.Context, id string, e coord.Event) error {
	c.down = c.down || isAsked(e)
	return c.Coordinator.AppendEvent(ctx, id, e)
}

func (c *losing) Swap(ctx context.Context, v coord.Version, next registry.Registry) error {
	if c.down {
		return errors.New("the swap is refused")
	}
	return c.Coordinator.Swap(ctx, v, next)
}

func (f *applyFixture) rolesOf(id, actor string) []string {
	f.t.Helper()
	rep, err := List(ctx, ListOptions{Coordinator: f.c, Actor: actor, Since: time.Now().Add(-time.Hour), Now: time.Now()})
	if err != nil {
		f.t.Fatal(err)
	}
	for _, x := range rep.Transactions {
		if x.ID == id {
			return x.Roles
		}
	}
	return nil
}

// killedAfterAsking runs recover in a process of its own that is killed right
// after the record; nil where the crash tests do not run.
var killedAfterAsking func(f *applyFixture, id string)

// A run that was recorded and then did nothing, because the swap was lost or
// the process died, is listed as what it asked for, and the transaction is as
// it was. Needs an engine.
func TestAskedAndNotDone(t *testing.T) {
	later := func() time.Time { return time.Now().Add(10 * time.Minute) }
	for _, release := range []bool{false, true} {
		for _, how := range []string{"swap lost", "killed"} {
			if release && how == "killed" {
				continue // the crash run recovers, and one of the two shows the point
			}
			t.Run(fmt.Sprintf("%s, release=%t", how, release), func(t *testing.T) {
				f := newApplyFixture(t)
				f.branch("pr", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" }`})
				id := f.dies(f.options("pr"))
				opts := RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Release: release,
					Actor: registry.Actor{Kind: "human", Name: "first"}, Now: later}

				// Looking records nobody.
				before, err := f.c.Events(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				looking := opts
				looking.Show, looking.Release = true, false
				if _, err := Recover(ctx, looking); err != nil {
					t.Fatal(err)
				}
				if events, err := f.c.Events(ctx, id); err != nil || !reflect.DeepEqual(events, before) {
					t.Errorf("-show wrote to the journal: %v", err)
				}

				role := roleRanRecover
				if release {
					role = roleRanRelease
				}
				attempts := f.attempts()
				if how == "killed" {
					if killedAfterAsking == nil {
						t.Skip("no process group to kill on this system")
					}
					killedAfterAsking(f, id)
				} else {
					// The lease has run out already in the registry, so that the
					// swap that is refused is the one that takes over or releases.
					if _, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
						return registry.Expire(reg, later()), nil
					}); err != nil {
						t.Fatal(err)
					}
					lost := opts
					lost.Coordinator = &losing{Coordinator: f.c}
					if _, err := Recover(ctx, lost); err == nil || !strings.Contains(err.Error(), "the swap is refused") {
						t.Fatalf("%v", err)
					}
				}
				reg, _, err := f.c.Load(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if held, ok := reg.Find(id); !ok || held.Epoch != 1 || !held.Status.Holds() || held.CommittedSeq != 0 {
					t.Fatalf("the transaction changed: %+v", held)
				}
				if got := f.rolesOf(id, "human:first"); !slices.Equal(got, []string{role}) {
					t.Errorf("roles %q", got)
				}

				// Another one gets it through, and both are found. Recover
				// leaves no attempt: the rates are of runs that apply.
				stored, err := f.c.Events(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				opts.Actor.Name = "second"
				if _, err := Recover(ctx, opts); err != nil {
					t.Fatal(err)
				}
				// The mark counts the events as they are stored, the record of
				// the run before among them: every version reads it so.
				if !release {
					after, err := f.c.Events(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					i := slices.IndexFunc(after, func(e coord.Event) bool { return e.Type == eventJournalSettled })
					if i < 0 || after[i].IDValue != strconv.Itoa(len(stored)) {
						t.Errorf("%d events were stored when recover read them; the mark: %+v of %+v", len(stored), i, after)
					}
				}
				for _, who := range []string{"human:first", "human:second"} {
					if got := f.rolesOf(id, who); !slices.Equal(got, []string{role}) {
						t.Errorf("%s: roles %q", who, got)
					}
				}
				if got := f.attempts(); len(got) != len(attempts) {
					t.Errorf("recover left %d attempts", len(got)-len(attempts))
				}
			})
		}
	}
}

// A rollback and a repair of reconcile have an actor of their own, and are
// found under it. Needs an engine.
func TestListFindsRollbackAndReconcile(t *testing.T) {
	f := newApplyFixture(t)
	applied := f.apply(f.options("a"))
	f.run(f.repo, "git", "merge", "-q", "a")
	if _, err := Land(ctx, LandOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: applied.Transaction.ID}); err != nil {
		t.Fatal(err)
	}
	opt := f.rollbackOptions(applied.Transaction.ID)
	opt.Actor = registry.Actor{Kind: "human", Name: "undoer"}
	undone := f.rollback(opt)
	// The base branch has a change that nobody applied.
	f.commit(map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d9" }`})
	repaired := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true, AutoApprove: true, Actor: registry.Actor{Kind: "system", Name: "repairer"}})
	if undone.Transaction == nil || repaired.Transaction == nil {
		t.Fatalf("%+v\n%+v", undone, repaired)
	}
	for actor, id := range map[string]string{"agent:test": applied.Transaction.ID, "human:undoer": undone.Transaction.ID, "system:repairer": repaired.Transaction.ID} {
		if got := f.rolesOf(id, actor); !slices.Equal(got, []string{roleStarted}) {
			t.Errorf("%s: roles %q of %s", actor, got, id)
		}
	}
}
