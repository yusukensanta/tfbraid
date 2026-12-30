package tx

import (
	"io"
	"slices"
	"sync/atomic"

	"github.com/yusukensanta/tfbraid/internal/report"
)

// leftWithoutActions counts the findings that finish had to give a next
// action. It stays at zero: each such finding is an error in this package,
// and the tests of the package fail if any of them counted one (TestMain).
var leftWithoutActions atomic.Int64

// finish is the last thing that happens to a report of this package: every
// exported function that returns one defers it, and a test reads the source
// for one that does not. It makes sure of what the findings are made to
// have, whoever made them and by whatever path: a finding that blocks says
// what to do next (DESIGN.md 13.11).
//
// A finding that blocks without a next action gets ask_human. Nothing says
// what a program could do, so a person looks; a program that reads the
// report is not left with a refusal and nothing to go on. That is the answer
// for an error of tfbraid, and the log says so. It is not how a finding gets
// its actions: the functions that make findings name them, a test reads the
// source for a literal without any, and this covers what that test cannot
// see, such as actions that are filtered down to none or come from a
// function that returns nothing.
func finish(rep *report.Report, log io.Writer) {
	var n int
	rep.Findings, n = withNextActions(rep.Findings, PlanOptions{Log: log}.logf)
	leftWithoutActions.Add(int64(n))
}

// withNextActions returns the findings with ask_human for each one that
// blocks and has no next action, and how many those were. The list that it
// was given is not written to.
func withNextActions(findings []report.Finding, logf func(format string, args ...any)) ([]report.Finding, int) {
	n := 0
	for i, f := range findings {
		if !f.Blocking || len(f.NextActions) > 0 {
			continue
		}
		if n == 0 {
			findings = slices.Clone(findings)
		}
		n++
		findings[i].NextActions = askHuman()
		logf("warning: the finding %s blocks and named nothing to do next, which is an error of tfbraid: please report it. "+
			"The report has ask_human for it: a person reads the finding", f.Code)
	}
	return findings, n
}
