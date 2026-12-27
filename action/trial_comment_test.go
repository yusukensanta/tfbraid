//go:build !windows

package action

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The workflow that answers a comment (ADR 0011): the example of docs/usage.md
// and the trial of it. What each job may, that the check comes first, that no
// text of the event reaches a script, and that the two are the same.

const (
	commentIf  = "github.event.issue.pull_request && startsWith(github.event.comment.body, 'tfbraid apply ') && contains(github.event.comment.body, ' sha256:')"
	commentTo  = "${{ github.repository }}#${{ github.event.issue.number }}"
	ownAction  = "yusukensanta/tfbraid@"
	commentRun = "trial-approval-comment.yml"
)

func commentWorkflows(t *testing.T) map[string]trialWorkflow {
	t.Helper()
	page, err := os.ReadFile(filepath.Join("..", "docs", "usage.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, text, found := strings.Cut(string(page), "\n```yaml\nname: tfbraid apply by comment\n")
	text, _, closed := strings.Cut(text, "\n```\n")
	var example trialWorkflow
	if err := yaml.Unmarshal([]byte(text), &example); err != nil || !found || !closed {
		t.Fatalf("the example: %v", err)
	}
	trial, _ := readTrial(t, commentRun)
	return map[string]trialWorkflow{"example": example, "trial": trial}
}

func TestCommentWorkflowHoldsNoMoreThanItNeeds(t *testing.T) {
	type may = map[string]string
	for name, w := range commentWorkflows(t) {
		t.Run(name, func(t *testing.T) {
			if len(w.On) != 1 || !reflect.DeepEqual(w.On["issue_comment"], map[string][]string{"types": {"created"}}) {
				t.Errorf("it runs on %v", w.On)
			}
			if w.Permissions == nil || len(w.Permissions) != 0 {
				t.Errorf("the permissions of the workflow are %v, want {}", w.Permissions)
			}
			read := may{"actions": "read", "contents": "read", "pull-requests": "read"}
			want := map[string]may{"approval": read, "apply": maps.Clone(read), "applied": {"pull-requests": "write"}}
			if name == "trial" {
				want["record"] = read
			} else {
				want["apply"]["id-token"] = "write"
			}
			got := map[string]may{}
			for job, j := range w.Jobs {
				got[job] = j.Permissions
				if (j.Environment != nil) != (job == "apply") {
					t.Errorf("the job %s has the environment %v", job, j.Environment)
				}
				for i, s := range j.Steps {
					// The text of a comment is in the if of one job, where no
					// shell reads it, and nowhere else.
					given := s.Run
					for _, v := range s.With {
						given += "\n" + v
					}
					for _, v := range s.Env {
						given += "\n" + v
					}
					if strings.Contains(s.Run, "${{") || strings.Contains(given, "github.event.comment") {
						t.Errorf("%s, step %d has a text of the event: %s", job, i, given)
					}
					if job != "apply" && (strings.HasPrefix(s.Uses, "actions/checkout@") || strings.Contains(s.Run, " init")) {
						t.Errorf("the job %s has something of the pull request: %+v", job, s)
					}
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("the permissions of the jobs:\n%v\nwant:\n%v", got, want)
			}
			if w.Jobs["approval"].If != commentIf || w.Jobs["approval"].Needs != nil {
				t.Errorf("the job approval: if %v, needs %v", w.Jobs["approval"].If, w.Jobs["approval"].Needs)
			}
		})
	}
	_, text := readTrial(t, commentRun)
	for _, word := range []string{"secrets.", "id-token: ", "pull_request_target", "aws-actions/", "run-name", "cache-mode", "@PIN"} {
		if strings.Contains(text, word) {
			t.Errorf("the trial has %q", word)
		}
	}
	for _, uses := range regexp.MustCompile(`(?m)uses: (.*)$`).FindAllStringSubmatch(text, -1) {
		if !regexp.MustCompile(`^[A-Za-z0-9_-]+/[A-Za-z0-9_-]+@[0-9a-f]{40} # `).MatchString(uses[1]) {
			t.Errorf("%s is not pinned to a commit", uses[1])
		}
	}
}

// The job with the role asks first, with what the job before it found, and
// applies what its own check gave.
func TestCommentWorkflowAppliesWhatWasApproved(t *testing.T) {
	for name, w := range commentWorkflows(t) {
		t.Run(name, func(t *testing.T) {
			first, apply := w.Jobs["approval"], w.Jobs["apply"]
			if apply.Needs != "approval" || apply.If != "needs.approval.outputs.commit != ''" {
				t.Errorf("the job apply: needs %v, if %v", apply.Needs, apply.If)
			}
			for _, out := range []string{"approver", "commit", "digest"} {
				if want := "${{ steps.approval.outputs." + out + " }}"; first.Outputs[out] != want {
					t.Errorf("the output %s of the job approval is %q", out, first.Outputs[out])
				}
			}
			asks, again := first.Steps[0], apply.Steps[0]
			if len(first.Steps) != 1 || asks.ID != "approval" || again.ID != "approval" || asks.With["command"] != "approval" || asks.If != "" || again.If != "" {
				t.Fatalf("the first steps: %+v, %+v", asks, again)
			}
			for k, v := range map[string]string{
				"head": "${{ needs.approval.outputs.commit }}", "digest": "${{ needs.approval.outputs.digest }}", "actor": "human:${{ needs.approval.outputs.approver }}",
			} {
				if again.With[k] != v {
					t.Errorf("the second check: %s is %q", k, again.With[k])
				}
				delete(again.With, k)
			}
			if !maps.Equal(asks.With, again.With) || asks.Uses != again.Uses {
				t.Errorf("the two checks differ:\n%v\n%v", asks, again)
			}
			if _, self := asks.With["self-approval"]; self != (name == "trial") {
				t.Errorf("self-approval in the %s: %t", name, self)
			}
			for n, s := range apply.Steps {
				if s.ContinueOnError != nil || s.If != "" && s.If != "${{ !cancelled() && steps.apply.outputs.report != '' }}" {
					t.Errorf("step %d goes on after a failure: %+v", n, s)
				}
				if strings.HasPrefix(s.Uses, "actions/checkout@") && s.With["ref"] != "${{ steps.approval.outputs.commit }}" {
					t.Errorf("the checkout is of %q", s.With["ref"])
				}
			}
			_, step := w.step(t, "apply", "apply")
			for k, v := range map[string]string{
				"command": "apply", "base": "origin/main", "head": "${{ steps.approval.outputs.commit }}", "digest": "${{ steps.approval.outputs.digest }}",
				"actor": "human:${{ steps.approval.outputs.approver }}", "pr": commentTo, "auto-approve": "",
			} {
				if step.With[k] != v {
					t.Errorf("apply: %s is %q", k, step.With[k])
				}
			}
		})
	}
}

func TestCommentTrialIsTheExample(t *testing.T) {
	w := commentWorkflows(t)
	same := func(steps []trialStep) (left []trialStep) {
		for _, s := range steps {
			if strings.HasPrefix(s.Uses, "opentofu/") || s.ID == "trial-log" || s.With["name"] == "trial-log" {
				continue
			}
			if s.Run == "tofu init -input=false" {
				s.Run = "terraform init"
			}
			if strings.HasPrefix(s.Uses, ownAction) {
				s.Uses = ownAction
			}
			with := map[string]string{}
			for k, v := range s.With {
				if k != "working-directory" && k != "coordinator" && k != "self-approval" {
					with[k] = strings.TrimSpace(strings.ReplaceAll(v, "trial-approval-plan.yml", "tfbraid-plan.yml"))
				}
			}
			s.With = with
			left = append(left, s)
		}
		return left
	}
	for _, job := range []string{"approval", "apply", "applied"} {
		a, b := w["trial"].Jobs[job], w["example"].Jobs[job]
		if got, want := same(a.Steps), same(b.Steps); len(want) == 0 || !reflect.DeepEqual(got, want) {
			t.Errorf("the steps of the job %s are\n%+v\nand in docs/usage.md\n%+v", job, got, want)
		}
		if !reflect.DeepEqual(a.If, b.If) || !reflect.DeepEqual(a.Needs, b.Needs) {
			t.Errorf("the job %s: if %v, needs %v, and in docs/usage.md %v, %v", job, a.If, a.Needs, b.If, b.Needs)
		}
	}
}

// The list of this repository is one that the command takes, for who is on it.
func TestCommentTakesTheListOfThisRepository(t *testing.T) {
	list, err := os.ReadFile(filepath.Join("..", ".tfbraid", "approvers.json"))
	if err != nil {
		t.Fatal(err)
	}
	g := newCommentGate(t)
	g.list = string(list)
	g.mustRefuse("is not on the list of approvers", asksList)
}

// The record shows forms, and nothing that a person typed.
func TestCommentTrialRecordsNoText(t *testing.T) {
	w, _ := readTrial(t, commentRun)
	look := w.Jobs["record"].Steps[0]
	const typed = "typed-by-a-person"
	event := filepath.Join(t.TempDir(), "event.json")
	if err := os.WriteFile(event, []byte(`{"action": "created", "sender": {"login": "one", "id": 1, "type": "User"}, "issue": {"number": 7, "title": "`+typed+`"},
		"comment": {"id": 5150, "body": "`+typed+`\r\n", "user": {"login": "one", "id": 1, "type": "User"}, "created_at": "x", "updated_at": "x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"GITHUB_EVENT_PATH": event, "GITHUB_RUN_ATTEMPT": "1", "GITHUB_REF": "refs/heads/main"}
	for answer, want := range map[string][]string{
		`{"body": "` + typed + `", "performed_via_github_app": null, "head": {"sha": "x"}, "total_count": 1, "workflow_runs": [{"id": 4141, "display_title": "` + typed + `", "actor": {"login": "one"}, "pull_requests": [{"number": 7}]}]}`: {`"app": "null"`, `"id": 4141`, `"characters": 19`},
		`{"message": "Not Found"}`: {`"plans_of_the_last_commit": []`},
	} {
		a, out, code := runStep(t, look.Run, answer, env)
		summary := a.read("summary")
		for _, w := range append(want, `"app": "no such field"`, `"ref": "refs/heads/main"`) {
			if !strings.Contains(summary, w) {
				t.Errorf("the summary lacks %s", w)
			}
		}
		if code != 0 || strings.Contains(summary+out, typed) || t.Failed() {
			t.Errorf("exit %d\n%s\n%s", code, out, summary)
		}
	}
}

// The trial tries the check that is here: the commit that it pins has the same
// scripts and the same step. Whoever changes them moves the pin, in a commit
// after that change. This is for the trial alone: when it has ended and its
// result is in ADR 0011, this test goes.
func TestCommentTrialPinsThisCheck(t *testing.T) {
	_, text := readTrial(t, commentRun)
	pins := map[string]bool{}
	for _, m := range regexp.MustCompile(`yusukensanta/tfbraid@([0-9a-f]{40}) # ADR 0011`).FindAllStringSubmatch(text, -1) {
		pins[m[1]] = true
	}
	if len(pins) != 1 {
		t.Fatalf("the trial pins %v", pins)
	}
	for pin := range pins {
		if out, err := exec.Command("git", "-C", "..", "cat-file", "-e", pin+"^{commit}").CombinedOutput(); err != nil {
			t.Skipf("this clone does not have the commit %s, as a shallow one: %v %s", pin, err, out)
		}
		step := func(action []byte) string {
			_, rest, _ := strings.Cut(string(action), "    - id: approval\n")
			text, _, _ := strings.Cut(rest, "\n    - ")
			// The words before the next step are about that one.
			text, _, _ = strings.Cut(text, "\n    #")
			return strings.TrimSpace(text)
		}
		for _, name := range []string{"action.yml", "action/approval.sh", "action/approval-comment.sh", "action/approval-review.sh"} {
			there, err := exec.Command("git", "-C", "..", "show", pin+":"+name).Output()
			if err != nil {
				t.Fatalf("%s at %s: %v", name, pin, err)
			}
			here, err := os.ReadFile(filepath.Join("..", filepath.FromSlash(name)))
			if err != nil {
				t.Fatal(err)
			}
			a, b := string(there), string(here)
			if name == "action.yml" {
				if a, b = step(there), step(here); a == "" {
					t.Errorf("%s at %s has no step approval", name, pin)
				}
			}
			if a != b {
				t.Errorf("%s is not as at %s, which the trial pins: move the pin to a commit that has it", name, pin)
			}
		}
	}
}

// Both plans run for a draft that becomes ready, which is a plan to approve.
func TestPlanRunsForADraftThatIsReady(t *testing.T) {
	const types = "types: [opened, synchronize, reopened, ready_for_review]\n"
	page, err := os.ReadFile(filepath.Join("..", "docs", "usage.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, example, _ := strings.Cut(string(page), "\n```yaml\nname: tfbraid plan\n")
	example, _, _ = strings.Cut(example, "\njobs:\n")
	_, trial := readTrial(t, "trial-approval-plan.yml")
	if !strings.Contains(example, types) || !strings.Contains(trial, types) {
		t.Errorf("a plan does not run for %s", types)
	}
}
