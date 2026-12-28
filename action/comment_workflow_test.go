//go:build !windows

package action

import (
	"maps"
	"reflect"
	"strings"
	"testing"
)

// The workflow that answers a comment (ADR 0011), as docs/usage.md has it:
// what each job may, that the check comes first, and that no text of the event
// reaches a script.

const (
	commentIf = "github.event.issue.pull_request && startsWith(github.event.comment.body, 'tfbraid apply ') && contains(github.event.comment.body, ' sha256:')"
	commentTo = "${{ github.repository }}#${{ github.event.issue.number }}"

	commentExample = "tfbraid apply by comment"
)

func TestCommentWorkflowHoldsNoMoreThanItNeeds(t *testing.T) {
	type may = map[string]string
	w, text := readExample(t, commentExample)
	if len(w.On) != 1 || !reflect.DeepEqual(w.On["issue_comment"], map[string][]string{"types": {"created"}}) {
		t.Errorf("it runs on %v", w.On)
	}
	if w.Permissions == nil || len(w.Permissions) != 0 {
		t.Errorf("the permissions of the workflow are %v, want {}", w.Permissions)
	}
	read := may{"actions": "read", "contents": "read", "pull-requests": "read"}
	want := map[string]may{"approval": read, "apply": maps.Clone(read), "applied": {"pull-requests": "write"}}
	want["apply"]["id-token"] = "write"
	got := map[string]may{}
	for job, j := range w.Jobs {
		got[job] = j.Permissions
		checkSteps(t, job, j.Steps)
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
	checkText(t, commentExample, text)
	for _, word := range []string{"run-name", "cache-mode"} {
		if strings.Contains(text, word) {
			t.Errorf("the example has %q", word)
		}
	}
}

// The job with the role asks first, with what the job before it found, and
// applies what its own check gave.
func TestCommentWorkflowAppliesWhatWasApproved(t *testing.T) {
	w, _ := readExample(t, commentExample)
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
	if _, self := asks.With["self-approval"]; self {
		t.Error("one person alone approves in the example")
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
}

// The plan runs for a draft that becomes ready, which is a plan to approve.
func TestPlanRunsForADraftThatIsReady(t *testing.T) {
	const types = "types: [opened, synchronize, reopened, ready_for_review]\n"
	example, _, _ := strings.Cut(exampleText(t, "tfbraid plan"), "\njobs:\n")
	if !strings.Contains(example, types) {
		t.Errorf("the plan does not run for %s", types)
	}
}
