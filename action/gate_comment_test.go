//go:build !windows

package action

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The command approval in a run on issue_comment, with a stand-in for gh: a
// comment by somebody on the list of the default branch approves the commit
// and the digest that it names, and nothing else does.

const (
	// gh answers each question with the file of the test, and fails where a
	// file with -fail is there. A list has a second page only for a call that
	// asks for every page.
	fakeCommentGh = `#!/usr/bin/env bash
echo "gh token=${GH_TOKEN:-} $*" >>"$FAKE/gh"
say() {
  cat "$FAKE/$1" 2>/dev/null
  case " $* $all " in *" --paginate "*) cat "$FAKE/$1-2" 2>/dev/null ;; esac
  if [ -e "$FAKE/$1-fail" ]; then echo "::warning::of the answer" >&2; exit 1; fi
}
all="$*"
case "$*" in
  "api repos/o/r/contents/.tfbraid/approvers.json") say list ;;
  "api repos/o/r/issues/comments/5150") say comment ;;
  *"repos/o/r/actions/workflows/tfbraid-plan.yml/runs?event=pull_request&head_sha=` + approvedCommit + `&per_page=100") say runs ;;
  *"repos/o/r/actions/runs/4141/artifacts?name=tfbraid-plan&per_page=100") say artifacts ;;
  "api repos/o/r/actions/artifacts/616/zip")
    say zip
    if [ -e "$FAKE/zip-endless" ]; then head -c 67108864 /dev/zero && touch "$FAKE/zip-fetched"; fi ;;
  "api repos/o/r/pulls/7") say pull ;;
` + fakePushes + `
  *) echo "unexpected call" >&2; exit 1 ;;
esac
exit 0
`
	planEntry    = "tfbraid-plan-report.json"
	approvalLine = "tfbraid apply " + approvedCommit + " " + approvedDigest
	// What the questions are, in their order.
	asksList, asksComment, asksRuns = "/contents/", "/issues/comments/", "/runs?"
	asksArtifacts, asksZip          = "/artifacts?", "/zip"
	asksPull, asksPushes            = "/pulls/", "/activity?"
)

// commentGate is one use of command approval for a comment. As
// newCommentGate leaves it, the comment is an approval.
type commentGate struct {
	*gate
	comment         object
	list            any
	runs, artifacts object
	zip             []byte
}

func planRun(id int, actor, triggering object) object {
	return object{
		"id": id, "event": "pull_request", "status": "completed", "conclusion": "success", "head_sha": approvedCommit,
		"run_started_at": "2026-12-27T08:00:00Z", "head_repository": object{"id": 99}, "pull_requests": []any{object{"number": 5}, object{"number": 7}},
		"actor": actor, "triggering_actor": triggering,
	}
}

func planArtifact(id int) object {
	return object{"id": id, "name": "tfbraid-plan", "expired": false, "size_in_bytes": 1293, "created_at": "2026-12-27T08:01:00Z"}
}

func inPages(key string, items ...any) object {
	return object{"total_count": len(items), key: append([]any{}, items...)}
}

type zipEntry struct {
	name, content string
	mode          fs.FileMode
}

func zipOf(t *testing.T, entries ...zipEntry) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		h.SetMode(e.mode)
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(e.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func newCommentGate(t *testing.T) *commentGate {
	t.Helper()
	if _, err := exec.LookPath("unzip"); err != nil {
		t.Skip("unzip is not installed")
	}
	g := newGate(t)
	if err := os.WriteFile(filepath.Join(g.fake, "bin", "gh"), []byte(fakeCommentGh), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"INPUT_ENVIRONMENT", "INPUT_HEAD", "INPUT_PR"} {
		g.env[k] = ""
	}
	g.env["GITHUB_EVENT_NAME"], g.env["INPUT_PLAN_WORKFLOW"] = "issue_comment", "tfbraid-plan.yml"
	g.event = object{
		"action": "created", "repository": object{"id": 99}, "sender": person(reviewer, "reviewer"),
		"issue":   object{"number": 7, "pull_request": object{"url": "https://api.github.com/repos/o/r/pulls/7"}},
		"comment": object{"id": 5150, "body": approvalLine, "user": person(reviewer, "reviewer"), "performed_via_github_app": nil},
	}
	return &commentGate{
		gate: g,
		comment: object{
			"id": 5150, "body": approvalLine, "user": person(reviewer, "reviewer"), "performed_via_github_app": nil,
			"issue_url": "https://api.github.com/repos/o/r/issues/7", "created_at": "2026-12-27T09:00:00Z", "updated_at": "2026-12-27T09:00:00Z",
		},
		list:      object{"version": 1, "approvers": []any{object{"login": "second", "id": 22}, object{"login": "reviewer", "id": reviewer}}},
		runs:      inPages("workflow_runs", planRun(4141, person(pusher, "pusher"), person(restarter, "restarter"))),
		artifacts: inPages("artifacts", planArtifact(616)),
		zip:       zipOf(t, zipEntry{planEntry, planReport(approvedCommit), 0o644}, zipEntry{"tfbraid-plan-comment.md", planComment, 0o644}),
	}
}

// says changes the body of the comment, in the event and in the answer.
func (g *commentGate) says(body string) {
	at(g.event, "comment")["body"], g.comment["body"] = body, body
}

// writtenBy changes the author, everywhere but on the list.
func (g *commentGate) writtenBy(who object) {
	at(g.event, "comment")["user"], g.event["sender"], g.comment["user"] = who, who, who
}

func (g *commentGate) ask() (string, int) {
	g.t.Helper()
	g.writeAnswers()
	g.newStep()
	return g.run()
}

// writeAnswers writes what GitHub says and the event of the run, as the test
// has them now.
func (g *commentGate) writeAnswers() {
	g.t.Helper()
	list, ok := g.list.(string)
	if !ok {
		raw, err := json.Marshal(g.list)
		if err != nil {
			g.t.Fatal(err)
		}
		list = string(raw)
	}
	// GitHub breaks the text into lines.
	coded := base64.StdEncoding.EncodeToString([]byte(list))
	if len(coded) > 60 {
		coded = coded[:60] + "\n" + coded[60:] + "\n"
	}
	for name, content := range map[string]any{
		"event.json": g.event, "comment": g.comment, "runs": g.runs, "artifacts": g.artifacts, "pull": g.pull, "zip": string(g.zip),
		"list": object{"type": "file", "path": ".tfbraid/approvers.json", "encoding": "base64", "size": len(list), "content": coded},
	} {
		// What the test wrote itself is left.
		if _, err := os.Stat(filepath.Join(g.fake, name+"-own")); err != nil {
			g.write(name, content)
		}
	}
	g.writePushes()
}

// answers writes an answer as it is, in place of the one of the gate.
func (g *commentGate) answers(name string, content any) {
	g.write(name, content)
	g.write(name+"-own", "")
}

func (g *commentGate) mustPass(approver string) {
	g.t.Helper()
	out, code := g.ask()
	if code != 0 || out != "tfbraid: "+approver+" approved commit "+approvedCommit+" for pull request 7\n" {
		g.t.Errorf("exit %d\n%s", code, out)
	}
	if output := g.read("output"); output != "approver="+approver+"\ncommit="+approvedCommit+"\ndigest="+approvedDigest+"\n" {
		g.t.Errorf("outputs: %q", output)
	}
	g.mustLeaveNothing()
}

// mustRefuse also says which question was the last one.
func (g *commentGate) mustRefuse(want, last string) {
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
	calls := strings.Split(strings.TrimSuffix(g.read("gh"), "\n"), "\n")
	if at := calls[len(calls)-1]; last == "" && at != "" || !strings.Contains(at, last) {
		g.t.Errorf("the last question was %q, want one with %q", at, last)
	}
	g.mustLeaveNothing()
}

func (g *commentGate) mustLeaveNothing() {
	g.t.Helper()
	if left, _ := filepath.Glob(filepath.Join(g.fake, "tfbraid-approval.*")); left != nil {
		g.t.Errorf("files that were left: %v", left)
	}
	if left, _ := filepath.Glob(filepath.Join(g.fake, "*"+planEntry)); left != nil {
		g.t.Errorf("files that were unpacked: %v", left)
	}
}

func TestCommentApproves(t *testing.T) {
	t.Parallel()
	g := newCommentGate(t)
	g.mustPass("reviewer")
	var want string
	for _, q := range []string{
		"repos/o/r/contents/.tfbraid/approvers.json", "repos/o/r/issues/comments/5150",
		"--paginate repos/o/r/actions/workflows/tfbraid-plan.yml/runs?event=pull_request&head_sha=" + approvedCommit + "&per_page=100",
		"--paginate repos/o/r/actions/runs/4141/artifacts?name=tfbraid-plan&per_page=100", "repos/o/r/actions/artifacts/616/zip", "repos/o/r/pulls/7",
		"--paginate repos/o/r/activity?ref=refs%2Fheads%2Fchange&per_page=100",
	} {
		want += "gh token=" + actionToken + " api " + q + "\n"
	}
	if calls := g.read("gh"); calls != want {
		t.Errorf("calls of gh:\n%s\nwant the list first, and the pull request and its branch last:\n%s", calls, want)
	}

	for name, change := range map[string]func(*commentGate){
		"a line end after it": func(g *commentGate) { g.says(approvalLine + "\r\n \t\n") },
		"a login in other letters": func(g *commentGate) {
			g.list = object{"version": 1, "approvers": []any{object{"login": "Reviewer", "id": reviewer}}}
		},
		"the event has no app": func(g *commentGate) { delete(at(g.event, "comment"), "performed_via_github_app") },
		"a plan that found a block": func(g *commentGate) {
			g.zip = zipOf(g.t, zipEntry{planEntry, strings.Replace(planReport(approvedCommit), `"ok"`, `"blocked"`, 1), 0o644})
		},
		// A fork can have the same commit. What runs there is no plan of this
		// repository, and does not keep anybody from approving one.
		"a run of a fork": func(g *commentGate) {
			fork := planRun(9999, person(reviewer, "reviewer"), person(reviewer, "reviewer"))
			fork["head_repository"], fork["status"] = object{"id": 98}, "in_progress"
			gone := planRun(9998, nil, nil)
			gone["head_repository"] = nil
			g.runs = inPages("workflow_runs", fork, gone, planRun(4141, person(pusher, "pusher"), person(pusher, "pusher")))
		},
		"the plan was started by an app": func(g *commentGate) {
			g.runs = inPages("workflow_runs", planRun(4141, object{"id": 31, "login": "app[bot]", "type": "Bot"}, person(pusher, "pusher")))
		},
		// The plan is the one that started last, not the first of the list nor
		// the one with the highest ID, and it is of this pull request.
		"several runs": func(g *commentGate) {
			late := planRun(4141, person(pusher, "pusher"), person(pusher, "pusher"))
			late["run_started_at"] = "2026-12-27T08:30:00Z"
			other := planRun(4150, person(pusher, "pusher"), person(pusher, "pusher"))
			other["run_started_at"], other["pull_requests"] = "2026-12-27T08:40:00Z", []any{object{"number": 8}}
			g.runs = inPages("workflow_runs", planRun(4145, person(pusher, "pusher"), person(pusher, "pusher")), late, other)
			// In the second in which the run started, and not older.
			g.artifacts["artifacts"].([]any)[0].(object)["created_at"] = "2026-12-27T08:30:00Z"
		},
		"several artifacts": func(g *commentGate) {
			late, gone := planArtifact(616), planArtifact(618)
			late["created_at"], gone["created_at"], gone["expired"] = "2026-12-27T08:02:00Z", "2026-12-27T08:03:00Z", true
			g.artifacts = inPages("artifacts", planArtifact(617), late, gone)
		},
		"runs on two pages": func(g *commentGate) {
			one := inPages("workflow_runs", planRun(4140, person(pusher, "pusher"), person(pusher, "pusher")))
			two := inPages("workflow_runs", planRun(4141, person(pusher, "pusher"), person(pusher, "pusher")))
			one["total_count"], two["total_count"] = 2, 2
			g.runs = one
			g.write("runs-2", two)
		},
		"the results of the first job": func(g *commentGate) {
			g.env["INPUT_HEAD"], g.env["INPUT_DIGEST"], g.env["INPUT_ACTOR"] = approvedCommit, approvedDigest, "human:reviewer"
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			change(g)
			g.mustPass("reviewer")
		})
	}
}

// A comment is an approval only if it is exactly the line. Everything else is
// refused before GitHub is asked anything, and none of it is printed or run.
func TestCommentHasToBeTheLine(t *testing.T) {
	t.Parallel()
	mark := filepath.Join(t.TempDir(), "ran")
	// Looked for when every subtest is over: they run after this function
	// has returned.
	t.Cleanup(func() {
		if _, err := os.Stat(mark); err == nil {
			t.Error("the text of a comment was run")
		}
	})
	const notOne = "the comment is not an approval"
	for name, body := range map[string]string{
		"empty":                        "",
		"a word before it":             "please " + approvalLine,
		"a space before it":            " " + approvalLine,
		"a line before it":             "forged\n" + approvalLine,
		"a word after it":              approvalLine + " forged",
		"a line after it":              approvalLine + "\nforged",
		"the line twice":               approvalLine + "\n" + approvalLine,
		"in a block":                   "```\n" + approvalLine + "\n```",
		"in a quote":                   "> " + approvalLine,
		"other letters":                "Tfbraid apply " + approvedCommit + " " + approvedDigest,
		"two spaces":                   "tfbraid apply  " + approvedCommit + " " + approvedDigest,
		"another command":              "tfbraid plan " + approvedCommit + " " + approvedDigest,
		"a short commit":               "tfbraid apply " + approvedCommit[:12] + " " + approvedDigest,
		"50 digits":                    "tfbraid apply " + approvedCommit + "0123456789 " + approvedDigest,
		"a commit in capitals":         "tfbraid apply " + strings.ToUpper(approvedCommit) + " " + approvedDigest,
		"a branch":                     "tfbraid apply main " + approvedDigest,
		"no digest":                    "tfbraid apply " + approvedCommit,
		"a digest without its kind":    "tfbraid apply " + approvedCommit + " " + approvedDigest[7:],
		"a short digest":               approvalLine[:len(approvalLine)-1],
		"a long digest":                approvalLine + "0",
		"a NUL after it":               approvalLine + "\x00",
		"a separator of Unicode after": approvalLine + "\u2028",
		"a direction of text":          approvalLine + "\u202eforged",
		"a command of the shell":       approvalLine + "$(touch " + mark + ")`touch " + mark + "`; touch " + mark,
		"quotes":                       approvalLine + `'"; touch ` + mark + ` #`,
		"a command of the runner":      approvalLine + "\n::warning::forged\n::set-output name=commit::forged",
		"an escape of a terminal":      approvalLine + "\x1b[2Jforged",
		"much":                         "tfbraid apply " + strings.Repeat("0123456789abcdef", 4000),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			g.says(body)
			g.mustRefuse(notOne, "")
		})
	}
}

func TestCommentHasToBeNewAndOfAPerson(t *testing.T) {
	t.Parallel()
	bot := object{"id": reviewer, "login": "reviewer", "type": "Bot"}
	const nobody, unreadable = "names no person as the author", "the event of this run cannot be read"
	for name, c := range map[string]struct {
		change func(*commentGate)
		want   string
	}{
		"edited":      {func(g *commentGate) { g.event["action"] = "edited" }, "only a new comment is an approval"},
		"deleted":     {func(g *commentGate) { g.event["action"] = "deleted" }, "only a new comment is an approval"},
		"no action":   {func(g *commentGate) { delete(g.event, "action") }, "only a new comment is an approval"},
		"on an issue": {func(g *commentGate) { delete(at(g.event, "issue"), "pull_request") }, "the comment is on an issue"},
		"of a bot":    {func(g *commentGate) { g.writtenBy(bot) }, nobody},
		"of the token of a job": {func(g *commentGate) {
			g.writtenBy(object{"id": 41898282, "login": "github-actions[bot]", "type": "Bot"})
		}, nobody},
		"of a user without a type":  {func(g *commentGate) { g.writtenBy(object{"id": reviewer, "login": "reviewer"}) }, nobody},
		"of nobody":                 {func(g *commentGate) { at(g.event, "comment")["user"] = nil }, nobody},
		"an ID that is a text":      {func(g *commentGate) { g.writtenBy(object{"id": "21", "login": "reviewer", "type": "User"}) }, nobody},
		"a login with a line break": {func(g *commentGate) { g.writtenBy(person(reviewer, "x\napprover=forged")) }, nobody},
		"sent by somebody else":     {func(g *commentGate) { g.event["sender"] = person(22, "second") }, nobody},
		"sent by nobody":            {func(g *commentGate) { delete(g.event, "sender") }, nobody},
		"by an app for a person": {func(g *commentGate) {
			at(g.event, "comment")["performed_via_github_app"] = object{"id": 5, "slug": "forged"}
		}, "written by an app"},
		"of another repository":      {func(g *commentGate) { g.event["repository"] = object{"id": 98} }, unreadable},
		"no comment":                 {func(g *commentGate) { delete(g.event, "comment") }, unreadable},
		"no issue":                   {func(g *commentGate) { delete(g.event, "issue") }, unreadable},
		"a comment that has no ID":   {func(g *commentGate) { at(g.event, "comment")["id"] = "5150/../1" }, unreadable},
		"a number that is a text":    {func(g *commentGate) { at(g.event, "issue")["number"] = "7" }, unreadable},
		"a body that is no text":     {func(g *commentGate) { at(g.event, "comment")["body"] = []any{approvalLine} }, unreadable},
		"a second attempt":           {func(g *commentGate) { g.env["GITHUB_RUN_ATTEMPT"] = "2" }, "started again, and an approval counts for one attempt: write a new comment"},
		"a review of a pull request": {func(g *commentGate) { g.env["GITHUB_EVENT_NAME"] = "pull_request_review" }, "on workflow_run only, or on issue_comment"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			c.change(g)
			g.mustRefuse(c.want, "")
		})
	}
}

// The list is that of the default branch, whole and of one form, and has the
// author by ID and by login.
func TestCommentIsOfSomebodyOnTheList(t *testing.T) {
	t.Parallel()
	one := object{"login": "reviewer", "id": reviewer}
	of := func(entries ...any) object { return object{"version": 1, "approvers": append([]any{}, entries...)} }
	const stranger, renamed, unreadable = "is not on the list of approvers", "under another login", "the list of approvers, .tfbraid/approvers.json on the default branch, cannot be read"
	const twice = "has a key twice in one object"
	for name, c := range map[string]struct {
		list any
		want string
	}{
		"somebody else":              {of(object{"login": "second", "id": 22}), stranger},
		"the login with another ID":  {of(object{"login": "reviewer", "id": 22}), stranger},
		"an ID that begins the same": {of(object{"login": "reviewer", "id": 210}), stranger},
		"the ID with another login":  {of(object{"login": "second", "id": reviewer}), renamed},
		"an empty list":              {of(), "is empty"},
		"an entry that is a login":   {of(one, "reviewer"), unreadable},
		"an entry without an ID":     {of(one, object{"login": "second"}), unreadable},
		"an entry without a login":   {of(one, object{"id": 22}), unreadable},
		"an ID that is a text":       {of(object{"login": "reviewer", "id": "21"}), unreadable},
		"an ID with a fraction":      {`{"version": 1, "approvers": [{"login": "reviewer", "id": 21.5}]}`, unreadable},
		"a field that is not known":  {of(object{"login": "reviewer", "id": reviewer, "until": "2020"}), unreadable},
		"a login with a space":       {of(one, object{"login": "x reviewer", "id": 22}), unreadable},
		"another version":            {object{"version": 2, "approvers": []any{one}}, unreadable},
		"no version":                 {object{"approvers": []any{one}}, unreadable},
		"another field at the top":   {object{"version": 1, "approvers": []any{one}, "teams": []any{}}, unreadable},
		"approvers in an object":     {object{"version": 1, "approvers": object{"x": one}}, unreadable},
		"a bare list":                {[]any{one}, unreadable},
		// Of a key that stands twice, a reader of the list can see the one and
		// jq take the other.
		"an ID twice":              {`{"version": 1, "approvers": [{"id": 5, "login": "reviewer", "id": 21}]}`, twice},
		"an ID twice, one escaped": {`{"version": 1, "approvers": [{"id": 5, "login": "reviewer", "\u0069d": 21}]}`, twice},
		"a login twice":            {`{"version": 1, "approvers": [{"login": "second", "id": 21, "login": "reviewer"}]}`, twice},
		"twice in another entry":   {`{"version": 1, "approvers": [{"login": "reviewer", "id": 21}, {"id": 5, "login": "second", "id": 22}]}`, twice},
		"the approvers twice":      {`{"version": 1, "approvers": [{"login": "second", "id": 22}], "approvers": [{"login": "reviewer", "id": 21}]}`, twice},
		"an empty list before":     {`{"version": 1, "approvers": [], "approvers": [{"login": "reviewer", "id": 21}]}`, twice},
		"an empty list after":      {`{"version": 1, "approvers": [{"login": "reviewer", "id": 21}], "approvers": []}`, twice},
		"the same twice":           {`{"version": 1, "version": 1, "approvers": [{"login": "reviewer", "id": 21}]}`, twice},
		"two values":               {`{"version": 1, "approvers": []} {"version": 1, "approvers": [{"login": "reviewer", "id": 21}]}`, unreadable},
		"an empty file":            {"", unreadable},
		"no JSON":                  {"::warning::forged", unreadable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			g.list = c.list
			g.mustRefuse(c.want, asksList)
		})
	}
	file := object{"type": "file", "path": ".tfbraid/approvers.json", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(`{"version": 1, "approvers": [{"login": "reviewer", "id": 21}]}`))}
	for name, c := range map[string]object{
		"a link":                {"type": "symlink"},
		"a file of elsewhere":   {"path": "other.json"},
		"too large for the API": {"encoding": "none", "content": ""},
		"no content":            {"content": nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			answer := object{}
			for _, o := range []object{file, c} {
				for k, v := range o {
					answer[k] = v
				}
			}
			g.answers("list", answer)
			g.mustRefuse(unreadable, asksList)
		})
	}
	t.Run("a directory", func(t *testing.T) {
		t.Parallel()
		g := newCommentGate(t)
		g.answers("list", []any{file})
		g.mustRefuse(unreadable, asksList)
	})
	// As gh does it for an answer of 404: the body, and exit code 1.
	t.Run("no list", func(t *testing.T) {
		t.Parallel()
		g := newCommentGate(t)
		g.write("list-fail", "")
		g.mustRefuse("there is no list of approvers", asksList)
	})
}

// Asked again, the comment is as it was.
func TestCommentStandsAsItWasWritten(t *testing.T) {
	t.Parallel()
	const edited, unreadable = "the comment was edited", "what GitHub says about the comment cannot be read"
	for name, c := range map[string]struct {
		change func(object)
		want   string
	}{
		"another body":            {func(o object) { o["body"] = "forged" }, edited},
		"the time of an edit":     {func(o object) { o["updated_at"] = "2026-12-27T09:00:01Z" }, edited},
		"no body":                 {func(o object) { delete(o, "body") }, edited},
		"no times":                {func(o object) { delete(o, "created_at"); delete(o, "updated_at") }, unreadable},
		"an app":                  {func(o object) { o["performed_via_github_app"] = object{"slug": "forged"} }, "written by an app"},
		"not a word about an app": {func(o object) { delete(o, "performed_via_github_app") }, unreadable},
		"another author":          {func(o object) { o["user"] = person(22, "reviewer") }, unreadable},
		"a bot":                   {func(o object) { at(o, "user")["type"] = "Bot" }, unreadable},
		"another ID":              {func(o object) { o["id"] = 5151 }, unreadable},
		"another pull request":    {func(o object) { o["issue_url"] = "https://api.github.com/repos/o/r/issues/77" }, unreadable},
		"another repository":      {func(o object) { o["issue_url"] = "https://api.github.com/repos/x/r/issues/7" }, unreadable},
		"no pull request":         {func(o object) { delete(o, "issue_url") }, unreadable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			c.change(g.comment)
			g.mustRefuse(c.want, asksComment)
		})
	}
	t.Run("deleted", func(t *testing.T) {
		t.Parallel()
		g := newCommentGate(t)
		g.write("comment-fail", "")
		g.mustRefuse("GitHub did not give the comment again: it was deleted", asksComment)
	})
}

// Every plan of the commit counts for who may not approve, and a list that
// lacks one is no answer.
func TestCommentIsOfSomebodyWhoStartedNoPlan(t *testing.T) {
	t.Parallel()
	me, other := person(reviewer, "renamed"), person(pusher, "pusher")
	job := object{"id": 77, "login": "github-actions[bot]", "type": "Bot"}
	const own, unreadable, cut = "someone else has to approve", "what GitHub says about the plans of this commit cannot be read", "GitHub did not give all runs"
	set := func(key string, value any) func(*commentGate) {
		return func(g *commentGate) { g.runs["workflow_runs"].([]any)[0].(object)[key] = value }
	}
	for name, c := range map[string]struct {
		change func(*commentGate)
		want   string
		self   bool // with self-approval it passes
	}{
		"pushed":                      {set("actor", me), own, true},
		"started it again":            {set("triggering_actor", me), own, true},
		"by the token of a job":       {set("actor", job), "github-actions[bot], the token of a job", true},
		"again by the token of a job": {set("triggering_actor", job), "github-actions[bot], the token of a job", true},
		"started an earlier one": {func(g *commentGate) {
			early := planRun(4100, me, me)
			early["run_started_at"] = "2026-12-27T07:00:00Z"
			g.runs = inPages("workflow_runs", planRun(4141, other, other), early)
		}, own, true},
		"started one of another pull request": {func(g *commentGate) {
			elsewhere := planRun(4100, me, me)
			elsewhere["pull_requests"] = []any{object{"number": 8}}
			g.runs = inPages("workflow_runs", planRun(4141, other, other), elsewhere)
		}, own, true},
		"started one on the second page": {func(g *commentGate) {
			one, two := inPages("workflow_runs", planRun(4141, other, other)), inPages("workflow_runs", planRun(4100, me, me))
			one["total_count"], two["total_count"] = 2, 2
			g.runs = one
			g.write("runs-2", two)
		}, own, true},
		"a page is missing":            {func(g *commentGate) { g.runs["total_count"] = 2 }, cut, false},
		"a run stands twice":           {func(g *commentGate) { one := planRun(4141, other, other); g.runs = inPages("workflow_runs", one, one) }, cut, false},
		"no number of runs":            {func(g *commentGate) { delete(g.runs, "total_count") }, unreadable, false},
		"no list":                      {func(g *commentGate) { delete(g.runs, "workflow_runs") }, unreadable, false},
		"no plan":                      {func(g *commentGate) { g.runs = inPages("workflow_runs") }, "GitHub has no plan of commit " + approvedCommit, false},
		"a plan of a fork only":        {set("head_repository", object{"id": 98}), "GitHub has no plan of commit", false},
		"of another pull request only": {set("pull_requests", []any{object{"number": 77}}), "GitHub has no plan of commit", false},
		"of no pull request":           {set("pull_requests", []any{}), "GitHub has no plan of commit", false},
		"a plan that runs":             {set("status", "in_progress"), "has not ended yet", false},
		"a second plan that waits": {func(g *commentGate) {
			late := planRun(4150, other, other)
			late["status"] = "queued"
			g.runs = inPages("workflow_runs", planRun(4141, other, other), late)
		}, "has not ended yet", false},
		"of another commit":       {set("head_sha", strings.Repeat("e", 40)), unreadable, false},
		"on a push":               {set("event", "push"), unreadable, false},
		"no start":                {set("run_started_at", nil), unreadable, false},
		"a start of another form": {set("run_started_at", "yesterday"), unreadable, false},
		"no status":               {set("status", nil), unreadable, false},
		"an ID that is a path":    {set("id", "4141/../1"), unreadable, false},
		"a list of pull requests": {set("pull_requests", nil), unreadable, false},
		"nobody pushed":           {set("actor", nil), "does not say who started a plan", false},
		"nobody started it":       {set("triggering_actor", object{"login": "x"}), "does not say who started a plan", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			c.change(g)
			g.mustRefuse(c.want, asksRuns)
			g = newCommentGate(t)
			c.change(g)
			g.env["INPUT_SELF_APPROVAL"] = "true"
			if c.self {
				g.mustPass("reviewer")
			} else {
				g.mustRefuse(c.want, asksRuns)
			}
		})
	}
	t.Run("an error after a page", func(t *testing.T) {
		t.Parallel()
		g := newCommentGate(t)
		g.write("runs-fail", "")
		g.mustRefuse("GitHub did not give the runs of the workflow tfbraid-plan.yml", asksRuns)
	})
}

// The digest is that of the last plan of the commit, from an artifact that is
// read as data, up to a bound, and never unpacked into a file.
func TestCommentIsOfTheLastPlan(t *testing.T) {
	t.Parallel()
	report := planReport(approvedCommit)
	const badZip, badReport, large = "the artifact of the plan cannot be read", "the report of the plan is not one of tfbraid plan", "the artifact of the plan is larger than a report is"
	replaced := func(from, to string) func(*commentGate) {
		if !strings.Contains(report, from) {
			t.Fatalf("the report has no %s", from)
		}
		return func(g *commentGate) {
			g.zip = zipOf(g.t, zipEntry{planEntry, strings.Replace(report, from, to, 1), 0o644})
		}
	}
	files := func(entries ...zipEntry) func(*commentGate) {
		return func(g *commentGate) { g.zip = zipOf(g.t, entries...) }
	}
	artifact := func(key string, value any) func(*commentGate) {
		return func(g *commentGate) { g.artifacts["artifacts"].([]any)[0].(object)[key] = value }
	}
	for name, c := range map[string]struct {
		change     func(*commentGate)
		want, last string
	}{
		"another digest":                  {replaced(approvedDigest, "sha256:"+strings.Repeat("e", 64)), "the digest of the comment is not that of the last plan", asksZip},
		"no digest":                       {replaced(`"plan_digest"`, `"x"`), "the digest of the comment is not that of the last plan", asksZip},
		"no transaction":                  {replaced(`"transaction"`, `"x"`), "the digest of the comment is not that of the last plan", asksZip},
		"another commit":                  {replaced(approvedCommit, strings.Repeat("e", 40)), "of another commit than the comment names", asksZip},
		"no commit":                       {func(g *commentGate) { g.zip = zipOf(g.t, zipEntry{planEntry, planReport(""), 0o644}) }, "of another commit than the comment names", asksZip},
		"a plan that ended with an error": {replaced(`"result": "ok"`, `"result": "error"`), "did not end with something to apply", asksZip},
		"a report of an apply":            {replaced(`"plan"`, `"apply"`), badReport, asksZip},
		"another schema":                  {replaced(`"1"`, `"2"`), badReport, asksZip},
		"no JSON":                         {files(zipEntry{planEntry, "::warning::forged", 0o644}), badReport, asksZip},
		"an empty report":                 {files(zipEntry{planEntry, "", 0o644}), badReport, asksZip},
		"two reports in the file":         {files(zipEntry{planEntry, report + report, 0o644}), badReport, asksZip},

		"no zip":             {func(g *commentGate) { g.zip = []byte("::warning::forged") }, badZip, asksZip},
		"nothing":            {func(g *commentGate) { g.zip = nil }, badZip, asksZip},
		"half of it":         {func(g *commentGate) { g.zip = g.zip[:len(g.zip)/2] }, badZip, asksZip},
		"no report":          {files(zipEntry{"tfbraid-plan-comment.md", report, 0o644}), badZip, asksZip},
		"in a directory":     {files(zipEntry{"x/" + planEntry, report, 0o644}), badZip, asksZip},
		"above it":           {files(zipEntry{"../" + planEntry, report, 0o644}), badZip, asksZip},
		"at the root":        {files(zipEntry{"/" + planEntry, report, 0o644}), badZip, asksZip},
		"after a line break": {files(zipEntry{"x\n" + planEntry, report, 0o644}), badZip, asksZip},
		"in other letters":   {files(zipEntry{strings.ToUpper(planEntry), report, 0o644}), badZip, asksZip},
		"twice":              {files(zipEntry{planEntry, report, 0o644}, zipEntry{planEntry, report, 0o644}), badZip, asksZip},
		// The text of a link is where it points to: here it would be a report.
		"a link": {files(zipEntry{planEntry, report, fs.ModeSymlink | 0o777}), badZip, asksZip},
		// More than is read, of a text that would be a report if it were cut.
		"a bomb":               {files(zipEntry{planEntry, report + strings.Repeat(" ", 64<<20), 0o644}), badReport, asksZip},
		"more than is fetched": {func(g *commentGate) { g.zip = append(g.zip, make([]byte, 9<<20)...) }, "larger than a report is", asksZip},
		// gh ends badly where the rest of its answer is not read: the word is that
		// of the size all the same.
		"more than is fetched, and gh fails": {func(g *commentGate) {
			g.zip = append(g.zip, make([]byte, 9<<20)...)
			g.write("zip-fail", "")
		}, "the artifact of the plan is larger than a report is", asksZip},

		"a size that is too large": {artifact("size_in_bytes", 8388609), large, asksArtifacts},
		"no size":                  {artifact("size_in_bytes", nil), "what GitHub says about the artifact", asksArtifacts},
		"another name":             {artifact("name", "tfbraid-plan-2"), "what GitHub says about the artifact", asksArtifacts},
		"an ID that is a path":     {artifact("id", "616/../1"), "what GitHub says about the artifact", asksArtifacts},
		"expired":                  {artifact("expired", true), "GitHub does not keep it any more: plan again", asksArtifacts},
		// The run was started again and ended before tfbraid did: what is there
		// is of the attempt before.
		"of an earlier attempt": {func(g *commentGate) {
			g.runs["workflow_runs"].([]any)[0].(object)["run_started_at"] = "2026-12-27T08:01:01Z"
		}, "the last plan of this commit left no report, or GitHub does not keep it any more: plan again", asksArtifacts},
		"a time of another form": {artifact("created_at", "yesterday"), "what GitHub says about the artifact", asksArtifacts},
		"none":                   {func(g *commentGate) { g.artifacts = inPages("artifacts") }, "the last plan of this commit left no report", asksArtifacts},
		"a page is missing":      {func(g *commentGate) { g.artifacts["total_count"] = 2 }, "GitHub did not give the whole list", asksArtifacts},
		"an error of the list":   {func(g *commentGate) { g.write("artifacts-fail", "") }, "GitHub did not say what the plan left", asksArtifacts},
		"an error of the file":   {func(g *commentGate) { g.write("zip-fail", "") }, "GitHub did not give the artifact", asksZip},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			c.change(g)
			g.mustRefuse(c.want, c.last)
		})
	}
}

// Whatever size the API named, no more is fetched than the bound.
func TestCommentFetchesNoEndlessPlan(t *testing.T) {
	t.Parallel()
	g := newCommentGate(t)
	g.write("zip-endless", "")
	g.mustRefuse("larger than a report is", asksZip)
	if _, err := os.Stat(filepath.Join(g.fake, "zip-fetched")); err == nil {
		t.Error("all of it was fetched")
	}
}

// The pull request is asked for last, by the same questions as after a review.
func TestCommentIsOnThePullRequestAsItIs(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change func(*commentGate)
		want   string
	}{
		"a push since":           {func(g *commentGate) { at(g.pull, "head")["sha"] = strings.Repeat("e", 40) }, "is not the last one of the pull request any more"},
		"closed":                 {func(g *commentGate) { g.pull["state"] = "closed" }, "not open any more"},
		"of a fork":              {func(g *commentGate) { at(g.pull, "head")["repo"] = object{"id": 98} }, "a fork is not applied"},
		"for another branch":     {func(g *commentGate) { at(g.pull, "base")["ref"] = "release" }, "not for the branch that base names"},
		"opened by who approves": {func(g *commentGate) { g.pull["user"] = person(reviewer, "renamed") }, "someone else has to approve"},
		"opened by a job":        {func(g *commentGate) { g.pull["user"] = object{"id": 77, "login": "github-actions[bot]", "type": "Bot"} }, "the token of a job"},
		"an error":               {func(g *commentGate) { g.write("pull-fail", "") }, "GitHub did not say what the pull request is now"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			c.change(g)
			g.mustRefuse(c.want, asksPull)
		})
	}
	g := newCommentGate(t)
	g.pull["user"] = person(reviewer, "reviewer")
	g.env["INPUT_SELF_APPROVAL"] = "true"
	g.mustPass("reviewer")
}

func TestCommentApprovalNeedsItsInputs(t *testing.T) {
	t.Parallel()
	const differ = "head, digest, and actor are not what the comment says"
	first := map[string]string{"INPUT_HEAD": approvedCommit, "INPUT_DIGEST": approvedDigest, "INPUT_ACTOR": "human:reviewer"}
	with := func(key, value string) map[string]string {
		m := map[string]string{key: value}
		for k, v := range first {
			if k != key {
				m[k] = v
			}
		}
		return m
	}
	for name, c := range map[string]struct {
		env  map[string]string
		want string
	}{
		"no workflow":               {map[string]string{"INPUT_PLAN_WORKFLOW": ""}, "set plan-workflow"},
		"a path of a workflow":      {map[string]string{"INPUT_PLAN_WORKFLOW": ".github/workflows/tfbraid-plan.yml"}, "set plan-workflow"},
		"a workflow with a query":   {map[string]string{"INPUT_PLAN_WORKFLOW": "x?y=.yml"}, "set plan-workflow"},
		"a workflow by its name":    {map[string]string{"INPUT_PLAN_WORKFLOW": "tfbraid plan"}, "set plan-workflow"},
		"an environment":            {map[string]string{"INPUT_ENVIRONMENT": gateEnvironment}, "a comment is not asked of them"},
		"a pull request":            {map[string]string{"INPUT_PR": "o/r#7"}, "leave it out here"},
		"no base":                   {map[string]string{"INPUT_BASE": ""}, "set base"},
		"no token":                  {map[string]string{"INPUT_GITHUB_TOKEN": ""}, "needs github-token"},
		"another commit before":     {with("INPUT_HEAD", strings.Repeat("e", 40)), differ},
		"another digest before":     {with("INPUT_DIGEST", "sha256:"+strings.Repeat("e", 64)), differ},
		"another approver before":   {with("INPUT_ACTOR", "human:second"), differ},
		"an approver without kind":  {with("INPUT_ACTOR", "reviewer"), differ},
		"no commit before":          {with("INPUT_HEAD", ""), differ},
		"no digest before":          {with("INPUT_DIGEST", ""), differ},
		"no approver before":        {with("INPUT_ACTOR", ""), differ},
		"an approver with no login": {map[string]string{"INPUT_ACTOR": "human:"}, differ},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			for k, v := range c.env {
				g.env[k] = v
			}
			g.mustRefuse(c.want, "")
		})
	}
	t.Run("a workflow of the plan, after a review", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		g.env["INPUT_PLAN_WORKFLOW"] = "tfbraid-plan.yml"
		g.mustRefuse("plan-workflow is for an approval by a comment")
	})
}

func TestCommentApprovalFailsClosed(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"jq", "gh", "unzip", "grep", "head", "wc"} {
		for how, script := range map[string]string{"succeeds with nothing": "exit 0", "cannot run": "exit 127", "is killed": "kill -9 $$"} {
			t.Run(tool+" "+how, func(t *testing.T) {
				t.Parallel()
				g := newCommentGate(t)
				if err := os.WriteFile(filepath.Join(g.fake, "bin", tool), []byte("#!/bin/bash\n"+script+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				if out, code := g.ask(); code != 1 || !strings.Contains(out, "::error title=tfbraid::") || g.read("output") != refusalOf(t, out) {
					t.Errorf("exit %d\n%s", code, out)
				}
			})
		}
	}
	// Neither a file of the home nor a variable of the job gives a program
	// another meaning.
	g := newCommentGate(t)
	g.write(".jq", `def test($x): true; def is($x): true; def endswith($x): true;`)
	g.env["UNZIP"], g.env["ZIPINFO"], g.env["digest"] = "-x "+planEntry, "-h", "forged"
	g.mustPass("reviewer")
	g = newCommentGate(t)
	g.write(".jq", `def test($x): true;`)
	g.says("forged")
	g.mustRefuse("the comment is not an approval", "")
}

func TestCommentApprovalGivesTheTokenToGhAlone(t *testing.T) {
	t.Parallel()
	g := newCommentGate(t)
	g.wrapTools("jq", "unzip", "head", "wc")
	g.mustPass("reviewer")
	if got := g.read("tool-env"); got != "" {
		t.Errorf("programs that were given the token:\n%s", got)
	}
}

// With approval-comment, the first paragraph ends with the line to copy: alone
// in its block, and one that the approval takes.
func TestCommentShowsTheLineToCopy(t *testing.T) {
	t.Parallel()
	offered := func(t *testing.T, report string) *action {
		a := newComment(t, report, planComment)
		a.env["INPUT_APPROVAL_COMMENT"] = "true"
		return a
	}
	blocked := strings.Replace(planReport(approvedCommit), `"result": "ok"`, `"result": "blocked"`, 1)
	for name, report := range map[string]string{"ok": planReport(approvedCommit), "blocked": blocked} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := offered(t, report)
			out, code := a.run()
			want := markerOfPlan + "**tfbraid plan for commit `" + approvedCommit + "`.**" + ownWords +
				" **To approve,** compare the commit with the one that you read, and write this line, and nothing else, as a new comment. " +
				"That applies this commit with this plan digest, whatever digest stands below, and nothing else.\n\n" +
				"```text\n" + approvalLine + "\n```\n\n---\n\n" + planComment
			if body := a.read("body"); code != 0 || body != want {
				t.Errorf("exit %d\n%s\nthe comment:\n%s\nwant:\n%s", code, out, body, want)
			}
			if a.read("summary") != strings.TrimPrefix(want, markerOfPlan) || !strings.Contains(a.read("output"), "approvable=true\n") {
				t.Errorf("summary:\n%s\noutputs:\n%s", a.read("summary"), a.read("output"))
			}
		})
	}
	for name, report := range map[string]string{
		"an error":  strings.Replace(planReport(approvedCommit), `"result": "ok"`, `"result": "error"`, 1),
		"no commit": planReport(""),
		"no digest": strings.Replace(planReport(approvedCommit), approvedDigest, "forged", 1),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := offered(t, report)
			out, code := a.run()
			if body := a.read("body"); code != 0 || strings.Contains(body, "To approve") || strings.Contains(body, "tfbraid apply ") || !strings.Contains(body, "There is nothing to approve in this plan.") {
				t.Errorf("exit %d\n%s\n%s", code, out, body)
			}
			if !strings.Contains(a.read("output"), "approvable=false\n") {
				t.Errorf("outputs:\n%s", a.read("output"))
			}
		})
	}
	for name, c := range map[string]struct{ input, value, want string }{
		"about an apply":      {"INPUT_ABOUT", "apply", "approval-comment is for a comment about a plan"},
		"with an environment": {"INPUT_ENVIRONMENT", gateEnvironment, "not both"},
		"another word":        {"INPUT_APPROVAL_COMMENT", "yes", "approval-comment must be"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := offered(t, planReport(approvedCommit))
			a.env[c.input] = c.value
			a.env["GITHUB_SERVER_URL"], a.env["GITHUB_RUN_ID"] = "https://github.com", "4242"
			if out, code := a.run(); code != 1 || !strings.Contains(out, c.want) || a.read("gh") != "" || a.read("output") != "" {
				t.Errorf("exit %d\n%s", code, out)
			}
		})
	}
}

// mergeLine is the line that approves the apply and the merge with a method.
func mergeLine(method string) string { return approvalLine + " and merge with method " + method }

var mergeMethods = []string{"merge", "squash", "rebase"}

// mustPassWith is mustPass for a comment that approves a merge as well: the
// method is one more output, the last.
func (g *commentGate) mustPassWith(approver, method string) {
	g.t.Helper()
	out, code := g.ask()
	if code != 0 || out != "tfbraid: "+approver+" approved commit "+approvedCommit+" for pull request 7\n" {
		g.t.Errorf("exit %d\n%s", code, out)
	}
	if output := g.read("output"); output != "approver="+approver+"\ncommit="+approvedCommit+"\ndigest="+approvedDigest+"\nmerge-method="+method+"\n" {
		g.t.Errorf("outputs: %q", output)
	}
	g.mustLeaveNothing()
}

// A comment approves a merge only where it says so, with the method, and
// where the workflow merges with that method. The line of the apply alone is
// an approval of the apply in every workflow, and has no method.
func TestCommentApprovesAMergeByItsMethod(t *testing.T) {
	t.Parallel()
	for _, said := range mergeMethods {
		for _, set := range append([]string{""}, mergeMethods...) {
			t.Run("the line with "+said+", the workflow with "+set, func(t *testing.T) {
				t.Parallel()
				g := newCommentGate(t)
				g.says(mergeLine(said))
				g.env["INPUT_MERGE_METHOD"] = set
				switch set {
				case said:
					g.mustPassWith("reviewer", said)
				case "":
					g.mustRefuse("the comment approves the apply and a merge, and this workflow does not merge", "")
				default:
					g.mustRefuse("the comment approves a merge with the method "+said+", and this workflow merges with "+set, "")
				}
			})
		}
	}
	for _, set := range append([]string{""}, mergeMethods...) {
		t.Run("the line of the apply alone, the workflow with "+set, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			g.env["INPUT_MERGE_METHOD"] = set
			g.mustPass("reviewer")
		})
	}
	t.Run("a line end after it", func(t *testing.T) {
		t.Parallel()
		g := newCommentGate(t)
		g.says(mergeLine("rebase") + "\r\n \t\n")
		g.env["INPUT_MERGE_METHOD"] = "rebase"
		g.mustPassWith("reviewer", "rebase")
	})
	t.Run("the results of the first job", func(t *testing.T) {
		t.Parallel()
		g := newCommentGate(t)
		g.says(mergeLine("merge"))
		g.env["INPUT_MERGE_METHOD"] = "merge"
		g.env["INPUT_HEAD"], g.env["INPUT_DIGEST"], g.env["INPUT_ACTOR"] = approvedCommit, approvedDigest, "human:reviewer"
		g.mustPassWith("reviewer", "merge")
	})
	for name, method := range map[string]string{"another method": "fast-forward", "in capitals": "Squash", "two of them": "merge squash"} {
		t.Run("the workflow with "+name, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			g.env["INPUT_MERGE_METHOD"] = method
			g.mustRefuse("merge-method must be merge, squash, or rebase", "")
		})
	}
	// After a review of an environment no comment is read, and the method is
	// that of the comment of the plan.
	g := newGate(t)
	g.env["INPUT_MERGE_METHOD"] = "squash"
	g.mustRefuse("merge-method is for an approval by a comment")
}

// The line that approves a merge is taken as strictly as the other: whole,
// in these words and letters, with one of the three methods. Everything else
// is no approval at all, of the apply either, and is refused before GitHub is
// asked anything.
func TestCommentThatApprovesAMergeHasToBeTheLine(t *testing.T) {
	t.Parallel()
	mark := filepath.Join(t.TempDir(), "ran")
	// Looked for when every subtest is over: they run after this function
	// has returned.
	t.Cleanup(func() {
		if _, err := os.Stat(mark); err == nil {
			t.Error("the text of a comment was run")
		}
	})
	const notOne, squash = "the comment is not an approval", " and merge with method squash"
	for name, body := range map[string]string{
		"a word after it":            mergeLine("squash") + " please",
		"a point after it":           mergeLine("squash") + ".",
		"a line after it":            mergeLine("squash") + "\nforged",
		"a word before it":           "please " + mergeLine("squash"),
		"a space before it":          " " + mergeLine("squash"),
		"the line twice":             mergeLine("squash") + "\n" + mergeLine("squash"),
		"both lines":                 approvalLine + "\n" + mergeLine("squash"),
		"in a block":                 "```\n" + mergeLine("squash") + "\n```",
		"in a block with its kind":   "```text\n" + mergeLine("squash") + "\n```",
		"in a quote":                 "> " + mergeLine("squash"),
		"as code":                    "`" + mergeLine("squash") + "`",
		"other letters in the words": approvalLine + " And Merge With Method squash",
		"all in capitals":            strings.ToUpper(mergeLine("squash")),
		"the method in capitals":     mergeLine("Squash"),
		"a method not of the list":   mergeLine("fast-forward"),
		"a method that begins so":    mergeLine("squashed"),
		"a method that ends so":      mergeLine("unsquash"),
		"no method":                  approvalLine + " and merge with method",
		"no method, a space":         approvalLine + " and merge with method ",
		"two methods":                mergeLine("squash") + " rebase",
		"two methods, with or":       mergeLine("squash") + "|rebase",
		"the words twice":            mergeLine("squash") + squash,
		"the words twice, otherwise": mergeLine("squash") + " and merge with method rebase",
		"two spaces before":          approvalLine + " " + squash,
		"two spaces in it":           approvalLine + " and merge with method  squash",
		"a tab in it":                approvalLine + " and merge with method\tsquash",
		"a line break in it":         approvalLine + "\nand merge with method squash",
		"a line break before it":     approvalLine + " and merge with method\nsquash",
		"fewer words":                approvalLine + " and merge squash",
		"other words":                approvalLine + " then merge with method squash",
		"without and":                approvalLine + " merge with method squash",
		"only the method":            approvalLine + " squash",
		"the method as an option":    approvalLine + " --merge-method=squash",
		"the words before":           "tfbraid apply and merge with method squash " + approvedCommit + " " + approvedDigest,
		"another command":            "tfbraid merge " + approvedCommit + " " + approvedDigest + squash,
		"a short digest":             approvalLine[:len(approvalLine)-1] + squash,
		"a NUL after it":             mergeLine("squash") + "\x00",
		"a separator of Unicode":     mergeLine("squash") + "\u2028",
		"a space that is not one":    approvalLine + " and merge with method\u00a0squash",
		"letters that look alike":    approvalLine + " and merge with method squаsh",
		"a command of the shell":     mergeLine("squash") + "$(touch " + mark + ")`touch " + mark + "`; touch " + mark,
		"a workflow command":         mergeLine("squash") + "\n::set-output name=merge-method::squash",
		"an output":                  mergeLine("squash") + "\nmerge-method=squash",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newCommentGate(t)
			g.says(body)
			// The workflow merges with the method that the body is after.
			g.env["INPUT_MERGE_METHOD"] = "squash"
			g.mustRefuse(notOne, "")
		})
	}
}

// With approval-comment and merge-method, the first paragraph has two lines
// to copy, each alone in its block: the one that approves the apply and the
// merge with the method of the workflow, and the one of the apply alone. Each
// is taken by the approval for what it says. Without merge-method the line of
// a merge is never shown.
func TestCommentShowsTheLineOfAMergeWhereTheWorkflowAsksForIt(t *testing.T) {
	t.Parallel()
	offered := func(t *testing.T, method string, files ...any) *action {
		a := newComment(t, planReport(approvedCommit), planComment)
		a.env["INPUT_APPROVAL_COMMENT"], a.env["INPUT_MERGE_METHOD"] = "true", method
		changes(t, a, files...)
		return a
	}
	for _, method := range mergeMethods {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			a := offered(t, method, file("main.tf", nil))
			out, code := a.run()
			want := markerOfPlan + "**tfbraid plan for commit `" + approvedCommit + "`.**" + ownWords +
				" **To approve the apply and the merge,** compare the commit with the one that you read, and write this line, and nothing else, as a new comment. " +
				"That applies this commit with this plan digest, whatever digest stands below, and no other. " +
				"When the apply has succeeded, the run merges this pull request at this commit into its base branch, with the method `" + method + "` and by the rules of the branch, and lands the change.\n\n" +
				"```text\n" + mergeLine(method) + "\n```\n\n" +
				"**To approve the apply alone,** write this line instead. Nothing is merged then: after the apply, a person merges.\n\n" +
				"```text\n" + approvalLine + "\n```\n\n---\n\n" + planComment
			if body := a.read("body"); code != 0 || body != want {
				t.Errorf("exit %d\n%s\nthe comment:\n%s\nwant:\n%s", code, out, body, want)
			}
			if output := a.read("output"); a.read("summary") != strings.TrimPrefix(want, markerOfPlan) || !strings.Contains(output, "approvable=true\n") || !strings.Contains(output, "\nmerge-method="+method+"\n") {
				t.Errorf("summary:\n%s\noutputs:\n%s", a.read("summary"), output)
			}
			// What the comment shows is what the approval takes, each line for
			// what the words before it say.
			g := newCommentGate(t)
			g.says(mergeLine(method))
			g.env["INPUT_MERGE_METHOD"] = method
			g.mustPassWith("reviewer", method)
			g = newCommentGate(t)
			g.env["INPUT_MERGE_METHOD"] = method
			g.mustPass("reviewer")
		})
	}
	// A commit with files that decide about later runs is not merged by the
	// run, so only the line of the apply alone is there, and the reason.
	t.Run("files that a run does not merge", func(t *testing.T) {
		t.Parallel()
		a := offered(t, "squash", file(".github/workflows/ci.yml", nil))
		out, code := a.run()
		body := a.read("body")
		first, _, _ := strings.Cut(body, "\n\n---\n")
		if code != 0 || strings.Contains(body, "and merge with method") || strings.Contains(first, "To approve the apply and the merge") ||
			!strings.Contains(first, "and nothing else. **The run will not merge this pull request,** because it changes files that decide about later runs: "+runsActions+". After the apply, a person merges it.\n\n```text\n"+approvalLine+"\n```") ||
			!strings.Contains(a.read("output"), "\nmerge-method=\n") {
			t.Errorf("exit %d\n%s\n%s\n%s", code, out, body, a.read("output"))
		}
	})
	// Where there is nothing to approve, there is no line at all.
	t.Run("nothing to approve", func(t *testing.T) {
		t.Parallel()
		a := newComment(t, strings.Replace(planReport(approvedCommit), `"result": "ok"`, `"result": "error"`, 1), planComment)
		a.env["INPUT_APPROVAL_COMMENT"], a.env["INPUT_MERGE_METHOD"] = "true", "squash"
		out, code := a.run()
		if body := a.read("body"); code != 0 || strings.Contains(body, "tfbraid apply ") || !strings.Contains(body, "There is nothing to approve in this plan.") || !strings.Contains(a.read("output"), "\nmerge-method=\n") {
			t.Errorf("exit %d\n%s\n%s", code, out, body)
		}
	})
	// A workflow that does not ask for a merge never shows the line of one.
	t.Run("no method", func(t *testing.T) {
		t.Parallel()
		a := newComment(t, planReport(approvedCommit), planComment)
		a.env["INPUT_APPROVAL_COMMENT"] = "true"
		out, code := a.run()
		if body := a.read("body"); code != 0 || strings.Contains(body, "merge") || strings.Count(body, "```text\n") != 1 {
			t.Errorf("exit %d\n%s\n%s", code, out, body)
		}
	})
	t.Run("a method that is none", func(t *testing.T) {
		t.Parallel()
		a := newComment(t, planReport(approvedCommit), planComment)
		a.env["INPUT_APPROVAL_COMMENT"], a.env["INPUT_MERGE_METHOD"] = "true", "octopus"
		if out, code := a.run(); code != 1 || !strings.Contains(out, "merge-method must be merge, squash, or rebase") || a.read("gh") != "" || a.read("output") != "" {
			t.Errorf("exit %d\n%s", code, out)
		}
	})
}
