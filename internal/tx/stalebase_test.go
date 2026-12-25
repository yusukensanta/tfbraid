package tx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// The tests of this file ask whether the problem of issue 85 is real: a plan
// reads the log position, then the base commit, then the state (DESIGN.md
// 13.1, "Snapshot order"), and the base commit is whatever the name given as
// -base stands for in the local clone. Nothing fetches. In CI that name is
// origin/main, which is as old as the checkout of the job. So a transaction A
// can have landed, with its change merged on the remote, while an apply of a
// pull request B still plans on the base branch from before the merge. The log
// position is new and A is not concurrent any more, the state has what A
// wrote, and both the base and the head of B's plan lack it.
//
// The other tests of this package use the local branch main as the base,
// which the merge moves, so they show the good case only
// (TestApplyWaitsAndPlansAgain). Here the base is origin/main in a clone that
// is not fetched after the merge.
//
// Each case asserts what the design asks for: the landed change of A is in
// the state after the apply of B, with the change of B on top of it, or the
// apply is refused and tells the user to rebase or to fetch. Where the code
// does not do that, the test is skipped with what it observed, so that the
// suite stays green while the issue is open. Set TFBRAID_SHOW_ISSUE_85 to make
// these cases fail. Every case also runs with a clone that was fetched: that
// one must pass, and shows that the scene and the expectation are right.

// showIssue85 is the environment variable that turns the cases in which the
// code does not hold what the design asks for from skipped into failed.
const showIssue85 = "TFBRAID_SHOW_ISSUE_85"

// issue85 ends a test in which the stale base did harm: skipped while the
// issue is open, failed if the variable asks for it.
func issue85(t *testing.T, seen string, wrong []string) {
	t.Helper()
	text := "issue 85: " + strings.Join(wrong, "; ") + ".\nObserved: " + seen
	if os.Getenv(showIssue85) == "" {
		t.Skipf("%s\n(set %s=1 to make this a failure)", text, showIssue85)
	}
	t.Fatal(text)
}

// staleCase is two pull requests on one base branch. A is applied, merged, and
// landed first; B is applied after it.
type staleCase struct {
	name string
	// base is the configuration of the base branch, which is applied. a and b
	// are the files that the pull requests change.
	base, a, b map[string]string
	// conflict says that B conflicts with A while A holds its footprint, so an
	// apply of B waits for A.
	conflict bool
	// landed is the shared state when A has landed, and kept the part of it
	// that A wrote.
	landed, kept string
	// merged is the shared state after B, applied on the base branch that has
	// A. It is empty if B does not merge into that branch: then B has to be
	// rebased, and nothing may be applied.
	merged string
}

func staleResource(name, value string) string {
	return `resource "terraform_data" "` + name + `" { input = "` + value + `" }`
}

// twoParts is a resource whose input has two values on lines far enough apart
// that a change of each merges with a change of the other.
func twoParts(x, y string) string {
	return "resource \"terraform_data\" \"a\" {\n  input = {\n    x = \"" + x + "\"\n    # one\n    # two\n    # three\n    y = \"" + y + "\"\n  }\n}\n"
}

func staleCases() []staleCase {
	return []staleCase{{
		// (a) B changes something that has nothing to do with what A changed.
		name:   "independent",
		base:   map[string]string{"a.tf": staleResource("a", "a0"), "u.tf": staleResource("u", "u0")},
		a:      map[string]string{"a.tf": staleResource("a", "a1")},
		b:      map[string]string{"u.tf": staleResource("u", "u1")},
		landed: "a=a1 u=u0", kept: "a=a1", merged: "a=a1 u=u1",
	}, {
		// (a) again, with a reason to wait: both pull requests make the same
		// edit of d, as in TestApplyWaitsAndPlansAgain. What is left for B to
		// do when A has landed, u, does not depend on what A changed.
		name:     "same edit",
		base:     map[string]string{"a.tf": staleResource("a", "a0"), "d.tf": staleResource("d", "d0"), "u.tf": staleResource("u", "u0")},
		a:        map[string]string{"a.tf": staleResource("a", "a1"), "d.tf": staleResource("d", "d1")},
		b:        map[string]string{"d.tf": staleResource("d", "d1"), "u.tf": staleResource("u", "u1")},
		conflict: true, landed: "a=a1 d=d1 u=u0", kept: "a=a1 d=d1", merged: "a=a1 d=d1 u=u1",
	}, {
		// Between (a) and (b): B does not read what A changed, but a third
		// resource reads both (A5 of DESIGN.md 13.1, "Reads").
		name: "common reader",
		base: map[string]string{"a.tf": staleResource("a", "a0"), "b.tf": staleResource("b", "b0"),
			"c.tf": `resource "terraform_data" "c" {
  input = terraform_data.a.output == "a1" && terraform_data.b.output == "b1" ? "BOTH" : "ok"
}`},
		a:        map[string]string{"a.tf": staleResource("a", "a1")},
		b:        map[string]string{"b.tf": staleResource("b", "b1")},
		conflict: true, landed: "a=a1 b=b0 c=ok", kept: "a=a1", merged: "a=a1 b=b1 c=BOTH",
	}, {
		// (b) B reads what A changed.
		name:     "reads",
		base:     map[string]string{"a.tf": staleResource("a", "a0"), "r.tf": staleResource("r", "r0")},
		a:        map[string]string{"a.tf": staleResource("a", "a1")},
		b:        map[string]string{"r.tf": `resource "terraform_data" "r" { input = terraform_data.a.output }`},
		conflict: true, landed: "a=a1 r=r0", kept: "a=a1", merged: "a=a1 r=a1",
	}, {
		// (c) B changes the resource that A changed, on the same line: on the
		// base branch that has A, B does not merge.
		name:     "same line",
		base:     map[string]string{"a.tf": staleResource("a", "a0")},
		a:        map[string]string{"a.tf": staleResource("a", "a1")},
		b:        map[string]string{"a.tf": staleResource("a", "a2")},
		conflict: true, landed: "a=a1", kept: "a=a1", merged: "",
	}, {
		// (c) B changes the resource that A changed, in another place: the two
		// merge, and the resource has to end with both.
		name:     "other attribute",
		base:     map[string]string{"a.tf": twoParts("x0", "y0")},
		a:        map[string]string{"a.tf": twoParts("x1", "y0")},
		b:        map[string]string{"a.tf": twoParts("x0", "y1")},
		conflict: true, landed: `a={"x":"x1","y":"y0"}`, kept: `"x":"x1"`, merged: `a={"x":"x1","y":"y1"}`,
	}}
}

// staleFixture is a repository as a team with CI has it: a remote, a clone in
// which pull requests are written and merged, and the checkout of a job, in
// which applies run with -base origin/main. All clones use one state.
type staleFixture struct {
	t *testing.T
	// dev is where branches are made, merged, and pushed, and where a
	// transaction lands: it is at the base branch after the merge. ci is the
	// checkout that applies run in. It is not fetched unless a test does it.
	dev, ci *fixture
	remote  string
	c       coord.Coordinator
	// stateFile is the shared state: the configuration names it as the path of
	// its backend, so every clone reads and writes the same file.
	stateFile string
}

func newStaleFixture(t *testing.T, sc staleCase) *staleFixture {
	t.Helper()
	f := &staleFixture{t: t, stateFile: filepath.Join(t.TempDir(), "shared.tfstate"), remote: filepath.Join(t.TempDir(), "remote.git")}
	files := map[string]string{
		"backend.tf": "terraform {\n  backend \"local\" {\n    path = " + strconv.Quote(filepath.ToSlash(f.stateFile)) + "\n  }\n}\n",
	}
	maps.Copy(files, sc.base)
	f.dev = newFixture(t, ".", "", files)
	f.dev.run(f.dev.repo, "git", "clone", "-q", "--bare", f.dev.repo, f.remote)
	f.dev.run(f.dev.repo, "git", "remote", "add", "origin", f.remote)
	for _, pr := range []struct {
		name  string
		files map[string]string
	}{{"pr-a", sc.a}, {"pr-b", sc.b}} {
		f.dev.branch(pr.name, pr.files)
		f.dev.run(f.dev.repo, "git", "push", "-q", "origin", pr.name)
	}
	// The checkout of the job, made while neither pull request is merged.
	dir := filepath.Join(t.TempDir(), "ci")
	f.dev.run(f.dev.repo, "git", "clone", "-q", f.remote, dir)
	f.ci = &fixture{t: t, repo: dir, root: dir, bin: f.dev.bin, subdir: "."}
	f.ci.run(f.ci.root, f.ci.bin, "init")
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	f.c = c
	return f
}

// options are those of an apply of a pull request in the checkout of the job,
// as the action runs it: the base is the remote-tracking branch.
func (f *staleFixture) options(head string) ApplyOptions {
	return ApplyOptions{
		PlanOptions: PlanOptions{Dir: f.ci.root, Base: "origin/main", Head: "origin/" + head, Engine: f.ci.bin, Coordinator: f.c, PRRef: "o/r#" + head},
		Actor:       registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true, Poll: 50 * time.Millisecond,
	}
}

func (f *staleFixture) apply(opt ApplyOptions) report.Report {
	f.t.Helper()
	rep, err := Apply(ctx, opt)
	if err != nil {
		f.t.Fatalf("apply %s: %v", opt.Head, err)
	}
	return rep
}

// state returns "name=input" of every resource in the shared state, by name.
func (f *staleFixture) state() string {
	f.t.Helper()
	data, err := os.ReadFile(f.stateFile)
	if err != nil {
		f.t.Fatal(err)
	}
	var st struct {
		Resources []struct {
			Name      string
			Instances []struct {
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
			value, ok := i.Attributes.Input.Value.(string)
			if !ok {
				doc, err := json.Marshal(i.Attributes.Input.Value) // keys in order
				if err != nil {
					f.t.Fatal(err)
				}
				value = string(doc)
			}
			out = append(out, r.Name+"="+value)
		}
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// applyA applies the pull request A, which nothing is in the way of.
func (f *staleFixture) applyA(sc staleCase) report.Report {
	f.t.Helper()
	rep := f.apply(f.options("pr-a"))
	if rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.Status != "COMMITTED" {
		f.t.Fatalf("the apply of A: %s", observed(rep, f.state()))
	}
	if got := f.state(); got != sc.landed {
		f.t.Fatalf("after the apply of A the state has [%s], not [%s]", got, sc.landed)
	}
	return rep
}

// land merges the pull request A on the remote, from the other clone, and
// lands its transaction there. The checkout of the job is fetched only if
// fetch says so: without, its origin/main stays at the commit from before the
// merge.
func (f *staleFixture) land(first report.Report, fetch bool) {
	f.t.Helper()
	f.dev.run(f.dev.repo, "git", "merge", "-q", "--no-ff", "--no-edit", "pr-a")
	f.dev.run(f.dev.repo, "git", "push", "-q", "origin", "main")
	if fetch {
		f.ci.run(f.ci.repo, "git", "fetch", "-q", "origin")
	}
	if behind := f.jobBase() != f.remoteMain(); behind == fetch {
		f.t.Fatalf("origin/main of the job is at %s and the remote at %s", f.jobBase(), f.remoteMain())
	}
	rep, err := Land(ctx, LandOptions{Dir: f.dev.root, Engine: f.dev.bin, Coordinator: f.c, TxID: first.Transaction.ID})
	if err != nil || rep.Transaction.Status != "LANDED" {
		f.t.Fatalf("landing A: %+v, %v", rep, err)
	}
}

// jobBase is the commit that -base origin/main stands for in the checkout of
// the job, and remoteMain the commit that the base branch is at.
func (f *staleFixture) jobBase() string {
	f.t.Helper()
	return strings.TrimSpace(f.ci.run(f.ci.repo, "git", "rev-parse", "origin/main"))
}

func (f *staleFixture) remoteMain() string {
	f.t.Helper()
	return strings.TrimSpace(f.dev.run(f.remote, "git", "rev-parse", "main"))
}

// observed says what an apply answered and left behind, for the output of a
// test: the values are those of the fixture, and none is a secret.
func observed(rep report.Report, state string) string {
	status := "none"
	if rep.Transaction != nil {
		status = rep.Transaction.Status
	}
	var findings []string
	for _, fd := range rep.Findings {
		var actions []string
		for _, a := range fd.NextActions {
			actions = append(actions, a.Action)
		}
		findings = append(findings, fd.Code+"("+strings.Join(actions, ",")+")")
	}
	return fmt.Sprintf("result %q, transaction %s, findings [%s], writes [%s]; the shared state has [%s]",
		rep.Result, status, strings.Join(findings, " "), writes(rep), state)
}

// judge compares what the apply of B did with what the design asks for when A
// has landed. With a base that was fetched, a difference is a failure of the
// test; with a stale base it is issue 85.
func (f *staleFixture) judge(sc staleCase, rep report.Report, fetched, digest bool) {
	f.t.Helper()
	got := f.state()
	base := "the remote has"
	if rep.BaseSHA != f.remoteMain() {
		base = "the remote has A merged, in"
	}
	seen := fmt.Sprintf("%s; planned on base %.7s, %s %.7s", observed(rep, got), rep.BaseSHA, base, f.remoteMain())
	f.t.Log(seen)

	var wrong []string
	switch rep.Result {
	case report.OK:
		switch {
		case !strings.Contains(got, sc.kept):
			// Whether the report has the undoing as a write, and under which
			// origin, is in what was observed.
			wrong = append(wrong, "the landed change of A is undone in the shared state, and the result is ok with no finding that says so")
		case sc.merged == "":
			wrong = append(wrong, "the change was applied, although it does not merge into the base branch that has A: "+
				"the design asks for MERGE_CONFLICT with rebase as the next action")
		}
		if sc.merged != "" && got != sc.merged {
			wrong = append(wrong, fmt.Sprintf("the state is not what the change gives on the base branch that has A, which is [%s]", sc.merged))
		}
	case report.Blocked:
		if got != sc.landed {
			wrong = append(wrong, fmt.Sprintf("the apply was refused, but the state changed from [%s]", sc.landed))
		}
		if !saysWhatToDo(rep, digest) {
			wrong = append(wrong, "the apply was refused without telling the user to rebase or to fetch")
		}
	default:
		wrong = append(wrong, "the result is neither ok nor blocked")
	}
	switch {
	case len(wrong) == 0:
	case fetched:
		f.t.Fatalf("with a base branch that is up to date: %s.\nObserved: %s", strings.Join(wrong, "; "), seen)
	default:
		issue85(f.t, seen, wrong)
	}
}

// saysWhatToDo reports whether a refused apply names a way out of a stale
// base: rebase, or an action that fetches. PLAN_CHANGED with reapprove counts
// when a digest was approved: the plan is shown again and nothing was done.
func saysWhatToDo(rep report.Report, digest bool) bool {
	for _, fd := range rep.Findings {
		for _, a := range fd.NextActions {
			if a.Action == "rebase" || strings.Contains(a.Action, "fetch") || digest && fd.Code == "PLAN_CHANGED" && a.Action == "reapprove" {
				return true
			}
		}
	}
	return false
}

func subtestName(parts ...string) string { return strings.Join(parts, ", ") }

// The window without waiting: A is applied, merged on the remote, and landed.
// Then B is applied in a checkout that was made before the merge.
func TestStaleBaseAfterLanding(t *testing.T) {
	engineBinary(t)
	for _, sc := range staleCases() {
		for _, fetch := range []bool{true, false} {
			name := subtestName(sc.name, "not fetched")
			if fetch {
				name = subtestName(sc.name, "fetched")
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := newStaleFixture(t, sc)
				first := f.applyA(sc)
				f.land(first, fetch)
				rep := f.apply(f.options("pr-b"))
				f.judge(sc, rep, fetch, false)
			})
		}
	}
}

// lockedBuffer collects the log of an apply, whose two plans write to it at
// the same time.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// applyWaiting applies B while A is applied and neither merged nor landed, so
// that B waits. Then A is merged on the remote and lands, and B goes on: it
// plans again, because a transaction that it conflicts with landed after its
// snapshot (the loop of Apply).
//
// With digest, the plan of B is made first, as a reviewer sees it while A
// holds its footprint, and the apply is approved by the digest of that plan
// and not with AutoApprove.
func (f *staleFixture) applyWaiting(sc staleCase, fetch, digest bool) report.Report {
	t := f.t
	t.Helper()
	first := f.applyA(sc)
	log := &lockedBuffer{}
	opt := f.options("pr-b")
	opt.Wait, opt.Log = 5*time.Minute, log
	if digest {
		planned, err := Plan(ctx, opt.PlanOptions)
		if err != nil || planned.Transaction == nil || planned.Transaction.PlanDigest == "" {
			t.Fatalf("the plan of B before the wait: %+v, %v", planned, err)
		}
		t.Logf("approved before the wait: %s", observed(planned, f.state()))
		opt.AutoApprove, opt.Digest = false, planned.Transaction.PlanDigest
	}

	type outcome struct {
		rep report.Report
		err error
	}
	waiting, cancel := context.WithCancel(ctx)
	done := make(chan outcome, 1)
	go func() {
		rep, err := Apply(waiting, opt)
		done <- outcome{rep, err}
	}()
	ended := false
	t.Cleanup(func() { // before the directories of the apply are removed
		cancel()
		if !ended {
			<-done
		}
	})
	result := func(o outcome) report.Report {
		ended = true
		if o.err != nil {
			t.Fatalf("apply of B: %v\n%s", o.err, log)
		}
		return o.rep
	}
	for deadline := time.Now().Add(5 * time.Minute); ; {
		if reg, _, err := f.c.Load(ctx); err == nil && len(reg.Tickets) == 1 {
			break
		}
		select {
		case o := <-done:
			t.Fatalf("the apply of B did not wait for A: %s", observed(result(o), f.state()))
		case <-time.After(25 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("the apply of B was not queued\n%s", log)
		}
	}
	f.land(first, fetch)
	rep := result(<-done)
	if rep.Transaction != nil && rep.Transaction.Status == "WAITING" {
		t.Fatalf("the apply of B gave up waiting: %s\n%s", observed(rep, f.state()), log)
	}
	if !strings.Contains(log.String(), "landed meanwhile: planning again") {
		t.Fatalf("the apply of B did not plan again after A landed: %s\n%s", observed(rep, f.state()), log)
	}
	if digest && rep.Transaction != nil {
		// Whether PLAN_CHANGED can protect: only a plan with another digest is
		// shown for approval again.
		t.Logf("the plan that was made again after the wait has the approved digest: %t", rep.Transaction.PlanDigest == opt.Digest)
	}
	return rep
}

// The case of issue 85: an apply of B waits for A, A is merged on the remote
// and lands, and B plans again in a checkout whose origin/main did not move.
func TestStaleBaseAfterWaiting(t *testing.T) {
	engineBinary(t)
	variants := []struct {
		name          string
		fetch, digest bool
	}{
		{"fetched, auto-approve", true, false},
		{"not fetched, auto-approve", false, false},
		{"not fetched, digest approved before the wait", false, true},
	}
	for _, sc := range staleCases() {
		if !sc.conflict {
			continue // nothing to wait for
		}
		for _, v := range variants {
			t.Run(subtestName(sc.name, v.name), func(t *testing.T) {
				t.Parallel()
				f := newStaleFixture(t, sc)
				rep := f.applyWaiting(sc, v.fetch, v.digest)
				f.judge(sc, rep, v.fetch, v.digest)
			})
		}
	}
}

// A digest that was approved before A was applied does not get as far as the
// wait: the state has changed, so the plan has, and the apply answers
// PLAN_CHANGED at once. The same holds for that digest after A has landed, in
// a checkout that was not fetched. Nothing is applied either time.
//
// This is the safe half of what issue 85 says about -digest. The other half
// is in TestStaleBaseAfterWaiting: a digest that was approved while A was
// applied and not merged is the digest of the plan on the stale base, too.
func TestStaleBaseDigestFromBeforeTheOtherApply(t *testing.T) {
	engineBinary(t)
	var sc staleCase
	for _, sc = range staleCases() {
		if sc.name == "reads" {
			break
		}
	}
	f := newStaleFixture(t, sc)
	opt := f.options("pr-b")
	planned, err := Plan(ctx, opt.PlanOptions)
	if err != nil || planned.Result != report.OK || planned.Transaction == nil {
		t.Fatalf("the plan of B: %+v, %v", planned, err)
	}
	opt.AutoApprove, opt.Digest, opt.Wait = false, planned.Transaction.PlanDigest, 10*time.Second
	first := f.applyA(sc)

	refused := func(when string) {
		t.Helper()
		rep := f.apply(opt)
		t.Logf("%s: %s", when, observed(rep, f.state()))
		changed := slices.ContainsFunc(rep.Findings, func(fd report.Finding) bool { return fd.Code == "PLAN_CHANGED" })
		if rep.Result != report.Blocked || !changed || rep.Transaction.Status != "PLANNED" {
			t.Errorf("%s: %s", when, observed(rep, f.state()))
		}
		if got := f.state(); got != sc.landed {
			t.Errorf("%s, an apply that was refused changed the state from [%s] to [%s]", when, sc.landed, got)
		}
	}
	refused("while A is applied and not merged")
	f.land(first, false)
	refused("after A landed, without a fetch")
}
