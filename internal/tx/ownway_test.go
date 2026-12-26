package tx

import (
	"regexp"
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
	for _, text := range []string{"tfbraid land -unmerged -base origin/main OWN", "tfbraid rollback -base origin/main OWN", "is of this pull request", "nothing holds those resources"} {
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
	if rep.Result != report.Blocked || !strings.Contains(finding(rep, "WRITE_WRITE").Message, "tfbraid land -unmerged -base origin/main "+first) {
		t.Fatalf("%+v", rep.Findings)
	}
	f.land(LandOptions{TxID: first, Unmerged: true, Base: "main"})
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
		!strings.Contains(log.String(), "nothing is left to do for the rollback RB: land it with -unfinished and -base origin/main") {
		t.Fatalf("%+v; log %s", rep, log.String())
	}
	f.land(LandOptions{TxID: "RB", Unfinished: true})
}

// commandsOf returns the commands of tfbraid that a message quotes, as argv
// without the name of the program.
func commandsOf(message string) [][]string {
	var out [][]string
	for _, m := range regexp.MustCompile(`"tfbraid ([^"]+)"`).FindAllStringSubmatch(message, -1) {
		out = append(out, strings.Fields(m[1]))
	}
	return out
}

// Both ways out of a change that is in its own way, word for word, in the
// checkout of the pull request, which is where the message is read. After
// either, the new commit is applied, and so is another pull request: the
// landing has recorded the base branch and not the checkout.
func TestTheWaysOutOfItsOwnTransaction(t *testing.T) {
	engineBinary(t)
	for _, way := range []string{"land", "rollback"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			f := newStaleFixture(t, mergedCase())
			f.apply(f.options("pr-a"))
			f.dev.run(f.dev.repo, "git", "checkout", "-q", "pr-a")
			f.dev.commit(map[string]string{"a.tf": staleResource("a", "a2")})
			f.dev.run(f.dev.repo, "git", "push", "-q", "origin", "pr-a")
			f.ci.run(f.ci.repo, "git", "fetch", "-q", "origin")
			f.ci.run(f.ci.repo, "git", "checkout", "-q", "--detach", "origin/pr-a")
			blocked := f.apply(f.options("pr-a"))
			commands := commandsOf(finding(blocked, "WRITE_WRITE").Message)
			// run does what one of the commands says, and knows no option
			// that is not among its words.
			run := func(argv []string, rollback string) report.Report {
				t.Helper()
				base, unmerged, id := "", false, ""
				for i := 1; i < len(argv); i++ {
					switch argv[i] {
					case "-base":
						i++
						base = argv[i]
					case "-unmerged":
						unmerged = true
					case "<rollback>":
						id = rollback
					default:
						id = argv[i]
					}
				}
				var rep report.Report
				var err error
				if argv[0] == "land" {
					rep, err = Land(ctx, LandOptions{Dir: f.ci.root, Engine: f.ci.bin, Coordinator: f.c, TxID: id, Base: base, Unmerged: unmerged})
				} else {
					rep, err = Rollback(ctx, RollbackOptions{Dir: f.ci.root, Base: cmpOr(base, "HEAD"), Engine: f.ci.bin, Coordinator: f.c, TxID: id,
						Actor: registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true})
				}
				if err != nil || rep.Result != report.OK {
					t.Fatalf("%v: %s, %v", argv, observed(rep, f.state()), err)
				}
				return rep
			}
			if len(commands) < 3 || commands[0][0] != "land" || !slices.Contains(commands[0], "-unmerged") {
				t.Fatalf("the commands of the message: %q", commands)
			}
			if way == "land" {
				run(commands[0], "")
			} else {
				i := slices.IndexFunc(commands, func(argv []string) bool { return argv[0] == "rollback" })
				back := run(commands[i], "")
				if f.state() != notApplied {
					t.Fatalf("after the rollback: %s", f.state())
				}
				run(commands[i+1], back.Transaction.ID)
			}
			for _, pr := range []string{"pr-a", "pr-b"} {
				if rep := f.apply(f.options(pr)); rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.Status != "COMMITTED" {
					t.Fatalf("the apply of %s: %s", pr, observed(rep, f.state()))
				}
			}
			if got := f.state(); got != "a=a2 u=u1" {
				t.Errorf("the state has [%s]", got)
			}
		})
	}
}
