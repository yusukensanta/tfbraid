package tx

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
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
	if err := copyInputs(dir, dest, []string{"terraform.tfvars"}); err == nil || !strings.Contains(err.Error(), `input "terraform.tfvars": a commit of the plan has a file of that name`) {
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

// logLines collects what a command logs; plans log from two goroutines.
type logLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// take returns what was logged since the last call.
func (l *logLines) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	defer l.buf.Reset()
	return l.buf.String()
}

func TestInputPaths(t *testing.T) {
	got := inputPaths([]string{"./terraform.tfvars", "build/", "terraform.tfvars", "a/../build", filepath.Join("gen", "x.json")})
	if want := []string{"build", "gen/x.json", "terraform.tfvars"}; !slices.Equal(got, want) {
		t.Errorf("inputPaths = %q, want %q", got, want)
	}
	if got := inputPaths(nil); got != nil {
		t.Errorf("no inputs: %q", got)
	}
}

func TestRememberedInputs(t *testing.T) {
	tests := []struct {
		name      string
		stored    []string
		given     []string
		byDefault bool
		want      []string
		log       string // part of the line that is logged; "" for none
	}{
		{"nothing recorded, nothing given", nil, nil, false, nil, ""},
		{"nothing recorded: what is given", nil, []string{"a.tfvars"}, false, []string{"a.tfvars"}, ""},
		{"nothing recorded: what the file lists", nil, []string{"a.tfvars"}, true, []string{"a.tfvars"}, ""},
		{"nothing given: what is recorded", []string{"a.tfvars", "build"}, nil, false, []string{"a.tfvars", "build"},
			"planning with the inputs that transaction TX recorded: a.tfvars, build"},
		{"the same given again", []string{"a.tfvars", "build"}, []string{"build/", "./a.tfvars"}, false, []string{"build/", "./a.tfvars"}, ""},
		{"others given: they are used, with a warning", []string{"a.tfvars"}, []string{"b.tfvars", "./a.tfvars"}, false, []string{"b.tfvars", "./a.tfvars"},
			"warning: transaction TX was planned with the inputs a.tfvars. This run names others and is planned with those: a.tfvars, b.tfvars"},
		{"fewer given: they are used, with a warning", []string{"a.tfvars", "b.tfvars"}, []string{"a.tfvars"}, false, []string{"a.tfvars"}, "warning: transaction TX"},
		// The file may have changed since the transaction was planned.
		{"the file lists others, and nobody gave any", []string{"a.tfvars"}, []string{"c.tfvars"}, true, []string{"a.tfvars"},
			"planning with the inputs that transaction TX recorded: a.tfvars"},
		{"the file lists the same", []string{"a.tfvars"}, []string{"a.tfvars"}, true, []string{"a.tfvars"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var log []string
			got := rememberedInputs(tt.given, tt.byDefault, registry.Tx{ID: "TX", Inputs: tt.stored}, func(format string, args ...any) {
				log = append(log, fmt.Sprintf(format, args...))
			})
			if !slices.Equal(got, tt.want) {
				t.Errorf("inputs = %q, want %q", got, tt.want)
			}
			if lines := strings.Join(log, "\n"); (tt.log == "") != (lines == "") || !strings.Contains(lines, tt.log) {
				t.Errorf("logged %q, want %q", lines, tt.log)
			}
		})
	}
}

// An apply continues the PARTIAL transaction that -tx names, else the one of
// its pull request, and is planned with the inputs of that one.
func TestRetryInputs(t *testing.T) {
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	now := time.Now()
	for _, tx := range []struct {
		id, pr string
		inputs []string
		steps  []registry.Status
	}{
		{"PARTIAL1", "o/r#1", []string{"one.tfvars"}, []registry.Status{registry.Applying, registry.Partial}},
		{"COMMITTED2", "o/r#2", []string{"two.tfvars"}, []registry.Status{registry.Applying, registry.Applied, registry.Committed}},
		{"PARTIAL3", "", []string{"three.tfvars"}, []registry.Status{registry.Applying, registry.Partial}},
	} {
		_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
			reg, d, err := registry.Reserve(reg, registry.Tx{
				ID: tx.id, Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "test"}, PRRef: tx.pr, Inputs: tx.inputs,
				Claims: []footprint.Claim{{Key: footprint.Addr("t." + tx.id), Mode: footprint.Write}},
			}, false, now, registry.DefaultOptions())
			if err != nil || d.Outcome != registry.Granted {
				return reg, fmt.Errorf("reserve %s: %v, %v", tx.id, d, err)
			}
			for _, s := range tx.steps {
				if reg, err = registry.Advance(reg, tx.id, 1, s, now, registry.DefaultOptions()); err != nil {
					return reg, err
				}
			}
			return reg, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name      string
		txID, pr  string
		given     []string
		byDefault bool
		want      string
	}{
		{"a new transaction", "", "o/r#9", []string{"x.tfvars"}, false, "x.tfvars"},
		{"a new transaction without a pull request", "", "", nil, false, ""},
		{"the partial one of the pull request", "", "o/r#1", nil, false, "one.tfvars"},
		{"the partial one of the pull request, with the list of the file", "", "o/r#1", []string{"file.tfvars"}, true, "one.tfvars"},
		{"the partial one of the pull request, with other inputs", "", "o/r#1", []string{"x.tfvars"}, false, "x.tfvars"},
		{"a pull request whose transaction is not partial", "", "o/r#2", nil, false, ""},
		{"the partial one by its ID", "PARTIAL3", "", nil, false, "three.tfvars"},
		{"the ID wins over the pull request", "PARTIAL3", "o/r#1", nil, false, "three.tfvars"},
		{"an ID that is not partial", "COMMITTED2", "o/r#1", nil, false, ""},
		{"an ID that is not there", "NONE", "", []string{"x.tfvars"}, true, "x.tfvars"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opt := ApplyOptions{PlanOptions: PlanOptions{Coordinator: c, PRRef: tt.pr, Inputs: tt.given, DefaultInputs: tt.byDefault}, TxID: tt.txID}
			got, err := opt.retryInputs(ctx)
			if err != nil || strings.Join(got, ",") != tt.want {
				t.Errorf("retryInputs = %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}

// A transaction records the paths of its inputs when it reserves. Recover and
// the retry of a PARTIAL transaction then plan with the same files without
// being told, and say so when they are told otherwise.
func TestInputsAreRemembered(t *testing.T) {
	const withDefault = "variable \"v\" { default = \"v0\" }\nresource \"terraform_data\" \"v\" { input = var.v }"
	f := newFixture(t, ".", "", map[string]string{"v.tf": withDefault, "d.tf": `resource "terraform_data" "d" { input = "d0" }`})
	f.commit(map[string]string{
		"v.tf":       strings.Replace(withDefault, ` default = "v0" `, "", 1),
		".gitignore": ".terraform/\nterraform.tfstate*\n*.tfvars\ngen/\n",
	})
	f.write(map[string]string{"terraform.tfvars": `v = "v0"`, "gen/notes.txt": "nothing that a plan reads\n"})
	f.branch("d", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	a := &applyFixture{fixture: f, c: c}
	var log logLines
	apply := func(inputs ...string) ApplyOptions {
		return ApplyOptions{
			PlanOptions: PlanOptions{Dir: f.root, Base: "main", Head: "d", Engine: f.bin, Coordinator: c, PRRef: "o/r#d", Inputs: inputs, Log: &log},
			Actor:       registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true,
		}
	}
	recorded := func(id string) string {
		t.Helper()
		reg, _, err := c.Load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tx, _ := reg.Find(id)
		return strings.Join(tx.Inputs, ",")
	}

	// The paths are recorded as they are cleaned, and nothing of the content.
	id := a.dies(apply("./terraform.tfvars"))
	if got := recorded(id); got != "terraform.tfvars" {
		t.Fatalf("recorded inputs: %q, want terraform.tfvars", got)
	}
	log.take()
	later := func() time.Time { return time.Now().Add(10 * time.Minute) }
	opts := RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: c, TxID: id, Now: later, Log: &log}

	// A recorded input that is gone is an error before anything is done.
	f.write(map[string]string{"terraform.tfvars": ""})
	if rep, err := Recover(ctx, opts); err == nil || !strings.Contains(err.Error(), `input "terraform.tfvars"`) {
		t.Errorf("recover without the recorded input: %+v, %v", rep, err)
	} else if a.status(id) != registry.Applying {
		t.Errorf("recover without the recorded input did something: the transaction is %s", a.status(id))
	}
	// Showing what is recorded needs no input.
	show := opts
	show.Show = true
	if _, err := Recover(ctx, show); err != nil {
		t.Errorf("recover -show without the recorded input: %v", err)
	}
	f.write(map[string]string{"terraform.tfvars": `v = "v0"`})
	log.take()

	// Recover without inputs: without the file, the plan has no value for v.
	rep, err := Recover(ctx, opts)
	if err != nil || rep.Transaction.Status != "PARTIAL" || rep.Findings[0].Code != "PARTIAL_APPLY" {
		t.Fatalf("recover: %+v, %v", rep, err)
	}
	if got := log.take(); !strings.Contains(got, "planning with the inputs that transaction "+id+" recorded: terraform.tfvars") {
		t.Errorf("recover did not say which inputs it used: %s", got)
	}

	// The retry with other inputs than the first attempt: they are used, with
	// a warning, and recorded.
	if again := a.dies(apply("terraform.tfvars", "gen")); again != id {
		t.Fatalf("the retry is transaction %s, want %s", again, id)
	}
	if got := log.take(); !strings.Contains(got, "warning: transaction "+id+" was planned with the inputs terraform.tfvars. This run names others and is planned with those: gen, terraform.tfvars") {
		t.Errorf("the retry did not warn about other inputs: %s", got)
	}
	if got := recorded(id); got != "gen,terraform.tfvars" || a.status(id) != registry.Applying {
		t.Fatalf("after the retry that died: inputs %q, status %s", got, a.status(id))
	}
	// Recover with the list of the file, which names something else by now,
	// and no option: what the transaction recorded counts.
	byDefault := opts
	byDefault.Inputs, byDefault.DefaultInputs = []string{"missing.tfvars"}, true
	if rep, err := Recover(ctx, byDefault); err != nil || rep.Transaction.Status != "PARTIAL" {
		t.Fatalf("recover: %+v, %v", rep, err)
	}
	if got := log.take(); !strings.Contains(got, "recorded: gen, terraform.tfvars") || strings.Contains(got, "warning: transaction") {
		t.Errorf("recover with the list of the file: %s", got)
	}

	// The retry without inputs is planned with the recorded ones, and keeps them.
	if again := a.apply(apply()); again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	if got := log.take(); !strings.Contains(got, "planning with the inputs that transaction "+id+" recorded: gen, terraform.tfvars") {
		t.Errorf("the retry did not say which inputs it used: %s", got)
	}
	if got := recorded(id); got != "gen,terraform.tfvars" {
		t.Errorf("recorded inputs after the retry: %q", got)
	}
	if got := a.state(); !strings.Contains(got, "d=d1") {
		t.Errorf("state: %s", got)
	}
}
