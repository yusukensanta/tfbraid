//go:build !windows

// Package release holds the script that makes the tag of a release. This
// tests tag.sh with a stand-in for gh, which is all that reaches the network.
package release

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	repository = "example/tfbraid"
	commit     = "1111111111111111111111111111111111111111"

	// What the repository has: two releases, and tags that are none.
	tags = "refs/tags/v0.1.0\nrefs/tags/v0.2.0\nrefs/tags/v9\nrefs/tags/v9.9.9-rc1\nrefs/tags/vendor\n"

	// Answers from files, records every call, and fails where a file says so.
	fakeGh = `#!/usr/bin/env bash
echo "gh $*" >>"$FAKE/calls"
case "$*" in
  *"-X POST"*"/git/refs"*) [ ! -e "$FAKE/tag-fails" ] ;;
  *"-X POST"*"/actions/workflows/release.yml/dispatches"*) [ ! -e "$FAKE/start-fails" ] ;;
  *"-X "*) echo "unexpected call" >&2; exit 1 ;;
  *"/git/matching-refs/tags/v"*) [ ! -e "$FAKE/tags-fail" ] && cat "$FAKE/tags" ;;
  *"/actions/workflows/verify.yml/runs?head_sha=` + commit + `&status=success"*) [ ! -e "$FAKE/passed-fails" ] && cat "$FAKE/passed" ;;
  *) echo "unexpected call" >&2; exit 1 ;;
esac
`
)

type run struct {
	version, ref, sha string
	publish           string
	notes             string // "-" for no file, "empty" for an empty one
	notesOf           string // the version that has notes, if not the one asked for
	passed            string // runs of verify.yml that passed on the commit
	failing           string // a file that makes the stand-in fail
}

// start runs tag.sh and returns what it printed, whether it succeeded, and
// the calls that changed something.
func start(t *testing.T, r run) (out string, ok bool, changes []string) {
	t.Helper()
	script, err := filepath.Abs("tag.sh")
	if err != nil {
		t.Fatal(err)
	}
	fake, work, bin := t.TempDir(), t.TempDir(), t.TempDir()
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(bin, "gh"), fakeGh, 0o755)
	write(filepath.Join(fake, "tags"), tags, 0o644)
	write(filepath.Join(fake, "passed"), cmpOr(r.passed, "1")+"\n", 0o644)
	write(filepath.Join(fake, "calls"), "", 0o644)
	if r.failing != "" {
		write(filepath.Join(fake, r.failing), "", 0o644)
	}
	if r.notes != "-" {
		of := cmpOr(r.notesOf, r.asked())
		if !strings.ContainsAny(of, " \n/") { // a version that can be a file name
			content := "Fixes.\n"
			if r.notes == "empty" {
				content = ""
			}
			write(filepath.Join(work, "docs/releases", of+".md"), content, 0o644)
		}
	}
	summary := filepath.Join(fake, "summary")
	cmd := exec.Command("bash", script)
	cmd.Dir = work
	cmd.Env = []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FAKE=" + fake,
		"VERSION=" + r.asked(),
		"PUBLISH=" + r.publish,
		"GITHUB_REPOSITORY=" + repository,
		"GITHUB_REF=" + cmpOr(r.ref, "refs/heads/main"),
		"GITHUB_SHA=" + cmpOr(r.sha, commit),
		"GITHUB_STEP_SUMMARY=" + summary,
		"GH_TOKEN=secret",
	}
	printed, err := cmd.CombinedOutput()
	if written, err := os.ReadFile(summary); err == nil {
		printed = append(printed, "summary: "+strings.ReplaceAll(string(written), "\n", "\nsummary: ")...)
	}
	calls, readErr := os.ReadFile(filepath.Join(fake, "calls"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, call := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
		if strings.Contains(call, "-X ") {
			changes = append(changes, call)
		}
	}
	return string(printed), err == nil, changes
}

// asked returns the version that the run asks for: v0.2.1, unless it names
// another, or none with "-".
func (r run) asked() string {
	if r.version == "-" {
		return ""
	}
	return cmpOr(r.version, "v0.2.1")
}

func cmpOr(value, otherwise string) string {
	if value != "" {
		return value
	}
	return otherwise
}

const (
	makesTheTag = "gh api --silent -X POST repos/" + repository + "/git/refs -f ref=refs/tags/v0.2.1 -f sha=" + commit
	startsIt    = "gh api --silent -X POST repos/" + repository + "/actions/workflows/release.yml/dispatches -f ref=refs/tags/v0.2.1"
)

// Without "publish" everything is checked and nothing is changed.
func TestOnlyChecks(t *testing.T) {
	for _, publish := range []string{"", "false", "yes", "TRUE"} {
		out, ok, changes := start(t, run{publish: publish})
		if !ok || len(changes) != 0 {
			t.Errorf("publish=%q: ok=%v, changes %q\n%s", publish, ok, changes, out)
		}
		if !strings.Contains(out, "summary: Everything is ready for v0.2.1 on "+commit+". Nothing was changed") {
			t.Errorf("publish=%q: the summary does not say that nothing was changed:\n%s", publish, out)
		}
	}
}

// With it, the tag is made on the commit and the release workflow is started
// at the tag, in that order and with nothing else.
func TestMakesTheTagAndStartsTheRelease(t *testing.T) {
	out, ok, changes := start(t, run{publish: "true"})
	if !ok {
		t.Fatal(out)
	}
	if len(changes) != 2 || changes[0] != makesTheTag || changes[1] != startsIt {
		t.Fatalf("changes:\n%s", strings.Join(changes, "\n"))
	}
	for _, line := range []string{"summary: Made the tag v0.2.1 on " + commit, "summary: Started the release workflow at v0.2.1"} {
		if !strings.Contains(out, line) {
			t.Errorf("the summary lacks %q:\n%s", line, out)
		}
	}
}

// Whatever is not in order is refused before anything is changed.
func TestRefusesBeforeItChangesAnything(t *testing.T) {
	for name, c := range map[string]struct {
		run  run
		says string
	}{
		"no version":                {run{version: "-"}, "must look like v1.2.3"},
		"a space":                   {run{version: " "}, "must look like v1.2.3"},
		"without the v":             {run{version: "0.2.1"}, "must look like v1.2.3"},
		"two numbers":               {run{version: "v0.2"}, "must look like v1.2.3"},
		"a suffix":                  {run{version: "v0.2.1-rc1"}, "must look like v1.2.3"},
		"a leading zero":            {run{version: "v0.02.1"}, "must look like v1.2.3"},
		"more than a version":       {run{version: "v0.2.1 -f ref=refs/heads/main"}, "must look like v1.2.3"},
		"a second line":             {run{version: "v0.2.1\nv0.2.2"}, "must look like v1.2.3"},
		"not on main":               {run{ref: "refs/heads/feature"}, "from main"},
		"at a tag":                  {run{ref: "refs/tags/v0.2.0"}, "from main"},
		"no commit":                 {run{sha: "main"}, "is not a commit"},
		"no notes":                  {run{notes: "-"}, "docs/releases/v0.2.1.md is missing or empty"},
		"empty notes":               {run{notes: "empty"}, "docs/releases/v0.2.1.md is missing or empty"},
		"notes of another version":  {run{notesOf: "v0.2.0"}, "docs/releases/v0.2.1.md is missing or empty"},
		"the tag exists":            {run{version: "v0.2.0"}, "the tag v0.2.0 exists already"},
		"the first release again":   {run{version: "v0.1.0"}, "the tag v0.1.0 exists already"},
		"behind the newest release": {run{version: "v0.1.5"}, "v0.1.5 is not newer than v0.2.0"},
		"before the first release":  {run{version: "v0.0.9"}, "v0.0.9 is not newer than v0.2.0"},
		"the tags cannot be listed": {run{failing: "tags-fail"}, "could not list the tags"},
		"verify.yml has not passed": {run{passed: "0"}, "verify.yml has not passed on " + commit},
		"no answer about verify":    {run{passed: "null"}, "verify.yml has not passed on " + commit},
		"verify cannot be asked":    {run{failing: "passed-fails"}, "could not ask whether verify.yml has passed"},
	} {
		// Also without "publish": a run that only checks must not say that
		// everything is ready when it is not.
		for _, publish := range []string{"true", ""} {
			c.run.publish = publish
			out, ok, changes := start(t, c.run)
			if ok || len(changes) != 0 {
				t.Errorf("%s, publish=%q: ok=%v, changes %q\n%s", name, publish, ok, changes, out)
			}
			if !strings.Contains(out, "::error title=tag::") || !strings.Contains(out, c.says) {
				t.Errorf("%s, publish=%q: it does not say %q:\n%s", name, publish, c.says, out)
			}
		}
	}
}

// A version that is newer than every release is taken, compared as versions
// and not as text. Tags that are no versions do not count: v9 and v9.9.9-rc1
// are among the tags.
func TestNewerVersions(t *testing.T) {
	for _, version := range []string{"v0.2.1", "v0.2.10", "v0.10.0", "v1.0.0"} {
		out, ok, changes := start(t, run{version: version, publish: "true"})
		if !ok || len(changes) != 2 || !strings.HasSuffix(changes[0], "-f ref=refs/tags/"+version+" -f sha="+commit) {
			t.Errorf("%s: ok=%v, changes %q\n%s", version, ok, changes, out)
		}
	}
}

// If the tag cannot be made, the release workflow is not started. If the
// workflow cannot be started, the tag is there, and the error says what to do.
func TestFailuresWhileChanging(t *testing.T) {
	out, ok, changes := start(t, run{publish: "true", failing: "tag-fails"})
	if ok || len(changes) != 1 || changes[0] != makesTheTag {
		t.Errorf("the tag fails: ok=%v, changes %q\n%s", ok, changes, out)
	}
	if !strings.Contains(out, "could not make the tag v0.2.1") {
		t.Errorf("the tag fails:\n%s", out)
	}

	out, ok, changes = start(t, run{publish: "true", failing: "start-fails"})
	if ok || len(changes) != 2 {
		t.Errorf("the start fails: ok=%v, changes %q\n%s", ok, changes, out)
	}
	if !strings.Contains(out, "the tag v0.2.1 exists now") || !strings.Contains(out, "do not start this workflow again") {
		t.Errorf("the start fails:\n%s", out)
	}
}
