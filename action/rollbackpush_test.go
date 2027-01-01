//go:build !windows

package action

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// pushOption returns the option of the page that pushes the commit of a
// rollback: what it adds to the job apply of the example, and the job push.
func pushOption(t *testing.T) (apply, push handJob, section, block string) {
	t.Helper()
	page := readPage(t, examplesPage)
	_, section, found := strings.Cut(page, "\n**Option: push the commit of the rollback, from a job of its own.**")
	section, _, _ = strings.Cut(section, "\nA rollback keeps its reservation until it lands.")
	_, block, opened := strings.Cut(section, "\n```yaml\n")
	block, _, closed := strings.Cut(block, "\n```\n")
	if !found || !opened || !closed {
		t.Fatalf("%s has no job that pushes the commit of a rollback", examplesPage)
	}
	block += "\n"
	var jobs map[string]handJob
	if err := yaml.Unmarshal([]byte(block), &jobs); err != nil || len(jobs) != 2 {
		t.Fatalf("the option: %v\n%s", err, block)
	}
	return jobs["apply"], jobs["push"], section, block
}

// The push of the commit of a rollback is an option of the page, and no part
// of the example. The job that holds the role of the applies and runs
// configuration keeps contents: read, in the option as in the example: it
// writes the commit into a bundle and uploads it, and only after a rollback
// that ended ok and has such a commit. A job of its own has the token that
// may write, and nothing else: no environment, no role, no checkout, no
// tfbraid.
func TestRollbackPushOption(t *testing.T) {
	t.Parallel()
	apply, push, section, block := pushOption(t)
	example := handExample(t, "tfbraid rollback")

	// What the job apply gets: one output, of the step that makes the bundle,
	// and two steps. Nothing of its permissions, its environment, or its
	// conditions.
	if !maps.Equal(apply.Outputs, map[string]string{"revert-commit": "${{ steps.bundle.outputs.commit }}"}) ||
		apply.Permissions != nil || apply.Environment != nil || apply.Needs != nil || apply.If != nil || apply.Env != nil || apply.RunsOn != nil || len(apply.Steps) != 2 {
		t.Fatalf("the option changes of the job apply: %+v", apply)
	}
	bundle, upload := apply.Steps[0], apply.Steps[1]
	// Only after a rollback that succeeded: the output revert-commit alone is
	// there for a plan and for a refusal as well.
	if bundle.ID != "bundle" || bundle.If != "${{ steps.rollback.outputs.result == 'ok' && steps.rollback.outputs.revert-commit != '' }}" ||
		bundle.Uses != "" || bundle.With != nil || bundle.ContinueOnError != nil || !maps.Equal(bundle.Env, map[string]string{"COMMIT": "${{ steps.rollback.outputs.revert-commit }}"}) {
		t.Errorf("the step bundle: %+v", bundle)
	}
	if upload.If != "${{ steps.bundle.outputs.commit != '' }}" || !strings.HasPrefix(upload.Uses, "actions/upload-artifact@") || upload.Env != nil || upload.ContinueOnError != nil ||
		!maps.Equal(upload.With, map[string]string{"name": "tfbraid-revert", "retention-days": "1", "if-no-files-found": "error", "path": "${{ runner.temp }}/revert.bundle"}) {
		t.Errorf("the upload of the bundle: %+v", upload)
	}
	if example.Jobs["apply"].Steps[2].ID != "rollback" || example.Jobs["apply"].Steps[2].With["base"] != "origin/main" || !strings.Contains(bundle.Run, " refs/remotes/origin/main..refs/tfbraid/revert\n") {
		t.Errorf("the bundle is not made from the base of the step rollback: %q", bundle.Run)
	}

	// The job push: after the job apply, and only where that gave a commit.
	// It may write the contents of the repository and nothing else, and it
	// has no environment, whose secrets and role it would get.
	if push.Needs != "apply" || push.If != "${{ needs.apply.outputs.revert-commit != '' }}" || push.Environment != nil || push.Env != nil || push.Outputs != nil ||
		push.RunsOn != "ubuntu-latest" || push.Timeout != nil || !maps.Equal(push.Permissions, map[string]string{"contents": "write"}) || len(push.Steps) != 2 {
		t.Fatalf("the job push: %+v", push)
	}
	download, script := push.Steps[0], push.Steps[1]
	if !strings.HasPrefix(download.Uses, "actions/download-artifact@") || download.If != "" || download.Env != nil ||
		!maps.Equal(download.With, map[string]string{"name": "tfbraid-revert", "path": "${{ runner.temp }}/tfbraid-revert"}) {
		t.Errorf("the download of the bundle: %+v", download)
	}
	if want := map[string]string{
		"GH_TOKEN": "${{ github.token }}", "COMMIT": "${{ needs.apply.outputs.revert-commit }}", "TX": "${{ inputs.tx }}", "BASE": "main",
		"BUNDLE": "${{ runner.temp }}/tfbraid-revert/revert.bundle", "GIT_TERMINAL_PROMPT": "0",
	}; script.Uses != "" || script.If != "" || script.With != nil || script.ContinueOnError != nil || script.ID != "" || !maps.Equal(script.Env, want) {
		t.Errorf("the step that pushes: %+v", script)
	}
	// Every action is pinned as the examples pin theirs, and to the commits
	// that they have.
	whole := exampleText(t, "tfbraid rollback") + exampleText(t, "tfbraid comment and apply")
	for _, step := range []workflowStep{upload, download} {
		if !pinnedUses.MatchString(step.Uses) || !strings.Contains(whole, "uses: "+step.Uses+" # v") || !strings.Contains(block, "uses: "+step.Uses+" # v") {
			t.Errorf("%s is not pinned as the examples pin it", step.Uses)
		}
	}
	// No value of the run is text of a script, each script stops at the
	// first command that fails, and nothing forces a push, checks anything
	// out, or runs what the repository has.
	for _, step := range []workflowStep{bundle, script} {
		if strings.Contains(step.Run, "${{") || !strings.HasPrefix(step.Run, "set -euo pipefail\n") {
			t.Errorf("the script:\n%s", step.Run)
		}
	}
	for _, word := range []string{"force", "checkout", "tfbraid@", "terraform", "tofu", "id-token", "environment:", "git clone", "worktree", "+refs/heads/tfbraid", "--mirror", "--all", "--tags", "continue-on-error", "secrets."} {
		if strings.Contains(block[strings.Index(block, "\n  push:"):], word) {
			t.Errorf("the job push has %q", word)
		}
	}
	if !strings.Contains(script.Run, "\ngit push -q origin \"$COMMIT:refs/heads/tfbraid-rollback-$TX\" ||\n  refuse \"origin did not take the push") || strings.Count(script.Run, "git push") != 1 || strings.Count(block, "git push") != 1 {
		t.Errorf("the push:\n%s", script.Run)
	}
	// The branch is the one that the binary names: the push of its report,
	// and the fetch of a landing that was refused.
	source, err := os.ReadFile(filepath.Join("..", "internal", "tx", "landcheck.go"))
	if err != nil || !strings.Contains(string(source), `return "tfbraid-rollback-" + reverts`) {
		t.Errorf("internal/tx/landcheck.go names another branch for the commit of a rollback: %v", err)
	}
	// The example itself has none of it, and may only read the repository.
	text := exampleText(t, "tfbraid rollback")
	for _, word := range []string{"git push", "revert-commit", "bundle", "contents: write", "push:"} {
		if strings.Contains(text, word) {
			t.Errorf("the example of the rollback has %q", word)
		}
	}
	// The page says what the option costs and what it does not prove.
	said := strings.Join(strings.Fields(section), " ")
	for _, text := range []string{
		"keeps `contents: read`", "asks for `result == 'ok'` beside it", "delete such a branch", "`repository_dispatch`", "still chosen by the job `apply`",
		"people review the pull request of the revert", "They have not run in a workflow of GitHub", "keep the branch until the rollback has landed",
	} {
		if !strings.Contains(said, text) {
			t.Errorf("%s does not say %q beside the option", examplesPage, text)
		}
	}
	if strings.Contains(readPage(t, examplesPage), "runs only after a rollback that succeeded") {
		t.Errorf("%s still says that the output alone means a rollback that succeeded", examplesPage)
	}

	// The workflow with the option, whole: the example with the output and
	// the steps added to its job apply, and the job push. It is recorded, as
	// every example is, so that a change of the option shows in a review,
	// and so that the file can be given to a linter of workflows.
	var w map[string]any
	if err := yaml.Unmarshal([]byte(text), &w); err != nil {
		t.Fatal(err)
	}
	var option map[string]map[string]any
	if err := yaml.Unmarshal([]byte(block), &option); err != nil {
		t.Fatal(err)
	}
	jobs := w["jobs"].(map[string]any)
	job := jobs["apply"].(map[string]any)
	job["outputs"] = option["apply"]["outputs"]
	job["steps"] = append(job["steps"].([]any), option["apply"]["steps"].([]any)...)
	jobs["push"] = option["push"]
	got, err := yaml.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("testdata", "examples", "rollback-and-push.yaml")
	if want, err := os.ReadFile(path); err != nil || string(got) != string(want) {
		t.Errorf("the example with the option is not the one of %s (%v). It is now:\n%s", path, err, got)
	}
}

// pushScene is an origin on disk, in place of GitHub, and the clone of the
// job apply with the commit of a rollback: one commit on top of the base
// branch, on no branch.
type pushScene struct {
	t                     *testing.T
	top, origin, clone    string
	base, commit          string
	bundleStep, pushStep  workflowStep
	token, runnerOfBundle string
}

// pushServer is the address that the job push of the tests has for GitHub.
const pushServer = "https://github.invalid"

func newPushScene(t *testing.T) *pushScene {
	t.Helper()
	apply, push, _, _ := pushOption(t)
	s := &pushScene{t: t, top: t.TempDir(), bundleStep: apply.Steps[0], pushStep: push.Steps[1], token: "the-token-of-the-job-push"}
	s.origin, s.clone, s.runnerOfBundle = filepath.Join(s.top, "o", "r.git"), filepath.Join(s.top, "clone"), filepath.Join(s.top, "apply")
	for _, dir := range []string{s.origin, s.clone, s.runnerOfBundle} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sh(t, s.origin, "git init -q --bare -b main .")
	s.base = sh(t, s.clone, "git clone -q file://"+s.origin+` . 2>/dev/null; echo a > a; git add a; git commit -q -m base; git push -q origin HEAD:refs/heads/main; git fetch -q; git rev-parse HEAD`)
	s.commit = s.detached("git rm -q a; git commit -q -m 'the base branch without the change'")
	return s
}

// detached makes commits in the clone, from the base branch, on no branch,
// and returns the last.
func (s *pushScene) detached(script string) string {
	s.t.Helper()
	return sh(s.t, s.clone, "git checkout -q --detach origin/main; "+script+" >/dev/null; git rev-parse HEAD; git checkout -q main 2>/dev/null || git checkout -q -b main origin/main")
}

func (s *pushScene) run(step workflowStep, dir string, env ...string) (string, error) {
	s.t.Helper()
	file := filepath.Join(s.top, "step.sh")
	if err := os.WriteFile(file, []byte(step.Run), 0o600); err != nil {
		s.t.Fatal(err)
	}
	// As the runner starts the script of a step.
	cmd := exec.Command("bash", "--noprofile", "--norc", "-e", "-o", "pipefail", file)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + s.top, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"}, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// bundle runs the step of the job apply for a commit, and returns the file.
func (s *pushScene) bundle(commit string) (file, out string, err error) {
	s.t.Helper()
	os.Remove(filepath.Join(s.runnerOfBundle, "output"))
	out, err = s.run(s.bundleStep, s.clone, "COMMIT="+commit, "RUNNER_TEMP="+s.runnerOfBundle, "GITHUB_OUTPUT="+filepath.Join(s.runnerOfBundle, "output"))
	return filepath.Join(s.runnerOfBundle, "revert.bundle"), out, err
}

// push runs the step of the job push on a runner of its own, which has the
// bundle and nothing else.
func (s *pushScene) push(bundle, commit, tx string) (string, error) {
	s.t.Helper()
	runner := s.t.TempDir()
	// The script takes the address of a server only, and the origin of the
	// test is on disk: git is told to read the one for the other, by its
	// environment, which is no file of the runner.
	out, err := s.run(s.pushStep, runner, "COMMIT="+commit, "TX="+tx, "BASE="+s.pushStep.Env["BASE"], "BUNDLE="+bundle, "GH_TOKEN="+s.token, "GIT_TERMINAL_PROMPT=0",
		"TMPDIR="+runner, "RUNNER_TEMP="+runner, "GITHUB_SERVER_URL="+pushServer, "GITHUB_REPOSITORY=o/r.git",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url.file://"+s.top+"/.insteadOf", "GIT_CONFIG_VALUE_0="+pushServer+"/")
	// The token is in no file that the step left.
	if found, _ := exec.Command("grep", "-rl", s.token, runner).Output(); len(found) != 0 || strings.Contains(out, s.token) {
		s.t.Errorf("the token is in %s, or in what the step printed:\n%s", found, out)
	}
	// And nothing is checked out: the repository of the step is bare.
	if files, _ := filepath.Glob(filepath.Join(runner, "*", "a")); len(files) != 0 {
		s.t.Errorf("the step checked out %v", files)
	}
	return out, err
}

func (s *pushScene) refs() string {
	s.t.Helper()
	return sh(s.t, s.origin, "git for-each-ref --format='%(refname) %(objectname)'")
}

// What the two scripts do, with a repository on disk in place of GitHub: the
// commit of a rollback, which is on no branch, gets to the branch of origin
// that tfbraid names for the rollback of that transaction, and nothing else
// gets anywhere.
func TestRollbackPushJob(t *testing.T) {
	t.Parallel()
	s := newPushScene(t)
	onlyMain := "refs/heads/main " + s.base
	branch := "refs/heads/tfbraid-rollback-" + rolledBackTx
	bundle, out, err := s.bundle(s.commit)
	if err != nil {
		t.Fatalf("the step bundle: %v\n%s", err, out)
	}
	if output, _ := os.ReadFile(filepath.Join(s.runnerOfBundle, "output")); string(output) != "commit="+s.commit+"\n" {
		t.Errorf("the step bundle gives %q", output)
	}
	if got := s.refs(); got != onlyMain {
		t.Fatalf("the job apply wrote to origin: %s", got)
	}
	good, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	keep := func(name string, content []byte) string {
		file := filepath.Join(s.top, name)
		if err := os.WriteFile(file, content, 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	goodBundle := keep("good.bundle", good)

	// Each of these is refused before anything is pushed.
	refusedPush := func(name, bundle, commit, tx, want string) {
		t.Helper()
		before := s.refs()
		out, err := s.push(bundle, commit, tx)
		if err == nil || !strings.Contains(out, "::error title=tfbraid::"+want) || !strings.Contains(out, ", and nothing was pushed") {
			t.Errorf("%s: %v, want a refusal with %q\n%s", name, err, want, out)
		}
		if after := s.refs(); after != before {
			t.Errorf("%s: origin has %q, and had %q", name, after, before)
		}
	}
	const noID, noTx = "the job apply gave no whole ID of a commit", "tx is not the ID of a transaction"
	// A value that is not the ID of a commit, or of a transaction: an
	// option, a refspec, a force, a path, a second line.
	for name, commit := range map[string]string{
		"empty": "", "a branch": "main", "an option": "--force", "a force": "+" + s.commit, "a refspec": s.commit + ":refs/heads/main", "a part": s.commit[:39],
		"too long": s.commit + "a", "capital letters": strings.ToUpper(s.commit), "a second line": s.commit + "\n" + s.base, "a line before": "x\n" + s.commit,
		"space": s.commit + " ", "the parent": s.commit + "^",
	} {
		refusedPush("the commit: "+name, goodBundle, commit, rolledBackTx, noID)
	}
	for name, tx := range map[string]string{
		"empty": "", "a space": "A B", "an option": "-f", "a path": "../../heads/main", "a slash": "a/b", "a colon": "A:refs/heads/main", "a force": "+A",
		"a second line": "A\nB", "a line at the end": "A\n", "too long": strings.Repeat("A", 41), "a wildcard": "*", "a variable": "$BASE", "a dot": "A.lock",
	} {
		refusedPush("the transaction: "+name, goodBundle, s.commit, tx, noTx)
	}
	// Another commit than the bundle has: the base branch, or any ID.
	notThat := "the bundle does not have the commit of the rollback, and that alone"
	refusedPush("the ID of the base", goodBundle, s.base, rolledBackTx, notThat)
	refusedPush("an ID of nothing", goodBundle, strings.Repeat("a", 40), rolledBackTx, notThat)
	refusedPush("an ID of 64 digits", goodBundle, strings.Repeat("a", 64), rolledBackTx, "")
	// No bundle, and a file that is none.
	refusedPush("no bundle", filepath.Join(s.top, "none.bundle"), s.commit, rolledBackTx, "the artifact has no bundle")
	refusedPush("no bundle of git", keep("text.bundle", []byte("#!/bin/sh\necho x\n")), s.commit, rolledBackTx, "the bundle is none of this repository")
	if err := os.Symlink(goodBundle, filepath.Join(s.top, "link.bundle")); err != nil {
		t.Fatal(err)
	}
	refusedPush("a link", filepath.Join(s.top, "link.bundle"), s.commit, rolledBackTx, "the artifact has no bundle")

	// Two commits on top of the base branch.
	two := s.detached("git rm -q a; git commit -q -m one; echo b > b; git add b; git commit -q -m two")
	file, out, err := s.bundle(two)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	refusedPush("two commits", file, two, rolledBackTx, "the commit is not one commit on top of the base branch")
	// A merge: one commit of its own, and two parents, so another commit
	// comes with it.
	merge := s.detached("git checkout -q -b side; echo s > s; git add s; git commit -q -m side; git checkout -q --detach origin/main; git merge -q --no-ff --no-edit side; git branch -q -D side")
	file, _, _ = s.bundle(merge)
	refusedPush("a merge", file, merge, rolledBackTx, "the commit is not one commit on top of the base branch")
	// A commit whose parent origin does not have: it was never pushed.
	local := s.detached("echo l > l; git add l; git commit -q -m 'not pushed'")
	onLocal := sh(t, s.clone, "git checkout -q --detach "+local+"; git rm -q a; git commit -q -m 'on a commit that origin lacks' >/dev/null; git rev-parse HEAD; git checkout -q main")
	sh(t, s.clone, "git update-ref refs/tfbraid/revert "+onLocal+"; git bundle create -q "+filepath.Join(s.top, "local.bundle")+" "+local+"..refs/tfbraid/revert")
	refusedPush("a parent that is not on the base branch", filepath.Join(s.top, "local.bundle"), onLocal, rolledBackTx, "the bundle is none of this repository")
	// A commit without a parent, with the files of the base branch.
	root := sh(t, s.clone, "git commit-tree -m root origin/main^{tree}")
	sh(t, s.clone, "git update-ref refs/tfbraid/revert "+root+"; git bundle create -q "+filepath.Join(s.top, "root.bundle")+" refs/tfbraid/revert")
	refusedPush("a commit without a parent", filepath.Join(s.top, "root.bundle"), root, rolledBackTx, "the commit does not have one parent")
	// A commit of the base branch itself: nothing on top of it.
	sh(t, s.clone, "git update-ref refs/tfbraid/revert "+s.base+"; git bundle create -q "+filepath.Join(s.top, "base.bundle")+" refs/tfbraid/revert")
	refusedPush("the base itself", filepath.Join(s.top, "base.bundle"), s.base, rolledBackTx, "the commit is not one commit on top of the base branch")
	// Another ref, and a second ref beside the one.
	sh(t, s.clone, "git update-ref refs/heads/main2 "+s.commit+"; git bundle create -q "+filepath.Join(s.top, "named.bundle")+" origin/main..refs/heads/main2")
	refusedPush("another ref", filepath.Join(s.top, "named.bundle"), s.commit, rolledBackTx, notThat)
	sh(t, s.clone, "git update-ref refs/tfbraid/revert "+s.commit+"; git bundle create -q "+filepath.Join(s.top, "refs.bundle")+" origin/main..refs/tfbraid/revert origin/main..refs/heads/main2; git update-ref -d refs/heads/main2")
	refusedPush("two refs", filepath.Join(s.top, "refs.bundle"), s.commit, rolledBackTx, notThat)
	// An object that git does not take: a commit without an author.
	bad := sh(t, s.clone, `printf 'tree %s\nparent %s\ncommitter t <t@example.invalid> 1 +0000\n\nno author\n' "$(git rev-parse origin/main^{tree})" "$(git rev-parse origin/main)" | git hash-object -t commit -w --literally --stdin`)
	sh(t, s.clone, "git update-ref refs/tfbraid/revert "+bad+"; git bundle create -q "+filepath.Join(s.top, "bad.bundle")+" origin/main..refs/tfbraid/revert")
	refusedPush("a malformed commit", filepath.Join(s.top, "bad.bundle"), bad, rolledBackTx, "git finds an object of the commit malformed")
	// That step is the check, and the script sets nothing else for it: git
	// 2.43 takes such a commit from a bundle with fetch.fsckObjects set.
	if !strings.Contains(s.pushStep.Run, "| git index-pack --strict --stdin >/dev/null ||\n  refuse ") || strings.Contains(s.pushStep.Run, "fsckObjects true") {
		t.Errorf("the check of the objects:\n%s", s.pushStep.Run)
	}

	// The commit of the rollback: it gets to its branch, and nothing else
	// changes. The base branch may have got a commit since the rollback.
	if got := s.refs(); got != onlyMain {
		t.Fatalf("before the push origin has %q", got)
	}
	later := sh(t, s.clone, "git checkout -q main; git merge -q --ff-only origin/main; echo later > later; git add later; git commit -q -m later; git push -q origin main; git rev-parse HEAD")
	if out, err := s.push(goodBundle, s.commit, rolledBackTx); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	want := "refs/heads/main " + later + "\n" + branch + " " + s.commit
	if got := s.refs(); got != want {
		t.Errorf("origin has %q, want %q", got, want)
	}
	// The job again changes nothing.
	if out, err := s.push(goodBundle, s.commit, rolledBackTx); err != nil || s.refs() != want {
		t.Errorf("a second run: %v, origin has %q\n%s", err, s.refs(), out)
	}
	// A branch that has another commit is not overwritten: a later rollback
	// of the same transaction, on the base branch as it is now.
	sh(t, s.clone, "git fetch -q origin")
	other := s.detached("git rm -q a; git commit -q -m 'the base branch of now without the change'")
	file, out, err = s.bundle(other)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	// The job says what to do, in a line that the run shows as an error.
	refusedPush("a branch with another commit", file, other, rolledBackTx, "origin did not take the push to the branch tfbraid-rollback-"+rolledBackTx+". The rollback has applied all the same")
	if out, _ := s.push(file, other, rolledBackTx); !strings.Contains(out, "delete the branch and run this job again") || !strings.Contains(out, "land the rollback at a machine") ||
		!strings.Contains(out, ".github/workflows") || strings.Count(out, "::error ") != 1 {
		t.Errorf("a branch with another commit:\n%s", out)
	}
	// For another transaction it is another branch.
	if out, err := s.push(file, other, theRollback); err != nil || !slices.Contains(strings.Split(s.refs(), "\n"), "refs/heads/tfbraid-rollback-"+theRollback+" "+other) {
		t.Errorf("another transaction: %v, origin has %q\n%s", err, s.refs(), out)
	}

	// The step bundle takes only the ID of a commit, and gives no output
	// for anything else.
	sh(t, s.clone, "git branch -q -f named "+s.commit)
	for name, commit := range map[string]string{"empty": "", "a branch": "named", "a part of the ID": s.commit[:12], "an option": "--all", "a second line": s.commit + "\nmain", "a range": s.base + ".." + s.commit} {
		if _, out, err := s.bundle(commit); err == nil {
			t.Errorf("the step bundle took %s:\n%s", name, out)
		}
		if output, _ := os.ReadFile(filepath.Join(s.runnerOfBundle, "output")); len(output) != 0 {
			t.Errorf("the step bundle gives %q for %s", output, name)
		}
	}
}

// The token of the job push is given to git for the server of the repository,
// which GITHUB_SERVER_URL names, also where that is no github.com, and for no
// other server: git asks the helper only for that address.
func TestRollbackPushGivesTheTokenToOneServer(t *testing.T) {
	t.Parallel()
	_, push, _, _ := pushOption(t)
	var line string
	for l := range strings.SplitSeq(push.Steps[1].Run, "\n") {
		if strings.Contains(l, "credential") {
			if line != "" {
				t.Fatalf("the script sets up credentials twice:\n%s\n%s", line, l)
			}
			line = l
		}
	}
	if !strings.HasPrefix(line, `git config "credential.$GITHUB_SERVER_URL.helper" `) || strings.Contains(push.Steps[1].Run, "credential.helper") {
		t.Fatalf("the helper is not for the server of the repository alone: %s", line)
	}
	for _, server := range []string{"https://github.com", "https://github.example.com"} {
		repo := t.TempDir()
		env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + repo, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_TERMINAL_PROMPT=0",
			"GH_TOKEN=the-token", "GITHUB_SERVER_URL=" + server}
		fill := func(host string) string {
			cmd := exec.Command("bash", "-c", "git init -q . 2>/dev/null; "+line+`; printf 'protocol=https\nhost=%s\n\n' "$1" | git credential fill 2>&1`, "fill", host)
			cmd.Dir, cmd.Env = repo, env
			out, _ := cmd.CombinedOutput()
			return string(out)
		}
		if got := fill(strings.TrimPrefix(server, "https://")); !strings.Contains(got, "password=the-token\n") || !strings.Contains(got, "username=x-access-token\n") {
			t.Errorf("%s does not get the token: %s", server, got)
		}
		for _, host := range []string{"example.org", "uploads.github.com", "github.com.example.org", "github.example.com.example.org"} {
			if got := fill(host); strings.Contains(got, "the-token") {
				t.Errorf("with %s as the server, %s gets the token: %s", server, host, got)
			}
		}
	}
}

// The helper is set for the address that GITHUB_SERVER_URL has. An empty one
// would make it the helper of every host, and one with a path, a user, or
// another scheme is none that GitHub gives: the script refuses them before it
// sets anything up, and the token is asked for by no git command.
func TestRollbackPushRefusesAnAddressThatIsNoServer(t *testing.T) {
	t.Parallel()
	_, push, _, _ := pushOption(t)
	script := push.Steps[1].Run
	check, config := strings.Index(script, "[[ ${GITHUB_SERVER_URL:-} =~ ^https://[A-Za-z0-9.-]+(:[0-9]+)?$ ]] || refuse "), strings.Index(script, "git config \"credential.")
	if check < 0 || config < 0 || check > config || strings.Count(script, "GITHUB_SERVER_URL") != 4 {
		t.Fatalf("the script does not look at GITHUB_SERVER_URL before it sets up the helper:\n%s", script)
	}
	s := newPushScene(t)
	bundle, out, err := s.bundle(s.commit)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	before := s.refs()
	run := func(server ...string) (string, error) {
		runner := t.TempDir()
		// git notes every program that it starts, and so the helper.
		env := append([]string{"COMMIT=" + s.commit, "TX=01KD4M2Y1F5G8H0J3K6M9P2R4S", "BASE=main", "BUNDLE=" + bundle, "GH_TOKEN=" + s.token, "GIT_TERMINAL_PROMPT=0",
			"TMPDIR=" + runner, "RUNNER_TEMP=" + runner, "GITHUB_REPOSITORY=o/r.git", "GIT_TRACE=" + filepath.Join(runner, "trace")}, server...)
		out, err := s.run(s.pushStep, runner, env...)
		if repos, _ := filepath.Glob(filepath.Join(runner, "tmp.*")); len(repos) != 0 {
			t.Errorf("%v: the step made a repository before it refused: %v", server, repos)
		}
		if trace, _ := os.ReadFile(filepath.Join(runner, "trace")); strings.Contains(string(trace), "credential") || strings.Contains(string(trace), "fetch") {
			t.Errorf("%v: git was started for more than nothing:\n%s", server, trace)
		}
		return out, err
	}
	const refused = "::error title=tfbraid::GITHUB_SERVER_URL is not https:// with the name of a host, an optional port, and no path, as https://github.com, and nothing was pushed\n"
	for name, server := range map[string][]string{
		"not set":   nil,
		"empty":     {"GITHUB_SERVER_URL="},
		"no scheme": {"GITHUB_SERVER_URL=github.com"},
		"http":      {"GITHUB_SERVER_URL=http://github.com"},
		"a file":    {"GITHUB_SERVER_URL=file://" + s.top},
		"a path":    {"GITHUB_SERVER_URL=https://github.com/o"},
		// A form that a server of one's own can have, and that the job does
		// not take: the error says which form it takes, and the page says
		// to push by hand.
		"behind a path":      {"GITHUB_SERVER_URL=https://example.com/github"},
		"an IPv6 address":    {"GITHUB_SERVER_URL=https://[2001:db8::1]"},
		"IPv6 with a port":   {"GITHUB_SERVER_URL=https://[::1]:8443"},
		"a slash at the end": {"GITHUB_SERVER_URL=https://github.com/"},
		"a user":             {"GITHUB_SERVER_URL=https://user@github.com"},
		"a pattern":          {"GITHUB_SERVER_URL=https://*"},
		"only the scheme":    {"GITHUB_SERVER_URL=https://"},
		"a port of letters":  {"GITHUB_SERVER_URL=https://github.com:ssh"},
		"two lines":          {"GITHUB_SERVER_URL=https://github.com\nhttps://example.org"},
		"space":              {"GITHUB_SERVER_URL=https://github.com "},
	} {
		out, err := run(server...)
		if err == nil || out != refused || s.refs() != before {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
	// What GitHub gives is taken: github.com, and a server of one's own with
	// a port. These have no such host, and end later, at the fetch.
	for _, server := range []string{"https://github.com", "https://github.example.com:8443", "https://GHE-1.example.com"} {
		runner := t.TempDir()
		out, err := s.run(s.pushStep, runner, "COMMIT="+s.commit, "TX=01KD4M2Y1F5G8H0J3K6M9P2R4S", "BASE=main", "BUNDLE="+bundle, "GH_TOKEN="+s.token, "GIT_TERMINAL_PROMPT=0",
			"TMPDIR="+runner, "RUNNER_TEMP="+runner, "GITHUB_REPOSITORY=o/r.git", "GITHUB_SERVER_URL="+server,
			"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url.file://"+s.top+"/nowhere/.insteadOf", "GIT_CONFIG_VALUE_0="+server+"/")
		if err == nil || strings.Contains(out, "GITHUB_SERVER_URL") || !strings.Contains(out, "the base branch could not be fetched, and nothing was pushed") {
			t.Errorf("%s: %v\n%s", server, err, out)
		}
	}
}
