//go:build !windows

package action

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
}

func newAction(t *testing.T, command string) *action {
	t.Helper()
	for _, tool := range []string{"bash", "git", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	a := &action{t: t, fake: t.TempDir(), dir: t.TempDir()}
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
	cmd := exec.Command("bash", "run.sh")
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
