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
)

// landedTx is the transaction that a test of command land with tx lands: a
// rollback, which has no pull request.
const landedTx = theRollback

// newLandByTx is a landing by the ID of a transaction: a person starts it,
// names the transaction and the base, and no pull request. The base is a
// branch of origin, which the clone of the test gets for it: a landing with
// tx takes no other form.
func newLandByTx(t *testing.T) *action {
	t.Helper()
	a := newAction(t, "land")
	origin := t.TempDir()
	sh(t, origin, "git init -q -b main . && git commit -q --allow-empty -m one")
	sh(t, a.dir, "git remote add origin file://"+origin)
	a.stub(0)
	a.report(`{"schema_version": "1", "command": "land", "result": "ok", "transaction": {"id": "` + landedTx + `", "kind": "rollback", "status": "LANDED"}}`)
	a.env["GITHUB_EVENT_NAME"], a.env["INPUT_TX"], a.env["INPUT_PR"], a.env["INPUT_BASE"] = "workflow_dispatch", landedTx, "", "origin/main"
	a.env["INPUT_UNFINISHED"], a.env["INPUT_UNMERGED"] = "false", "false"
	return a
}

// A landing with tx is tfbraid land with the transaction, the directory, the
// coordinator, who asks, the base, and -checked, which refuses a landing that
// the clone cannot check, and nothing else: no pull request, and neither of
// the two words that land what a check refuses. What it did is in
// the log, in the summary, and in the outputs, as for every landing, and no
// comment is written.
func TestRunLandByTransaction(t *testing.T) {
	t.Parallel()
	a := newLandByTx(t)
	// What a job could have as well: the number of a pull request, and a token.
	a.env["PR_NUMBER"] = "7"
	out, code := a.run()
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	want := []string{
		"land", "-coordinator", "s3://bucket/prefix", "-dir", a.dir, "-actor", "human:someone", "-checked", "-base", "refs/remotes/origin/main", landedTx,
		"-json", "-markdown", filepath.Join(a.fake, "tfbraid-land-comment.md"),
	}
	if got := a.arguments(); !slices.Equal(got, want) {
		t.Errorf("tfbraid was started with\n%q\nwant\n%q", got, want)
	}
	if got, want := ended(out), "tfbraid land: ended with exit code 0, result ok, transaction "+landedTx+" LANDED"; !slices.Equal(got, []string{want}) {
		t.Errorf("the log says %q, want %q\n%s", got, want, out)
	}
	if summary := a.read("summary"); summary != "### tfbraid\n" {
		t.Errorf("the summary of the run: %q", summary)
	}
	outputs := a.read("output")
	for _, line := range []string{
		"result=ok\n", "exit-code=0\n", "transaction=" + landedTx + "\n", "digest=\n", "commit=\n",
		"report=" + filepath.Join(a.fake, "tfbraid-land-report.json") + "\n", "comment-file=" + filepath.Join(a.fake, "tfbraid-land-comment.md") + "\n",
	} {
		if !strings.Contains(outputs, line) {
			t.Errorf("the outputs lack %q:\n%s", line, outputs)
		}
	}
	if calls := a.read("gh"); calls != "" || strings.Contains(out, "comment") {
		t.Errorf("a landing with tx writes no comment: %q\n%s", calls, out)
	}
	if strings.Contains(out, "warning") {
		t.Errorf("a warning:\n%s", out)
	}
	// The first step has nothing to say about tx with land.
	in := newInputs(t, "land")
	in.env["INPUT_TX"], in.env["INPUT_BASE"] = landedTx, "origin/main"
	if out, code := in.run(); code != 0 || out != "" {
		t.Errorf("the first step: exit %d\n%s", code, out)
	}
}

// Nothing that the action is given makes a landing with tx land what a check
// refuses: every input set, and the variables that such an input would have.
// -skip-outputs is what a landing with pr passes as well, and it leaves the
// checks as they are.
func TestRunLandByTransactionPassesNothingElse(t *testing.T) {
	t.Parallel()
	a := newLandByTx(t)
	for _, row := range inputsTable(t) {
		if row.forAll || notForAll[row.variable] != "" || slices.Contains([]string{"tx", "base", "pr", "comment-author", "working-directory", "unfinished", "unmerged"}, row.name) {
			continue
		}
		a.env[row.variable] = "true"
	}
	for _, name := range []string{"FORCE", "RELEASE", "UNCHECKED", "HEAD", "YES", "LEASE", "ALLOW_UNTESTED_ENGINE"} {
		a.env["INPUT_"+name] = "true"
	}
	// Every spelling of a yes but the one that the step refuses, below.
	a.env["INPUT_UNFINISHED"], a.env["INPUT_UNMERGED"], a.env["UNFINISHED"], a.env["UNMERGED"] = "TRUE", "yes", "true", "true"
	a.env["INPUT_ACTOR"], a.env["INPUT_ENGINE"], a.env["PR_NUMBER"], a.env["PR_HEAD_SHA"] = "agent:lander", "/opt/tofu", "7", approvedCommit
	out, code := a.run()
	want := []string{
		"land", "-coordinator", "true", "-dir", a.dir, "-engine", "/opt/tofu", "-skip-outputs", "-actor", "agent:lander", "-checked", "-base", "refs/remotes/origin/main", landedTx,
		"-json", "-markdown", filepath.Join(a.fake, "tfbraid-land-comment.md"),
	}
	if got := a.arguments(); code != 0 || !slices.Equal(got, want) {
		t.Errorf("exit %d, tfbraid was started with\n%q\nwant\n%q\n%s", code, got, want, out)
	}
	if calls := a.read("gh"); calls != "" {
		t.Errorf("a landing with tx writes no comment: %q", calls)
	}

	// Each of the two words is refused, and tfbraid is not started: whoever
	// set one expects a landing that a check would refuse. Any other value is
	// no yes, as for a landing with pr, and passes nothing.
	for variable, said := range map[string]string{
		"INPUT_UNFINISHED": "unfinished is not for a landing with tx, and nothing was landed",
		"INPUT_UNMERGED":   "unmerged is not for a landing with tx, and nothing was landed",
	} {
		for value, refusedHere := range map[string]bool{"true": true, "false": false, "": false, "TRUE": false, "True": false, "1": false, "yes": false, " true": false, "true\n": false, "true\nfalse": false} {
			a := newLandByTx(t)
			a.env[variable] = value
			out, code := a.run()
			args := a.arguments()
			if slices.Contains(args, "-unfinished") || slices.Contains(args, "-unmerged") || slices.Contains(args, "-pr") {
				t.Fatalf("%s %q: tfbraid was started with %q", variable, value, args)
			}
			if refusedHere {
				if code != 1 || args != nil || !strings.HasPrefix(out, "::error title=tfbraid::"+said) {
					t.Errorf("%s %q: exit %d, arguments %q\n%s", variable, value, code, args, out)
				}
			} else if code != 0 || !slices.Contains(args, landedTx) {
				t.Errorf("%s %q: exit %d, arguments %q\n%s", variable, value, code, args, out)
			}
		}
	}
	// Without the variables, as an action.yml of before the two inputs gave them.
	a = newLandByTx(t)
	delete(a.env, "INPUT_UNFINISHED")
	delete(a.env, "INPUT_UNMERGED")
	if out, code := a.run(); code != 0 || !slices.Contains(a.arguments(), landedTx) || strings.Contains(a.read("args"), "-un") {
		t.Errorf("exit %d, arguments %q\n%s", code, a.arguments(), out)
	}

	// The part of the script that lands by tx names no option of tfbraid but
	// these, and the two words are options in one place each, which is the
	// landing of a pull request.
	script, err := os.ReadFile("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, part, found := strings.Cut(string(script), "\n    if [ -n \"${INPUT_TX:-}\" ]; then\n")
	part, _, closed := strings.Cut(part, "\n    else\n      land_by_pr\n    fi\n    ;;\n")
	if !found || !closed {
		t.Fatal("run.sh has no part for a landing with tx")
	}
	var options []string
	for _, line := range strings.Split(part, "\n") {
		code, _, _ := strings.Cut(line, "#")
		if strings.Contains(code, "add_approval") || strings.Contains(code, "add_lines") || strings.Contains(code, "add_inputs") || strings.Contains(code, "fetch_head") || strings.Contains(code, "newer_base") {
			t.Errorf("run.sh has the line %q for a landing with tx", line)
		}
		// Not what a message says in words: only what becomes an argument.
		if strings.Contains(code, "fail \"") {
			continue
		}
		for _, m := range regexp.MustCompile(`args\+=\(([^)]*)\)`).FindAllStringSubmatch(code, -1) {
			options = append(options, strings.Fields(m[1])...)
		}
	}
	if want := []string{"-engine", `"$engine"`, "-skip-outputs", "-checked", "-base", `"$base_arg"`, `"$land_tx"`}; !slices.Equal(options, want) {
		t.Errorf("the part of run.sh for a landing with tx gives tfbraid %q, want %q, beside the directory and who asks", options, want)
	}
	// -checked is an argument in that part alone, and for every landing with
	// tx: no condition stands before it.
	if n := strings.Count(string(script), "-checked"); n != 1 || !strings.Contains(part, "\n      args+=(-checked -base \"$base_arg\" \"$land_tx\")") {
		t.Errorf("run.sh has -checked %d times, want once, in the part for tx and without a condition", n)
	}
	for _, option := range []string{"(-unfinished)", "(-unmerged)", `(-pr "$pr")`} {
		if n := strings.Count(string(script), option); strings.Contains(part, option) || option != `(-pr "$pr")` && n != 1 {
			t.Errorf("run.sh has %s as an argument %d times, and in the part for tx: %t", option, n, strings.Contains(part, option))
		}
	}
}

// A landing takes pr or tx. With both, nothing says which transaction is
// meant, and tfbraid is not started. With neither, it is the landing of a
// pull request that lacks one, as before.
func TestRunLandTakesAPullRequestOrATransaction(t *testing.T) {
	t.Parallel()
	a := newLandByTx(t)
	a.env["INPUT_PR"] = "o/r#7"
	if out, code := a.run(); code != 1 || a.read("args") != "" || !strings.HasPrefix(out, "::error title=tfbraid::land takes pr or tx, and not both, and nothing was landed") {
		t.Errorf("both: exit %d, arguments %q\n%s", code, a.read("args"), out)
	}
	for _, event := range []string{"workflow_dispatch", "push"} {
		a = newLandByTx(t)
		a.env["INPUT_TX"], a.env["GITHUB_EVENT_NAME"] = "", event
		if out, code := a.run(); code != 1 || a.read("args") != "" || !strings.HasPrefix(out, "::error title=tfbraid::set pr: the pull request whose transaction lands, as owner/repo#number") {
			t.Errorf("neither, on %s: exit %d, arguments %q\n%s", event, code, a.read("args"), out)
		}
	}
	// The pull request of the event is no input pr: on workflow_dispatch
	// there is none, and what a job sets by itself names nothing to tfbraid.
	a = newLandByTx(t)
	a.env["PR_NUMBER"], a.env["INPUT_GITHUB_TOKEN"] = "7", actionToken
	if out, code := a.run(); code != 0 || slices.Contains(a.arguments(), "-pr") || a.read("gh") != "" {
		t.Errorf("exit %d, arguments %q, gh %q\n%s", code, a.arguments(), a.read("gh"), out)
	}
}

// The landing of one transaction is for a run started by hand or through the
// API, as a recover and a rollback are: workflow_dispatch is the one event
// that the action runs it on. A landing with pr runs on every event, as
// before.
func TestRunLandByTransactionNeedsAPersonToStartIt(t *testing.T) {
	t.Parallel()
	events := []string{
		"workflow_dispatch", "", " ", "workflow_call", "merge_group", "schedule", "workflow_run", "issue_comment", "push", "pull_request",
		"pull_request_target", "pull_request_review", "repository_dispatch", "deployment", "deployment_status", "check_suite", "release", "dynamic",
		"Workflow_Dispatch", "WORKFLOW_DISPATCH", "workflow_dispatch ", " workflow_dispatch", "workflow_dispatch\n", "workflow_dispatch\npush",
		"push\nworkflow_dispatch", "workflow_dispatch,push", "workflow-dispatch", "workflow_dispatc", "workflow_dispatchh", "*", "workflow_*",
	}
	var accepted []string
	for _, event := range events {
		a := newLandByTx(t)
		a.env["GITHUB_EVENT_NAME"] = event
		out, code := a.run()
		if code == 0 && slices.Contains(a.arguments(), landedTx) {
			accepted = append(accepted, event)
			continue
		}
		said := "land with tx is for a run started by hand or through the API"
		if event == "pull_request_target" {
			said = "tfbraid does not run on pull_request_target"
		}
		if code != 1 || a.read("args") != "" || !strings.HasPrefix(out, "::error title=tfbraid::"+said) {
			t.Errorf("on %q: exit %d, arguments %q\n%s", event, code, a.read("args"), out)
		}
	}
	if !slices.Equal(accepted, []string{"workflow_dispatch"}) {
		t.Errorf("a landing with tx runs on %q, want on workflow_dispatch and on nothing else", accepted)
	}
	a := newLandByTx(t)
	delete(a.env, "GITHUB_EVENT_NAME")
	if out, code := a.run(); code != 1 || a.read("args") != "" || !strings.HasPrefix(out, "::error title=tfbraid::land with tx is for a run started by hand or through the API") {
		t.Errorf("without an event: exit %d, arguments %q\n%s", code, a.read("args"), out)
	}
	// With pr, on a push and by hand, as before.
	for _, event := range []string{"push", "workflow_dispatch", "pull_request", ""} {
		a := newAction(t, "land")
		a.env["GITHUB_EVENT_NAME"], a.env["INPUT_TX"] = event, ""
		if out, code := a.run(); code != 0 || !strings.HasPrefix(a.read("args"), "land ") || !strings.Contains(a.read("args"), " -pr o/r#7 ") {
			t.Errorf("with pr on %q: exit %d, arguments %q\n%s", event, code, a.read("args"), out)
		}
	}
}

// The ID is taken only in the form that tfbraid asks of one, as a recover
// takes it. Anything else ends the step before tfbraid is started, and is
// printed nowhere: it could be an option, or a line that the runner takes for
// a command.
func TestRunLandByTransactionTakesOnlyTheIDOfATransaction(t *testing.T) {
	t.Parallel()
	for name, value := range map[string]string{
		"an ID": landedTx, "one letter": "a", "small letters": strings.ToLower(landedTx), "40 characters": strings.Repeat("Z", 40),
		"41 characters": strings.Repeat("Z", 41), "space": " ", "the option of what is not merged": "-unmerged", "an option with two": "--unmerged",
		"an option behind it": landedTx + " -unmerged", "an option before it": "-unfinished " + landedTx, "space behind it": landedTx + " ",
		"a line behind it": landedTx + "\n", "a second line": landedTx + "\n-unmerged", "a command of the runner": "::error::" + landedTx,
		"a line with such a one": landedTx + "\n::error::x", "a path": "../" + landedTx, "a pattern": "*", "a substitution": "$(echo " + landedTx + ")",
		"a hyphen": "01KD4N7C-3W5X8Y0Z2A4B6D8F9G", "a pull request": "o/r#7", "a letter of another script": "01KD4N7C3W5X8Y0Z2A4B6D8F9Г",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newLandByTx(t)
			a.env["INPUT_TX"] = value
			out, code := a.run()
			args := a.arguments()
			if regexp.MustCompile(`^[0-9A-Za-z]{1,40}$`).MatchString(value) && !strings.HasSuffix(value, "\n") {
				if code != 0 || len(args) < 2 || args[slices.Index(args, "-json")-1] != value {
					t.Errorf("exit %d, arguments %q\n%s", code, args, out)
				}
				return
			}
			if code != 1 || args != nil || !strings.HasPrefix(out, "::error title=tfbraid::tx is not the ID of a transaction") {
				t.Errorf("exit %d, arguments %q\n%s", code, args, out)
			}
			if rest := strings.TrimSpace(value); rest != "" && rest != "*" && strings.Contains(out, rest) || strings.Count(out, "\n") != 1 {
				t.Errorf("the value is printed, or more than one line:\n%s", out)
			}
		})
	}
}

// The run is of no push, so the commit that the landing records is named:
// the base branch as a branch of origin, which is fetched, and nothing that
// may be old. Without base there is no landing. And nothing that can be
// another commit than one of the base branch: not the ID of a commit, which a
// landing with pr takes, and not the branch that the commit of a rollback is
// pushed to. tfbraid cannot tell that commit from the base branch after a
// fast-forward (internal/tx, TestLandWithCheckedTakesTheBaseBranchAtItsWord).
func TestRunLandByTransactionTakesTheBaseBranchAsItIsNow(t *testing.T) {
	t.Parallel()
	remote := t.TempDir()
	sh(t, remote, "git init -q -b main . && git commit -q --allow-empty -m one && git branch tfbraid-rollback-"+rolledBackTx)
	const cannot = "could not fetch the base branch from origin, and a landing must not record a commit of it that may be old"
	const notForm = "with tx, base is the base branch in the form origin/NAME, as origin/main, and nothing was landed: the ID of a commit, or another name, can be a commit that is not of the base branch"
	const notName = "with tx, base is the base branch in the form origin/NAME, as origin/main, and nothing was landed: the name is none that a branch can have"
	const ofRollback = "with tx, base is the base branch, and nothing was landed: a branch that is called tfbraid-rollback-... has the commit of a rollback for its pull request"
	const none = "set base: a landing with tx records the base branch as origin has it now, as origin/main"
	for name, tt := range map[string]struct {
		base, before string
		want         string // what tfbraid is given, or what is said for a refusal
		fetched      bool
	}{
		"none":                          {"", "", none, false},
		"the branch of origin":          {"origin/main", "", "refs/remotes/origin/main", true},
		"the whole name":                {"refs/remotes/origin/main", "", "refs/remotes/origin/main", true},
		"the name with remotes":         {"remotes/origin/main", "", "refs/remotes/origin/main", true},
		"the whole ID":                  {"<ID>", "", notForm, false},
		"the whole ID, 64":              {strings.Repeat("a", 64), "", notForm, false},
		"the bare name":                 {"main", "", notForm, false},
		"a local branch":                {"refs/heads/main", "", notForm, false},
		"a tag":                         {"refs/tags/v1", "", notForm, false},
		"another remote":                {"upstream/main", "", notForm, false},
		"an option":                     {"-unmerged", "", notForm, false},
		"origin alone":                  {"origin/", "", notForm, false},
		"a commit before it":            {"origin/main~1", "", notName, false},
		"a commit by its parent":        {"origin/main^{commit}", "", notName, false},
		"two lines":                     {"origin/main\n-unmerged", "", notName, false},
		"the branch of a rollback":      {"origin/tfbraid-rollback-" + rolledBackTx, "", ofRollback, false},
		"that branch, the whole name":   {"refs/remotes/origin/tfbraid-rollback-" + rolledBackTx, "", ofRollback, false},
		"that branch, with remotes":     {"remotes/origin/tfbraid-rollback-" + rolledBackTx, "", ofRollback, false},
		"a branch of that kind, no ID":  {"origin/tfbraid-rollback-", "", ofRollback, false},
		"a branch of that kind, a path": {"origin/tfbraid-rollback-x/y", "", ofRollback, false},
		"HEAD":                          {"HEAD", "", notForm, false},
		"a part of an ID":               {"0123456", "", notForm, false},
		"an origin out of reach":        {"origin/main", "git remote set-url origin /nowhere", cannot, false},
		"origin/HEAD":                   {"origin/HEAD", "", cannot, false},
	} {
		t.Run(name, func(t *testing.T) {
			a := newLandByTx(t)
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
			} else if i := slices.Index(args, "-base"); code != 0 || i < 0 || args[i+1] != want || args[i+2] != landedTx {
				t.Errorf("exit %d, arguments %q\n%s", code, args, out)
			}
			if got := sh(t, dir, "git rev-parse refs/remotes/origin/main") == now; got != tt.fetched {
				t.Errorf("origin/main is as origin has it: %t, want %t\n%s", got, tt.fetched, out)
			}
		})
	}
}

// In a shallow clone tfbraid cannot tell whether the base branch has the
// commit of the rollback, and would refuse the landing: the step says what
// to change, before tfbraid is started. And no head of a pull request is fetched for a landing
// with tx, whatever number the job has.
func TestRunLandByTransactionRefusesAShallowClone(t *testing.T) {
	t.Parallel()
	remote := t.TempDir()
	head := sh(t, remote, `git init -q -b main . && git commit -q --allow-empty -m one && git commit -q --allow-empty -m two
git checkout -q --detach; git commit -q --allow-empty -m 'a pull request'; git update-ref refs/pull/7/head HEAD; git rev-parse HEAD; git checkout -q main`)
	a := newLandByTx(t)
	dir := t.TempDir()
	sh(t, dir, "git clone -q --depth 1 file://"+remote+" .")
	a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_BASE"] = dir, "origin/main"
	out, code := a.run()
	if code != 1 || a.read("args") != "" || !strings.Contains(out, "::error title=tfbraid::the checkout is shallow, so the commits of the transaction are missing: set fetch-depth: 0") {
		t.Errorf("exit %d, arguments %q\n%s", code, a.read("args"), out)
	}

	a = newLandByTx(t)
	dir = t.TempDir()
	sh(t, dir, "git clone -q file://"+remote+" .")
	a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_BASE"], a.env["PR_NUMBER"] = dir, "origin/main", "7"
	if out, code := a.run(); code != 0 || !slices.Contains(a.arguments(), landedTx) {
		t.Fatalf("exit %d, arguments %q\n%s", code, a.arguments(), out)
	}
	if cmd := sh(t, dir, "git cat-file -e "+head+" 2>/dev/null && echo there || echo missing"); cmd != "missing" {
		t.Errorf("the head of a pull request was fetched for a landing with tx")
	}
}

// How the landing of one transaction ended is in the log with the codes of
// its findings. A landing that is refused fails the step, unless the step is
// told not to fail for it, and then the step says what a refusal can be: the
// base branch lacks the commit, the clone cannot tell, or the apply is not
// finished. A landing with pr says what it said before, in both.
func TestRunLandByTransactionSaysWhatItFound(t *testing.T) {
	t.Parallel()
	transaction := func(status string) string {
		return `"transaction": {"id": "` + landedTx + `", "kind": "rollback", "status": "` + status + `"}`
	}
	for name, c := range map[string]struct {
		fields, result, failOnBlocked string
		code, exit                    int
		want                          string
	}{
		"landed":             {transaction("LANDED"), "ok", "", 0, 0, "result ok, transaction " + landedTx + " LANDED"},
		"a note":             {transaction("LANDED") + `, "findings": [{"code": "NOT_MERGED", "blocking": false}]`, "ok", "", 0, 0, "result ok, transaction " + landedTx + " LANDED, findings NOT_MERGED"},
		"not merged":         {transaction("COMMITTED") + `, "findings": [{"code": "NOT_MERGED", "blocking": true}]`, "blocked", "", 3, 3, "result blocked, transaction " + landedTx + " COMMITTED, findings NOT_MERGED"},
		"not finished":       {transaction("PARTIAL") + `, "findings": [{"code": "PARTIAL_APPLY", "blocking": true}, {"code": "NOT_MERGED", "blocking": true}]`, "blocked", "", 3, 3, "result blocked, transaction " + landedTx + " PARTIAL, findings NOT_MERGED, PARTIAL_APPLY"},
		"told not to fail":   {transaction("COMMITTED") + `, "findings": [{"code": "NOT_MERGED", "blocking": true}]`, "blocked", "false", 3, 0, "result blocked, transaction " + landedTx + " COMMITTED, findings NOT_MERGED"},
		"an error":           {`"error": "no transaction of that ID"`, "error", "", 1, 1, "result error"},
		"a code with a line": {transaction("LANDED") + `, "findings": [{"code": "NOT_MERGED\n::error::worded"}]`, "ok", "", 0, 0, "result ok, transaction " + landedTx + " LANDED"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newLandByTx(t)
			a.stub(c.code)
			a.report(`{"schema_version": "1", "command": "land", "result": "` + c.result + `", ` + c.fields + `}`)
			a.env["INPUT_FAIL_ON_BLOCKED"] = c.failOnBlocked
			out, code := a.run()
			want := "tfbraid land: ended with exit code " + string(rune('0'+c.code)) + ", " + c.want
			if got := ended(out); code != c.exit || !slices.Equal(got, []string{want}) || strings.Contains(out, "worded") || strings.Contains(out, "::error::") {
				t.Errorf("exit %d, the log says %q, want %q\n%s", code, got, want, out)
			}
			if c.failOnBlocked == "false" && !strings.Contains(out, "tfbraid: blocked: the base branch does not have the commit of the transaction, the clone of this job cannot tell whether it has, or its apply is not finished; see the report") {
				t.Errorf("the step does not say why it was blocked:\n%s", out)
			}
			if !strings.Contains(a.read("output"), "exit-code="+string(rune('0'+c.code))+"\n") || a.read("summary") == "" || a.read("gh") != "" {
				t.Errorf("outputs %q, summary %q, gh %q", a.read("output"), a.read("summary"), a.read("gh"))
			}
		})
	}
	a := newAction(t, "land")
	a.report(`{"schema_version": "1", "command": "land", "result": "ok", ` + transaction("LANDED") + `, "findings": [{"code": "NOT_MERGED", "blocking": false}]}`)
	out, code := a.run()
	if got, want := ended(out), "tfbraid land: ended with exit code 0, result ok, transaction "+landedTx+" LANDED"; code != 0 || !slices.Equal(got, []string{want}) {
		t.Errorf("with pr: exit %d, the log says %q, want %q\n%s", code, got, want, out)
	}
	if slices.Contains(a.arguments(), "-checked") || strings.Contains(a.read("output"), "revert-commit") {
		t.Errorf("with pr: arguments %q, outputs %q", a.arguments(), a.read("output"))
	}
	a = newAction(t, "land")
	a.stub(3)
	a.report(`{"schema_version": "1", "command": "land", "result": "blocked", ` + transaction("COMMITTED") + `, "findings": [{"code": "NOT_MERGED", "blocking": true}]}`)
	a.env["INPUT_FAIL_ON_BLOCKED"] = "false"
	if out, code := a.run(); code != 0 || !strings.Contains(out, "tfbraid: blocked: the change is not merged, or its apply is not finished; see the report\n") || strings.Contains(out, "cannot tell") {
		t.Errorf("with pr, blocked: exit %d\n%s", code, out)
	}
}

// The example of docs/usage/github-actions.md for the landing of a rollback:
// a person starts it with the ID of the rollback. It is one job, in the
// environment of every landing and with what the landing by hand may, and it
// names the transaction and the base branch and nothing else: neither of the
// two words that land what a check refuses.
func TestLandARollbackExample(t *testing.T) {
	t.Parallel()
	w := handExample(t, "tfbraid land a rollback")
	want := map[string]any{"workflow_dispatch": map[string]any{"inputs": map[string]any{
		"tx": map[string]any{"description": "ID of the rollback, as the output transaction of its run and tfbraid status show it", "required": true},
	}}}
	if !reflect.DeepEqual(w.On, want) {
		t.Errorf("it runs on %v", w.On)
	}
	if w.RunName != "land rollback ${{ inputs.tx }}" || w.Concurrency != nil || w.Env != nil {
		t.Errorf("named %q, concurrency %v, env %v", w.RunName, w.Concurrency, w.Env)
	}
	land, byHand, onPush := w.Jobs["land"], handExample(t, "tfbraid land by hand").Jobs["land"], handExample(t, "tfbraid land").Jobs["land"]
	if len(w.Jobs) != 1 || land.Environment != "tfbraid-base" || land.Environment != byHand.Environment || land.Environment != onPush.Environment ||
		land.Environment == handExample(t, "tfbraid rollback").Jobs["apply"].Environment {
		t.Errorf("jobs %d, environment %v, want that of every landing, %v", len(w.Jobs), land.Environment, byHand.Environment)
	}
	if !maps.Equal(land.Permissions, map[string]string{"contents": "read", "id-token": "write"}) || !maps.Equal(land.Permissions, byHand.Permissions) {
		t.Errorf("the job may %v, want as the landing by hand, %v", land.Permissions, byHand.Permissions)
	}
	if !maps.Equal(land.Env, map[string]string{"TFBRAID_COORDINATOR": "s3://my-bucket/tfbraid/v1/prod"}) || !maps.Equal(land.Env, byHand.Env) {
		t.Errorf("the job sets %v", land.Env)
	}
	if land.RunsOn != "ubuntu-latest" || land.RunsOn != byHand.RunsOn || land.Timeout != nil || land.If != nil || land.Needs != nil || len(land.Outputs) != 0 {
		t.Errorf("the job runs on %v for %v minutes, if %v, needs %v, outputs %v", land.RunsOn, land.Timeout, land.If, land.Needs, land.Outputs)
	}
	checkSequence(t, "land", land.Steps, checkout, "run: terraform init", tfbraidAction)
	if len(land.Steps) != 3 {
		t.Fatalf("the steps: %+v", land.Steps)
	}
	// No step has a condition or a variable: no input and no secret is one.
	for n, s := range land.Steps {
		if s.If != "" || s.Env != nil {
			t.Errorf("step %d: if %q, env %v", n, s.If, s.Env)
		}
	}
	// The default branch, with the history and the branches, and with the
	// credentials of the checkout, for the fetch of the base branch.
	if checkout := land.Steps[0]; !strings.HasPrefix(checkout.Uses, "actions/checkout@") || !maps.Equal(checkout.With, map[string]string{"fetch-depth": "0"}) || !maps.Equal(checkout.With, byHand.Steps[1].With) {
		t.Errorf("the checkout: %+v", checkout)
	}
	if last := land.Steps[2]; last.Uses != ownUses || !maps.Equal(last.With, map[string]string{"command": "land", "tx": "${{ inputs.tx }}", "base": "origin/main"}) {
		t.Errorf("the landing: %+v", last)
	}
	text := exampleText(t, "tfbraid land a rollback")
	for _, word := range []string{"unmerged", "unfinished", "skip-outputs", "inputs.pr", "pr:", "fail-on-blocked", "github-token", "contents: write", "pull-requests", "continue-on-error", "self-hosted", "tfbraid-apply"} {
		if strings.Contains(text, word) {
			t.Errorf("the example has %q", word)
		}
	}
	if n := strings.Count(text, "inputs.tx"); n != 2 {
		t.Errorf("the example reads the input tx %d times, want in the name and in the step", n)
	}
	// The page gives the order for a change that was merged.
	page := readPage(t, examplesPage)
	_, section, found := strings.Cut(page, "\n## Land a rollback by hand\n")
	section, _, _ = strings.Cut(section, "\n## ")
	roll, merge, landing := strings.Index(section, "1. Roll back."), strings.Index(section, "2. Bring the revert to the base branch"), strings.Index(section, "3. Land the rollback")
	if !found || roll < 0 || merge < roll || landing < merge {
		t.Errorf("%s does not give the steps for a merged change in their order: roll back, merge the revert, land", examplesPage)
	}
}
