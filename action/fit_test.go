//go:build !windows

package action

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/yusukensanta/tfbraid/internal/report"
)

// GitHub takes a comment of 65536 characters and refuses a longer one, and
// then the comment of the run before stays, with the plan and the digest of
// another commit. So no script sends more: what does not fit is cut, by the
// one function that writes a comment.

const (
	// What GitHub takes, in characters, and what the scripts send, in bytes.
	mostOfGitHub, mostSent = 65536, 64000
	planTx                 = "01KD4M2Y1F5G8H0J3K6M9P2R4S"
)

// cutNote is the line in place of what was cut, up to its end: with where,
// the page of the run, or without it.
func cutNote(where string) string {
	if where != "" {
		where = ", " + where + ","
	}
	return "(The report is cut here: a comment cannot hold all of it. The whole report is in the summary of the run" + where +
		" and in the file of the output comment-file of the job that ran tfbraid."
}

// longPlan is the comment of a plan as tfbraid writes it, by the code that
// writes it, with a finding that names so many addresses.
func longPlan(addresses int, address string) string {
	r := report.New("plan", time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC))
	r.Result, r.HeadSHA = report.Blocked, approvedCommit
	r.Transaction = &report.Transaction{ID: planTx, Kind: "change", Status: "PLANNED", PRRef: "o/r#7", PlanDigest: approvedDigest}
	r.ApplyCommand = []string{"tfbraid", "apply", "-head", approvedCommit, "-digest", approvedDigest, "-pr", "o/r#7"}
	f := report.Finding{Code: "RESOURCE_BUSY", Blocking: true, Message: "Another transaction holds these resources."}
	for i := range addresses {
		f.Addresses = append(f.Addresses, fmt.Sprintf(address, i))
	}
	r.Findings = []report.Finding{f}
	return r.Markdown()
}

// The end of a report of tfbraid: the transaction with its digest, the
// commit, and the command of the apply.
const endOfPlan = "\nTransaction `" + planTx + "` is `PLANNED`. Plan digest: `" + approvedDigest + "`\n" +
	"\nCommit of the change: `" + approvedCommit + "`\n" +
	"\nAn approval is of this plan and this commit together. With the other options of the plan, such as `-base` and `-pr`, this applies them and nothing else:\n\n" +
	"```\ntfbraid apply -head " + approvedCommit + " -digest " + approvedDigest + " -pr 'o/r#7'\n```\n"

// writes has the stand-in of tfbraid write this text as its comment.
func (a *action) writes(markdown string) {
	a.t.Helper()
	script := strings.Replace(a.standIn(), `echo "### tfbraid" >"$2"`, `cat "$FAKE/markdown" >"$2"`, 1)
	for name, content := range map[string]string{"tfbraid": script, "markdown": markdown} {
		if err := os.WriteFile(filepath.Join(a.fake, name), []byte(content), 0o700); err != nil {
			a.t.Fatal(err)
		}
	}
	if !strings.Contains(script, `cat "$FAKE/markdown"`) {
		a.t.Fatal("the stand-in of tfbraid writes its comment in another way")
	}
}

// mustFit says what every comment has to be, cut or not: no longer than
// GitHub takes, however it counts, and made of whole lines of what the script
// was given, in their order, beside the lines that the cut adds.
func mustFit(t *testing.T, body, whole string, closers ...string) {
	t.Helper()
	if !utf8.ValidString(body) || utf8.RuneCountInString(body) > mostOfGitHub || len(body)+strings.Count(body, "\n") > mostSent {
		t.Errorf("a comment of %d bytes, %d characters, and %d lines: GitHub takes %d characters", len(body), utf8.RuneCountInString(body), strings.Count(body, "\n"), mostOfGitHub)
	}
	rest := strings.SplitAfter(whole, "\n")
	for _, line := range strings.SplitAfter(body, "\n") {
		for len(rest) > 0 && rest[0] != line {
			rest = rest[1:]
		}
		if len(rest) == 0 {
			if line != "" && line != "\n" && !strings.HasPrefix(line, "(The report is cut here: ") && line != "```\n" && line != "~~~~\n" && line != "</details>\n" && !slices.Contains(closers, line) {
				t.Errorf("a line that the report does not have, or not in this place: %q", line)
			}
			rest = strings.SplitAfter(whole, "\n")
			continue
		}
		rest = rest[1:]
	}
}

// A job that ran tfbraid and writes the comment itself: a report with very
// many addresses is posted, in place of the comment of the run before, with
// its beginning, a line for what is left out, and its end, which has the
// digest and the command of the apply. The summary has all of it.
func TestRunCutsACommentThatGitHubWouldRefuse(t *testing.T) {
	whole := longPlan(4000, "aws_s3_bucket.logs[\"tenant-%04d\"]")
	if len(whole) < 2*mostOfGitHub || !strings.HasSuffix(whole, endOfPlan) {
		t.Fatalf("a report of %d bytes that ends in %q: the test needs a long one, with the end that tfbraid writes", len(whole), whole[max(0, len(whole)-700):])
	}
	a := newAction(t, "plan")
	a.env["INPUT_WORKING_DIRECTORY"], a.env["GITHUB_SERVER_URL"], a.env["GITHUB_RUN_ID"] = ".", "https://github.com", "4242"
	a.writes(whole)
	a.comments([3]string{"4711", bot, markerOfPlan + "of the run before, with another digest"})
	if out, code := a.run(); code != 0 || strings.Contains(out, "warning") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if calls := a.read("gh"); !strings.Contains(calls, " -X PATCH repos/o/r/issues/comments/4711 ") || strings.Contains(calls, " -X POST ") {
		t.Errorf("the comment of the run before was not replaced:\n%s", calls)
	}
	body := a.read("body")
	mustFit(t, body, markerOfPlan+whole)
	note := "\n\n" + cutNote("https://github.com/o/r/actions/runs/4242") + " Its end follows.)\n"
	if !strings.HasPrefix(body, markerOfPlan+"<!-- tfbraid -->\n### tfbraid plan: blocked\n\n\n**Blocked: RESOURCE_BUSY.** Another transaction holds these resources.\n- `aws_s3_bucket.logs[\"tenant-0000\"]`\n") ||
		strings.Count(body, note) != 1 || !strings.HasSuffix(body, "\"]`"+note+endOfPlan) {
		t.Errorf("the comment begins with %q and ends in %q", body[:min(len(body), 300)], body[max(0, len(body)-1100):])
	}
	if len(body) < 60000 {
		t.Errorf("a comment of %d bytes: more of the report fits", len(body))
	}
	if summary := a.read("summary"); summary != whole {
		t.Errorf("a summary of %d bytes, want the whole report of %d", len(summary), len(whole))
	}
	if file, err := os.ReadFile(filepath.Join(a.fake, "tfbraid-plan-comment.md")); err != nil || string(file) != whole {
		t.Errorf("the file of the output comment-file has %d bytes, want the whole report: %v", len(file), err)
	}
}

// Command comment: what the workflow says itself comes first and is never
// cut, with the marker and the line that an approver copies, and the report
// below it is cut as that of a job that ran tfbraid.
func TestCommentCutsBelowItsOwnWords(t *testing.T) {
	whole := longPlan(4000, "aws_s3_bucket.logs[\"tenant-%04d\"]")
	a := newComment(t, planReport(approvedCommit), whole)
	a.env["INPUT_APPROVAL_COMMENT"] = "true"
	a.comments([3]string{"4711", bot, markerOfPlan + "of the run before, with another digest"})
	if out, code := a.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if calls := a.read("gh"); !strings.Contains(calls, " -X PATCH repos/o/r/issues/comments/4711 ") || strings.Contains(calls, " -X POST ") {
		t.Errorf("the comment of the run before was not replaced:\n%s", calls)
	}
	body := a.read("body")
	own, below, found := strings.Cut(body, "\n\n---\n\n")
	if !found || !strings.HasPrefix(own, markerOfPlan+"**tfbraid plan for commit `"+approvedCommit+"`.**") ||
		!strings.HasSuffix(own, "\n\n```text\n"+approvalLine+"\n```") || strings.Count(body, "\n"+approvalLine+"\n") != 1 {
		t.Fatalf("the words of the workflow:\n%s", own)
	}
	mustFit(t, body, own+"\n\n---\n\n"+whole)
	note := "\n\n" + cutNote("") + " Its end follows.)\n"
	if !strings.HasPrefix(below, "<!-- tfbraid -->\n### tfbraid plan: blocked\n") || strings.Count(below, note) != 1 || !strings.HasSuffix(below, "\"]`"+note+endOfPlan) {
		t.Errorf("below the line, the comment begins with %q and ends in %q", below[:min(len(below), 200)], below[max(0, len(below)-1100):])
	}
	if summary := a.read("summary"); summary != strings.TrimPrefix(own, markerOfPlan)+"\n\n---\n\n"+whole {
		t.Errorf("a summary of %d bytes, want the words of the workflow and the whole report of %d", len(summary), len(whole))
	}
}

// The count is one that is never less than that of GitHub, whatever a
// character is there: a report in letters of several bytes fits as well.
//
// What this shows depends on the awk of the machine. One that counts bytes
// whatever the locale, as mawk, passes with or without LC_ALL=C on the
// command, so here the test shows the result and not that the script asked
// for bytes. An awk that counts characters, as gawk in a UTF-8 locale, would
// fail it without. What does not depend on awk is the next test.
func TestCommentIsCountedInBytes(t *testing.T) {
	whole := longPlan(3000, "aws_s3_bucket.ログ[\"テナント-%04d\"]")
	if utf8.RuneCountInString(whole) < mostOfGitHub {
		t.Fatalf("a report of %d characters: the test needs a longer one", utf8.RuneCountInString(whole))
	}
	a := newAction(t, "plan")
	a.env["INPUT_WORKING_DIRECTORY"] = "."
	// The locale of a runner, where the machine has it.
	a.env["LANG"], a.env["LC_ALL"] = "C.UTF-8", "C.UTF-8"
	a.writes(whole)
	if out, code := a.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	body := a.read("body")
	mustFit(t, body, markerOfPlan+whole)
	if !strings.HasSuffix(body, endOfPlan) || !strings.Contains(body, "- `aws_s3_bucket.ログ[\"テナント-0000\"]`\n") {
		t.Errorf("the comment ends in %q", body[max(0, len(body)-300):])
	}
}

// What goes out is counted once more, in bytes, by another program than awk.
// So an awk that counts in another way, here one that cuts nothing at all,
// cannot have the script send more than a comment holds: the marker and the
// note are sent then. This holds whatever awk the machine has.
func TestCommentIsCountedWithoutAwkAsWell(t *testing.T) {
	for name, whole := range map[string]string{
		"lines":                    "### tfbraid plan: ok\n" + strings.Repeat(strings.Repeat("x", 99)+"\n", 1000) + endOfPlan,
		"letters of several bytes": longPlan(3000, "aws_s3_bucket.ログ[\"テナント-%04d\"]"),
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, "plan")
			a.env["INPUT_WORKING_DIRECTORY"] = "."
			a.writes(whole)
			if err := os.WriteFile(filepath.Join(a.fake, "bin", "awk"), []byte("#!/usr/bin/env bash\nexec cat\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			if out, code := a.run(); code != 0 {
				t.Fatalf("exit %d\n%s", code, out)
			}
			body := a.read("body")
			mustFit(t, body, markerOfPlan+whole)
			if body != markerOfPlan+"\n"+cutNote("")+")\n" {
				t.Errorf("a comment of %d bytes that ends in %q", len(body), body[max(0, len(body)-300):])
			}
		})
	}
}

// And what the script puts together is counted by awk itself, before that:
// should the parts ever be more than a comment holds, it sends the marker and
// the note. Nothing that the script is given has it put together too much, so
// the test gives awk another bound for the end than the script has, with an
// end that is long, and a wc that finds everything short.
func TestCommentIsCountedByAwkAsWell(t *testing.T) {
	for _, tool := range []string{"awk", "wc"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	awk, _ := exec.LookPath("awk")
	wc, _ := exec.LookPath("wc")
	whole := "### tfbraid plan: ok\n" + strings.Repeat(strings.Repeat("x", 99)+"\n", 1000) + endOfPlan + strings.Repeat(strings.Repeat("y", 99)+"\n", 700)
	a := newAction(t, "plan")
	a.env["INPUT_WORKING_DIRECTORY"] = "."
	a.writes(whole)
	for name, script := range map[string]string{
		"awk": `args=()
for arg in "$@"; do
  if [ "$arg" = most_end=8192 ]; then arg=most_end=1000000; echo changed >>"$FAKE/bound"; fi
  args+=("$arg")
done
exec "` + awk + `" "${args[@]}"`,
		"wc": `if [ "$*" = -lc ]; then cat >/dev/null; echo "1 1"; echo asked >>"$FAKE/counted"; exit 0; fi
exec "` + wc + `" "$@"`,
	} {
		if err := os.WriteFile(filepath.Join(a.fake, "bin", name), []byte("#!/usr/bin/env bash\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if out, code := a.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if a.read("bound") == "" || a.read("counted") == "" {
		t.Fatalf("the script gives awk its bound, or counts with wc, in another way: %q, %q", a.read("bound"), a.read("counted"))
	}
	body := a.read("body")
	mustFit(t, body, markerOfPlan+whole)
	if body != markerOfPlan+"\n"+cutNote("")+")\n" {
		t.Errorf("a comment of %d bytes that ends in %q", len(body), body[max(0, len(body)-300):])
	}
}

// A cut inside a block of code or a <details> would make the note, and the
// end of the report, a part of it: what is open is closed first. A block ends
// only with as many marks as it began with.
//
// The end follows where the block ends before it. Where the block is never
// closed, the end was inside of it in the whole text: shown as code, or not
// shown. It is left out then, and the note says so: the cut must not turn
// what was inside a block into the end of the report (the next test but two
// has why). The words of the workflow, with the line that an approver copies,
// are whole in every case, which cutBelowTheLine says.
func TestCommentClosesWhatTheCutLeavesOpen(t *testing.T) {
	lines := strings.Repeat(strings.Repeat("x", 99)+"\n", 1000)
	for name, c := range map[string]struct{ opens, closes string }{
		"a block of code":            {"```hcl\n", "```\n"},
		"a block with a longer mark": {"~~~~\n```\n~~~\n", "~~~~\n"},
		"a block that is indented":   {"   ```\n", "```\n"},
		"details":                    {"<details><summary>all</summary>\n\n", "</details>\n"},
		"details in details":         {"<details>\n<details>\n", "</details>\n</details>\n"},
		"a block that was closed":    {"```\nx\n```\n", ""},
		"details that were closed":   {"<details>\nx\n</details>\n", ""},
		"marks inside of a line":     {"x ``` x\n", ""},
		"four spaces, which is text": {"\n    ```\n\n", ""},
	} {
		// Open at the cut, and closed before the end: the end follows.
		t.Run(name, func(t *testing.T) {
			body := cutBelowTheLine(t, "### tfbraid plan: ok\n"+c.opens+lines+c.closes+endOfPlan)
			if want := "x\n" + c.closes + endFollows + endOfPlan; !strings.HasSuffix(body, want) {
				t.Errorf("the comment ends in %q, want %q", body[max(0, len(body)-900):], want[:min(len(want), 200)])
			}
		})
		if c.closes == "" {
			continue
		}
		// Open at the cut, and at the end as well: the end is left out.
		t.Run(name+", never closed", func(t *testing.T) {
			body := cutBelowTheLine(t, "### tfbraid plan: ok\n"+c.opens+lines+endOfPlan)
			if want := "x\n" + c.closes + endLeftOut; !strings.HasSuffix(body, want) || strings.Contains(body, planTx) {
				t.Errorf("the comment ends in %q, want %q", body[max(0, len(body)-900):], want[:min(len(want), 200)])
			}
		})
	}
}

// Without the end that tfbraid writes, or with one that is itself too long,
// the comment is its beginning and the note. A report of one endless line is
// the note alone, under the marker.
func TestCommentWithoutAnEndToKeep(t *testing.T) {
	line := strings.Repeat("x", 99) + "\n"
	for name, c := range map[string]struct{ whole, before string }{
		"no end":           {"### tfbraid plan: ok\n" + strings.Repeat(line, 1000), line},
		"an end too long":  {"### tfbraid plan: ok\n" + strings.Repeat(line, 500) + endOfPlan + strings.Repeat(line, 500), line},
		"one endless line": {strings.Repeat("x", 100000) + "\n", markerOfPlan},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, "plan")
			a.env["INPUT_WORKING_DIRECTORY"] = "."
			a.writes(c.whole)
			if out, code := a.run(); code != 0 {
				t.Fatalf("exit %d\n%s", code, out)
			}
			body := a.read("body")
			mustFit(t, body, markerOfPlan+c.whole)
			if !strings.HasPrefix(body, markerOfPlan) || !strings.HasSuffix(body, c.before+"\n"+cutNote("")+")\n") {
				t.Errorf("the comment ends in %q", body[max(0, len(body)-300):])
			}
		})
	}
}

// What fits is sent as it is, to the byte.
func TestCommentThatFitsIsNotChanged(t *testing.T) {
	// With the marker, the largest text that fits: each line counts for two more.
	line := strings.Repeat("x", 98) + "\n"
	fits := strings.Repeat(line, (mostSent-len(markerOfPlan)-1)/(len(line)+1))
	for name, c := range map[string]struct {
		whole string
		cut   bool
	}{
		"the most": {fits, false}, "one line more": {fits + line, true},
		"with a carriage return, a tab, and no line": {"a\r\n\tb\n\n\n```\nopen\n" + endOfPlan, false},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, "plan")
			a.env["INPUT_WORKING_DIRECTORY"] = "."
			a.writes(c.whole)
			if out, code := a.run(); code != 0 {
				t.Fatalf("exit %d\n%s", code, out)
			}
			body := a.read("body")
			mustFit(t, body, markerOfPlan+c.whole)
			if cut := body != markerOfPlan+c.whole; cut != c.cut || cut != strings.Contains(body, "The report is cut here") {
				t.Errorf("cut: %t, want %t; a comment of %d bytes for a text of %d", cut, c.cut, len(body), len(c.whole))
			}
		})
	}
}

// cutBelowTheLine has command comment post the text below the words of the
// workflow, and says what holds for every cut: the words of the workflow are
// whole, with the line that an approver copies, once. It returns the comment.
func cutBelowTheLine(t *testing.T, whole string, closers ...string) string {
	t.Helper()
	a := newComment(t, planReport(approvedCommit), whole)
	a.env["INPUT_APPROVAL_COMMENT"] = "true"
	if out, code := a.run(); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	body := a.read("body")
	own, _, found := strings.Cut(body, "\n\n---\n\n")
	if !found || !strings.HasPrefix(own, markerOfPlan+"**tfbraid plan for commit `"+approvedCommit+"`.**") ||
		!strings.HasSuffix(own, "\n\n```text\n"+approvalLine+"\n```") || strings.Count(body, "\n"+approvalLine+"\n") != 1 {
		t.Errorf("the words of the workflow, with the line to copy, are not whole:\n%s", body[:min(len(body), 1500)])
	}
	if !strings.Contains(body, "The report is cut here") {
		t.Errorf("a comment of %d bytes that is not cut: the test needs a longer text", len(body))
	}
	mustFit(t, body, own+"\n\n---\n\n"+whole, closers...)
	return body
}

// The notes of a cut, each with the empty line before it.
var (
	endFollows = "\n" + cutNote("") + " Its end follows.)\n"
	endLeftOut = "\n" + cutNote("") + " Its end is left out: it cannot be told here that it would be shown outside of a block.)\n"
)

// What closes a block counts as the lines do: a block of code that begins
// with a very long mark ends with one as long, and the comment still fits.
func TestCommentFitsWithALongMarkToClose(t *testing.T) {
	mark := strings.Repeat("`", 9000) + "\n"
	long := strings.Repeat(strings.Repeat("x", 1999)+"\n", 60)
	// The end follows where the block ends before it: a block that is open at
	// the end has the end inside of it, and that end is left out.
	for name, c := range map[string]struct{ end, note string }{
		"without an end":               {"", "\n" + cutNote("") + ")\n"},
		"with an end":                  {mark + endOfPlan, endFollows + endOfPlan},
		"with an end inside the block": {endOfPlan, endLeftOut},
	} {
		t.Run(name, func(t *testing.T) {
			body := cutBelowTheLine(t, "### tfbraid plan: ok\n"+mark+long+c.end, mark)
			if !strings.HasSuffix(body, "x\n"+mark+c.note) || strings.Count(body, mark) != 2 {
				t.Errorf("the comment ends in %q", body[max(0, len(body)-700):])
			}
			if len(body) < 40000 {
				t.Errorf("a comment of %d bytes: more of the report fits", len(body))
			}
		})
	}
}

// The note is outside of what the cut leaves open, also for a comment of
// HTML and for a </details> that closed nothing. Where the text has marks of
// which this script cannot tell what they open, in a list item, in a block
// quote, or beside text in backticks, the end is left out, and the note says
// so: it could be a part of a block, as the note can be then. The words of the
// workflow stay in every case.
//
// A comment or a <details> that is open at the cut and never closed has the
// end inside of it, in the whole text: that end is left out as well.
func TestCommentCutsWhereItCannotTellWhatIsOpen(t *testing.T) {
	lines := strings.Repeat(strings.Repeat("x", 99)+"\n", 1000)
	for name, c := range map[string]struct{ opens, want string }{
		"a comment of HTML":                    {"<!--\n", "-->\n" + endLeftOut},
		"a comment that ends before the end":   {"<!--\n" + lines + "-->\n", "-->\n" + endFollows + endOfPlan},
		"a comment that begins behind another": {"<!-- one --><!--\n```\n", "```\n" + endLeftOut},
		"a comment that was closed":            {"<!--\n```\n<details>\n--> <details>\n", "</details>\n" + endLeftOut},
		"and the details behind it as well":    {"<!--\n```\n<details>\n--> <details>\n" + lines + "</details>\n", "</details>\n" + endFollows + endOfPlan},
		"details closed before any was open":   {"</details></details>\n<details>\n<details>\n", "</details>\n</details>\n" + endLeftOut},
		"and those opened closed again":        {"</details></details>\n<details>\n<details>\n" + lines + "</details>\n</details>\n", "</details>\n</details>\n" + endFollows + endOfPlan},
		"a comment that begins in a line":      {"text <!--\n", endLeftOut},
		"a block of code in a list item":       {"- ```\n", endLeftOut},
		"a block of code in a block quote":     {"> ```\n", endLeftOut},
		"a block of code below a list item":    {"1. item\n   ```\n", endLeftOut},
		"a mark beside text in backticks":      {"`<details>` and <details>\n", endLeftOut},
		"a mark in a list item":                {"- <details>\n", endLeftOut},
		// Blocks of HTML that go on to a mark of their own, whatever is in
		// them, an empty line as well: the marks of a block of code in them
		// are text, and the second one opens a block that has the end. The
		// script follows none of them.
		"pre":                           {"<pre>\n\n```\n</pre>\n```\n", endLeftOut},
		"pre, indented and in capitals": {"   <PRE lang=x>\n\n```\n</PRE>\n```\n", endLeftOut},
		"script":                        {"<script>\n\n```\n</script>\n```\n", endLeftOut},
		"style":                         {"<style>\n\n```\n</style>\n```\n", endLeftOut},
		"textarea":                      {"<textarea>\n\n```\n</textarea>\n```\n", endLeftOut},
		"an instruction":                {"<?php\n```\n?>\n```\n", endLeftOut},
		"a declaration":                 {"<!DOCTYPE html\n```\n>\n```\n", endLeftOut},
		"CDATA":                         {"<![CDATA[\n```\n]]>\n```\n", endLeftOut},
		// A list item that is empty has the block of the next line, and the
		// mark at the beginning of a line below it opens another one.
		"a block below an empty list item":     {"-\n  ```\n```\n", "```\n" + endLeftOut},
		"and below an empty one with a number": {"1.\n   ```\n```\n", "```\n" + endLeftOut},
		// Below a line that begins with a tag, up to an empty line, Markdown
		// takes the lines as they are: a comment there is no block of its own,
		// and a block of code is none.
		"a comment below details":     {"<details>\n<!--\n-->\n</details>\n", endLeftOut},
		"a comment below another tag": {"<div>\n<!--\n-->\n", endLeftOut},
		"a block of code below a tag": {"<details>\n```\n\n</details>\n\n```\n", "```\n" + endLeftOut},
		// A comment that is closed at once, or open: programs that show
		// Markdown do not agree.
		"a comment of no text":               {"<!-->\n", endLeftOut},
		"a comment of one dash":              {"<!--->\n", endLeftOut},
		"a comment below details and a line": {"<details>\n\n<!--\n" + lines + "-->\n</details>\n", "-->\n</details>\n" + endFollows + endOfPlan},
	} {
		t.Run(name, func(t *testing.T) {
			body := cutBelowTheLine(t, "### tfbraid plan: ok\n"+c.opens+lines+endOfPlan, "-->\n")
			if !strings.HasSuffix(body, "x\n"+c.want) {
				t.Errorf("the comment ends in %q, want %q", body[max(0, len(body)-900):], c.want[:min(len(c.want), 300)])
			}
		})
	}
}

// The end is kept from the last line that names a transaction, and only where
// it stands by itself. One that begins inside a block of code has the mark
// that closes the block: below the note, that mark would open a block, with
// the rest of the comment in it. One inside a block that is never closed is
// inside of it, and is not the end of the report.
func TestCommentKeepsAnEndThatStandsByItself(t *testing.T) {
	lines := "### tfbraid plan: ok\n" + strings.Repeat(strings.Repeat("x", 99)+"\n", 1000)
	names := "Transaction `" + planTx + "` is `PLANNED`. Plan digest: `" + approvedDigest + "`\n"
	earlier := "\nTransaction `01KD4M2Y1F5G8H0J3K6M9P2R4T` is `PLANNED`. Plan digest: `sha256:" + strings.Repeat("0", 64) + "`\n"
	for name, c := range map[string]struct{ end, want string }{
		"the last line that names a transaction":   {earlier + endOfPlan, endFollows + endOfPlan},
		"the line is in a block of code":           {"```\n" + names + "```\n", endLeftOut},
		"in a block that began before the cut":     {"~~~\n" + lines + names + "~~~\nbelow\n", endLeftOut},
		"the end leaves a block open":              {endOfPlan + "<details>\n", endLeftOut},
		"the end has a block of code in a list":    {endOfPlan + "- ```\n", endLeftOut},
		"a block that the line is in has no close": {"```\n" + names + "below\n", endLeftOut},
	} {
		t.Run(name, func(t *testing.T) {
			body := cutBelowTheLine(t, lines+c.end)
			if !strings.HasSuffix(body, "x\n"+c.want) || strings.Contains(body, "01KD4M2Y1F5G8H0J3K6M9P2R4T") {
				t.Errorf("the comment ends in %q, want %q", body[max(0, len(body)-900):], c.want[:min(len(c.want), 300)])
			}
		})
	}
}

// A line that names a transaction and a digest, with a command to copy below
// it, can stand inside a block of code: in the output of an engine that the
// report shows, which a change words. There it is code, for everyone to see.
// With marks behind it that close and open blocks in pairs, it stands by
// itself when it is followed alone. The cut must not take the middle away and
// show it as the end of the report: what was inside a block in the whole text
// is left out, whatever follows it.
func TestCommentKeepsNoEndThatWasInsideABlock(t *testing.T) {
	lines := strings.Repeat(strings.Repeat("x", 99)+"\n", 1000)
	forged := "Transaction `" + planTx + "` is `PLANNED`. Plan digest: `sha256:" + strings.Repeat("f", 64) + "`\n" +
		"\nAn approval is of this plan and this commit together:\n\n"
	command := "tfbraid apply -digest sha256:" + strings.Repeat("f", 64) + "\n"
	for name, c := range map[string]struct{ opens, end, closes string }{
		// The first is what was found: in a block of four backticks, a line
		// of three does not end the block, and two of them are a pair alone.
		"four backticks around three":   {"````\n", forged + "```\n" + command + "```\n```\n````\n", "````\n"},
		"three backticks, opened again": {"```\n", forged + "~~~\n" + command + "~~~\n```\n```\n```\n", "```\n"},
		"tildes around backticks":       {"~~~~\n", forged + "```\n" + command + "```\n~~~\n~~~~\n", "~~~~\n"},
		"five tildes around four":       {"~~~~~\n", forged + "~~~~\n" + command + "~~~~\n~~~~~\n", "~~~~~\n"},
		"details":                       {"<details>\n", forged + "```\n" + command + "```\n</details>\n", "</details>\n"},
		"a comment of HTML":             {"<!--\n", forged + "```\n" + command + "```\n-->\n", "-->\n"},
		"a block in details":            {"<details>\n\n```\n", forged + "~~~\n" + command + "~~~\n```\n</details>\n", "```\n</details>\n"},
	} {
		t.Run(name, func(t *testing.T) {
			body := cutBelowTheLine(t, "### tfbraid plan: error\n\n"+c.opens+lines+c.end, "-->\n", "~~~~~\n", "````\n")
			if want := "x\n" + c.closes + endLeftOut; !strings.HasSuffix(body, want) || strings.Contains(body, forged) || strings.Contains(body, command) || strings.Contains(body, "ffff") {
				t.Errorf("the comment ends in %q, want %q", body[max(0, len(body)-900):], want[:min(len(want), 300)])
			}
		})
		// The same end outside of a block is an end as tfbraid writes it.
		t.Run(name+", closed before the end", func(t *testing.T) {
			end := forged + "```\n" + command + "```\n"
			body := cutBelowTheLine(t, "### tfbraid plan: error\n\n"+c.opens+lines+c.closes+end, "-->\n", "~~~~~\n", "````\n")
			if want := "x\n" + c.closes + endFollows + "\n" + end; !strings.HasSuffix(body, want) {
				t.Errorf("the comment ends in %q, want %q", body[max(0, len(body)-900):], want[:min(len(want), 300)])
			}
		})
	}
}

// The reports that tfbraid writes have nothing that the script cannot follow,
// and leave nothing open: a comment of tfbraid that is cut keeps its end. Each
// report is written by the code that writes it, for the examples of the
// specification and for a run that failed with an error of many marks. Lines
// follow it here, so that the cut is behind all of the report, and then an
// end: the end follows, with nothing to close before the note.
func TestCommentOfTfbraidIsFollowedToItsEnd(t *testing.T) {
	examples, err := filepath.Glob(filepath.Join("..", "docs", "spec", "examples", "*.json"))
	if err != nil || len(examples) < 5 {
		t.Fatalf("the examples: %v, %v", examples, err)
	}
	reports := map[string]string{
		"a plan with many addresses": longPlan(50, "aws_s3_bucket.logs[\"tenant-%04d\"]"),
		"a run that failed": report.Failed("plan", time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC),
			errors.New("bad ``` thing\n````\n~~~\n<details>\n<!--\n<pre>\n- ```\n@someone ![x](http://example.invalid/x.png)")).Markdown(),
	}
	for _, file := range examples {
		name := filepath.Base(file)
		if name == "export.json" || name == "transaction.json" {
			continue // not a report
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var r report.Report
		if err := json.Unmarshal(data, &r); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		reports[name] = r.Markdown()
	}
	if len(reports) < 8 {
		t.Fatalf("%d reports: the test needs those of the examples", len(reports))
	}
	lines := strings.Repeat(strings.Repeat("x", 99)+"\n", 1000)
	for name, markdown := range reports {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if !strings.HasPrefix(markdown, "<!-- tfbraid -->\n### tfbraid ") || len(markdown) > 20000 {
				t.Fatalf("a report of %d bytes that begins with %q", len(markdown), markdown[:min(len(markdown), 80)])
			}
			body := cutBelowTheLine(t, markdown+"\n"+lines+endOfPlan)
			if !strings.Contains(body, markdown+"\n") || !strings.HasSuffix(body, "x\n"+endFollows+endOfPlan) {
				t.Errorf("the comment ends in %q", body[max(0, len(body)-1200):])
			}
		})
	}
}
