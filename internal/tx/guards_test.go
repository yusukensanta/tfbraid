package tx

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// unusable commits two changes that no private workspace can be made of: one
// with an override file that names a backend at outside, and one with a link
// under the name of the state that points there. Each has the change of d
// besides.
func (f *applyFixture) unusable(outside string) (branches map[string]string) {
	f.t.Helper()
	write := func(dir, name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	f.onBranch("with-override", func(dir string) {
		write(dir, "zz_override.tf", fmt.Sprintf("terraform {\n  backend \"local\" {\n    path = %q\n  }\n}\n", filepath.Join(outside, "real.tfstate")))
		write(dir, "d.tf", changeOfD)
	})
	f.onBranch("with-link", func(dir string) {
		if err := os.Symlink(filepath.Join(outside, "leak"), filepath.Join(dir, "terraform.tfstate")); err != nil {
			f.t.Fatal(err)
		}
		write(dir, "d.tf", changeOfD)
	})
	return map[string]string{"with-override": "zz_override.tf", "with-link": "terraform.tfstate"}
}

// The checks of a checkout hold on the side of the base as on the side of
// the head: the base is planned in a private workspace of its own, with the
// same state in it.
func TestOverrideFileOfTheBaseIsRefused(t *testing.T) {
	f := newApplyFixture(t)
	outside := t.TempDir()
	for branch, file := range f.unusable(outside) {
		// A change on top of it that takes the file out again.
		f.onBranchFrom("without-"+branch, branch, func(dir string) {
			if err := os.Remove(filepath.Join(dir, file)); err != nil {
				t.Fatal(err)
			}
		})
		var log strings.Builder
		rep, err := Plan(ctx, PlanOptions{Dir: f.root, Base: f.sha(branch), Head: f.sha("without-" + branch), Engine: f.bin, Coordinator: f.c, Log: &log})
		// The log has what the report leaves out: which block, or where the
		// link points.
		if detail := map[string]string{"with-override": "(a backend block)", "with-link": "(a symbolic link to "}[branch]; !strings.Contains(log.String(), "not supported: ") ||
			!strings.Contains(log.String(), detail) {
			t.Errorf("a base with %s: the log does not say %q:\n%s", file, detail, log.String())
		}
		if err != nil || rep.Result != report.Unsupported || len(rep.Findings) != 1 || rep.Findings[0].Code != "UNSUPPORTED" ||
			len(rep.Findings[0].Keys) != 1 || rep.Findings[0].Keys[0].Key != "cfg:file:"+file {
			t.Errorf("a base with %s: %+v, %v", file, rep, err)
		}
		if left, _ := os.ReadDir(outside); len(left) != 0 {
			t.Errorf("a base with %s: written outside the workspace: %v", file, left)
		}
	}
}

// Reconcile plans a commit in a private workspace, too, and asks the same of
// its checkout.
func TestReconcileRefusesACheckoutThatIsNoWorkspace(t *testing.T) {
	f := newApplyFixture(t)
	outside := t.TempDir()
	shared := filepath.Join(f.root, "terraform.tfstate")
	before, err := os.ReadFile(shared)
	if err != nil {
		t.Fatal(err)
	}
	for branch, file := range f.unusable(outside) {
		for _, dry := range []bool{true, false} {
			rep, err := Reconcile(ctx, ReconcileOptions{Dir: f.root, Base: f.sha(branch), Engine: f.bin, Coordinator: f.c, DryRun: dry})
			if err != nil || rep.Result != report.Unsupported || len(rep.Findings) != 1 || rep.Findings[0].Code != "UNSUPPORTED" ||
				len(rep.Findings[0].Keys) != 1 || rep.Findings[0].Keys[0].Key != "cfg:file:"+file {
				t.Errorf("reconcile of a commit with %s (dry run %t): %+v, %v", file, dry, rep, err)
			}
		}
		if left, _ := os.ReadDir(outside); len(left) != 0 {
			t.Errorf("reconcile of a commit with %s: written outside the workspace: %v", file, left)
		}
	}
	if after, err := os.ReadFile(shared); err != nil || !bytes.Equal(before, after) {
		t.Errorf("the shared state changed (%v)", err)
	}
}

// retarget makes the log say that a transaction applied another commit: what
// a version of tfbraid that did not check its checkouts could have applied.
func (f *applyFixture) retarget(id, head string) registry.Tx {
	f.t.Helper()
	// As recover sees it when the lease has run out.
	reg, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
		reg = registry.Expire(reg, time.Now().Add(10*time.Minute))
		reg.Txs = slices.Clone(reg.Txs) // a change in place would look like none
		for i := range reg.Txs {
			if reg.Txs[i].ID == id {
				reg.Txs[i].HeadSHA = head
			}
		}
		return reg, nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	tx, _ := reg.Find(id)
	return tx
}

// txOf returns a transaction as the registry has it.
func (f *applyFixture) txOf(id string) registry.Tx {
	f.t.Helper()
	reg, _, err := f.c.Load(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	tx, _ := reg.Find(id)
	return tx
}

// Recover makes a private workspace of the commit that a transaction
// applied, and asks of it what a plan asks. It asks first: a transaction
// whose commit is refused is not taken over, nothing is read, and a kept
// state is not committed. The error says so, and what a person does.
func TestRecoverChecksTheCheckoutBeforeItTakesOver(t *testing.T) {
	refusedBy := func(t *testing.T, err error, id string) {
		t.Helper()
		if err == nil {
			t.Fatal("recover went on")
		}
		for _, part := range []string{"cannot be made a private workspace", "Recover has done nothing", "the transaction stays QUARANTINED",
			"tfbraid recover -release " + id} {
			if !strings.Contains(err.Error(), part) {
				t.Errorf("the error does not say %q: %v", part, err)
			}
		}
	}
	t.Run("a job that died", func(t *testing.T) {
		f := newApplyFixture(t)
		outside := t.TempDir()
		f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": changeOfD})
		id := f.dies(f.options("pr"))
		for branch, file := range f.unusable(outside) {
			tx := f.retarget(id, f.sha(branch))
			events, _ := f.c.Events(ctx, id)
			state := f.state()
			rep, err := f.recover(id, 10*time.Minute)
			refusedBy(t, err, id)
			// The error of a report does not name the file: the key does.
			if len(rep.Findings) != 1 || len(rep.Findings[0].Keys) != 1 || rep.Findings[0].Keys[0].Key != "cfg:file:"+file ||
				strings.Contains(errtext.Public(err), file) || !strings.Contains(err.Error(), file) {
				t.Errorf("%s: %+v, %v", branch, rep.Findings, err)
			}
			if now := f.txOf(id); now.Epoch != tx.Epoch || now.Status != registry.Quarantined {
				t.Errorf("%s: the transaction was taken over: epoch %d, was %d; %s", branch, now.Epoch, tx.Epoch, now.Status)
			}
			if after, _ := f.c.Events(ctx, id); len(after) != len(events) {
				t.Errorf("%s: recover wrote %d events", branch, len(after)-len(events))
			}
			if got := f.state(); got != state {
				t.Errorf("%s: the state changed from [%s] to [%s]", branch, state, got)
			}
			if left, _ := os.ReadDir(outside); len(left) != 0 {
				t.Errorf("%s: written outside the workspace: %v", branch, left)
			}
		}
		// The commit that it did apply is recovered as before.
		f.retarget(id, f.sha("pr"))
		if rep, err := f.recover(id, 10*time.Minute); err != nil || rep.Transaction.Status == "QUARANTINED" && rep.Findings[0].Code != "IN_DOUBT" {
			t.Errorf("recover of the commit that was applied: %+v, %v", rep, err)
		}
	})
	t.Run("with a kept state", func(t *testing.T) {
		f := newApplyFixture(t)
		outside, dir := t.TempDir(), t.TempDir()
		opt, down := f.keeping("d", dir)
		applied := f.apply(opt)
		file, id := keptFile(t, applied, dir), applied.Transaction.ID
		if err := os.Remove(down); err != nil {
			t.Fatal(err)
		}
		f.unusable(outside)
		tx := f.retarget(id, f.sha("with-override"))
		state := f.state()
		_, _, err := f.recoverKept(id, file)
		refusedBy(t, err, id)
		if now := f.txOf(id); now.Epoch != tx.Epoch || now.Status != registry.Quarantined {
			t.Errorf("the transaction was taken over: epoch %d, was %d; %s", now.Epoch, tx.Epoch, now.Status)
		}
		// The kept state is neither committed nor removed.
		if got := f.state(); got != state || !strings.Contains(got, "d=d0") {
			t.Errorf("the state changed from [%s] to [%s]", state, got)
		}
		if _, err := os.Stat(file); err != nil {
			t.Errorf("the kept state: %v", err)
		}
		if left, _ := os.ReadDir(outside); len(left) != 0 {
			t.Errorf("written outside the workspace: %v", left)
		}
	})
}

// What tfbraid writes into a private workspace it writes as new files: here
// private is given directories that the check of a checkout would have
// refused, with something under each name that it writes. It stops, and
// nothing is written through a link or over a file.
func TestPrivateWritesOnlyNewFiles(t *testing.T) {
	bin := engineBinary(t)
	state := tfstate(1, "a", "secret")
	const resource = `resource "terraform_data" "a" { input = "a" }`
	stage := func(t *testing.T) (root, outside string) {
		t.Helper()
		root, outside = t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "main.tf"), []byte(resource), 0o600); err != nil {
			t.Fatal(err)
		}
		return root, outside
	}
	link := func(t *testing.T, target, name string) {
		t.Helper()
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
	}
	empty := func(t *testing.T, outside string) {
		t.Helper()
		if left, _ := os.ReadDir(outside); len(left) != 0 {
			t.Errorf("written where a link points: %v", left)
		}
	}
	t.Run("a link under the name of the override file", func(t *testing.T) {
		root, outside := stage(t)
		link(t, filepath.Join(outside, "override.tf"), filepath.Join(root, overrideFile))
		if _, _, err := private(ctx, bin, root, "default", state, selections{}); err == nil {
			t.Error("private went on")
		}
		empty(t, outside)
	})
	t.Run("a file under the name of the override file", func(t *testing.T) {
		root, outside := stage(t)
		if err := os.WriteFile(filepath.Join(root, overrideFile), []byte("# theirs\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := private(ctx, bin, root, "default", state, selections{}); err == nil {
			t.Error("private went on")
		}
		if got, _ := os.ReadFile(filepath.Join(root, overrideFile)); string(got) != "# theirs\n" {
			t.Errorf("the file was replaced: %q", got)
		}
		empty(t, outside)
	})
	t.Run("a link under the name of the state", func(t *testing.T) {
		root, outside := stage(t)
		link(t, filepath.Join(outside, "leak.tfstate"), filepath.Join(root, "terraform.tfstate"))
		if _, _, err := private(ctx, bin, root, "default", state, selections{}); err == nil {
			t.Error("private went on")
		}
		empty(t, outside)
	})
	t.Run("a link under the name of the directory of the workspaces", func(t *testing.T) {
		root, outside := stage(t)
		link(t, outside, filepath.Join(root, "terraform.tfstate.d"))
		if _, _, err := private(ctx, bin, root, "stage", state, selections{}); err == nil {
			t.Error("private went on")
		}
		empty(t, outside)
	})
	t.Run("a link under the name of the state of a workspace", func(t *testing.T) {
		root, outside := stage(t)
		// The directories are made by private: what is in its way is refused.
		if err := os.MkdirAll(filepath.Join(root, "terraform.tfstate.d", "stage"), 0o700); err != nil {
			t.Fatal(err)
		}
		link(t, filepath.Join(outside, "leak.tfstate"), filepath.Join(root, "terraform.tfstate.d", "stage", "terraform.tfstate"))
		if _, _, err := private(ctx, bin, root, "stage", state, selections{}); err == nil {
			t.Error("private went on")
		}
		empty(t, outside)
	})
}

// When the plans are made again from what the real objects are, the state of
// the base workspace is replaced by a new file. Engines have run there by
// then: a link that something left under the name is not written through.
func TestRefreshReplacesTheStateOfTheBase(t *testing.T) {
	bin := engineBinary(t)
	const resource = `resource "terraform_data" "a" { input = "a" }`
	dirs := map[string]*engine.Dir{}
	for _, side := range []string{"base", "head"} {
		root := filepath.Join(t.TempDir(), side)
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "main.tf"), []byte(resource), 0o600); err != nil {
			t.Fatal(err)
		}
		dir, _, err := private(ctx, bin, root, "default", nil, selections{})
		if err != nil {
			t.Fatal(err)
		}
		dirs[side] = dir
	}
	// The head has a state with the resource in it, as after a first apply.
	plan := filepath.Join(t.TempDir(), "first.plan")
	if err := dirs["head"].Plan(ctx, plan, engine.PlanOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := dirs["head"].Apply(ctx, plan, nil); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "theirs")
	if err := os.WriteFile(outside, []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	baseState := statePath(dirs["base"].Path, "default")
	if err := os.Symlink(outside, baseState); err != nil {
		t.Fatal(err)
	}
	pl := planner{tmp: t.TempDir(), workspace: "default", base: dirs["base"], head: dirs["head"]}
	if _, err := pl.refresh(ctx, []string{"terraform_data.a"}, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(outside); string(got) != "theirs" {
		t.Errorf("the state of the base was written through a link: %d bytes where the link points", len(got))
	}
	want, err := os.ReadFile(statePath(dirs["head"].Path, "default"))
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(baseState); err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Errorf("the state of the base: %v, %v", info, err)
	}
	if got, _ := os.ReadFile(baseState); !bytes.Equal(got, want) || !bytes.Contains(got, []byte("terraform_data")) {
		t.Errorf("the base does not have the state of the head: %d bytes, want %d", len(got), len(want))
	}
}
