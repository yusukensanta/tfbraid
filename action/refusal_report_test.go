//go:build !windows

package action

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/yusukensanta/tfbraid/internal/report"
)

// headCase is a repository whose base branch has settings that cannot be
// read, so that whatever reads anything of that commit ends with an error,
// and whose branch change is another commit. The coordinator is a file that
// is not there, and the engine leaves a mark when it is started.
type headCase struct {
	dir, head, coordinator, mark string
}

func newHeadCase(t *testing.T, a *action) headCase {
	t.Helper()
	c := headCase{dir: a.dir, coordinator: filepath.Join(a.fake, "coordinator.db"), mark: filepath.Join(a.fake, "engine-ran")}
	sh(t, c.dir, "mkdir .tfbraid && echo 'no: [settings' > .tfbraid/config.yaml && echo 'x = 1' > main.tf && git add -A && git commit -qm base && "+
		"git checkout -q -b change && echo 'x = 2' > main.tf && git commit -qam change")
	c.head = sh(t, c.dir, "printf %s \"$(git rev-parse HEAD)\"")
	engine := filepath.Join(a.fake, "bin", "tofu")
	if err := os.WriteFile(engine, []byte("#!/bin/sh\ntouch '"+c.mark+"'\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return c
}

// nothingDone checks that neither the engine nor the coordinator was used.
func (c headCase) nothingDone(t *testing.T) {
	t.Helper()
	for _, file := range []string{c.mark, c.coordinator} {
		if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v", filepath.Base(file), err)
		}
	}
}

// refusedHead checks that doc is the report of a head that the binary does
// not take for the approved commit.
func refusedHead(t *testing.T, doc []byte) {
	t.Helper()
	var rep report.Report
	if err := json.Unmarshal(doc, &rep); err != nil {
		t.Fatalf("%v\n%s", err, doc)
	}
	if rep.Result != report.Blocked || rep.HeadSHA != "" || rep.BaseSHA != "" || rep.Transaction != nil || len(rep.Findings) != 1 ||
		rep.Findings[0].Code != "PLAN_CHANGED" || len(rep.Findings[0].NextActions) != 1 || rep.Findings[0].NextActions[0].Action != "reapprove" {
		t.Errorf("report: %s", doc)
	}
	followsSchema(t, doc)
}

func followsSchema(t *testing.T, doc []byte) {
	t.Helper()
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	schema, err := compiler.Compile("../docs/spec/report.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(doc))
	if err != nil {
		t.Fatalf("%v\n%s", err, doc)
	}
	if err := schema.Validate(value); err != nil {
		t.Errorf("the report does not follow the schema: %v\n%s", err, doc)
	}
}

// The action leaves the check of the head of an apply with a digest to
// tfbraid: it is refused before anything of a commit is read, before the
// coordinator is opened, and before an engine runs.
func TestTheBinaryRefusesAHeadWithADigest(t *testing.T) {
	for _, head := range []string{"", "HEAD", "change", "main"} {
		a := newAction(t, "apply")
		c := newHeadCase(t, a)
		apply := func(head string) (stdout []byte, code int, log string) {
			var errOut bytes.Buffer
			cmd := exec.Command(a.real, "apply", "-dir", c.dir, "-base", "main", "-head", head, "-digest", approvedDigest,
				"-coordinator", "sqlite:"+c.coordinator, "-json")
			cmd.Env = []string{"PATH=" + a.env["PATH"], "HOME=" + a.fake}
			cmd.Stderr = &errOut
			stdout, err := cmd.Output()
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return stdout, exit.ExitCode(), errOut.String()
			} else if err != nil {
				t.Fatal(err)
			}
			return stdout, 0, errOut.String()
		}
		out, code, log := apply(head)
		if code != 3 {
			t.Fatalf("head %q: exit %d\n%s%s", head, code, out, log)
		}
		refusedHead(t, out)
		c.nothingDone(t)
		// The setup does show a read: with the ID of the commit, the settings
		// of the base commit are the first thing that is read, and they end
		// the command.
		out, code, log = apply(c.head)
		if code != 1 || !strings.Contains(log, "config.yaml") {
			t.Errorf("the ID of the head: exit %d\n%s%s", code, out, log)
		}
		c.nothingDone(t)
	}
}

// scriptRefusals has, for every refusal of run.sh that a user can cause, a
// way to it and a part of its message.
var scriptRefusals = map[string]struct {
	command string
	set     map[string]string
	git     string // run in the repository before the script
	answer  string // of tfbraid to the check of the directory, if not its own
	want    string
}{
	"comment-author":      {command: "plan", set: map[string]string{"INPUT_COMMENT_AUTHOR": "a b"}, want: "comment-author must be"},
	"no command":          {command: "destroy", want: "command must be"},
	"pull_request_target": {command: "plan", set: map[string]string{"GITHUB_EVENT_NAME": "pull_request_target"}, want: "does not run on pull_request_target"},
	"no directory":        {command: "plan", set: map[string]string{"INPUT_WORKING_DIRECTORY": "no-such-directory"}, want: "working-directory does not exist"},
	"refused directory":   {command: "plan", answer: "exit 10", want: "working-directory cannot be used"},
	"refused settings":    {command: "plan", set: map[string]string{"INPUT_ISOLATE": "true"}, answer: "exit 10", want: "isolate is on"},
	"an older binary":     {command: "apply", answer: "exit 1", want: "older than this action"},
	"a failing binary":    {command: "apply", answer: "exit 126", want: "ended with exit code 126"},
	"no engine":           {command: "plan", set: map[string]string{"TFBRAID_ENGINE": ""}, want: "neither terraform nor tofu"},
	"base of land":        {command: "land", set: map[string]string{"INPUT_BASE": "main"}, want: "base is not a branch of origin"},
	"base of recover":     {command: "recover", set: map[string]string{"INPUT_BASE": "main"}, want: "A recover goes by"},
	"base of rollback":    {command: "rollback", set: map[string]string{"INPUT_BASE": "main"}, want: "A rollback applies"},
	"no fetch":            {command: "land", set: map[string]string{"INPUT_BASE": "origin/main"}, want: "could not fetch the base branch from origin, and a landing"},
	"no settings":         {command: "status", set: map[string]string{"GITHUB_BASE_REF": "main"}, want: "this clone does not have it"},
	"rewritten branch": {
		command: "land", set: map[string]string{"GITHUB_EVENT_NAME": "push", "GITHUB_RUN_ATTEMPT": "2", "GITHUB_REF": "refs/heads/main"},
		git:  `git init -q -b main ../other-$$ && git -C ../other-$$ commit -q --allow-empty -m other && git commit -q --allow-empty -m mine && git remote add origin "$PWD/../other-$$"`,
		want: "no longer has the commit that is checked out",
	},
	"checkout of a pull request": {
		command: "land", set: map[string]string{"GITHUB_REF": "refs/pull/7/merge", "GITHUB_SHA": "HEAD_ID"},
		git: "git commit -q --allow-empty -m c", want: "not of the base branch: land after the merge",
	},
	"no pr":                  {command: "land", set: map[string]string{"INPUT_PR": ""}, want: "set pr: the pull request"},
	"no base":                {command: "plan", set: map[string]string{"INPUT_BASE": ""}, want: "set base: the commit of the base branch"},
	"shallow":                {command: "plan", git: shallow, want: "so the base branch is missing"},
	"land tx on a push":      {command: "land", set: map[string]string{"INPUT_TX": recoveredTx}, want: "land with tx is for a run started by hand"},
	"land tx, no ID":         {command: "land", set: byHand("INPUT_TX", "a-b"), want: "tx is not the ID"},
	"land tx and pr":         {command: "land", set: byHand("INPUT_PR", "o/r#7"), want: "land takes pr or tx"},
	"land tx, unfinished":    {command: "land", set: byHand("INPUT_UNFINISHED", "true"), want: "unfinished is not for"},
	"land tx, unmerged":      {command: "land", set: byHand("INPUT_UNMERGED", "true"), want: "unmerged is not for"},
	"land tx, no base":       {command: "land", set: byHand("INPUT_BASE", ""), want: "a landing with tx records"},
	"land tx, base form":     {command: "land", set: byHand("INPUT_BASE", "main"), want: "the ID of a commit, or another name"},
	"land tx, no branch":     {command: "land", set: byHand("INPUT_BASE", "origin/a..b"), want: "none that a branch can have"},
	"land tx, rollback":      {command: "land", set: byHand("INPUT_BASE", "origin/tfbraid-rollback-x"), want: "a branch that is called tfbraid-rollback-"},
	"land tx, shallow":       {command: "land", set: byHand("INPUT_BASE", "origin/main"), git: shallow, want: "set fetch-depth: 0"},
	"reconcile digest":       {command: "reconcile", set: map[string]string{"INPUT_DIGEST": approvedDigest}, want: "set apply-base"},
	"recover on a push":      {command: "recover", set: map[string]string{"GITHUB_EVENT_NAME": "push"}, want: "recover is for a run started by hand"},
	"rollback without tx":    {command: "rollback", set: map[string]string{"INPUT_TX": ""}, want: "set tx: the ID of the transaction to roll back"},
	"rollback auto-approve":  {command: "rollback", set: map[string]string{"INPUT_AUTO_APPROVE": "true"}, want: "take auto-approve out"},
	"rollback digest":        {command: "rollback", set: map[string]string{"INPUT_DIGEST": "sha256:short"}, want: "digest is not the digest of a plan"},
	"recover, shallow":       {command: "recover", git: shallow, want: "set fetch-depth: 0"},
	"export without a place": {command: "export", set: map[string]string{"INPUT_WORKING_DIRECTORY": "no-such-directory"}, want: "working-directory does not exist"},
}

const shallow = "git commit -q --allow-empty -m c && git rev-parse HEAD > .git/shallow"

// byHand is a landing by the ID of a transaction, started by hand, with one
// thing other than it has to be.
func byHand(name, value string) map[string]string {
	set := map[string]string{"GITHUB_EVENT_NAME": "workflow_dispatch", "INPUT_TX": recoveredTx, "INPUT_PR": "", "INPUT_BASE": "origin/main"}
	set[name] = value
	return set
}

// outputsOf returns the outputs of the step.
func outputsOf(a *action) map[string]string {
	outputs := map[string]string{}
	for line := range strings.Lines(a.read("output")) {
		name, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		outputs[name] = value
	}
	return outputs
}

func TestRunLeavesAReportWhereItRefuses(t *testing.T) {
	var said []string
	for name, tt := range scriptRefusals {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, tt.command)
			if tt.git != "" {
				sh(t, a.dir, tt.git)
			}
			for k, v := range tt.set {
				if v == "HEAD_ID" {
					v = sh(t, a.dir, "printf %s \"$(git rev-parse HEAD)\"")
				}
				a.env[k] = v
			}
			if tt.set["TFBRAID_ENGINE"] == "" && tt.want == "neither terraform nor tofu" {
				for _, file := range []string{"/usr/bin/terraform", "/usr/bin/tofu", "/bin/terraform", "/bin/tofu"} {
					if _, err := os.Stat(file); err == nil {
						t.Skip("an engine is installed beside the tools of the system")
					}
				}
				a.env["PATH"] = filepath.Join(a.fake, "bin") + ":/usr/bin:/bin"
			}
			if tt.answer != "" {
				if err := os.WriteFile(a.env["TFBRAID_BIN"], []byte("#!/bin/sh\ncase $1 in check-*) ;; *) echo \"$*\" >>\"$FAKE/args\" ;; esac\n"+tt.answer+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			out, code := a.run()
			var message string
			for line := range strings.Lines(out) {
				if m, ok := strings.CutPrefix(line, "::error title=tfbraid::"); ok {
					message = strings.TrimSuffix(m, "\n")
				}
			}
			said = append(said, message)
			if code != 1 || !strings.Contains(message, tt.want) || a.read("args") != "" {
				t.Fatalf("exit %d, tfbraid: %q\n%s", code, a.read("args"), out)
			}
			outputs := outputsOf(a)
			want := map[string]string{"result": "error", "exit-code": "1", "digest": "", "commit": "", "transaction": "", "report": "", "comment-file": ""}
			if tt.command == "rollback" {
				want["revert-commit"] = ""
			}
			reported := tt.command != "export" && tt.command != "destroy"
			if reported {
				want["report"] = filepath.Join(a.fake, "tfbraid-"+tt.command+"-report.json")
				want["comment-file"] = filepath.Join(a.fake, "tfbraid-"+tt.command+"-comment.md")
			}
			if !maps.Equal(outputs, want) {
				t.Errorf("outputs: %q, want %q\n%s", outputs, want, out)
			}
			summary := a.read("summary")
			if !strings.Contains(summary, message) {
				t.Errorf("summary: %q", summary)
			}
			if !reported {
				return
			}
			doc, err := os.ReadFile(outputs["report"])
			if err != nil {
				t.Fatal(err)
			}
			followsSchema(t, doc)
			var rep map[string]any
			if err := json.Unmarshal(doc, &rep); err != nil {
				t.Fatal(err)
			}
			at, _ := rep["generated_at"].(string)
			if _, err := time.Parse(time.RFC3339, at); err != nil {
				t.Error(err)
			}
			delete(rep, "generated_at")
			// These and nothing else: no commit, address, or name.
			if want := map[string]any{"schema_version": "1", "command": tt.command, "result": "error", "error": message}; !maps.Equal(rep, want) {
				t.Errorf("report: %s", doc)
			}
			if md := a.read("tfbraid-" + tt.command + "-comment.md"); md != summary || !strings.HasPrefix(md, "<!-- tfbraid -->\n### tfbraid "+tt.command+": error\n") {
				t.Errorf("comment: %q", md)
			}
		})
	}

	// Every refusal of the script has a way to it above, but for the one of
	// an action that is not complete, which no input of a user leads to.
	if testing.Short() || t.Failed() {
		return
	}
	script, err := os.ReadFile("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	texts := regexp.MustCompile(`(?m)^[^#\n]*\bfail "((?:[^"\\]|\\.)*)"`).FindAllStringSubmatch(string(script), -1)
	if len(texts) < 30 {
		t.Fatalf("%d refusals found", len(texts))
	}
	variable := regexp.MustCompile(`\\\$[a-z_0-9]+|\\\$\\\{[a-z_]+\\\}`)
	for _, text := range texts {
		if strings.Contains(text[1], "the action is not complete") {
			continue
		}
		pattern := variable.ReplaceAllString(regexp.QuoteMeta(strings.ReplaceAll(text[1], `\"`, `"`)), ".*")
		if !slices.ContainsFunc(said, regexp.MustCompile("^"+pattern+"$").MatchString) {
			t.Errorf("no case leads to the refusal %q", text[1])
		}
	}
}

// The name of a directory or of a link is the change's. A refusal that comes
// of one has it in the log, and in nothing that the step leaves.
func TestARefusalLeavesNoNameOfTheChange(t *testing.T) {
	const name = "name-of-the-change"
	a, _ := inEnvProd(t, "plan", "mkdir env/"+name+" && ln -s ../prod env/"+name+"/way")
	a.env["INPUT_WORKING_DIRECTORY"] = filepath.Join(a.dir, "env", name, "way")
	out, code := a.run()
	left := a.read("output") + a.read("summary") + a.read("tfbraid-plan-report.json") + a.read("tfbraid-plan-comment.md")
	if code != 1 || !strings.Contains(out, name) || !strings.Contains(left, "working-directory cannot be used") || strings.Contains(left, name) {
		t.Errorf("exit %d\n%s\n%s", code, out, left)
	}
}

// The step fails as it did, also where nothing of a refusal can be written.
func TestARefusalThatCannotBeWrittenFailsTheStep(t *testing.T) {
	a := newAction(t, "plan")
	a.env["INPUT_BASE"], a.env["RUNNER_TEMP"] = "", filepath.Join(a.fake, "no", "such", "directory")
	out, code := a.run()
	outputs := outputsOf(a)
	if code != 1 || !strings.Contains(out, "::error title=tfbraid::set base") || !strings.Contains(out, "warning: not all of the report") ||
		outputs["result"] != "error" || outputs["report"] != "" || outputs["comment-file"] != "" {
		t.Errorf("exit %d, outputs %q\n%s", code, outputs, out)
	}
}

// A job that posts the comment of a plan or an apply gets a refusal as it
// gets a report of tfbraid, and nothing is approved or merged by it.
func TestCommentTakesTheReportOfARefusal(t *testing.T) {
	for _, command := range []string{"plan", "apply", "land"} {
		a := newAction(t, command)
		a.env["GITHUB_EVENT_NAME"] = "pull_request_target"
		if out, code := a.run(); code != 1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		left := outputsOf(a)
		c := newAction(t, command)
		c.script = "comment.sh"
		c.env["INPUT_ABOUT"], c.env["INPUT_HEAD"], c.env["INPUT_ENVIRONMENT"] = command, approvedCommit, ""
		c.env["INPUT_REPORT_FILE"], c.env["INPUT_COMMENT_FILE"] = left["report"], left["comment-file"]
		out, code := c.run()
		outputs := outputsOf(c)
		if code != 0 || outputs["result"] != "error" || outputs["approvable"] != "false" || outputs["committed"] != "false" ||
			outputs["digest"] != "" || !strings.Contains(c.read("body"), "pull_request_target") {
			t.Errorf("%s: exit %d, outputs %q\n%s", command, code, outputs, out)
		}
	}
}

// An apply with a digest and a head that is not the commit ends as tfbraid
// answers it: with the finding, the outputs, and exit code 3, which the input
// fail-on-blocked can turn into a step that goes on. The event has a head,
// which is not used in place of the missing one.
func TestRunPassesOnTheAnswerToAHead(t *testing.T) {
	for _, head := range []string{"", "change"} {
		a := newAction(t, "apply")
		c := newHeadCase(t, a)
		sh(t, c.dir, "git checkout -q main && echo '{}' > .tfbraid/config.yaml && git commit -qam readable && git checkout -q change")
		a.env["TFBRAID_BIN"], a.env["TFBRAID_ENGINE"] = a.real, filepath.Join(a.fake, "bin", "tofu")
		a.env["INPUT_DIGEST"], a.env["INPUT_HEAD"], a.env["PR_HEAD_SHA"] = approvedDigest, head, c.head
		a.env["INPUT_COORDINATOR"] = "sqlite:" + c.coordinator
		out, code := a.run()
		outputs := outputsOf(a)
		if code != 3 || outputs["result"] != "blocked" || outputs["exit-code"] != "3" || outputs["digest"] != "" || outputs["commit"] != "" || outputs["transaction"] != "" {
			t.Fatalf("head %q: exit %d, outputs %q\n%s", head, code, outputs, out)
		}
		doc, err := os.ReadFile(outputs["report"])
		if err != nil {
			t.Fatal(err)
		}
		refusedHead(t, doc)
		c.nothingDone(t)
		if body := a.read("body"); !strings.Contains(body, "PLAN_CHANGED") {
			t.Errorf("comment: %q\n%s", body, out)
		}
	}
}

// A plan that tfbraid refused for settings of the repository, or for a base
// name that is not clear, planned nothing: its step fails, whatever
// fail-on-blocked says. It leaves what the step of another blocked plan
// leaves.
func TestRunFailsAPlanThatWasNotMade(t *testing.T) {
	finding := func(code string) string {
		return `{"code": "` + code + `", "blocking": true, "message": "m", "next_actions": [{"action": "ask_human"}]}`
	}
	for name, tt := range map[string]struct {
		command  string
		findings []string
		notMade  bool
	}{
		"settings":              {"plan", []string{"SETTINGS_IN_REPOSITORY"}, true},
		"base":                  {"plan", []string{"BASE_NOT_CLEAR"}, true},
		"settings, beside more": {"plan", []string{"STALE_BASE", "SETTINGS_IN_REPOSITORY"}, true},
		"another finding":       {"plan", []string{"STALE_BASE"}, false},
		// Only a plan: the other commands follow the input as before.
		"settings, apply": {"apply", []string{"SETTINGS_IN_REPOSITORY"}, false},
	} {
		for _, input := range []string{"", "false", "true"} {
			t.Run(name+", fail-on-blocked "+input, func(t *testing.T) {
				a := newAction(t, tt.command)
				a.env["INPUT_FAIL_ON_BLOCKED"], a.env["INPUT_AUTO_APPROVE"] = input, "true"
				a.stub(3)
				var findings []string
				for _, code := range tt.findings {
					findings = append(findings, finding(code))
				}
				doc := `{"schema_version": "1", "command": "` + tt.command + `", "result": "blocked", "generated_at": "2026-12-31T00:00:00Z", "findings": [` +
					strings.Join(findings, ", ") + `]}`
				followsSchema(t, []byte(doc))
				a.report(doc)
				out, code := a.run()
				// Without the input a plan is green and an apply is not.
				fails := tt.notMade || input == "true" || input == "" && tt.command != "plan"
				if want := map[bool]int{true: 3, false: 0}[fails]; code != want {
					t.Errorf("exit %d, want %d\n%s", code, want, out)
				}
				outputs := outputsOf(a)
				left, err := os.ReadFile(outputs["report"])
				if outputs["result"] != "blocked" || outputs["exit-code"] != "3" || err != nil || string(left) != doc {
					t.Errorf("outputs %q, report %s, %v", outputs, left, err)
				}
				if a.read("body") == "" {
					t.Errorf("no comment was written\n%s", out)
				}
				said := strings.Contains(out, "\n::error title=tfbraid::nothing was planned")
				if said != tt.notMade {
					t.Errorf("the log says that nothing was planned: %t\n%s", said, out)
				}
			})
		}
	}
}
