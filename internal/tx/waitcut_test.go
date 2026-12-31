package tx

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// An apply or a rollback that may wait does not wait where a QUARANTINED
// transaction is in its way: only recover moves that one. The answer comes
// at once, blocked, with the conflict and recover as its first next action,
// and no place in the queue is kept. That is so where such a transaction is
// the only one in the way, and where another one that moves by itself is in
// the way as well: when that one had landed, the QUARANTINED one would still
// be there. A lease that has run out counts as the reservation sees it.
//
// Each case has an hour to wait and an hour between two questions, and a
// clock that the test moves: a run that waited would not come back.
func TestNothingIsWaitedForBehindAQuarantinedTransaction(t *testing.T) {
	t0 := time.Date(2026, 12, 31, 3, 0, 0, 0, time.UTC)
	limits := registry.DefaultOptions()
	late := t0.Add(limits.Lease + time.Minute)
	actor := registry.Actor{Kind: "agent", Name: "test"}
	recoverCut := report.Action{Action: "recover", Command: []string{"tfbraid", "recover", "CUT"}}
	for _, tt := range []struct {
		name   string
		stored bool // QUARANTINED in the registry, and not only a lease that ran out
		pr     string
		claims []string
		by     []report.TxRef
		next   []report.Action
	}{
		{"only a quarantined one", true, "o/r#9", []string{"addr:t.a", "addr:t.c"},
			[]report.TxRef{{Tx: "CUT", Status: "QUARANTINED", PRRef: "o/r#1"}},
			[]report.Action{recoverCut, {Action: "wait", AfterTx: []string{"CUT"}}}},
		{"only one whose lease has run out", false, "o/r#9", []string{"addr:t.a"},
			[]report.TxRef{{Tx: "CUT", Status: "QUARANTINED", PRRef: "o/r#1"}},
			[]report.Action{recoverCut, {Action: "wait", AfterTx: []string{"CUT"}}}},
		{"a quarantined one of the pull request that asks", true, "o/r#1", []string{"addr:t.a"},
			[]report.TxRef{{Tx: "CUT", Status: "QUARANTINED", PRRef: "o/r#1"}},
			[]report.Action{recoverCut}},
		{"a quarantined one and one that moves", true, "o/r#9", []string{"addr:t.a", "addr:t.b"},
			[]report.TxRef{{Tx: "CUT", Status: "QUARANTINED", PRRef: "o/r#1"}, {Tx: "LIVE", Status: "COMMITTED", PRRef: "o/r#2"}},
			[]report.Action{recoverCut, {Action: "wait", AfterTx: []string{"CUT", "LIVE"}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := logOf(t)
			cutAndLive(t, c, t0, limits, tt.stored, late)
			before := loaded(t, c)
			var log strings.Builder
			opt := ApplyOptions{
				PlanOptions: PlanOptions{Coordinator: c, Now: func() time.Time { return late }, PRRef: tt.pr, Log: &log},
				Actor:       actor, Wait: time.Hour, Poll: time.Hour, Registry: limits,
			}
			rep, m, ended, again, err := asks(t, opt, tt.claims)
			if err != nil || !ended || again {
				t.Fatalf("ended %v, again %v, %v", ended, again, err)
			}
			if rep.Result != report.Blocked || rep.ExitCode() != 3 || rep.Transaction.ID != "ASKS" || rep.Transaction.Status != "ABORTED" || len(rep.Findings) != 1 {
				t.Fatalf("%+v %+v", rep, rep.Findings)
			}
			fd := rep.Findings[0]
			if fd.Code != "WRITE_WRITE" || !fd.Blocking || !reflect.DeepEqual(fd.ConflictsWith, tt.by) || !reflect.DeepEqual(fd.NextActions, tt.next) ||
				!strings.Contains(fd.Message, "Transaction CUT is QUARANTINED") || !strings.Contains(fd.Message, `"tfbraid recover CUT"`) {
				t.Errorf("%+v", fd)
			}
			if !strings.Contains(log.String(), `not waiting: transaction CUT is QUARANTINED, which no waiting ends; "tfbraid recover" does`) ||
				strings.Contains(log.String(), "waiting for") {
				t.Errorf("the log:\n%s", log.String())
			}
			if m.a.Queued != 0 || !m.queued.IsZero() {
				t.Errorf("time in the queue: %s, since %s", m.a.Queued, m.queued)
			}
			// Nothing is reserved and nothing queued. Where the lease had
			// run out, the registry now says what that means, and no more.
			after := loaded(t, c)
			if len(after.Tickets) != 0 {
				t.Errorf("a place in the queue is kept: %+v", after.Tickets)
			}
			if _, ok := after.Find("ASKS"); ok || len(after.Txs) != len(before.Txs) {
				t.Errorf("transactions: %+v", after.Txs)
			}
			if cut, _ := after.Find("CUT"); cut.Status != registry.Quarantined {
				t.Errorf("CUT is %s", cut.Status)
			}
			if tt.stored && !reflect.DeepEqual(after.Txs, before.Txs) {
				t.Errorf("the registry changed:\n%+v\n%+v", before.Txs, after.Txs)
			}
		})
	}

	// Without a time to wait the answer is the same, as it was.
	t.Run("without -wait", func(t *testing.T) {
		c := logOf(t)
		cutAndLive(t, c, t0, limits, true, late)
		opt := ApplyOptions{PlanOptions: PlanOptions{Coordinator: c, Now: func() time.Time { return late }, PRRef: "o/r#9"}, Actor: actor, Poll: time.Hour, Registry: limits}
		rep, _, ended, _, err := asks(t, opt, []string{"addr:t.a", "addr:t.b"})
		if err != nil || !ended || rep.Result != report.Blocked || rep.Transaction.Status != "ABORTED" ||
			!reflect.DeepEqual(rep.Findings[0].NextActions, []report.Action{recoverCut, {Action: "wait", AfterTx: []string{"CUT", "LIVE"}}}) {
			t.Fatalf("%+v %+v, %v", rep, rep.Findings, err)
		}
	})

	// One that moves by itself is waited for as before, with a place in the
	// queue, for all of the time.
	t.Run("only one that moves is waited for", func(t *testing.T) {
		c := logOf(t)
		cutAndLive(t, c, t0, limits, true, late)
		now := late
		queued := 0
		log := &onLog{text: "waiting for", do: func() {
			queued = len(loaded(t, c).Tickets)
			now = now.Add(20 * time.Minute)
		}}
		opt := ApplyOptions{
			PlanOptions: PlanOptions{Coordinator: c, Now: func() time.Time { return now }, PRRef: "o/r#9", Log: log},
			Actor:       actor, Wait: time.Hour, Poll: time.Millisecond, Registry: limits,
		}
		rep, m, ended, _, err := asks(t, opt, []string{"addr:t.b"})
		if err != nil || !ended || rep.Result != report.Blocked || rep.Transaction.Status != "ABORTED" ||
			!reflect.DeepEqual(rep.Findings[0].NextActions[0], report.Action{Action: "wait", AfterTx: []string{"LIVE"}}) {
			t.Fatalf("%+v %+v, %v", rep, rep.Findings, err)
		}
		if queued != 1 || m.a.Queued != time.Hour || strings.Contains(log.all.String(), "not waiting") {
			t.Errorf("queued %d, for %s:\n%s", queued, m.a.Queued, log.all.String())
		}
		if after := loaded(t, c); len(after.Tickets) != 0 {
			t.Errorf("a place in the queue is kept: %+v", after.Tickets)
		}
	})

	// The holder falls silent while the run waits for it: from the question
	// that finds it QUARANTINED on, nothing is waited for, and the place
	// that the run had is given up in that same step. The time that it did
	// wait counts.
	t.Run("the one that is waited for is cut off", func(t *testing.T) {
		c := logOf(t)
		cutAndLive(t, c, t0, limits, false, late)
		now := t0.Add(time.Minute)
		queued := 0
		log := &onLog{text: "waiting for", do: func() {
			queued = len(loaded(t, c).Tickets)
			now = late
		}}
		opt := ApplyOptions{
			PlanOptions: PlanOptions{Coordinator: &noLeaving{Coordinator: c}, Now: func() time.Time { return now }, PRRef: "o/r#9", Log: log},
			Actor:       actor, Wait: time.Hour, Poll: time.Millisecond, Registry: limits,
		}
		rep, m, ended, _, err := asks(t, opt, []string{"addr:t.a"})
		if err != nil || !ended || rep.Result != report.Blocked || rep.Transaction.Status != "ABORTED" ||
			!reflect.DeepEqual(rep.Findings[0].NextActions, []report.Action{recoverCut, {Action: "wait", AfterTx: []string{"CUT"}}}) {
			t.Fatalf("%+v %+v, %v", rep, rep.Findings, err)
		}
		if queued != 1 || m.a.Queued != late.Sub(t0.Add(time.Minute)) || !m.queued.IsZero() ||
			strings.Count(log.all.String(), "waiting for") != 1 || !strings.Contains(log.all.String(), "not waiting: transaction CUT is QUARANTINED") {
			t.Errorf("queued %d, for %s:\n%s", queued, m.a.Queued, log.all.String())
		}
		after := loaded(t, c)
		if cut, _ := after.Find("CUT"); len(after.Tickets) != 0 || cut.Status != registry.Quarantined {
			t.Errorf("after: %+v", after)
		}
	})
}

// noLeaving is a coordinator that refuses a write that only takes a place out of
// the queue: the reservation that finds nothing to wait for has to give the
// place up itself, in its own step.
type noLeaving struct{ coord.Coordinator }

func (k *noLeaving) Swap(ctx context.Context, v coord.Version, next registry.Registry) error {
	now, _, err := k.Coordinator.Load(ctx)
	if err != nil {
		return err
	}
	if len(next.Tickets) < len(now.Tickets) && reflect.DeepEqual(next.Txs, now.Txs) {
		return context.DeadlineExceeded
	}
	return k.Coordinator.Swap(ctx, v, next)
}

// cutAndLive stores two transactions of others: CUT, which began to apply a and
// fell silent, and LIVE, which is COMMITTED and holds b until it has landed.
// With stored, the registry says already that CUT is QUARANTINED, as it is
// at the time late.
func cutAndLive(t *testing.T, c coord.Coordinator, t0 time.Time, limits registry.Options, stored bool, late time.Time) {
	t.Helper()
	actor := registry.Actor{Kind: "human", Name: "mallory"}
	_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		for _, tx := range []registry.Tx{
			{ID: "CUT", Kind: "change", Actor: actor, PRRef: "o/r#1", Claims: []footprint.Claim{claim("w", "addr:t.a")}},
			{ID: "LIVE", Kind: "change", Actor: actor, PRRef: "o/r#2", Claims: []footprint.Claim{claim("w", "addr:t.b")}},
		} {
			var err error
			if reg, _, err = registry.Reserve(reg, tx, false, t0, limits); err != nil {
				return reg, err
			}
			steps := []registry.Status{registry.Applying}
			if tx.ID == "LIVE" {
				steps = append(steps, registry.Applied, registry.Committed)
			}
			for _, to := range steps {
				if reg, err = registry.Advance(reg, tx.ID, 1, to, t0, limits); err != nil {
					return reg, err
				}
			}
		}
		if stored {
			reg = registry.Expire(reg, late)
		}
		return reg, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// asks reserves the given keys for a transaction ASKS as an apply does once
// its plan is made, and returns what the attempt has of it.
func asks(t *testing.T, opt ApplyOptions, keys []string) (report.Report, *measured, bool, bool, error) {
	t.Helper()
	tx := registry.Tx{ID: "ASKS", Kind: "change", Actor: opt.Actor, PRRef: opt.PRRef}
	rep := report.New("apply", opt.now())
	rep.Transaction = &report.Transaction{ID: tx.ID, Status: "PLANNED"}
	for _, key := range keys {
		tx.Claims = append(tx.Claims, claim("w", key))
		rep.Writes = append(rep.Writes, report.Write{Address: strings.TrimPrefix(key, "addr:")})
	}
	m := opt.measure()
	done := make(chan struct{})
	var ended, again bool
	var err error
	go func() {
		defer close(done)
		_, ended, again, err = opt.reserveOrQueue(ctx, &rep, m, &prepared{}, true, func() string { return tx.ID },
			func(reg registry.Registry) (registry.Registry, registry.Decision, error) {
				tx.SnapshotSeq = reg.Seq
				return opt.reserveIn(reg, tx, registry.Reserve)
			}, nil)
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the reservation waits")
	}
	if rep.Findings != nil {
		slices.SortFunc(rep.Findings, func(a, b report.Finding) int { return strings.Compare(a.Code, b.Code) })
	}
	return rep, m, ended, again, err
}

// The whole of an apply and of a rollback with -wait, with a QUARANTINED
// transaction in the way: each ends blocked at once, with nothing applied,
// no place in the queue, and no time in it. With a minute to wait and a
// minute between two questions, a run that waited would say so in the log.
func TestWaitEndsAtOnceBehindAQuarantinedTransaction(t *testing.T) {
	f := newApplyFixture(t)
	// As in TestRollbackWaitsForWhatIsInItsWay: a later change uses a local
	// value that the rollback changes, so it is in the way of the rollback
	// without depending on it.
	f.branch("l", map[string]string{"l.tf": "locals { l = \"v1\" }\nresource \"terraform_data\" \"g\" { input = local.l }"})
	x := f.appliedAndLanded("l")
	f.branch("h", map[string]string{"h.tf": `resource "terraform_data" "h" { input = local.l }`})
	user := f.apply(f.options("h"))
	if user.Result != report.OK {
		t.Fatalf("%+v %+v", user, user.Findings)
	}
	state := f.state()
	recoverCut := []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", "CUT"}}, {Action: "wait", AfterTx: []string{"CUT"}}}

	t.Run("apply", func(t *testing.T) {
		f.busy("CUT", "o/r#cut", claim("w", "addr:terraform_data.d"))
		f.cutOff("CUT")
		for _, mixed := range []bool{false, true} {
			if mixed {
				// OTHER is being applied and has d as well. It moves by
				// itself, and nothing is waited for all the same.
				f.busy("OTHER", "o/r#other", claim("w", "addr:terraform_data.d"))
			}
			seen := len(f.attempts())
			var log strings.Builder
			opt := f.options("d")
			opt.Wait, opt.Poll, opt.Log = time.Minute, time.Minute, &log
			rep := f.apply(opt)
			fd := finding(rep, "WRITE_WRITE")
			if rep.Result != report.Blocked || rep.ExitCode() != 3 || rep.Transaction.Status != "ABORTED" || len(fd.ConflictsWith) == 0 || fd.ConflictsWith[0].Tx != "CUT" {
				t.Fatalf("mixed %v: %+v %+v", mixed, rep, rep.Findings)
			}
			want := recoverCut
			if mixed {
				want = []report.Action{recoverCut[0], {Action: "wait", AfterTx: []string{"CUT", "OTHER"}}}
			}
			if got := fd.NextActions[:min(2, len(fd.NextActions))]; !reflect.DeepEqual(got, want) {
				t.Errorf("mixed %v: next actions %+v, want %+v first", mixed, fd.NextActions, want)
			}
			if !strings.Contains(log.String(), "not waiting: transaction CUT is QUARANTINED") || strings.Contains(log.String(), "waiting for") {
				t.Errorf("mixed %v: the log:\n%s", mixed, log.String())
			}
			if reg := loaded(t, f.c); len(reg.Tickets) != 0 || f.status(rep.Transaction.ID) != "" || f.status("CUT") != registry.Quarantined {
				t.Errorf("mixed %v: the registry: %+v", mixed, reg)
			}
			if all := f.attempts(); len(all) != seen+1 || all[seen].Outcome != coord.AttemptBlocked || all[seen].Queued != 0 || all[seen].Applying != 0 {
				t.Errorf("mixed %v: attempts %+v", mixed, all[seen:])
			}
			if got := f.state(); got != state {
				t.Errorf("mixed %v: state: %s", mixed, got)
			}
		}
	})

	t.Run("rollback", func(t *testing.T) {
		cut := user.Transaction.ID
		f.cutOff(cut)
		seen := len(f.attempts())
		var log strings.Builder
		opt := f.rollbackOptions(x)
		opt.Wait, opt.Poll, opt.Log = time.Minute, time.Minute, &log
		rep := f.rollback(opt)
		if rep.Transaction == nil {
			t.Fatalf("%+v %+v", rep, rep.Findings)
		}
		fd := finding(rep, "CONFIG_SYMBOL")
		if rep.Result != report.Blocked || rep.ExitCode() != 3 || rep.Transaction.Status != "ABORTED" || len(fd.ConflictsWith) != 1 || fd.ConflictsWith[0].Tx != cut ||
			len(fd.NextActions) == 0 || !reflect.DeepEqual(fd.NextActions[0], report.Action{Action: "recover", Command: []string{"tfbraid", "recover", cut}}) ||
			finding(rep, "DEPENDENT_TX").Code != "" {
			t.Fatalf("%+v %+v", rep, rep.Findings)
		}
		if !strings.Contains(log.String(), "not waiting: transaction "+cut+" is QUARANTINED") || strings.Contains(log.String(), "waiting for") {
			t.Errorf("the log:\n%s", log.String())
		}
		if reg := loaded(t, f.c); len(reg.Tickets) != 0 || f.status(x) != registry.Landed || f.status(cut) != registry.Quarantined {
			t.Errorf("the registry: %+v", reg)
		}
		if all := f.attempts(); len(all) != seen+1 || all[seen].Outcome != coord.AttemptBlocked || all[seen].Queued != 0 {
			t.Errorf("attempts %+v", all[seen:])
		}
		if got := f.state(); got != state {
			t.Errorf("state: %s", got)
		}
	})
}
