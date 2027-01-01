//go:build !windows

package action

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Who pushed to the branch of the pull request does not approve it. Each test
// goes through both ways of approving: the reviewers of an environment, and a
// comment.

type wayToApprove struct {
	*gate
	pass, refuse func(string)
	print        func() string
}

func bothWays(t *testing.T, test func(*testing.T, *wayToApprove)) {
	t.Helper()
	t.Run("review", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		test(t, &wayToApprove{g, g.mustPass, g.mustRefuse, func() string { out, _ := g.ask(); return out }})
	})
	t.Run("comment", func(t *testing.T) {
		t.Parallel()
		g := newCommentGate(t)
		test(t, &wayToApprove{g.gate, g.mustPass, func(want string) { g.t.Helper(); g.mustRefuse(want, asksPushes) }, func() string { out, _ := g.ask(); return out }})
	})
}

const pushedOwn = "the approver pushed to the branch of the pull request, and this counts also if the commit is not in it any more: someone else has to approve"

func TestApprovalIsOfSomebodyWhoDidNotPush(t *testing.T) {
	t.Parallel()
	a, b, c := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	other := person(pusher, "pusher")
	// Under a login that no other answer has: it was changed since.
	me := person(reviewer, "renamed")
	for name, pushes := range map[string][]any{
		"the last commit":        {pushOf("push", a, approvedCommit, me), pushOf("branch_creation", noCommit, a, other)},
		"an earlier commit":      {pushOf("push", b, approvedCommit, other), pushOf("push", a, b, me), pushOf("branch_creation", noCommit, a, other)},
		"the first commit":       {pushOf("push", a, approvedCommit, other), pushOf("branch_creation", noCommit, a, me)},
		"by force":               {pushOf("push", b, approvedCommit, other), pushOf("force_push", a, b, me), pushOf("branch_creation", noCommit, a, other)},
		"what is gone":           {pushOf("force_push", b, approvedCommit, other), pushOf("push", a, b, me), pushOf("branch_creation", noCommit, a, other)},
		"a merge into it":        {pushOf("pr_merge", a, approvedCommit, me), pushOf("branch_creation", noCommit, a, other)},
		"in a way not known yet": {pushOf("forged", a, approvedCommit, me), pushOf("branch_creation", noCommit, a, other)},
		"after the last commit":  {pushOf("push", approvedCommit, b, me), pushOf("branch_creation", noCommit, approvedCommit, other)},
		"to a branch of that name that was deleted": {
			pushOf("branch_creation", noCommit, approvedCommit, other), pushOf("branch_deletion", c, noCommit, other),
			pushOf("push", b, c, me), pushOf("branch_creation", noCommit, b, other),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bothWays(t, func(t *testing.T, w *wayToApprove) {
				w.pushes = pushes
				w.refuse(pushedOwn)
				if out := w.print(); !strings.Contains(out, `the input self-approval: "true" allows it`) || strings.Contains(out, "renamed") {
					t.Errorf("the refusal: %s", out)
				}
			})
			bothWays(t, func(t *testing.T, w *wayToApprove) {
				w.pushes = pushes
				w.env["INPUT_SELF_APPROVAL"] = "true"
				w.pass("reviewer")
				if calls := w.read("gh"); strings.Contains(calls, "/activity") {
					t.Errorf("with self-approval it asked who pushed:\n%s", calls)
				}
			})
		})
	}
	t.Run("on the second page", func(t *testing.T) {
		t.Parallel()
		bothWays(t, func(t *testing.T, w *wayToApprove) {
			w.pushes = []any{pushOf("push", a, approvedCommit, other)}
			w.write("pushes-2", []any{pushOf("branch_creation", noCommit, a, me)})
			w.refuse(pushedOwn)
		})
	})

	for name, pushes := range map[string][]any{
		"a login alike is not the person": {pushOf("branch_creation", noCommit, approvedCommit, person(pusher, "reviewer"))},
		"an ID that begins the same":      {pushOf("branch_creation", noCommit, approvedCommit, person(210, "other"))},
		// Who is behind an app is not known. That is a limit of ADR 0009.
		"an app": {pushOf("branch_creation", noCommit, approvedCommit, object{"id": 31, "login": "app[bot]", "type": "Bot"})},
		"the token of a job, before the last commit": {
			pushOf("push", a, approvedCommit, other), pushOf("branch_creation", noCommit, a, object{"id": 77, "login": "github-actions[bot]", "type": "Bot"}),
		},
		"in another order":            {pushOf("branch_creation", noCommit, a, other), pushOf("push", b, approvedCommit, other), pushOf("force_push", a, b, other)},
		"back to an earlier commit":   {pushOf("force_push", b, approvedCommit, other), pushOf("push", approvedCommit, b, other), pushOf("branch_creation", noCommit, approvedCommit, other)},
		"who only deleted an earlier": {pushOf("branch_creation", noCommit, approvedCommit, other), pushOf("branch_deletion", a, noCommit, me), pushOf("branch_creation", noCommit, a, other)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bothWays(t, func(t *testing.T, w *wayToApprove) {
				w.pushes = pushes
				w.pass("reviewer")
			})
		})
	}
	// Of two reviewers the one who did not push is enough.
	t.Run("another reviewer", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		g.approvals = []any{
			approvalOf("approved", gateEnvironment, person(reviewer, "reviewer")), approvalOf("approved", gateEnvironment, person(22, "second")),
		}
		g.pushes = []any{pushOf("branch_creation", noCommit, approvedCommit, me)}
		g.mustPass("second")
	})
	// Who is refused anyway is told so, and nothing more is asked.
	t.Run("who opened the pull request", func(t *testing.T) {
		t.Parallel()
		bothWays(t, func(t *testing.T, w *wayToApprove) {
			w.pull["user"] = me
			if out := w.print(); !strings.Contains(out, "the approver started the plan or opened the pull request: someone else") || strings.Contains(w.read("gh"), "/activity") {
				t.Errorf("%s\n%s", out, w.read("gh"))
			}
		})
	})
	t.Run("one started the plan and the other pushed", func(t *testing.T) {
		t.Parallel()
		g := newGate(t)
		g.approvals = []any{
			approvalOf("approved", gateEnvironment, person(restarter, "restarter")), approvalOf("approved", gateEnvironment, person(reviewer, "reviewer")),
		}
		g.pushes = []any{pushOf("branch_creation", noCommit, approvedCommit, me)}
		g.mustRefuse(pushedOwn)
	})
}

// A list that may lack a push, or that nobody can read, is no list in which
// the approver is not.
func TestApprovalNeedsToKnowEveryPush(t *testing.T) {
	t.Parallel()
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	other := person(pusher, "pusher")
	first := func() object { return pushOf("branch_creation", noCommit, approvedCommit, other) }
	with := func(key string, value any) []any { o := first(); o[key] = value; return []any{o} }
	without := func(key string) []any { o := first(); delete(o, key); return []any{o} }
	// So many that all but the first are of the same two commits.
	many := func(n int) []any {
		all := []any{first()}
		for len(all) < n {
			all = append(all, pushOf("force_push", approvedCommit, approvedCommit, other))
		}
		return all
	}
	const (
		part, who, unreadable = "lacks a part", "GitHub does not say of every push", "what GitHub says about who pushed to the branch of the pull request cannot be read"
		long                  = "has more than 1000 pushes"
	)
	for name, c := range map[string]struct {
		pushes any
		want   string
	}{
		"an empty list":                  {[]any{}, "GitHub has no list of who pushed"},
		"not the last commit":            {[]any{pushOf("branch_creation", noCommit, a, other)}, "does not have the approved commit " + approvedCommit},
		"the last one only before":       {[]any{pushOf("push", approvedCommit, a, other), pushOf("branch_creation", noCommit, b, other)}, "does not have the approved commit"},
		"no beginning":                   {[]any{pushOf("push", a, approvedCommit, other)}, part},
		"a circle and no beginning":      {[]any{pushOf("force_push", a, approvedCommit, other), pushOf("push", approvedCommit, a, other)}, part},
		"a gap":                          {[]any{pushOf("push", b, approvedCommit, other), pushOf("branch_creation", noCommit, a, other)}, part},
		"1001 pushes":                    {many(1001), long},
		"an actor that is null":          {with("actor", nil), who},
		"no actor":                       {without("actor"), who},
		"an actor without an ID":         {with("actor", object{"login": "pusher"}), who},
		"an ID that is a text":           {with("actor", object{"id": "11", "login": "pusher"}), who},
		"an ID with a fraction":          {with("actor", object{"id": json.RawMessage("21.5"), "login": "pusher"}), who},
		"an actor without a login":       {with("actor", object{"id": pusher}), who},
		"one of two has no actor":        {[]any{pushOf("push", a, approvedCommit, other), pushOf("branch_creation", noCommit, a, nil)}, who},
		"a deletion has no actor":        {[]any{first(), pushOf("branch_deletion", approvedCommit, noCommit, nil)}, who},
		"another branch":                 {with("ref", "refs/heads/change2"), unreadable},
		"a tag of that name":             {with("ref", "refs/tags/change"), unreadable},
		"no branch":                      {without("ref"), unreadable},
		"no kind":                        {without("activity_type"), unreadable},
		"no commit after":                {without("after"), unreadable},
		"no commit before":               {without("before"), unreadable},
		"a short commit":                 {with("before", "0000000"), unreadable},
		"a commit after of no form":      {[]any{first(), pushOf("push", approvedCommit, "forged", other)}, unreadable},
		"a deletion that left something": {[]any{first(), pushOf("branch_deletion", noCommit, a, other)}, unreadable},
		"a push that left nothing":       {[]any{first(), pushOf("push", approvedCommit, noCommit, other)}, unreadable},
		"an entry that is no object":     {[]any{first(), "forged"}, unreadable},
		"no list":                        {object{"message": "forged"}, unreadable},
		"nothing":                        {"", unreadable},
		"no JSON":                        {"::warning::forged", unreadable},
		"null":                           {"null", unreadable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bothWays(t, func(t *testing.T, w *wayToApprove) {
				w.pushes = c.pushes
				w.refuse(c.want)
			})
			bothWays(t, func(t *testing.T, w *wayToApprove) {
				w.pushes = c.pushes
				w.env["INPUT_SELF_APPROVAL"] = "true"
				w.pass("reviewer")
			})
		})
	}
	t.Run("1000 pushes", func(t *testing.T) {
		t.Parallel()
		bothWays(t, func(t *testing.T, w *wayToApprove) {
			w.pushes = many(1000)
			w.pass("reviewer")
		})
	})
	t.Run("more over two pages", func(t *testing.T) {
		t.Parallel()
		bothWays(t, func(t *testing.T, w *wayToApprove) {
			w.pushes = many(600)
			w.write("pushes-2", many(401))
			w.refuse(long)
		})
	})
	// As gh does it for an answer of 403, or after a page.
	t.Run("an error", func(t *testing.T) {
		t.Parallel()
		bothWays(t, func(t *testing.T, w *wayToApprove) {
			w.write("pushes-fail", "")
			w.refuse("GitHub did not say who pushed to the branch of the pull request (permission contents: read?)")
		})
	})
	t.Run("a list without an end", func(t *testing.T) {
		t.Parallel()
		bothWays(t, func(t *testing.T, w *wayToApprove) {
			w.write("pushes-endless", "")
			w.refuse(long)
			if _, err := os.Stat(filepath.Join(w.fake, "pushes-fetched")); err == nil {
				t.Error("all of it was fetched")
			}
		})
	})
}

// The name of a branch is text of who made it. It is asked for as a value of a
// URL, compared whole, and never printed.
func TestApprovalAsksForTheBranchByItsWholeName(t *testing.T) {
	t.Parallel()
	for name, coded := range map[string]string{
		"claude/issue-1":            "claude%2Fissue-1",
		"x&ref=main":                "x%26ref%3Dmain",
		"x#forged":                  "x%23forged",
		"x%2Fy+z":                   "x%252Fy%2Bz",
		"$(touch${IFS}forged)`id`;": "%24%28touch%24%7BIFS%7Dforged%29%60id%60%3B",
		"änderung":                  "%C3%A4nderung",
		"refs/heads/change":         "refs%2Fheads%2Fchange",
	} {
		t.Run(coded, func(t *testing.T) {
			t.Parallel()
			bothWays(t, func(t *testing.T, w *wayToApprove) {
				at(w.pull, "head")["ref"] = name
				w.branch = coded
				w.pushes = []any{pushOf("branch_creation", noCommit, approvedCommit, person(pusher, "pusher"))}
				// First the list of another branch.
				w.refuse("what GitHub says about who pushed to the branch of the pull request cannot be read")
				w.pushes.([]any)[0].(object)["ref"] = "refs/heads/" + name
				w.pass("reviewer")
			})
		})
	}
	for what, ref := range map[string]any{"null": nil, "a number": 7, "empty": ""} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			at(g.pull, "head")["ref"] = ref
			g.mustRefuse("cannot be read: it names no branch")
		})
	}
}

// The list of who pushed is read up to a bound, and its size says whether it
// came whole. On a machine that does not say how long the answer is, nobody
// can tell: it is a refusal that names the machine, with the word runner, and
// not one that sends the reader to the permissions of the token.
func TestApprovalRefusesWhereTheSizeOfTheAnswerIsNotTold(t *testing.T) {
	t.Parallel()
	for name, wc := range map[string]string{"wc fails": "cat >/dev/null; exit 1", "wc says no number": "cat >/dev/null; echo many"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t)
			if err := os.WriteFile(filepath.Join(g.fake, "bin", "wc"), []byte("#!/usr/bin/env bash\n"+wc+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			out, code := g.ask()
			if code != 1 || out != "::error title=tfbraid::this machine does not say how long the answer of GitHub is, and an answer without an end is not read\n" || g.read("output") != "refusal=runner\n" {
				t.Errorf("exit %d, outputs %q\n%s", code, g.read("output"), out)
			}
			if calls := g.read("gh"); !strings.Contains(calls, "/activity?") {
				t.Errorf("who pushed was not asked:\n%s", calls)
			}
		})
	}
}
