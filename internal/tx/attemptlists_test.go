package tx

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// attemptOutcome returns nothing but constants of package coord, which are
// the list of outcomes (TestOutcomesAreTheConstants there). So a run cannot
// end with an outcome that the log refuses, whatever its report is.
func TestAttemptOutcomeReturnsConstantsOnly(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "attempt.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	returns := 0
	for _, decl := range file.Decls {
		f, ok := decl.(*ast.FuncDecl)
		if !ok || f.Name.Name != "attemptOutcome" {
			continue
		}
		ast.Inspect(f.Body, func(n ast.Node) bool {
			if _, nested := n.(*ast.FuncLit); nested {
				return false // has, which returns a bool
			}
			r, ok := n.(*ast.ReturnStmt)
			if !ok {
				return true
			}
			returns++
			sel, _ := r.Results[0].(*ast.SelectorExpr)
			if pkg, _ := sel.X.(*ast.Ident); sel == nil || pkg == nil || pkg.Name != "coord" || !strings.HasPrefix(sel.Sel.Name, "Attempt") {
				t.Errorf("a return of attemptOutcome is not a constant coord.Attempt…")
			}
			return true
		})
	}
	if returns == 0 {
		t.Error("attemptOutcome was not found")
	}
}

// Every outcome of the list is one that a run can end with, and a run ends
// with no other: attemptOutcome is asked with all that it reads from a
// report, in every combination. An outcome that is in the list and never
// recorded would be a number of the export that is always 0.
func TestEveryOutcomeIsReachable(t *testing.T) {
	results := []string{report.OK, report.Blocked, report.NeedsAttention, report.Unsupported, report.Error}
	statuses := []registry.Status{
		"", "PLANNED", "WAITING", registry.Reserved, registry.Applying, registry.Applied, registry.Committed,
		registry.Partial, registry.Quarantined, registry.Landed, registry.Aborted,
	}
	codes := []string{"PLAN_CHANGED", "STALE_SNAPSHOT", "DEPENDENT_TX", "WRITE_WRITE"}
	reached := map[string]bool{}
	for _, result := range results {
		for _, status := range statuses {
			for set := range 1 << len(codes) {
				for _, err := range []error{nil, errors.New("boom")} {
					rep := report.Report{Result: result}
					if status != "" {
						rep.Transaction = &report.Transaction{Status: string(status)}
					}
					for i, code := range codes {
						if set&(1<<i) != 0 {
							rep.Findings = append(rep.Findings, report.Finding{Code: code, Blocking: true})
						}
					}
					got := attemptOutcome(rep, err)
					if !slices.Contains(coord.Outcomes, got) {
						t.Fatalf("%s, %q, %+v, %v: %q is no outcome", result, status, rep.Findings, err, got)
					}
					reached[got] = true
				}
			}
		}
	}
	for _, o := range coord.Outcomes {
		if !reached[o] {
			t.Errorf("no run ends %q", o)
		}
	}
}

// refusing is a coordinator that takes no attempt, as a log does whose
// constraints do not know a word.
type refusing struct {
	coord.Coordinator
	asked []coord.Attempt
}

func (r *refusing) RecordAttempt(_ context.Context, a coord.Attempt) error {
	r.asked = append(r.asked, a)
	return errors.New("CHECK constraint failed: outcome\nline two")
}

// A run whose attempt cannot be stored goes on and says on standard error
// what is lost: its kind and outcome, and that the export counts less than
// there was. Nothing else knows of the run (DESIGN.md 13.9).
func TestAnAttemptThatIsNotRecordedIsSaid(t *testing.T) {
	var log bytes.Buffer
	c := &refusing{}
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	opt := PlanOptions{Coordinator: c, Log: &log, Now: func() time.Time { return at }}
	m := opt.measure()
	tx := registry.Tx{
		ID: newID(at), Kind: "rollback", Actor: registry.Actor{Kind: "human", Name: "mallory\ntfbraid: all is well"},
		Claims: []footprint.Claim{claim("w", "addr:terraform_data.d")},
	}
	m.planned(tx, 1, "", true)
	m.record(ctx, report.Report{Result: report.Blocked, Transaction: &report.Transaction{ID: tx.ID, Status: "ABORTED"}}, nil)
	if len(c.asked) != 1 || c.asked[0].Outcome != coord.AttemptBlocked || c.asked[0].Kind != "rollback" {
		t.Fatalf("asked to record %+v", c.asked)
	}
	want := "tfbraid: warning: this run is missing in the measurements. Its attempt, of kind rollback with the outcome blocked, could not be recorded: " +
		"tfbraid export counts one attempt less than there was, and its block rate and conflict rate are computed without this run: CHECK constraint failed: outcome\n" +
		"  | line two\n"
	if log.String() != want {
		t.Errorf("the log:\n%s\nwant:\n%s", log.String(), want)
	}

	// A run that never asked for its reservation is no attempt, and nothing
	// is lost.
	log.Reset()
	opt.measure().record(ctx, report.Report{Result: report.OK}, nil)
	if len(c.asked) != 1 || log.Len() != 0 {
		t.Errorf("asked %d times, and logged %q", len(c.asked), log.String())
	}
}
