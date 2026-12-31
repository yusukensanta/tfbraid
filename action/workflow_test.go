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

// The examples of docs/usage/github-actions.md for a plan, and for the comment and the apply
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

// examplesPage is the page of docs/usage.md that has the workflows to copy.
const examplesPage = "docs/usage/github-actions.md"

// usagePages returns docs/usage.md and its pages in docs/usage, by their
// paths from the top of the repository.
func usagePages(t *testing.T) []string {
	t.Helper()
	pages, err := filepath.Glob(filepath.Join("..", "docs", "usage", "*.md"))
	if err != nil || len(pages) < 10 {
		t.Fatalf("docs/usage has %d pages: %v", len(pages), err)
	}
	names := []string{"docs/usage.md"}
	for _, page := range pages {
		names = append(names, "docs/usage/"+filepath.Base(page))
	}
	return names
}

// readPage returns the text of a page, named from the top of the repository.
func readPage(t *testing.T, name string) string {
	t.Helper()
	page, err := os.ReadFile(filepath.Join("..", filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(page)
}

// exampleText returns the workflow of that name on the page, as it is there.
func exampleText(t *testing.T, name string) string {
	t.Helper()
	first := "name: " + name + "\n"
	_, rest, found := strings.Cut(readPage(t, examplesPage), "\n```yaml\n"+first)
	text, _, closed := strings.Cut(rest, "\n```\n")
	if !found || !closed {
		t.Fatalf("%s has no workflow %q", examplesPage, name)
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
// expression in the text of a script, no step that goes on after a failure,
// and every action by a commit.
func checkSteps(t *testing.T, job string, steps []workflowStep) {
	t.Helper()
	for n, s := range steps {
		if s.ContinueOnError != nil {
			t.Errorf("%s: step %d goes on after a failure", job, n)
		}
		if strings.Contains(s.Run, "${{") {
			t.Errorf("%s: a script has an expression in its text, which would be run as code:\n%s", job, s.Run)
		}
		if s.Uses != "" && s.Uses != ownUses && !pinnedUses.MatchString(s.Uses) {
			t.Errorf("%s uses %s, which is not pinned to a commit", job, s.Uses)
		}
	}
}

// sequence names the steps of a job in their order: the ID of a step, then the
// action without its version, or "run" and, where the step has no ID, the
// first line of its script. A test compares it with the whole list, so that a
// step more or less, or in another place, fails.
func sequence(steps []workflowStep) (names []string) {
	for _, s := range steps {
		name := "run"
		if s.Uses != "" {
			name, _, _ = strings.Cut(s.Uses, "@")
		} else if s.ID == "" {
			first, _, _ := strings.Cut(s.Run, "\n")
			name += ": " + first
		}
		if s.ID != "" {
			name = s.ID + ": " + name
		}
		names = append(names, name)
	}
	return names
}

// checkSequence fails if the job has other steps than these, or in another order.
func checkSequence(t *testing.T, job string, steps []workflowStep, want ...string) {
	t.Helper()
	if got := sequence(steps); !slices.Equal(got, want) {
		t.Errorf("the steps of the job %s are\n%q\nwant\n%q", job, got, want)
	}
}

// What the examples do with the files of an apply, the same in each: the job
// that applies uploads the two that the action made, and a job without a
// checkout takes them into a new directory of the runner and posts them.
const (
	tfbraidAction = "yusukensanta/tfbraid"
	checkout      = "actions/checkout"
	upload        = "actions/upload-artifact"
	download      = "actions/download-artifact"
	reported      = "${{ !cancelled() && steps.apply.outputs.report != '' }}"
)

func uploadOf(step, days string) map[string]string {
	return map[string]string{
		"name": "tfbraid-" + step, "retention-days": days,
		"path": "${{ steps." + step + ".outputs.report }}\n${{ steps." + step + ".outputs.comment-file }}\n",
	}
}

var downloadOfApply = map[string]string{"name": "tfbraid-apply", "path": "${{ runner.temp }}/tfbraid-apply"}

func commentOfApply(head, pr string) map[string]string {
	return map[string]string{
		"command": "comment", "about": "apply", "head": head, "pr": pr, "github-token": "${{ github.token }}",
		"report-file":  "${{ runner.temp }}/tfbraid-apply/tfbraid-apply-report.json",
		"comment-file": "${{ runner.temp }}/tfbraid-apply/tfbraid-apply-comment.md",
	}
}

// checkApplied looks at a job that posts what an apply reported: it has two
// steps, and takes and posts those files and no others.
func checkApplied(t *testing.T, job string, steps []workflowStep, head, pr string) {
	t.Helper()
	checkSequence(t, job, steps, download, tfbraidAction)
	if len(steps) != 2 {
		return
	}
	for n, want := range []map[string]string{downloadOfApply, commentOfApply(head, pr)} {
		if s := steps[n]; s.If != "" || len(s.Env) != 0 || !maps.Equal(s.With, want) {
			t.Errorf("%s, step %d: if %q, env %v, with %v", job, n, s.If, s.Env, s.With)
		}
	}
	if steps[1].Uses != ownUses {
		t.Errorf("%s posts with %s", job, steps[1].Uses)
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
	t.Parallel()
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

	// The job that runs the code of a pull request: a checkout that leaves no
	// token behind, the action without a token, and the two files that it made.
	job := plan.Jobs["plan"]
	if len(plan.Jobs) != 1 || job.If != nil || job.Needs != nil || len(job.Outputs) != 0 {
		t.Errorf("the plan has %d jobs; if %v, needs %v, outputs %v", len(plan.Jobs), job.If, job.Needs, job.Outputs)
	}
	checkSequence(t, "plan", job.Steps, checkout, "run: terraform init", "plan: "+tfbraidAction, upload)
	if len(job.Steps) == 4 {
		for n, want := range []struct {
			cond string
			with map[string]string
		}{
			{"", map[string]string{"fetch-depth": "0", "persist-credentials": "false"}}, {"", nil},
			{"", map[string]string{"command": "plan"}}, {"${{ !cancelled() }}", uploadOf("plan", "7")},
		} {
			if s := job.Steps[n]; s.If != want.cond || len(s.Env) != 0 || !maps.Equal(s.With, want.with) {
				t.Errorf("plan, step %d: if %q, env %v, with %v", n, s.If, s.Env, s.With)
			}
		}
		if job.Steps[2].Uses != ownUses {
			t.Errorf("the plan is made with %s", job.Steps[2].Uses)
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
	t.Parallel()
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
	checkApplyJob(t, apply.Steps, apply.Outputs, map[string]string{
		"command": "apply", "base": "origin/main", "head": "${{ steps.approval.outputs.commit }}", "pr": "${{ github.repository }}#${{ needs.comment.outputs.number }}",
		"digest": "${{ needs.comment.outputs.digest }}", "actor": "human:${{ steps.approval.outputs.approver }}", "wait": "15m",
	})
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
	if len(comment.Outputs) != 4 {
		t.Errorf("the outputs of the job comment: %v", comment.Outputs)
	}
	// The files of the other run go into a new directory of the runner, and
	// the comment is made of those. Nothing here says that the run merges.
	checkSequence(t, "comment", comment.Steps, "pr: run", download, "comment: "+tfbraidAction)
	const files = "${{ runner.temp }}/tfbraid-plan"
	if len(comment.Steps) == 3 {
		d := comment.Steps[1]
		if want := map[string]string{"name": "tfbraid-plan", "run-id": "${{ github.event.workflow_run.id }}", "github-token": "${{ github.token }}", "path": files}; !maps.Equal(d.With, want) || len(d.Env) != 0 {
			t.Errorf("the download: with %v, env %v", d.With, d.Env)
		}
	}
	_, c := w.step(t, "comment", "comment")
	if want := map[string]string{
		"command": "comment", "about": "plan", "environment": "${{ steps.pr.outputs.environment }}", "head": "${{ github.event.workflow_run.head_sha }}",
		"pr": "${{ github.repository }}#${{ steps.pr.outputs.number }}", "github-token": "${{ github.token }}",
		"report-file": files + "/tfbraid-plan-report.json", "comment-file": files + "/tfbraid-plan-comment.md",
	}; !maps.Equal(c.With, want) || c.Uses != ownUses || len(c.Env) != 0 {
		t.Errorf("the comment: %s, with %v, env %v", c.Uses, c.With, c.Env)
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
	if len(applied.Outputs) != 0 {
		t.Errorf("the outputs of the job applied: %v", applied.Outputs)
	}
	checkApplied(t, "applied", applied.Steps, "${{ needs.comment.outputs.commit }}", "${{ github.repository }}#${{ needs.comment.outputs.number }}")
}

// checkApplyJob looks at the job that applies after an approval, which is the
// same in both examples of one: the approval, then the checkout of the commit
// that it gave and of nothing else, then the apply with exactly these inputs.
func checkApplyJob(t *testing.T, steps []workflowStep, outputs, with map[string]string) {
	t.Helper()
	checkSequence(t, "apply", steps, "approval: "+tfbraidAction, checkout, "run: terraform init", "apply: "+tfbraidAction, upload)
	if !maps.Equal(outputs, map[string]string{"reported": "${{ steps.apply.outputs.report != '' }}"}) {
		t.Errorf("the outputs of the job apply: %v", outputs)
	}
	if len(steps) != 5 {
		return
	}
	for n, want := range []struct {
		cond string
		with map[string]string
	}{
		1: {"", map[string]string{"fetch-depth": "0", "ref": "${{ steps.approval.outputs.commit }}"}}, 2: {"", nil},
		3: {"", with}, 4: {reported, uploadOf("apply", "30")},
	} {
		// The upload of a report that is there is the one step with a condition.
		if s := steps[n]; n > 0 && (s.If != want.cond || !maps.Equal(s.With, want.with)) || len(s.Env) != 0 {
			t.Errorf("apply, step %d: if %q, env %v, with %v", n, s.If, s.Env, s.With)
		}
	}
	if steps[3].Uses != ownUses {
		t.Errorf("the apply is made with %s", steps[3].Uses)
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
	t.Parallel()
	w, _ := readExample(t, "tfbraid comment and apply")
	i, pr := w.step(t, "comment", "pr")
	if want := map[string]string{
		"GH_TOKEN": "${{ github.token }}", "NUMBER": "${{ github.event.workflow_run.pull_requests[0].number }}", "HEAD": "${{ github.event.workflow_run.head_sha }}",
		"HEAD_REPOSITORY": "${{ github.event.workflow_run.head_repository.full_name }}",
	}; i != 0 || pr.Uses != "" || pr.If != "" || !maps.Equal(pr.Env, want) {
		t.Errorf("the step pr is step %d, and is given %v", i, pr.Env)
	}
	answer := func(head, draft string) string { return `{"head": {"sha": "` + head + `"}, "draft": ` + draft + `}` }
	// The repository of the step is the one of newAction.
	own := newAction(t, "plan").env["GITHUB_REPOSITORY"]
	if own == "" {
		t.Fatal("the test has no repository to compare with")
	}
	for name, c := range map[string]struct{ repository, number, answer, output string }{
		"the last commit":         {own, "7", answer(approvedCommit, "false"), "number=7\nenvironment=tfbraid-apply\n"},
		"a draft":                 {own, "7", answer(approvedCommit, "true"), "number=7\n"},
		"no word about drafts":    {own, "7", answer(approvedCommit, "null"), "number=7\n"},
		"another commit":          {own, "7", answer(strings.Repeat("e", 40), "false"), ""},
		"no pull request":         {own, "", answer(approvedCommit, "false"), ""},
		"a number that is a path": {own, "7/../8", answer(approvedCommit, "false"), ""},
		// The run has to be of a branch of this repository, whatever else
		// the event says about it.
		"a run of another repository":        {"someone/r", "7", answer(approvedCommit, "false"), ""},
		"no word about the repository":       {"", "7", answer(approvedCommit, "false"), ""},
		"the repository in other letters":    {strings.ToUpper(own), "7", answer(approvedCommit, "false"), ""},
		"a repository that only begins so":   {own + "-fork", "7", answer(approvedCommit, "false"), ""},
		"a pattern in place of a repository": {"*", "7", answer(approvedCommit, "false"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, out, code := runStep(t, pr.Run, c.answer, map[string]string{"NUMBER": c.number, "HEAD": approvedCommit, "HEAD_REPOSITORY": c.repository})
			if code != 0 || a.read("output") != c.output {
				t.Errorf("exit %d, outputs %q\n%s", code, a.read("output"), out)
			}
		})
	}
	if a, out, code := runStep(t, pr.Run, "{}", map[string]string{"NUMBER": "7", "HEAD": approvedCommit, "HEAD_REPOSITORY": own, "FAIL": "1"}); code == 0 || a.read("output") != "" {
		t.Errorf("GitHub did not answer: exit %d, outputs %q\n%s", code, a.read("output"), out)
	}
}

// Every example, whole: each workflow of the page is the one in
// testdata/examples, which has the same YAML without the comments and with the
// keys in order. The tests above say what must hold and why. This one says
// that nothing else changed: a step, an input, a permission, or a condition
// that somebody adds to the page fails here until the file has it too, and
// whoever changes the file sees in the review what the example now does.
func TestExamplesAreTheRecordedOnes(t *testing.T) {
	t.Parallel()
	_, merge := mergeExample(t)
	texts := map[string]string{"merge-and-land": mergeText(t, merge)}
	for file, name := range map[string]string{
		"subject": "subject of the token", "plan": "tfbraid plan", "comment-and-apply": "tfbraid comment and apply", "apply-by-comment": "tfbraid apply by comment",
		"apply-merge-land-by-comment": mergeByCommentExample,
		"apply":                       "tfbraid apply", "land": "tfbraid land", "land-by-hand": "tfbraid land by hand", "reconcile": "tfbraid reconcile", "recover": "tfbraid recover",
		"rollback": "tfbraid rollback", "land-a-rollback": "tfbraid land a rollback",
	} {
		texts[file] = exampleText(t, name)
	}
	for file, text := range texts {
		var w map[string]any
		if err := yaml.Unmarshal([]byte(text), &w); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		got, err := yaml.Marshal(w)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join("testdata", "examples", file+".yaml")
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("the example in %s is not the one of %s. It is now:\n%s", examplesPage, path, got)
		}
	}
	// And no page has a workflow that this test does not know: all of them
	// are on the page of the examples.
	for _, name := range usagePages(t) {
		n, want := strings.Count(readPage(t, name), "\n```yaml\nname: "), 0
		if name == examplesPage {
			want = len(texts) - 1
		}
		if n != want {
			t.Errorf("%s has %d workflows with a name, and %d are recorded", name, n, want)
		}
	}
}
