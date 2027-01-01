//go:build !windows

package action

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pullRequestJob makes a repository at origin whose base branch names one
// coordinator and whose pull request 7 names another, and returns the
// directory of a clone as actions/checkout makes it for a pull request: one
// commit, the merge commit of the pull request, and no branch of origin.
func pullRequestJob(t *testing.T) (remote, clone, places string) {
	t.Helper()
	remote, clone, places = t.TempDir(), t.TempDir(), t.TempDir()
	sh(t, remote, `git init -q -b main .
mkdir .tfbraid
echo 'coordinator: sqlite:`+places+`/base.db' >.tfbraid/config.yaml
echo 'terraform {}' >main.tf
git add -A; git commit -q -m base
git checkout -q -b change
echo 'coordinator: sqlite:`+places+`/change.db' >.tfbraid/config.yaml
git commit -q -a -m change
git update-ref refs/pull/7/merge HEAD
git checkout -q main`)
	sh(t, clone, `git init -q .
git remote add origin 'file://`+remote+`'
git fetch -q --depth 1 origin +refs/pull/7/merge:refs/remotes/pull/7/merge
git checkout -q --detach refs/remotes/pull/7/merge`)
	return remote, clone, places
}

// inPullRequestJob is the environment of a job for a pull request into main.
func (a *action) inPullRequestJob(dir string) {
	for name, value := range map[string]string{
		"INPUT_WORKING_DIRECTORY": dir, "INPUT_BASE": "", "INPUT_COORDINATOR": "",
		"GITHUB_EVENT_NAME": "pull_request", "GITHUB_BASE_REF": "main", "GITHUB_REF": "refs/pull/7/merge",
	} {
		a.env[name] = value
	}
}

// In a job for a pull request, tfbraid reads the settings of status and of
// export from the base of the pull request, and the checkout of such a job has
// no branch of origin. The action fetches it, and tfbraid, the real one,
// reads what the base branch says and not what the change says.
func TestRunFetchesTheBaseOfThePullRequestForItsSettings(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"status", "export"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			remote, clone, places := pullRequestJob(t)
			// Without the fetch, tfbraid ends with the error that asks for it.
			a := newAction(t, command)
			a.inPullRequestJob(clone)
			a.env["TFBRAID_BIN"] = a.real
			a.changed("\nsettings_base\n", "\n")
			out, code := a.run()
			if code != 1 || !strings.Contains(out, "Fetch the base branch into the clone before this command") {
				t.Fatalf("without the fetch: exit %d\n%s", code, out)
			}

			a = newAction(t, command)
			a.inPullRequestJob(clone)
			a.env["TFBRAID_BIN"] = a.real
			out, _ = a.run()
			if got, want := sh(t, clone, "git rev-parse refs/remotes/origin/main"), sh(t, remote, "git rev-parse refs/heads/main"); got != want {
				t.Fatalf("origin/main of the clone is %s, and origin has %s\n%s", got, want, out)
			}
			// Nothing is recorded at the coordinator, and tfbraid says which
			// one it looked at: that of the base branch.
			if !strings.Contains(out, "sqlite:"+filepath.Join(places, "base.db")) || strings.Contains(out, "change.db") ||
				strings.Contains(out, "Fetch the base branch") || strings.Contains(out, "warning") {
				t.Errorf("tfbraid did not read the settings of the base branch:\n%s", out)
			}
			// The fetch changes nothing else: the clone is as shallow as it
			// was, and what is checked out is the pull request.
			if got := sh(t, clone, "git rev-parse --is-shallow-repository; git rev-parse HEAD"); got != "true\n"+sh(t, clone, "git rev-parse refs/remotes/pull/7/merge") {
				t.Errorf("the clone changed: %s", got)
			}
		})
	}
}

// The base of the pull request is fetched for every command that tfbraid
// reads its settings from it for, by the rule of tfbraid (baseOfSettings):
// its base is HEAD, and the job is one for a pull request. A command that is
// given another base reads that one, and nothing is fetched for its settings.
func TestRunFetchesTheBaseOfThePullRequestWhereTfbraidNeedsIt(t *testing.T) {
	t.Parallel()
	const dispatch = "workflow_dispatch"
	for name, tt := range map[string]struct {
		command, base, baseRef, event string
		fetched                       bool
		// passed is the base that tfbraid is given, or "" for none.
		passed string
	}{
		"status":                              {"status", "", "main", "pull_request", true, ""},
		"export":                              {"export", "", "main", "pull_request", true, ""},
		"status in a job for no pull request": {"status", "", "", "push", false, ""},
		"export in a job for no pull request": {"export", "", "", "schedule", false, ""},
		"reconcile":                           {"reconcile", "", "main", "pull_request", true, ""},
		"reconcile with HEAD":                 {"reconcile", "HEAD", "main", "pull_request", true, "HEAD"},
		"reconcile with another base":         {"reconcile", "origin/release", "main", "pull_request", false, "refs/remotes/origin/release"},
		"reconcile on a schedule":             {"reconcile", "", "", "schedule", false, ""},
		"land":                                {"land", "", "main", "pull_request", true, ""},
		"land with another base":              {"land", "origin/release", "main", "pull_request", false, "refs/remotes/origin/release"},
		"land on a push":                      {"land", "", "", "push", false, ""},
		"recover":                             {"recover", "", "main", dispatch, true, ""},
		"recover with another base":           {"recover", "origin/release", "main", dispatch, false, "refs/remotes/origin/release"},
		"recover as it is started by hand":    {"recover", "", "", dispatch, false, ""},
		"rollback":                            {"rollback", "", "main", dispatch, true, ""},
		"rollback with another base":          {"rollback", "origin/release", "main", dispatch, false, "refs/remotes/origin/release"},
		// A plan and an apply have the base of the pull request for their
		// base, and it is fetched as their base, which was so before.
		"plan":                   {"plan", "", "main", "pull_request", true, "refs/remotes/origin/main"},
		"apply":                  {"apply", "", "main", "pull_request", true, "refs/remotes/origin/main"},
		"plan with another base": {"plan", "origin/release", "main", "pull_request", false, "refs/remotes/origin/release"},
		"plan with HEAD":         {"plan", "HEAD", "main", "pull_request", true, "HEAD"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			remote, clone := t.TempDir(), t.TempDir()
			sh(t, remote, "git init -q -b main . && git commit -q --allow-empty -m one && git branch release")
			// A whole clone, at the commit of the change, with the branches
			// of origin as they were then.
			sh(t, clone, "git clone -q 'file://"+remote+"' . && git checkout -q --detach && git commit -q --allow-empty -m change")
			sh(t, remote, "git commit -q --allow-empty -m two")
			a := newAction(t, tt.command)
			for k, v := range map[string]string{
				"INPUT_WORKING_DIRECTORY": clone, "INPUT_BASE": tt.base, "GITHUB_BASE_REF": tt.baseRef, "GITHUB_EVENT_NAME": tt.event,
			} {
				a.env[k] = v
			}
			if tt.command == "apply" {
				a.env["INPUT_AUTO_APPROVE"] = "true"
			}
			out, code := a.run()
			// The stand-in prints no export, and the step fails after it ran.
			if code != 0 && tt.command != "export" || !strings.HasPrefix(a.read("args"), tt.command+" ") || strings.Contains(out, "warning") {
				t.Fatalf("exit %d, arguments %q\n%s", code, a.read("args"), out)
			}
			if got := sh(t, clone, "git rev-parse refs/remotes/origin/main") == sh(t, remote, "git rev-parse refs/heads/main"); got != tt.fetched {
				t.Errorf("the base of the pull request was fetched: %t, want %t\n%s", got, tt.fetched, out)
			}
			args := " " + strings.TrimSpace(strings.ReplaceAll(a.read("args"), "\n", " ")) + " "
			if tt.passed == "" && strings.Contains(args, " -base ") || tt.passed != "" && !strings.Contains(args, " -base "+tt.passed+" ") {
				t.Errorf("arguments %q, want the base %q", args, tt.passed)
			}
		})
	}
}

// Where the base of the pull request cannot be fetched, the job goes on with
// the branch as the clone has it, and says so. Where the clone has none,
// tfbraid would read no settings, and the step fails before it is started.
func TestRunSaysThatTheBaseOfThePullRequestCouldNotBeFetched(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"status", "export", "reconcile", "land"} {
		t.Run(command+", the clone has the branch", func(t *testing.T) {
			t.Parallel()
			remote, clone := t.TempDir(), t.TempDir()
			sh(t, remote, "git init -q -b main . && git commit -q --allow-empty -m one")
			sh(t, clone, "git clone -q 'file://"+remote+"' . && git checkout -q --detach && git commit -q --allow-empty -m change && git remote set-url origin 'file://"+remote+"/gone'")
			a := newAction(t, command)
			a.inPullRequestJob(clone)
			a.env["GITHUB_REF"] = "refs/heads/main" // as after the merge, for the landing
			out, code := a.run()
			if code != 0 && command != "export" || !strings.HasPrefix(a.read("args"), command+" ") ||
				!strings.Contains(out, "tfbraid: warning: could not fetch the base branch from origin. tfbraid reads .tfbraid/config.yaml and the settings of AWS from it as this clone has it.") ||
				strings.Contains(out, "STALE_BASE") {
				t.Errorf("exit %d, arguments %q\n%s", code, a.read("args"), out)
			}
		})
		t.Run(command+", the clone lacks the branch", func(t *testing.T) {
			t.Parallel()
			_, clone, _ := pullRequestJob(t)
			sh(t, clone, "git remote set-url origin 'file://"+clone+"/gone'")
			a := newAction(t, command)
			a.inPullRequestJob(clone)
			a.env["GITHUB_REF"] = "refs/heads/main"
			out, code := a.run()
			if code != 1 || a.read("args") != "" ||
				!strings.Contains(out, "::error title=tfbraid::could not fetch the base branch from origin, and this clone does not have it: in a job for a pull request, tfbraid reads .tfbraid/config.yaml and the settings of AWS from the base of the pull request") ||
				!strings.Contains(out, "  git: ") {
				t.Errorf("exit %d, arguments %q\n%s", code, a.read("args"), out)
			}
		})
	}
	// No remote at all: the words of the script, and the same end.
	_, clone, _ := pullRequestJob(t)
	sh(t, clone, "git remote remove origin")
	a := newAction(t, "status")
	a.inPullRequestJob(clone)
	out, code := a.run()
	if code != 1 || a.read("args") != "" || !strings.Contains(out, "this clone has no remote that is called origin") || !strings.Contains(out, "this clone does not have it") {
		t.Errorf("without a remote: exit %d\n%s", code, out)
	}
}

// The script knows the base that tfbraid is given by one variable, which is
// set at every place that passes -base: a place without would have the base
// of the pull request fetched, or not, by a base that tfbraid does not have.
func TestRunNotesEveryBaseThatItPasses(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(src), "\n")
	places := 0
	for i, line := range lines {
		if !strings.Contains(line, "args+=(") || !strings.Contains(line, "-base ") {
			continue
		}
		places++
		passed := strings.Fields(line[strings.Index(line, "-base ")+len("-base "):])[0]
		passed = strings.Trim(strings.TrimSuffix(passed, ")"), `"`)
		if want := "given_base=" + passed; i+1 >= len(lines) || strings.TrimSpace(lines[i+1]) != want {
			t.Errorf("line %d passes -base, and the next line is not %q:\n%s", i+1, want, line)
		}
	}
	if places != 6 {
		t.Errorf("%d places pass -base, want 6: the test does not read the script as it is", places)
	}
}
