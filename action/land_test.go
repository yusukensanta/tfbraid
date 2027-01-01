//go:build !windows

package action

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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
	t.Parallel()
	remote := t.TempDir()
	head := sh(t, remote, `git init -q -b main .
git commit -q --allow-empty -m base
git commit -q --allow-empty -m tip
git checkout -q --detach; git commit -q --allow-empty -m 'the pull request'
git update-ref refs/pull/7/head HEAD; git update-ref refs/pull/07/head HEAD; git rev-parse HEAD; git checkout -q main`)
	for name, tt := range map[string]struct {
		clone   string
		pr      string
		fetched bool
	}{
		"the pull request":  {"git clone -q file://" + remote + " .", "o/r#7", true},
		"one without a ref": {"git clone -q file://" + remote + " .", "o/r#8", false},
		// No number that GitHub gives (pull_number of shared.sh), though the
		// remote has a ref of that name.
		"a zero before it":       {"git clone -q file://" + remote + " .", "o/r#07", false},
		"of another repository":  {"git clone -q file://" + remote + " .", "o/other#7", false},
		"a clone without remote": {"git init -q -b main .", "o/r#7", false},
		"a shallow clone":        {"git clone -q --depth 1 file://" + remote + " .", "o/r#7", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	const refused = "this is the checkout of a pull request"
	for name, tt := range map[string]struct {
		ref, base string
		// sha is the variable that names what is checked out.
		sha     string
		refused bool
	}{
		"the merge commit of the test":        {"refs/pull/7/merge", "", "GITHUB_SHA", true},
		"the head":                            {"refs/pull/7/merge", "", "PR_HEAD_SHA", true},
		"with the base commit named":          {"refs/pull/7/merge", strings.Repeat("1", 40), "GITHUB_SHA", false},
		"another commit is checked out":       {"refs/pull/7/merge", "", "", false},
		"the base branch, as after the merge": {"refs/heads/main", "", "GITHUB_SHA", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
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
	t.Parallel()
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
		// The history is read as it was fetched: no object stands for another.
		"an object in the place of another": {"push", "2", "git checkout -q --detach HEAD~1; git commit -q --allow-empty -m aside; git replace --graft origin/main HEAD", false, 1},
		"a shallow clone":                   {"push", "2", "git fetch -q --depth 1", false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
		"plan, the bare name":      {"plan", "main", "", "main"},
		"land, a whole name":       {"land", "refs/remotes/origin/release/1", "", "refs/remotes/origin/release/1"},
		"reconcile, the bare name": {"reconcile", "main", "", "main"},
		"plan, a tag":              {"plan", "origin/main~0", "", "origin/main~0"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, tt.command)
			if tt.command == "apply" {
				a.env["INPUT_AUTO_APPROVE"] = "true"
			}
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

// The script fetches the branch of origin only where the base names it as
// origin/NAME or by the whole name of that ref, and passes that ref on. What
// any other name stands for is for tfbraid to say: it is passed on as it is,
// and nothing is fetched for it. A landing takes no such name: it would
// record what the clone has, which may be old. No fetch changes FETCH_HEAD or
// any ref but the one that is meant.
func TestRunFetchesOnlyTheBranchOfOrigin(t *testing.T) {
	t.Parallel()
	remote := t.TempDir()
	sh(t, remote, `git init -q -b main . && git commit -q --allow-empty -m one && git tag v1
git commit -q --allow-empty -m two && git branch other && git branch abc1234 && git branch cafe && git branch release/1
git branch upstream/main && git branch V2 && git update-ref refs/heads/FETCH_HEAD HEAD
git update-ref refs/pull/7/head $(git commit-tree -m pull -p HEAD 'HEAD^{tree}')`)
	pull := sh(t, remote, "git rev-parse refs/pull/7/head")
	const cannot = "could not fetch the base branch from origin, and a landing must not record a commit of it that may be old"
	const notForm = "base is not a branch of origin in the form origin/NAME, and not the whole ID of a commit"
	const notice = "base is not of the form origin/NAME, so nothing was fetched for it"
	const offline = "git remote set-url origin /nowhere"
	const symbolic = "git update-ref refs/remotes/origin/release/1 HEAD && git symbolic-ref refs/remotes/origin/release/1 refs/remotes/origin/main"
	// The clone is set up to fetch every branch onto the local one, as a
	// mirror is, and has a local branch that such a fetch would move.
	const mirror = "git config --add remote.origin.fetch '+refs/heads/*:refs/heads/*' && git branch main HEAD && git branch other HEAD"
	// A fetch is only from a remote that is configured.
	const noRemote = "git remote remove origin && git update-ref refs/remotes/origin/main HEAD && git init -q --bare origin && git push -q ./origin $(git commit-tree -m other 'HEAD^{tree}'):refs/heads/main"
	const noHead = "git remote set-head origin -d"
	const main, mainOfOrigin = "refs/remotes/origin/main", "origin/main"
	type row struct {
		command, base, before string
		want                  string // what tfbraid is given, or what is said for a refusal
		fetched               bool   // whether origin/main is as origin has it afterwards
	}
	rows := map[string]row{
		"plan":                         {"plan", mainOfOrigin, "", main, true},
		"apply":                        {"apply", mainOfOrigin, "", main, true},
		"land":                         {"land", mainOfOrigin, "", main, true},
		"reconcile, as the clone has":  {"reconcile", mainOfOrigin, "", main, false},
		"the name from remotes":        {"plan", "remotes/origin/main", "", main, true},
		"the whole name of the ref":    {"land", "refs/remotes/origin/main", "", main, true},
		"with a slash":                 {"plan", "origin/release/1", "", "refs/remotes/origin/release/1", false},
		"with a FETCH_HEAD of the job": {"plan", mainOfOrigin, "git fetch -q origin other", main, true},
		"the same, to land":            {"land", mainOfOrigin, "git fetch -q origin other", main, true},
		"a clone that mirrors":         {"plan", mainOfOrigin, mirror, main, true},
		"such a clone, to land":        {"land", mainOfOrigin, mirror, main, true},
		"a clone without origin/HEAD":  {"plan", mainOfOrigin, noHead, main, true},
		"such a clone, for a landing":  {"land", mainOfOrigin, noHead, main, true},
		"no remote of that name":       {"plan", mainOfOrigin, noRemote, main, false},
		"no such remote, to land":      {"land", mainOfOrigin, noRemote, cannot, false},
		"no such remote, to reconcile": {"reconcile", mainOfOrigin, noRemote, main, false},
		// A symbolic ref is not fetched: that would write what it points to.
		"origin/HEAD":                {"plan", "origin/HEAD", "", "refs/remotes/origin/HEAD", false},
		"origin/HEAD, to land":       {"land", "origin/HEAD", "", cannot, false},
		"origin/HEAD, for reconcile": {"reconcile", "origin/HEAD", "", "refs/remotes/origin/HEAD", false},
		"a symbolic ref":             {"plan", "origin/release/1", symbolic, "refs/remotes/origin/release/1", false},
		"a symbolic ref, to land":    {"land", "origin/release/1", symbolic, cannot, false},
		// The fetch fails.
		"no remote any more":            {"plan", mainOfOrigin, offline, main, false},
		"no remote, to land":            {"land", mainOfOrigin, offline, cannot, false},
		"what git says":                 {"plan", mainOfOrigin, "loud git", main, false},
		"a git from before 2.29":        {"plan", mainOfOrigin, "old git", main, true},
		"a branch that origin has not":  {"land", "origin/nowhere", "", cannot, false},
		"the whole ID of a commit":      {"land", "ID", "", "ID", false},
		"the whole ID, for a plan":      {"plan", "ID", "", "ID", false},
		"the whole ID, origin is gone":  {"land", "ID", offline, "ID", false},
		"a name of the length of an ID": {"land", strings.Repeat("A", 40), "", notForm, false},
		"an ID of another length":       {"land", strings.Repeat("a", 64), "", notForm, false},
	}
	// Every other name is passed on unread, and a landing takes none of them.
	for _, base := range []string{
		"main", "main~1", "origin/main~0", "origin/main^0", "origin/main@{0}", "refs/remotes/origin/main^{commit}", "FETCH_HEAD", "HEAD", "@", "V2", "cafe", "abc1234",
		"v1", "tags/v1", "refs/tags/v1", "heads/main", "refs/heads/main", "upstream/main", "origin", "remotes/origin", "nowhere", "refs/remotes/upstream/main",
	} {
		rows["plan with "+base] = row{"plan", base, "git fetch -q origin other", base, false}
		rows["reconcile with "+base] = row{"reconcile", base, "git fetch -q origin other", base, false}
		rows["land with "+base] = row{"land", base, "git fetch -q origin other", notForm, false}
	}
	for name, tt := range rows {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAction(t, tt.command)
			if tt.command == "apply" {
				a.env["INPUT_AUTO_APPROVE"] = "true"
			}
			dir := t.TempDir()
			// As a job has it: one commit behind, and on no branch.
			sh(t, dir, "git clone -q file://"+remote+" . && git checkout -q --detach HEAD~1 && git branch -D -q main && git update-ref refs/remotes/origin/main HEAD"+
				" && git for-each-ref --format='delete %(refname)' refs/remotes/origin | grep -v -e /main$ -e /HEAD$ | git update-ref --stdin")
			if tt.base == "ID" {
				tt.base = sh(t, dir, "git rev-parse HEAD")
				tt.want = tt.base
			}
			switch tt.before {
			case "":
			case "old git", "loud git":
				real, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				// One that does not know the option, and one whose fetch
				// fails with what a remote can put into the message.
				fake := "#!/usr/bin/env bash\nfor a in \"$@\"; do\n  if [ \"$a\" = -h ]; then echo 'usage: git fetch [<options>]'; exit 129; fi\n" +
					"  if [ \"$a\" = --no-write-fetch-head ]; then echo 'error: unknown option' >&2; exit 129; fi\ndone\nexec '" + real + "' \"$@\"\n"
				if tt.before == "loud git" {
					fake = "#!/usr/bin/env bash\nfor a in \"$@\"; do\n  if [ \"$a\" = --refmap= ]; then printf 'remote: said\\r\\033[2K::error::this\\a\\n' >&2; exit 1; fi\ndone\nexec '" + real + "' \"$@\"\n"
				}
				if err := os.WriteFile(filepath.Join(a.fake, "bin", "git"), []byte(fake), 0o700); err != nil {
					t.Fatal(err)
				}
			default:
				sh(t, dir, tt.before)
			}
			// All refs but the one that is meant, and FETCH_HEAD. origin/HEAD
			// follows main.
			state := func() string {
				t.Helper()
				return sh(t, dir, "git for-each-ref --format='%(refname) %(objectname)' | grep -v -e '^"+tt.want+" ' -e '^refs/remotes/origin/HEAD ' || true; echo; cat .git/FETCH_HEAD 2>/dev/null || true")
			}
			before, was := state(), sh(t, dir, "git rev-parse refs/remotes/origin/main")
			a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_BASE"], a.env["GITHUB_BASE_REF"] = dir, tt.base, ""
			out, code := a.run()
			if is := sh(t, dir, "git rev-parse refs/remotes/origin/main"); !tt.fetched && is != was {
				t.Errorf("origin/main is %s, and was %s\n%s", is, was, out)
			}
			if got := sh(t, dir, "git rev-parse -q --verify refs/remotes/origin/HEAD || true"); tt.before == noHead && got != "" {
				t.Errorf("the fetch made origin/HEAD: %s", got)
			}
			args := strings.ReplaceAll(a.read("args"), "\n", " ") + " "
			if strings.ContainsAny(out, "\r\x1b\a") {
				t.Errorf("control characters in the log: %q", out)
			}
			// Nothing else was fetched, and FETCH_HEAD is as it was, but
			// where git cannot leave it.
			if after := state(); after != before && tt.before != "old git" {
				t.Errorf("the clone changed:\n%s\nwas:\n%s", after, before)
			}
			if fetched := sh(t, dir, "git rev-parse refs/remotes/origin/main") == sh(t, remote, "git rev-parse refs/heads/main"); fetched != tt.fetched {
				t.Errorf("origin/main was fetched: %t, want %t\n%s", fetched, tt.fetched, out)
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
			unfetched := name == "no remote of that name" || name == "origin/HEAD" || name == "a symbolic ref" || name == "no remote any more" || name == "what git says"
			if warned := strings.Contains(out, "warning: could not fetch the base branch"); warned != unfetched {
				t.Errorf("warned of a fetch: %t, want %t\n%s", warned, unfetched, out)
			}
			if said := strings.Contains(out, "  git: "); said != unfetched || tt.before == "loud git" && !regexp.MustCompile(`(?m)^::stop-commands::[0-9a-f]{32}\n  git: remote: said\[2K::error::this\n::[0-9a-f]{32}::$`).MatchString(out) {
				t.Errorf("what git said: %t\n%s", said, out)
			}
			if noted := strings.Contains(out, notice); noted != (tt.command == "plan" && tt.want == tt.base && !strings.HasPrefix(name, "the whole ID")) {
				t.Errorf("said that nothing was fetched: %t\n%s", noted, out)
			}
			if old := strings.Contains(out, "this git is older than 2.29"); old != (tt.before == "old git") {
				t.Errorf("said that git is old: %t\n%s", old, out)
			}
			// A landing has the commit of the pull request, which no branch
			// has, and FETCH_HEAD is not what brought it.
			if got := sh(t, dir, "git cat-file -t "+pull+" 2>/dev/null || true"); (got == "commit") != (tt.command == "land" && tt.before != offline) {
				t.Errorf("the commit of the pull request is %q here", got)
			}
		})
	}
}

// Which characters a name is made of is asked in the locale C, whatever the
// job has set: in other locales a range such as [a-f] or [A-Z] has more in it.
// What the script starts keeps the locale of the job.
func TestRunMatchesInTheLocaleC(t *testing.T) {
	t.Parallel()
	remote := t.TempDir()
	sh(t, remote, `git init -q -b main . && git commit -q --allow-empty -m one`)
	id := sh(t, remote, "git rev-parse HEAD")
	for _, locale := range []map[string]string{
		{}, {"LC_ALL": "C"}, {"LC_ALL": "en_US.UTF-8"}, {"LC_ALL": "tr_TR.UTF-8", "LANG": "tr_TR.UTF-8"},
		{"LC_COLLATE": "et_EE.UTF-8", "LC_CTYPE": "et_EE.UTF-8", "LANG": "en_US.UTF-8"}, {"LC_ALL": "C.UTF-8"}, {"LC_ALL": "no such locale"},
	} {
		// The whole ID of a commit is the one base of a landing that is no
		// branch of origin: small letters a to f and digits, and nothing
		// that some locale has between them.
		for base, taken := range map[string]bool{id: true, strings.ToUpper(id): false, id[:39] + "B": false, id[:38] + "é": false, id[:39] + "é": false} {
			a := newAction(t, "land")
			dir := t.TempDir()
			sh(t, dir, "git clone -q file://"+remote+" .")
			a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_BASE"], a.env["GITHUB_BASE_REF"] = dir, base, ""
			for k, v := range locale {
				a.env[k] = v
			}
			out, code := a.run()
			args := strings.ReplaceAll(a.read("args"), "\n", " ") + " "
			if !taken {
				if code != 1 || args != " " || !strings.Contains(out, "base is not a branch of origin in the form origin/NAME") {
					t.Errorf("%v, base %s: exit %d, arguments %q\n%s", locale, base, code, args, out)
				}
				continue
			}
			if code != 0 || !strings.Contains(args, " -base "+base+" ") {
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
// commit only, and origin has a commit more by now. origin/main is fetched
// where the command does, and main is passed on as it is.
func TestRunTakesTheBaseOfTheUsualJobs(t *testing.T) {
	t.Parallel()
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
					if command == "apply" {
						a.env["INPUT_AUTO_APPROVE"] = "true"
					}
					out, code := a.run()
					args := strings.ReplaceAll(a.read("args"), "\n", " ") + " "
					if depth != "" && (command == "plan" || command == "apply") {
						// A plan compares with the base, and asks for the whole history.
						if code != 1 || !strings.Contains(out, "the checkout is shallow") {
							t.Errorf("%s %s, base %s, %s: exit %d\n%s", event, depth, base, command, code, out)
						}
						continue
					}
					fetched := sh(t, dir, "git rev-parse refs/remotes/origin/main") == sh(t, remote, "git rev-parse refs/heads/main")
					if base == "main" {
						// The name is for tfbraid: the branch of origin as
						// the clone has it, or the local one of a push. A
						// landing does not go by that.
						if refused := code == 1 && strings.Contains(out, "write origin/NAME"); fetched || refused != (command == "land") || !refused && (code != 0 || !strings.Contains(args, " -base main ")) {
							t.Errorf("%s %s, base %s, %s: exit %d, fetched %t, arguments %q\n%s", event, depth, base, command, code, fetched, args, out)
						}
						continue
					}
					if code != 0 || !strings.Contains(args, " -base refs/remotes/origin/main ") || strings.Contains(out, "warning") {
						t.Errorf("%s %s, base %s, %s: exit %d, arguments %q\n%s", event, depth, base, command, code, args, out)
					}
					if fetched != (command != "reconcile") {
						t.Errorf("%s %s, base %s, %s: the branch was fetched: %t\n%s", event, depth, base, command, fetched, out)
					}
				}
			}
		}
	}
}

// The whole ID of a commit has the length of the IDs of the repository: with
// another length it is a name that a ref can have.
func TestRunTakesAWholeIDOfTheRepository(t *testing.T) {
	t.Parallel()
	for base, taken := range map[string]bool{strings.Repeat("a", 64): true, strings.Repeat("a", 40): false} {
		a := newAction(t, "land")
		dir := t.TempDir()
		if out, err := exec.Command("git", "-C", dir, "init", "-q", "--object-format=sha256").CombinedOutput(); err != nil {
			t.Skipf("this git makes no repository of SHA-256: %s", out)
		}
		a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_BASE"] = dir, base
		out, code := a.run()
		if args := strings.ReplaceAll(a.read("args"), "\n", " ") + " "; taken != (code == 0 && strings.Contains(args, " -base "+base+" ")) || !taken && (code != 1 || args != " ") {
			t.Errorf("base of %d digits: exit %d, arguments %q\n%s", len(base), code, args, out)
		}
	}
}

// Every command that records who ran it is told by the script, also where
// nobody set the input: the tfbraid of the job can be one from before its own
// default knew a bot, and would record the bot as a person.
func TestRunAlwaysPassesTheActor(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"apply", "land", "recover", "rollback", "reconcile"} {
		for started, want := range map[string]string{"dependabot[bot]": "agent:dependabot[bot]", "someone": "human:someone", "": "human:unknown"} {
			a := newAction(t, command)
			a.env["INPUT_ACTOR"], a.env["GITHUB_ACTOR"] = "", started
			switch command {
			case "apply":
				a.env["INPUT_AUTO_APPROVE"] = "true"
			case "reconcile":
				a.env["INPUT_APPLY_BASE"], a.env["INPUT_BASE"] = "true", ""
			}
			out, code := a.run()
			args := strings.Split(strings.TrimSpace(a.read("args")), " ")
			at := slices.Index(args, "-actor")
			if code != 0 || args[0] != command || at < 0 || at+1 >= len(args) || args[at+1] != want || strings.Count(a.read("args"), " -actor ") != 1 {
				t.Errorf("%s, started by %q: exit %d, arguments %q, want -actor %s\n%s", command, started, code, args, want, out)
			}
		}
	}
}
