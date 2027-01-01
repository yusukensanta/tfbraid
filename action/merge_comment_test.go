//go:build !windows

package action

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The command merge in a run on issue_comment, with a stand-in for gh: after
// an apply that a comment approved (ADR 0011), it merges only if that comment
// approves the merge as well, with the method of the job, and asks GitHub
// about the comment itself, by the script of command approval.

const (
	// gh answers the questions of an approval by a comment as fakeCommentGh
	// does, and those of a merge as fakeMergeGh does. The pull request is one
	// answer for both. A review of an environment is on record where the test
	// left one: nothing asks for it here.
	fakeCommentMergeGh = `#!/usr/bin/env bash
echo "gh token=${GH_TOKEN:-} $*" >>"$FAKE/gh"
say() {
  cat "$FAKE/$1" 2>/dev/null
  case " $* $all " in *" --paginate "*) cat "$FAKE/$1-2" 2>/dev/null ;; esac
  if [ -e "$FAKE/$1-fail" ]; then echo "::warning::of the answer" >&2; exit 1; fi
}
answer() {
  local n
  n=$(($(cat "$FAKE/$1.count" 2>/dev/null || echo 0) + 1))
  echo "$n" >"$FAKE/$1.count"
  while [ "$n" -gt 1 ] && [ ! -e "$FAKE/$1-$n.json" ]; do n=$((n - 1)); done
  cat "$FAKE/$1-$n.json"
  if [ -e "$FAKE/$1-$n.fails" ]; then echo "::warning::forged" >&2; exit 1; fi
  exit 0
}
all="$*"
case "$*" in
  "api repos/o/r/contents/.tfbraid/approvers.json") say list ;;
  "api repos/o/r/issues/comments/5150") say comment ;;
  *"repos/o/r/actions/workflows/tfbraid-plan.yml/runs?event=pull_request&head_sha=` + approvedCommit + `&per_page=100") say runs ;;
  *"repos/o/r/actions/runs/4141/artifacts?name=tfbraid-plan&per_page=100") say artifacts ;;
  "api repos/o/r/actions/artifacts/616/zip") say zip ;;
  *"repos/o/r/actions/runs/"*"/approvals"*) say approvals.json ;;
` + fakePushes + `
  *"-X PUT repos/o/r/pulls/7/merge-async"*) cat >>"$FAKE/request"; echo >>"$FAKE/request"; answer put ;;
  *"repos/o/r/pulls/7/merge-async/"*) answer result ;;
  *"repos/o/r/pulls/7/files?per_page=100&page="*) answer files ;;
  *"repos/o/r/pulls/7") answer pull ;;
  *"repos/o/r/rules/branches/"*) answer rules ;;
  *"body=@-"*) cat >"$FAKE/body" ;;
  *"repos/o/r/issues/7/comments?per_page=100"*) echo "[]" ;;
  *) echo "unexpected call" >&2; exit 1 ;;
esac
exit 0
`
	approvedLine = "tfbraid: reviewer approved commit " + approvedCommit + " for pull request 7\n"
)

// commentMerge is one use of command merge after an approval by a comment. As
// newCommentMerge leaves it, the comment is an approval of what it says, the
// change is applied, and GitHub merges when it is asked.
type commentMerge struct {
	*commentGate
	m *merge
}

// pullOfBoth is the pull request as both scripts need it described.
func pullOfBoth(p object) {
	p["user"] = person(opener, "opener")
	at(p, "head")["ref"] = "change"
}

// newCommentMerge is a run that the comment with this body started, in a
// workflow whose job merges with this method.
func newCommentMerge(t *testing.T, body, method string) *commentMerge {
	t.Helper()
	g := newCommentGate(t)
	g.script = "merge.sh"
	for name, script := range map[string]string{"gh": fakeCommentMergeGh, "sleep": "#!/usr/bin/env bash\necho \"$*\" >>\"$FAKE/slept\"\n"} {
		if err := os.WriteFile(filepath.Join(g.fake, "bin", name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	g.says(body)
	for k, v := range map[string]string{
		"GITHUB_STEP_SUMMARY": filepath.Join(g.fake, "summary"),
		"INPUT_HEAD":          approvedCommit, "INPUT_PR": "o/r#7", "INPUT_DIGEST": approvedDigest, "INPUT_MERGE_METHOD": method,
		"INPUT_WORKING_DIRECTORY": ".", "INPUT_COMMENT_AUTHOR": "",
	} {
		g.env[k] = v
	}
	if sleep, err := exec.LookPath("sleep"); err == nil {
		g.env["REAL_SLEEP"] = sleep
	}
	c := &commentMerge{g, &merge{g.action}}
	c.m.answers("files", []any{file("main.tf", nil)})
	c.pulls(openPull(pullOfBoth))
	c.m.answers("rules", []any{object{"type": "pull_request"}})
	c.m.answers("put", with(result("pending"), "merge_method", method))
	c.m.answers("result", result("pending"), result("merged"))
	return c
}

// pulls sets what the pull request is before the merge, to each question in
// its order: as the job finds it, as the check of the approval finds it, and
// before and after the list of its files. An answer that is missing is the one
// before it. After the request to merge, it is merged.
func (c *commentMerge) pulls(before ...object) {
	c.t.Helper()
	list := make([]any, 0, 5)
	for i := 0; i < 4; i++ {
		list = append(list, before[min(i, len(before)-1)])
	}
	c.m.each("pull", append(list, mergedPull(pullOfBoth))...)
}

// reviewOnRecord has GitHub hold an approval of an environment for this run,
// as the other way of approving leaves one.
func (c *commentMerge) reviewOnRecord() {
	c.write("approvals.json", []any{approvalOf("approved", gateEnvironment, person(22, "second"))})
}

func (c *commentMerge) mustLeaveNothing() {
	c.t.Helper()
	c.commentGate.mustLeaveNothing()
	for _, pattern := range []string{"tfbraid-merge-approval.*", "tfbraid-github.*"} {
		if left, _ := filepath.Glob(filepath.Join(c.fake, pattern)); left != nil {
			c.t.Errorf("files that were left: %v", left)
		}
	}
	if calls := c.read("gh"); strings.Contains(calls, "/approvals") {
		c.t.Errorf("questions that a merge after a comment does not ask:\n%s", calls)
	}
}

// mustMerge: the comment was checked, and then the commit was merged, once,
// with the method.
func (c *commentMerge) mustMerge(method string) {
	c.t.Helper()
	out, code := c.ask()
	if code != 0 || out != approvedLine+"tfbraid: pull request 7 is merged at the applied commit "+approvedCommit+", as commit "+mergeCommit+"\n" {
		c.t.Errorf("exit %d\n%s", code, out)
	}
	if output := c.read("output"); output != "merged=true\nmerge-commit="+mergeCommit+"\n" {
		c.t.Errorf("outputs: %q", output)
	}
	want := `{"sha":"` + approvedCommit + `","merge_method":"` + method + `","merge_action":"direct_merge","bypass_rules":false}` + "\n\n"
	if got := c.read("request"); got != want || c.m.requests() != 1 {
		c.t.Errorf("%d requests:\n%s\nwant\n%s", c.m.requests(), got, want)
	}
	if c.read("body") != "" {
		c.t.Errorf("a comment beside a merge:\n%s", c.read("body"))
	}
	c.mustLeaveNothing()
}

// mustRefuse: nothing was asked to be merged, and the job says why with the
// word. check is what the check of the approval did before that: "approved",
// "not asked", or the word that it refused with, which the job then names.
func (c *commentMerge) mustRefuse(word, check string) {
	c.t.Helper()
	out, code := c.ask()
	c.refused(out, code, word, check)
}

func (c *commentMerge) refused(out string, code int, word, check string) {
	c.t.Helper()
	if n := c.m.requests(); n != 0 || c.read("request") != "" {
		c.t.Errorf("%d requests to merge:\n%s", n, c.read("request"))
	}
	before, last := "", out
	if i := strings.LastIndex(strings.TrimSuffix(out, "\n"), "\n"); i >= 0 {
		before, last = out[:i+1], out[i+1:]
	}
	lead := stillApplied
	if c.env["GITHUB_RUN_ATTEMPT"] != "1" {
		lead = notMerged
	}
	if code != 1 || !strings.HasPrefix(last, "::error title=tfbraid::"+lead+" ("+word+"): ") {
		c.t.Errorf("exit %d, want the refusal %s:\n%s", code, word, out)
	}
	switch check {
	case "approved":
		if before != approvedLine {
			c.t.Errorf("the check of the approval said:\n%s", before)
		}
	case "not asked":
		if before != "" || strings.Contains(c.read("gh"), asksList) {
			c.t.Errorf("the approval was asked about:\n%s\n%s", before, c.read("gh"))
		}
	default:
		if !strings.HasPrefix(before, "::error title=tfbraid::") || strings.Count(before, "\n") != 1 || refusalOf(c.t, before) != "refusal="+check+"\n" {
			c.t.Errorf("the check of the approval said, and %s was expected:\n%s", check, before)
		}
		if word == "approval" && !strings.Contains(last, " (`"+check+"` of command approval)") {
			c.t.Errorf("the refusal does not name %s:\n%s", check, last)
		}
	}
	if output := c.read("output"); output != "merged=false\nrefusal="+word+"\n" {
		c.t.Errorf("outputs: %q", output)
	}
	body := c.read("body")
	if !strings.HasPrefix(body, mergeMark+"**tfbraid: "+lead+".** ") || !strings.Contains(body, "\n\nWhy (`"+word+"`): ") || !strings.Contains(body, "\n\nWhat to do: ") {
		c.t.Errorf("the comment:\n%s", body)
	}
	if strings.Contains(out+body, "forged") || strings.Contains(out+body, "::warning::") {
		c.t.Errorf("text from outside:\n%s\n%s", out, body)
	}
	c.mustLeaveNothing()
}

// "Done when" of issue 223, over all inputs: the line that approves the apply
// alone, which is the line of every comment written before the other one
// existed, never merges. Whatever method the job has, whoever may approve
// their own change, whether or not a review of an environment is on record,
// and whatever the job is told that an earlier job found.
func TestACommentThatApprovesTheApplyAloneNeverMerges(t *testing.T) {
	t.Parallel()
	for _, body := range []string{approvalLine, approvalLine + "\r\n \t\n"} {
		for _, method := range mergeMethods {
			for _, self := range []string{"false", "true"} {
				for _, review := range []bool{false, true} {
					c := newCommentMerge(t, body, method)
					c.env["INPUT_SELF_APPROVAL"] = self
					if review {
						c.reviewOnRecord()
					}
					c.mustRefuse("apply-only", "approved")
					if t.Failed() {
						t.Fatalf("with the body %q, the method %s, self-approval %s, a review on record: %v", body, method, self, review)
					}
				}
			}
		}
	}
	// What a job before this one can hand on changes nothing: no input says
	// that a merge is approved, and the outputs of a step that came before are
	// not read.
	for name, change := range map[string]func(*commentMerge){
		"an approver from a job before": func(c *commentMerge) { c.env["INPUT_ACTOR"] = "human:reviewer" },
		"an environment":                func(c *commentMerge) { c.env["INPUT_ENVIRONMENT"] = gateEnvironment },
		"an output of a step before": func(c *commentMerge) {
			c.env["GITHUB_OUTPUT"] = filepath.Join(c.fake, "output")
			c.write("merge-method", "merge-method=squash\n")
			c.env["INPUT_APPROVAL_COMMENT"], c.env["INPUT_ABOUT"] = "true", "merge"
		},
		"the approver alone, who may approve": func(c *commentMerge) {
			c.pulls(openPull(func(p object) { pullOfBoth(p); p["user"] = person(reviewer, "reviewer") }))
			c.env["INPUT_SELF_APPROVAL"] = "true"
		},
		"a pull request that could be merged at once": func(c *commentMerge) { c.m.answers("put", result("merged")) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCommentMerge(t, approvalLine, "squash")
			change(c)
			c.mustRefuse("apply-only", "approved")
		})
	}
	// A second attempt of the run stops before the approval is asked about,
	// as for every merge.
	c := newCommentMerge(t, approvalLine, "squash")
	c.env["GITHUB_RUN_ATTEMPT"] = "2"
	c.mustRefuse("again", "not asked")

	// And the check itself, in the job that applies: its outputs name no
	// method, whichever one the workflow merges with.
	for _, method := range append([]string{""}, mergeMethods...) {
		g := newCommentGate(t)
		g.env["INPUT_MERGE_METHOD"] = method
		g.mustPass("reviewer")
		if strings.Contains(g.read("output"), "merge") {
			t.Errorf("the workflow merges with %q, and the approval of the apply alone has the outputs:\n%s", method, g.read("output"))
		}
	}
}

// The matrix of line and job: the line that approves a merge merges with its
// own method and with no other. A review of an environment that is on record
// is not asked for, and changes nothing.
func TestMergeAfterACommentThatApprovesIt(t *testing.T) {
	t.Parallel()
	for _, said := range mergeMethods {
		for _, set := range mergeMethods {
			for _, review := range []bool{false, true} {
				name := "the line with " + said + ", the job with " + set
				if review {
					name += ", a review on record"
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					c := newCommentMerge(t, mergeLine(said), set)
					if review {
						c.reviewOnRecord()
					}
					if said == set {
						c.mustMerge(set)
					} else {
						c.mustRefuse("method", "method")
					}
				})
			}
		}
	}
}

// The job asks first what the pull request is, then everything that command
// approval asks, in its order and with the token, and only then for the files
// and the rules, and to merge.
func TestMergeAsksAboutTheCommentItself(t *testing.T) {
	t.Parallel()
	c := newCommentMerge(t, mergeLine("squash"), "squash")
	c.mustMerge("squash")
	var asked []string
	for _, call := range strings.Split(strings.TrimSuffix(c.read("gh"), "\n"), "\n") {
		if !strings.HasPrefix(call, "gh token="+actionToken+" api ") {
			t.Errorf("a call without the token: %s", call)
		}
		for _, q := range []string{asksList, asksComment, asksRuns, asksArtifacts, asksZip, "/files?", "/rules/", "-X PUT", "/merge-async/", asksPushes, "repos/o/r/pulls/7"} {
			if strings.Contains(call, q) {
				asked = append(asked, q)
				break
			}
		}
	}
	const pull = "repos/o/r/pulls/7"
	want := []string{pull, asksList, asksComment, asksRuns, asksArtifacts, asksZip, pull, asksPushes, pull, "/files?", pull, "/rules/", "-X PUT"}
	if len(asked) < len(want) || strings.Join(asked[:len(want)], " ") != strings.Join(want, " ") {
		t.Errorf("the questions were\n%q\nwant them to begin with\n%q", asked, want)
	}
}

// Every check of the approval of the apply is a check of the merge: the job
// refuses where command approval would refuse now, with the word approval and
// the word of that command, and asks GitHub for no merge.
func TestMergeAfterACommentRefusesWhatTheApprovalRefuses(t *testing.T) {
	t.Parallel()
	other := strings.Repeat("e", 40)
	moved := openPull(func(p object) { pullOfBoth(p); at(p, "head")["sha"] = other })
	withReport := func(report string) func(*commentMerge) {
		return func(c *commentMerge) { c.zip = zipOf(c.t, zipEntry{planEntry, report, 0o644}) }
	}
	pushedBy := func(who object) func(*commentMerge) {
		return func(c *commentMerge) {
			c.pushes = []any{
				pushOf("push", strings.Repeat("a", 40), approvedCommit, person(pusher, "pusher")),
				pushOf("branch_creation", noCommit, strings.Repeat("a", 40), who),
			}
		}
	}
	for name, tc := range map[string]struct {
		change func(*commentMerge)
		check  string
	}{
		// The comment as it is now.
		"the comment was edited": {func(c *commentMerge) { c.comment["updated_at"] = "2026-12-27T09:05:00Z" }, "edited"},
		"the comment was edited into the line of a merge": {func(c *commentMerge) {
			at(c.event, "comment")["body"] = approvalLine
		}, "edited"},
		"the comment was edited into the line of the apply": {func(c *commentMerge) { c.comment["body"] = approvalLine }, "edited"},
		"the comment was deleted":                           {func(c *commentMerge) { c.write("comment-fail", "") }, "unavailable"},
		"the comment is of another pull request": {func(c *commentMerge) {
			c.comment["issue_url"] = "https://api.github.com/repos/o/r/issues/8"
		}, "unreadable"},
		"the comment was written through an app": {func(c *commentMerge) { c.comment["performed_via_github_app"] = object{"id": 5} }, "app"},
		"the event is an edit":                   {func(c *commentMerge) { c.event["action"] = "edited" }, "event"},
		// Its author.
		"the author is not on the list": {func(c *commentMerge) {
			c.list = object{"version": 1, "approvers": []any{object{"login": "second", "id": 22}}}
		}, "not-listed"},
		"the list is gone": {func(c *commentMerge) { c.write("list-fail", "") }, "unavailable"},
		"the list is empty": {func(c *commentMerge) {
			c.list = object{"version": 1, "approvers": []any{}}
		}, "approvers"},
		"the author is a bot":             {func(c *commentMerge) { c.writtenBy(object{"id": reviewer, "login": "reviewer", "type": "Bot"}) }, "who"},
		"the author pushed to the branch": {pushedBy(person(reviewer, "reviewer")), "self"},
		"the author started a plan of it": {func(c *commentMerge) {
			c.runs = inPages("workflow_runs", planRun(4141, person(reviewer, "reviewer"), person(pusher, "pusher")))
		}, "self"},
		"the author started the plan again": {func(c *commentMerge) {
			c.runs = inPages("workflow_runs", planRun(4141, person(pusher, "pusher"), person(reviewer, "reviewer")))
		}, "self"},
		"the author opened the pull request": {func(c *commentMerge) {
			c.pulls(openPull(func(p object) { pullOfBoth(p); p["user"] = person(reviewer, "reviewer") }))
		}, "self"},
		"nobody says who pushed": {func(c *commentMerge) { c.pushes = []any{} }, "pushes-incomplete"},
		// The plan that it names.
		"the digest is of another plan": {withReport(strings.Replace(planReport(approvedCommit), approvedDigest, "sha256:"+strings.Repeat("0", 64), 1)), "digest"},
		"the plan is of another commit": {withReport(planReport(other)), "plan-report"},
		"the plan was started again": {func(c *commentMerge) {
			run := planRun(4141, person(pusher, "pusher"), person(restarter, "restarter"))
			run["status"] = "in_progress"
			c.runs = inPages("workflow_runs", run)
		}, "running"},
		"the plan is gone": {func(c *commentMerge) { c.artifacts = inPages("artifacts") }, "no-plan"},
		// The pull request, when the check asks: something was pushed after the
		// job looked first, or it was closed, or pointed elsewhere.
		"a push while the job ran": {func(c *commentMerge) { c.pulls(openPull(pullOfBoth), moved) }, "moved"},
		"closed while the job ran": {func(c *commentMerge) {
			c.pulls(openPull(pullOfBoth), openPull(func(p object) { pullOfBoth(p); p["state"] = "closed" }))
		}, "closed"},
		// What the job is given for the check.
		"no workflow of the plan":   {func(c *commentMerge) { c.env["INPUT_PLAN_WORKFLOW"] = "" }, "input"},
		"self-approval as a word":   {func(c *commentMerge) { c.env["INPUT_SELF_APPROVAL"] = "yes" }, "input"},
		"GitHub does not answer it": {func(c *commentMerge) { c.write("runs-fail", "") }, "unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCommentMerge(t, mergeLine("squash"), "squash")
			tc.change(c)
			c.mustRefuse("approval", tc.check)
		})
	}

	// A comment in another form than the two lines is no approval at all, so
	// nothing was applied by this run either: the job refuses as well.
	for name, body := range map[string]string{
		"text after the line":      mergeLine("squash") + " please",
		"other letters":            approvalLine + " And Merge With Method squash",
		"a method not of the list": mergeLine("fast-forward"),
		"in a block":               "```\n" + mergeLine("squash") + "\n```",
		"in a quote":               "> " + mergeLine("squash"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCommentMerge(t, body, "squash")
			c.mustRefuse("approval", "form")
		})
	}

	// Who approves their own change does so only where the workflow says that
	// one person works alone, as for the apply.
	t.Run("the author pushed, and may approve alone", func(t *testing.T) {
		t.Parallel()
		c := newCommentMerge(t, mergeLine("squash"), "squash")
		pushedBy(person(reviewer, "reviewer"))(c)
		c.env["INPUT_SELF_APPROVAL"] = "true"
		c.mustMerge("squash")
	})
}

// A comment that approves the merge takes none of the checks of a merge away:
// each of them refuses after the line of a merge as it does after the review
// of an environment, with its own word, and GitHub is asked for no merge. The
// approval of a comment is asked about resources as well, and its plan shows
// no file that decides about later runs.
func TestMergeAfterACommentKeepsEveryCheckOfAMerge(t *testing.T) {
	t.Parallel()
	other := strings.Repeat("e", 40)
	pull := func(change func(object)) object {
		return openPull(func(p object) {
			pullOfBoth(p)
			if change != nil {
				change(p)
			}
		})
	}
	// As the job finds it first, before it asks about the approval.
	first := func(change func(object)) func(*commentMerge) {
		return func(c *commentMerge) { c.pulls(pull(change)) }
	}
	files := func(list ...any) func(*commentMerge) {
		return func(c *commentMerge) {
			c.pulls(pull(func(p object) { p["changed_files"] = len(list) }))
			c.m.answers("files", list)
		}
	}
	moved := pull(func(p object) { at(p, "head")["sha"] = other })
	// Two pages of files, of which the second has one.
	pages := func(c *commentMerge, last object, then ...object) {
		many := pull(func(p object) { p["changed_files"] = 101 })
		c.pulls(append([]object{many, many, many}, then...)...)
		page := make([]any, 100)
		for i := range page {
			page[i] = file("modules/"+strconv.Itoa(i)+".tf", nil)
		}
		c.m.each("files", page, []any{last})
	}
	const (
		workflows  = "files in `.github/`, which say what GitHub Actions runs"
		codeowners = "a `CODEOWNERS` file, which says who has to review"
		settings   = "files in `.tfbraid/`, which say what tfbraid checks by"
	)
	for name, tc := range map[string]struct {
		change func(*commentMerge)
		// word is the refusal of the job, and check what the check of the
		// approval did before it: "approved", or "not asked".
		word, check string
		// says is what the comment of the refusal has as well.
		says string
	}{
		// The pull request, as the job finds it.
		"closed":                      {first(func(p object) { p["state"] = "closed" }), "closed", "not asked", ""},
		"a draft":                     {first(func(p object) { p["draft"] = true }), "draft", "not asked", ""},
		"in a stack":                  {first(func(p object) { p["stack"] = object{"id": 1} }), "stack", "not asked", ""},
		"of a fork":                   {first(func(p object) { at(p, "head", "repo")["id"] = 100 }), "fork", "not asked", ""},
		"of a fork that is gone":      {first(func(p object) { at(p, "head")["repo"] = nil }), "fork", "not asked", ""},
		"for another branch":          {first(func(p object) { at(p, "base")["ref"] = "release" }), "base", "not asked", ""},
		"for the branch of a fork":    {first(func(p object) { at(p, "base", "repo")["id"] = 100 }), "base", "not asked", ""},
		"with a later commit":         {first(func(p object) { at(p, "head")["sha"] = other }), "moved", "not asked", ""},
		"that GitHub does not give":   {func(c *commentMerge) { c.m.each("pull", failing{object{"message": "forged"}}) }, "unreadable", "not asked", ""},
		"in a form that is not known": {func(c *commentMerge) { c.m.each("pull", "forged") }, "unreadable", "not asked", ""},
		"of another number":           {first(func(p object) { p["number"] = 8 }), "unreadable", "not asked", ""},
		// A second attempt of the run.
		"a second attempt": {func(c *commentMerge) { c.env["GITHUB_RUN_ATTEMPT"] = "2" }, "again", "not asked", ""},
		// Files that decide about later runs. The comment of a plan shows no
		// line of a merge for such a commit, so this line was written by hand.
		"a merge line written by hand for a commit that changes .github/": {files(file("main.tf", nil), file(".github/workflows/apply.yml", nil)), "control-files", "approved", workflows},
		"only a file in .github/":             {files(file(".github/dependabot.yml", nil)), "control-files", "approved", workflows},
		".GitHub/ in other letters":           {files(file(".GitHub/workflows/apply.yml", nil)), "control-files", "approved", workflows},
		"a file in .tfbraid/":                 {files(file(".tfbraid/approvers.json", nil)), "control-files", "approved", settings},
		"the settings of tfbraid":             {files(file(".tfbraid/config.yaml", nil)), "control-files", "approved", settings},
		"a file that was in .tfbraid/ before": {files(file("old.json", func(f object) { f["status"], f["previous_filename"] = "renamed", ".tfbraid/approvers.json" })), "control-files", "approved", settings},
		"a file of .github/ that is removed":  {files(file(".github/workflows/plan.yml", func(f object) { f["status"] = "removed"; delete(f, "contents_url") })), "control-files", "approved", workflows},
		"CODEOWNERS":                          {files(file("CODEOWNERS", nil)), "control-files", "approved", codeowners},
		"docs/CODEOWNERS":                     {files(file("docs/CODEOWNERS", nil)), "control-files", "approved", codeowners},
		".github/CODEOWNERS":                  {files(file(".github/CODEOWNERS", nil)), "control-files", "approved", codeowners},
		"all three kinds":                     {files(file(".github/x", nil), file("CODEOWNERS", nil), file(".tfbraid/x", nil)), "control-files", "approved", workflows + "; " + codeowners + "; " + settings},
		"such a file on the second page":      {func(c *commentMerge) { pages(c, file(".github/workflows/apply.yml", nil)) }, "control-files", "approved", workflows},
		// The list of the files.
		"files that GitHub does not give":       {func(c *commentMerge) { c.m.answers("files", failing{object{"message": "forged"}}) }, "unreadable", "approved", "whole list of the files"},
		"files in a form that is not known":     {func(c *commentMerge) { c.m.answers("files", "forged") }, "unreadable", "approved", "whole list of the files"},
		"fewer files than the pull request has": {func(c *commentMerge) { c.pulls(pull(func(p object) { p["changed_files"] = 2 })) }, "unreadable", "approved", "whole list of the files"},
		"3000 files":                            {func(c *commentMerge) { c.pulls(pull(func(p object) { p["changed_files"] = 3000 })) }, "unreadable", "approved", "whole list of the files"},
		"a file of another commit": {files(file("main.tf", func(f object) {
			f["contents_url"] = "https://api.github.com/repos/o/r/contents/main.tf?ref=" + other
		})), "unreadable", "approved", "whole list of the files"},
		// A push while the job runs: after the check of the approval, which saw
		// the approved commit, and before or while the files are listed.
		"the head moved after the check":             {func(c *commentMerge) { c.pulls(pull(nil), pull(nil), moved) }, "unreadable", "approved", "whole list of the files"},
		"the head moved while the files were listed": {func(c *commentMerge) { c.pulls(pull(nil), pull(nil), pull(nil), moved) }, "unreadable", "approved", "whole list of the files"},
		"the head moved between two pages of files": {func(c *commentMerge) {
			pages(c, file("last.tf", func(f object) {
				f["contents_url"] = "https://api.github.com/repos/o/r/contents/last.tf?ref=" + other
			}))
		}, "unreadable", "approved", "whole list of the files"},
		"the head moved after the last page": {func(c *commentMerge) {
			pages(c, file("last.tf", nil), pull(func(p object) { p["changed_files"] = 101; at(p, "head")["sha"] = other }))
		}, "unreadable", "approved", "whole list of the files"},
		"a file more after the last page": {func(c *commentMerge) {
			pages(c, file("last.tf", nil), pull(func(p object) { p["changed_files"] = 102 }))
		}, "unreadable", "approved", "whole list of the files"},
		// The rules of the branch.
		"a merge queue": {func(c *commentMerge) {
			c.m.answers("rules", []any{object{"type": "pull_request"}, object{"type": "merge_queue"}})
		}, "queue", "approved", "has a merge queue"},
		"rules that GitHub does not give":   {func(c *commentMerge) { c.m.answers("rules", failing{object{"message": "forged"}}) }, "unreadable", "approved", "which rules `main` has"},
		"rules in a form that is not known": {func(c *commentMerge) { c.m.answers("rules", object{"type": "merge_queue"}) }, "unreadable", "approved", "which rules `main` has"},
		"a full page of rules": {func(c *commentMerge) {
			rules := make([]any, 100)
			for i := range rules {
				rules[i] = object{"type": "pull_request"}
			}
			c.m.answers("rules", rules)
		}, "unreadable", "approved", "which rules `main` has"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCommentMerge(t, mergeLine("squash"), "squash")
			tc.change(c)
			c.mustRefuse(tc.word, tc.check)
			if body := c.read("body"); !strings.Contains(body, tc.says) {
				t.Errorf("the comment lacks %q:\n%s", tc.says, body)
			}
			// Nothing above is a refusal of the approval: the same job merges
			// when the check of the merge is not in its way.
			if strings.Contains(c.read("output"), "refusal=approval") || strings.Contains(c.read("output"), "refusal=apply-only") {
				t.Errorf("outputs: %q", c.read("output"))
			}
		})
	}
	// Two pages of files of which none decides about later runs are merged.
	c := newCommentMerge(t, mergeLine("squash"), "squash")
	pages(c, file("last.tf", nil))
	c.mustMerge("squash")
	// And with self-approval, which is about who approves and no more.
	c = newCommentMerge(t, mergeLine("squash"), "squash")
	c.env["INPUT_SELF_APPROVAL"] = "true"
	files(file(".github/workflows/apply.yml", nil))(c)
	c.mustRefuse("control-files", "approved")
}

// What is merged is what the comment names and what was applied: the commit,
// the plan digest, and the pull request of the job are those of the comment.
func TestMergeAfterACommentIsOfWhatWasApproved(t *testing.T) {
	t.Parallel()
	other := strings.Repeat("e", 40)
	t.Run("a push before the job, which is after the comment", func(t *testing.T) {
		t.Parallel()
		c := newCommentMerge(t, mergeLine("squash"), "squash")
		c.pulls(openPull(func(p object) { pullOfBoth(p); at(p, "head")["sha"] = other }))
		c.mustRefuse("moved", "not asked")
	})
	t.Run("another digest was applied", func(t *testing.T) {
		t.Parallel()
		c := newCommentMerge(t, mergeLine("squash"), "squash")
		c.env["INPUT_DIGEST"] = "sha256:" + strings.Repeat("0", 64)
		c.mustRefuse("approval", "approved")
		if out, _ := c.read("summary"), 0; !strings.Contains(out, "approves another plan digest") {
			t.Errorf("the summary:\n%s", out)
		}
	})
	// The job is told of another commit, and the pull request has that commit
	// when the job looks, and the commit of the comment when the check looks.
	t.Run("another commit was applied", func(t *testing.T) {
		t.Parallel()
		c := newCommentMerge(t, mergeLine("squash"), "squash")
		c.env["INPUT_HEAD"] = other
		c.pulls(openPull(func(p object) { pullOfBoth(p); at(p, "head")["sha"] = other }), openPull(pullOfBoth))
		out, code := c.ask()
		if code != 1 || c.m.requests() != 0 || c.read("output") != "merged=false\nrefusal=approval\n" || !strings.Contains(out, "approves another commit than `"+other+"`") {
			t.Errorf("exit %d, %d requests, outputs %q\n%s", code, c.m.requests(), c.read("output"), out)
		}
	})
	t.Run("the job names another pull request", func(t *testing.T) {
		t.Parallel()
		c := newCommentMerge(t, mergeLine("squash"), "squash")
		at(c.event, "issue")["number"] = 8
		c.mustRefuse("approval", "not asked")
	})
	for name, digest := range map[string]string{"no digest": "", "a digest without its kind": approvedDigest[7:], "a short digest": approvedDigest[:40]} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCommentMerge(t, mergeLine("squash"), "squash")
			c.env["INPUT_DIGEST"] = digest
			if out, code := c.ask(); code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::set digest to the plan digest that was applied") || c.read("gh") != "" || c.read("output") != "" {
				t.Errorf("exit %d, gh %q, outputs %q\n%s", code, c.read("gh"), c.read("output"), out)
			}
		})
	}
}

// Each run answers the comment that started it, and reads no other comment:
// that is the rule of the approval of an apply, and the merge has the same.
// Of two comments that disagree, the run of the one that approves a merge
// merges, and the run of the other does not, in either order. What takes an
// approval back is an edit or the deletion of its comment.
func TestMergeIsOfTheCommentOfItsRun(t *testing.T) {
	t.Parallel()
	for _, order := range [][]string{{mergeLine("squash"), approvalLine}, {approvalLine, mergeLine("squash")}} {
		for i, body := range order {
			c := newCommentMerge(t, body, "squash")
			// The other comment is there as well, under another ID, and nothing
			// asks for it.
			c.write("other-comment", object{"id": 5151 + i, "body": order[1-i], "user": person(22, "second")})
			if body == approvalLine {
				c.mustRefuse("apply-only", "approved")
			} else {
				c.mustMerge("squash")
			}
			for _, call := range strings.Split(c.read("gh"), "\n") {
				if strings.Contains(call, "/comments") && !strings.Contains(call, "issues/comments/5150") && !strings.Contains(call, "issues/7/comments") && !strings.Contains(call, "body=@-") {
					t.Errorf("another comment was asked for: %s", call)
				}
			}
		}
	}
}

// Whatever keeps the check of the approval from an answer is a refusal, and
// an answer in another form than the check gives is none.
func TestMergeAfterACommentFailsClosed(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"unzip", "wc", "mktemp"} {
		for how, script := range map[string]string{"succeeds with nothing": "exit 0", "cannot run": "exit 127"} {
			t.Run(tool+" "+how, func(t *testing.T) {
				t.Parallel()
				c := newCommentMerge(t, mergeLine("squash"), "squash")
				if err := os.WriteFile(filepath.Join(c.fake, "bin", tool), []byte("#!/bin/bash\n"+script+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				out, code := c.ask()
				if code == 0 || c.m.requests() != 0 || strings.Contains(c.read("output"), "merged=true") {
					t.Errorf("exit %d, %d requests, outputs %q\n%s", code, c.m.requests(), c.read("output"), out)
				}
			})
		}
	}
	// The check is a script of the action. One that says yes without the
	// outputs of an approval, or with others, is no approval of a merge.
	for name, outputs := range map[string]string{
		"nothing":                      "",
		"only the method":              "merge-method=squash\n",
		"no approver":                  "commit=" + approvedCommit + "\ndigest=" + approvedDigest + "\nmerge-method=squash\n",
		"an approver that is no login": "approver=a reviewer\ncommit=" + approvedCommit + "\ndigest=" + approvedDigest + "\nmerge-method=squash\n",
		"another order":                "approver=reviewer\ndigest=" + approvedDigest + "\ncommit=" + approvedCommit + "\nmerge-method=squash\n",
		"a refusal beside them":        "approver=reviewer\ncommit=" + approvedCommit + "\ndigest=" + approvedDigest + "\nmerge-method=squash\nrefusal=error\n",
		"another method":               "approver=reviewer\ncommit=" + approvedCommit + "\ndigest=" + approvedDigest + "\nmerge-method=rebase\n",
		"a method that is none":        "approver=reviewer\ncommit=" + approvedCommit + "\ndigest=" + approvedDigest + "\nmerge-method=octopus\n",
		"the method twice":             "approver=reviewer\ncommit=" + approvedCommit + "\ndigest=" + approvedDigest + "\nmerge-method=rebase\nmerge-method=squash\n",
		"a line that has no end":       "approver=reviewer\ncommit=" + approvedCommit + "\ndigest=" + approvedDigest + "\nmerge-method=squash",
		"an approver with a break":     "approver=reviewer\n\ncommit=" + approvedCommit + "\ndigest=" + approvedDigest + "\nmerge-method=squash\n",
		"the method with a space":      "approver=reviewer\ncommit=" + approvedCommit + "\ndigest=" + approvedDigest + "\nmerge-method=squash \n",
		"the method under a prefix":    "approver=reviewer\ncommit=" + approvedCommit + "\ndigest=" + approvedDigest + "\nx-merge-method=squash\n",
	} {
		t.Run("a check that leaves "+name, func(t *testing.T) {
			t.Parallel()
			c := newCommentMerge(t, mergeLine("squash"), "squash")
			// The scripts as they are, but for the one that checks.
			dir := filepath.Join(c.fake, "action")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"merge.sh", "shared.sh", "github.sh"} {
				text, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, name), text, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			c.write("check-outputs", outputs)
			if err := os.WriteFile(filepath.Join(dir, "approval.sh"), []byte("#!/usr/bin/env bash\ncat \"$FAKE/check-outputs\" >>\"$GITHUB_OUTPUT\"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			c.script = filepath.Join(dir, "merge.sh")
			out, code := c.ask()
			if code != 1 || c.m.requests() != 0 || !strings.HasPrefix(c.read("output"), "merged=false\nrefusal=") {
				t.Errorf("exit %d, %d requests, outputs %q\n%s", code, c.m.requests(), c.read("output"), out)
			}
		})
	}
}

// The answer of the check is in a file of the step. Where the job has no place
// for it, where the file is gone or is none when the check has ended, and
// where it cannot be removed, the step has the outputs of a refusal, one error
// of its own in the log, and nothing that a shell or a program says; and it
// asks for no merge.
func TestMergeAfterACommentNeedsThePlaceOfTheAnswer(t *testing.T) {
	t.Parallel()
	mustRefuseCleanly := func(t *testing.T, c *commentMerge, check string) {
		t.Helper()
		out, code := c.ask()
		before, last, _ := strings.Cut(out, "::error title=tfbraid::"+stillApplied)
		if code != 1 || before != check || !strings.HasPrefix(last, " (approval): ") || strings.Count(last, "\n") != 1 {
			t.Errorf("exit %d\n%s", code, out)
		}
		if output := c.read("output"); output != "merged=false\nrefusal=approval\n" {
			t.Errorf("outputs: %q", output)
		}
		if c.m.requests() != 0 || c.read("request") != "" {
			t.Errorf("%d requests to merge", c.m.requests())
		}
	}
	for name, change := range map[string]func(*commentMerge){
		"no RUNNER_TEMP":               func(c *commentMerge) { delete(c.env, "RUNNER_TEMP") },
		"an empty RUNNER_TEMP":         func(c *commentMerge) { c.env["RUNNER_TEMP"] = "" },
		"a RUNNER_TEMP that is a file": func(c *commentMerge) { c.env["RUNNER_TEMP"] = filepath.Join(c.fake, "summary") },
		"a RUNNER_TEMP that is not there": func(c *commentMerge) {
			c.env["RUNNER_TEMP"] = filepath.Join(c.fake, "nowhere")
		},
		"a RUNNER_TEMP that cannot be written to": func(c *commentMerge) {
			if os.Geteuid() == 0 {
				c.t.Skip("root can write to every directory")
			}
			c.env["RUNNER_TEMP"] = filepath.Join(c.fake, "closed")
			if err := os.Mkdir(c.env["RUNNER_TEMP"], 0o500); err != nil {
				c.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCommentMerge(t, mergeLine("squash"), "squash")
			c.write("summary", "")
			change(c)
			mustRefuseCleanly(t, c, "")
			if !strings.Contains(c.read("summary"), "(RUNNER_TEMP)") || strings.Contains(c.read("gh"), asksList) {
				t.Errorf("the summary:\n%s\nthe calls:\n%s", c.read("summary"), c.read("gh"))
			}
		})
	}
	// After a review the job has no check, and every question of its own needs
	// the place: without it nothing is asked, and nothing is merged. The
	// refusal names the place, and not an answer of GitHub.
	for name, temp := range map[string]func(*merge){
		"no RUNNER_TEMP":                  func(m *merge) { delete(m.env, "RUNNER_TEMP") },
		"an empty RUNNER_TEMP":            func(m *merge) { m.env["RUNNER_TEMP"] = "" },
		"a RUNNER_TEMP that is a file":    func(m *merge) { m.env["RUNNER_TEMP"] = m.env["GITHUB_OUTPUT"] },
		"a RUNNER_TEMP that is not there": func(m *merge) { m.env["RUNNER_TEMP"] = filepath.Join(m.fake, "nowhere") },
		"a RUNNER_TEMP that cannot be written to": func(m *merge) {
			if os.Geteuid() == 0 {
				m.t.Skip("root can write to every directory")
			}
			m.env["RUNNER_TEMP"] = filepath.Join(m.fake, "closed")
			if err := os.Mkdir(m.env["RUNNER_TEMP"], 0o500); err != nil {
				m.t.Fatal(err)
			}
		},
	} {
		for _, event := range []string{"workflow_run", "workflow_dispatch"} {
			t.Run(name+", after a review, on "+event, func(t *testing.T) {
				t.Parallel()
				m := newMerge(t)
				m.env["GITHUB_EVENT_NAME"] = event
				temp(m)
				out, code := m.run()
				if code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::"+stillApplied+" (unreadable): this job has no place for what GitHub answers (RUNNER_TEMP), ") || strings.Count(out, "\n") != 1 || strings.Contains(out, "GitHub did not say") {
					t.Errorf("exit %d\n%s", code, out)
				}
				if m.read("output") != "merged=false\nrefusal=unreadable\n" || m.requests() != 0 || strings.Contains(m.read("gh"), "repos/o/r/pulls/7\n") {
					t.Errorf("outputs %q, calls:\n%s", m.read("output"), m.read("gh"))
				}
				if body := m.read("body"); !strings.Contains(body, "\n\nWhy (`unreadable`): this job has no place for what GitHub answers (RUNNER_TEMP), ") {
					t.Errorf("the comment:\n%s", body)
				}
			})
		}
	}
	// The check as a script that says yes, and does something to the file of
	// its answer, or leaves one that cannot be removed.
	const yes = "printf 'approver=reviewer\\ncommit=%s\\ndigest=%s\\nmerge-method=squash\\n' " + approvedCommit + " " + approvedDigest + ` >>"$GITHUB_OUTPUT"` + "\n"
	for name, tc := range map[string]struct {
		check string
		// stays: the job cannot remove what is there, and says so.
		stays bool
	}{
		"removes the file":                     {yes + `rm -f "$GITHUB_OUTPUT"` + "\n", false},
		"puts a directory in its place":        {yes + `rm -f "$GITHUB_OUTPUT"; mkdir "$GITHUB_OUTPUT"` + "\n", true},
		"puts a link to nothing in its place":  {yes + `rm -f "$GITHUB_OUTPUT"; ln -s "$FAKE/nowhere" "$GITHUB_OUTPUT"` + "\n", false},
		"leaves a file that cannot be removed": {yes + `echo "$GITHUB_OUTPUT" >"$FAKE/stays"` + "\n", true},
	} {
		t.Run("a check that "+name, func(t *testing.T) {
			t.Parallel()
			c := newCommentMerge(t, mergeLine("squash"), "squash")
			dir := filepath.Join(c.fake, "action")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"merge.sh", "shared.sh", "github.sh"} {
				text, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, name), text, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "approval.sh"), []byte("#!/usr/bin/env bash\n"+tc.check), 0o700); err != nil {
				t.Fatal(err)
			}
			// rm fails for the file that the check named, and for no other.
			rm, err := exec.LookPath("rm")
			if err != nil {
				t.Skip("rm is not installed")
			}
			failing := "#!/usr/bin/env bash\nfor f in \"$@\"; do if [ -e \"$FAKE/stays\" ] && [ \"$f\" = \"$(cat \"$FAKE/stays\")\" ]; then echo forged >&2; exit 1; fi; done\nexec " + rm + " \"$@\"\n"
			if err := os.WriteFile(filepath.Join(c.fake, "bin", "rm"), []byte(failing), 0o700); err != nil {
				t.Fatal(err)
			}
			c.script = filepath.Join(dir, "merge.sh")
			mustRefuseCleanly(t, c, "")
			if tc.stays != strings.Contains(c.read("summary"), "could not remove the file") {
				t.Errorf("the summary:\n%s", c.read("summary"))
			}
			if left, _ := filepath.Glob(filepath.Join(c.fake, "tfbraid-merge-approval.*")); (left != nil) != tc.stays {
				t.Errorf("files that were left: %v", left)
			}
		})
	}
}

// The check gets the token as a step does, and gives it to gh alone.
func TestMergeAfterACommentGivesTheTokenToGhAlone(t *testing.T) {
	t.Parallel()
	c := newCommentMerge(t, mergeLine("squash"), "squash")
	c.wrapTools("jq", "unzip", "head", "wc", "tail", "cut", "mktemp", "rm")
	c.mustMerge("squash")
	if got := c.read("tool-env"); got != "" {
		t.Errorf("programs that were given the token:\n%s", got)
	}
}

// After a review of an environment nothing is read of a comment, and what
// belongs to the check of one is refused, so that it does not look as if it
// were compared. A merge there is as it was. On an event that the command does
// not take, these inputs change nothing: it refuses with the word event.
func TestMergeAfterAReviewTakesNothingOfAComment(t *testing.T) {
	t.Parallel()
	for name, set := range map[string][2]string{
		"a digest":               {"INPUT_DIGEST", approvedDigest},
		"the workflow of a plan": {"INPUT_PLAN_WORKFLOW", "tfbraid-plan.yml"},
		"self-approval":          {"INPUT_SELF_APPROVAL", "true"},
	} {
		for _, event := range []string{"workflow_run", "workflow_dispatch"} {
			t.Run(name+" on "+event, func(t *testing.T) {
				t.Parallel()
				m := newMerge(t)
				m.env[set[0]], m.env["GITHUB_EVENT_NAME"] = set[1], event
				out, code := m.run()
				if code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::digest, plan-workflow, and self-approval are for a merge after an approval by a comment") || m.read("gh") != "" || m.read("output") != "" {
					t.Errorf("exit %d, gh %q, outputs %q\n%s", code, m.read("gh"), m.read("output"), out)
				}
			})
		}
		for _, event := range []string{"", "pull_request_review", "issue_comment "} {
			t.Run(name+" on "+event, func(t *testing.T) {
				t.Parallel()
				m := newMerge(t)
				m.env[set[0]], m.env["GITHUB_EVENT_NAME"] = set[1], event
				out, code := m.run()
				if code != 1 || !strings.Contains(out, " (event): ") || m.read("gh") != "" || m.read("output") != "merged=false\nrefusal=event\n" {
					t.Errorf("exit %d, gh %q, outputs %q\n%s", code, m.read("gh"), m.read("output"), out)
				}
			})
		}
	}
	for _, event := range []string{"workflow_run", "workflow_dispatch"} {
		m := newMerge(t)
		m.env["GITHUB_EVENT_NAME"], m.env["INPUT_SELF_APPROVAL"] = event, "false"
		m.mustMerge()
		if calls := m.read("gh"); strings.Contains(calls, "/comments/") || strings.Contains(calls, "approvers") {
			t.Errorf("on %s the job asked about a comment:\n%s", event, calls)
		}
	}
}

// stoppedWhileItChecked is what the job says when the runner stops it while
// the check of the approval runs.
const stoppedWhileItChecked = "::error title=tfbraid::" + stillApplied + " (error): this job was told to end while it asked GitHub whether the comment approves the merge, and it asked for no merge. " + isReserved + " Look at the pull request: if it is to be merged, a person merges it.\n"

// mustBeStopped: the step has the outputs of a refusal and the code of the
// signal, asked for no merge and wrote no comment, and left no file.
func (c *commentMerge) mustBeStopped(out string, code, want int) {
	c.t.Helper()
	if code != want || !strings.HasSuffix(out, stoppedWhileItChecked) || strings.Count(out, "\n") > 2 {
		c.t.Errorf("exit %d, want %d\n%s", code, want, out)
	}
	if output := c.read("output"); output != "merged=false\nrefusal=error\n" {
		c.t.Errorf("outputs: %q", output)
	}
	if c.m.requests() != 0 || c.read("request") != "" || c.read("body") != "" {
		c.t.Errorf("%d requests to merge, and the comment %q", c.m.requests(), c.read("body"))
	}
	c.mustLeaveNothing()
}

// A runner that ends a step sends it a signal, where a run is cancelled or its
// time is over. While the job waits for the check of the approval, which is a
// process of its own, it ends that check, and the check ends its call to
// GitHub: nothing goes on behind the step. The step has the outputs of a
// refusal, with the word error and the code of the signal, leaves no file, and
// asks for no merge.
func TestMergeThatIsStoppedWhileItChecksTheApprovalEndsTheCheck(t *testing.T) {
	for name, sig := range map[string]struct {
		sig  syscall.Signal
		code int
	}{"TERM": {syscall.SIGTERM, 143}, "INT": {syscall.SIGINT, 130}} {
		for at, part := range map[string]string{"at the list": asksList, "at the comment": asksComment, "at the plan": asksZip, "at who pushed": asksPushes} {
			for _, deaf := range []bool{false, true} {
				t.Run(name+" "+at+map[bool]string{false: "", true: ", and gh does not listen"}[deaf], func(t *testing.T) {
					t.Parallel()
					c := newCommentMerge(t, mergeLine("squash"), "squash")
					// The sleep of the machine: the call that hangs is one.
					if err := os.Remove(filepath.Join(c.fake, "bin", "sleep")); err != nil {
						t.Fatal(err)
					}
					c.hangsAt(part)
					if deaf {
						c.write("deaf", "")
					}
					c.writeAnswers()
					out, code := c.mustEndSoon(func() (string, int) { return c.stepStoppedBy("merge", sig.sig) })
					c.mustBeStopped(out, code, sig.code)
					// The check said that it was stopped, and the job after it.
					if out != endedWithoutAnswer+stoppedWhileItChecked {
						t.Errorf("the log:\n%s", out)
					}
				})
			}
		}
	}
}

// A step whose log is closed has nobody who reads what it says: a write to it
// fails, or ends the process that writes. Stopped there while the check of
// the approval runs, the job has the outputs of a refusal all the same, since
// it writes them before it says anything, and it asks for no merge and leaves
// no file and no call behind.
func TestMergeThatIsStoppedWithoutALogHasTheOutputs(t *testing.T) {
	for name, sig := range map[string]syscall.Signal{"TERM": syscall.SIGTERM, "INT": syscall.SIGINT} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCommentMerge(t, mergeLine("squash"), "squash")
			// The sleep of the machine: the call that hangs is one.
			if err := os.Remove(filepath.Join(c.fake, "bin", "sleep")); err != nil {
				t.Fatal(err)
			}
			c.hangsAt(asksList)
			c.writeAnswers()
			cmd := c.asTheRunner("merge")
			log, into, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			cmd.Stdout, cmd.Stderr = into, into
			err = cmd.Start()
			into.Close()
			if err != nil {
				t.Fatal(err)
			}
			for start := time.Now(); c.read("hung-pids") == ""; time.Sleep(50 * time.Millisecond) {
				if time.Since(start) > 30*time.Second {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
					t.Fatal("no call hung")
				}
			}
			// Nobody reads the log from here on.
			log.Close()
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			ended := make(chan error, 1)
			go func() { ended <- cmd.Wait() }()
			select {
			case err = <-ended:
			case <-time.After(30 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("the job did not end: %v", <-ended)
			}
			// By its own code or by the write that failed: it is not a success.
			if err == nil {
				t.Error("the step ended as a success")
			}
			if output := c.read("output"); output != "merged=false\nrefusal=error\n" {
				t.Errorf("the job ended with %v, outputs: %q", err, output)
			}
			if c.m.requests() != 0 || c.read("request") != "" || c.read("body") != "" {
				t.Errorf("%d requests to merge, and the comment %q", c.m.requests(), c.read("body"))
			}
			c.mustLeaveNothing()
			for _, hung := range strings.Fields(c.read("hung-pids")) {
				if n, err := strconv.Atoi(hung); err == nil && syscall.Kill(n, 0) == nil {
					t.Errorf("a call of the check still runs, as process %d", n)
					_ = syscall.Kill(n, syscall.SIGKILL)
				}
			}
		})
	}
}

// The check runs beside the job, and what it says is in the log of the step
// all the same: its lines, and what a shell or a program says on its errors.
func TestMergeShowsWhatTheCheckSays(t *testing.T) {
	t.Parallel()
	c := newCommentMerge(t, mergeLine("squash"), "squash")
	dir := filepath.Join(c.fake, "action")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"merge.sh", "shared.sh", "github.sh"} {
		text, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), text, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	check := "#!/usr/bin/env bash\necho 'a line of the check'\necho 'an error of the check' >&2\nif { : >&8; } 2>/dev/null; then echo 'has the number 8'; fi\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "approval.sh"), []byte(check), 0o700); err != nil {
		t.Fatal(err)
	}
	c.script = filepath.Join(dir, "merge.sh")
	out, code := c.ask()
	if code != 1 || !strings.HasPrefix(out, "a line of the check\nan error of the check\n::error title=tfbraid::"+stillApplied+" (approval): ") || c.m.requests() != 0 {
		t.Errorf("exit %d\n%s", code, out)
	}
}

// The signal can come when the job has just started the check and has not
// noted which process it is, and when the check has ended and its answer is
// not read yet. The check is ended all the same, an answer that approves is
// not taken, and nothing is merged. It can also come before there is a check:
// before the file for its answer is made, and when the file is there. The
// step has the outputs of a refusal then as well, and the file is not left.
func TestMergeThatIsStoppedAroundTheCheckMergesNothing(t *testing.T) {
	for sig, want := range map[string]int{"TERM": 143, "INT": 130} {
		for name, line := range map[string]string{
			"before the file of the answer is made":                 "found=$(mktemp",
			"when the file of the answer is made, before the check": "check() {",
		} {
			t.Run(sig+", "+name, func(t *testing.T) {
				t.Parallel()
				c := newCommentMerge(t, mergeLine("squash"), "squash")
				c.writeAnswers()
				out, code := c.stoppedAt(line, 1, sig)
				c.mustBeStopped(out, code, want)
				if out != stoppedWhileItChecked || strings.Contains(c.read("gh"), asksList) {
					t.Errorf("the log:\n%s\nthe calls:\n%s", out, c.read("gh"))
				}
			})
		}
		t.Run(sig+", as the check is started", func(t *testing.T) {
			t.Parallel()
			c := newCommentMerge(t, mergeLine("squash"), "squash")
			if err := os.Remove(filepath.Join(c.fake, "bin", "sleep")); err != nil {
				t.Fatal(err)
			}
			// Every call of the check hangs: one that is left would be seen.
			c.hangsAt(asksList)
			c.writeAnswers()
			out, code := c.stoppedIn("merge.sh", "checking=$!", 1, sig, "STOP_NOTES=1")
			c.mustBeStopped(out, code, want)
			pid, err := strconv.Atoi(strings.TrimSpace(c.read("started-pids")))
			if err != nil || pid <= 1 {
				t.Fatalf("the script noted no process: %q, %v", c.read("started-pids"), err)
			}
			if err := syscall.Kill(pid, 0); err == nil {
				t.Errorf("the check, process %d, still runs", pid)
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			for _, hung := range strings.Fields(c.read("hung-pids")) {
				if n, err := strconv.Atoi(hung); err == nil && syscall.Kill(n, 0) == nil {
					t.Errorf("a call of the check still runs, as process %d", n)
					_ = syscall.Kill(n, syscall.SIGKILL)
				}
			}
		})
		t.Run(sig+", when the check has approved", func(t *testing.T) {
			t.Parallel()
			c := newCommentMerge(t, mergeLine("squash"), "squash")
			c.writeAnswers()
			out, code := c.stoppedAt("said=()", 1, sig)
			c.mustBeStopped(out, code, want)
			if out != approvedLine+stoppedWhileItChecked {
				t.Errorf("the log:\n%s", out)
			}
		})
	}
}

// Once the check has ended and its answer is read, the job is stopped as it
// is after a review: a signal ends it at once, and the step fails by the
// signal. What the job says and writes when it is stopped during the check
// would be false from here on, where it has begun to ask for the merge, so
// nothing of it is there.
func TestMergeThatIsStoppedAfterTheCheckSaysNothingOfTheCheck(t *testing.T) {
	for sig, want := range map[string]syscall.Signal{"TERM": syscall.SIGTERM, "INT": syscall.SIGINT} {
		for name, line := range map[string]string{
			"before the list of the files": "control=$(control_files",
			"before the request to merge":  "answer=$(ask -X PUT",
		} {
			t.Run(sig+" "+name, func(t *testing.T) {
				t.Parallel()
				c := newCommentMerge(t, mergeLine("squash"), "squash")
				c.writeAnswers()
				c.stopsBefore("merge.sh", line, 1)
				out, _, by := c.runsTheCopy(line, "STOP_SIG="+sig)
				if by != want || out != approvedLine {
					t.Errorf("ended by the signal %v, want %v\n%s", by, want, out)
				}
				if c.read("output") != "" || c.m.requests() != 0 || c.read("body") != "" {
					t.Errorf("outputs %q, %d requests to merge, and the comment %q", c.read("output"), c.m.requests(), c.read("body"))
				}
				c.mustLeaveNothing()
			})
		}
	}
}

// What the job has just started is a copy of the job for a moment, with what
// the job does when it is told to end. A copy that is told to end in that
// moment says and writes nothing, and ends no check: the job goes on, and a
// refusal of the copy would be beside the outputs of the merge. That is so
// under a bash that does not tell the copy that it is one, where sh is asked,
// and where sh does not say it either. The copy is made here: it does what a
// signal has the job do, while the check runs.
func TestCopyOfAMergeThatIsStoppedWritesNothing(t *testing.T) {
	t.Parallel()
	const copy = `( stopped 143 ) || true; echo "$?" >"$FAKE/copy-code"`
	real := "exec " + realSh(t) + ` "$@"`
	for name, tc := range map[string]struct {
		// old: bash does not say which process it is, and sh is asked.
		old bool
		sh  string
	}{
		"": {false, real}, ", under a bash that does not say which process it is": {true, real},
		", where sh fails": {true, "exit 1"}, ", where sh says no number": {true, "echo no"}, ", where sh says nothing": {true, "exit 0"},
	} {
		t.Run("a copy"+name, func(t *testing.T) {
			t.Parallel()
			c := newCommentMerge(t, mergeLine("squash"), "squash")
			if err := os.WriteFile(filepath.Join(c.fake, "bin", "sh"), []byte("#!/usr/bin/env bash\necho asked >>\"$FAKE/sh-asked\"\n"+tc.sh+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			c.putsBefore("merge.sh", `wait "$checking"`, 1, copy)
			if tc.old {
				c.saysNotWhichProcess()
			}
			c.mustMerge("squash")
			if (c.read("sh-asked") != "") != tc.old || c.read("copy-code") != "0\n" {
				t.Errorf("sh was asked %q and the copy ran %q: the test shows nothing", c.read("sh-asked"), c.read("copy-code"))
			}
		})
	}
	// The job itself is stopped as ever where bash does not say which process
	// it is and sh does.
	for sig, want := range map[string]int{"TERM": 143, "INT": 130} {
		t.Run(sig+", the job, under a bash that does not say which process it is", func(t *testing.T) {
			t.Parallel()
			c := newCommentMerge(t, mergeLine("squash"), "squash")
			c.writeAnswers()
			out, code := c.stoppedAt("said=()", 1, sig, oldBash)
			c.mustBeStopped(out, code, want)
			if out != approvedLine+stoppedWhileItChecked {
				t.Errorf("the log:\n%s", out)
			}
		})
	}
}

// realSh is the sh of the machine, for a stand-in that notes that it was
// asked and then runs it.
func realSh(t *testing.T) string {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh is not installed")
	}
	return sh
}
