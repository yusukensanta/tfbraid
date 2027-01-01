//go:build unix

package tx

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/isolate"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// The tests in this file kill a real process at a named point, together with
// the engine it runs, as when a runner is lost. The process is this test
// binary, started again with crashEnv set.
const crashEnv = "TFBRAID_TEST_CRASH"

type crashRun struct {
	Op, Point       string // apply, land, or recover; and where to die
	Dir, Engine, DB string
	Head, PR, TxID  string
	Later           time.Duration // how far ahead the clock of recover is
	Interrupts      bool          // an interrupt ends the apply in order, as in cmd/tfbraid
}

func TestMain(m *testing.M) {
	isolate.Inside()
	if raw, ok := os.LookupEnv("TFBRAID_TEST_ATTACK"); ok {
		attack(raw)
	}
	if dir, ok := os.LookupEnv(pluginEnv); ok {
		servePlugin(dir)
	}
	raw, ok := os.LookupEnv(crashEnv)
	if !ok {
		flag.Parse()
		n, err := processes()
		if err != nil {
			fmt.Fprintln(os.Stderr, "FAIL:", err)
			os.Exit(1)
		}
		if n > 1 {
			// The processes are in groups of their own, which an interrupt
			// from a terminal does not reach.
			interrupted, _ := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
			os.Exit(splitOfRun(n).run(interrupted))
		}
		code := m.Run()
		// No test may have left a finding that blocks without a next
		// action for finish to mend: that is an error of the package,
		// whatever the test asked for.
		if n := leftWithoutActions.Load(); n != 0 {
			fmt.Fprintf(os.Stderr, "FAIL: %d findings that block left the package without a next action, and finish gave them ask_human (or a test did not take back what it counted)\n", n)
			code = max(code, 1)
		}
		os.Exit(code)
	}
	var run crashRun
	if err := json.Unmarshal([]byte(raw), &run); err != nil {
		panic(err)
	}
	c, err := sqlite.Open(ctx, run.DB)
	if err != nil {
		panic(err)
	}
	crashPoint = func(point string) {
		if point == run.Point {
			// The whole group: the engine and its providers die with us.
			syscall.Kill(-syscall.Getpgrp(), syscall.SIGKILL)
			select {}
		}
	}
	ctx := ctx
	if run.Interrupts {
		ctx, _ = signal.NotifyContext(ctx, os.Interrupt)
	}
	plan := PlanOptions{Dir: run.Dir, Base: "main", Head: run.Head, Engine: run.Engine, Coordinator: c, PRRef: run.PR}
	switch run.Op {
	case "apply":
		_, err = Apply(ctx, ApplyOptions{PlanOptions: plan, Actor: registry.Actor{Kind: "agent", Name: "victim"}, AutoApprove: true})
	case "land":
		_, err = Land(ctx, LandOptions{Dir: run.Dir, Engine: run.Engine, Coordinator: c, PRRef: run.PR})
	case "recover":
		_, err = Recover(ctx, RecoverOptions{
			Dir: run.Dir, Engine: run.Engine, Coordinator: c, TxID: run.TxID,
			Actor: registry.Actor{Kind: "human", Name: "first"},
			Now:   func() time.Time { return time.Now().Add(run.Later) },
		})
	}
	fmt.Println("ended without reaching the point:", err)
	os.Exit(0)
}

// killedAt runs an operation in a process of its own and requires that it is
// killed at the point.
func (f *applyFixture) killedAt(run crashRun) {
	f.t.Helper()
	run.Dir, run.Engine, run.DB = f.root, f.bin, f.db
	raw, err := json.Marshal(run)
	if err != nil {
		f.t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), crashEnv+"="+string(raw))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		f.t.Fatalf("%s was not killed at %s: %v\n%s", run.Op, run.Point, err, out)
	}
}

const later = 10 * time.Minute // more than a lease

// byTheJournal stands for what recover must make of a crash at a point where
// the creation of another resource can have got anywhere: PARTIAL if the
// journal has its end, and IN_DOUBT otherwise.
const byTheJournal = "PARTIAL or IN_DOUBT"

// createdIn returns the ID that the end of a creation at address tells, among
// events, and whether its start is among them.
func createdIn(events []coord.Event, address string) (id string, started bool) {
	for _, e := range events {
		if e.Address != address || e.Action != "create" {
			continue
		}
		switch e.Type {
		case "apply_start":
			started = true
		case "apply_complete":
			id = e.IDValue
		}
	}
	return id, started
}

// finish brings a transaction that died to its end, the way a person would
// who follows the reports: recover, then what the report says. It returns what
// the log says about the writes when recover has ended, if it did anything.
func (f *applyFixture) finish(id, head string, wantRecover string) map[string]coord.Write {
	f.t.Helper()
	rep, err := f.recover(id, later)
	got := ""
	switch {
	case err != nil && strings.Contains(err.Error(), "nothing to recover"):
		got = "RELEASED" // the lease ran out before anything was done
	case err != nil:
		f.t.Fatalf("recover: %v", err)
	case rep.Result == report.NeedsAttention && rep.Findings[0].Code == "IN_DOUBT":
		got = "IN_DOUBT"
	default:
		got = rep.Transaction.Status
	}
	if got != wantRecover {
		f.t.Fatalf("after recover: %s, want %s\n%+v %+v", got, wantRecover, rep, rep.Findings)
	}
	var recorded map[string]coord.Write
	if got != "RELEASED" {
		// Recover has said in the log how every write went, and what the
		// state has at its address now.
		recorded = f.recorded(id)
		if len(recorded) != 3 {
			f.t.Errorf("recorded after recover: %+v", recorded)
		}
		for name, w := range recorded {
			doubt := got == "IN_DOUBT" && slices.Contains(rep.Findings[0].Addresses, w.Address)
			if w.Outcome == "" || (w.Outcome == "in_doubt") != doubt || w.AfterDigest != f.digest(name) {
				f.t.Errorf("%s after recover: recorded %+v, the state has %q, in doubt: %t", name, w, f.digest(name), doubt)
			}
		}
	}
	switch got {
	case "IN_DOUBT":
		// The person finds nothing: these resources have no real object.
		if _, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Release: true}); err != nil {
			f.t.Fatal(err)
		}
		// Nobody told tfbraid, so the log still says that it does not know.
		if after := f.recorded(id); !reflect.DeepEqual(after, recorded) {
			f.t.Errorf("the release changed the records:\ngot  %+v\nwant %+v", after, recorded)
		}
		fallthrough
	case "RELEASED", "PARTIAL":
		again := f.apply(f.options(head))
		if again.Result != report.OK || again.Transaction.Status != "COMMITTED" {
			f.t.Fatalf("the second apply: %+v %+v", again, again.Findings)
		}
		if got == "PARTIAL" && again.Transaction.ID != id {
			f.t.Errorf("the retry is another transaction")
		}
	}
	return recorded
}

// check requires the end that every crash must lead to: all of the change is
// in the state, nothing was created twice, and nothing is held.
func (f *applyFixture) check(head, created string) {
	f.t.Helper()
	if got := f.state(); !strings.Contains(got, "d=d1") || !strings.Contains(got, "ok=ok1") {
		f.t.Errorf("an instance is missing from the state: %s", got)
	}
	if f.attribute("f", "id") != "" {
		f.t.Error("the deleted resource is still in the state")
	}
	if created != "" && f.attribute("ok", "id") != created {
		f.t.Errorf("ok was created twice: ID %q, the first was %q", f.attribute("ok", "id"), created)
	}
	f.run(f.repo, "git", "merge", "-q", "--no-edit", head)
	f.land(LandOptions{PRRef: "o/r#" + head})
	f.run(f.root, f.bin, "plan", "-detailed-exitcode")
	if st, err := Status(ctx, f.c, false, time.Now()); err != nil || len(st.Transactions) != 0 {
		f.t.Errorf("something is still held: %+v, %v", st.Transactions, err)
	}
}

// change is a pull request that updates d, creates ok, and deletes f.
func (f *applyFixture) change() {
	f.branch("pr", map[string]string{
		"d.tf": `resource "terraform_data" "d" { input = "d1" }`, "new.tf": `resource "terraform_data" "ok" { input = "ok1" }`, "f.tf": "",
	})
}

func (f *applyFixture) onlyTx() registry.Tx {
	f.t.Helper()
	reg, _, err := f.c.Load(ctx)
	if err != nil || len(reg.Txs) != 1 {
		f.t.Fatalf("registry: %+v, %v", reg.Txs, err)
	}
	return reg.Txs[0]
}

func TestCrashDuringApply(t *testing.T) {
	engineBinary(t)
	all := func(outcome string) map[string]string {
		return map[string]string{"d": outcome, "ok": outcome, "f": outcome}
	}
	tests := []struct {
		point       string
		status      registry.Status // right after the crash
		pushed      bool            // whether the state has the change already
		wantRecover string
		sameObject  bool // whether the created object must be the one of the first attempt
		// How recover must say the writes went. The engine works on several
		// resources at once, so only some are certain.
		outcomes map[string]string
		// found: the policy says how to look for an object of the type, and
		// this is the ID under which recover must find the one of ok.
		found string
	}{
		// Nothing was done, so the lease frees the footprint by itself.
		{"apply:reserved", registry.Reserved, false, "RELEASED", false, nil, ""},
		// The engine was not started yet, and nothing in the log says so: a
		// process that dies while the engine runs can leave the same journal,
		// because the engine does not wait for it (DESIGN.md 13.7). So the
		// creation may have begun. An update and a delete are read again.
		{"apply:applying", registry.Applying, false, "IN_DOUBT", false, map[string]string{"d": "not_started", "ok": "in_doubt", "f": "not_started"}, ""},
		// They began, and reading them again shows that they did not get there.
		// The engine works on several resources at once, so the creation of ok
		// is at any point by then. With its end in the journal, the object is
		// imported. Otherwise it is in doubt, whether its start is in the
		// journal or not: the journal does not say that it is complete.
		{"apply:apply_start:update", registry.Applying, false, byTheJournal, false, map[string]string{"d": "failed"}, ""},
		{"apply:apply_start:delete", registry.Applying, false, byTheJournal, false, map[string]string{"f": "failed"}, ""},
		// Nobody can tell whether the object exists.
		{"apply:apply_start:create", registry.Applying, false, "IN_DOUBT", false, map[string]string{"ok": "in_doubt"}, ""},
		// Unless the policy tells how to look: the type has a natural key and
		// an import ID. terraform_data has no real object, so whatever is
		// looked for is found, and the retry creates nothing.
		{"apply:apply_start:create", registry.Applying, false, "PARTIAL", false, map[string]string{"ok": "applied"}, "ok1"},
		{"apply:apply_complete:create", registry.Applying, false, "PARTIAL", true, map[string]string{"ok": "applied"}, ""},
		// The journal has an end for each of them.
		{"apply:applied", registry.Applying, false, "PARTIAL", true, all("applied"), ""},
		// The state has everything; only the log is behind.
		{"apply:pushed", registry.Applying, true, "COMMITTED", true, all("applied"), ""},
		// And the record of how the writes went, which recover goes on from.
		{"apply:recorded", registry.Applying, true, "COMMITTED", true, all("applied"), ""},
		{"advance:APPLIED", registry.Applied, true, "COMMITTED", true, all("applied"), ""},
		// The log has everything. The footprint stays until the landing.
		{"advance:COMMITTED", registry.Committed, true, "", true, nil, ""},
	}
	for _, tt := range tests {
		name := tt.point
		if tt.found != "" {
			name += ", looked for"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newApplyFixture(t)
			if tt.found != "" {
				f.commit(map[string]string{policyFile: lookupPolicy("{input}")})
			}
			f.change()
			before := f.state()
			f.killedAt(crashRun{Op: "apply", Point: tt.point, Head: "pr", PR: "o/r#pr"})
			tx := f.onlyTx()
			if tx.Status != tt.status {
				t.Fatalf("status after the crash: %s, want %s", tx.Status, tt.status)
			}
			if pushed := f.state() != before; pushed != tt.pushed {
				t.Fatalf("state changed: %t, want %t: %s", pushed, tt.pushed, f.state())
			}
			// What the transaction set out to write, and what was there
			// before, is in the log from the start: after the crash nothing
			// else knows it. How it went is only there if the apply got that
			// far.
			recorded, wantOutcome := f.recorded(tx.ID), ""
			if strings.HasPrefix(tt.point, "advance:") || tt.point == "apply:recorded" {
				wantOutcome = "applied"
			}
			for name, action := range map[string]string{"d": "update", "ok": "create", "f": "delete"} {
				w := recorded[name]
				if w.Action != action || (w.BeforeDigest == "") != (name == "ok") || w.Outcome != wantOutcome {
					t.Errorf("%s: recorded %+v, want outcome %q", name, w, wantOutcome)
				}
				if wantOutcome != "" && (w.AfterDigest != f.digest(name) || w.AfterDigest == w.BeforeDigest) {
					t.Errorf("%s: recorded %+v, the state has %q", name, w, f.digest(name))
				}
			}
			created := tt.found
			if tt.sameObject {
				created = createdID(t, f.c, tx.ID, "terraform_data.ok")
			}
			if tt.wantRecover == byTheJournal {
				events, err := f.c.Events(ctx, tx.ID)
				if err != nil {
					t.Fatal(err)
				}
				if _, complete := lastAttempt(events); complete {
					t.Fatalf("the journal of a process that died during the apply says that it is complete: %+v", events)
				}
				tt.outcomes = maps.Clone(tt.outcomes)
				if id, _ := createdIn(events, "terraform_data.ok"); id != "" {
					tt.wantRecover, tt.outcomes["ok"], created = "PARTIAL", "applied", id
				} else {
					tt.wantRecover, tt.outcomes["ok"] = "IN_DOUBT", "in_doubt"
				}
			}
			// While it is not recovered, the footprint is held, unless nothing
			// had been done.
			if tt.status != registry.Reserved && tt.status != registry.Committed {
				if rep := f.apply(f.options("pr")); rep.Result != report.Blocked {
					t.Errorf("a second apply was not blocked: %+v", rep)
				}
			}
			if tt.wantRecover != "" {
				after := f.finish(tx.ID, "pr", tt.wantRecover)
				for name, want := range tt.outcomes {
					w := after[name]
					// What was there before the transaction stays on record.
					if w.Outcome != want || w.BeforeDigest != recorded[name].BeforeDigest || w.Action != recorded[name].Action {
						t.Errorf("%s after recover: recorded %+v, want outcome %q and the rest of %+v", name, w, want, recorded[name])
					}
					if tt.pushed && w.AfterDigest == w.BeforeDigest {
						t.Errorf("%s after recover: recorded %+v, and the state has the change", name, w)
					}
				}
			}
			f.check("pr", created)
		})
	}
}

func TestCrashAfterAFailedApply(t *testing.T) {
	// The apply fails part way, what happened is pushed, and then the process
	// dies before the log says PARTIAL.
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" }`, "f.tf": "", "new.tf": strings.Replace(failing, "%d", "3", 1)})
	f.killedAt(crashRun{Op: "apply", Point: "apply:pushed", Head: "pr", PR: "o/r#pr"})
	tx := f.onlyTx()
	created := createdID(t, f.c, tx.ID, "terraform_data.ok")
	if got := f.state(); tx.Status != registry.Applying || !strings.Contains(got, "bad=ok1tainted") {
		t.Fatalf("status %s, state %s", tx.Status, got)
	}
	// The failed object is in the state, so it is not in doubt.
	rep, err := f.recover(tx.ID, later)
	if err != nil || rep.Transaction.Status != "PARTIAL" || rep.Findings[0].Code != "PARTIAL_APPLY" {
		t.Fatalf("%+v %+v, %v", rep, rep.Findings, err)
	}
	// The log says what the dead process could not say any more: what went
	// through, what failed, and what the state has there now.
	for name, want := range map[string]string{"d": "applied", "f": "applied", "ok": "applied", "bad": "failed"} {
		if w := f.recorded(tx.ID)[name]; w.Outcome != want || w.AfterDigest != f.digest(name) || w.AfterDigest == w.BeforeDigest {
			t.Errorf("%s after recover: recorded %+v, want outcome %q, the state has %q", name, w, want, f.digest(name))
		}
	}
	f.run(f.repo, "git", "checkout", "-q", "pr")
	f.commit(map[string]string{"new.tf": strings.Replace(failing, "%d", "0", 1)})
	f.run(f.repo, "git", "checkout", "-q", "main")
	if again := f.apply(f.options("pr")); again.Result != report.OK || again.Transaction.ID != tx.ID {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	if got := f.state(); !strings.Contains(got, "bad=ok1 ") {
		t.Errorf("state: %s", got)
	}
	f.check("pr", created)
}

func TestCrashDuringLand(t *testing.T) {
	f := newApplyFixture(t)
	f.change()
	// The fixture has a branch e that changes e, which the output reads, too.
	for _, head := range []string{"pr", "e"} {
		if rep := f.apply(f.options(head)); rep.Result != report.OK {
			t.Fatalf("%+v", rep.Findings)
		}
		f.run(f.repo, "git", "merge", "-q", "--no-edit", head)
	}
	// The outputs are brought up to date, and then the process dies before
	// the footprint is released.
	f.killedAt(crashRun{Op: "land", Point: "land:settled", PR: "o/r#pr"})
	if got := f.state(); !strings.HasSuffix(got, "both=d1+e1") {
		t.Errorf("state: %s", got)
	}
	if st, _ := Status(ctx, f.c, false, time.Now()); len(st.Transactions) != 2 {
		t.Errorf("status: %+v", st.Transactions)
	}
	for _, head := range []string{"pr", "e"} {
		if rep := f.land(LandOptions{PRRef: "o/r#" + head}); rep.Transaction.Status != "LANDED" {
			t.Errorf("%+v", rep)
		}
	}
	f.run(f.root, f.bin, "plan", "-detailed-exitcode")
	if st, _ := Status(ctx, f.c, false, time.Now()); len(st.Transactions) != 0 {
		t.Errorf("status: %+v", st.Transactions)
	}
}

func TestCrashDuringRecover(t *testing.T) {
	engineBinary(t)
	// At the last point the journal says that recover has settled it, and the
	// transaction has not ended: the next run reads none of those events
	// again, and goes by what the first one recorded.
	for _, point := range []string{"recover:taken-over", "recover:refreshed", "recover:imported", "recover:committed", "recover:recorded", "recover:settled"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			f := newApplyFixture(t)
			f.change()
			id := f.dies(f.options("pr"))
			created := createdID(t, f.c, id, "terraform_data.ok")
			f.killedAt(crashRun{Op: "recover", Point: point, TxID: id, Later: later})
			if tx := f.onlyTx(); tx.Status != registry.Quarantined || tx.Epoch != 2 {
				t.Fatalf("after the crash: %s, epoch %d", tx.Status, tx.Epoch)
			}
			// The log says how the writes went only from the point where
			// recover has recorded it, and then for all of them.
			recorded := point == "recover:recorded" || point == "recover:settled"
			for name, w := range f.recorded(id) {
				if (w.Outcome != "") != recorded {
					t.Errorf("%s after the crash: recorded %+v", name, w)
				}
			}
			if n := settledMarks(t, f.c, id); (n == 1) != (point == "recover:settled") || n > 1 {
				t.Errorf("after the crash the journal says %d times that it is settled", n)
			}
			// Recover can simply be run again.
			f.finish(id, "pr", "PARTIAL")
			f.check("pr", created)
		})
	}
}

// Recover dies when it has found the object of a create without a recorded
// end, and before it has committed anything. What it imported was in a
// private state. The next run looks again.
func TestCrashWhileRecoverLooksForAnObject(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{policyFile: lookupPolicy("{input}")})
	f.change()
	f.killedAt(crashRun{Op: "apply", Point: "apply:apply_start:create", Head: "pr", PR: "o/r#pr"})
	id := f.onlyTx().ID
	f.killedAt(crashRun{Op: "recover", Point: "recover:imported", TxID: id, Later: later})
	if tx := f.onlyTx(); tx.Status != registry.Quarantined || tx.Epoch != 2 || f.attribute("ok", "id") != "" {
		t.Fatalf("after the crash: %s, epoch %d, ok has ID %q", tx.Status, tx.Epoch, f.attribute("ok", "id"))
	}
	if w := f.finish(id, "pr", "PARTIAL")["ok"]; w.Outcome != "applied" {
		t.Errorf("ok after recover: recorded %+v", w)
	}
	f.check("pr", "ok1")
}
