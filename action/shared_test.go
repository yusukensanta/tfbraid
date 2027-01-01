//go:build !windows

package action

import (
	"regexp"
	"strings"
	"testing"
)

// What a script must not write by itself, beside a function or a variable of
// shared.sh under the same name: the same thing under another name, or no
// name at all.
var copiesOfShared = map[string]*regexp.Regexp{
	"its own look at which process it is":          regexp.MustCompile(`\bBASHPID\b`),
	"the list of the merge methods":                regexp.MustCompile(`\b(merge|squash|rebase) *\| *(merge|squash|rebase)\b`),
	"the form of the author of a comment":          regexp.MustCompile(`\(\\\[bot\\\]\)\?`),
	"the author of the comments where none is set": regexp.MustCompile(`(:-|=['"]?)github-actions\[bot\]`),
	"jq without the definitions of the home":       regexp.MustCompile(`HOME=/dev/null +command +jq`),
}

var (
	definesFunction = regexp.MustCompile(`^\s*(?:function +)?([A-Za-z_][A-Za-z0-9_]*) *\(\)`)
	definesVariable = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)=`)
)

// copiesIn says which lines of a script have what shared.sh holds.
func copiesIn(lines []string, functions, variables map[string]bool) []string {
	var found []string
	for _, line := range lines {
		code := strings.TrimSpace(line)
		if strings.HasPrefix(code, "#") {
			continue
		}
		if m := definesFunction.FindStringSubmatch(line); m != nil && functions[m[1]] {
			found = append(found, "the function "+m[1]+": "+code)
		}
		if m := definesVariable.FindStringSubmatch(code); m != nil && variables[m[1]] {
			found = append(found, "the variable "+m[1]+": "+code)
		}
		for what, form := range copiesOfShared {
			if form.MatchString(code) {
				found = append(found, what+": "+code)
			}
		}
	}
	return found
}

// What the scripts of the action share is in shared.sh, so that a change
// reaches every one of them. No other script has its own copy.
func TestScriptsHaveNoCopyOfWhatTheyShare(t *testing.T) {
	t.Parallel()
	scripts := scriptsOfTheAction(t)
	functions, variables := map[string]bool{}, map[string]bool{}
	for _, line := range scripts["shared.sh"] {
		if m := definesFunction.FindStringSubmatch(line); m != nil {
			functions[m[1]] = true
		}
		if m := definesVariable.FindStringSubmatch(line); m != nil {
			variables[m[1]] = true
		}
	}
	for _, name := range []string{"jq", "own", "matches"} {
		if !functions[name] {
			t.Errorf("shared.sh does not define the function %s", name)
		}
	}
	for _, name := range []string{"merge_methods", "merge_method", "comment_author", "default_comment_author", "comment_author_wanted"} {
		if !variables[name] {
			t.Errorf("shared.sh does not set %s", name)
		}
	}
	shared := strings.Join(scripts["shared.sh"], "\n")
	for what, form := range copiesOfShared {
		if !form.MatchString(shared) {
			t.Errorf("shared.sh does not have %s: the test looks for another form than the one that is used", what)
		}
	}
	for name, lines := range scripts {
		if name == "shared.sh" {
			continue
		}
		for _, found := range copiesIn(lines, functions, variables) {
			t.Errorf("%s has its own copy of %s\nread it from shared.sh", name, found)
		}
	}
	// The test itself: what it has to find, it finds.
	for line, copied := range map[string]bool{
		`own() {`: true, `  jq() { HOME=/dev/null command jq "$@"; }`: true, `merge_methods='merge'`: true,
		`matches "$method" '^(merge|squash|rebase)$'`: true, `  merge | squash | rebase) x=$also ;;`: true,
		`matches "$a" '^[A-Za-z0-9][A-Za-z0-9_-]*(\[bot\])?$'`: true, `a=${INPUT_COMMENT_AUTHOR:-github-actions[bot]}`: true,
		`matches "$x" '^(rebase|squash|merge)$'`: true, `  squash | merge) ;;`: true, `[[ $x =~ ^(rebase|merge)$ ]]`: true,
		`[[ $how == merged || $how == lost ]]`: false,
		`matches "$method" "$merge_method"`:    false, `author=${INPUT_COMMENT_AUTHOR:-$default_comment_author}`: false,
		`own || exit "$1"`: false, `# merge|squash|rebase`: false,
	} {
		if found := copiesIn([]string{line}, functions, variables); (len(found) > 0) != copied {
			t.Errorf("the test takes %q for %v", line, found)
		}
	}
}
