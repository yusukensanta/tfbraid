//go:build !windows

package action

import (
	"fmt"
	"os"
	"os/exec"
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
	// As the workflows have it: a new directory below the one of the runner.
	files := filepath.Join(a.fake, "artifact")
	if err := os.Mkdir(files, 0o700); err != nil {
		t.Fatal(err)
	}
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

const (
	// The marker of the comment for the directory ".", as run.sh makes it.
	markerOfPlan = "<!-- tfbraid:plan:cdb4ee2aea69 -->\n"
	// Who the token of a job writes as.
	bot = "github-actions[bot]"
)

// A report that names the commit of the workflow is posted, under a first
// paragraph that the script writes: which commit, where the rest comes from,
// and what to read. The outputs are those of the report.
func TestCommentPostsTheReportUnderItsOwnWords(t *testing.T) {
	t.Parallel()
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
	again.comments([3]string{"4711", bot, markerOfPlan + "of an earlier run"})
	if out, code := again.run(); code != 0 || !strings.Contains(again.read("gh"), "-X PATCH repos/o/r/issues/comments/4711") || again.read("body") != want {
		t.Errorf("exit %d, calls %s\n%s", code, again.read("gh"), out)
	}
}

// A report about another commit than the workflow names is stale or made up:
// nothing is posted, nothing becomes an output, and the log says which two
// commits there were.
func TestCommentRefusesAReportOfAnotherCommit(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
			t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	other := strings.Repeat("e", 40)
	a := newComment(t, `{"schema_version": "1", "command": "plan", "result": "ok\ncommit=`+other+`", "head_sha": "`+approvedCommit+`", `+
		`"transaction": {"id": "T1\ndigest=sha256:`+strings.Repeat("0", 64)+`", "plan_digest": "`+approvedDigest+`\ncommit=`+other+`"}}`, planComment)
	out, code := a.run()
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	want := "result=error\nexit-code=0\ndigest=\ncommit=" + approvedCommit + "\ntransaction=\n" +
		"report=" + filepath.Join(a.fake, "tfbraid-comment-plan-report.json") + "\ncomment-file=" + a.env["INPUT_COMMENT_FILE"] + "\napprovable=false\ncommitted=false\nmerge-method=\n"
	if output := a.read("output"); output != want {
		t.Errorf("outputs:\n%s\nwant:\n%s", output, want)
	}
}

// A comment has a limit. What does not fit is cut at a line, and the script
// says so, and where the whole report is. The summary has all that was read.
func TestCommentCutsWhatDoesNotFit(t *testing.T) {
	t.Parallel()
	line := strings.Repeat("x", 99) + "\n"
	a := newComment(t, planReport(approvedCommit), strings.Repeat(line, 1000))
	if out, code := a.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	body := a.read("body")
	if len(body) > 65000 || len(body) < 60000 || !strings.HasPrefix(body, markerOfPlan+"**tfbraid plan for commit") ||
		!strings.HasSuffix(body, line+"\n"+cutNote("")+")\n") {
		t.Errorf("a comment of %d bytes that ends in %q", len(body), body[max(0, len(body)-200):])
	}
	if summary := a.read("summary"); strings.Count(summary, line) != 1000 || strings.Contains(summary, "The report is cut here") {
		t.Errorf("a summary of %d bytes with %d of the 1000 lines", len(summary), strings.Count(summary, line))
	}
}

// What the workflow has to say, it has to say: the commit by its whole ID,
// a token, a pull request of the repository, the two files, and which
// command the report is of.
func TestCommentNeedsItsInputs(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set  map[string]string
		want string
	}{
		"no head":               {map[string]string{"INPUT_HEAD": ""}, "set head to the commit that the report is about"},
		"a branch as head":      {map[string]string{"INPUT_HEAD": "main"}, "set head to the commit that the report is about"},
		"a short head":          {map[string]string{"INPUT_HEAD": approvedCommit[:12]}, "set head to the commit that the report is about"},
		"no token":              {map[string]string{"INPUT_GITHUB_TOKEN": ""}, "command comment needs github-token"},
		"no pull request":       {map[string]string{"INPUT_PR": ""}, "set pr to a pull request of this repository"},
		"another repository":    {map[string]string{"INPUT_PR": "other/repo#7"}, "set pr to a pull request of this repository"},
		"the pull request 0":    {map[string]string{"INPUT_PR": "o/r#0"}, "set pr to a pull request of this repository"},
		"a zero before it":      {map[string]string{"INPUT_PR": "o/r#07"}, "set pr to a pull request of this repository"},
		"a number of the event": {map[string]string{"INPUT_PR": "", "PR_NUMBER": "007"}, "set pr to a pull request of this repository"},
		"a path as number":      {map[string]string{"INPUT_PR": "o/r#7/../8"}, "set pr to a pull request of this repository"},
		"no report":             {map[string]string{"INPUT_REPORT_FILE": ""}, "set report-file"},
		"a report that is not":  {map[string]string{"INPUT_REPORT_FILE": "/nonexistent/report.json"}, "set report-file"},
		"no comment file":       {map[string]string{"INPUT_COMMENT_FILE": ""}, "set comment-file"},
		"another command":       {map[string]string{"INPUT_ABOUT": "status"}, "about must be plan, apply, or land"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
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

// The marker of a comment is no secret, and whoever can comment on a pull
// request can begin a comment with it. Only a comment that the token of the
// job wrote is ever replaced: in a comment of anyone else, the paragraph of
// the workflow would stand where its author can change it afterwards, and
// the comment of the workflow itself would go stale.
func TestCommentReplacesOnlyACommentOfItsOwn(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		comments [][3]string
		author   string
		want     string // the call that writes
	}{
		"a later comment of someone else with the marker": {
			[][3]string{{"111", bot, markerOfPlan + "of the workflow"}, {"999", "author-of-the-pull-request", markerOfPlan + "forged"}},
			"", "-X PATCH repos/o/r/issues/comments/111",
		},
		"only a comment of someone else": {
			[][3]string{{"999", "author-of-the-pull-request", markerOfPlan + "forged"}},
			"", "-X POST repos/o/r/issues/7/comments",
		},
		"the last of its own, of several": {
			[][3]string{
				{"111", bot, markerOfPlan + "first"}, {"222", bot, markerOfPlan + "second"},
				// Not these: the marker is not what it begins with, or it is
				// of another command, or of another author.
				{"333", bot, "quoted: " + markerOfPlan}, {"444", bot, "<!-- tfbraid:apply:cdb4ee2aea69 -->\nof an apply"},
				{"999", "github-actions", markerOfPlan + "a user with a name alike"},
			},
			"", "-X PATCH repos/o/r/issues/comments/222",
		},
		"no comment": {nil, "", "-X POST repos/o/r/issues/7/comments"},
		"the author that the workflow names": {
			[][3]string{{"111", bot, markerOfPlan + "of the token of a job"}, {"555", "my-app[bot]", markerOfPlan + "of the app"}},
			"my-app[bot]", "-X PATCH repos/o/r/issues/comments/555",
		},
		// An ID becomes a part of the path that is written to.
		"an ID that is no number": {
			[][3]string{{`"12/../../../issues/7"`, bot, markerOfPlan + "x"}},
			"", "-X POST repos/o/r/issues/7/comments",
		},
		"a comment without a body": {
			[][3]string{{"111", bot, markerOfPlan + "x"}, {"null", bot, ""}},
			"", "-X PATCH repos/o/r/issues/comments/111",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newComment(t, planReport(approvedCommit), planComment)
			a.comments(c.comments...)
			a.env["INPUT_COMMENT_AUTHOR"] = c.author
			out, code := a.run()
			calls := a.read("gh")
			if code != 0 || !strings.Contains(calls, " api "+c.want+" ") || strings.Count(calls, " -X ") != 1 || strings.Contains(calls, "999") {
				t.Errorf("exit %d, calls of gh:\n%s\n%s", code, calls, out)
			}
		})
	}
	bad := newComment(t, planReport(approvedCommit), planComment)
	bad.env["INPUT_COMMENT_AUTHOR"] = `x" or true or "`
	if out, code := bad.run(); code != 1 || !strings.Contains(out, "comment-author must be the login") || bad.read("gh") != "" {
		t.Errorf("exit %d\n%s", code, out)
	}
}

// The token is for gh. No other program that the script starts has it in
// its environment, under any name, and gh has it under the one name that it
// reads.
func TestCommentGivesTheTokenToGhAlone(t *testing.T) {
	t.Parallel()
	a := newComment(t, planReport(approvedCommit), planComment)
	a.wrapTools("jq", "awk", "head", "tail", "sha256sum", "cut", "rm")
	a.comments([3]string{"111", bot, markerOfPlan + "x"})
	if out, code := a.run(); code != 0 || !strings.Contains(a.read("gh"), "gh token="+actionToken+" api -X PATCH") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if got := a.read("tool-env"); got != "" {
		t.Errorf("programs that were given the token:\n%s", got)
	}
}

// What was downloaded is content that the code of a pull request chose. A
// link in it, as the file or as a directory on the way to the file, would
// have the job post a file of the runner: neither is followed. A path that
// climbs with ".." is not taken either.
func TestCommentFollowsNoLink(t *testing.T) {
	t.Parallel()
	for _, input := range []string{"INPUT_REPORT_FILE", "INPUT_COMMENT_FILE"} {
		for _, how := range []string{"the file is a link", "a directory on the way is a link", "the path climbs"} {
			t.Run(input+", "+how, func(t *testing.T) {
				t.Parallel()
				a := newComment(t, planReport(approvedCommit), planComment)
				// What the runner holds, outside of the download.
				outside := filepath.Join(a.fake, "outside")
				if err := os.Mkdir(outside, 0o700); err != nil {
					t.Fatal(err)
				}
				content := map[string]string{"INPUT_REPORT_FILE": planReport(approvedCommit), "INPUT_COMMENT_FILE": "credentials of the runner\n"}[input]
				if err := os.WriteFile(filepath.Join(outside, "creds"), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				artifact := filepath.Join(a.fake, "artifact")
				switch how {
				case "the file is a link":
					a.env[input] = filepath.Join(artifact, "link")
					if err := os.Symlink(filepath.Join(outside, "creds"), a.env[input]); err != nil {
						t.Fatal(err)
					}
				case "a directory on the way is a link":
					a.env[input] = filepath.Join(artifact, "o", "creds")
					if err := os.Symlink(outside, filepath.Join(artifact, "o")); err != nil {
						t.Fatal(err)
					}
				case "the path climbs":
					a.env[input] = filepath.Join(artifact) + "/../outside/creds"
				}
				out, code := a.run()
				want := map[string]string{"INPUT_REPORT_FILE": "set report-file", "INPUT_COMMENT_FILE": "set comment-file"}[input]
				if code != 1 || !strings.Contains(out, "::error title=tfbraid::"+want) || a.read("gh") != "" || a.read("output") != "" {
					t.Errorf("exit %d, gh %q\n%s", code, a.read("gh"), out)
				}
			})
		}
	}
	// A path that is given from where the job runs is checked from there.
	a := newComment(t, planReport(approvedCommit), planComment)
	a.dir = filepath.Join(a.fake, "artifact")
	if err := os.Symlink(".", filepath.Join(a.dir, "self")); err != nil {
		t.Fatal(err)
	}
	a.env["INPUT_REPORT_FILE"], a.env["INPUT_COMMENT_FILE"] = "report.json", "./comment.md"
	if out, code := a.runIn(a.dir); code != 0 {
		t.Errorf("exit %d\n%s", code, out)
	}
	a.env["INPUT_COMMENT_FILE"] = "self/comment.md"
	if out, code := a.runIn(a.dir); code != 1 || !strings.Contains(out, "set comment-file") {
		t.Errorf("exit %d\n%s", code, out)
	}
}

// Neither file is read beyond a bound: a report that is larger than any
// report of tfbraid is none, and of a comment that is one endless line only
// the bound is read, and nothing of it fits.
func TestCommentReadsNoMoreThanItsBounds(t *testing.T) {
	t.Parallel()
	large := strings.Replace(planReport(approvedCommit), `"result"`, `"padding": "`+strings.Repeat("x", 5<<20)+`", "result"`, 1)
	a := newComment(t, large, planComment)
	out, code := a.run()
	if code != 1 || !strings.Contains(out, "the report is not a report of tfbraid plan: it is not one JSON value, or it is larger than a report is") || a.read("gh") != "" {
		t.Errorf("a report of 5 MiB: exit %d\n%s", code, out[:min(len(out), 500)])
	}
	b := newComment(t, planReport(approvedCommit), strings.Repeat("x", 3<<20))
	// awk notes how much it was given.
	awk, err := exec.LookPath("awk")
	if err != nil {
		t.Skip("awk is not installed")
	}
	counting := "#!/usr/bin/env bash\ntee >(wc -c >\"$FAKE/awk-read\") | '" + awk + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(b.fake, "bin", "awk"), []byte(counting), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, code := b.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	body := b.read("body")
	own, _, cut := strings.Cut(body, "\n"+cutNote("")+")\n")
	if len(body) > 2000 || !cut || !strings.HasSuffix(own, "\n\n---\n\n") {
		t.Errorf("a comment of %d bytes", len(body))
	}
	// What the script wrote itself, the bound of the file, and the end of its line.
	if read := strings.TrimSpace(b.read("awk-read")); read != fmt.Sprint(len(own)+262144+1) {
		t.Errorf("awk was given %s bytes of a file of 3 MiB, beside the %d of the script", read, len(own))
	}
}

// A file can give a key twice, and readers differ in which one they take.
// The commit that is compared and the one that a later step reads must be
// the same: the report that the command gives on is what it read itself,
// written out again, where every key is there once.
func TestCommentGivesOnTheReportThatItChecked(t *testing.T) {
	t.Parallel()
	other := strings.Repeat("e", 40)
	twice := `{"schema_version": "1", "command": "plan", "result": "ok", "head_sha": "%s", "head_sha": "%s", ` +
		`"transaction": {"id": "01KD4M2Y1F5G8H0J3K6M9P2R4S", "plan_digest": "` + approvedDigest + `"}}`
	a := newComment(t, fmt.Sprintf(twice, other, approvedCommit), planComment)
	out, code := a.run()
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	checked := filepath.Join(a.fake, "tfbraid-comment-plan-report.json")
	if !strings.Contains(a.read("output"), "report="+checked+"\n") {
		t.Errorf("outputs:\n%s", a.read("output"))
	}
	data, err := os.ReadFile(checked)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "head_sha") != 1 || strings.Contains(string(data), other) || !strings.Contains(string(data), `"head_sha":"`+approvedCommit+`"`) {
		t.Errorf("the report that is given on: %s", data)
	}
	// The other way round, the commit that jq takes is not the one of the
	// workflow, and nothing is posted.
	b := newComment(t, fmt.Sprintf(twice, approvedCommit, other), planComment)
	if out, code := b.run(); code != 1 || !strings.Contains(out, "the report is about another commit") || b.read("gh") != "" || b.read("output") != "" {
		t.Errorf("exit %d\n%s", code, out)
	}
	// A file that is in the way of the copy is replaced, not written through.
	c := newComment(t, planReport(approvedCommit), planComment)
	target := filepath.Join(c.fake, "target")
	if err := os.WriteFile(target, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(c.fake, "tfbraid-comment-plan-report.json")); err != nil {
		t.Fatal(err)
	}
	if out, code := c.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if kept, _ := os.ReadFile(target); string(kept) != "kept" {
		t.Errorf("the copy was written through a link: %s", kept)
	}
}

// After an apply or a landing there is nothing left to approve, so the first
// paragraph does not ask for it. Whom the text below comes from it still says.
func TestCommentAsksToReadBeforeAnApprovalOnly(t *testing.T) {
	t.Parallel()
	from, before, found := strings.Cut(ownWords, " Before you approve, ")
	if !found || before == "" {
		t.Fatalf("the first paragraph of a plan: %q", ownWords)
	}
	for _, about := range []string{"plan", "apply", "land"} {
		words := from
		if about == "plan" {
			words = ownWords
		}
		text := "### tfbraid " + about + ": ok\n"
		a := newComment(t, strings.Replace(planReport(approvedCommit), `"command": "plan"`, `"command": "`+about+`"`, 1), text)
		a.env["INPUT_ABOUT"] = about
		out, code := a.run()
		want := strings.Replace(markerOfPlan, ":plan:", ":"+about+":", 1) + "**tfbraid " + about + " for commit `" + approvedCommit + "`.**" + words + "\n\n---\n\n" + text
		if body := a.read("body"); code != 0 || body != want {
			t.Errorf("%s: exit %d\n%s\nthe comment:\n%s\nwant:\n%s", about, code, out, body, want)
		}
	}
}
