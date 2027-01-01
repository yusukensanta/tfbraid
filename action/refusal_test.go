//go:build !windows

package action

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// An approval that is refused says why in one word, the output refusal, as a
// merge does: for a workflow or an agent that decides what to do next.

// approvalRefusals has, for each word, a part of every error that it stands
// for. It is the list of the test: what the scripts say is compared with it,
// in every test that expects a refusal (refusalOf).
var approvalRefusals = map[string][]string{
	"input": {
		"set base to the name of the branch", "self-approval must be", "command approval needs github-token",
		"plan-workflow is for an approval by a comment", "set environment to the name of the environment",
		"set head to the commit that was planned", "set pr to a pull request of this repository",
		"the plan that this run answers is of another commit than head names", "the plan that this run answers is not of the pull request that pr names",
		"set plan-workflow to the file name", "environment is for the approval by the reviewers", "pr is the pull request that the comment is on",
		"head, digest, and actor are not what the comment says",
		"merge-method must be merge, squash, or rebase: the method that the job", "merge-method is for an approval by a comment",
	},
	"event": {
		"command approval works in a run on workflow_run only", "the run that this one answers was not started by a pull request",
		"only a new comment is an approval", "the comment is on an issue",
	},
	"again":   {"this run is started again"},
	"runner":  {"GITHUB_RUN_ID is not the ID of a run", "GITHUB_REPOSITORY_ID is not the ID of a repository", "command approval needs unzip", "this machine does not say how long"},
	"timeout": {"GitHub did not answer in time"},
	"unavailable": {
		"GitHub did not say what the pull request is now", "GitHub did not say who pushed to the branch", "GitHub did not say who approved this run",
		"there is no list of approvers", "GitHub did not give the comment again", "GitHub did not give the runs of the workflow",
		"GitHub did not give all runs of the plan", "GitHub did not say what the plan left", "GitHub did not give the whole list of what the plan left",
		"GitHub did not give the artifact of the plan",
	},
	"unreadable": {
		"what GitHub says about the pull request cannot be read", "what GitHub says about who pushed to the branch of the pull request cannot be read",
		"the event of this run cannot be read as the end of a plan", "what GitHub says about the approvals of this run cannot be read",
		"the event of this run cannot be read as a comment", "what GitHub says about the comment cannot be read",
		"what GitHub says about the plans of this commit cannot be read", "what GitHub says about the artifact of the plan cannot be read",
	},
	"closed": {"the pull request is not open any more"},
	"fork":   {"the pull request is from another repository", "the plan is of a pull request from another repository"},
	"base":   {"the pull request is not for the branch that base names"},
	"moved":  {"is not the last one of the pull request any more"},
	"who": {
		"GitHub does not say who opened the pull request", "GitHub does not say of every push", "GitHub does not say who started the plan,",
		"GitHub names no person as the approver", "GitHub names no person as the author of the comment", "GitHub does not say who started a plan of this commit",
	},
	"job":               {"is counted to github-actions[bot]"},
	"self":              {"the approver started the plan or opened the pull request", "the approver pushed to the branch", "the approver started a plan of this commit"},
	"pushes-long":       {"has more than 1000 pushes"},
	"pushes-incomplete": {"GitHub has no list of who pushed", "does not have the approved commit", "lacks a part"},
	"not-approved":      {"nobody approved this run: GitHub started the job"},
	"rejected":          {"this run was rejected for the environment"},
	"skipped":           {"an administrator started the job and skipped the rules"},
	"undecided":         {"neither an approval nor a rejection"},
	"form":              {"the comment is not an approval"},
	"app":               {"the comment was written by an app"},
	"approvers":         {"on the default branch, is empty", "on the default branch, has a key twice", "on the default branch, cannot be read"},
	"not-listed":        {"has the author of the comment under another login", "the author of the comment is not on the list of approvers"},
	"edited":            {"the comment was edited since it was written"},
	"no-plan":           {"GitHub has no plan of commit", "the last plan of this commit left no report"},
	"running":           {"has not ended yet"},
	"plan-report": {
		"the artifact of the plan is larger than a report is", "the artifact of the plan cannot be read: it has to have the report",
		"the report of the plan is of another commit", "the report of the plan is not one of tfbraid plan",
	},
	"plan-result": {"did not end with something to apply"},
	"digest":      {"the digest of the comment is not that of the last plan"},
	"method":      {"and this workflow does not merge", "the comment approves a merge with the method"},
	"error":       {"nobody is left who approved", "the approval could not be checked: the script ended before it had an answer"},
}

// refusalOf returns the outputs that go with what a refused approval printed:
// the one word that the list of the test has for its error.
func refusalOf(t *testing.T, out string) string {
	t.Helper()
	var words []string
	for word, parts := range approvalRefusals {
		for _, part := range parts {
			if strings.Contains(out, part) && !slices.Contains(words, word) {
				words = append(words, word)
			}
		}
	}
	if len(words) != 1 {
		sort.Strings(words)
		t.Errorf("the test has the words %v for this refusal, and needs one:\n%s", words, out)
		return "no word"
	}
	return "refusal=" + words[0] + "\n"
}

// Every word, each by one way to it, written out here and not taken from what
// the script printed.
func TestApprovalSaysWhyInOneWord(t *testing.T) {
	t.Parallel()
	someone := person(22, "second")
	after := map[string]func(*gate){
		"input":             func(g *gate) { g.env["INPUT_BASE"] = "" },
		"event":             func(g *gate) { g.env["GITHUB_EVENT_NAME"] = "workflow_dispatch" },
		"again":             func(g *gate) { g.env["GITHUB_RUN_ATTEMPT"] = "2" },
		"runner":            func(g *gate) { g.env["GITHUB_RUN_ID"] = "the first" },
		"unavailable":       func(g *gate) { g.write("approvals-fail", "") },
		"unreadable":        func(g *gate) { g.approvals = "null" },
		"closed":            func(g *gate) { g.pull["state"] = "closed" },
		"fork":              func(g *gate) { at(g.pull, "head", "repo")["id"] = 5 },
		"base":              func(g *gate) { at(g.pull, "base")["ref"] = "release" },
		"moved":             func(g *gate) { at(g.pull, "head")["sha"] = strings.Repeat("e", 40) },
		"who":               func(g *gate) { g.pull["user"] = nil },
		"job":               func(g *gate) { g.pull["user"] = object{"id": 77, "login": "github-actions[bot]", "type": "Bot"} },
		"self":              func(g *gate) { g.approvals = []any{approvalOf("approved", gateEnvironment, person(pusher, "pusher"))} },
		"pushes-long":       func(g *gate) { g.write("pushes-endless", "") },
		"pushes-incomplete": func(g *gate) { g.pushes = []any{} },
		"not-approved":      func(g *gate) { g.approvals = []any{} },
		"rejected":          func(g *gate) { g.approvals = []any{approvalOf("rejected", gateEnvironment, someone)} },
		"skipped":           func(g *gate) { g.approvals = []any{approvalOf("skipped", gateEnvironment, someone)} },
		"undecided":         func(g *gate) { g.approvals = []any{approvalOf("pending", gateEnvironment, someone)} },
		"error":             func(g *gate) { delete(g.env, "GITHUB_REPOSITORY") },
	}
	withReport := func(report string) func(*commentGate) {
		return func(g *commentGate) { g.zip = zipOf(g.t, zipEntry{planEntry, report, 0o644}) }
	}
	byComment := map[string]func(*commentGate){
		"form":      func(g *commentGate) { g.says("looks good to me") },
		"app":       func(g *commentGate) { at(g.event, "comment")["performed_via_github_app"] = object{"id": 3} },
		"approvers": func(g *commentGate) { g.list = object{"version": 1, "approvers": []any{}} },
		"not-listed": func(g *commentGate) {
			g.list = object{"version": 1, "approvers": []any{object{"login": "second", "id": 22}}}
		},
		"edited":  func(g *commentGate) { g.comment["updated_at"] = "2026-12-27T09:05:00Z" },
		"no-plan": func(g *commentGate) { g.runs = inPages("workflow_runs") },
		"running": func(g *commentGate) {
			run := planRun(4141, person(pusher, "pusher"), person(restarter, "restarter"))
			run["status"] = "in_progress"
			g.runs = inPages("workflow_runs", run)
		},
		"plan-report": func(g *commentGate) { g.zip = zipOf(g.t, zipEntry{"another.json", planReport(approvedCommit), 0o644}) },
		"plan-result": withReport(strings.Replace(planReport(approvedCommit), `"result": "ok"`, `"result": "error"`, 1)),
		"digest":      withReport(strings.Replace(planReport(approvedCommit), approvedDigest, "sha256:"+strings.Repeat("0", 64), 1)),
		"method":      func(g *commentGate) { g.says(mergeLine("squash")) },
	}
	// timeout is a call that hangs: TestApprovalRefusesWhereGitHubHangs.
	said := []string{"timeout"}
	check := func(t *testing.T, a *action, word, out string, code int) {
		t.Helper()
		// Where the script ends by itself, the shell says first what ended it.
		if _, last, _ := strings.Cut(out, "parameter null or not set\n"); word == "error" && strings.Count(out, "\n") == 2 {
			out = last
		}
		if code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::") || strings.Count(out, "\n") != 1 {
			t.Errorf("exit %d, want 1 and one error:\n%s", code, out)
		}
		if output := a.read("output"); output != "refusal="+word+"\n" {
			t.Errorf("outputs %q, want the refusal %s alone:\n%s", output, word, out)
		}
		// The list of the test has the same word for what was said.
		if want := refusalOf(t, out); want != "refusal="+word+"\n" {
			t.Errorf("the list of the test has %q for this error:\n%s", want, out)
		}
	}
	for word, change := range after {
		said = append(said, word)
		t.Run("after a review, "+word, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			change(g)
			out, code := g.ask()
			check(t, g.action, word, out, code)
		})
	}
	for word, change := range byComment {
		said = append(said, word)
		t.Run("by a comment, "+word, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			change(g)
			out, code := g.ask()
			check(t, g.action, word, out, code)
		})
	}
	if words := wordsOf(approvalRefusals); !sameWords(said, words) {
		sort.Strings(said)
		t.Errorf("the test goes to %v, and the words are %v", said, words)
	}
}

func wordsOf(list map[string][]string) []string {
	var words []string
	for word := range list {
		words = append(words, word)
	}
	sort.Strings(words)
	return words
}

func sameWords(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	sort.Strings(a)
	sort.Strings(b)
	return slices.Equal(a, b)
}

// The words are the same in four places: where the scripts refuse, in the
// comment of approval.sh that lists them, in action.yml, and in the table of
// the page of the examples. Every refusal of the scripts names one, and the
// list of the test has an error for each.
func TestApprovalRefusalsAreDocumented(t *testing.T) {
	t.Parallel()
	read := func(name string) string {
		text, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	inList := func(list string) []string {
		list = strings.NewReplacer("\n", " ", "#", " ", " and ", " ", " or ", " ").Replace(list)
		return strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' })
	}
	want := wordsOf(approvalRefusals)

	used := map[string]bool{}
	for _, name := range []string{"approval.sh", "approval-review.sh", "approval-comment.sh"} {
		script := read(name)
		for _, found := range regexp.MustCompile(`\brefuse ([a-z-]+) "`).FindAllStringSubmatch(script, -1) {
			used[found[1]] = true
		}
		// The one function that ends with an error is refuse, and it is given a word.
		if regexp.MustCompile(`(?m)^[^#\n]*\bfail\b`).MatchString(script) || regexp.MustCompile(`(?m)^[^#\n]*\brefuse +["$]`).MatchString(script) {
			t.Errorf("%s refuses somewhere without a word", name)
		}
	}
	used["error"] = true // also what the script leaves where it ends by itself
	var inScripts []string
	for word := range used {
		inScripts = append(inScripts, word)
	}
	if !sameWords(inScripts, want) {
		sort.Strings(inScripts)
		t.Errorf("the scripts refuse with %v, and the test has %v", inScripts, want)
	}

	_, own, found := strings.Cut(read("approval.sh"), "The words are this script's own: ")
	own, _, _ = strings.Cut(own, ", which is also")
	if !found || !sameWords(inList(own), want) {
		t.Errorf("approval.sh lists %v, want %v", inList(own), want)
	}

	_, yml, found := strings.Cut(read(filepath.Join("..", "action.yml")), "why nothing is approved, in one word: ")
	yml, _, _ = strings.Cut(yml, "\n    value:")
	if !found || !sameWords(inList(yml), want) {
		t.Errorf("action.yml lists %v, want %v", inList(yml), want)
	}
	if !strings.Contains(read(filepath.Join("..", "action.yml")), "value: ${{ steps.merge.outputs.refusal || steps.approval.outputs.refusal }}\n") {
		t.Error("action.yml does not give the output refusal of the step approval")
	}

	_, table, found := strings.Cut(read(filepath.Join("..", examplesPage)), "\n**If it does not approve,**")
	_, table, _ = strings.Cut(table, "\n| Word | Why | What to do |\n|---|---|---|\n")
	table, _, _ = strings.Cut(table, "\n\n")
	var inPage []string
	for _, row := range strings.Split(table, "\n") {
		if cells := strings.Split(row, "|"); len(cells) == 5 && strings.TrimSpace(cells[2]) != "" && strings.TrimSpace(cells[3]) != "" {
			inPage = append(inPage, strings.Trim(cells[1], " `"))
		} else {
			t.Errorf("a row of the table of %s that is not a word, why, and what to do: %q", examplesPage, row)
		}
	}
	if !found || !sameWords(inPage, want) {
		t.Errorf("%s lists %v, want %v", examplesPage, inPage, want)
	}
}
