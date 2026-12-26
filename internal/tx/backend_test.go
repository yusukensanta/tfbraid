package tx

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// localBackend is a file with a backend block that keeps the state at path.
func localBackend(path string) string {
	return "terraform {\n  backend \"local\" {\n    path = \"" + path + "\"\n  }\n}\n"
}

// otherState is where the state is by the backend of the branch "other". Git
// ignores it.
const otherState = "terraform.tfstate.other"

// newBackendFixture is the fixture of the applies with a backend block, which
// names the place where the state is without one. The branch "other" has
// another block and nothing else.
func newBackendFixture(t *testing.T, more map[string]string) *applyFixture {
	t.Helper()
	files := base("a0", "b0", "d0", "e0")
	files["out.tf"] = `output "both" { value = "${terraform_data.d.output}+${terraform_data.e.output}" }`
	files["backend.tf"] = localBackend("terraform.tfstate")
	maps.Copy(files, more)
	f := newFixture(t, ".", "", files)
	db := filepath.Join(t.TempDir(), "log.db")
	c, err := sqlite.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	f.branch("d", map[string]string{"d.tf": changeOfD})
	f.branch("other", map[string]string{"backend.tf": localBackend(otherState)})
	// Recover finds a creation again, by its ID; the built-in resource is
	// no real object, so an update that never got to the state is left to do.
	f.branch("creates", map[string]string{"new.tf": `resource "terraform_data" "ok" { input = "ok1" }`})
	return &applyFixture{f, c, db}
}

// at checks out a commit and initializes the work tree there, as a job does.
func (f *applyFixture) at(ref string) {
	f.t.Helper()
	f.run(f.repo, "git", "checkout", "-q", ref)
	f.reinit()
}

// reinit initializes the work tree with the backend that it has now, without
// moving a state. The state of the base is at the default place, where an
// init that finds it asks whether to copy it: it is put aside for the while.
func (f *applyFixture) reinit() {
	f.t.Helper()
	at := filepath.Join(f.root, "terraform.tfstate")
	aside := os.Rename(at, at+".aside")
	f.run(f.root, f.bin, "init", "-reconfigure")
	if aside == nil {
		if err := os.Rename(at+".aside", at); err != nil {
			f.t.Fatal(err)
		}
	}
}

// noOther checks that nothing was written through the backend of "other".
func (f *applyFixture) noOther() {
	f.t.Helper()
	if _, err := os.Stat(filepath.Join(f.root, otherState)); !os.IsNotExist(err) {
		f.t.Errorf("the state of another backend was written (%v)", err)
	}
}

// refusedWorkTree checks that err says that the work tree is on another
// backend and what to do, with nothing of either configuration in it.
func refusedWorkTree(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("the command went on in a work tree with another backend")
	}
	for _, want := range []string{"the work tree in which tfbraid runs has another backend configuration", "run init there again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not say %q: %v", want, err)
		}
	}
	for _, name := range []string{"terraform.tfstate", "backend.tf"} {
		if strings.Contains(err.Error(), name) {
			t.Errorf("the error has %q of a configuration: %v", name, err)
		}
	}
}

// A change of the backend configuration is refused by plan and apply, in the
// work tree of the base branch as in one that is a checkout of the change
// and was initialized there, whose backend tfbraid would read and write.
func TestChangeOfTheBackendIsRefused(t *testing.T) {
	f := newBackendFixture(t, nil)
	for name, tt := range map[string]struct {
		files map[string]string
		key   string
	}{
		"another path":          {map[string]string{"backend.tf": localBackend(otherState)}, "backend.tf"},
		"removed":               {map[string]string{"backend.tf": ""}, "backend.tf"},
		"another path, in JSON": {map[string]string{"backend.tf": "", "x.tf.json": `{"terraform": {"backend": {"local": {"path": "` + otherState + `"}}}}`}, "x.tf.json"},
	} {
		f.in(t, name, func(t *testing.T) {
			branch := strings.NewReplacer(" ", "-", ",", "").Replace(name)
			tt.files["d.tf"] = changeOfD
			f.branch(branch, tt.files)
			f.refused(branch, tt.key)
			f.at(branch)
			f.refused(branch, tt.key)
			f.noOther()
			f.at("main")
		})
	}
	var log strings.Builder
	if _, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "another-path", Engine: f.bin, Log: &log}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "a backend block at line 2: the change has it") || strings.Contains(log.String(), otherState) {
		t.Errorf("the log has not the block, or has a value of it:\n%s", log.String())
	}
}

// A base without a backend block has the default place, and a change that
// adds a block is refused as well.
func TestBackendThatTheChangeAddsIsRefused(t *testing.T) {
	f := newApplyFixture(t)
	for name, src := range map[string]string{
		"backend.tf":      localBackend(otherState),
		"backend.tf.json": `{"terraform": {"backend": {"local": {"path": "` + otherState + `"}}}}`,
	} {
		f.in(t, name, func(t *testing.T) {
			f.branch("adds-"+name, map[string]string{name: src, "d.tf": changeOfD})
			f.refused("adds-"+name, name)
			f.noOther()
		})
	}
}

// The block may move and be written in another way, also in JSON syntax: a
// change that does so is applied, in a work tree of either side.
func TestBackendThatStaysIsApplied(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"moved and reformatted": {"backend.tf": "", "z.tf": "# where the state is\nterraform {\n  required_version = \">= 1.6\"\n  backend \"local\" { path=\"terraform.tfstate\" }\n}\n"},
		"in JSON":               {"backend.tf": "", "z.tf.json": `{"terraform": {"backend": {"local": {"path": "terraform.tfstate"}}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newBackendFixture(t, nil)
			files["d.tf"] = changeOfD
			f.branch("stays", files)
			if rep := f.plan("stays", f.c); rep.Result != report.OK {
				t.Fatalf("plan: %+v", rep)
			}
			f.at("stays")
			rep := f.apply(f.options("stays"))
			if rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.Status != "COMMITTED" {
				t.Fatalf("apply: %+v", rep)
			}
			if got := f.state(); !strings.Contains(got, "d=d1") {
				t.Errorf("state: %s", got)
			}
		})
	}
}

// OpenTofu takes the arguments of a backend from variables too: a change of
// the definition changes the state with the block as it was.
func TestBackendFromAVariable(t *testing.T) {
	f := newFixtureOfTofu(t, map[string]string{
		"backend.tf": "variable \"place\" { default = \"terraform.tfstate\" }\nlocals { place = var.place }\nterraform {\n  backend \"local\" { path = local.place }\n}\n",
	})
	if rep := f.plan("d", f.c); rep.Result != report.OK {
		t.Errorf("a change beside it: %+v", rep)
	}
	f.branch("given", map[string]string{"x.auto.tfvars": `place = "` + otherState + `"`})
	f.refused("given", "x.auto.tfvars") // where the value stands
	f.at("given")
	f.refused("given", "x.auto.tfvars") // where the value stands
	f.noOther()
}

func newFixtureOfTofu(t *testing.T, more map[string]string) *applyFixture {
	t.Helper()
	probe := &fixture{t: t, bin: engineBinary(t)}
	if !strings.Contains(probe.run(t.TempDir(), probe.bin, "version"), "OpenTofu v1.13") {
		t.Skip("needs an OpenTofu that takes variables in a backend block")
	}
	return newBackendFixture(t, more)
}

// The work tree must have the backend of the base commit: every command that
// reads or writes the shared state through it ends before it does either.
func TestWorkTreeOnAnotherBackend(t *testing.T) {
	f := newBackendFixture(t, nil)
	f.branch("e", map[string]string{"e.tf": `resource "terraform_data" "e" { input = "e1" }`})
	landed := f.appliedAndLanded("d")
	applied := f.apply(f.options("e")).Transaction.ID
	state := f.state()

	f.at("other")
	f.in(t, "plan and apply", func(t *testing.T) {
		_, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "e", Engine: f.bin, Coordinator: f.c})
		refusedWorkTree(t, err)
		opt := f.options("e")
		var log strings.Builder
		opt.Log = &log
		_, err = Apply(ctx, opt)
		refusedWorkTree(t, err)
		if !strings.Contains(log.String(), `a backend block in "backend.tf", line 2: the work tree has it`) || strings.Contains(log.String(), otherState) {
			t.Errorf("the log has not the block, or has a value of it:\n%s", log.String())
		}
	})
	f.in(t, "reconcile", func(t *testing.T) {
		for _, dry := range []bool{true, false} {
			_, err := Reconcile(ctx, ReconcileOptions{Dir: f.root, Base: "main", Engine: f.bin, Coordinator: f.c, DryRun: dry})
			refusedWorkTree(t, err)
		}
		if v := f.verifications(); len(v) != 0 {
			t.Errorf("recorded: %+v", v)
		}
	})
	f.in(t, "rollback", func(t *testing.T) {
		_, err := Rollback(ctx, f.rollbackOptions(landed))
		refusedWorkTree(t, err)
	})
	// The files that are checked out are not those of the commit that a landing
	// with -base records, so it leaves the outputs alone.
	f.at("main")
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "e")
	f.at("other")
	f.in(t, "land", func(t *testing.T) {
		rep, err := Land(ctx, LandOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: applied, Base: "main"})
		if err != nil || len(rep.Findings) != 1 || rep.Findings[0].Code != "NOT_SETTLED" || f.status(applied) != registry.Landed {
			t.Errorf("%v; %+v; the transaction is %s", err, rep.Findings, f.status(applied))
		}
	})
	f.noOther()
	if got := f.state(); got != state {
		t.Errorf("the state changed from %s to %s", state, got)
	}
	f.at("main")
	if rep := f.rollback(f.rollbackOptions(landed)); rep.Result != report.OK || !strings.Contains(f.state(), "d=d0") {
		t.Errorf("rollback in the base branch: %+v; state %s", rep, f.state())
	}
}

// A landing without -base compares the work tree with what is checked out:
// a block that is changed there and not committed is another backend.
func TestLandWithAnUncommittedBackend(t *testing.T) {
	f := newBackendFixture(t, nil)
	id := f.apply(f.options("d")).Transaction.ID
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	f.write(map[string]string{"backend.tf": localBackend(otherState)})
	f.reinit()
	_, err := Land(ctx, LandOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id})
	refusedWorkTree(t, err)
	if !strings.Contains(err.Error(), "-skip-outputs") || f.status(id) != registry.Committed {
		t.Errorf("%v; the transaction is %s", err, f.status(id))
	}
	f.noOther()
	f.run(f.repo, "git", "checkout", "-q", "--", "backend.tf")
	f.reinit()
	f.land(LandOptions{TxID: id})
	if got := f.state(); !strings.Contains(got, "both=d1+e0") {
		t.Errorf("state: %s", got)
	}
}

// A job can write the backend itself, in a file that git does not track. As
// an input it belongs to both sides of a plan, and a landing takes it from
// what the transaction recorded.
func TestBackendInAnInput(t *testing.T) {
	f := newBackendFixture(t, map[string]string{"backend.tf": ""})
	f.write(map[string]string{"job.tf": localBackend("terraform.tfstate")})
	f.reinit()
	_, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "d", Engine: f.bin})
	refusedWorkTree(t, err)
	opt := f.options("d")
	opt.Inputs = []string{"job.tf"}
	rep := f.apply(opt)
	if rep.Result != report.OK || rep.Transaction == nil {
		t.Fatalf("apply: %+v", rep)
	}
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	f.land(LandOptions{TxID: rep.Transaction.ID})
	if got := f.state(); !strings.Contains(got, "both=d1+e0") {
		t.Errorf("state: %s", got)
	}
}

// Recover works on the state that the transaction was applied to. In a work
// tree on another one it does nothing.
func TestRecoverOnAnotherBackend(t *testing.T) {
	f := newBackendFixture(t, nil)
	id := f.dies(f.options("creates"))
	untouched := func(t *testing.T, err error) {
		t.Helper()
		refusedWorkTree(t, err)
		if !strings.Contains(err.Error(), "recover has done nothing") || !strings.Contains(err.Error(), "recover -release "+id) {
			t.Errorf("the error does not say that nothing was done, and the way out: %v", err)
		}
		if tx := f.txOf(id); tx.Status != registry.Quarantined || tx.Epoch != 1 {
			t.Errorf("the transaction is %s at epoch %d", tx.Status, tx.Epoch)
		}
	}
	f.at("other")
	f.in(t, "no state there", func(t *testing.T) {
		_, err := f.recover(id, 10*time.Minute)
		untouched(t, err)
		f.noOther()
	})
	f.in(t, "the state of something else", func(t *testing.T) {
		f.run(f.root, f.bin, "apply", "-auto-approve")
		before, _ := os.ReadFile(filepath.Join(f.root, otherState))
		_, err := f.recover(id, 10*time.Minute)
		untouched(t, err)
		if after, _ := os.ReadFile(filepath.Join(f.root, otherState)); string(after) != string(before) {
			t.Error("the other state was written")
		}
	})
	f.in(t, "a block that is not committed", func(t *testing.T) {
		f.at("main")
		defer f.run(f.repo, "git", "checkout", "-q", "-f", "main")
		f.write(map[string]string{"backend.tf": localBackend("terraform.tfstate.third")})
		f.run(f.root, f.bin, "init", "-migrate-state", "-force-copy")
		_, err := f.recover(id, 10*time.Minute)
		untouched(t, err)
	})
	f.in(t, "back on the base branch", func(t *testing.T) {
		f.at("main")
		if rep, err := f.recover(id, 10*time.Minute); err != nil || rep.Transaction.Status != "PARTIAL" || f.attribute("ok", "id") != createdID(t, f.c, id, "terraform_data.ok") {
			t.Errorf("%+v, %v", rep, err)
		}
	})
}

// recoverOn is recover with a commit of the base branch named.
func (f *applyFixture) recoverOn(base, id string) (report.Report, error) {
	return Recover(ctx, RecoverOptions{
		Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Base: base, Now: func() time.Time { return time.Now().Add(10 * time.Minute) },
	})
}

// The state was moved to another backend while a transaction waited for
// recover: its commits have the old block, and the state is in the new
// place. It is recovered there, and lands there, once a person has named the
// base branch. A copy of the state that no base branch has is not taken.
func TestRecoverAfterTheStateMoved(t *testing.T) {
	f := newBackendFixture(t, nil)
	id := f.dies(f.options("creates"))
	f.retarget(id, f.sha("creates")) // its lease has run out
	still := func(what string, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "recover has done nothing") {
			t.Errorf("%s: %v; want %q", what, err, want)
		}
		if tx := f.txOf(id); tx.Status != registry.Quarantined || tx.Epoch != 1 {
			t.Errorf("%s: the transaction is %s at epoch %d", what, tx.Status, tx.Epoch)
		}
	}
	const another = "has another backend configuration"
	old := f.raw()
	// A checkout that is not merged, whose block points at a copy.
	f.run(f.repo, "git", "checkout", "-q", "other")
	f.run(f.root, f.bin, "init", "-migrate-state", "-force-copy")
	_, err := f.recover(id, 10*time.Minute)
	still("a copy", err, another)
	if !strings.Contains(err.Error(), "-base") {
		t.Errorf("the error does not say how to go on: %v", err)
	}
	_, err = f.recoverOn("main", id)
	still("a copy, with the base named", err, another)
	// The base branch itself moves.
	f.run(f.repo, "git", "checkout", "-q", "main")
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "other")
	_, err = f.recover(id, 10*time.Minute)
	still("no base named", err, another)
	moved := filepath.Join(f.root, otherState)
	data, err := os.ReadFile(moved)
	if err != nil {
		t.Fatal(err)
	}
	write := func(from, to string) {
		t.Helper()
		if from != "" && !strings.Contains(string(data), from) {
			t.Fatalf("the state has no %s", from)
		}
		if err := os.WriteFile(moved, []byte(strings.Replace(string(data), from, to, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lineage := f.txOf(id).Lineage
	write(lineage, "another")
	_, err = f.recoverOn("main", id)
	still("another lineage", err, "another lineage")
	serial := regexp.MustCompile(`"serial": ?\d+`).FindString(string(data))
	if serial == "" {
		t.Fatal("the state has no serial")
	}
	write(serial, `"serial": 0`)
	_, err = f.recoverOn("main", id)
	still("an older state", err, "not known to be the one")
	write("", "")
	f.lineage(id, "")
	_, err = f.recoverOn("main", id)
	still("a transaction without a lineage", err, "not known to be the one")
	f.lineage(id, lineage)
	// A checkout from before the move, with the state that was left there.
	f.at("main~1")
	_, err = f.recoverOn("main", id)
	still("an old checkout", err, another)
	f.run(f.repo, "git", "checkout", "-q", "main")
	f.reinit()

	rep, err := f.recoverOn("main", id)
	if err != nil || rep.Transaction == nil || rep.Transaction.Status != "PARTIAL" {
		t.Fatalf("%+v, %v", rep, err)
	}
	if now, err := os.ReadFile(moved); err != nil || !strings.Contains(string(now), createdID(t, f.c, id, "terraform_data.ok")) {
		t.Errorf("the state in the new place has not the new object (%v)", err)
	}
	if f.raw() != old {
		t.Error("the state in the old place changed")
	}
	// Its change was never merged, and its apply never finished.
	f.land(LandOptions{TxID: id, Unfinished: true, Unmerged: true})
	if f.status(id) != registry.Landed {
		t.Errorf("the transaction is %s", f.status(id))
	}
}

// lineage makes the log say that a transaction recorded another lineage.
func (f *applyFixture) lineage(id, lineage string) {
	f.t.Helper()
	if _, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
		reg.Txs = slices.Clone(reg.Txs)
		for i := range reg.Txs {
			if reg.Txs[i].ID == id {
				reg.Txs[i].Lineage = lineage
			}
		}
		return reg, nil
	}); err != nil {
		f.t.Fatal(err)
	}
}

// A transaction of a version that did not check, whose change has another
// backend: it is recovered in a checkout of that change, whose state it was
// applied to, and released anywhere.
func TestRecoverAChangeOfTheBackend(t *testing.T) {
	f := newBackendFixture(t, nil)
	id := f.dies(f.options("creates"))
	f.onBranchFrom("old", "creates", func(dir string) {
		if err := os.WriteFile(filepath.Join(dir, "backend.tf"), []byte(localBackend(otherState)), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	f.retarget(id, f.sha("old"))
	// Not in the state of the base, though that has the same lineage.
	before := f.raw()
	if _, err := f.recoverOn("main", id); err == nil || !strings.Contains(err.Error(), "brought a backend of its own") ||
		f.raw() != before || f.txOf(id).Epoch != 1 {
		t.Errorf("recover on the backend of the base: %v", err)
	}
	// The state of the change, as it was: a copy of the one of the base.
	f.run(f.repo, "git", "checkout", "-q", "old")
	f.run(f.root, f.bin, "init", "-migrate-state", "-force-copy")
	if rep, err := f.recover(id, 10*time.Minute); err != nil || rep.Transaction.Status != "PARTIAL" {
		t.Fatalf("%+v, %v", rep, err)
	}
	f.at("main")
	if _, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Release: true}); err != nil || f.status(id) != registry.Landed {
		t.Errorf("recover -release: %v; the transaction is %s", err, f.status(id))
	}
}

// The rollback of such a transaction would write the state of the base branch
// for what is in another one.
func TestRollbackOfAChangeOfTheBackendIsRefused(t *testing.T) {
	f := newBackendFixture(t, nil)
	id := f.apply(f.options("d")).Transaction.ID
	f.onBranchFrom("old", "d", func(dir string) {
		if err := os.WriteFile(filepath.Join(dir, "backend.tf"), []byte(localBackend(otherState)), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	f.retarget(id, f.sha("old"))
	before := f.raw()
	rep := f.rollback(f.rollbackOptions(id))
	if fd := finding(rep, "UNSUPPORTED"); rep.Result != report.Unsupported || len(fd.Keys) != 1 || fd.Keys[0].Key != "cfg:file:backend.tf" {
		t.Errorf("%+v", rep)
	}
	if f.raw() != before || len(f.txs()) != 1 {
		t.Error("the refused rollback wrote something")
	}
}

// A change that adds the root module has no base to compare with. The work
// tree must have the backend of the change then.
func TestBackendOfANewRootModule(t *testing.T) {
	f := newBackendFixture(t, nil)
	f.branch("new", map[string]string{"env/main.tf": changeOfD, "env/backend.tf": localBackend("terraform.tfstate")})
	f.run(f.repo, "git", "checkout", "-q", "new")
	f.root = filepath.Join(f.repo, "env")
	f.run(f.root, f.bin, "init")
	if rep := f.plan("new", f.c); rep.Result != report.OK || writes(rep) != "d create diff" {
		t.Errorf("%+v", rep)
	}
	f.write(map[string]string{"env/backend.tf": localBackend(otherState)})
	f.reinit()
	_, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "new", Engine: f.bin})
	refusedWorkTree(t, err)
}

// A block that cannot be read is a refusal that names the file, and no
// error of the engine.
func TestBackendThatCannotBeReadIsRefused(t *testing.T) {
	f := newBackendFixture(t, nil)
	f.branch("unreadable", map[string]string{"backend.tf": "terraform {\n  backend {}\n}\n", "d.tf": changeOfD})
	f.refused("unreadable", "backend.tf")
}

// A job can complete a tracked file before init. No input helps there, so
// the error names what does, and a landing, which takes no input, names none.
func TestHintsOfAnotherBackend(t *testing.T) {
	f := newBackendFixture(t, nil)
	id := f.apply(f.options("d")).Transaction.ID
	f.write(map[string]string{"backend.tf": localBackend(otherState)})
	_, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "d", Engine: f.bin})
	refusedWorkTree(t, err)
	if !strings.Contains(err.Error(), "-backend-config") || !strings.Contains(err.Error(), "(-input") {
		t.Errorf("plan: %v", err)
	}
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	_, err = Land(ctx, LandOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id})
	refusedWorkTree(t, err)
	if !strings.Contains(err.Error(), "-backend-config") || strings.Contains(err.Error(), "-input") {
		t.Errorf("land: %v", err)
	}
}

// An input that the transaction recorded and that is gone when it lands is
// left out: a landing plans with what is in the work tree.
func TestLandWithoutARecordedInput(t *testing.T) {
	f := newBackendFixture(t, nil)
	f.write(map[string]string{"x.auto.tfvars": "# nothing\n"})
	opt := f.options("d")
	opt.Inputs = []string{"x.auto.tfvars"}
	id := f.apply(opt).Transaction.ID
	f.write(map[string]string{"x.auto.tfvars": ""})
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	f.land(LandOptions{TxID: id})
}

// The backend block can be behind a link into a submodule. A job that lands
// reads it there, and one that has not checked out a submodule that the
// backend has nothing to do with lands as well.
func TestLandWithSubmodules(t *testing.T) {
	sub := &fixture{t: t, repo: t.TempDir(), bin: engineBinary(t)}
	sub.run(sub.repo, "git", "init", "-q", "-b", "main")
	sub.commit(map[string]string{"backend.tf": localBackend("terraform.tfstate")})
	f := newBackendFixture(t, nil)
	f.run(f.repo, "git", "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", sub.repo, "shared")
	f.write(map[string]string{"backend.tf": ""})
	if err := os.Symlink("shared/backend.tf", filepath.Join(f.root, "backend.tf")); err != nil {
		t.Fatal(err)
	}
	f.commit(nil)
	f.branch("one", map[string]string{"d.tf": changeOfD})
	id := f.apply(f.options("one")).Transaction.ID
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "one")
	f.land(LandOptions{TxID: id})
	if got := f.state(); !strings.Contains(got, "both=d1+e0") {
		t.Errorf("state: %s", got)
	}

	// The block in the repository again, and the submodule not checked out.
	if err := os.Remove(filepath.Join(f.root, "backend.tf")); err != nil {
		t.Fatal(err)
	}
	f.commit(map[string]string{"backend.tf": localBackend("terraform.tfstate")})
	f.branch("two", map[string]string{"e.tf": `resource "terraform_data" "e" { input = "e1" }`})
	id = f.apply(f.options("two")).Transaction.ID
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "two")
	f.run(f.repo, "git", "submodule", "--quiet", "deinit", "-f", "shared")
	f.land(LandOptions{TxID: id})
	if got := f.state(); !strings.Contains(got, "both=d1+e1") {
		t.Errorf("state: %s", got)
	}
}

// The inputs of the work tree are put beside a commit to read its backend,
// and never through a link of that commit.
func TestBackendAtWritesThroughNoLink(t *testing.T) {
	repo, outside, dir := t.TempDir(), t.TempDir(), t.TempDir()
	f := &fixture{t: t, repo: repo}
	f.run(repo, "git", "init", "-q", "-b", "main")
	if err := os.Symlink(outside, filepath.Join(repo, "root")); err != nil {
		t.Fatal(err)
	}
	f.commit(nil)
	if err := os.WriteFile(filepath.Join(dir, "in"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := workTree{repo: repo, rootDir: "root", logf: t.Logf}
	if _, err := w.backendAt(ctx, "main", dir, []string{"in"}, t.TempDir()); !errors.As(err, new(unsupported)) {
		t.Errorf("err = %v", err)
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Errorf("written where the link leads: %v", left)
	}
}

func TestWarnOfInitArguments(t *testing.T) {
	var out strings.Builder
	opt := PlanOptions{Log: &out}
	warnOfInitArguments([]string{"main.tf", "prod/x.tfbackend", "config/prod.backend.hcl", "backend.conf", "backend.tf", "docs/backend.md", "x.hcl"}, opt.logf)
	for name, want := range map[string]bool{"x.tfbackend": true, "prod.backend.hcl": true, "backend.conf": true, "backend.tf\"": false, "backend.md": false, "\"x.hcl": false} {
		if strings.Contains(out.String(), name) != want {
			t.Errorf("%s: want a warning %t\n%s", name, want, out.String())
		}
	}
}
