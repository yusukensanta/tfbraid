package tx

import (
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// A change whose own earlier commit was applied and holds what it writes is
// not told to wait for itself. What else is in the way is waited for.
func TestRefusedByItsOwnTransaction(t *testing.T) {
	const queue, topic = "aws_sqs_queue.jobs", "aws_sns_topic.alerts"
	own, other := otherTx("OWN", onAddress(queue)), otherTx("OTHER", onAddress(topic))
	own.PRRef, other.PRRef = "o/r#7", "o/r#8"
	mine := []footprint.Claim{onAddress(queue), onAddress(topic)}
	opt := PlanOptions{PRRef: "o/r#7"}
	// refused leaves what is in the way as APPLYING.
	committed := func(d registry.Decision) registry.Decision {
		for i := range d.Blockers {
			d.Blockers[i].Status = registry.Committed
		}
		return d
	}

	got := opt.refusedBy(committed(refused(t, mine, own)), writing(queue, topic), builtinShown(t))
	if len(got) != 1 || len(got[0].NextActions) != 1 || got[0].NextActions[0].Action != "ask_human" {
		t.Fatalf("%+v", got)
	}
	for _, text := range []string{"tfbraid land -unmerged OWN", "tfbraid rollback OWN", "is of this pull request", "nothing holds those resources"} {
		if !strings.Contains(got[0].Message, text) {
			t.Errorf("the message lacks %q: %s", text, got[0].Message)
		}
	}
	got = opt.refusedBy(committed(refused(t, mine, own, other)), writing(queue, topic), builtinShown(t))
	if len(got) != 1 || got[0].NextActions[0].Action != "ask_human" || !slices.ContainsFunc(got[0].NextActions, func(a report.Action) bool {
		return a.Action == "wait" && slices.Equal(a.AfterTx, []string{"OTHER"})
	}) {
		t.Errorf("beside another transaction: %+v", got)
	}
	// Another pull request, and one that still runs, are waited for.
	for name, d := range map[string]registry.Decision{"another": committed(refused(t, mine, other)), "running": refused(t, mine, own)} {
		got = opt.refusedBy(d, writing(queue, topic), builtinShown(t))
		if len(got) != 1 || strings.Contains(got[0].Message, "this pull request:") || got[0].NextActions[len(got[0].NextActions)-1].Action != "wait" {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// What the finding says works: the earlier transaction is landed with
// -unmerged, and the newer commit is applied on what it left.
func TestApplyAfterItsOwnTransactionIsLanded(t *testing.T) {
	f := newApplyFixture(t)
	first := f.apply(f.options("d")).Transaction.ID
	f.run(f.repo, "git", "checkout", "-q", "d")
	f.commit(map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d2" }`})
	f.run(f.repo, "git", "checkout", "-q", "main")
	rep := f.apply(f.options("d"))
	if rep.Result != report.Blocked || !strings.Contains(finding(rep, "WRITE_WRITE").Message, "tfbraid land -unmerged "+first) {
		t.Fatalf("%+v", rep.Findings)
	}
	f.land(LandOptions{TxID: first, Unmerged: true})
	if rep := f.apply(f.options("d")); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || !strings.Contains(f.state(), "d=d2") {
		t.Fatalf("%+v; %s", rep.Findings, f.state())
	}
}

// A rollback that is PARTIAL and has nothing left to do stays PARTIAL, and its
// log names what ends it, which does.
func TestRollbackWithNothingLeftIsEndedByAWord(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("n", map[string]string{"n.tf": `resource "terraform_data" "n" { input = "n1" }`})
	x := f.appliedAndLanded("n")
	main := strings.TrimSpace(f.run(f.repo, "git", "rev-parse", "main"))
	logTx(t, f.c, registry.Tx{ID: "RB", Kind: "rollback", Reverts: x, BaseSHA: main, HeadSHA: main, Claims: []footprint.Claim{claim("w", "addr:terraform_data.n")}}, toPartial...)
	// Its first run did all of it: n is gone, from the base branch as well.
	f.commit(map[string]string{"n.tf": ""})
	f.run(f.root, f.bin, "apply", "-auto-approve")
	var log strings.Builder
	opt := f.rollbackOptions(x)
	opt.Log = &log
	rep := f.rollback(opt)
	if rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.ID != "RB" || rep.Transaction.Status != "PARTIAL" ||
		!strings.Contains(log.String(), "nothing is left to do for the rollback RB: land it with -unfinished") {
		t.Fatalf("%+v; log %s", rep, log.String())
	}
	f.land(LandOptions{TxID: "RB", Unfinished: true})
}
