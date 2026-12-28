package release

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The README in Japanese is a translation of the one in English. Words cannot
// be compared, but what is no word can: the two have as many headings, the
// same commands, and the same places that they link to.
func TestTheREADMEInJapaneseFollowsTheOneInEnglish(t *testing.T) {
	read := func(name string) string {
		data, err := os.ReadFile("../" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	en, ja := read("README.md"), read("README.ja.md")

	headings := func(text string) (n int) {
		fenced := false
		for line := range strings.SplitSeq(text, "\n") {
			if strings.HasPrefix(line, "```") {
				fenced = !fenced
			}
			if !fenced && strings.HasPrefix(line, "## ") {
				n++
			}
		}
		return n
	}
	if e, j := headings(en), headings(ja); e != j {
		t.Errorf("%d headings in English, %d in Japanese", e, j)
	}

	// What is run or copied: the blocks of commands and of YAML. The words in
	// a placeholder of the YAML and in the picture are translated.
	blocks := func(text string) (out []string) {
		for _, m := range regexp.MustCompile("(?s)```(bash|yaml)\n(.*?)```").FindAllStringSubmatch(text, -1) {
			out = append(out, regexp.MustCompile(`<[^>\n]*SHA[^>\n]*>`).ReplaceAllString(m[2], "<SHA>"))
		}
		return out
	}
	if e, j := blocks(en), blocks(ja); !slices.Equal(e, j) {
		t.Errorf("the commands differ:\n%q\n%q", e, j)
	}

	// Where they lead, but for the link of each to the other.
	links := func(text string) (out []string) {
		for _, m := range regexp.MustCompile(`\]\(([^)\s]+)\)`).FindAllStringSubmatch(text, -1) {
			if m[1] != "README.md" && m[1] != "README.ja.md" {
				out = append(out, m[1])
			}
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	if e, j := links(en), links(ja); !slices.Equal(e, j) {
		t.Errorf("the links differ:\n%q\n%q", e, j)
	}
	if !strings.Contains(en, "(README.ja.md)") || !strings.Contains(ja, "(README.md)") {
		t.Error("each names the other")
	}

	// The table of what works has the same versions.
	versions := regexp.MustCompile(`\d+\.\d+`)
	if e, j := versions.FindAllString(en, -1), versions.FindAllString(ja, -1); !slices.Equal(e, j) {
		t.Errorf("the numbers differ:\n%q\n%q", e, j)
	}
}
