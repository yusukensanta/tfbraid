package tx

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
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

// calledIn returns, for each of the names, the files of the package that call
// a function or a method of that name, once for each call, sorted. A name
// with "()" stands for the function alone, where methods have the name as
// well. Test files do not count.
func calledIn(t *testing.T, names ...string) map[string][]string {
	t.Helper()
	got := map[string][]string{}
	pkgs, err := parser.ParseDir(token.NewFileSet(), ".", func(info fs.FileInfo) bool { return !strings.HasSuffix(info.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range pkgs {
		for name, file := range pkg.Files {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				called := ""
				switch f := call.Fun.(type) {
				case *ast.Ident:
					called = f.Name
					if slices.Contains(names, called+"()") {
						got[called+"()"] = append(got[called+"()"], name)
					}
				case *ast.SelectorExpr:
					called = f.Sel.Name
				}
				if slices.Contains(names, called) {
					got[called] = append(got[called], name)
				}
				return true
			})
		}
	}
	for _, in := range got {
		slices.Sort(in)
	}
	return got
}

// wantCalls fails for each step that is not called in exactly the given files.
func wantCalls(t *testing.T, want map[string][]string) {
	t.Helper()
	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	got := calledIn(t, names...)
	for step, places := range want {
		if !slices.Equal(got[step], places) {
			t.Errorf("%s is called in %v, want %v", step, got[step], places)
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
