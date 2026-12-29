//go:build !windows

package action

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The function matches, as shared.sh and run.sh have it: the one place where
// a script tests with [[ =~ ]], in the locale C.
const matchesInC = "matches() {\n  local LC_ALL=C\n  [[ $1 =~ $2 ]]\n}\n"

var (
	// A range in brackets, such as [a-f] or [^0-9A-Z_]: what a locale decides.
	bracketRange = regexp.MustCompile(`\[[^\]\s]*[A-Za-z0-9]-[A-Za-z0-9]`)
	// A line that only gives an expression a name, for matches.
	namedExpression = regexp.MustCompile(`^[a-z_]+='\^[^']*\$'$`)
	// A call of matches with its two arguments: a value, which has no space
	// in it, and the expression in quotes.
	callOfMatches = regexp.MustCompile(`\bmatches "\$\S*" ('[^']*'|"[^"]*")`)
	// A program of jq, whose expressions no locale changes.
	ofJq = regexp.MustCompile(`\b(test|scan|sub|gsub|capture)\("`)
	// A script reads shared.sh, which is beside it.
	readsShared = regexp.MustCompile(`(?m)^\. "(\$shared|\$here/shared\.sh|\$\(dirname "\$\{BASH_SOURCE\[0\]\}"\)/shared\.sh)"$`)
	// A variable in an expression: what it holds is not seen here.
	variable = regexp.MustCompile(`\$[A-Za-z_{]`)
)

// scriptsOfTheAction are the scripts of the action, by name, each as its lines.
func scriptsOfTheAction(t *testing.T) map[string][]string {
	t.Helper()
	names, err := filepath.Glob("*.sh")
	if err != nil || len(names) < 8 {
		t.Fatalf("the scripts of the action: %v, %v", names, err)
	}
	scripts := map[string][]string{}
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		scripts[name] = strings.Split(string(data), "\n")
	}
	return scripts
}

// No script of the action tests a range of characters in the locale of the
// job. Which characters are in [a-f] or [A-Z] is by the order of the locale,
// so every such test goes through matches, which makes it in the locale C.
// This reads the scripts, since the machine of a test need not have a locale
// that differs: the next test runs them where it has one.
func TestScriptsTestRangesOnlyInMatches(t *testing.T) {
	scripts := scriptsOfTheAction(t)
	// The function is in shared.sh, and run.sh has a copy that is the same.
	for _, name := range []string{"shared.sh", "run.sh"} {
		if n := strings.Count(strings.Join(scripts[name], "\n"), "\n"+matchesInC); n != 1 {
			t.Errorf("%s has the function matches %d times in the form that tests in the locale C, and needs it once:\n%s", name, n, matchesInC)
		}
	}
	inMatches := strings.Split(matchesInC, "\n")[2]
	for name, lines := range scripts {
		calls := false
		for i, line := range lines {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "#") {
				continue
			}
			at := name + ":" + strconv.Itoa(i+1) + ": " + code
			if _, after, found := strings.Cut(code, "=~"); found && line != inMatches {
				// A list of words has nothing that a locale orders. Anything
				// else, and what a variable holds, is for matches.
				if strings.Contains(strings.TrimSuffix(strings.SplitN(after, "]]", 2)[0], " "), "[") || variable.MatchString(after) {
					t.Errorf("%s\ntests with =~ outside of matches, with an expression that can have a range", at)
				}
			}
			if line == inMatches && name != "shared.sh" && name != "run.sh" {
				t.Errorf("%s has a copy of matches: read shared.sh", name)
			}
			if callOfMatches.MatchString(code) {
				calls = true
			}
			// A range anywhere else: in a pattern of case, of grep, sed, or awk.
			rest := callOfMatches.ReplaceAllString(code, "")
			if bracketRange.MatchString(rest) && !namedExpression.MatchString(code) && !ofJq.MatchString(code) {
				t.Errorf("%s\nhas a range of characters that is not an expression for matches", at)
			}
			for _, tool := range []string{"grep ", "sed ", "awk ", "expr "} {
				if strings.Contains(code, tool) && bracketRange.MatchString(code) {
					t.Errorf("%s\ngives %sa range of characters, in the locale of the job", at, tool)
				}
			}
		}
		// Whoever calls matches has it: from shared.sh, or as run.sh has it.
		// The two parts of approval.sh are read by it, after shared.sh.
		text := strings.Join(lines, "\n")
		reads := readsShared.MatchString(text)
		switch {
		case !calls, name == "run.sh", name == "shared.sh", reads:
		case name == "approval-review.sh" || name == "approval-comment.sh":
			whole := strings.Join(scripts["approval.sh"], "\n")
			first, part := strings.Index(whole, "/shared.sh\"\n"), strings.Index(whole, "/"+name+"\"\n")
			if first < 0 || part < first {
				t.Errorf("approval.sh does not read shared.sh before %s, which calls matches", name)
			}
		default:
			t.Errorf("%s calls matches and does not read shared.sh", name)
		}
	}
	// The test itself: what it has to find, it finds.
	for line, bad := range map[string]bool{
		`[[ $head =~ ^[0-9a-f]{40}$ ]] || fail`: true, `[[ $ref =~ $is_commit ]]`: true, `case $x in [a-f]*) ;; esac`: true,
		`matches "$head" '^[0-9a-f]{40}$' || fail`: false, `[[ ! $cmd =~ ^(status|reconcile|export)$ ]]`: false, `is_commit='^[0-9a-f]{40}$'`: false,
	} {
		_, after, found := strings.Cut(line, "=~")
		raw := found && (strings.Contains(strings.TrimSuffix(strings.SplitN(after, "]]", 2)[0], " "), "[") || variable.MatchString(after))
		elsewhere := bracketRange.MatchString(callOfMatches.ReplaceAllString(line, "")) && !namedExpression.MatchString(line)
		if (raw || elsewhere) != bad {
			t.Errorf("the test takes %q for %v", line, raw || elsewhere)
		}
	}
}

// candidates are characters that some locale has in a range of letters or
// digits of ASCII, and the locale C has not.
var candidates = []string{"B", "E", "Z", "@", "é", "ä", "õ", "ž", "ı"}

// fitsIn reports whether bash takes the character for one of the expression,
// with these variables of the locale.
func fitsIn(env []string, char, expression string) bool {
	cmd := exec.Command("bash", "-c", `[[ $1 =~ $2 ]]`, "bash", char, expression)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	return cmd.Run() == nil
}

// differs reports whether a locale has one of the candidates in the range,
// and returns the first.
func differs(env []string, expression string) string {
	for _, c := range candidates {
		if fitsIn(env, c, expression) && !fitsIn([]string{"LC_ALL=C"}, c, expression) {
			return c
		}
	}
	return ""
}

// localeWithOtherRanges returns the variables of a locale in which a range
// has a character that it has not in the locale C, as bash tests it, or nil
// where the machine has no such locale and none can be made.
//
// One is made where the machine has localedef and the source of the locale
// POSIX, as a Linux with glibc has them: the same locale, but that B and @
// come after a in its order. It is written to a directory of the test and
// found by LOCPATH, so nothing is installed. Else the locales of the machine
// are tried.
func localeWithOtherRanges(t *testing.T) []string {
	t.Helper()
	const expression = "^[a-z]$"
	if source, err := os.ReadFile("/usr/share/i18n/locales/POSIX"); err == nil {
		before, order, found := strings.Cut(string(source), "\nLC_COLLATE\n")
		if _, err := exec.LookPath("localedef"); err == nil && found && strings.Count(order, "<U0061>\n") == 1 {
			for _, moved := range []string{"<U0040>\n", "<U0042>\n"} {
				order = strings.Replace(strings.Replace(order, moved, "", 1), "<U0061>\n", "<U0061>\n"+moved, 1)
			}
			dir := t.TempDir()
			file := filepath.Join(dir, "source")
			if err := os.WriteFile(file, []byte(before+"\nLC_COLLATE\n"+order), 0o600); err != nil {
				t.Fatal(err)
			}
			// It warns about the categories that the locale POSIX leaves out.
			made, _ := exec.Command("localedef", "-c", "-i", file, "-f", "UTF-8", filepath.Join(dir, "xx_XX.UTF-8")).CombinedOutput()
			env := []string{"LC_ALL=xx_XX.UTF-8", "LOCPATH=" + dir}
			if differs(env, expression) != "" {
				return env
			}
			t.Logf("a locale with another order could not be made:\n%s", made)
		}
	}
	out, err := exec.Command("locale", "-a").Output()
	if err != nil {
		return nil
	}
	names := strings.Fields(string(out))
	slices.Sort(names)
	for _, name := range names {
		if env := []string{"LC_ALL=" + name}; differs(env, expression) != "" {
			return env
		}
	}
	return nil
}

// In a locale whose ranges have more in them than those of the locale C, the
// scripts still take only what the locale C has in a range, and what they
// start keeps the locale of the job. It runs where the machine has such a
// locale or can make one. Where it cannot, the test before this one is what
// holds the scripts to matches.
func TestScriptsMatchInTheLocaleCWhereAnotherDiffers(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}
	locale := localeWithOtherRanges(t)
	if locale == nil {
		t.Skip("no locale of this machine (locale -a) has another character in [a-z] than the locale C, as bash tests it, and none could be made with localedef: " +
			"nothing to run the scripts in. TestScriptsTestRangesOnlyInMatches reads them instead")
	}
	set := func(env map[string]string) {
		for _, v := range locale {
			name, value, _ := strings.Cut(v, "=")
			env[name] = value
		}
	}
	const letter, digit = "^[A-Za-z0-9_]$", "^[0-9a-f]$"
	char := differs(locale, "^[a-z]$")
	t.Logf("with %v, %s fits [a-z]", locale, char)

	// The function: no in the locale C, and the locale of the job afterwards.
	cmd := exec.Command("bash", "-c", `. ./shared.sh; if matches "$1" "$2"; then echo fits; fi; if [[ $1 =~ $2 ]]; then echo "the locale of the job"; fi; echo "$LC_ALL"`, "bash", char, "^[a-z]$")
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, locale...)
	out, err := cmd.CombinedOutput()
	if want := "the locale of the job\n" + strings.TrimPrefix(locale[0], "LC_ALL=") + "\n"; err != nil || string(out) != want {
		t.Errorf("shared.sh: %v\n%s\nwant\n%s", err, out, want)
	}

	// A script that reads it: a name of a variable with such a character.
	ran := 0
	if char := differs(locale, letter); char != "" {
		ran++
		a := newInputs(t, "plan")
		set(a.env)
		a.env["INPUT_ISOLATE_ENV"] = "NAME" + char
		if out, code := a.run(); code != 1 || !strings.Contains(out, "isolate-env takes the names of variables") {
			t.Errorf("inputs.sh with a name that ends in %s: exit %d\n%s", char, code, out)
		}
		a.env["INPUT_ISOLATE_ENV"] = "NAME"
		if out, code := a.run(); code != 0 {
			t.Errorf("inputs.sh with a name: exit %d\n%s", code, out)
		}
	}
	// run.sh, with its copy: the ID of a commit with such a character.
	if char := differs(locale, digit); char != "" {
		ran++
		remote := t.TempDir()
		sh(t, remote, "git init -q -b main . && git commit -q --allow-empty -m one")
		id := sh(t, remote, "git rev-parse HEAD")
		for base, taken := range map[string]bool{id: true, id[:39] + char: false} {
			a := newAction(t, "land")
			dir := t.TempDir()
			sh(t, dir, "git clone -q file://"+remote+" .")
			a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_BASE"], a.env["GITHUB_BASE_REF"] = dir, base, ""
			set(a.env)
			out, code := a.run()
			if refused := code == 1 && strings.Contains(out, "base is not a branch of origin in the form origin/NAME"); refused == taken || taken && code != 0 {
				t.Errorf("run.sh with the base %s: exit %d\n%s", base, code, out)
			}
		}
	}
	if ran == 0 {
		t.Errorf("with %v no script was run: no character fits %s or %s", locale, letter, digit)
	}
}
