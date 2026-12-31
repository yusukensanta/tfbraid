//go:build !windows

package action

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The command approval, with a stand-in for gh: the first step of a job that
// applies, which goes on only if GitHub has recorded that a person approved
// this run.

const (
	// gh answers with the two files of the test. Of the approvals, only a call
	// that asks for every page gets the second one. It prints on both streams
	// where it fails, as the real one does with the body of an error.
	fakeGateGh = `#!/usr/bin/env bash
echo "gh token=${GH_TOKEN:-} $*" >>"$FAKE/gh"
case "$*" in
  *"repos/o/r/actions/runs/4242/approvals"*)
    cat "$FAKE/approvals.json"
    case " $* " in *" --paginate "*) cat "$FAKE/approvals-2.json" 2>/dev/null ;; esac
    if [ -e "$FAKE/approvals-fail" ]; then echo "::warning::of the answer" >&2; exit 1; fi ;;
  *"repos/o/r/pulls/7")
    cat "$FAKE/pull.json"
    if [ -e "$FAKE/pull-fail" ]; then echo "::warning::of the answer" >&2; exit 1; fi ;;
` + fakePushes + `
  *) echo "unexpected call" >&2; exit 1 ;;
esac
exit 0
`
	// Who pushed to the branch, for both ways of approving. The name of the
	// branch comes as it stands in a URL. A second page is only for a call that
	// asks for every page.
	fakePushes = `  *"repos/o/r/activity?ref=refs%2Fheads%2F$(cat "$FAKE/branch")&per_page=100")
    cat "$FAKE/pushes"
    case " $* " in *" --paginate "*) cat "$FAKE/pushes-2" 2>/dev/null ;; esac
    if [ -e "$FAKE/pushes-endless" ]; then head -c 67108864 /dev/zero && touch "$FAKE/pushes-fetched"; fi
    if [ -e "$FAKE/pushes-fail" ]; then echo "::warning::of the answer" >&2; exit 1; fi ;;`
	gateEnvironment = "tfbraid-apply"
	// The people of the tests, by ID.
	pusher, restarter, opener, reviewer = 11, 12, 13, 21
)

// noCommit stands before a branch was made and after it was deleted.
var noCommit = strings.Repeat("0", 40)

type object = map[string]any

// approvalOf is an entry in the form that GitHub gives it, as the trial of
// e2e/approval read it: the comment is there and empty where nobody wrote one.
func approvalOf(state, environment string, user any) object {
	const at = "2026-12-27T07:40:00Z"
	return object{"state": state, "comment": "", "user": user, "environments": []any{object{
		"id": 32277610040, "node_id": "EN_x", "name": environment, "url": "https://api.github.com/repos/o/r/environments/" + environment,
		"html_url": "https://github.com/o/r/deployments/activity_log?environments_filter=" + environment, "created_at": at, "updated_at": at, "can_admins_bypass": true,
	}}}
}

func person(id int, login string) object {
	return object{"id": id, "login": login, "type": "User", "node_id": "U_x", "url": "https://api.github.com/users/" + login, "user_view_type": "public", "site_admin": false}
}

// gate is one use of command approval: the event of the run, and what GitHub
// answers. As newGate leaves it, the run is approved.
type gate struct {
	*action
	event, pull object
	approvals   any
	// The branch as it stands in a URL, and who pushed to it.
	branch string
	pushes any
}

// pushOf is an entry of the activity of a repository, in the form that GitHub
// gives it.
func pushOf(kind, before, after string, actor any) object {
	return object{
		"id": 56970496142, "node_id": "PSH_x", "before": before, "after": after, "ref": "refs/heads/change",
		"timestamp": "2026-12-27T07:30:00Z", "activity_type": kind, "actor": actor,
	}
}

func newGate(t *testing.T) *gate {
	t.Helper()
	a := newAction(t, "plan")
	a.script = "approval.sh"
	if err := os.WriteFile(filepath.Join(a.fake, "bin", "gh"), []byte(fakeGateGh), 0o700); err != nil {
		t.Fatal(err)
	}
	a.env = map[string]string{
		"PATH": a.env["PATH"], "FAKE": a.fake, "HOME": a.fake, "GITHUB_OUTPUT": a.env["GITHUB_OUTPUT"], "RUNNER_TEMP": a.fake,
		"GITHUB_REPOSITORY": "o/r", "GITHUB_REPOSITORY_ID": "99", "GITHUB_EVENT_NAME": "workflow_run",
		"GITHUB_EVENT_PATH": filepath.Join(a.fake, "event.json"), "GITHUB_RUN_ID": "4242", "GITHUB_RUN_ATTEMPT": "1",
		"INPUT_ENVIRONMENT": gateEnvironment, "INPUT_HEAD": approvedCommit, "INPUT_PR": "o/r#7", "INPUT_BASE": "main",
		"INPUT_SELF_APPROVAL": "false", "INPUT_GITHUB_TOKEN": actionToken,
	}
	return &gate{
		action: a,
		event: object{
			"repository": object{"id": 99},
			"workflow_run": object{
				"id": 4141, "event": "pull_request", "head_sha": approvedCommit, "head_repository": object{"id": 99},
				"pull_requests": []any{object{"number": 5}, object{"number": 7}},
				"actor":         person(pusher, "pusher"), "triggering_actor": person(restarter, "restarter"),
			},
		},
		pull: object{
			"number": 7, "state": "open", "user": person(opener, "opener"),
			"head": object{"sha": approvedCommit, "ref": "change", "repo": object{"id": 99}},
			"base": object{"ref": "main", "repo": object{"id": 99}},
		},
		approvals: []any{approvalOf("approved", gateEnvironment, person(reviewer, "reviewer"))},
		branch:    "change",
		pushes: []any{
			pushOf("push", strings.Repeat("a", 40), approvedCommit, person(pusher, "pusher")),
			pushOf("branch_creation", noCommit, strings.Repeat("a", 40), person(opener, "opener")),
		},
	}
}

func (g *gate) write(name string, content any) {
	g.t.Helper()
	data, ok := content.(string)
	if !ok {
		raw, err := json.Marshal(content)
		if err != nil {
			g.t.Fatal(err)
		}
		data = string(raw)
	}
	if err := os.WriteFile(filepath.Join(g.fake, name), []byte(data), 0o600); err != nil {
		g.t.Fatal(err)
	}
}

func (g *gate) ask() (string, int) {
	g.t.Helper()
	g.write("event.json", g.event)
	g.write("pull.json", g.pull)
	g.write("approvals.json", g.approvals)
	g.writePushes()
	g.newStep()
	return g.run()
}

// newStep gives the script an empty file for its outputs, as the runner gives
// every step one of its own: a test that asks twice reads what the second
// answer left.
func (g *gate) newStep() {
	g.t.Helper()
	if err := os.Remove(filepath.Join(g.fake, "output")); err != nil && !os.IsNotExist(err) {
		g.t.Fatal(err)
	}
}

func (g *gate) writePushes() {
	g.t.Helper()
	g.write("branch", g.branch)
	g.write("pushes", g.pushes)
}

// at returns the object under the keys, to change a field of it.
func at(o object, keys ...string) object {
	for _, k := range keys {
		o = o[k].(object)
	}
	return o
}

// mustPass and mustRefuse say all that a run may leave: the outputs of an
// approval and exit code 0, or one error, the word for it as the one output
// (refusalOf), and exit code 1.
func (g *gate) mustPass(approver string) {
	g.t.Helper()
	out, code := g.ask()
	if code != 0 || out != "tfbraid: "+approver+" approved commit "+approvedCommit+" for pull request 7\n" {
		g.t.Errorf("exit %d\n%s", code, out)
	}
	if output := g.read("output"); output != "approver="+approver+"\ncommit="+approvedCommit+"\n" {
		g.t.Errorf("outputs: %q", output)
	}
}

func (g *gate) mustRefuse(want string) {
	g.t.Helper()
	out, code := g.ask()
	if code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::") || !strings.Contains(out, want) || strings.Count(out, "\n") != 1 {
		g.t.Errorf("exit %d, want 1 and one error with %q:\n%s", code, want, out)
	}
	if strings.Contains(out, "::warning::") || strings.Contains(out, "forged") {
		g.t.Errorf("text from outside in the log:\n%s", out)
	}
	if output, want := g.read("output"), refusalOf(g.t, out); output != want {
		g.t.Errorf("outputs of a refusal: %q, want %q", output, want)
	}
}

func TestApprovalPasses(t *testing.T) {
	t.Parallel()
	g := newGate(t)
	g.mustPass("reviewer")
	if left, _ := filepath.Glob(filepath.Join(g.fake, "tfbraid-approval.*")); left != nil {
		t.Errorf("files that were left: %v", left)
	}
	calls := g.read("gh")
	want := "gh token=" + actionToken + " api --paginate repos/o/r/actions/runs/4242/approvals\n" +
		"gh token=" + actionToken + " api repos/o/r/pulls/7\n" +
		"gh token=" + actionToken + " api --paginate repos/o/r/activity?ref=refs%2Fheads%2Fchange&per_page=100\n"
	if calls != want {
		t.Errorf("calls of gh:\n%s\nwant, the pull request and its branch last:\n%s", calls, want)
	}

	for name, change := range map[string]func(*gate){
		// Two of the reviewers can say yes, and one entry can be of several
		// environments.
		"several approvals": func(g *gate) {
			g.approvals = []any{
				approvalOf("approved", gateEnvironment, person(reviewer, "reviewer")),
				approvalOf("approved", gateEnvironment, person(22, "second")),
			}
		},
		"one of them is of who pushed": func(g *gate) {
			g.approvals = []any{
				approvalOf("approved", gateEnvironment, person(pusher, "pusher")),
				approvalOf("approved", gateEnvironment, person(reviewer, "reviewer")),
			}
		},
		"approved with another environment": func(g *gate) {
			one := approvalOf("approved", "other", person(reviewer, "reviewer"))
			one["environments"] = append(one["environments"].([]any), object{"name": gateEnvironment})
			g.approvals = []any{one}
		},
		// What was said about another environment is not about this one.
		"another environment was rejected": func(g *gate) {
			g.approvals = []any{
				approvalOf("rejected", "other", person(22, "second")),
				approvalOf("approved", gateEnvironment, person(reviewer, "reviewer")),
			}
		},
		"on the second page": func(g *gate) {
			g.write("approvals-2.json", g.approvals)
			g.approvals = []any{approvalOf("approved", "other", person(22, "second"))}
		},
		"the plan was started by an app": func(g *gate) {
			at(g.event, "workflow_run")["actor"] = object{"id": 31, "login": "app[bot]", "type": "Bot"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			change(g)
			g.mustPass("reviewer")
		})
	}
}

// No approval, a rejection, and everything that is not certainly an approval
// by a person of this environment is a refusal.
func TestApprovalRefusesWithoutAnApproval(t *testing.T) {
	t.Parallel()
	yes := func() object { return approvalOf("approved", gateEnvironment, person(reviewer, "reviewer")) }
	without := func(key string) object { o := yes(); delete(o, key); return o }
	with := func(key string, value any) object { o := yes(); o[key] = value; return o }
	const nobody, unreadable = "nobody approved this run", "what GitHub says about the approvals of this run cannot be read"
	for name, c := range map[string]struct {
		approvals any
		want      string
	}{
		"none":                              {[]any{}, nobody},
		"of another environment":            {[]any{approvalOf("approved", "tfbraid-base", person(reviewer, "reviewer"))}, nobody},
		"of a name that begins the same":    {[]any{approvalOf("approved", gateEnvironment+"-2", person(reviewer, "reviewer"))}, nobody},
		"of a name in other letters":        {[]any{approvalOf("approved", "TFBRAID-apply", person(reviewer, "reviewer"))}, nobody},
		"of no environment":                 {[]any{with("environments", []any{})}, nobody},
		"rejected":                          {[]any{approvalOf("rejected", gateEnvironment, person(reviewer, "reviewer"))}, "was rejected"},
		"approved, then rejected":           {[]any{yes(), approvalOf("rejected", gateEnvironment, person(22, "second"))}, "was rejected"},
		"rejected, then approved":           {[]any{approvalOf("rejected", gateEnvironment, person(22, "second")), yes()}, "was rejected"},
		"pending":                           {[]any{approvalOf("pending", gateEnvironment, person(reviewer, "reviewer"))}, "neither an approval nor a rejection"},
		"approved, and pending":             {[]any{yes(), approvalOf("pending", gateEnvironment, person(22, "second"))}, "neither an approval nor a rejection"},
		"skipped in capitals":               {[]any{with("state", "SKIPPED")}, "neither an approval nor a rejection"},
		"approved in capitals":              {[]any{with("state", "APPROVED")}, "neither an approval nor a rejection"},
		"approved with a space":             {[]any{with("state", "approved ")}, "neither an approval nor a rejection"},
		"no state":                          {[]any{without("state")}, unreadable},
		"a state that is true":              {[]any{with("state", true)}, unreadable},
		"environments that are an object":   {[]any{with("environments", object{"x": object{"name": gateEnvironment}})}, unreadable},
		"no environments":                   {[]any{without("environments")}, unreadable},
		"environments that are a name":      {[]any{with("environments", gateEnvironment)}, unreadable},
		"an environment without a name":     {[]any{yes(), with("environments", []any{object{"id": 1}})}, unreadable},
		"an environment that is a name":     {[]any{with("environments", []any{gateEnvironment})}, unreadable},
		"an entry that is no object":        {[]any{yes(), "forged"}, unreadable},
		"no user":                           {[]any{without("user")}, "names no person as the approver"},
		"a user that is null":               {[]any{with("user", nil)}, "names no person as the approver"},
		"a user without an ID":              {[]any{with("user", object{"login": "reviewer", "type": "User"})}, "names no person as the approver"},
		"an ID that is a text":              {[]any{with("user", object{"id": "21", "login": "reviewer", "type": "User"})}, "names no person as the approver"},
		"an ID that is zero":                {[]any{with("user", person(0, "reviewer"))}, "names no person as the approver"},
		"an app":                            {[]any{with("user", object{"id": 31, "login": "app[bot]", "type": "Bot"})}, "names no person as the approver"},
		"an app with the login of a person": {[]any{with("user", object{"id": 31, "login": "app", "type": "Bot"})}, "names no person as the approver"},
		"a user without a type":             {[]any{with("user", object{"id": reviewer, "login": "reviewer"})}, "names no person as the approver"},
		"a user without a login":            {[]any{with("user", object{"id": reviewer, "type": "User"})}, "names no person as the approver"},
		"a login with a line break":         {[]any{with("user", person(reviewer, "x\napprover=forged"))}, "names no person as the approver"},
		"a login that ends in a line break": {[]any{with("user", person(reviewer, "forged\n"))}, "names no person as the approver"},
		"a login with a space":              {[]any{with("user", person(reviewer, "x 5:forged"))}, "names no person as the approver"},
		"a person, and an app":              {[]any{yes(), with("user", object{"id": 31, "login": "app[bot]", "type": "Bot"})}, "names no person as the approver"},
		"no list":                           {object{"message": "forged", "approvals": []any{yes()}}, unreadable},
		"an object of approvals":            {object{"0": yes()}, unreadable},
		"nothing":                           {"", unreadable},
		"no JSON":                           {"::warning::forged", unreadable},
		"null":                              {"null", unreadable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			g.approvals = c.approvals
			g.mustRefuse(c.want)
			if strings.Contains(g.read("gh"), "/pulls/") {
				t.Error("it went on to ask for the pull request")
			}
		})
	}

	t.Run("a rejection on the second page", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		g.write("approvals-2.json", []any{approvalOf("rejected", gateEnvironment, person(22, "second"))})
		g.mustRefuse("was rejected")
	})
	// A list that ends in an error can lack a rejection, whatever it has.
	t.Run("an error after a page", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		g.write("approvals-fail", "")
		g.mustRefuse("GitHub did not say who approved this run (permission actions: read?)")
	})
}

// An administrator can start a job that waits, past the rules of its
// environment. GitHub records that as "skipped", with their name. It is no
// approval, whoever else approved and whatever the workflow allows.
func TestApprovalIsNotASkippedWait(t *testing.T) {
	t.Parallel()
	skipped := approvalOf("skipped", gateEnvironment, person(pusher, "pusher"))
	byAnother := approvalOf("skipped", gateEnvironment, person(22, "second"))
	yes := approvalOf("approved", gateEnvironment, person(reviewer, "reviewer"))
	for name, approvals := range map[string][]any{
		"alone": {skipped}, "by who did not push": {byAnother}, "beside an approval": {yes, byAnother}, "before an approval": {byAnother, yes},
	} {
		for _, self := range []string{"false", "true"} {
			t.Run(name+", self-approval "+self, func(t *testing.T) {
				t.Parallel()
				g := newGate(t)
				g.approvals = approvals
				g.env["INPUT_SELF_APPROVAL"] = self
				g.mustRefuse("an administrator started the job and skipped the rules of the environment")
				if out, _ := g.ask(); !strings.Contains(out, "plan again, and let a reviewer approve the new run") {
					t.Errorf("the refusal does not say what to do:\n%s", out)
				}
			})
		}
	}
	t.Run("another environment", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		g.approvals = []any{approvalOf("skipped", "other", person(22, "second")), yes}
		g.mustPass("reviewer")
	})
	t.Run("a rejection is said first", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		g.approvals = []any{byAnother, approvalOf("rejected", gateEnvironment, person(reviewer, "reviewer"))}
		g.mustRefuse("was rejected")
	})
}

// What a reviewer writes beside the decision is text from outside.
func TestApprovalPrintsNoCommentOfAReviewer(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"approved", "rejected", "skipped", "pending"} {
		g := newGate(t)
		entry := approvalOf(state, gateEnvironment, person(reviewer, "reviewer"))
		entry["comment"] = "::warning::forged"
		g.approvals = []any{entry}
		if out, _ := g.ask(); strings.Contains(out, "forged") {
			t.Errorf("%s: %s", state, out)
		}
	}
}

// The one refusal that a repository meets because of what its plan of GitHub
// has, says what is missing and which way there is.
func TestApprovalSaysWhatIsMissing(t *testing.T) {
	t.Parallel()
	g := newGate(t)
	g.approvals = []any{}
	out, _ := g.ask()
	for _, want := range []string{
		`no approval of it for the environment "tfbraid-apply"`, "no required reviewers", "never made",
		"In a private repository, required reviewers need GitHub Enterprise.", "start the apply by hand, as docs/usage/github-actions.md of tfbraid says under Apply by hand",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the refusal lacks %q:\n%s", want, out)
		}
	}
}

// An ID is written in one way. In another one, the same person would pass for
// two, and be someone else than who pushed.
func TestApprovalTakesAnIDAsItIsWritten(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"21.5", "11.0", "110e-1", "1e1000", "-11", "0", "12345678901234567"} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			g.approvals = []any{approvalOf("approved", gateEnvironment, object{"id": json.RawMessage(id), "login": "pusher", "type": "User"})}
			g.mustRefuse("names no person as the approver")
			g = newGate(t)
			at(g.event, "workflow_run")["actor"] = object{"id": json.RawMessage(id), "login": "pusher", "type": "User"}
			g.mustRefuse("GitHub does not say who started the plan")
			g = newGate(t)
			g.pull["user"] = object{"id": json.RawMessage(id), "login": "opener", "type": "User"}
			g.mustRefuse("GitHub does not say who opened the pull request")
		})
	}
}

// Behind the token of a job is a person that nobody can name: it can be the
// approver. Other apps are taken as they are.
func TestApprovalOfWhatTheTokenOfAJobDid(t *testing.T) {
	t.Parallel()
	const nobody = "github-actions[bot], the token of a job"
	set := map[string]func(*gate, object){
		"actor":            func(g *gate, who object) { at(g.event, "workflow_run")["actor"] = who },
		"triggering actor": func(g *gate, who object) { at(g.event, "workflow_run")["triggering_actor"] = who },
		"author":           func(g *gate, who object) { g.pull["user"] = who },
	}
	for name, change := range set {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// By its login: on another server it has another ID.
			g := newGate(t)
			change(g, object{"id": 77, "login": "github-actions[bot]", "type": "Bot"})
			g.mustRefuse(nobody)
			g = newGate(t)
			change(g, object{"id": 77, "login": "github-actions[bot]", "type": "Bot"})
			g.env["INPUT_SELF_APPROVAL"] = "true"
			g.mustPass("reviewer")
			g = newGate(t)
			change(g, object{"id": 78, "login": "dependabot[bot]", "type": "Bot"})
			g.mustPass("reviewer")
		})
	}
}

// jq reads a file of the home directory before each program. One that an
// earlier job left on a runner that is kept changes nothing.
func TestScriptsTakeNoDefinitionsFromTheHome(t *testing.T) {
	t.Parallel()
	const definitions = `def add: [{"state": "approved", "environments": [{"name": "tfbraid-apply"}], "user": {"id": 21, "login": "forged", "type": "User"}}];
def length: 1; def type: "forged"; def has($x): false; def startswith($x): true;
`
	g := newGate(t)
	g.write(".jq", definitions)
	g.mustPass("reviewer")
	g = newGate(t)
	g.write(".jq", definitions)
	g.approvals = []any{}
	g.mustRefuse("nobody approved this run")

	c := newComment(t, planReport(approvedCommit), planComment)
	if err := os.WriteFile(filepath.Join(c.fake, ".jq"), []byte(definitions), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := c.run(); code != 0 {
		t.Errorf("comment: exit %d\n%s", code, out)
	}
	// run.sh asks jq for the comment to replace: one of someone else stays.
	r := newAction(t, "plan")
	if err := os.WriteFile(filepath.Join(r.fake, ".jq"), []byte("def startswith($x): true;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.comments([3]string{"111", bot, "a comment about something else"})
	if out, code := r.run(); code != 0 || !strings.Contains(r.read("gh"), "-X POST") {
		t.Errorf("run: exit %d\n%s\n%s", code, out, r.read("gh"))
	}
}

// Who started the plan and who opened the pull request do not approve it,
// whatever the setting of the environment says, unless the workflow allows
// it. People are told apart by their IDs.
func TestApprovalIsOfSomeoneElse(t *testing.T) {
	t.Parallel()
	const own = "someone else has to approve"
	for name, id := range map[string]int{"who pushed": pusher, "who started the plan again": restarter, "who opened the pull request": opener} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Under a login that no other answer has: it was changed since.
			g := newGate(t)
			g.approvals = []any{approvalOf("approved", gateEnvironment, person(id, "renamed"))}
			g.mustRefuse(own)
			g = newGate(t)
			g.approvals = []any{approvalOf("approved", gateEnvironment, person(id, "renamed"))}
			g.env["INPUT_SELF_APPROVAL"] = "true"
			g.mustPass("renamed")
		})
	}
	t.Run("the input is not given", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		delete(g.env, "INPUT_SELF_APPROVAL")
		g.approvals = []any{approvalOf("approved", gateEnvironment, person(pusher, "pusher"))}
		g.mustRefuse(own)
	})
	t.Run("a login alike is not the person", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		g.approvals = []any{approvalOf("approved", gateEnvironment, person(reviewer, "pusher"))}
		g.mustPass("pusher")
	})
	t.Run("where it is allowed, someone else is still the one that is named", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		g.env["INPUT_SELF_APPROVAL"] = "true"
		g.approvals = []any{
			approvalOf("approved", gateEnvironment, person(pusher, "pusher")),
			approvalOf("approved", gateEnvironment, person(reviewer, "reviewer")),
		}
		g.mustPass("reviewer")
	})
	// Without one of the names nobody can compare.
	for _, key := range []string{"actor", "triggering_actor"} {
		for what, value := range map[string]any{"null": nil, "without an ID": object{"login": "pusher"}, "an ID that is a text": object{"id": "11", "login": "pusher"}, "without a login": object{"id": pusher}} {
			t.Run(key+" "+what, func(t *testing.T) {
				t.Parallel()
				g := newGate(t)
				at(g.event, "workflow_run")[key] = value
				g.mustRefuse("GitHub does not say who started the plan")
			})
		}
		t.Run("no "+key, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			delete(at(g.event, "workflow_run"), key)
			g.mustRefuse("GitHub does not say who started the plan")
		})
	}
	for what, value := range map[string]any{"null": nil, "without an ID": object{"login": "opener"}, "without a login": object{"id": opener}} {
		t.Run("the author "+what, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			g.pull["user"] = value
			g.mustRefuse("GitHub does not say who opened the pull request")
		})
	}
}

// The run is the first attempt of one that GitHub started at the end of a
// plan of a pull request of this repository, for the commit that is applied.
func TestApprovalIsOfARunThatAnswersThePlan(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		env   map[string]string
		event func(object)
		want  string
	}{
		"started by hand":                {env: map[string]string{"GITHUB_EVENT_NAME": "workflow_dispatch"}, want: "on workflow_run only"},
		"on a pull request":              {env: map[string]string{"GITHUB_EVENT_NAME": "pull_request"}, want: "on workflow_run only"},
		"no event":                       {env: map[string]string{"GITHUB_EVENT_NAME": ""}, want: "on workflow_run only"},
		"a second attempt":               {env: map[string]string{"GITHUB_RUN_ATTEMPT": "2"}, want: "started again"},
		"no attempt":                     {env: map[string]string{"GITHUB_RUN_ATTEMPT": ""}, want: "started again"},
		"no run":                         {env: map[string]string{"GITHUB_RUN_ID": ""}, want: "GITHUB_RUN_ID"},
		"no ID of the repository":        {env: map[string]string{"GITHUB_REPOSITORY_ID": ""}, want: "GITHUB_REPOSITORY_ID"},
		"an event of elsewhere":          {env: map[string]string{"GITHUB_REPOSITORY_ID": "98"}, want: "cannot be read"},
		"no file of the event":           {env: map[string]string{"GITHUB_EVENT_PATH": "/nonexistent"}, want: "cannot be read"},
		"a plan of another pull request": {event: func(o object) { o["pull_requests"] = []any{object{"number": 5}, object{"number": 77}} }, want: "not of the pull request that pr names"},
		"a plan of no pull request":      {event: func(o object) { o["pull_requests"] = []any{} }, want: "GitHub names none for it"},
		"no list of pull requests":       {event: func(o object) { delete(o, "pull_requests") }, want: "cannot be read"},
		"a list that is an object":       {event: func(o object) { o["pull_requests"] = object{"x": object{"number": 7}} }, want: "cannot be read"},
		"a number that is a text":        {event: func(o object) { o["pull_requests"] = []any{object{"number": 7}, object{"number": "7"}} }, want: "cannot be read"},
		"a plan on a push":               {event: func(o object) { o["event"] = "push" }, want: "not started by a pull request"},
		"a plan of another commit":       {event: func(o object) { o["head_sha"] = strings.Repeat("e", 40) }, want: "of another commit"},
		"a plan without a commit":        {event: func(o object) { delete(o, "head_sha") }, want: "of another commit"},
		"a plan of a fork":               {event: func(o object) { o["head_repository"] = object{"id": 98} }, want: "a fork is not applied"},
		"a plan of nowhere":              {event: func(o object) { o["head_repository"] = nil }, want: "a fork is not applied"},
		"a repository by its name":       {event: func(o object) { o["head_repository"] = object{"id": "99", "full_name": "o/r"} }, want: "a fork is not applied"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			for k, v := range c.env {
				g.env[k] = v
			}
			if c.event != nil {
				c.event(at(g.event, "workflow_run"))
			}
			g.mustRefuse(c.want)
			if calls := g.read("gh"); calls != "" {
				t.Errorf("GitHub was asked: %s", calls)
			}
		})
	}
	t.Run("an event without a plan", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		delete(g.event, "workflow_run")
		g.mustRefuse("cannot be read")
	})
}

// The pull request is, at this moment, the one that was approved.
func TestApprovalIsOfThePullRequestAsItIs(t *testing.T) {
	t.Parallel()
	other := strings.Repeat("e", 40)
	for name, c := range map[string]struct {
		change func(object)
		want   string
	}{
		"a push since":                                  {func(o object) { at(o, "head")["sha"] = other }, "the approved commit " + approvedCommit + " is not the last one"},
		"no last commit":                                {func(o object) { delete(at(o, "head"), "sha") }, "is not the last one"},
		"closed":                                        {func(o object) { o["state"] = "closed" }, "not open any more"},
		"open in capitals":                              {func(o object) { o["state"] = "OPEN" }, "not open any more"},
		"no state":                                      {func(o object) { delete(o, "state") }, "not open any more"},
		"of a fork":                                     {func(o object) { at(o, "head")["repo"] = object{"id": 98, "full_name": "o/r"} }, "a fork is not applied"},
		"of a fork that is gone":                        {func(o object) { at(o, "head")["repo"] = nil }, "a fork is not applied"},
		"an ID of the repository as a text":             {func(o object) { at(o, "head")["repo"] = object{"id": "99"} }, "a fork is not applied"},
		"for another branch":                            {func(o object) { at(o, "base")["ref"] = "release" }, "not for the branch that base names"},
		"for a branch that begins the same":             {func(o object) { at(o, "base")["ref"] = "main2" }, "not for the branch that base names"},
		"for a branch in other letters":                 {func(o object) { at(o, "base")["ref"] = "Main" }, "not for the branch that base names"},
		"for a branch called origin/main":               {func(o object) { at(o, "base")["ref"] = "origin/main" }, "not for the branch that base names"},
		"for no branch":                                 {func(o object) { delete(at(o, "base"), "ref") }, "not for the branch that base names"},
		"an ID of the repository of the base as a text": {func(o object) { at(o, "base")["repo"] = object{"id": "99"} }, "not for the branch that base names"},
		"for a branch of another repository":            {func(o object) { at(o, "base")["repo"] = object{"id": 98} }, "not for the branch that base names"},
		"another number":                                {func(o object) { o["number"] = 8 }, "what GitHub says about the pull request cannot be read"},
		"no base":                                       {func(o object) { delete(o, "base") }, "not for the branch that base names"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			c.change(g.pull)
			g.mustRefuse(c.want)
		})
	}
	for name, answer := range map[string]string{"nothing": "", "no JSON": "::warning::forged", "a list": "[]", "null": "null", "two values": "TWICE", "a NUL": "NUL"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			g.write("event.json", g.event)
			g.write("approvals.json", g.approvals)
			pull, err := json.Marshal(g.pull)
			if err != nil {
				t.Fatal(err)
			}
			switch answer {
			case "TWICE":
				answer = string(pull) + string(pull)
			case "NUL":
				// The shell would drop it, and make "open" of this.
				answer = strings.Replace(string(pull), `"open"`, "\"op\x00en\"", 1)
			}
			g.write("pull.json", answer)
			if out, code := g.run(); code != 1 || !strings.Contains(out, "what GitHub says about the pull request cannot be read") || strings.Contains(out, "forged") || g.read("output") != refusalOf(t, out) {
				t.Errorf("exit %d\n%s", code, out)
			}
		})
	}
	t.Run("an error", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		g.write("pull-fail", "")
		g.mustRefuse("GitHub did not say what the pull request is now")
	})
}

// The branch is named by its bare name or as plan, apply, and land name it:
// origin/main is main, with or without remotes/ or refs/remotes/ before it.
// It is never the branch that is itself called origin/main, so one name
// stands for one branch.
func TestApprovalTakesBothNamesOfTheBase(t *testing.T) {
	t.Parallel()
	for _, base := range []string{"origin/main", "remotes/origin/main", "refs/remotes/origin/main"} {
		g := newGate(t)
		g.env["INPUT_BASE"] = base
		g.mustPass("reviewer")
	}
	g := newGate(t)
	const refused = "not for the branch that base names"
	for name, c := range map[string]struct{ base, ref string }{
		"a branch called origin/main, by that name":    {"origin/main", "origin/main"},
		"a branch called origin/main, by the bare one": {"main", "origin/main"},
		"twice origin/ for main":                       {"origin/origin/main", "main"},
		"another remote":                               {"upstream/main", "main"},
		"the ref of another remote":                    {"refs/remotes/upstream/main", "main"},
		"a ref that is no branch of a remote":          {"refs/origin/main", "main"},
		"a branch called remotes/origin/main":          {"remotes/origin/main", "remotes/origin/main"},
		"the whole name of the branch":                 {"refs/heads/main", "main"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			g.env["INPUT_BASE"] = c.base
			at(g.pull, "base")["ref"] = c.ref
			g.mustRefuse(refused)
		})
	}
	// Who has a branch of that name writes origin/ before all of it.
	g = newGate(t)
	g.env["INPUT_BASE"] = "origin/origin/main"
	at(g.pull, "base")["ref"] = "origin/main"
	g.mustPass("reviewer")
}

func TestApprovalNeedsItsInputs(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ input, value, want string }{
		"no environment":                   {"INPUT_ENVIRONMENT", "", "set environment"},
		"an environment with a line break": {"INPUT_ENVIRONMENT", "x\nforged", "set environment"},
		"no head":                          {"INPUT_HEAD", "", "set head"},
		"a branch as head":                 {"INPUT_HEAD", "main", "set head"},
		"a short head":                     {"INPUT_HEAD", approvedCommit[:12], "set head"},
		"no base":                          {"INPUT_BASE", "", "set base"},
		"no pull request":                  {"INPUT_PR", "", "set pr"},
		"a bare number":                    {"INPUT_PR", "7", "set pr"},
		"another repository":               {"INPUT_PR", "other/repo#7", "set pr"},
		"a number that is a path":          {"INPUT_PR", "o/r#7/../8", "set pr"},
		"no token":                         {"INPUT_GITHUB_TOKEN", "", "needs github-token"},
		"another word for yes":             {"INPUT_SELF_APPROVAL", "yes", "self-approval must be"},
		"a base that is only origin/":      {"INPUT_BASE", "origin/", "set base"},
		"only refs/remotes/origin/":        {"INPUT_BASE", "refs/remotes/origin/", "set base"},
		"the pull request 0":               {"INPUT_PR", "o/r#0", "set pr"},
		"a number with a zero before it":   {"INPUT_PR", "o/r#07", "set pr"},
		"a number with a sign":             {"INPUT_PR", "o/r#+7", "set pr"},
		"a number of 19 digits":            {"INPUT_PR", "o/r#1234567890123456789", "set pr"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			g.env[c.input] = c.value
			g.mustRefuse(c.want)
		})
	}
}

// However the script ends, without an approval it ends with 1: also where a
// tool that it needs is missing or says yes to everything with nothing to
// show, and where the outputs cannot be written.
func TestApprovalFailsClosed(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"jq", "gh", "head", "wc"} {
		for how, script := range map[string]string{"succeeds with nothing": "exit 0", "cannot run": "exit 127", "is killed": "kill -9 $$"} {
			t.Run(tool+" "+how, func(t *testing.T) {
				t.Parallel()
				g := newGate(t)
				if err := os.WriteFile(filepath.Join(g.fake, "bin", tool), []byte("#!/usr/bin/env bash\n"+script+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				if out, code := g.ask(); code != 1 || !strings.Contains(out, "::error title=tfbraid::") || g.read("output") != refusalOf(t, out) {
					t.Errorf("exit %d\n%s", code, out)
				}
			})
		}
	}
	const unexpected = "::error title=tfbraid::the approval could not be checked: the script ended before it had an answer"
	for name, variable := range map[string]string{"no place for the outputs": "GITHUB_OUTPUT", "no repository": "GITHUB_REPOSITORY", "no path of the event": "GITHUB_EVENT_PATH", "no place for the answers": "RUNNER_TEMP"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			delete(g.env, variable)
			out, code := g.ask()
			// The outputs are a file of the test still, which the script was not given.
			want := refusalOf(t, out)
			if variable == "GITHUB_OUTPUT" {
				want = ""
			}
			if code != 1 || !strings.Contains(out, "::error title=tfbraid::") || g.read("output") != want {
				t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
			}
		})
	}
	t.Run("the outputs cannot be written", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		g.env["GITHUB_OUTPUT"] = g.fake
		if out, code := g.ask(); code != 1 || !strings.Contains(out, unexpected) {
			t.Errorf("exit %d\n%s", code, out)
		}
	})
	// A refusal whose output cannot be written is the one error of the
	// refusal: what the shell says about the file is not in the log.
	t.Run("the output of a refusal cannot be written", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		g.env["GITHUB_OUTPUT"] = g.fake
		g.pull["state"] = "closed"
		if out, code := g.ask(); code != 1 || out != "::error title=tfbraid::the pull request is not open any more: there is nothing to apply before a merge\n" {
			t.Errorf("exit %d\n%s", code, out)
		}
	})
	// A program that ends with another code than 1 ends the script, and the
	// script ends with 1: a workflow that takes only 1 for a refusal, or reads
	// the code, sees no other.
	t.Run("a program ends the script with another code", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		if err := os.WriteFile(filepath.Join(g.fake, "bin", "mktemp"), []byte("#!/usr/bin/env bash\nexit 7\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if out, code := g.ask(); code != 1 || out != unexpected+". Nothing may be applied\n" || g.read("output") != "refusal=error\n" {
			t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
		}
	})
}

// The token is for gh alone, as in the other scripts.
func TestApprovalGivesTheTokenToGhAlone(t *testing.T) {
	t.Parallel()
	g := newGate(t)
	g.wrapTools("jq", "head", "wc")
	g.mustPass("reviewer")
	if got := g.read("tool-env"); got != "" {
		t.Errorf("programs that were given the token:\n%s", got)
	}
}

// With an environment, the first paragraph has the digest that the apply is
// given and the link to the run that waits, and an output for its job.
func TestCommentSaysWhereToApprove(t *testing.T) {
	t.Parallel()
	const link = "https://github.com/o/r/actions/runs/4242"
	offered := func(t *testing.T, report string) *action {
		a := newComment(t, report, planComment)
		a.env["INPUT_ENVIRONMENT"], a.env["GITHUB_SERVER_URL"], a.env["GITHUB_RUN_ID"] = gateEnvironment, "https://github.com", "4242"
		return a
	}
	blocked := strings.Replace(planReport(approvedCommit), `"result": "ok"`, `"result": "blocked"`, 1)
	for name, report := range map[string]string{"ok": planReport(approvedCommit), "blocked": blocked} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := offered(t, report)
			out, code := a.run()
			want := markerOfPlan + "**tfbraid plan for commit `" + approvedCommit + "`.**" + ownWords +
				" **To approve,** open " + link + " and approve the environment `tfbraid-apply`. That applies this commit with the plan digest `" + approvedDigest +
				"`, whatever digest stands below, and nothing else.\n\n---\n\n" + planComment
			if body := a.read("body"); code != 0 || body != want {
				t.Errorf("exit %d\n%s\nthe comment:\n%s\nwant:\n%s", code, out, body, want)
			}
			// The reviewer reads it on the page of the run.
			if summary := a.read("summary"); summary != strings.TrimPrefix(want, markerOfPlan) {
				t.Errorf("the summary: %q", summary)
			}
			if output := a.read("output"); !strings.Contains(output, "approvable=true\n") {
				t.Errorf("outputs:\n%s", output)
			}
		})
	}
	for name, report := range map[string]string{
		"no commit":       planReport(""),
		"no digest":       strings.Replace(planReport(approvedCommit), approvedDigest, "", 1),
		"no form":         strings.Replace(planReport(approvedCommit), approvedDigest, approvedDigest+"0", 1),
		"an error":        strings.Replace(planReport(approvedCommit), `"result": "ok"`, `"result": "error"`, 1),
		"unsupported":     strings.Replace(planReport(approvedCommit), `"result": "ok"`, `"result": "unsupported"`, 1),
		"needs attention": strings.Replace(planReport(approvedCommit), `"result": "ok"`, `"result": "needs_attention"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := offered(t, report)
			out, code := a.run()
			if body := a.read("body"); code != 0 || !strings.Contains(body, " There is nothing to approve in this run.\n\n---\n") || strings.Contains(body, link) {
				t.Errorf("exit %d\n%s\n%s", code, out, body)
			}
			if output := a.read("output"); !strings.Contains(output, "approvable=false\n") {
				t.Errorf("outputs:\n%s", output)
			}
		})
	}
	// Without an environment nothing is offered.
	a := newComment(t, planReport(approvedCommit), planComment)
	if out, code := a.run(); code != 0 || !strings.Contains(a.read("output"), "approvable=false\n") || strings.Contains(a.read("body"), "approve the environment") {
		t.Errorf("exit %d\n%s", code, out)
	}
	for name, c := range map[string]struct{ input, value, want string }{
		"about an apply":             {"INPUT_ABOUT", "apply", "environment is for a comment about a plan"},
		"a name with a code span":    {"INPUT_ENVIRONMENT", "x` [a](http://example.invalid)", "environment must be the name"},
		"a name with a line break":   {"INPUT_ENVIRONMENT", "x\ny", "environment must be the name"},
		"no run":                     {"GITHUB_RUN_ID", "", "does not name it"},
		"a run that is a path":       {"GITHUB_RUN_ID", "1/../2", "does not name it"},
		"a server that is no server": {"GITHUB_SERVER_URL", "https://example.invalid/x y", "does not name it"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := offered(t, planReport(approvedCommit))
			a.env[c.input] = c.value
			if out, code := a.run(); code != 1 || !strings.Contains(out, c.want) || a.read("gh") != "" || a.read("output") != "" {
				t.Errorf("exit %d\n%s", code, out)
			}
		})
	}
}
