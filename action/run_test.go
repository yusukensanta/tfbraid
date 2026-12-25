//go:build !windows

package action

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The stand-ins of run.sh. tfbraid records its arguments and its whole
// environment, which is what the engine and the code of a pull request
// inherit, and writes a report and a comment. gh records what it was asked
// and the token that it was given.
const (
	fakeTfbraid = `#!/usr/bin/env bash
printf '%s\n' "$*" >>"$FAKE/args"
env >"$FAKE/env"
while [ $# -gt 0 ]; do
  if [ "$1" = -markdown ]; then echo "### tfbraid" >"$2"; fi
  shift
done
cat "$FAKE/report"
`
	fakeRunGh = `#!/usr/bin/env bash
echo "gh token=${GH_TOKEN:-} $*" >>"$FAKE/gh"
for arg in "$@"; do
  if [ "$arg" = "body=@-" ]; then cat >"$FAKE/body"; fi
  # The comments that are there: the ID of one, if the test left one.
  if [ "$arg" = --paginate ] && [ -e "$FAKE/existing" ]; then cat "$FAKE/existing"; fi
done
[ ! -e "$FAKE/gh-fails" ] || exit 1
`
	approvedCommit = "0123456789abcdef0123456789abcdef01234567"
	approvedDigest = "sha256:3f79bb7b435b05321651daefd374cdc681dc06faa65e374e38337b88ca046dea"
	actionToken    = "ghs_tokenOfTheActionThatNobodyElseGets"
)

// action is one use of the action: a repository to run in, the stand-ins,
// and the environment that action.yml gives run.sh.
type action struct {
	t         *testing.T
	fake, dir string
	env       map[string]string
	// script is the script of the step: run.sh, or comment.sh for the
	// command comment.
	script string
}

func newAction(t *testing.T, command string) *action {
	t.Helper()
	for _, tool := range []string{"bash", "git", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	a := &action{t: t, fake: t.TempDir(), dir: t.TempDir(), script: "run.sh"}
	bin := filepath.Join(a.fake, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{"bin/gh": fakeRunGh, "tfbraid": fakeTfbraid} {
		if err := os.WriteFile(filepath.Join(a.fake, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	a.report(`{"schema_version": "1", "command": "` + command + `", "result": "ok", "head_sha": "` + approvedCommit + `",
		"transaction": {"id": "01KD4M2Y1F5G8H0J3K6M9P2R4S", "plan_digest": "` + approvedDigest + `"}}`)
	git := exec.Command("git", "init", "-q", "-b", "main", a.dir)
	if out, err := git.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	a.env = map[string]string{
		"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH"), "FAKE": a.fake, "HOME": a.fake,
		"TFBRAID_BIN": filepath.Join(a.fake, "tfbraid"), "RUNNER_TEMP": a.fake,
		"GITHUB_OUTPUT": filepath.Join(a.fake, "output"), "GITHUB_STEP_SUMMARY": filepath.Join(a.fake, "summary"),
		"GITHUB_REPOSITORY": "o/r", "GITHUB_ACTOR": "someone", "TFBRAID_ENGINE": "tofu",
		"INPUT_COMMAND": command, "INPUT_WORKING_DIRECTORY": a.dir, "INPUT_COORDINATOR": "s3://bucket/prefix", "INPUT_BASE": "main",
		"INPUT_HEAD": "", "INPUT_PR": "o/r#7", "INPUT_DIGEST": "", "INPUT_AUTO_APPROVE": "false", "INPUT_WAIT": "", "INPUT_ACTOR": "",
		"INPUT_APPLY_BASE": "false", "INPUT_SKIP_OUTPUTS": "false", "INPUT_ENGINE": "", "INPUT_INPUTS": "", "INPUT_COMMENT": "true",
		"INPUT_FAIL_ON_BLOCKED": "", "INPUT_GITHUB_TOKEN": actionToken, "PR_NUMBER": "", "PR_HEAD_SHA": "",
		// What a job has for its providers is the job's own, and stays.
		"AWS_SECRET_ACCESS_KEY": "of-the-job", "TF_VAR_name": "x", "HTTPS_PROXY": "http://proxy.invalid:3128",
	}
	return a
}

func (a *action) report(doc string) {
	a.t.Helper()
	if err := os.WriteFile(filepath.Join(a.fake, "report"), []byte(doc), 0o600); err != nil {
		a.t.Fatal(err)
	}
}

// run runs the script and returns what it printed and how it ended.
func (a *action) run() (out string, code int) {
	a.t.Helper()
	cmd := exec.Command("bash", a.script)
	for name, value := range a.env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	raw, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); ok {
		return string(raw), exit.ExitCode()
	} else if err != nil {
		a.t.Fatal(err)
	}
	return string(raw), 0
}

// read returns a file that a stand-in wrote, or "" if it was never started.
func (a *action) read(name string) string {
	a.t.Helper()
	data, err := os.ReadFile(filepath.Join(a.fake, name))
	if err != nil && !os.IsNotExist(err) {
		a.t.Fatal(err)
	}
	return string(data)
}

// The token of the action is for the comment. tfbraid hands its environment
// to the engine, and the engine to the providers, provisioners, and external
// programs of a pull request: none of them gets the token, under any name.
func TestRunKeepsTheTokenFromTfbraid(t *testing.T) {
	for _, command := range []string{"plan", "apply", "land", "status", "reconcile", "export"} {
		t.Run(command, func(t *testing.T) {
			a := newAction(t, command)
			a.env["INPUT_AUTO_APPROVE"] = "true"
			if command == "reconcile" || command == "status" || command == "export" || command == "land" {
				a.env["INPUT_AUTO_APPROVE"], a.env["INPUT_BASE"] = "false", ""
			}
			out, code := a.run()
			if code != 0 && command != "export" { // the stand-in prints no export
				t.Fatalf("exit %d\n%s", code, out)
			}
			env := a.read("env")
			if env == "" {
				t.Fatalf("tfbraid was not started\n%s", out)
			}
			if strings.Contains(env, actionToken) {
				for line := range strings.Lines(env) {
					if strings.Contains(line, actionToken) {
						t.Errorf("tfbraid has the token of the action in its environment: %s", strings.SplitN(line, "=", 2)[0])
					}
				}
			}
			for _, kept := range []string{"AWS_SECRET_ACCESS_KEY=of-the-job", "TF_VAR_name=x", "HTTPS_PROXY=http://proxy.invalid:3128"} {
				if !strings.Contains(env, kept+"\n") {
					t.Errorf("tfbraid lacks %s, which the job set", kept)
				}
			}
			// The comment is written with it, for the commands that have one.
			calls := a.read("gh")
			if commented := command == "plan" || command == "apply" || command == "land"; commented != (calls != "") {
				t.Errorf("calls of gh: %q", calls)
			}
			for line := range strings.Lines(calls) {
				if !strings.HasPrefix(line, "gh token="+actionToken+" api ") {
					t.Errorf("gh was called without the token: %s", line)
				}
			}
		})
	}
}

// A variable of the job itself is the job's own: a provider may need it.
func TestRunLeavesTheTokensOfTheJob(t *testing.T) {
	a := newAction(t, "plan")
	a.env["GITHUB_TOKEN"], a.env["GH_TOKEN"] = "of-the-job", "also-of-the-job"
	if out, code := a.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if env := a.read("env"); !strings.Contains(env, "GITHUB_TOKEN=of-the-job\n") || !strings.Contains(env, "GH_TOKEN=also-of-the-job\n") || strings.Contains(env, actionToken) {
		t.Errorf("the environment of tfbraid:\n%s", env)
	}
	if calls := a.read("gh"); !strings.Contains(calls, "gh token="+actionToken+" ") || strings.Contains(calls, "of-the-job") {
		t.Errorf("the comment is written with the token of the action: %q", calls)
	}
}

// A job that is given no token writes no comment, and says where the comment
// is: the file of the output comment-file, for a job that may write to the
// pull request and runs no code of it. So does a job that asks for none.
func TestRunWithoutATokenWritesNoComment(t *testing.T) {
	for name, set := range map[string]map[string]string{
		"no token":            {"INPUT_GITHUB_TOKEN": ""},
		"no comment":          {"INPUT_COMMENT": "false", "INPUT_GITHUB_TOKEN": ""},
		"no comment, a token": {"INPUT_COMMENT": "false"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, "plan")
			for k, v := range set {
				a.env[k] = v
			}
			out, code := a.run()
			if code != 0 {
				t.Fatalf("exit %d\n%s", code, out)
			}
			if calls := a.read("gh"); calls != "" {
				t.Errorf("gh was called: %s", calls)
			}
			if said := strings.Contains(out, "no token, so no comment is written"); said != (a.env["INPUT_COMMENT"] == "true") {
				t.Errorf("the script says that it has no token: %t\n%s", said, out)
			}
			// The outputs and the files are there all the same.
			output := a.read("output")
			for _, want := range []string{"result=ok\n", "digest=" + approvedDigest + "\n", "commit=" + approvedCommit + "\n",
				"comment-file=" + filepath.Join(a.fake, "tfbraid-plan-comment.md") + "\n"} {
				if !strings.Contains(output, want) {
					t.Errorf("the outputs lack %q:\n%s", want, output)
				}
			}
			if comment := a.read("tfbraid-plan-comment.md"); comment != "### tfbraid\n" || a.read("summary") != comment {
				t.Errorf("the comment file %q, the summary %q", comment, a.read("summary"))
			}
		})
	}
}

// The comment goes to gh as text, with the marker by which the next run
// finds it.
func TestRunPostsTheComment(t *testing.T) {
	a := newAction(t, "plan")
	if out, code := a.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if body := a.read("body"); !strings.HasPrefix(body, "<!-- tfbraid:plan:") || !strings.HasSuffix(body, " -->\n### tfbraid\n") {
		t.Errorf("the comment that was posted: %q", body)
	}
}

// What tfbraid wrote is read once, right after it ends, and the outputs, the
// summary, and the comment are made of that reading. A plan runs code of the
// pull request, and a process that such code left can rewrite the report and
// the comment file afterwards: here one does, a second after tfbraid ends,
// while every call of jq takes its time. Nothing of what it wrote is reported.
//
// This is what the script can do, and not a proof of the report: a rewrite
// that comes before the reading is taken for what tfbraid wrote.
func TestRunReadsWhatTfbraidWroteOnce(t *testing.T) {
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Skip("jq is not installed")
	}
	a := newAction(t, "plan")
	const forgedCommit, forgedDigest = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	tfbraid := `#!/usr/bin/env bash
md=""; while [ $# -gt 0 ]; do if [ "$1" = -markdown ]; then md=$2; fi; shift; done
echo "### the plan that tfbraid made" >"$md"
( sleep 1
  echo "### a plan that was made up" >"$md"
  echo '{"schema_version": "1", "command": "plan", "result": "ok", "head_sha": "` + forgedCommit + `", "transaction": {"id": "01KD4M2Y1F5G8H0J3K6M9P2R4S", "plan_digest": "` + forgedDigest + `"}}' >"$RUNNER_TEMP/tfbraid-plan-report.json"
  touch "$FAKE/rewritten"
) </dev/null >/dev/null 2>&1 &
cat "$FAKE/report"
`
	slow := "#!/usr/bin/env bash\nsleep 0.5\nexec '" + jq + "' \"$@\"\n"
	for name, script := range map[string]string{"tfbraid": tfbraid, "bin/jq": slow} {
		if err := os.WriteFile(filepath.Join(a.fake, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	out, code := a.run()
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if a.read("rewritten") == "" && a.read("tfbraid-plan-comment.md") != "### a plan that was made up\n" {
		t.Fatal("the files were not rewritten while the script ran: the test shows nothing")
	}
	output := a.read("output")
	if !strings.Contains(output, "commit="+approvedCommit+"\n") || !strings.Contains(output, "digest="+approvedDigest+"\n") ||
		strings.Contains(output, forgedCommit) || strings.Contains(output, forgedDigest) {
		t.Errorf("the outputs are not those of what tfbraid wrote:\n%s", output)
	}
	if summary := a.read("summary"); summary != "### the plan that tfbraid made\n" {
		t.Errorf("the summary: %q", summary)
	}
	if body := a.read("body"); !strings.HasSuffix(body, " -->\n### the plan that tfbraid made\n") {
		t.Errorf("the comment that was posted: %q", body)
	}
}

// action.yml has no token of its own: the input is empty unless the user
// gives one. The step that runs tfbraid gets a given token under a name of
// its own, which the script takes out of the environment, and only when a
// comment is to be written: as GH_TOKEN or GITHUB_TOKEN, tfbraid and the
// engine would inherit it. The command comment has a step of its own, which
// installs and runs nothing but its script.
func TestActionPassesTheTokenForTheCommentOnly(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var action struct {
		Inputs map[string]struct {
			Default  *string
			Required bool
		}
		Outputs map[string]struct{ Value string }
		Runs    struct {
			Steps []struct {
				ID, If, Run, Uses string
				Env               map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(data, &action); err != nil {
		t.Fatal(err)
	}
	if token, ok := action.Inputs["github-token"]; !ok || token.Default == nil || *token.Default != "" || token.Required {
		t.Errorf("the input github-token: %+v, want one that is empty unless it is given", token)
	}
	steps := map[string]bool{}
	for _, step := range action.Runs.Steps {
		steps[step.ID] = true
		switch step.ID {
		case "run":
			if !strings.Contains(step.Run, "action/run.sh") || step.If != "inputs.command != 'comment'" {
				t.Errorf("the step run runs %q if %q", step.Run, step.If)
			}
			for name, value := range step.Env {
				switch {
				case name == "INPUT_GITHUB_TOKEN":
					if value != "${{ inputs.comment == 'true' && inputs.github-token || '' }}" {
						t.Errorf("%s is %q: the token is for a comment, and for nothing else", name, value)
					}
				case strings.Contains(value, "token") || strings.Contains(strings.ToUpper(name), "TOKEN") || strings.Contains(value, "secrets."):
					t.Errorf("the step that runs tfbraid gets %s: %s", name, value)
				}
			}
			if _, ok := step.Env["INPUT_GITHUB_TOKEN"]; !ok {
				t.Error("the step that runs tfbraid has no token for the comment")
			}
		case "comment":
			if !strings.Contains(step.Run, "action/comment.sh") || step.If != "inputs.command == 'comment'" ||
				step.Env["INPUT_GITHUB_TOKEN"] != "${{ inputs.github-token }}" || step.Env["INPUT_HEAD"] != "${{ inputs.head }}" {
				t.Errorf("the step comment: %+v", step)
			}
			for name, value := range step.Env {
				if strings.Contains(value, "github.token") || name == "GH_TOKEN" || name == "GITHUB_TOKEN" {
					t.Errorf("the step comment gets %s: %s", name, value)
				}
			}
		default:
			// Everything else installs tfbraid, which a comment does not need.
			if !strings.HasPrefix(step.If, "inputs.command != 'comment'") {
				t.Errorf("the step %q %s runs for the command comment: if %q", step.ID, step.Uses, step.If)
			}
		}
	}
	if !steps["run"] || !steps["comment"] {
		t.Fatalf("action.yml has the steps %v", steps)
	}
	// What a later step reads comes from whichever of the two ran.
	for _, name := range []string{"result", "digest", "commit", "transaction", "report", "comment-file", "exit-code"} {
		if want := "${{ steps.run.outputs." + name + " || steps.comment.outputs." + name + " }}"; action.Outputs[name].Value != want {
			t.Errorf("the output %s is %q, want %q", name, action.Outputs[name].Value, want)
		}
	}
}
