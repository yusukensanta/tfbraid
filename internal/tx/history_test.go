package tx

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/metrics"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// forgetsAtOnce are the usual limits, but every reservation takes out all that
// has ended.
var forgetsAtOnce = func() registry.Options {
	opt := registry.DefaultOptions()
	opt.Retention = 0
	return opt
}()

// archive is a coordinator that only has a history, and counts how often it is
// read.
type archive struct {
	coord.Coordinator
	txs   []registry.Tx
	reads int
}

func (a *archive) Transactions(_ context.Context, since time.Time) ([]registry.Tx, error) {
	a.reads++
	var out []registry.Tx
	for _, tx := range a.txs {
		if !tx.UpdatedAt.Before(since) {
			out = append(out, coord.History(tx))
		}
	}
	return out, nil
}

// incompleteLog is a coordinator whose history lacks a transaction, as after somebody
// deleted its record.
type incompleteLog struct {
	coord.Coordinator
	lost string
}

func (l incompleteLog) Transactions(ctx context.Context, since time.Time) ([]registry.Tx, error) {
	txs, err := l.Coordinator.Transactions(ctx, since)
	return slices.DeleteFunc(txs, func(tx registry.Tx) bool { return tx.ID == l.lost }), err
}

// Two registries go through the same random history, and one of them forgets.
// With what the history has, the dependents of a transaction are the same.
func TestDependentsAreFoundInTheHistory(t *testing.T) {
	limits := registry.DefaultOptions()
	names := []string{"a", "b", "c", "d"}
	found, forgottenOnes, incomplete := 0, 0, 0
	for seed := range uint64(60) {
		rng := rand.New(rand.NewPCG(seed, 3))
		whole, reg := registry.New(), registry.New()
		now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
		both := func(change func(registry.Registry) (registry.Registry, error)) bool {
			t.Helper()
			nextWhole, err := change(whole)
			next, errToo := change(reg)
			if (err == nil) != (errToo == nil) {
				t.Fatalf("seed %d: %v, %v", seed, err, errToo)
			}
			if err == nil {
				whole, reg = nextWhole, next
			}
			return err == nil
		}
		for step := range 80 {
			now = now.Add(time.Minute)
			tx := registry.Tx{
				ID: fmt.Sprintf("T%02d", step), Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "a"}, SnapshotSeq: reg.Seq,
				Claims: []footprint.Claim{claim("w", "addr:t."+names[rng.IntN(len(names))]), claim("r", "addr:t."+names[rng.IntN(len(names))]+"#id")},
			}
			if old := whole.Txs; len(old) > 0 && rng.IntN(3) == 0 {
				if y := old[rng.IntN(len(old))]; y.Status == registry.Landed {
					tx.Kind, tx.Reverts, tx.Claims = "rollback", y.ID, y.Claims
				}
			}
			both(func(reg registry.Registry) (registry.Registry, error) {
				next, d, err := registry.Reserve(reg, tx, false, now, limits)
				if d.Outcome != registry.Granted {
					return reg, errors.New("in the way")
				}
				return next, err
			})
			for _, old := range slices.Clone(reg.Txs) {
				path := []registry.Status{registry.Applying, registry.Applied, registry.Committed}
				switch {
				case old.Status == registry.Committed && rng.IntN(4) == 0:
					path = []registry.Status{registry.Landed}
				case old.Status == registry.Reserved && rng.IntN(6) == 0:
					path = []registry.Status{registry.Aborted}
				case old.Status != registry.Reserved:
					continue
				}
				for _, to := range path {
					both(func(reg registry.Registry) (registry.Registry, error) {
						return registry.Advance(reg, old.ID, old.Epoch, to, now, limits)
					})
				}
			}
			if rng.IntN(5) == 0 {
				reg = registry.Prune(reg, now, registry.Options{Retention: time.Duration(rng.IntN(10)) * time.Minute})
			}
		}
		history := &archive{txs: whole.Txs}
		for _, x := range whole.Txs {
			if x.Status == registry.Aborted {
				continue
			}
			var records []coord.Write
			for _, a := range writtenAddresses(x) {
				records = append(records, coord.Write{Address: a, Action: "create", Outcome: "applied"})
			}
			probe, err := writeProbe(records)
			if err != nil {
				t.Fatal(err)
			}
			ids := func(reg registry.Registry) []string {
				t.Helper()
				deps, err := dependents(reg, x, probe, "SELF")
				if err != nil {
					t.Fatal(err)
				}
				var out []string
				for _, d := range deps {
					out = append(out, d.tx.ID)
				}
				return out
			}
			later := past{c: history, after: x.SnapshotSeq, since: x.CreatedAt}
			view, complete, err := later.with(ctx, reg)
			if err != nil || !complete {
				t.Fatalf("seed %d: %s: whole %t, %v", seed, x.ID, complete, err)
			}
			want := ids(whole)
			got := ids(view)
			if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
				t.Fatalf("seed %d: the dependents of %s are %q, with nothing forgotten %q", seed, x.ID, got, want)
			}
			// They are to be rolled back in this order. Where one is in the way
			// of another, it is the same; the others have no order.
			for i, first := range got {
				for _, second := range got[i+1:] {
					a, _ := whole.Find(first)
					b, _ := whole.Find(second)
					fa, _ := footprint.New(a.Claims)
					fb, _ := footprint.New(b.Claims)
					if len(footprint.Conflicts(fa, fb)) > 0 && slices.Index(want, first) > slices.Index(want, second) {
						t.Fatalf("seed %d: the dependents of %s come as %q, with nothing forgotten as %q", seed, x.ID, got, want)
					}
				}
			}
			if len(want) > 0 {
				found++
			}
			if len(want) == len(ids(reg)) {
				continue
			}
			forgottenOnes++
			// The registry alone would have missed one. Without its record that
			// cannot be told any more, and is said.
			deps, _ := dependents(view, x, probe, "SELF")
			for _, d := range deps {
				if _, ok := reg.Find(d.tx.ID); ok {
					continue
				}
				incomplete++
				later := past{c: incompleteLog{history, d.tx.ID}, after: x.SnapshotSeq, since: x.CreatedAt}
				if _, complete, err := later.with(ctx, reg); err != nil || complete {
					t.Fatalf("seed %d: the history lacks %s, a dependent of %s, and passes for whole (%v)", seed, d.tx.ID, x.ID, err)
				}
			}
		}
	}
	t.Logf("%d transactions with dependents, %d of them with forgotten ones, %d records taken away", found, forgottenOnes, incomplete)
	if found == 0 || forgottenOnes == 0 || incomplete == 0 {
		t.Error("the test did not reach every case")
	}
}

func TestPastReadsTheHistoryOnlyWhenItMust(t *testing.T) {
	tx := func(id string, committed, released int64) registry.Tx {
		return registry.Tx{ID: id, Status: registry.Landed, CommittedSeq: committed, ReleasedSeq: released}
	}
	a, b, c := tx("A", 1, 2), tx("B", 3, 5), tx("C", 6, 7)
	holds := registry.Tx{ID: "H", Status: registry.Committed, CommittedSeq: 4}
	history := &archive{txs: []registry.Tx{a, b, c, holds}}
	ids := func(p *past, reg registry.Registry) string {
		t.Helper()
		view, whole, err := p.with(ctx, reg)
		if err != nil {
			t.Fatal(err)
		}
		out := fmt.Sprint(whole, history.reads)
		for _, tx := range view.Txs {
			out += " " + tx.ID
		}
		return out
	}
	p := &past{c: history, after: 2}
	for _, step := range []struct {
		floor int64
		txs   []registry.Tx
		want  string
	}{
		{0, []registry.Tx{a, holds, b}, "true 0 A H B"},
		{2, []registry.Tx{holds, b}, "true 0 H B"}, // A ended at the position, not after it
		{5, []registry.Tx{holds}, "true 1 B H"},    // C is not known to this registry yet
		{5, []registry.Tx{holds, c}, "true 1 B C H"},
		{7, []registry.Tx{holds}, "true 2 B C H"},
		{7, nil, "false 2 B C"}, // position 4 belongs to a transaction that is nowhere
	} {
		if got := ids(p, registry.Registry{Seq: 7, Floor: step.floor, Txs: step.txs}); got != step.want {
			t.Errorf("floor %d: %s, want %s", step.floor, got, step.want)
		}
	}
}

// forgottenLog returns a coordinator in which transactions have ended and were forgotten.
// X wrote d; READER, of the pull request o/r#2, read it; OTHER has nothing to
// do with them. GAVEUP never began.
func forgottenLog(t *testing.T, at time.Time) coord.Coordinator {
	t.Helper()
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	update := func(change func(registry.Registry) (registry.Registry, error)) {
		t.Helper()
		if _, err := coord.Update(ctx, c, change); err != nil {
			t.Fatal(err)
		}
	}
	for i, tx := range []registry.Tx{
		{ID: "X", Claims: []footprint.Claim{claim("w", "addr:t.d")}},
		{ID: "READER", Claims: []footprint.Claim{claim("r", "addr:t.d"), claim("w", "addr:t.r")}},
		{ID: "GAVEUP", Claims: []footprint.Claim{claim("w", "addr:t.d")}},
		{ID: "OTHER", Claims: []footprint.Claim{claim("w", "addr:t.o")}},
	} {
		tx.Kind, tx.Actor, tx.PRRef = "change", registry.Actor{Kind: "agent", Name: "test"}, fmt.Sprintf("o/r#%d", i+1)
		update(func(reg registry.Registry) (registry.Registry, error) {
			tx.SnapshotSeq = reg.Seq
			next, _, err := registry.Reserve(reg, tx, false, at, registry.DefaultOptions())
			return next, err
		})
		if err := c.RecordWrites(ctx, tx.ID, 1, []coord.Write{{Address: writtenAddresses(tx)[0], Action: "create", RollbackClass: "reversible", Outcome: "applied"}}); err != nil {
			t.Fatal(err)
		}
		path := []registry.Status{registry.Applying, registry.Applied, registry.Committed, registry.Landed}
		if tx.ID == "GAVEUP" {
			path = []registry.Status{registry.Aborted}
		}
		for _, to := range path {
			update(func(reg registry.Registry) (registry.Registry, error) {
				return registry.Advance(reg, tx.ID, 1, to, at, registry.DefaultOptions())
			})
		}
	}
	update(func(reg registry.Registry) (registry.Registry, error) {
		return registry.Prune(reg, at.Add(time.Second), registry.Options{}), nil
	})
	if reg, _, err := c.Load(ctx); err != nil || len(reg.Txs) != 0 || reg.Floor != reg.Seq {
		t.Fatalf("%+v, %v", reg, err)
	}
	return c
}

// A command that is given a transaction that the registry has forgotten knows
// it all the same.
func TestCommandsKnowForgottenTransactions(t *testing.T) {
	now := time.Now()
	c := forgottenLog(t, now.Add(-20*24*time.Hour))

	// A landing that is run again finds that it is done, by either name.
	for _, opt := range []LandOptions{{TxID: "X"}, {PRRef: "o/r#1"}} {
		opt.Coordinator = c
		if rep, err := Land(ctx, opt); err != nil || rep.Result != report.OK || rep.Transaction.ID != "X" || rep.Transaction.Status != "LANDED" {
			t.Errorf("land %q %q: %+v, %v", opt.TxID, opt.PRRef, rep, err)
		}
	}
	for _, tt := range []struct {
		opt  LandOptions
		want string
	}{
		{LandOptions{TxID: "GAVEUP"}, "is ABORTED"},
		{LandOptions{PRRef: "o/r#3"}, "none landed in the last 30 days"},
		{LandOptions{PRRef: "o/r#9"}, "nothing is left to do"},
		{LandOptions{TxID: "NONE"}, "no transaction NONE"},
		// Too long ago to be looked for. Nothing is wrong with that, and the
		// error says so.
		{LandOptions{PRRef: "o/r#1", Now: func() time.Time { return now.Add(11 * 24 * time.Hour) }}, "nothing is left to do"},
	} {
		tt.opt.Coordinator = c
		if _, err := Land(ctx, tt.opt); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("land %q %q: %v, want %q", tt.opt.TxID, tt.opt.PRRef, err, tt.want)
		}
	}

	for id, want := range map[string]string{"X": "has ended, it is LANDED: there is nothing to recover", "GAVEUP": "it is ABORTED", "NONE": "no transaction NONE"} {
		for _, opt := range []RecoverOptions{{}, {Show: true}, {Release: true}} {
			opt.Coordinator, opt.TxID, opt.Dir = c, id, t.TempDir()
			if _, err := Recover(ctx, opt); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("recover %s: %v, want %q", id, err, want)
			}
		}
	}

	rollback := func(c coord.Coordinator, id string) (report.Report, error) {
		return Rollback(ctx, RollbackOptions{Coordinator: c, TxID: id, AutoApprove: true, Actor: registry.Actor{Kind: "agent", Name: "test"}})
	}
	rep, err := rollback(c, "X")
	if dep := finding(rep, "DEPENDENT_TX"); err != nil || rep.Result != report.Blocked || len(dep.ConflictsWith) != 1 ||
		dep.ConflictsWith[0] != (report.TxRef{Tx: "READER", Status: "LANDED", PRRef: "o/r#2"}) {
		t.Errorf("rollback: %+v %+v, %v", rep, rep.Findings, err)
	}
	for id, want := range map[string]string{"GAVEUP": "was given up", "NONE": "no transaction NONE"} {
		if _, err := rollback(c, id); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("rollback %s: %v, want %q", id, err, want)
		}
	}
	// If a record is gone, nobody can say what it depended on, also if it was
	// one that did not matter.
	for _, lost := range []string{"READER", "OTHER"} {
		rep, err := rollback(incompleteLog{c, lost}, "X")
		if f := finding(rep, "UNSUPPORTED"); err != nil || rep.Result != report.Unsupported || !f.Blocking || !strings.Contains(f.Message, "records were deleted") {
			t.Errorf("rollback without the record of %s: %+v %+v, %v", lost, rep, rep.Findings, err)
		}
	}
}

// A registry that forgets at once changes nothing about what commands find.
func TestApplyAndRollBackWithAForgetfulRegistry(t *testing.T) {
	f := newApplyFixture(t)
	began := time.Now()
	apply := func(branch string) string {
		t.Helper()
		opt := f.options(branch)
		opt.Registry = forgetsAtOnce
		rep := f.apply(opt)
		if rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.Status != "COMMITTED" {
			t.Fatalf("apply %s: %+v %+v", branch, rep, rep.Findings)
		}
		return rep.Transaction.ID
	}
	land := func(branch, id string) {
		t.Helper()
		f.run(f.repo, "git", "merge", "-q", "--no-edit", branch)
		f.land(LandOptions{TxID: id})
	}
	known := func(want ...string) {
		t.Helper()
		var got []string
		for _, tx := range f.txs() {
			got = append(got, tx.ID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("the registry has %v, want %v", got, want)
		}
	}
	x := apply("d")
	land("d", x)
	f.branch("r1", map[string]string{"r1.tf": `resource "terraform_data" "r1" { input = terraform_data.d.output }`})
	reader := apply("r1")
	known(reader)
	land("r1", reader)
	other := apply("e")
	known(other)

	// The transaction that read what X wrote is forgotten, and in the way.
	opt := f.rollbackOptions(x)
	opt.Registry = forgetsAtOnce
	rep := f.rollback(opt)
	if dep := finding(rep, "DEPENDENT_TX"); rep.Result != report.Blocked || len(dep.ConflictsWith) != 1 ||
		dep.ConflictsWith[0] != (report.TxRef{Tx: reader, Status: "LANDED", PRRef: "o/r#r1"}) ||
		!slices.Equal(dep.NextActions[0].Command, []string{"tfbraid", "rollback", reader}) {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}

	// An ID that has ended is not begun again.
	again := f.options("a")
	again.Registry, again.TxID = forgetsAtOnce, x
	if _, err := Apply(ctx, again); !errors.Is(err, registry.ErrNotFound) || !strings.Contains(err.Error(), "cannot be continued") {
		t.Errorf("err = %v", err)
	}
	known(other)

	// Without dependents, a forgotten transaction is rolled back like any.
	opt.TxID = reader
	undone := f.rollback(opt)
	if undone.Result != report.OK || undone.Transaction.Status != "COMMITTED" || undone.Rollback.Restored != 1 || undone.Rollback.Differing != 0 || f.digest("r1") != "" {
		t.Fatalf("%+v %+v", undone, undone.Findings)
	}
	f.run(f.repo, "git", "merge", "-q", "--ff-only", undone.Rollback.RevertCommit)
	f.land(LandOptions{TxID: undone.Transaction.ID})
	// Now the one that depended is undone, and nothing is in the way of X. The
	// next apply makes the registry forget that rollback as well.
	third := apply("a")
	known(other, third)
	opt.TxID = x
	last := f.rollback(opt)
	if last.Result != report.OK || last.Rollback.Restored != 1 || !strings.Contains(f.state(), "d=d0") {
		t.Fatalf("%+v %+v, %s", last, last.Findings, f.state())
	}
	known(other, third, last.Transaction.ID)

	// Everything that landed counts for the rates.
	txs, err := f.c.Transactions(ctx, began)
	if err != nil {
		t.Fatal(err)
	}
	e := metrics.Compute(began, time.Now(), f.attempts(), txs, nil)
	if c, r := e.Kinds["change"].Rates.DriftRepair, e.Kinds["rollback"].Rates.DriftRepair; c.Denominator != 2 || r.Denominator != 1 {
		t.Errorf("landed: %+v changes, %+v rollbacks, want 2 and 1", c, r)
	}
}

// What the registry forgot while a plan was made could have been in its way.
// Apply and rollback plan again, on a snapshot that is newer than that.
func TestPlannedAgainWhenTheRegistryForgets(t *testing.T) {
	f := newApplyFixture(t)
	// Somebody else lands while the head is planned, a number of times, and
	// is forgotten at once. It writes d, which is not in the way.
	forgets := func(times int) *onLog {
		n := 0
		return &onLog{text: "planning head", do: func() {
			if n++; n > times {
				return
			}
			f.another(newID(time.Now()), registry.Applying, registry.Applied, registry.Committed, registry.Landed)
			if _, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
				return registry.Prune(reg, time.Now().Add(time.Second), registry.Options{}), nil
			}); err != nil {
				t.Error(err)
			}
		}}
	}
	last := func() coord.Attempt { all := f.attempts(); return all[len(all)-1] }

	opt := f.options("e")
	opt.Log = forgets(maxStale)
	if rep := f.apply(opt); rep.Result != report.Blocked || rep.Findings[0].Code != "STALE_SNAPSHOT" || !strings.Contains(f.state(), "e=e0") {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	opt.Log = forgets(maxStale - 1)
	rep := f.apply(opt)
	if rep.Result != report.OK || last().Replans != maxStale-1 || !strings.Contains(f.state(), "e=e1") {
		t.Fatalf("%+v %+v %+v", rep, rep.Findings, last())
	}
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "e")
	f.land(LandOptions{TxID: rep.Transaction.ID})

	back := f.rollbackOptions(rep.Transaction.ID)
	back.Log = forgets(maxStale - 1)
	if rep := f.rollback(back); rep.Result != report.OK || last().Replans != maxStale-1 || !strings.Contains(f.state(), "e=e0") {
		t.Fatalf("%+v %+v %+v", rep, rep.Findings, last())
	}
}

// Reconcile puts a difference down to a transaction that the registry has
// forgotten since the last verified position.
func TestReconcileNamesAForgottenCause(t *testing.T) {
	f := newApplyFixture(t)
	opt := f.options("d")
	opt.Registry = forgetsAtOnce
	x := f.apply(opt).Transaction.ID
	f.land(LandOptions{TxID: x, Unmerged: true}) // landed, and never merged
	opt = f.options("e")
	opt.Registry = forgetsAtOnce
	f.apply(opt)
	if n := len(f.txs()); n != 1 {
		t.Fatalf("the registry has %d transactions", n)
	}

	causes := func(rep report.Report) string {
		var out []string
		for _, f := range rep.Findings {
			if f.Cause != nil {
				out = append(out, f.Code+" "+strings.Join(f.Addresses, ",")+" "+f.Cause.Kind+" "+f.Cause.Tx)
			}
		}
		return strings.Join(out, "; ")
	}
	reality := &fakeReality{drifted: []string{"terraform_data.b"}}
	run := func(c coord.Coordinator) report.Report {
		t.Helper()
		rep, err := Reconcile(ctx, ReconcileOptions{Dir: f.root, Base: "main", Engine: f.bin, Coordinator: c, DryRun: true, Registry: forgetsAtOnce, fake: reality})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	// The history has every candidate, so what none of them touched was
	// changed from outside.
	if got, want := causes(run(f.c)), "CONFIG_DRIFT terraform_data.d transaction "+x+"; STATE_DRIFT terraform_data.b outside "; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// Without its record nobody can tell.
	if got, want := causes(run(incompleteLog{f.c, x})), "CONFIG_DRIFT terraform_data.d unknown ; STATE_DRIFT terraform_data.b unknown "; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// A run that repairs reserves, and forgets as well. The next one starts
	// from the position that this one verified.
	reality.refreshed = seen("seen-outside", "b")
	rep := f.reconcile(ReconcileOptions{Engine: f.bin, Registry: forgetsAtOnce, fake: reality})
	if v := f.verifications(); rep.Reconciliation.Repaired != 1 || len(v) != 1 || !slices.Equal(v[0].Transactions, []string{x}) || v[0].ByOutside != 1 {
		t.Errorf("%+v, %+v", rep.Reconciliation, v)
	}
	if got, want := causes(run(f.c)), "CONFIG_DRIFT terraform_data.d outside ; STATE_DRIFT terraform_data.b outside "; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// After an apply whose state the backend did not take, the transaction is
// APPLIED until its lease has run out. Until then recover changes nothing and
// says to wait, with the time; from then on it takes the transaction.
func TestRecoverSaysToWaitForTheLease(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	limits := registry.DefaultOptions()
	tx := registry.Tx{ID: "HELD", Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "test"}, Claims: []footprint.Claim{claim("w", "addr:t.d")}}
	if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		tx.SnapshotSeq = reg.Seq
		next, _, err := registry.Reserve(reg, tx, false, at, limits)
		for _, to := range []registry.Status{registry.Applying, registry.Applied} {
			if err == nil {
				next, err = registry.Advance(next, tx.ID, 1, to, at, limits)
			}
		}
		return next, err
	}); err != nil {
		t.Fatal(err)
	}
	until := at.Add(limits.Lease).Format(time.RFC3339)
	for _, opt := range []RecoverOptions{{}, {Show: true}, {Release: true}} {
		opt.Coordinator, opt.TxID, opt.Dir = c, tx.ID, t.TempDir()
		opt.Now = func() time.Time { return at.Add(limits.Lease - time.Second) }
		_, err := Recover(ctx, opt)
		for _, want := range []string{"transaction HELD is APPLIED: there is nothing to recover yet", "when its lease runs out, at " + until, "Wait until then, and run recover again"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("recover %+v before the lease is over: %v, want %q", opt, err, want)
			}
		}
	}
	reg, _, err := c.Load(ctx)
	if found, _ := reg.Find(tx.ID); err != nil || found.Status != registry.Applied {
		t.Fatalf("the transaction is %s, %v", found.Status, err)
	}
	// When the time has passed, the same command takes it.
	rep, err := Recover(ctx, RecoverOptions{Coordinator: c, TxID: tx.ID, Dir: t.TempDir(), Show: true, Now: func() time.Time { return at.Add(limits.Lease + time.Second) }})
	if err != nil || rep.Transaction == nil || rep.Transaction.Status != "QUARANTINED" {
		t.Errorf("recover -show after the lease is over: %+v, %v", rep, err)
	}
}
