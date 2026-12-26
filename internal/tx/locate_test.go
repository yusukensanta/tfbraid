package tx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const notItsOwn = "for a repository of its own"

// withRepositoryFiles is a repository whose directory env/prod has the files
// of a repository as well, with the main branch of its own. It needs no
// engine.
func withRepositoryFiles(t *testing.T) (f *fixture, dir string) {
	t.Helper()
	f = &fixture{t: t, repo: t.TempDir()}
	f.run(f.repo, "git", "init", "-q", "-b", "main")
	f.commit(map[string]string{"env/prod/a.tf": "# nothing"})
	dir = filepath.Join(f.repo, "env", "prod")
	other := t.TempDir()
	f.run(other, "git", "init", "-q", "-b", "main")
	f.run(other, "git", "commit", "-q", "--allow-empty", "-m", "other")
	f.run(other, "cp", "-R", ".git/.", dir)
	f.run(dir, "git", "config", "--file", "config", "core.bare", "false")
	f.run(dir, "git", "config", "--file", "config", "core.worktree", ".")
	return f, dir
}

// Whatever a command asks git first, it asks the repository of the checkout.
func TestCommandsUseTheRepositoryOfTheCheckout(t *testing.T) {
	f, dir := withRepositoryFiles(t)
	c := logOf(t)
	// A name that only the other repository knows, and takes for a commit.
	id := strings.Repeat("0", 39) + "1"
	f.run(dir, "git", "update-ref", "refs/heads/"+id, "main")
	plan := PlanOptions{Dir: dir, Base: "main", Head: "main", Engine: "no-engine", Coordinator: c}
	withInput, kept := plan, ApplyOptions{PlanOptions: plan, AutoApprove: true, KeepState: t.TempDir()}
	withInput.Inputs = []string{"x.tfvars"}
	approved := ApplyOptions{PlanOptions: plan, Digest: "sha256:x"}
	approved.Head = id
	for name, run := range map[string]func() error{
		"plan":                func() error { _, err := Plan(ctx, plan); return err },
		"plan with an input":  func() error { _, err := Plan(ctx, withInput); return err },
		"apply":               func() error { _, err := Apply(ctx, kept); return err },
		"apply with a digest": func() error { _, err := Apply(ctx, approved); return err },
		"reconcile": func() error {
			_, err := Reconcile(ctx, ReconcileOptions{Dir: dir, Base: "main", Engine: "no-engine", Coordinator: c, Inputs: withInput.Inputs})
			return err
		},
		"land": func() error {
			_, err := Land(ctx, LandOptions{Dir: dir, Engine: "no-engine", Coordinator: c, TxID: "X", SkipOutputs: true})
			return err
		},
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), notItsOwn) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The commit that a landing records is one of the repository of the checkout
// too where it touches no state.
func TestLandSkippingOutputsBehindALink(t *testing.T) {
	f := newApplyFixture(t)
	id := f.apply(f.options("d")).Transaction.ID
	if err := os.Symlink(".", filepath.Join(f.repo, "link")); err != nil {
		t.Fatal(err)
	}
	opt := LandOptions{Dir: filepath.Join(f.repo, "link"), Engine: f.bin, Coordinator: f.c, TxID: id, SkipOutputs: true}
	if _, err := Land(ctx, opt); err == nil || !strings.Contains(err.Error(), byLink) || f.status(id) != "COMMITTED" {
		t.Errorf("land: %v; the transaction is %s", err, f.status(id))
	}
}

// The files of a submodule come from the repository that is checked out at
// its place, by the same rule.
func TestSubmoduleWithTheFilesOfARepository(t *testing.T) {
	sub := &fixture{t: t, repo: t.TempDir()}
	sub.run(sub.repo, "git", "init", "-q", "-b", "main")
	sub.commit(map[string]string{"x": "x"})
	f, dir := withRepositoryFiles(t)
	f.run(f.repo, "git", "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", sub.repo, "sub")
	f.run(f.repo, "git", "commit", "-q", "-m", "submodule")
	if err := extract(ctx, f.repo, "HEAD", filepath.Join(t.TempDir(), "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(f.repo, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, filepath.Join(f.repo, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := extract(ctx, f.repo, "HEAD", filepath.Join(t.TempDir(), "b")); err == nil || !strings.Contains(err.Error(), notItsOwn) {
		t.Errorf("err = %v", err)
	}
}

// A plan says that the change touches a file of arguments for init.
func TestPlanWarnsOfInitArguments(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("arguments", map[string]string{"prod.tfbackend": "path = \"x\"", "d.tf": changeOfD})
	var log strings.Builder
	if _, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: "arguments", Engine: f.bin, Log: &log}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), `warning: the change touches "prod.tfbackend"`) {
		t.Errorf("no warning:\n%s", log.String())
	}
}
