package release

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// A link to a heading leads to one: every relative link of the markdown of
// this repository names a file that is there, and with "#" a heading or an
// anchor of that file, as GitHub makes them.

// defaultBranch is how a link with a whole URL names a file of this
// repository as it is now. A link to a tag names what does not change.
var defaultBranch = regexp.MustCompile(`^https://github\.com/yusukensanta/tfbraid/(?:blob|tree)/main/`)

var (
	linkTarget     = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	linkWithText   = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	codeSpan       = regexp.MustCompile("`[^`]*`")
	tag            = regexp.MustCompile(`<[^>]*>`)
	explicitAnchor = regexp.MustCompile(`<a\s+(?:id|name)="([^"]+)"\s*>`)
	headingLine    = regexp.MustCompile(`^#{1,6}\s+(.*?)\s*#*\s*$`)
)

// anchorOf is the anchor that GitHub gives a heading, before it numbers the
// ones that repeat: lower case, the words of a link without its target, no
// character but letters, digits, "-", "_", and spaces, which become "-".
func anchorOf(heading string) string {
	heading = tag.ReplaceAllString(linkWithText.ReplaceAllString(heading, "$1"), "")
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(heading)) {
		switch {
		case r == ' ':
			b.WriteRune('-')
		case r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r):
			b.WriteRune(r)
		}
	}
	return b.String()
}

// markdownPage is what the test needs of one file.
type markdownPage struct {
	// anchors has every heading and every <a id="..."> of the page, with the
	// line that it is on, counted from 0.
	anchors  map[string]int
	headings map[string]bool
	lines    []string
	// prose is the lines without what is no markdown: blocks and spans of code.
	prose []string
}

func readMarkdown(t *testing.T, text string) markdownPage {
	t.Helper()
	p := markdownPage{anchors: map[string]int{}, headings: map[string]bool{}, lines: strings.Split(text, "\n")}
	seen := map[string]int{}
	fenced := false
	for i, line := range p.lines {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
			p.prose = append(p.prose, "")
			continue
		}
		if fenced {
			p.prose = append(p.prose, "")
			continue
		}
		prose := codeSpan.ReplaceAllString(line, "")
		p.prose = append(p.prose, prose)
		if m := headingLine.FindStringSubmatch(line); m != nil {
			anchor := anchorOf(m[1])
			n := seen[anchor]
			seen[anchor] = n + 1
			if n > 0 {
				anchor += "-" + strconv.Itoa(n)
			}
			p.anchors[anchor] = i
			p.headings[anchor] = true
		}
		for _, m := range explicitAnchor.FindAllStringSubmatch(prose, -1) {
			if _, twice := p.anchors[m[1]]; twice {
				t.Errorf("the anchor %q is there twice", m[1])
			}
			p.anchors[m[1]] = i
		}
	}
	return p
}

// markdownOfTheRepository returns every markdown file, by its path from the top.
func markdownOfTheRepository(t *testing.T) map[string]markdownPage {
	t.Helper()
	pages := map[string]markdownPage{}
	err := filepath.WalkDir("..", func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(file, ".md") {
			return nil
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		name, err := filepath.Rel("..", file)
		if err != nil {
			return err
		}
		pages[filepath.ToSlash(name)] = readMarkdown(t, string(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return pages
}

// leadsTo says where a link of the page from leads: the file, by its path from
// the top, and the anchor. local is false for a link that leaves the
// repository as it is now.
func leadsTo(from, target string) (file, anchor string, local bool) {
	if defaultBranch.MatchString(target) {
		from, target = "", defaultBranch.ReplaceAllString(target, "")
	} else if strings.Contains(target, ":") || strings.HasPrefix(target, "//") {
		return "", "", false
	}
	target, anchor, _ = strings.Cut(target, "#")
	if target == "" {
		return from, anchor, true
	}
	if strings.HasPrefix(target, "/") {
		return "", "", false
	}
	return path.Join(path.Dir(from), target), anchor, true
}

func TestEveryLinkToAHeadingLeadsToOne(t *testing.T) {
	pages := markdownOfTheRepository(t)
	names := make([]string, 0, len(pages))
	for name := range pages {
		names = append(names, name)
	}
	slices.Sort(names)
	files, headings := 0, 0
	for _, name := range names {
		for i, line := range pages[name].prose {
			for _, m := range linkTarget.FindAllStringSubmatch(line, -1) {
				file, anchor, local := leadsTo(name, m[1])
				if !local {
					continue
				}
				if strings.HasPrefix(file, "../") {
					t.Errorf("%s:%d: %s leads out of the repository", name, i+1, m[1])
					continue
				}
				files++
				if _, err := os.Stat(filepath.Join("..", filepath.FromSlash(file))); err != nil {
					t.Errorf("%s:%d: %s leads to %s, which is not there", name, i+1, m[1], file)
					continue
				}
				page, markdown := pages[file]
				if anchor == "" || !markdown {
					continue
				}
				headings++
				if _, found := page.anchors[anchor]; !found {
					t.Errorf("%s:%d: %s leads to no heading and no anchor of %s", name, i+1, m[1], file)
				}
			}
		}
	}
	t.Logf("%d links to files of the repository, %d of them to a heading or an anchor, in %d files", files, headings, len(names))
	// A test that finds no links has checked nothing.
	if files < 300 || headings < 150 {
		t.Errorf("only %d links to files and %d to headings were found", files, headings)
	}
}

// The algorithm, on headings whose anchors GitHub is known to make so.
func TestAnchorsAreMadeAsGitHubMakesThem(t *testing.T) {
	page := readMarkdown(t, strings.Join([]string{
		"# Using tfbraid",
		"## Workspaces, and one coordinator for each state",
		"### Reconcile",
		"```yaml",
		"# Not run on GitHub: an example.",
		"```",
		"#### Reconcile",
		"## The input `accept-loss`, and [a link](other.md#there)",
		"## 使い方: plan と apply",
		"## snake_case and kebab-case?",
		`| <a id="old"></a>[New](other.md#new) |`,
		"`<a id=\"code\"></a>`",
	}, "\n"))
	want := []string{
		"using-tfbraid", "workspaces-and-one-coordinator-for-each-state", "reconcile", "reconcile-1",
		"the-input-accept-loss-and-a-link", "使い方-plan-と-apply", "snake_case-and-kebab-case", "old",
	}
	got := make([]string, 0, len(page.anchors))
	for anchor := range page.anchors {
		got = append(got, anchor)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the anchors are\n%q, not\n%q", got, want)
	}
	if page.headings["old"] || !page.headings["reconcile-1"] {
		t.Errorf("the headings are %v", page.headings)
	}
}

// docs/usage.md was one page up to v0.5.0, and links to its headings are in
// released notes, in issues, and elsewhere. testdata/usage-anchors.txt has the
// anchors of that page. Each is still in docs/usage.md: as a heading, or as an
// anchor on a line with a link to the heading in a page of docs/usage.
func TestTheOldAnchorsOfUsageLeadOn(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "usage-anchors.txt"))
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Fields(string(data))
	if len(old) != 51 {
		t.Fatalf("%d anchors of the old page, and it had 51", len(old))
	}
	pages := markdownOfTheRepository(t)
	const usage = "docs/usage.md"
	page, found := pages[usage]
	if !found {
		t.Fatalf("no %s", usage)
	}
	stay, lead := 0, 0
	for _, anchor := range old {
		i, found := page.anchors[anchor]
		switch {
		case !found:
			t.Errorf("%s has no heading and no anchor %q any more", usage, anchor)
			continue
		case page.headings[anchor]:
			stay++
			continue
		}
		// The line of the anchor says where the section is now.
		leads := false
		for _, m := range linkTarget.FindAllStringSubmatch(page.prose[i], -1) {
			file, to, local := leadsTo(usage, m[1])
			if !local || !strings.HasPrefix(file, "docs/usage/") || to == "" {
				continue
			}
			if !pages[file].headings[to] {
				t.Errorf("the anchor %q leads to %s, which has no heading %q", anchor, file, to)
			}
			leads = true
		}
		if !leads {
			t.Errorf("the anchor %q of %s is on a line that leads to no heading of a page in docs/usage:\n%s", anchor, usage, page.lines[i])
		} else {
			lead++
		}
	}
	t.Logf("%d of the old anchors are headings of %s still, and %d lead on", stay, usage, lead)
	if stay+lead != len(old) && !t.Failed() {
		t.Errorf("%d stay and %d lead on, of %d", stay, lead, len(old))
	}
}
