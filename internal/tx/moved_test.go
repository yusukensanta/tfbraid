//go:build unix

package tx

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/report"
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
// under the new one. Up to v0.2.4 the old address kept its entry, and a move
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

// The engine is killed while it creates the replacement of an object that it
// has moved, after it wrote to its state that the old object is destroyed.
// Nothing is committed at the new address, where its state does not say what
// the creation left, and so the shared state keeps the object under the old
// address: taken out there alone, it would be under neither, and recover
// would find nothing that says there ever was an object.
func TestApplyKilledInTheCreationOfAMovedInstance(t *testing.T) {
	f := newApplyFixture(t)
	dir := t.TempDir()
	gate, begun, armed := filepath.Join(dir, "gate"), filepath.Join(dir, "begun"), filepath.Join(dir, "armed")
	f.branch("before", map[string]string{"w.tf": resourceW("w", `input = "w1"`+"\n"+`triggers_replace = "x"`)})
	f.appliedAndLanded("before")
	before := instancesOf(t, f.sharedState())
	f.branch("change", map[string]string{"w.tf": resourceW("v", `input = "w1"`+"\n"+`triggers_replace = "y"`+"\n"+
		`provisioner "local-exec" {`+"\n"+`command = "touch '`+begun+`'; while [ ! -e '`+gate+`' ]; do sleep 0.1; done"`+"\n}") + movedWToV})
	// An engine writes its state now and then. Here it is killed in the
	// creation, and its state is then made what it had written after the
	// destroy: the old object is gone from it, under either address.
	real := f.bin
	script := "#!/bin/sh\nif [ -e '" + armed + "' ] && [ \"$1\" = apply ]; then\n" +
		"  '" + real + "' \"$@\" &\n  pid=$!\n" +
		"  while [ ! -e '" + begun + "' ] && kill -0 $pid 2>/dev/null; do sleep 0.05; done\n" +
		"  kill -9 $pid 2>/dev/null\n  wait $pid 2>/dev/null\n" +
		"  for a in terraform_data.w terraform_data.v; do '" + real + "' state rm $a >/dev/null 2>&1; done\n  exit 1\nfi\nexec '" + real + "' \"$@\"\n"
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
	// The report names the address that has the record, the record says that
	// the write is in doubt and that the state has nothing there, and nothing
	// is recorded for the address that the object came from.
	f.leftToRecoverBy(rep, "terraform_data.v")
	if rows := f.recorded(rep.Transaction.ID); len(rows) != 1 || rows["v"].Outcome != "in_doubt" || rows["v"].AfterDigest != "" || rows["v"].BeforeDigest != "" {
		t.Errorf("recorded %+v", rows)
	}
	if got := instancesOf(t, f.sharedState()); got != before {
		t.Errorf("the shared state has\n  %s\nand had before the apply\n  %s", got, before)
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
