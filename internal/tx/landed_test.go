package tx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/config"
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

	// What the base commit lacks, and whether a fetch can bring it.
	lacks := func(dir, base string, landings []registry.Landing) string {
		t.Helper()
		behind, apart, err := baseLacks(ctx, dir, base, landings)
		if err != nil {
			t.Fatal(err)
		}
		return "behind [" + ids(behind) + "] apart [" + ids(apart) + "]"
	}
	// UNKNOWN is not in the clone: a fetch brings it with the base branch.
	// ASIDE is, and it and the base commit both follow the older commit, each
	// on its own: no fetch of the base branch brings it.
	if got := lacks(r.clone, first, checked); got != "behind [UNKNOWN] apart [ASIDE]" {
		t.Errorf("the base commit %s: %s", first, got)
	}
	if behind, _, _ := baseLacks(ctx, r.clone, first, checked); len(behind) != 1 || behind[0].SHA != second || behind[0].PRRef != "o/r#UNKNOWN" {
		t.Errorf("%+v", behind)
	}
	// An older base commit lacks more. The commit of ASIDE follows it, so for
	// all that the clone can tell, the base is only behind.
	if got := lacks(r.clone, old, checked); got != "behind [SAME UNKNOWN ASIDE] apart []" {
		t.Errorf("the base commit %s: %s", old, got)
	}
	// With a fetch the newest lacks only what is on no base branch.
	gitScript(t, r.clone, "git fetch -q origin main")
	if got := lacks(r.clone, r.sha(r.clone, "origin/main"), reg.Landings(reg.Seq)); got != "behind [] apart [ASIDE]" {
		t.Errorf("after a fetch: %s", got)
	}
	// A shallow clone has both commits and not what joins them. What looks
	// apart there may not be: it is taken for behind, and a fetch is asked for.
	shallow := filepath.Join(t.TempDir(), "shallow")
	gitScript(t, r.remote, "git clone -q --depth 1 file://"+r.remote+" "+shallow+"; cd "+shallow+"; git fetch -q --depth 1 origin pr:refs/remotes/origin/pr")
	if got := lacks(shallow, r.sha(shallow, "origin/main"), reg.Landings(reg.Seq)); got != "behind [ANCESTOR SAME ASIDE] apart []" {
		t.Errorf("in a shallow clone: %s", got)
	}
	// A commit that was recorded from a side branch is lacking until the base
	// branch has it, which a merge that takes nothing of it gives, too.
	gitScript(t, r.remote, "git merge -q -s ours --no-edit "+aside)
	gitScript(t, r.clone, "git fetch -q origin main")
	if got := lacks(r.clone, r.sha(r.clone, "origin/main"), reg.Landings(reg.Seq)); got != "behind [] apart []" {
		t.Errorf("with that commit merged into the base branch: %s", got)
	}
	if got := lacks(r.clone, first, nil); got != "behind [] apart []" {
		t.Errorf("no landing: %s", got)
	}

	// What is no full commit ID is contained in nothing, and git is not asked:
	// it could take it for an option, or for the name of something else.
	for _, name := range []string{"", "main", "origin/main", first[:12], "--help", strings.ToUpper(first), first + "0"} {
		if rel, err := relate(ctx, r.clone, first, name); rel != behind || err != nil {
			t.Errorf("relate %q: %d, %v", name, rel, err)
		}
	}
	for commit, want := range map[string]relation{first: within, old: within, second: within, aside: within} {
		if rel, err := relate(ctx, r.clone, r.sha(r.clone, "origin/main"), commit); rel != want || err != nil {
			t.Errorf("relate %s to the base branch that has all: %d, %v", commit, rel, err)
		}
	}
	// A question that was not answered is an error, and not a yes or a no.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := baseLacks(cancelled, r.clone, first, checked); err == nil {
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
		"main":                       {},               // a local branch: nothing to fetch says how it moves
		"pr":                         {"origin", "pr"}, // only remotes have it, on one commit: it is their branch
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
	if !strings.Contains(md, "**Blocked: STALE_BASE.**") || !strings.Contains(md, "- transaction `A` (`LANDED`) of `o/r#41`\n- transaction `B` (`LANDED`)\n\nWhat can be done: fetch.") {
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

	applied(t, c, registry.Tx{ID: "A", PRRef: "o/r#1", BaseSHA: head, HeadSHA: head})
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
	// A second run of the job in the same checkout changes nothing.
	before := loaded(t, c)
	if tx := land(LandOptions{Dir: r.clone, TxID: "A"}); tx.LandedSHA != head || log.Len() != 0 {
		t.Errorf("landed again with %q, want %s; log %q", tx.LandedSHA, head, log.String())
	}
	if after := loaded(t, c); !reflect.DeepEqual(after, before) {
		t.Errorf("a second landing in the same checkout changed the registry:\n%+v\n%+v", before, after)
	}
	// In a subdirectory, and on a commit that no branch names.
	gitScript(t, r.clone, "git commit -q --allow-empty -m later; mkdir -p env/prod; git checkout -q --detach HEAD~1")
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

// A landing in a checkout that was not the base branch records a commit that
// the base branch never gets, and every plan is refused from then on. Landing
// the transaction again, in a checkout of the base branch or with the commit
// named, records that commit in its place.
func TestLandAgainCorrectsTheRecord(t *testing.T) {
	r := newRemoteAndClone(t)
	c := logOf(t)
	var log strings.Builder
	land := func(opt LandOptions) (registry.Tx, error) {
		t.Helper()
		log.Reset()
		opt.Coordinator, opt.SkipOutputs, opt.Log = c, true, &log
		rep, err := Land(ctx, opt)
		if err == nil && (rep.Result != report.OK || rep.Transaction.Status != "LANDED") {
			t.Fatalf("land %+v: %+v", opt, rep)
		}
		tx, _ := loaded(t, c).Find(cmpOr(opt.TxID, "A"))
		return tx, err
	}
	plan := PlanOptions{Dir: r.clone, Base: "origin/main", Head: "origin/pr", Engine: noEngine, Coordinator: c}
	main := r.sha(r.clone, "origin/main")

	// The job checked out the pull request, as it is tested: a commit of its
	// own, which the base branch does not get when the merge is a squash.
	gitScript(t, r.clone, "git checkout -q -b tested origin/pr; git commit -q --allow-empty -m 'the pull request as it was tested'")
	tested := r.sha(r.clone, "HEAD")
	applied(t, c, registry.Tx{ID: "A", PRRef: "o/r#1"})
	if tx, err := land(LandOptions{Dir: r.clone, PRRef: "o/r#1"}); err != nil || tx.LandedSHA != tested {
		t.Fatalf("landed with %q, %v", tx.LandedSHA, err)
	}
	rep, err := Plan(ctx, plan)
	if len(rep.Findings) != 1 || rep.Findings[0].Code != "STALE_BASE" || err != nil {
		t.Fatalf("a plan after a landing in the wrong checkout: %+v, %v", rep, err)
	}
	version := loaded(t, c)

	// Run again where it should have run. One swap, and nothing but the
	// commit differs: the transaction released where it did.
	gitScript(t, r.clone, "git checkout -q --detach origin/main")
	tx, err := land(LandOptions{Dir: r.clone, PRRef: "o/r#1"})
	if err != nil || tx.LandedSHA != main {
		t.Fatalf("landed again with %q, want %s, %v", tx.LandedSHA, main, err)
	}
	for _, text := range []string{"transaction A", tested, main} {
		if !strings.Contains(log.String(), text) {
			t.Errorf("the log of the correction lacks %q: %q", text, log.String())
		}
	}
	corrected := loaded(t, c)
	was, _ := version.Find("A")
	was.LandedSHA = main
	if now, _ := corrected.Find("A"); !reflect.DeepEqual(now, was) || corrected.Seq != version.Seq || corrected.Version != registry.LandedVersion {
		t.Errorf("the correction changed more than the commit:\n%+v\n%+v", was, now)
	}
	rep, err = Plan(ctx, plan)
	passes(t, "after the landing was run again in a checkout of the base branch", rep, err)
	// And again: nothing.
	if tx, err := land(LandOptions{Dir: r.clone, TxID: "A"}); err != nil || tx.LandedSHA != main || log.Len() != 0 {
		t.Errorf("a third run: %q, %v, log %q", tx.LandedSHA, err, log.String())
	}
	if after := loaded(t, c); !reflect.DeepEqual(after, corrected) {
		t.Errorf("a run that corrects nothing changed the registry")
	}

	// Run again in a checkout from before the landing: the record stays.
	// An older commit in its place would let plans from before the change
	// pass again. Whoever means it names the commit with -base.
	gitScript(t, r.clone, "git checkout -q --detach origin/main~1")
	older := r.sha(r.clone, "HEAD")
	if tx, err := land(LandOptions{Dir: r.clone, TxID: "A"}); err != nil || tx.LandedSHA != main {
		t.Fatalf("landed again in an older checkout: %q, want %s kept, %v", tx.LandedSHA, main, err)
	}
	for _, text := range []string{"keeps commit " + main, older, "-base"} {
		if !strings.Contains(log.String(), text) {
			t.Errorf("the log of the run in an older checkout lacks %q: %q", text, log.String())
		}
	}
	if after := loaded(t, c); !reflect.DeepEqual(after, corrected) {
		t.Errorf("a run in an older checkout changed the registry")
	}
	if tx, err := land(LandOptions{Dir: r.clone, TxID: "A", Base: older}); err != nil || tx.LandedSHA != older {
		t.Errorf("landed again with -base and an older commit: %q, want %s, %v", tx.LandedSHA, older, err)
	}
	// A clone that does not have the recorded commit cannot tell older from
	// newer: the record stays as well.
	elsewhere := r.commit("main")
	applied(t, c, registry.Tx{ID: "ELSEWHERE"})
	if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		tx, _ := reg.Find("ELSEWHERE")
		return registry.Land(reg, "ELSEWHERE", tx.Epoch, elsewhere, time.Now(), registry.DefaultOptions())
	}); err != nil {
		t.Fatal(err)
	}
	if tx, err := land(LandOptions{Dir: r.clone, TxID: "ELSEWHERE"}); err != nil || tx.LandedSHA != elsewhere {
		t.Errorf("landed again in a clone without the recorded commit: %q, want %s kept, %v", tx.LandedSHA, elsewhere, err)
	}
	if tx, err := land(LandOptions{Dir: r.clone, TxID: "ELSEWHERE", Base: "origin/main"}); err != nil || tx.LandedSHA != main {
		t.Fatalf("named with -base: %q, %v", tx.LandedSHA, err)
	}
	gitScript(t, r.clone, "git checkout -q --detach origin/main")
	if tx, err := land(LandOptions{Dir: r.clone, TxID: "A", Base: "origin/main"}); err != nil || tx.LandedSHA != main {
		t.Fatalf("put back: %q, %v", tx.LandedSHA, err)
	}

	// With -base the checkout does not count: the commit that is named does.
	gitScript(t, r.clone, "git checkout -q tested")
	if tx, err := land(LandOptions{Dir: r.clone, TxID: "A"}); err != nil || tx.LandedSHA != tested {
		t.Fatalf("landed in the wrong checkout again: %q, %v", tx.LandedSHA, err)
	}
	if tx, err := land(LandOptions{Dir: r.clone, TxID: "A", Base: "origin/main"}); err != nil || tx.LandedSHA != main {
		t.Errorf("landed again with -base: %q, want %s, %v", tx.LandedSHA, main, err)
	}
	applied(t, c, registry.Tx{ID: "B"})
	if tx, err := land(LandOptions{Dir: r.clone, TxID: "B", Base: "origin/main"}); err != nil || tx.LandedSHA != main {
		t.Errorf("a first landing with -base: %q, want %s, %v", tx.LandedSHA, main, err)
	}
	// A base that names no commit is an error, and nothing is released or
	// recorded: whoever names one wants it recorded.
	applied(t, c, registry.Tx{ID: "C"})
	for _, base := range []string{"origin/nobody", "--all", "HEAD:main.tf"} {
		for _, id := range []string{"A", "C"} {
			before := loaded(t, c)
			if _, err := land(LandOptions{Dir: r.clone, TxID: id, Base: base}); err == nil || !strings.Contains(err.Error(), "names no commit") {
				t.Errorf("land %s -base %s: %v", id, base, err)
			}
			if after := loaded(t, c); !reflect.DeepEqual(after, before) {
				t.Errorf("land %s -base %s failed and changed the registry", id, base)
			}
		}
	}
	// A repair records what it applied, and -base says otherwise.
	applied(t, c, registry.Tx{ID: "REPAIR", Kind: "repair", BaseSHA: tested, HeadSHA: tested})
	if tx, err := land(LandOptions{Dir: r.clone, TxID: "REPAIR"}); err != nil || tx.LandedSHA != tested {
		t.Fatalf("a repair: %q, %v", tx.LandedSHA, err)
	}
	gitScript(t, r.clone, "git checkout -q --detach origin/main")
	if tx, err := land(LandOptions{Dir: r.clone, TxID: "REPAIR"}); err != nil || tx.LandedSHA != tested || log.Len() != 0 {
		t.Errorf("a repair that is landed again without -base: %q, %v, log %q", tx.LandedSHA, err, log.String())
	}
	if tx, err := land(LandOptions{Dir: r.clone, TxID: "REPAIR", Base: "origin/main"}); err != nil || tx.LandedSHA != main {
		t.Errorf("a repair that is landed again with -base: %q, %v", tx.LandedSHA, err)
	}
	// A transaction that landed without a record gets one by a second run,
	// and a run that can read no commit takes none away.
	applied(t, c, registry.Tx{ID: "BARE"})
	if tx, err := land(LandOptions{Dir: t.TempDir(), TxID: "BARE"}); err != nil || tx.LandedSHA != "" {
		t.Fatalf("landed outside a checkout: %q, %v", tx.LandedSHA, err)
	}
	if tx, err := land(LandOptions{Dir: r.clone, TxID: "BARE"}); err != nil || tx.LandedSHA != main || !strings.Contains(log.String(), "without a recorded commit") {
		t.Errorf("landed again in a checkout: %q, %v, log %q", tx.LandedSHA, err, log.String())
	}
	if tx, err := land(LandOptions{Dir: t.TempDir(), TxID: "BARE"}); err != nil || tx.LandedSHA != main || log.Len() != 0 {
		t.Errorf("landed again outside a checkout: %q, %v, log %q", tx.LandedSHA, err, log.String())
	}
	rep, err = Plan(ctx, plan)
	passes(t, "with every record on the base branch", rep, err)

	// What the registry has forgotten has no record of its own. The commit
	// that stands for it is not corrected by landing again, and the log says
	// what does remove it.
	gitScript(t, r.clone, "git checkout -q tested")
	if _, err := land(LandOptions{Dir: r.clone, TxID: "C"}); err != nil {
		t.Fatal(err)
	}
	_, err = coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		return registry.Prune(reg, time.Now().Add(48*time.Hour), registry.DefaultOptions()), nil
	})
	if reg := loaded(t, c); err != nil || len(reg.Txs) != 0 || reg.ForgottenBase.TxID != "C" || reg.ForgottenBase.SHA != tested {
		t.Fatalf("%+v, %v", reg, err)
	}
	gitScript(t, r.clone, "git checkout -q --detach origin/main")
	forgotten := loaded(t, c)
	log.Reset()
	rep, err = Land(ctx, LandOptions{Dir: r.clone, TxID: "C", Coordinator: c, SkipOutputs: true, Log: &log})
	if err != nil || rep.Result != report.OK || rep.Transaction.Status != "LANDED" || !strings.Contains(log.String(), "recover -forget-base") {
		t.Errorf("landing a forgotten transaction again: %+v, %v, log %q", rep, err, log.String())
	}
	if after := loaded(t, c); !reflect.DeepEqual(after, forgotten) {
		t.Errorf("landing a forgotten transaction again changed the registry")
	}
	rep, err = Plan(ctx, plan)
	if len(rep.Findings) != 1 || rep.Findings[0].Code != "STALE_BASE" || err != nil {
		t.Errorf("a plan with a forgotten record that does not fit: %+v, %v", rep, err)
	}
}

// findingsOf returns the code, the next action, and the transactions of each
// finding of a report.
func findingsOf(rep report.Report) string {
	var out []string
	for _, f := range rep.Findings {
		var txs, actions []string
		for _, ref := range f.ConflictsWith {
			txs = append(txs, ref.Tx)
		}
		for _, a := range f.NextActions {
			actions = append(actions, strings.TrimSpace(a.Action+" "+strings.Join(a.Command, " ")))
		}
		out = append(out, fmt.Sprintf("%s blocking=%t [%s] (%s)", f.Code, f.Blocking, strings.Join(txs, " "), strings.Join(actions, "; ")))
	}
	return strings.Join(out, " | ")
}

// A base that is behind is told from a record that does not fit the base. For
// the first a fetch helps. For the second the clone has the recorded commit,
// and it and the base commit have gone apart: the finding has the same code,
// says so, and leaves the next step to a person. Then the person's way out,
// recover -forget-base, removes every record, and the plan passes.
func TestPlanTellsARecordThatDoesNotFitTheBase(t *testing.T) {
	r := newRemoteAndClone(t)
	c := logOf(t)
	plan := PlanOptions{Dir: r.clone, Base: "origin/main", Head: "origin/pr", Engine: noEngine, Coordinator: c}
	base := r.sha(r.clone, "origin/main")
	const fetch = "fetch git fetch origin +refs/heads/main:refs/remotes/origin/main"
	const ask = "ask_human tfbraid recover -forget-base"

	// WRONG landed in a checkout of the pull request as it was tested, which
	// this clone has. BEHIND landed on the base branch after the clone was
	// made, and FETCHED likewise, on a commit that the clone has got since
	// without its base branch moving. The pull request of GONE was tested in
	// another clone: this one does not have the commit.
	gitScript(t, r.clone, "git checkout -q -b tested origin/pr; git commit -q --allow-empty -m tested; git checkout -q --detach origin/main")
	tested := r.sha(r.clone, "tested")
	applied(t, c, registry.Tx{ID: "WRONG", PRRef: "o/r#7"})
	landedAt(t, c, "WRONG", tested)
	rep, err := Plan(ctx, plan)
	if got := findingsOf(rep); got != "STALE_BASE blocking=true [WRONG] ("+ask+")" || err != nil || rep.Result != report.Blocked || rep.ExitCode() != 3 {
		t.Fatalf("%s, %v", got, err)
	}
	apart := rep.Findings[0]
	for _, text := range []string{
		tested[:12], base[:12], "although this clone has it", "a fetch does not help", "Nothing was planned",
		"not the base branch", "rewritten", `"tfbraid land"`, "-base", `"tfbraid recover -forget-base"`, "nothing then checks the base commit",
	} {
		if !strings.Contains(apart.Message, text) {
			t.Errorf("the message lacks %q: %s", text, apart.Message)
		}
	}
	if strings.Contains(apart.Message, "Fetch the base branch") {
		t.Errorf("a fetch is asked for where none helps: %s", apart.Message)
	}
	md := rep.Markdown()
	if !strings.Contains(md, "**Blocked: STALE_BASE.**") || !strings.Contains(md, "- transaction `WRONG` (`LANDED`) of `o/r#7`\n\nWhat can be done: ask human.") {
		t.Errorf("the comment:\n%s", md)
	}

	applied(t, c, registry.Tx{ID: "BEHIND"})
	landedAt(t, c, "BEHIND", r.commit("main"))
	applied(t, c, registry.Tx{ID: "FETCHED"})
	newest := r.commit("main")
	landedAt(t, c, "FETCHED", newest)
	gitScript(t, r.clone, "git fetch -q origin main:refs/remotes/origin/elsewhere; git update-ref refs/remotes/origin/main "+base)
	applied(t, c, registry.Tx{ID: "GONE"})
	landedAt(t, c, "GONE", gitScript(t, r.remote, "git checkout -q --detach pr; git commit -q --allow-empty -m 'tested elsewhere'; git rev-parse HEAD; git checkout -q main"))

	// Two findings with one code: what a fetch may bring, in the order of the
	// landings, and what it cannot.
	rep, err = Plan(ctx, plan)
	if got, want := findingsOf(rep), "STALE_BASE blocking=true [BEHIND FETCHED GONE] ("+fetch+") | STALE_BASE blocking=true [WRONG] ("+ask+")"; got != want || err != nil {
		t.Fatalf("got  %s\nwant %s, %v", got, want, err)
	}
	// Where a fetch may help, the message also says what to do if it does not.
	behind := rep.Findings[0]
	for _, text := range []string{
		base[:12], "3 transactions that have landed", `"git fetch origin main"`, "If the base branch is up to date and still lacks that commit",
		`"tfbraid land"`, `"tfbraid recover -forget-base"`,
	} {
		if !strings.Contains(behind.Message, text) {
			t.Errorf("the message lacks %q: %s", text, behind.Message)
		}
	}
	// A fetch brings what is on the base branch, and no more.
	gitScript(t, r.clone, "git fetch -q origin")
	rep, err = Plan(ctx, plan)
	if got, want := findingsOf(rep), "STALE_BASE blocking=true [GONE] ("+fetch+") | STALE_BASE blocking=true [WRONG] ("+ask+")"; got != want || err != nil {
		t.Fatalf("after a fetch:\ngot  %s\nwant %s, %v", got, want, err)
	}
	want := func(fetch, ask string) string {
		return "STALE_BASE blocking=true [GONE] (" + fetch + ") | STALE_BASE blocking=true [WRONG] (" + ask + ")"
	}
	// An apply, and reconcile with and without -apply, are refused alike,
	// before an engine is asked: reconcile would take what landed for a
	// difference between the configuration and the real resources.
	if rep, err := Apply(ctx, ApplyOptions{PlanOptions: plan, Actor: registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true}); findingsOf(rep) != want(fetch, ask) || err != nil {
		t.Errorf("apply: %s, %v", findingsOf(rep), err)
	}
	for _, opt := range []ReconcileOptions{{}, {DryRun: true}, {Apply: true, AutoApprove: true}} {
		opt.Dir, opt.Base, opt.Engine, opt.Coordinator = r.clone, "origin/main", noEngine, c
		rep, err := Reconcile(ctx, opt)
		if findingsOf(rep) != want(fetch, ask) || err != nil || rep.Result != report.Blocked || rep.Command != "reconcile" || rep.Reconciliation != nil ||
			rep.BaseSHA != r.sha(r.clone, "origin/main") {
			t.Errorf("reconcile %+v: %+v, %v", opt, rep, err)
		}
	}
	if v, err := c.Verifications(ctx); err != nil || len(v) != 0 {
		t.Errorf("a reconcile that compared nothing recorded a position: %+v, %v", v, err)
	}

	// The way out that a person has. The registry is as before but for the
	// commits, and the next plan goes on to the engine.
	before := loaded(t, c)
	var log strings.Builder
	rep, err = ForgetBase(ctx, ForgetBaseOptions{Coordinator: c, Log: &log})
	if got := findingsOf(rep); got != "STALE_BASE blocking=false [WRONG BEHIND FETCHED GONE] ()" || err != nil || rep.Result != report.OK ||
		rep.Command != "recover" || rep.ExitCode() != 0 || rep.Transaction != nil {
		t.Fatalf("recover -forget-base: %s, %+v, %v", got, rep, err)
	}
	note := rep.Findings[0].Message
	for _, text := range []string{"4 landings", tested[:12], newest[:12], "Until the next landing records a commit, nothing checks"} {
		if !strings.Contains(note, text) {
			t.Errorf("the note lacks %q: %s", text, note)
		}
	}
	for _, text := range []string{"commit " + tested + ", of the landing of transaction WRONG", "transaction GONE", "until the next landing, nothing checks"} {
		if !strings.Contains(log.String(), text) {
			t.Errorf("the log lacks %q: %s", text, log.String())
		}
	}
	after := loaded(t, c)
	if got := after.Landings(after.Seq); len(got) != 0 || after.Seq != before.Seq || after.Floor != before.Floor || len(after.Txs) != len(before.Txs) {
		t.Errorf("after: %+v", after)
	}
	for i, tx := range before.Txs {
		tx.LandedSHA = ""
		if !reflect.DeepEqual(after.Txs[i], tx) {
			t.Errorf("recover -forget-base changed more than the commit of %s:\n%+v\n%+v", tx.ID, tx, after.Txs[i])
		}
	}
	rep, err = Plan(ctx, plan)
	passes(t, "after recover -forget-base", rep, err)
	if _, err := Reconcile(ctx, ReconcileOptions{Dir: r.clone, Base: "origin/main", Engine: noEngine, Coordinator: c}); err == nil || !strings.Contains(err.Error(), noEngine) {
		t.Errorf("reconcile after recover -forget-base did not go on to the engine: %v", err)
	}
	// A second run finds nothing to remove, and says so.
	rep, err = ForgetBase(ctx, ForgetBaseOptions{Coordinator: c})
	if got := findingsOf(rep); got != "STALE_BASE blocking=false [] ()" || err != nil || !strings.Contains(rep.Findings[0].Message, "nothing was removed") {
		t.Errorf("a second recover -forget-base: %s, %v", got, err)
	}
	if again := loaded(t, c); !reflect.DeepEqual(again, after) {
		t.Errorf("a second recover -forget-base changed the registry")
	}
	// The next landing records a commit, and the check is back.
	applied(t, c, registry.Tx{ID: "NEXT"})
	landedAt(t, c, "NEXT", r.commit("main"))
	rep, err = Plan(ctx, plan)
	if got := findingsOf(rep); got != "STALE_BASE blocking=true [NEXT] ("+fetch+")" || err != nil {
		t.Errorf("after the next landing: %s, %v", got, err)
	}
	if _, err := ForgetBase(ctx, ForgetBaseOptions{}); err == nil {
		t.Error("recover -forget-base without a coordinator")
	}
}

// recover -forget-base removes the commit that stands for the landings that
// the registry has forgotten, too: nothing else can.
func TestForgetBaseRemovesTheForgottenRecord(t *testing.T) {
	r := newRemoteAndClone(t)
	c := logOf(t)
	gitScript(t, r.clone, "git checkout -q -b tested origin/pr; git commit -q --allow-empty -m tested")
	applied(t, c, registry.Tx{ID: "A", PRRef: "o/r#1"})
	landedAt(t, c, "A", r.sha(r.clone, "tested"))
	_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		return registry.Prune(reg, time.Now().Add(48*time.Hour), registry.DefaultOptions()), nil
	})
	if reg := loaded(t, c); err != nil || len(reg.Txs) != 0 || reg.ForgottenBase.TxID != "A" {
		t.Fatalf("%+v, %v", reg, err)
	}
	plan := PlanOptions{Dir: r.clone, Base: "origin/main", Head: "origin/pr", Engine: noEngine, Coordinator: c}
	rep, err := Plan(ctx, plan)
	if got := findingsOf(rep); got != "STALE_BASE blocking=true [A] (ask_human tfbraid recover -forget-base)" || err != nil {
		t.Fatalf("%s, %v", got, err)
	}
	rep, err = ForgetBase(ctx, ForgetBaseOptions{Coordinator: c})
	if got := findingsOf(rep); got != "STALE_BASE blocking=false [A] ()" || err != nil {
		t.Fatalf("%s, %v", got, err)
	}
	if reg := loaded(t, c); reg.ForgottenBase != (registry.Landing{}) || reg.Floor == 0 || reg.Version != registry.LandedVersion {
		t.Errorf("%+v", reg)
	}
	rep, err = Plan(ctx, plan)
	passes(t, "after recover -forget-base", rep, err)
}

// A shallow clone can be at the newest commit of the base branch and still
// not show that it contains what a landing recorded: it lacks the history
// between the two. The plan is refused, and the finding says that it is the
// history that has to be fetched. A job that checks out with a depth, as
// actions/checkout does unless it is told otherwise, gets this for reconcile,
// rollback, and every other command that checks its base.
func TestPlanInAShallowClone(t *testing.T) {
	r := newRemoteAndClone(t)
	c := logOf(t)
	applied(t, c, registry.Tx{ID: "A"})
	landedAt(t, c, "A", r.sha(r.remote, "main")) // on the base branch
	r.commit("main")
	shallow := filepath.Join(t.TempDir(), "shallow")
	gitScript(t, r.remote, "git clone -q --depth 1 file://"+r.remote+" "+shallow)
	if r.sha(shallow, "origin/main") != r.sha(r.remote, "main") {
		t.Fatal("the shallow clone is not at the base branch")
	}

	plan := PlanOptions{Dir: shallow, Base: "origin/main", Head: "origin/main", Engine: noEngine, Coordinator: c}
	rep, err := Plan(ctx, plan)
	fetch := []string{"git", "fetch", "--unshallow", "origin", "+refs/heads/main:refs/remotes/origin/main"}
	f := staleFinding(t, rep, err)
	if !reflect.DeepEqual(f.NextActions, []report.Action{{Action: "fetch", Command: fetch}}) {
		t.Errorf("next actions %+v", f.NextActions)
	}
	for _, text := range []string{"This clone is shallow", `"git fetch --unshallow"`, "fetch-depth: 0"} {
		if !strings.Contains(f.Message, text) {
			t.Errorf("the message lacks %q: %s", text, f.Message)
		}
	}
	// Reconcile compares what is checked out, which no fetch is named for.
	rep, err = Reconcile(ctx, ReconcileOptions{Dir: shallow, Base: "HEAD", Engine: noEngine, Coordinator: c})
	if f := staleFinding(t, rep, err); !reflect.DeepEqual(f.NextActions, []report.Action{{Action: "fetch"}}) || !strings.Contains(f.Message, "This clone is shallow") {
		t.Errorf("reconcile: %+v", f)
	}
	// A clone with its history is not told about depth.
	applied(t, c, registry.Tx{ID: "B"})
	landedAt(t, c, "B", r.commit("main"))
	rep, err = Plan(ctx, PlanOptions{Dir: r.clone, Base: "origin/main", Head: "origin/pr", Engine: noEngine, Coordinator: c})
	if f := staleFinding(t, rep, err); strings.Contains(f.Message, "shallow") {
		t.Errorf("a whole clone: %s", f.Message)
	}

	// The command of the finding fetches the history, and with it the base
	// branch as it is by now.
	cmd := exec.Command(fetch[0], fetch[1:]...)
	cmd.Dir = shallow
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %v\n%s", fetch, err, out)
	}
	rep, err = Plan(ctx, plan)
	passes(t, "with the history", rep, err)
}

// refusesEvents is a coordinator whose journal takes nothing.
type refusesEvents struct{ coord.Coordinator }

func (refusesEvents) AppendEvent(context.Context, string, coord.Event) error {
	return errors.New("the journal is closed")
}

// Who landed a transaction is in its journal, written as the last thing
// before the release. A landing that is refused writes nothing, and one that
// cannot write it does not land. A journal without an event of an attempt
// gets none: a tfbraid that does not know the event would take it for one.
func TestLandRecordsWhoRanIt(t *testing.T) {
	r := newRemoteAndClone(t)
	c := logOf(t)
	base, pr := r.sha(r.clone, "HEAD"), r.sha(r.clone, "origin/pr")
	// journalled is applied with a journal as an attempt leaves one.
	journalled := func(tx registry.Tx, events ...string) {
		t.Helper()
		applied(t, c, tx)
		for _, typ := range events {
			if err := c.AppendEvent(ctx, tx.ID, coord.Event{At: time.Now(), Type: typ, IDKey: "epoch", IDValue: "1"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	who := func(id string) (out []string) {
		t.Helper()
		events, err := c.Events(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for i, e := range events {
			if e.Type != coord.EventLandRun {
				continue
			}
			if e.IDKey != coord.EventActor || e.Address != "" || e.At.IsZero() || i != len(events)-1 {
				t.Errorf("%s: event %d of %d: %+v", id, i, len(events), e)
			}
			out = append(out, e.IDValue)
		}
		return out
	}
	land := func(c coord.Coordinator, opt LandOptions) (report.Report, error) {
		opt.Dir, opt.Coordinator, opt.SkipOutputs, opt.Log = r.clone, c, true, io.Discard // no engine: nothing is settled
		return Land(ctx, opt)
	}

	journalled(registry.Tx{ID: "NAMED", BaseSHA: pr, HeadSHA: pr}, eventJournalBegun, eventJournalComplete)
	rep, err := land(c, LandOptions{TxID: "NAMED", Actor: registry.Actor{Kind: "agent", Name: "lander"}})
	if err != nil || rep.Transaction.Status != "LANDED" {
		t.Fatalf("%+v, %v", rep, err)
	}
	if got := who("NAMED"); !slices.Equal(got, []string{"agent:lander"}) {
		t.Errorf("the journal names %q", got)
	}
	// A second run changes nothing, and ends nothing: it is not recorded.
	if _, err := land(c, LandOptions{TxID: "NAMED", Actor: registry.Actor{Kind: "human", Name: "again"}}); err != nil {
		t.Fatal(err)
	}
	if got := who("NAMED"); len(got) != 1 {
		t.Errorf("after a second run the journal names %q", got)
	}

	// A caller that names nobody is on record all the same.
	journalled(registry.Tx{ID: "NOBODY", BaseSHA: pr, HeadSHA: pr}, eventJournalBegun)
	if _, err := land(c, LandOptions{TxID: "NOBODY"}); err != nil {
		t.Fatal(err)
	}
	if got := who("NOBODY"); !slices.Equal(got, []string{"system:unknown"}) {
		t.Errorf("the journal names %q", got)
	}

	// No journal, as a repair that only read resources again has none, and
	// one with nothing but who ran recover: they land, and stay as they are.
	for id, events := range map[string][]string{"EMPTY": nil, "ASKED": {coord.EventRecoverRun}} {
		journalled(registry.Tx{ID: id, Kind: "repair", BaseSHA: pr, HeadSHA: pr}, events...)
		if rep, err := land(c, LandOptions{TxID: id, Actor: registry.Actor{Kind: "human", Name: "me"}}); err != nil || rep.Transaction.Status != "LANDED" {
			t.Fatalf("%s: %+v, %v", id, rep, err)
		}
		if after, err := c.Events(ctx, id); err != nil || len(after) != len(events) {
			t.Errorf("%s: the journal has %+v, %v", id, after, err)
		}
	}

	// The base branch does not have this change: refused, and nobody ended it.
	changed := gitScript(t, r.remote, "git checkout -q pr; echo '# more' >> main.tf; git commit -q -a -m change; git rev-parse HEAD; git checkout -q main")
	gitScript(t, r.clone, "git fetch -q origin")
	journalled(registry.Tx{ID: "REFUSED", BaseSHA: base, HeadSHA: changed}, eventJournalBegun)
	rep, err = land(c, LandOptions{TxID: "REFUSED", Actor: registry.Actor{Kind: "human", Name: "me"}})
	if err != nil || rep.Result != report.Blocked {
		t.Fatalf("%+v, %v", rep, err)
	}
	if got := who("REFUSED"); len(got) != 0 {
		t.Errorf("a refused landing is in the journal: %q", got)
	}

	// What cannot be recorded is not done.
	journalled(registry.Tx{ID: "CLOSED", BaseSHA: pr, HeadSHA: pr}, eventJournalBegun)
	if rep, err := land(refusesEvents{c}, LandOptions{TxID: "CLOSED"}); err == nil || !strings.Contains(err.Error(), "the journal is closed") {
		t.Fatalf("%+v, %v", rep, err)
	}
	if tx, _ := loaded(t, c).Find("CLOSED"); tx.Status != registry.Committed {
		t.Errorf("landed without a record of who: %s", tx.Status)
	}
}

// The base of a landing can be named as the clone has it or by the bare name
// of the branch, and a name that is no commit says where it was looked for.
func TestLandTakesBothNamesOfTheBase(t *testing.T) {
	r := newRemoteAndClone(t)
	c := logOf(t)
	pr := r.sha(r.clone, "origin/pr")
	gitScript(t, r.clone, "git remote add fork "+r.remote)
	land := func(id, base string) (registry.Tx, error) {
		t.Helper()
		applied(t, c, registry.Tx{ID: id, BaseSHA: pr, HeadSHA: pr})
		_, err := Land(ctx, LandOptions{Dir: r.clone, TxID: id, Base: base, Coordinator: c, SkipOutputs: true, Log: io.Discard})
		tx, _ := loaded(t, c).Find(id)
		return tx, err
	}
	// The clone has no local branch pr: it is the branch of origin.
	for id, base := range map[string]string{"BARE": "pr", "REMOTE": "origin/pr", "FULL": "refs/remotes/origin/pr"} {
		if tx, err := land(id, base); err != nil || tx.Status != registry.Landed || tx.LandedSHA != pr {
			t.Errorf("-base %s: %+v, %v", base, tx, err)
		}
	}
	tx, err := land("NONE", "nowhere")
	if err == nil || tx.Status != registry.Committed || !strings.Contains(err.Error(), `-base "nowhere" names no commit`) ||
		!strings.Contains(err.Error(), "and as the branch of origin (refs/remotes/origin/nowhere)") || strings.Contains(err.Error(), "as the ID of an object") {
		t.Errorf("%+v, %v", tx, err)
	}
	// Only origin is asked: a branch that another remote has is no commit,
	// and where both have it, it is the one of origin.
	gitScript(t, r.clone, "git update-ref refs/remotes/fork/theirs HEAD && git update-ref refs/remotes/fork/pr HEAD")
	if tx, err := land("FORK", "theirs"); err == nil || errors.Is(err, config.ErrAmbiguous) || tx.Status != registry.Committed {
		t.Errorf("%+v, %v", tx, err)
	}
	if tx, err := land("BOTH", "pr"); err != nil || tx.LandedSHA != pr {
		t.Errorf("%+v, %v", tx, err)
	}
	// A tag of that name on another commit: refused, and nothing is recorded.
	gitScript(t, r.clone, "git tag pr HEAD")
	if tx, err := land("TAG", "pr"); !errors.Is(err, config.ErrAmbiguous) || tx.Status != registry.Committed {
		t.Errorf("%+v, %v", tx, err)
	}
}

// With Base, the outputs are settled with the commit that the landing records,
// by its ID: the name is read once. A name that moves while the landing runs,
// to a commit with another backend, changes neither what is recorded nor what
// the work tree is compared with.
//
// The engine is a script, so this runs without one. It moves the branch when
// it is asked for its version, which is the first thing that settling does.
func TestLandSettlesWithTheCommitThatItRecords(t *testing.T) {
	backend := func(path string) string {
		return "terraform {\n  backend \"local\" {\n    path = \"" + path + "\"\n  }\n}\nresource \"terraform_data\" \"moves\" {}\n"
	}
	repo := gitRepo(t, "printf '%s' '"+backend("one.tfstate")+"' > main.tf; git add -A; git commit -q -m base; git commit -q --allow-empty -m merged\n"+
		"git checkout -q -b next; printf '%s' '"+backend("other.tfstate")+"' > main.tf; git commit -q -a -m later; git checkout -q main")
	sha := func(rev string) string { return gitScript(t, repo, "git rev-parse --verify "+rev+"^{commit}") }
	base, merged, later := sha("main~1"), sha("main"), sha("next")
	asked := filepath.Join(t.TempDir(), "asked")
	engine := filepath.Join(t.TempDir(), "terraform")
	if err := os.WriteFile(engine, []byte(`#!/bin/sh
echo "$*" >> '`+asked+`'
case "$1" in
version) git -C '`+repo+`' update-ref refs/heads/main `+later+` && echo "Terraform v1.6.6" ;;
state) echo '{"version": 4, "serial": 1, "lineage": "x", "resources": []}' ;;
*) exit 1 ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	c := logOf(t)
	applied(t, c, registry.Tx{ID: "MOVES", BaseSHA: base, HeadSHA: base})
	var log strings.Builder
	rep, err := Land(ctx, LandOptions{Dir: repo, TxID: "MOVES", Base: "main", Engine: engine, Coordinator: c, Log: &log})
	if err != nil || rep.Result != report.OK || len(rep.Findings) != 0 {
		t.Fatalf("%v %+v\n%s", err, rep, log.String())
	}
	if tx, _ := loaded(t, c).Find("MOVES"); tx.Status != registry.Landed || tx.LandedSHA != merged {
		t.Errorf("recorded %s as %s, want %s", tx.Status, tx.LandedSHA, merged)
	}
	if now := sha("main"); now != later {
		t.Fatalf("the name did not move, so nothing was tested: main is %s", now)
	}
	// It got as far as the state, which is read after the comparison.
	if said, _ := os.ReadFile(asked); !strings.Contains(string(said), "version\n") || !strings.Contains(string(said), "state pull") {
		t.Errorf("the engine was asked for:\n%s", said)
	}
}
