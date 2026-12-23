package tx

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

func TestInputs(t *testing.T) {
	repo := gitRepo(t, `
mkdir -p env/prod/build/nested env/prod/.terraform
cd env/prod
printf '*.tfvars\n*.zip\nnested/\n.terraform/\n' > .gitignore
echo tf > main.tf; : > build/.gitkeep; git add -A; git commit -q -m base
echo secret > terraform.tfvars; chmod 644 terraform.tfvars; echo outside > ../shared.tfvars
echo zip > build/a.zip; printf '#!/bin/sh\n' > build/nested/run.sh; chmod +x build/nested/run.sh
ln -s ../shared.tfvars out.tfvars; ln -s .. up; ln -s build dir; ln -s /nowhere build/nested/link
mkfifo pipe.tfvars`)
	dir := filepath.Join(repo, "env/prod")

	files, err := findInputs(ctx, dir, []string{"terraform.tfvars", "build/", "./out.tfvars", "build/a.zip", "dir"})
	// .gitkeep is tracked: it comes from the commits.
	if want := []string{"build/a.zip", "build/nested/link", "build/nested/run.sh", "dir", "out.tfvars", "terraform.tfvars"}; err != nil || !slices.Equal(files, want) {
		t.Fatalf("inputs = %q, %v", files, err)
	}
	// A commit without the root module does not get one from the inputs.
	dest := filepath.Join(t.TempDir(), "private")
	if err := copyInputs(dir, dest, files); err == nil {
		t.Error("inputs were copied to a directory that is not there")
	}
	if err := os.Mkdir(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := copyInputs(dir, dest, files); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"terraform.tfvars": "secret\n", "build/a.zip": "zip\n", "build/nested/run.sh": "#!/bin/sh\n",
	} {
		got, err := os.ReadFile(filepath.Join(dest, name))
		info, statErr := os.Lstat(filepath.Join(dest, name))
		// Inputs may hold secrets: nobody else reads them.
		wantMode := os.FileMode(0o600)
		if name == "build/nested/run.sh" {
			wantMode = 0o700
		}
		if err != nil || statErr != nil || string(got) != want || info.Mode() != wantMode {
			t.Errorf("%s = %q, %v, %v, %v", name, got, err, info, statErr)
		}
	}
	// A link stays a link, as in a checkout. Nothing is read through it.
	for name, want := range map[string]string{"out.tfvars": "../shared.tfvars", "dir": "build", "build/nested/link": "/nowhere"} {
		if target, err := os.Readlink(filepath.Join(dest, name)); err != nil || target != want {
			t.Errorf("link %s: %q, %v", name, target, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dest, "build/.gitkeep")); err == nil {
		t.Error("a tracked file was copied")
	}
	// A file of the commit is not replaced.
	if err := copyInputs(dir, dest, []string{"terraform.tfvars"}); err == nil || !strings.Contains(err.Error(), "input terraform.tfvars: a commit of the plan has a file of that name") {
		t.Errorf("copying over a file: %v", err)
	}
	if files, err := findInputs(ctx, dir, nil); files != nil || err != nil {
		t.Errorf("no inputs: %q, %v", files, err)
	}

	for _, bad := range []string{
		"", ".", "..", "../shared.tfvars", "build/../../shared.tfvars", filepath.Join(repo, "env/prod/terraform.tfvars"), // not inside the root module
		"up/shared.tfvars", "dir/a.zip", "dir/nested/", // under the name of a link
		"missing.tfvars", "pipe.tfvars", // not there, not a file
		"main.tf", "build/.gitkeep", // tracked
		".terraform", ".terraform/modules", "terraform.tfstate", "terraform.tfstate.d/prod", "tfbraid_override.tf", // of the private workspace
	} {
		files, err := findInputs(ctx, dir, []string{"terraform.tfvars", bad})
		if err == nil || !strings.Contains(err.Error(), "input ") {
			t.Errorf("input %q: files %q, error %v", bad, files, err)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dest), "shared.tfvars")); err == nil {
		t.Error("a file was written outside the directory")
	}
}

// The value of a variable comes from a file that git ignores. The private
// workspaces of base and head both get it, so a new value is a pending change
// of the base branch and not the change of a pull request.
func TestPlanApplyRecoverWithInputs(t *testing.T) {
	const withDefault = "variable \"v\" { default = \"v0\" }\nresource \"terraform_data\" \"v\" { input = var.v }"
	f := newFixture(t, ".", "", map[string]string{"v.tf": withDefault, "d.tf": `resource "terraform_data" "d" { input = "d0" }`})
	f.commit(map[string]string{
		"v.tf":       strings.Replace(withDefault, ` default = "v0" `, "", 1),
		".gitignore": ".terraform/\nterraform.tfstate*\n*.tfvars\n",
	})
	f.write(map[string]string{"terraform.tfvars": `v = "v0"`})
	f.branch("d", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	f.branch("reader", map[string]string{"reader.tf": `resource "terraform_data" "reader" { input = terraform_data.v.output }`})
	if out := f.run(f.repo, "git", "status", "--porcelain"); out != "" {
		t.Fatalf("the file with the value is not ignored: %s", out)
	}
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	options := func(head string, inputs ...string) PlanOptions {
		return PlanOptions{Dir: f.root, Base: "main", Head: head, Engine: f.bin, Coordinator: c, PRRef: "o/r#" + head, Inputs: inputs}
	}
	plan := func(head string) report.Report {
		t.Helper()
		rep, err := Plan(ctx, options(head, "terraform.tfvars"))
		if err != nil || rep.Result != report.OK {
			t.Fatalf("plan %s: %+v, %v", head, rep, err)
		}
		return rep
	}

	if _, err := Plan(ctx, options("d")); err == nil {
		t.Error("the plan worked without the value of the variable")
	}
	for _, bad := range []string{"../terraform.tfvars", "missing.tfvars", "v.tf"} {
		if rep, err := Plan(ctx, options("d", bad)); err == nil || !strings.Contains(err.Error(), "input ") {
			t.Errorf("input %q: %+v, %v", bad, rep, err)
		}
	}
	if got := writes(plan("d")); got != "d update diff" {
		t.Errorf("writes %q", got)
	}
	before := plan("reader")
	if got := writes(before); got != "reader create diff" {
		t.Errorf("writes %q", got)
	}

	// The value changes. No commit says so.
	f.write(map[string]string{"terraform.tfvars": `v = "v1"`})
	if got := writes(plan("d")); got != "d update diff" {
		t.Errorf("the new value counts as the change of an unrelated pull request: writes %q", got)
	}
	// A change that reads what the value changes shows it, as pending, and its
	// digest covers it.
	after := plan("reader")
	if got := writes(after); got != "reader create diff, v update pending" {
		t.Errorf("writes %q", got)
	}
	if before.Transaction.PlanDigest == after.Transaction.PlanDigest {
		t.Error("the digest of the plan does not depend on the input")
	}
	if out := f.run(f.repo, "git", "status", "--porcelain"); out != "" {
		t.Errorf("work tree changed: %s", out)
	}

	// Apply and recover get the file in the same way.
	f.write(map[string]string{"terraform.tfvars": `v = "v0"`})
	a := &applyFixture{fixture: f, c: c}
	apply := ApplyOptions{PlanOptions: options("d", "terraform.tfvars"), Actor: registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true}
	id := a.dies(apply)
	later := func() time.Time { return time.Now().Add(10 * time.Minute) }
	if rep, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: c, TxID: id, Now: later, Inputs: []string{"/nowhere"}}); err == nil {
		t.Errorf("recover with a bad input: %+v", rep)
	} else if a.status(id) != registry.Applying {
		t.Errorf("recover with a bad input did something: the transaction is %s", a.status(id))
	}
	rep, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: c, TxID: id, Now: later, Inputs: []string{"terraform.tfvars"}})
	if err != nil || rep.Transaction.Status != "PARTIAL" || rep.Findings[0].Code != "PARTIAL_APPLY" {
		t.Fatalf("recover: %+v, %v", rep, err)
	}
	if again := a.apply(apply); again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	if got := a.state(); !strings.Contains(got, "d=d1") {
		t.Errorf("state: %s", got)
	}
}
