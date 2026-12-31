package tx

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// began is when the registries of these tests begin: with a fraction of a
// second, as a clock has it.
var began = time.Date(2026, 12, 23, 3, 0, 0, 250e6, time.UTC)

// asking is a valid transaction that writes the addresses.
func asking(id, pr string, addresses ...string) registry.Tx {
	tx := registry.Tx{
		ID: id, Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "bot"}, PRRef: pr,
		BaseSHA: "b", HeadSHA: "h", Lineage: "l", PlanDigest: "d", Engine: "e",
	}
	for _, a := range addresses {
		tx.Claims = append(tx.Claims, onAddress(a))
	}
	return tx
}

// reserveAt reserves tx at the given time and returns the registry that the
// step leaves and its decision, as an apply gets them.
func reserveAt(t *testing.T, reg registry.Registry, tx registry.Tx, queue bool, at time.Time) (registry.Registry, registry.Decision) {
	t.Helper()
	next, d, err := registry.Reserve(reg, tx, queue, at, registry.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	return next, d
}

func advanceAt(t *testing.T, reg registry.Registry, id string, at time.Time, path ...registry.Status) registry.Registry {
	t.Helper()
	for _, to := range path {
		tx, _ := reg.Find(id)
		var err error
		if reg, err = registry.Advance(reg, id, tx.Epoch, to, at, registry.DefaultOptions()); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

// leaseEnd returns the time that a report has for the end of the lease of
// the transaction id, as the coordinator c has it.
func leaseEnd(t *testing.T, c coord.Coordinator, id string) time.Time {
	t.Helper()
	reg, _, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, ok := reg.Find(id)
	if !ok || tx.LeaseUntil.IsZero() {
		t.Fatalf("transaction %s has no lease: %+v", id, tx)
	}
	return report.Until(tx.LeaseUntil)
}

// renewedAt returns the registry with the lease of the transaction id
// renewed at the given time, as the heartbeat of its holder leaves it.
func renewedAt(reg registry.Registry, id string, at time.Time) registry.Registry {
	reg.Txs = slices.Clone(reg.Txs)
	for i := range reg.Txs {
		if reg.Txs[i].ID == id {
			reg.Txs[i].LeaseUntil = at.Add(registry.DefaultOptions().Lease)
		}
	}
	return reg
}

// A reservation that queues behind a QUARANTINED transaction keeps no place,
// and loses the one that it has: so no place in the queue stands in the way
// with a time while only recover can end what it waits for.
func TestNoPlaceBehindAQuarantinedHolder(t *testing.T) {
	reg, _ := reserveAt(t, registry.New(), asking("HOLDER", "o/r#1", "t.a"), false, began)
	reg = advanceAt(t, reg, "HOLDER", began, registry.Applying)
	queued := asking("QUEUED", "o/r#2", "t.a", "t.b")
	reg, d := reserveAt(t, reg, queued, true, began)
	if d.Outcome != registry.Blocked || d.NeedsRecover() || len(reg.Tickets) != 1 {
		t.Fatalf("%+v, %+v", d, reg.Tickets)
	}
	// The holder falls silent, and its lease ends.
	late := began.Add(registry.DefaultOptions().Lease + time.Minute)
	reg, d = reserveAt(t, reg, queued, true, late)
	if d.Outcome != registry.Blocked || !d.NeedsRecover() || len(reg.Tickets) != 0 {
		t.Fatalf("%+v, %+v", d, reg.Tickets)
	}
	findings := PlanOptions{}.refusedIn(reg, d, writing("t.a", "t.b"), verify.Shown{})
	if len(findings) != 1 {
		t.Fatalf("%+v", findings)
	}
	// Recover first, at once, and then the wait for the landing: neither
	// has a time.
	next := findings[0].NextActions
	want := []report.Action{{Action: "recover", Command: recoverCommand("HOLDER")}, {Action: "wait", AfterTx: []string{"HOLDER"}}}
	if at := len(next) - 2; at < 0 || !reflect.DeepEqual(next[at:], want) {
		t.Errorf("%+v", next)
	}
	// And whoever wants only what QUEUED wanted is not held up by it.
	if _, d := reserveAt(t, reg, asking("ASKS", "o/r#3", "t.b"), false, late.Add(time.Hour)); d.Outcome != registry.Granted {
		t.Errorf("%+v", d)
	}
}

// theWait returns the wait among the next actions of the only finding.
func theWait(t *testing.T, findings []report.Finding) report.Action {
	t.Helper()
	if len(findings) != 1 {
		t.Fatalf("%+v", findings)
	}
	for _, a := range findings[0].NextActions {
		if a.Action == "wait" {
			return a
		}
	}
	t.Fatalf("no wait: %+v", findings[0].NextActions)
	return report.Action{}
}

// A reservation that is refused for a transaction which is RESERVED says
// when the lease of that one ends, as the registry has it: one that has
// stopped is out of the way from then on. The time is the stored one, and
// not the clock of whoever asks plus a lease.
func TestWaitNamesTheEndOfTheLease(t *testing.T) {
	lease := registry.DefaultOptions().Lease
	reg, d := reserveAt(t, registry.New(), asking("HOLDER", "o/r#1", "t.a"), false, began)
	if d.Outcome != registry.Granted {
		t.Fatalf("%+v", d)
	}
	// Whoever asks does so later, with another clock.
	asked := began.Add(3 * time.Minute)
	reg, d = reserveAt(t, reg, asking("ASKS", "o/r#2", "t.a", "t.b"), false, asked)
	if d.Outcome != registry.Blocked {
		t.Fatalf("%+v", d)
	}
	opt := PlanOptions{PRRef: "o/r#2"}
	writes := writing("t.a", "t.b")
	got := theWait(t, opt.refusedIn(reg, d, writes, verify.Shown{}))
	want := time.Date(2026, 12, 23, 3, 5, 1, 0, time.UTC) // the first whole second after 03:05:00.25
	if !reflect.DeepEqual(got, report.Action{Action: "wait", AfterTx: []string{"HOLDER"}, NotBefore: want}) {
		t.Errorf("%+v", got)
	}
	holder, _ := reg.Find("HOLDER")
	if !holder.LeaseUntil.Equal(began.Add(lease)) || !got.NotBefore.After(holder.LeaseUntil) || got.NotBefore.Sub(holder.LeaseUntil) > time.Second {
		t.Errorf("the lease ends at %v, and the report says %v", holder.LeaseUntil, got.NotBefore)
	}
	// At that time the registry has let it go, and not before.
	if tx, _ := registry.Expire(reg, got.NotBefore).Find("HOLDER"); tx.Status != registry.Aborted {
		t.Errorf("at the time of the report it is %s", tx.Status)
	}
	if tx, _ := registry.Expire(reg, got.NotBefore.Add(-time.Second)).Find("HOLDER"); tx.Status != registry.Reserved {
		t.Errorf("a second before the time of the report it is %s", tx.Status)
	}
	// The other actions of the finding have no time, and nothing else of the
	// finding depends on it.
	with := opt.refusedIn(reg, d, writes, verify.Shown{})
	without := opt.refusedBy(d, writes, verify.Shown{})
	for i := range with[0].NextActions {
		if with[0].NextActions[i].Action != "wait" && !with[0].NextActions[i].NotBefore.IsZero() {
			t.Errorf("%+v", with[0].NextActions[i])
		}
		with[0].NextActions[i].NotBefore = time.Time{}
	}
	if !reflect.DeepEqual(with, without) {
		t.Errorf("the finding differs in more than the time:\n%+v\n%+v", with, without)
	}

	// Two that are RESERVED: the time of the last one, since both are in
	// the way.
	reg, d = reserveAt(t, reg, asking("SECOND", "o/r#3", "t.b"), false, began.Add(time.Minute))
	if d.Outcome != registry.Granted {
		t.Fatalf("%+v", d)
	}
	_, d = reserveAt(t, reg, asking("ASKS", "o/r#2", "t.a", "t.b"), false, asked)
	got = theWait(t, opt.refusedIn(reg, d, writes, verify.Shown{}))
	if want := report.Until(began.Add(time.Minute + lease)); !got.NotBefore.Equal(want) || len(got.AfterTx) != 2 {
		t.Errorf("%+v, want %v", got, want)
	}
}

// A wait that no lease ends has no time: a holder that applies or has
// applied becomes QUARANTINED when its lease runs out, which only recover
// ends; one that is COMMITTED or PARTIAL waits for a landing; and a retry
// that is RESERVED falls back to PARTIAL and keeps what it holds.
func TestWaitWithoutATime(t *testing.T) {
	asked := began.Add(time.Minute)
	ask := asking("ASKS", "o/r#2", "t.a", "t.b")
	held := func(path ...registry.Status) registry.Registry {
		reg, _ := reserveAt(t, registry.New(), asking("HOLDER", "o/r#1", "t.a"), false, began)
		return advanceAt(t, reg, "HOLDER", began, path...)
	}
	retried := held(registry.Applying, registry.Partial)
	retry, _ := retried.Find("HOLDER")
	retry.SnapshotSeq, retry.Continues = retried.Seq, retry.Epoch
	retried, d := reserveAt(t, retried, retry, false, began)
	if tx, _ := retried.Find("HOLDER"); d.Outcome != registry.Granted || tx.Status != registry.Reserved || !tx.Dirty || tx.LeaseUntil.IsZero() {
		t.Fatalf("the retry: %+v, %+v", d, tx)
	}
	quarantined := registry.Expire(held(registry.Applying), began.Add(time.Hour))
	for name, reg := range map[string]registry.Registry{
		"APPLYING":    held(registry.Applying),
		"APPLIED":     held(registry.Applying, registry.Applied),
		"COMMITTED":   held(registry.Applying, registry.Applied, registry.Committed),
		"PARTIAL":     held(registry.Applying, registry.Partial),
		"a retry":     retried,
		"QUARANTINED": quarantined,
	} {
		at := asked
		if name == "QUARANTINED" {
			at = began.Add(time.Hour)
		}
		reg, d := reserveAt(t, reg, ask, false, at)
		if d.Outcome != registry.Blocked {
			t.Fatalf("%s: %+v", name, d)
		}
		findings := PlanOptions{PRRef: "o/r#2"}.refusedIn(reg, d, writing("t.a", "t.b"), verify.Shown{})
		if got := theWait(t, findings); !got.NotBefore.IsZero() {
			t.Errorf("%s: %+v", name, got)
		}
		for _, a := range findings[0].NextActions {
			if !a.NotBefore.IsZero() { // recover of a QUARANTINED one can be run at once
				t.Errorf("%s: %+v", name, a)
			}
		}
	}

	// One that is RESERVED beside one that applies: the wait is for both,
	// and the lease of the first says nothing of when the command can go on.
	reg := held(registry.Applying)
	reg, d = reserveAt(t, reg, asking("FRESH", "o/r#3", "t.b"), false, began)
	if d.Outcome != registry.Granted {
		t.Fatalf("%+v", d)
	}
	reg, d = reserveAt(t, reg, ask, false, asked)
	if got := theWait(t, PlanOptions{}.refusedIn(reg, d, writing("t.a", "t.b"), verify.Shown{})); len(got.AfterTx) != 2 || !got.NotBefore.IsZero() {
		t.Errorf("%+v", got)
	}

	// A finding from another registry than the one that is asked: the
	// transaction has moved on since, and its lease there is not the answer.
	reg, _ = reserveAt(t, registry.New(), asking("HOLDER", "o/r#1", "t.a"), false, began)
	_, d = reserveAt(t, reg, ask, false, asked)
	later := advanceAt(t, reg, "HOLDER", asked, registry.Applying)
	if got := theWait(t, PlanOptions{}.refusedIn(later, d, writing("t.a", "t.b"), verify.Shown{})); !got.NotBefore.IsZero() {
		t.Errorf("%+v", got)
	}
	// The other way round: the finding has the holder as it applies, and
	// the registry that is asked was read before that and has it RESERVED,
	// with a lease. That lease is of a status that the holder has left.
	_, d = reserveAt(t, later, ask, false, asked)
	early := PlanOptions{}.refusedIn(reg, d, writing("t.a", "t.b"), verify.Shown{})
	if tx, _ := reg.Find("HOLDER"); tx.Status != registry.Reserved || tx.Dirty || tx.LeaseUntil.IsZero() || early[0].ConflictsWith[0].Status != "APPLYING" {
		t.Fatalf("%+v, %+v", tx, early[0].ConflictsWith)
	}
	if got := theWait(t, early); !got.NotBefore.IsZero() {
		t.Errorf("%+v", got)
	}
	// And one that the registry does not have at all.
	if got := theWait(t, PlanOptions{}.refusedIn(registry.New(), d, writing("t.a", "t.b"), verify.Shown{})); !got.NotBefore.IsZero() {
		t.Errorf("%+v", got)
	}
}

// A place in the queue that is in the way has the time at which it is lost
// unless its holder comes for it: the end of the ticket, as the registry has
// it.
func TestWaitNamesTheEndOfATicket(t *testing.T) {
	opts := registry.DefaultOptions()
	reg, _ := reserveAt(t, registry.New(), asking("HOLDER", "o/r#1", "t.a"), false, began)
	reg = advanceAt(t, reg, "HOLDER", began, registry.Applying)
	// QUEUED waits for t.a and wants t.b as well, and keeps its place until
	// nothing may overtake it any more. HOLDER goes on applying all the
	// while and renews its lease: behind one that fell silent, which is
	// QUARANTINED then, nothing keeps a place (TestNoPlaceBehindAQuarantinedHolder).
	queued := asking("QUEUED", "o/r#2", "t.a", "t.b")
	var last time.Time
	for at := began; !at.After(began.Add(opts.OvertakeTime + time.Minute)); at = at.Add(time.Minute) {
		reg = renewedAt(reg, "HOLDER", at)
		var d registry.Decision
		if reg, d = reserveAt(t, reg, queued, true, at); d.Outcome != registry.Blocked {
			t.Fatalf("%+v", d)
		}
		last = at
	}
	asked := last.Add(30 * time.Second)
	reg, d := reserveAt(t, reg, asking("ASKS", "o/r#3", "t.b"), false, asked)
	if d.Outcome != registry.Blocked || len(d.Blockers) != 1 || d.Blockers[0].TxID != "QUEUED" || d.Blockers[0].Status != "" {
		t.Fatalf("%+v", d)
	}
	findings := PlanOptions{}.refusedIn(reg, d, writing("t.b"), verify.Shown{})
	got := theWait(t, findings)
	if want := report.Until(last.Add(opts.TicketTTL)); findings[0].ConflictsWith[0].Status != "WAITING" || !got.NotBefore.Equal(want) {
		t.Errorf("%+v, want %v", got, want)
	}
	// At that time the place is gone, and the reservation is granted.
	if _, d := reserveAt(t, reg, asking("ASKS", "o/r#3", "t.b"), false, got.NotBefore); d.Outcome != registry.Granted {
		t.Errorf("at the time of the report: %+v", d)
	}
	if tx, _ := registry.Expire(reg, got.NotBefore).Find("HOLDER"); tx.Status != registry.Applying {
		t.Fatalf("the holder is %s at that time: the place is not lost for its ticket alone", tx.Status)
	}
	// A finding of a place that the registry no longer has gets no time.
	if got := theWait(t, PlanOptions{}.refusedIn(registry.Leave(reg, "QUEUED"), d, writing("t.b"), verify.Shown{})); !got.NotBefore.IsZero() {
		t.Errorf("%+v", got)
	}
	// One that holds and waits for more, the retry of a PARTIAL transaction
	// in the queue: what it holds, no ticket ends.
	f := report.Finding{
		ConflictsWith: []report.TxRef{{Tx: "QUEUED", Status: "WAITING"}, {Tx: "QUEUED", Status: "PARTIAL"}},
		NextActions:   []report.Action{{Action: "wait", AfterTx: []string{"QUEUED"}}},
	}
	if waitFrom(&f, reg); !f.NextActions[0].NotBefore.IsZero() {
		t.Errorf("%+v", f.NextActions)
	}
}

// The other findings that name transactions in the way take the time from
// the same place: a plan that could not be made beside a holder of the whole
// state, resources that a plan does not find, the note of reconcile, and a
// merged change whose transaction has not committed.
func TestEveryWaitNamesTheLease(t *testing.T) {
	lease := began.Add(registry.DefaultOptions().Lease)
	want := report.Until(lease)
	whole := registry.Tx{
		ID: "WHOLE", PRRef: "o/r#1", Kind: "change", Status: registry.Reserved, LeaseUntil: lease,
		Claims: []footprint.Claim{{Key: footprint.All, Mode: footprint.Write}},
	}
	for name, tt := range map[string]struct {
		tx   registry.Tx
		want time.Time
	}{
		"RESERVED": {whole, want},
		"APPLYING": {func() registry.Tx { tx := whole; tx.Status = registry.Applying; return tx }(), time.Time{}},
		"a retry":  {func() registry.Tx { tx := whole; tx.Dirty = true; return tx }(), time.Time{}},
	} {
		reg := registry.Registry{Txs: []registry.Tx{tt.tx}}
		opt := PlanOptions{PRRef: "o/r#2", Now: func() time.Time { return began.Add(time.Minute) }}
		f, ok := opt.wholeStateHeld(reg, "plan")
		if !ok {
			t.Fatalf("%s: %+v", name, f)
		}
		if got := theWait(t, []report.Finding{f}); !got.NotBefore.Equal(tt.want) {
			t.Errorf("%s, the whole state: %+v", name, got)
		}
		fs, err := (&prepared{}).mayBeElsewhere(opt, reg, []string{"t.a"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := theWait(t, fs); !got.NotBefore.Equal(tt.want) {
			t.Errorf("%s, not found: %+v", name, got)
		}
		settle := notSettled(map[string][]report.TxRef{"t.a": {{Tx: tt.tx.ID, Status: string(tt.tx.Status), PRRef: tt.tx.PRRef}}})
		waitFrom(&settle, reg)
		if got := theWait(t, []report.Finding{settle}); !got.NotBefore.Equal(tt.want) || strings.Join(got.Command, " ") != "tfbraid reconcile" {
			t.Errorf("%s, not settled: %+v", name, got)
		}
	}
	// Past its lease it is no holder any more, and nothing waits for it.
	late := PlanOptions{PRRef: "o/r#2", Now: func() time.Time { return lease.Add(time.Second) }}
	if f, ok := late.wholeStateHeld(registry.Registry{Txs: []registry.Tx{whole}}, "plan"); ok {
		t.Errorf("%+v", f)
	}
}

// After an apply whose state the backend did not take, the next action
// recover has the time from which recover takes the transaction: the end of
// its lease as the coordinator has it, with the last renewal. Where the
// coordinator does not say, the action has no time.
func TestRecoverNamesTheEndOfTheLease(t *testing.T) {
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var epoch int64
	if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		reg, d, err := registry.Reserve(reg, asking("TX", "o/r#1", "t.a"), false, began, registry.DefaultOptions())
		if err != nil || d.Outcome != registry.Granted {
			t.Fatalf("%+v, %v", d, err)
		}
		reg = advanceAt(t, reg, "TX", began, registry.Applying, registry.Applied)
		tx, _ := reg.Find("TX")
		epoch = tx.Epoch
		return reg, nil
	}); err != nil {
		t.Fatal(err)
	}
	// The clock of this process is far off: the time is not made from it.
	opt := ApplyOptions{PlanOptions: PlanOptions{Coordinator: c, Now: func() time.Time { return began.Add(24 * time.Hour) }}, Registry: registry.DefaultOptions()}
	notCommitted := func() *report.Report {
		rep := report.New("apply", began)
		rep.Findings = []report.Finding{
			{Code: "OPAQUE_EFFECT", NextActions: []report.Action{{Action: "ask_human"}}},
			{Code: "STATE_NOT_COMMITTED", Blocking: true, NextActions: []report.Action{{Action: "recover", Command: recoverCommand("TX")}}},
		}
		return &rep
	}
	rep := notCommitted()
	opt.recoverFrom(ctx, rep, "TX")
	lease := began.Add(registry.DefaultOptions().Lease)
	if got := rep.Findings[1].NextActions[0]; !reflect.DeepEqual(got, report.Action{Action: "recover", Command: recoverCommand("TX"), NotBefore: report.Until(lease)}) {
		t.Errorf("%+v", got)
	}
	if !rep.Findings[0].NextActions[0].NotBefore.IsZero() {
		t.Errorf("%+v", rep.Findings[0])
	}
	// A renewal that came last counts: it is read from the coordinator.
	renewed := began.Add(7*time.Minute + 300*time.Millisecond)
	if err := c.Heartbeat(ctx, "TX", epoch, renewed); err != nil {
		t.Fatal(err)
	}
	rep = notCommitted()
	opt.recoverFrom(ctx, rep, "TX")
	got := rep.Findings[1].NextActions[0].NotBefore
	if want := time.Date(2026, 12, 23, 3, 7, 1, 0, time.UTC); !got.Equal(want) {
		t.Errorf("%v, want %v", got, want)
	}
	// From that time on recover finds it QUARANTINED, and not a second before.
	reg, _, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tx, _ := registry.Expire(reg, got).Find("TX"); tx.Status != registry.Quarantined {
		t.Errorf("at the time of the report it is %s", tx.Status)
	}
	if tx, _ := registry.Expire(reg, got.Add(-time.Second)).Find("TX"); tx.Status != registry.Applied {
		t.Errorf("a second before the time of the report it is %s", tx.Status)
	}

	// No such finding: nothing is given a time.
	plain := report.New("apply", began)
	plain.Findings = []report.Finding{{Code: "PARTIAL_APPLY", Blocking: true, NextActions: []report.Action{{Action: "recover"}}}}
	if opt.recoverFrom(ctx, &plain, "TX"); !plain.Findings[0].NextActions[0].NotBefore.IsZero() {
		t.Errorf("%+v", plain.Findings[0])
	}
	// A transaction that the coordinator does not have so: no time.
	rep = notCommitted()
	if opt.recoverFrom(ctx, rep, "OTHER"); !rep.Findings[1].NextActions[0].NotBefore.IsZero() {
		t.Errorf("%+v", rep.Findings[1])
	}
	if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		return registry.Expire(reg, began.Add(time.Hour)), nil
	}); err != nil {
		t.Fatal(err)
	}
	rep = notCommitted()
	if opt.recoverFrom(ctx, rep, "TX"); !rep.Findings[1].NextActions[0].NotBefore.IsZero() {
		t.Errorf("QUARANTINED already: %+v", rep.Findings[1])
	}
	// A coordinator that does not answer: no time, and the log says so.
	var log strings.Builder
	opt.Log = &log
	c.Close()
	rep = notCommitted()
	if opt.recoverFrom(ctx, rep, "TX"); !rep.Findings[1].NextActions[0].NotBefore.IsZero() || !strings.Contains(log.String(), "does not say from when recover takes transaction TX") {
		t.Errorf("%+v\n%s", rep.Findings[1], log.String())
	}
}

// The published example of a wait with a time is what the code gives for
// the case that it shows: an apply that is refused for a transaction which
// is RESERVED, with a lease that ends half a second before the time shown.
func TestWaitIsTheExample(t *testing.T) {
	doc, err := os.ReadFile("../../docs/spec/examples/blocked-reserved.json")
	if err != nil {
		t.Fatal(err)
	}
	var example report.Report
	if err := json.Unmarshal(doc, &example); err != nil {
		t.Fatal(err)
	}
	if len(example.Findings) != 1 || len(example.Findings[0].ConflictsWith) != 1 || len(example.Writes) != 1 {
		t.Fatalf("the example has changed: %+v", example.Findings)
	}
	other := example.Findings[0].ConflictsWith[0]
	theirs := otherTx(other.Tx, onAddress(example.Writes[0].Address))
	theirs.PRRef, theirs.Status = other.PRRef, registry.Status(other.Status)
	theirs.LeaseUntil = time.Date(2026, 12, 23, 3, 4, 10, 500e6, time.UTC)
	reg := registry.Registry{Txs: []registry.Tx{theirs}}
	d := refused(t, []footprint.Claim{onAddress(example.Writes[0].Address)}, theirs)
	got := PlanOptions{PRRef: example.Transaction.PRRef}.refusedIn(reg, d, example.Writes, builtinShown(t))
	if a, b := must(json.Marshal(got)), must(json.Marshal(example.Findings)); string(a) != string(b) {
		t.Errorf("the code gives\n%s\nand docs/spec/examples/blocked-reserved.json shows\n%s", a, b)
	}
	if !example.Findings[0].NextActions[0].NotBefore.After(example.GeneratedAt) {
		t.Errorf("the time of the example is not after the report: %+v", example.Findings[0].NextActions[0])
	}
}

// A lease that the store has with an end in the last second of the year 9999
// gives the wait no time: the second after it cannot be written in a report,
// and a time that cannot be written would leave the command without one.
func TestWaitWithoutATimeThatCanBeWritten(t *testing.T) {
	reg, d := reserveAt(t, registry.New(), asking("HOLDER", "o/r#1", "t.a"), false, began)
	if d.Outcome != registry.Granted {
		t.Fatalf("%+v", d)
	}
	for i := range reg.Txs {
		reg.Txs[i].LeaseUntil = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
	}
	reg, d = reserveAt(t, reg, asking("ASKS", "o/r#2", "t.a"), false, began.Add(time.Minute))
	if d.Outcome != registry.Blocked {
		t.Fatalf("%+v", d)
	}
	findings := PlanOptions{PRRef: "o/r#2"}.refusedIn(reg, d, writing("t.a"), verify.Shown{})
	if got := theWait(t, findings); !reflect.DeepEqual(got, report.Action{Action: "wait", AfterTx: []string{"HOLDER"}}) {
		t.Errorf("%+v", got)
	}
	rep := report.New("apply", began)
	rep.Result, rep.Findings = report.Blocked, findings
	if doc, err := json.Marshal(rep); err != nil || strings.Contains(string(doc), "not_before") {
		t.Errorf("%v\n%s", err, doc)
	}
}

// hangs is a coordinator whose registry is never read: Load waits until its
// context ends, as a store does that has stopped answering.
type hangs struct {
	coord.Coordinator
	asked chan context.Context
}

func (h hangs) Load(ctx context.Context) (reg registry.Registry, v coord.Version, err error) {
	h.asked <- ctx
	<-ctx.Done()
	return reg, v, ctx.Err()
}

// The read of the end of the lease has a bound of its own. It runs with a
// context that an interrupt does not end, at the end of an apply, and a store
// that does not answer would keep the apply from ending: the action then has
// no time, the log says so, and the apply goes on.
func TestRecoverDoesNotWaitForAStoreThatHangs(t *testing.T) {
	if recoverRead != 30*time.Second {
		t.Errorf("the read has %v: the documents say 30 seconds", recoverRead)
	}
	defer func(d time.Duration) { recoverRead = d }(recoverRead)
	recoverRead = 200 * time.Millisecond

	var log strings.Builder
	c := hangs{asked: make(chan context.Context, 1)}
	opt := ApplyOptions{PlanOptions: PlanOptions{Coordinator: c, Log: &log}, Registry: registry.DefaultOptions()}
	rep := report.New("apply", began)
	rep.Findings = []report.Finding{
		{Code: "STATE_NOT_COMMITTED", Blocking: true, NextActions: []report.Action{{Action: "recover", Command: recoverCommand("TX")}}},
	}
	// As the apply calls it: after a signal, with a context that nothing ends.
	interrupted, cancel := context.WithCancel(ctx)
	cancel()
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		opt.recoverFrom(context.WithoutCancel(interrupted), &rep, "TX")
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the end of the apply waits on the store without a bound")
	}
	if waited := time.Since(start); waited < recoverRead {
		t.Errorf("it gave up after %v, before its %v", waited, recoverRead)
	}
	asked := <-c.asked
	if until, ok := asked.Deadline(); !ok || until.After(start.Add(recoverRead+5*time.Second)) {
		t.Errorf("the store was asked with the deadline %v, %v", until, ok)
	}
	if got := rep.Findings[0].NextActions[0]; !got.NotBefore.IsZero() || got.Action != "recover" {
		t.Errorf("%+v", got)
	}
	if !strings.Contains(log.String(), "does not say from when recover takes transaction TX: the coordinator could not be read") {
		t.Errorf("%s", log.String())
	}

	// Without the finding the store is not asked at all.
	plain := report.New("apply", began)
	opt.recoverFrom(context.WithoutCancel(interrupted), &plain, "TX")
	select {
	case <-c.asked:
		t.Error("the store was asked for a report that has no such finding")
	default:
	}
}
