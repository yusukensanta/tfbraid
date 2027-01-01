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
	"sync"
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
	t.Parallel()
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
	"no approval":            {command: "apply", want: "command apply needs an approval"},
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
	t.Parallel()
	// What the cases said, and the refusals of those that were skipped.
	var mu sync.Mutex
	var said, skipped []string
	note := func(list *[]string, text string) {
		mu.Lock()
		defer mu.Unlock()
		*list = append(*list, text)
	}
	t.Cleanup(func() { everyRefusalHasACase(t, said, skipped) })
	for name, tt := range scriptRefusals {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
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
						note(&skipped, tt.want)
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
			note(&said, message)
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
}

// everyRefusalHasACase requires that every refusal of the script has a way to
// it in scriptRefusals, but for the one of an action that is not complete,
// which no input of a user leads to. It looks when every case is over.
func everyRefusalHasACase(t *testing.T, said, skipped []string) {
	if testing.Short() || t.Failed() {
		return
	}
	script, err := os.ReadFile("run.sh")
	if err != nil {
		t.Error(err)
		return
	}
	texts := regexp.MustCompile(`(?m)^[^#\n]*\bfail "((?:[^"\\]|\\.)*)"`).FindAllStringSubmatch(string(script), -1)
	if len(texts) < 30 {
		t.Errorf("%d refusals found", len(texts))
	}
	variable := regexp.MustCompile(`\\\$[a-z_0-9]+|\\\$\\\{[a-z_]+\\\}`)
	for _, text := range texts {
		if strings.Contains(text[1], "the action is not complete") ||
			slices.ContainsFunc(skipped, func(want string) bool { return strings.Contains(text[1], want) }) {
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
	t.Parallel()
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
	t.Parallel()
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
// gets a report of tfbraid, nothing is approved or merged by it, and the
// paragraph of the workflow does not say that tfbraid ran.
func TestCommentTakesTheReportOfARefusal(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ command, environment, byComment string }{
		{"plan", "", "false"}, {"plan", "prod", "false"}, {"plan", "", "true"}, {"apply", "", "false"}, {"land", "", "false"},
	} {
		a := newAction(t, tt.command)
		a.env["GITHUB_EVENT_NAME"] = "pull_request_target"
		if out, code := a.run(); code != 1 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		left := outputsOf(a)
		outputs, body, out, code := commented(t, tt.command, left["report"], left["comment-file"], tt.environment, tt.byComment)
		if code != 0 || outputs["result"] != "error" || outputs["approvable"] != "false" || outputs["committed"] != "false" ||
			outputs["digest"] != "" || !strings.Contains(body, "pull_request_target") {
			t.Errorf("%v: exit %d, outputs %q\n%s", tt, code, outputs, out)
		}
		banner, _, _ := strings.Cut(body, "\n---\n")
		if !strings.Contains(banner, "the action refused before it ran the command") || strings.Contains(banner, "tfbraid ended") ||
			strings.Contains(banner, "ran the code") || strings.Contains(banner, "approve the") || strings.Contains(banner, "tfbraid apply ") {
			t.Errorf("%v: the paragraph of the workflow:\n%s", tt, banner)
		}
	}

	// A command that failed is not taken for one that did not run, also with
	// the same report: the words are of the Markdown of the script alone.
	dir := t.TempDir()
	doc, md := filepath.Join(dir, "report.json"), filepath.Join(dir, "comment.md")
	write(t, doc, `{"schema_version": "1", "command": "plan", "result": "error", "error": "no"}`)
	write(t, md, "<!-- tfbraid -->\n### tfbraid plan: error\n\n```\nno\n```\n")
	_, body, out, code := commented(t, "plan", doc, md, "", "false")
	if code != 0 || !strings.Contains(body, "tfbraid ended before it had one") || !strings.Contains(body, "ran the code of that commit") {
		t.Errorf("exit %d\n%s\n%s", code, body, out)
	}
}

// commented runs command comment on the two files.
func commented(t *testing.T, about, doc, md, environment, byComment string) (outputs map[string]string, body, out string, code int) {
	t.Helper()
	c := newAction(t, about)
	c.script = "comment.sh"
	c.env["INPUT_ABOUT"], c.env["INPUT_HEAD"] = about, approvedCommit
	c.env["INPUT_ENVIRONMENT"], c.env["INPUT_APPROVAL_COMMENT"] = environment, byComment
	c.env["GITHUB_SERVER_URL"], c.env["GITHUB_RUN_ID"] = "https://github.com", "1"
	c.env["INPUT_REPORT_FILE"], c.env["INPUT_COMMENT_FILE"] = doc, md
	out, code = c.run()
	return outputsOf(c), c.read("body"), out, code
}

func write(t *testing.T, file, text string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(text), 0o700); err != nil {
		t.Fatal(err)
	}
}

// Where the report of a refusal cannot be written whole, neither it nor its
// Markdown stays, also not what an earlier step left under these names.
func TestARefusalLeavesNoHalfWrittenFile(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct{ blocked, other string }{
		"no jq":                        {"", ""},
		"a directory for the report":   {"report.json", "comment.md"},
		"a directory for the markdown": {"comment.md", "report.json"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAction(t, "plan")
			a.env["GITHUB_EVENT_NAME"] = "pull_request_target"
			path := func(kind string) string { return filepath.Join(a.fake, "tfbraid-plan-"+kind) }
			files := []string{"report.json", "comment.md"}
			if tt.blocked == "" {
				write(t, filepath.Join(a.fake, "bin", "jq"), "#!/bin/sh\nexit 1\n")
				for _, kind := range files {
					write(t, path(kind), "of an earlier step")
				}
			} else {
				if err := os.Mkdir(path(tt.blocked), 0o700); err != nil {
					t.Fatal(err)
				}
				write(t, path(tt.other), "of an earlier step")
				files = []string{tt.other}
			}
			out, code := a.run()
			outputs := outputsOf(a)
			if code != 1 || outputs["result"] != "error" || outputs["report"] != "" || outputs["comment-file"] != "" ||
				!strings.Contains(out, "warning: not all of the report") {
				t.Errorf("exit %d, outputs %q\n%s", code, outputs, out)
			}
			for _, kind := range files {
				if _, err := os.Stat(path(kind)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s is left: %v", kind, err)
				}
			}
		})
	}
}

// Outputs that cannot be written do not turn a refusal into anything else.
func TestARefusalWithoutOutputsFailsTheStep(t *testing.T) {
	t.Parallel()
	a := newAction(t, "plan")
	a.env["INPUT_BASE"], a.env["GITHUB_OUTPUT"] = "", a.fake // a directory
	out, code := a.run()
	if code != 1 || !strings.Contains(out, "::error title=tfbraid::set base") || !strings.Contains(out, "warning: not all of the report") || a.read("args") != "" {
		t.Errorf("exit %d\n%s", code, out)
	}
}

// The input command is in no file name, no output, and no line of the log,
// whatever it has in it.
func TestARefusalRepeatsNothingOfTheCommand(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"plan\n::warning::worded", "plan::worded", "::error::worded", "plan\nresult=worded", "../worded"} {
		a := newAction(t, "plan")
		a.env["INPUT_COMMAND"] = command
		out, code := a.run()
		want := map[string]string{"result": "error", "exit-code": "1", "digest": "", "commit": "", "transaction": "", "report": "", "comment-file": ""}
		if code != 1 || strings.Contains(out+a.read("output")+a.read("summary"), "worded") || !maps.Equal(outputsOf(a), want) || a.read("args") != "" {
			t.Errorf("%q: exit %d, outputs %q\n%s", command, code, outputsOf(a), out)
		}
		if left, err := filepath.Glob(filepath.Join(a.fake, "tfbraid-*")); err != nil || len(left) != 0 {
			t.Errorf("%q: files %q, %v", command, left, err)
		}
	}
}

// An apply with a digest and a head that is not the commit ends as tfbraid
// answers it, with the finding, the outputs, and exit code 3, and it fails the
// step whatever fail-on-blocked says. The event has a head, which is not used
// in place of the missing one.
func TestRunPassesOnTheAnswerToAHead(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		head          func(id, tagID string) string
		failOnBlocked string
	}{
		"empty":                      {func(string, string) string { return "" }, ""},
		"empty, false":               {func(string, string) string { return "" }, "false"},
		"empty, true":                {func(string, string) string { return "" }, "true"},
		"a branch":                   {func(string, string) string { return "change" }, "false"},
		"a short ID":                 {func(id, _ string) string { return id[:12] }, ""},
		"an ID in capitals":          {func(id, _ string) string { return strings.ToUpper(id) }, ""},
		"a tag":                      {func(string, string) string { return "v1" }, ""},
		"the ID of an annotated tag": {func(_, tagID string) string { return tagID }, "false"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAction(t, "apply")
			c := newHeadCase(t, a)
			sh(t, c.dir, "git checkout -q main && echo '{}' > .tfbraid/config.yaml && git commit -qam readable && git checkout -q change && git tag -a -m t v1")
			head := tt.head(c.head, sh(t, c.dir, "printf %s \"$(git rev-parse v1)\""))
			a.env["TFBRAID_BIN"], a.env["TFBRAID_ENGINE"] = a.real, filepath.Join(a.fake, "bin", "tofu")
			a.env["INPUT_DIGEST"], a.env["INPUT_HEAD"], a.env["PR_HEAD_SHA"] = approvedDigest, head, c.head
			a.env["INPUT_COORDINATOR"], a.env["INPUT_FAIL_ON_BLOCKED"] = "sqlite:"+c.coordinator, tt.failOnBlocked
			out, code := a.run()
			outputs := outputsOf(a)
			if code != 3 || outputs["result"] != "blocked" || outputs["exit-code"] != "3" || outputs["digest"] != "" || outputs["commit"] != "" || outputs["transaction"] != "" {
				t.Fatalf("head %q: exit %d, outputs %q\n%s", head, code, outputs, out)
			}
			if !strings.Contains(out, "\n::error title=tfbraid::head is not the whole ID of the approved commit") {
				t.Errorf("the log:\n%s", out)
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
		})
	}
}

// A PLAN_CHANGED of an apply that planned names the commit, or has a
// transaction: it is a state to approve again, and follows the input.
func TestRunFollowsTheInputForAPlanThatChanged(t *testing.T) {
	t.Parallel()
	const tx = `"transaction": {"id": "01KD4M2Y1F5G8H0J3K6M9P2R4S", "kind": "change", "status": "PLANNED", "base_serial": 1, "plan_digest": "` + approvedDigest + `"}`
	const head = `"head_sha": "` + approvedCommit + `"`
	for name, fields := range map[string]string{"both": head + ", " + tx, "the commit": head, "the transaction": tx} {
		for input, want := range map[string]int{"": 3, "false": 0, "true": 3} {
			a := newAction(t, "apply")
			a.env["INPUT_DIGEST"], a.env["INPUT_HEAD"], a.env["INPUT_FAIL_ON_BLOCKED"] = approvedDigest, approvedCommit, input
			a.stub(3)
			doc := `{"schema_version": "1", "command": "apply", "result": "blocked", "generated_at": "2026-12-31T00:00:00Z", ` + fields +
				`, "findings": [{"code": "PLAN_CHANGED", "blocking": true, "message": "m", "next_actions": [{"action": "reapprove"}]}]}`
			followsSchema(t, []byte(doc))
			a.report(doc)
			if out, code := a.run(); code != want || strings.Contains(out, "::error title=tfbraid::head is not") {
				t.Errorf("%s, fail-on-blocked %q: exit %d, want %d\n%s", name, input, code, want, out)
			}
		}
	}
}

// A plan that tfbraid refused for settings of the repository, or for a base
// name that is not clear, planned nothing: its step fails, whatever
// fail-on-blocked says. It leaves what the step of another blocked plan
// leaves.
func TestRunFailsAPlanThatWasNotMade(t *testing.T) {
	t.Parallel()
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
				t.Parallel()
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

// The findings count with the result that they block, exit code 3, only.
func TestRunTakesAMistakeFromABlockedResultOnly(t *testing.T) {
	t.Parallel()
	for command, code := range map[string]string{"plan": "SETTINGS_IN_REPOSITORY", "apply": "PLAN_CHANGED"} {
		for _, exit := range []int{0, 1} {
			a := newAction(t, command)
			a.env["INPUT_AUTO_APPROVE"] = "true"
			a.stub(exit)
			a.report(`{"schema_version": "1", "command": "` + command + `", "result": "ok", "findings": [{"code": "` + code + `"}]}`)
			out, got := a.run()
			if got != exit || strings.Contains(out, "fails whatever fail-on-blocked says") {
				t.Errorf("%s with exit code %d: %d\n%s", command, exit, got, out)
			}
		}
	}
}
