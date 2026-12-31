package tx

import (
	"context"
	"errors"
	"fmt"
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

// modeScene is a log in which changes land, and reconcile judges.
type modeScene struct {
	t *testing.T
	c coord.Coordinator
	n int // the transactions there were
	// outside is how many differences every run puts down to a change from
	// outside.
	outside int
}

var judged = time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)

func newModeScene(t *testing.T) *modeScene {
	t.Helper()
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &modeScene{t: t, c: c}
}

func (s *modeScene) id(n int) string { return fmt.Sprintf("T%04d", n) }

// land lets n changes land at a time, and the registry forget what ended a
// day before it.
func (s *modeScene) land(n int, at time.Time) {
	s.t.Helper()
	limits := registry.DefaultOptions()
	if _, err := coord.Update(ctx, s.c, func(reg registry.Registry) (registry.Registry, error) {
		for i := range n {
			id, d := s.id(s.n+i+1), registry.Decision{}
			tx := registry.Tx{ID: id, Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "a"}, SnapshotSeq: reg.Seq, Claims: []footprint.Claim{claim("w", "addr:t."+id)}}
			var err error
			if reg, d, err = registry.Reserve(reg, tx, false, at, limits); err != nil || d.Outcome != registry.Granted {
				return reg, fmt.Errorf("%+v, %w", d, err)
			}
			for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed, registry.Landed} {
				if reg, err = registry.Advance(reg, id, 1, to, at, limits); err != nil {
					return reg, err
				}
			}
		}
		return reg, nil
	}); err != nil {
		s.t.Fatal(err)
	}
	s.n += n
}

// forget takes out of the registry all that has ended.
func (s *modeScene) forget() {
	s.t.Helper()
	for {
		reg, err := coord.Update(ctx, s.c, func(reg registry.Registry) (registry.Registry, error) {
			return registry.Prune(reg, judged.Add(time.Hour), forgetsAtOnce), nil
		})
		if err != nil {
			s.t.Fatal(err)
		}
		if len(reg.Txs) == 0 {
			return
		}
	}
}

func (s *modeScene) reg() registry.Registry {
	s.t.Helper()
	reg, _, err := s.c.Load(ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	return reg
}

// judge is the end of a run of reconcile that began at the position of now and
// put a difference down to the given transactions.
func (s *modeScene) judge(opt ReconcileOptions, causes ...string) (report.Report, error) {
	s.t.Helper()
	if opt.Coordinator == nil {
		opt.Coordinator = s.c
	}
	verified, err := s.c.Verifications(ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	own := coord.Verification{Seq: s.reg().Seq, CommitSHA: "c0ffee", ByTransaction: len(causes), ByOutside: s.outside, Transactions: causes, At: judged}
	if !opt.DryRun {
		if _, err := recordVerification(ctx, s.c, own); err != nil {
			s.t.Fatal(err)
		}
	}
	rep := report.New("reconcile", judged)
	err = opt.judge(ctx, &rep, judged, verified, own)
	return rep, err
}

func (s *modeScene) want(rep report.Report, err error, effective, result string, blocking bool) report.Finding {
	s.t.Helper()
	f := finding(rep, "STRICT_MODE")
	if err != nil || rep.Mode == nil || rep.Mode.Effective != effective || rep.Result != result || f.Blocking != blocking || (f.Code != "") != (effective == "strict") {
		s.t.Fatalf("%v, %+v, %+v", err, rep, rep.Mode)
	}
	return f
}

func TestReconcileSwitchesToStrictMode(t *testing.T) {
	for _, forgotten := range []bool{false, true} {
		t.Run(fmt.Sprintf("forgotten %t", forgotten), func(t *testing.T) {
			s := newModeScene(t)
			s.land(99, judged.Add(-3*24*time.Hour))
			if forgotten {
				s.forget()
			}
			rep, err := s.judge(ReconcileOptions{}, "T0007")
			s.want(rep, err, "aggressive", report.OK, false)
			if d := rep.Mode.Current; d == nil || d.Landed != 99 || d.Drifted != 1 || s.reg().Version == registry.ModeVersion {
				t.Fatalf("one below: %+v", d)
			}
			s.land(1, judged.Add(-time.Hour))
			if forgotten {
				s.forget()
			}
			rep, err = s.judge(ReconcileOptions{})
			f := s.want(rep, err, "strict", report.NeedsAttention, true)
			if rep.ExitCode() != 4 || !strings.Contains(f.Message, "Of the 100 changes") || !slices.Equal(f.NextActions[0].Command, []string{"tfbraid", "mode", "aggressive", "-actor", "human:<name>", "-reason", "<why>"}) {
				t.Errorf("%+v", f)
			}
			last := rep.Mode.LastChange
			if last == nil || last.To != "strict" || last.Actor != "system:tfbraid reconcile" || last.Drift.Landed != 100 || last.Drift.Drifted != 1 ||
				!slices.Equal(last.Drift.Causes, []string{"T0007"}) {
				t.Errorf("%+v", last)
			}
			reg := s.reg()
			if mode, err := reg.Mode(); err != nil || mode != registry.Strict || len(reg.ModeChanges) != 1 {
				t.Fatalf("%q, %v", mode, err)
			}
			// It stays, says so, and needs the history no more.
			rep, err = s.judge(ReconcileOptions{Coordinator: noHistory{s.c}})
			s.want(rep, err, "strict", report.OK, false)
			if len(s.reg().ModeChanges) != 1 {
				t.Error("it was switched again")
			}
		})
	}
}

// The differences that reconcile puts down to a change from outside are for
// the export only: with none and with very many of them, the switch comes at
// the same run and by the same numbers.
func TestOutsideDoesNotDecideStrictMode(t *testing.T) {
	for _, outside := range []int{0, 1_000_000} {
		t.Run(fmt.Sprint(outside, " from outside"), func(t *testing.T) {
			s := newModeScene(t)
			s.outside = outside
			s.land(99, judged.Add(-3*24*time.Hour))
			rep, err := s.judge(ReconcileOptions{})
			s.want(rep, err, "aggressive", report.OK, false)
			if d := rep.Mode.Current; d == nil || d.Landed != 99 || d.Drifted != 0 {
				t.Fatalf("no transaction at fault: %+v", d)
			}
			s.land(1, judged.Add(-2*time.Hour))
			rep, err = s.judge(ReconcileOptions{})
			s.want(rep, err, "aggressive", report.OK, false)
			if d := rep.Mode.Current; d == nil || d.Landed != 100 || d.Drifted != 0 {
				t.Fatalf("enough landed, none at fault: %+v", d)
			}
			s.land(1, judged.Add(-time.Hour))
			rep, err = s.judge(ReconcileOptions{}, "T0007")
			s.want(rep, err, "aggressive", report.OK, false)
			if d := rep.Mode.Current; d == nil || d.Landed != 101 || d.Drifted != 1 {
				t.Fatalf("a rate just below: %+v", d)
			}
			s.land(1, judged.Add(-time.Hour))
			rep, err = s.judge(ReconcileOptions{}, "T0008")
			s.want(rep, err, "strict", report.NeedsAttention, true)
			if last := rep.Mode.LastChange; last == nil || last.Drift.Landed != 102 || last.Drift.Drifted != 2 || !slices.Equal(last.Drift.Causes, []string{"T0007", "T0008"}) {
				t.Errorf("the switch: %+v", last)
			}
			verified, err := s.c.Verifications(ctx)
			if err != nil || len(verified) != 4 || verified[3].ByOutside != outside {
				t.Errorf("recorded: %+v, %v", verified, err)
			}
		})
	}
}

// noHistory is a coordinator whose history cannot be read.
type noHistory struct{ coord.Coordinator }

func (noHistory) Transactions(context.Context, time.Time) ([]registry.Tx, error) {
	return nil, errors.New("the history was read")
}

func TestReconcileReadsTheHistoryOnlyWhenItMust(t *testing.T) {
	s := newModeScene(t)
	s.land(49, judged.Add(-3*24*time.Hour)) // 98 positions
	s.forget()
	rep, err := s.judge(ReconcileOptions{Coordinator: noHistory{s.c}}, "T0001")
	s.want(rep, err, "aggressive", report.OK, false)
	if rep.Mode.Current != nil {
		t.Errorf("%+v", rep.Mode.Current)
	}
	s.land(2, judged.Add(-2*24*time.Hour))
	s.forget()
	if _, err := s.judge(ReconcileOptions{Coordinator: noHistory{s.c}}); err == nil || !strings.Contains(err.Error(), "the history was read") {
		t.Errorf("err = %v", err)
	}
}

func TestDryRunSaysThatItWouldSwitch(t *testing.T) {
	s := newModeScene(t)
	s.land(100, judged.Add(-time.Hour))
	rep, err := s.judge(ReconcileOptions{DryRun: true}, "T0007")
	f := finding(rep, "STRICT_MODE")
	if err != nil || rep.Result != report.OK || f.Blocking || !strings.Contains(f.Message, "A run without -dry-run switches") || rep.Mode.Effective != "aggressive" ||
		s.reg().Version == registry.ModeVersion {
		t.Errorf("%v, %+v, %+v", err, rep.Mode, rep.Findings)
	}
	if d := rep.Mode.Current; d == nil || d.Landed != 100 || d.Drifted != 1 {
		t.Errorf("the numbers: %+v", d)
	}
}

// The switch does not hide what else the run has to say.
func TestSwitchKeepsTheResultOfTheRun(t *testing.T) {
	s := newModeScene(t)
	s.land(100, judged.Add(-time.Hour))
	rep := report.New("reconcile", judged)
	rep.Result, rep.Findings = report.Blocked, []report.Finding{{Code: "PLAN_CHANGED", Blocking: true}}
	own := coord.Verification{Seq: s.reg().Seq, Transactions: []string{"T0001"}, At: judged}
	if err := (ReconcileOptions{Coordinator: s.c}).judge(ctx, &rep, judged, nil, own); err != nil || rep.Result != report.Blocked ||
		len(rep.Findings) != 2 || rep.Mode.Effective != "strict" {
		t.Errorf("%v, %+v", err, rep)
	}
}

func TestSwitchBackBeginsANewCount(t *testing.T) {
	s := newModeScene(t)
	s.land(100, judged.Add(-3*24*time.Hour))
	if _, err := s.judge(ReconcileOptions{}, "T0007"); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	back := ModeOptions{
		Coordinator: s.c, Actor: registry.Actor{Kind: "human", Name: "h"}, Reason: "T0007 ran a script", Log: &log,
		Now: func() time.Time { return judged },
	}
	for name, change := range map[string]func(*ModeOptions){
		"an agent":            func(o *ModeOptions) { o.Actor.Kind = "agent" },
		"a name of 2 lines":   func(o *ModeOptions) { o.Actor.Name = "h\nx" },
		"no reason":           func(o *ModeOptions) { o.Reason = "" },
		"a reason of 2 lines": func(o *ModeOptions) { o.Reason = "a\ntfbraid: b" },
	} {
		opt := back
		change(&opt)
		if _, err := SwitchBack(ctx, opt); err == nil || len(s.reg().ModeChanges) != 1 {
			t.Errorf("%s: %v", name, err)
		}
	}
	rep, err := SwitchBack(ctx, back)
	s.want(rep, err, "aggressive", report.OK, false)
	if last := rep.Mode.LastChange; last.To != "aggressive" || last.Reason != "T0007 ran a script" || len(rep.Mode.Changes) != 2 || rep.Mode.Current.Landed != 0 {
		t.Errorf("%+v", rep.Mode)
	}
	if strings.Count(log.String(), "\n") != 1 || !strings.Contains(log.String(), "strict mode is off") {
		t.Errorf("log: %q", log.String())
	}
	// Not again from the old numbers.
	rep, err = s.judge(ReconcileOptions{}, "T0008")
	s.want(rep, err, "aggressive", report.OK, false)
	// Again: nothing is written, not even a second switch.
	if rep, err := SwitchBack(ctx, back); err != nil || len(rep.Mode.Changes) != 2 {
		t.Errorf("%v, %+v", err, rep.Mode)
	}
	s.land(99, judged.Add(-2*time.Hour))
	s.forget()
	rep, err = s.judge(ReconcileOptions{}, "T0150")
	s.want(rep, err, "aggressive", report.OK, false)
	if d := rep.Mode.Current; d.Landed != 99 || d.Drifted != 1 {
		t.Errorf("%+v", d)
	}
	// A person sees the rate that rises again.
	if rep, err := ShowMode(ctx, ModeOptions{Coordinator: s.c, Now: back.Now}); err != nil || rep.Mode.Current.Landed != 99 || rep.Mode.Current.Drifted != 1 {
		t.Errorf("%v, %+v", err, rep.Mode)
	}
	s.land(1, judged.Add(-time.Hour))
	rep, err = s.judge(ReconcileOptions{}, "T0151")
	s.want(rep, err, "strict", report.NeedsAttention, true)
}

// A registry that never switched is not raised to the new format by a person
// who asks for what it has.
func TestSwitchBackOfAnAggressiveRegistry(t *testing.T) {
	s := newModeScene(t)
	rep, err := SwitchBack(ctx, ModeOptions{Coordinator: s.c, Actor: registry.Actor{Kind: "human", Name: "h"}, Reason: "x", Strict: true})
	s.want(rep, err, "strict", report.OK, false)
	if reg := s.reg(); reg.Version != registry.FormatVersion || rep.Mode.Stored != "aggressive" || rep.Mode.Configured != "strict" {
		t.Errorf("format %d, %+v", reg.Version, rep.Mode)
	}
}

// A person who switches back while reconcile computes is not overruled by the
// numbers from before.
func TestSwitchBackDuringARun(t *testing.T) {
	s := newModeScene(t)
	s.land(100, judged.Add(-time.Hour))
	read := s.reg()
	human := registry.Actor{Kind: "human", Name: "h"}
	if _, err := coord.Update(ctx, s.c, func(reg registry.Registry) (registry.Registry, error) {
		reg, err := registry.SwitchMode(reg, registry.ModeChange{To: registry.Strict, Actor: human})
		if err != nil {
			return reg, err
		}
		return registry.SwitchMode(reg, registry.ModeChange{To: registry.Aggressive, Actor: human, Reason: "x"})
	}); err != nil {
		t.Fatal(err)
	}
	reg, switched, err := ReconcileOptions{Coordinator: s.c}.toStrict(ctx, read, registry.DriftCount{Landed: 100, Drifted: 1}, judged)
	if mode, _ := reg.Mode(); err != nil || switched || mode != registry.Aggressive || len(s.reg().ModeChanges) != 2 {
		t.Errorf("%t, %v, %+v", switched, err, reg.ModeChanges)
	}
}

// forgetting is a coordinator that has lost the records of some transactions.
type forgetting struct {
	coord.Coordinator
	lost func(id string) bool
}

func (l forgetting) Transactions(ctx context.Context, since time.Time) ([]registry.Tx, error) {
	txs, err := l.Coordinator.Transactions(ctx, since)
	return slices.DeleteFunc(txs, func(tx registry.Tx) bool { return l.lost(tx.ID) }), err
}

func TestLostHistoryIsSaidAndNotCounted(t *testing.T) {
	s := newModeScene(t)
	s.land(200, judged.Add(-400*24*time.Hour))
	s.forget()
	s.land(5, judged.Add(-time.Hour))
	c := forgetting{s.c, func(id string) bool { return id <= "T0200" }}
	rep, err := s.judge(ReconcileOptions{Coordinator: c}, "T0202")
	s.want(rep, err, "aggressive", report.OK, false)
	// Two positions for each that is lost: its commit and its landing.
	if d := rep.Mode.Current; d.Landed != 5 || d.Drifted != 1 || d.Missing != 400 {
		t.Errorf("%+v", d)
	}
}

// damaged is a coordinator with a record in its history that cannot be read.
type damaged struct{ forgetting }

func (d damaged) Transactions(ctx context.Context, since time.Time) ([]registry.Tx, error) {
	txs, _ := d.forgetting.Transactions(ctx, since)
	return txs, fmt.Errorf("a record: %w", coord.ErrDamaged)
}

// One record that cannot be decoded does not end every run from then on.
func TestDamagedRecordIsAMissingOne(t *testing.T) {
	s := newModeScene(t)
	s.land(101, judged.Add(-time.Hour))
	s.forget()
	c := damaged{forgetting{s.c, func(id string) bool { return id == "T0001" }}}
	rep, err := s.judge(ReconcileOptions{Coordinator: c}, "T0007")
	f := s.want(rep, err, "strict", report.NeedsAttention, true)
	if d := rep.Mode.LastChange.Drift; d.Landed != 100 || d.Missing != 2 || !strings.Contains(f.Message, "lost 2 positions") {
		t.Errorf("%+v\n%s", d, f.Message)
	}
}

// unverified is a coordinator that is lost once the mode is stored.
type unverified struct{ coord.Coordinator }

func (unverified) Verifications(context.Context) ([]coord.Verification, error) {
	return nil, errors.New("the store is gone")
}

func TestSwitchBackSucceedsWithoutTheNumbers(t *testing.T) {
	s := newModeScene(t)
	if _, err := coord.Update(ctx, s.c, func(reg registry.Registry) (registry.Registry, error) {
		return registry.SwitchMode(reg, registry.ModeChange{To: registry.Strict, Actor: reconcileActor})
	}); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	opt := ModeOptions{Coordinator: unverified{s.c}, Actor: registry.Actor{Kind: "human", Name: "h"}, Reason: "x", Log: &log}
	rep, err := SwitchBack(ctx, opt)
	s.want(rep, err, "aggressive", report.OK, false)
	if rep.Mode.Current != nil || len(s.reg().ModeChanges) != 2 || !strings.Contains(log.String(), "warning: the mode is stored") {
		t.Errorf("%+v\n%s", rep.Mode, log.String())
	}
	// Who only asks for the numbers is told that they cannot be read.
	if _, err := ShowMode(ctx, opt); err == nil {
		t.Error("no error")
	}
}

// A command that waits looks again and again, and its note is about the last
// look.
func TestTheNoteFollowsTheMode(t *testing.T) {
	reg := registry.New()
	reg.Version, reg.ModeChanges = registry.ModeVersion, []registry.ModeChange{{To: registry.Strict}}
	rep := report.Report{Findings: []report.Finding{{Code: "OPAQUE_EFFECT"}}}
	for range 2 {
		if err := noteMode(&rep, reg, false); err != nil || codes(rep) != "OPAQUE_EFFECT ; STRICT_MODE " {
			t.Errorf("%v, %s", err, codes(rep))
		}
	}
	reg.ModeChanges = append(reg.ModeChanges, registry.ModeChange{To: registry.Aggressive})
	if err := noteMode(&rep, reg, false); err != nil || codes(rep) != "OPAQUE_EFFECT " || rep.Mode.Effective != "aggressive" {
		t.Errorf("%v, %s, %+v", err, codes(rep), rep.Mode)
	}
}

// A transaction whose change the base branch had is not at fault for what was
// merged on top of it and never applied.
func TestAtFault(t *testing.T) {
	repo := gitRepo(t, `echo 0 > d && echo 0 > e && git add -A && git commit -q -m base && git tag old
git checkout -q -b x && echo 1 > d && git commit -q -a -m x
git checkout -q main && echo 1 > e && git commit -q -a -m other && git tag without
git merge -q --no-edit x && echo 2 > d && git commit -q -a -m 'merged and never applied' && git tag merged
git checkout -q -b squashed without && echo 1 > d && git commit -q -a -m squash && echo 2 > d && git commit -q -a -m later`)
	sha := func(rev string) string {
		return strings.TrimSpace(gitScript(t, repo, "git rev-parse "+rev+"^{commit}"))
	}
	for _, tt := range []struct {
		name, base, head, outcome string // no outcome: no write is recorded there
		drifted, want             bool
	}{
		{"a reader of what changed outside", "merged", sha("x"), "", true, false},
		{"a reader of what the configuration changed, never merged", "without", sha("x"), "", false, false},
		{"merged, and the write in doubt", "merged", sha("x"), "in_doubt", false, true},
		{"the write failed, and the state is not as the object", "merged", sha("x"), "failed", true, true},
		{"the write not begun, and the object changed", "merged", sha("x"), "not_started", true, false},
		{"merged, and another change on top", "merged", sha("x"), "applied", false, false},
		{"squashed, and another change on top", "squashed", sha("x"), "applied", false, false},
		{"never merged", "without", sha("x"), "applied", false, true},
		{"merged, and the write failed", "merged", sha("x"), "failed", false, true},
		{"merged, and the write not begun", "merged", sha("x"), "not_started", false, true},
		{"merged, and the state is not as the object", "merged", sha("x"), "applied", true, true},
		{"a commit that the clone lacks", "without", strings.Repeat("0", 40), "applied", false, false},
	} {
		x := candidate{tx: registry.Tx{ID: "X", Kind: "change", BaseSHA: sha("old"), HeadSHA: tt.head}, writes: []coord.Write{{Address: "t.other", Outcome: "applied"}}}
		if tt.outcome != "" {
			x.writes = append(x.writes, coord.Write{Address: "t.d", Outcome: tt.outcome})
		}
		var drifted []string
		if tt.drifted {
			drifted = []string{"t.d"}
		}
		causes := map[string]report.Cause{"t.d": {Kind: "transaction", Tx: "X"}, "t.e": {Kind: "outside"}}
		if got := (ReconcileOptions{}).atFault(ctx, repo, sha(tt.base), causes, drifted, []candidate{x}); got["t.d"] != tt.want || got["t.e"] {
			t.Errorf("%s: %v", tt.name, got)
		}
	}
}

// The report names the transaction that came last, as ever, and the record
// does not hold it against it: 100 landings and one pull request that was
// merged without an apply do not switch the mode.
func TestMergedAndNeverAppliedDoesNotSwitch(t *testing.T) {
	f := newApplyFixture(t)
	x := f.apply(f.options("d")).Transaction.ID
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	f.land(LandOptions{TxID: x})
	f.commit(map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d2" }`})
	s := &modeScene{t: t, c: f.c}
	s.land(99, time.Now().Add(-time.Minute))
	rep := f.reconcile(ReconcileOptions{Engine: f.bin})
	if fd := finding(rep, "CONFIG_DRIFT"); fd.Cause == nil || fd.Cause.Tx != x || rep.Mode.Stored != "aggressive" || finding(rep, "STRICT_MODE").Code != "" {
		t.Errorf("%+v %+v", rep.Mode, rep.Findings)
	}
	if v := f.verifications(); len(v) != 1 || v[0].ByTransaction != 0 || v[0].ByUnknown != 1 || v[0].Transactions != nil {
		t.Errorf("%+v", v)
	}
	if d := rep.Mode.Current; d == nil || d.Landed != 100 || d.Drifted != 0 {
		t.Errorf("%+v", d)
	}
}

// From the claims on: a transaction that read an object, or held the whole
// state or a module, is the likely cause of a change that somebody made
// outside, and is not at fault for it.
func TestLikelyCauseWithoutAWriteIsNotAtFault(t *testing.T) {
	for by, claims := range map[string][]footprint.Claim{
		"read":      {claim("w", "addr:t.child"), claim("r", "addr:t.vpc#id")},
		"footprint": {claim("w", string(footprint.All))},
	} {
		fp, err := footprint.New(claims)
		if err != nil {
			t.Fatal(err)
		}
		x := candidate{tx: registry.Tx{ID: "X", Kind: "change"}, fp: fp, writes: []coord.Write{{Address: "t.child", Outcome: "applied"}}}
		causes := attributeAll([]string{"t.vpc"}, []candidate{x}, false, func(string) *stateAt { return &stateAt{digest: "d", drift: true} })
		if c := causes["t.vpc"]; c.Tx != "X" || c.By != by {
			t.Errorf("%s: the likely cause is %+v", by, c)
		}
		if got := (ReconcileOptions{}).atFault(ctx, t.TempDir(), "", causes, []string{"t.vpc"}, []candidate{x}); got["t.vpc"] {
			t.Errorf("%s: at fault", by)
		}
	}
}

// Who holds the whole state is in the way of everything, also of a type, and
// that is one conflict with one way out.
func TestConflictWithTheWholeStateIsNoConflictOnAType(t *testing.T) {
	kind := claim("c", string(footprint.Type("random", "random_pet")))
	write, all := claim("w", "addr:random_pet.a"), claim("w", string(footprint.All))
	for name, tt := range map[string]struct{ mine, theirs []footprint.Claim }{
		"another holds it":   {[]footprint.Claim{write, kind}, []footprint.Claim{all}},
		"another reads it":   {[]footprint.Claim{write}, []footprint.Claim{claim("r", string(footprint.All)), kind}},
		"this change has it": {[]footprint.Claim{all}, []footprint.Claim{write, kind}},
	} {
		findings := forecast(refused(t, tt.mine, otherTx("OTHER", tt.theirs...)), writing("random_pet.a"), verify.Shown{}, nil)
		if len(findings) != 1 || findings[0].Code != "EXCLUSIVE_CHANGE" || findings[0].Message != messages[footprint.ExclusiveChange] {
			t.Errorf("%s: %+v", name, findings)
		}
	}
	// A module that contains the resource is a conflict on the address.
	findings := forecast(refused(t, []footprint.Claim{claim("w", "addr:module.m.random_pet.a"), kind}, otherTx("OTHER", claim("w", "addr:module.m"), kind)), writing("module.m.random_pet.a"), verify.Shown{}, nil)
	if len(findings) != 1 || findings[0].Code != "WRITE_WRITE" {
		t.Errorf("%+v", findings)
	}
}

// Only what ended since the verification before the window is asked for.
func TestJudgeLooksAtTheWindow(t *testing.T) {
	s := newModeScene(t)
	old := judged.Add(-60 * 24 * time.Hour)
	s.land(150, old)
	if _, err := recordVerification(ctx, s.c, coord.Verification{Seq: 300, CommitSHA: "c0ffee", ByTransaction: 1, Transactions: []string{"T0003"}, At: old.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	s.forget()
	s.land(100, judged.Add(-time.Hour))
	// What was lost long ago is not missed.
	c := forgetting{s.c, func(id string) bool { return id <= "T0150" }}
	rep, err := s.judge(ReconcileOptions{Coordinator: c})
	s.want(rep, err, "aggressive", report.OK, false)
	if d := rep.Mode.Current; d.Landed != 100 || d.Drifted != 0 || d.Missing != 0 {
		t.Errorf("%+v", d)
	}
}

func TestConflictOnATypeHasItsOwnFinding(t *testing.T) {
	kind, object := footprint.Type("random", "random_pet"), footprint.Real("aws", "aws_vpc", "v-1")
	mine := []footprint.Claim{
		{Key: kind, Mode: footprint.Change, Addresses: []string{"random_pet.a", "random_pet.b"}},
		{Key: object, Mode: footprint.Change, Addresses: []string{"aws_subnet.a"}},
	}
	other := otherTx("OTHER", claim("c", string(kind)), claim("c", string(object)))
	reg := registry.New()
	// Committed before it is stored: one that is APPLYING without a lease
	// is QUARANTINED for the reservation, and then recover is the way on.
	other.Status = registry.Committed
	reg.Txs = []registry.Tx{other}
	tx := registry.Tx{ID: "MINE", Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "a"}, Claims: mine}
	if _, d, err := registry.Reserve(reg, tx, false, judged, registry.DefaultOptions()); err != nil || d.Outcome != registry.Granted {
		t.Fatalf("in aggressive mode: %+v, %v", d, err)
	}
	tx.Strict = true
	_, d, err := registry.Reserve(reg, tx, false, judged, registry.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	shown := verify.Shown{} // names no type
	findings := forecast(d, writing("random_pet.a", "random_pet.b", "aws_subnet.a"), shown, nil)
	if len(findings) != 2 {
		t.Fatalf("%+v", findings)
	}
	ofType, ofObject := findings[0], findings[1]
	if ofType.Code != "REAL_RESOURCE" || ofType.Message != typeMessage || ofType.Keys[0].Key != "real:random/random_pet/*" ||
		!slices.Equal(ofType.Addresses, []string{"random_pet.a", "random_pet.b"}) || ofType.NextActions[0].Action != "split" || ofType.NextActions[1].Action != "wait" {
		t.Errorf("%+v", ofType)
	}
	if ofObject.Code != "REAL_RESOURCE" || ofObject.Message != messages[footprint.RealResource] || !strings.HasSuffix(ofObject.Keys[0].Key, "(withheld)") {
		t.Errorf("%+v", ofObject)
	}
}

// With an engine: two changes to different resources of a type without a rule
// run together, and in strict mode one at a time.
func TestApplyInStrictMode(t *testing.T) {
	f := newApplyFixture(t)
	strict := f.options("e")
	strict.Strict = true
	first := f.apply(f.options("d"))
	if first.Result != report.OK || first.Mode.Effective != "aggressive" || finding(first, "STRICT_MODE").Code != "" || !has(first, "c", "real:terraform/terraform_data/*") {
		t.Fatalf("%+v %+v", first, first.Findings)
	}
	// Asked for by the file, against one that was reserved in aggressive mode.
	rep := f.apply(strict)
	if rep.Result != report.Blocked || finding(rep, "REAL_RESOURCE").Message != typeMessage || finding(rep, "STRICT_MODE").Blocking || rep.Mode.Configured != "strict" || rep.Mode.Stored != "aggressive" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	planned, err := Plan(ctx, strict.PlanOptions)
	if err != nil || planned.Result != report.Blocked || finding(planned, "STRICT_MODE").Code == "" {
		t.Errorf("%v %+v", err, planned.Findings)
	}
	if rep := f.apply(f.options("e")); rep.Result != report.OK {
		t.Errorf("in aggressive mode: %+v", rep.Findings)
	}
	// Each report names the type that has no rule, whatever its answer, and
	// has no finding for it.
	for name, r := range map[string]report.Report{"applied": first, "apply blocked": rep, "plan blocked": planned} {
		if !slices.Equal(r.TypesWithoutRule, []string{"terraform_data"}) || !strings.Contains(r.Markdown(), "of this change: `terraform_data`. ") {
			t.Errorf("%s: types without a rule %q\n%s", name, r.TypesWithoutRule, r.Markdown())
		}
	}
}

// Two changes failed part way side by side, and then the mode was switched.
// Both hold the type in the shared mode, and each has resources half applied:
// the retry of each, a rollback, and a recover go through, and nobody new
// gets in.
func TestWhatWasPartialBeforeTheSwitch(t *testing.T) {
	flags := t.TempDir()
	failing := func(name string) string {
		text := strings.ReplaceAll(failingWhile(filepath.Join(flags, name)), `"p"`, `"p`+name+`"`)
		return strings.ReplaceAll(strings.ReplaceAll(text, `"q"`, `"q`+name+`"`), "terraform_data.p.", "terraform_data.p"+name+".")
	}
	f := newApplyFixture(t)
	names := []string{"1", "2", "3"}
	ids := map[string]string{}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(flags, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f.branch("x"+name, map[string]string{"x" + name + ".tf": failing(name)})
	}
	for _, name := range names {
		rep := f.apply(f.options("x" + name))
		if rep.Transaction.Status != "PARTIAL" {
			t.Fatalf("%s: %+v %+v", name, rep, rep.Findings)
		}
		ids[name] = rep.Transaction.ID
	}
	// And one whose process died during its apply.
	died := f.options("d")
	died.PRRef = "o/r#died"
	died.Registry = registry.DefaultOptions()
	died.died = func() { panic("died") }
	func() {
		defer func() { recover() }()
		Apply(ctx, died)
	}()
	var dead string
	if _, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
		reg = registry.Expire(reg, time.Now().Add(time.Hour))
		for _, tx := range reg.Txs {
			if tx.Status == registry.Quarantined {
				dead = tx.ID
			}
		}
		return registry.SwitchMode(reg, registry.ModeChange{To: registry.Strict, At: time.Now().UTC(), Actor: reconcileActor})
	}); err != nil || dead == "" {
		t.Fatalf("%v, quarantined %q", err, dead)
	}

	// While one of the transactions in the way is QUARANTINED, the finding
	// says after the message of the conflict that recover comes first and
	// frees nothing, and has recover before the wait.
	refused := func(when, quarantined string) {
		t.Helper()
		rep := f.apply(f.options("e"))
		fd := finding(rep, "REAL_RESOURCE")
		want := typeMessage
		if quarantined != "" {
			want += holdsAfterRecover([]report.TxRef{{Tx: quarantined, Status: "QUARANTINED"}}, nil)
		}
		if rep.Result != report.Blocked || fd.Message != want || finding(rep, "STRICT_MODE").Code == "" {
			t.Errorf("%s, a new change: %+v %+v", when, rep, rep.Findings)
		}
		first := report.Action{Action: "recover", Command: []string{"tfbraid", "recover", quarantined}}
		if last := fd.NextActions[len(fd.NextActions)-1]; (quarantined != "") != reflect.DeepEqual(fd.NextActions[0], first) ||
			last.Action != "wait" || (quarantined != "") != slices.Contains(last.AfterTx, quarantined) {
			t.Errorf("%s, a new change: next actions %+v", when, fd.NextActions)
		}
	}
	refused("before the retries", dead)
	for _, name := range names {
		if err := os.Remove(filepath.Join(flags, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range names[:2] {
		if rep := f.apply(f.options("x" + name)); rep.Result != report.OK || rep.Transaction.ID != ids[name] || rep.Transaction.Status != "COMMITTED" {
			t.Errorf("retry of %s: %+v %+v", name, rep, rep.Findings)
		}
	}
	rb := f.rollbackOptions(ids["3"])
	if rep := f.rollback(rb); rep.Result != report.OK || !rep.Rollback.TookOver || rep.Mode.Effective != "strict" {
		t.Errorf("rollback: %+v %+v", rep, rep.Findings)
	}
	if rep, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: dead}); err != nil || rep.Transaction.Status != "PARTIAL" {
		t.Errorf("recover: %v, %+v", err, rep)
	}
	// The built-in resource has no real object to find, so its change is left
	// to a retry, which keeps what it holds as well.
	died.died = nil
	if rep := f.apply(died); rep.Result != report.OK || rep.Transaction.ID != dead || rep.Transaction.Status != "COMMITTED" {
		t.Errorf("after recover: %+v %+v", rep, rep.Findings)
	}
	refused("after them", "")
}

// A run of reconcile from its beginning: the difference that it puts down to
// a landed change is the one that makes it switch, and what it repaired is
// recorded before that.
func TestReconcileRunSwitches(t *testing.T) {
	f := newApplyFixture(t)
	x := f.apply(f.options("d")).Transaction.ID
	f.land(LandOptions{TxID: x, Unmerged: true}) // landed, and never merged
	s := &modeScene{t: t, c: f.c}
	s.land(99, time.Now().Add(-time.Minute))
	opt := ReconcileOptions{Dir: f.root, Base: "main", Engine: f.bin, Coordinator: f.c, DryRun: true}
	rep, err := Reconcile(ctx, opt)
	if err != nil || finding(rep, "STRICT_MODE").Blocking || finding(rep, "STRICT_MODE").Code == "" || rep.Mode.Stored != "aggressive" {
		t.Fatalf("dry run: %v, %+v", err, rep.Findings)
	}
	opt.DryRun, opt.Apply, opt.AutoApprove = false, true, true
	rep, err = Reconcile(ctx, opt)
	if err != nil || rep.Result != report.NeedsAttention || rep.Mode.Stored != "strict" || !finding(rep, "STRICT_MODE").Blocking || !rep.Reconciliation.Recorded {
		t.Fatalf("%v, %+v %+v", err, rep, rep.Findings)
	}
	if rep.Reconciliation.Applied != 1 || !slices.Equal(rep.Mode.LastChange.Drift.Causes, []string{x}) || !strings.Contains(f.state(), "d=d0") {
		t.Errorf("%+v, %+v, %s", rep.Reconciliation, rep.Mode.LastChange, f.state())
	}
	if rep, err := Reconcile(ctx, opt); err != nil || rep.Result != report.OK || finding(rep, "STRICT_MODE").Blocking {
		t.Errorf("the next run: %v, %+v", err, rep.Findings)
	}
}

// A rollback of a transaction that still holds a key in the shared mode takes
// it over in that mode, beside another one that holds it, too.
func TestReserveOverKeepsSharedChanges(t *testing.T) {
	const key = "real:aws/aws_security_group/sg-1"
	x, other := otherTx("X", claim("c", key), claim("w", "addr:t.x")), otherTx("OTHER", claim("c", key))
	x.Status, other.Status = registry.Partial, registry.Partial
	reg := registry.New()
	reg.Txs = []registry.Tx{x, other}
	rb := registry.Tx{ID: "RB", Kind: "rollback", Reverts: "X", Actor: registry.Actor{Kind: "human", Name: "h"}, Claims: []footprint.Claim{claim("c", key)}, Strict: true}
	if next, d, err := reserveOver(reg, rb, x, false, judged, registry.DefaultOptions()); err != nil || d.Outcome != registry.Granted || len(next.Txs) != 3 || len(next.Txs[2].Claims) != 3 {
		t.Errorf("%+v, %v", d, err)
	}
	// Once the transaction has landed there is nothing to take over.
	x.Status = registry.Landed
	reg.Txs = []registry.Tx{x, other}
	if _, d, err := reserveOver(reg, rb, x, false, judged, registry.DefaultOptions()); err != nil || d.Outcome != registry.Blocked {
		t.Errorf("%+v, %v", d, err)
	}
}

// notAsked is a coordinator that nothing may ask: every call of the interface
// that is not written out here ends the test, and a Load is counted.
type notAsked struct {
	coord.Coordinator
	loads int
}

func (c *notAsked) Load(context.Context) (registry.Registry, coord.Version, error) {
	c.loads++
	return registry.Registry{}, "", errors.New("the coordinator was asked")
}

// noPersons are actors that do not switch strict mode off.
var noPersons = []registry.Actor{{Kind: "agent", Name: "a"}, {Kind: "system", Name: "s"}, {Kind: "bot", Name: "b"}, {Kind: "human"}, {}}

// SwitchBack refuses whoever is no person by itself, before it asks the
// coordinator: the registry below it, which refuses the same, is not what
// this test sees. The coordinator here would answer anything with an error
// of its own.
func TestSwitchBackRefusesWhoIsNoPersonByItself(t *testing.T) {
	for _, actor := range noPersons {
		c := &notAsked{}
		_, err := SwitchBack(ctx, ModeOptions{Coordinator: c, Actor: actor, Reason: "looked at it"})
		if !errors.Is(err, registry.ErrNotAPerson) || !strings.HasPrefix(err.Error(), "-actor: ") || c.loads != 0 {
			t.Errorf("%+v: %v; the coordinator was loaded %d times", actor, err, c.loads)
		}
	}
	// A person gets as far as the coordinator.
	c := &notAsked{}
	if _, err := SwitchBack(ctx, ModeOptions{Coordinator: c, Actor: registry.Actor{Kind: "human", Name: "h"}, Reason: "looked at it"}); err == nil || errors.Is(err, registry.ErrNotAPerson) || c.loads != 1 {
		t.Errorf("a person: %v; the coordinator was loaded %d times", err, c.loads)
	}
	// And where the stored mode is aggressive, so that the registry would
	// be asked to switch nothing and refuse nobody.
	s := newModeScene(t)
	for _, actor := range noPersons {
		if _, err := SwitchBack(ctx, ModeOptions{Coordinator: s.c, Actor: actor, Reason: "looked at it"}); !errors.Is(err, registry.ErrNotAPerson) {
			t.Errorf("%+v, with nothing to switch: %v", actor, err)
		}
	}
}

// The registry refuses the same below SwitchBack, for whoever updates a
// coordinator without it: the switch does not reach the store.
func TestASwitchBackPastSwitchBackIsRefusedByTheRegistry(t *testing.T) {
	s := newModeScene(t)
	s.land(100, judged.Add(-3*24*time.Hour))
	if _, err := s.judge(ReconcileOptions{}, "T0007"); err != nil {
		t.Fatal(err)
	}
	before := s.reg()
	if mode, err := before.Mode(); err != nil || mode != registry.Strict {
		t.Fatalf("the stored mode is %q, %v", mode, err)
	}
	for _, actor := range noPersons {
		_, err := coord.Update(ctx, s.c, func(reg registry.Registry) (registry.Registry, error) {
			return registry.SwitchMode(reg, registry.ModeChange{To: registry.Aggressive, At: judged, Actor: actor, Reason: "looked at it"})
		})
		if after := s.reg(); !errors.Is(err, registry.ErrNotAPerson) || !slices.EqualFunc(after.ModeChanges, before.ModeChanges, func(a, b registry.ModeChange) bool { return a.Seq == b.Seq && a.To == b.To }) {
			t.Errorf("%+v: %v; switches stored: %d, were %d", actor, err, len(after.ModeChanges), len(before.ModeChanges))
		}
	}
	if mode, err := s.reg().Mode(); err != nil || mode != registry.Strict {
		t.Errorf("the stored mode is %q, %v", mode, err)
	}
}
