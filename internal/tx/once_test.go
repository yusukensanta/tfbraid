package tx

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// notSupported is the report of a state that tfbraid cannot read.
func notSupported(rep report.Report, message string) report.Report {
	rep.Result = report.Unsupported
	rep.Findings = []report.Finding{unsupportedState(message)}
	return rep
}

// calledIn returns, for each of the names, the files of the package that use
// a function or a method of that name, once for each use, sorted. A name
// with "()" stands for the function alone, where methods have the name as
// well. Test files do not count.
func calledIn(t *testing.T, names ...string) map[string][]string {
	t.Helper()
	pkgs, err := parser.ParseDir(token.NewFileSet(), ".", func(info fs.FileInfo) bool { return !strings.HasSuffix(info.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, pkg := range pkgs {
		for name, file := range pkg.Files {
			for used, n := range usesIn(file, names...) {
				for range n {
					got[used] = append(got[used], name)
				}
			}
		}
	}
	for _, in := range got {
		slices.Sort(in)
	}
	return got
}

// usesIn counts, for each of the names, how often a file uses a function or
// a method of that name. A use is a call, and it is as well a place that
// takes the function as a value, to call it later or to hand it on: f :=
// step, run(step), defer and go of a value, a method value such as x.step. A
// step that is called through such a value is used there, and a count of the
// calls alone would not see it.
//
// It reads the syntax and no types. So what is not counted is what the syntax
// tells to be something else: the declaration of the function, a variable, a
// parameter or a label of the name, the name of a field where it is declared
// and as the key of a literal, and what a file declares under the name
// itself otherwise (a type, a constant). A field of the name that is read
// (x.step) does count: the test that finds one names it in what it wants.
func usesIn(file *ast.File, names ...string) map[string]int {
	got := map[string]int{}
	// The identifiers that are no use of a function, whatever their name.
	other := map[*ast.Ident]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			other[n.Name] = true
		case *ast.Field: // of a struct, an interface, and a list of parameters
			for _, name := range n.Names {
				other[name] = true
			}
		case *ast.KeyValueExpr:
			if key, ok := n.Key.(*ast.Ident); ok && key.Obj == nil {
				other[key] = true
			}
		case *ast.LabeledStmt:
			other[n.Label] = true
		case *ast.BranchStmt:
			if n.Label != nil {
				other[n.Label] = true
			}
		case *ast.SelectorExpr:
			// Counted as a method. What stands before the point is looked at
			// on its own.
			other[n.Sel] = true
			if slices.Contains(names, n.Sel.Name) {
				got[n.Sel.Name]++
			}
		}
		return true
	})
	ast.Inspect(file, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		// What the file declares itself under the name counts where it is a
		// function. A name that it does not declare is one of the package.
		if !ok || other[id] || id.Obj != nil && id.Obj.Kind != ast.Fun {
			return true
		}
		for _, name := range []string{id.Name, id.Name + "()"} {
			if slices.Contains(names, name) {
				got[name]++
			}
		}
		return true
	})
	return got
}

// What counts as a use of a step, and what does not: a call through a value
// is found at the place that takes the value.
func TestAStepThatIsTakenAsAValueIsCounted(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		want       map[string]int
	}{
		{name: "calls", body: `func f(x T) { step(); x.step(); go step(); defer x.step() }`, want: map[string]int{"step": 4, "step()": 2}},
		{name: "a value that is called later", body: `func f() { later := step; later() }`, want: map[string]int{"step": 1, "step()": 1}},
		{name: "a value that is handed on", body: `func f() { run(step); all := []func(){step}; _ = all }`, want: map[string]int{"step": 2, "step()": 2}},
		{name: "a value in a field and a result", body: `func f() func() { _ = T{do: step}; return step }`, want: map[string]int{"step": 2, "step()": 2}},
		{name: "a method value", body: `func f(x T) { later := x.step; later(); run(T.step) }`, want: map[string]int{"step": 2}},
		{name: "the function of another package", body: `func f() { other.step(); run(other.step) }`, want: map[string]int{"step": 2}},
		{name: "the declarations", body: "func step() {}\nfunc (T) step() {}\ntype I interface{ step() }", want: map[string]int{}},
		{name: "a function of the same file", body: "func step() {}\nfunc f() { run(step) }", want: map[string]int{"step": 1, "step()": 1}},
		{name: "a variable and a parameter", body: `func f(step int) { _ = step }; func g() { step := 1; step++; var other = step; _ = other }`, want: map[string]int{}},
		{name: "a field where it is declared and set", body: "type T struct{ step int }\nvar x = T{step: 1}", want: map[string]int{}},
		{name: "a field that is read", body: `func f(x T) { _ = x.step }`, want: map[string]int{"step": 1}},
		{name: "a label, a type, and a constant of the file", body: "func f() {\nstep:\n\tfor {\n\t\tbreak step\n\t}\n}\nfunc g() { type step int; const other = step(1) }", want: map[string]int{}},
		{name: "another name", body: `func f() { steps(); run(stepped) }`, want: map[string]int{}},
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "x.go", "package p\n"+tt.body, 0)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if got := usesIn(file, "step", "step()"); !maps.Equal(got, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

// wantCalls fails for each step that is not used in exactly the given files.
func wantCalls(t *testing.T, want map[string][]string) {
	t.Helper()
	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	got := calledIn(t, names...)
	for step, places := range want {
		if !slices.Equal(got[step], places) {
			t.Errorf("%s is used in %v, want %v", step, got[step], places)
		}
	}
}

// The shared state that a plan and reconcile start from is read in one place,
// with the checks of its format and of its lineage. A second place is a check
// that the next correction reaches or does not.
func TestTheSharedStateIsReadOnce(t *testing.T) {
	wantCalls(t, map[string][]string{
		"readShared": {"plan.go", "reconcile.go"},
		// Beside readShared: where reserving asks again (reserveIn), and a
		// landing, which asks of the one transaction that it lands.
		"checkLineage": {"checkout.go", "history.go", "land.go"},
	})
	// The format is asked in readShared, and where a state is decoded to be
	// merged (package state).
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "Version != 4") != (file == "checkout.go") {
			t.Errorf("%s: the format of a state is asked in checkout.go, and there alone", file)
		}
	}
}

// engineOfAFile is a program that answers "version" as an engine does and prints
// the file state for "state pull".
func engineOfAFile(t *testing.T, state string) *engine.Dir {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "engine")
	script := "#!/bin/sh\ncase \"$1\" in\nversion) echo 'Terraform v1.6.6' ;;\nstate) cat '" + state + "' ;;\n*) exit 1 ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	shared, err := engine.Open(ctx, bin, dir)
	if err != nil {
		t.Fatal(err)
	}
	return shared
}

// What readShared refuses, and what it returns of a state that it takes.
func TestReadShared(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state")
	shared := engineOfAFile(t, file)
	planned := registry.Registry{Txs: []registry.Tx{{ID: "A", Lineage: "one"}}}
	for _, tt := range []struct {
		name, state string
		reg         registry.Registry
		refused     string // the message of the finding
		err         string
		serial      int64
		lineage     string
	}{
		{name: "a state", state: `{"version":4,"serial":7,"lineage":"one"}`, reg: planned, serial: 7, lineage: "one"},
		{name: "a state, and a registry without transactions", state: `{"version":4,"serial":1,"lineage":"two"}`, serial: 1, lineage: "two"},
		{name: "another format", state: `{"version":3,"serial":7,"lineage":"one"}`, reg: planned, refused: "State format version 3 is not supported."},
		{name: "another lineage", state: `{"version":4,"serial":7,"lineage":"two"}`, reg: planned, err: "it has another lineage than the state that transaction A was planned on"},
		{name: "no JSON", state: `{"version":4,`, err: "read the state (is the directory initialized?): the state is not valid JSON"},
		{name: "no object", state: `[]`, err: "decode the state"},
	} {
		if err := os.WriteFile(file, []byte(tt.state), 0o600); err != nil {
			t.Fatal(err)
		}
		got, refused, err := readShared(ctx, shared, tt.reg)
		switch {
		case tt.err != "":
			if err == nil || !strings.Contains(err.Error(), tt.err) || refused != nil {
				t.Errorf("%s: %v, %+v; want the error %q", tt.name, err, refused, tt.err)
			}
		case tt.refused != "":
			if err != nil || refused == nil || refused.Message != tt.refused || refused.Code != "UNSUPPORTED" || !refused.Blocking {
				t.Errorf("%s: %v, %+v", tt.name, err, refused)
			}
		default:
			if err != nil || refused != nil || string(got.data) != tt.state || got.serial != tt.serial || got.lineage != tt.lineage {
				t.Errorf("%s: %+v, %+v, %v", tt.name, got, refused, err)
			}
		}
	}
}

// The backend configuration of a checkout is read where the checkout is made,
// for every command that makes one, and in the two places that ask of a work
// tree and of a commit in which nothing runs.
func TestTheBackendOfACheckoutIsReadOnce(t *testing.T) {
	wantCalls(t, map[string][]string{
		// Beside stage: the work tree (workTree.has), and a commit that is
		// read for its backend alone (workTree.backendAt).
		"backendOf": {"backend.go", "backend.go", "checkout.go"},
	})
}

// A checkout has the backend configuration of its root module, and one whose
// block cannot be read is refused as the last step of stage, whoever asked
// for the checkout.
func TestStagingReadsTheBackend(t *testing.T) {
	repo := gitRepo(t, `
mkdir root; echo 'resource "terraform_data" "a" {}' > root/main.tf; git add -A; git commit -q -m good
git checkout -q -b named; printf 'terraform {\n backend "local" {\n  path = "x.tfstate"\n }\n}\n' > root/backend.tf; git add -A; git commit -q -m named
git checkout -q -b unread; printf 'terraform {\n backend "local" {\n  path = local.nowhere\n }\n}\n' > root/backend.tf; git add -A; git commit -q -m unread
# With something that an earlier step refuses, that step counts.
git checkout -q -b converted; printf '# $Id$\n' > root/x.tf; echo 'root/x.tf ident' > .gitattributes; git add -A; git commit -q -m converted
git checkout -q main`)
	s := staging{opt: PlanOptions{Log: io.Discard}, repo: repo, rootDir: "root", tofu: true, from: t.TempDir()}
	for tree, want := range map[string]struct {
		blocks int
		step   stagingStep
		err    string
	}{
		"main":      {},
		"named":     {blocks: 1},
		"unread":    {step: stepBackend, err: "a file from which tfbraid cannot read where the state is kept"},
		"converted": {step: stepConverted, err: convertedConfig},
	} {
		made, err := s.stage(ctx, tree, filepath.Join(t.TempDir(), "x"), "it")
		if want.err == "" {
			if err != nil || len(made.backend) != want.blocks {
				t.Errorf("%s: %+v, %v", tree, made.backend, err)
			}
			continue
		}
		var refused unsupported
		if !errors.As(err, &refused) || made.step != want.step || !strings.Contains(err.Error(), want.err) || made.backend != nil {
			t.Errorf("%s: step %d, %v; want step %d, %q", tree, made.step, err, want.step, want.err)
		}
	}
}

// private is privateApart for an engine that runs in the job.
func private(ctx context.Context, binary, root, workspace string, state []byte, from selections) (dir *engine.Dir, strange []string, err error) {
	return privateApart(ctx, nil, binary, root, workspace, state, from)
}

// A checkout becomes a private workspace in one place, start, which runs init
// and then reads the configuration with the checks that stand before
// something of a module runs. A command that did the two steps itself could
// leave the second one out.
func TestACheckoutIsStartedOnce(t *testing.T) {
	wantCalls(t, map[string][]string{
		"privateApart": {"checkout.go"},
		"load":         {"checkout.go", "settings.go"}, // applications.load, which is stage and start
		// An engine that runs apart from the job is opened in privateApart alone.
		"OpenIsolated": {"plan.go"},
	})
}

// How an engine is kept apart in a checkout is said in start alone.
func TestEnginesAreSetApartOnce(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "engine.Isolated{") != (file == "checkout.go") {
			t.Errorf("%s: a checkout is given to an engine that is run apart in checkout.go, and there alone", file)
		}
	}
}

// The refresh of reconcile shares with an apply and a rollback how a
// reservation is held and how what was written is committed, and nothing
// else: it has no plan to approve, no journal, and no record of writes. Each
// of the shared steps is one function, and these are the places that call it.
func TestAReservationIsHeldAndCommittedInOneWay(t *testing.T) {
	wantCalls(t, map[string][]string{
		"holderOf": {"apply.go"}, "keepAlive": {"apply.go"}, // in hold
		"hold": {"reconcile.go", "reserved.go"},
		// Every one of them reserves by the same step in the registry.
		"reserveIn": {"apply.go", "reconcile.go", "rollback.go"},
		// Beside the two: recover, which commits what it read again, and the
		// state that an apply kept.
		"commit()": {"reconcile.go", "recover.go", "recover.go", "reserved.go"},
		// The refresh is no apply: it takes none of its steps.
		"reserveOrQueue": {"apply.go", "rollback.go"},
	})
}

// The answer that a plan is not the approved one is made in approval.go, for
// a plan (mayApply) and for a head that is no commit (unnamedCommit), and
// taken back there for a repair that has nothing left to write
// (nothingToApprove). Elsewhere it is only counted, where an attempt is
// measured. Who made or dropped the finding in another place would not see
// what is changed here.
func TestTheAnswerToAnotherPlanIsInOnePlace(t *testing.T) {
	want := map[string]int{"approval.go": 3, "attempt.go": 1}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(data), `"PLAN_CHANGED"`); n != want[file] {
			t.Errorf("%s names the finding %d times, want %d", file, n, want[file])
		}
	}
	wantCalls(t, map[string][]string{
		"mayApply": {"apply.go", "rollback.go"}, "askAgain": {"approval.go"},
		"nothingToApprove": {"reconcile.go"}, "unnamedCommit": {"approval.go", "plan.go"},
	})
}

// A repair whose plan writes nothing has nothing to approve: the report of
// its apply is that of a run with nothing to do. With a write, the question
// stays as the apply asked it.
func TestARepairWithNothingLeftAsksForNoApproval(t *testing.T) {
	opt := ApplyOptions{PlanOptions: PlanOptions{Log: io.Discard}}
	asked := func(writes ...report.Write) report.Report {
		rep := report.Report{Result: report.OK, Writes: writes, Transaction: &report.Transaction{ID: "R", Kind: "repair", Status: "PLANNED"}}
		rep.Findings = []report.Finding{{Code: "CONFIG_DRIFT"}}
		if opt.mayApply(&rep, opt.measure(), &prepared{}, registry.Tx{Kind: "repair", PlanDigest: "sha256:this"}, "sha256:other", false) {
			t.Fatal("a plan with another digest may be applied")
		}
		nothingToApprove(&rep)
		return rep
	}
	if rep := asked(); rep.Result != report.OK || rep.Transaction != nil || len(rep.Findings) != 1 || rep.Findings[0].Code != "CONFIG_DRIFT" {
		t.Errorf("nothing to write: %+v", rep)
	}
	if rep := asked(report.Write{Address: "t.a", Action: "update"}); rep.Result != report.Blocked || rep.Transaction == nil ||
		len(rep.Findings) != 2 || rep.Findings[1].Code != "PLAN_CHANGED" {
		t.Errorf("a write: %+v", rep)
	}
}

// Whatever kind of transaction waits for an approval, and whether a digest of
// another plan was given or none, the answer says that nothing was reserved
// or applied: what to do next depends on it.
func TestEveryAnswerToAnotherPlanSaysThatNothingWasDone(t *testing.T) {
	for _, kind := range []string{"change", "rollback", "repair"} {
		for _, given := range []bool{false, true} {
			text := askAgain(kind, given)
			if !strings.Contains(text, "reserved or applied") {
				t.Errorf("%s, a digest given: %t: %s", kind, given, text)
			}
			if given && !strings.Contains(text, "not the one that was approved") {
				t.Errorf("%s: %s", kind, text)
			}
		}
	}
}
