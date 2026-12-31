//go:build !windows

package action

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// e2e/pins.sh with a stand-in for git, which answers with the tags of the test.
func pins(t *testing.T, tags string, files ...string) (string, bool) {
	t.Helper()
	fake := t.TempDir()
	const git = "#!/bin/sh\necho \"$*\" >>\"$FAKE/asked\"\n[ \"$1\" = ls-remote ] && [ -e \"$FAKE/tags\" ] || exit 128\ncat \"$FAKE/tags\"\n"
	if err := os.WriteFile(filepath.Join(fake, "git"), []byte(git), 0o700); err != nil {
		t.Fatal(err)
	}
	if tags != "unreachable" {
		if err := os.WriteFile(filepath.Join(fake, "tags"), []byte(tags), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", append([]string{filepath.Join("..", "e2e", "pins.sh")}, files...)...)
	cmd.Env = append(os.Environ(), "FAKE="+fake, "PATH="+fake+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

func TestPinsAreTheVersionsBesideThem(t *testing.T) {
	t.Parallel()
	pinned, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	const tag = "\trefs/tags/v1.2.3"
	good := "      - uses: some/action@" + pinned + " # v1.2.3\n"
	for name, c := range map[string]struct {
		text, tags string
		ok         bool
		want       []string
	}{
		"the commit of the tag":    {good, pinned + tag + "\n", true, []string{"some/action v1.2.3 is " + pinned}},
		"an annotated tag":         {good, other + tag + "\n" + pinned + tag + "^{}\n", true, nil},
		"a path in the repository": {strings.Replace(good, "action@", "action/init@", 1), pinned + tag + "\n", true, nil},
		"left to the reader":       {good + "      - uses: own/action@<full commit SHA>\n", pinned + tag + "\n", true, nil},
		"a tag that moved":         {good, other + tag + "\n", false, []string{"::error::", pinned, other}},
		"an annotated tag moved":   {good, pinned + tag + "\n" + other + tag + "^{}\n", false, []string{pinned, other}},
		"no such tag":              {good, "", false, []string{"has no tag v1.2.3"}},
		"no answer":                {good, "unreachable", false, []string{"could not be asked"}},
		"a branch":                 {good + "      - uses: some/other@main\n", pinned + tag + "\n", false, []string{"not pinned", "some/other@main"}},
		"no version beside it":     {"        uses: some/action@" + pinned + "\n", pinned + tag + "\n", false, []string{"not pinned"}},
		"nothing to check":         {"no action\n", pinned + tag + "\n", false, []string{"no pinned action"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			file := filepath.Join(t.TempDir(), "page.md")
			if err := os.WriteFile(file, []byte(c.text), 0o600); err != nil {
				t.Fatal(err)
			}
			out, ok := pins(t, c.tags, file)
			if ok != c.ok {
				t.Errorf("passed: %v\n%s", ok, out)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("no %q in\n%s", w, out)
				}
			}
		})
	}
}

// Every action of the page and of action.yml has the form that the check reads:
// with a git that knows no tag, each is asked for and none is passed over.
func TestPinsReadsThePage(t *testing.T) {
	t.Parallel()
	files := []string{filepath.Join("..", "action.yml")}
	for _, name := range usagePages(t) {
		files = append(files, filepath.Join("..", filepath.FromSlash(name)))
	}
	out, _ := pins(t, "", files...)
	if strings.Contains(out, "not pinned") {
		t.Error(out)
	}
	for _, name := range []string{"actions/checkout", "actions/upload-artifact", "actions/download-artifact", "actions/setup-go"} {
		if !strings.Contains(out, name+" has no tag") {
			t.Errorf("%s was not asked for:\n%s", name, out)
		}
	}
}
