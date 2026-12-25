package tx

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// The tests of this file are about a pull request that is in the base branch
// already when its plan or apply runs (issue 97). tfbraid applies the
// difference between the base branch and the pull request merged into it
// (DESIGN.md 13.1, "Head configuration"). The action fetches the base branch
// first, so that no plan is made on a base from before a landing. If the pull
// request was merged before the apply ran, the base that was fetched has it:
// the merge changes nothing, and neither plan differs from the other. Before
// the check that these tests are about, such an apply ended ok with nothing
// to apply, also when the change was in no resource.
//
// The scene is that of stalebase_test.go: a remote, a clone in which pull
// requests are merged and pushed, and the checkout of a job, which is fetched
// after the merge as the action does it. The tests at the end of the file
// need no engine: an apply of such a head is refused before an engine is asked
// anything, and what the log knows of the pull request decides the rest.

// mergedCase is one pull request, A, on a base branch that nothing else
// changes. The fixture also makes a pull request B, which these tests leave
// alone.
func mergedCase() staleCase {
	return staleCase{
		name: "merged",
		base: map[string]string{"a.tf": staleResource("a", "a0"), "u.tf": staleResource("u", "u0")},
		a:    map[string]string{"a.tf": staleResource("a", "a1")},
		b:    map[string]string{"u.tf": staleResource("u", "u1")},
	}
}

const (
	notApplied = "a=a0 u=u0" // the shared state as the base branch was applied
	isApplied  = "a=a1 u=u0" // and with the change of A
)

// mergeKinds are the ways in which a pull request gets into its base branch.
// Each runs in the clone where pull requests are merged, on main.
var mergeKinds = []struct {
	name  string
	merge func(f *staleFixture)
	// contained says that the base branch has the head commit of the pull
	// request afterwards. After a squash or a rebase it has other commits
	// that make the same change.
	contained bool
}{{
	name: "merge commit", contained: true,
	merge: func(f *staleFixture) { f.dev.run(f.dev.repo, "git", "merge", "-q", "--no-ff", "--no-edit", "pr-a") },
}, {
	name: "fast-forward", contained: true,
	merge: func(f *staleFixture) { f.dev.run(f.dev.repo, "git", "merge", "-q", "--ff-only", "pr-a") },
}, {
	name: "squash",
	merge: func(f *staleFixture) {
		f.dev.run(f.dev.repo, "git", "merge", "-q", "--squash", "pr-a")
		f.dev.run(f.dev.repo, "git", "commit", "-q", "-m", "squashed")
	},
}, {
	// The base branch has moved on, so the commits of the pull request get
	// other parents and other IDs.
	name: "rebase",
	merge: func(f *staleFixture) {
		f.dev.commit(map[string]string{"notes.md": "The base branch moved on.\n"})
		f.dev.run(f.dev.repo, "git", "checkout", "-q", "-b", "rebased", "pr-a")
		f.dev.run(f.dev.repo, "git", "rebase", "-q", "main")
		f.dev.run(f.dev.repo, "git", "checkout", "-q", "main")
		f.dev.run(f.dev.repo, "git", "merge", "-q", "--ff-only", "rebased")
	},
}}

// mergeA merges the pull request A in the given way, pushes the base branch,
// and fetches it in the checkout of the job, as the action does before a plan
// and an apply.
func (f *staleFixture) mergeA(merge func(f *staleFixture), contained bool) {
	f.t.Helper()
	merge(f)
	f.dev.run(f.dev.repo, "git", "push", "-q", "origin", "main")
	f.ci.run(f.ci.repo, "git", "fetch", "-q", "origin")
	if f.jobBase() != f.remoteMain() {
		f.t.Fatalf("origin/main of the job is at %s and the remote at %s", f.jobBase(), f.remoteMain())
	}
	// The pull request is in the base branch, in one of the two ways.
	head := strings.TrimSpace(f.ci.run(f.ci.repo, "git", "rev-parse", "origin/pr-a"))
	ancestors := f.ci.run(f.ci.repo, "git", "rev-list", "origin/main")
	if got := strings.Contains(ancestors, head); got != contained {
		f.t.Fatalf("the base branch contains the head commit: %v, want %v", got, contained)
	}
	if diff := f.ci.run(f.ci.repo, "git", "diff", "origin/main", "origin/pr-a", "--", "a.tf"); diff != "" {
		f.t.Fatalf("the base branch does not have the change of the pull request:\n%s", diff)
	}
}

// applyLogged and planLogged run an apply and a plan, and also return what
// was written to the log.
func (f *staleFixture) applyLogged(opt ApplyOptions) (report.Report, string) {
	f.t.Helper()
	var log bytes.Buffer
	opt.Log = &log
	return f.apply(opt), log.String()
}

func (f *staleFixture) planLogged(opt PlanOptions) (report.Report, string) {
	f.t.Helper()
	var log bytes.Buffer
	opt.Log = &log
	rep, err := Plan(ctx, opt)
	if err != nil {
		f.t.Fatalf("plan %s: %v", opt.Head, err)
	}
	return rep, log.String()
}

// holds lists the transactions of the pull request A that hold something.
func (f *staleFixture) holds() string {
	f.t.Helper()
	reg, _, err := f.c.Load(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, tx := range reg.Txs {
		if tx.PRRef == "o/r#pr-a" && tx.Status.Holds() {
			out = append(out, string(tx.Status))
		}
	}
	return strings.Join(out, " ")
}

// mergedNotApplied checks that a report has the finding of a pull request
// that is merged and of which no record says that it was applied, and nothing
// else: nothing was planned, and the next action is to apply the base branch.
func mergedNotApplied(t *testing.T, command string, rep report.Report, blocking bool) {
	t.Helper()
	result, exit := report.OK, 0
	if blocking {
		result, exit = report.Blocked, 3
	}
	if rep.Result != result || rep.ExitCode() != exit || len(rep.Findings) != 1 || rep.Findings[0].Code != "MERGED_NOT_APPLIED" || rep.Findings[0].Blocking != blocking {
		t.Errorf("%s, want %s with MERGED_NOT_APPLIED (blocking: %v): %s", command, result, blocking, observed(rep, ""))
		return
	}
	if rep.Transaction != nil || len(rep.Writes) != 0 || len(rep.Footprint) != 0 {
		t.Errorf("%s: something was planned for a pull request that is in its base: %+v", command, rep)
	}
	fd := rep.Findings[0]
	if len(fd.NextActions) != 1 || fd.NextActions[0].Action != "apply_base" || strings.Join(fd.NextActions[0].Command, " ") != "tfbraid reconcile -apply" {
		t.Errorf("%s: the next actions are %+v, want apply_base with tfbraid reconcile -apply", command, fd.NextActions)
	}
	for _, want := range []string{"in the base branch already", "reconcile"} {
		if !strings.Contains(fd.Message, want) {
			t.Errorf("%s: the message lacks %q: %s", command, want, fd.Message)
		}
	}
}

// nothingLeft checks the report of a plan or an apply of a pull request that
// is merged and was applied by a transaction: ok, with nothing to do, and a
// line of the log that names the transaction.
func nothingLeft(t *testing.T, command string, rep report.Report, log, id string) {
	t.Helper()
	if rep.Result != report.OK || rep.ExitCode() != 0 || len(rep.Findings) != 0 || len(rep.Writes) != 0 || rep.Transaction != nil {
		t.Errorf("%s, want ok with nothing to do: %s", command, observed(rep, ""))
	}
	if !strings.Contains(log, "transaction "+id) || !strings.Contains(log, "in the base branch already") {
		t.Errorf("%s: the log does not say that transaction %s applied the change:\n%s", command, id, log)
	}
}

// A pull request is merged, by a merge commit, a fast-forward, a squash, or a
// rebase, and the job that plans or applies it runs afterwards, on a base
// branch that is fetched. What the commands answer depends on what tfbraid
// knows of the change:
//   - never applied: the change is in no resource. A plan says so in a note,
//     and an apply is blocked, with a digest or without, and points to
//     reconcile, which then applies the base branch.
//   - applied, and applied and landed: a transaction of the pull request has
//     the change. There is nothing to do, and the log says why.
func TestMergedPullRequest(t *testing.T) {
	engineBinary(t)
	for _, kind := range mergeKinds {
		for _, was := range []string{"never applied", "applied", "applied and landed"} {
			t.Run(subtestName(kind.name, was), func(t *testing.T) {
				t.Parallel()
				f := newStaleFixture(t, mergedCase())
				opt := f.options("pr-a")
				// The plan that is approved, while the pull request is open.
				approved, _ := f.planLogged(opt.PlanOptions)
				if approved.Result != report.OK || approved.Transaction == nil || writes(approved) != "a update diff" {
					t.Fatalf("the plan of the open pull request: %s", observed(approved, f.state()))
				}
				withDigest := opt
				withDigest.AutoApprove, withDigest.Digest = false, approved.Transaction.PlanDigest
				id, state := "", notApplied
				if was != "never applied" {
					first := f.apply(withDigest)
					if first.Result != report.OK || first.Transaction == nil || first.Transaction.Status != "COMMITTED" {
						t.Fatalf("the apply of the open pull request: %s", observed(first, f.state()))
					}
					id, state = first.Transaction.ID, isApplied
				}
				f.mergeA(kind.merge, kind.contained)
				if was == "applied and landed" {
					rep, err := Land(ctx, LandOptions{Dir: f.dev.root, Engine: f.dev.bin, Coordinator: f.c, PRRef: "o/r#pr-a"})
					if err != nil || rep.Transaction.ID != id || rep.Transaction.Status != "LANDED" {
						t.Fatalf("landing: %+v, %v", rep, err)
					}
				}
				holding := f.holds()

				planned, planLog := f.planLogged(opt.PlanOptions)
				byDigest, digestLog := f.applyLogged(withDigest)
				auto, autoLog := f.applyLogged(opt)
				got := f.state()
				t.Logf("| %s | %s | %s | %s | %s |", kind.name, was, row(planned), row(auto), row(byDigest))
				if got != state {
					t.Errorf("the state changed from [%s] to [%s]", state, got)
				}
				if now := f.holds(); now != holding {
					t.Errorf("the transactions of the pull request hold [%s], and held [%s] before", now, holding)
				}
				if was != "never applied" {
					nothingLeft(t, "plan", planned, planLog, id)
					nothingLeft(t, "apply -auto-approve", auto, autoLog, id)
					nothingLeft(t, "apply -digest", byDigest, digestLog, id)
					// Another digest than the one that the transaction
					// applied is the approval of another plan, as before.
					other := withDigest
					other.Digest = "sha256:" + strings.Repeat("0", 64)
					if rep := f.apply(other); rep.Result != report.Blocked || findingsOf(rep) != "PLAN_CHANGED blocking=true [] (reapprove)" {
						t.Errorf("apply with another digest: %s", observed(rep, f.state()))
					}
					return
				}
				mergedNotApplied(t, "plan", planned, false)
				mergedNotApplied(t, "apply -auto-approve", auto, true)
				mergedNotApplied(t, "apply -digest", byDigest, true)
				// What the finding says to do works: reconcile shows the
				// change as a difference, and with -apply it applies the base
				// branch.
				rc := ReconcileOptions{Dir: f.ci.root, Base: "origin/main", Engine: f.ci.bin, Coordinator: f.c}
				found, err := Reconcile(ctx, rc)
				if err != nil || found.Result != report.NeedsAttention || !strings.Contains(findingsOf(found), "CONFIG_DRIFT") {
					t.Fatalf("reconcile: %s, %v", observed(found, f.state()), err)
				}
				rc.Apply, rc.AutoApprove, rc.Actor = true, true, registry.Actor{Kind: "agent", Name: "test"}
				repaired, err := Reconcile(ctx, rc)
				if err != nil || repaired.Result != report.OK || f.state() != isApplied {
					t.Fatalf("reconcile -apply: %s, %v", observed(repaired, f.state()), err)
				}
			})
		}
	}
}

// row is what a command answered, as a cell of the table that the tests log.
func row(rep report.Report) string {
	var findings []string
	for _, fd := range rep.Findings {
		kind := "note"
		if fd.Blocking {
			kind = "blocking"
		}
		var actions []string
		for _, a := range fd.NextActions {
			actions = append(actions, a.Action)
		}
		findings = append(findings, fmt.Sprintf("%s (%s; %s)", fd.Code, kind, strings.Join(actions, ",")))
	}
	if len(findings) == 0 {
		findings = []string{"no finding"}
	}
	return fmt.Sprintf("%s, exit %d, %s", rep.Result, rep.ExitCode(), strings.Join(findings, " "))
}

// logTx puts a transaction into the coordinator and moves it through the
// given statuses, as the applies and landings of a pull request do.
func logTx(t *testing.T, c coord.Coordinator, tx registry.Tx, path ...registry.Status) {
	t.Helper()
	logTxAt(t, c, time.Now(), tx, path...)
}

// logTxAt does the same at another time: one that is long ago leaves a
// transaction whose lease has run out.
func logTxAt(t *testing.T, c coord.Coordinator, at time.Time, tx registry.Tx, path ...registry.Status) {
	t.Helper()
	tx.Kind, tx.Actor = cmpOr(tx.Kind, "change"), registry.Actor{Kind: "agent", Name: "test"}
	if len(tx.Claims) == 0 {
		tx.Claims = []footprint.Claim{claim("w", "addr:terraform_data."+strings.ToLower(tx.ID))}
	}
	_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		tx.SnapshotSeq = reg.Seq
		reg, d, err := registry.Reserve(reg, tx, false, at, registry.DefaultOptions())
		if err != nil || d.Outcome != registry.Granted {
			return reg, fmt.Errorf("reserve %s: %s, %v", tx.ID, d.Outcome, err)
		}
		for _, to := range path {
			if reg, err = registry.Advance(reg, tx.ID, 1, to, at, registry.DefaultOptions()); err != nil {
				return reg, err
			}
		}
		return reg, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The statuses that a transaction goes through to end in each way.
var (
	toCommitted   = []registry.Status{registry.Applying, registry.Applied, registry.Committed}
	toLanded      = append(toCommitted[:3:3], registry.Landed)
	toPartial     = []registry.Status{registry.Applying, registry.Partial}
	toQuarantined = []registry.Status{registry.Applying, registry.Applied, registry.Quarantined}
)

// A transaction of the pull request that has not ended is not hidden by the
// merge, and what a plan and an apply do about it is what they did before
// the check: the retry of a PARTIAL transaction applies what is left, now
// from the base branch, and ends COMMITTED; beside a transaction that is
// RESERVED, APPLYING, APPLIED, or QUARANTINED nothing is planned, and the
// result is ok with nothing to apply. A line of the log names the
// transaction in every case.
func TestMergedPullRequestWithATransactionInFlight(t *testing.T) {
	engineBinary(t)
	for _, kind := range mergeKinds {
		t.Run(subtestName(kind.name, "PARTIAL"), func(t *testing.T) {
			t.Parallel()
			// The change creates two resources, and the second fails until
			// the file is there.
			ready := filepath.Join(t.TempDir(), "ready")
			sc := mergedCase()
			sc.a = map[string]string{"new.tf": "resource \"terraform_data\" \"ok\" { input = \"ok1\" }\n" +
				"resource \"terraform_data\" \"bad\" {\n  input = terraform_data.ok.output\n  provisioner \"local-exec\" {\n    command = \"test -e '" + ready + "'\"\n  }\n}\n"}
			f := newStaleFixture(t, sc)
			opt := f.options("pr-a")
			first := f.apply(opt)
			if first.Result != report.NeedsAttention || first.Transaction == nil || first.Transaction.Status != "PARTIAL" {
				t.Fatalf("the apply of the open pull request: %s", observed(first, f.state()))
			}
			id := first.Transaction.ID
			if err := os.WriteFile(ready, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			kind.merge(f)
			f.dev.run(f.dev.repo, "git", "push", "-q", "origin", "main")
			f.ci.run(f.ci.repo, "git", "fetch", "-q", "origin")

			planned, planLog := f.planLogged(opt.PlanOptions)
			retried, retryLog := f.applyLogged(opt)
			t.Logf("| %s | PARTIAL | %s, writes [%s] | %s, transaction %s |", kind.name, row(planned), writes(planned), row(retried), retried.Transaction.Status)
			if planned.Result != report.OK || len(planned.Findings) != 0 || writes(planned) != "bad replace pending" {
				t.Errorf("the plan, want what is left of the transaction: %s", observed(planned, f.state()))
			}
			if retried.Result != report.OK || len(retried.Findings) != 0 || retried.Transaction == nil || retried.Transaction.ID != id || retried.Transaction.Status != "COMMITTED" {
				t.Errorf("the apply, want the retry of transaction %s to be committed: %s", id, observed(retried, f.state()))
			}
			for _, log := range []string{planLog, retryLog} {
				if !strings.Contains(log, "transaction "+id+" applied a part of it (PARTIAL)") || strings.Contains(log, "warning") {
					t.Errorf("the log does not name the transaction:\n%s", log)
				}
			}
			// The transaction is now the record that the change was applied.
			again, againLog := f.applyLogged(opt)
			nothingLeft(t, "an apply after the retry", again, againLog, id)
		})
	}
	paths := map[registry.Status][]registry.Status{
		registry.Reserved: nil, registry.Applying: {registry.Applying}, registry.Applied: {registry.Applying, registry.Applied}, registry.Quarantined: toQuarantined,
	}
	for _, status := range []registry.Status{registry.Reserved, registry.Applying, registry.Applied, registry.Quarantined} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			f := newStaleFixture(t, mergedCase())
			opt := f.options("pr-a")
			// Another process has reserved the change, and may be applying it.
			head := strings.TrimSpace(f.ci.run(f.ci.repo, "git", "rev-parse", "origin/pr-a"))
			logTx(t, f.c, registry.Tx{ID: "OTHER", PRRef: opt.PRRef, HeadSHA: head, Claims: []footprint.Claim{claim("w", "addr:terraform_data.a")}}, paths[status]...)
			f.mergeA(mergeKinds[2].merge, false)
			before := loaded(t, f.c)

			planned, planLog := f.planLogged(opt.PlanOptions)
			applied, applyLog := f.applyLogged(opt)
			t.Logf("| squash | %s | %s | %s |", status, row(planned), row(applied))
			for command, rep := range map[string]report.Report{"plan": planned, "apply": applied} {
				if rep.Result != report.OK || len(rep.Findings) != 0 || len(rep.Writes) != 0 || rep.Transaction != nil {
					t.Errorf("%s beside a transaction that is %s, want ok with nothing to do: %s", command, status, observed(rep, f.state()))
				}
			}
			for _, log := range []string{planLog, applyLog} {
				if !strings.Contains(log, "transaction OTHER of it is "+string(status)) {
					t.Errorf("the log does not name the transaction:\n%s", log)
				}
			}
			if status == registry.Quarantined && !strings.Contains(applyLog, "tfbraid recover OTHER") {
				t.Errorf("the log does not say what ends the transaction:\n%s", applyLog)
			}
			if after := loaded(t, f.c); !reflect.DeepEqual(after, before) || f.state() != notApplied {
				t.Errorf("the registry or the state changed:\n%+v\n%+v\n%s", before, after, f.state())
			}
		})
	}
}

// A pull request is applied, gets another commit, and is merged before that
// one is applied. Its transaction applied a part of what the base branch now
// has: it is no record of the rest, and the apply of the new head is told
// that the change is merged and not applied.
func TestMergedPullRequestThatGotMoreAfterItsApply(t *testing.T) {
	engineBinary(t)
	f := newStaleFixture(t, mergedCase())
	opt := f.options("pr-a")
	first := f.apply(opt)
	if first.Result != report.OK || first.Transaction == nil || first.Transaction.Status != "COMMITTED" {
		t.Fatalf("the apply of the open pull request: %s", observed(first, f.state()))
	}
	// One more commit, which changes another resource, and the merge.
	f.dev.run(f.dev.repo, "git", "checkout", "-q", "pr-a")
	f.dev.commit(map[string]string{"u.tf": staleResource("u", "u2")})
	f.dev.run(f.dev.repo, "git", "push", "-q", "origin", "pr-a")
	f.dev.run(f.dev.repo, "git", "checkout", "-q", "main")
	f.mergeA(mergeKinds[2].merge, false)

	planned, _ := f.planLogged(opt.PlanOptions)
	mergedNotApplied(t, "plan", planned, false)
	rep, _ := f.applyLogged(opt)
	mergedNotApplied(t, "apply", rep, true)
	if len(rep.Findings) == 1 && !strings.Contains(rep.Findings[0].Message, "transaction "+first.Transaction.ID+" of the pull request applied another commit of it, "+first.HeadSHA[:12]) {
		t.Errorf("the message does not say what the transaction applied: %s", rep.Findings[0].Message)
	}
	if got := f.state(); got != isApplied {
		t.Fatalf("the state has [%s], want [%s]", got, isApplied)
	}
	// Landed, the transaction releases what it holds, and reconcile applies
	// what the base branch has beyond it.
	if _, err := Land(ctx, LandOptions{Dir: f.dev.root, Engine: f.dev.bin, Coordinator: f.c, PRRef: opt.PRRef}); err != nil {
		t.Fatal(err)
	}
	rc := ReconcileOptions{Dir: f.ci.root, Base: "origin/main", Engine: f.ci.bin, Coordinator: f.c, Apply: true, AutoApprove: true, Actor: registry.Actor{Kind: "agent", Name: "test"}}
	repaired, err := Reconcile(ctx, rc)
	if err != nil || repaired.Result != report.OK || f.state() != "a=a1 u=u2" {
		t.Fatalf("reconcile -apply: %s, %v", observed(repaired, f.state()), err)
	}
}

// The tests below need no engine.

// mergedClone returns a clone whose base branch has the pull request pr
// already: the script, run in the remote on the base branch, merges it. The
// clone is fetched afterwards.
func mergedClone(t *testing.T, script string) *remoteAndClone {
	t.Helper()
	r := newRemoteAndClone(t)
	gitScript(t, r.remote, script)
	gitScript(t, r.clone, "git fetch -q origin")
	return r
}

const (
	byMergeCommit = "git merge -q --no-ff --no-edit pr"
	bySquash      = "git merge -q --squash pr; git commit -q -m squashed"
)

// refusedAsMerged checks that an apply was refused, before an engine was
// asked, because its head is in the base branch and nothing says that it was
// applied. It returns the message.
func refusedAsMerged(t *testing.T, rep report.Report, err error) string {
	t.Helper()
	if err != nil {
		t.Fatalf("the apply ended with an error, as one that goes on to the engine: %v", err)
	}
	mergedNotApplied(t, "apply", rep, true)
	if len(rep.Findings) != 1 {
		t.FailNow()
	}
	return rep.Findings[0].Message
}

// A head commit is in the base branch already when the merge of it into the
// base commit changes no file: after a merge commit or a fast-forward, when
// the base commit contains it, and after a squash or a rebase, when the base
// branch has other commits with the same change. An apply of it without a
// record of an apply is refused before anything is planned, and reserves
// nothing; a plan goes on with a note.
func TestMergedHeadIsFound(t *testing.T) {
	for _, how := range []struct {
		name, script, head string
		contained          bool
	}{
		{"merge commit", byMergeCommit, "origin/pr", true},
		{"fast-forward", "git checkout -q pr; git merge -q --no-edit main; git checkout -q main; git merge -q --ff-only pr", "origin/pr", true},
		{"squash", bySquash, "origin/pr", false},
		{"rebase", "git checkout -q -b rebased pr; git rebase -q main; git checkout -q main; git merge -q --ff-only rebased", "origin/pr", false},
		// The base commit itself, and a branch that is behind it.
		{"the base commit", "", "origin/main", true},
		{"behind the base", "", "origin/main~1", true},
		// Not merged, and nothing to merge: its commits change no file. No
		// commit tells that from a pull request that was squashed.
		{"no change of its own", "git checkout -q pr; git revert --no-edit HEAD >/dev/null; git checkout -q main", "origin/pr", false},
	} {
		t.Run(how.name, func(t *testing.T) {
			r := mergedClone(t, how.script)
			c := logOf(t)
			plan := PlanOptions{Dir: r.clone, Base: "origin/main", Head: how.head, Engine: noEngine, Coordinator: c, PRRef: "o/r#7"}
			apply := ApplyOptions{PlanOptions: plan, Actor: registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true}
			base, head := r.sha(r.clone, "origin/main"), r.sha(r.clone, how.head)
			before := loaded(t, c)
			for _, opt := range []ApplyOptions{apply, {PlanOptions: plan, Actor: apply.Actor, Digest: "sha256:approved"}, {PlanOptions: plan, Actor: apply.Actor, AutoApprove: true, Wait: time.Minute}} {
				rep, err := Apply(ctx, opt)
				message := refusedAsMerged(t, rep, err)
				if rep.BaseSHA != base || rep.HeadSHA != head {
					t.Errorf("the report names base %s and head %s", rep.BaseSHA, rep.HeadSHA)
				}
				want := "The head commit " + head[:12] + " is in the base branch already: the base commit " + base[:12] + " contains it"
				if !how.contained {
					want = "The change of the head commit " + head[:12] + " is in the base branch already: merged into the base commit " + base[:12] + " it changes no file"
				}
				if !strings.HasPrefix(message, want) || !strings.Contains(message, "no transaction of the pull request that applied this commit is committed or has landed") {
					t.Errorf("the message: %s", message)
				}
			}
			if after := loaded(t, c); !reflect.DeepEqual(after, before) {
				t.Errorf("a refused apply changed the registry:\n%+v\n%+v", before, after)
			}
			// A plan is not refused: it goes on to the engine with a note.
			rep, err := Plan(ctx, plan)
			if err == nil || !strings.Contains(err.Error(), noEngine) || findingsOf(rep) != "MERGED_NOT_APPLIED blocking=false [] (apply_base tfbraid reconcile -apply)" {
				t.Errorf("the plan: %s, %v", findingsOf(rep), err)
			}
		})
	}

	// Not in the base branch: a pull request that is open, and one of which
	// the base branch has a part only.
	r := newRemoteAndClone(t)
	c := logOf(t)
	plan := PlanOptions{Dir: r.clone, Base: "origin/main", Head: "origin/pr", Engine: noEngine, Coordinator: c, PRRef: "o/r#7"}
	rep, err := Plan(ctx, plan)
	passes(t, "an open pull request", rep, err)
	gitScript(t, r.remote, bySquash+"; git checkout -q pr; echo 'resource \"terraform_data\" \"c\" {}' > more.tf; git add -A; git commit -q -m more; git checkout -q main")
	gitScript(t, r.clone, "git fetch -q origin")
	rep, err = Plan(ctx, plan)
	passes(t, "a pull request that got a commit after it was squashed", rep, err)
	if _, err := Apply(ctx, ApplyOptions{PlanOptions: plan, Actor: registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true}); err == nil || !strings.Contains(err.Error(), noEngine) {
		t.Errorf("an apply of it did not go on to the engine: %v", err)
	}
}

// What the log knows of the pull request decides what a merged head means.
// A transaction of it that applied this very commit, and is COMMITTED or has
// landed after that, is the record that the change was applied: the apply
// goes on, to find nothing to do. One that has not ended is left to what an
// apply does about it. Anything less is no record, and the apply is refused.
func TestMergedHeadAndTheLog(t *testing.T) {
	const pr = "o/r#7"
	type scene struct {
		name string
		// log fills the coordinator; head is the head commit of the pull request.
		log func(t *testing.T, c coord.Coordinator, head string)
		// by is the transaction that the log line names if the apply goes on;
		// refused is a part of the message if it is refused.
		by, refused string
		noPR        bool
	}
	other := strings.Repeat("0123456789", 4)
	forget := func(t *testing.T, c coord.Coordinator) {
		t.Helper()
		_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
			return registry.Prune(reg, time.Now().Add(48*time.Hour), registry.DefaultOptions()), nil
		})
		if reg := loaded(t, c); err != nil || len(reg.Txs) != 0 || reg.Floor == 0 {
			t.Fatalf("%+v, %v", reg, err)
		}
	}
	scenes := []scene{{
		name: "nothing", log: func(*testing.T, coord.Coordinator, string) {},
		refused: "no transaction of the pull request that applied this commit is committed or has landed",
	}, {
		name: "committed", by: "transaction A applied it (COMMITTED)",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, toCommitted...)
		},
	}, {
		name: "landed", by: "transaction A applied it (LANDED)",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, toLanded...)
		},
	}, {
		name: "landed and forgotten", by: "transaction A applied it (LANDED)",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, toLanded...)
			forget(t, c)
		},
	}, {
		name: "a newer one after one that applied a part", by: "transaction B applied it (COMMITTED)",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, append(toPartial[:2:2], registry.Landed)...)
			logTx(t, c, registry.Tx{ID: "B", PRRef: pr, HeadSHA: head}, toCommitted...)
		},
	}, {
		name: "a rollback that gave up", by: "transaction A applied it (LANDED)",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, toLanded...)
			logTx(t, c, registry.Tx{ID: "UNDO", Kind: "rollback", Reverts: "A"}, registry.Aborted)
		},
	}, {
		name: "of another pull request", refused: "no transaction of the pull request that applied this commit",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: "o/r#8", HeadSHA: head}, toCommitted...)
		},
	}, {
		name: "no pull request named", noPR: true, refused: "No pull request was named (-pr)",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", HeadSHA: head}, toCommitted...)
		},
	}, {
		name: "gave up", refused: "no transaction of the pull request that applied this commit",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, registry.Aborted)
		},
	}, {
		name: "applied another commit", refused: "transaction A of the pull request applied another commit of it, " + other[:12],
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: other}, toCommitted...)
		},
	}, {
		name: "applied another commit, landed and forgotten", refused: "transaction A of the pull request applied another commit of it, " + other[:12],
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: other}, toLanded...)
			forget(t, c)
		},
	}, {
		name: "landed while partial", refused: "transaction A of the pull request landed without having been committed",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, append(toPartial[:2:2], registry.Landed)...)
		},
	}, {
		name: "rolled back", refused: "transaction A of the pull request applied it, and the rollback UNDO has taken that out again",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, toLanded...)
			logTx(t, c, registry.Tx{ID: "UNDO", Kind: "rollback", Reverts: "A"}, toCommitted...)
		},
	}, {
		name: "rolled back, landed and forgotten", refused: "the rollback UNDO has taken that out again",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, toLanded...)
			logTx(t, c, registry.Tx{ID: "UNDO", Kind: "rollback", Reverts: "A"}, toLanded...)
			forget(t, c)
		},
	}}
	// A process that is gone: its lease has run out. One that had only
	// reserved has given up, and one that had begun is quarantined, as the
	// next reservation will record it.
	longAgo := time.Now().Add(-time.Hour)
	scenes = append(scenes, scene{
		name: "reserved, and the lease ran out", refused: "no transaction of the pull request that applied this commit",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTxAt(t, c, longAgo, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head})
		},
	}, scene{
		name: "applying, and the lease ran out", by: "transaction A of it is QUARANTINED: nothing is planned beside it, and \"tfbraid recover A\" has to end it",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTxAt(t, c, longAgo, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, registry.Applying)
		},
	})
	// A transaction that has not ended goes before one that has.
	for status, path := range map[registry.Status][]registry.Status{
		registry.Reserved: nil, registry.Applying: {registry.Applying}, registry.Applied: {registry.Applying, registry.Applied},
		registry.Quarantined: toQuarantined, registry.Partial: toPartial,
	} {
		by := "transaction B of it is " + string(status)
		if status == registry.Partial {
			by = "transaction B applied a part of it (PARTIAL)"
		}
		scenes = append(scenes, scene{
			name: "in flight, " + string(status), by: by,
			log: func(t *testing.T, c coord.Coordinator, head string) {
				logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, toCommitted...)
				logTx(t, c, registry.Tx{ID: "B", PRRef: pr, HeadSHA: head}, path...)
			},
		})
	}
	for how, script := range map[string]string{"merge commit": byMergeCommit, "squash": bySquash} {
		r := mergedClone(t, script)
		head := r.sha(r.clone, "origin/pr")
		for _, sc := range scenes {
			t.Run(subtestName(how, sc.name), func(t *testing.T) {
				c := logOf(t)
				sc.log(t, c, head)
				var log bytes.Buffer
				plan := PlanOptions{Dir: r.clone, Base: "origin/main", Head: "origin/pr", Engine: noEngine, Coordinator: c, PRRef: pr, Log: &log}
				if sc.noPR {
					plan.PRRef = ""
				}
				before := loaded(t, c)
				rep, err := Apply(ctx, ApplyOptions{PlanOptions: plan, Actor: registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true})
				if after := loaded(t, c); !reflect.DeepEqual(after, before) {
					t.Errorf("the apply changed the registry:\n%+v\n%+v", before, after)
				}
				if sc.refused != "" {
					if message := refusedAsMerged(t, rep, err); !strings.Contains(message, sc.refused) {
						t.Errorf("the message lacks %q: %s", sc.refused, message)
					}
					return
				}
				// It went on to the engine, and the log says on whose account.
				if err == nil || !strings.Contains(err.Error(), noEngine) || len(rep.Findings) != 0 {
					t.Fatalf("the apply did not go on to the engine: %s, %v", findingsOf(rep), err)
				}
				if !strings.Contains(log.String(), "the change is in the base branch already, and "+sc.by) {
					t.Errorf("the log lacks %q:\n%s", sc.by, log.String())
				}
			})
		}
	}
}

// A transaction that an apply is told to continue (-tx) is the change's own,
// with or without a pull request. And a PARTIAL transaction that was planned
// for another commit of the pull request is continued with a warning: the
// retry applies what was planned then, and not what came after.
func TestMergedHeadAndTheTransactionThatWasNamed(t *testing.T) {
	r := mergedClone(t, bySquash)
	head := r.sha(r.clone, "origin/pr")
	c := logOf(t)
	logTx(t, c, registry.Tx{ID: "A", HeadSHA: head}, toCommitted...)
	logTx(t, c, registry.Tx{ID: "B", PRRef: "o/r#7", HeadSHA: strings.Repeat("0123456789", 4)}, toPartial...)
	for id, want := range map[string]string{
		"A": "transaction A applied it (COMMITTED)",
		"B": "warning: transaction B was planned for commit 0123456789012345678901234567890123456789, and this is commit " + head,
	} {
		var log bytes.Buffer
		plan := PlanOptions{Dir: r.clone, Base: "origin/main", Head: "origin/pr", Engine: noEngine, Coordinator: c, Log: &log}
		rep, err := Apply(ctx, ApplyOptions{PlanOptions: plan, Actor: registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true, TxID: id})
		if err == nil || !strings.Contains(err.Error(), noEngine) || len(rep.Findings) != 0 || !strings.Contains(log.String(), want) {
			t.Errorf("apply -tx %s: %s, %v\n%s", id, findingsOf(rep), err, log.String())
		}
	}
}
