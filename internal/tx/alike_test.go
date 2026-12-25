package tx

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// The tests of this file are about changes that the plans of base and head
// show alike and that belong to the transaction all the same (DESIGN.md 13.1
// step 2, 13.7 "Retry").

// newAlikeFixture is an applied configuration with a coordinator.
func newAlikeFixture(t *testing.T, files map[string]string) *applyFixture {
	t.Helper()
	f := newFixture(t, ".", "", files)
	db := filepath.Join(t.TempDir(), "log.db")
	c, err := sqlite.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &applyFixture{f, c, db}
}

// input returns the input of a root resource in the shared state.
func (f *applyFixture) input(name string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "terraform.tfstate"))
	if err != nil {
		f.t.Fatal(err)
	}
	var st struct {
		Resources []struct {
			Name      string
			Instances []struct {
				Attributes struct{ Input struct{ Value string } }
			}
		}
	}
	if err := json.Unmarshal(data, &st); err != nil {
		f.t.Fatal(err)
	}
	for _, r := range st.Resources {
		if r.Name == name && len(r.Instances) == 1 {
			return r.Instances[0].Attributes.Input.Value
		}
	}
	f.t.Fatalf("the state has no resource %s", name)
	return ""
}

// landed merges the branch of a transaction into main, lands the transaction,
// and checks that the configuration has nothing left to do at the given
// resources. Other resources may have: what only the base branch planned is
// not the transaction's.
func (f *applyFixture) landed(id, branch string, names ...string) {
	f.t.Helper()
	f.run(f.repo, "git", "merge", "-q", "--no-edit", branch)
	f.land(LandOptions{TxID: id})
	args := []string{"plan", "-detailed-exitcode", "-refresh=false"}
	for _, name := range names {
		args = append(args, "-target=terraform_data."+name)
	}
	f.run(f.root, f.bin, args...) // fails with exit code 2 if something is left
}

// The base branch has a change that is not applied yet. What reads the
// changed resource is planned with a value that is not known, by base and
// head alike, whatever the pull request made of its expression.
func TestApplyWhatTheBaseBranchPlansWithOtherValues(t *testing.T) {
	const (
		up    = `resource "terraform_data" "up" { input = "%s" }`
		block = `resource "terraform_data" "block" { input = terraform_data.up.output }`
		far   = `resource "terraform_data" "far" { input = terraform_data.block.output }`
		local = "locals { suffix = \"s0\" }\nresource \"terraform_data\" \"local\" { input = \"${terraform_data.up.output}-${local.suffix}\" }"
		other = `resource "terraform_data" "other" { input = terraform_data.up.output }`
		alone = `resource "terraform_data" "alone" { input = "x0" }`
	)
	f := newAlikeFixture(t, map[string]string{
		"up.tf": strings.Replace(up, "%s", "u0", 1), "block.tf": block, "far.tf": far, "local.tf": local, "other.tf": other, "alone.tf": alone,
	})
	// On the base branch and not applied.
	f.commit(map[string]string{"up.tf": strings.Replace(up, "%s", "u1", 1)})
	f.branch("block", map[string]string{"block.tf": strings.Replace(block, "terraform_data.up.output", `"${terraform_data.up.output}-pr"`, 1)})
	f.branch("local", map[string]string{"local.tf": strings.Replace(local, "s0", "s1", 1)})
	f.branch("alone", map[string]string{"alone.tf": strings.Replace(alone, "x0", "x1", 1)})

	t.Run("a change that has nothing to do with it", func(t *testing.T) {
		// The pending change and what follows from it stay out.
		if got := writes(f.plan("alone", f.c)); got != "alone update diff" {
			t.Errorf("writes %q", got)
		}
	})
	t.Run("the definition of the reader changed", func(t *testing.T) {
		// far reads block: its value is the pull request's, too. other reads
		// only what the base branch changed, and is not this change's.
		const want = "block update diff, far update diff, up update pending"
		planned := f.plan("block", f.c)
		if got := writes(planned); got != want {
			t.Errorf("plan writes %q, want %q", got, want)
		}
		rep := f.apply(f.options("block"))
		if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" {
			t.Fatalf("%+v %+v", rep, rep.Findings)
		}
		if got := writes(rep); got != want || rep.Transaction.PlanDigest != planned.Transaction.PlanDigest {
			t.Errorf("apply writes %q, want %q; digests %s and %s", got, want, rep.Transaction.PlanDigest, planned.Transaction.PlanDigest)
		}
		if up, block, far, other := f.input("up"), f.input("block"), f.input("far"), f.input("other"); up != "u1" || block != "u1-pr" || far != "u1-pr" || other != "u0" {
			t.Errorf("state: up=%s block=%s far=%s other=%s", up, block, far, other)
		}
		for name, w := range f.recorded(rep.Transaction.ID) {
			if w.Outcome != "applied" {
				t.Errorf("%s: recorded %+v", name, w)
			}
		}
		f.landed(rep.Transaction.ID, "block", "block", "far")
	})
	t.Run("a local that the reader reads changed", func(t *testing.T) {
		// up is applied by now, so make the base branch plan it again.
		f.commit(map[string]string{"up.tf": strings.Replace(up, "%s", "u2", 1)})
		rep := f.apply(f.options("local"))
		if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" {
			t.Fatalf("%+v %+v", rep, rep.Findings)
		}
		if got, want := writes(rep), "local update diff, up update pending"; got != want {
			t.Errorf("writes %q, want %q", got, want)
		}
		if got := f.input("local"); got != "u2-s1" {
			t.Errorf("state: local=%s", got)
		}
		f.landed(rep.Transaction.ID, "local", "local")
	})
}

// replaced is a resource whose replacement fails as long as the file ready
// does not exist, and one that reads its ID.
func replaced(ready, trigger string) map[string]string {
	return map[string]string{
		"bad.tf": `resource "terraform_data" "bad" {
  triggers_replace = "` + trigger + `"
  provisioner "local-exec" {
    command = "test -e ` + ready + `"
  }
}
`,
		"dep.tf": `resource "terraform_data" "dep" { input = terraform_data.bad.id }`,
	}
}

func (f *applyFixture) partial(head string) report.Report {
	f.t.Helper()
	rep := f.apply(f.options(head))
	if rep.Result != report.NeedsAttention || rep.Transaction.Status != "PARTIAL" {
		f.t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got := f.recorded(rep.Transaction.ID); got["bad"].Outcome != "failed" || got["dep"].Outcome != "not_started" {
		f.t.Fatalf("recorded %+v", got)
	}
	return rep
}

// A retry finishes what the first attempt began. The failed resource is
// marked in the state, so the base branch plans its replacement, too, and
// with it a new value for what reads its ID.
func TestRetryKeepsWhatTheFirstAttemptWrote(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	touch := func() {
		t.Helper()
		if err := os.WriteFile(ready, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	start := func(t *testing.T) *applyFixture {
		t.Helper()
		touch()
		f := newAlikeFixture(t, replaced(ready, "t0"))
		f.branch("pr", map[string]string{"bad.tf": replaced(ready, "t1")["bad.tf"]})
		if err := os.Remove(ready); err != nil {
			t.Fatal(err)
		}
		return f
	}
	finished := func(t *testing.T, f *applyFixture, first, again report.Report, want string) {
		t.Helper()
		if again.Result != report.OK || again.Transaction.ID != first.Transaction.ID || again.Transaction.Status != "COMMITTED" {
			t.Fatalf("%+v %+v", again, again.Findings)
		}
		if got := writes(again); got != want {
			t.Errorf("writes %q, want %q", got, want)
		}
		if dep, id := f.input("dep"), f.attribute("bad", "id"); dep != id {
			t.Errorf("dep has the ID %s, and bad is %s now", dep, id)
		}
		if got := f.recorded(first.Transaction.ID); got["bad"].Outcome != "applied" || got["dep"].Outcome != "applied" {
			t.Errorf("recorded %+v", got)
		}
		f.landed(first.Transaction.ID, "pr", "bad", "dep")
	}

	t.Run("the same pull request again", func(t *testing.T) {
		f := start(t)
		first := f.partial("pr")
		touch()
		// A plan of the pull request shows what the retry will do, and has
		// its digest.
		planned := f.plan("pr", f.c)
		// The transaction that the retry continues still holds its footprint,
		// and is not in the way of its own plan.
		// Its only finding is the note that the change runs a provisioner.
		if planned.Result != report.OK || planned.ExitCode() != 0 || len(planned.Findings) != 1 ||
			planned.Findings[0].Code != "OPAQUE_EFFECT" || planned.Findings[0].Blocking || strings.Join(planned.Findings[0].Addresses, " ") != "terraform_data.bad" {
			t.Errorf("the plan of the retry is %s: %+v", planned.Result, planned.Findings)
		}
		again := f.apply(f.options("pr"))
		if planned.Transaction.PlanDigest != again.Transaction.PlanDigest || writes(planned) != writes(again) {
			t.Errorf("the plan has %q and %s, the retry %q and %s", writes(planned), planned.Transaction.PlanDigest, writes(again), again.Transaction.PlanDigest)
		}
		finished(t, f, first, again, "bad replace diff, dep update diff")
	})
	t.Run("named by its ID", func(t *testing.T) {
		f := start(t)
		first := f.partial("pr")
		touch()
		opt := f.options("pr")
		opt.PRRef, opt.TxID = "", first.Transaction.ID
		finished(t, f, first, f.apply(opt), "bad replace diff, dep update diff")
	})
	t.Run("the pull request went back to the base branch", func(t *testing.T) {
		// Nothing in the configuration says any more that the replacement is
		// this transaction's: only its record does.
		f := start(t)
		first := f.partial("pr")
		touch()
		f.run(f.repo, "git", "checkout", "-q", "pr")
		f.commit(map[string]string{"bad.tf": replaced(ready, "t0")["bad.tf"], "new.tf": `resource "terraform_data" "new" { input = "n" }`})
		f.run(f.repo, "git", "checkout", "-q", "main")
		finished(t, f, first, f.apply(f.options("pr")), "bad replace pending, dep update pending, new create diff")
	})
}

// unreadable is a coordinator whose record of writes cannot be read.
type unreadable struct{ coord.Coordinator }

func (unreadable) Writes(context.Context, string) ([]coord.Write, error) {
	return nil, errors.New("not reachable")
}

// Which transaction a plan continues, and what that one wrote before.
func TestEarlierWrites(t *testing.T) {
	tx := func(id, pr string, status registry.Status, claims ...footprint.Claim) registry.Tx {
		return registry.Tx{ID: id, Kind: "change", PRRef: pr, Status: status, Claims: claims}
	}
	reg := registry.Registry{Txs: []registry.Tx{
		tx("OLD", "o/r#1", registry.Landed),
		tx("P1", "o/r#1", registry.Partial, claim(footprint.Write, "addr:t.claimed"), claim(footprint.Read, "addr:t.read")),
		tx("P2", "o/r#2", registry.Partial, claim(footprint.Write, "addr:t.held"), claim(footprint.Write, "cfg:local.l"), claim(footprint.Read, "addr:t.read")),
		tx("P3", "", registry.Partial, claim(footprint.Write, "addr:t.x")),
		tx("RUNNING", "o/r#4", registry.Applying, claim(footprint.Write, "addr:t.y")),
	}}
	c := written{writes: map[string][]string{"P1": {"t.a", "t.b"}, "P3": {"t.c"}, "OLD": {"t.old"}, "RUNNING": {"t.y"}}}
	for _, tt := range []struct {
		name, pr, retry, want string
	}{
		{"a pull request without a transaction", "o/r#9", "", ""},
		{"no pull request and no transaction", "", "", ""},
		{"the partial transaction of the pull request, not the landed one", "o/r#1", "", "t.a t.b"},
		{"the transaction that is named", "", "P3", "t.c"},
		{"the one that is named, not the one of the pull request", "o/r#1", "P3", "t.c"},
		{"a transaction that is not partial", "", "OLD", ""},
		{"a transaction that is being applied", "o/r#4", "", ""},
		{"a transaction that nobody knows", "", "NOPE", ""},
		// Nothing was recorded: what it holds for writing is what it touched.
		{"a partial transaction without a record", "o/r#2", "", "t.held"},
	} {
		got, attempt, err := PlanOptions{PRRef: tt.pr, retry: tt.retry, Coordinator: c}.earlier(ctx, reg)
		if err != nil || strings.Join(got, " ") != tt.want {
			t.Errorf("%s: %q, %v; want %q", tt.name, got, err, tt.want)
		}
		// A retry names the attempt that it continues, by the epoch that the
		// registry has for it; a plan that continues nothing names none.
		continued, _ := reg.Find(attempt.id)
		if (attempt.id != "") != (tt.want != "") || attempt.id != "" && (continued.Status != registry.Partial || attempt.epoch != continued.Epoch) {
			t.Errorf("%s: continues %+v, in the registry %+v", tt.name, attempt, continued)
		}
	}
	// Without the record nobody can tell what the retry has to finish.
	if _, _, err := (PlanOptions{PRRef: "o/r#1", Coordinator: unreadable{}}).earlier(ctx, reg); err == nil || !strings.Contains(err.Error(), "P1") {
		t.Errorf("a record that cannot be read: %v", err)
	}
	if got, _, err := (PlanOptions{PRRef: "o/r#9", Coordinator: unreadable{}}).earlier(ctx, reg); err != nil || got != nil {
		t.Errorf("no transaction, so nothing to read: %q, %v", got, err)
	}
}
