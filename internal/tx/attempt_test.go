package tx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/metrics"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

func TestAttemptOutcome(t *testing.T) {
	boom := errors.New("boom")
	for name, tt := range map[string]struct {
		result string
		status string // empty: the report has no transaction
		code   string
		err    error
		want   string
	}{
		"committed": {report.OK, "COMMITTED", "", nil, "committed"},
		// The rollback is done; what failed came after it.
		"committed and not compared":      {report.OK, "COMMITTED", "", boom, "committed"},
		"partial":                         {report.NeedsAttention, "PARTIAL", "PARTIAL_APPLY", nil, "partial"},
		"a foreign write":                 {report.NeedsAttention, "QUARANTINED", "FOREIGN_WRITE", nil, "needs_attention"},
		"the state was refused":           {report.NeedsAttention, "APPLIED", "STATE_NOT_COMMITTED", nil, "needs_attention"},
		"applied, and the log is not":     {report.NeedsAttention, "APPLYING", "", boom, "needs_attention"},
		"partial, and the log is not":     {report.NeedsAttention, "PARTIAL", "PARTIAL_APPLY", boom, "needs_attention"},
		"blocked":                         {report.Blocked, "ABORTED", "WRITE_WRITE", nil, "blocked"},
		"a retry that is blocked":         {report.Blocked, "PARTIAL", "WRITE_WRITE", nil, "blocked"},
		"blocked, and still in the queue": {report.Blocked, "WAITING", "WRITE_WRITE", nil, "blocked"},
		// Another run of the pull request went on with the transaction while
		// this one gave up: this one committed nothing.
		"blocked, and another run committed":  {report.Blocked, "COMMITTED", "WRITE_WRITE", nil, "blocked"},
		"a rollback with a late dependent":    {report.Blocked, "", "DEPENDENT_TX", nil, "blocked"},
		"another digest":                      {report.Blocked, "PLANNED", "PLAN_CHANGED", nil, "plan_changed"},
		"stale to the end":                    {report.Blocked, "PLANNED", "STALE_SNAPSHOT", nil, "stale"},
		"nothing left":                        {report.OK, "", "", nil, "nothing_to_do"},
		"interrupted in the queue":            {report.Blocked, "ABORTED", "WRITE_WRITE", context.Canceled, "error"},
		"no record of the writes":             {report.OK, "ABORTED", "", boom, "error"},
		"a retry without a record":            {report.OK, "PARTIAL", "", boom, "error"},
		"the lease was lost before the apply": {report.OK, "RESERVED", "", boom, "error"},
		"no merge with the new base":          {report.Blocked, "", "MERGE_CONFLICT", nil, "error"},
		"not supported with the new base":     {report.Unsupported, "", "UNSUPPORTED", nil, "error"},
	} {
		rep := report.Report{Result: tt.result}
		if tt.status != "" {
			rep.Transaction = &report.Transaction{Status: tt.status}
		}
		if tt.code != "" {
			// A note comes before what blocks, and says nothing here.
			rep.Findings = []report.Finding{{Code: "EXCLUSIVE_CHANGE"}, {Code: tt.code, Blocking: true}}
		}
		if got := attemptOutcome(rep, tt.err); got != tt.want {
			t.Errorf("%s: %s, want %s", name, got, tt.want)
		}
		if !slices.Contains(coord.Outcomes, tt.want) {
			t.Errorf("%s is no outcome", tt.want)
		}
	}
}

// attempts returns what the log has of the runs so far, the oldest first.
func (f *applyFixture) attempts() []coord.Attempt {
	f.t.Helper()
	all, err := f.c.Attempts(ctx, time.Time{})
	if err != nil {
		f.t.Fatal(err)
	}
	return all
}

// another puts a transaction of somebody else, which writes d, into the
// registry, and moves it through the given statuses.
func (f *applyFixture) another(id string, statuses ...registry.Status) {
	f.t.Helper()
	_, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
		if _, ok := reg.Find(id); !ok {
			var err error
			reg, _, err = registry.Reserve(reg, registry.Tx{
				ID: id, Kind: "change", Actor: registry.Actor{Kind: "human", Name: "mallory"}, SnapshotSeq: reg.Seq,
				Claims: []footprint.Claim{claim("w", "addr:terraform_data.d")},
			}, false, time.Now(), registry.DefaultOptions())
			if err != nil {
				return reg, err
			}
		}
		for _, to := range statuses {
			var err error
			if reg, err = registry.Advance(reg, id, 1, to, time.Now(), registry.DefaultOptions()); err != nil {
				return reg, err
			}
		}
		return reg, nil
	})
	if err != nil {
		f.t.Error(err)
	}
}

// onLog calls a function for every line of the log that contains a text.
type onLog struct {
	mu   sync.Mutex
	text string
	do   func()
	all  bytes.Buffer
}

func (l *onLog) Write(line []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all.Write(line)
	if l.text != "" && bytes.Contains(line, []byte(l.text)) {
		l.do()
	}
	return len(line), nil
}

// slowly is a coordinator on a clock of its own, which every read moves on.
type slowly struct {
	coord.Coordinator
	at   time.Time
	each time.Duration
}

func (s *slowly) now() time.Time { return s.at }

func (s *slowly) Load(ctx context.Context) (registry.Registry, coord.Version, error) {
	s.at = s.at.Add(s.each)
	return s.Coordinator.Load(ctx)
}

// The time in the queue is all of the time from the first refusal to the end
// of the wait. Here asking takes 100ms and the pauses take nothing, so the
// first of ten answers comes after 100ms, and 900ms are left of the second.
func TestTimeInTheQueueHasTheAsking(t *testing.T) {
	f := newApplyFixture(t)
	f.another("HOLDS")
	c := &slowly{Coordinator: f.c, at: time.Now(), each: 100 * time.Millisecond}
	opt := f.options("d")
	opt.Coordinator, opt.Now, opt.Wait, opt.Poll = c, c.now, time.Second, time.Nanosecond
	if rep := f.apply(opt); rep.Result != report.Blocked {
		t.Fatalf("%+v", rep)
	}
	all := f.attempts()
	if len(all) != 1 || all[0].Outcome != coord.AttemptBlocked || all[0].Queued != 900*time.Millisecond {
		t.Errorf("%+v, want one attempt that was in the queue for 900ms", all)
	}
}

// stuck is a coordinator that cannot take a ticket out of the queue.
type stuck struct {
	coord.Coordinator
	tickets int
}

func (s *stuck) Load(ctx context.Context) (registry.Registry, coord.Version, error) {
	reg, v, err := s.Coordinator.Load(ctx)
	s.tickets = len(reg.Tickets)
	return reg, v, err
}

func (s *stuck) Swap(ctx context.Context, v coord.Version, next registry.Registry) error {
	if len(next.Tickets) < s.tickets {
		return errors.New("not reachable")
	}
	return s.Coordinator.Swap(ctx, v, next)
}

// A run that cannot give up its place in the queue says that it may still
// stand there: the status is WAITING, not ABORTED, and the log says why.
func TestGivingUpThatCannotLeaveTheQueueSaysSo(t *testing.T) {
	f := newApplyFixture(t)
	f.another("HOLDS")
	var log strings.Builder
	opt := f.options("d")
	opt.Coordinator, opt.Wait, opt.Poll, opt.Log = &stuck{Coordinator: f.c}, 200*time.Millisecond, 50*time.Millisecond, &log
	rep := f.apply(opt)
	if rep.Result != report.Blocked || rep.ExitCode() != 3 || rep.Transaction.Status != "WAITING" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if reg, _, _ := f.c.Load(ctx); len(reg.Tickets) != 1 || reg.Tickets[0].TxID != rep.Transaction.ID {
		t.Errorf("the queue: %+v", reg.Tickets)
	}
	if !strings.Contains(log.String(), "could not give up the place of "+rep.Transaction.ID) {
		t.Errorf("the log does not say that the place is kept:\n%s", log.String())
	}
	if all := f.attempts(); len(all) != 1 || all[0].Outcome != coord.AttemptBlocked {
		t.Errorf("%+v, want one attempt that was blocked", all)
	}
}

// unmeasured is a coordinator that cannot store attempts.
type unmeasured struct{ coord.Coordinator }

func (unmeasured) RecordAttempt(context.Context, coord.Attempt) error {
	return errors.New("not reachable")
}

// Every run of an apply that asked for its reservation, or was refused for
// its digest, leaves one attempt that says how it went.
func TestApplyLeavesAnAttempt(t *testing.T) {
	f := newApplyFixture(t)
	began := time.Now()
	seen := 0
	// one returns the attempt that was recorded since the last call.
	one := func(name, outcome string) coord.Attempt {
		t.Helper()
		all := f.attempts()
		if len(all) != seen+1 {
			t.Fatalf("%s: %d new attempts, want 1: %+v", name, len(all)-seen, all)
		}
		seen++
		a := all[len(all)-1]
		if a.Outcome != outcome || a.Kind != "change" || a.ActorKind != "agent" || a.Claims < 1 || a.Writes < 1 ||
			a.BeganAt.Before(began) || a.EndedAt.After(time.Now()) || a.Planning <= 0 || a.Planning+a.Queued+a.Applying > a.EndedAt.Sub(a.BeganAt) {
			t.Errorf("%s: %+v, want the outcome %s", name, a, outcome)
		}
		return a
	}
	none := func(name string) {
		t.Helper()
		if n := len(f.attempts()); n != seen {
			t.Errorf("%s: %d new attempts, want none", name, n-seen)
			seen = n
		}
	}
	landed := []registry.Status{registry.Applying, registry.Applied, registry.Committed, registry.Landed}

	// Refused for its digest.
	opt := f.options("d")
	opt.Head, opt.AutoApprove, opt.Digest = f.sha("d"), false, "sha256:"+strings.Repeat("0", 64)
	rep := f.apply(opt)
	if a := one("wrong digest", "plan_changed"); a.TxID != rep.Transaction.ID || a.Queued != 0 || a.Applying != 0 || a.Replans != 0 {
		t.Errorf("%+v", a)
	}
	// Without a digest there was no approval that could have been invalidated.
	opt.Digest = ""
	f.apply(opt)
	none("no digest")
	// Nothing to reserve, and a plan that cannot be made.
	f.branch("docs", map[string]string{"notes.tf": "# only a comment"})
	f.apply(f.options("docs"))
	none("nothing to change")
	if _, err := Apply(ctx, f.options("nowhere")); err == nil {
		t.Error("applied a branch that does not exist")
	}
	none("no plan")

	// Somebody holds d: refused at once, then after a wait.
	f.another("HOLDS")
	if rep := f.apply(f.options("d")); rep.Result != report.Blocked {
		t.Fatalf("%+v", rep)
	}
	if a := one("blocked", "blocked"); a.Queued != 0 || a.Replans != 0 || a.Applying != 0 {
		t.Errorf("%+v", a)
	}
	opt = f.options("d")
	opt.Wait = 200 * time.Millisecond
	f.apply(opt)
	if a := one("blocked after a wait", "blocked"); a.Queued <= 0 || a.Applying != 0 {
		t.Errorf("%+v", a)
	}
	// Interrupted while it waits: the run counts all the same.
	interrupted, stop := context.WithCancel(ctx)
	opt.Wait, opt.Poll = time.Minute, time.Minute
	opt.Log = &onLog{text: "waiting for", do: stop}
	if _, err := Apply(interrupted, opt); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if a := one("interrupted", "error"); a.Queued <= 0 {
		t.Errorf("%+v", a)
	}

	// It waits until the other one gives up, and is committed.
	opt = f.options("d")
	opt.Wait = time.Minute
	var once sync.Once
	opt.Log = &onLog{text: "waiting for", do: func() { once.Do(func() { f.another("HOLDS", registry.Aborted) }) }}
	rep = f.apply(opt)
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if a := one("waited", "committed"); a.TxID != rep.Transaction.ID || a.Queued <= 0 || a.Replans != 0 || a.Applying <= 0 || a.Claims != len(rep.Footprint) || a.Writes != len(rep.Writes) {
		t.Errorf("%+v", a)
	}
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	f.land(LandOptions{TxID: rep.Transaction.ID})
	none("landing")

	// A conflicting transaction lands while the plan is made: once, and then
	// every time.
	f.branch("d2", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d2" }`})
	f.branch("d3", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d3" }`})
	lands := func(times int) *onLog {
		n := 0
		return &onLog{text: "planning head", do: func() {
			if n++; n <= times {
				f.another(newID(time.Now()), landed...)
			}
		}}
	}
	opt = f.options("d2")
	opt.Log = lands(maxStale)
	if rep := f.apply(opt); rep.Result != report.Blocked || rep.Findings[0].Code != "STALE_SNAPSHOT" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if a := one("stale to the end", "stale"); a.Replans != maxStale-1 || a.Queued != 0 || a.Applying != 0 {
		t.Errorf("%+v", a)
	}
	opt = f.options("d3")
	opt.Log = lands(1)
	if rep := f.apply(opt); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if a := one("planned again", "committed"); a.Replans != 1 || a.Queued != 0 || a.Applying <= 0 {
		t.Errorf("%+v", a)
	}

	f.branch("bad", map[string]string{"bad.tf": strings.Replace(failing, "%d", "3", 1)})
	bad := f.apply(f.options("bad"))
	if a := one("partial", "partial"); a.TxID != bad.Transaction.ID || a.Applying <= 0 {
		t.Errorf("%+v", a)
	}

	// The coordinator does not take the attempt. The apply is done, and says so.
	log := &onLog{}
	opt = f.options("e")
	opt.Coordinator, opt.Log = unmeasured{f.c}, log
	if rep := f.apply(opt); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || !strings.Contains(f.state(), "e=e1") {
		t.Errorf("%+v %+v", rep, rep.Findings)
	}
	if !strings.Contains(log.all.String(), "tfbraid: warning: this run is missing in the measurements. Its attempt, of kind change with the outcome committed, could not be recorded: "+
		"tfbraid export counts one attempt less than there was, and its block rate and conflict rate are computed without this run: not reachable\n") {
		t.Errorf("no warning: %s", log.all.String())
	}
	none("no attempt can be stored")

	// The numbers of all that. The rates count each run once.
	txs, err := f.c.Transactions(ctx, began)
	if err != nil {
		t.Fatal(err)
	}
	e := metrics.Compute(began.Add(-time.Second), time.Now(), f.attempts(), txs, nil)
	if b, c := e.Rates.Block, e.Rates.Conflict; b.Numerator != 4 || c.Numerator != 3 || b.Denominator != 8 || c.Denominator != 8 {
		t.Errorf("block %+v, conflict %+v", b, c)
	}
	f.namesNothing(e, "terraform_data", "o/r", "mallory", "HOLDS", "bad", "d1", "d2", "d3", "ok1", "test", f.run(f.repo, "git", "rev-parse", "main"))
}

// namesNothing requires that neither the attempts in the log nor what is
// exported has any of the names, or a value (DESIGN.md 13.10).
func (f *applyFixture) namesNothing(e metrics.Export, names ...string) {
	f.t.Helper()
	stored, err := json.Marshal(f.attempts())
	if err != nil {
		f.t.Fatal(err)
	}
	doc, err := json.Marshal(e)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, name := range names {
		if name = strings.TrimSpace(name); name == "" || strings.Contains(string(stored)+string(doc)+e.Prometheus(), name) {
			f.t.Errorf("%q is in the attempts or in the export:\n%s\n%s", name, stored, doc)
		}
	}
}

// A process that dies leaves no attempt: nobody is there to write it.
func TestADeadApplyLeavesNoAttempt(t *testing.T) {
	f := newApplyFixture(t)
	f.dies(f.options("d"))
	if all := f.attempts(); len(all) != 0 {
		t.Errorf("%+v", all)
	}
}

func TestRollbackAndRepairLeaveAnAttempt(t *testing.T) {
	f := newApplyFixture(t)
	id := f.apply(f.options("d")).Transaction.ID

	// The first run of a rollback asks what it would do. That is no attempt.
	opt := f.rollbackOptions(id)
	opt.AutoApprove = false
	planned := f.rollback(opt)
	if n := len(f.attempts()); planned.Result != report.Blocked || n != 1 {
		t.Fatalf("%d attempts, %+v", n, planned)
	}
	opt.Digest = "sha256:" + strings.Repeat("0", 64)
	f.rollback(opt)
	opt.Digest = planned.Transaction.PlanDigest
	rep := f.rollback(opt)
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	all := f.attempts()
	if len(all) != 3 || all[1].Kind != "rollback" || all[1].Outcome != "plan_changed" ||
		all[2].Kind != "rollback" || all[2].Outcome != "committed" || all[2].TxID != rep.Transaction.ID || all[2].Applying <= 0 {
		t.Fatalf("%+v", all)
	}
	f.land(LandOptions{TxID: rep.Transaction.ID})

	// Someone changed e with the engine alone. Reconcile reports it, plans the
	// repair, and applies it: only the last of the three is an attempt, and
	// neither is the comparison itself.
	f.write(map[string]string{"e.tf": `resource "terraform_data" "e" { input = "e9" }`})
	f.run(f.root, f.bin, "apply", "-auto-approve", "-target=terraform_data.e")
	f.run(f.repo, "git", "checkout", "-q", "--", "e.tf")
	f.reconcile(ReconcileOptions{Engine: f.bin})
	f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true})
	if n := len(f.attempts()); n != 3 {
		t.Errorf("%d attempts after a reconcile that applied nothing", n)
	}
	repaired := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true, AutoApprove: true})
	all = f.attempts()
	if len(all) != 4 || all[3].Kind != "repair" || all[3].ActorKind != "system" || all[3].Outcome != "committed" || all[3].TxID != repaired.Transaction.ID {
		t.Fatalf("%+v", all)
	}
	txs, err := f.c.Transactions(ctx, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	e := metrics.Compute(now.Add(-time.Hour), now, all, txs, f.verifications())
	if c := e.Kinds["change"]; c.Attempts != 1 || c.Rates.DriftRepair.Denominator != 1 {
		t.Errorf("%+v", c)
	}
	if r := e.Kinds["repair"]; r.Attempts != 1 || r.Rates.DriftRepair.Denominator != 1 || r.NotReconciled != 1 {
		t.Errorf("%+v", r)
	}
	f.namesNothing(e, "terraform_data", "o/r", "tfbraid reconcile", "test", "e9", "d1")
}
