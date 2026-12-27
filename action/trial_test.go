//go:build !windows

package action

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The workflows of the trial of an approval (e2e/approval/README.md): what
// each job may, in which order the job that applies does things, and that the
// two are the examples of docs/usage.md but for what they say.

type trialStep struct {
	ID, If, Uses, Run string
	Env               map[string]string
	With              map[string]string
	ContinueOnError   any `yaml:"continue-on-error"`
}

type trialWorkflow struct {
	Name        string
	On          map[string]map[string][]string
	Permissions map[string]string
	Jobs        map[string]struct {
		Needs, If, Environment any
		Permissions, Outputs   map[string]string
		Timeout                int `yaml:"timeout-minutes"`
		Steps                  []trialStep
	}
}

func readTrial(t *testing.T, name string) (w trialWorkflow, text string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", ".github", "workflows", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &w); err != nil {
		t.Fatal(err)
	}
	return w, string(data)
}

func (w trialWorkflow) step(t *testing.T, job, id string) (int, trialStep) {
	t.Helper()
	for i, s := range w.Jobs[job].Steps {
		if s.ID == id {
			return i, s
		}
	}
	t.Fatalf("the job %s has no step %s", job, id)
	return 0, trialStep{}
}

func TestTrialHoldsNoMoreThanItNeeds(t *testing.T) {
	plan, planText := readTrial(t, "trial-approval-plan.yml")
	run, runText := readTrial(t, "trial-approval.yml")

	if len(plan.On) != 1 || !slices.Equal(plan.On["pull_request"]["paths"], []string{"e2e/approval/**"}) {
		t.Errorf("the plan runs on %v", plan.On)
	}
	if len(run.On) != 1 || !slices.Equal(run.On["workflow_run"]["workflows"], []string{plan.Name}) || !slices.Equal(run.On["workflow_run"]["types"], []string{"completed"}) {
		t.Errorf("the run waits for %v", run.On)
	}

	type may = map[string]string
	want := map[string]may{
		"plan":    {"contents": "read"},
		"comment": {"actions": "read", "pull-requests": "write"},
		"apply":   {"actions": "read", "contents": "read", "pull-requests": "read"},
		"applied": {"pull-requests": "write"},
		"record":  {"actions": "read", "pull-requests": "read"},
	}
	got := map[string]may{}
	pinned := regexp.MustCompile(`^[A-Za-z0-9_-]+/[A-Za-z0-9_-]+@[0-9a-f]{40}$`)
	page, err := os.ReadFile(filepath.Join("..", "docs", "usage.md"))
	if err != nil {
		t.Fatal(err)
	}
	own := map[string]bool{}
	for _, w := range []trialWorkflow{plan, run} {
		if w.Permissions == nil || len(w.Permissions) != 0 {
			t.Errorf("%s: the permissions of the workflow are %v, want {}", w.Name, w.Permissions)
		}
		for name, job := range w.Jobs {
			got[name] = job.Permissions
			if (job.Environment != nil) != (name == "apply") {
				t.Errorf("the job %s has the environment %v", name, job.Environment)
			}
			for _, s := range job.Steps {
				if strings.Contains(s.Run, "${{") {
					t.Errorf("%s: a script has an expression in its text, which would be run as code:\n%s", name, s.Run)
				}
				if s.Uses == "" {
					continue
				}
				if !pinned.MatchString(s.Uses) {
					t.Errorf("%s uses %s, which is not pinned to a commit", name, s.Uses)
				}
				switch {
				case strings.HasPrefix(s.Uses, "yusukensanta/tfbraid@"):
					own[s.Uses] = true
				case strings.HasPrefix(s.Uses, "actions/") && !strings.Contains(string(page), s.Uses+" "):
					t.Errorf("%s uses %s, and docs/usage.md another version", name, s.Uses)
				}
				// Only these two jobs run anything of a pull request.
				if (strings.HasPrefix(s.Uses, "actions/checkout@") || strings.HasPrefix(s.Uses, "opentofu/")) && name != "plan" && name != "apply" {
					t.Errorf("the job %s uses %s", name, s.Uses)
				}
			}
		}
	}
	if !maps.EqualFunc(got, want, func(a, b may) bool { return maps.Equal(a, b) }) {
		t.Errorf("the permissions of the jobs:\n%v\nwant:\n%v", got, want)
	}
	if len(own) != 1 {
		t.Errorf("more than one version of tfbraid: %v", own)
	}
	for name, text := range map[string]string{"plan": planText, "run": runText} {
		for _, word := range []string{"secrets.", "id-token: ", "pull_request_target", "aws-actions/"} {
			if strings.Contains(text, word) {
				t.Errorf("the workflow of the %s has %q", name, word)
			}
		}
	}
}

// The approval is the first step of the job that waits, nothing goes on after
// a refusal, and what is applied is what was approved.
func TestTrialAppliesWhatWasApproved(t *testing.T) {
	w, _ := readTrial(t, "trial-approval.yml")
	apply := w.Jobs["apply"]
	if apply.Environment != "approval-trial" || apply.Needs != "comment" || apply.If != "needs.comment.outputs.approvable == 'true'" {
		t.Errorf("the job apply: environment %v, needs %v, if %v", apply.Environment, apply.Needs, apply.If)
	}
	i, approval := w.step(t, "apply", "approval")
	if i != 0 || approval.If != "" || approval.With["command"] != "approval" {
		t.Errorf("the approval is step %d: %+v", i, approval)
	}
	for k, v := range map[string]string{
		"environment": "approval-trial", "base": "main", "head": "${{ needs.comment.outputs.commit }}",
		"pr": "${{ github.repository }}#${{ needs.comment.outputs.number }}", "self-approval": "true",
	} {
		if approval.With[k] != v {
			t.Errorf("approval: %s is %q", k, approval.With[k])
		}
	}
	for n, s := range apply.Steps {
		if s.ContinueOnError != nil {
			t.Errorf("step %d goes on after a failure", n)
		}
		// The upload of a report that is there is the one exception.
		if s.If != "" && s.If != "${{ !cancelled() && steps.apply.outputs.report != '' }}" {
			t.Errorf("step %d runs if %q", n, s.If)
		}
		if strings.HasPrefix(s.Uses, "actions/checkout@") && s.With["ref"] != "${{ steps.approval.outputs.commit }}" {
			t.Errorf("the checkout is of %q", s.With["ref"])
		}
	}
	_, step := w.step(t, "apply", "apply")
	for k, v := range map[string]string{
		"command": "apply", "base": "origin/main", "head": "${{ steps.approval.outputs.commit }}",
		"digest": "${{ needs.comment.outputs.digest }}", "actor": "human:${{ steps.approval.outputs.approver }}", "auto-approve": "",
	} {
		if step.With[k] != v {
			t.Errorf("apply: %s is %q", k, step.With[k])
		}
	}
	// The digest and the commit are those that command comment checked.
	outputs := w.Jobs["comment"].Outputs
	for _, name := range []string{"commit", "digest", "approvable"} {
		if want := "${{ steps.comment.outputs." + name + " }}"; outputs[name] != want {
			t.Errorf("the output %s of the job comment is %q", name, outputs[name])
		}
	}
	if _, c := w.step(t, "comment", "comment"); c.With["environment"] != "${{ steps.pr.outputs.environment }}" || c.With["head"] != "${{ github.event.workflow_run.head_sha }}" {
		t.Errorf("the comment: %+v", c.With)
	}
	// The record asks both ways, about the same.
	_, strict := w.step(t, "record", "strict")
	_, self := w.step(t, "record", "self")
	if _, ok := strict.With["self-approval"]; ok || self.With["self-approval"] != "true" {
		t.Errorf("the record asks with %v and %v", strict.With, self.With)
	}
	if strict.ContinueOnError != true || self.ContinueOnError != true {
		t.Error("the record ends at a refusal, which is an answer that it is there to show")
	}
	delete(self.With, "self-approval")
	delete(approval.With, "self-approval")
	if !maps.Equal(strict.With, self.With) || !maps.Equal(strict.With, approval.With) {
		t.Errorf("the record asks about something else than the job apply:\n%v\n%v\n%v", strict.With, self.With, approval.With)
	}
}

// The jobs of the trial are those of docs/usage.md, step by step, but for what
// the comment at the top of each file names.
func TestTrialIsTheExample(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("..", "docs", "usage.md"))
	if err != nil {
		t.Fatal(err)
	}
	example := func(name string) trialWorkflow {
		_, rest, _ := strings.Cut(string(page), "\n```yaml\nname: "+name+"\n")
		text, _, _ := strings.Cut(rest, "```\n")
		_, jobs, found := strings.Cut(text, "\njobs:\n")
		var w trialWorkflow
		if err := yaml.Unmarshal([]byte("jobs:\n"+jobs), &w); err != nil || !found {
			t.Fatalf("the example %q: %v", name, err)
		}
		return w
	}
	plan, _ := readTrial(t, "trial-approval-plan.yml")
	run, _ := readTrial(t, "trial-approval.yml")
	pin := regexp.MustCompile(`^yusukensanta/tfbraid@(.*)$`)
	// same leaves of the steps of a job what both are to have.
	same := func(steps []trialStep) (left []trialStep) {
		for _, s := range steps {
			switch {
			case strings.HasPrefix(s.Uses, "opentofu/setup-opentofu@"), s.With["name"] == "trial-log":
				continue // the engine, and the coordinator that is a file
			case s.Run == "tofu init -input=false":
				s.Run = "terraform init"
			}
			s.Uses = pin.ReplaceAllString(s.Uses, "yusukensanta/tfbraid")
			s.Run = strings.ReplaceAll(s.Run, "approval-trial", "tfbraid-apply")
			with := map[string]string{}
			for k, v := range s.With {
				if k != "working-directory" && k != "coordinator" && k != "self-approval" {
					with[k] = strings.TrimSpace(strings.ReplaceAll(v, "approval-trial", "tfbraid-apply"))
				}
			}
			s.With = with
			left = append(left, s)
		}
		return left
	}
	for _, c := range []struct {
		job     string
		trial   trialWorkflow
		example trialWorkflow
	}{
		{"plan", plan, example("tfbraid plan")}, {"comment", run, example("tfbraid comment and apply")},
		{"apply", run, example("tfbraid comment and apply")}, {"applied", run, example("tfbraid comment and apply")},
	} {
		a, b := c.trial.Jobs[c.job], c.example.Jobs[c.job]
		if got, want := same(a.Steps), same(b.Steps); len(want) == 0 || !reflect.DeepEqual(got, want) {
			t.Errorf("the steps of the job %s are\n%+v\nand in docs/usage.md\n%+v", c.job, got, want)
		}
		if !reflect.DeepEqual(a.If, b.If) || !reflect.DeepEqual(a.Needs, b.Needs) || (a.Environment == nil) != (b.Environment == nil) {
			t.Errorf("the job %s: if %v, needs %v, environment %v, and in docs/usage.md %v, %v, %v", c.job, a.If, a.Needs, a.Environment, b.If, b.Needs, b.Environment)
		}
		for name, value := range b.Outputs {
			if a.Outputs[name] != value {
				t.Errorf("the output %s of the job %s is %q, and in docs/usage.md %q", name, c.job, a.Outputs[name], value)
			}
		}
		// A real one takes a cloud role, and nothing else is more.
		want := maps.Clone(b.Permissions)
		delete(want, "id-token")
		if !maps.Equal(a.Permissions, want) {
			t.Errorf("the job %s may %v, and in docs/usage.md %v", c.job, a.Permissions, b.Permissions)
		}
	}
	// One person works on the trial. The example does not allow that.
	apply := example("tfbraid comment and apply").Jobs["apply"].Steps[0]
	if _, ok := apply.With["self-approval"]; ok || apply.With["command"] != "approval" {
		t.Errorf("the first step of the apply in docs/usage.md: %+v", apply)
	}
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

func TestTrialOffersOnlyTheLastCommit(t *testing.T) {
	w, _ := readTrial(t, "trial-approval.yml")
	_, pr := w.step(t, "comment", "pr")
	if pr.Env["NUMBER"] != "${{ github.event.workflow_run.pull_requests[0].number }}" || pr.Env["HEAD"] != "${{ github.event.workflow_run.head_sha }}" {
		t.Errorf("the step pr is given %v", pr.Env)
	}
	answer := func(head, draft string) string { return `{"head": {"sha": "` + head + `"}, "draft": ` + draft + `}` }
	for name, c := range map[string]struct{ number, answer, output string }{
		"the last commit":         {"7", answer(approvedCommit, "false"), "number=7\nenvironment=approval-trial\n"},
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

// The record shows who and what, and nothing that a person typed.
func TestTrialRecordsWhatGitHubSays(t *testing.T) {
	w, _ := readTrial(t, "trial-approval.yml")
	record := w.Jobs["record"]
	if record.If != "${{ always() && github.event.workflow_run.event == 'pull_request' }}" {
		t.Errorf("the job record runs if %v", record.If)
	}
	look, say := record.Steps[0], record.Steps[len(record.Steps)-1]
	event := filepath.Join(t.TempDir(), "event.json")
	const typed = "typed-by-a-person"
	if err := os.WriteFile(event, []byte(`{"workflow_run": {"event": "pull_request", "run_attempt": 1, "head_sha": "`+approvedCommit+`", "head_branch": "`+typed+`", "display_title": "`+typed+`",
		"pull_requests": [{"number": 7, "head": {"sha": "`+approvedCommit+`", "ref": "`+typed+`"}}],
		"actor": {"login": "one", "id": 1, "type": "User"}, "triggering_actor": null}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"GITHUB_EVENT_PATH": event, "GITHUB_RUN_ID": "4242"}
	for name, c := range map[string]struct {
		answer string
		want   []string
	}{
		"approved": {`[{"state": "approved", "comment": "` + typed + `", "user": {"login": "two", "id": 2, "type": "User"}, "environments": [{"name": "approval-trial"}]}]`,
			[]string{`"state": "approved"`, `"login": "two"`, `"approval-trial"`}},
		"nothing recorded": {`[]`, []string{`"approvals": []`}},
		"no user":          {`[{"state": "approved", "user": null, "environments": []}]`, []string{`"state": "approved"`, `"login": null`}},
		"another form":     {`{"message": "x"}`, []string{`"message": "x"`}},
	} {
		t.Run(name, func(t *testing.T) {
			a, out, code := runStep(t, look.Run, c.answer, env)
			summary := a.read("summary")
			for _, want := range append(c.want, `"number": 7`, `"login": "one"`, `"triggering_actor": {`) {
				if !strings.Contains(summary, want) {
					t.Errorf("the summary lacks %s", want)
				}
			}
			if code != 0 || strings.Contains(summary, typed) || strings.Contains(out, typed) || t.Failed() {
				t.Errorf("exit %d\n%s\n%s", code, out, summary)
			}
		})
	}
	failing := maps.Clone(env)
	failing["FAIL"] = "1"
	if a, out, code := runStep(t, look.Run, "[]", failing); code != 0 || !strings.Contains(a.read("summary"), "the approvals could not be read") {
		t.Errorf("exit %d\n%s", code, out)
	}
	a, out, code := runStep(t, say.Run, "{}", map[string]string{"JOB": "failure", "STRICT": "failure", "SELF": "success"})
	for _, want := range []string{"| the job apply | failure |", "| its approver | none |", "| its result from tfbraid | none: tfbraid was not started |", "by default | failure |", "with self-approval | success |"} {
		if !strings.Contains(a.read("summary"), want) {
			t.Errorf("exit %d, the summary lacks %q:\n%s", code, want, out)
		}
	}
}
