//go:build !windows

package action

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// The command merge, with a stand-in for gh: the job after an apply, which
// merges the commit that was applied, or says why it did not.

const (
	// gh answers from the files of the test: the pull request and the result of
	// the merge from the one of the call, or the last one that is there. It
	// prints on both streams where it fails, as the real one does. sleep only
	// notes that it was called.
	fakeMergeGh = `#!/usr/bin/env bash
echo "gh token=${GH_TOKEN:-} $*" >>"$FAKE/gh"
# answer NAME: the file for this call of NAME, and its exit code.
answer() {
  local n
  n=$(($(cat "$FAKE/$1.count" 2>/dev/null || echo 0) + 1))
  echo "$n" >"$FAKE/$1.count"
  while [ "$n" -gt 1 ] && [ ! -e "$FAKE/$1-$n.json" ]; do n=$((n - 1)); done
  if [ -e "$FAKE/$1-$n.hangs" ]; then exec "$REAL_SLEEP" 60; fi
  cat "$FAKE/$1-$n.json"
  if [ -e "$FAKE/$1-$n.fails" ]; then echo "::warning::forged" >&2; exit 1; fi
  exit 0
}
case "$*" in
  *"-X PUT repos/o/r/pulls/7/merge-async"*) cat >>"$FAKE/request"; echo >>"$FAKE/request"; answer put ;;
  *"repos/o/r/pulls/7/merge-async/"*) answer result ;;
  *"repos/o/r/pulls/7/files?per_page=100&page="*) answer files ;;
  *"repos/o/r/pulls/7") answer pull ;;
  *"repos/o/r/rules/branches/"*) answer rules ;;
  *"body=@-"*) cat >"$FAKE/body"; [ ! -e "$FAKE/comment-fails" ] ;;
  *"repos/o/r/issues/7/comments?per_page=100"*) cat "$FAKE/comments.json" 2>/dev/null || echo "[]" ;;
  *) echo "unexpected call" >&2; exit 1 ;;
esac
`
	mergeCommit = "fedcba9876543210fedcba9876543210fedcba98"
	mergeUUID   = "630b9d5e-3f2a-4f7e-8b0c-2d5f9a8c1e42"
)

type merge struct{ *action }

// hanging is an answer that never comes.
type hanging struct{}

// The first sentences of a refusal, which say how things stand.
const (
	stillApplied    = "the change of commit `" + approvedCommit + "` is applied, and this pull request is not merged yet"
	notMerged       = "this pull request is not merged"
	isReserved      = "Its transaction is COMMITTED and keeps its reservation: other changes that touch the same resources wait for it."
	wasApplied      = "The change of commit `" + approvedCommit + "` was applied by the first attempt of this run. Whether it still is, this job cannot tell: `tfbraid status` lists its transaction if it is."
	mergedOther     = "this pull request is merged, but not at the commit that was applied"
	mergedElsewhere = "this pull request is merged, but not into the branch for which it was applied"
	saidMerged      = "GitHub reported that it merged this pull request, and the pull request itself does not show it yet"
	// What a comment says after a merge.
	isMerged  = "**tfbraid: this pull request is merged at the applied commit `" + approvedCommit + "`,** as commit `" + mergeCommit + "`."
	mergeMark = "<!-- tfbraid:merge:cdb4ee2aea69 -->\n"
)

// openPull is the pull request as GitHub describes it, with a change.
func openPull(change func(object)) object {
	p := object{
		"number": 7, "state": "open", "merged": false, "draft": false, "mergeable_state": "clean", "title": "forged", "changed_files": 1,
		"merge_commit_sha": strings.Repeat("a", 40), // of the test merge, before the merge
		"head":             object{"sha": approvedCommit, "ref": "forged", "repo": object{"id": 99}},
		"base":             object{"ref": "main", "repo": object{"id": 99}},
	}
	if change != nil {
		change(p)
	}
	return p
}

func mergedPull(change func(object)) object {
	return openPull(func(p object) {
		p["state"], p["merged"], p["merge_commit_sha"], p["mergeable_state"] = "closed", true, mergeCommit, "unknown"
		if change != nil {
			change(p)
		}
	})
}

func result(status string) object {
	d := object{"message": "forged"}
	switch status {
	case "pending": // as GitHub describes the request of newMerge
		d["uuid"], d["merge_method"], d["merge_action"], d["expected_head_sha"] = mergeUUID, "squash", "direct_merge", approvedCommit
	case "merged":
		d["sha"] = mergeCommit
	}
	return object{"status": status, "details": d}
}

// with is the answer with another detail, or without it.
func with(answer object, key string, value any) object {
	if value == nil {
		delete(at(answer, "details"), key)
	} else {
		at(answer, "details")[key] = value
	}
	return answer
}

// newMerge is a use of the command that merges, in a run that answers a plan,
// after the review of an environment: GitHub takes the request, is not done at
// the first question, and then has merged.
func newMerge(t *testing.T) *merge {
	t.Helper()
	a := newAction(t, "plan")
	a.script = "merge.sh"
	for name, script := range map[string]string{"gh": fakeMergeGh, "sleep": "#!/usr/bin/env bash\necho \"$*\" >>\"$FAKE/slept\"\n"} {
		if err := os.WriteFile(filepath.Join(a.fake, "bin", name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	a.env = map[string]string{
		"PATH": a.env["PATH"], "FAKE": a.fake, "HOME": a.fake, "RUNNER_TEMP": a.fake,
		"GITHUB_OUTPUT": a.env["GITHUB_OUTPUT"], "GITHUB_STEP_SUMMARY": a.env["GITHUB_STEP_SUMMARY"],
		"GITHUB_REPOSITORY": "o/r", "GITHUB_REPOSITORY_ID": "99", "GITHUB_RUN_ATTEMPT": "1", "GITHUB_EVENT_NAME": "workflow_run",
		"INPUT_HEAD": approvedCommit, "INPUT_PR": "o/r#7", "INPUT_BASE": "main", "INPUT_MERGE_METHOD": "squash",
		"INPUT_WORKING_DIRECTORY": ".", "INPUT_GITHUB_TOKEN": actionToken, "INPUT_COMMENT_AUTHOR": "",
	}
	if sleep, err := exec.LookPath("sleep"); err == nil {
		a.env["REAL_SLEEP"] = sleep
	}
	m := &merge{a}
	m.answers("files", []any{file("main.tf", nil)})
	m.answers("pull", openPull(nil), mergedPull(nil))
	m.answers("rules", []any{object{"type": "pull_request"}, object{"type": "required_status_checks"}})
	m.answers("put", result("pending"))
	m.answers("result", result("pending"), result("merged"))
	return m
}

// failing is an answer with which gh fails.
type failing struct{ body any }

// file is an entry of the list of files, with a change.
func file(name string, change func(object)) object {
	f := object{"filename": name, "status": "modified", "contents_url": "https://api.github.com/repos/o/r/contents/forged?ref=" + approvedCommit, "patch": "forged"}
	if change != nil {
		change(f)
	}
	return f
}

// answers sets what GitHub says to the first call and those after it. The pull
// request is asked three times before the request to merge: as it is, and
// before and after the list of its files. So its first answer counts three
// times, if there is another one.
func (m *merge) answers(name string, list ...any) {
	m.t.Helper()
	if name == "pull" && len(list) > 1 {
		list = append([]any{list[0], list[0]}, list...)
	}
	m.each(name, list...)
}

func (m *merge) each(name string, list ...any) {
	m.t.Helper()
	old, _ := filepath.Glob(filepath.Join(m.fake, name+"-*"))
	for _, f := range old {
		os.Remove(f)
	}
	for i, answer := range list {
		at := filepath.Join(m.fake, fmt.Sprintf("%s-%d", name, i+1))
		if _, ok := answer.(hanging); ok {
			answer = ""
			if err := os.WriteFile(at+".hangs", nil, 0o600); err != nil {
				m.t.Fatal(err)
			}
		}
		if f, ok := answer.(failing); ok {
			answer = f.body
			if err := os.WriteFile(at+".fails", nil, 0o600); err != nil {
				m.t.Fatal(err)
			}
		}
		text, ok := answer.(string)
		if !ok {
			raw, err := json.Marshal(answer)
			if err != nil {
				m.t.Fatal(err)
			}
			text = string(raw)
		}
		if err := os.WriteFile(at+".json", []byte(text), 0o600); err != nil {
			m.t.Fatal(err)
		}
	}
}

func (m *merge) mustMerge() {
	m.t.Helper()
	out, code := m.run()
	if code != 0 || out != "tfbraid: pull request 7 is merged at the applied commit "+approvedCommit+", as commit "+mergeCommit+"\n" {
		m.t.Errorf("exit %d\n%s", code, out)
	}
	if output := m.read("output"); output != "merged=true\nmerge-commit="+mergeCommit+"\n" {
		m.t.Errorf("outputs: %q", output)
	}
	if m.read("body") != "" {
		m.t.Errorf("a comment beside a merge:\n%s", m.read("body"))
	}
}

// mustRefuse checks all that a refusal leaves: the error, the two outputs, and
// the comment, which says first that the change is applied and still reserved.
func (m *merge) mustRefuse(word string) {
	m.t.Helper()
	lead, holds := stillApplied, isReserved
	switch {
	case word == "merged-moved":
		lead = mergedOther
	case word == "merged-base":
		lead = mergedElsewhere
	case m.env["GITHUB_RUN_ATTEMPT"] != "1":
		lead = notMerged
	}
	if m.env["GITHUB_RUN_ATTEMPT"] != "1" {
		holds = wasApplied
	}
	m.refuses(word, lead, holds)
}

func (m *merge) refuses(word, lead, holds string) {
	m.t.Helper()
	out, code := m.run()
	if code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::"+lead+" ("+word+"): ") || !strings.Contains(out, holds) || strings.Count(out, "\n") != 1 {
		m.t.Errorf("exit %d, want the refusal %s:\n%s", code, word, out)
	}
	if output := m.read("output"); output != "merged=false\nrefusal="+word+"\n" {
		m.t.Errorf("outputs: %q", output)
	}
	body := m.read("body")
	if !strings.HasPrefix(body, mergeMark+"**tfbraid: "+lead+".** "+holds+"\n\nWhy (`"+word+"`): ") || !strings.Contains(body, "\n\nWhat to do: ") {
		m.t.Errorf("the comment:\n%s", body)
	}
	if _, rest, _ := strings.Cut(body, "\n"); m.read("summary") != rest {
		m.t.Errorf("the summary:\n%s", m.read("summary"))
	}
	if strings.Contains(out+body, "forged") {
		m.t.Errorf("text of GitHub's answer:\n%s\n%s", out, body)
	}
}

func (m *merge) requests() int { return strings.Count(m.read("gh"), " -X PUT ") }

// The request names the commit, does not use a queue, and passes no rule; and
// the pull request is asked afterwards, because it alone says what happened.
func TestMergeOfTheAppliedCommit(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"merge", "squash", "rebase"} {
		m := newMerge(t)
		m.env["INPUT_MERGE_METHOD"] = method
		m.answers("put", with(result("pending"), "merge_method", method))
		m.mustMerge()
		var got map[string]any
		if err := json.Unmarshal([]byte(m.read("request")), &got); err != nil {
			t.Fatal(err)
		}
		if len(got) != 4 || got["sha"] != approvedCommit || got["merge_method"] != method || got["merge_action"] != "direct_merge" || got["bypass_rules"] != false {
			t.Errorf("the request: %v", got)
		}
		gh := "gh token=" + actionToken + " api "
		want := gh + "repos/o/r/pulls/7\n" + gh + "repos/o/r/pulls/7\n" + gh + "repos/o/r/pulls/7/files?per_page=100&page=1\n" + gh + "repos/o/r/pulls/7\n" + gh + "repos/o/r/rules/branches/main?per_page=100\n" + gh + "-X PUT repos/o/r/pulls/7/merge-async --input -\n" +
			strings.Repeat(gh+"repos/o/r/pulls/7/merge-async/"+mergeUUID+"\n", 2) + gh + "repos/o/r/pulls/7\n" +
			gh + "repos/o/r/issues/7/comments?per_page=100 --paginate\n" // to replace one, and there is none
		if calls := m.read("gh"); calls != want {
			t.Errorf("calls:\n%s\nwant:\n%s", calls, want)
		}
	}
	for name, change := range map[string]func(*merge){
		"at once":                  func(m *merge) { m.answers("put", result("merged")) },
		"a request that was there": func(m *merge) { m.answers("put", failing{result("pending")}) },
		"a question that fails":    func(m *merge) { m.answers("result", failing{"x"}, result("merged")) },
		"GitHub needs a moment":    func(m *merge) { m.answers("pull", openPull(nil), openPull(nil), failing{""}, mergedPull(nil)) },
		"an answer that is lost":   func(m *merge) { m.answers("put", failing{""}) },
		"an error of the server":   func(m *merge) { m.answers("put", failing{object{"message": "forged", "status": "502"}}) },
		"an error of the server, and a moment": func(m *merge) {
			m.answers("put", failing{object{"message": "forged", "status": "502"}})
			m.answers("pull", openPull(nil), openPull(nil), mergedPull(nil))
		},
		"an ID that is a path":           func(m *merge) { m.answers("put", object{"status": "pending", "details": object{"uuid": "../../8"}}) },
		"somebody else, after a refusal": func(m *merge) { m.answers("result", result("failed")) },
		"no rules":                       func(m *merge) { m.answers("rules", []any{}) },
		"no word about a stack":          func(m *merge) { m.answers("pull", openPull(func(p object) { p["stack"] = nil }), mergedPull(nil)) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMerge(t)
			change(m)
			m.mustMerge()
			if m.requests() != 1 || strings.Contains(m.read("gh"), "/8") {
				t.Errorf("calls:\n%s", m.read("gh"))
			}
		})
	}
	// The name of a branch can have a slash, which is no part of the path.
	m := newMerge(t)
	m.env["INPUT_BASE"] = "release/1 x"
	of := func(p object) { at(p, "base")["ref"] = "release/1 x" }
	m.answers("pull", openPull(of), mergedPull(of))
	m.mustMerge()
	if !strings.Contains(m.read("gh"), "rules/branches/release%2F1%20x?per_page=100\n") {
		t.Errorf("calls:\n%s", m.read("gh"))
	}
	// The branch as plan, apply, and land name it: origin/main is main, and
	// the rules that are asked for are those of main.
	for _, base := range []string{"origin/main", "remotes/origin/main", "refs/remotes/origin/main"} {
		m = newMerge(t)
		m.env["INPUT_BASE"] = base
		m.mustMerge()
		if calls := m.read("gh"); !strings.Contains(calls, "rules/branches/main?per_page=100\n") || strings.Contains(calls, "origin") {
			t.Errorf("base %s, calls:\n%s", base, calls)
		}
	}
	// It is never the branch that is itself called origin/main.
	m = newMerge(t)
	m.env["INPUT_BASE"] = "origin/main"
	m.answers("pull", openPull(func(p object) { at(p, "base")["ref"] = "origin/main" }))
	m.mustRefuse("base")
	if m.requests() != 0 {
		t.Errorf("a merge was asked for:\n%s", m.read("gh"))
	}
}

// Merged already: by a person who was faster, or by an earlier attempt that
// was killed before it could say so. Nothing is requested, in any attempt.
func TestMergeFindsAMergeThatIsThere(t *testing.T) {
	t.Parallel()
	for _, attempt := range []string{"1", "2"} {
		m := newMerge(t)
		m.env["GITHUB_RUN_ATTEMPT"] = attempt
		m.answers("pull", mergedPull(nil))
		m.mustMerge()
		if m.requests() != 0 {
			t.Errorf("attempt %s asked for a merge", attempt)
		}
	}
	for word, change := range map[string]func(object){
		"merged-moved": func(p object) { at(p, "head")["sha"] = strings.Repeat("e", 40) },
		"merged-base":  func(p object) { at(p, "base")["ref"] = "release" },
		"unreadable":   func(p object) { p["merge_commit_sha"] = nil },
	} {
		m := newMerge(t)
		m.answers("pull", mergedPull(change))
		m.mustRefuse(word)
	}
}

// Killed before the merge, or the run is started again weeks later: the word
// that the change is applied is of the first attempt, and the transaction can
// have been rolled back since.
func TestMergeOfASecondAttempt(t *testing.T) {
	t.Parallel()
	m := newMerge(t)
	m.env["GITHUB_RUN_ATTEMPT"] = "2"
	m.answers("pull", openPull(nil))
	m.mustRefuse("again")
	if m.requests() != 0 {
		t.Error("a second attempt asked for a merge")
	}
}

// What is seen before the request refuses, and nothing is requested.
func TestMergeRefusesBeforeItAsks(t *testing.T) {
	t.Parallel()
	pull := func(change func(object)) func(*merge) {
		return func(m *merge) { m.answers("pull", openPull(change)) }
	}
	rules := func(list any) func(*merge) { return func(m *merge) { m.answers("rules", list) } }
	many := func(n int) (list []any) {
		for range n {
			list = append(list, object{"type": "deletion"})
		}
		return list
	}
	for name, c := range map[string]struct {
		word   string
		change func(*merge)
	}{
		"closed":                        {"closed", pull(func(p object) { p["state"] = "closed" })},
		"another commit":                {"moved", pull(func(p object) { at(p, "head")["sha"] = strings.Repeat("e", 40) })},
		"another branch":                {"base", pull(func(p object) { at(p, "base")["ref"] = "Main" })},
		"another base repository":       {"base", pull(func(p object) { at(p, "base", "repo")["id"] = 98 })},
		"a fork":                        {"fork", pull(func(p object) { at(p, "head", "repo")["id"] = 98 })},
		"a fork that is gone":           {"fork", pull(func(p object) { at(p, "head")["repo"] = nil })},
		"an ID that is text":            {"fork", pull(func(p object) { at(p, "head", "repo")["id"] = "99" })},
		"a draft":                       {"draft", pull(func(p object) { p["draft"] = true })},
		"a stack":                       {"stack", pull(func(p object) { p["stack"] = object{"position": 1, "size": 2} })},
		"a stack in another form":       {"stack", pull(func(p object) { p["stack"] = false })},
		"another number":                {"unreadable", pull(func(p object) { p["number"] = 8 })},
		"no word whether it is merged":  {"unreadable", pull(func(p object) { delete(p, "merged") })},
		"no word whether it is a draft": {"unreadable", pull(func(p object) { delete(p, "draft") })},
		"no answer":                     {"unreadable", func(m *merge) { m.answers("pull", failing{openPull(nil)}) }},
		"two answers":                   {"unreadable", func(m *merge) { m.answers("pull", `{"number": 7}{"number": 7}`) }},
		"a merge queue":                 {"queue", rules([]any{object{"type": "deletion"}, object{"type": "merge_queue", "parameters": object{}}})},
		"rules that cannot be read":     {"unreadable", func(m *merge) { m.answers("rules", failing{[]any{}}) }},
		"rules that are no list":        {"unreadable", rules(object{"message": "forged"})},
		"a rule without a type":         {"unreadable", rules([]any{object{"parameters": object{}}})},
		"rules that fill the page":      {"unreadable", rules(many(100))},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMerge(t)
			c.change(m)
			m.mustRefuse(c.word)
			if m.requests() != 0 {
				t.Errorf("a merge was asked for:\n%s", m.read("gh"))
			}
		})
	}
	m := newMerge(t)
	m.answers("rules", many(99))
	m.mustMerge()
}

// What GitHub refuses, or does not say, after the request. It is asked for
// once, whatever the answer.
func TestMergeThatGitHubRefuses(t *testing.T) {
	t.Parallel()
	failed := func(state any) func(*merge) {
		return func(m *merge) {
			m.answers("result", result("failed"))
			m.answers("pull", openPull(nil), openPull(func(p object) { p["mergeable_state"] = state }))
		}
	}
	after := func(change func(object)) func(*merge) {
		return func(m *merge) {
			m.answers("result", result("failed"))
			m.answers("pull", openPull(nil), openPull(change))
		}
	}
	open := func(m *merge) { m.answers("pull", openPull(nil)) }
	for name, c := range map[string]struct {
		word   string
		change func(*merge)
	}{
		"a rule":                    {"rules", failed("blocked")},
		"a state that is not known": {"rules", failed("forged_state")},
		"no state":                  {"rules", failed(nil)},
		"a state that is a line":    {"rules", failed("dirty\nforged")},
		"behind":                    {"behind", failed("behind")},
		"a conflict":                {"conflict", failed("dirty")},
		"a push in between":         {"moved", after(func(p object) { at(p, "head")["sha"] = strings.Repeat("e", 40) })},
		"closed in between":         {"closed", after(func(p object) { p["state"] = "closed" })},
		"merged into another branch": {"merged-base", func(m *merge) {
			m.answers("pull", openPull(nil), mergedPull(func(p object) { at(p, "base")["ref"] = "release" }))
		}},
		"merged with another commit": {"merged-moved", func(m *merge) {
			m.answers("pull", openPull(nil), mergedPull(func(p object) { at(p, "head")["sha"] = strings.Repeat("e", 40) }))
		}},
		"a queue that the rules do not say": {"queue", func(m *merge) { open(m); m.answers("result", result("enqueued")) }},
		"no such call": {"unavailable", func(m *merge) {
			open(m)
			m.answers("put", failing{object{"message": "Not Found", "status": "404"}})
		}},
		"no right to merge": {"unavailable", func(m *merge) {
			open(m)
			m.answers("put", failing{object{"message": "forged", "status": "403"}})
		}},
		"no token": {"unavailable", func(m *merge) {
			open(m)
			m.answers("put", failing{object{"message": "forged", "status": "401"}})
		}},
		"a method that is not allowed": {"declined", func(m *merge) {
			open(m)
			m.answers("put", failing{object{"message": "forged", "status": "422"}})
		}},
		"too many requests": {"declined", func(m *merge) {
			open(m)
			m.answers("put", failing{object{"message": "forged", "status": "429"}})
		}},
		"declined for a conflict": {"conflict", func(m *merge) {
			m.answers("pull", openPull(func(p object) { p["mergeable_state"] = "dirty" }))
			m.answers("put", failing{object{"message": "forged", "status": "405"}})
		}},
		"never done":               {"unfinished", func(m *merge) { open(m); m.answers("result", result("pending")) }},
		"lost, and it is not":      {"unfinished", func(m *merge) { open(m); m.answers("put", failing{""}) }},
		"refused, and then silent": {"unfinished", func(m *merge) { m.answers("result", result("failed")); m.answers("pull", openPull(nil), failing{""}) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMerge(t)
			c.change(m)
			m.mustRefuse(c.word)
			if m.requests() != 1 {
				t.Errorf("%d requests", m.requests())
			}
			if n := strings.Count(m.read("slept"), "5\n"); n > 66 {
				t.Errorf("it waited %d times", n)
			}
		})
	}
}

// The words of a refusal are those that action.yml and the page of the examples name.
func TestMergeRefusalsAreDocumented(t *testing.T) {
	t.Parallel()
	script, err := os.ReadFile("merge.sh")
	if err != nil {
		t.Fatal(err)
	}
	words := map[string]bool{}
	for _, found := range regexp.MustCompile(`\brefuse ([a-z-]+) "`).FindAllStringSubmatch(string(script), -1) {
		words[found[1]] = true
	}
	if len(words) != 22 {
		t.Errorf("%d words: %v", len(words), words)
	}
	for _, file := range []string{"action.yml", examplesPage} {
		text, err := os.ReadFile(filepath.Join("..", file))
		if err != nil {
			t.Fatal(err)
		}
		// The list of this command, and not that of command approval, which
		// has some of the words as well.
		list := string(text)
		if file == "action.yml" {
			_, list, _ = strings.Cut(list, "why it was refused, in one word: ")
			list, _, _ = strings.Cut(list, "For approval, ")
		} else {
			_, list, _ = strings.Cut(list, "\n## Merge and land in the same run\n")
			list, _, _ = strings.Cut(list, "\n## Approve with a comment\n")
		}
		if list == "" {
			t.Errorf("%s has no list of the words of a merge", file)
		}
		for w := range words {
			if want := map[string]string{"action.yml": w, examplesPage: "\n| `" + w + "`"}[file]; !strings.Contains(list, want) {
				t.Errorf("%s does not name %q", file, w)
			}
		}
	}
}

// The event of the run decides which approval the apply had, and the command
// takes three: workflow_run and workflow_dispatch, after the review of an
// environment, and issue_comment, after an approval by a comment. On every
// other event it refuses with the word event before it asks GitHub anything:
// no question, no comment, and no merge, whatever else the job is given.
func TestMergeTakesTheEventsItIsMadeFor(t *testing.T) {
	t.Parallel()
	events := []string{
		"workflow_run", "workflow_dispatch", "issue_comment",
		"", " ", "pull_request", "pull_request_target", "pull_request_review", "pull_request_review_comment", "discussion_comment",
		"discussion", "issues", "push", "schedule", "merge_group", "workflow_call", "repository_dispatch", "check_suite", "check_run",
		"status", "deployment", "deployment_status", "label", "release", "create", "delete",
		"Issue_Comment", "ISSUE_COMMENT", "issue_comment ", " issue_comment", "issue_comment\n", "issue_comment\npull_request", "pull_request\nissue_comment",
		"issue_comments", "issue-comment", "issue_commen", "Workflow_Run", "workflow_run ", "workflow_run\n", "workflow_run,push", "push\nworkflow_run",
		"workflow_dispatch ", "workflow_dispatch\npush", "workflow_*", "*", "review", "comment",
	}
	var taken []string
	for _, event := range events {
		for _, comment := range []bool{false, true} {
			// What the job is given: as after a review, or as after a comment
			// that approves the merge, with all that its check needs.
			m := newMerge(t)
			run := m.run
			if comment {
				c := newCommentMerge(t, mergeLine("squash"), "squash")
				m, run = c.m, c.ask
			}
			m.env["GITHUB_EVENT_NAME"] = event
			out, code := run()
			if m.read("gh") != "" {
				if !comment {
					taken = append(taken, event)
				}
				continue
			}
			// An event that is taken, with the inputs of the other way.
			if event == "workflow_run" || event == "workflow_dispatch" || event == "issue_comment" {
				if code != 1 || m.read("output") != "" || !strings.HasPrefix(out, "::error title=tfbraid::") || strings.Count(out, "\n") != 1 {
					t.Errorf("on %q, after a comment: %v: exit %d, outputs %q\n%s", event, comment, code, m.read("output"), out)
				}
				continue
			}
			if code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::"+stillApplied+" (event): ") || strings.Count(out, "\n") != 1 ||
				!strings.Contains(out, "`workflow_run` or `workflow_dispatch`") || !strings.Contains(out, "`issue_comment`") {
				t.Errorf("on %q, after a comment: %v: exit %d\n%s", event, comment, code, out)
			}
			if output := m.read("output"); output != "merged=false\nrefusal=event\n" {
				t.Errorf("on %q, after a comment: %v: outputs %q", event, comment, output)
			}
			if summary := m.read("summary"); !strings.HasPrefix(summary, "**tfbraid: "+stillApplied+".** "+isReserved+"\n\nWhy (`event`): ") || !strings.Contains(summary, "\n\nWhat to do: ") {
				t.Errorf("on %q, after a comment: %v: the summary:\n%s", event, comment, summary)
			}
			if m.read("body") != "" || m.requests() != 0 {
				t.Errorf("on %q, after a comment: %v: a comment or a request:\n%s", event, comment, m.read("gh"))
			}
		}
	}
	if !slices.Equal(taken, []string{"workflow_run", "workflow_dispatch"}) {
		t.Errorf("after a review, a merge asks GitHub on %q, want on workflow_run and workflow_dispatch and on nothing else", taken)
	}
	// Without the variable at all, and in a second attempt, where the job
	// cannot say that the change is applied.
	m := newMerge(t)
	delete(m.env, "GITHUB_EVENT_NAME")
	if out, code := m.run(); code != 1 || m.read("gh") != "" || m.read("output") != "merged=false\nrefusal=event\n" {
		t.Errorf("exit %d, gh %q, outputs %q\n%s", code, m.read("gh"), m.read("output"), out)
	}
	m = newMerge(t)
	m.env["GITHUB_EVENT_NAME"], m.env["GITHUB_RUN_ATTEMPT"] = "pull_request_review", "2"
	if out, code := m.run(); code != 1 || m.read("gh") != "" || m.read("output") != "merged=false\nrefusal=event\n" || !strings.HasPrefix(out, "::error title=tfbraid::"+notMerged+" (event): ") {
		t.Errorf("exit %d, gh %q, outputs %q\n%s", code, m.read("gh"), m.read("output"), out)
	}
	// The two events of a review merge, and the one of a comment merges after
	// the line of a merge.
	for _, event := range []string{"workflow_run", "workflow_dispatch"} {
		m := newMerge(t)
		m.env["GITHUB_EVENT_NAME"] = event
		m.mustMerge()
	}
	newCommentMerge(t, mergeLine("squash"), "squash").mustMerge("squash")
}

func TestMergeNeedsItsInputs(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ key, value, want string }{
		"no head":                {"INPUT_HEAD", "", "set head to the commit that was applied"},
		"a short head":           {"INPUT_HEAD", approvedCommit[:12], "set head to the commit that was applied"},
		"a branch":               {"INPUT_HEAD", "main", "set head to the commit that was applied"},
		"no base":                {"INPUT_BASE", "", "set base"},
		"a base of origin/ only": {"INPUT_BASE", "origin/", "set base"},
		"no pull request":        {"INPUT_PR", "", "set pr to a pull request of this repository"},
		"of another":             {"INPUT_PR", "o/x#7", "set pr to a pull request of this repository"},
		"a path as number":       {"INPUT_PR", "o/r#7/../8", "set pr to a pull request of this repository"},
		"the pull request 0":     {"INPUT_PR", "o/r#0", "set pr to a pull request of this repository"},
		"a zero before it":       {"INPUT_PR", "o/r#07", "set pr to a pull request of this repository"},
		"only remotes/origin/":   {"INPUT_BASE", "remotes/origin/", "set base"},
		"no method":              {"INPUT_MERGE_METHOD", "", "set merge-method"},
		"another method":         {"INPUT_MERGE_METHOD", "fast-forward", "set merge-method"},
		"no token":               {"INPUT_GITHUB_TOKEN", "", "command merge needs github-token"},
		"an author with quotes":  {"INPUT_COMMENT_AUTHOR", `x" or "`, "comment-author must be"},
		"no attempt":             {"GITHUB_RUN_ATTEMPT", "", "GITHUB_RUN_ATTEMPT"},
		"no repository":          {"GITHUB_REPOSITORY_ID", "x", "GITHUB_REPOSITORY_ID"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMerge(t)
			m.env[c.key] = c.value
			out, code := m.run()
			if code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::"+c.want) || m.read("gh") != "" || m.read("output") != "" {
				t.Errorf("exit %d, gh %q, outputs %q\n%s", code, m.read("gh"), m.read("output"), out)
			}
		})
	}
}

// A comment on a refusal replaces only one that this token wrote, and a refusal
// that cannot be posted is a refusal all the same.
func TestMergeCommentsOnARefusal(t *testing.T) {
	t.Parallel()
	m := newMerge(t)
	m.env["GITHUB_RUN_ATTEMPT"] = "2"
	m.answers("pull", openPull(nil))
	m.comments([3]string{"111", bot, mergeMark + "x"}, [3]string{"222", "someone", mergeMark + "x"})
	m.mustRefuse("again")
	if calls := m.read("gh"); !strings.Contains(calls, " -X PATCH repos/o/r/issues/comments/111 ") || strings.Contains(calls, " -X POST ") {
		t.Errorf("calls:\n%s", calls)
	}
	m = newMerge(t)
	m.env["GITHUB_RUN_ATTEMPT"] = "2"
	m.answers("pull", openPull(nil))
	if err := os.WriteFile(filepath.Join(m.fake, "comment-fails"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := m.run(); code != 1 || !strings.Contains(out, " (again): ") || !strings.Contains(out, "could not write the comment") || m.read("output") != "merged=false\nrefusal=again\n" {
		t.Errorf("exit %d\n%s", code, out)
	}
}

func TestMergeGivesTheTokenToGhAlone(t *testing.T) {
	t.Parallel()
	m := newMerge(t)
	m.answers("pull", openPull(nil))
	m.answers("result", result("failed"))
	m.wrapTools("jq", "tail", "sha256sum", "cut", "cat")
	// Whatever the home directory has, the programs of jq mean what they say.
	if err := os.WriteFile(filepath.Join(m.fake, ".jq"), []byte(`def test($x): false; def startswith($x): true;`), 0o600); err != nil {
		t.Fatal(err)
	}
	m.mustRefuse("rules")
	// The stand-in of gh reads its files with cat.
	for _, line := range strings.Split(strings.TrimSpace(m.read("tool-env")), "\n") {
		if line != "" && !strings.HasPrefix(line, "cat: GH_TOKEN=") {
			t.Errorf("a program was given the token: %s", line)
		}
	}
}

// The paragraph of a plan comment says that an approval also merges, exactly
// if the output that the merge needs is set.
func TestCommentSaysThatTheRunMerges(t *testing.T) {
	t.Parallel()
	use := func(set map[string]string, report string) *action {
		a := newComment(t, report, planComment)
		a.env["GITHUB_SERVER_URL"], a.env["GITHUB_RUN_ID"], a.env["INPUT_ENVIRONMENT"] = "https://github.com", "4242", gateEnvironment
		changes(t, a, file("main.tf", nil))
		for k, v := range set {
			a.env[k] = v
		}
		if out, code := a.run(); code != 0 {
			t.Fatalf("exit %d\n%s", code, out)
		}
		return a
	}
	const also = "**It also merges:** when the apply has succeeded, the run merges this pull request at this commit into its base branch, with the method `rebase`"
	for name, c := range map[string]struct {
		set    map[string]string
		report string
		merges bool
	}{
		"with a method":        {map[string]string{"INPUT_MERGE_METHOD": "rebase"}, planReport(approvedCommit), true},
		"without":              {nil, planReport(approvedCommit), false},
		"nothing to approve":   {map[string]string{"INPUT_MERGE_METHOD": "rebase"}, strings.Replace(planReport(approvedCommit), `"ok"`, `"unsupported"`, 1), false},
		"a draft, not offered": {map[string]string{"INPUT_MERGE_METHOD": "rebase", "INPUT_ENVIRONMENT": ""}, planReport(approvedCommit), false},
	} {
		a := use(c.set, c.report)
		method := ""
		if c.merges {
			method = "rebase"
		}
		first, _, _ := strings.Cut(a.read("body"), "\n\n---\n")
		if strings.Contains(first, also) != c.merges || !strings.Contains(a.read("output"), "\nmerge-method="+method+"\n") || c.merges && strings.Contains(first, "nothing else") {
			t.Errorf("%s:\n%s\n%s", name, first, a.read("output"))
		}
	}
	for _, set := range []map[string]string{{"INPUT_MERGE_METHOD": "octopus"}, {"INPUT_MERGE_METHOD": "merge", "INPUT_ABOUT": "apply", "INPUT_ENVIRONMENT": ""}} {
		a := newComment(t, planReport(approvedCommit), planComment)
		for k, v := range set {
			a.env[k] = v
		}
		if out, code := a.run(); code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::merge-method ") || a.read("gh") != "" {
			t.Errorf("%v: exit %d\n%s", set, code, out)
		}
	}
}

// A change counts as applied only if the report says all of it.
func TestCommentSaysWhetherAChangeIsCommitted(t *testing.T) {
	t.Parallel()
	report := func(change func(rep, tx object)) string {
		tx := object{"id": "01KD4M2Y1F5G8H0J3K6M9P2R4S", "kind": "change", "status": "COMMITTED", "pr_ref": "o/r#7", "plan_digest": approvedDigest}
		rep := object{"schema_version": "1", "command": "apply", "result": "ok", "head_sha": approvedCommit, "transaction": tx}
		change(rep, tx)
		raw, err := json.Marshal(rep)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	ask := func(report, about string) (string, int) {
		a := newComment(t, report, "### tfbraid\n")
		a.env["INPUT_ABOUT"] = about
		_, code := a.run()
		return a.read("output"), code
	}
	if output, code := ask(report(func(_, _ object) {}), "apply"); code != 0 || !strings.Contains(output, "\ncommitted=true\n") {
		t.Errorf("exit %d\n%s", code, output)
	}
	for name, change := range map[string]func(rep, tx object){
		"no transaction":        func(rep, _ object) { delete(rep, "transaction") },
		"a transaction as text": func(rep, _ object) { rep["transaction"] = "COMMITTED" },
		"no ID":                 func(_, tx object) { delete(tx, "id") },
		"no kind":               func(_, tx object) { delete(tx, "kind") },
		"a rollback":            func(_, tx object) { tx["kind"] = "rollback" },
		"a repair":              func(_, tx object) { tx["kind"] = "repair" },
		"no status":             func(_, tx object) { delete(tx, "status") },
		"PARTIAL":               func(_, tx object) { tx["status"] = "PARTIAL" },
		"PLANNED":               func(_, tx object) { tx["status"] = "PLANNED" },
		"LANDED":                func(_, tx object) { tx["status"] = "LANDED" },
		"no pull request":       func(_, tx object) { delete(tx, "pr_ref") },
		"another pull request":  func(_, tx object) { tx["pr_ref"] = "o/r#70" },
		"another repository":    func(_, tx object) { tx["pr_ref"] = "o/x#7" },
		"blocked":               func(rep, _ object) { rep["result"] = "blocked" },
		"needs attention":       func(rep, _ object) { rep["result"] = "needs_attention" },
		"no commit":             func(rep, _ object) { delete(rep, "head_sha") },
	} {
		if output, code := ask(report(change), "apply"); code != 0 || !strings.Contains(output, "\ncommitted=false\n") {
			t.Errorf("%s: exit %d\n%s", name, code, output)
		}
	}
	// Of another commit, there is no output at all.
	if output, code := ask(report(func(rep, _ object) { rep["head_sha"] = strings.Repeat("e", 40) }), "apply"); code != 1 || output != "" {
		t.Errorf("another commit: exit %d\n%s", code, output)
	}
	// A plan or a landing is no apply, whatever its report has.
	for _, about := range []string{"plan", "land"} {
		if output, code := ask(report(func(rep, _ object) { rep["command"] = about }), about); code != 0 || !strings.Contains(output, "\ncommitted=false\n") {
			t.Errorf("%s: exit %d\n%s", about, code, output)
		}
	}
}

// action.yml passes on what merge.sh reads, and installs nothing for it.
func TestActionRunsTheMerge(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("..", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Runs struct{ Steps []workflowStep }
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	var runs []string
	for _, s := range file.Runs.Steps {
		if s.If == "inputs.command == 'merge'" {
			runs = append(runs, s.ID)
			for name := range newMerge(t).env {
				if strings.HasPrefix(name, "INPUT_") && s.Env[name] != "${{ inputs."+strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(name, "INPUT_"), "_", "-"))+" }}" {
					t.Errorf("%s is %q", name, s.Env[name])
				}
			}
		} else if s.ID == "inputs" {
			// It looks at the inputs of every command, and has no token.
			for name, value := range s.Env {
				if strings.Contains(strings.ToLower(name+value), "token") {
					t.Errorf("the step inputs gets %s: %s", name, value)
				}
			}
		} else if !strings.Contains(s.If, "inputs.command != 'merge'") && !strings.HasPrefix(s.If, "inputs.command == '") {
			t.Errorf("a step runs for merge, too: if %q, %s%s", s.If, s.Uses, s.Run)
		}
	}
	if !slices.Equal(runs, []string{"merge"}) {
		t.Errorf("the steps of merge: %v", runs)
	}
}

// mergeExample is what the page of the examples adds to the example of an apply.
func mergeExample(t *testing.T) (w exampleWorkflow, section string) {
	t.Helper()
	_, section, found := strings.Cut(readPage(t, examplesPage), "\n## Merge and land in the same run\n")
	if !found {
		t.Fatalf("%s has no section about a merge", examplesPage)
	}
	section, _, _ = strings.Cut(section, "\n## ")
	if err := yaml.Unmarshal([]byte(mergeText(t, section)), &w); err != nil {
		t.Fatalf("the example: %v", err)
	}
	return w, section
}

// mergeText is the YAML of that section: the two jobs that it adds.
func mergeText(t *testing.T, section string) string {
	t.Helper()
	_, text, _ := strings.Cut(section, "\n```yaml\n")
	text, _, found := strings.Cut(text, "\n```\n")
	if !found {
		t.Fatalf("%s has no example of a merge", examplesPage)
	}
	return text + "\n"
}

// The job with the strongest token has one step, and gets everything from the
// jobs before it that ran no code of the pull request.
func TestMergeIsAJobOfItsOwn(t *testing.T) {
	t.Parallel()
	const committed, method = "${{ steps.applied.outputs.committed }}", "${{ steps.comment.outputs.merge-method }}"
	example, section := mergeExample(t)
	for _, line := range []string{"`merge-method: " + method + "`", "`outputs: { committed: \"" + committed + "\" }`"} {
		if !strings.Contains(section, line) {
			t.Errorf("%s does not say to add %s", examplesPage, line)
		}
	}
	for name, c := range map[string]struct {
		w    exampleWorkflow
		base string
	}{examplesPage: {example, "main"}} {
		merge, land := c.w.Jobs["merge"], c.w.Jobs["land"]
		if !maps.Equal(merge.Permissions, map[string]string{"contents": "write", "pull-requests": "write"}) || merge.Environment != nil {
			t.Errorf("%s: the job merge may %v, in the environment %v", name, merge.Permissions, merge.Environment)
		}
		if merge.If != "needs.applied.outputs.committed == 'true' && needs.comment.outputs.merge-method != ''" || !reflect.DeepEqual(merge.Needs, []any{"comment", "applied"}) {
			t.Errorf("%s: the job merge runs if %v, and needs %v", name, merge.If, merge.Needs)
		}
		if merge.Timeout != 15 {
			t.Errorf("%s: the job merge may take %d minutes: merge.sh takes up to eleven", name, merge.Timeout)
		}
		if len(merge.Steps) != 1 {
			t.Fatalf("%s: the job merge has %d steps", name, len(merge.Steps))
		}
		step := merge.Steps[0]
		for k, v := range map[string]string{
			"command": "merge", "head": "${{ needs.comment.outputs.commit }}", "pr": "${{ github.repository }}#${{ needs.comment.outputs.number }}",
			"base": c.base, "merge-method": "${{ needs.comment.outputs.merge-method }}", "github-token": "${{ github.token }}",
		} {
			if step.With[k] != v {
				t.Errorf("%s: %s is %q", name, k, step.With[k])
			}
		}
		if len(step.With) != 6 || !strings.HasPrefix(step.Uses, "yusukensanta/tfbraid@") || step.ContinueOnError != nil {
			t.Errorf("%s: the step %+v", name, step)
		}
		if land.If != "needs.merge.outputs.merged == 'true'" || merge.Outputs["merged"] != "${{ steps.merge.outputs.merged }}" || land.Permissions["contents"] != "read" {
			t.Errorf("%s: the job land runs if %v, and may %v", name, land.If, land.Permissions)
		}
		if checkout := land.Steps[0]; !strings.HasPrefix(checkout.Uses, "actions/checkout@") || checkout.With["ref"] != c.base || checkout.With["fetch-depth"] != "0" {
			t.Errorf("%s: the checkout of the landing: %+v", name, checkout)
		}
		if last := land.Steps[len(land.Steps)-1].With; last["command"] != "land" || last["unmerged"]+last["unfinished"]+last["base"] != "" {
			t.Errorf("%s: the landing: %v", name, last)
		}
		// Nobody else may write contents, the job that applies least of all.
		for other, job := range c.w.Jobs {
			if other != "merge" && job.Permissions["contents"] == "write" {
				t.Errorf("%s: the job %s may write contents", name, other)
			}
		}
	}
	if example.Jobs["land"].Environment != "tfbraid-base" {
		t.Errorf("the environment of the landing: %v", example.Jobs["land"].Environment)
	}
}

// GitHub said that it merged, and the pull request cannot be read, or does not
// show it: the text says what GitHub reported, and not that nothing happened.
func TestMergeThatGitHubReportedAndNobodySees(t *testing.T) {
	t.Parallel()
	for name, after := range map[string]any{"open": openPull(nil), "no answer": failing{""}} {
		m := newMerge(t)
		m.answers("pull", openPull(nil), after)
		m.refuses("unfinished", saidMerged, isReserved)
		if t.Failed() {
			t.Fatal(name)
		}
	}
}

// What a refusal says to do fits how things stand.
func TestMergeRefusalsSayWhatToDo(t *testing.T) {
	t.Parallel()
	put := func(answer any) func(*merge) {
		return func(m *merge) { m.answers("pull", openPull(nil)); m.answers("put", answer) }
	}
	for name, c := range map[string]struct {
		change func(*merge)
		want   []string
		never  string
	}{
		"merged with another commit": {func(m *merge) {
			m.answers("pull", mergedPull(func(p object) { at(p, "head")["sha"] = strings.Repeat("e", 40) }))
		}, []string{"without an apply", "`tfbraid status`", "`tfbraid land`", "`tfbraid reconcile`"}, "erge it by hand"},
		"merged into another branch": {func(m *merge) {
			m.answers("pull", mergedPull(func(p object) { at(p, "base")["ref"] = "release" }))
		}, []string{"`tfbraid status`", "`tfbraid rollback`", "so `main` does not have the change"}, "erge it by hand"},
		"in the queue already": {put(result("enqueued")), []string{"in the merge queue of `main` already", "Wait for the queue; there is nothing to add."}, "Add it"},
		// The token of a job merged a workflow file in the trial, so that is no reason to name.
		"a rule": {func(m *merge) {
			m.answers("pull", openPull(func(p object) { p["mergeable_state"] = "blocked" }))
			m.answers("result", result("failed"))
		}, []string{"A rule of `main` is not met", "does not allow the method `squash`.", "See what the page of the pull request asks for."}, "workflow file"},
		"the token":  {put(failing{object{"status": "403"}}), []string{"does not let this token merge", "GitHub Enterprise Server"}, "did not accept"},
		"the method": {put(failing{object{"status": "422"}}), []string{"did not accept the request", "does not allow the method `squash`"}, "Enterprise"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMerge(t)
			c.change(m)
			out, code := m.run()
			for _, text := range append(c.want, "What to do: ") {
				if code != 1 || !strings.Contains(m.read("body"), text) {
					t.Errorf("exit %d, the comment lacks %q:\n%s\n%s", code, text, m.read("body"), out)
				}
			}
			if strings.Contains(m.read("body"), c.never) {
				t.Errorf("the comment has %q:\n%s", c.never, m.read("body"))
			}
		})
	}
}

// A request that was pending before is somebody else's if it differs. It is
// waited for, and what comes of it at the applied commit is landed; but the
// log and a comment say what it did not follow.
func TestMergeByTheRequestOfSomebodyElse(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		key   string
		value any
		want  string
	}{
		"another method":     {"merge_method", "merge", "the method of merging"},
		"no word of it":      {"merge_method", nil, "the method of merging"},
		"with the queue":     {"merge_action", "default", "the direct merge, without a queue"},
		"past the rules":     {"bypass_rules", true, "that no rule is bypassed"},
		"rules in text":      {"bypass_rules", "false", "that no rule is bypassed"},
		"for another commit": {"expected_head_sha", strings.Repeat("e", 40), "the commit"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMerge(t)
			m.answers("put", failing{with(result("pending"), c.key, c.value)})
			out, code := m.run()
			said := "\n::warning title=tfbraid::the merge was the request of somebody else, which differed from the one of this job in: " + c.want + "\n"
			if code != 0 || !strings.HasSuffix(out, said) || m.read("output") != "merged=true\nmerge-commit="+mergeCommit+"\n" {
				t.Errorf("exit %d, outputs %q\n%s", code, m.read("output"), out)
			}
			if body := m.read("body"); body != mergeMark+isMerged+" It was merged by a request that somebody else had made before this job asked, and that request differed from the one of this job in: "+c.want+".\n" {
				t.Errorf("the comment:\n%s", body)
			}
			// It can come to nothing, or to another commit, like our own.
			m = newMerge(t)
			m.answers("put", failing{with(result("pending"), c.key, c.value)})
			m.answers("pull", openPull(nil), mergedPull(func(p object) { at(p, "head")["sha"] = strings.Repeat("e", 40) }))
			m.mustRefuse("merged-moved")
		})
	}
	// The same as ours is ours, whether bypass_rules is named or not.
	m := newMerge(t)
	m.answers("put", failing{with(result("pending"), "bypass_rules", false)})
	m.mustMerge()
}

// The comment of a refusal does not outlive the merge, and a merge makes no
// comment of its own. Neither can fail the job, or nobody would land.
func TestMergeBringsItsCommentUpToDate(t *testing.T) {
	t.Parallel()
	for _, attempt := range []string{"1", "2"} {
		m := newMerge(t)
		m.env["GITHUB_RUN_ATTEMPT"] = attempt
		m.answers("pull", mergedPull(nil))
		m.comments([3]string{"111", bot, mergeMark + "not merged"}, [3]string{"222", "someone", mergeMark + "x"})
		out, code := m.run()
		if body := m.read("body"); code != 0 || body != mergeMark+isMerged+"\n" || !strings.Contains(m.read("gh"), " -X PATCH repos/o/r/issues/comments/111 ") {
			t.Errorf("exit %d\n%s\n%s", code, out, body)
		}
	}
	m := newMerge(t)
	m.answers("pull", mergedPull(nil))
	m.comments([3]string{"111", bot, mergeMark + "not merged"})
	if err := os.WriteFile(filepath.Join(m.fake, "comment-fails"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := m.run(); code != 0 || m.read("output") != "merged=true\nmerge-commit="+mergeCommit+"\n" || !strings.Contains(out, "tfbraid: warning: could not update the comment") {
		t.Errorf("exit %d, outputs %q\n%s", code, m.read("output"), out)
	}
}

// The time is bound by the clock and not by the number of questions: a call
// that hangs is ended, and the wait for GitHub ends as a whole. The limits are
// made short here, in a copy of the script.
func TestMergeEndsWhereGitHubHangs(t *testing.T) {
	text, err := os.ReadFile("merge.sh")
	if err != nil {
		t.Fatal(err)
	}
	lib, err := os.ReadFile("github.sh")
	if err != nil {
		t.Fatal(err)
	}
	shared, err := os.ReadFile("shared.sh")
	if err != nil {
		t.Fatal(err)
	}
	short, limit := string(text), "\none_call=30\n"
	if strings.Count(string(lib), limit) != 1 {
		t.Fatal("github.sh has another limit")
	}
	for from, to := range map[string]string{"\nwhole_merge=300\n": "\nwhole_merge=3\n", "until=$((SECONDS + 30))\n": "until=$((SECONDS + 1))\n"} {
		if strings.Count(short, from) != 1 {
			t.Fatalf("merge.sh has %q %d times", from, strings.Count(short, from))
		}
		short = strings.Replace(short, from, to, 1)
	}
	// So that only the clock can end the wait.
	short = strings.Replace(short, "i < whole_merge / 5 && ", "", 1)
	for name, c := range map[string]struct {
		word   string
		change func(*merge)
	}{
		"at the first question": {"unreadable", func(m *merge) { m.answers("pull", hanging{}) }},
		"at the files":          {"unreadable", func(m *merge) { m.answers("pull", openPull(nil)); m.answers("files", hanging{}) }},
		"at the request":        {"unfinished", func(m *merge) { m.answers("put", hanging{}); m.answers("pull", openPull(nil)) }},
		"at every result":       {"unfinished", func(m *merge) { m.answers("result", hanging{}); m.answers("pull", openPull(nil)) }},
		"afterwards":            {"unfinished", func(m *merge) { m.answers("result", result("failed")); m.answers("pull", openPull(nil), hanging{}) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMerge(t)
			c.change(m)
			m.script = filepath.Join(m.fake, "merge.sh")
			for name, content := range map[string]string{"merge.sh": short, "shared.sh": string(shared), "github.sh": strings.Replace(string(lib), limit, "\none_call=2\n", 1)} {
				if err := os.WriteFile(filepath.Join(m.fake, name), []byte(content), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			start := time.Now()
			m.mustRefuse(c.word)
			if took := time.Since(start); took > 20*time.Second {
				t.Errorf("it took %s", took)
			}
			if left, _ := filepath.Glob(filepath.Join(m.fake, "tfbraid-github.*")); left != nil {
				t.Errorf("files that were left: %v", left)
			}
		})
	}
}

// changes has the stand-in of gh say which files the pull request changes.
func changes(t *testing.T, a *action, files ...any) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(a.fake, "bin", "gh"), []byte(fakeMergeGh), 0o700); err != nil {
		t.Fatal(err)
	}
	m := &merge{a}
	m.answers("files", files)
	m.answers("pull", openPull(func(p object) { p["changed_files"] = len(files) }))
}

const (
	runsActions = "files in `.github/`, which say what GitHub Actions runs"
	saysOwners  = "a `CODEOWNERS` file, which says who has to review"
	saysChecks  = "files in `.tfbraid/`, which say what tfbraid checks by"
)

// controlFile is a file that a run does not merge, with what is said of it.
type controlFile struct{ name, before, status, want string }

var controlFiles = map[string]controlFile{
	"a workflow that is added":         {".github/workflows/ci.yml", "", "added", runsActions},
	"one that is changed":              {".github/workflows/ci.yml", "", "modified", runsActions},
	"one that is removed":              {".github/workflows/ci.yml", "", "removed", runsActions},
	"one that is renamed away":         {"old/ci.yml", ".github/workflows/ci.yml", "renamed", runsActions},
	"one that is renamed to it":        {".github/workflows/ci.yml", "old/ci.yml", "renamed", runsActions},
	"an action of the repository":      {".github/actions/x/run.sh", "", "modified", runsActions},
	"other letters":                    {".GitHub/Workflows/ci.yml", "", "added", runsActions},
	"a link in place of the directory": {".github", "", "added", runsActions},
	"owners at the top":                {"CODEOWNERS", "", "modified", saysOwners},
	"owners in docs":                   {"docs/CODEOWNERS", "", "added", saysOwners},
	"owners in other letters":          {"Docs/CodeOwners", "", "added", saysOwners},
	"owners in .github":                {".github/CODEOWNERS", "", "added", runsActions + "; " + saysOwners},
	"the settings of tfbraid":          {".tfbraid/config.yaml", "", "modified", saysChecks},
	"the policy, removed":              {".tfbraid/policy.yaml", "", "removed", saysChecks},
	"a link in place of .tfbraid":      {".tfbraid", "", "added", saysChecks},
}

func (c controlFile) entry() object {
	return file(c.name, func(f object) {
		f["status"] = c.status
		if c.before != "" {
			f["previous_filename"] = c.before
		}
		if c.status == "removed" { // which commit GitHub names there is not known
			f["contents_url"] = "https://api.github.com/repos/o/r/contents/forged?ref=" + strings.Repeat("d", 40)
		}
	})
}

// An approval of an apply is about resources. What decides about later runs is
// merged by a person, and the comment before the approval says so.
func TestMergeLeavesControlFilesToAPerson(t *testing.T) {
	t.Parallel()
	for name, c := range controlFiles {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// On the second page, behind files that do not count.
			var first []any
			for i := range 100 {
				first = append(first, file(fmt.Sprintf("a%d.tf", i), nil))
			}
			m := newMerge(t)
			m.answers("files", first, []any{c.entry()})
			m.answers("pull", openPull(func(p object) { p["changed_files"] = 101 }))
			m.mustRefuse("control-files")
			body := m.read("body")
			if m.requests() != 0 || !strings.Contains(body, " is not asked about: "+c.want+".\n") {
				t.Errorf("%d requests, the comment:\n%s", m.requests(), body)
			}
			for _, hidden := range []string{"ci.yml", "run.sh", "config.yaml", "policy.yaml", "a7.tf"} {
				if strings.Contains(body+m.read("summary"), hidden) {
					t.Errorf("the name of a file is posted:\n%s", body)
				}
			}

			a := newComment(t, planReport(approvedCommit), planComment)
			a.env["GITHUB_SERVER_URL"], a.env["GITHUB_RUN_ID"], a.env["INPUT_ENVIRONMENT"], a.env["INPUT_MERGE_METHOD"] = "https://github.com", "4242", gateEnvironment, "merge"
			changes(t, a, c.entry())
			out, code := a.run()
			said := "and nothing else. **The run will not merge this pull request,** because it changes files that decide about later runs: " + c.want + ". After the apply, a person merges it.\n\n---\n"
			if code != 0 || !strings.Contains(a.read("body"), said) || strings.Contains(a.read("body"), "It also merges") ||
				!strings.Contains(a.read("output"), "\nmerge-method=\n") || !strings.Contains(a.read("output"), "\napprovable=true\n") {
				t.Errorf("exit %d\n%s\n%s\n%s", code, out, a.read("body"), a.read("output"))
			}
		})
	}
	// Names that only look alike decide nothing.
	m := newMerge(t)
	var list []any
	for _, name := range []string{"github/x", ".github.md", "modules/.github/x", "a/.tfbraid/config.yaml", ".tfbraid-old/x", "src/CODEOWNERS", "docs/a/CODEOWNERS", "CODEOWNERS.md", ".gitignore"} {
		list = append(list, file(name, nil))
	}
	m.answers("files", list)
	of := func(p object) { p["changed_files"] = len(list) }
	m.answers("pull", openPull(of), mergedPull(of))
	m.mustMerge()
	// A merge that is there already is a merge, whatever it changed.
	m = newMerge(t)
	m.answers("files", []any{file(".github/workflows/ci.yml", nil)})
	m.answers("pull", mergedPull(nil))
	m.mustMerge()
}

// A list that is not certainly the whole one of the applied commit refuses.
func TestMergeNeedsTheWholeListOfFiles(t *testing.T) {
	t.Parallel()
	one := []any{file("main.tf", nil)}
	with := func(change func(object)) []any { return []any{file("main.tf", change)} }
	count := func(n any) object { return openPull(func(p object) { p["changed_files"] = n }) }
	full := func() (list []any) {
		for i := range 100 {
			list = append(list, file(fmt.Sprintf("a%d.tf", i), nil))
		}
		return list
	}
	// Each page is whole, so that only the limit is in the way.
	thirty := func() (pages []any) {
		for i := range 30 {
			var page []any
			for j := range 100 {
				page = append(page, file(fmt.Sprintf("a%d-%d.tf", i, j), nil))
			}
			pages = append(pages, page)
		}
		return pages
	}
	moved := openPull(func(p object) { at(p, "head")["sha"] = strings.Repeat("e", 40) })
	for name, c := range map[string]struct{ pull, files []any }{
		"no answer":                          {[]any{count(1)}, []any{failing{one}}},
		"no list":                            {[]any{count(1)}, []any{object{"message": "forged"}}},
		"no JSON":                            {[]any{count(1)}, []any{"forged"}},
		"empty":                              {[]any{count(1)}, []any{[]any{}}},
		"no file at all":                     {[]any{count(0)}, []any{[]any{}}},
		"no count":                           {[]any{count(nil)}, []any{one}},
		"a count that is text":               {[]any{count("1")}, []any{one}},
		"fewer than there are":               {[]any{count(2)}, []any{one}},
		"more than there are":                {[]any{count(1)}, []any{[]any{file("a.tf", nil), file("b.tf", nil)}}},
		"one of them twice, and one counted": {[]any{count(1)}, []any{[]any{file("a.tf", nil), file("a.tf", nil)}}},
		"one of them twice":                  {[]any{count(2)}, []any{[]any{file("a.tf", nil), file("a.tf", nil)}}},
		"the second page fails":              {[]any{count(101)}, []any{full(), failing{one}}},
		"as many as GitHub lists":            {[]any{count(3000)}, thirty()},
		"an entry without a name":            {[]any{count(1)}, []any{with(func(f object) { delete(f, "filename") })}},
		"an entry without a status":          {[]any{count(1)}, []any{with(func(f object) { delete(f, "status") })}},
		"renamed, and not from where":        {[]any{count(1)}, []any{with(func(f object) { f["status"] = "renamed" })}},
		"an entry of another commit":         {[]any{count(1)}, []any{with(func(f object) { f["contents_url"] = "x?ref=" + strings.Repeat("e", 40) })}},
		"an entry of no commit":              {[]any{count(1)}, []any{with(func(f object) { delete(f, "contents_url") })}},
		"another commit before the list":     {[]any{count(1), moved, count(1)}, []any{one}},
		"another commit after the list":      {[]any{count(1), count(1), moved}, []any{one}},
		"another count after the list":       {[]any{count(1), count(1), count(2)}, []any{one}},
		"no answer after the list":           {[]any{count(1), count(1), failing{""}}, []any{one}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMerge(t)
			m.each("pull", c.pull...)
			m.each("files", c.files...)
			m.mustRefuse("unreadable")
			if m.requests() != 0 || !strings.Contains(m.read("body"), "the whole list of the files") {
				t.Errorf("%d requests\n%s", m.requests(), m.read("body"))
			}
		})
	}
	// The comment does not promise what it cannot tell.
	a := newComment(t, planReport(approvedCommit), planComment)
	a.env["GITHUB_SERVER_URL"], a.env["GITHUB_RUN_ID"], a.env["INPUT_ENVIRONMENT"], a.env["INPUT_MERGE_METHOD"] = "https://github.com", "4242", gateEnvironment, "merge"
	changes(t, a, "forged")
	if out, code := a.run(); code != 0 || !strings.Contains(a.read("body"), "**The run will not merge this pull request,** because GitHub did not give the whole list of the files") || !strings.Contains(a.read("output"), "\nmerge-method=\n") {
		t.Errorf("exit %d\n%s\n%s", code, out, a.read("body"))
	}
}
