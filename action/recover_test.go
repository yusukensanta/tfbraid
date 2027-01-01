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

	"github.com/yusukensanta/tfbraid/internal/registry"
)

// recoveredTx is the transaction that a test of command recover names.
const recoveredTx = someTransaction

// arguments returns what the stand-in of a.stub was started with, one
// argument in each element.
func (a *action) arguments() []string {
	a.t.Helper()
	text := a.read("args")
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(strings.TrimPrefix(text, "<"), ">\n"), ">\n<")
}

// A recover is tfbraid recover with the transaction, the directory, the
// coordinator, and who asks, and nothing else. What it did is in the log, in
// the summary, and in the outputs, and no comment is written.
func TestRunRecover(t *testing.T) {
	t.Parallel()
	a := newAction(t, "recover")
	a.stub(0)
	a.report(`{"schema_version": "1", "command": "recover", "result": "ok", "transaction": {"id": "` + recoveredTx + `", "status": "COMMITTED"}}`)
	// What a job could give as well: a pull request, and a token.
	a.env["INPUT_PR"], a.env["PR_NUMBER"] = "o/r#7", "7"
	out, code := a.run()
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	want := []string{
		"recover", "-coordinator", "s3://bucket/prefix", "-dir", a.dir, "-actor", "human:someone", recoveredTx,
		"-json", "-markdown", filepath.Join(a.fake, "tfbraid-recover-comment.md"),
	}
	if got := a.arguments(); !slices.Equal(got, want) {
		t.Errorf("tfbraid was started with\n%q\nwant\n%q", got, want)
	}
	if got, want := ended(out), "tfbraid recover: ended with exit code 0, result ok, transaction "+recoveredTx+" COMMITTED"; !slices.Equal(got, []string{want}) {
		t.Errorf("the log says %q, want %q\n%s", got, want, out)
	}
	if summary := a.read("summary"); summary != "### tfbraid\n" {
		t.Errorf("the summary of the run: %q", summary)
	}
	outputs := a.read("output")
	for _, line := range []string{
		"result=ok\n", "exit-code=0\n", "transaction=" + recoveredTx + "\n", "digest=\n", "commit=\n",
		"report=" + filepath.Join(a.fake, "tfbraid-recover-report.json") + "\n", "comment-file=" + filepath.Join(a.fake, "tfbraid-recover-comment.md") + "\n",
	} {
		if !strings.Contains(outputs, line) {
			t.Errorf("the outputs lack %q:\n%s", line, outputs)
		}
	}
	if report, err := os.ReadFile(filepath.Join(a.fake, "tfbraid-recover-report.json")); err != nil || !strings.Contains(string(report), `"command": "recover"`) {
		t.Errorf("the report: %v\n%s", err, report)
	}
	if calls := a.read("gh"); calls != "" || strings.Contains(out, "comment") {
		t.Errorf("a recover writes no comment: %q\n%s", calls, out)
	}
	if strings.Contains(out, "warning") {
		t.Errorf("a warning:\n%s", out)
	}
}

// How a recover ended is in the log with what it found: the codes of the
// findings, which are words of tfbraid, and nothing that a report worded.
func TestRunRecoverSaysWhatItFound(t *testing.T) {
	t.Parallel()
	transaction := func(status string) string {
		return `"transaction": {"id": "` + recoveredTx + `", "status": "` + status + `"}`
	}
	for name, c := range map[string]struct {
		fields, result string
		code           int
		want           string
	}{
		"partial":            {transaction("PARTIAL") + `, "findings": [{"code": "PARTIAL_APPLY"}]`, "needs_attention", 4, "result needs_attention, transaction " + recoveredTx + " PARTIAL, findings PARTIAL_APPLY"},
		"in doubt":           {transaction("QUARANTINED") + `, "findings": [{"code": "IN_DOUBT"}, {"code": "DRIFT_IN_RANGE"}, {"code": "IN_DOUBT"}]`, "needs_attention", 4, "result needs_attention, transaction " + recoveredTx + " QUARANTINED, findings DRIFT_IN_RANGE, IN_DOUBT"},
		"an error":           {`"error": "transaction has ended"`, "error", 1, "result error"},
		"a code with a line": {transaction("PARTIAL") + `, "findings": [{"code": "PARTIAL_APPLY\n::error::worded"}]`, "needs_attention", 4, "result needs_attention, transaction " + recoveredTx + " PARTIAL"},
		"a code of words":    {transaction("PARTIAL") + `, "findings": [{"code": "worded, and more"}, {"code": 7}]`, "needs_attention", 4, "result needs_attention, transaction " + recoveredTx + " PARTIAL"},
		"findings of words":  {transaction("PARTIAL") + `, "findings": "worded"`, "needs_attention", 4, "result needs_attention, transaction " + recoveredTx + " PARTIAL"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAction(t, "recover")
			a.stub(c.code)
			a.report(`{"schema_version": "1", "command": "recover", "result": "` + c.result + `", ` + c.fields + `}`)
			out, code := a.run()
			want := "tfbraid recover: ended with exit code " + string(rune('0'+c.code)) + ", " + c.want
			if got := ended(out); code != c.code || !slices.Equal(got, []string{want}) || strings.Contains(out, "worded") || strings.Contains(out, "::error::") {
				t.Errorf("exit %d, the log says %q, want %q\n%s", code, got, want, out)
			}
			if !strings.Contains(a.read("output"), "exit-code="+string(rune('0'+c.code))+"\n") || a.read("summary") == "" {
				t.Errorf("outputs %q, summary %q", a.read("output"), a.read("summary"))
			}
		})
	}
}

// The ID of the transaction is taken only in the form that tfbraid asks of
// one, and the script decides as tfbraid does. Anything else ends the step
// before tfbraid is started, and is printed nowhere: it could be an option,
// or a line that the runner takes for a command.
func TestRunRecoverTakesOnlyTheIDOfATransaction(t *testing.T) {
	t.Parallel()
	for name, value := range map[string]string{
		"an ID":                     recoveredTx,
		"one letter":                "a",
		"small letters":             "01kd4m2y1f5g8h0j3k6m9p2r4s",
		"40 characters":             strings.Repeat("Z", 40),
		"41 characters":             strings.Repeat("Z", 41),
		"nothing":                   "",
		"space":                     " ",
		"the option to release":     "-release",
		"an option with two":        "--release",
		"an option behind it":       recoveredTx + " -release",
		"an option before it":       "-release " + recoveredTx,
		"space behind it":           recoveredTx + " ",
		"a line behind it":          recoveredTx + "\n",
		"a second line":             recoveredTx + "\n-release",
		"a command of the runner":   "::error::" + recoveredTx,
		"a line with such a one":    recoveredTx + "\n::error::x",
		"a path":                    "../" + recoveredTx,
		"a pattern":                 "*",
		"a substitution":            "$(echo " + recoveredTx + ")",
		"a hyphen":                  "01KD4M2Y-1F5G8H0J3K6M9P2R4S",
		"an underscore":             "01KD4M2Y_1F5G8H0J3K6M9P2R4S",
		"a letter with an accent":   "01KD4M2Y1F5G8H0J3K6M9P2R4é",
		"a letter of full width":    "01KD4M2Y1F5G8H0J3K6M9P2R4Ｓ",
		"a digit of another script": "٠1KD4M2Y1F5G8H0J3K6M9P2R4S",
	} {
		for _, locale := range []string{"C", "en_US.UTF-8", "tr_TR.UTF-8", "et_EE.UTF-8"} {
			a := newAction(t, "recover")
			a.stub(0)
			a.env["INPUT_TX"], a.env["LC_ALL"], a.env["LANG"] = value, locale, locale
			out, code := a.run()
			args := a.arguments()
			if registry.ValidID(value) {
				if code != 0 || !slices.Contains(args, value) || slices.Contains(args, "-release") {
					t.Errorf("%s in %s: exit %d, arguments %q\n%s", name, locale, code, args, out)
				}
				continue
			}
			// A locale that the machine does not have gives warnings of bash.
			if code != 1 || args != nil || strings.Count(out, "::error title=tfbraid::set tx: ") != 1 || strings.Count(out, "::") != 2 {
				t.Errorf("%s in %s: exit %d, arguments %q\n%s", name, locale, code, args, out)
			}
			if value != "" && value != " " && value != "*" && strings.Contains(out, strings.TrimSpace(value)) {
				t.Errorf("%s in %s: the script prints what it was given:\n%s", name, locale, out)
			}
		}
	}
}

// A recover is for one transaction, in a run started by hand or through the
// API: workflow_dispatch is the one event that the action runs it on. The
// event of a run that calls a workflow is that of the caller, and a recover
// as a step behind an apply has the event of the apply.
func TestRunRecoverNeedsAPersonToStartIt(t *testing.T) {
	t.Parallel()
	events := []string{
		"workflow_dispatch", "", " ", "workflow_call", "merge_group", "schedule", "workflow_run", "issue_comment", "push", "pull_request",
		"pull_request_target", "pull_request_review", "repository_dispatch", "deployment", "deployment_status", "check_suite", "release", "dynamic",
		"Workflow_Dispatch", "WORKFLOW_DISPATCH", "workflow_dispatch ", " workflow_dispatch", "workflow_dispatch\n", "workflow_dispatch\npush",
		"push\nworkflow_dispatch", "workflow_dispatch,push", "workflow-dispatch", "workflow_dispatc", "workflow_dispatchh", "*", "workflow_*",
	}
	var accepted []string
	for _, event := range events {
		a := newAction(t, "recover")
		a.stub(0)
		a.env["GITHUB_EVENT_NAME"] = event
		out, code := a.run()
		if code == 0 && slices.Contains(a.arguments(), recoveredTx) {
			accepted = append(accepted, event)
			continue
		}
		// The script refuses pull_request_target for every command, before
		// it looks at the command.
		said := "recover is for a run started by hand or through the API"
		if event == "pull_request_target" {
			said = "tfbraid does not run on pull_request_target"
		}
		if code != 1 || a.read("args") != "" || !strings.HasPrefix(out, "::error title=tfbraid::"+said) {
			t.Errorf("on %q: exit %d, arguments %q\n%s", event, code, a.read("args"), out)
		}
	}
	if !slices.Equal(accepted, []string{"workflow_dispatch"}) {
		t.Errorf("a recover runs on %q, want on workflow_dispatch and on nothing else", accepted)
	}
	// A run that has no name of an event at all.
	a := newAction(t, "recover")
	delete(a.env, "GITHUB_EVENT_NAME")
	if out, code := a.run(); code != 1 || a.read("args") != "" || !strings.HasPrefix(out, "::error title=tfbraid::recover is for a run started by hand or through the API") {
		t.Errorf("without an event: exit %d, arguments %q\n%s", code, a.read("args"), out)
	}
	// Every other command runs as before on such an event.
	a = newAction(t, "status")
	a.env["GITHUB_EVENT_NAME"], a.env["INPUT_BASE"] = "schedule", ""
	if out, code := a.run(); code != 0 || !strings.HasPrefix(a.read("args"), "status ") {
		t.Errorf("status on a schedule: exit %d\n%s", code, out)
	}
}

// Nothing that the action is given makes a recover release a transaction
// without looking, take a kept state, forget the base, or approve anything:
// every input set, and the variables that such an input would have.
func TestRunRecoverPassesNothingElse(t *testing.T) {
	t.Parallel()
	a := newAction(t, "recover")
	a.stub(0)
	for _, row := range inputsTable(t) {
		if row.forAll || notForAll[row.variable] != "" || row.name == "tx" || row.name == "base" || row.name == "comment-author" || row.name == "working-directory" {
			continue
		}
		a.env[row.variable] = "true"
	}
	for _, name := range []string{"RELEASE", "STATE", "SHOW", "FORGET_BASE", "KEEP_STATE", "INPUTS", "DIGEST"} {
		a.env["INPUT_"+name] = "true"
	}
	a.env["INPUT_ACTOR"], a.env["INPUT_ENGINE"] = "agent:recoverer", "/opt/tofu"
	out, code := a.run()
	want := []string{
		"recover", "-coordinator", "true", "-dir", a.dir, "-engine", "/opt/tofu", "-actor", "agent:recoverer", recoveredTx,
		"-json", "-markdown", filepath.Join(a.fake, "tfbraid-recover-comment.md"),
	}
	if got := a.arguments(); code != 0 || !slices.Equal(got, want) {
		t.Errorf("exit %d, tfbraid was started with\n%q\nwant\n%q\n%s", code, got, want, out)
	}

	// The action has no input of such a name, and the script no such option.
	data, err := os.ReadFile(filepath.Join("..", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var action struct {
		Inputs map[string]any
		Runs   struct {
			Steps []struct {
				ID  string
				Env map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(data, &action); err != nil {
		t.Fatal(err)
	}
	for name := range action.Inputs {
		for _, word := range []string{"release", "state", "show", "forget"} {
			if strings.Contains(name, word) {
				t.Errorf("action.yml has the input %s", name)
			}
		}
	}
	// The step that runs tfbraid is given the input, and so is the first
	// step, which warns where another command is given it. No other step is,
	// and no step has it under another name.
	given := map[string]string{}
	for _, step := range action.Runs.Steps {
		for name, value := range step.Env {
			if name == "INPUT_TX" || strings.Contains(value, "inputs.tx") {
				given[step.ID+" "+name] = value
			}
		}
	}
	if want := map[string]string{"inputs INPUT_TX": "${{ inputs.tx }}", "run INPUT_TX": "${{ inputs.tx }}"}; !maps.Equal(given, want) {
		t.Errorf("action.yml gives the input tx as %v, want %v", given, want)
	}
	script, err := os.ReadFile("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(script), "\n") {
		code, _, _ := strings.Cut(line, "#")
		if regexp.MustCompile(`(^|[\s("'])-{1,2}(release|state|show|forget-base|keep-state)(["')\s]|$)`).MatchString(code) {
			t.Errorf("run.sh has the line %q", line)
		}
	}
	// One place gives the ID to tfbraid, as one word of its own.
	if n := strings.Count(string(script), "$tx"); n != 2 || !strings.Contains(string(script), `matches "$tx" '^[0-9A-Za-z]{1,40}$'`) || !strings.Contains(string(script), `args+=("$tx")`) {
		t.Errorf("run.sh uses the ID %d times", n)
	}
}

// With a base, a recover goes by the settings and the backend of that
// commit, so it takes the base as a landing does: the branch of origin, which
// is fetched, or the whole ID of a commit, and nothing that may be old.
func TestRunRecoverTakesTheBaseBranchAsItIsNow(t *testing.T) {
	t.Parallel()
	remote := t.TempDir()
	sh(t, remote, "git init -q -b main . && git commit -q --allow-empty -m one")
	const cannot = "could not fetch the base branch from origin, and a recover must not go by a commit of it that may be old"
	const notForm = "base is not a branch of origin in the form origin/NAME, and not the whole ID of a commit. A recover goes by the settings and the backend of the base branch as origin has it now"
	for name, tt := range map[string]struct {
		base, before string
		want         string // what tfbraid is given, or what is said for a refusal
		fetched      bool
	}{
		"none":                   {"", "", "", false},
		"the branch of origin":   {"origin/main", "", "refs/remotes/origin/main", true},
		"the whole name":         {"refs/remotes/origin/main", "", "refs/remotes/origin/main", true},
		"the whole ID":           {"<ID>", "", "<ID>", false},
		"the bare name":          {"main", "", notForm, false},
		"a commit before it":     {"origin/main~1", "", notForm, false},
		"HEAD":                   {"HEAD", "", notForm, false},
		"a part of an ID":        {"0123456", "", notForm, false},
		"an origin out of reach": {"origin/main", "git remote set-url origin /nowhere", cannot, false},
		"origin/HEAD":            {"origin/HEAD", "", cannot, false},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, "recover")
			a.stub(0)
			dir := t.TempDir()
			sh(t, dir, "git clone -q file://"+remote+" .")
			old := sh(t, dir, "git rev-parse HEAD")
			now := sh(t, remote, "git commit -q --allow-empty -m 'for "+name+"' && git rev-parse HEAD")
			if tt.before != "" {
				sh(t, dir, tt.before)
			}
			base, want := strings.Replace(tt.base, "<ID>", old, 1), strings.Replace(tt.want, "<ID>", old, 1)
			a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_BASE"] = dir, base
			out, code := a.run()
			args := a.arguments()
			if strings.Contains(want, " ") {
				if code != 1 || args != nil || !strings.Contains(out, "::error title=tfbraid::"+want) {
					t.Errorf("exit %d, arguments %q\n%s", code, args, out)
				}
			} else if i := slices.Index(args, "-base"); code != 0 || (i < 0) != (want == "") || i >= 0 && args[i+1] != want || !slices.Contains(args, recoveredTx) {
				t.Errorf("exit %d, arguments %q\n%s", code, args, out)
			}
			if got := sh(t, dir, "git rev-parse refs/remotes/origin/main") == now; got != tt.fetched {
				t.Errorf("origin/main is as origin has it: %t, want %t\n%s", got, tt.fetched, out)
			}
		})
	}
}

// A recover makes a checkout of the commit that was applied: a shallow clone
// does not have it, and the step says what to change.
func TestRunRecoverRefusesAShallowClone(t *testing.T) {
	t.Parallel()
	remote := t.TempDir()
	sh(t, remote, "git init -q -b main . && git commit -q --allow-empty -m one && git commit -q --allow-empty -m two")
	a := newAction(t, "recover")
	dir := t.TempDir()
	sh(t, dir, "git clone -q --depth 1 file://"+remote+" .")
	a.env["INPUT_WORKING_DIRECTORY"] = dir
	out, code := a.run()
	if code != 1 || a.read("args") != "" || !strings.Contains(out, "::error title=tfbraid::the checkout is shallow, so the commits of the transaction are missing: set fetch-depth: 0") {
		t.Errorf("exit %d, arguments %q\n%s", code, a.read("args"), out)
	}
}

// The binary is asked about the directory before the script runs git, for a
// recover as for every command, and isolation is refused with it by the
// first step.
func TestRunRecoverAsksAboutTheDirectoryFirst(t *testing.T) {
	t.Parallel()
	a := newAction(t, "recover")
	a.wrapTools("git")
	out, code := a.run()
	if code != 0 || !strings.HasPrefix(a.read("checked"), "check-directory "+a.dir+"\n") || strings.Contains(a.read("checked"), "check-settings") {
		t.Errorf("exit %d, asked %q\n%s", code, a.read("checked"), out)
	}
	// A directory that a link leads out of the repository: tfbraid refuses
	// it, and the script runs no git and does not start the command.
	a = newAction(t, "recover")
	outside := t.TempDir()
	sh(t, outside, "git init -q -b main .")
	if err := os.Symlink(outside, filepath.Join(a.dir, "module")); err != nil {
		t.Fatal(err)
	}
	a.env["INPUT_WORKING_DIRECTORY"] = filepath.Join(a.dir, "module")
	out, code = a.run()
	if code != 1 || a.read("args") != "" || !strings.Contains(out, "::error title=tfbraid::working-directory cannot be used") {
		t.Errorf("exit %d, arguments %q\n%s", code, a.read("args"), out)
	}

	for variable, value := range notForAll {
		a := newInputs(t, "recover")
		a.env[variable] = value
		if out, code := a.run(); code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::") {
			t.Errorf("%s with recover: exit %d\n%s", variable, code, out)
		}
	}
}

// The example of docs/usage/github-actions.md for a recover: a person starts
// it with the ID of the transaction, behind the environment of the applies,
// and the job may read the repository and take the role, and nothing else.
func TestRecoverExample(t *testing.T) {
	t.Parallel()
	w := handExample(t, "tfbraid recover")
	want := map[string]any{"workflow_dispatch": map[string]any{"inputs": map[string]any{
		"tx": map[string]any{"description": "ID of the transaction, as tfbraid status and the report of the apply show it", "required": true},
	}}}
	if !reflect.DeepEqual(w.On, want) {
		t.Errorf("it runs on %v", w.On)
	}
	if w.RunName != "recover transaction ${{ inputs.tx }}" || w.Concurrency != "tfbraid-recover-${{ inputs.tx }}" {
		t.Errorf("named %q, concurrency %v", w.RunName, w.Concurrency)
	}
	// One group for each transaction, above: the recover of another one
	// does not cancel a run that waits for its approval. The group is a name
	// that GitHub reads, and the input in it is run nowhere.
	// Nothing sets a variable for the whole workflow.
	if w.Env != nil {
		t.Errorf("the workflow sets %v", w.Env)
	}
	job := w.Jobs["recover"]
	// The job says where the coordinator is, and sets nothing else: no
	// step has a variable, so no input and no secret is one.
	if !maps.Equal(job.Env, map[string]string{"TFBRAID_COORDINATOR": "s3://my-bucket/tfbraid/v1/prod"}) {
		t.Errorf("the job sets %v", job.Env)
	}
	// The environment of the applies, which is what the example of an apply
	// by hand names.
	if apply := handExample(t, "tfbraid apply").Jobs["apply"]; len(w.Jobs) != 1 || job.Environment != "tfbraid-apply" || job.Environment != apply.Environment ||
		!maps.Equal(job.Permissions, map[string]string{"contents": "read", "id-token": "write"}) || !maps.Equal(job.Permissions, apply.Permissions) {
		t.Errorf("jobs %d, permissions %v, environment %v", len(w.Jobs), job.Permissions, job.Environment)
	}
	checkSequence(t, "recover", job.Steps, checkout, "run: terraform init", "recover: "+tfbraidAction, upload)
	if len(job.Steps) != 4 || job.If != nil || job.Needs != nil || len(job.Outputs) != 0 {
		t.Fatalf("if %v, needs %v, outputs %v, the steps: %+v", job.If, job.Needs, job.Outputs, job.Steps)
	}
	// The upload is the one step with a condition: it keeps the report of a
	// recover that failed, too, and does not run where there is none, as
	// when the step ended before tfbraid was started.
	for n, s := range job.Steps {
		if want := map[bool]string{true: "${{ !cancelled() && steps.recover.outputs.report != '' }}"}[n == 3]; s.If != want || s.Env != nil || s.ContinueOnError != nil {
			t.Errorf("step %d: if %q, env %v, continue-on-error %v", n, s.If, s.Env, s.ContinueOnError)
		}
	}
	if job.Steps[2].ID != "recover" {
		t.Errorf("the step of the action has the ID %q, and the upload reads the outputs of recover", job.Steps[2].ID)
	}
	// The default branch, with the history and the branches: no ref.
	if checkout := job.Steps[0]; !strings.HasPrefix(checkout.Uses, "actions/checkout@") || !maps.Equal(checkout.With, map[string]string{"fetch-depth": "0"}) {
		t.Errorf("the checkout: %+v", checkout)
	}
	if step := job.Steps[2]; step.Uses != ownUses || !maps.Equal(step.With, map[string]string{"command": "recover", "tx": "${{ inputs.tx }}", "base": "origin/main"}) {
		t.Errorf("the recover: %+v", step)
	}
	if with := job.Steps[3].With; !maps.Equal(with, uploadOf("recover", "30")) {
		t.Errorf("the upload: %v", with)
	}
}

// A recover has no blocked result, and the table of the inputs does not
// list fail-on-blocked for it: the first step warns about the input, and the
// script does not go by it. Whatever tfbraid ends with ends the step.
func TestRunRecoverDoesNotUseFailOnBlocked(t *testing.T) {
	t.Parallel()
	for _, row := range inputsTable(t) {
		if row.name == "fail-on-blocked" && (slices.Contains(row.commands, "recover") || !slices.Contains(row.commands, "apply")) {
			t.Errorf("action/inputs.txt has fail-on-blocked for %v", row.commands)
		}
	}
	for _, value := range []string{"", "false", "true"} {
		for _, exit := range []int{0, 3, 4} {
			a := newAction(t, "recover")
			a.stub(exit)
			a.env["INPUT_FAIL_ON_BLOCKED"] = value
			out, code := a.run()
			if code != exit || strings.Contains(out, "blocked") || !slices.Contains(a.arguments(), recoveredTx) {
				t.Errorf("fail-on-blocked %q, tfbraid ended with %d: exit %d\n%s", value, exit, code, out)
			}
		}
		a := newInputs(t, "recover")
		a.env["INPUT_FAIL_ON_BLOCKED"] = value
		out, code := a.run()
		if warned := strings.Contains(out, "::warning title=tfbraid::the command recover does not use the input fail-on-blocked"); code != 0 || warned != (value != "") {
			t.Errorf("fail-on-blocked %q with recover: exit %d\n%s", value, code, out)
		}
	}
	// For an apply the input still decides.
	a := newAction(t, "apply")
	a.stub(3)
	a.env["INPUT_FAIL_ON_BLOCKED"], a.env["INPUT_AUTO_APPROVE"] = "false", "true"
	if out, code := a.run(); code != 0 {
		t.Errorf("an apply that is blocked, with fail-on-blocked false: exit %d\n%s", code, out)
	}
}
