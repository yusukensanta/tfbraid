package tx

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/report"
)

// refused checks that a plan and an apply of the branch end as unsupported,
// with a finding that names the file as a key, and that the apply did
// nothing: the shared state is what it was, and no transaction exists.
func (f *applyFixture) refused(branch, file string) {
	f.t.Helper()
	shared := filepath.Join(f.root, "terraform.tfstate")
	before, err := os.ReadFile(shared)
	if err != nil {
		f.t.Fatal(err)
	}
	planned := f.plan(branch, f.c)
	applied := f.apply(f.options(branch))
	for command, rep := range map[string]report.Report{"plan": planned, "apply": applied} {
		if rep.Result != report.Unsupported || len(rep.Findings) != 1 || rep.Findings[0].Code != "UNSUPPORTED" || rep.Transaction != nil {
			f.t.Errorf("%s: result %s, findings %+v, transaction %+v", command, rep.Result, rep.Findings, rep.Transaction)
			continue
		}
		finding := rep.Findings[0]
		if file != "" && (len(finding.Keys) != 1 || finding.Keys[0].Key != "cfg:file:"+file) {
			f.t.Errorf("%s: the finding names %+v, want the file %s", command, finding.Keys, file)
		}
		// A name from the commit is data, and not part of the message.
		if file != "" && strings.Contains(finding.Message, filepath.Base(file)) && filepath.Base(file) != ".terraform" {
			f.t.Errorf("%s: the message has the name of the file: %s", command, finding.Message)
		}
	}
	if after, err := os.ReadFile(shared); err != nil || !bytes.Equal(before, after) {
		f.t.Errorf("the shared state changed: %d bytes before, %d after (%v)", len(before), len(after), err)
	}
	if reg, _, err := f.c.Load(ctx); err != nil || len(reg.Txs) != 0 {
		f.t.Errorf("transactions: %+v, %v", reg.Txs, err)
	}
}

const changeOfD = `resource "terraform_data" "d" { input = "d1" }`

// A commit cannot point the private workspace at the real backend: an
// override file with a backend block is read after tfbraid's own, or in its
// place, and the apply would then write the shared state directly, outside
// the commit protocol (DESIGN.md 13.7). Every form of such a file is refused
// before init, whichever engine runs.
func TestOverrideFileOfTheChangeIsRefused(t *testing.T) {
	f := newApplyFixture(t)
	shared := filepath.Join(f.root, "terraform.tfstate")
	native := fmt.Sprintf("terraform {\n  backend \"local\" {\n    path = %q\n  }\n}\n", shared)
	inJSON := fmt.Sprintf(`{"terraform": {"backend": {"local": {"path": %q}}}}`, shared)
	for name, src := range map[string]string{
		"zz_override.tf": native, "override.tf": native, "zz_override.tofu": native, "tfbraid_override.tofu": native,
		"zz_override.tf.json": inJSON, "zz_override.tofu.json": inJSON, "tfbraid_override.tf.json": inJSON, "tfbraid_override.tofu.json": inJSON,
	} {
		f.in(t, name, func(t *testing.T) {
			branch := "with-" + name
			f.branch(branch, map[string]string{name: src, "d.tf": changeOfD})
			f.refused(branch, name)
		})
	}
}

// A backend block in an ordinary file is what the override file of tfbraid
// is there to replace: such a change is planned and applied as before, in
// the private workspace, and its backend is never used.
func TestBackendOfTheChangeIsReplaced(t *testing.T) {
	elsewhere := filepath.Join(t.TempDir(), "elsewhere.tfstate")
	for name, src := range map[string]string{
		"backend.tf":      fmt.Sprintf("terraform {\n  backend \"local\" {\n    path = %q\n  }\n}\n", elsewhere),
		"backend.tf.json": fmt.Sprintf(`{"terraform": {"backend": {"local": {"path": %q}}}}`, elsewhere),
	} {
		t.Run(name, func(t *testing.T) {
			f := newApplyFixture(t)
			f.branch("backend", map[string]string{name: src, "d.tf": changeOfD})
			rep := f.apply(f.options("backend"))
			if rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.Status != "COMMITTED" {
				t.Fatalf("%+v", rep)
			}
			if got := f.state(); !strings.Contains(got, "d=d1") {
				t.Errorf("state: %s", got)
			}
			if _, err := os.Stat(elsewhere); !os.IsNotExist(err) {
				t.Errorf("the backend of the change was used: %v", err)
			}
		})
	}
}

// The second line: whatever makes the engine choose another backend than the
// one that tfbraid wrote is found after init, before a state is put into the
// workspace and before anything is planned. Here private is called with a
// directory that the check before init would have refused.
func TestPrivateChecksTheBackendAfterInit(t *testing.T) {
	bin := engineBinary(t)
	state := tfstate(1, "a", "secret")
	elsewhere := t.TempDir()
	for name, backend := range map[string]string{
		"a path":          fmt.Sprintf("path = %q", filepath.Join(elsewhere, "real.tfstate")),
		"a workspace dir": fmt.Sprintf("workspace_dir = %q", filepath.Join(elsewhere, "workspaces")),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for file, src := range map[string]string{
				"main.tf":        `resource "terraform_data" "a" { input = "a" }`,
				"zz_override.tf": "terraform {\n  backend \"local\" {\n    " + backend + "\n  }\n}\n",
			} {
				if err := os.WriteFile(filepath.Join(root, file), []byte(src), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, _, err := private(ctx, bin, root, "default", state, selections{})
			if err == nil || !strings.Contains(err.Error(), "not on the local backend that tfbraid gave it") {
				t.Fatalf("private: %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, "terraform.tfstate")); !os.IsNotExist(err) {
				t.Errorf("a state was put into the workspace: %v", err)
			}
			if left, _ := os.ReadDir(elsewhere); len(left) != 0 {
				t.Errorf("the other backend was written: %v", left)
			}
		})
	}
	// Its own backend passes, with a state and in a workspace.
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.tf"), []byte(`resource "terraform_data" "a" { input = "a" }`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := private(ctx, bin, root, "stage", state, selections{}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(statePath(root, "stage")); err != nil || !bytes.Equal(got, state) {
		t.Errorf("the state of the workspace: %v", err)
	}
}

// onBranch commits, on a new branch, what change makes of a checkout of
// main, files that the fixture ignores included: most repositories ignore the
// names of the state, and a commit can have them all the same. The work tree
// of the fixture, where the shared state is, stays as it is.
func (f *fixture) onBranch(branch string, change func(dir string)) {
	f.t.Helper()
	f.onBranchFrom(branch, "main", change)
}

// onBranchFrom is onBranch for a branch that starts at another commit.
func (f *fixture) onBranchFrom(branch, start string, change func(dir string)) {
	f.t.Helper()
	dir := filepath.Join(f.t.TempDir(), "checkout")
	f.run(f.repo, "git", "worktree", "add", "-q", "-b", branch, dir, start)
	change(dir)
	f.run(dir, "git", "add", "-A", "-f")
	f.run(dir, "git", "commit", "-q", "-m", "change")
	f.run(f.repo, "git", "worktree", "remove", "--force", dir)
}

// in runs a subtest with the fixture.
func (f *applyFixture) in(t *testing.T, name string, test func(t *testing.T)) {
	t.Run(name, func(t *testing.T) {
		outer := f.t
		f.t = t
		defer func() { f.t = outer }()
		test(t)
	})
}

// A commit cannot make tfbraid or the engine write outside the private
// workspace: a link under the name of the state would leave a copy of the
// state, with its secrets, where the link points, and the copy would stay
// when the workspace is deleted (DESIGN.md 13.7, 13.10). Every name that a
// private workspace makes itself is refused in a commit, before anything is
// written.
func TestWorkspaceNameInTheChangeIsRefused(t *testing.T) {
	f := newApplyFixture(t)
	for _, name := range []string{
		"terraform.tfstate", "terraform.tfstate.backup", "terraform.tfstate.d", ".terraform", ".terraform.lock.hcl",
		".terraform.tfstate.lock.info", "errored.tfstate", "tfbraid_override.tf", "Terraform.TFSTATE",
	} {
		f.in(t, "a link named "+name, func(t *testing.T) {
			outside := t.TempDir()
			f.onBranch("link-"+name, func(dir string) {
				if err := os.Symlink(filepath.Join(outside, "leak"), filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "d.tf"), []byte(changeOfD), 0o600); err != nil {
					t.Fatal(err)
				}
			})
			f.refused("link-"+name, name)
			if left, _ := os.ReadDir(outside); len(left) != 0 {
				t.Errorf("something was written where the link points: %v", left)
			}
		})
	}
	// Not only links: a file or a directory there is not what the private
	// workspace would take it for.
	for name, file := range map[string]string{"errored.tfstate": "errored.tfstate", "terraform.tfstate.d": "terraform.tfstate.d/stage/terraform.tfstate", ".terraform": ".terraform/environment"} {
		f.in(t, "a file or directory named "+name, func(t *testing.T) {
			f.onBranch("has-"+name, func(dir string) {
				for file, src := range map[string]string{file: "stage", "d.tf": changeOfD} {
					if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, file), []byte(src), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			})
			f.refused("has-"+name, name)
		})
	}
}

// The root module itself cannot be reached through a link of the commit:
// everything that tfbraid and the engine write into a private workspace would
// go where the link points.
func TestRootModuleBehindALinkIsRefused(t *testing.T) {
	files := map[string]string{}
	for name, src := range base("a0", "b0", "d0", "e0") {
		files["env/prod/"+name] = src
	}
	f := &applyFixture{fixture: newFixture(t, "env/prod", "", files), c: logOf(t)}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "main.tf"), []byte(changeOfD), 0o600); err != nil {
		t.Fatal(err)
	}
	// The finding names the link, as the commit has it.
	links := map[string]string{"out": "env/prod", "in": "env/prod", "above": "env"}
	for branch, target := range map[string]string{"out": outside, "in": "elsewhere", "above": "../environments"} {
		f.onBranch(branch, func(dir string) {
			link, moved := "env/prod", "env/elsewhere"
			if branch == "above" {
				link, moved = "env", "environments"
			}
			f.run(dir, "git", "mv", link, moved)
			if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
				t.Fatal(err)
			}
		})
		f.refused(branch, links[branch])
		if left, _ := os.ReadDir(outside); len(left) != 1 {
			t.Errorf("something was written where the link points: %v", left)
		}
	}
}
