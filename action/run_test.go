//go:build !windows

package action

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"go.yaml.in/yaml/v3"

	_ "github.com/yusukensanta/tfbraid/internal/tx"
)

// The stand-ins of run.sh. tfbraid records its arguments and its whole
// environment, which is what the engine and the code of a pull request
// inherit, and writes a report and a comment. What it says about the directory
// is the answer of the real one, REAL. gh records what it was asked and the
// token that it was given.
const (
	fakeTfbraid = `#!/usr/bin/env bash
case $1 in
  check-*) echo "$*" >>"$FAKE/checked" ;;
esac
case $1 in
  check-settings) if [ -e "$FAKE/settings-refused" ]; then exit 10; else exit 0; fi ;;
  check-directory) exec 'REAL' "$@" ;;
esac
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
  # The comments that are there, as the API lists them: those that the test
  # left, or none.
  if [ "$arg" = --paginate ]; then cat "$FAKE/comments.json" 2>/dev/null || echo "[]"; fi
done
env | grep -E '^INPUT_GITHUB_TOKEN=' >>"$FAKE/tool-env"
[ ! -e "$FAKE/gh-fails" ] || exit 1
`
	// A tool that the scripts use, with a note of every variable of its
	// environment that has the token.
	wrappedTool = `#!/usr/bin/env bash
env | grep -F "` + actionToken + `" | sed "s|^|%[1]s: |" >>"$FAKE/tool-env"
exec "%[2]s" "$@"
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
	// real is a tfbraid built from this source.
	real string
	// clone is the repository that newAction made for run.sh. A test that
	// names the working directory "." runs there, and not in the checkout of
	// these tests, which is a shallow one in a job for a pull request.
	clone string
}

// tfbraid builds the program once for all tests, and TestMain deletes it. The
// cache of go test does not see what another process reads: a change of the
// packages counts through the import of internal/tx, and one of the program
// because its files are read here.
var tfbraid = sync.OnceValues(func() (string, error) {
	files, err := filepath.Glob("../cmd/tfbraid/*.go")
	if err != nil {
		return "", err
	}
	for _, file := range files {
		if _, err := os.ReadFile(file); err != nil {
			return "", err
		}
	}
	name := filepath.Join(buildDir, "tfbraid")
	if out, err := exec.Command("go", "build", "-o", name, "../cmd/tfbraid").CombinedOutput(); err != nil {
		return "", fmt.Errorf("go build: %w\n%s", err, out)
	}
	return name, nil
})

var buildDir string

func TestMain(m *testing.M) {
	var err error
	if buildDir, err = os.MkdirTemp("", "tfbraid-action-test-"); err != nil {
		panic(err)
	}
	moreAtOnce()
	code := m.Run()
	os.RemoveAll(buildDir)
	os.Exit(code)
}

// moreAtOnce lets twice as many tests run at once as the machine has
// processors, where -parallel is not given. A test of these waits for the
// processes of a script for most of its time, and for some it waits for a
// limit of seconds to pass: with as many tests as processors, which go test
// takes by itself, the processors stand still and the package takes half as
// long again. Not more than twice: a test of a call that hangs gives the calls
// that answer two seconds.
//
// Because tests and their subtests run at once, what a function looks at when
// every subtest of it is over belongs into t.Cleanup: a parallel subtest runs
// after the function has returned, so a statement after the loop sees nothing
// that it did.
func moreAtOnce() {
	flag.Parse()
	given := false
	flag.Visit(func(f *flag.Flag) { given = given || f.Name == "test.parallel" })
	if given {
		return
	}
	if err := flag.Set("test.parallel", strconv.Itoa(2*runtime.GOMAXPROCS(0))); err != nil {
		panic(err)
	}
}

func newAction(t *testing.T, command string) *action {
	t.Helper()
	for _, tool := range []string{"bash", "git", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	real, err := tfbraid()
	if err != nil {
		t.Fatal(err)
	}
	a := &action{t: t, fake: t.TempDir(), dir: t.TempDir(), script: "run.sh", real: real}
	a.clone = a.dir
	bin := filepath.Join(a.fake, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{"bin/gh": fakeRunGh, "tfbraid": a.standIn()} {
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
	if command == "land" || command == "recover" || command == "rollback" {
		// A landing takes origin/NAME or the whole ID of a commit, and the
		// clone of these tests has no origin: the commit is what is checked out.
		a.env["INPUT_BASE"] = ""
	}
	if command == "recover" || command == "rollback" {
		// A person starts it, and names the transaction.
		a.env["GITHUB_EVENT_NAME"], a.env["INPUT_TX"], a.env["INPUT_PR"] = "workflow_dispatch", recoveredTx, ""
	}
	return a
}

// standIn is the script in place of tfbraid.
func (a *action) standIn() string { return strings.Replace(fakeTfbraid, "REAL", a.real, 1) }

func (a *action) report(doc string) {
	a.t.Helper()
	if err := os.WriteFile(filepath.Join(a.fake, "report"), []byte(doc), 0o600); err != nil {
		a.t.Fatal(err)
	}
}

// run runs the script and returns what it printed and how it ended.
func (a *action) run() (out string, code int) {
	a.t.Helper()
	return a.runIn("")
}

// runIn runs the script from another directory than that of the scripts.
func (a *action) runIn(dir string) (out string, code int) {
	a.t.Helper()
	script, err := filepath.Abs(a.script)
	if err != nil {
		a.t.Fatal(err)
	}
	if dir == "" && a.clone != "" && filepath.Base(a.script) == "run.sh" && a.env["INPUT_WORKING_DIRECTORY"] == "." {
		dir = a.clone
	}
	cmd := exec.Command("bash", script)
	cmd.Dir = dir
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

// comments leaves the comments that the pull request has, as the API of
// GitHub lists them: each with its ID, the login of its author, and its body.
func (a *action) comments(list ...[3]string) {
	a.t.Helper()
	type user struct {
		Login string `json:"login"`
	}
	type comment struct {
		ID   json.RawMessage `json:"id"`
		User user            `json:"user"`
		Body string          `json:"body"`
	}
	var all []comment
	for _, c := range list {
		all = append(all, comment{ID: json.RawMessage(c[0]), User: user{c[1]}, Body: c[2]})
	}
	data, err := json.Marshal(all)
	if err != nil {
		a.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.fake, "comments.json"), data, 0o600); err != nil {
		a.t.Fatal(err)
	}
}

// wrapTools puts a stand-in before each tool that notes whether it was given
// the token, and then runs the tool.
func (a *action) wrapTools(tools ...string) {
	a.t.Helper()
	for _, tool := range tools {
		real, err := exec.LookPath(tool)
		if err != nil {
			a.t.Skipf("%s is not installed", tool)
		}
		if err := os.WriteFile(filepath.Join(a.fake, "bin", tool), fmt.Appendf(nil, wrappedTool, tool, real), 0o700); err != nil {
			a.t.Fatal(err)
		}
	}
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
	t.Parallel()
	for _, command := range []string{"plan", "apply", "land", "status", "reconcile", "export", "recover", "rollback"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			a := newAction(t, command)
			a.env["INPUT_AUTO_APPROVE"] = "true"
			if command == "reconcile" || command == "status" || command == "export" || command == "land" || command == "recover" || command == "rollback" {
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
	t.Parallel()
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
	t.Parallel()
	for name, set := range map[string]map[string]string{
		"no token":            {"INPUT_GITHUB_TOKEN": ""},
		"no comment":          {"INPUT_COMMENT": "false", "INPUT_GITHUB_TOKEN": ""},
		"no comment, a token": {"INPUT_COMMENT": "false"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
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
	t.Parallel()
	a := newAction(t, "plan")
	if out, code := a.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if body := a.read("body"); !strings.HasPrefix(body, "<!-- tfbraid:plan:") || !strings.HasSuffix(body, " -->\n### tfbraid\n") {
		t.Errorf("the comment that was posted: %q", body)
	}
}

// run.sh, where it comments itself, replaces only a comment of the token's
// own as well: see TestCommentReplacesOnlyACommentOfItsOwn.
func TestRunReplacesOnlyACommentOfItsOwn(t *testing.T) {
	t.Parallel()
	marker := func(a *action) string {
		sum := sha256.Sum256([]byte(a.dir))
		return "<!-- tfbraid:plan:" + hex.EncodeToString(sum[:])[:12] + " -->\n"
	}
	a := newAction(t, "plan")
	a.env["PR_NUMBER"] = "7"
	a.comments([3]string{"111", "github-actions[bot]", marker(a) + "first"}, [3]string{"222", "github-actions[bot]", marker(a) + "second"},
		[3]string{"999", "author-of-the-pull-request", marker(a) + "forged"})
	out, code := a.run()
	if calls := a.read("gh"); code != 0 || !strings.Contains(calls, " api -X PATCH repos/o/r/issues/comments/222 ") || strings.Count(calls, " -X ") != 1 {
		t.Errorf("exit %d, calls of gh:\n%s\n%s", code, calls, out)
	}
	b := newAction(t, "plan")
	b.env["PR_NUMBER"] = "7"
	b.comments([3]string{"999", "author-of-the-pull-request", marker(b) + "forged"}, [3]string{`"1/../2"`, "github-actions[bot]", marker(b) + "x"})
	out, code = b.run()
	if calls := b.read("gh"); code != 0 || !strings.Contains(calls, " api -X POST repos/o/r/issues/7/comments ") || strings.Count(calls, " -X ") != 1 {
		t.Errorf("exit %d, calls of gh:\n%s\n%s", code, calls, out)
	}
	c := newAction(t, "plan")
	c.env["PR_NUMBER"], c.env["INPUT_COMMENT_AUTHOR"] = "7", "my-app[bot]"
	c.comments([3]string{"111", "github-actions[bot]", marker(c) + "x"}, [3]string{"555", "my-app[bot]", marker(c) + "x"})
	out, code = c.run()
	if calls := c.read("gh"); code != 0 || !strings.Contains(calls, " api -X PATCH repos/o/r/issues/comments/555 ") {
		t.Errorf("exit %d, calls of gh:\n%s\n%s", code, calls, out)
	}
	d := newAction(t, "plan")
	d.env["INPUT_COMMENT_AUTHOR"] = "x y"
	if out, code := d.run(); code != 1 || !strings.Contains(out, "comment-author must be the login") || d.read("args") != "" {
		t.Errorf("exit %d\n%s", code, out)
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
// installs and runs nothing but its script, and so has the command approval.
func TestActionPassesTheTokenForTheCommentOnly(t *testing.T) {
	t.Parallel()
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
	// Whose comments are replaced: by default those of the token of a job,
	// and both scripts are told.
	if author := action.Inputs["comment-author"]; author.Default == nil || *author.Default != "github-actions[bot]" {
		t.Errorf("the input comment-author: %+v", author)
	}
	for _, step := range action.Runs.Steps {
		if (step.ID == "run" || step.ID == "comment" || step.ID == "merge") && step.Env["INPUT_COMMENT_AUTHOR"] != "${{ inputs.comment-author }}" {
			t.Errorf("the step %s is not told whose comments to replace: %q", step.ID, step.Env["INPUT_COMMENT_AUTHOR"])
		}
	}
	// Neither a comment, nor the check of an approval, nor a merge needs tfbraid.
	const installs = "inputs.command != 'comment' && inputs.command != 'approval' && inputs.command != 'merge'"
	steps := map[string]bool{}
	for _, step := range action.Runs.Steps {
		steps[step.ID] = true
		switch step.ID {
		case "run":
			if !strings.Contains(step.Run, "action/run.sh") || step.If != installs {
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
				step.Env["INPUT_GITHUB_TOKEN"] != "${{ inputs.github-token }}" || step.Env["INPUT_HEAD"] != "${{ inputs.head }}" ||
				step.Env["INPUT_APPROVAL_COMMENT"] != "${{ inputs.approval-comment }}" {
				t.Errorf("the step comment: %+v", step)
			}
			for name, value := range step.Env {
				if strings.Contains(value, "github.token") || name == "GH_TOKEN" || name == "GITHUB_TOKEN" {
					t.Errorf("the step comment gets %s: %s", name, value)
				}
			}
		case "approval":
			// Without the environment, the commit, the pull request, or the
			// base, the script refuses, so each has to reach it.
			want := map[string]string{
				"INPUT_ENVIRONMENT": "${{ inputs.environment }}", "INPUT_HEAD": "${{ inputs.head }}", "INPUT_PR": "${{ inputs.pr }}",
				"INPUT_BASE": "${{ inputs.base }}", "INPUT_SELF_APPROVAL": "${{ inputs.self-approval }}", "INPUT_GITHUB_TOKEN": "${{ inputs.github-token }}",
				"INPUT_DIGEST": "${{ inputs.digest }}", "INPUT_ACTOR": "${{ inputs.actor }}", "INPUT_PLAN_WORKFLOW": "${{ inputs.plan-workflow }}",
				"INPUT_MERGE_METHOD": "${{ inputs.merge-method }}",
			}
			if step.Run != `exec "$GITHUB_ACTION_PATH/action/approval.sh"` || step.If != "inputs.command == 'approval'" || !maps.Equal(step.Env, want) {
				t.Errorf("the step approval: %+v", step)
			}
		case "merge": // TestActionRunsTheMerge
		case "inputs":
			// It runs for every command and installs nothing: TestActionLooksAtTheInputsFirst.
		default:
			// Everything else installs tfbraid.
			if !strings.HasPrefix(step.If, installs) {
				t.Errorf("the step %q %s runs for a command that needs no tfbraid: if %q", step.ID, step.Uses, step.If)
			}
		}
	}
	if !steps["run"] || !steps["comment"] || !steps["approval"] {
		t.Fatalf("action.yml has the steps %v", steps)
	}
	// What a later step reads comes from whichever of the two ran.
	for name, want := range map[string]string{
		"approver": "${{ steps.approval.outputs.approver }}", "approvable": "${{ steps.comment.outputs.approvable }}",
		"commit": "${{ steps.run.outputs.commit || steps.comment.outputs.commit || steps.approval.outputs.commit }}",
		"digest": "${{ steps.run.outputs.digest || steps.comment.outputs.digest || steps.approval.outputs.digest }}",
		// Only a rollback has one, and only the step that runs tfbraid.
		"revert-commit": "${{ steps.run.outputs.revert-commit }}",
		// A comment about a plan names the method, and so does an approval by
		// a comment: the job that merges reads it from either.
		"merge-method": "${{ steps.comment.outputs.merge-method || steps.approval.outputs.merge-method }}",
	} {
		if action.Outputs[name].Value != want {
			t.Errorf("the output %s is %q, want %q", name, action.Outputs[name].Value, want)
		}
	}
	// Who may approve their own change is not decided by leaving it out.
	if self := action.Inputs["self-approval"]; self.Default == nil || *self.Default != "false" {
		t.Errorf("the input self-approval: %+v", self)
	}
	for _, name := range []string{"result", "transaction", "report", "comment-file", "exit-code"} {
		if want := "${{ steps.run.outputs." + name + " || steps.comment.outputs." + name + " }}"; action.Outputs[name].Value != want {
			t.Errorf("the output %s is %q, want %q", name, action.Outputs[name].Value, want)
		}
	}
}

// The step that runs a command has every input that the table gives to the
// command (action/inputs.txt), under the name that the script reads, and with
// the value of the input: an input that a step leaves out is empty for the
// script, whatever the workflow gives. The commands comment, approval, and
// merge have a step each, which is not told which command it is; the step
// that runs tfbraid has the others, and its token only for a comment
// (TestActionPassesTheTokenForTheCommentOnly).
func TestEveryStepHasTheInputsOfItsCommands(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("..", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var action struct {
		Runs struct {
			Steps []struct {
				ID, Run string
				Env     map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(data, &action); err != nil {
		t.Fatal(err)
	}
	envs := map[string]map[string]string{}
	for _, step := range action.Runs.Steps {
		switch step.ID {
		case "run", "comment", "approval", "merge":
			if want := `exec "$GITHUB_ACTION_PATH/action/` + step.ID + `.sh"`; step.Run != want {
				t.Errorf("the step %s runs %q, want %q", step.ID, step.Run, want)
			}
			envs[step.ID] = step.Env
		}
	}
	if len(envs) != 4 {
		t.Fatalf("action.yml has %d of the steps run, comment, approval, and merge", len(envs))
	}
	asked := 0
	for _, row := range inputsTable(t) {
		for _, command := range row.commands {
			id, want := command, "${{ inputs."+row.name+" }}"
			if envs[id] == nil {
				id = "run"
			}
			switch {
			case row.name == "command" && id != "run":
				continue
			case row.name == "github-token" && id == "run":
				want = "${{ inputs.comment == 'true' && inputs.github-token || '' }}"
			}
			asked++
			if got, ok := envs[id][row.variable]; !ok || got != want {
				t.Errorf("the step %s, which runs %s, has %s as %q, want %q", id, command, row.variable, got, want)
			}
		}
	}
	if asked < 100 {
		t.Errorf("the table gave %d inputs to commands: the test shows nothing", asked)
	}
}
