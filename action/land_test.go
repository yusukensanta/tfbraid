//go:build !windows

package action

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sh runs a script in a directory, with an identity for commits.
func sh(t *testing.T, dir, script string) string {
	t.Helper()
	cmd := exec.Command("bash", "-ec", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// The head of the pull request is fetched before a landing, from the ref that
// GitHub keeps when the branch is gone. The landing goes on, and nothing is
// said, where that is not possible: tfbraid says what it could not check.
func TestRunLandFetchesTheHead(t *testing.T) {
	remote := t.TempDir()
	head := sh(t, remote, `git init -q -b main .
git commit -q --allow-empty -m base
git commit -q --allow-empty -m tip
git checkout -q --detach; git commit -q --allow-empty -m 'the pull request'
git update-ref refs/pull/7/head HEAD; git rev-parse HEAD; git checkout -q main`)
	for name, tt := range map[string]struct {
		clone   string
		pr      string
		fetched bool
	}{
		"the pull request":       {"git clone -q file://" + remote + " .", "o/r#7", true},
		"one without a ref":      {"git clone -q file://" + remote + " .", "o/r#8", false},
		"of another repository":  {"git clone -q file://" + remote + " .", "o/other#7", false},
		"a clone without remote": {"git init -q -b main .", "o/r#7", false},
		"a shallow clone":        {"git clone -q --depth 1 file://" + remote + " .", "o/r#7", false},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, "land")
			dir := t.TempDir()
			sh(t, dir, tt.clone)
			a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_PR"], a.env["INPUT_BASE"] = dir, tt.pr, ""
			out, code := a.run()
			if code != 0 || !strings.HasPrefix(a.read("args"), "land ") {
				t.Fatalf("exit %d, arguments %q\n%s", code, a.read("args"), out)
			}
			if strings.Contains(out, "fatal") || strings.Contains(out, "warning") {
				t.Errorf("the fetch is not quiet:\n%s", out)
			}
			cmd := exec.Command("git", "-C", dir, "cat-file", "-e", head)
			if got := cmd.Run() == nil; got != tt.fetched {
				t.Errorf("the clone has the head: %t, want %t\n%s", got, tt.fetched, out)
			}
		})
	}
}

// A landing says who runs it, as an apply does: the input, or who started the
// workflow, with a bot as an agent.
func TestRunLandPassesTheActor(t *testing.T) {
	for name, tt := range map[string]struct{ input, started, want string }{
		"the input":  {"agent:lander", "someone", " -actor agent:lander"},
		"who merged": {"", "someone", " -actor human:someone"},
		"a bot":      {"", "merger[bot]", " -actor agent:merger[bot]"},
	} {
		a := newAction(t, "land")
		a.env["INPUT_BASE"], a.env["INPUT_ACTOR"], a.env["GITHUB_ACTOR"] = "", tt.input, tt.started
		out, code := a.run()
		if args := a.read("args"); code != 0 || !strings.HasPrefix(args, "land ") || strings.Count(args, " -actor ") != 1 || !strings.Contains(args+" ", tt.want+" ") {
			t.Errorf("%s: exit %d, arguments %q\n%s", name, code, args, out)
		}
		if strings.Contains(out, "does not use the input") {
			t.Errorf("%s: a warning about an input that land uses:\n%s", name, out)
		}
	}
}

// The two words of a person reach tfbraid when they are given, and only then.
func TestRunLandPassesTheWordOfAPerson(t *testing.T) {
	for name, tt := range map[string]struct{ set, want string }{
		"none":       {"", ""},
		"unfinished": {"INPUT_UNFINISHED", " -unfinished"},
		"unmerged":   {"INPUT_UNMERGED", " -unmerged"},
	} {
		a := newAction(t, "land")
		a.env["INPUT_BASE"], a.env["INPUT_UNFINISHED"], a.env["INPUT_UNMERGED"] = "", "false", "false"
		if tt.set != "" {
			a.env[tt.set] = "true"
		}
		out, code := a.run()
		args := a.read("args")
		if code != 0 || strings.Count(args, " -un") != strings.Count(tt.want, " -un") || !strings.Contains(args, tt.want) {
			t.Errorf("%s: exit %d, arguments %q\n%s", name, code, args, out)
		}
	}
	data, err := os.ReadFile(filepath.Join("..", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"INPUT_UNFINISHED: ${{ inputs.unfinished }}\n", "INPUT_UNMERGED: ${{ inputs.unmerged }}\n", "\n  unfinished:\n", "\n  unmerged:\n"} {
		if !strings.Contains(string(data), line) {
			t.Errorf("action.yml lacks %q", line)
		}
	}
}

// The checkout of a pull request that is not merged has its head, and would
// pass for merged: the action does not land from it, unless the base branch is
// named.
func TestRunLandRefusesTheCheckoutOfAPullRequest(t *testing.T) {
	const refused = "this is the checkout of a pull request"
	for name, tt := range map[string]struct {
		ref, base string
		// sha is the variable that names what is checked out.
		sha     string
		refused bool
	}{
		"the merge commit of the test":        {"refs/pull/7/merge", "", "GITHUB_SHA", true},
		"the head":                            {"refs/pull/7/merge", "", "PR_HEAD_SHA", true},
		"with the base branch named":          {"refs/pull/7/merge", "main", "GITHUB_SHA", false},
		"another commit is checked out":       {"refs/pull/7/merge", "", "", false},
		"the base branch, as after the merge": {"refs/heads/main", "", "GITHUB_SHA", false},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, "land")
			sh(t, a.dir, "git commit -q --allow-empty -m one")
			a.env["GITHUB_REF"], a.env["INPUT_BASE"], a.env["GITHUB_SHA"] = tt.ref, tt.base, strings.Repeat("1", 40)
			if tt.sha != "" {
				a.env[tt.sha] = sh(t, a.dir, "git rev-parse HEAD")
			}
			out, code := a.run()
			if got := code == 1 && strings.Contains(out, refused) && a.read("args") == ""; got != tt.refused || !tt.refused && code != 0 {
				t.Errorf("refused: %t, exit %d\n%s", got, code, out)
			}
		})
	}
}

// A job that is run again has the checkout of its first run. The landing
// records the pushed branch as it is now, where that contains the checkout.
func TestRunLandAgainRecordsTheBranchOfNow(t *testing.T) {
	remote := t.TempDir()
	sh(t, remote, "git init -q -b main .; git commit -q --allow-empty -m one; git commit -q --allow-empty -m two")
	const named = " -base refs/remotes/origin/main"
	for name, tt := range map[string]struct {
		event, attempt, before string
		want                   bool
		code                   int
	}{
		"run again":                    {"push", "2", "git checkout -q --detach HEAD~1", true, 0},
		"the first run":                {"push", "1", "true", false, 0},
		"another event":                {"workflow_dispatch", "2", "true", false, 0},
		"a history that was rewritten": {"push", "2", "git checkout -q --detach HEAD~1; git commit -q --allow-empty -m aside", false, 1},
		"no remote":                    {"push", "2", "git remote remove origin", false, 0},
		"a shallow clone":              {"push", "2", "git fetch -q --depth 1", false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, "land")
			dir := t.TempDir()
			sh(t, dir, "git clone -q file://"+remote+" .; "+tt.before)
			for k, v := range map[string]string{"INPUT_WORKING_DIRECTORY": dir, "INPUT_BASE": "", "GITHUB_REF": "refs/heads/main", "GITHUB_EVENT_NAME": tt.event, "GITHUB_RUN_ATTEMPT": tt.attempt} {
				a.env[k] = v
			}
			out, code := a.run()
			if got := strings.Contains(a.read("args"), named); code != tt.code || got != tt.want || code != 0 && (!strings.Contains(out, "its history was rewritten") || a.read("args") != "") {
				t.Errorf("exit %d, arguments %q\n%s", code, a.read("args"), out)
			}
		})
	}
}

// A landing that is refused says why it can be, where the step is told not to
// fail for it.
func TestRunSaysWhyALandingIsBlocked(t *testing.T) {
	for command, want := range map[string]string{"land": "blocked: the change is not merged, or its apply is not finished", "apply": "blocked: another transaction is in the way"} {
		a := newAction(t, command)
		a.report(`{"schema_version": "1", "command": "` + command + `", "result": "blocked"}`)
		stub := strings.Replace(a.standIn(), `cat "$FAKE/report"`, `cat "$FAKE/report"; exit 3`, 1)
		if err := os.WriteFile(filepath.Join(a.fake, "tfbraid"), []byte(stub), 0o700); err != nil {
			t.Fatal(err)
		}
		a.env["INPUT_FAIL_ON_BLOCKED"] = "false"
		if command == "land" {
			a.env["INPUT_BASE"] = ""
		} else {
			a.env["INPUT_AUTO_APPROVE"] = "true"
		}
		if out, code := a.run(); code != 0 || !strings.Contains(out, want) {
			t.Errorf("%s: exit %d\n%s", command, code, out)
		}
	}
}

// A branch of origin is passed on by its whole name, as it is fetched. The
// branch can have moved
// a submodule to where it cannot be fetched from: the commit is all it needs.
func TestRunNamesTheBaseBranchInFull(t *testing.T) {
	remote := t.TempDir()
	sh(t, remote, `git init -q -b main . && git commit -q --allow-empty -m one && git branch release/1 && git tag origin/main && mkdir "$PWD-sub"
git -C "$PWD-sub" init -q -b main && git -C "$PWD-sub" commit -q --allow-empty -m sub
git -c protocol.file.allow=always submodule --quiet add "$PWD-sub" sub && git commit -qm sub`)
	for name, tt := range map[string]struct{ command, input, event, want string }{
		"plan, from the event":     {"plan", "", "main", "refs/remotes/origin/main"},
		"plan, a branch":           {"plan", "origin/main", "", "refs/remotes/origin/main"},
		"apply, a branch":          {"apply", "origin/release/1", "main", "refs/remotes/origin/release/1"},
		"land, a branch":           {"land", "origin/main", "", "refs/remotes/origin/main"},
		"reconcile, a branch":      {"reconcile", "origin/main", "", "refs/remotes/origin/main"},
		"plan, a commit before it": {"plan", "origin/main~1", "", "origin/main~1"},
		"plan, a whole name":       {"plan", "refs/remotes/origin/main", "", "refs/remotes/origin/main"},
		"plan, the bare name":      {"plan", "main", "", "refs/remotes/origin/main"},
		"land, the bare name":      {"land", "release/1", "", "refs/remotes/origin/release/1"},
		"reconcile, the bare name": {"reconcile", "main", "", "refs/remotes/origin/main"},
		"plan, a tag":              {"plan", "origin/main~0", "", "origin/main~0"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, tt.command)
			dir := t.TempDir()
			sh(t, dir, "git clone -q file://"+remote+" . && git -c protocol.file.allow=always submodule --quiet update --init && git config protocol.file.allow always && git -C sub config protocol.file.allow always")
			sh(t, remote, `git -C "$PWD-sub" commit -q --allow-empty -m 'for `+name+`' && git -C sub fetch -q && git -C sub checkout -q origin/main && git commit -qam 'move the submodule' && git -C "$PWD-sub" reset -q --hard HEAD~1`)
			for k, v := range map[string]string{"INPUT_WORKING_DIRECTORY": dir, "INPUT_BASE": tt.input, "GITHUB_BASE_REF": tt.event} {
				a.env[k] = v
			}
			out, code := a.run()
			if args := a.read("args") + " "; code != 0 || !strings.Contains(strings.ReplaceAll(args, "\n", " "), " -base "+tt.want+" ") || strings.Contains(out, "could not fetch") {
				t.Errorf("exit %d, arguments %q\n%s", code, args, out)
			}
			if tt.want == "refs/remotes/origin/main" && tt.command != "reconcile" && tt.input != tt.want &&
				sh(t, dir, "git rev-parse refs/remotes/origin/main") != sh(t, remote, "git rev-parse refs/heads/main") {
				t.Errorf("the branch was not fetched\n%s", out)
			}
		})
	}
}

// The bare name of a branch is the branch of origin, as origin/ before it
// says: fetched, and passed on by the whole name of its ref. A name that is
// something else, or that says where it is, or that git keeps for itself, is
// passed on as it is, and nothing is fetched for it. One that a tag has on
// another commit is refused.
func TestRunTakesTheBareNameOfABranch(t *testing.T) {
	remote := t.TempDir()
	sh(t, remote, `git init -q -b main . && git commit -q --allow-empty -m one && git tag v1 && git tag same && git tag other
git commit -q --allow-empty -m two && git branch same HEAD~1 && git branch other && git branch abc1234 && git branch release/1
git branch upstream/main && git branch V2 && git tag -a -m noted noted HEAD~1 && git branch noted && git tag -a -m noted2 noted2 && git branch noted2 && git branch v1-1-g$(git rev-parse --short=7 HEAD)
for name in FETCH_HEAD ORIG_HEAD MERGE_HEAD; do git update-ref refs/heads/$name HEAD; done`)
	described := "v1-1-g" + sh(t, remote, "git rev-parse --short=7 HEAD")
	const refused = "which one is the base is not clear"
	const cannot = "a landing must not record a commit of it that may be old"
	const unasked = "could not ask origin whether base is a branch of it"
	const kept = "base is a name that is never taken for a branch of origin without origin/ before it"
	const notBehind = "the local one is not the branch that is checked out and behind origin's"
	const symbolic = "Name the branch that it stands for"
	const gone = "git remote rename origin gone && git update-ref refs/remotes/origin/main HEAD"
	// On a commit that origin does not have, as a step before puts a branch
	// to name a commit that it trusts.
	const aside = "git commit -q --allow-empty -m aside && git branch -f main HEAD && git checkout -q --detach HEAD~1"
	const offline = "git remote set-url origin /nowhere"
	for name, tt := range map[string]struct {
		command, base, before string
		want                  string // what tfbraid is given, or what is said for a refusal
		fetched               bool
	}{
		"plan":                         {"plan", "main", "", "refs/remotes/origin/main", true},
		"apply":                        {"apply", "main", "", "refs/remotes/origin/main", true},
		"land":                         {"land", "main", "", "refs/remotes/origin/main", true},
		"reconcile, as the clone has":  {"reconcile", "main", "", "refs/remotes/origin/main", false},
		"with a FETCH_HEAD of the job": {"plan", "main", "git fetch -q origin other", "refs/remotes/origin/main", true},
		"with a slash":                 {"plan", "release/1", "", "refs/remotes/origin/release/1", true},
		"a local branch that is older": {"plan", "main", "git checkout -q -B main", "refs/remotes/origin/main", true},
		"the same, to land":            {"land", "main", "git checkout -q -B main", "refs/remotes/origin/main", true},
		// A branch that a step put on a commit, and that is not checked out:
		// what origin has under its name does not stand for it, also not
		// where that follows it.
		"a branch that origin's follows": {"plan", "main", "git branch -f main HEAD", notBehind, true},
		"such a branch, to land":         {"land", "main", "git branch -f main HEAD", notBehind, true},
		"such a branch, for reconcile":   {"reconcile", "main", "git branch -f main HEAD && git fetch -q origin main:refs/remotes/origin/main", notBehind, false},
		// A tag that only origin has, as after a checkout without tags.
		"a tag of origin on another commit": {"plan", "other", "git tag -d other", refused, true},
		"such a tag, to land":               {"land", "other", "git tag -d other", refused, true},
		"such a tag with a message":         {"plan", "noted", "git tag -d noted", refused, true},
		"a tag of origin on the commit":     {"plan", "noted2", "git tag -d noted2", "refs/remotes/origin/noted2", true},
		// A symbolic ref is not fetched: that would write what it points to.
		"origin/HEAD":             {"plan", "origin/HEAD", "", "origin/HEAD", false},
		"origin/HEAD, to land":    {"land", "origin/HEAD", "", symbolic, false},
		"a symbolic ref, to land": {"land", "release/1", "git symbolic-ref refs/remotes/origin/release/1 refs/remotes/origin/main", symbolic, false},
		// The branch of origin by the whole name of its ref is fetched, too.
		"the whole name of the ref":        {"land", "refs/remotes/origin/main", "", "refs/remotes/origin/main", true},
		"the name from remotes":            {"land", "remotes/origin/main", "", "refs/remotes/origin/main", true},
		"the whole name, origin is silent": {"land", "refs/remotes/origin/main", offline, cannot, false},
		// Origin has the branch, and the fetch fails.
		"the fetch fails":          {"plan", "release/1", "no fetch", "release/1", false},
		"the fetch fails, to land": {"land", "release/1", "no fetch", cannot, false},
		// No remote origin, and a ref of it that is left.
		"a ref of no remote, to land":          {"land", "main", gone, cannot, false},
		"a ref of no remote, with origin/":     {"land", "origin/main", gone, cannot, false},
		"a ref of no remote, for a plan":       {"plan", "main", gone, "refs/remotes/origin/main", false},
		"at, which is HEAD":                    {"reconcile", "@", "git update-ref refs/heads/@ HEAD && git fetch -q origin main:refs/remotes/origin/@", "@", false},
		"capitals, to land":                    {"land", "V2", "", kept, true},
		"capitals and no such branch, to land": {"land", "PROD-1", "", "PROD-1", true},
		"capitals, and origin is silent":       {"land", "2024-12", offline, kept, false},
		"a tag on the same commit":             {"plan", "same", "", "refs/remotes/origin/same", true},
		"a tag on another commit":              {"plan", "other", "", refused, true},
		"a tag on another, for land":           {"land", "other", "", refused, true},
		"a tag, for reconcile":                 {"reconcile", "other", "git fetch -q origin refs/heads/other:refs/remotes/origin/other", refused, true},
		"a tag and no branch":                  {"plan", "v1", "", "v1", true},
		"a tag and no branch, to land":         {"land", "v1", "", "v1", true},
		"no branch of origin":                  {"plan", "nowhere", "", "nowhere", true},
		"what follows a name":                  {"plan", "main~1", "", "main~1", true},
		"digits of an ID":                      {"plan", "abc1234", "", "abc1234", true},
		"a whole name":                         {"plan", "refs/heads/main", "", "refs/heads/main", true},
		"another place":                        {"plan", "heads/main", "", "heads/main", true},
		"HEAD":                                 {"plan", "HEAD", "", "HEAD", true},
		// A name that git keeps for itself, with a branch of that name on
		// origin: never the branch, whether git has the ref or not.
		"FETCH_HEAD":           {"plan", "FETCH_HEAD", "git fetch -q origin other", "FETCH_HEAD", true},
		"FETCH_HEAD, to land":  {"land", "FETCH_HEAD", "git fetch -q origin other", kept, true},
		"no FETCH_HEAD":        {"plan", "FETCH_HEAD", "", "FETCH_HEAD", true},
		"ORIG_HEAD":            {"plan", "ORIG_HEAD", "", "ORIG_HEAD", true},
		"MERGE_HEAD, as it is": {"reconcile", "MERGE_HEAD", "git fetch -q origin MERGE_HEAD:refs/remotes/origin/MERGE_HEAD", "MERGE_HEAD", true},
		"capitals and a digit": {"plan", "V2", "", "V2", true},
		// The name of a remote before it says where the branch is.
		"another remote":                          {"plan", "upstream/main", "git remote add upstream /nowhere", "upstream/main", true},
		"another remote, to land":                 {"land", "upstream/main", "git remote add upstream /nowhere", "upstream/main", true},
		"no such remote":                          {"plan", "upstream/main", "", "refs/remotes/origin/upstream/main", true},
		"the name of the remote":                  {"plan", "origin", "", "origin", true},
		"what git takes for no ref":               {"plan", described, "", refused, true},
		"a local branch on a commit of its own":   {"plan", "main", aside, notBehind, true},
		"such a local branch, to land":            {"land", "main", aside, notBehind, true},
		"such a local branch, for reconcile":      {"reconcile", "main", aside, notBehind, false},
		"a local branch that is ahead":            {"reconcile", "release/1", "git fetch -q origin refs/heads/release/1:refs/remotes/origin/release/1 && git branch release/1 origin/release/1 && git update-ref refs/remotes/origin/release/1 HEAD", notBehind, false},
		"such a branch, named in full":            {"plan", "refs/heads/main", aside, "refs/heads/main", true},
		"such a branch, and origin's by its name": {"land", "origin/main", aside, "refs/remotes/origin/main", true},
		// Digits of an ID are passed on, but a landing must not go by a
		// branch of that name as the clone has it.
		"digits of an ID, to land":             {"land", "abc1234", "", kept, true},
		"digits and no such branch, to land":   {"land", "cafe", "", "cafe", true},
		"digits, and origin is silent":         {"land", "cafe", offline, kept, false},
		"digits, origin is silent, for a plan": {"plan", "cafe", offline, "cafe", false},
		"a whole ID, and origin is silent":     {"land", strings.Repeat("a", 40), offline, strings.Repeat("a", 40), false},
		// Origin does not answer: that is not "origin has none".
		"no remote any more":            {"plan", "main", offline, "refs/remotes/origin/main", false},
		"no remote, for land":           {"land", "main", offline, cannot, false},
		"origin is silent, and a tag":   {"plan", "v1", offline, "v1", false},
		"origin is silent, tag to land": {"land", "v1", offline, unasked, false},
		// No origin at all: there is nothing to ask, and no branch of it.
		"no origin":              {"plan", "main", "git remote remove origin", "main", false},
		"no origin, to land":     {"land", "v1", "git remote remove origin", "v1", false},
		"a git from before 2.29": {"plan", "main", "old git", "refs/remotes/origin/main", false},
		"such a git, for land":   {"land", "main", "old git", cannot, false},
		"such a git and a tag":   {"land", "v1", "old git", "v1", false},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, tt.command)
			dir := t.TempDir()
			// As a job has it: one commit behind, and on no branch.
			sh(t, dir, "git clone -q file://"+remote+" . && git checkout -q --detach HEAD~1 && git branch -D -q main && git update-ref refs/remotes/origin/main HEAD"+
				" && git for-each-ref --format='delete %(refname)' refs/remotes/origin | grep -v -e /main$ -e /HEAD$ | git update-ref --stdin")
			if tt.before == "old git" || tt.before == "no fetch" {
				real, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				old := "#!/usr/bin/env bash\nfor a in \"$@\"; do\n  if [ \"$a\" = -h ]; then echo 'usage: git fetch [<options>]'; exit 129; fi\n" +
					"  if [ \"$a\" = --no-write-fetch-head ]; then echo 'error: unknown option' >&2; exit 129; fi\ndone\nexec '" + real + "' \"$@\"\n"
				if tt.before == "no fetch" {
					old = "#!/usr/bin/env bash\nfor a in \"$@\"; do\n  if [ \"$a\" = --no-write-fetch-head ]; then echo 'cannot reach origin' >&2; exit 1; fi\ndone\nexec '" + real + "' \"$@\"\n"
				}
				if err := os.WriteFile(filepath.Join(a.fake, "bin", "git"), []byte(old), 0o700); err != nil {
					t.Fatal(err)
				}
			} else if tt.before != "" {
				sh(t, dir, tt.before)
			}
			// All refs but the one that is passed on, and FETCH_HEAD.
			state := func() string {
				t.Helper()
				// origin/HEAD follows main. A landing also asks for the head
				// of the pull request, which has always written FETCH_HEAD.
				script := "git for-each-ref --format='%(refname) %(objectname)' | grep -v -e '^" + tt.want + " ' -e '^refs/remotes/origin/HEAD ' || true"
				if tt.command != "land" {
					script += "; echo; cat .git/FETCH_HEAD 2>/dev/null || true"
				}
				return sh(t, dir, script)
			}
			before := ""
			if !strings.Contains(tt.want, " ") {
				before = state()
			}
			a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_BASE"], a.env["GITHUB_BASE_REF"] = dir, tt.base, ""
			out, code := a.run()
			args := strings.ReplaceAll(a.read("args"), "\n", " ") + " "
			if strings.Contains(strings.ReplaceAll(out, "  git: fatal", ""), "fatal") {
				t.Errorf("an error of git in the log:\n%s", out)
			}
			if strings.Contains(tt.want, " ") {
				if code != 1 || !strings.Contains(out, tt.want) || args != " " {
					t.Fatalf("exit %d, arguments %q\n%s", code, args, out)
				}
				return
			}
			if code != 0 || !strings.Contains(args, " -base "+tt.want+" ") {
				t.Fatalf("exit %d, arguments %q\n%s", code, args, out)
			}
			failing := name == "a git from before 2.29" || name == "the fetch fails"
			if silent := strings.Contains(out, unasked); silent != (name == "no remote any more" || name == "origin is silent, and a tag" || name == "a ref of no remote, for a plan") {
				t.Errorf("warned that origin did not answer: %t\n%s", silent, out)
			}
			if warned := strings.Contains(out, "could not fetch"); warned != failing || strings.Contains(out, "git: ") != failing {
				t.Errorf("warned of a fetch: %t\n%s", warned, out)
			}
			if tt.base != "main" || !strings.HasPrefix(tt.want, "refs/") {
				// Nothing to fetch, or nothing that the next lines know of.
			} else if got := sh(t, dir, "git rev-parse refs/remotes/origin/main") == sh(t, remote, "git rev-parse refs/heads/main"); got != tt.fetched {
				t.Errorf("the branch was fetched: %t, want %t\n%s", got, tt.fetched, out)
			}
			// Nothing else was fetched: no branch for a name that is none,
			// and FETCH_HEAD is as it was.
			if after := state(); after != before {
				t.Errorf("the clone changed:\n%s\nwas:\n%s", after, before)
			}
		})
	}
}

// Which characters a name is made of is asked in the locale C, whatever the
// job has set: in other locales a range such as [a-f] or [A-Z] has more in it.
// What the script starts keeps the locale of the job.
func TestRunMatchesInTheLocaleC(t *testing.T) {
	remote := t.TempDir()
	sh(t, remote, `git init -q -b main . && git commit -q --allow-empty -m one && git commit -q --allow-empty -m two
git branch V2 && git branch abc1234 && git branch ABc && git branch 'déf1' && git branch 'ÀB'`)
	for _, locale := range []map[string]string{
		{}, {"LC_ALL": "C"}, {"LC_ALL": "en_US.UTF-8"}, {"LC_ALL": "tr_TR.UTF-8", "LANG": "tr_TR.UTF-8"},
		{"LC_COLLATE": "et_EE.UTF-8", "LC_CTYPE": "et_EE.UTF-8", "LANG": "en_US.UTF-8"}, {"LC_ALL": "C.UTF-8"}, {"LC_ALL": "no such locale"},
	} {
		for base, want := range map[string]string{
			// Capital letters and digits only: a name that git can keep for itself.
			"V2": "V2",
			// Digits of an ID.
			"abc1234": "abc1234",
			// Neither: a letter of another case, or one that is no ASCII.
			"ABc": "refs/remotes/origin/ABc", "déf1": "refs/remotes/origin/déf1", "ÀB": "refs/remotes/origin/ÀB", "main": "refs/remotes/origin/main",
		} {
			a := newAction(t, "plan")
			dir := t.TempDir()
			sh(t, dir, "git clone -q file://"+remote+" . && git checkout -q --detach && git branch -D -q main")
			a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_BASE"], a.env["GITHUB_BASE_REF"] = dir, base, ""
			for k, v := range locale {
				a.env[k] = v
			}
			out, code := a.run()
			if args := strings.ReplaceAll(a.read("args"), "\n", " ") + " "; code != 0 || !strings.Contains(args, " -base "+want+" ") {
				t.Errorf("%v, base %s: exit %d, arguments %q\n%s", locale, base, code, args, out)
			}
			// tfbraid, and so the engine, has the locale of the job.
			env := "\n" + a.read("env")
			for k, v := range locale {
				if !strings.Contains(env, "\n"+k+"="+v+"\n") {
					t.Errorf("%v: tfbraid was started without %s=%s", locale, k, v)
				}
			}
			if _, set := locale["LC_ALL"]; !set && strings.Contains(env, "\nLC_ALL=") {
				t.Errorf("%v: tfbraid was started with LC_ALL", locale)
			}
		}
	}
	// The script has no test of a range that is not made there.
	script, err := os.ReadFile("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	for n, line := range strings.Split(string(script), "\n") {
		if strings.Contains(line, "=~") && !strings.Contains(line, "[[ $1 =~ $2 ]]") && strings.ContainsAny(line, "[") && strings.Contains(line, "-") && strings.Contains(line, "=~ ^[") {
			t.Errorf("run.sh:%d tests a range outside of matches: %s", n+1, line)
		}
	}
}

// The jobs that are usual: a checkout of a pull request, which is on no
// branch, and one of a push, which is on the branch, each whole or with one
// commit only, and origin has a commit more by now. The base is the branch of
// origin under both of its names, and it is fetched where the command does.
func TestRunTakesTheBaseOfTheUsualJobs(t *testing.T) {
	for _, depth := range []string{"", "--depth 1"} {
		for _, event := range []string{"pull_request", "push"} {
			for _, base := range []string{"main", "origin/main"} {
				for _, command := range []string{"plan", "apply", "land", "reconcile"} {
					remote, dir := t.TempDir(), t.TempDir()
					sh(t, remote, "git init -q -b main . && git commit -q --allow-empty -m one && git commit -q --allow-empty -m two")
					checkout := "git clone -q " + depth + " file://" + remote + " ."
					if event == "pull_request" {
						checkout += " && git checkout -q --detach && git branch -D -q main"
					}
					sh(t, dir, checkout)
					sh(t, remote, "git commit -q --allow-empty -m three")
					a := newAction(t, command)
					a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_BASE"], a.env["GITHUB_BASE_REF"] = dir, base, ""
					out, code := a.run()
					args := strings.ReplaceAll(a.read("args"), "\n", " ") + " "
					if depth != "" && (command == "plan" || command == "apply") {
						// A plan compares with the base, and asks for the whole history.
						if code != 1 || !strings.Contains(out, "the checkout is shallow") {
							t.Errorf("%s %s, base %s, %s: exit %d\n%s", event, depth, base, command, code, out)
						}
						continue
					}
					if code != 0 || !strings.Contains(args, " -base refs/remotes/origin/main ") || strings.Contains(out, "warning") {
						t.Errorf("%s %s, base %s, %s: exit %d, arguments %q\n%s", event, depth, base, command, code, args, out)
					}
					fetched := sh(t, dir, "git rev-parse refs/remotes/origin/main") == sh(t, remote, "git rev-parse refs/heads/main")
					if fetched != (command != "reconcile") {
						t.Errorf("%s %s, base %s, %s: the branch was fetched: %t\n%s", event, depth, base, command, fetched, out)
					}
				}
			}
		}
	}
}
