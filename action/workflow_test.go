//go:build !windows

package action

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The examples of docs/usage.md for a plan, and for the comment and the apply
// after it: what each job may, in which order the job that applies does
// things, and that only the last commit of a pull request is offered.

type workflowStep struct {
	ID, If, Uses, Run string
	Env               map[string]string
	With              map[string]string
	ContinueOnError   any `yaml:"continue-on-error"`
}

type exampleWorkflow struct {
	Name        string
	On          map[string]map[string][]string
	Permissions map[string]string
	Jobs        map[string]struct {
		Needs, If, Environment any
		Permissions, Outputs   map[string]string
		Timeout                int `yaml:"timeout-minutes"`
		Steps                  []workflowStep
	}
}

// exampleText returns the workflow of that name on the page, as it is there.
func exampleText(t *testing.T, name string) string {
	t.Helper()
	page, err := os.ReadFile(filepath.Join("..", "docs", "usage.md"))
	if err != nil {
		t.Fatal(err)
	}
	first := "name: " + name + "\n"
	_, rest, found := strings.Cut(string(page), "\n```yaml\n"+first)
	text, _, closed := strings.Cut(rest, "\n```\n")
	if !found || !closed {
		t.Fatalf("docs/usage.md has no workflow %q", name)
	}
	return first + text + "\n"
}

func readExample(t *testing.T, name string) (w exampleWorkflow, text string) {
	t.Helper()
	text = exampleText(t, name)
	if err := yaml.Unmarshal([]byte(text), &w); err != nil {
		t.Fatalf("the example %q: %v", name, err)
	}
	return w, text
}

func (w exampleWorkflow) step(t *testing.T, job, id string) (int, workflowStep) {
	t.Helper()
	for i, s := range w.Jobs[job].Steps {
		if s.ID == id {
			return i, s
		}
	}
	t.Fatalf("the job %s has no step %s", job, id)
	return 0, workflowStep{}
}

// ownUses is how an example names this action: the reader puts the commit in.
const ownUses = "yusukensanta/tfbraid@<full commit SHA>"

var pinnedUses = regexp.MustCompile(`^[A-Za-z0-9_-]+/[A-Za-z0-9_-]+@[0-9a-f]{40}$`)

// checkSteps looks at what holds for every step of every example: no
// expression in the text of a script, no step that goes on after a failure
// unless the test allows it, and every action by a commit.
func checkSteps(t *testing.T, job string, steps []workflowStep) {
	t.Helper()
	for _, s := range steps {
		if strings.Contains(s.Run, "${{") {
			t.Errorf("%s: a script has an expression in its text, which would be run as code:\n%s", job, s.Run)
		}
		if s.Uses != "" && s.Uses != ownUses && !pinnedUses.MatchString(s.Uses) {
			t.Errorf("%s uses %s, which is not pinned to a commit", job, s.Uses)
		}
	}
}

// checkText looks for what no example has.
func checkText(t *testing.T, name, text string) {
	t.Helper()
	for _, word := range []string{"secrets.", "pull_request_target", ": write-all", "self-approval"} {
		if strings.Contains(text, word) {
			t.Errorf("the example %q has %q", name, word)
		}
	}
}

func TestExampleHoldsNoMoreThanItNeeds(t *testing.T) {
	plan, planText := readExample(t, "tfbraid plan")
	run, runText := readExample(t, "tfbraid comment and apply")

	if len(plan.On) != 1 || len(plan.On["pull_request"]) != 1 || !slices.Equal(plan.On["pull_request"]["types"], []string{"opened", "synchronize", "reopened", "ready_for_review"}) {
		t.Errorf("the plan runs on %v", plan.On)
	}
	if len(run.On) != 1 || !slices.Equal(run.On["workflow_run"]["workflows"], []string{plan.Name}) || !slices.Equal(run.On["workflow_run"]["types"], []string{"completed"}) {
		t.Errorf("the run waits for %v", run.On)
	}

	type may = map[string]string
	// id-token is for the cloud role: of the plan one that reads, of the apply
	// the one that the environment gives. No other job has one.
	want := map[string]may{
		"plan":    {"contents": "read", "id-token": "write"},
		"comment": {"actions": "read", "pull-requests": "write"},
		"apply":   {"actions": "read", "contents": "read", "id-token": "write", "pull-requests": "read"},
		"applied": {"pull-requests": "write"},
	}
	got := map[string]may{}
	for _, w := range []exampleWorkflow{plan, run} {
		if w.Permissions == nil || len(w.Permissions) != 0 {
			t.Errorf("%s: the permissions of the workflow are %v, want {}", w.Name, w.Permissions)
		}
		for name, job := range w.Jobs {
			got[name] = job.Permissions
			if (job.Environment != nil) != (name == "apply") {
				t.Errorf("the job %s has the environment %v", name, job.Environment)
			}
			checkSteps(t, name, job.Steps)
			for _, s := range job.Steps {
				// Only these two jobs run anything of a pull request.
				if strings.HasPrefix(s.Uses, "actions/checkout@") && name != "plan" && name != "apply" {
					t.Errorf("the job %s uses %s", name, s.Uses)
				}
			}
		}
	}
	if !maps.EqualFunc(got, want, func(a, b may) bool { return maps.Equal(a, b) }) {
		t.Errorf("the permissions of the jobs:\n%v\nwant:\n%v", got, want)
	}
	checkText(t, plan.Name, planText)
	checkText(t, run.Name, runText)
}

// The approval is the first step of the job that waits, nothing goes on after
// a refusal, and what is applied is what was approved.
func TestExampleAppliesWhatWasApproved(t *testing.T) {
	w, _ := readExample(t, "tfbraid comment and apply")
	apply := w.Jobs["apply"]
	if apply.Environment != "tfbraid-apply" || apply.Needs != "comment" || apply.If != "needs.comment.outputs.approvable == 'true'" {
		t.Errorf("the job apply: environment %v, needs %v, if %v", apply.Environment, apply.Needs, apply.If)
	}
	i, approval := w.step(t, "apply", "approval")
	if i != 0 || approval.If != "" || approval.Uses != ownUses {
		t.Errorf("the approval is step %d: %+v", i, approval)
	}
	// Nothing more than these: one person alone never approves in the example.
	if want := map[string]string{
		"command": "approval", "environment": "tfbraid-apply", "base": "main", "head": "${{ needs.comment.outputs.commit }}",
		"pr": "${{ github.repository }}#${{ needs.comment.outputs.number }}", "github-token": "${{ github.token }}",
	}; !maps.Equal(approval.With, want) {
		t.Errorf("the approval is asked with %v", approval.With)
	}
	checkouts := 0
	for n, s := range apply.Steps {
		if s.ContinueOnError != nil {
			t.Errorf("step %d goes on after a failure", n)
		}
		// The upload of a report that is there is the one exception.
		if s.If != "" && s.If != "${{ !cancelled() && steps.apply.outputs.report != '' }}" {
			t.Errorf("step %d runs if %q", n, s.If)
		}
		if strings.HasPrefix(s.Uses, "actions/checkout@") {
			checkouts++
			if s.With["ref"] != "${{ steps.approval.outputs.commit }}" || s.With["fetch-depth"] != "0" {
				t.Errorf("the checkout is with %v", s.With)
			}
		}
	}
	if checkouts != 1 {
		t.Errorf("the job apply has %d checkouts", checkouts)
	}
	_, step := w.step(t, "apply", "apply")
	for k, v := range map[string]string{
		"command": "apply", "base": "origin/main", "head": "${{ steps.approval.outputs.commit }}", "pr": "${{ github.repository }}#${{ needs.comment.outputs.number }}",
		"digest": "${{ needs.comment.outputs.digest }}", "actor": "human:${{ steps.approval.outputs.approver }}", "auto-approve": "",
	} {
		if step.With[k] != v {
			t.Errorf("apply: %s is %q", k, step.With[k])
		}
	}
	// The digest and the commit are those that command comment checked.
	comment := w.Jobs["comment"]
	if comment.If != "github.event.workflow_run.event == 'pull_request'" || comment.Needs != nil {
		t.Errorf("the job comment: if %v, needs %v", comment.If, comment.Needs)
	}
	for _, name := range []string{"commit", "digest", "approvable"} {
		if want := "${{ steps.comment.outputs." + name + " }}"; comment.Outputs[name] != want {
			t.Errorf("the output %s of the job comment is %q", name, comment.Outputs[name])
		}
	}
	if comment.Outputs["number"] != "${{ steps.pr.outputs.number }}" {
		t.Errorf("the output number of the job comment is %q", comment.Outputs["number"])
	}
	_, c := w.step(t, "comment", "comment")
	for k, v := range map[string]string{
		"command": "comment", "about": "plan", "environment": "${{ steps.pr.outputs.environment }}", "head": "${{ github.event.workflow_run.head_sha }}",
		"pr": "${{ github.repository }}#${{ steps.pr.outputs.number }}",
	} {
		if c.With[k] != v {
			t.Errorf("comment: %s is %q", k, c.With[k])
		}
	}
	// Without a pull request whose last commit was planned, nothing is read or posted.
	for n, s := range comment.Steps {
		if (s.If == "steps.pr.outputs.number != ''") != (n > 0) {
			t.Errorf("step %d of the job comment runs if %q", n, s.If)
		}
	}
	// The result is posted by a job that has nothing of the pull request, for what the apply reported.
	applied := w.Jobs["applied"]
	if applied.If != "${{ !cancelled() && needs.apply.outputs.reported == 'true' }}" || !slices.Equal(needs(applied.Needs), []string{"comment", "apply"}) {
		t.Errorf("the job applied: if %v, needs %v", applied.If, applied.Needs)
	}
	if last := applied.Steps[len(applied.Steps)-1].With; last["command"] != "comment" || last["about"] != "apply" || last["head"] != "${{ needs.comment.outputs.commit }}" || last["pr"] != "${{ github.repository }}#${{ needs.comment.outputs.number }}" {
		t.Errorf("the comment of the apply: %v", last)
	}
}

// needs is the list of a job, which YAML gives as a name or as names.
func needs(v any) (names []string) {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		for _, name := range v {
			if s, ok := name.(string); ok {
				names = append(names, s)
			}
		}
	}
	return names
}

// runStep runs the script of a step as the runner does, with a stand-in for gh
// that answers with the file of the test.
func runStep(t *testing.T, script, answer string, env map[string]string) (a *action, out string, code int) {
	t.Helper()
	a = newAction(t, "plan")
	gh := "#!/usr/bin/env bash\nprogram=.\nwhile [ $# -gt 0 ]; do if [ \"$1\" = --jq ]; then program=$2; fi; shift; done\n[ ! -e \"$FAKE/gh-fails\" ] || { echo '{\"message\": \"no\"}'; exit 1; }\njq -r \"$program\" <\"$FAKE/answer.json\"\n"
	for name, content := range map[string]string{"bin/gh": gh, "answer.json": answer, "step.sh": script} {
		if err := os.WriteFile(filepath.Join(a.fake, name), []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "-e", filepath.Join(a.fake, "step.sh"))
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	for _, k := range []string{"PATH", "FAKE", "GITHUB_OUTPUT", "GITHUB_STEP_SUMMARY", "GITHUB_REPOSITORY", "RUNNER_TEMP"} {
		cmd.Env = append(cmd.Env, k+"="+a.env[k])
	}
	if env["FAIL"] != "" {
		if err := os.WriteFile(filepath.Join(a.fake, "gh-fails"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := cmd.CombinedOutput()
	if err != nil {
		code = 1
	}
	return a, string(raw), code
}

func TestExampleOffersOnlyTheLastCommit(t *testing.T) {
	w, _ := readExample(t, "tfbraid comment and apply")
	i, pr := w.step(t, "comment", "pr")
	if i != 0 || pr.Uses != "" || pr.Env["NUMBER"] != "${{ github.event.workflow_run.pull_requests[0].number }}" || pr.Env["HEAD"] != "${{ github.event.workflow_run.head_sha }}" {
		t.Errorf("the step pr is step %d, and is given %v", i, pr.Env)
	}
	answer := func(head, draft string) string { return `{"head": {"sha": "` + head + `"}, "draft": ` + draft + `}` }
	for name, c := range map[string]struct{ number, answer, output string }{
		"the last commit":         {"7", answer(approvedCommit, "false"), "number=7\nenvironment=tfbraid-apply\n"},
		"a draft":                 {"7", answer(approvedCommit, "true"), "number=7\n"},
		"no word about drafts":    {"7", answer(approvedCommit, "null"), "number=7\n"},
		"another commit":          {"7", answer(strings.Repeat("e", 40), "false"), ""},
		"no pull request":         {"", answer(approvedCommit, "false"), ""},
		"a number that is a path": {"7/../8", answer(approvedCommit, "false"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			a, out, code := runStep(t, pr.Run, c.answer, map[string]string{"NUMBER": c.number, "HEAD": approvedCommit})
			if code != 0 || a.read("output") != c.output {
				t.Errorf("exit %d, outputs %q\n%s", code, a.read("output"), out)
			}
		})
	}
	if a, out, code := runStep(t, pr.Run, "{}", map[string]string{"NUMBER": "7", "HEAD": approvedCommit, "FAIL": "1"}); code == 0 || a.read("output") != "" {
		t.Errorf("GitHub did not answer: exit %d, outputs %q\n%s", code, a.read("output"), out)
	}
}
