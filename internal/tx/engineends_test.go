//go:build unix

package tx

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// The tests in this file are about issue 106: an apply whose engine ended
// without the end of something that it had begun, while the process of the
// apply lived. Such an apply used to end PARTIAL, with the retry as the next
// action, and the retry planned the creation again without anyone having
// looked. It now ends like a crash, and recover looks (DESIGN.md 13.7, "An
// engine that ends without an end").

// slowAfter is a resource whose creation says that it began, by a file, and
// then waits for another file. It depends on what the lines of more say.
func slowAfter(begun, gate, more string) string {
	return `resource "terraform_data" "slow" {
  input = "slow1"
` + more + `  provisioner "local-exec" {
    command = "touch '` + begun + `'; while [ ! -e '` + gate + `' ]; do sleep 0.1; done"
  }
}
`
}

// leftToRecoverBy requires the report of an apply or a rollback whose engine
// ended without an end: the transaction is QUARANTINED, with IN_DOUBT for the
// addresses and recover as the next action, and never PARTIAL with a retry.
func (f *applyFixture) leftToRecoverBy(rep report.Report, addresses ...string) {
	f.t.Helper()
	if rep.Transaction == nil {
		f.t.Fatalf("the report has no transaction: %+v %+v", rep, rep.Findings)
	}
	id := rep.Transaction.ID
	fd := finding(rep, "IN_DOUBT")
	if rep.Result != report.NeedsAttention || rep.ExitCode() != 4 || rep.Transaction.Status != "QUARANTINED" || f.status(id) != registry.Quarantined ||
		len(rep.Findings) != 1 || !fd.Blocking || !slices.Equal(fd.Addresses, addresses) ||
		!reflect.DeepEqual(fd.NextActions, []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", id}}}) ||
		!strings.Contains(fd.Message, "tfbraid recover "+id) {
		f.t.Fatalf("the transaction is %s; the report: %+v %+v", f.status(id), rep, rep.Findings)
	}
}

// notContinuedBeforeRecover requires that an apply that is told to continue
// a QUARANTINED transaction (-tx) does not apply it again: the report is
// blocked (exit code 3), with IN_DOUBT and recover as the next action, with
// the command. It requires as well that nothing was done: the engine was not
// run at all, and the registry, the journal, the runs in the log and the
// state are as they were.
func (f *applyFixture) notContinuedBeforeRecover(head, id string) {
	f.t.Helper()
	dir := f.t.TempDir()
	ran, bin := filepath.Join(dir, "ran"), filepath.Join(dir, "engine")
	// An engine that only says that it was run, and with what.
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$*\" >> '"+ran+"'\nexit 1\n"), 0o700); err != nil {
		f.t.Fatal(err)
	}
	stateFile := filepath.Join(f.root, "terraform.tfstate")
	type all struct {
		reg      registry.Registry
		events   []coord.Event
		attempts []coord.Attempt
		state    string
	}
	read := func() all {
		reg, _, err := f.c.Load(ctx)
		if err != nil {
			f.t.Fatal(err)
		}
		events, err := f.c.Events(ctx, id)
		if err != nil {
			f.t.Fatal(err)
		}
		data, err := os.ReadFile(stateFile)
		if err != nil {
			f.t.Fatal(err)
		}
		return all{reg, events, f.attempts(), string(data)}
	}
	before := read()
	if f.status(id) != registry.Quarantined {
		f.t.Fatalf("transaction %s is %s, and the test is about one that is QUARANTINED", id, f.status(id))
	}
	retry := f.options(head)
	retry.TxID, retry.Engine = id, bin
	rep, err := Apply(ctx, retry)
	if err != nil || rep.Command != "apply" || rep.Result != report.Blocked || rep.ExitCode() != 3 || len(rep.Findings) != 1 ||
		rep.Transaction == nil || rep.Transaction.ID != id || rep.Transaction.Status != "QUARANTINED" {
		f.t.Fatalf("a retry of transaction %s before recover: %+v %+v, %v", id, rep, rep.Findings, err)
	}
	fd := rep.Findings[0]
	if fd.Code != "IN_DOUBT" || !fd.Blocking ||
		!reflect.DeepEqual(fd.NextActions, []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", id}}}) ||
		!reflect.DeepEqual(fd.ConflictsWith, []report.TxRef{{Tx: id, Status: "QUARANTINED", PRRef: retry.PRRef}}) ||
		!strings.Contains(fd.Message, "Transaction "+id+" is QUARANTINED") || !strings.Contains(fd.Message, "Nothing was planned or applied.") ||
		!strings.Contains(fd.Message, `"tfbraid recover `+id+`"`) {
		f.t.Errorf("a retry of transaction %s before recover: %+v", id, fd)
	}
	if commands, err := os.ReadFile(ran); err == nil || !errors.Is(err, os.ErrNotExist) {
		f.t.Errorf("a retry of transaction %s before recover ran the engine: %q, %v", id, commands, err)
	}
	after := read()
	if !reflect.DeepEqual(after.reg, before.reg) {
		f.t.Errorf("a retry of transaction %s before recover changed the registry: %+v, was %+v", id, after.reg, before.reg)
	}
	if !reflect.DeepEqual(after.events, before.events) || !reflect.DeepEqual(after.attempts, before.attempts) {
		f.t.Errorf("a retry of transaction %s before recover wrote to the log: journal %s, runs %+v, were %+v",
			id, eventsOf(after.events[min(len(before.events), len(after.events)):], ""), after.attempts, before.attempts)
	}
	if after.state != before.state || f.status(id) != registry.Quarantined {
		f.t.Errorf("after a retry of transaction %s before recover the state has changed (%t), and the transaction is %s",
			id, after.state != before.state, f.status(id))
	}
}

// The engine is killed while it creates, and the process of the apply lives.
// What the engine finished is in the state, the creation is recorded as in
// doubt, and the transaction is left to recover at once: no lease has to run
// out. Recover then does what it does after the death of a process, and the
// retry after it creates nothing twice.
func TestApplyWhoseEngineWasKilledIsLeftToRecover(t *testing.T) {
	engineBinary(t)
	const address = "terraform_data.slow"
	for _, tt := range []struct {
		name string
		// policed: the type has a natural key and an import ID, so recover
		// looks for the object; gone: the provider then says that there is
		// none.
		policed, gone bool
	}{
		{name: "a type without a natural key: a person looks"},
		{name: "recover finds the object by its natural key", policed: true},
		{name: "recover learns from the provider that there is no object", policed: true, gone: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newApplyFixture(t)
			if tt.policed {
				f.commit(map[string]string{policyFile: lookupPolicy("{input}")})
			}
			dir := t.TempDir()
			gate, begun, armed := filepath.Join(dir, "gate"), filepath.Join(dir, "begun"), filepath.Join(dir, "armed")
			// The engine updates d and creates ok, and then begins slow.
			f.branch("pr", map[string]string{
				"d.tf":    `resource "terraform_data" "d" { input = "d1" }`,
				"new.tf":  "resource \"terraform_data\" \"ok\" {\n  input      = \"ok1\"\n  depends_on = [terraform_data.d]\n}\n",
				"slow.tf": slowAfter(begun, gate, "  depends_on = [terraform_data.ok]\n"),
			})
			f.killingTheEngine(armed, begun)
			if err := os.WriteFile(armed, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			rep := f.apply(f.options("pr"))
			if err := os.WriteFile(gate, nil, 0o600); err != nil { // what the engine had started ends
				t.Fatal(err)
			}
			os.Remove(armed)
			id := rep.Transaction.ID
			events, err := f.c.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			// The engine has ended, and every event that it reported is in
			// the journal: ok was created, and slow has a start and no end.
			first, _ := createdIn(events, "terraform_data.ok")
			created, started := createdIn(events, address)
			if _, complete := lastAttempt(events); !complete || first == "" || !started || created != "" {
				t.Fatalf("the journal, complete %t: %s", complete, eventsOf(events, ""))
			}
			// An engine that is killed leaves its state as it last wrote it,
			// which can be from before ok. If the state does not have ok, the
			// report names it as well, and nothing was written there: the log
			// has its ID, and recover imports it.
			want, recorded := []string{address}, "applied"
			if f.attribute("ok", "id") != first {
				// What the report names is recorded as in doubt, not as
				// applied: the state does not have it.
				want, recorded = []string{"terraform_data.ok", address}, "in_doubt"
			}
			f.leftToRecoverBy(rep, want...)
			w := f.recorded(id)
			if f.attribute("slow", "id") != "" || f.attribute("ok", "id") != "" && f.attribute("ok", "id") != first ||
				w["ok"].Outcome != recorded || w["ok"].AfterDigest != f.digest("ok") || w["slow"].Outcome != "in_doubt" || w["slow"].AfterDigest != "" {
				t.Fatalf("after the apply: ok has ID %q, was created as %q, slow has ID %q, recorded %+v", f.attribute("ok", "id"), first, f.attribute("slow", "id"), w)
			}
			t.Logf("the apply: %s %v; the journal: %s; the state has ID %q for ok", rep.Findings[0].Message, rep.Findings[0].Addresses, eventsOf(events, ""), f.attribute("ok", "id"))

			// Nothing is applied meanwhile: not the pull request again, and
			// not the transaction.
			if again := f.apply(f.options("pr")); again.Result != report.Blocked {
				t.Errorf("an apply beside the transaction: %+v", again)
			}
			f.notContinuedBeforeRecover("pr", id)

			// Recover, now: the process that held the transaction has ended
			// it, and no lease has to run out.
			answers := map[string]string{}
			if tt.gone {
				answers[address] = f.noObject(address)
			}
			commands := f.answering(answers)
			var log strings.Builder
			recovered, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Log: &log})
			if err != nil {
				t.Fatalf("recover: %v\n%s", err, log.String())
			}
			imports, _ := readsOnly(t, commands())
			why, doubt := doubtAbout(recovered, address)
			w = f.recorded(id)
			t.Logf("recover: in doubt: %t (%s); transaction %s; recorded as %s; imports %v", doubt, why, f.status(id), w["slow"].Outcome, imports)
			switch {
			case !tt.policed:
				// As after the death of a process: what the log has the ID of
				// is in the state, and a person looks for the rest.
				if !doubt || why != "its creation began and no end is recorded" || f.status(id) != registry.Quarantined || w["slow"].Outcome != "in_doubt" ||
					f.attribute("ok", "id") != first || imports[address] != "" ||
					!reflect.DeepEqual(recovered.Findings[0].NextActions, []report.Action{{Action: "ask_human", Command: []string{"tfbraid", "recover", "-release", id}}}) {
					t.Fatalf("recover: %+v %+v\n%s", recovered, recovered.Findings, log.String())
				}
				f.byHand("pr", address, "slow1")
				if again, log := f.recoverLogged(id); f.status(id) != registry.Partial {
					t.Fatalf("recover after the import: %+v\n%s", again.Findings, log)
				}
			case tt.gone:
				if doubt || f.status(id) != registry.Partial || w["slow"].Outcome != "not_started" || imports[address] != "slow1" || f.attribute("slow", "id") != "" {
					t.Fatalf("recover: %+v %+v\n%s", recovered, recovered.Findings, log.String())
				}
			default:
				if doubt || f.status(id) != registry.Partial || w["slow"].Outcome != "applied" || imports[address] != "slow1" || f.attribute("slow", "id") != "slow1" {
					t.Fatalf("recover: %+v %+v\n%s", recovered, recovered.Findings, log.String())
				}
			}

			// The retry finishes the transaction. It creates the object only
			// where the provider said that there is none, and then once.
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
			second, started := createdIn(after[len(before):], address)
			if got := f.attribute("slow", "id"); tt.gone != started || tt.gone && (second == "" || got != second) || !tt.gone && got != "slow1" {
				t.Errorf("the retry: its journal has %s for the address, and the state has ID %q", eventsOf(after[len(before):], address), got)
			}
			// What the engine had created before it was killed is not
			// created again, and what it had updated is as the change says.
			if _, again := createdIn(after[len(before):], "terraform_data.ok"); again || f.attribute("ok", "id") == "" || !strings.Contains(f.state(), "d=d1") {
				t.Errorf("the retry: its journal has %s for ok, the state has ID %q for it, and %s", eventsOf(after[len(before):], "terraform_data.ok"), f.attribute("ok", "id"), f.state())
			}
			f.run(f.repo, "git", "merge", "-q", "--no-edit", "pr")
			f.land(LandOptions{PRRef: "o/r#pr"})
			f.run(f.root, f.bin, "plan", "-detailed-exitcode")
			if st, err := Status(ctx, f.c, false, time.Now()); err != nil || len(st.Transactions) != 0 {
				t.Errorf("something is still held: %+v, %v", st.Transactions, err)
			}
		})
	}
}

// holdingTheOutput puts a program in front of the engine of f. While the file
// armed exists, an apply starts something that outlives it and keeps its
// output open, as a provider can.
func (f *applyFixture) holdingTheOutput(armed string) {
	f.t.Helper()
	real := f.bin
	script := "#!/bin/sh\nif [ -e '" + armed + "' ] && [ \"$1\" = apply ]; then\n  case \" $* \" in\n  *' -refresh-only '*) ;;\n  *) sleep 6 & ;;\n  esac\nfi\nexec '" + real + "' \"$@\"\n"
	f.bin = filepath.Join(f.t.TempDir(), "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
}

// The output of the engine is not read to its end: something that the engine
// had started holds it. Every change that was read has an end, and the state
// of the engine is committed. But whether that was all is not known, so the
// apply does not call the transaction done or PARTIAL: recover goes through
// it, finds everything in the state, and ends it.
func TestApplyWhoseOutputWasCutIsLeftToRecover(t *testing.T) {
	f := newApplyFixture(t)
	f.change()
	wait := engine.ApplyStopTime
	engine.ApplyStopTime = time.Second
	t.Cleanup(func() { engine.ApplyStopTime = wait })
	armed := filepath.Join(t.TempDir(), "armed")
	f.holdingTheOutput(armed)
	if err := os.WriteFile(armed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rep := f.apply(f.options("pr"))
	os.Remove(armed)
	f.leftToRecoverBy(rep)
	id := rep.Transaction.ID
	if !strings.Contains(rep.Findings[0].Message, "was not read to its end") {
		t.Errorf("the report: %s", rep.Findings[0].Message)
	}
	events, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	// The journal does not say that it is complete, and the log has what the
	// apply saw.
	created, _ := createdIn(events, "terraform_data.ok")
	if _, complete := lastAttempt(events); complete || created == "" || f.attribute("ok", "id") != created {
		t.Fatalf("the journal, complete %t: %s; the state has ID %q", complete, eventsOf(events, ""), f.attribute("ok", "id"))
	}
	for name, w := range f.recorded(id) {
		if w.Outcome != "applied" || w.AfterDigest != f.digest(name) {
			t.Errorf("%s: recorded %+v, the state has %q", name, w, f.digest(name))
		}
	}
	if again := f.apply(f.options("pr")); again.Result != report.Blocked {
		t.Errorf("an apply beside the transaction: %+v", again)
	}
	// Recover, at once: everything is in the state, and nothing is left.
	commands := f.answering(nil)
	var log strings.Builder
	recovered, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Log: &log})
	if imports, _ := readsOnly(t, commands()); err != nil || recovered.Result != report.OK || recovered.Transaction.Status != "COMMITTED" || len(imports) != 0 {
		t.Fatalf("recover: %+v %+v, %v; imports %v\n%s", recovered, recovered.Findings, err, imports, log.String())
	}
	f.check("pr", created)
}

// An engine that ends with an error by itself has ended what it began: a
// creation that the provider failed has an end, and so has a destroy that
// failed. The state of the engine has what they left. That stays PARTIAL, with
// the retry as the next action.
func TestApplyWhoseProviderFailedStaysPartial(t *testing.T) {
	engineBinary(t)
	partial := func(t *testing.T, f *applyFixture, rep report.Report, failed string) {
		t.Helper()
		id := rep.Transaction.ID
		fd := finding(rep, "PARTIAL_APPLY")
		if rep.Result != report.NeedsAttention || rep.Transaction.Status != "PARTIAL" || f.status(id) != registry.Partial || len(rep.Findings) != 1 ||
			!slices.Contains(fd.Addresses, failed) || !reflect.DeepEqual(fd.NextActions, []report.Action{{Action: "retry", Command: []string{"tfbraid", "apply", "-tx", id}}}) {
			t.Fatalf("the transaction is %s; the report: %+v %+v", f.status(id), rep, rep.Findings)
		}
		for name, w := range f.recorded(id) {
			if w.Outcome == "in_doubt" || w.Outcome == "" {
				t.Errorf("%s: recorded %+v", name, w)
			}
		}
		events, err := f.c.Events(ctx, id)
		if _, complete := lastAttempt(events); err != nil || !complete || settledMarks(t, f.c, id) != 0 {
			t.Errorf("the journal, complete %t: %s, %v", complete, eventsOf(events, ""), err)
		}
	}
	t.Run("a creation that failed", func(t *testing.T) {
		f := newApplyFixture(t)
		f.branch("bad", map[string]string{"bad.tf": strings.Replace(failing, "%d", "3", 1)})
		rep := f.apply(f.options("bad"))
		partial(t, f, rep, "terraform_data.bad")
		if w := f.recorded(rep.Transaction.ID)["bad"]; w.Outcome != "failed" || !f.marked("bad") {
			t.Errorf("bad: recorded %+v, marked %t", w, f.marked("bad"))
		}
		// The retry is what the report says, and it goes on.
		f.run(f.repo, "git", "checkout", "-q", "bad")
		f.commit(map[string]string{"bad.tf": strings.Replace(failing, "%d", "0", 1)})
		f.run(f.repo, "git", "checkout", "-q", "main")
		if again := f.apply(f.options("bad")); again.Result != report.OK || again.Transaction.ID != rep.Transaction.ID || again.Transaction.Status != "COMMITTED" {
			t.Fatalf("the retry: %+v %+v", again, again.Findings)
		}
	})
	t.Run("a destroy that failed", func(t *testing.T) {
		f := newApplyFixture(t)
		ready := filepath.Join(t.TempDir(), "ready")
		id, _ := f.partlyApplied(ready)
		if w := f.recorded(id); w["ok"].Outcome != "applied" || f.status(id) != registry.Partial {
			t.Errorf("recorded %+v, transaction %s", w, f.status(id))
		}
		if err := os.WriteFile(ready, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if again := f.apply(f.options("pr")); again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
			t.Fatalf("the retry: %+v %+v", again, again.Findings)
		}
	})
	t.Run("the report of a failed creation", func(t *testing.T) {
		f := newApplyFixture(t)
		f.branch("bad", map[string]string{"bad.tf": strings.Replace(failing, "%d", "3", 1)})
		partial(t, f, f.apply(f.options("bad")), "terraform_data.bad")
	})
}

// The same for a rollback, shown with an output that is cut: the rollback is
// left to recover, which finds everything in the state and ends it. A
// rollback whose engine is killed in a creation takes the same way; no test
// shows it, because a creation that waits needs a provisioner, and a write
// with a provisioner is not rolled back.
func TestRollbackWhoseOutputWasCutIsLeftToRecover(t *testing.T) {
	f := newApplyFixture(t)
	x := f.appliedAndLanded("d")
	wait := engine.ApplyStopTime
	engine.ApplyStopTime = time.Second
	t.Cleanup(func() { engine.ApplyStopTime = wait })
	armed := filepath.Join(t.TempDir(), "armed")
	f.holdingTheOutput(armed)
	if err := os.WriteFile(armed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rep := f.rollback(f.rollbackOptions(x))
	os.Remove(armed)
	f.leftToRecoverBy(rep)
	id := rep.Transaction.ID
	if !strings.Contains(rep.Findings[0].Message, "The output of the engine of the rollback was not read to its end") || rep.Rollback.Compared ||
		!strings.Contains(f.state(), "d=d0") || f.recorded(id)["d"].Outcome != "applied" {
		t.Fatalf("after the rollback: %+v %+v; state %s; recorded %+v", rep.Rollback, rep.Findings, f.state(), f.recorded(id))
	}
	var log strings.Builder
	recovered, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Log: &log})
	if err != nil || recovered.Result != report.OK || recovered.Transaction.Status != "COMMITTED" || !strings.Contains(f.state(), "d=d0") {
		t.Fatalf("recover: %+v %+v, %v; state %s\n%s", recovered, recovered.Findings, err, f.state(), log.String())
	}
}

// losingFromItsState puts a program in front of the engine of f. While the
// file armed exists, an apply runs to its end, and then the state that it
// leaves has no object at the address: the file of an engine that wrote its
// state before it created that object, and not after. A killed engine leaves
// such a file, with some engines; this makes one with all of them, and with
// nothing else that an engine which is killed leaves.
func (f *applyFixture) losingFromItsState(armed, address string) {
	f.t.Helper()
	real := f.bin
	script := "#!/bin/sh\nif [ -e '" + armed + "' ] && [ \"$1\" = apply ]; then\n  case \" $* \" in\n  *' -refresh-only '*) ;;\n  *)\n" +
		"    '" + real + "' \"$@\"\n    status=$?\n    '" + real + "' state rm '" + address + "' >/dev/null 2>&1\n    exit $status ;;\n  esac\nfi\nexec '" + real + "' \"$@\"\n"
	f.bin = filepath.Join(f.t.TempDir(), "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
}

// The engine reported a creation as ended, failed at something else, and the
// state that it left does not have the object: it was killed before it wrote
// its state again. Nothing began that has no end, so this alone leaves the
// apply to recover. The apply names the resource as in doubt, commits nothing
// there, and records it so: "applied" would be read as settled where the
// journal lacks the events, and the retry would create the object again.
//
// With the events in the journal, recover imports the object by its ID. If
// the coordinator took none of them, recover has nothing to import by and
// leaves it to a person, as after the death of the process in the same place.
func TestApplyLeavesToRecoverWhatTheStateOfItsEngineLacks(t *testing.T) {
	engineBinary(t)
	const address = "terraform_data.ok"
	for _, lost := range []bool{false, true} {
		name := "the journal has the events of the creation"
		if lost {
			name = "the coordinator took no event of the creation"
		}
		t.Run(name, func(t *testing.T) {
			f := newApplyFixture(t)
			dir := t.TempDir()
			ready, armed := filepath.Join(dir, "ready"), filepath.Join(dir, "armed")
			// The engine creates ok, and fails to destroy e.
			f.branch("pr", map[string]string{
				"new.tf": `resource "terraform_data" "ok" { input = "ok1" }` + "\n",
				"e.tf":   "resource \"terraform_data\" \"e\" {\n  count      = 0\n  input      = \"e0\"\n  depends_on = [terraform_data.ok]\n" + failingDestroy(ready) + "}\n",
				"out.tf": `output "both" { value = terraform_data.d.output }` + "\n",
			})
			f.losingFromItsState(armed, address)
			if err := os.WriteFile(armed, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			opt := f.options("pr")
			slow := &gapped{Coordinator: f.c, address: address}
			if lost {
				opt.Coordinator = slow
			}
			rep := f.apply(opt)
			os.Remove(armed)
			f.leftToRecoverBy(rep, address)
			id := rep.Transaction.ID
			events, err := f.c.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			first, _ := createdIn(events, address)
			if lost {
				first, _ = createdIn(slow.lost, address)
			}
			// What the report names as in doubt is recorded as in doubt, and
			// the state has nothing there, which is what it had.
			w := f.recorded(id)["ok"]
			if _, complete := lastAttempt(events); first == "" || complete == lost || w.Outcome != "in_doubt" || w.AfterDigest != "" || f.attribute("ok", "id") != "" {
				t.Fatalf("after the apply: the journal, complete %t: %s; recorded %+v; the state has ID %q", complete, eventsOf(events, ""), w, f.attribute("ok", "id"))
			}
			t.Logf("the apply: %v; the journal: %s; recorded %+v", rep.Findings[0].Addresses, eventsOf(events, address), w)

			commands := f.answering(nil)
			var log strings.Builder
			recovered, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Log: &log})
			if err != nil {
				t.Fatalf("recover: %v\n%s", err, log.String())
			}
			imports, _ := readsOnly(t, commands())
			why, doubt := doubtAbout(recovered, address)
			t.Logf("recover: in doubt: %t (%s); transaction %s; recorded as %s; imports %v", doubt, why, f.status(id), f.recorded(id)["ok"].Outcome, imports)
			if lost {
				if !doubt || why != unseenUnknown || f.status(id) != registry.Quarantined || f.recorded(id)["ok"].Outcome != "in_doubt" || len(imports) != 0 {
					t.Fatalf("recover does not doubt what the apply reported as in doubt: %+v %+v\n%s", recovered, recovered.Findings, log.String())
				}
				// A person finds the object and imports it.
				f.byHand("pr", address, first)
				if again, log := f.recoverLogged(id); f.status(id) != registry.Partial {
					t.Fatalf("recover after the import: %+v\n%s", again.Findings, log)
				}
			} else if doubt || f.status(id) != registry.Partial || imports[address] != first || f.recorded(id)["ok"].Outcome != "applied" {
				t.Fatalf("recover: %+v %+v\n%s", recovered, recovered.Findings, log.String())
			}
			if f.attribute("ok", "id") != first {
				t.Fatalf("the state has ID %q for the object that was created as %q", f.attribute("ok", "id"), first)
			}

			// The retry does not create it a second time.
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
			if _, started := createdIn(after[len(before):], address); started || f.attribute("ok", "id") != first {
				t.Errorf("the retry created the object again: its journal has %s, the state has ID %q, the first was %q",
					eventsOf(after[len(before):], address), f.attribute("ok", "id"), first)
			}
		})
	}
}

// The engine is killed in the creation of a replacement, in both orders. Its
// state does not say what that creation left, and what it has at the address
// is not written to the shared state: with the old object destroyed first,
// the file has nothing there, and with the new one created first it can have
// the old object set aside. Either is another content than before with no new
// object in it, which recover would take for the new object. The state keeps
// the object from before, the record says that it does, and recover finds the
// replacement as after the death of a process: in doubt until another object
// is in the state.
func TestApplyWhoseEngineWasKilledInAReplacementCommitsNothingThere(t *testing.T) {
	engineBinary(t)
	for _, order := range []string{destroyFirst, createFirst} {
		t.Run(order, func(t *testing.T) {
			f := newApplyFixture(t)
			dir := t.TempDir()
			gate, begun, armed := filepath.Join(dir, "gate"), filepath.Join(dir, "begun"), filepath.Join(dir, "armed")
			lifecycle := ""
			if order == createFirst {
				lifecycle = "  lifecycle {\n    create_before_destroy = true\n  }\n"
			}
			f.branch("pr", map[string]string{"l.tf": "locals { l = \"v0\" }\nresource \"terraform_data\" \"g\" {\n  input            = local.l\n  triggers_replace = \"again\"\n" + lifecycle +
				"  provisioner \"local-exec\" {\n    command = \"touch '" + begun + "'; while [ ! -e '" + gate + "' ]; do sleep 0.1; done\"\n  }\n}\n"})
			old, before := f.attribute(replacedName, "id"), f.digest(replacedName)
			// With the destroy first, the engine had destroyed the object and
			// its file says so, whichever engine it is.
			forget := ""
			if order == destroyFirst {
				forget = replacedAddress
			}
			f.killingTheEngineWhoseStateLacks(armed, begun, forget)
			if err := os.WriteFile(armed, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			rep := f.apply(f.options("pr"))
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			os.Remove(armed)
			f.leftToRecoverBy(rep, replacedAddress)
			id := rep.Transaction.ID
			w := f.recorded(id)[replacedName]
			if f.attribute(replacedName, "id") != old || f.digest(replacedName) != before || before == "" ||
				w.Action != "replace" || w.Outcome != "in_doubt" || w.BeforeDigest != before || w.AfterDigest != before {
				t.Fatalf("after the apply: the state has ID %q and digest %q, had %q and %q; recorded %+v", f.attribute(replacedName, "id"), f.digest(replacedName), old, before, w)
			}

			recovered, log := f.recoverLogged(id)
			why, doubt := doubtAbout(recovered, replacedAddress)
			t.Logf("recover: in doubt: %t (%s); transaction %s", doubt, why, f.status(id))
			if !doubt || why != "its creation began and no end is recorded"+stillOld || !strings.Contains(recovered.Findings[0].Message, settleAdvice) ||
				f.status(id) != registry.Quarantined || f.attribute(replacedName, "id") != old || f.digest(replacedName) != before {
				t.Fatalf("recover: %+v %+v; the state has ID %q, had %q\n%s", recovered, recovered.Findings, f.attribute(replacedName, "id"), old, log)
			}
			// A person finds the new object and puts it in the place of the
			// old one.
			f.byHand("pr", replacedAddress, "g-by-hand")
			if again, log := f.recoverLogged(id); f.status(id) != registry.Partial {
				t.Fatalf("recover after the import: %+v\n%s", again.Findings, log)
			}
			again := f.apply(f.options("pr"))
			if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
				t.Fatalf("the retry: %+v %+v", again, again.Findings)
			}
		})
	}
}

// asAnOlderApplyLeftIt makes a transaction PARTIAL that an apply left to
// recover because its engine had not ended a creation: tfbraid up to v0.2.5
// ended such an apply PARTIAL itself, with the same journal and the same
// record.
func (f *applyFixture) asAnOlderApplyLeftIt(id string) {
	f.t.Helper()
	if _, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
		tx, _ := reg.Find(id)
		return registry.Advance(reg, id, tx.Epoch, registry.Partial, time.Now(), registry.DefaultOptions())
	}); err != nil {
		f.t.Fatal(err)
	}
}

// A creation that failed in an engine that did not end by itself is in doubt
// like one without an end, whatever else shows that the engine was stopped.
// Here no creation is open: a retry replaces the marked object that its first
// attempt left, its creation fails again, after it made a second object, and
// the engine is killed while only a delete of another resource is under way.
// The state file that it leaves is the one from before the apply, with the
// first marked object in it.
//
// Recorded as failed with the digest of that file, the creation would be
// settled for recover by the marked object of the first attempt (ownMark):
// the second object would be in no state and no report, and the next retry
// would make a third.
func TestApplyWhoseEngineWasKilledAfterACreationFailed(t *testing.T) {
	engineBinary(t)
	f := newApplyFixture(t)
	dir := t.TempDir()
	gate, begun, armed, fail1, marker := filepath.Join(dir, "gate"), filepath.Join(dir, "begun"), filepath.Join(dir, "armed"), filepath.Join(dir, "fail1"), filepath.Join(dir, "marker")
	gone := func(count string) string {
		return "resource \"terraform_data\" \"gone\" {\n  count = " + count + "\n  input = \"g\"\n  provisioner \"local-exec\" {\n    when    = destroy\n" +
			"    command = \"if [ -e '" + fail1 + "' ]; then exit 1; fi; if [ -e '" + armed + "' ]; then touch '" + begun + "'; while [ ! -e '" + gate + "' ]; do sleep 0.1; done; fi\"\n  }\n}\n"
	}
	f.branch("before", map[string]string{"gone.tf": gone("1")})
	f.appliedAndLanded("before")
	f.branch("pr", map[string]string{"gone.tf": gone("0"),
		"t.tf": "resource \"terraform_data\" \"t\" {\n  input = \"t1\"\n  provisioner \"local-exec\" {\n    command = \"echo made >> '" + marker + "'; exit 1\"\n  }\n}\n"})
	// The first attempt: the creation of t fails and leaves a marked object,
	// and the delete of gone fails.
	if err := os.WriteFile(fail1, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	first := f.apply(f.options("pr"))
	if first.Transaction == nil || first.Transaction.Status != "PARTIAL" || !f.marked("t") {
		t.Fatalf("the first attempt: %+v %+v", first, first.Findings)
	}
	os.Remove(fail1)
	id, old, found := first.Transaction.ID, f.attribute("t", "id"), f.digest("t")

	// The retry. Its engine is killed when the creation of t has failed and
	// the delete of gone is under way, and its state file is then the one
	// from before the apply: it had not written it since.
	real := f.bin
	script := "#!/bin/sh\nif [ -e '" + armed + "' ] && [ \"$1\" = apply ]; then\n  case \" $* \" in\n  *' -refresh-only '*) ;;\n  *)\n" +
		"    cp terraform.tfstate '" + dir + "/saved'\n" +
		"    '" + real + "' \"$@\" &\n    pid=$!\n" +
		"    while { [ ! -e '" + begun + "' ] || [ \"$(grep -c made '" + marker + "')\" -lt 2 ]; } && kill -0 $pid 2>/dev/null; do sleep 0.05; done\n    sleep 1\n" +
		"    kill -9 $pid 2>/dev/null\n    wait $pid 2>/dev/null\n    cp '" + dir + "/saved' terraform.tfstate\n    exit 1 ;;\n  esac\nfi\nexec '" + real + "' \"$@\"\n"
	f.bin = filepath.Join(t.TempDir(), "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(armed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	opt, said := f.options("pr"), strings.Builder{}
	opt.Log = &said
	rep := f.apply(opt)
	if err := os.WriteFile(gate, nil, 0o600); err != nil { // what the engine had started ends
		t.Fatal(err)
	}
	os.Remove(armed)
	f.bin = real
	events, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	own, _ := lastAttempt(events)
	if made, _ := os.ReadFile(marker); strings.Count(string(made), "made") != 2 || !strings.Contains(eventsOf(own, "terraform_data.t"), "apply_errored create") ||
		strings.Contains(eventsOf(own, "terraform_data.gone[0]"), "apply_complete") {
		t.Fatalf("the retry did not get to where the test needs it: the provisioner of t ran %q; its journal: %s", made, eventsOf(own, ""))
	}
	// The report names the creation that failed beside the delete without an
	// end, and the record says of it what it says of every address that is
	// left out of the commit: in doubt, and the state has what it had.
	f.leftToRecoverBy(rep, "terraform_data.gone[0]", "terraform_data.t")
	// The log of the run says what showed that the engine was stopped, and
	// where nothing was committed because of it.
	for _, want := range []string{
		"the engine did not end by itself: it reported no end of what it began at terraform_data.gone[0]; it failed and printed no error of its own",
		"nothing is committed at terraform_data.t: the state of the engine does not say what a creation left there",
	} {
		if !strings.Contains(said.String(), want) {
			t.Errorf("the log does not say %q:\n%s", want, said.String())
		}
	}
	if w := f.recorded(id)["t"]; w.Action != "replace" || w.Outcome != "in_doubt" || w.AfterDigest != found || f.attribute("t", "id") != old || !f.marked("t") {
		t.Errorf("recorded %+v; the state has ID %q for t, marked %t, and had %q with the digest %q", w, f.attribute("t", "id"), f.marked("t"), old, found)
	}
	// Recover does not take the marked object that the retry found, and
	// destroyed, for what the creation of the retry left.
	rec, log := f.recoverLogged(id)
	why, doubt := doubtAbout(rec, "terraform_data.t")
	if !doubt || !strings.HasPrefix(why, "its creation was reported as failed, and the state does not have what it left") || f.status(id) != registry.Quarantined {
		t.Fatalf("recover: in doubt: %t (%s), transaction %s\n%+v\n%s", doubt, why, f.status(id), rec.Findings, log)
	}
}

// The same with nothing under way: every change that the engine began has an
// end, the creation among them, which failed, and then the engine is stopped
// before it writes its state and before it says why it failed. Nothing has a
// start without an end, and behind a wrapper no signal shows either. What
// shows it is that an engine which fails by itself says why at its end, and
// this one said nothing.
//
// The stand-in lets the engine run to its end, takes the errors of the
// engine out of what it printed, and puts the state file back as it was
// before the apply.
func TestApplyWhoseEngineWasStoppedWithNothingUnderWay(t *testing.T) {
	engineBinary(t)
	f := newApplyFixture(t)
	dir := t.TempDir()
	armed, marker := filepath.Join(dir, "armed"), filepath.Join(dir, "marker")
	f.branch("pr", map[string]string{
		"t.tf": "resource \"terraform_data\" \"t\" {\n  input = \"t1\"\n  provisioner \"local-exec\" {\n    command = \"echo made >> '" + marker + "'; exit 1\"\n  }\n}\n"})
	real := f.bin
	script := "#!/bin/sh\nif [ -e '" + armed + "' ] && [ \"$1\" = apply ]; then\n  case \" $* \" in\n  *' -refresh-only '*) ;;\n  *)\n" +
		"    cp terraform.tfstate '" + dir + "/saved'\n" +
		"    '" + real + "' \"$@\" | grep -v '\"type\":\"diagnostic\"'\n" +
		"    cp '" + dir + "/saved' terraform.tfstate\n    exit 1 ;;\n  esac\nfi\nexec '" + real + "' \"$@\"\n"
	f.bin = filepath.Join(t.TempDir(), "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(armed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	before := f.state()
	opt, said := f.options("pr"), strings.Builder{}
	opt.Log = &said
	rep := f.apply(opt)
	os.Remove(armed)
	f.bin = real
	id := rep.Transaction.ID
	events, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	// The journal is complete, and has the start and the error of the
	// creation: nothing in it says that the engine was stopped.
	if _, complete := lastAttempt(events); !complete || eventsOf(events, "terraform_data.t") != "apply_start create, apply_errored create" {
		t.Fatalf("the journal, complete %t: %s", complete, eventsOf(events, ""))
	}
	if made, _ := os.ReadFile(marker); strings.Count(string(made), "made") != 1 {
		t.Fatalf("the provisioner of t ran %q", made)
	}
	f.leftToRecoverBy(rep, "terraform_data.t")
	if want := "the engine did not end by itself: it failed and printed no error of its own"; !strings.Contains(said.String(), want) {
		t.Errorf("the log does not say %q:\n%s", want, said.String())
	}
	if w := f.recorded(id)["t"]; w.Action != "create" || w.Outcome != "in_doubt" || w.AfterDigest != "" || f.digest("t") != "" || f.state() != before {
		t.Errorf("recorded %+v; the state has %s", w, f.state())
	}
	rec, log := f.recoverLogged(id)
	why, doubt := doubtAbout(rec, "terraform_data.t")
	if !doubt || !strings.HasPrefix(why, "its creation was reported as failed, and the state does not have what it left") || f.status(id) != registry.Quarantined {
		t.Fatalf("recover: in doubt: %t (%s), transaction %s\n%+v\n%s", doubt, why, f.status(id), rec.Findings, log)
	}
}
