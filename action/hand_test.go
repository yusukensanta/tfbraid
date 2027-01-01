//go:build !windows

package action

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The examples of docs/usage/github-actions.md for a landing on a push, for a reconcile, and
// for an apply by hand: what starts each, what each job may, and that each
// step does what the page says of it.

type handJob struct {
	Needs, If, Environment any
	RunsOn                 any `yaml:"runs-on"`
	Timeout                any `yaml:"timeout-minutes"`
	Permissions, Outputs   map[string]string
	Env                    map[string]string
	Steps                  []workflowStep
}

type handWorkflow struct {
	RunName     string `yaml:"run-name"`
	On          map[string]any
	Permissions map[string]string
	Concurrency any
	Env         map[string]string
	Jobs        map[string]handJob
}

func handExample(t *testing.T, name string) (w handWorkflow) {
	t.Helper()
	text := exampleText(t, name)
	if err := yaml.Unmarshal([]byte(text), &w); err != nil {
		t.Fatalf("the example %q: %v", name, err)
	}
	if w.Permissions == nil || len(w.Permissions) != 0 {
		t.Errorf("the permissions of the workflow are %v, want {}", w.Permissions)
	}
	checkText(t, name, text)
	for job, j := range w.Jobs {
		checkSteps(t, job, j.Steps)
	}
	return w
}

func TestLandExample(t *testing.T) {
	t.Parallel()
	w := handExample(t, "tfbraid land")
	// A push to the default branch, and no event of a pull request.
	if want := map[string]any{"push": map[string]any{"branches": []any{"main"}}}; !reflect.DeepEqual(w.On, want) {
		t.Errorf("it runs on %v", w.On)
	}
	land := w.Jobs["land"]
	if len(w.Jobs) != 1 || land.Environment != "tfbraid-base" || !maps.Equal(land.Permissions, map[string]string{"contents": "read", "pull-requests": "read", "id-token": "write"}) {
		t.Errorf("jobs %d, permissions %v, environment %v", len(w.Jobs), land.Permissions, land.Environment)
	}

	// The lookup is the first thing that the job does, and has the token alone.
	checkSequence(t, "land", land.Steps, "pr: run", checkout, "run: terraform init", tfbraidAction)
	if len(land.Steps) != 4 || land.Steps[0].ID != "pr" || land.Steps[0].Uses != "" || land.Steps[0].If != "" || land.If != nil || land.Needs != nil {
		t.Fatalf("the first step is not the lookup: %+v", land.Steps)
	}
	pr := land.Steps[0]
	if !maps.Equal(pr.Env, map[string]string{"GH_TOKEN": "${{ github.token }}"}) {
		t.Errorf("the lookup is given %v", pr.Env)
	}
	for _, s := range land.Steps[1:] {
		if s.If != "steps.pr.outputs.number != ''" || len(s.Env) != 0 {
			t.Errorf("a step runs without a merged pull request: %+v", s)
		}
	}
	if checkout := land.Steps[1]; !strings.HasPrefix(checkout.Uses, "actions/checkout@") || !maps.Equal(checkout.With, map[string]string{"persist-credentials": "false", "fetch-depth": "0"}) {
		t.Errorf("the checkout: %+v", checkout)
	}
	if last := land.Steps[len(land.Steps)-1]; last.Uses != ownUses || !maps.Equal(last.With, map[string]string{"command": "land", "pr": "${{ github.repository }}#${{ steps.pr.outputs.number }}"}) {
		t.Errorf("the landing: %+v", last)
	}

	// The lookup names a pull request that is merged, and nothing else.
	for name, c := range map[string]struct{ answer, output string }{
		"merged":              {`[{"number": 7, "merged_at": "2026-12-27T07:40:00Z"}]`, "number=7\n"},
		"the merged of two":   {`[{"number": 6, "merged_at": null}, {"number": 7, "merged_at": "2026-12-27T07:40:00Z"}]`, "number=7\n"},
		"open":                {`[{"number": 7, "merged_at": null}]`, ""},
		"none":                {`[]`, ""},
		"a number with words": {`[{"number": "7 x", "merged_at": "2026-12-27T07:40:00Z"}]`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, out, code := runStep(t, pr.Run, c.answer, map[string]string{"GITHUB_SHA": approvedCommit})
			if code != 0 || a.read("output") != c.output {
				t.Errorf("exit %d, outputs %q\n%s", code, a.read("output"), out)
			}
		})
	}
	if a, out, code := runStep(t, pr.Run, "[]", map[string]string{"GITHUB_SHA": approvedCommit, "FAIL": "1"}); code == 0 || a.read("output") != "" {
		t.Errorf("GitHub did not answer: exit %d, outputs %q\n%s", code, a.read("output"), out)
	}
}

func TestReconcileExample(t *testing.T) {
	t.Parallel()
	w := handExample(t, "tfbraid reconcile")
	if _, pull := w.On["pull_request"]; pull || len(w.On) != 2 || w.On["schedule"] == nil || w.Concurrency != "tfbraid-reconcile" {
		t.Errorf("it runs on %v, concurrency %v", w.On, w.Concurrency)
	}
	if _, ok := w.On["workflow_dispatch"]; !ok {
		t.Errorf("it cannot be started by hand: %v", w.On)
	}
	job := w.Jobs["reconcile"]
	if len(w.Jobs) != 1 || job.Environment != "tfbraid-base" || !maps.Equal(job.Permissions, map[string]string{"contents": "read", "id-token": "write"}) {
		t.Errorf("jobs %d, permissions %v, environment %v", len(w.Jobs), job.Permissions, job.Environment)
	}
	checkSequence(t, "reconcile", job.Steps, checkout, "run: terraform init", tfbraidAction)
	if len(job.Steps) != 3 || job.If != nil {
		t.Fatalf("if %v, the steps: %+v", job.If, job.Steps)
	}
	for n, s := range job.Steps {
		if s.If != "" || len(s.Env) != 0 {
			t.Errorf("step %d: if %q, env %v", n, s.If, s.Env)
		}
	}
	// With the history, and of the default branch: no ref.
	if checkout := job.Steps[0]; !strings.HasPrefix(checkout.Uses, "actions/checkout@") || !maps.Equal(checkout.With, map[string]string{"fetch-depth": "0"}) {
		t.Errorf("the checkout: %+v", checkout)
	}
	if last := job.Steps[len(job.Steps)-1]; last.Uses != ownUses || last.If != "" || !maps.Equal(last.With, map[string]string{"command": "reconcile"}) {
		t.Errorf("the last step: %+v", last)
	}
}

// The job check of this example has its own test, with its script, in
// example_test.go.
func TestApplyByHandExample(t *testing.T) {
	t.Parallel()
	w := handExample(t, "tfbraid apply")
	inputs, _ := w.On["workflow_dispatch"].(map[string]any)["inputs"].(map[string]any)
	names := slices.Sorted(maps.Keys(inputs))
	if len(w.On) != 1 || !slices.Equal(names, []string{"commit", "digest", "pr"}) {
		t.Errorf("it is started with %v", w.On)
	}
	for name, input := range inputs {
		if input.(map[string]any)["required"] != true {
			t.Errorf("the input %s is not required", name)
		}
	}
	if w.RunName != "apply pull request ${{ inputs.pr }} at ${{ inputs.commit }} with ${{ inputs.digest }}" || w.Concurrency != "tfbraid-apply-${{ inputs.pr }}" {
		t.Errorf("named %q, concurrency %v", w.RunName, w.Concurrency)
	}
	type may = map[string]string
	want := map[string]may{"check": {"pull-requests": "read"}, "apply": {"contents": "read", "id-token": "write"}, "comment": {"pull-requests": "write"}}
	if len(w.Jobs) != len(want) {
		t.Errorf("%d jobs", len(w.Jobs))
	}
	for name, job := range w.Jobs {
		if !maps.Equal(job.Permissions, want[name]) || (job.Environment != nil) != (name == "apply") {
			t.Errorf("the job %s may %v, in the environment %v", name, job.Permissions, job.Environment)
		}
		for _, s := range job.Steps {
			if strings.HasPrefix(s.Uses, "actions/checkout@") && name != "apply" {
				t.Errorf("the job %s has a checkout", name)
			}
		}
	}

	apply := w.Jobs["apply"]
	if apply.Needs != "check" || apply.Environment != "tfbraid-apply" || apply.If != nil {
		t.Errorf("the job apply: needs %v, environment %v, if %v", apply.Needs, apply.Environment, apply.If)
	}
	// The commit that the reviewer read, by its full ID, and nothing that can move.
	if checkout := apply.Steps[0]; !strings.HasPrefix(checkout.Uses, "actions/checkout@") || !maps.Equal(checkout.With, map[string]string{"fetch-depth": "0", "ref": "${{ inputs.commit }}"}) {
		t.Errorf("the checkout: %+v", checkout)
	}
	checkSequence(t, "apply", apply.Steps, checkout, "run: terraform init", "apply: "+tfbraidAction, upload)
	if len(apply.Steps) != 4 || len(apply.Outputs) != 0 {
		t.Fatalf("the job apply: outputs %v, steps %+v", apply.Outputs, apply.Steps)
	}
	if step := apply.Steps[2]; step.Uses != ownUses || step.If != "" || !maps.Equal(step.With, map[string]string{
		"command": "apply", "base": "origin/main", "pr": "${{ github.repository }}#${{ inputs.pr }}", "head": "${{ inputs.commit }}", "digest": "${{ inputs.digest }}", "wait": "15m",
	}) {
		t.Errorf("the apply: %+v", step)
	}
	// The upload is the one step with a condition: the comment job reads what is there.
	for n, s := range apply.Steps {
		if want := map[bool]string{true: "${{ !cancelled() }}"}[n == 3]; s.If != want || len(s.Env) != 0 {
			t.Errorf("step %d: if %q, env %v", n, s.If, s.Env)
		}
	}
	if with := apply.Steps[3].With; !maps.Equal(with, uploadOf("apply", "30")) {
		t.Errorf("the upload: %v", with)
	}

	comment := w.Jobs["comment"]
	if comment.Needs != "apply" || comment.If != "${{ !cancelled() && needs.apply.result != 'skipped' }}" {
		t.Errorf("the job comment: needs %v, if %v", comment.Needs, comment.If)
	}
	checkApplied(t, "comment", comment.Steps, "${{ inputs.commit }}", "${{ github.repository }}#${{ inputs.pr }}")
}
