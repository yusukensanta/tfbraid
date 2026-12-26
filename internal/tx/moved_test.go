//go:build unix

package tx

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// The tests in this file apply changes in which the engine moves an object to
// another address: by itself, between a resource without count and the first
// instance of one with count, or because a moved block says so. After such an
// apply the shared state must have, at the old address and at the new one,
// what the state of the engine has there (DESIGN.md 13.7, "Moves").

// instancesOf returns "address=input" for every managed instance of a state,
// sorted, with the status of an instance that is not sound.
func instancesOf(t *testing.T, data []byte) string {
	t.Helper()
	var st struct {
		Resources []struct {
			Mode, Type, Name string
			Instances        []struct {
				IndexKey   any `json:"index_key"`
				Status     string
				Deposed    string
				Attributes struct{ Input struct{ Value any } }
			}
		}
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &st); err != nil {
			t.Fatal(err)
		}
	}
	var out []string
	for _, r := range st.Resources {
		for _, i := range r.Instances {
			if r.Mode != "managed" {
				continue
			}
			address := r.Type + "." + r.Name
			switch key := i.IndexKey.(type) {
			case string:
				address += fmt.Sprintf("[%q]", key)
			case float64:
				address += fmt.Sprintf("[%v]", key)
			}
			out = append(out, fmt.Sprintf("%s=%v%s%s", address, i.Attributes.Input.Value, i.Status, i.Deposed))
		}
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// engineOwn returns the state that the engine leaves when it applies the
// configuration of a commit, by itself, to a copy of the shared state as it
// is now.
func (f *applyFixture) engineOwn(head string) []byte {
	f.t.Helper()
	dir := filepath.Join(f.t.TempDir(), "own")
	f.run(f.repo, "git", "worktree", "add", "-q", "--detach", dir, head)
	if err := os.WriteFile(filepath.Join(dir, "terraform.tfstate"), f.sharedState(), 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.run(dir, f.bin, "init")
	f.run(dir, f.bin, "apply", "-auto-approve")
	data, err := os.ReadFile(filepath.Join(dir, "terraform.tfstate"))
	if err != nil {
		f.t.Fatal(err)
	}
	return data
}

func resourceW(name, body string) string {
	return "resource \"terraform_data\" \"" + name + "\" {\n" + body + "\n}\n"
}

const movedWToV = "moved {\n  from = terraform_data.w\n  to   = terraform_data.v\n}\n"

// movingChanges are changes of one file, w.tf, from what is applied to what a
// pull request makes of it. In all but the last three the engine moves an
// object; those three are the neighbours in which it does not.
var movingChanges = []struct {
	name, before, after string
	// moves: the plan has a previous address, and the change holds the whole
	// state. writes are those of the report, by address.
	moves  bool
	writes string
}{
	{"count 0 on a resource without count", resourceW("w", `input = "w1"`), resourceW("w", "count = 0\n"+`input = "w1"`), true, "w[0] delete diff"},
	{"count 1 on a resource without count", resourceW("w", `input = "w1"`), resourceW("w", "count = 1\n"+`input = "w1"`), true, ""},
	{"count 1 on a resource without count, and an update", resourceW("w", `input = "w1"`), resourceW("w", "count = 1\n"+`input = "w2"`), true, "w[0] update diff"},
	{"count removed", resourceW("w", "count = 1\n"+`input = "w1"`), resourceW("w", `input = "w1"`), true, ""},
	{"count removed, and an update", resourceW("w", "count = 1\n"+`input = "w1"`), resourceW("w", `input = "w2"`), true, "w update diff"},
	{"count removed, and a replacement", resourceW("w", "count = 1\n"+`input = "w1"`+"\n"+`triggers_replace = "x"`),
		resourceW("w", `input = "w1"`+"\n"+`triggers_replace = "y"`), true, "w replace diff"},
	{"moved block", resourceW("w", `input = "w1"`), resourceW("v", `input = "w1"`) + movedWToV, true, ""},
	{"moved block, and an update", resourceW("w", `input = "w1"`), resourceW("v", `input = "w2"`) + movedWToV, true, "v update diff"},
	{"moved block, and a replacement", resourceW("w", `input = "w1"`+"\n"+`triggers_replace = "x"`),
		resourceW("v", `input = "w1"`+"\n"+`triggers_replace = "y"`) + movedWToV, true, "v replace diff"},
	{"moved block, and a delete", resourceW("w", `input = "w1"`), resourceW("v", "count = 0\n"+`input = "w1"`) + movedWToV, true, "v delete diff"},
	{"moved block from count to for_each, and an update", resourceW("w", "count = 2\n"+`input = "w1"`),
		resourceW("w", "for_each = toset([\"k\", \"l\"])\n"+`input = "w2"`) + "moved {\n  from = terraform_data.w[0]\n  to   = terraform_data.w[\"k\"]\n}\n",
		true, `w["k"] update diff, w["l"] create diff, w[1] delete diff`},
	// No move: the engine destroys and creates.
	{"count 1 and the resource removed", resourceW("w", "count = 1\n"+`input = "w1"`), "# gone\n", false, "w[0] delete diff"},
	{"for_each in place of count", resourceW("w", "count = 2\n"+`input = "w1"`), resourceW("w", "for_each = toset([\"k\", \"l\"])\n"+`input = "w1"`),
		false, `w["k"] create diff, w["l"] create diff, w[0] delete diff, w[1] delete diff`},
	{"for_each in place of no count", resourceW("w", `input = "w1"`), resourceW("w", "for_each = toset([\"k\"])\n"+`input = "w1"`), false, `w delete diff, w["k"] create diff`},
}

// After the apply of a change that moves an object, the shared state has what
// the engine leaves when it applies the same configuration to the same state
// by itself: nothing under the old address, and the object, changed or not,
// under the new one. Up to v0.2.5 the old address kept its entry, and a move
// that changed nothing else was not in the shared state at all.
func TestApplyOfAMovedInstance(t *testing.T) {
	for _, tc := range movingChanges {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newApplyFixture(t)
			f.branch("before", map[string]string{"w.tf": tc.before})
			f.appliedAndLanded("before")
			f.branch("change", map[string]string{"w.tf": tc.after})
			want := instancesOf(t, f.engineOwn("change"))

			rep := f.apply(f.options("change"))
			if rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.Status != "COMMITTED" {
				t.Fatalf("%+v %+v", rep, rep.Findings)
			}
			if got := writes(rep); got != tc.writes {
				t.Errorf("writes %q, want %q", got, tc.writes)
			}
			if got := has(rep, "w", "*"); got != tc.moves {
				t.Errorf("holds the whole state: %v, want %v: %+v", got, tc.moves, rep.Footprint)
			}
			// What the engine has by itself, at the old addresses and at the
			// new ones.
			if got := instancesOf(t, f.sharedState()); got != want {
				t.Errorf("the shared state has\n  %s\nand the engine, by itself, leaves\n  %s", got, want)
			}
			// The log says what the state has now at every address that it
			// names.
			for name, w := range f.recorded(rep.Transaction.ID) {
				if w.Outcome != "applied" || w.AfterDigest != f.digest(name) {
					t.Errorf("%s: recorded %+v, and the state has %q", name, w, f.digest(name))
				}
			}

			f.run(f.repo, "git", "merge", "-q", "--no-edit", "change")
			if rep := f.land(LandOptions{PRRef: "o/r#change"}); rep.Transaction.Status != "LANDED" {
				t.Errorf("landing: %+v", rep)
			}
			// Configuration, state, and reality agree: nothing is left to do,
			// and nothing to move.
			if out := f.run(f.root, f.bin, "plan", "-detailed-exitcode", "-no-color"); strings.Contains(out, "has moved to") {
				t.Errorf("a plan after the landing still moves:\n%s", out)
			}
			// The next change is one beside others again.
			if rep := f.plan("d", f.c); rep.Result != report.OK || has(rep, "w", "*") || writes(rep) != "d update diff" {
				t.Errorf("the next plan: %s, %+v %+v", writes(rep), rep.Footprint, rep.Findings)
			}
		})
	}
}

// The base branch moves an object and is not applied yet, and reconcile finds
// that object changed outside: what it reads is in the state under the new
// address only.
func TestReconcileOfAMovedInstance(t *testing.T) {
	for _, tc := range []struct{ name, before, after, drifted string }{
		{"count 1 on a resource without count", resourceW("w", `input = "w1"`), resourceW("w", "count = 1\n"+`input = "w1"`), "terraform_data.w[0]"},
		{"count removed", resourceW("w", "count = 1\n"+`input = "w1"`), resourceW("w", `input = "w1"`), "terraform_data.w"},
		{"moved block", resourceW("w", `input = "w1"`), resourceW("v", `input = "w1"`) + movedWToV, "terraform_data.v"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newApplyFixture(t)
			f.branch("before", map[string]string{"w.tf": tc.before})
			f.appliedAndLanded("before")
			f.commit(map[string]string{"w.tf": tc.after})
			want := instancesOf(t, f.engineOwn("main"))

			rep := f.reconcile(ReconcileOptions{Engine: f.bin, fake: &fakeReality{drifted: []string{tc.drifted}}})
			if got, want := codes(rep), "STATE_DRIFT "+strings.TrimPrefix(tc.drifted, "terraform_data."); rep.Result != report.OK || got != want {
				t.Errorf("%s: %s, want %s", rep.Result, got, want)
			}
			if got := instancesOf(t, f.sharedState()); got != want {
				t.Errorf("the shared state has\n  %s\nand the engine, by itself, leaves\n  %s", got, want)
			}
		})
	}
}

// A change that moves an object holds the whole state, so a change of the
// object under its old address is in its way and waits for it, and so would
// one under the new address be.
func TestAMoveAndAChangeOfTheOldAddressConflict(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("before", map[string]string{"w.tf": resourceW("w", "count = 1\n"+`input = "w1"`)})
	f.appliedAndLanded("before")
	f.branch("change", map[string]string{"w.tf": resourceW("w", `input = "w2"`)})
	f.branch("old", map[string]string{"w.tf": resourceW("w", "count = 1\n"+`input = "w9"`)})
	moving, old := f.plan("change", f.c), f.plan("old", f.c)
	if writes(moving) != "w update diff" || writes(old) != "w[0] update diff" {
		t.Fatalf("the plans write %q and %q", writes(moving), writes(old))
	}
	if got := conflicts(t, moving, old); !strings.Contains(got, "EXCLUSIVE_CHANGE") {
		t.Errorf("conflicts %q", got)
	}
	if rep := f.apply(f.options("change")); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	before := instancesOf(t, f.sharedState())
	if rep := f.apply(f.options("old")); rep.Result != report.Blocked || finding(rep, "EXCLUSIVE_CHANGE").Code == "" {
		t.Errorf("a change of the old address beside the move: %+v %+v", rep, rep.Findings)
	}
	if got := instancesOf(t, f.sharedState()); got != before {
		t.Errorf("a blocked apply changed the state: %s", got)
	}
}

// The rollback of a change in which the engine moved an object by itself is a
// change in which it moves the object back.
func TestRollbackOfAMovedInstance(t *testing.T) {
	for _, tc := range []struct{ name, before, after string }{
		{"count removed, and an update", resourceW("w", "count = 1\n"+`input = "w1"`), resourceW("w", `input = "w2"`)},
		{"count 1 on a resource without count, and an update", resourceW("w", `input = "w1"`), resourceW("w", "count = 1\n"+`input = "w2"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newApplyFixture(t)
			f.branch("before", map[string]string{"w.tf": tc.before})
			f.appliedAndLanded("before")
			want := instancesOf(t, f.sharedState())
			f.branch("change", map[string]string{"w.tf": tc.after})
			x := f.appliedAndLanded("change")

			rep := f.rollback(f.rollbackOptions(x))
			if rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.Status != "COMMITTED" || !has(rep, "w", "*") {
				t.Fatalf("%+v %+v", rep, rep.Findings)
			}
			if got := instancesOf(t, f.sharedState()); got != want {
				t.Errorf("after the rollback the shared state has\n  %s\nand before the change it had\n  %s", got, want)
			}
			if rb := rep.Rollback; !rb.Compared || rb.Restored != 1 || rb.Differing != 0 {
				t.Errorf("%+v %+v", rb, rep.Findings)
			}
		})
	}
}

// The backend refuses the state of an apply that moved an object, and the
// user named a place for it: recover takes both addresses from the file.
func TestRecoverTakesAMovedInstanceFromTheKeptState(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("before", map[string]string{"w.tf": resourceW("w", "count = 1\n"+`input = "w1"`)})
	f.appliedAndLanded("before")
	f.branch("change", map[string]string{"w.tf": resourceW("w", `input = "w2"`)})
	want, before := instancesOf(t, f.engineOwn("change")), instancesOf(t, f.sharedState())
	dir := filepath.Join(t.TempDir(), "kept")
	opt, down := f.keeping("change", dir)
	rep := f.apply(opt)
	file := keptFile(t, rep, dir)
	if got := instancesOf(t, f.sharedState()); got != before {
		t.Fatalf("the state after a push that was refused: %s", got)
	}
	// The finding names both addresses: neither is in the state as the apply
	// left it.
	if got := strings.Join(rep.Findings[0].Addresses, " "); got != "terraform_data.w terraform_data.w[0]" {
		t.Errorf("not committed: %s", got)
	}
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	recovered, log, err := f.recoverKept(rep.Transaction.ID, file)
	if err != nil || recovered.Result != report.OK || recovered.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v, %v\n%s", recovered, recovered.Findings, err, log)
	}
	if got := instancesOf(t, f.sharedState()); got != want {
		t.Errorf("the shared state has\n  %s\nand the engine, by itself, leaves\n  %s", got, want)
	}
}

// Recover cannot make the plan that says which objects the change moves. It
// goes on without, and reading again then fails, because the engine reads
// nothing with -target while a move is left out. The error says what to do,
// and a report of it has nothing that an engine printed, for the plan or for
// the reading: the log of the run has that.
func TestRecoverThatCannotPlanTheMoves(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("before", map[string]string{"w.tf": resourceW("w", `input = "w1"`)})
	f.appliedAndLanded("before")
	f.branch("change", map[string]string{"w.tf": resourceW("v", `input = "w1"`) + movedWToV, "d.tf": changeOfD})
	before := instancesOf(t, f.sharedState())
	id := f.diesApplying(f.options("change"))
	f.bin = f.failingEngine(`[ "$1" = plan ] && echo " $* " | grep -q -- "/moves.plan "`)
	var log strings.Builder
	_, err := Recover(ctx, RecoverOptions{
		Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Log: &log, Now: func() time.Time { return time.Now().Add(later) },
	})
	if err == nil || f.status(id) != registry.Quarantined || instancesOf(t, f.sharedState()) != before {
		t.Fatalf("recover: %v; transaction %s; state %s\n%s", err, f.status(id), instancesOf(t, f.sharedState()), log.String())
	}
	public := errtext.Public(err)
	for _, part := range []string{"tfbraid recover -show " + id, "tfbraid recover -release " + id, "nothing says whether it moves resources"} {
		if !strings.Contains(public, part) {
			t.Errorf("the error lacks %q: %s", part, public)
		}
	}
	for _, part := range []string{leakedSecret, "Error running command", "Moved resource instances", "@someone"} {
		if strings.Contains(public, part) {
			t.Errorf("the error of a report has %q, which an engine printed: %s", part, public)
		}
	}
	if !strings.Contains(log.String(), leakedSecret) || !strings.Contains(log.String(), "could not plan the change to learn which objects it moves") {
		t.Errorf("the log does not have what the engine printed:\n%s", log.String())
	}
	ownLines(t, log.String())
}

// The engine is killed while it creates the replacement of an object that it
// has moved, after it wrote to its state that the old object is destroyed.
// Nothing is committed at the new address, where its state does not say what
// the creation left, and so the shared state keeps the object under the old
// address: taken out there alone, it would be under neither, and recover
// would find nothing that says there ever was an object.
//
// Recover then leaves the replacement in doubt, writes nothing at either
// address, and says where the state has the old object. The old object under
// the new address settles nothing, whoever put it there: the journal has the
// digest of the object that was moved, and the state settles the replacement
// only with another one.
func TestApplyKilledInTheCreationOfAMovedInstance(t *testing.T) {
	engineBinary(t)
	for _, tc := range []struct{ name, from, to, before, after string }{
		{"moved block", "terraform_data.w", "terraform_data.v", resourceW("w", `input = "w1"`+"\n"+`triggers_replace = "x"`),
			resourceW("v", `input = "w1"`+"\n"+`triggers_replace = "y"`+"\n%s") + movedWToV},
		// The instance gets a key: the digest of the state at the new address
		// is not the one of the object as the old address had it.
		{"count 1 on a resource without count", "terraform_data.w", "terraform_data.w[0]", resourceW("w", `input = "w1"`+"\n"+`triggers_replace = "x"`),
			resourceW("w", "count = 1\n"+`input = "w1"`+"\n"+`triggers_replace = "y"`+"\n%s")},
		// The other way, and from one key to another: the object comes from
		// an address with a key, and is known again without that key, too.
		{"count removed", "terraform_data.w[0]", "terraform_data.w", resourceW("w", "count = 1\n"+`input = "w1"`+"\n"+`triggers_replace = "x"`),
			resourceW("w", `input = "w1"`+"\n"+`triggers_replace = "y"`+"\n%s")},
		{"key renamed", `terraform_data.w["a"]`, `terraform_data.w["b"]`, resourceW("w", "for_each = toset([\"a\"])\n"+`input = "w1"`+"\n"+`triggers_replace = "x"`),
			resourceW("w", "for_each = toset([\"b\"])\n"+`input = "w1"`+"\n"+`triggers_replace = "y"`+"\n%s") + "moved {\n  from = terraform_data.w[\"a\"]\n  to   = terraform_data.w[\"b\"]\n}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newApplyFixture(t)
			dir := t.TempDir()
			gate, begun, armed := filepath.Join(dir, "gate"), filepath.Join(dir, "begun"), filepath.Join(dir, "armed")
			f.branch("before", map[string]string{"w.tf": tc.before})
			f.appliedAndLanded("before")
			before, name := instancesOf(t, f.sharedState()), strings.TrimPrefix(tc.to, "terraform_data.")
			old := f.attribute(strings.TrimPrefix(tc.from, "terraform_data."), "id")
			f.branch("change", map[string]string{"w.tf": fmt.Sprintf(tc.after,
				`provisioner "local-exec" {`+"\n"+`command = "touch '`+begun+`'; while [ ! -e '`+gate+`' ]; do sleep 0.1; done"`+"\n}")})
			// An engine writes its state now and then. Here it is killed in
			// the creation, and its state is then made what it had written
			// after the destroy: the old object is gone from it, under either
			// address.
			real := f.bin
			script := "#!/bin/sh\nif [ -e '" + armed + "' ] && [ \"$1\" = apply ]; then\n" +
				"  '" + real + "' \"$@\" &\n  pid=$!\n" +
				"  while [ ! -e '" + begun + "' ] && kill -0 $pid 2>/dev/null; do sleep 0.05; done\n" +
				"  kill -9 $pid 2>/dev/null\n  wait $pid 2>/dev/null\n" +
				"  for a in '" + tc.from + "' '" + tc.to + "'; do '" + real + "' state rm \"$a\" >/dev/null 2>&1; done\n  exit 1\nfi\nexec '" + real + "' \"$@\"\n"
			f.bin = filepath.Join(t.TempDir(), "engine")
			if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(armed, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			rep := f.apply(f.options("change"))
			if err := os.WriteFile(gate, nil, 0o600); err != nil { // what the engine had started ends
				t.Fatal(err)
			}
			os.Remove(armed)
			f.bin = real
			// The report names the address that has the record, the record
			// says that the write is in doubt and that the state has nothing
			// there, and nothing is recorded for the address that the object
			// came from.
			f.leftToRecoverBy(rep, tc.to)
			id := rep.Transaction.ID
			if rows := f.recorded(id); len(rows) != 1 || rows[name].Outcome != "in_doubt" || rows[name].AfterDigest != "" || rows[name].BeforeDigest != "" {
				t.Errorf("recorded %+v", rows)
			}
			if got := instancesOf(t, f.sharedState()); got != before {
				t.Errorf("the shared state has\n  %s\nand had before the apply\n  %s", got, before)
			}
			// The journal says what the attempt was about to replace: the
			// object from the old address.
			events, err := f.c.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			key, err := f.c.DigestKey(ctx)
			if err != nil {
				t.Fatal(err)
			}
			was, err := state.ObjectDigests(f.sharedState(), key, []string{tc.from})
			if got := planOfLast(events).before[tc.to]; err != nil || got == "" || got != was[tc.from] {
				t.Errorf("the journal has %q for what the attempt found, and the object has %q (%v)", got, was[tc.from], err)
			}

			// Recover: the object under the old address still exists, and
			// nothing says whether a new one does.
			inDoubt := func(what string) (why string, fd report.Finding, log string) {
				t.Helper()
				rep, log := f.recoverLogged(id)
				why, doubt := doubtAbout(rep, tc.to)
				if row := f.recorded(id)[name]; !doubt || f.status(id) != registry.Quarantined || row.Outcome != "in_doubt" ||
					!strings.HasPrefix(why, "its creation began and no end is recorded"+stillOld) {
					t.Fatalf("%s: in doubt: %t (%s), transaction %s, recorded %+v\n%s", what, doubt, why, f.status(id), row, log)
				}
				return why, finding(rep, "IN_DOUBT"), log
			}
			// Where the state has the old object: a key of the finding and
			// the log name the address, and the message names none.
			why, fd, log := inDoubt("recover")
			if want := []report.Key{{Key: "addr:" + tc.from, Mode: "w", Reason: movedEntry}}; !strings.HasSuffix(why, stillUnderOld) || !reflect.DeepEqual(fd.Keys, want) ||
				strings.Contains(fd.Message, "terraform_data") || !strings.Contains(log, tc.to+": the state has the object that the change moves there as "+tc.from) {
				t.Errorf("the report does not say where the state has the old object: %s\nkeys %+v\n%s", fd.Message, fd.Keys, log)
			}
			if got := instancesOf(t, f.sharedState()); got != before {
				t.Errorf("recover left the write in doubt, and the state has\n  %s\nand had\n  %s", got, before)
			}
			// The old object under the new address is not the new one,
			// whoever moved it there.
			f.run(f.repo, "git", "checkout", "-q", "change")
			f.run(f.root, real, "state", "mv", tc.from, tc.to)
			f.run(f.repo, "git", "checkout", "-q", "main")
			if got := f.attribute(name, "id"); got != old {
				t.Fatalf("the state after the move by hand: %q at %s, the object was %q", got, tc.to, old)
			}
			if why, fd, _ := inDoubt("recover with the old object under the new address"); strings.Contains(why, stillUnderOld) || len(fd.Keys) != 0 {
				t.Errorf("the state has the object under the new address, and the report: %s, keys %+v", why, fd.Keys)
			}
			// Another object there is.
			f.byHand("change", tc.to, "new-by-hand")
			rep, log = f.recoverLogged(id)
			if _, doubt := doubtAbout(rep, tc.to); doubt || f.status(id) != registry.Partial || f.attribute(name, "id") != "new-by-hand" {
				t.Fatalf("recover after the import: transaction %s, %+v\n%s", f.status(id), rep.Findings, log)
			}
		})
	}
}

// A moved block is not undone by the configuration from before it: the engine
// would destroy the object and create another. So the rollback of a change
// that moved an object by a block and changed it needs that loss accepted.
func TestRollbackOfAMovedBlockNeedsTheLossAccepted(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("before", map[string]string{"w.tf": resourceW("w", `input = "w1"`)})
	f.appliedAndLanded("before")
	f.branch("change", map[string]string{"w.tf": resourceW("v", `input = "w2"`) + movedWToV})
	x := f.appliedAndLanded("change")
	if w := f.recorded(x)["v"]; w.Action != "update" || w.RollbackClass != "lossy" {
		t.Fatalf("recorded %+v", w)
	}
	before, object := instancesOf(t, f.sharedState()), f.attribute("v", "id")
	rep := f.rollback(f.rollbackOptions(x))
	if nr := finding(rep, "NOT_REVERSIBLE"); rep.Result != report.Blocked || strings.Join(nr.Addresses, " ") != "terraform_data.v" || rep.Transaction != nil {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got := instancesOf(t, f.sharedState()); got != before || f.attribute("v", "id") != object {
		t.Errorf("a refused rollback did something: %s", got)
	}
	// With the loss accepted, it is what the engine makes of that
	// configuration: another object under the old address.
	opt := f.rollbackOptions(x)
	opt.AcceptLoss = []string{"terraform_data.v"}
	if rep := f.rollback(opt); rep.Result != report.OK || writes(rep) != "v delete diff, w create diff" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got := f.attribute("w", "id"); got == "" || got == object || f.attribute("v", "id") != "" {
		t.Errorf("after the rollback: w is %q, and v %q; the object was %q", got, f.attribute("v", "id"), object)
	}
}

// diesApplying applies a branch and stops like a process that is killed when
// the engine has ended: nothing is committed, and its private state is gone.
// Other transactions may be in the registry.
func (f *applyFixture) diesApplying(opt ApplyOptions) (id string) {
	f.t.Helper()
	done := make(chan struct{})
	opt.died = runtime.Goexit
	go func() {
		defer close(done)
		Apply(ctx, opt)
	}()
	<-done
	for _, tx := range f.txs() {
		if tx.Status == registry.Applying {
			return tx.ID
		}
	}
	f.t.Fatalf("no transaction is APPLYING: %+v", f.txs())
	return ""
}

// withoutImported leaves out of a list of instances those that recover
// imported: the built-in resource comes back without its input.
func withoutImported(instances string) string {
	return strings.Join(slices.DeleteFunc(strings.Fields(instances), func(i string) bool { return strings.HasSuffix(i, "=<nil>") }), " ")
}

// movedOnly returns the state that the engine leaves when it reads everything
// again under the configuration of a commit and changes nothing: what the
// shared state has now, with every object under the address that the
// configuration moves it to.
func (f *applyFixture) movedOnly(head string) []byte {
	f.t.Helper()
	dir := filepath.Join(f.t.TempDir(), "moved")
	f.run(f.repo, "git", "worktree", "add", "-q", "--detach", dir, head)
	if err := os.WriteFile(filepath.Join(dir, "terraform.tfstate"), f.sharedState(), 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.run(dir, f.bin, "init")
	f.run(dir, f.bin, "apply", "-refresh-only", "-auto-approve")
	data, err := os.ReadFile(filepath.Join(dir, "terraform.tfstate"))
	if err != nil {
		f.t.Fatal(err)
	}
	return data
}

// An apply that moved an object dies when its engine has ended, before it
// commits. Recover reads the object again under both of its addresses and
// commits both: the state has it under the new address, as reading again
// found it, and the plan says what is left. Up to v0.2.5, and until recover
// knew moves, it ended with the engine's "Moved resource instances excluded
// by targeting" where the transaction had anything else to read, and
// committed no move otherwise.
//
// The replacement of a moved object is in doubt here, because the built-in
// resource is never gone: the journal has the ID of the new object, and
// reading again still finds the old one. Recover then writes nothing at
// either address and says under which address the state has the old object.
// A person takes that entry out and imports the new object, and the next run
// has nothing in doubt.
func TestRecoverOfAMovedInstance(t *testing.T) {
	engineBinary(t)
	for _, beside := range []bool{false, true} {
		for _, tc := range movingChanges {
			name := tc.name
			if beside {
				name += ", beside an update of d"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := newApplyFixture(t)
				f.branch("before", map[string]string{"w.tf": tc.before})
				f.appliedAndLanded("before")
				files := map[string]string{"w.tf": tc.after}
				if beside {
					files["d.tf"] = `resource "terraform_data" "d" { input = "d1" }`
				}
				f.branch("change", files)
				before, moved, want := instancesOf(t, f.sharedState()), instancesOf(t, f.movedOnly("change")), instancesOf(t, f.engineOwn("change"))
				id := f.diesApplying(f.options("change"))
				if got := instancesOf(t, f.sharedState()); got != before {
					t.Fatalf("the state after the death: %s", got)
				}

				rep, log := f.recoverLogged(id)
				if strings.Contains(tc.writes, "replace") {
					// "w replace diff" or "v replace diff".
					to := "terraform_data." + strings.Fields(tc.writes)[0]
					from := map[string]string{"terraform_data.w": "terraform_data.w[0]", "terraform_data.v": "terraform_data.w"}[to]
					why, doubt := doubtAbout(rep, to)
					events, err := f.c.Events(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					created, _ := createdIn(events, to)
					row := f.recorded(id)[strings.TrimPrefix(to, "terraform_data.")]
					if !doubt || f.status(id) != registry.Quarantined || created == "" ||
						why != "a new object exists beside the one in the state, and the log of this run says how to see its ID"+stillUnderOld ||
						row.Outcome != "in_doubt" || row.AfterDigest != "" {
						t.Fatalf("recover: in doubt: %t (%s), transaction %s, recorded %+v\n%s", doubt, why, f.status(id), row, log)
					}
					// Under which address the state has the old object is a
					// name of the change: a key of the finding and the log
					// have it, and the message has not. Nothing has the ID of
					// the new object, whose type no rule names.
					fd := finding(rep, "IN_DOUBT")
					if want := []report.Key{{Key: "addr:" + from, Mode: "w", Reason: movedEntry}}; !reflect.DeepEqual(fd.Keys, want) {
						t.Errorf("the keys of the finding: %+v, want %+v", fd.Keys, want)
					}
					if strings.Contains(fd.Message, "terraform_data") || strings.Contains(fd.Message, created) ||
						!strings.Contains(log, to+": the state has the object that the change moves there as "+from) ||
						strings.Contains(log, created) || !strings.Contains(log, to+": a new object exists beside the one in the state") {
						t.Errorf("the message: %s\nthe log:\n%s", fd.Message, log)
					}
					// Nothing is written at either address.
					if got := instancesOf(t, f.sharedState()); got != before {
						t.Errorf("recover left the write in doubt, and the state has\n  %s\nand had\n  %s", got, before)
					}
					// What the report says to do.
					f.run(f.repo, "git", "checkout", "-q", "change")
					f.run(f.root, f.bin, "state", "rm", from)
					f.run(f.root, f.bin, "import", to, created)
					f.run(f.repo, "git", "checkout", "-q", "main")
					rep, log = f.recoverLogged(id)
					if _, doubt := doubtAbout(rep, to); doubt || f.attribute(strings.TrimPrefix(to, "terraform_data."), "id") != created {
						t.Fatalf("recover after the import: %+v\n%s", rep.Findings, log)
					}
				} else if got := withoutImported(instancesOf(t, f.sharedState())); got != moved {
					// The built-in resource has no object that an update or a
					// delete could be read from, so the state has what it had,
					// under the new addresses, and what was created.
					t.Errorf("after recover the shared state has\n  %s\nand the engine, which only reads again, leaves\n  %s\n%s", got, moved, log)
				}
				if finding(rep, "IN_DOUBT").Code != "" || rep.Transaction == nil {
					t.Fatalf("recover: %+v %+v\n%s", rep, rep.Findings, log)
				}
				// No object is in the state twice, and none under an address
				// that the configuration has no more: a plan moves nothing.
				f.run(f.repo, "git", "checkout", "-q", "change")
				if out := f.run(f.root, f.bin, "plan", "-refresh=false", "-no-color"); strings.Contains(out, "has moved to") || strings.Contains(out, "could not move") {
					t.Errorf("a plan after recover still moves:\n%s", out)
				}
				f.run(f.repo, "git", "checkout", "-q", "main")

				// The way on is the one of the report.
				switch status := rep.Transaction.Status; status {
				case "COMMITTED":
				case "PARTIAL":
					if again := f.apply(f.options("change")); again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
						t.Fatalf("the retry: %+v %+v", again, again.Findings)
					}
				default:
					t.Fatalf("recover ended %s: %+v\n%s", status, rep.Findings, log)
				}
				if got := instancesOf(t, f.sharedState()); got != want {
					t.Errorf("in the end the shared state has\n  %s\nand the engine, by itself, leaves\n  %s", got, want)
				}
			})
		}
	}
}

// A landing finds the state without a move that the base branch has: an apply
// by tfbraid up to v0.2.5 left it so, or the state was written by hand. The
// outputs that read the moved object cannot be settled then, because the
// engine plans nothing with -target while a move is left out. The landing
// stops with the engine's words and its own way on, -skip-outputs; the next
// apply moves the object, and reconciliation settles the outputs.
func TestLandWithAPendingMove(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("change", map[string]string{
		"d.tf":   "resource \"terraform_data\" \"dd\" { input = \"d1\" }\nmoved {\n  from = terraform_data.d\n  to   = terraform_data.dd\n}\n",
		"out.tf": `output "both" { value = "${terraform_data.dd.output}+${terraform_data.e.output}" }`,
	})
	rep := f.apply(f.options("change"))
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || f.attribute("dd", "id") == "" || f.attribute("d", "id") != "" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	id := rep.Transaction.ID
	f.run(f.root, f.bin, "state", "mv", "terraform_data.dd", "terraform_data.d")
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "change")
	_, err := Land(ctx, LandOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, PRRef: "o/r#change"})
	if err == nil || !strings.Contains(err.Error(), "-skip-outputs lands without") || !strings.Contains(err.Error(), "Moved resource instances excluded by targeting") ||
		f.status(id) != registry.Committed {
		t.Fatalf("the landing: %v; transaction %s", err, f.status(id))
	}
	// What the engine said is for the log; a report has the way on.
	if public := errtext.Public(err); !strings.Contains(public, "-skip-outputs lands without") || strings.Contains(public, "Moved resource instances") {
		t.Errorf("the error of a report: %s", public)
	}
	if landed := f.land(LandOptions{PRRef: "o/r#change", SkipOutputs: true}); landed.Transaction.Status != "LANDED" {
		t.Fatalf("the landing without outputs: %+v", landed)
	}
	if got := f.state(); !strings.HasSuffix(got, "both=d0+e0") {
		t.Errorf("state: %s", got)
	}
	// Any change is one of the whole state until the move is in the state,
	// and its apply puts it there.
	next := f.apply(f.options("a"))
	if next.Result != report.OK || next.Transaction.Status != "COMMITTED" || !has(next, "w", "*") {
		t.Fatalf("the next apply: %+v %+v", next, next.Findings)
	}
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "a")
	f.land(LandOptions{TxID: next.Transaction.ID})
	if got := instancesOf(t, f.sharedState()); !strings.Contains(got, "terraform_data.dd=d1") || strings.Contains(got, "terraform_data.d=") {
		t.Errorf("after the next apply the state has %s", got)
	}
	// That change wrote nothing that the output reads, so its landing leaves
	// the output: reconciliation settles what a landing skipped.
	if rep := f.reconcile(ReconcileOptions{Engine: f.bin}); rep.Result != report.OK {
		t.Errorf("reconcile: %+v %+v", rep, rep.Findings)
	}
	if got := f.state(); !strings.HasSuffix(got, "both=d1+e0") {
		t.Errorf("after reconcile: %s", got)
	}
}

// waitingForDep is a change that an engine cannot finish until the file ready
// exists: dep is updated, and a condition on what the update left fails. What
// depends on dep is then not begun. No program runs, so every write of it can
// be undone as far as the action goes. The rest is the configuration of the
// resource that waits, which depended on dep before the change as well, so
// that the state says nothing new of it.
func waitingForDep(ready, rest string) string {
	return resourceW("dep", `input = "d2"`+"\nlifecycle {\n postcondition {\n  condition = fileexists(\""+ready+"${substr(self.output, 0, 0)}\")\n"+
		"  error_message = \"not ready\"\n }\n}") + rest
}

const dependsOnDep = "\ndepends_on = [terraform_data.dep]"

// The engine moves an object and does not get to the change of it: what the
// change waits for fails, and the engine ends by itself. The move is in the
// state, and the record says that the change was not begun: the object is as
// it was under its old address. Until the record went by the object, such a
// write was recorded as applied, because the state of the engine has an
// object at the new address, where it had none before the apply.
//
// "Not begun" does not make the address one that the transaction left alone.
// A rollback undoes the move, too, and for a moved block that destroys the
// object under its new address and creates another under the old one: it
// asks for that loss to be accepted, before the retry and after it, although
// the retry plans a plain update of an object that it finds in place.
func TestApplyThatDidNotBeginTheChangeOfAMovedInstance(t *testing.T) {
	for _, tc := range []struct {
		name, from, to, before, after string
		lossy                         bool
	}{
		{"moved block", "w", "v", resourceW("w", `input = "w1"`+dependsOnDep), resourceW("v", `input = "w2"`+dependsOnDep) + movedWToV, true},
		{"count 1 on a resource without count", "w", "w[0]", resourceW("w", `input = "w1"`+dependsOnDep), resourceW("w", "count = 1\n"+`input = "w2"`+dependsOnDep), false},
		// From an address with a key: the object is known again without it.
		{"count removed", "w[0]", "w", resourceW("w", "count = 1\n"+`input = "w1"`+dependsOnDep), resourceW("w", `input = "w2"`+dependsOnDep), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newApplyFixture(t)
			ready := filepath.Join(t.TempDir(), "ready")
			f.branch("before", map[string]string{"w.tf": resourceW("dep", `input = "d1"`) + tc.before})
			f.appliedAndLanded("before")
			object, class := f.attribute(tc.from, "id"), "reversible"
			if tc.lossy {
				class = "lossy"
			}
			f.branch("change", map[string]string{"w.tf": waitingForDep(ready, tc.after)})
			rep := f.apply(f.options("change"))
			if rep.Result != report.NeedsAttention || rep.Transaction == nil || rep.Transaction.Status != "PARTIAL" {
				t.Fatalf("%+v %+v", rep, rep.Findings)
			}
			id := rep.Transaction.ID
			events, err := f.c.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if got := eventsOf(events, "terraform_data."+tc.to); got != "no event" {
				t.Fatalf("the engine began the change of the moved object: %s", got)
			}
			// The move is committed: the object, as it was, under the new
			// address alone.
			moved := func() bool {
				return strings.Contains(instancesOf(t, f.sharedState())+" ", "terraform_data."+tc.to+"=w1 ") && f.attribute(tc.to, "id") == object && f.attribute(tc.from, "id") == ""
			}
			if !moved() {
				t.Errorf("the shared state has %s; the object %s was at %s and is to be at %s, unchanged", instancesOf(t, f.sharedState()), object, tc.from, tc.to)
			}
			if w := f.recorded(id)[tc.to]; w.Action != "update" || w.Outcome != "not_started" || w.RollbackClass != class || w.BeforeDigest != "" || w.AfterDigest != f.digest(tc.to) || w.AfterDigest == "" {
				t.Errorf("recorded %+v, and the state has %q", w, f.digest(tc.to))
			}
			if err := os.WriteFile(ready, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			refused := func(when string) {
				t.Helper()
				if !tc.lossy {
					return
				}
				rb := f.rollback(f.rollbackOptions(id))
				if nr := finding(rb, "NOT_REVERSIBLE"); rb.Result != report.Blocked || strings.Join(nr.Addresses, " ") != "terraform_data."+tc.to || rb.Transaction != nil {
					t.Fatalf("a rollback %s, with no loss accepted: %+v %+v", when, rb, rb.Findings)
				}
				if f.attribute(tc.to, "id") != object || f.attribute(tc.from, "id") != "" {
					t.Fatalf("a refused rollback %s did something: %s", when, instancesOf(t, f.sharedState()))
				}
			}
			refused("before the retry")
			// The retry does what was left, and the class of the write stays
			// what the move made it.
			again := f.apply(f.options("change"))
			if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
				t.Fatalf("the retry: %+v %+v", again, again.Findings)
			}
			if w := f.recorded(id)[tc.to]; w.Outcome != "applied" || w.RollbackClass != class || w.AfterDigest != f.digest(tc.to) || f.attribute(tc.to, "id") != object {
				t.Errorf("after the retry: recorded %+v", w)
			}
			refused("after the retry")
			opt := f.rollbackOptions(id)
			if tc.lossy {
				opt.AcceptLoss = []string{"terraform_data." + tc.to}
			}
			if rb := f.rollback(opt); rb.Result != report.OK {
				t.Fatalf("the rollback: %+v %+v", rb, rb.Findings)
			}
			// A move that the engine makes by itself, it makes back by
			// itself: the same object. A moved block does not come back.
			if got := f.attribute(tc.from, "id"); got == "" || (got == object) == tc.lossy || f.attribute(tc.to, "id") != "" {
				t.Errorf("after the rollback: %s is %q, and %s is %q; the object was %q", tc.from, got, tc.to, f.attribute(tc.to, "id"), object)
			}
		})
	}
}

// The same when the apply dies and recover commits the move: recover records
// the change as not begun as well, and the rollback of what it leaves asks
// for the loss.
func TestRollbackAfterRecoverCommittedAMove(t *testing.T) {
	f := newApplyFixture(t)
	ready := filepath.Join(t.TempDir(), "ready")
	f.branch("before", map[string]string{"w.tf": resourceW("dep", `input = "d1"`) + resourceW("w", `input = "w1"`+dependsOnDep)})
	f.appliedAndLanded("before")
	object := f.attribute("w", "id")
	f.branch("change", map[string]string{"w.tf": waitingForDep(ready, resourceW("v", `input = "w2"`+dependsOnDep)+movedWToV)})
	id := f.diesApplying(f.options("change"))
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rec, log := f.recoverLogged(id)
	if f.status(id) != registry.Partial || f.attribute("v", "id") != object || f.attribute("w", "id") != "" {
		t.Fatalf("recover: %+v %+v, transaction %s, state %s\n%s", rec, rec.Findings, f.status(id), instancesOf(t, f.sharedState()), log)
	}
	if w := f.recorded(id)["v"]; w.Outcome != "not_started" || w.RollbackClass != "lossy" || w.BeforeDigest != "" || w.AfterDigest != f.digest("v") {
		t.Fatalf("recorded %+v", w)
	}
	rb := f.rollback(f.rollbackOptions(id))
	if nr := finding(rb, "NOT_REVERSIBLE"); rb.Result != report.Blocked || strings.Join(nr.Addresses, " ") != "terraform_data.v" || rb.Transaction != nil {
		t.Fatalf("a rollback with no loss accepted: %+v %+v", rb, rb.Findings)
	}
	if f.attribute("v", "id") != object || f.attribute("w", "id") != "" {
		t.Errorf("a refused rollback did something: %s", instancesOf(t, f.sharedState()))
	}
}

// A rollback ends as an apply does. Its engine moves the object back, by
// itself, and ends in the creation of the replacement of it, after it wrote
// to its state that the old object is destroyed. Nothing is committed at the
// address that the object goes back to, and so nothing at the one that it
// leaves: the shared state keeps the object where the change put it.
//
// A resource with a provisioner cannot be rolled back, so no program holds
// the creation here. The stand-in lets the engine run, takes the end of the
// creation out of what it printed, and makes its state what it had written
// after the destroy: for the rollback that is an engine that was killed in
// the creation.
func TestRollbackKilledInTheCreationOfAMovedInstance(t *testing.T) {
	engineBinary(t)
	f := newApplyFixture(t)
	armed := filepath.Join(t.TempDir(), "armed")
	f.branch("before", map[string]string{"w.tf": resourceW("w", `input = "w1"`+"\n"+`triggers_replace = "x"`)})
	f.appliedAndLanded("before")
	f.branch("change", map[string]string{"w.tf": resourceW("w", "count = 1\n"+`input = "w1"`+"\n"+`triggers_replace = "y"`)})
	x := f.appliedAndLanded("change")
	before, object := instancesOf(t, f.sharedState()), f.attribute("w[0]", "id")

	real := f.bin
	script := "#!/bin/sh\nif [ -e '" + armed + "' ] && [ \"$1\" = apply ]; then\n  case \" $* \" in\n  *' -refresh-only '*) ;;\n  *)\n" +
		"    '" + real + "' \"$@\" | grep -v 'Creation complete'\n" +
		"    for a in 'terraform_data.w[0]' terraform_data.w; do '" + real + "' state rm \"$a\" >/dev/null 2>&1; done\n    exit 1 ;;\n  esac\nfi\nexec '" + real + "' \"$@\"\n"
	f.bin = filepath.Join(t.TempDir(), "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(armed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	opt := f.rollbackOptions(x)
	opt.AcceptLoss = []string{"terraform_data.w[0]"}
	rep := f.rollback(opt)
	os.Remove(armed)
	f.bin = real
	f.leftToRecoverBy(rep, "terraform_data.w")
	id := rep.Transaction.ID
	events, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := eventsOf(ofActions(events), "terraform_data.w"); !strings.HasSuffix(got, "apply_start create") {
		t.Fatalf("the engine of the rollback was to end in the creation: %s", got)
	}
	if rows := f.recorded(id); len(rows) != 1 || rows["w"].Action != "replace" || rows["w"].Outcome != "in_doubt" || rows["w"].AfterDigest != "" || rows["w"].BeforeDigest != "" {
		t.Errorf("recorded %+v", rows)
	}
	if got := instancesOf(t, f.sharedState()); got != before || f.attribute("w[0]", "id") != object {
		t.Errorf("the shared state has\n  %s\nand had before the rollback\n  %s", got, before)
	}
}

// Recover looks for a creation without a recorded end, and what it finds is
// the object that the same change moves. That object is in the state, under
// the address that the change moves it to, and one object must not be at two
// addresses: the creation stays in doubt, and the object stays where the
// move put it. Asked by the addresses that the state had before alone, the
// object would not be found again, because it has left the old one.
func TestRecoverDoesNotFindAMovedObjectASecondTime(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{policyFile: lookupPolicy("{input}")})
	f.branch("before", map[string]string{"w.tf": resourceW("w", `input = "w1"`)})
	f.appliedAndLanded("before")
	taken := f.attribute("w", "id")
	// twin is named by the ID of w: the object that is looked for by that
	// name is the one that the change moves to v.
	f.branch("change", map[string]string{"w.tf": resourceW("v", `input = "w1"`) + movedWToV + resourceW("twin", `input = "`+taken+`"`)})
	opt := f.options("change")
	opt.Coordinator = &lossy{Coordinator: f.c, lost: []string{"terraform_data.twin"}}
	id := f.diesApplying(opt)
	rep, log := f.recoverLogged(id)
	const want = "its creation began and no end is recorded, and looking for the object gave no certain answer: " +
		"the object that was found is in the state already, at another address, which the log of this run names"
	if why, doubt := doubtAbout(rep, "terraform_data.twin"); !doubt || !strings.HasPrefix(why, want) || f.status(id) != registry.Quarantined {
		t.Fatalf("in doubt: %t (%s), transaction %s\n%+v\n%s", doubt, why, f.status(id), rep.Findings, log)
	}
	if !strings.Contains(log, "the object that was found for terraform_data.twin is in the state already, as terraform_data.v") {
		t.Errorf("the log does not name the address that has the object:\n%s", log)
	}
	// The move is committed, and the object is at one address.
	if f.attribute("v", "id") != taken || f.attribute("w", "id") != "" || f.attribute("twin", "id") != "" {
		t.Errorf("the shared state has %s", instancesOf(t, f.sharedState()))
	}
}

// objectsOf returns "address=input" of every managed instance that a state
// has beyond those of the fixture, with its module and its key, and the ID of
// each by address. instancesOf does not tell the modules apart.
func objectsOf(t *testing.T, data []byte) (instances string, ids map[string]string) {
	t.Helper()
	var st struct {
		Resources []struct {
			Module, Mode, Type, Name string
			Instances                []struct {
				IndexKey   any `json:"index_key"`
				Status     string
				Deposed    string
				Attributes struct {
					ID    string
					Input struct{ Value any }
				}
			}
		}
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &st); err != nil {
			t.Fatal(err)
		}
	}
	var out []string
	ids = map[string]string{}
	for _, r := range st.Resources {
		if r.Mode != "managed" || r.Module == "" && len(r.Name) == 1 && strings.Contains("abcdefg", r.Name) {
			continue // of the fixture
		}
		for _, i := range r.Instances {
			address := r.Type + "." + r.Name
			if r.Module != "" {
				address = r.Module + "." + address
			}
			switch key := i.IndexKey.(type) {
			case string:
				address += fmt.Sprintf("[%q]", key)
			case float64:
				address += fmt.Sprintf("[%v]", key)
			}
			out = append(out, fmt.Sprintf("%s=%v%s%s", address, i.Attributes.Input.Value, i.Status, i.Deposed))
			ids[address+i.Deposed] = i.Attributes.ID
		}
	}
	slices.Sort(out)
	return strings.Join(out, " "), ids
}

// atTwoAddresses names two addresses that have one object, by its ID, or
// returns "".
func atTwoAddresses(ids map[string]string) string {
	seen := map[string]string{}
	for _, a := range slices.Sorted(maps.Keys(ids)) {
		if other, ok := seen[ids[a]]; ok {
			return fmt.Sprintf("%s and %s are the one object %s", other, a, ids[a])
		}
		seen[ids[a]] = a
	}
	return ""
}

// A key that an address has to quote, in every way that HCL quotes.
const quotedKey = `a\"b.c[0] \\ é`

// otherMoves are moves of the kinds that movingChanges does not have: into
// and out of modules, of a whole module, of several instances at once,
// through a chain of blocks, with keys that need quoting, and with a
// replacement that creates before it destroys. Each is a change of files from
// what is applied. Whether a module call that gets count moves or is
// destroyed and created is the engine's choice (DESIGN.md 13.1).
var otherMoves = []struct {
	name          string
	before, after map[string]string
}{
	{"into a module, and an update",
		map[string]string{"w.tf": resourceW("w", `input = "w1"`)},
		map[string]string{"w.tf": "module \"m\" {\n  source = \"./m\"\n}\nmoved {\n  from = terraform_data.w\n  to   = module.m.terraform_data.w\n}\n", "m/main.tf": resourceW("w", `input = "w2"`)}},
	{"count 1 on a module, and an update",
		map[string]string{"w.tf": "module \"m\" {\n  source = \"./m\"\n}\n", "m/main.tf": resourceW("w", `input = "w1"`)},
		map[string]string{"w.tf": "module \"m\" {\n  source = \"./m\"\n  count = 1\n}\n", "m/main.tf": resourceW("w", `input = "w2"`)}},
	{"out of a module with for_each, unchanged",
		map[string]string{"w.tf": "module \"m\" {\n  source = \"./m\"\n  for_each = toset([\"x\", \"y\"])\n}\n", "m/main.tf": resourceW("w", `input = "w1"`)},
		map[string]string{"w.tf": "module \"m\" {\n  source = \"./m\"\n  for_each = toset([\"y\"])\n}\n" + resourceW("w", `input = "w1"`) +
			"moved {\n  from = module.m[\"x\"].terraform_data.w\n  to   = terraform_data.w\n}\n", "m/main.tf": resourceW("w", `input = "w1"`)}},
	{"count 2 to none, and an update",
		map[string]string{"w.tf": resourceW("w", "count = 2\n"+`input = "w1"`)},
		map[string]string{"w.tf": resourceW("w", `input = "w2"`)}},
	{"three instances from count to for_each, and an update",
		map[string]string{"w.tf": resourceW("w", "count = 3\n"+`input = "w1"`)},
		map[string]string{"w.tf": resourceW("w", "for_each = toset([\"a\", \"b\", \"c\"])\n"+`input = "w2"`) +
			"moved {\n  from = terraform_data.w[0]\n  to   = terraform_data.w[\"a\"]\n}\nmoved {\n  from = terraform_data.w[1]\n  to   = terraform_data.w[\"b\"]\n}\n" +
			"moved {\n  from = terraform_data.w[2]\n  to   = terraform_data.w[\"c\"]\n}\n"}},
	{"a chain of two moved blocks, and an update",
		map[string]string{"w.tf": resourceW("w", `input = "w1"`)},
		map[string]string{"w.tf": resourceW("v", `input = "w2"`) + "moved {\n  from = terraform_data.w\n  to   = terraform_data.x\n}\nmoved {\n  from = terraform_data.x\n  to   = terraform_data.v\n}\n"}},
	{"moved, and replaced with create_before_destroy",
		map[string]string{"w.tf": resourceW("w", `input = "w1"`+"\n"+`triggers_replace = "x"`+"\nlifecycle {\n create_before_destroy = true\n}")},
		map[string]string{"w.tf": resourceW("v", `input = "w1"`+"\n"+`triggers_replace = "y"`+"\nlifecycle {\n create_before_destroy = true\n}") + movedWToV}},
	{"from a key that needs quoting",
		map[string]string{"w.tf": resourceW("w", "for_each = toset([\""+quotedKey+"\"])\n"+`input = "w1"`)},
		map[string]string{"w.tf": resourceW("w", "for_each = toset([\"k\"])\n"+`input = "w2"`) + "moved {\n  from = terraform_data.w[\"" + quotedKey + "\"]\n  to   = terraform_data.w[\"k\"]\n}\n"}},
	{"to a key that needs quoting",
		map[string]string{"w.tf": resourceW("w", "for_each = toset([\"k\"])\n"+`input = "w1"`)},
		map[string]string{"w.tf": resourceW("w", "for_each = toset([\""+quotedKey+"\"])\n"+`input = "w2"`) + "moved {\n  from = terraform_data.w[\"k\"]\n  to   = terraform_data.w[\"" + quotedKey + "\"]\n}\n"}},
	{"a whole module renamed, unchanged",
		map[string]string{"w.tf": "module \"m\" {\n  source = \"./m\"\n}\n", "m/main.tf": resourceW("w", `input = "w1"`) + resourceW("x", `input = "x1"`)},
		map[string]string{"w.tf": "module \"n\" {\n  source = \"./m\"\n}\nmoved {\n  from = module.m\n  to   = module.n\n}\n", "m/main.tf": resourceW("w", `input = "w1"`) + resourceW("x", `input = "x1"`)}},
}

// landedAfterInit applies a branch and lands it, like appliedAndLanded, for a
// configuration with modules: the root module is initialized again for what
// the merge brought.
func (f *applyFixture) landedAfterInit(branch string) {
	f.t.Helper()
	rep := f.apply(f.options(branch))
	if rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.Status != "COMMITTED" {
		f.t.Fatalf("apply %s: %+v %+v", branch, rep, rep.Findings)
	}
	f.run(f.repo, "git", "merge", "-q", "--no-edit", branch)
	f.run(f.root, f.bin, "init")
	f.land(LandOptions{TxID: rep.Transaction.ID})
}

// For every other kind of move, too, the apply leaves in the shared state
// what the engine leaves by itself, no object is at two addresses, and
// nothing is left to plan once the change has landed.
func TestApplyOfOtherMoves(t *testing.T) {
	for _, tc := range otherMoves {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newApplyFixture(t)
			f.branch("before", tc.before)
			f.landedAfterInit("before")
			f.branch("change", tc.after)
			want, _ := objectsOf(t, f.engineOwn("change"))
			rep := f.apply(f.options("change"))
			if rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.Status != "COMMITTED" {
				t.Fatalf("%+v %+v", rep, rep.Findings)
			}
			got, ids := objectsOf(t, f.sharedState())
			if got != want {
				t.Errorf("the shared state has\n  %s\nand the engine, by itself, leaves\n  %s", got, want)
			}
			if twice := atTwoAddresses(ids); twice != "" {
				t.Error(twice)
			}
			f.run(f.repo, "git", "merge", "-q", "--no-edit", "change")
			f.run(f.root, f.bin, "init")
			if rep := f.land(LandOptions{PRRef: "o/r#change"}); rep.Transaction.Status != "LANDED" {
				t.Errorf("landing: %+v", rep)
			}
			if out := f.run(f.root, f.bin, "plan", "-no-color"); !strings.Contains(out, "No changes") {
				t.Errorf("a plan after the landing:\n%s", out)
			}
		})
	}
}

// The apply of each of them dies when its engine has ended. Recover commits
// the moves, or leaves the transaction to a person; where it does not, the
// retry ends with the state that the engine leaves by itself. At no point is
// an object at two addresses.
func TestRecoverOfOtherMoves(t *testing.T) {
	engineBinary(t)
	for _, tc := range otherMoves {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newApplyFixture(t)
			f.branch("before", tc.before)
			f.landedAfterInit("before")
			f.branch("change", tc.after)
			want, _ := objectsOf(t, f.engineOwn("change"))
			id := f.diesApplying(f.options("change"))
			rep, log := f.recoverLogged(id)
			_, ids := objectsOf(t, f.sharedState())
			if twice := atTwoAddresses(ids); twice != "" {
				t.Errorf("after recover: %s\n%s", twice, log)
			}
			if finding(rep, "IN_DOUBT").Code != "" {
				return // left to a person, and said so
			}
			// No move is pending: a plan of the change moves nothing.
			f.run(f.repo, "git", "checkout", "-q", "change")
			f.run(f.root, f.bin, "init")
			if out := f.run(f.root, f.bin, "plan", "-refresh=false", "-no-color"); strings.Contains(out, "has moved to") || strings.Contains(out, "Unresolved") {
				t.Errorf("a plan after recover still moves:\n%s\n%s", out, log)
			}
			f.run(f.repo, "git", "checkout", "-q", "main")
			if f.status(id) == registry.Partial {
				if again := f.apply(f.options("change")); again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
					t.Fatalf("the retry: %+v %+v", again, again.Findings)
				}
			}
			got, ids := objectsOf(t, f.sharedState())
			if got != want {
				t.Errorf("in the end the shared state has\n  %s\nand the engine, by itself, leaves\n  %s", got, want)
			}
			if twice := atTwoAddresses(ids); twice != "" {
				t.Errorf("in the end: %s", twice)
			}
		})
	}
}

// Two instances move from count to for_each. One is replaced, and the engine
// is killed in its creation; the other is updated. The state of the engine
// is made what it has after the destroy: the other instance moved, and the
// old object of the replaced one gone. Neither the apply nor recover leaves
// an object at two addresses, and the instance that was only moved and
// updated is not held back by the one in doubt.
func TestApplyKilledBesideAnotherMovedInstance(t *testing.T) {
	engineBinary(t)
	f := newApplyFixture(t)
	dir := t.TempDir()
	gate, begun, armed := filepath.Join(dir, "gate"), filepath.Join(dir, "begun"), filepath.Join(dir, "armed")
	f.branch("before", map[string]string{"w.tf": resourceW("w", "count = 2\n"+`input = "w1"`+"\n"+`triggers_replace = "x"`)})
	f.appliedAndLanded("before")
	_, was := objectsOf(t, f.sharedState())
	moved := "moved {\n  from = terraform_data.w[0]\n  to   = terraform_data.w[\"k\"]\n}\nmoved {\n  from = terraform_data.w[1]\n  to   = terraform_data.w[\"l\"]\n}\n"
	f.branch("change", map[string]string{"w.tf": resourceW("w", "for_each = toset([\"k\", \"l\"])\n"+
		`input = each.key == "l" ? "w2" : "w1"`+"\n"+`triggers_replace = each.key == "k" ? "y" : "x"`+"\n"+
		`provisioner "local-exec" {`+"\n"+`command = "touch '`+begun+`'; while [ ! -e '`+gate+`' ]; do sleep 0.1; done"`+"\n}") + moved})
	real := f.bin
	script := "#!/bin/sh\nif [ -e '" + armed + "' ] && [ \"$1\" = apply ]; then\n" +
		"  '" + real + "' \"$@\" &\n  pid=$!\n" +
		"  while [ ! -e '" + begun + "' ] && kill -0 $pid 2>/dev/null; do sleep 0.05; done\n" +
		"  sleep 1\n  kill -9 $pid 2>/dev/null\n  wait $pid 2>/dev/null\n" +
		"  '" + real + "' state mv 'terraform_data.w[1]' 'terraform_data.w[\"l\"]' >/dev/null 2>&1\n" +
		"  '" + real + "' state rm 'terraform_data.w[0]' >/dev/null 2>&1\n  exit 1\nfi\nexec '" + real + "' \"$@\"\n"
	f.bin = filepath.Join(t.TempDir(), "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(armed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rep := f.apply(f.options("change"))
	if err := os.WriteFile(gate, nil, 0o600); err != nil { // what the engine had started ends
		t.Fatal(err)
	}
	os.Remove(armed)
	f.bin = real
	// The replacement is left to recover, and the object that it was to
	// replace stays under its old address. The other instance is where the
	// engine moved it.
	if rep.Transaction == nil || rep.Transaction.Status != "QUARANTINED" || !slices.Contains(finding(rep, "IN_DOUBT").Addresses, `terraform_data.w["k"]`) {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	id := rep.Transaction.ID
	got, ids := objectsOf(t, f.sharedState())
	if twice := atTwoAddresses(ids); twice != "" || ids["terraform_data.w[0]"] != was["terraform_data.w[0]"] || ids[`terraform_data.w["l"]`] != was["terraform_data.w[1]"] || ids["terraform_data.w[1]"] != "" {
		t.Errorf("after the apply the shared state has %s (%s); the objects were %v and are %v", got, twice, was, ids)
	}
	if rows := f.recorded(id); rows[`w["k"]`].Outcome != "in_doubt" || rows[`w["k"]`].AfterDigest != "" {
		t.Errorf("recorded %+v", rows)
	}
	rec, log := f.recoverLogged(id)
	got, ids = objectsOf(t, f.sharedState())
	if twice := atTwoAddresses(ids); twice != "" || ids[`terraform_data.w["l"]`] != was["terraform_data.w[1]"] {
		t.Errorf("after recover the shared state has %s (%s)\n%+v\n%s", got, twice, rec.Findings, log)
	}
}
