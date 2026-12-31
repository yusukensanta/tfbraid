//go:build !windows

package action

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The workflow that answers a comment (ADR 0011), as docs/usage/github-actions.md has it:
// what each job may, that the check comes first, and that no text of the event
// reaches a script.

const (
	commentIf = "github.event.issue.pull_request && startsWith(github.event.comment.body, 'tfbraid apply ') && contains(github.event.comment.body, ' sha256:')"
	commentTo = "${{ github.repository }}#${{ github.event.issue.number }}"

	commentExample = "tfbraid apply by comment"
	// The same with the merge and the landing after it (issue 223).
	mergeByCommentExample = "tfbraid apply, merge, and land by comment"
)

func TestCommentWorkflowHoldsNoMoreThanItNeeds(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	if len(first.Outputs) != 3 {
		t.Errorf("the outputs of the job approval: %v", first.Outputs)
	}
	checkSequence(t, "approval", first.Steps, "approval: "+tfbraidAction)
	asks, again := first.Steps[0], apply.Steps[0]
	if len(first.Steps) != 1 || asks.ID != "approval" || again.ID != "approval" || asks.Uses != ownUses || again.Uses != ownUses || asks.If != "" || again.If != "" || len(asks.Env)+len(again.Env) != 0 {
		t.Fatalf("the first steps: %+v, %+v", asks, again)
	}
	// Nothing more than these: one person alone never approves in the example.
	want := map[string]string{"command": "approval", "base": "main", "plan-workflow": "tfbraid-plan.yml", "github-token": "${{ github.token }}"}
	if !maps.Equal(asks.With, want) {
		t.Errorf("the first check is asked with %v", asks.With)
	}
	// The second is the first again, about what the first found.
	want["head"], want["digest"], want["actor"] = "${{ needs.approval.outputs.commit }}", "${{ needs.approval.outputs.digest }}", "human:${{ needs.approval.outputs.approver }}"
	if !maps.Equal(again.With, want) {
		t.Errorf("the second check is asked with %v", again.With)
	}
	checkApplyJob(t, apply.Steps, apply.Outputs, map[string]string{
		"command": "apply", "base": "origin/main", "head": "${{ steps.approval.outputs.commit }}", "digest": "${{ steps.approval.outputs.digest }}",
		"actor": "human:${{ steps.approval.outputs.approver }}", "pr": commentTo, "wait": "15m",
	})
	// The result is posted by a job that has nothing of the pull request, for what the apply reported.
	applied := w.Jobs["applied"]
	if applied.If != "${{ !cancelled() && needs.apply.outputs.reported == 'true' }}" || !slices.Equal(needs(applied.Needs), []string{"approval", "apply"}) || len(applied.Outputs) != 0 {
		t.Errorf("the job applied: if %v, needs %v, outputs %v", applied.If, applied.Needs, applied.Outputs)
	}
	checkApplied(t, "applied", applied.Steps, "${{ needs.approval.outputs.commit }}", commentTo)
}

// The plan runs for a draft that becomes ready, which is a plan to approve.
func TestPlanRunsForADraftThatIsReady(t *testing.T) {
	t.Parallel()
	const types = "types: [opened, synchronize, reopened, ready_for_review]\n"
	example, _, _ := strings.Cut(exampleText(t, "tfbraid plan"), "\njobs:\n")
	if !strings.Contains(example, types) {
		t.Errorf("the plan does not run for %s", types)
	}
}

// The workflow that a comment starts and that also merges and lands: it is
// the workflow of the apply by a comment, with the method in both checks, and
// two jobs after it. The job that merges has one step and no checkout, is the
// only one that may write contents, and is given the method by the file and
// by no job.
func TestCommentWorkflowThatMergesIsTheOneThatAppliesAndTwoJobs(t *testing.T) {
	t.Parallel()
	type may = map[string]string
	const method = "squash"
	plain, _ := readExample(t, commentExample)
	w, text := readExample(t, mergeByCommentExample)
	if !reflect.DeepEqual(w.On, plain.On) || w.Permissions == nil || len(w.Permissions) != 0 {
		t.Errorf("it runs on %v, with the permissions %v", w.On, w.Permissions)
	}
	checkText(t, mergeByCommentExample, text)
	for _, word := range []string{"run-name", "cache-mode"} {
		if strings.Contains(text, word) {
			t.Errorf("the example has %q", word)
		}
	}
	read := may{"actions": "read", "contents": "read", "pull-requests": "read"}
	want := map[string]may{
		"approval": read, "apply": maps.Clone(read), "applied": {"pull-requests": "write"},
		"merge": {"actions": "read", "contents": "write", "pull-requests": "write"}, "land": {"contents": "read", "id-token": "write"},
	}
	want["apply"]["id-token"] = "write"
	got := map[string]may{}
	for job, j := range w.Jobs {
		got[job] = j.Permissions
		checkSteps(t, job, j.Steps)
		for i, s := range j.Steps {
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
			if job != "apply" && job != "land" && (strings.HasPrefix(s.Uses, "actions/") && !strings.HasPrefix(s.Uses, download+"@") || s.Run != "") {
				t.Errorf("the job %s has something of the pull request, or a step of its own: %+v", job, s)
			}
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the permissions of the jobs:\n%v\nwant:\n%v", got, want)
	}

	// The three jobs of the apply are those of the other example, but for the
	// method in both checks, one output of the first job, and what the job
	// applied hands on.
	first, apply, applied := w.Jobs["approval"], w.Jobs["apply"], w.Jobs["applied"]
	if first.If != commentIf || first.Needs != nil || apply.Needs != "approval" || apply.If != plain.Jobs["apply"].If || apply.Environment != "tfbraid-apply" {
		t.Errorf("the jobs approval and apply: if %v, needs %v; if %v, needs %v, in %v", first.If, first.Needs, apply.If, apply.Needs, apply.Environment)
	}
	outputs := maps.Clone(plain.Jobs["approval"].Outputs)
	outputs["merge-method"] = "${{ steps.approval.outputs.merge-method }}"
	if !maps.Equal(first.Outputs, outputs) || !maps.Equal(apply.Outputs, plain.Jobs["apply"].Outputs) {
		t.Errorf("the outputs of the jobs approval and apply: %v, %v", first.Outputs, apply.Outputs)
	}
	if len(first.Steps) != 1 || len(apply.Steps) != len(plain.Jobs["apply"].Steps) {
		t.Fatalf("the steps of the jobs approval and apply: %d, %d", len(first.Steps), len(apply.Steps))
	}
	for n, pair := range [][2]workflowStep{{first.Steps[0], plain.Jobs["approval"].Steps[0]}, {apply.Steps[0], plain.Jobs["apply"].Steps[0]}} {
		with := maps.Clone(pair[1].With)
		with["merge-method"] = method
		if s := pair[0]; s.ID != "approval" || s.Uses != ownUses || s.If != "" || len(s.Env) != 0 || !maps.Equal(s.With, with) {
			t.Errorf("check %d is asked with %v, want %v", n+1, s.With, with)
		}
	}
	if !reflect.DeepEqual(apply.Steps[1:], plain.Jobs["apply"].Steps[1:]) {
		t.Errorf("the job apply does not go on as in the example without a merge:\n%+v", apply.Steps[1:])
	}
	if applied.If != plain.Jobs["applied"].If || !slices.Equal(needs(applied.Needs), []string{"approval", "apply"}) ||
		!maps.Equal(applied.Outputs, may{"committed": "${{ steps.applied.outputs.committed }}", "digest": "${{ steps.applied.outputs.digest }}"}) {
		t.Errorf("the job applied: if %v, needs %v, outputs %v", applied.If, applied.Needs, applied.Outputs)
	}
	// It posts as checkApplied wants it, by a step that has an ID for its outputs.
	checkSequence(t, "applied", applied.Steps, download, "applied: "+tfbraidAction)
	if len(applied.Steps) != 2 {
		t.Fatalf("the job applied has %d steps", len(applied.Steps))
	}
	for n, want := range []map[string]string{downloadOfApply, commentOfApply("${{ needs.approval.outputs.commit }}", commentTo)} {
		if s := applied.Steps[n]; s.If != "" || len(s.Env) != 0 || !maps.Equal(s.With, want) || n == 1 && s.Uses != ownUses {
			t.Errorf("applied, step %d: if %q, env %v, with %v, uses %s", n, s.If, s.Env, s.With, s.Uses)
		}
	}

	// The merge: after an apply that is reported as committed, by a job that is
	// given the commit by the first check, the digest by the report of the
	// apply, and the method by the file. That its condition names the output of
	// the first check only skips it: merge.sh asks by itself
	// (TestACommentThatApprovesTheApplyAloneNeverMerges).
	merge, land := w.Jobs["merge"], w.Jobs["land"]
	if merge.If != "needs.applied.outputs.committed == 'true' && needs.approval.outputs.merge-method != ''" || !slices.Equal(needs(merge.Needs), []string{"approval", "applied"}) || merge.Environment != nil {
		t.Errorf("the job merge: if %v, needs %v, in %v", merge.If, merge.Needs, merge.Environment)
	}
	if merge.Timeout != 25 {
		t.Errorf("the job merge may take %d minutes: merge.sh takes up to eleven, and the check of the approval up to ten before that", merge.Timeout)
	}
	if len(merge.Steps) != 1 {
		t.Fatalf("the job merge has %d steps", len(merge.Steps))
	}
	step := merge.Steps[0]
	if wantWith := (may{
		"command": "merge", "head": "${{ needs.approval.outputs.commit }}", "digest": "${{ needs.applied.outputs.digest }}", "pr": commentTo,
		"base": "main", "merge-method": method, "plan-workflow": "tfbraid-plan.yml", "github-token": "${{ github.token }}",
	}); step.ID != "merge" || step.Uses != ownUses || step.If != "" || len(step.Env) != 0 || !maps.Equal(step.With, wantWith) {
		t.Errorf("the step merge: %+v", step)
	}
	if !maps.Equal(merge.Outputs, may{"merged": "${{ steps.merge.outputs.merged }}"}) {
		t.Errorf("the outputs of the job merge: %v", merge.Outputs)
	}
	// The method that the page says to give the comment of the plan is the
	// one of the workflow.
	if page := readPage(t, examplesPage); !strings.Contains(page, "\n```yaml\n          merge-method: "+method+"\n```\n") {
		t.Errorf("%s does not say to give the comment of the plan merge-method: %s", examplesPage, method)
	}

	// The landing is the one of the example with a review, for the pull
	// request of the comment.
	reviewed, _ := mergeExample(t)
	if land.If != "needs.merge.outputs.merged == 'true'" || !slices.Equal(needs(land.Needs), []string{"merge"}) || land.Environment != "tfbraid-base" {
		t.Errorf("the job land: if %v, needs %v, in %v", land.If, land.Needs, land.Environment)
	}
	other := reviewed.Jobs["land"].Steps
	if len(land.Steps) != len(other) || len(land.Steps) < 2 {
		t.Fatalf("the job land has %d steps, and the one after a review %d", len(land.Steps), len(other))
	}
	last := len(other) - 1
	if !reflect.DeepEqual(land.Steps[:last], other[:last]) || !maps.Equal(land.Steps[last].With, may{"command": "land", "pr": commentTo}) || land.Steps[last].Uses != ownUses {
		t.Errorf("the steps of the landing:\n%+v", land.Steps)
	}
}
