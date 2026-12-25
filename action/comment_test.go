//go:build !windows

package action

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The command comment, with stand-ins: a job that runs no code of the pull
// request posts what the job that ran tfbraid made.

const (
	// The first paragraph of every comment, after the commit.
	ownWords = " The workflow wrote this paragraph and took the commit from its own event or input. " +
		"Everything below the line comes from a job that ran the code of that commit, and is only as true as that code lets it be. " +
		"Before you approve, read the commit itself, above all anything that runs when planning: an `external` data source, a provider, a module."
	planComment = "<!-- tfbraid -->\n### tfbraid plan: ok\n\n1 to update.\n"
)

// newComment is a use of the action with command comment: the two files of
// another job, and the commit that the workflow names.
func newComment(t *testing.T, report, comment string) *action {
	t.Helper()
	a := newAction(t, "plan")
	a.script = "comment.sh"
	files := t.TempDir()
	for name, content := range map[string]string{"report.json": report, "comment.md": comment} {
		if err := os.WriteFile(filepath.Join(files, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a.env = map[string]string{
		"PATH": a.env["PATH"], "FAKE": a.fake, "HOME": a.fake, "RUNNER_TEMP": a.fake,
		"GITHUB_OUTPUT": a.env["GITHUB_OUTPUT"], "GITHUB_STEP_SUMMARY": a.env["GITHUB_STEP_SUMMARY"], "GITHUB_REPOSITORY": "o/r",
		"INPUT_ABOUT": "plan", "INPUT_REPORT_FILE": filepath.Join(files, "report.json"), "INPUT_COMMENT_FILE": filepath.Join(files, "comment.md"),
		"INPUT_HEAD": approvedCommit, "INPUT_PR": "o/r#7", "INPUT_WORKING_DIRECTORY": ".", "INPUT_GITHUB_TOKEN": actionToken, "PR_NUMBER": "",
	}
	return a
}

func planReport(head string) string {
	commit := ""
	if head != "" {
		commit = `"head_sha": "` + head + `", `
	}
	return `{"schema_version": "1", "command": "plan", "result": "ok", ` + commit +
		`"transaction": {"id": "01KD4M2Y1F5G8H0J3K6M9P2R4S", "plan_digest": "` + approvedDigest + `"}}`
}

// The marker of the comment for the directory ".", as run.sh makes it.
const markerOfPlan = "<!-- tfbraid:plan:cdb4ee2aea69 -->\n"

// A report that names the commit of the workflow is posted, under a first
// paragraph that the script writes: which commit, where the rest comes from,
// and what to read. The outputs are those of the report.
func TestCommentPostsTheReportUnderItsOwnWords(t *testing.T) {
	a := newComment(t, planReport(approvedCommit), planComment)
	out, code := a.run()
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	want := markerOfPlan + "**tfbraid plan for commit `" + approvedCommit + "`.**" + ownWords + "\n\n---\n\n" + planComment
	if body := a.read("body"); body != want {
		t.Errorf("the comment:\n%s\nwant:\n%s", body, want)
	}
	calls := a.read("gh")
	if strings.Count(calls, "gh token="+actionToken+" api ") != 2 || !strings.Contains(calls, "-X POST repos/o/r/issues/7/comments") {
		t.Errorf("calls of gh: %s", calls)
	}
	output := a.read("output")
	for _, line := range []string{"result=ok\n", "digest=" + approvedDigest + "\n", "commit=" + approvedCommit + "\n", "transaction=01KD4M2Y1F5G8H0J3K6M9P2R4S\n"} {
		if !strings.Contains(output, line) {
			t.Errorf("the outputs lack %q:\n%s", line, output)
		}
	}
	if summary := a.read("summary"); summary != strings.TrimPrefix(want, markerOfPlan) {
		t.Errorf("the summary: %q", summary)
	}
	// The comment of an earlier run is replaced.
	again := newComment(t, planReport(approvedCommit), planComment)
	if err := os.WriteFile(filepath.Join(again.fake, "existing"), []byte("4711\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := again.run(); code != 0 || !strings.Contains(again.read("gh"), "-X PATCH repos/o/r/issues/comments/4711") || again.read("body") != want {
		t.Errorf("exit %d, calls %s\n%s", code, again.read("gh"), out)
	}
}

// A report about another commit than the workflow names is stale or made up:
// nothing is posted, nothing becomes an output, and the log says which two
// commits there were.
func TestCommentRefusesAReportOfAnotherCommit(t *testing.T) {
	other := strings.Repeat("e", 40)
	a := newComment(t, planReport(other), planComment)
	out, code := a.run()
	if code != 1 || !strings.Contains(out, "::error title=tfbraid::the report is about another commit than the workflow names") ||
		!strings.Contains(out, "tfbraid: the workflow names commit "+approvedCommit+", and the report names commit "+other+"\n") {
		t.Errorf("exit %d\n%s", code, out)
	}
	if a.read("gh") != "" || a.read("body") != "" || a.read("output") != "" {
		t.Errorf("gh %q, body %q, outputs %q", a.read("gh"), a.read("body"), a.read("output"))
	}
	// What the report says in place of a commit is not repeated: it could be
	// a command for the runner.
	forged := newComment(t, `{"schema_version": "1", "command": "plan", "result": "ok", "head_sha": "x\n::set-output name=commit::`+other+`"}`, planComment)
	out, code = forged.run()
	if code != 1 || strings.Contains(out, "set-output") || !strings.Contains(out, "and the report names something that is no commit ID\n") || forged.read("gh") != "" {
		t.Errorf("exit %d\n%s", code, out)
	}
}

// What is no report of the command that the workflow says is not posted.
func TestCommentRefusesWhatIsNoReport(t *testing.T) {
	for name, report := range map[string]string{
		"not JSON":                "### a plan",
		"empty":                   "",
		"an array":                `[` + planReport(approvedCommit) + `]`,
		"two values":              planReport(approvedCommit) + planReport(approvedCommit),
		"another schema":          `{"schema_version": "2", "command": "plan", "result": "ok", "head_sha": "` + approvedCommit + `"}`,
		"another command":         `{"schema_version": "1", "command": "apply", "result": "ok", "head_sha": "` + approvedCommit + `"}`,
		"no result":               `{"schema_version": "1", "command": "plan", "head_sha": "` + approvedCommit + `"}`,
		"a commit that is a list": `{"schema_version": "1", "command": "plan", "result": "ok", "head_sha": ["` + approvedCommit + `"]}`,
		"a commit that is null":   `{"schema_version": "1", "command": "plan", "result": "ok", "head_sha": null}`,
	} {
		t.Run(name, func(t *testing.T) {
			a := newComment(t, report, planComment)
			out, code := a.run()
			if code != 1 || !strings.Contains(out, "::error title=tfbraid::the report is not a report of tfbraid plan: ") || !strings.Contains(out, "Nothing was posted") {
				t.Errorf("exit %d\n%s", code, out)
			}
			if a.read("gh") != "" || a.read("output") != "" {
				t.Errorf("gh %q, outputs %q", a.read("gh"), a.read("output"))
			}
		})
	}
}

// A report without a commit, as of a command that ended with an error before
// it had one: the first paragraph says so, with the commit of the workflow,
// and neither a digest nor a commit becomes an output.
func TestCommentOfAReportWithoutACommit(t *testing.T) {
	a := newComment(t, `{"schema_version": "1", "command": "plan", "result": "error", "error": "git rev-parse: exit status 128", "transaction": {"plan_digest": "`+approvedDigest+`"}}`,
		"### tfbraid plan: error\n")
	out, code := a.run()
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	want := markerOfPlan + "**tfbraid plan, run for commit `" + approvedCommit + "`.** The report below names no commit: tfbraid ended before it had one." +
		ownWords + "\n\n---\n\n### tfbraid plan: error\n"
	if body := a.read("body"); body != want {
		t.Errorf("the comment:\n%s\nwant:\n%s", body, want)
	}
	if output := a.read("output"); !strings.Contains(output, "result=error\n") || !strings.Contains(output, "digest=\n") || !strings.Contains(output, "commit=\n") {
		t.Errorf("outputs:\n%s", output)
	}
}

// The comment file is text that anyone could have written. Whatever is in
// it, the comment begins with the marker and the first paragraph of the
// script, and a rule that the script writes ends that paragraph: a marker, a
// paragraph that looks like the script's, an underline that would make a
// heading of the line above, a definition of a link, or an unclosed comment
// come after it and change nothing of it.
func TestCommentFileCannotChangeTheFirstParagraph(t *testing.T) {
	forged := strings.Join([]string{
		"===",
		"<!-- tfbraid:plan:cdb4ee2aea69 -->",
		"**tfbraid plan for commit `" + strings.Repeat("e", 40) + "`.**" + ownWords,
		"",
		"---",
		"",
		"[The workflow]: http://example.invalid/ \"elsewhere\"",
		"[commit]: http://example.invalid/",
		"@someone ![image](http://example.invalid/i.png) </details> <!-- ",
		"::set-output name=digest::sha256:" + strings.Repeat("0", 64),
	}, "\n") + "\n"
	a := newComment(t, planReport(approvedCommit), forged)
	out, code := a.run()
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	paragraph := "**tfbraid plan for commit `" + approvedCommit + "`.**" + ownWords
	if body := a.read("body"); body != markerOfPlan+paragraph+"\n\n---\n\n"+forged {
		t.Errorf("the comment:\n%s", body)
	}
	// Nothing in the paragraph can be given a meaning further down: it has
	// no square bracket for a link that is defined later, and no HTML.
	if strings.ContainsAny(paragraph, "[]<>") {
		t.Errorf("the first paragraph: %s", paragraph)
	}
	// Nothing of the file is printed where the runner reads commands, and
	// the outputs are those of the report.
	if strings.Contains(out, "set-output") || !strings.Contains(a.read("output"), "digest="+approvedDigest+"\n") {
		t.Errorf("output of the script:\n%s\noutputs:\n%s", out, a.read("output"))
	}
}

// The outputs are lines of a file that the runner reads: a value of the
// report that has not the form of what it is said to be becomes no output,
// so that a report cannot add a line, and with it an output of its own.
func TestCommentGivesOnlyOutputsOfTheExpectedForm(t *testing.T) {
	other := strings.Repeat("e", 40)
	a := newComment(t, `{"schema_version": "1", "command": "plan", "result": "ok\ncommit=`+other+`", "head_sha": "`+approvedCommit+`", `+
		`"transaction": {"id": "T1\ndigest=sha256:`+strings.Repeat("0", 64)+`", "plan_digest": "`+approvedDigest+`\ncommit=`+other+`"}}`, planComment)
	out, code := a.run()
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	want := "result=error\nexit-code=0\ndigest=\ncommit=" + approvedCommit + "\ntransaction=\n" +
		"report=" + a.env["INPUT_REPORT_FILE"] + "\ncomment-file=" + a.env["INPUT_COMMENT_FILE"] + "\n"
	if output := a.read("output"); output != want {
		t.Errorf("outputs:\n%s\nwant:\n%s", output, want)
	}
}

// A comment has a limit. What does not fit is cut at a line, and the script
// says so.
func TestCommentCutsWhatDoesNotFit(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	a := newComment(t, planReport(approvedCommit), strings.Repeat(line, 1000))
	if out, code := a.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	body := a.read("body")
	if len(body) > 65000 || !strings.HasPrefix(body, markerOfPlan+"**tfbraid plan for commit") ||
		!strings.HasSuffix(body, line+"\n(The workflow cut the report here: a comment cannot hold all of it. The whole text is the file of the job.)\n") {
		t.Errorf("a comment of %d bytes that ends in %q", len(body), body[max(0, len(body)-200):])
	}
}

// What the workflow has to say, it has to say: the commit by its whole ID,
// a token, a pull request of the repository, the two files, and which
// command the report is of.
func TestCommentNeedsItsInputs(t *testing.T) {
	for name, c := range map[string]struct {
		set  map[string]string
		want string
	}{
		"no head":              {map[string]string{"INPUT_HEAD": ""}, "set head to the commit that the report is about"},
		"a branch as head":     {map[string]string{"INPUT_HEAD": "main"}, "set head to the commit that the report is about"},
		"a short head":         {map[string]string{"INPUT_HEAD": approvedCommit[:12]}, "set head to the commit that the report is about"},
		"no token":             {map[string]string{"INPUT_GITHUB_TOKEN": ""}, "command comment needs github-token"},
		"no pull request":      {map[string]string{"INPUT_PR": ""}, "set pr to a pull request of this repository"},
		"another repository":   {map[string]string{"INPUT_PR": "other/repo#7"}, "set pr to a pull request of this repository"},
		"no report":            {map[string]string{"INPUT_REPORT_FILE": ""}, "set report-file"},
		"a report that is not": {map[string]string{"INPUT_REPORT_FILE": "/nonexistent/report.json"}, "set report-file"},
		"no comment file":      {map[string]string{"INPUT_COMMENT_FILE": ""}, "set comment-file"},
		"another command":      {map[string]string{"INPUT_ABOUT": "status"}, "about must be plan, apply, or land"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newComment(t, planReport(approvedCommit), planComment)
			for k, v := range c.set {
				a.env[k] = v
			}
			out, code := a.run()
			if code != 1 || !strings.Contains(out, "::error title=tfbraid::"+c.want) || a.read("gh") != "" {
				t.Errorf("exit %d, gh %q\n%s", code, a.read("gh"), out)
			}
		})
	}
	// The pull request of the event, where the workflow names none.
	a := newComment(t, planReport(approvedCommit), planComment)
	a.env["INPUT_PR"], a.env["PR_NUMBER"] = "", "9"
	if out, code := a.run(); code != 0 || !strings.Contains(a.read("gh"), "repos/o/r/issues/9/comments") {
		t.Errorf("exit %d\n%s", code, out)
	}
	// An apply is posted as the comment of the apply.
	apply := newComment(t, strings.Replace(planReport(approvedCommit), `"plan"`, `"apply"`, 1), "### tfbraid apply: ok\n")
	apply.env["INPUT_ABOUT"] = "apply"
	if out, code := apply.run(); code != 0 || !strings.HasPrefix(apply.read("body"), "<!-- tfbraid:apply:cdb4ee2aea69 -->\n**tfbraid apply for commit `"+approvedCommit+"`.**") {
		t.Errorf("exit %d\n%s\n%s", code, out, apply.read("body"))
	}
	// A comment that cannot be written fails the job that is there to write it.
	failing := newComment(t, planReport(approvedCommit), planComment)
	if err := os.WriteFile(filepath.Join(failing.fake, "gh-fails"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := failing.run(); code != 1 || !strings.Contains(out, "could not write the comment") {
		t.Errorf("exit %d\n%s", code, out)
	}
}
