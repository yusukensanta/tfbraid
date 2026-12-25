//go:build unix

package tx

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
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
	real := f.bin
	script := "#!/bin/sh\nif [ -e '" + armed + "' ] && [ \"$1\" = apply ]; then\n  case \" $* \" in\n  *' -refresh-only '*) ;;\n  *)\n" +
		"    '" + real + "' \"$@\" &\n    pid=$!\n" +
		"    while [ ! -e '" + begun + "' ] && kill -0 $pid 2>/dev/null; do sleep 0.05; done\n" +
		"    kill -9 $pid 2>/dev/null\n    wait $pid 2>/dev/null\n    exit 1 ;;\n  esac\nfi\nexec '" + real + "' \"$@\"\n"
	f.bin = filepath.Join(f.t.TempDir(), "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
}

// What no run of recover has settled is not forgotten. The engine of a first
// attempt is killed while it creates, and the process that runs it lives: it
// commits what its engine left, records the creation as in doubt, and the
// transaction is PARTIAL without any recover. The retry plans the creation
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
	if first.Transaction == nil || first.Transaction.Status != "PARTIAL" {
		t.Fatalf("the first attempt: %+v %+v", first, first.Findings)
	}
	id := first.Transaction.ID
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
	if !strings.Contains(log, "terraform_data.ok exists no more: it goes out of the state") {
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
			if w := f.recorded(id); plan.listed != listed || plan.wrote("terraform_data.ok") || listed && !plan.wrote("terraform_data.e") ||
				w["ok"].Action != "create" || w["ok"].Outcome != "applied" || w["ok"].AfterDigest != f.digest("ok") || w["e"].Outcome != "" {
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
				!slices.Contains(rep.Findings[0].Addresses, "terraform_data.e") || !slices.Contains(rep.Findings[0].Addresses, "terraform_data.ok") {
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
