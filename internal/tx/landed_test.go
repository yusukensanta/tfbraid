package tx

import (
	"context"
	"fmt"
	"os/exec"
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
)

// The tests of this file need no engine: a plan is refused for its base
// commit before an engine is asked anything (DESIGN.md 13.1, "Snapshot
// order"). The same scene with an engine, a state, and applies is in
// stalebase_test.go.

// remoteAndClone is a repository with a base branch and a clone of it, as the
// checkout of a job is one. What is committed to the remote afterwards is in
// the clone only after a fetch.
type remoteAndClone struct {
	t             *testing.T
	remote, clone string
}

func newRemoteAndClone(t *testing.T) *remoteAndClone {
	t.Helper()
	r := &remoteAndClone{t: t, clone: filepath.Join(t.TempDir(), "clone")}
	r.remote = gitRepo(t, `
echo 'resource "terraform_data" "a" {}' > main.tf
git add -A; git commit -q -m base
git branch pr
git commit -q --allow-empty -m first`)
	cmd := exec.Command("git", "clone", "-q", r.remote, r.clone)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return r
}

// commit adds a commit to a branch of the remote and returns it.
func (r *remoteAndClone) commit(branch string) string {
	r.t.Helper()
	return gitScript(r.t, r.remote, "git checkout -q "+branch+"; git commit -q --allow-empty -m more; git rev-parse HEAD; git checkout -q main")
}

func (r *remoteAndClone) sha(dir, rev string) string {
	r.t.Helper()
	return gitScript(r.t, dir, "git rev-parse --verify '"+rev+"^{commit}'")
}

// logOf returns an empty coordinator.
func logOf(t *testing.T) coord.Coordinator {
	t.Helper()
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// applied puts a transaction into the coordinator that is applied and holds
// what it wrote: COMMITTED, as an apply leaves it for its landing.
func applied(t *testing.T, c coord.Coordinator, tx registry.Tx) {
	t.Helper()
	tx.Kind, tx.Actor = cmpOr(tx.Kind, "change"), registry.Actor{Kind: "agent", Name: "test"}
	tx.Claims = []footprint.Claim{claim("w", "addr:terraform_data."+strings.ToLower(tx.ID))}
	_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		tx.SnapshotSeq = reg.Seq
		reg, d, err := registry.Reserve(reg, tx, false, time.Now(), registry.DefaultOptions())
		if err != nil || d.Outcome != registry.Granted {
			return reg, fmt.Errorf("reserve %s: %s, %v", tx.ID, d.Outcome, err)
		}
		for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed} {
			if reg, err = registry.Advance(reg, tx.ID, 1, to, time.Now(), registry.DefaultOptions()); err != nil {
				return reg, err
			}
		}
		return reg, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func loaded(t *testing.T, c coord.Coordinator) registry.Registry {
	t.Helper()
	reg, _, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// landedAt lands a transaction with the commit given, as a landing in a
// checkout at that commit does.
func landedAt(t *testing.T, c coord.Coordinator, id, commit string) {
	t.Helper()
	_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		return registry.Land(reg, id, 1, commit, time.Now(), registry.DefaultOptions())
	})
	if err != nil {
		t.Fatal(err)
	}
}

func ids(landings []registry.Landing) string {
	var out []string
	for _, l := range landings {
		out = append(out, l.TxID)
	}
	return strings.Join(out, " ")
}

// Which landings a base commit lacks: those whose commit is neither the base
// commit nor one of its ancestors, and that released up to the log position
// that was read before the base commit.
func TestBaseLacks(t *testing.T) {
	r := newRemoteAndClone(t)
	old, first := r.sha(r.clone, "origin/main~1"), r.sha(r.clone, "origin/main")
	second := r.commit("main") // after the clone was made: it does not have it
	aside := r.commit("pr")
	gitScript(t, r.clone, "git fetch -q origin pr") // has it, and the base branch does not

	// A registry in which each of these is the commit of a landing.
	reg := registry.New()
	for _, l := range []struct{ id, commit string }{
		{"ANCESTOR", old}, {"SAME", first}, {"NOCOMMIT", ""}, {"UNKNOWN", second}, {"ASIDE", aside}, {"LATER", second},
	} {
		tx := registry.Tx{
			ID: l.id, Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "test"}, PRRef: "o/r#" + l.id, SnapshotSeq: reg.Seq,
			Claims: []footprint.Claim{claim("w", "addr:t."+l.id)},
		}
		var err error
		if reg, _, err = registry.Reserve(reg, tx, false, time.Now(), registry.DefaultOptions()); err != nil {
			t.Fatal(err)
		}
		for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed} {
			if reg, err = registry.Advance(reg, l.id, 1, to, time.Now(), registry.DefaultOptions()); err != nil {
				t.Fatal(err)
			}
		}
		if reg, err = registry.Land(reg, l.id, 1, l.commit, time.Now(), registry.DefaultOptions()); err != nil {
			t.Fatal(err)
		}
	}
	later, _ := reg.Find("LATER")
	// The log position of a plan that read the registry before LATER landed:
	// that one is concurrent with the plan, and the reservation deals with it.
	seq := later.ReleasedSeq - 1
	checked := reg.Landings(seq)
	if got := ids(checked); got != "ANCESTOR SAME UNKNOWN ASIDE" {
		t.Fatalf("landings to check at %d: %s", seq, got)
	}

	lacking, err := baseLacks(ctx, r.clone, first, checked)
	if err != nil || ids(lacking) != "UNKNOWN ASIDE" {
		t.Errorf("the base commit %s lacks %q, %v", first, ids(lacking), err)
	}
	if len(lacking) == 2 && (lacking[0].SHA != second || lacking[0].PRRef != "o/r#UNKNOWN") {
		t.Errorf("%+v", lacking[0])
	}
	// An older base commit lacks more, and with a fetch the newest lacks only
	// what is on no base branch.
	if lacking, err := baseLacks(ctx, r.clone, old, checked); err != nil || ids(lacking) != "SAME UNKNOWN ASIDE" {
		t.Errorf("the base commit %s lacks %q, %v", old, ids(lacking), err)
	}
	gitScript(t, r.clone, "git fetch -q origin main")
	if lacking, err := baseLacks(ctx, r.clone, r.sha(r.clone, "origin/main"), reg.Landings(reg.Seq)); err != nil || ids(lacking) != "ASIDE" {
		t.Errorf("after a fetch the base commit lacks %q, %v", ids(lacking), err)
	}
	// A commit that was recorded from a side branch is lacking until the base
	// branch has it, which a merge that takes nothing of it gives, too.
	gitScript(t, r.remote, "git merge -q -s ours --no-edit "+aside)
	gitScript(t, r.clone, "git fetch -q origin main")
	if lacking, err := baseLacks(ctx, r.clone, r.sha(r.clone, "origin/main"), reg.Landings(reg.Seq)); err != nil || len(lacking) != 0 {
		t.Errorf("with that commit merged into the base branch, the base commit lacks %q, %v", ids(lacking), err)
	}
	if lacking, err := baseLacks(ctx, r.clone, first, nil); err != nil || lacking != nil {
		t.Errorf("no landing: %+v, %v", lacking, err)
	}

	// What is no full commit ID is contained in nothing, and git is not asked:
	// it could take it for an option, or for the name of something else.
	for _, name := range []string{"", "main", "origin/main", first[:12], "--help", strings.ToUpper(first), first + "0"} {
		if in, err := contains(ctx, r.clone, first, name); in || err != nil {
			t.Errorf("contains %q: %t, %v", name, in, err)
		}
	}
	// A question that was not answered is an error, and not a yes or a no.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := baseLacks(cancelled, r.clone, first, checked); err == nil {
		t.Error("a cancelled check gave an answer")
	}
}

func TestTrackedBranch(t *testing.T) {
	r := newRemoteAndClone(t)
	gitScript(t, r.clone, "git branch local origin/main; git tag v1; git remote add team/infra "+r.remote+"; git fetch -q team/infra")
	for ref, want := range map[string][2]string{
		"origin/main":                {"origin", "main"},
		"refs/remotes/origin/main":   {"origin", "main"},
		"team/infra/pr":              {"team/infra", "pr"},
		"main":                       {}, // a local branch: nothing to fetch says how it moves
		"local":                      {},
		"v1":                         {},
		"HEAD":                       {},
		r.sha(r.clone, "HEAD"):       {},
		"origin/main~1":              {},
		"origin/none":                {},
		"--upload-pack=x":            {},
		"refs/remotes/origin/nobody": {},
	} {
		if remote, branch := trackedBranch(ctx, r.clone, ref); remote != want[0] || branch != want[1] {
			t.Errorf("%s: %q %q, want %q", ref, remote, branch, want)
		}
	}
}

// staleFinding returns the one finding of a report that was refused for its
// base commit.
func staleFinding(t *testing.T, rep report.Report, err error) report.Finding {
	t.Helper()
	if err != nil || rep.Result != report.Blocked || rep.ExitCode() != 3 || len(rep.Findings) != 1 || rep.Findings[0].Code != "STALE_BASE" ||
		!rep.Findings[0].Blocking {
		t.Fatalf("want one blocking finding STALE_BASE: %+v, %v", rep, err)
	}
	if rep.Transaction != nil || rep.Writes != nil || rep.Footprint != nil {
		t.Errorf("something was planned on a stale base: %+v", rep)
	}
	return rep.Findings[0]
}

// noEngine stands for the engine in a test that must not get as far as
// running one. A plan that does get there ends with an error that names it.
const noEngine = "tfbraid-test-no-engine"

// passes checks that a plan was not refused for its base commit: it went on
// to the engine, which is not there.
func passes(t *testing.T, when string, rep report.Report, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), noEngine) || len(rep.Findings) != 0 {
		t.Errorf("%s: the plan did not go on to the engine: %+v, %v", when, rep, err)
	}
}

// A plan and an apply on a base commit from before a landing are refused,
// before anything is planned, and say which transactions the base lacks and
// what brings it up to date.
func TestPlanRefusesAStaleBase(t *testing.T) {
	r := newRemoteAndClone(t)
	c := logOf(t)
	plan := PlanOptions{Dir: r.clone, Base: "origin/main", Head: "origin/pr", Engine: noEngine, Coordinator: c, PRRef: "o/r#2"}
	apply := ApplyOptions{PlanOptions: plan, Actor: registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true}

	// Nothing has landed, and then something without a commit, as an older
	// tfbraid lands it: it cannot be checked, and is passed over.
	rep, err := Plan(ctx, plan)
	passes(t, "nothing landed", rep, err)
	applied(t, c, registry.Tx{ID: "OLD", PRRef: "o/r#0"})
	landedAt(t, c, "OLD", "")
	rep, err = Plan(ctx, plan)
	passes(t, "a landing without a commit", rep, err)
	// One that landed at a commit that the clone has in its base branch.
	applied(t, c, registry.Tx{ID: "IN", PRRef: "o/r#1"})
	landedAt(t, c, "IN", r.sha(r.clone, "origin/main"))
	rep, err = Plan(ctx, plan)
	passes(t, "a landing that the base has", rep, err)

	// Two more merge on the remote and land there. The clone is not fetched.
	applied(t, c, registry.Tx{ID: "A", PRRef: "o/r#41"})
	applied(t, c, registry.Tx{ID: "B"})
	stale := r.sha(r.clone, "origin/main")
	landedAt(t, c, "A", r.commit("main"))
	newest := r.commit("main")
	landedAt(t, c, "B", newest)

	want := []report.TxRef{{Tx: "A", Status: "LANDED", PRRef: "o/r#41"}, {Tx: "B", Status: "LANDED"}}
	fetch := []string{"git", "fetch", "origin", "+refs/heads/main:refs/remotes/origin/main"}
	rep, err = Plan(ctx, plan)
	f := staleFinding(t, rep, err)
	if rep.Command != "plan" || rep.BaseSHA != stale || rep.HeadSHA != r.sha(r.clone, "origin/pr") {
		t.Errorf("%+v", rep)
	}
	if !reflect.DeepEqual(f.ConflictsWith, want) {
		t.Errorf("the base lacks %+v, want %+v", f.ConflictsWith, want)
	}
	if !reflect.DeepEqual(f.NextActions, []report.Action{{Action: "fetch", Command: fetch}}) {
		t.Errorf("next actions %+v", f.NextActions)
	}
	// The message is for a person: which commits, and what to do. It names no
	// branch of the repository.
	for _, text := range []string{stale[:12], newest[:12], "2 transactions that have landed", `"git fetch origin main"`, "run the command again"} {
		if !strings.Contains(f.Message, text) {
			t.Errorf("the message lacks %q: %s", text, f.Message)
		}
	}
	md := rep.Markdown()
	if !strings.Contains(md, "**Blocked: STALE_BASE.**") || !strings.Contains(md, "- transaction `A` (LANDED) of `o/r#41`\n- transaction `B` (LANDED)\n\nWhat can be done: fetch.") {
		t.Errorf("the comment:\n%s", md)
	}

	// An apply is refused alike, reserves nothing, and leaves no ticket.
	before := loaded(t, c)
	rep, err = Apply(ctx, apply)
	if f := staleFinding(t, rep, err); rep.Command != "apply" || !reflect.DeepEqual(f.ConflictsWith, want) {
		t.Errorf("%+v", rep)
	}
	waiting := apply
	waiting.Wait = time.Minute
	rep, err = Apply(ctx, waiting)
	staleFinding(t, rep, err)
	if after := loaded(t, c); !reflect.DeepEqual(after, before) {
		t.Errorf("a refused apply changed the registry:\n%+v\n%+v", before, after)
	}

	// A base that is named as a commit, or as a local branch, has no command
	// that fetches it.
	for _, base := range []string{stale, "main"} {
		named := plan
		named.Base = base
		rep, err = Plan(ctx, named)
		if f := staleFinding(t, rep, err); !reflect.DeepEqual(f.NextActions, []report.Action{{Action: "fetch"}}) {
			t.Errorf("base %s: next actions %+v", base, f.NextActions)
		}
	}

	// A landing after the plan read the log position is not checked by this
	// plan: it is concurrent, and the reservation finds it if it conflicts.
	// The clone is as fresh as the log position that is read.
	gitScript(t, r.clone, "git fetch -q origin")
	applied(t, c, registry.Tx{ID: "C"})
	concurrent := plan
	concurrent.Coordinator = &landing{Coordinator: c, after: func() { landedAt(t, c, "C", r.commit("main")) }}
	rep, err = Plan(ctx, concurrent)
	passes(t, "a landing after the log position", rep, err)
	// The next plan reads a position after it, and its base must have it.
	rep, err = Plan(ctx, concurrent)
	if f := staleFinding(t, rep, err); !reflect.DeepEqual(f.ConflictsWith, []report.TxRef{{Tx: "C", Status: "LANDED"}}) {
		t.Errorf("%+v", f)
	}

	// The command of the finding brings the base up to date.
	cmd := exec.Command(fetch[0], fetch[1:]...)
	cmd.Dir = r.clone
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %v\n%s", fetch, err, out)
	}
	rep, err = Plan(ctx, plan)
	passes(t, "after the fetch", rep, err)
	if _, err := Apply(ctx, apply); err == nil || !strings.Contains(err.Error(), noEngine) {
		t.Errorf("an apply after the fetch: %v", err)
	}
}

// The registry forgets a landing after a day, and keeps its commit: a clone
// that was fetched before it is still refused.
func TestPlanRefusesABaseFromBeforeAForgottenLanding(t *testing.T) {
	r := newRemoteAndClone(t)
	c := logOf(t)
	applied(t, c, registry.Tx{ID: "A", PRRef: "o/r#41"})
	landedAt(t, c, "A", r.commit("main"))
	_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		return registry.Prune(reg, time.Now().Add(48*time.Hour), registry.DefaultOptions()), nil
	})
	if reg := loaded(t, c); err != nil || len(reg.Txs) != 0 || reg.ForgottenBase.TxID != "A" {
		t.Fatalf("%+v, %v", reg, err)
	}
	plan := PlanOptions{Dir: r.clone, Base: "origin/main", Head: "origin/pr", Engine: noEngine, Coordinator: c}
	rep, err := Plan(ctx, plan)
	if f := staleFinding(t, rep, err); !reflect.DeepEqual(f.ConflictsWith, []report.TxRef{{Tx: "A", Status: "LANDED", PRRef: "o/r#41"}}) {
		t.Errorf("%+v", f)
	}
	gitScript(t, r.clone, "git fetch -q origin")
	rep, err = Plan(ctx, plan)
	passes(t, "after the fetch", rep, err)
}

// A landing records the commit that is checked out where it runs, which is
// the base branch after the merge. From the first one on, the registry has
// the format that older versions refuse.
func TestLandRecordsTheCommitOfTheCheckout(t *testing.T) {
	r := newRemoteAndClone(t)
	c := logOf(t)
	head := r.sha(r.clone, "HEAD")
	var log strings.Builder
	land := func(opt LandOptions) registry.Tx {
		t.Helper()
		opt.Coordinator, opt.SkipOutputs, opt.Log = c, true, &log // no engine: nothing is settled
		rep, err := Land(ctx, opt)
		if err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" {
			t.Fatalf("land %+v: %+v, %v", opt, rep, err)
		}
		tx, _ := loaded(t, c).Find(rep.Transaction.ID)
		return tx
	}

	// Where there is no checkout, the landing records none, and says so. The
	// format stays the one that every version reads.
	for i, dir := range []string{t.TempDir(), ""} {
		id := fmt.Sprintf("NOWHERE%d", i)
		applied(t, c, registry.Tx{ID: id})
		log.Reset()
		if tx := land(LandOptions{Dir: dir, TxID: id}); tx.Status != registry.Landed || tx.LandedSHA != "" {
			t.Errorf("landed in %q: %+v", dir, tx)
		}
		if !strings.Contains(log.String(), "warning") || !strings.Contains(log.String(), "records no commit") {
			t.Errorf("landed in %q without a word: %q", dir, log.String())
		}
	}
	if reg := loaded(t, c); reg.Version != registry.FormatVersion {
		t.Errorf("version %d before any commit is recorded", reg.Version)
	}

	applied(t, c, registry.Tx{ID: "A", PRRef: "o/r#1"})
	log.Reset()
	if tx := land(LandOptions{Dir: r.clone, PRRef: "o/r#1"}); tx.LandedSHA != head || log.Len() != 0 {
		t.Errorf("landed with %q, want %s; log %q", tx.LandedSHA, head, log.String())
	}
	reg := loaded(t, c)
	if reg.Version != registry.LandedVersion {
		t.Errorf("version %d after a landing with a commit", reg.Version)
	}
	if got := reg.Landings(reg.Seq); len(got) != 1 || got[0].TxID != "A" || got[0].SHA != head || got[0].PRRef != "o/r#1" {
		t.Errorf("landings %+v", got)
	}
	// A second run of the job, in a checkout that has moved on, changes
	// nothing: the commit is that of the landing.
	gitScript(t, r.clone, "git commit -q --allow-empty -m later")
	if tx := land(LandOptions{Dir: r.clone, TxID: "A"}); tx.LandedSHA != head {
		t.Errorf("landed again with %q, want %s", tx.LandedSHA, head)
	}
	// In a subdirectory, and on a commit that no branch names.
	gitScript(t, r.clone, "mkdir -p env/prod; git checkout -q --detach HEAD~1")
	applied(t, c, registry.Tx{ID: "B"})
	if tx := land(LandOptions{Dir: filepath.Join(r.clone, "env/prod"), TxID: "B"}); tx.LandedSHA != head {
		t.Errorf("landed with %q, want %s", tx.LandedSHA, head)
	}

	// A repair of reconcile applied a commit of the base branch, and that is
	// the one, whatever is checked out where its landing runs.
	base := r.sha(r.clone, "origin/pr")
	applied(t, c, registry.Tx{ID: "REPAIR", Kind: "repair", BaseSHA: base, HeadSHA: base})
	if tx := land(LandOptions{Dir: r.clone, TxID: "REPAIR"}); tx.LandedSHA != base {
		t.Errorf("a repair landed with %q, want the commit that it applied, %s", tx.LandedSHA, base)
	}
	// Recover and a rollback that takes a transaction over release without a
	// landing of the change, and record none.
	applied(t, c, registry.Tx{ID: "RELEASED"})
	_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		return registry.Advance(reg, "RELEASED", 1, registry.Landed, time.Now(), registry.DefaultOptions())
	})
	if tx, _ := loaded(t, c).Find("RELEASED"); err != nil || tx.Status != registry.Landed || tx.LandedSHA != "" {
		t.Errorf("%+v, %v", tx, err)
	}
	var commits []string
	reg = loaded(t, c)
	for _, l := range reg.Landings(reg.Seq) {
		commits = append(commits, l.TxID+"="+l.SHA)
	}
	if want := []string{"A=" + head, "B=" + head, "REPAIR=" + base}; !slices.Equal(commits, want) {
		t.Errorf("landings %v, want %v", commits, want)
	}
}
