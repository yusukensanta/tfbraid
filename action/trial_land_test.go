//go:build !windows

package action

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The trials of a landing on a push and of an apply by hand (e2e/land/README.md):
// each is the example of docs/usage.md but for what the comment at its top says.

type handJob struct {
	Needs, If, Environment any
	Permissions, Outputs   map[string]string
	Steps                  []trialStep
}

type handWorkflow struct {
	RunName     string `yaml:"run-name"`
	On          any
	Permissions map[string]string
	Concurrency any
	Jobs        map[string]handJob
}

func handWorkflows(t *testing.T, example, trial string) (page, file handWorkflow, text string) {
	t.Helper()
	usage, err := os.ReadFile(filepath.Join("..", "docs", "usage.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(usage), "\n```yaml\nname: "+example+"\n")
	wanted, _, closed := strings.Cut(rest, "\n```\n")
	if !found || !closed {
		t.Fatalf("docs/usage.md has no workflow %q", example)
	}
	data, err := os.ReadFile(filepath.Join("..", ".github", "workflows", trial))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal([]byte(wanted), &page); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	return page, file, string(data)
}

var anyTfbraid = regexp.MustCompile(`^yusukensanta/tfbraid@.*$`)

// plain takes out of a step what a trial without a cloud has in another way.
func plain(s trialStep) trialStep {
	s.Uses = anyTfbraid.ReplaceAllString(s.Uses, "yusukensanta/tfbraid")
	if s.Run == "tofu init -input=false" {
		s.Run = "terraform init"
	}
	with := map[string]string{}
	for k, v := range s.With {
		if k != "working-directory" && k != "coordinator" {
			with[k] = v
		}
	}
	s.With = with
	return s
}

func plainly(steps []trialStep, leave func(trialStep) bool) (left []trialStep) {
	for _, s := range steps {
		if !leave(s) {
			left = append(left, plain(s))
		}
	}
	return left
}

func checkHand(t *testing.T, w handWorkflow, text string) {
	t.Helper()
	if w.Permissions == nil || len(w.Permissions) != 0 {
		t.Errorf("the permissions of the workflow are %v, want {}", w.Permissions)
	}
	for _, word := range []string{"secrets.", "id-token: ", "pull_request_target", "aws-actions/", ": write-all"} {
		if strings.Contains(text, word) {
			t.Errorf("the workflow has %q", word)
		}
	}
	pinned := regexp.MustCompile(`^[A-Za-z0-9_-]+/[A-Za-z0-9_-]+@[0-9a-f]{40}$`)
	for name, job := range w.Jobs {
		for _, s := range job.Steps {
			if strings.Contains(s.Run, "${{") {
				t.Errorf("%s: a script has an expression in its text, which would be run as code:\n%s", name, s.Run)
			}
			if s.Uses != "" && !pinned.MatchString(s.Uses) {
				t.Errorf("%s uses %s, which is not pinned to a commit", name, s.Uses)
			}
		}
	}
}

func TestLandTrialIsTheExample(t *testing.T) {
	page, trial, text := handWorkflows(t, "tfbraid land", "trial-land.yml")
	reconcile, _, _ := handWorkflows(t, "tfbraid reconcile", "trial-land.yml")
	checkHand(t, trial, text)
	// Never for main: a push there is not of the trial.
	if want := map[string]any{"push": map[string]any{"branches": []any{"trial-land"}}}; !reflect.DeepEqual(trial.On, want) {
		t.Errorf("it runs on %v", trial.On)
	}
	a, b := trial.Jobs["land"], page.Jobs["land"]
	want := maps.Clone(b.Permissions)
	delete(want, "id-token")
	if len(trial.Jobs) != 1 || !maps.Equal(a.Permissions, want) || a.Environment != nil {
		t.Errorf("jobs %d, permissions %v, environment %v", len(trial.Jobs), a.Permissions, a.Environment)
	}

	// The lookup is the first thing that the job does, as in the example.
	if len(a.Steps) == 0 || a.Steps[0].ID != "pr" {
		t.Fatalf("the first step is not the lookup: %+v", a.Steps)
	}
	const merged = "steps.pr.outputs.number != ''"
	for _, s := range a.Steps[1:] {
		if s.If != merged {
			t.Errorf("a step runs without a merged pull request: %+v", s)
		}
	}
	got := plainly(a.Steps, func(s trialStep) bool {
		return s.ID == "before" || s.ID == "applied" || strings.HasPrefix(s.Uses, "opentofu/setup-opentofu@") || strings.HasPrefix(s.Run, "cp ")
	})
	last := reconcile.Jobs["reconcile"].Steps
	again := last[len(last)-1]
	again.If = merged
	if want := append(plainly(b.Steps, func(trialStep) bool { return false }), plain(again)); !reflect.DeepEqual(got, want) {
		t.Errorf("the steps are\n%+v\nand in docs/usage.md\n%+v", got, want)
	}
	// What is applied without an approval is a merged commit, on a file.
	i := slices.IndexFunc(a.Steps, func(s trialStep) bool { return s.ID == "applied" })
	if i < 0 || a.Steps[i].With["coordinator"] != "sqlite:${{ runner.temp }}/trial-log.db" || a.Steps[i].With["head"] != "${{ steps.before.outputs.commit }}" {
		t.Errorf("the apply of the trial: %+v", a.Steps)
	}
}

func TestApplyTrialIsTheExample(t *testing.T) {
	page, trial, text := handWorkflows(t, "tfbraid apply", "trial-apply.yml")
	checkHand(t, trial, text)
	if trial.RunName != page.RunName || !reflect.DeepEqual(trial.On, page.On) {
		t.Errorf("it is started with %v, named %q", trial.On, trial.RunName)
	}
	if want := strings.Replace(page.Concurrency.(string), "tfbraid-", "trial-", 1); trial.Concurrency != want {
		t.Errorf("concurrency is %v, want %v", trial.Concurrency, want)
	}
	if len(trial.Jobs) != len(page.Jobs)+1 {
		t.Errorf("%d jobs, and in docs/usage.md %d", len(trial.Jobs), len(page.Jobs))
	}
	log := trial.Jobs["trial-log"]
	if log.Environment != nil || log.Needs != "check" || !maps.Equal(log.Permissions, map[string]string{"actions": "read"}) {
		t.Errorf("the job that hands on the file: %+v", log)
	}
	// Word for word: it is what the reviewer goes by.
	if a, b := trial.Jobs["check"], page.Jobs["check"]; len(b.Steps) == 0 || !reflect.DeepEqual(a, b) {
		t.Errorf("the job check is\n%+v\nand in docs/usage.md\n%+v", a, b)
	}
	if e := trial.Jobs["apply"].Environment; e != "approval-trial" {
		t.Errorf("the apply waits for the environment %v", e)
	}
	if n := trial.Jobs["apply"].Needs; !reflect.DeepEqual(n, []any{"check", "trial-log"}) {
		t.Errorf("the apply needs %v", n)
	}
	for _, name := range []string{"apply", "comment"} {
		a, b := trial.Jobs[name], page.Jobs[name]
		got := plainly(a.Steps, func(s trialStep) bool {
			return strings.HasPrefix(s.Uses, "opentofu/setup-opentofu@") || s.With["name"] == "trial-log"
		})
		if want := plainly(b.Steps, func(trialStep) bool { return false }); len(want) == 0 || !reflect.DeepEqual(got, want) {
			t.Errorf("the steps of the job %s are\n%+v\nand in docs/usage.md\n%+v", name, got, want)
		}
		want := maps.Clone(b.Permissions)
		delete(want, "id-token")
		if a.If != b.If || !maps.Equal(a.Permissions, want) {
			t.Errorf("the job %s: if %v, permissions %v", name, a.If, a.Permissions)
		}
	}
}
