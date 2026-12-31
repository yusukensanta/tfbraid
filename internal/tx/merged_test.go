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

	tfjson "github.com/hashicorp/terraform-json"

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
// need no engine: what the log knows of the pull request, and what is made of
// the plan of the base branch.

// mergedCase is one pull request, A, on a base branch that nothing else
// changes. The fixture also makes a pull request B, which changes another
// resource.
func mergedCase() staleCase {
	return staleCase{
		name: "merged",
		base: map[string]string{"a.tf": staleResource("a", "a0"), "u.tf": staleResource("u", "u0")},
		a:    map[string]string{"a.tf": staleResource("a", "a1")},
		b:    map[string]string{"u.tf": staleResource("u", "u1")},
	}
}

// textCase is the same with a pull request A that changes no resource of
// the root module: it edits a text file.
func textCase() staleCase {
	sc := mergedCase()
	sc.a = map[string]string{"README.md": "How this is run.\n"}
	return sc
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

const squash = 2 // in mergeKinds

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
	for file := range f.sc.a {
		if diff := f.ci.run(f.ci.repo, "git", "diff", "origin/main", "origin/pr-a", "--", file); diff != "" {
			f.t.Fatalf("the base branch does not have the change of the pull request:\n%s", diff)
		}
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

const applyBase = "apply_base tfbraid reconcile -apply"

// mergedNotApplied checks that a report has the finding of a pull request
// that is merged while the state lacks what the base branch says, and nothing
// else: the addresses that the base branch would change, the next action,
// and no writes, footprint, or transaction. An apply is blocked by it, and a
// plan carries it as a note. It returns the finding.
func mergedNotApplied(t *testing.T, command string, rep report.Report, blocking bool, addresses, next string) report.Finding {
	t.Helper()
	result, exit := report.OK, 0
	if blocking {
		result, exit = report.Blocked, 3
	}
	if rep.Result != result || rep.ExitCode() != exit || len(rep.Findings) != 1 || rep.Findings[0].Code != "MERGED_NOT_APPLIED" || rep.Findings[0].Blocking != blocking {
		t.Errorf("%s, want %s with MERGED_NOT_APPLIED (blocking: %v): %s", command, result, blocking, observed(rep, ""))
		return report.Finding{}
	}
	if rep.Transaction != nil || len(rep.Writes) != 0 || len(rep.Footprint) != 0 {
		t.Errorf("%s: something was planned for a pull request that is in its base: %+v", command, rep)
	}
	fd := rep.Findings[0]
	if got := strings.Join(fd.Addresses, " "); got != addresses {
		t.Errorf("%s: the finding names [%s], want [%s]", command, got, addresses)
	}
	var actions []string
	for _, a := range fd.NextActions {
		actions = append(actions, strings.TrimSpace(a.Action+" "+strings.Join(append(a.AfterTx, a.Command...), " ")))
	}
	if got := strings.Join(actions, "; "); got != next {
		t.Errorf("%s: the next actions are [%s], want [%s]", command, got, next)
	}
	if !strings.Contains(fd.Message, "in the base branch already") {
		t.Errorf("%s: the message: %s", command, fd.Message)
	}
	return fd
}

// nothingToDo checks the report of a plan or an apply that found nothing to
// do: ok, without a finding, a write, or a transaction, and with the given
// line in its log.
func nothingToDo(t *testing.T, command string, rep report.Report, log, line string) {
	t.Helper()
	if rep.Result != report.OK || rep.ExitCode() != 0 || len(rep.Findings) != 0 || len(rep.Writes) != 0 || rep.Transaction != nil {
		t.Errorf("%s, want ok with nothing to do: %s", command, observed(rep, ""))
	}
	if !strings.Contains(log, "the change is in the base branch already") || !strings.Contains(log, line) {
		t.Errorf("%s: the log lacks %q:\n%s", command, line, log)
	}
}

const stateHasIt = "the state has what the base branch says: nothing is left to apply"

// A pull request is merged, by a merge commit, a fast-forward, a squash, or a
// rebase, and the job that plans or applies it runs afterwards, on a base
// branch that is fetched. What the commands answer depends on what tfbraid
// knows of the change, and where it knows nothing, on the state:
//   - never applied: no transaction, and the state lacks what the base
//     branch says. A plan says so in a note, and an apply is blocked, with a
//     digest or without. Both name the resource and point to reconcile,
//     which then applies the base branch; after that the apply is ok.
//   - never applied, and nothing of this root module: the pull request
//     edits a text file. No transaction, and the state has what the base
//     branch says: ok after the merge, as before it.
//   - applied, and applied and landed: a transaction of the pull request has
//     the change. There is nothing to do, and the log says why.
func TestMergedPullRequest(t *testing.T) {
	engineBinary(t)
	const text = "never applied, nothing of this root module"
	for _, kind := range mergeKinds {
		for _, was := range []string{"never applied", text, "applied", "applied and landed"} {
			t.Run(subtestName(kind.name, was), func(t *testing.T) {
				t.Parallel()
				sc := mergedCase()
				if was == text {
					sc = textCase()
				}
				f := newStaleFixture(t, sc)
				opt := f.options("pr-a")
				// The plan that is approved, while the pull request is open.
				approved, _ := f.planLogged(opt.PlanOptions)
				want := "a update diff"
				if was == text {
					want = "" // it writes nothing, and nobody applies it
				}
				if approved.Result != report.OK || approved.Transaction == nil || writes(approved) != want {
					t.Fatalf("the plan of the open pull request: %s", observed(approved, f.state()))
				}
				// An approval is of the digest and of the commit of the plan.
				withDigest := opt
				withDigest.Head, withDigest.AutoApprove, withDigest.Digest = approved.HeadSHA, false, approved.Transaction.PlanDigest
				id, state := "", notApplied
				if strings.HasPrefix(was, "applied") {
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
				switch was {
				case text:
					nothingToDo(t, "plan", planned, planLog, stateHasIt)
					nothingToDo(t, "apply -auto-approve", auto, autoLog, stateHasIt)
					nothingToDo(t, "apply -digest", byDigest, digestLog, stateHasIt)
					return
				case "applied", "applied and landed":
					by := "transaction " + id + " applied it"
					nothingToDo(t, "plan", planned, planLog, by)
					nothingToDo(t, "apply -auto-approve", auto, autoLog, by)
					nothingToDo(t, "apply -digest", byDigest, digestLog, by)
					// Another digest than the one that the transaction
					// applied is the approval of another plan, as before.
					other := withDigest
					other.Digest = "sha256:" + strings.Repeat("0", 64)
					if rep := f.apply(other); rep.Result != report.Blocked || findingsOf(rep) != "PLAN_CHANGED blocking=true [] (reapprove)" {
						t.Errorf("apply with another digest: %s", observed(rep, f.state()))
					}
					return
				}
				mergedNotApplied(t, "plan", planned, false, "terraform_data.a", applyBase)
				mergedNotApplied(t, "apply -auto-approve", auto, true, "terraform_data.a", applyBase)
				mergedNotApplied(t, "apply -digest", byDigest, true, "terraform_data.a", applyBase)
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
				// Applied by other means than a transaction of the pull
				// request: the state has it, and the apply has nothing to do.
				again, againLog := f.applyLogged(opt)
				nothingToDo(t, "apply after the base branch was applied", again, againLog, stateHasIt)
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
// merge. The retry of a PARTIAL one applies what is left, now from the base
// branch, and ends COMMITTED, as before the check. One that is RESERVED,
// APPLYING, APPLIED, or QUARANTINED holds what the base branch would change:
// the apply is blocked and names it, and the next action is to wait for it,
// or to recover it if it is QUARANTINED, and not to apply the base branch,
// which would meet its reservation. Where the state has what the base branch
// says, such a transaction blocks nothing.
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
			f.mergeA(kind.merge, kind.contained)

			planned, planLog := f.planLogged(opt.PlanOptions)
			retried, retryLog := f.applyLogged(opt)
			t.Logf("| %s | PARTIAL | %s, writes [%s] | %s, transaction %s |", kind.name, row(planned), writes(planned), row(retried), retried.Transaction.Status)
			// The resource has a provisioner, which the plan says in a note.
			if planned.Result != report.OK || findingsOf(planned) != "OPAQUE_EFFECT blocking=false [] ()" || writes(planned) != "bad replace pending" {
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
			nothingToDo(t, "an apply after the retry", again, againLog, "transaction "+id+" applied it")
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
			f.mergeA(mergeKinds[squash].merge, false)
			before := loaded(t, f.c)

			planned, _ := f.planLogged(opt.PlanOptions)
			applied, _ := f.applyLogged(opt)
			t.Logf("| squash | %s | %s | %s |", status, row(planned), row(applied))
			next := "wait OTHER"
			if status == registry.Quarantined {
				next = "recover tfbraid recover OTHER"
			}
			mergedNotApplied(t, "plan", planned, false, "terraform_data.a", next)
			fd := mergedNotApplied(t, "apply", applied, true, "terraform_data.a", next)
			if want := []report.TxRef{{Tx: "OTHER", Status: string(status), PRRef: opt.PRRef}}; !reflect.DeepEqual(fd.ConflictsWith, want) ||
				!strings.Contains(fd.Message, "transaction OTHER of the pull request, which holds them, is "+string(status)) {
				t.Errorf("the finding names %+v, want %+v: %s", fd.ConflictsWith, want, fd.Message)
			}
			if after := loaded(t, f.c); !reflect.DeepEqual(after, before) || f.state() != notApplied {
				t.Errorf("the registry or the state changed:\n%+v\n%+v\n%s", before, after, f.state())
			}
		})
	}
	// The pull request changes no resource, so the state has what the base
	// branch says whatever its transaction is about.
	t.Run("RESERVED, and nothing differs", func(t *testing.T) {
		t.Parallel()
		f := newStaleFixture(t, textCase())
		opt := f.options("pr-a")
		logTx(t, f.c, registry.Tx{ID: "OTHER", PRRef: opt.PRRef, Claims: []footprint.Claim{claim("w", "addr:terraform_data.a")}})
		f.mergeA(mergeKinds[squash].merge, false)
		rep, log := f.applyLogged(opt)
		t.Logf("| squash | RESERVED, and nothing differs | | %s |", row(rep))
		nothingToDo(t, "apply", rep, log, "transaction OTHER of it is RESERVED")
		nothingToDo(t, "apply", rep, log, stateHasIt)
	})
}

// A pull request is applied, gets another commit, and is merged before that
// one is applied. Its transaction applied a part of what the base branch now
// has: it is no record of the rest, and the apply of the new head is told
// which resources the state lacks, also the one that the transaction still
// holds. When it has landed, reconcile applies the base branch there.
func TestMergedPullRequestThatGotMoreAfterItsApply(t *testing.T) {
	engineBinary(t)
	f := newStaleFixture(t, mergedCase())
	opt := f.options("pr-a")
	first := f.apply(opt)
	if first.Result != report.OK || first.Transaction == nil || first.Transaction.Status != "COMMITTED" {
		t.Fatalf("the apply of the open pull request: %s", observed(first, f.state()))
	}
	// One more commit, which changes the same resource again and another
	// one, and the merge.
	f.dev.run(f.dev.repo, "git", "checkout", "-q", "pr-a")
	f.dev.commit(map[string]string{"a.tf": staleResource("a", "a2"), "u.tf": staleResource("u", "u2")})
	f.dev.run(f.dev.repo, "git", "push", "-q", "origin", "pr-a")
	f.dev.run(f.dev.repo, "git", "checkout", "-q", "main")
	f.sc.a = map[string]string{"a.tf": "", "u.tf": ""}
	f.mergeA(mergeKinds[squash].merge, false)

	both := "terraform_data.a terraform_data.u"
	planned, _ := f.planLogged(opt.PlanOptions)
	mergedNotApplied(t, "plan", planned, false, both, applyBase)
	rep, _ := f.applyLogged(opt)
	fd := mergedNotApplied(t, "apply", rep, true, both, applyBase)
	if !strings.Contains(fd.Message, "transaction "+first.Transaction.ID+" of the pull request applied another commit of it, "+first.HeadSHA[:12]) {
		t.Errorf("the message does not say what the transaction applied: %s", fd.Message)
	}
	if got := f.state(); got != isApplied {
		t.Fatalf("the state has [%s], want [%s]", got, isApplied)
	}
	// What it applied is not what the base branch has, so its landing needs a
	// word (landcheck_test.go). Landed, the transaction releases what it holds,
	// and reconcile applies what the base branch has beyond it.
	land := LandOptions{Dir: f.dev.root, Engine: f.dev.bin, PRRef: opt.PRRef}
	refusedLanding(t, f.c, land, "NOT_MERGED")
	land.Unmerged = true
	landedNote(t, f.c, land, "NOT_MERGED")
	rc := ReconcileOptions{Dir: f.ci.root, Base: "origin/main", Engine: f.ci.bin, Coordinator: f.c, Apply: true, AutoApprove: true, Actor: registry.Actor{Kind: "agent", Name: "test"}}
	repaired, err := Reconcile(ctx, rc)
	if err != nil || repaired.Result != report.OK || f.state() != "a=a2 u=u2" {
		t.Fatalf("reconcile -apply: %s, %v", observed(repaired, f.state()), err)
	}
}

// Another pull request, B, is applied and not merged yet: the state is ahead
// of the base branch at what B wrote, and the plan of the base branch would
// undo it. That is B's business, and B holds it. A pull request A that is
// merged and was never applied is told about its own resource only, and one
// whose change the state has is not told anything.
func TestMergedPullRequestBesideAnotherThatIsApplied(t *testing.T) {
	engineBinary(t)
	f := newStaleFixture(t, mergedCase())
	if b := f.apply(f.options("pr-b")); b.Result != report.OK || b.Transaction == nil || b.Transaction.Status != "COMMITTED" || f.state() != "a=a0 u=u1" {
		t.Fatalf("the apply of B: %s", observed(b, f.state()))
	}
	f.mergeA(mergeKinds[squash].merge, false)
	opt := f.options("pr-a")
	rep, log := f.applyLogged(opt)
	mergedNotApplied(t, "apply", rep, true, "terraform_data.a", applyBase)
	const others = "the base branch would change 1 resources that transactions of other pull requests hold: they are left to those"
	if !strings.Contains(log, others) {
		t.Errorf("the log does not say that the change of B is left alone:\n%s", log)
	}
	// The base branch is applied where nothing holds it, which is A's
	// resource. Then nothing of A is left, and B's is still B's.
	rc := ReconcileOptions{Dir: f.ci.root, Base: "origin/main", Engine: f.ci.bin, Coordinator: f.c, Apply: true, AutoApprove: true, Actor: registry.Actor{Kind: "agent", Name: "test"}}
	if repaired, err := Reconcile(ctx, rc); err != nil || f.state() != "a=a1 u=u1" {
		t.Fatalf("reconcile -apply: %s, %v", observed(repaired, f.state()), err)
	}
	rep, log = f.applyLogged(opt)
	nothingToDo(t, "apply beside B", rep, log, others)
	nothingToDo(t, "apply beside B", rep, log, stateHasIt)
	if f.state() != "a=a1 u=u1" {
		t.Errorf("the state has [%s]", f.state())
	}
}

// The tests below need no engine.

// mergedClone returns a clone whose base branch has the pull request pr
// already: the script, run in the remote on the base branch, merges it. The
// clone is fetched afterwards. The pull request changes a file.
func mergedClone(t *testing.T, script string) *remoteAndClone {
	t.Helper()
	r := newRemoteAndClone(t)
	gitScript(t, r.remote, `git checkout -q pr
echo 'resource "terraform_data" "b" {}' > pr.tf
git add -A; git commit -q -m 'the pull request'
git checkout -q main
`+script)
	gitScript(t, r.clone, "git fetch -q origin")
	return r
}

const (
	byMergeCommit = "git merge -q --no-ff --no-edit pr"
	bySquash      = "git merge -q --squash pr; git commit -q -m squashed"
	// inBase begins every line of the log about a head that the base has.
	inBase = "the change is in the base branch already, and "
	// openRecord is the line of a head that no transaction is known to have
	// applied: the plan of the base branch is asked.
	openRecord = inBase + "no transaction of the pull request applied it: the plan of the base branch tells whether the state has it"
)

// wentOn checks that a plan or an apply was not refused before the engine was
// asked: it ended with the error of an engine that is not there, and without
// a finding.
func wentOn(t *testing.T, what string, rep report.Report, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), noEngine) || len(rep.Findings) != 0 {
		t.Errorf("%s did not go on to the engine: %s, %v", what, findingsOf(rep), err)
	}
}

// A head commit is in the base branch already when the merge of it into the
// base commit changes no file: after a merge commit or a fast-forward, when
// the base commit contains it, and after a squash or a rebase, when the base
// branch has other commits with the same change. A plan and an apply say so
// in the log, and go on to the plan of the base branch, which is what tells
// whether the state has the change. They reserve nothing.
func TestMergedHeadIsFound(t *testing.T) {
	for _, how := range []struct{ name, script, head string }{
		{"merge commit", byMergeCommit, "origin/pr"},
		{"fast-forward", "git checkout -q pr; git merge -q --no-edit main; git checkout -q main; git merge -q --ff-only pr", "origin/pr"},
		{"squash", bySquash, "origin/pr"},
		{"rebase", "git checkout -q -b rebased pr; git rebase -q main; git checkout -q main; git merge -q --ff-only rebased", "origin/pr"},
		// The base commit itself, and a commit that is behind it.
		{"the base commit", "", "origin/main"},
		{"behind the base", "", "origin/main~1"},
		// Not merged, and nothing to merge: its commits change no file. No
		// commit tells that from a pull request that was squashed, and the
		// plan of the base branch gives the same answer for both.
		{"no change of its own", "git checkout -q pr; git revert --no-edit HEAD >/dev/null; git checkout -q main", "origin/pr"},
	} {
		t.Run(how.name, func(t *testing.T) {
			r := mergedClone(t, how.script)
			c := logOf(t)
			var log bytes.Buffer
			plan := PlanOptions{Dir: r.clone, Base: "origin/main", Head: how.head, Engine: noEngine, Coordinator: c, PRRef: "o/r#7", Log: &log}
			actor := registry.Actor{Kind: "agent", Name: "test"}
			before := loaded(t, c)
			rep, err := Plan(ctx, plan)
			wentOn(t, "the plan", rep, err)
			// With a digest, the head is the commit, as an approval names it.
			byCommit := plan
			byCommit.Head = r.sha(r.clone, how.head)
			for _, opt := range []ApplyOptions{
				{PlanOptions: plan, Actor: actor, AutoApprove: true}, {PlanOptions: byCommit, Actor: actor, Digest: "sha256:approved"},
				{PlanOptions: plan, Actor: actor, AutoApprove: true, Wait: time.Minute},
			} {
				rep, err := Apply(ctx, opt)
				wentOn(t, "the apply", rep, err)
				if rep.BaseSHA != r.sha(r.clone, "origin/main") || rep.HeadSHA != r.sha(r.clone, how.head) {
					t.Errorf("the report names base %s and head %s", rep.BaseSHA, rep.HeadSHA)
				}
			}
			if got := strings.Count(log.String(), openRecord); got != 4 {
				t.Errorf("the log says %d times that the head is in the base branch, want 4:\n%s", got, log.String())
			}
			if after := loaded(t, c); !reflect.DeepEqual(after, before) {
				t.Errorf("the registry changed:\n%+v\n%+v", before, after)
			}
		})
	}

	// Not in the base branch: a pull request that is open, and one of which
	// the base branch has a part only.
	r := mergedClone(t, "")
	c := logOf(t)
	var log bytes.Buffer
	plan := PlanOptions{Dir: r.clone, Base: "origin/main", Head: "origin/pr", Engine: noEngine, Coordinator: c, PRRef: "o/r#7", Log: &log}
	rep, err := Plan(ctx, plan)
	wentOn(t, "the plan of an open pull request", rep, err)
	gitScript(t, r.remote, bySquash+"; git checkout -q pr; echo 'resource \"terraform_data\" \"c\" {}' > more.tf; git add -A; git commit -q -m more; git checkout -q main")
	gitScript(t, r.clone, "git fetch -q origin")
	rep, err = Apply(ctx, ApplyOptions{PlanOptions: plan, Actor: registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true})
	wentOn(t, "the apply of a pull request that got a commit after it was squashed", rep, err)
	if strings.Contains(log.String(), "in the base branch already") {
		t.Errorf("a pull request with a change of its own was taken for merged:\n%s", log.String())
	}
}

// What the log knows of the pull request is asked first. A transaction of it
// that applied this very commit, and is COMMITTED or has landed after that,
// is the record that the change was applied. A PARTIAL one is continued.
// Anything less leaves it open, and the log says what the nearest
// transaction lacks; the plan of the base branch then decides.
func TestMergedHeadAndTheLog(t *testing.T) {
	const pr = "o/r#7"
	type scene struct {
		name string
		// log fills the coordinator; head is the head commit of the pull request.
		log func(t *testing.T, c coord.Coordinator, head string)
		// want is what the log line says after "the change is in the base
		// branch already, and ".
		want string
		noPR bool
	}
	const (
		asks = ": the plan of the base branch tells whether the state has it"
		none = "no transaction of the pull request applied it" + asks
	)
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
		name: "nothing", log: func(*testing.T, coord.Coordinator, string) {}, want: none,
	}, {
		name: "committed", want: "transaction A applied it (COMMITTED): nothing is left to apply",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, toCommitted...)
		},
	}, {
		name: "landed", want: "transaction A applied it (LANDED): nothing is left to apply",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, toLanded...)
		},
	}, {
		name: "landed and forgotten", want: "transaction A applied it (LANDED)",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, toLanded...)
			forget(t, c)
		},
	}, {
		name: "a newer one after one that applied a part", want: "transaction B applied it (COMMITTED)",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, append(toPartial[:2:2], registry.Landed)...)
			logTx(t, c, registry.Tx{ID: "B", PRRef: pr, HeadSHA: head}, toCommitted...)
		},
	}, {
		name: "a rollback that gave up", want: "transaction A applied it (LANDED)",
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, toLanded...)
			logTx(t, c, registry.Tx{ID: "UNDO", Kind: "rollback", Reverts: "A"}, registry.Aborted)
		},
	}, {
		name: "of another pull request", want: none,
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: "o/r#8", HeadSHA: head}, toCommitted...)
		},
	}, {
		name: "no pull request named", noPR: true, want: "no pull request was named whose transactions could have applied it" + asks,
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", HeadSHA: head}, toCommitted...)
		},
	}, {
		name: "gave up", want: none,
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, registry.Aborted)
		},
	}, {
		name: "applied another commit", want: "transaction A of the pull request applied another commit of it, " + other[:12] + ", and what the pull request got since is not covered by it" + asks,
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: other}, toCommitted...)
		},
	}, {
		name: "applied another commit, landed and forgotten", want: "transaction A of the pull request applied another commit of it, " + other[:12],
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: other}, toLanded...)
			forget(t, c)
		},
	}, {
		name: "landed while partial", want: "transaction A of the pull request landed without having been committed: its apply failed part way (PARTIAL), or a person released it" + asks,
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, append(toPartial[:2:2], registry.Landed)...)
		},
	}, {
		name: "rolled back", want: "transaction A of the pull request applied it, and the rollback UNDO has taken that out again" + asks,
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTx(t, c, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, toLanded...)
			logTx(t, c, registry.Tx{ID: "UNDO", Kind: "rollback", Reverts: "A"}, toCommitted...)
		},
	}, {
		name: "rolled back, landed and forgotten", want: "transaction A of the pull request applied it, and the rollback UNDO has taken that out again",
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
	inFlight := func(id string, status registry.Status) string {
		return "transaction " + id + " of it is " + string(status) + ": the plan of the base branch tells whether something is left for it to do"
	}
	scenes = append(scenes, scene{
		name: "reserved, and the lease ran out", want: none,
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTxAt(t, c, longAgo, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head})
		},
	}, scene{
		name: "applying, and the lease ran out", want: inFlight("A", registry.Quarantined),
		log: func(t *testing.T, c coord.Coordinator, head string) {
			logTxAt(t, c, longAgo, registry.Tx{ID: "A", PRRef: pr, HeadSHA: head}, registry.Applying)
		},
	})
	// A transaction that has not ended goes before one that has.
	for status, path := range map[registry.Status][]registry.Status{
		registry.Reserved: nil, registry.Applying: {registry.Applying}, registry.Applied: {registry.Applying, registry.Applied},
		registry.Quarantined: toQuarantined, registry.Partial: toPartial,
	} {
		want := inFlight("B", status)
		if status == registry.Partial {
			want = "transaction B applied a part of it (PARTIAL): an apply goes on with that transaction"
		}
		scenes = append(scenes, scene{
			name: "in flight, " + string(status), want: want,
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
				started := time.Now()
				rep, err := Apply(ctx, ApplyOptions{PlanOptions: plan, Actor: registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true})
				wentOn(t, "the apply", rep, err)
				// It reserves nothing and records nothing. All that it stores
				// is what the leases that ran out mean, as any reservation
				// does: an apply ends them before it plans.
				after := loaded(t, c)
				if at := registry.Expire(before, started); len(at.Txs) > 0 && len(after.Txs) > 0 && !at.Txs[0].UpdatedAt.Equal(before.Txs[0].UpdatedAt) {
					at.Txs[0].UpdatedAt = after.Txs[0].UpdatedAt // the moment at which the lease was ended
					before = at
				}
				if !reflect.DeepEqual(after, before) {
					t.Errorf("the apply changed the registry:\n%+v\n%+v", before, after)
				}
				if !strings.Contains(log.String(), inBase+sc.want) {
					t.Errorf("the log lacks %q:\n%s", sc.want, log.String())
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
		wentOn(t, "apply -tx "+id, rep, err)
		if !strings.Contains(log.String(), want) {
			t.Errorf("apply -tx %s: the log lacks %q:\n%s", id, want, log.String())
		}
	}
}

// basePlan is a plan that changes the given addresses; an address that ends in
// "=" is in the plan without a change, one that begins with "data." is a
// data source that is read, and one that ends in "+" is imported.
func basePlan(addresses ...string) *tfjson.Plan {
	plan := &tfjson.Plan{}
	for _, a := range addresses {
		rc := &tfjson.ResourceChange{Address: strings.TrimRight(a, "=+"), Mode: tfjson.ManagedResourceMode, Change: &tfjson.Change{Actions: tfjson.Actions{tfjson.ActionUpdate}}}
		switch {
		case strings.HasSuffix(a, "="):
			rc.Change.Actions = tfjson.Actions{tfjson.ActionNoop}
		case strings.HasSuffix(a, "+"):
			rc.Change.Actions, rc.Change.Importing = tfjson.Actions{tfjson.ActionNoop}, &tfjson.Importing{ID: "x"}
		case strings.HasPrefix(a, "data."):
			rc.Mode, rc.Change.Actions = tfjson.DataResourceMode, tfjson.Actions{tfjson.ActionRead}
		}
		plan.ResourceChanges = append(plan.ResourceChanges, rc)
	}
	return plan
}

// Where the log leaves it open whether a merged change was applied, the plan
// of the base branch on the state decides: what it changes is in the base
// branch and not in the state.
func TestUnappliedGoesByThePlanOfTheBase(t *testing.T) {
	const pr = "o/r#7"
	r := mergedClone(t, bySquash)
	base, head := r.sha(r.clone, "origin/main"), r.sha(r.clone, "origin/pr")
	c := logOf(t)
	// What other pull requests hold: OTHER writes t.o and reads t.read, and
	// LANDED has released t.gone. NEAR is of this pull request, applied
	// another commit of it, and holds t.near until it lands.
	logTx(t, c, registry.Tx{ID: "OTHER", PRRef: "o/r#8", Claims: []footprint.Claim{claim("w", "addr:t.o"), claim("r", "addr:t.read")}}, toCommitted...)
	logTx(t, c, registry.Tx{ID: "LANDED", PRRef: "o/r#9", Claims: []footprint.Claim{claim("w", "addr:t.gone")}}, toLanded...)
	logTx(t, c, registry.Tx{ID: "NEAR", PRRef: pr, HeadSHA: strings.Repeat("0123456789", 4), Claims: []footprint.Claim{claim("w", "addr:t.near")}}, toCommitted...)
	opt := PlanOptions{Coordinator: c, PRRef: pr}
	ask := func(t *testing.T, opt PlanOptions, plan *tfjson.Plan) (string, []report.Finding, string) {
		t.Helper()
		var log bytes.Buffer
		opt.Log = &log
		reg := loaded(t, c)
		rec, err := opt.recordOf(ctx, reg, head)
		if err != nil {
			t.Fatal(err)
		}
		findings, err := opt.unapplied(ctx, r.clone, reg, reg.Seq, rec, plan, base, head)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range findings {
			if f.Blocking || !strings.HasPrefix(f.Message, "The change of the head commit "+head[:12]+" is in the base branch already: merged into the base commit "+base[:12]+" it changes no file") {
				t.Errorf("the finding: %+v", f)
			}
			doc := report.New("plan", time.Now())
			doc.Findings = findings
			if md := doc.Markdown(); strings.Contains(md, "No changes to apply") {
				t.Errorf("the comment:\n%s", md)
			}
		}
		var out []string
		for _, f := range findings {
			out = append(out, strings.Join(f.Addresses, " ")+" -> "+findingsOf(report.Report{Findings: []report.Finding{f}}))
		}
		return strings.Join(out, "\n"), findings, log.String()
	}
	const (
		toApply = " -> MERGED_NOT_APPLIED blocking=false [] (" + applyBase + ")"
		noneOf  = "no transaction of the pull request that applied this commit is committed or has landed"
	)
	// Nothing differs: no finding. A change that is none, a data source that
	// is read, and the nil plan of a root module that is not there.
	for _, plan := range []*tfjson.Plan{basePlan(), basePlan("t.a=", "data.t.d"), nil} {
		if got, _, log := ask(t, opt, plan); got != "" || !strings.Contains(log, stateHasIt) {
			t.Errorf("a plan that changes nothing: %s\n%s", got, log)
		}
	}
	// What differs and nothing holds is named, in order and once, an import
	// included; what another pull request holds for writing is left to it,
	// and what it only reads is named, because a reader does not have the
	// state ahead of the base branch; what was released is not held; and
	// what a transaction of this pull request holds is named, because that
	// one did not apply it.
	got, findings, log := ask(t, opt, basePlan("t.b", "t.a", "t.a", "t.i+", "t.same=", "t.o", "t.read", "t.gone", "t.near", "data.t.d"))
	if want := "t.a t.b t.gone t.i t.near t.read" + toApply; got != want {
		t.Errorf("got\n%s, want\n%s", got, want)
	}
	if !strings.Contains(log, "the base branch would change 1 resources that transactions of other pull requests hold") || strings.Contains(log, stateHasIt) {
		t.Errorf("the log:\n%s", log)
	}
	for _, text := range []string{
		"transaction NEAR of the pull request applied another commit of it, 012345678901", "may be of this pull request, or of another one that was merged without being applied",
		`"tfbraid reconcile -apply"`, "has to land first",
	} {
		if !strings.Contains(findings[0].Message, text) {
			t.Errorf("the message lacks %q: %s", text, findings[0].Message)
		}
	}
	// Only what others hold differs: nothing is left for this pull request.
	if got, _, log := ask(t, opt, basePlan("t.o")); got != "" || !strings.Contains(log, "would change 1 resources") || !strings.Contains(log, stateHasIt) {
		t.Errorf("only what another holds differs: %s\n%s", got, log)
	}
	// A reservation of another pull request whose lease ran out before
	// anything began holds nothing, and a rollback that holds an address is
	// no change that is ahead of the base branch: what they claim is named.
	logTxAt(t, c, time.Now().Add(-time.Hour), registry.Tx{ID: "GAVEUP", PRRef: "o/r#11", Claims: []footprint.Claim{claim("w", "addr:t.gaveup")}})
	logTx(t, c, registry.Tx{ID: "ROLLBACK", Kind: "rollback", Reverts: "LANDED", Claims: []footprint.Claim{claim("w", "addr:t.back")}}, registry.Applying)
	if got, _, log := ask(t, opt, basePlan("t.gaveup", "t.back", "t.o")); got != "t.back t.gaveup"+toApply || !strings.Contains(log, "would change 1 resources") {
		t.Errorf("what a reservation that ran out and a rollback claim: %s\n%s", got, log)
	}
	// Who was not told the pull request, or has no coordinator, is told so.
	for text, without := range map[string]PlanOptions{"No pull request was named (-pr)": {Coordinator: c}, "No coordinator was given": {PRRef: "o/r#10"}} {
		if got, findings, _ := ask(t, without, basePlan("t.a")); got != "t.a"+toApply || !strings.Contains(findings[0].Message, text) {
			t.Errorf("want %q: %s, %+v", text, got, findings)
		}
	}
	if _, findings, _ := ask(t, PlanOptions{Coordinator: c, PRRef: "o/r#10"}, basePlan("t.a")); len(findings) != 1 || !strings.Contains(findings[0].Message, noneOf) {
		t.Errorf("a pull request without a transaction: %+v", findings)
	}

	// A transaction of the pull request that has not ended holds what
	// differs: wait for it, or recover it. What it does not hold is to be
	// applied from the base branch, in a finding of its own.
	for status, path := range map[registry.Status][]registry.Status{
		registry.Reserved: nil, registry.Applying: {registry.Applying}, registry.Applied: {registry.Applying, registry.Applied}, registry.Quarantined: toQuarantined,
	} {
		t.Run(string(status), func(t *testing.T) {
			c := logOf(t)
			logTx(t, c, registry.Tx{ID: "MINE", PRRef: pr, HeadSHA: head, Claims: []footprint.Claim{claim("w", "addr:t.a"), claim("r", "addr:t.r")}}, path...)
			opt := PlanOptions{Coordinator: c, PRRef: pr}
			reg := loaded(t, c)
			rec, err := opt.recordOf(ctx, reg, head)
			if err != nil || rec.inFlight == nil || !rec.open() {
				t.Fatalf("%+v, %v", rec, err)
			}
			findings, err := opt.unapplied(ctx, r.clone, reg, reg.Seq, rec, basePlan("t.a", "t.r", "t.free"), base, head)
			if err != nil || len(findings) != 2 {
				t.Fatalf("%+v, %v", findings, err)
			}
			next := []report.Action{{Action: "wait", AfterTx: []string{"MINE"}}}
			switch status {
			case registry.Quarantined:
				next = []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", "MINE"}}}
			case registry.Reserved:
				// It has changed nothing: if it has stopped, it gives up
				// when its lease ends, and the wait has that time. One that
				// applies has none: only recover ends it then.
				mine, _ := reg.Find("MINE")
				if mine.LeaseUntil.IsZero() {
					t.Fatalf("%+v", mine)
				}
				next[0].NotBefore = report.Until(mine.LeaseUntil)
			}
			held := findings[0]
			if held.Code != "MERGED_NOT_APPLIED" || strings.Join(held.Addresses, " ") != "t.a t.r" || !reflect.DeepEqual(held.NextActions, next) ||
				!reflect.DeepEqual(held.ConflictsWith, []report.TxRef{{Tx: "MINE", Status: string(status), PRRef: pr}}) ||
				!strings.Contains(held.Message, "transaction MINE of the pull request, which holds them, is "+string(status)) {
				t.Errorf("what the transaction holds: %+v", held)
			}
			if free := findings[1]; free.Code != "MERGED_NOT_APPLIED" || strings.Join(free.Addresses, " ") != "t.free" || len(free.ConflictsWith) != 0 ||
				!reflect.DeepEqual(free.NextActions, []report.Action{{Action: "apply_base", Command: []string{"tfbraid", "reconcile", "-apply"}}}) {
				t.Errorf("what nothing holds: %+v", free)
			}
			// Nothing differs: the transaction is in nobody's way.
			if findings, err := opt.unapplied(ctx, r.clone, reg, reg.Seq, rec, basePlan("t.a="), base, head); err != nil || len(findings) != 0 {
				t.Errorf("%+v, %v", findings, err)
			}
		})
	}
}

// A retry of a PARTIAL transaction reserved and died before it began, and its
// pull request is merged. In the registry it stands as RESERVED. An apply
// ends its lease before it plans, so that it finds the transaction PARTIAL
// and goes on with it; without that, every apply was told to wait for a
// transaction that nothing would ever end.
func TestApplyEndsTheLeaseOfARetryThatDied(t *testing.T) {
	const pr = "o/r#7"
	r := mergedClone(t, bySquash)
	head := r.sha(r.clone, "origin/pr")
	longAgo := time.Now().Add(-time.Hour)
	c := logOf(t)
	tx := registry.Tx{ID: "MINE", PRRef: pr, HeadSHA: head, Claims: []footprint.Claim{claim("w", "addr:t.a")}}
	logTxAt(t, c, longAgo, tx, toPartial...)
	if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		tx.Kind, tx.Actor, tx.SnapshotSeq, tx.Continues = "change", registry.Actor{Kind: "agent", Name: "test"}, reg.Seq, 1
		next, d, err := registry.Reserve(reg, tx, false, longAgo, registry.DefaultOptions())
		if err == nil && d.Outcome != registry.Granted {
			t.Fatalf("reserve: %+v", d)
		}
		return next, err
	}); err != nil {
		t.Fatal(err)
	}
	opt := ApplyOptions{PlanOptions: PlanOptions{Coordinator: c, PRRef: pr}}
	// As a plan sees it, which stores nothing: in flight, and not continued.
	rec, err := opt.recordOf(ctx, loaded(t, c), head)
	if stored, _ := loaded(t, c).Find("MINE"); err != nil || stored.Status != registry.Reserved || rec.inFlight == nil || rec.continued {
		t.Fatalf("before: stored %s, %+v, %v", stored.Status, rec, err)
	}
	if err := opt.endExpired(); err != nil {
		t.Fatal(err)
	}
	reg := loaded(t, c)
	stored, _ := reg.Find("MINE")
	rec, err = opt.recordOf(ctx, reg, head)
	if err != nil || stored.Status != registry.Partial || !rec.continued {
		t.Fatalf("after: stored %s, %+v, %v", stored.Status, rec, err)
	}
	if earlier, continues, err := opt.earlier(ctx, reg); err != nil || len(earlier) == 0 || continues.id != "MINE" || continues.epoch != stored.Epoch {
		t.Errorf("the plan does not go on with it: %v, %+v, %v", earlier, continues, err)
	}
	// Nothing to end: nothing is written.
	if err := opt.endExpired(); err != nil || !reflect.DeepEqual(loaded(t, c), reg) {
		t.Errorf("a second time changed the registry: %v", err)
	}
}
