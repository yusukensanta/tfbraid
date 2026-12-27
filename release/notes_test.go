//go:build !windows

package release

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A stand-in for gh with one release, v0.2.0. A change puts the file that the
// call names on it, as GitHub does.
const fakeGhOfNotes = `#!/usr/bin/env bash
echo "gh $*" >>"$FAKE/calls"
case "$*" in
  "api repos/` + repository + `/releases/tags/v0.2.0") cat "$FAKE/release.json" ;;
  "api -X PATCH repos/` + repository + `/releases/42 -F body=@docs/releases/v0.2.0.md -f name=v0.2.0")
    [ ! -e "$FAKE/change-fails" ] || exit 1
    [ ! -e "$FAKE/text-is-lost" ] || { cat "$FAKE/release.json"; exit 0; }
    name=v0.2.0
    [ ! -e "$FAKE/title-is-lost" ] || name=""
    [ ! -e "$FAKE/tag-changes" ] || { jq --rawfile body docs/releases/v0.2.0.md '.body = $body | .tag_name = "other" | .name = "v0.2.0"' "$FAKE/release.json"; exit 0; }
    jq --rawfile body docs/releases/v0.2.0.md --arg name "$name" '.body = $body | .name = $name' "$FAKE/release.json" ;;
  *) echo "unexpected call" >&2; exit 1 ;;
esac
`

type notesRun struct {
	version, ref, publish string
	page, file            string // the text on the page, and that on main; "-" for no file
	failing               string
	title                 any // of the page before; nil for the version
}

func startNotes(t *testing.T, r notesRun) (out string, ok bool, changes []string) {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("needs jq")
	}
	script, err := filepath.Abs("notes.sh")
	if err != nil {
		t.Fatal(err)
	}
	fake, work, bin := t.TempDir(), t.TempDir(), t.TempDir()
	write := func(path string, content []byte, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, content, mode); err != nil {
			t.Fatal(err)
		}
	}
	title := r.title
	if title == nil {
		title = "v0.2.0"
	}
	release, err := json.Marshal(map[string]any{
		"id": 42, "tag_name": "v0.2.0", "target_commitish": "main", "name": title, "draft": false, "prerelease": false,
		"published_at": "2026-12-01T00:00:00Z", "assets": []any{map[string]any{"id": 7, "name": "checksums.txt", "size": 3}}, "body": r.page,
	})
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(bin, "gh"), []byte(fakeGhOfNotes), 0o755)
	write(filepath.Join(fake, "release.json"), release, 0o644)
	write(filepath.Join(fake, "calls"), nil, 0o644)
	if r.failing != "" {
		write(filepath.Join(fake, r.failing), nil, 0o644)
	}
	if r.file != "-" {
		for _, version := range []string{"v0.2.0", "v0.3.0"} {
			write(filepath.Join(work, "docs/releases", version+".md"), []byte(r.file), 0o644)
		}
	}
	cmd := exec.Command("bash", script)
	cmd.Dir = work
	cmd.Env = []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FAKE=" + fake,
		"VERSION=" + cmpOr(r.version, "v0.2.0"),
		"PUBLISH=" + r.publish,
		"GITHUB_REPOSITORY=" + repository,
		"GITHUB_REF=" + cmpOr(r.ref, "refs/heads/main"),
		"GH_TOKEN=secret",
	}
	printed, err := cmd.CombinedOutput()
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

func TestNotesShowsTheDifference(t *testing.T) {
	for _, publish := range []string{"", "false", "yes", "TRUE"} {
		out, ok, changes := startNotes(t, notesRun{publish: publish, page: "old\n", file: "new\n"})
		if !ok || len(changes) != 0 || !strings.Contains(out, "\n-old\n+new\n") || !strings.Contains(out, "Nothing was changed") {
			t.Errorf("publish=%q: ok=%v, changes %q\n%s", publish, ok, changes, out)
		}
	}
}

func TestNotesReplacesTheText(t *testing.T) {
	out, ok, changes := startNotes(t, notesRun{publish: "true", page: "old\n", file: "new \"text\" & $(more)\n"})
	if !ok || len(changes) != 1 || !strings.Contains(out, "\n-old\n") || !strings.Contains(out, "has the text of docs/releases/v0.2.0.md and its title now") {
		t.Errorf("ok=%v, changes %q\n%s", ok, changes, out)
	}
}

// GitHub keeps line ends as they were sent, and the web page sends CRLF.
func TestNotesLeavesAPageThatIsRight(t *testing.T) {
	out, ok, changes := startNotes(t, notesRun{publish: "true", page: "one\r\ntwo\r\n", file: "one\ntwo\n"})
	if !ok || len(changes) != 0 || !strings.Contains(out, "already") {
		t.Errorf("ok=%v, changes %q\n%s", ok, changes, out)
	}
}

// The text of a page is no command to the runner.
func TestNotesTextIsNoCommand(t *testing.T) {
	out, _, _ := startNotes(t, notesRun{page: "::error::planted\n", file: "new\n"})
	stop := strings.Index(out, "::stop-commands::")
	planted := strings.Index(out, "::error::planted")
	if stop < 0 || planted < stop {
		t.Fatal(out)
	}
	word, _, _ := strings.Cut(out[stop+len("::stop-commands::"):], "\n")
	if len(word) != 32 || strings.Index(out, "\n::"+word+"::\n") < planted {
		t.Error(out)
	}
}

func TestNotesRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		run     notesRun
		says    string
		changes int
	}{
		"no version":             {notesRun{version: " "}, "must look like v1.2.3", 0},
		"a path":                 {notesRun{version: "v0.2.0/../x"}, "must look like v1.2.3", 0},
		"a second line":          {notesRun{version: "v0.2.0\nv0.3.0"}, "must look like v1.2.3", 0},
		"not on main":            {notesRun{ref: "refs/heads/feature"}, "taken from main", 0},
		"no notes":               {notesRun{file: "-"}, "missing or empty", 0},
		"no such release":        {notesRun{version: "v0.3.0"}, "could not read the release v0.3.0", 0},
		"the change fails":       {notesRun{failing: "change-fails"}, "could not replace the text", 1},
		"the text is not there":  {notesRun{failing: "text-is-lost"}, "does not have the text", 1},
		"more than the text":     {notesRun{failing: "tag-changes"}, "something besides the text", 1},
		"the title is not there": {notesRun{failing: "title-is-lost"}, "the title of the release v0.2.0 is not the version", 1},
	} {
		c.run.publish, c.run.page, c.run.file = "true", "old\n", cmpOr(c.run.file, "new\n")
		out, ok, changes := startNotes(t, c.run)
		if ok || len(changes) != c.changes || !strings.Contains(out, "::error title=notes::") || !strings.Contains(out, c.says) {
			t.Errorf("%s: ok=%v, changes %q\n%s", name, ok, changes, out)
		}
	}
}

// A page without a title shows the message of the commit in its place.
func TestNotesGivesThePageItsTitle(t *testing.T) {
	for _, title := range []string{"", "Merge pull request"} {
		out, ok, changes := startNotes(t, notesRun{page: "same\n", file: "same\n", title: title})
		if !ok || len(changes) != 0 || !strings.Contains(out, "its title is not the version") {
			t.Errorf("title %q, without publish: ok=%v, changes %q\n%s", title, ok, changes, out)
		}
		out, ok, changes = startNotes(t, notesRun{publish: "true", page: "same\n", file: "same\n", title: title})
		if !ok || len(changes) != 1 || !strings.Contains(changes[0], "-f name=v0.2.0") {
			t.Errorf("title %q: ok=%v, changes %q\n%s", title, ok, changes, out)
		}
	}
}

// Every page that the release workflow makes has the version as its title.
func TestReleaseHasATitle(t *testing.T) {
	workflow, err := os.ReadFile("../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	made := 0
	for line := range strings.Lines(string(workflow)) {
		if strings.Contains(line, "gh release create") {
			made++
			if !strings.Contains(line, `--title "$VERSION"`) {
				t.Errorf("no title: %s", line)
			}
		}
	}
	if made == 0 {
		t.Error("the workflow makes no release")
	}
}
