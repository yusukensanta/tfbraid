package tx

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// An apply that is given no approval is a question, as the first run of a
// rollback is: it plans, and answers blocked with the commit and the digest
// to approve, and with the apply that such an approval allows. Nothing is
// reserved, written, or counted as an attempt.
func TestApplyWithoutAnApprovalAsksForOne(t *testing.T) {
	f := newApplyFixture(t)
	planned := f.plan("d", f.c)
	before := f.raw()
	opt := f.options("d") // the head is a branch: no approval binds a commit yet
	opt.AutoApprove = false
	rep := f.apply(opt)
	if rep.Result != report.Blocked || rep.ExitCode() != 3 || rep.Transaction == nil || rep.Transaction.Status != "PLANNED" ||
		rep.Transaction.PlanDigest != planned.Transaction.PlanDigest || rep.HeadSHA != f.sha("d") || len(rep.Writes) != 1 {
		t.Fatalf("%+v, transaction %+v", rep, rep.Transaction)
	}
	asked := finding(rep, "PLAN_CHANGED")
	want := []string{"tfbraid", "apply", "-head", f.sha("d"), "-digest", planned.Transaction.PlanDigest}
	if !asked.Blocking || len(rep.Findings) != 1 || len(asked.NextActions) != 1 || asked.NextActions[0].Action != "reapprove" ||
		!slices.Equal(asked.NextActions[0].Command, want) || !slices.Equal(rep.ApplyCommand, want) || !slices.Equal(planned.ApplyCommand, want) {
		t.Errorf("findings %+v, apply command %v, of the plan %v", rep.Findings, rep.ApplyCommand, planned.ApplyCommand)
	}
	if !strings.Contains(asked.Message, "given no approval") || !strings.Contains(asked.Message, "nothing is reserved or applied") ||
		strings.Contains(asked.Message, "not the one that was approved") {
		t.Errorf("message: %s", asked.Message)
	}
	// It has what the report of a plan has about types without a rule, and no
	// time before which the apply is not worth running: nothing is waited for.
	if doc, err := json.Marshal(rep); err != nil || strings.Contains(string(doc), "not_before") ||
		!slices.Equal(rep.TypesWithoutRule, []string{"terraform_data"}) || !slices.Equal(planned.TypesWithoutRule, rep.TypesWithoutRule) {
		t.Errorf("types without a rule %q, of the plan %q, %v: %s", rep.TypesWithoutRule, planned.TypesWithoutRule, err, doc)
	}
	if md := rep.Markdown(); !strings.Contains(md, "```\n"+strings.Join(want, " ")+"\n```") {
		t.Errorf("comment:\n%s", md)
	}
	reg, _, err := f.c.Load(ctx)
	if err != nil || len(reg.Txs) != 0 || len(reg.Tickets) != 0 || f.raw() != before || len(f.attempts()) != 0 {
		t.Errorf("an apply without an approval did something: %+v, %v, attempts %+v", reg, err, f.attempts())
	}

	// With -wait it is the same answer, at once: nothing queues.
	opt.Wait = 200 * time.Millisecond
	if again := f.apply(opt); again.Result != report.Blocked || findingsOf(again) != findingsOf(rep) || len(f.txs()) != 0 {
		t.Errorf("with a wait: %+v", again)
	}
	opt.Wait = 0
	if reg, _, _ := f.c.Load(ctx); len(reg.Tickets) != 0 {
		t.Errorf("tickets left: %+v", reg.Tickets)
	}

	// Another digest is what it was: a plan that changed, with no command to
	// run for it.
	other := opt
	other.Head, other.Digest = f.sha("d"), "sha256:"+strings.Repeat("0", 64)
	if rep := f.apply(other); rep.Result != report.Blocked || len(finding(rep, "PLAN_CHANGED").NextActions[0].Command) != 0 || len(rep.ApplyCommand) != 0 ||
		!strings.Contains(finding(rep, "PLAN_CHANGED").Message, "not the one that was approved") || f.raw() != before {
		t.Errorf("another digest: %+v", rep)
	}

	// A change with nothing to do has nothing to approve, and its plan has no
	// digest either.
	f.branch("docs", map[string]string{"notes.tf": "# only a comment"})
	nothing := f.options("docs")
	nothing.AutoApprove = false
	if rep := f.apply(nothing); rep.Result != report.OK || rep.Transaction != nil || len(rep.Findings) != 0 || len(rep.ApplyCommand) != 0 || len(f.txs()) != 0 {
		t.Errorf("nothing to do: %+v", rep)
	}

	// The command of the answer is the approval: its commit and its digest.
	approved := opt
	approved.Head, approved.Digest = asked.NextActions[0].Command[3], asked.NextActions[0].Command[5]
	if rep := f.apply(approved); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || !strings.Contains(f.state(), "d=d1") {
		t.Errorf("the approved apply: %+v", rep)
	}
}

// A digest and AutoApprove together are refused by every command that
// applies, before anything is read or planned.
func TestDigestAndAutoApproveExcludeEachOther(t *testing.T) {
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	dir, digest := t.TempDir(), "sha256:"+strings.Repeat("0", 64) // no repository: nothing gets that far
	for name, run := range map[string]func() (report.Report, error){
		"apply": func() (report.Report, error) {
			return Apply(ctx, ApplyOptions{PlanOptions: PlanOptions{Dir: dir, Base: "main", Head: "HEAD", Coordinator: c}, Digest: digest, AutoApprove: true})
		},
		"rollback": func() (report.Report, error) {
			return Rollback(ctx, RollbackOptions{Dir: dir, Base: "main", Coordinator: c, TxID: "x", Digest: digest, AutoApprove: true})
		},
		"reconcile": func() (report.Report, error) {
			return Reconcile(ctx, ReconcileOptions{Dir: dir, Coordinator: c, Apply: true, Digest: digest, AutoApprove: true})
		},
	} {
		if _, err := run(); !errors.Is(err, ErrDigestAndAuto) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if reg, _, err := c.Load(ctx); err != nil || len(reg.Txs) != 0 {
		t.Errorf("%+v, %v", reg, err)
	}
}

// The published example of that answer says what the code says.
func TestExampleOfAnApplyWithoutAnApproval(t *testing.T) {
	data, err := os.ReadFile("../../docs/spec/examples/apply-not-approved.json")
	if err != nil {
		t.Fatal(err)
	}
	var rep report.Report
	if err := json.Unmarshal(data, &rep); err != nil {
		t.Fatal(err)
	}
	asked := finding(rep, "PLAN_CHANGED")
	want := approvedBy(rep.HeadSHA, rep.Transaction.PlanDigest, nil)
	if rep.Command != "apply" || rep.Result != report.Blocked || rep.Transaction.Status != "PLANNED" || asked.Message != askAgain("change", false) ||
		!slices.Equal(rep.ApplyCommand, want) || len(asked.NextActions) != 1 || !slices.Equal(asked.NextActions[0].Command, want) ||
		!slices.Equal(rep.TypesWithoutRule, []string{"terraform_data"}) {
		t.Errorf("%+v", rep)
	}
	// The losses that a plan accepts are part of what is approved.
	if got := approvedBy("c", "sha256:d", []string{"a.b", "c.d"}); !slices.Equal(got, []string{"tfbraid", "apply", "-head", "c", "-digest", "sha256:d", "-accept-loss", "a.b", "-accept-loss", "c.d"}) {
		t.Errorf("%v", got)
	}
}
