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
	"time"

	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// extract writes the files of a checkout, for the tests of the filters.
func (opt PlanOptions) extract(ctx context.Context, repo, tree, dest, what string) (conversions, error) {
	files, _, err := opt.extractWithLineEnds(ctx, repo, tree, dest, what)
	return files, err
}

// Each step of a checkout is taken in checkout.go alone, and so are the step
// by which a transaction reserves and the answer that a plan is not the
// approved one in their places. A second place is a step that the next
// correction reaches or does not.
func TestTheStepsOfACheckoutAreWrittenOnce(t *testing.T) {
	want := map[string][]string{
		"extractWithLineEnds": {"checkout.go"}, "stagedRoot": {"checkout.go"}, "supported": {"checkout.go"},
		"configuration": {"checkout.go", "checkout.go"}, // before init and after it
		"readsPointer":  {"checkout.go", "checkout.go"},
		// Beside readsPointer: a look without an init, and a landing, which
		// plans in the work tree and makes no checkout.
		"lfsPointerRead": {"checkout.go", "earlier.go", "lfs.go"},
		// Beside the checkouts: the inputs of a plan are copied once for its two
		// sides, and a commit is asked for its backend alone, for which nothing runs.
		"copyInputs": {"backend.go", "checkout.go", "plan.go"},
		// Every transaction that writes to the shared state reserves in one step.
		"reserveAndForget": {"history.go"}, "reserveIn": {"apply.go", "reconcile.go", "rollback.go"},
		"mayApply": {"apply.go", "rollback.go"},
	}
	got, answers := map[string][]string{}, []string{}
	files := token.NewFileSet()
	pkgs, err := parser.ParseDir(files, ".", func(info fs.FileInfo) bool { return !strings.HasSuffix(info.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range pkgs {
		for name, file := range pkg.Files {
			ast.Inspect(file, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					called := ""
					switch f := n.Fun.(type) {
					case *ast.Ident:
						called = f.Name
					case *ast.SelectorExpr:
						called = f.Sel.Name
					}
					if want[called] != nil {
						got[called] = append(got[called], name)
					}
				case *ast.KeyValueExpr:
					if text, ok := n.Value.(*ast.BasicLit); ok && text.Value == `"PLAN_CHANGED"` {
						answers = append(answers, name)
					}
				}
				return true
			})
		}
	}
	for step, places := range want {
		slices.Sort(got[step])
		if !slices.Equal(got[step], places) {
			t.Errorf("%s is called in %v, want %v", step, got[step], places)
		}
	}
	// Of a plan (mayApply), and of a head that is no commit (unnamedCommit).
	if !slices.Equal(answers, []string{"approval.go", "approval.go"}) {
		t.Errorf("PLAN_CHANGED is answered in %v", answers)
	}
}

// The steps are taken in one order, and the one that ends with an error is
// named, by which recover says what is left to do.
func TestStagingSaysWhichStepFailed(t *testing.T) {
	repo := gitRepo(t, `
mkdir root; echo 'resource "terraform_data" "a" {}' > root/main.tf; echo x > outside; git add -A; git commit -q -m good
branch() { git checkout -q -b "$1" main; }
end() { git add -A; git commit -q -m change; }
branch none; git rm -q -r root; end
branch link; git mv root other; ln -s other root; end
branch reserved; echo '{}' > root/terraform.tfstate; end
branch override; printf 'terraform {\n backend "local" {}\n}\n' > root/x_override.tf; end
branch pointer; printf '`+strings.ReplaceAll(pointerTo("x"), "\n", `\n`)+`' > root/data.txt; echo 'output "o" { value = file("${path.module}/data.txt") }' > root/o.tf; end
branch taken; echo x > root/given.txt; end
branch converted; printf '# $Id$\n' > root/x.tf; echo 'root/x.tf ident' > .gitattributes; end
# One that only the look after init sees: init has recorded the module.
branch module; mkdir root/m; printf '# $Id$\n' > root/m/x.tf; echo 'root/m/x.tf ident' > .gitattributes; printf 'module "m" {\n source = "./m"\n}\n' > root/m.tf; end
# With more than one of them, the first step counts.
branch pointer-converted; git reset -q --hard pointer; printf '# $Id$\n' > root/x.tf; echo 'root/x.tf ident' > .gitattributes; end
branch override-pointer; git reset -q --hard pointer; printf 'terraform {\n backend "local" {}\n}\n' > root/x_override.tf; end
branch several; echo '{}' > root/terraform.tfstate; printf 'terraform {\n backend "local" {}\n}\n' > root/x_override.tf; end
git checkout -q main`)
	from := t.TempDir()
	if err := os.WriteFile(filepath.Join(from, "given.txt"), []byte("given"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		tree          string
		pointersFirst bool
		step          stagingStep
		refused       bool // as what tfbraid does not support, which becomes a finding
		err           string
	}{
		{tree: "main", err: ""},
		{tree: "nowhere", step: stepFiles, err: "nowhere"},
		{tree: "none", step: stepRoot, err: "no such file"},
		{tree: "link", step: stepRoot, refused: true, err: "symbolic link"},
		{tree: "reserved", step: stepRoot, refused: true, err: "a name in the root module"},
		{tree: "taken", step: stepInputs, err: "given.txt"},
		{tree: "override", step: stepSupported, refused: true, err: "an override file"},
		{tree: "several", step: stepRoot, refused: true, err: "a name in the root module"},
		{tree: "converted", step: stepConverted, refused: true, err: convertedConfig},
		{tree: "override-pointer", pointersFirst: true, step: stepSupported, refused: true, err: "an override file"},
		{tree: "pointer-converted", pointersFirst: true, step: stepPointers, refused: true, err: pointerRead},
		{tree: "module", err: ""},
		{tree: "pointer", err: ""}, // the look after init finds it
		{tree: "pointer", pointersFirst: true, step: stepPointers, refused: true, err: pointerRead},
	} {
		s := staging{opt: PlanOptions{Log: io.Discard, LeaveLFS: []string{"root/data.txt"}}, repo: repo, rootDir: "root", tofu: true, from: from, inputs: []string{"given.txt"}, pointersFirst: tt.pointersFirst}
		checkout := filepath.Join(t.TempDir(), "x")
		made, err := s.stage(context.Background(), tt.tree, checkout, "it")
		if tt.err == "" {
			if err != nil {
				t.Errorf("%s: %v", tt.tree, err)
			}
			if data, err := os.ReadFile(filepath.Join(checkout, "root", "given.txt")); string(data) != "given" {
				t.Errorf("%s: the input is not there: %v", tt.tree, err)
			}
			if tt.tree == "module" { // what init leaves
				record := `{"Modules":[{"Key":"","Source":"","Dir":"."},{"Key":"m","Source":"./m","Dir":"m"}]}`
				if err := errors.Join(os.MkdirAll(filepath.Join(checkout, "root/.terraform/modules"), 0o700),
					os.WriteFile(filepath.Join(checkout, "root/.terraform/modules/modules.json"), []byte(record), 0o600)); err != nil {
					t.Fatal(err)
				}
			}
			cfg, step, err := s.load(checkout, made.converted)
			at, is := map[string]stagingStep{"pointer": stepPointers, "module": stepConverted}[tt.tree]
			if is != errors.As(err, new(unsupported)) || is && step != at || !is && (err != nil || len(cfg) != 1) {
				t.Errorf("%s, loaded: %v, step %d, %v", tt.tree, cfg, step, err)
			}
			continue
		}
		if err == nil || made.step != tt.step || !strings.Contains(err.Error(), tt.err) || errors.As(err, new(unsupported)) != tt.refused ||
			errors.Is(err, fs.ErrNotExist) != (tt.tree == "none") {
			t.Errorf("%s: step %d, %v; want step %d, %q", tt.tree, made.step, err, tt.step, tt.err)
		}
	}
}

// Each kind of transaction asks for an approval in its own words, and says
// whether there was one for another plan.
func TestWhatAPlanWithoutApprovalSays(t *testing.T) {
	for _, tt := range []struct {
		kind, digest, says string
		auto, approved     bool
		nothing, command   bool // nothing is claimed; the next action has the apply
	}{
		{kind: "change", digest: "sha256:other", says: "approve its commit and its digest together"},
		{kind: "change", says: "The change is planned, and nothing is reserved or applied: the apply was given no approval", command: true},
		{kind: "change", nothing: true, approved: true}, // nothing to approve
		{kind: "change", digest: "sha256:other", nothing: true, says: "The plan is not the one that was approved"},
		{kind: "rollback", nothing: true, says: "The rollback is planned"},
		{kind: "repair", nothing: true, says: "The repair is planned"}, // reconcile takes it back (nothingToApprove)
		{kind: "rollback", digest: "sha256:other", says: "The plan of the rollback is not the one"},
		{kind: "rollback", says: "The rollback is planned"},
		{kind: "repair", digest: "sha256:other", says: "The plan of the repair is not the one"},
		{kind: "repair", says: "The repair is planned"},
		{kind: "change", digest: "sha256:this", approved: true},
		{kind: "rollback", digest: "sha256:other", auto: true, approved: true},
	} {
		opt := ApplyOptions{PlanOptions: PlanOptions{Log: io.Discard}}
		rep, m := report.Report{Result: report.OK}, opt.measure()
		rep.HeadSHA = "c0ffee"
		tx := registry.Tx{Kind: tt.kind, PlanDigest: "sha256:this"}
		if !tt.nothing {
			tx.Claims = []footprint.Claim{{Key: footprint.Addr("t.a"), Mode: footprint.Write}}
		}
		got := opt.mayApply(&rep, m, &prepared{}, tx, tt.digest, tt.auto)
		if got != tt.approved || got != (len(rep.Findings) == 0) || got != (rep.Result == report.OK) {
			t.Errorf("%+v: %t, %+v", tt, got, rep)
		}
		// Only an apply that was given no word has the apply to run, in the
		// report and as the command of the one next action.
		command := []string(nil)
		if tt.command {
			command = []string{"tfbraid", "apply", "-head", "c0ffee", "-digest", "sha256:this"}
		}
		if !slices.Equal(rep.ApplyCommand, command) || !got && (len(rep.Findings[0].NextActions) != 1 || rep.Findings[0].NextActions[0].Action != "reapprove" ||
			!slices.Equal(rep.Findings[0].NextActions[0].Command, command)) {
			t.Errorf("%+v: the apply %v, findings %+v", tt, rep.ApplyCommand, rep.Findings)
		}
		if !got && (rep.Result != report.Blocked || !rep.Findings[0].Blocking || !strings.Contains(rep.Findings[0].Message, tt.says)) {
			t.Errorf("%+v: %+v", tt, rep)
		}
	}
}

// Who does not wait, as the refresh of reconcile, leaves no place in the queue
// where it is refused: nobody would come for it. And the registry has to be of
// the state that the plan was made on.
func TestReservingInOneStep(t *testing.T) {
	claims := []footprint.Claim{{Key: footprint.Addr("t.a"), Mode: footprint.Write}}
	actor := registry.Actor{Kind: "system", Name: "t"}
	opt := ApplyOptions{Registry: registry.DefaultOptions()}
	reg, d, err := opt.reserveIn(registry.Registry{}, registry.Tx{ID: "A", Kind: "change", Lineage: "one", Actor: actor, Claims: claims}, registry.Reserve)
	if err != nil || d.Outcome != registry.Granted {
		t.Fatalf("%+v %v", d, err)
	}
	other := registry.Tx{ID: "B", Kind: "repair", Lineage: "one", Actor: actor, Claims: claims}
	for wait, tickets := range map[time.Duration]int{0: 0, time.Minute: 1} {
		opt.Wait = wait
		if next, d, err := opt.reserveIn(reg, other, registry.Reserve); err != nil || d.Outcome != registry.Blocked || len(next.Tickets) != tickets {
			t.Errorf("wait %s: %+v, %d places, %v", wait, d, len(next.Tickets), err)
		}
	}
	other.Lineage = "another"
	if next, _, err := opt.reserveIn(reg, other, registry.Reserve); err == nil || len(next.Tickets) != 0 || len(next.Txs) != 1 {
		t.Errorf("a registry of another state: %+v, %v", next, err)
	}
}
