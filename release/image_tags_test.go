//go:build !windows

package release

import (
	"os/exec"
	"strings"
	"testing"
)

// imageTags runs image-tags.sh for a version, with the tags of a repository.
func imageTags(t *testing.T, version string, tags ...string) (out string, ok bool) {
	t.Helper()
	cmd := exec.Command("bash", "image-tags.sh", version)
	cmd.Stdin = strings.NewReader(strings.Join(tags, "\n") + "\n")
	printed, err := cmd.Output()
	return strings.Join(strings.Fields(string(printed)), " "), err == nil
}

// "latest" and X.Y follow the newest release only, so that a second run for an
// older one moves neither back. Versions are compared as versions, and tags
// that are none do not count.
func TestImageTags(t *testing.T) {
	all := []string{"v0.1.0", "v0.1.1", "v0.2.0", "v0.2.1", "v0.10.0", "v9", "v99.0.0-rc1", "vendor", "nightly"}
	for version, want := range map[string]string{
		"v0.10.0": "0.10.0 0.10 latest",
		"v0.2.1":  "0.2.1 0.2",
		"v0.2.0":  "0.2.0",
		"v0.1.1":  "0.1.1 0.1",
		"v0.1.0":  "0.1.0",
	} {
		if got, ok := imageTags(t, version, all...); !ok || got != want {
			t.Errorf("%s: %q (ok=%v), want %q", version, got, ok, want)
		}
	}
	// The first release of all, and the lines as git ls-remote prints them.
	if got, _ := imageTags(t, "v0.1.0", "abc\trefs/tags/v0.1.0"); got != "0.1.0 0.1 latest" {
		t.Errorf("the first release: %q", got)
	}
	// v0.1.10 is no v0.1.1x of the minor 0.1 that could hide v0.1.1, and v0.10
	// is not the minor v0.1.
	if got, _ := imageTags(t, "v0.1.10", "v0.1.9", "v0.1.10", "v0.10.0"); got != "0.1.10 0.1" {
		t.Errorf("v0.1.10: %q", got)
	}
}

// Nothing is tagged from a list that the version is not in, or for something
// that is no version.
func TestImageTagsRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		version string
		tags    []string
	}{
		"an empty list":       {"v0.2.1", nil},
		"not in the list":     {"v0.2.1", []string{"v0.2.0", "v0.2.10"}},
		"no version":          {"", []string{"v0.2.1"}},
		"a branch":            {"main", []string{"main"}},
		"a suffix":            {"v0.2.1-rc1", []string{"v0.2.1-rc1"}},
		"a leading zero":      {"v0.02.1", []string{"v0.02.1"}},
		"more than a version": {"v0.2.1 latest", []string{"v0.2.1"}},
	} {
		if got, ok := imageTags(t, c.version, c.tags...); ok || got != "" {
			t.Errorf("%s: printed %q, ok=%v", name, got, ok)
		}
	}
}
