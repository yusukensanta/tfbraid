package tx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

func TestCheckLineage(t *testing.T) {
	reg := registry.Registry{Txs: []registry.Tx{
		{ID: "FIRST"}, {ID: "OLD", Lineage: "x", Status: registry.Landed}, {ID: "NEW", Lineage: "y"},
	}}
	for lineage, want := range map[string]string{"x": "NEW", "y": "OLD", "z": "OLD", "": "OLD"} {
		if err := checkLineage(reg, lineage); err == nil || !strings.Contains(err.Error(), "transaction "+want+" ") {
			t.Errorf("%q: %v, want transaction %s named", lineage, err, want)
		}
	}
	for _, reg := range []registry.Registry{{}, {Txs: reg.Txs[:1]}} {
		for _, lineage := range []string{"x", ""} {
			if err := checkLineage(reg, lineage); err != nil {
				t.Errorf("%+v with %q: %v", reg, lineage, err)
			}
		}
	}
	if err := checkLineage(registry.Registry{Txs: reg.Txs[:2]}, "x"); err != nil {
		t.Error(err)
	}
}

// newRootsFixture is a repository with two root modules, each with a state of
// its own, and a third directory for the tests. The coordinator is that of
// env/prod, whose transaction has landed.
func newRootsFixture(t *testing.T) *applyFixture {
	t.Helper()
	files := map[string]string{"modules/m/x.tf": "# nothing"}
	for _, root := range []string{"env/prod/", "env/stage/"} {
		files[root+"d.tf"] = `resource "terraform_data" "d" { input = "d0" }`
		files[root+"backend.tf"] = localBackend("terraform.tfstate")
	}
	f := &applyFixture{fixture: newFixture(t, "env/prod", "", files), c: logOf(t)}
	stage := filepath.Join(f.repo, "env", "stage")
	f.run(stage, f.bin, "init")
	f.run(stage, f.bin, "apply", "-auto-approve")
	f.branch("first", map[string]string{"env/prod/d.tf": changeOfD})
	f.appliedAndLanded("first")
	return f
}

// commandsIn runs every command that would write the state of a directory,
// and returns what each says.
func (f *applyFixture) commandsIn(dir, head string) map[string]error {
	f.t.Helper()
	landed := f.txs()[0].ID
	out := map[string]error{}
	_, out["plan"] = Plan(ctx, PlanOptions{Dir: dir, Base: "main", Head: head, Engine: f.bin, Coordinator: f.c})
	opt := f.options(head)
	opt.Dir = dir
	_, out["apply"] = Apply(ctx, opt)
	rec := ReconcileOptions{Dir: dir, Base: head, Engine: f.bin, Coordinator: f.c}
	_, out["reconcile"] = Reconcile(ctx, rec)
	rec.DryRun = true
	_, out["reconcile -dry-run"] = Reconcile(ctx, rec)
	back := f.rollbackOptions(landed)
	back.Dir, back.Base = dir, head
	// The configuration of another root module can also be one from which the
	// change cannot be taken out: refused before a state is read.
	rep, err := Rollback(ctx, back)
	if err != nil && strings.Contains(err.Error(), "the commits of transaction") || err == nil && rep.Result == report.Blocked && rep.Findings[0].Code == "MERGE_CONFLICT" {
		return out
	}
	out["rollback"] = err
	return out
}

// refusedAll checks that every command ended with an error that says want,
// and that none of them reserved anything or wrote one of the states.
func (f *applyFixture) refusedAll(dir, head, want string, states ...string) {
	f.t.Helper()
	read := func() (out string) {
		for _, name := range append(states, filepath.Join(f.repo, "env/prod/terraform.tfstate")) {
			data, _ := os.ReadFile(name)
			out += string(data) + "|"
		}
		return out
	}
	before, txs := read(), len(f.txs())
	for command, err := range f.commandsIn(dir, head) {
		if err == nil || !strings.Contains(err.Error(), want) {
			f.t.Errorf("%s: %v; want %q", command, err, want)
		}
	}
	if read() != before {
		f.t.Error("a state was written")
	}
	if now := len(f.txs()); now != txs {
		f.t.Errorf("%d transactions, were %d", now, txs)
	}
}

const (
	byLink    = "through a symbolic link in the work tree of a repository"
	byLineage = "is not the one that the coordinator is for"
)

// A job names env/prod, and the commit that is checked out has made another
// root module of it. By the name of the directory that is refused, and
// without the name, in the directory that it leads to, by the lineage of the
// state.
func TestAnotherRootModuleBehindTheName(t *testing.T) {
	t.Run("a new directory", func(t *testing.T) {
		f := newRootsFixture(t)
		named := f.root
		f.run(f.repo, "git", "checkout", "-q", "-b", "pr")
		f.run(f.repo, "git", "rm", "-q", "-r", "env/prod")
		// What git does not track, the state among it, is put out of the way.
		if err := os.Rename(named, named+".aside"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("new", named); err != nil {
			t.Fatal(err)
		}
		f.commit(map[string]string{"env/new/d.tf": changeOfD, "env/new/backend.tf": localBackend("terraform.tfstate")})
		real := filepath.Join(f.repo, "env", "new")
		f.run(real, f.bin, "init")
		state := filepath.Join(real, "terraform.tfstate")
		f.refusedAll(named, "pr", byLink, state)
		f.refusedAll(real, "pr", byLineage, state) // no state yet
		f.run(real, f.bin, "apply", "-auto-approve")
		f.refusedAll(real, "pr", byLineage, state)
	})
	t.Run("another root module", func(t *testing.T) {
		f := newRootsFixture(t)
		named := f.root
		f.run(f.repo, "git", "checkout", "-q", "-b", "pr")
		f.run(f.repo, "git", "rm", "-q", "-r", "env/prod")
		if err := os.Rename(named, named+".aside"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("stage", named); err != nil {
			t.Fatal(err)
		}
		f.commit(map[string]string{"env/stage/d.tf": changeOfD})
		real := filepath.Join(f.repo, "env", "stage")
		state := filepath.Join(real, "terraform.tfstate")
		f.refusedAll(named, "pr", byLink, state)
		f.refusedAll(real, "pr", byLineage, state)
	})
	t.Run("another repository", func(t *testing.T) {
		f := newRootsFixture(t)
		other := newFixture(t, ".", "", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d0" }`})
		other.branch("pr", map[string]string{"d.tf": changeOfD})
		f.run(f.repo, "git", "checkout", "-q", "-b", "pr")
		f.run(f.repo, "git", "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", other.repo, "env/sub")
		f.commit(nil)
		sub := filepath.Join(f.repo, "env", "sub")
		f.run(sub, "git", "branch", "pr", "origin/pr")
		f.run(sub, f.bin, "init")
		f.refusedAll(sub, "pr", "in a submodule of another repository", filepath.Join(sub, "terraform.tfstate"))
		// As a repository of its own nothing shows but the state, once no
		// landing has a commit that this repository lacks.
		if _, err := ForgetBase(ctx, ForgetBaseOptions{Coordinator: f.c}); err != nil {
			t.Fatal(err)
		}
		f.refusedAll(other.root, "pr", byLineage, filepath.Join(other.root, "terraform.tfstate"))
	})
}

// A landing settles outputs in the state that its transaction was planned
// on, and in no other. Without outputs it lands anywhere.
func TestLandOnAnotherState(t *testing.T) {
	f := newApplyFixture(t)
	id := f.apply(f.options("d")).Transaction.ID
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	path := filepath.Join(f.root, "terraform.tfstate")
	if err := os.WriteFile(path, []byte(strings.Replace(f.raw(), f.txOf(id).Lineage, "another", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	before := f.raw()
	opt := LandOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id}
	if _, err := Land(ctx, opt); err == nil || !strings.Contains(err.Error(), byLineage) || f.raw() != before || f.status(id) != registry.Committed {
		t.Errorf("land: %v; the transaction is %s", err, f.status(id))
	}
	opt.SkipOutputs = true
	if _, err := Land(ctx, opt); err != nil || f.status(id) != registry.Landed {
		t.Errorf("land -skip-outputs: %v; the transaction is %s", err, f.status(id))
	}
}

// A state that was created anew on purpose gets a coordinator of its own.
// Until then nothing is applied to it.
func TestStateCreatedAnew(t *testing.T) {
	f := newApplyFixture(t)
	f.appliedAndLanded("d")
	if err := os.Remove(filepath.Join(f.root, "terraform.tfstate")); err != nil {
		t.Fatal(err)
	}
	f.run(f.root, f.bin, "apply", "-auto-approve")
	if _, err := Apply(ctx, f.options("e")); err == nil || !strings.Contains(err.Error(), byLineage) {
		t.Errorf("apply: %v", err)
	}
	f.c = logOf(t)
	if rep := f.apply(f.options("e")); rep.Transaction == nil || rep.Transaction.Status != "COMMITTED" {
		t.Errorf("with a new coordinator: %+v", rep)
	}
}

// onLine is a log that does something once when a line has the text.
type onLine struct {
	text string
	do   func()
}

func (l *onLine) Write(p []byte) (int, error) {
	if l.do != nil && strings.Contains(string(p), l.text) {
		do := l.do
		l.do = nil
		do()
	}
	return len(p), nil
}

// A transaction of another state can register while a plan is made. The
// reservation sees it, and nothing is reserved.
func TestReservingAsksForTheLineageAgain(t *testing.T) {
	run := func(t *testing.T, prepare func(f *applyFixture) (id string), text string, command func(f *applyFixture, id string, log *onLine) error) {
		f := newApplyFixture(t)
		id := prepare(f)
		n := len(f.txs())
		log := &onLine{text: text, do: func() {
			_, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
				reg, _, err := registry.Reserve(reg, registry.Tx{ID: "OTHER", Kind: "change", Lineage: "another", Actor: reconcileActor,
					Claims: []footprint.Claim{{Key: footprint.Addr("terraform_data.z"), Mode: footprint.Write}}, SnapshotSeq: reg.Seq}, false, time.Now(), registry.DefaultOptions())
				return reg, err
			})
			if err != nil {
				t.Error(err)
			}
		}}
		before := f.raw()
		if err := command(f, id, log); err == nil || !strings.Contains(err.Error(), byLineage) || !strings.Contains(err.Error(), "OTHER") {
			t.Errorf("err = %v", err)
		}
		if len(f.txs()) != n+1 || f.raw() != before {
			t.Errorf("%d transactions, were %d; the state changed: %t", len(f.txs()), n, f.raw() != before)
		}
	}
	none := func(*applyFixture) string { return "" }
	t.Run("apply", func(t *testing.T) {
		run(t, none, "planning head", func(f *applyFixture, _ string, log *onLine) error {
			opt := f.options("d")
			opt.Log = log
			_, err := Apply(ctx, opt)
			return err
		})
	})
	t.Run("rollback", func(t *testing.T) {
		run(t, func(f *applyFixture) string { return f.appliedAndLanded("d") }, "planning head", func(f *applyFixture, id string, log *onLine) error {
			opt := f.rollbackOptions(id)
			opt.Log = log
			_, err := Rollback(ctx, opt)
			return err
		})
	})
	t.Run("reconcile", func(t *testing.T) {
		run(t, none, "planning the base branch with refresh", func(f *applyFixture, _ string, log *onLine) error {
			_, err := Reconcile(ctx, ReconcileOptions{Dir: f.root, Base: "main", Engine: f.bin, Coordinator: f.c, Log: log,
				fake: &fakeReality{drifted: []string{"terraform_data.d"}}})
			return err
		})
	})
}
