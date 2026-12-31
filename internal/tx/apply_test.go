package tx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// hooked is a coordinator in which something happens when the apply of a
// resource is recorded, which is while the engine runs.
type hooked struct {
	coord.Coordinator
	once    sync.Once
	onStart func()
}

func (h *hooked) AppendEvent(ctx context.Context, id string, e coord.Event) error {
	if e.Type == "apply_start" && h.onStart != nil {
		h.once.Do(h.onStart)
	}
	return h.Coordinator.AppendEvent(ctx, id, e)
}

type applyFixture struct {
	*fixture
	c  coord.Coordinator
	db string // the file of c, for another process
}

func newApplyFixture(t *testing.T) *applyFixture {
	t.Helper()
	files := base("a0", "b0", "d0", "e0")
	files["out.tf"] = `output "both" { value = "${terraform_data.d.output}+${terraform_data.e.output}" }`
	f := newFixture(t, ".", "", files)
	db := filepath.Join(t.TempDir(), "log.db")
	c, err := sqlite.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	for _, name := range []string{"a", "b", "d", "e"} {
		f.branch(name, map[string]string{name + ".tf": `resource "terraform_data" "` + name + `" { input = "` + name + `1" }`})
	}
	return &applyFixture{f, c, db}
}

func (f *applyFixture) options(head string) ApplyOptions {
	return ApplyOptions{
		PlanOptions: PlanOptions{Dir: f.root, Base: "main", Head: head, Engine: f.bin, Coordinator: f.c, PRRef: "o/r#" + head},
		Actor:       registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true, Poll: 50 * time.Millisecond,
	}
}

func (f *applyFixture) apply(opt ApplyOptions) report.Report {
	f.t.Helper()
	rep, err := Apply(ctx, opt)
	if err != nil {
		f.t.Fatalf("apply %s: %v", opt.Head, err)
	}
	return rep
}

// state returns "name=input" of every resource in the shared state, and the
// output.
func (f *applyFixture) state() string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "terraform.tfstate"))
	if err != nil {
		f.t.Fatal(err)
	}
	var st struct {
		Outputs   map[string]struct{ Value string }
		Resources []struct {
			Name      string
			Instances []struct {
				Status     string
				Attributes struct{ Input struct{ Value any } }
			}
		}
	}
	if err := json.Unmarshal(data, &st); err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, r := range st.Resources {
		for _, i := range r.Instances {
			if v, ok := i.Attributes.Input.Value.(string); ok && strings.Contains("a b d e ok bad", r.Name) {
				out = append(out, r.Name+"="+v+i.Status)
			}
		}
	}
	return strings.Join(out, " ") + " both=" + st.Outputs["both"].Value
}

// attribute returns a string attribute of a root resource in the shared state.
func (f *applyFixture) attribute(name, attribute string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "terraform.tfstate"))
	if err != nil {
		f.t.Fatal(err)
	}
	value, _, err := state.Attribute(data, "terraform_data."+name, attribute)
	if err != nil {
		f.t.Fatal(err)
	}
	return value
}

// recorded returns what the log says that a transaction wrote, by the name of
// the resource.
func (f *applyFixture) recorded(id string) map[string]coord.Write {
	f.t.Helper()
	writes, err := f.c.Writes(ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string]coord.Write{}
	for _, w := range writes {
		out[strings.TrimPrefix(w.Address, "terraform_data.")] = w
	}
	return out
}

// digest returns the digest of a root resource as the shared state has it now.
func (f *applyFixture) digest(name string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "terraform.tfstate"))
	if err != nil {
		f.t.Fatal(err)
	}
	key, err := f.c.DigestKey(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	digests, err := state.Digests(data, key, []string{"terraform_data." + name})
	if err != nil {
		f.t.Fatal(err)
	}
	return digests["terraform_data."+name]
}

func (f *applyFixture) status(id string) registry.Status {
	f.t.Helper()
	reg, _, err := f.c.Load(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	tx, _ := reg.Find(id)
	return tx.Status
}

func (f *applyFixture) land(opt LandOptions) report.Report {
	f.t.Helper()
	opt.Dir, opt.Engine, opt.Coordinator = f.root, f.bin, f.c
	rep, err := Land(ctx, opt)
	if err != nil {
		f.t.Fatal(err)
	}
	if rep.Result != report.OK {
		// Said here: a test that goes on would fail at something else.
		f.t.Fatalf("the landing was refused: %s", findingsOf(rep))
	}
	return rep
}

func TestApplyInParallelAndLand(t *testing.T) {
	f := newApplyFixture(t)
	before := map[string]string{"d": f.digest("d"), "e": f.digest("e")}
	reps := make([]report.Report, 2)
	var wg sync.WaitGroup
	for i, head := range []string{"d", "e"} {
		wg.Go(func() {
			var err error
			if reps[i], err = Apply(ctx, f.options(head)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, rep := range reps {
		if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || len(rep.Writes) != 1 {
			t.Fatalf("%+v %+v", rep, rep.Findings)
		}
	}
	// Both are in the shared state; the output that combines them is not yet.
	if got := f.state(); got != "a=a0 b=b0 d=d1 e=e1 both=d0+e0" {
		t.Errorf("state: %s", got)
	}
	// The log says what each wrote, with digests of the object as the shared
	// state had it before and has it now.
	for i, name := range []string{"d", "e"} {
		w := f.recorded(reps[i].Transaction.ID)[name]
		if w.Action != "update" || w.Outcome != "applied" || w.RollbackClass != "reversible" || !slices.Contains(w.ChangedPaths, "input") {
			t.Errorf("%s: recorded %+v", name, w)
		}
		if w.BeforeDigest == "" || w.BeforeDigest != before[name] || w.AfterDigest != f.digest(name) || w.AfterDigest == w.BeforeDigest {
			t.Errorf("%s: digests %q and %q; the state had %q and has %q", name, w.BeforeDigest, w.AfterDigest, before[name], f.digest(name))
		}
	}
	st, err := Status(ctx, f.c, false, time.Now())
	if err != nil || len(st.Transactions) != 2 || st.Transactions[0].Status != "COMMITTED" || st.Transactions[0].Actor != "agent:test" ||
		len(st.Transactions[0].Writes) != 1 {
		t.Errorf("status: %+v, %v", st.Transactions, err)
	}

	// While d is not landed, nobody else may change it.
	f.branch("d2", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d2" }`})
	if rep := f.apply(f.options("d2")); rep.Result != report.Blocked || rep.ExitCode() != 3 || rep.Findings[0].Code != "WRITE_WRITE" {
		t.Errorf("%+v", rep)
	}
	if got := f.state(); !strings.Contains(got, "d=d1") {
		t.Errorf("a blocked apply changed the state: %s", got)
	}

	// The first lands while the change of the second is not merged yet: the
	// output cannot be settled, and must not be touched.
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	if rep := f.land(LandOptions{PRRef: "o/r#d"}); rep.Transaction.Status != "LANDED" {
		t.Errorf("%+v", rep)
	}
	if got := f.state(); !strings.HasSuffix(got, "both=d0+e0") {
		t.Errorf("state: %s", got)
	}
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "e")
	f.land(LandOptions{TxID: reps[1].Transaction.ID})
	if got := f.state(); got != "a=a0 b=b0 d=d1 e=e1 both=d1+e1" {
		t.Errorf("state: %s", got)
	}
	if rep := f.land(LandOptions{TxID: reps[1].Transaction.ID}); rep.Transaction.Status != "LANDED" {
		t.Errorf("landing twice: %+v", rep)
	}
	// Reality, state, and configuration agree: a full plan has nothing to do.
	f.run(f.root, f.bin, "plan", "-detailed-exitcode")
	if st, _ := Status(ctx, f.c, false, time.Now()); len(st.Transactions) != 0 {
		t.Errorf("status: %+v", st.Transactions)
	}
}

func TestApplyWaitsAndPlansAgain(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("ad", map[string]string{
		"a.tf": `resource "terraform_data" "a" { input = "a1" }`, "d.tf": `resource "terraform_data" "d" { input = "d1" }`,
	})
	first := f.apply(f.options("d"))
	waiting := make(chan report.Report)
	go func() {
		opt := f.options("ad")
		opt.Wait = time.Minute
		rep, err := Apply(ctx, opt)
		if err != nil {
			t.Error(err)
		}
		waiting <- rep
	}()
	for range 400 { // until it is queued
		if reg, _, _ := f.c.Load(ctx); len(reg.Tickets) == 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if st, _ := Status(ctx, f.c, false, time.Now()); len(st.Transactions) != 2 {
		t.Errorf("status: %+v", st.Transactions)
	}
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	f.land(LandOptions{TxID: first.Transaction.ID})
	// d landed after the snapshot of the waiting plan, so that plan is stale.
	// The new one finds d applied already and changes only a.
	rep := <-waiting
	// The 1.6 engines also plan c, which reads a: see TestPlan.
	if got := strings.TrimSuffix(writes(rep), ", c update diff"); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || got != "a update diff" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got := f.state(); !strings.HasPrefix(got, "a=a1 b=b0 d=d1 e=e0") {
		t.Errorf("state: %s", got)
	}
	if reg, _, _ := f.c.Load(ctx); len(reg.Tickets) != 0 {
		t.Errorf("tickets left: %+v", reg.Tickets)
	}

	t.Run("gives up after the wait", func(t *testing.T) {
		// The change to a is applied but not merged. A plan from the base
		// branch would undo it, so it has to wait for the merge: splitting b
		// could not help.
		opt := f.options("b")
		opt.Wait = 200 * time.Millisecond
		rep := f.apply(opt)
		// It reserved nothing, and nothing waits any more (DESIGN.md 8.1).
		if rep.Result != report.Blocked || rep.Transaction.Status != "ABORTED" || rep.Findings[0].NextActions[0].Action != "wait" {
			t.Errorf("%+v", rep)
		}
		if reg, _, _ := f.c.Load(ctx); len(reg.Tickets) != 0 {
			t.Errorf("tickets left: %+v", reg.Tickets)
		}
	})
}

func TestApplyNeedsTheApprovedPlan(t *testing.T) {
	f := newApplyFixture(t)
	planned := f.plan("d", f.c)
	opt := f.options("d")
	opt.AutoApprove = false
	rep := f.apply(opt)
	if rep.Result != report.Blocked || rep.Findings[0].Code != "PLAN_CHANGED" || rep.Transaction.PlanDigest != planned.Transaction.PlanDigest {
		t.Fatalf("%+v", rep)
	}
	// An approval names the commit that was planned, with the digest.
	opt.Head, opt.Digest = planned.HeadSHA, "sha256:"+strings.Repeat("0", 64)
	if rep := f.apply(opt); rep.Result != report.Blocked {
		t.Fatalf("%+v", rep)
	}
	if got := f.state(); !strings.Contains(got, "d=d0") || f.status(rep.Transaction.ID) != "" {
		t.Errorf("an apply without approval did something: %s", got)
	}
	opt.Digest = planned.Transaction.PlanDigest
	if rep := f.apply(opt); rep.Result != report.OK {
		t.Fatalf("%+v", rep)
	}
	// Nothing to do is fine, too.
	f.branch("docs", map[string]string{"notes.tf": "# only a comment"})
	if rep := f.apply(f.options("docs")); rep.Result != report.OK || rep.Transaction != nil {
		t.Errorf("%+v", rep)
	}
}

const failing = `resource "terraform_data" "ok" { input = "ok1" }
resource "terraform_data" "bad" {
  input = terraform_data.ok.output
  provisioner "local-exec" {
    command = "exit %d"
  }
}
`

// A retry that gives up waiting goes on being what it was: its transaction
// holds what the first attempt wrote, so the report names that transaction and
// says PARTIAL, not ABORTED as for an apply that never reserved.
func TestRetryThatGivesUpWaitingStaysPartial(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("bad", map[string]string{"bad.tf": strings.Replace(failing, "%d", "3", 1)})
	first := f.apply(f.options("bad"))
	if first.Transaction == nil || first.Transaction.Status != "PARTIAL" {
		t.Fatalf("%+v %+v", first, first.Findings)
	}
	id := first.Transaction.ID
	// Somebody else holds d, and the pull request now changes d as well.
	f.another("HOLDS")
	f.run(f.repo, "git", "checkout", "-q", "bad")
	f.commit(map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	f.run(f.repo, "git", "checkout", "-q", "main")
	opt := f.options("bad")
	opt.Wait = 200 * time.Millisecond
	rep := f.apply(opt)
	if rep.Result != report.Blocked || rep.ExitCode() != 3 || rep.Transaction.ID != id || rep.Transaction.Status != "PARTIAL" ||
		finding(rep, "WRITE_WRITE").ConflictsWith[0].Tx != "HOLDS" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if reg, _, _ := f.c.Load(ctx); len(reg.Tickets) != 0 || f.status(id) != registry.Partial {
		t.Errorf("after the wait: %+v", reg)
	}
	if all := f.attempts(); all[len(all)-1].Outcome != coord.AttemptBlocked {
		t.Errorf("the attempt is recorded as %s, want blocked", all[len(all)-1].Outcome)
	}
}

// Two applies of one pull request at the same time, as when a job is started
// again while the first still runs. The second plans, finds the first in its
// way, and waits. The first fails part way. The second then goes on under the
// ID of the first, as a retry does, but its plan is from before what the first
// wrote: applied as it is, it would create a second time what the first
// created, and the state would keep only one of the two. It has to plan again
// (DESIGN.md 13.7, "Retry").
func TestApplyThatWaitedForItsOwnPullRequestPlansAgain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the provisioner is a shell command")
	}
	f := newApplyFixture(t)
	// The failing resource waits for this file, so that the test decides when
	// the first apply fails.
	gate := filepath.Join(t.TempDir(), "fail-now")
	f.branch("bad", map[string]string{"bad.tf": `resource "terraform_data" "ok" { input = "ok1" }
resource "terraform_data" "bad" {
  input = terraform_data.ok.output
  provisioner "local-exec" {
    command = "while [ ! -e '` + gate + `' ]; do sleep 0.1; done; exit 3"
  }
}
`})
	start := func(wait time.Duration) chan report.Report {
		done := make(chan report.Report, 1)
		go func() {
			opt := f.options("bad")
			opt.Wait = wait
			rep, err := Apply(ctx, opt)
			if err != nil {
				t.Error(err)
			}
			done <- rep
		}()
		return done
	}
	until := func(what string, reached func(registry.Registry) bool) {
		t.Helper()
		for range 1200 {
			if reg, _, err := f.c.Load(ctx); err == nil && reached(reg) {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("waited in vain for %s", what)
	}
	created := func(id string) (n int) {
		t.Helper()
		events, err := f.c.Events(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			if e.Type == "apply_complete" && e.Address == "terraform_data.ok" {
				n++
			}
		}
		return n
	}

	first := start(0)
	var id string
	until("the first apply to create its first resource", func(reg registry.Registry) bool {
		if len(reg.Txs) != 1 || reg.Txs[0].Status != registry.Applying {
			return false
		}
		id = reg.Txs[0].ID
		return created(id) == 1
	})
	// The second plans now: the shared state has nothing of the first yet.
	second := start(time.Minute)
	until("the second apply to wait", func(reg registry.Registry) bool { return len(reg.Tickets) == 1 })
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if rep := <-first; rep.Transaction == nil || rep.Transaction.ID != id || rep.Transaction.Status != "PARTIAL" {
		t.Fatalf("the first apply: %+v", rep)
	}
	rep := <-second
	if rep.Transaction == nil || rep.Transaction.ID != id || rep.Transaction.Status != "PARTIAL" {
		t.Fatalf("the second apply did not go on with the transaction of the first: %+v %+v", rep, rep.Findings)
	}
	// It went on as a retry: what the first created is left as it is, and
	// only what failed is tried again.
	if n := created(id); n != 1 {
		t.Errorf("terraform_data.ok was created %d times, by a plan from before the first apply wrote it", n)
	}
	if got := strings.TrimSuffix(writes(rep), ", c update diff"); !strings.Contains(got, "bad") || strings.Contains(got, "ok create") {
		t.Errorf("the second apply wrote: %s", got)
	}
	reg, _, err := f.c.Load(ctx)
	if tx, _ := reg.Find(id); err != nil || tx.Epoch != 2 {
		t.Errorf("the transaction is at epoch %d after two attempts: %v", tx.Epoch, err)
	}
}

// The address of an instance is in the plan as the engine writes it and is
// built from the state by tfbraid. Both must come out alike for every key, or
// an instance that was created is not found in the state that the apply left
// and is missing from what is committed, while the apply reports success.
func TestApplyInstancesWithUnusualKeys(t *testing.T) {
	f := newApplyFixture(t)
	keys := []string{
		"plain", "a${b}", "c%{d}", "${", "%{", "$", "%", "x$", "$${twice}", "%%{twice}", "{}", "$ {apart}",
		`q"uote`, `back\slash`, "tab\tkey", "line\nbreak", "ünï 日本", "bell\a", "sp ace", "dot.and[bracket]",
	}
	// From a file, so that the configuration needs no escaping of its own.
	resource := "resource \"terraform_data\" \"k\" {\n" +
		"  for_each = toset(jsondecode(file(\"${path.module}/keys.json\")))\n" +
		"  input    = each.key\n}\n"
	list, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	f.branch("keys", map[string]string{"keys.json": string(list), "keys.tf": resource})
	rep := f.apply(f.options("keys"))
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || len(rep.Writes) != len(keys) {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	// Every write of the plan was found in the state after the apply.
	for address, w := range f.recorded(rep.Transaction.ID) {
		if w.Outcome != "applied" || w.AfterDigest == "" {
			t.Errorf("%s: %+v", address, w)
		}
	}
	// And the shared state has every instance.
	data, err := os.ReadFile(filepath.Join(f.root, "terraform.tfstate"))
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Resources []struct {
			Name      string
			Instances []struct {
				IndexKey string `json:"index_key"`
			}
		}
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range st.Resources {
		if r.Name == "k" {
			for _, i := range r.Instances {
				got = append(got, i.IndexKey)
			}
		}
	}
	slices.Sort(got)
	slices.Sort(keys)
	if !slices.Equal(got, keys) {
		t.Errorf("the state has the instances\n%q, not\n%q", got, keys)
	}
}

func TestApplyPartialAndRetry(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("bad", map[string]string{"bad.tf": strings.Replace(failing, "%d", "3", 1)})
	rep := f.apply(f.options("bad"))
	if rep.Result != report.NeedsAttention || rep.ExitCode() != 4 || rep.Transaction.Status != "PARTIAL" {
		t.Fatalf("%+v", rep)
	}
	if fd := rep.Findings[0]; fd.Code != "PARTIAL_APPLY" || strings.Join(fd.Addresses, " ") != "terraform_data.bad" || fd.NextActions[0].Action != "retry" {
		t.Errorf("%+v", fd)
	}
	// State follows reality: what was created is there, the failed one marked.
	if got := f.state(); !strings.Contains(got, "ok=ok1") || !strings.Contains(got, "bad=ok1tainted") {
		t.Errorf("state: %s", got)
	}
	// It still holds its footprint, the failed resource included.
	f.branch("other", map[string]string{"bad.tf": `resource "terraform_data" "bad" { input = "other" }`})
	if rep := f.apply(f.options("other")); rep.Result != report.Blocked {
		t.Errorf("%+v", rep)
	}
	// The journal has what the engine reported, between the two events that
	// say where the journal of this attempt begins and that it is complete.
	// What the attempt was approved for follows the first of them, and then,
	// before the engine started, what the attempt was about to write, and
	// that the state had nothing there.
	events, err := f.c.Events(ctx, rep.Transaction.ID)
	if err != nil || len(events) != 9 || events[1].Type != "approval_checked" || events[1].Address != "" ||
		events[5].Type != "apply_complete" || events[5].IDKey != "id" || events[7].Type != "apply_errored" {
		t.Fatalf("journal: %+v, %v", events, err)
	}
	if b, e := events[0], events[8]; b.Type != "journal_begun" || e.Type != "journal_complete" || b.Address != "" || e.Address != "" ||
		b.IDKey != "epoch" || b.IDValue != "1" || e.IDKey != "epoch" || e.IDValue != "1" {
		t.Errorf("journal: %+v", events)
	}
	for i, address := range []string{"terraform_data.bad", "terraform_data.ok"} {
		if e := events[2+i]; e.Type != "write_planned" || e.Address != address || e.Action != "create" || e.IDKey != "before@1" || e.IDValue != "" {
			t.Errorf("journal: event %d is %+v", 2+i, e)
		}
	}
	// The log says which write went how. Neither resource was there before.
	first := f.recorded(rep.Transaction.ID)
	if w := first["ok"]; len(first) != 2 || w.Action != "create" || w.Outcome != "applied" || w.BeforeDigest != "" || w.AfterDigest != f.digest("ok") {
		t.Errorf("recorded %+v", first)
	}
	if w := first["bad"]; w.Action != "create" || w.Outcome != "failed" || w.BeforeDigest != "" || w.AfterDigest != f.digest("bad") || w.AfterDigest == "" {
		t.Errorf("recorded %+v", first)
	}

	// The pull request is fixed and applied again: the same transaction goes on.
	f.run(f.repo, "git", "checkout", "-q", "bad")
	f.commit(map[string]string{"bad.tf": strings.Replace(failing, "%d", "0", 1)})
	f.run(f.repo, "git", "checkout", "-q", "main")
	again := f.apply(f.options("bad"))
	if again.Result != report.OK || again.Transaction.ID != rep.Transaction.ID || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	if got := f.state(); !strings.Contains(got, "bad=ok1 ") {
		t.Errorf("state: %s", got)
	}
	// The retry completes the record of the same transaction. What the first
	// attempt created stays on it, and "before" stays what was there before
	// the transaction: nothing, although the retry found the failed object.
	second := f.recorded(rep.Transaction.ID)
	if !reflect.DeepEqual(second["ok"], first["ok"]) {
		t.Errorf("the record of ok changed: %+v, was %+v", second["ok"], first["ok"])
	}
	if w := second["bad"]; len(second) != 2 || w.Action != "replace" || w.Outcome != "applied" || w.BeforeDigest != "" ||
		w.AfterDigest != f.digest("bad") || w.AfterDigest == first["bad"].AfterDigest {
		t.Errorf("recorded %+v, was %+v", second, first)
	}
	// No value of an attribute is anywhere in the log (DESIGN.md 13.10). Both
	// resources have the value "ok1", which no digest and no ID can spell.
	if log, err := os.ReadFile(f.db); err != nil || !bytes.Contains(log, []byte("terraform_data.ok")) || bytes.Contains(log, []byte("ok1")) {
		t.Errorf("the log holds a value of an attribute (%v)", err)
	}
}

// forgetful is a coordinator that cannot store what a transaction writes, at
// the calls with the given numbers.
type forgetful struct {
	coord.Coordinator
	calls int
	fails []int
}

func (c *forgetful) RecordWrites(ctx context.Context, id string, epoch int64, writes []coord.Write) error {
	c.calls++
	if slices.Contains(c.fails, c.calls) {
		return errors.New("not reachable")
	}
	return c.Coordinator.RecordWrites(ctx, id, epoch, writes)
}

func TestApplyRecordsWhatItWrites(t *testing.T) {
	f := newApplyFixture(t)
	before := f.state()
	// Without the record of what was there, nothing is applied, and nothing
	// stays reserved.
	opt := f.options("d")
	opt.Coordinator = &forgetful{Coordinator: f.c, fails: []int{1}}
	rep, err := Apply(ctx, opt)
	if err == nil || !strings.Contains(err.Error(), "record what the transaction writes") || rep.Transaction.Status != "ABORTED" {
		t.Fatalf("%+v, %v", rep, err)
	}
	if got := f.state(); got != before {
		t.Errorf("an apply without a record changed the state: %s", got)
	}
	if st, err := Status(ctx, f.c, false, time.Now()); err != nil || len(st.Transactions) != 0 {
		t.Errorf("something is still held: %+v, %v", st.Transactions, err)
	}

	// When the apply is done, it is done: a record that cannot be completed
	// is a warning. What was there before is on record all the same.
	var log bytes.Buffer
	opt.Coordinator, opt.Log = &forgetful{Coordinator: f.c, fails: []int{2}}, &log
	rep = f.apply(opt)
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || !strings.Contains(f.state(), "d=d1") {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if !strings.Contains(log.String(), "warning: could not record how the writes") {
		t.Errorf("no warning: %s", log.String())
	}
	if w := f.recorded(rep.Transaction.ID)["d"]; w.BeforeDigest == "" || w.BeforeDigest == f.digest("d") || w.Outcome != "" || w.AfterDigest != "" {
		t.Errorf("recorded %+v", w)
	}
}

// The journal of an attempt is opened before the engine is started, and
// nothing is applied if it cannot be: recover tells by that event which
// attempt the rest of the journal is of (DESIGN.md 13.7).
func TestApplyBeginsItsJournalFirst(t *testing.T) {
	f := newApplyFixture(t)
	before := f.state()
	deaf := func(head string) ApplyOptions {
		opt := f.options(head)
		opt.Coordinator = &dropping{Coordinator: f.c, typ: "journal_begun"}
		return opt
	}
	rep, err := Apply(ctx, deaf("d"))
	if err == nil || !strings.Contains(err.Error(), "begin the journal of the transaction") || rep.Transaction.Status != "ABORTED" {
		t.Fatalf("%+v, %v", rep, err)
	}
	if got := f.state(); got != before {
		t.Errorf("an apply without a journal changed the state: %s", got)
	}
	if st, err := Status(ctx, f.c, false, time.Now()); err != nil || len(st.Transactions) != 0 {
		t.Errorf("something is still held: %+v, %v", st.Transactions, err)
	}
	// Nor is anything applied if the journal does not take what the attempt is
	// about to write: recover concludes from that list that an attempt did
	// nothing at an address that is not on it.
	unlisted := f.options("d")
	unlisted.Coordinator = &dropping{Coordinator: f.c, typ: "write_planned", address: "terraform_data.d"}
	rep, err = Apply(ctx, unlisted)
	if err == nil || !strings.Contains(err.Error(), `say in the journal what the transaction is about to write: "terraform_data.d": `) ||
		rep.Transaction.Status != "ABORTED" || f.state() != before {
		t.Fatalf("an apply whose journal does not take its plan: %+v, %v; state %s", rep, err, f.state())
	}
	if st, err := Status(ctx, f.c, false, time.Now()); err != nil || len(st.Transactions) != 0 {
		t.Errorf("something is still held: %+v, %v", st.Transactions, err)
	}

	// A retry that cannot open its journal applies nothing either, and the
	// transaction stays as the first attempt left it.
	f.branch("bad", map[string]string{"bad.tf": strings.Replace(failing, "%d", "3", 1)})
	first := f.apply(f.options("bad"))
	if first.Transaction.Status != "PARTIAL" {
		t.Fatalf("%+v %+v", first, first.Findings)
	}
	id, partial := first.Transaction.ID, f.state()
	events, err := f.c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	rep, err = Apply(ctx, deaf("bad"))
	if err == nil || !strings.Contains(err.Error(), "begin the journal of the transaction") || rep.Transaction.ID != id || f.status(id) != registry.Partial {
		t.Fatalf("%+v, %v; status %s", rep, err, f.status(id))
	}
	if after, err := f.c.Events(ctx, id); err != nil || !reflect.DeepEqual(after, events) || f.state() != partial {
		t.Errorf("a retry without a journal did something: journal %+v, %v; state %s", after, err, f.state())
	}
}

func TestApplyForeignWriteAndRecover(t *testing.T) {
	f := newApplyFixture(t)
	opt := f.options("d")
	// While d is being applied, someone changes d in the shared state.
	opt.Coordinator = &hooked{Coordinator: f.c, onStart: func() { f.run(f.root, f.bin, "taint", "terraform_data.d") }}
	rep := f.apply(opt)
	if rep.Result != report.NeedsAttention || rep.Transaction.Status != "QUARANTINED" || rep.Findings[0].Code != "FOREIGN_WRITE" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got := f.state(); !strings.Contains(got, "d=d0tainted") {
		t.Errorf("the foreign write was overwritten: %s", got)
	}
	id := rep.Transaction.ID
	if rep := f.apply(f.options("d")); rep.Result != report.Blocked {
		t.Errorf("a quarantined transaction must keep its footprint: %+v", rep)
	}

	look, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Show: true})
	if err != nil || look.Result != report.NeedsAttention || look.Findings[0].Code != "IN_DOUBT" || len(look.Findings[0].Addresses) != 0 {
		t.Errorf("%+v, %v", look, err)
	}
	if f.status(id) != registry.Quarantined {
		t.Error("looking must not release")
	}
	released, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Release: true})
	if err != nil || released.Transaction.Status != "LANDED" || f.status(id) != registry.Landed {
		t.Errorf("%+v, %v", released, err)
	}
	if _, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Release: true}); err == nil {
		t.Error("recovering a landed transaction succeeded")
	}
	if _, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: "nope"}); !errors.Is(err, registry.ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

// offline returns an engine whose backend takes no state until the file down
// is removed. It is the engine of the fixture, except that `state push` fails
// while the file exists.
func (f *applyFixture) offline() (engine, down string) {
	f.t.Helper()
	if runtime.GOOS == "windows" {
		f.t.Skip("the engine that refuses a push is a shell script")
	}
	dir := f.t.TempDir()
	engine, down = filepath.Join(dir, "engine"), filepath.Join(dir, "down")
	script := "#!/bin/sh\nif [ \"$1 $2\" = \"state push\" ] && [ -e '" + down + "' ]; then\n" +
		"  echo 'Error: Failed to save state: the backend does not answer' >&2\n  exit 1\nfi\nexec '" + f.bin + "' \"$@\"\n"
	if err := os.WriteFile(engine, []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(down, nil, 0o600); err != nil {
		f.t.Fatal(err)
	}
	return engine, down
}

// mixed commits a branch that creates ok and bad, updates d, and deletes f.
func (f *applyFixture) mixed() (head string) {
	f.t.Helper()
	f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" { input = "d1" }`, "f.tf": ""})
	return "pr"
}

// holding returns the files under dir that contain the value.
func holding(t *testing.T, dir, value string) (found []string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if bytes.Contains(data, []byte(value)) {
			found = append(found, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// The backend refuses the state for good. The changes are applied and stay
// reserved, and the state of the transaction is nowhere on disk afterwards:
// neither a copy of it nor the private workspace (DESIGN.md 13.10). The way
// back is recover: see TestRecoverAfterARefusedPush.
func TestApplyKeepsNoStateWhenThePushIsRefused(t *testing.T) {
	f := newApplyFixture(t)
	head := f.mixed()
	before := f.state()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	opt := f.options(head)
	opt.Engine, _ = f.offline()
	rep := f.apply(opt)
	if rep.Result != report.NeedsAttention || rep.ExitCode() != 4 || rep.Transaction.Status != "APPLIED" || len(rep.Findings) != 1 {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	id := rep.Transaction.ID
	fd := rep.Findings[0]
	want := "terraform_data.bad terraform_data.d terraform_data.f terraform_data.ok"
	// The next action has the time from which recover takes the transaction:
	// the end of its lease, as the coordinator has it after the apply.
	reg, _, err := f.c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	held, _ := reg.Find(id)
	from := report.Until(held.LeaseUntil)
	if fd.Code != "STATE_NOT_COMMITTED" || !fd.Blocking || strings.Join(fd.Addresses, " ") != want || held.LeaseUntil.IsZero() ||
		!reflect.DeepEqual(fd.NextActions, []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", id}, NotBefore: from}}) {
		t.Errorf("%+v, and the lease ends at %v", fd, held.LeaseUntil)
	}
	if tx, _ := registry.Expire(reg, from).Find(id); tx.Status != registry.Quarantined || !from.After(rep.GeneratedAt) {
		t.Errorf("at %v, the time of the report of %v, the transaction is %s", from, rep.GeneratedAt, tx.Status)
	}
	if doc := must(json.Marshal(fd.NextActions[0])); !strings.Contains(string(doc), `"not_before":"`+from.Format(time.RFC3339)+`"`) {
		t.Errorf("%s", doc)
	}
	for _, part := range []string{"The changes are applied", "the shared state was not written", "in the log of this run",
		"Nothing of the state of this transaction was kept on disk", "tfbraid recover " + id + " brings the shared state up to date", "lease",
		"before that, recover answers that there is nothing to recover yet, so wait until then"} {
		if !strings.Contains(fd.Message, part) {
			t.Errorf("the message lacks %q: %s", part, fd.Message)
		}
	}
	// What the engine said is for the log of the run, and in no report.
	if strings.Contains(fd.Message, "the backend does not answer") {
		t.Errorf("the message has what the engine printed: %s", fd.Message)
	}
	if got := f.state(); got != before || f.status(id) != registry.Applied {
		t.Errorf("status %s, state %s", f.status(id), got)
	}
	// The log has what recover needs, and nobody else gets the resources.
	created := createdID(t, f.c, id, "terraform_data.ok")
	if w := f.recorded(id); len(w) != 4 || w["ok"].Outcome != "applied" || w["d"].Outcome != "applied" || w["f"].Outcome != "applied" {
		t.Errorf("recorded %+v", w)
	}
	if rep := f.apply(f.options("d")); rep.Result != report.Blocked {
		t.Errorf("a transaction whose state is not committed must keep its footprint: %+v", rep)
	}
	// An apply that ends with an error has a private workspace to remove, too.
	failing := f.options("e")
	failing.Coordinator = &forgetful{Coordinator: f.c, fails: []int{1}}
	if _, err := Apply(ctx, failing); err == nil || !strings.Contains(err.Error(), "record what the transaction writes") {
		t.Errorf("an apply without a record: %v", err)
	}

	// Nothing is left where the private workspaces were made, after any of
	// the three.
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("left in the temporary directory: %v", left)
	}
	// Every copy of the private state has the ID of the object that was
	// created, and nothing else has it but the log. No file in the repository
	// has it, the root module and its data directory included.
	if found := holding(t, f.repo, created); len(found) != 0 {
		t.Errorf("state of the transaction is on disk: %v", found)
	}
	if found, _ := filepath.Glob(filepath.Join(f.root, "*"+id+"*")); len(found) != 0 {
		t.Errorf("files of the transaction beside the root module: %v", found)
	}
}

// A process that is slow, not dead, loses its lease and is quarantined by
// others. It still knows what it did, and finishes.
func TestApplyOutlivesItsLease(t *testing.T) {
	f := newApplyFixture(t)
	opt := f.options("d")
	opt.Coordinator = &hooked{Coordinator: f.c, onStart: func() {
		if _, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
			return registry.Expire(reg, time.Now().Add(time.Hour)), nil
		}); err != nil {
			t.Error(err)
		}
		reg, _, _ := f.c.Load(ctx)
		if len(reg.Txs) != 1 || reg.Txs[0].Status != registry.Quarantined {
			t.Errorf("not quarantined: %+v", reg.Txs)
		}
	}}
	rep := f.apply(opt)
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got := f.state(); !strings.Contains(got, "d=d1") {
		t.Errorf("state: %s", got)
	}
}

func TestApplyKeepsItsLease(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("slow", map[string]string{"slow.tf": `resource "terraform_data" "ok" {
  input = "ok1"
  provisioner "local-exec" {
    command = "sleep 1"
  }
}`})
	opt := f.options("slow")
	opt.Registry = registry.Options{Lease: 300 * time.Millisecond, TicketTTL: time.Minute, OvertakeTime: time.Minute}
	var first, last time.Time
	opt.Coordinator = &hooked{Coordinator: f.c, onStart: func() {
		until := func() time.Time {
			reg, _, err := f.c.Load(ctx)
			if err != nil || len(reg.Txs) != 1 {
				t.Fatalf("%+v %v", reg.Txs, err)
			}
			return reg.Txs[0].LeaseUntil
		}
		// How soon a renewal is on disk depends on the machine, so the test
		// waits for renewals and not for a time: a lease that reaches more
		// than two leases further was renewed more than once.
		first = until()
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if last = until(); last.After(first.Add(2 * opt.Registry.Lease)) {
				return
			}
		}
	}}
	if rep := f.apply(opt); rep.Result != report.OK {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if !last.After(first.Add(2 * opt.Registry.Lease)) {
		t.Errorf("the lease was not renewed: until %s, and before %s", last, first)
	}
}
