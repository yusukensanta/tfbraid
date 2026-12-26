//go:build unix

package tx

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// The tests in this file are about issue 100: a transaction that was retried,
// and whose retry died. What is open then is what the last attempt began and
// did not end, and what recover settled before stays settled (DESIGN.md 13.7,
// "The last attempt").

// slowCreation is a resource whose creation waits for a file.
func slowCreation(gate string) string {
	return `resource "terraform_data" "slow" {
  input = "slow1"
  provisioner "local-exec" {
    command = "while [ ! -e '` + gate + `' ]; do sleep 0.1; done"
  }
}
`
}

// The first case of the issue. A first apply is killed at the start of a
// creation. A person imports the object, and recover settles the creation by
// the state: PARTIAL. The retry plans the address as an update, and is killed
// in turn. The start without an end is the one of the first attempt, which
// recover has settled: the address is not in doubt again.
func TestRecoverDoesNotDoubtAgainWhatItSettled(t *testing.T) {
	f := newApplyFixture(t)
	const address = "terraform_data.slow"
	gate := filepath.Join(t.TempDir(), "go-on")
	f.branch("pr", map[string]string{"slow.tf": slowCreation(gate)})

	f.killedAt(crashRun{Op: "apply", Point: "apply:apply_start:create", Head: "pr", PR: "o/r#pr"})
	id := f.onlyTx().ID
	f.byHand("pr", address, "slow-by-hand")
	rep, log := f.recoverLogged(id)
	if _, doubt := doubtAbout(rep, address); doubt || f.status(id) != registry.Partial {
		t.Fatalf("recover after the import: transaction %s, %+v\n%s", f.status(id), rep.Findings, log)
	}

	// The retry changes the object that the person imported, and dies when
	// that update has begun.
	f.killedAt(crashRun{Op: "apply", Point: "apply:apply_start:update", Head: "pr", PR: "o/r#pr"})
	if w := f.recorded(id)["slow"]; w.Action != "update" || w.BeforeDigest != "" || w.Outcome != "" || f.onlyTx().ID != id {
		t.Fatalf("after the death of the retry: recorded %+v, transaction %s", w, f.onlyTx().ID)
	}
	events, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the journal: %s", eventsOf(events, address))

	rep, log = f.recoverLogged(id)
	why, doubt := doubtAbout(rep, address)
	w := f.recorded(id)["slow"]
	t.Logf("recover after the retry died: in doubt: %t (%s); transaction %s; recorded as %s", doubt, why, f.status(id), w.Outcome)
	if doubt || f.status(id) != registry.Partial || w.Outcome == "in_doubt" || w.Outcome == "" || f.attribute("slow", "id") != "slow-by-hand" {
		t.Fatalf("recover after the retry died: in doubt: %t (%s), transaction %s, recorded %+v\n%s", doubt, why, f.status(id), w, log)
	}
	// The next retry finishes the transaction, and creates nothing.
	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("the retry: %+v %+v", again, again.Findings)
	}
	for _, w := range again.Writes {
		if w.Action == "create" || w.Action == "replace" {
			t.Errorf("the retry: %s %s", w.Address, w.Action)
		}
	}
	if got := f.attribute("slow", "id"); got != "slow-by-hand" {
		t.Errorf("the object is not the one that was imported: %q", got)
	}
}

// failingDestroy is a provisioner that makes the destroy of its resource fail
// until the file exists.
func failingDestroy(ready string) string {
	return `  provisioner "local-exec" {
    when    = destroy
    command = "test -e '` + ready + `'"
  }
`
}

// The same for a replacement, which the state settles by another object than
// before (DESIGN.md 13.7, "The state decides first"). The retry replaces the
// object that the person imported, and fails before the creation begins: the
// destroy of that object fails. Then it is killed, before it commits. Its
// journal is complete and has no event of a creation, so the retry began
// none; the start without an end is the one of the first attempt.
func TestRecoverDoesNotDoubtAgainAReplacementThatItSettled(t *testing.T) {
	f := newApplyFixture(t)
	ready := filepath.Join(t.TempDir(), "ready")
	f.branch("pr", replacing(destroyFirst))
	f.killedAt(crashRun{Op: "apply", Point: "apply:apply_start:create", Head: "pr", PR: "o/r#pr"})
	id := f.onlyTx().ID
	if rep, _ := f.recoverLogged(id); f.status(id) != registry.Quarantined {
		t.Fatalf("the first recover: transaction %s, %+v", f.status(id), rep.Findings)
	}
	f.byHand("pr", replacedAddress, "g-by-hand")
	rep, log := f.recoverLogged(id)
	if _, doubt := doubtAbout(rep, replacedAddress); doubt || f.status(id) != registry.Partial {
		t.Fatalf("recover after the import: transaction %s, %+v\n%s", f.status(id), rep.Findings, log)
	}

	// The pull request gets a provisioner that fails the destroy.
	f.run(f.repo, "git", "checkout", "-q", "pr")
	f.commit(map[string]string{"l.tf": "locals { l = \"v0\" }\nresource \"terraform_data\" \"g\" {\n  input            = local.l\n  triggers_replace = \"again\"\n" + failingDestroy(ready) + "}\n"})
	f.run(f.repo, "git", "checkout", "-q", "main")
	f.killedAt(crashRun{Op: "apply", Point: "apply:applied", Head: "pr", PR: "o/r#pr"})
	events, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	own, complete := lastAttempt(events)
	if _, started := createdIn(own, replacedAddress); started || !complete || f.onlyTx().ID != id || f.recorded(id)[replacedName].Action != "replace" {
		t.Fatalf("the journal of the retry, complete %t: %s; recorded %+v", complete, eventsOf(own, ""), f.recorded(id)[replacedName])
	}
	t.Logf("the journal: %s", eventsOf(events, ""))

	rep, log = f.recoverLogged(id)
	why, doubt := doubtAbout(rep, replacedAddress)
	w := f.recorded(id)[replacedName]
	t.Logf("recover after the retry died: in doubt: %t (%s); transaction %s; recorded as %s", doubt, why, f.status(id), w.Outcome)
	if doubt || f.status(id) != registry.Partial || w.Outcome == "in_doubt" || w.Outcome == "" || f.attribute(replacedName, "id") != "g-by-hand" {
		t.Fatalf("recover after the retry died: in doubt: %t (%s), transaction %s, recorded %+v\n%s", doubt, why, f.status(id), w, log)
	}
	// The next retry replaces the imported object, once.
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("the retry: %+v %+v", again, again.Findings)
	}
	if got := f.attribute(replacedName, "id"); got == "" || got == "g-by-hand" {
		t.Errorf("the object after the retry: %q", got)
	}
}

// killingTheEngine puts a program in front of the engine of f. While the file
// armed exists, an apply of a saved plan is run until the file begun exists,
// which a provisioner of the configuration makes, and then the engine is
// killed, alone: the process that started it lives, as when the kernel takes
// the engine for its memory.
func (f *applyFixture) killingTheEngine(armed, begun string) {
	f.t.Helper()
	f.killingTheEngineWhoseStateLacks(armed, begun, "")
}

// killingTheEngineWhoseStateLacks does the same, and leaves the state of the
// killed engine without the object at an address: the file as the engine
// wrote it when it had destroyed the object that it was replacing. Engines
// differ in when they write their state, and with this the file is the same
// for all of them.
func (f *applyFixture) killingTheEngineWhoseStateLacks(armed, begun, address string) {
	f.t.Helper()
	real, forget := f.bin, ""
	if address != "" {
		forget = "    '" + real + "' state rm '" + address + "' >/dev/null 2>&1\n"
	}
	script := "#!/bin/sh\nif [ -e '" + armed + "' ] && [ \"$1\" = apply ]; then\n  case \" $* \" in\n  *' -refresh-only '*) ;;\n  *)\n" +
		"    '" + real + "' \"$@\" &\n    pid=$!\n" +
		"    while [ ! -e '" + begun + "' ] && kill -0 $pid 2>/dev/null; do sleep 0.05; done\n" +
		"    kill -9 $pid 2>/dev/null\n    wait $pid 2>/dev/null\n" + forget + "    exit 1 ;;\n  esac\nfi\nexec '" + real + "' \"$@\"\n"
	f.bin = filepath.Join(f.t.TempDir(), "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
}

// What no run of recover has settled is not forgotten. The engine of a first
// attempt is killed while it creates, and the process that runs it lives: it
// commits what its engine left, records the creation as in doubt, and, in a
// tfbraid up to v0.2.5, the transaction is PARTIAL without any recover. The
// retry plans the creation
// again and does not get to it: something that it depends on fails. The retry
// is killed when its engine has ended, so its journal is complete and has no
// event of the creation. Read alone, that journal says that nothing began. But
// the object of the first attempt may exist, and nobody has looked: the start
// that the first attempt left in the journal is still open.
func TestRecoverKeepsOpenWhatNoRecoverSettled(t *testing.T) {
	f := newApplyFixture(t)
	const address = "terraform_data.slow"
	dir := t.TempDir()
	gate, begun, armed, ready := filepath.Join(dir, "gate"), filepath.Join(dir, "begun"), filepath.Join(dir, "armed"), filepath.Join(dir, "ready")
	slow := func(dependsOn string) string {
		return `resource "terraform_data" "slow" {
  input = "slow1"
` + dependsOn + `  provisioner "local-exec" {
    command = "touch '` + begun + `'; while [ ! -e '` + gate + `' ]; do sleep 0.1; done"
  }
}
`
	}
	f.branch("pr", map[string]string{"slow.tf": slow("")})
	f.killingTheEngine(armed, begun)
	if err := os.WriteFile(armed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	first := f.apply(f.options("pr"))
	// What the engine had started ends when the gate opens.
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Remove(armed)
	// An apply now leaves such a transaction to recover (issue 106). One by
	// tfbraid up to v0.2.5 called it PARTIAL, and logs of that kind exist.
	f.leftToRecoverBy(first, address)
	id := first.Transaction.ID
	f.asAnOlderApplyLeftIt(id)
	events, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	// The creation began and has no end, the process lived to say so, and no
	// recover has run: the journal has no mark of one.
	created, started := createdIn(events, address)
	if w := f.recorded(id)["slow"]; !started || created != "" || w.Outcome != "in_doubt" || f.attribute("slow", "id") != "" || settledEvents(events) != 0 {
		t.Fatalf("after the first attempt: the journal has %s, recorded %+v, the state has ID %q", eventsOf(events, ""), w, f.attribute("slow", "id"))
	}
	t.Logf("after the first attempt: transaction %s, the journal has %s, recorded as %s", f.status(id), eventsOf(events, ""), f.recorded(id)["slow"].Outcome)
	// recover -show says so of the PARTIAL transaction, for a person who asks
	// before the retry.
	if shown, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Show: true}); err != nil || len(shown.Findings) != 1 ||
		!slices.Equal(shown.Findings[0].Addresses, []string{address}) || !strings.Contains(shown.Findings[0].Message, "for 1 the journal has a start and no end") {
		t.Errorf("recover -show of the PARTIAL transaction: %+v, %v", shown.Findings, err)
	}

	// The retry: the creation now waits for the replacement of g, whose
	// destroy fails.
	f.run(f.repo, "git", "checkout", "-q", "pr")
	f.commit(map[string]string{
		"slow.tf": slow("  depends_on = [terraform_data.g]\n"),
		"l.tf":    "locals { l = \"v0\" }\nresource \"terraform_data\" \"g\" {\n  input            = local.l\n  triggers_replace = \"again\"\n" + failingDestroy(ready) + "}\n",
	})
	f.run(f.repo, "git", "checkout", "-q", "main")
	f.killedAt(crashRun{Op: "apply", Point: "apply:applied", Head: "pr", PR: "o/r#pr"})
	events, err = f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	own, complete := lastAttempt(events)
	if _, started := createdIn(own, address); started || !complete || f.onlyTx().ID != id || f.recorded(id)["slow"].Action != "create" || f.recorded(id)["slow"].Outcome != "" {
		t.Fatalf("the journal of the retry, complete %t: %s; recorded %+v", complete, eventsOf(own, ""), f.recorded(id)["slow"])
	}
	t.Logf("the journal of the retry: %s", eventsOf(own, ""))

	rep, log := f.recoverLogged(id)
	why, doubt := doubtAbout(rep, address)
	t.Logf("recover: in doubt: %t (%s); transaction %s", doubt, why, f.status(id))
	if !doubt || why != "its creation began and no end is recorded" || f.status(id) != registry.Quarantined || f.recorded(id)["slow"].Outcome != "in_doubt" || f.attribute("slow", "id") != "" {
		t.Fatalf("recover forgot the creation that the first attempt left open: in doubt: %t (%s), transaction %s, recorded %+v\n%s",
			doubt, why, f.status(id), f.recorded(id)["slow"], log)
	}
	if _, doubt := doubtAbout(rep, replacedAddress); doubt {
		t.Errorf("the replacement that the retry did not begin is in doubt: %+v", rep.Findings)
	}
	// Nothing is applied beside it, and the way on is the one of every
	// creation in doubt: a person looks. Here the object is found and
	// imported, and that settles it.
	if again, err := Apply(ctx, f.options("pr")); err != nil || again.Result != report.Blocked {
		t.Errorf("an apply beside the transaction in doubt: %+v, %v", again, err)
	}
	f.byHand("pr", address, "slow-by-hand")
	rep, log = f.recoverLogged(id)
	if _, doubt := doubtAbout(rep, address); doubt || f.status(id) != registry.Partial {
		t.Fatalf("recover after the import: transaction %s, %+v\n%s", f.status(id), rep.Findings, log)
	}
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" || f.attribute("slow", "id") != "slow-by-hand" {
		t.Fatalf("the retry: %+v %+v; the state has ID %q", again, again.Findings, f.attribute("slow", "id"))
	}
}

// deletedOutside puts a program in front of the engine of f. From the time
// that the returned function is called until the file that it returns is
// removed, every command that reads real objects finds the object at address
// gone: it was deleted outside tfbraid.
func (f *applyFixture) deletedOutside(address string) (delete func() (gone string)) {
	f.t.Helper()
	real, dir := f.bin, f.t.TempDir()
	gone := filepath.Join(dir, "gone")
	script := "#!/bin/sh\ncase \" $* \" in\n*' -refresh=true '*|*' -refresh-only '*) if [ -e '" + gone + "' ]; then '" + real + "' state rm '" + address + "' >/dev/null 2>&1; fi ;;\nesac\nexec '" + real + "' \"$@\"\n"
	f.bin = filepath.Join(dir, "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
	return func() string {
		if err := os.WriteFile(gone, nil, 0o600); err != nil {
			f.t.Fatal(err)
		}
		return gone
	}
}

// partlyApplied is a pull request whose first apply creates ok and fails to
// destroy e, as long as the file ready does not exist. The transaction is
// PARTIAL then. A retry plans the destroy of e again, and with it reads ok
// again, which e depends on.
//
// e gets count = 0, so the engine moves it to e[0] and destroys it there. The
// commit of the first attempt takes both addresses (DESIGN.md 13.7, "Moves"):
// the state has the object under e[0] and no more under e, and the retry
// plans one destroy, of e[0]. Up to v0.2.5 the state kept it under both, and
// the retry planned to destroy the one object twice.
func (f *applyFixture) partlyApplied(ready string) (id, created string) {
	f.t.Helper()
	f.branch("pr", map[string]string{
		"new.tf": `resource "terraform_data" "ok" { input = "ok1" }` + "\n",
		"e.tf":   "resource \"terraform_data\" \"e\" {\n  count      = 0\n  input      = \"e0\"\n  depends_on = [terraform_data.ok]\n" + failingDestroy(ready) + "}\n",
		"out.tf": `output "both" { value = terraform_data.d.output }` + "\n",
	})
	first := f.apply(f.options("pr"))
	if first.Transaction == nil || first.Transaction.Status != "PARTIAL" || f.attribute("ok", "id") == "" {
		f.t.Fatalf("the first attempt: %+v %+v", first, first.Findings)
	}
	return first.Transaction.ID, f.attribute("ok", "id")
}

// The third case of the issue, where the retry planned the creation anew. A
// first attempt creates an object and ends PARTIAL. The object is deleted
// outside tfbraid. The retry reads it again, finds it gone, and plans its
// creation, but does not get to it: something that it depends on fails. Then
// the retry is killed, before it commits. Its journal is complete and has no
// event of the creation, so it began none. The ID that the first attempt
// recorded is of an object that was in the state and is gone: it is not
// imported again, nothing is in doubt, and the next retry creates the object,
// once.
func TestRecoverDoesNotImportAgainWhatAnEarlierAttemptCreated(t *testing.T) {
	f := newApplyFixture(t)
	ready := filepath.Join(t.TempDir(), "ready")
	id, first := f.partlyApplied(ready)
	delete := f.deletedOutside("terraform_data.ok")
	gone := delete()

	// The retry: ok now waits for the replacement of g, whose destroy fails.
	f.run(f.repo, "git", "checkout", "-q", "pr")
	f.commit(map[string]string{
		"new.tf": "resource \"terraform_data\" \"ok\" {\n  input      = \"ok1\"\n  depends_on = [terraform_data.g]\n}\n",
		"l.tf":   "locals { l = \"v0\" }\nresource \"terraform_data\" \"g\" {\n  input            = local.l\n  triggers_replace = \"again\"\n" + failingDestroy(ready) + "}\n",
	})
	f.run(f.repo, "git", "checkout", "-q", "main")
	f.killedAt(crashRun{Op: "apply", Point: "apply:applied", Head: "pr", PR: "o/r#pr"})
	events, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	own, complete := lastAttempt(events)
	if _, started := createdIn(own, "terraform_data.ok"); started || !complete || f.onlyTx().ID != id ||
		f.recorded(id)["ok"].Action != "create" || f.recorded(id)["ok"].Outcome != "" || f.attribute("ok", "id") != first {
		t.Fatalf("the journal of the retry, complete %t: %s; recorded %+v; the state has ID %q", complete, eventsOf(own, ""), f.recorded(id)["ok"], f.attribute("ok", "id"))
	}
	// The digest that the retry kept is of the state as it found it, which
	// still has the entry: not of its own reading, in which the object is
	// gone.
	if before, planned := planOfLast(events).before["terraform_data.ok"]; !planned || before == "" || before != f.digest("ok") {
		t.Fatalf("the retry says that the state had %q at the address, and the state has %q", before, f.digest("ok"))
	}
	t.Logf("the journal: %s", eventsOf(events, ""))

	commands := f.answering(nil)
	rep, log := f.recoverLogged(id)
	imports, _ := readsOnly(t, commands())
	why, doubt := doubtAbout(rep, "terraform_data.ok")
	w := f.recorded(id)["ok"]
	t.Logf("recover: in doubt: %t (%s); transaction %s; recorded as %s; imports %v; the state has ID %q", doubt, why, f.status(id), w.Outcome, imports, f.attribute("ok", "id"))
	// The transaction did create the object, and the log goes on saying so:
	// what the state has now is in the digest.
	if doubt || len(imports) != 0 || f.attribute("ok", "id") != "" || f.status(id) != registry.Partial || w.Outcome != "applied" || w.AfterDigest != "" ||
		len(rep.Findings) != 1 || rep.Findings[0].Code != "PARTIAL_APPLY" || !slices.Contains(rep.Findings[0].Addresses, "terraform_data.ok") {
		t.Fatalf("recover: in doubt: %t (%s), imports %v, the state has ID %q, transaction %s, recorded %+v, %+v\n%s",
			doubt, why, imports, f.attribute("ok", "id"), f.status(id), w, rep.Findings, log)
	}
	if !strings.Contains(log, "terraform_data.ok: reading again found no object, and its entry goes out of the state") {
		t.Errorf("recover does not say that the object is gone:\n%s", log)
	}

	// The retry creates the object that is gone, once.
	os.Remove(gone)
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("the retry: %+v %+v", again, again.Findings)
	}
	after, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	second, started := createdIn(after[len(before):], "terraform_data.ok")
	if got := f.attribute("ok", "id"); !started || second == "" || second == first || got != second {
		t.Errorf("the retry did not create ok once: the journal has %s, the first object was %q, the state has %q", eventsOf(after[len(before):], "terraform_data.ok"), first, got)
	}
}

// unlisting is a coordinator as a tfbraid from before the list of what an
// attempt is about to write left it: the journal gets no such event.
type unlisting struct{ coord.Coordinator }

func (u unlisting) AppendEvent(ctx context.Context, id string, e coord.Event) error {
	if e.Type == "write_planned" {
		return nil
	}
	return u.Coordinator.AppendEvent(ctx, id, e)
}

// The third case of the issue, where the retry did not plan the address. A
// first attempt creates an object and ends PARTIAL. The retry has nothing to
// do there and plans what is left, the destroy of another resource. It dies,
// and the object is deleted outside tfbraid. The record says that the object
// was created, and neither the journal of the retry nor the state has it.
//
// The journal of the retry says what the retry was about to write, and the
// address is not on that list: the retry did nothing there. So what the
// record says is from the first attempt, whose state was committed, and the
// object is gone since: that is drift. Nothing is in doubt, the entry goes
// out of the state, and the next retry creates the object.
//
// A retry of a tfbraid from before that list leaves the address in doubt, as
// v0.2.3 does: nothing says that the retry did not plan it, record it as
// created, and lose its state.
func TestRecoverDoesNotDoubtWhatTheLastAttemptDidNotPlan(t *testing.T) {
	engineBinary(t)
	for _, listed := range []bool{true, false} {
		name := "the retry says what it planned"
		if !listed {
			name = "a retry from before the list of what an attempt planned"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newApplyFixture(t)
			ready := filepath.Join(t.TempDir(), "ready")
			id, first := f.partlyApplied(ready)

			if listed {
				// Killed before its engine started: the journal is not known
				// to be complete.
				f.killedAt(crashRun{Op: "apply", Point: "apply:applying", Head: "pr", PR: "o/r#pr"})
			} else {
				opt := f.options("pr")
				opt.Coordinator = unlisting{f.c}
				if again := f.dies(opt); again != id {
					t.Fatalf("the retry is transaction %s, not %s", again, id)
				}
			}
			events, err := f.c.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			own, _ := lastAttempt(events)
			plan := planOfLast(events)
			if w := f.recorded(id); plan.listed != listed || plan.wrote("terraform_data.ok") || listed && !plan.wrote("terraform_data.e[0]") ||
				plan.wrote("terraform_data.e") || f.digest("e") != "" || f.digest("e[0]") == "" ||
				w["ok"].Action != "create" || w["ok"].Outcome != "applied" || w["ok"].AfterDigest != f.digest("ok") || w["e[0]"].Outcome != "" {
				t.Fatalf("after the death of the retry: its journal has %s; recorded %+v", eventsOf(own, ""), w)
			}
			t.Logf("the journal of the retry: %s", eventsOf(own, ""))

			gone := f.deletedOutside("terraform_data.ok")()
			commands := f.answering(nil)
			rep, log := f.recoverLogged(id)
			imports, _ := readsOnly(t, commands())
			why, doubt := doubtAbout(rep, "terraform_data.ok")
			w := f.recorded(id)["ok"]
			t.Logf("recover: in doubt: %t (%s); transaction %s; recorded as %s; the state has ID %q", doubt, why, f.status(id), w.Outcome, f.attribute("ok", "id"))
			// Either way the entry of the object that is gone is out of the
			// state, and nothing was imported.
			if f.attribute("ok", "id") != "" || len(imports) != 0 || w.AfterDigest != "" {
				t.Errorf("the state has ID %q for the object that is gone, imports %v, recorded %+v", f.attribute("ok", "id"), imports, w)
			}
			if !listed {
				if !doubt || why != unseenApplied || f.status(id) != registry.Quarantined || w.Outcome != "in_doubt" {
					t.Fatalf("recover: in doubt: %t (%s), transaction %s, recorded %+v\n%s", doubt, why, f.status(id), w, log)
				}
				if released, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Release: true}); err != nil || released.Transaction.Status != "LANDED" {
					t.Errorf("the release: %+v, %v", released, err)
				}
				return
			}
			if doubt || f.status(id) != registry.Partial || w.Outcome != "applied" || len(rep.Findings) != 1 || rep.Findings[0].Code != "PARTIAL_APPLY" ||
				!slices.Contains(rep.Findings[0].Addresses, "terraform_data.e[0]") || !slices.Contains(rep.Findings[0].Addresses, "terraform_data.ok") {
				t.Fatalf("recover: in doubt: %t (%s), transaction %s, recorded %+v, %+v\n%s", doubt, why, f.status(id), w, rep.Findings, log)
			}

			// The retry creates the object that is gone, once.
			os.Remove(gone)
			if err := os.WriteFile(ready, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			before, err := f.c.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			again := f.apply(f.options("pr"))
			if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
				t.Fatalf("the retry: %+v %+v", again, again.Findings)
			}
			after, err := f.c.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			second, started := createdIn(after[len(before):], "terraform_data.ok")
			if got := f.attribute("ok", "id"); !started || second == "" || second == first || got != second {
				t.Errorf("the retry did not create ok once: the journal has %s, the first object was %q, the state has %q",
					eventsOf(after[len(before):], "terraform_data.ok"), first, got)
			}
		})
	}
}

// marked reports whether the shared state has a marked object at the address
// of a root resource: one whose creation failed.
func (f *applyFixture) marked(name string) bool {
	f.t.Helper()
	tainted, err := state.Tainted(f.sharedState(), "terraform_data."+name)
	if err != nil {
		f.t.Fatal(err)
	}
	return tainted
}

// A retry replaces, create before destroy, the marked object that a creation
// of the first attempt left when it failed. The creation of the retry fails
// as well.
//
// If the retry dies before it pushes, the state still has the marked object
// of the first attempt: the one that the retry found, as its journal says.
// What the creation of the retry left is in no state. The mark is of another
// creation and settles nothing: the address is in doubt, as it is after the
// same death beside an object without a mark, and as it is when the journal
// has no event of the retry at all.
//
// If the retry dies after its push, the state has what its engine left, which
// is another object than it found: that settles it.
func TestRecoverDoesNotTakeTheMarkedObjectThatARetryFound(t *testing.T) {
	engineBinary(t)
	const address = "terraform_data.t"
	for _, pushed := range []bool{false, true} {
		name := "the retry dies before it pushes"
		if pushed {
			name = "the retry dies after its push"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newApplyFixture(t)
			ready := filepath.Join(t.TempDir(), "ready")
			f.branch("pr", map[string]string{"t.tf": "resource \"terraform_data\" \"t\" {\n  input = \"t1\"\n  lifecycle {\n    create_before_destroy = true\n  }\n" +
				"  provisioner \"local-exec\" {\n    command = \"test -e '" + ready + "'\"\n  }\n}\n"})
			first := f.apply(f.options("pr"))
			if first.Transaction == nil || first.Transaction.Status != "PARTIAL" || !f.marked("t") {
				t.Fatalf("the first attempt: %+v %+v, marked %t", first, first.Findings, f.marked("t"))
			}
			id, old, found := first.Transaction.ID, f.attribute("t", "id"), f.digest("t")

			point := "apply:apply_errored:create"
			if pushed {
				point = "apply:pushed"
			}
			f.killedAt(crashRun{Op: "apply", Point: point, Head: "pr", PR: "o/r#pr"})
			events, err := f.c.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			own, _ := lastAttempt(events)
			errored := slices.ContainsFunc(own, func(e coord.Event) bool {
				return e.Type == "apply_errored" && e.Address == address && e.Action == "create"
			})
			if w := f.recorded(id)["t"]; !errored || w.Action != "replace" || w.Outcome != "" || planOfLast(events).before[address] != found || found == "" {
				t.Fatalf("after the death of the retry: its journal has %s; recorded %+v; the state had %q", eventsOf(own, ""), w, found)
			}
			t.Logf("the journal of the retry: %s", eventsOf(own, ""))

			rep, log := f.recoverLogged(id)
			why, doubt := doubtAbout(rep, address)
			w := f.recorded(id)["t"]
			t.Logf("recover: in doubt: %t (%s); transaction %s; recorded as %s; the state has ID %q, was %q", doubt, why, f.status(id), w.Outcome, f.attribute("t", "id"), old)
			if pushed {
				// The state has what the engine of the retry left: its marked
				// object, and not the one that the retry found.
				if doubt || f.status(id) != registry.Partial || w.Outcome != "failed" || !f.marked("t") || f.attribute("t", "id") == old || f.digest("t") == found {
					t.Fatalf("recover: in doubt: %t (%s), transaction %s, recorded %+v, the state has ID %q, was %q\n%s", doubt, why, f.status(id), w, f.attribute("t", "id"), old, log)
				}
				return
			}
			if !doubt || !strings.HasPrefix(why, "its creation was reported as failed, and the state does not have what it left"+stillEarlier) || !strings.Contains(rep.Findings[0].Message, settleAdvice) ||
				f.status(id) != registry.Quarantined || w.Outcome != "in_doubt" || w.AfterDigest != found || settledMarks(t, f.c, id) != 0 {
				t.Fatalf("recover took the marked object of the first attempt for what the creation of the retry left: in doubt: %t (%s), transaction %s, recorded %+v\n%s",
					doubt, why, f.status(id), w, log)
			}
			// It wrote nothing there, and a second run finds the same.
			if f.attribute("t", "id") != old || f.digest("t") != found {
				t.Errorf("recover changed what the state has at the address: ID %q, was %q", f.attribute("t", "id"), old)
			}
			if again, _ := f.recoverLogged(id); f.status(id) != registry.Quarantined || len(again.Findings) != 1 || !slices.Contains(again.Findings[0].Addresses, address) {
				t.Fatalf("a second recover, nothing done: %+v", again.Findings)
			}
			if blocked, err := Apply(ctx, f.options("pr")); err != nil || blocked.Result != report.Blocked {
				t.Errorf("an apply beside the transaction in doubt: %+v, %v", blocked, err)
			}
			// A person finds the object that the retry made and puts it in
			// the place of the marked one: another object than the retry
			// found, and that settles it.
			f.byHand("pr", address, "t-by-hand")
			rep, log = f.recoverLogged(id)
			if _, doubt := doubtAbout(rep, address); doubt || f.status(id) != registry.Partial {
				t.Fatalf("recover after the import: transaction %s, %+v\n%s", f.status(id), rep.Findings, log)
			}
			again := f.apply(f.options("pr"))
			if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" || f.attribute("t", "id") != "t-by-hand" {
				t.Fatalf("the retry: %+v %+v; the state has ID %q", again, again.Findings, f.attribute("t", "id"))
			}
		})
	}
}

// A retry reads an object that an earlier attempt created, is told that there
// is none, and plans its creation anew: the journal of the retry says that
// the state had an entry at the address, and that the retry planned a
// creation there all the same. The retry dies with the creation under way, or
// before any event of it is stored. Then recover reads the object, and it is
// there: the cloud answered late, the error was passing, or recover has other
// credentials.
//
// The state has an object where it had none before the transaction, and that
// object exists. But it is the entry that the retry found, and not what the
// creation of the retry left: it settles nothing. Only another object does.
func TestRecoverDoesNotSettleACreationByTheEntryThatTheRetryFound(t *testing.T) {
	engineBinary(t)
	const address = "terraform_data.ok"
	for _, point := range []string{"apply:apply_start:create", "apply:applying"} {
		t.Run("the retry dies at "+point, func(t *testing.T) {
			t.Parallel()
			f := newApplyFixture(t)
			ready := filepath.Join(t.TempDir(), "ready")
			id, first := f.partlyApplied(ready)
			found := f.digest("ok")
			gone := f.deletedOutside(address)()
			if err := os.WriteFile(ready, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			f.killedAt(crashRun{Op: "apply", Point: point, Head: "pr", PR: "o/r#pr"})
			events, err := f.c.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			own, _ := lastAttempt(events)
			// The digest in the journal of the retry is of the state as the
			// retry found it, with the entry, and not of its own reading.
			if w := f.recorded(id)["ok"]; w.Action != "create" || w.BeforeDigest != "" || w.Outcome != "" || found == "" || planOfLast(events).before[address] != found || f.digest("ok") != found {
				t.Fatalf("after the death of the retry: its journal has %s; recorded %+v; the state has %q, had %q", eventsOf(own, ""), w, f.digest("ok"), found)
			}
			t.Logf("the journal of the retry: %s", eventsOf(own, ""))

			// The object is there after all.
			os.Remove(gone)
			rep, log := f.recoverLogged(id)
			why, doubt := doubtAbout(rep, address)
			w := f.recorded(id)["ok"]
			t.Logf("recover: in doubt: %t (%s); transaction %s; recorded as %s; the state has ID %q, the first object was %q", doubt, why, f.status(id), w.Outcome, f.attribute("ok", "id"), first)
			if !doubt || !strings.HasSuffix(why, stillFound[2:]) || !strings.Contains(rep.Findings[0].Message, settleAdvice) || f.status(id) != registry.Quarantined ||
				w.Outcome != "in_doubt" || w.AfterDigest != found || f.attribute("ok", "id") != first {
				t.Fatalf("recover took the entry that the retry found for what its creation left: in doubt: %t (%s), transaction %s, recorded %+v\n%s",
					doubt, why, f.status(id), w, log)
			}
			if again, _ := f.recoverLogged(id); f.status(id) != registry.Quarantined || len(again.Findings) != 1 || !slices.Contains(again.Findings[0].Addresses, address) {
				t.Fatalf("a second recover, nothing done: %+v", again.Findings)
			}
			// A person finds a second object, deletes the first, and puts the
			// second in its place: another object than the retry found.
			f.byHand("pr", address, "ok-second")
			rep, log = f.recoverLogged(id)
			if _, doubt := doubtAbout(rep, address); doubt || f.status(id) != registry.Partial || f.recorded(id)["ok"].Outcome != "applied" {
				t.Fatalf("recover after the import: transaction %s, recorded %+v, %+v\n%s", f.status(id), f.recorded(id)["ok"], rep.Findings, log)
			}
			again := f.apply(f.options("pr"))
			if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" || f.attribute("ok", "id") != "ok-second" {
				t.Fatalf("the retry: %+v %+v; the state has ID %q", again, again.Findings, f.attribute("ok", "id"))
			}
		})
	}
}

// arriving is a coordinator in which events come in while recover works, when
// it records how the writes went: a process that had lost the transaction is
// still there, and its events reach the log late.
type arriving struct {
	coord.Coordinator
	late func() []coord.Event
	once sync.Once
}

func (a *arriving) RecordWrites(ctx context.Context, id string, epoch int64, writes []coord.Write) error {
	a.once.Do(func() {
		for _, e := range a.late() {
			if err := a.Coordinator.AppendEvent(ctx, id, e); err != nil {
				panic(err)
			}
		}
	})
	return a.Coordinator.RecordWrites(ctx, id, epoch, writes)
}

// journal_settled says how many events recover had read, and no more. An
// apply dies, and the log has no event of one creation that its engine
// carried out: the events are still on their way. Recover looks for the
// object by its natural key and settles the creation. While it works, the two
// events come in. They stand before the mark, and recover has not read them:
// the next run does.
func TestRecoverSettlesWhatItHasReadAndNoMore(t *testing.T) {
	f := newApplyFixture(t)
	const address = "terraform_data.bad"
	f.commit(map[string]string{policyFile: lookupPolicy("{input}")})
	f.branch("pr", map[string]string{"new.tf": twoNew})
	slow := &gapped{Coordinator: f.c, address: address}
	opt := f.options("pr")
	opt.Coordinator = slow
	id := f.dies(opt)
	before, err := f.c.Events(ctx, id)
	created, started := createdIn(slow.lost, address)
	if err != nil || !started || created == "" || len(slow.lost) != 2 {
		t.Fatalf("the engine did not report a finished creation of %s: %+v, %v", address, slow.lost, err)
	}

	var log strings.Builder
	rep, err := Recover(ctx, RecoverOptions{
		Dir: f.root, Engine: f.bin, Coordinator: &arriving{Coordinator: f.c, late: func() []coord.Event { return slow.lost }}, TxID: id, Log: &log,
		Now: func() time.Time { return time.Now().Add(later) },
	})
	if _, doubt := doubtAbout(rep, address); err != nil || doubt || f.status(id) != registry.Partial {
		t.Fatalf("recover: %+v %+v, %v; transaction %s\n%s", rep, rep.Findings, err, f.status(id), log.String())
	}
	after, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	n := len(before)
	// After what recover had read: who ran it, what came in, and the mark.
	if len(after) != n+4 || after[n].Type != coord.EventRecoverRun || after[n+3].Type != "journal_settled" || after[n+3].IDValue != strconv.Itoa(n) ||
		settledEvents(after) != n || settledEvents(attemptEvents(after)) != n {
		t.Fatalf("recover had read %d events, and the journal says that %d are settled: %s", n, settledEvents(after), eventsOf(after[n:], ""))
	}
	// The creation that came in is read with its ID, as a fact that no run
	// has looked at.
	if j := journal(unsettled(after))[address]; !j.created || j.id != created || j.doubt {
		t.Errorf("of what came in while recover worked, the next run reads %+v; the engine had created %q", j, created)
	}
}

// A first attempt goes by its record. The state has a marked object from
// before the transaction, which a creation that failed in an earlier
// transaction left there. A new transaction replaces it, create before
// destroy; its creation fails as well, and it dies before it pushes. The mark
// in the state is from before this transaction, as the digest in its record
// says, and says nothing about what its creation left.
func TestRecoverDoesNotTakeAMarkedObjectFromBeforeTheTransaction(t *testing.T) {
	f := newApplyFixture(t)
	const address = "terraform_data.t"
	ready := filepath.Join(t.TempDir(), "ready")
	config := func(input string) map[string]string {
		return map[string]string{"t.tf": "resource \"terraform_data\" \"t\" {\n  input = \"" + input + "\"\n  lifecycle {\n    create_before_destroy = true\n  }\n" +
			"  provisioner \"local-exec\" {\n    command = \"test -e '" + ready + "'\"\n  }\n}\n"}
	}
	// The earlier transaction, which is landed as it is.
	f.branch("first", config("t1"))
	first := f.apply(f.options("first"))
	if first.Transaction == nil || first.Transaction.Status != "PARTIAL" || !f.marked("t") {
		t.Fatalf("the earlier transaction: %+v %+v, marked %t", first, first.Findings, f.marked("t"))
	}
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "first")
	f.land(LandOptions{TxID: first.Transaction.ID, Unfinished: true})
	old, before := f.attribute("t", "id"), f.digest("t")

	f.branch("pr", config("t2"))
	f.killedAt(crashRun{Op: "apply", Point: "apply:apply_errored:create", Head: "pr", PR: "o/r#pr"})
	var tx registry.Tx
	for _, candidate := range f.txs() {
		if candidate.Status.Holds() {
			tx = candidate
		}
	}
	id := tx.ID
	if w := f.recorded(id)["t"]; tx.Dirty || w.Action != "replace" || w.BeforeDigest != before || before == "" || w.Outcome != "" {
		t.Fatalf("after the death: transaction %+v, recorded %+v, the state had %q", tx, w, before)
	}
	rep, log := f.recoverLogged(id)
	why, doubt := doubtAbout(rep, address)
	w := f.recorded(id)["t"]
	t.Logf("recover: in doubt: %t (%s); transaction %s; recorded as %s", doubt, why, f.status(id), w.Outcome)
	if !doubt || !strings.HasPrefix(why, "its creation was reported as failed, and the state does not have what it left"+stillOld) || f.status(id) != registry.Quarantined ||
		w.Outcome != "in_doubt" || f.attribute("t", "id") != old || f.digest("t") != before {
		t.Fatalf("recover took the object that was marked before the transaction for what its creation left: in doubt: %t (%s), transaction %s, recorded %+v\n%s",
			doubt, why, f.status(id), w, log)
	}
}

// A transaction without a record of its writes, as a tfbraid from before that
// record left it, has no digest to compare a marked object with. The mark
// decides alone, as it always did: a creation that failed, whose marked
// object the apply pushed before it died, is not in doubt.
func TestRecoverTakesTheMarkOfATransactionWithoutRecords(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("bad", map[string]string{"bad.tf": strings.Replace(failing, "%d", "3", 1)})
	opt := f.options("bad")
	opt.Coordinator = silent{f.c}
	// The apply dies when it has pushed, before its last status.
	crashPoint = func(point string) {
		if point == "apply:pushed" {
			runtime.Goexit()
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		Apply(ctx, opt)
	}()
	<-done
	crashPoint = nil
	id := f.onlyTx().ID
	if records, err := (silent{f.c}).Writes(ctx, id); err != nil || len(records) != 0 || f.status(id) != registry.Applying || !f.marked("bad") {
		t.Fatalf("after the death: transaction %s, records %+v, %v, marked %t", f.status(id), records, err, f.marked("bad"))
	}
	var log strings.Builder
	rep, err := Recover(ctx, RecoverOptions{
		Dir: f.root, Engine: f.bin, Coordinator: silent{f.c}, TxID: id, Log: &log, Now: func() time.Time { return time.Now().Add(later) },
	})
	if _, doubt := doubtAbout(rep, "terraform_data.bad"); err != nil || doubt || f.status(id) != registry.Partial || !f.marked("bad") {
		t.Fatalf("recover: %+v %+v, %v; transaction %s\n%s", rep, rep.Findings, err, f.status(id), log.String())
	}
}
