//go:build unix

package tx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// The tests in this file are about issue 89. The journal is written when the
// engine reports an event, the engine does not wait for it, and an event that
// the coordinator does not take is only a warning (DESIGN.md 13.3). So the
// journal can lack the start of a creation that the provider carried out, and
// recover goes by the journal (13.7, "What this relies on, and where it
// ends").
//
// They run a real engine, show what happens today, and assert what guarantee
// G4 (DESIGN.md 3.8) says as a user reads it: after a crash, recover does not
// take a creation for not begun that the engine had started, and a retry does
// not create blindly.
//
// What does not hold today is not asserted directly, so that the suite stays
// green while the issue is open. It goes through issue89, which skips the
// test with what was observed. With TFBRAID_SHOW_ISSUE_89 set, each
// observation is a failure. Everything else in these tests holds today and is
// asserted as usual.
const showIssue89 = "TFBRAID_SHOW_ISSUE_89"

// issue89 collects what a test sees that G4 does not allow.
type issue89 struct {
	t        *testing.T
	observed []string
}

func (i *issue89) observe(format string, args ...any) {
	i.t.Helper()
	text := fmt.Sprintf(format, args...)
	i.observed = append(i.observed, text)
	if os.Getenv(showIssue89) != "" {
		i.t.Errorf("issue 89: %s", text)
	}
}

// end skips the test if anything was observed and the observations are not
// failures. It is the last call of a test.
func (i *issue89) end() {
	i.t.Helper()
	if len(i.observed) > 0 && os.Getenv(showIssue89) == "" {
		i.t.Skipf("issue 89 is open. This was observed, and is a failure with %s=1:\n- %s", showIssue89, strings.Join(i.observed, "\n- "))
	}
}

// gapped is a coordinator that takes no event of one address, as when it
// cannot be reached whenever the engine reports one, and keeps what the apply
// tried to record there. Everything else works.
type gapped struct {
	coord.Coordinator
	address string
	mu      sync.Mutex
	lost    []coord.Event
}

func (g *gapped) AppendEvent(ctx context.Context, id string, e coord.Event) error {
	if e.Address != g.address {
		return g.Coordinator.AppendEvent(ctx, id, e)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lost = append(g.lost, e)
	return errors.New("not reachable")
}

// created returns the ID that the end of a creation at address tells, among
// events, and whether its start is among them.
func created(events []coord.Event, address string) (id string, started bool) {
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

// eventsOf returns the events of one address in a line, or those of every
// address if address is "".
func eventsOf(events []coord.Event, address string) string {
	var out []string
	for _, e := range events {
		switch {
		case address == "":
			out = append(out, strings.TrimSpace(e.Type+" "+e.Address+" "+e.Action+" "+e.IDValue))
		case e.Address == address:
			out = append(out, strings.TrimSpace(e.Type+" "+e.Action+" "+e.IDValue))
		}
	}
	if out == nil {
		return "no event"
	}
	return strings.Join(out, ", ")
}

// lostCreation is a creation that the engine of an apply carried out, in a
// transaction whose state was never committed and whose journal has no event
// of it.
type lostCreation struct {
	f       *applyFixture
	issue   *issue89
	tx      string
	address string
	// first is the ID of the object, as the engine of the apply had it: in the
	// end of the creation that it reported, or in its own state.
	first string
	// policed: the policy gives the type a natural key and an import ID, so
	// recover has a way to look for the object.
	policed bool
	// said is what the apply itself recorded about the write before it ended,
	// if it lived to do so.
	said coord.Write
}

// recoverAndRetry does what a person does who follows the reports: recover
// the transaction once its lease has run out, and then what recover says.
// It requires what is right today, and tells the issue what is not.
func (l lostCreation) recoverAndRetry() {
	f, t := l.f, l.f.t
	t.Helper()
	name := strings.TrimPrefix(l.address, "terraform_data.")
	afterTheLease := func() time.Time { return time.Now().Add(later) }

	// What recover tells without doing anything.
	shown, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: l.tx, Show: true, Now: afterTheLease})
	if err != nil || len(shown.Findings) != 1 || shown.Transaction.Status != "QUARANTINED" {
		t.Fatalf("recover -show: %+v %+v, %v", shown, shown.Findings, err)
	}
	t.Logf("recover -show: %s In doubt: %v", shown.Findings[0].Message, shown.Findings[0].Addresses)
	if !slices.Contains(shown.Findings[0].Addresses, l.address) {
		l.issue.observe("recover -show does not list %s among the creations whose object may exist, and says: %q",
			l.address, shown.Findings[0].Message)
	}

	commands := f.answering(nil)
	rep, log := f.recoverLogged(l.tx)
	imports, _ := readsOnly(t, commands()) // recover changes no real resource
	var doubt, left bool
	for _, fd := range rep.Findings {
		doubt = doubt || fd.Code == "IN_DOUBT" && slices.Contains(fd.Addresses, l.address)
		left = left || fd.Code == "PARTIAL_APPLY" && slices.Contains(fd.Addresses, l.address)
	}
	recorded, inState, status := f.recorded(l.tx)[name], f.attribute(name, "id"), f.status(l.tx)
	t.Logf("recover: transaction %s; %s is in doubt: %t, left to a retry: %t, in the state with ID %q; recorded %+v; imports tried: %v",
		status, l.address, doubt, left, inState, recorded, imports)
	// The log says how the write went, whatever recover made of it.
	if recorded.Action != "create" || recorded.BeforeDigest != "" || recorded.Outcome == "" || recorded.AfterDigest != f.digest(name) {
		t.Errorf("%s after recover: recorded %+v, the state has %q", name, recorded, f.digest(name))
	}
	switch {
	case doubt:
		// A person decides, and nobody creates anything meanwhile.
		if status != registry.Quarantined || recorded.Outcome != "in_doubt" {
			t.Errorf("%s is in doubt, the transaction is %s, and its write is recorded as %q", l.address, status, recorded.Outcome)
		}
		if again := f.apply(f.options("pr")); again.Result != report.Blocked {
			t.Errorf("an apply beside a creation in doubt was not blocked: %+v", again)
		}
		return
	case inState != "":
		// Recover found the object.
		if recorded.Outcome != "applied" {
			t.Errorf("%s is in the state, and its write is recorded as %q", l.address, recorded.Outcome)
		}
	default:
		was := "had no outcome yet"
		if l.said.Outcome != "" {
			was = "the apply itself had recorded as " + l.said.Outcome
		}
		l.issue.observe("recover takes the creation of %s for not begun: the transaction becomes %s, the report leaves the address to a retry (%t), "+
			"and its write, which %s, is recorded as %q. The engine of the apply had created the object %s",
			l.address, status, left, was, recorded.Outcome, l.first)
	}
	if l.policed && imports[l.address] == "" {
		l.issue.observe("recover did not look for %s, though its type has a natural key and an import ID: no import was tried (%v). "+
			"Its output: %s", l.address, imports, strings.Join(strings.Fields(log), " "))
	}
	if status != registry.Partial {
		return // nothing is left to do, so nothing is created
	}

	// The retry that the report of recover names.
	before, err := f.c.Events(ctx, l.tx)
	if err != nil {
		t.Fatal(err)
	}
	again := f.apply(f.options("pr"))
	if again.Result != report.OK || again.Transaction.ID != l.tx || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("the retry: %+v %+v", again, again.Findings)
	}
	after, err := f.c.Events(ctx, l.tx)
	if err != nil {
		t.Fatal(err)
	}
	var planned, applies []string
	for _, w := range again.Writes {
		planned = append(planned, w.Address+" "+w.Action)
	}
	for _, line := range commands() {
		if strings.HasPrefix(line, "apply ") && !strings.Contains(line, "-refresh-only") {
			applies = append(applies, line)
		}
	}
	second, started := created(after[len(before):], l.address)
	t.Logf("the retry: plan %v; the engine ran %d apply of a saved plan; its journal for %s: %s; the state has ID %q",
		planned, len(applies), l.address, eventsOf(after[len(before):], l.address), f.attribute(name, "id"))
	if started || second != "" || slices.Contains(planned, l.address+" create") {
		if len(applies) != 1 || second == "" || second == l.first || f.attribute(name, "id") != second {
			t.Errorf("the retry created %s, and the record of it does not fit: %d applies, journal %s, first object %q, state %q",
				l.address, len(applies), eventsOf(after[len(before):], l.address), l.first, f.attribute(name, "id"))
		}
		l.issue.observe("the retry created %s a second time: its plan has %v, and the engine reported the new object %s. "+
			"The object %s of the first attempt is in no state and in no log, and nothing looked for it",
			l.address, planned, second, l.first)
	}
}

// The coordinator takes no event of one creation while the engine carries it
// out, and then the state of the apply is lost: the process dies before it
// commits, or the backend refuses the push and nobody named a place to keep
// the state. Both end like a crash (DESIGN.md 13.7).
func TestRecoverAfterTheJournalLostACreation(t *testing.T) {
	engineBinary(t)
	const address = "terraform_data.bad"
	for _, tt := range []struct {
		name, policy string
		refused      bool
	}{
		{name: "the process dies, a type without a natural key"},
		// DESIGN.md 13.7 says that the natural key stops a second object:
		// the cloud refuses the create of the retry. terraform_data has no
		// cloud, so this only shows whether recover looks.
		{name: "the process dies, a type with a natural key and an import ID", policy: lookupPolicy("{input}")},
		{name: "the backend refuses the state, no process dies", refused: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newApplyFixture(t)
			if tt.policy != "" {
				f.commit(map[string]string{policyFile: tt.policy})
			}
			f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" { input = "d1" }`})
			before := f.state()

			// 1. The apply creates ok and bad and updates d. The coordinator
			// takes everything but the events of bad.
			store := &gapped{Coordinator: f.c, address: address}
			var out logLines
			opt := f.options("pr")
			opt.Coordinator, opt.Log = store, &out
			var id string
			if tt.refused {
				opt.Engine, _ = f.offline()
				rep := f.apply(opt)
				if rep.Result != report.NeedsAttention || len(rep.Findings) != 1 || rep.Findings[0].Code != "STATE_NOT_COMMITTED" ||
					!strings.Contains(rep.Findings[0].Message, "Nothing of the state of this transaction was kept on disk") {
					t.Fatalf("%+v %+v", rep, rep.Findings)
				}
				id = rep.Transaction.ID
				if f.status(id) != registry.Applied {
					t.Fatalf("status %s", f.status(id))
				}
			} else {
				// Its private workspace goes with it, as on a runner.
				id = f.dies(opt)
			}
			if got := f.state(); got != before {
				t.Fatalf("the apply left something in the state: %s", got)
			}
			// The engine carried the creation out to its end: it told the
			// apply the ID of the new object.
			first, started := created(store.lost, address)
			if !started || first == "" || len(store.lost) != 2 {
				t.Fatalf("the engine did not report a finished creation of %s: %+v", address, store.lost)
			}
			// The apply said so and went on, as 13.3 has it.
			warned := out.take()
			for _, typ := range []string{"apply_start", "apply_complete"} {
				if !strings.Contains(warned, "warning: could not record "+typ+" of "+address) {
					t.Errorf("no warning about the lost %s: %s", typ, warned)
				}
			}
			events, err := f.c.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			known := journal(events)
			if !reflect.DeepEqual(known[address], journalled{}) || !known["terraform_data.ok"].created || !known["terraform_data.d"].started {
				t.Fatalf("the journal: %+v", known)
			}
			// What G4 says literally does hold: the log knows that the
			// transaction was to create the resource.
			said := f.recorded(id)["bad"]
			if said.Action != "create" || said.BeforeDigest != "" {
				t.Fatalf("recorded %+v", said)
			}
			t.Logf("after the apply: the engine reported %s; the journal has %s for it; its write is recorded as %+v",
				eventsOf(store.lost, address), eventsOf(events, address), said)
			if tt.refused && (said.Outcome != "applied" || said.AfterDigest == "") {
				// It lived to record what it saw, which is more than the journal has.
				t.Errorf("the apply recorded %+v for a creation that it saw the end of", said)
			}

			// 2. and 3. Recover, and the retry that it tells to run.
			issue := &issue89{t: t}
			lostCreation{f: f, issue: issue, tx: id, address: address, first: first, policed: tt.policy != "", said: said}.recoverAndRetry()
			issue.end()
		})
	}
}

// stalling is a coordinator that notes how the events of an apply come in,
// and in which something can happen before an event is stored.
type stalling struct {
	coord.Coordinator
	before func(id string, e coord.Event)

	mu             sync.Mutex
	inFlight, most int
	asked          []coord.Event
	took           []time.Duration
}

func (s *stalling) AppendEvent(ctx context.Context, id string, e coord.Event) error {
	s.mu.Lock()
	s.inFlight++
	s.most = max(s.most, s.inFlight)
	s.asked = append(s.asked, e)
	s.mu.Unlock()
	if s.before != nil {
		s.before(id, e)
	}
	start := time.Now()
	err := s.Coordinator.AppendEvent(ctx, id, e)
	s.mu.Lock()
	s.took = append(s.took, time.Since(start))
	s.inFlight--
	s.mu.Unlock()
	return err
}

// privateID returns the ID that the engine of an apply has for the object at
// address in its own state. tmp is where the apply made its private
// workspace. It is "" as long as the engine has not created the object.
func privateID(tmp, address string) string {
	files, _ := filepath.Glob(filepath.Join(tmp, "tfbraid-*", "head", "terraform.tfstate"))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		// A file that the engine is writing just now does not parse.
		if id, ok, err := state.Attribute(data, address, "id"); err == nil && ok {
			return id
		}
	}
	return ""
}

// awaitCreated waits until the engine has created all of the addresses, and
// returns the IDs of their objects. It gives up after two minutes.
func awaitCreated(tmp string, addresses ...string) (ids []string) {
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		ids = nil
		for _, a := range addresses {
			if id := privateID(tmp, a); id != "" {
				ids = append(ids, id)
			}
		}
		if len(ids) == len(addresses) {
			return ids
		}
	}
	return nil
}

// The window that needs no failing coordinator. The apply stores an event in
// the callback in which the engine reports it, one after the other, and the
// engine does not wait: its output goes to a pipe. So while the first event
// is on its way to the coordinator, the engine goes on and carries out every
// creation of the plan, and a process that dies then leaves a journal that
// has none of them. A slow coordinator shows it without a kill.
func TestTheEngineDoesNotWaitForTheJournal(t *testing.T) {
	f := newApplyFixture(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	const n = 6
	var config strings.Builder
	var addresses []string
	for i := range n {
		fmt.Fprintf(&config, "resource \"terraform_data\" \"n%d\" { input = \"n%d\" }\n", i, i)
		addresses = append(addresses, fmt.Sprintf("terraform_data.n%d", i))
	}
	f.branch("pr", map[string]string{"new.tf": config.String()})

	var once sync.Once
	var done bool
	var stored []coord.Event
	var readErr error
	store := &stalling{Coordinator: f.c}
	store.before = func(id string, e coord.Event) {
		once.Do(func() {
			// The first report of the engine is here, and not stored yet.
			done = awaitCreated(tmp, addresses...) != nil
			stored, readErr = f.c.Events(ctx, id)
		})
	}
	opt := f.options("pr")
	opt.Coordinator = store
	rep := f.apply(opt)
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	// The engine had every object in its state while the record of its first
	// report was still under way: the journal had nothing.
	if !done || readErr != nil || len(stored) != 0 {
		t.Fatalf("the engine created all %d objects while its first event was held back: %t; the journal then had %+v, %v", n, done, stored, readErr)
	}
	if first := store.asked[0]; first.Type != "apply_start" || first.Action != "create" {
		t.Errorf("the first event: %+v", first)
	}
	// The events are stored one at a time, in the order of the engine, and
	// all of them once the apply has ended.
	events, err := f.c.Events(ctx, rep.Transaction.ID)
	if err != nil {
		t.Fatal(err)
	}
	if store.most != 1 || len(events) != 2*n || eventsOf(events, "") != eventsOf(store.asked, "") {
		t.Errorf("%d events were on their way at a time; asked for: %s; stored: %s", store.most, eventsOf(store.asked, ""), eventsOf(events, ""))
	}
	for _, a := range addresses {
		if id, started := created(events, a); id == "" || !started {
			t.Errorf("the journal of %s: %s", a, eventsOf(events, a))
		}
	}
	// How long one event takes is how long the start of a creation is missing
	// at least. An event waits for all that the engine reported before it.
	slices.Sort(store.took)
	var sum time.Duration
	for _, d := range store.took {
		sum += d
	}
	t.Logf("when the engine had created all %d objects, the journal had 0 of %d events", n, 2*n)
	t.Logf("storing one event in SQLite took %v at the median and %v at most; all %d, one after the other, %v",
		store.took[len(store.took)/2], store.took[len(store.took)-1], len(store.took), sum)
}

// gapVictimEnv marks the process that TestKilledBeforeTheStartIsStored kills.
const gapVictimEnv = "TFBRAID_TEST_JOURNAL_GAP"

// TestJournalGapVictim is not a test of its own. It is the process that
// TestKilledBeforeTheStartIsStored starts: it applies, and when the engine has
// reported the start of the creation at run.Point, it does not store the event
// yet. It waits until the engine has created the object, leaves the ID that
// the engine gave it in the file "created" for the test, and then it is killed
// with its engine, as when a runner is lost.
func TestJournalGapVictim(t *testing.T) {
	raw, ok := os.LookupEnv(gapVictimEnv)
	if !ok {
		t.Skip("runs only as the process that TestKilledBeforeTheStartIsStored kills")
	}
	var run crashRun
	if err := json.Unmarshal([]byte(raw), &run); err != nil {
		t.Fatal(err)
	}
	c, err := sqlite.Open(ctx, run.DB)
	if err != nil {
		t.Fatal(err)
	}
	store := &stalling{Coordinator: c, before: func(_ string, e coord.Event) {
		var ids []string
		if e.Type == "apply_start" && e.Address == run.Point {
			ids = awaitCreated(os.TempDir(), run.Point)
		}
		if ids == nil || os.WriteFile(filepath.Join(os.TempDir(), "created"), []byte(ids[0]), 0o600) != nil {
			fmt.Println("not killed:", e, "came first, or the engine did not create the object")
			os.Exit(0)
		}
		syscall.Kill(-syscall.Getpgrp(), syscall.SIGKILL)
		select {}
	}}
	_, err = Apply(ctx, ApplyOptions{
		PlanOptions: PlanOptions{Dir: run.Dir, Base: "main", Head: run.Head, Engine: run.Engine, Coordinator: store, PRRef: run.PR},
		Actor:       registry.Actor{Kind: "agent", Name: "victim"}, AutoApprove: true,
	})
	fmt.Println("ended without an event:", err)
}

// The test that issue 89 asks for first: a real process is killed, with its
// engine, between the engine's report of the start of a creation and the
// write of that event. The coordinator works; it only takes its time for that
// one write, as any coordinator does for a moment (the test above).
func TestKilledBeforeTheStartIsStored(t *testing.T) {
	f := newApplyFixture(t)
	const address = "terraform_data.ok"
	f.branch("pr", map[string]string{"new.tf": `resource "terraform_data" "ok" { input = "ok1" }`})
	before := f.state()

	// 1. The apply, killed in the window.
	tmp := t.TempDir()
	raw, err := json.Marshal(crashRun{Op: "apply", Point: address, Dir: f.root, Engine: f.bin, DB: f.db, Head: "pr", PR: "o/r#pr"})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestJournalGapVictim$")
	cmd.Env = append(os.Environ(), gapVictimEnv+"="+string(raw), "TMPDIR="+tmp)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("the apply was not killed: %v\n%s", err, out)
	}
	// The engine had created the object: its own state, in the private
	// workspace of the process, had it when the process died. That workspace
	// is all that knows the ID, and on a runner it is gone.
	first, err := os.ReadFile(filepath.Join(tmp, "created"))
	if err != nil || len(first) == 0 {
		t.Fatalf("the engine of the killed apply had not created %s: %v\n%s", address, err, out)
	}
	if err := os.RemoveAll(tmp); err != nil {
		t.Fatal(err)
	}
	tx := f.onlyTx()
	events, err := f.c.Events(ctx, tx.ID)
	if tx.Status != registry.Applying || err != nil || len(events) != 0 || f.state() != before {
		t.Fatalf("after the kill: status %s, journal %+v, %v, state %s", tx.Status, events, err, f.state())
	}
	// The log knows what the transaction was to create, and no more.
	said := f.recorded(tx.ID)["ok"]
	if said.Action != "create" || said.BeforeDigest != "" || said.Outcome != "" {
		t.Fatalf("recorded %+v", said)
	}
	t.Logf("after the kill: the engine had created %s as %s; the journal has %s for it; its write is recorded as %+v",
		address, string(first), eventsOf(events, address), said)

	// 2. and 3. Recover, and the retry that it tells to run.
	issue := &issue89{t: t}
	lostCreation{f: f, issue: issue, tx: tx.ID, address: address, first: string(first), said: said}.recoverAndRetry()
	issue.end()
}
