package config

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// A name of a commit is what git takes it for, or refused if it is not clear.
func TestResolveCommit(t *testing.T) {
	repo := t.TempDir()
	script(t, repo, `
git init -q -b main . && git commit -q --allow-empty -m one && git commit -q --allow-empty -m two
git update-ref refs/remotes/origin/main HEAD && git update-ref refs/remotes/origin/feature HEAD~1
git remote add origin /nowhere && git tag v1 HEAD~1 && git tag -a -m x annotated HEAD
git update-ref refs/remotes/origin/release/1 HEAD`)
	id := func(rev string) string {
		out, err := exec.Command("git", "-C", repo, "rev-parse", "--verify", rev+"^{commit}").Output()
		if err != nil {
			t.Fatalf("%s: %v", rev, err)
		}
		return strings.TrimSpace(string(out))
	}
	one, two := id("HEAD~1"), id("HEAD")
	check := func(when string, want map[string]string) {
		t.Helper()
		for rev, commit := range want {
			got, err := ResolveCommit(context.Background(), repo, rev)
			switch commit {
			case "ambiguous":
				if !errors.Is(err, ErrAmbiguous) || got != "" {
					t.Errorf("%s: %s is %q, %v", when, rev, got, err)
				}
				if _, _, err := Load(context.Background(), repo, rev); !errors.Is(err, ErrAmbiguous) {
					t.Errorf("%s: settings of %s: %v", when, rev, err)
				}
			case "none":
				if err == nil || errors.Is(err, ErrAmbiguous) {
					t.Errorf("%s: %s is %q, %v", when, rev, got, err)
				}
			default:
				if err != nil || got != commit {
					t.Errorf("%s: %s is %q, %v; want %s", when, rev, got, err, commit)
				}
			}
		}
	}
	check("as people name them", map[string]string{
		"HEAD": two, "@": two, "HEAD~1": one, "main": two, "main^": one, "origin/main": two, "origin/main~1": one, "origin/feature": one,
		"origin/release/1": two, "refs/remotes/origin/main": two, "remotes/origin/main": two, "heads/main": two, "v1": one, "annotated": two,
		two: two, two[:10]: two, "main@{0}": two,
		"origin/none": "none", "none": "none", "": "none", "-h": "none", "--all": "none", "^main": "none", ":/one": "none", ":x": "none", strings.Repeat("1", 40): "none",
	})
	// The same commit under two names is no question.
	script(t, repo, "git tag origin/main refs/remotes/origin/main && git tag -a -m x origin/release/1 HEAD")
	check("with tags on the same commit", map[string]string{"origin/main": two, "origin/release/1": two})

	script(t, repo, `
git tag -f origin/main HEAD~1 && git tag main HEAD~1 && git branch origin/feature HEAD
git tag refs/remotes/origin/gone HEAD~1 && git tag origin/unfetched HEAD~1 && git tag `+two[:10]+` HEAD~1`)
	check("with others of the same name", map[string]string{
		"origin/main": "ambiguous", "origin/main~0": "ambiguous", "main": "ambiguous", "main^": "ambiguous", "origin/feature": "ambiguous",
		"origin/unfetched": "ambiguous", "refs/remotes/origin/gone": "ambiguous", two[:10]: "ambiguous",
		"refs/remotes/origin/main": two, "refs/heads/main": two, "refs/tags/main": one, two: two, "HEAD": two, "v1": one,
	})
}

// What is said of a name that is no commit is true whatever the reason is: it
// does not send anyone to fetch what is there.
func TestNoCommitOfThatName(t *testing.T) {
	repo := t.TempDir()
	// Four digits have 65536 values: some of 2000 objects share theirs.
	script(t, repo, `git init -q -b main . && echo x > f && git add f && git commit -q -m one
i=0; while [ $i -lt 2000 ]; do printf 'blob\nmark :%d\ndata <<E\n%d\nE\n\n' $((i+1)) $i; i=$((i+1)); done | git fast-import --quiet`)
	out, err := exec.Command("git", "-C", repo, "cat-file", "--batch-check=%(objectname)", "--batch-all-objects").Output()
	if err != nil {
		t.Fatal(err)
	}
	// Not four digits that the commit has, too: git takes those for the commit.
	// Its ID is another one in every run.
	head, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	seen, twice := map[string]bool{}, ""
	for id := range strings.Lines(string(out)) {
		if seen[id[:4]] && id[:4] != string(head[:4]) {
			twice = id[:4]
		}
		seen[id[:4]] = true
	}
	blob, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD:f").Output()
	if err != nil || twice == "" {
		t.Fatalf("%v, %q", err, twice)
	}
	for what, rev := range map[string]string{"missing": strings.Repeat("1", 40), "a blob": strings.TrimSpace(string(blob)), "a short ID of two": twice} {
		id, err := ResolveCommit(context.Background(), repo, rev)
		if id != "" || err == nil || !strings.Contains(err.Error(), "git cannot take \""+rev+"\" for one commit of this clone: it is not there, it is no commit, or a short ID fits more than one object") {
			t.Errorf("%s: %q, %v", what, id, err)
		}
	}
}

// A branch is named as the clone has it, origin/main, or by its bare name.
// The bare name is the branch of origin, and of no other remote, only where
// git can take it for nothing else and keeps the name for nothing of its own.
func TestBareNameOfABranch(t *testing.T) {
	repo := t.TempDir()
	// As the checkout of a job is: HEAD on no branch, the branches under the remote.
	script(t, repo, `
git init -q -b work . && git commit -q --allow-empty -m one && git commit -q --allow-empty -m two && git commit -q --allow-empty -m three
git checkout -q --detach && git branch -D -q work
git remote add origin /nowhere && git remote add team/infra /nowhere && git remote add fork /nowhere
git update-ref refs/remotes/origin/main HEAD~1 && git update-ref refs/remotes/origin/release/1 HEAD~2
git update-ref refs/remotes/team/infra/main HEAD~1 && git update-ref refs/remotes/team/infra/theirs HEAD && git update-ref refs/remotes/fork/theirs HEAD
git update-ref refs/remotes/origin/split HEAD && git update-ref refs/remotes/fork/split HEAD~1
git update-ref refs/remotes/origin/origin/main HEAD && git update-ref refs/remotes/origin/heads/x HEAD && git update-ref refs/remotes/origin/team/infra HEAD
git update-ref refs/remotes/origin/fork/main HEAD
git update-ref refs/remotes/origin/tagged HEAD && git tag tagged HEAD~1 && git update-ref refs/remotes/origin/same HEAD && git tag -a -m x same HEAD
for name in FETCH_HEAD ORIG_HEAD MERGE_HEAD AUTO_MERGE V2 X-1; do git update-ref refs/remotes/origin/$name HEAD~2; done`)
	id := func(rev string) string {
		out, err := exec.Command("git", "-C", repo, "rev-parse", "--verify", rev+"^{commit}").Output()
		if err != nil {
			t.Fatalf("%s: %v", rev, err)
		}
		return strings.TrimSpace(string(out))
	}
	one, two, three := id("HEAD~2"), id("HEAD~1"), id("HEAD")
	check := func(when string, want map[string]string) {
		t.Helper()
		for rev, commit := range want {
			got, err := ResolveCommit(context.Background(), repo, rev)
			switch commit {
			case "ambiguous":
				if !errors.Is(err, ErrAmbiguous) || got != "" {
					t.Errorf("%s: %s is %q, %v", when, rev, got, err)
				}
				if _, _, err := Load(context.Background(), repo, rev); !errors.Is(err, ErrAmbiguous) {
					t.Errorf("%s: settings of %s: %v", when, rev, err)
				}
			case "none":
				// The error from before there was a bare name.
				if err == nil || errors.Is(err, ErrAmbiguous) || got != "" || !strings.Contains(err.Error(), "git cannot take \""+rev+"\" for one commit of this clone") {
					t.Errorf("%s: %s is %q, %v", when, rev, got, err)
				}
			default:
				if err != nil || got != commit {
					t.Errorf("%s: %s is %q, %v; want %s", when, rev, got, err, commit)
				}
			}
		}
	}
	check("in a clone without local branches", map[string]string{
		"main": two, "origin/main": two, "refs/remotes/origin/main": two, "main~1": one, "main^": one, "release/1": one,
		// Only origin is looked at: a branch that other remotes have is none,
		// and they are not asked where origin has it.
		"theirs": "none", "split": three, "fork/split": two, "fork/theirs": three,
		// Not bare: each says where it is, and is looked for nowhere else,
		// also not as a branch of origin whose name begins like a remote.
		"origin/origin/main": three, "origin/none": "none", "heads/x": "none", "remotes/x": "none", "refs/main": "none", "team/infra/none": "none", "team/infra": "none",
		"fork/main": "none", "origin": "none", "none": "none",
		// A name that git keeps for refs of its own is no name of a branch,
		// whether git has such a ref at the moment or not.
		"FETCH_HEAD": "none", "ORIG_HEAD": "none", "MERGE_HEAD": "none", "AUTO_MERGE": "none", "V2": "none", "X-1": "none", "origin/FETCH_HEAD": one,
		// A tag of the name: on another commit it is not clear, on the same it is.
		"tagged": "ambiguous", "tagged~1": "ambiguous", "refs/tags/tagged": two, "origin/tagged": three, "same": three,
	})

	// What git keeps under such a name is what the name stands for, as before:
	// it is not refused, and it is not the branch.
	// Written as a fetch writes it: a newer git updates no such ref by hand.
	script(t, repo, "printf '%s\\t\\tbranch main of origin\\n' \"$(git rev-parse HEAD)\" > \"$(git rev-parse --git-dir)/FETCH_HEAD\" && git update-ref ORIG_HEAD HEAD~1")
	check("with refs of git's own", map[string]string{"FETCH_HEAD": three, "ORIG_HEAD": two, "MERGE_HEAD": "none"})
	script(t, repo, ": > \"$(git rev-parse --git-dir)/FETCH_HEAD\"")
	check("with an empty FETCH_HEAD", map[string]string{"FETCH_HEAD": "none"})

	// A local branch is what the name stands for, as before, however old it
	// is: it is the user's own. A tag beside it has to agree with it.
	script(t, repo, "git branch main HEAD~2 && git branch tagged HEAD~1")
	check("with a local branch", map[string]string{"main": one, "origin/main": two, "tagged": two, "origin/tagged": three})
	script(t, repo, "git tag main HEAD")
	check("with a local branch and a tag that differ", map[string]string{"main": "ambiguous"})

	// A name that begins as a place does is only the ref that it spells: a
	// tag that is called heads/x or tags/x is not it.
	script(t, repo, "git tag heads/x HEAD && git tag tags/x HEAD && git tag remotes/x HEAD && git tag tags/y HEAD && git tag y HEAD~1 && git branch x HEAD~1")
	check("with tags that are named as places are", map[string]string{
		"heads/x": "ambiguous", "tags/x": "ambiguous", "remotes/x": "ambiguous", "tags/y": "ambiguous", "refs/heads/x": two, "refs/tags/tags/x": three, "heads/none": "none",
	})
	script(t, repo, "git branch -D -q x")
	check("with such a tag and no branch", map[string]string{"heads/x": "ambiguous"})

	// A word of digits of an ID is the branch of origin only where no object
	// begins with it.
	word := "cafe"
	if strings.HasPrefix(one, word) || strings.HasPrefix(two, word) || strings.HasPrefix(three, word) {
		word = "beef"
	}
	script(t, repo, "git update-ref refs/remotes/origin/"+word+" HEAD~1")
	if out, err := exec.Command("git", "-C", repo, "rev-parse", "--disambiguate="+word).Output(); err != nil || len(out) != 0 {
		t.Skipf("an object of this clone begins with %s: %s, %v", word, out, err)
	}
	check("with a word of such digits", map[string]string{word: two, "origin/" + word: two})

	// A name of the form of a whole ID is that commit, or nothing: not a tag
	// that is called so, and not the commit that an annotated tag is on.
	long := strings.Repeat("a", 64)
	if len(three) == 64 {
		long = strings.Repeat("a", 40)
	}
	script(t, repo, "git tag "+long+" HEAD~1 && git tag -a -m noted noted HEAD~1")
	out, err := exec.Command("git", "-C", repo, "rev-parse", "refs/tags/noted").Output()
	if err != nil {
		t.Fatal(err)
	}
	noted := strings.TrimSpace(string(out))
	check("with a tag of the form of an ID", map[string]string{long: "ambiguous", three: three, noted: "ambiguous", strings.ToUpper(noted): "ambiguous", strings.ToUpper(three): three})
	// With steps behind it as well: they lead on from the tag, and from
	// nothing else than the object of an ID.
	check("with steps behind such a name", map[string]string{
		long + "~0": "ambiguous", long + "^{commit}": "ambiguous", strings.ToUpper(long) + "~0": "none",
		three + "~0": three, three + "~1": two, strings.ToUpper(three) + "^": two, noted + "^{commit}": two, noted + "~0": two,
	})
	for rev, want := range map[string]bool{three: true, strings.ToUpper(three): false, three[:10]: false, "HEAD": false, long: false, noted: false, three + "~0": false} {
		id, exact, err := ExactCommit(context.Background(), repo, rev)
		if err != nil || exact != want || exact && id != three {
			t.Errorf("%s as the commit itself: %q, %v, %v", rev, id, exact, err)
		}
	}
	if _, exact, err := ExactCommit(context.Background(), repo, strings.Repeat("1", len(three))); err == nil || exact {
		t.Errorf("an ID that the clone does not have: %v, %v", exact, err)
	}

	// The first digits of the ID of an object: whoever brings a commit into
	// the clone chooses those. A branch of that name is not taken for them,
	// and they are not taken for the branch.
	short := three[:7]
	script(t, repo, "git update-ref refs/remotes/origin/"+short+" HEAD~2 && git update-ref refs/remotes/origin/"+three[:4]+" HEAD~2")
	// Digits alone are a name that is never the branch: git takes them for
	// the object, as before.
	is := func(digits string) string {
		if rootRef.MatchString(digits) {
			return three
		}
		return "ambiguous"
	}
	check("with the name of an ID", map[string]string{short: is(short), three[:4]: is(three[:4]), "origin/" + short: one, three: three})
}

// The error for a name that is no commit says where it was looked for, and
// the settings and a landing pass that on. A report has the places in words
// and not by name.
func TestErrorSaysWhatWasLookedFor(t *testing.T) {
	repo := t.TempDir()
	script(t, repo, `git init -q -b work . && git commit -q --allow-empty -m one && git remote add origin /nowhere && git remote add fork /nowhere`)
	// The form of a whole ID, by the length of this repository and by the other.
	head, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	whole, other := strings.Repeat("1", 40), strings.Repeat("a", 64)
	if len(strings.TrimSpace(string(head))) == 64 {
		whole, other = strings.Repeat("1", 64), strings.Repeat("a", 40)
	}
	for rev, want := range map[string]string{
		// A bare name: the places of git, and the branch of origin. It is no ID.
		"main": `It was looked for where git looks for a ref of that name (main, refs/main, refs/tags/main, refs/heads/main, refs/remotes/main, refs/remotes/main/HEAD), ` +
			`and as the branch of origin (refs/remotes/origin/main).`,
		// One that can be the first digits of an ID.
		"cafe": `It was looked for where git looks for a ref of that name (cafe, refs/cafe, refs/tags/cafe, refs/heads/cafe, refs/remotes/cafe, refs/remotes/cafe/HEAD), ` +
			`as the branch of origin (refs/remotes/origin/cafe), and as the ID of an object.`,
		"CAFE1": `It was looked for where git looks for a ref of that name (CAFE1, refs/CAFE1, refs/tags/CAFE1, refs/heads/CAFE1, refs/remotes/CAFE1, refs/remotes/CAFE1/HEAD), ` +
			`and as the ID of an object.`,
		// A name that says where it is: that ref, and nothing else.
		"origin/main~2":    `It was looked for as the one ref that it spells (refs/remotes/origin/main), and nowhere else.`,
		"fork/main":        `It was looked for as the one ref that it spells (refs/remotes/fork/main), and nowhere else.`,
		"refs/heads/gone":  `It was looked for as the one ref that it spells (refs/heads/gone), and nowhere else.`,
		"tags/v1^{commit}": `It was looked for as the one ref that it spells (refs/tags/v1), and nowhere else.`,
		"origin/cafe":      `It was looked for as the one ref that it spells (refs/remotes/origin/cafe), and nowhere else.`,
		"MERGE_HEAD":       `It was looked for where git looks for a ref of that name (MERGE_HEAD, refs/MERGE_HEAD, refs/tags/MERGE_HEAD, refs/heads/MERGE_HEAD, refs/remotes/MERGE_HEAD, refs/remotes/MERGE_HEAD/HEAD).`,
		whole:              "It was looked for as it is, and under no other name.",
		whole + "~1":       "It was looked for as it is, and under no other name.",
		"HEAD~9":           "It was looked for as it is, and under no other name.",
		"@{-1}":            "It was looked for as it is, and under no other name.",
		other:              `(` + other + `, refs/` + other + `, refs/tags/` + other + `, refs/heads/` + other + `, refs/remotes/` + other + `, refs/remotes/` + other + `/HEAD), as the branch of origin (refs/remotes/origin/` + other + `), and as the ID of an object.`,
	} {
		_, err := ResolveCommit(context.Background(), repo, rev)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v\nwant %s", rev, err, want)
		}
		if brief := errtext.Public(err); strings.Contains(brief, "refs/tags/") || strings.Contains(brief, "(refs/") || strings.Contains(brief, "refs/remotes/origin/main") || !strings.Contains(brief, "It was looked for") {
			t.Errorf("%s: the report has %q", rev, brief)
		}
		want = strings.TrimSuffix(want, ".")
		if _, _, err := Load(context.Background(), repo, rev); err == nil || !strings.Contains(err.Error(), "which is not in the repository. It was looked for ") || !strings.HasSuffix(err.Error(), want) {
			t.Errorf("settings of %s: %v", rev, err)
		}
	}
	// A name that git keeps for itself is looked for as no branch.
	if _, err := ResolveCommit(context.Background(), repo, "FETCH_HEAD"); err == nil || strings.Contains(err.Error(), "branch of origin") {
		t.Error(err)
	}
}

// A name that says where it is has to be that ref, and a name that no ref has
// is a commit only as git's own name or as the digits of an ID. Behind a name
// only steps from its commit follow.
func TestNameIsTheRefThatItSpells(t *testing.T) {
	repo := t.TempDir()
	// As the checkout of a job is: HEAD on no branch, the branches under the remote.
	script(t, repo, `
git init -q -b work . && git commit -q --allow-empty -m one && git commit -q --allow-empty -m two && git commit -q --allow-empty -m three
git checkout -q --detach && git branch -D -q work
git remote add origin /nowhere && git remote add fork /nowhere
git update-ref refs/remotes/origin/main HEAD~1 && git tag v1 HEAD~2`)
	id := func(rev string) string {
		out, err := exec.Command("git", "-C", repo, "rev-parse", "--verify", rev+"^{commit}").Output()
		if err != nil {
			t.Fatalf("%s: %v", rev, err)
		}
		return strings.TrimSpace(string(out))
	}
	one, two, three := id("HEAD~2"), id("HEAD~1"), id("HEAD")
	check := func(when string, want map[string]string) {
		t.Helper()
		for rev, commit := range want {
			got, err := ResolveCommit(context.Background(), repo, rev)
			_, at, loadErr := Load(context.Background(), repo, rev)
			switch commit {
			case "none":
				if err == nil || errors.Is(err, ErrAmbiguous) || got != "" || !strings.Contains(err.Error(), "git cannot take \""+rev+"\" for one commit of this clone") ||
					!strings.Contains(err.Error(), "It was looked for ") {
					t.Errorf("%s: %s is %q, %v", when, rev, got, err)
				}
				if loadErr == nil || at != nil {
					t.Errorf("%s: settings of %s: %v, %v", when, rev, at, loadErr)
				}
			case "ambiguous":
				if !errors.Is(err, ErrAmbiguous) || got != "" || !errors.Is(loadErr, ErrAmbiguous) || at != nil {
					t.Errorf("%s: %s is %q, %v; settings: %v, %v", when, rev, got, err, at, loadErr)
				}
			case "no name":
				if err == nil || errors.Is(err, ErrAmbiguous) || got != "" || !strings.Contains(err.Error(), "is no name of a commit") {
					t.Errorf("%s: %s is %q, %v", when, rev, got, err)
				}
				if loadErr == nil || at != nil {
					t.Errorf("%s: settings of %s: %v, %v", when, rev, at, loadErr)
				}
			default:
				if err != nil || got != commit {
					t.Errorf("%s: %s is %q, %v; want %s", when, rev, got, err, commit)
				}
				if loadErr != nil || at == nil || at.id != commit {
					t.Errorf("%s: settings of %s: %v, %v", when, rev, at, loadErr)
				}
			}
		}
	}
	// Names that end as the output of git describe does, with digits that
	// begin the ID of a commit of the clone.
	digits := three[:7]
	named := []string{
		"refs/remotes/origin/x-g" + digits, "remotes/origin/x-g" + digits, "origin/x-g" + digits, "fork/x-g" + digits,
		"refs/heads/x-g" + digits, "heads/x-g" + digits, "refs/tags/x-g" + digits, "tags/v1-2-g" + digits, "refs/x-g" + digits,
		"refs/remotes/origin/main-3-g" + three, "origin/main-g" + strings.ToUpper(digits),
	}
	bareNames := []string{"x-g" + digits, "v1-2-g" + digits, "v1-g" + digits, "release-g" + three[:4], "main-g" + digits, "release/1-g" + three, "a..b-g" + digits, "-g" + digits}
	missing := map[string]string{}
	for _, name := range append(named, bareNames...) {
		missing[name] = "none"
		for _, steps := range []string{"~1", "^", "^{commit}", "@{0}"} {
			missing[name+steps] = "none"
		}
	}
	missing["-g"+digits], missing["-g"+digits+"~1"], missing["-g"+digits+"^"], missing["-g"+digits+"^{commit}"], missing["-g"+digits+"@{0}"] = "no name", "no name", "no name", "no name", "no name"
	check("where no ref has the name", missing)

	check("with something behind the name that is no step", map[string]string{
		"refs/remotes/origin/main~1-g" + digits: "no name", "origin/main^-g" + digits: "no name", "origin/main^{commit}-g" + digits: "no name",
		"origin/main@{0}-g" + digits: "no name", "main~1-g" + digits: "no name", "HEAD~1-g" + digits: "no name", "@{0}-g" + digits: "no name",
		two + "~1x": "no name", "HEAD^{commit}x": "no name", "HEAD~x": "no name",
		"origin/main:f": "no name", "HEAD:f": "no name", "main:": "no name", "HEAD:": "no name", "origin/main^{tree}:f": "no name",
		"origin/main..HEAD": "none", "origin/main...HEAD": "none", "main..": "none", "HEAD..origin/main": "none", "HEAD^..HEAD": "no name", "HEAD^!": "no name", "HEAD^@": "no name", "HEAD^-": "no name",
		"origin/main^{/one}}": "no name", "origin/main^{{}": "no name", "origin/main@{0": "no name", "origin/main^{commit": "no name",
		// The log of a ref that is named in full is read by number only.
		"origin/main@{upstream}": "no name", "refs/remotes/origin/main@{u}": "no name", "main@{push}": "no name", "origin/main@{-1}": "no name", "origin/main@{yesterday}": "no name",
		// Other names of the clone that are no ref.
		"origin/x": "none", "fork/main": "none", "refs/remotes/origin": "none", "refs/remotes/origin/": "none", "refs/remotes/origin/main/": "none", "refs/remotes/origin/mai": "none",
		"refs/remotes/origin/*": "none", "refs/remotes/origin/ma?n": "none", "refs/remotes/origin/[m]ain": "none", "refs/heads/@": "none", "refs/remotes/origin/main@": "none", "main@": "none", "@@": "none",
	})

	check("as before", map[string]string{
		"HEAD": three, "@": three, "HEAD~1": two, "HEAD^": two, "HEAD~2": one, "HEAD^^": one, "HEAD^{commit}": three, "HEAD^0": three, "HEAD~": two, "@~1": two, "HEAD@{0}": three,
		three: three, three[:10]: three, digits: three, digits + "~1": two, three + "^": two, strings.ToUpper(three): three, strings.ToUpper(digits): three,
		"main": two, "main~1": one, "main^": one, "main^{commit}": two, "main~1^0": one,
		"origin/main": two, "origin/main~1": one, "origin/main^": one, "remotes/origin/main^{commit}": two, "refs/remotes/origin/main~1": one, "origin/main^{/one}": one,
		"v1": one, "tags/v1": one, "refs/tags/v1": one, "refs/tags/v1^{}": one, "tags/v1^{commit}": one,
	})

	// With the ref, the name is the commit of the ref, also with a tag of the
	// short name on the same commit.
	script(t, repo, `
for name in x v1-2 main-3 main; do git update-ref refs/remotes/origin/$name-g`+digits+` HEAD~2; done
git update-ref refs/remotes/origin/main-3-g`+three+` HEAD~2 && git update-ref refs/remotes/fork/x-g`+digits+` HEAD~1
git branch x-g`+digits+` HEAD~1 && git tag x-g`+digits+` HEAD~1 && git tag -a -m x v1-2-g`+digits+` HEAD~2
git tag origin/x-g`+digits+` HEAD~2`)
	check("where the clone has the ref", map[string]string{
		"refs/remotes/origin/x-g" + digits: one, "remotes/origin/x-g" + digits: one, "origin/x-g" + digits: one, "origin/x-g" + digits + "~0": one, "fork/x-g" + digits: two,
		"fork/x-g" + digits + "~1": one, "refs/remotes/origin/main-3-g" + three: one, "origin/main-3-g" + three + "^{commit}": one,
		"refs/heads/x-g" + digits: two, "heads/x-g" + digits: two, "refs/tags/x-g" + digits: two, "tags/v1-2-g" + digits: one, "tags/v1-2-g" + digits + "^{}": one,
		"x-g" + digits: two, "x-g" + digits + "~1": one, "v1-2-g" + digits: one,
		"origin/v1-2-g" + digits: one, "origin/main-g" + digits: one, "origin/main-3-g" + digits: one,
		// A bare name that only origin has, and that git can read without a
		// ref, is not taken for the branch, as before.
		"main-3-g" + digits: "ambiguous",
		// The ref is there under another remote only, or under none.
		"origin/v1-g" + digits: "none", "fork/main-g" + digits: "none", "refs/remotes/x-g" + digits: "none", "v1-g" + digits: "none",
	})

	// Whether git can read such a name without a ref depends on its version:
	// where it can, the name is not clear, and where it cannot, the name is
	// the branch. It is never the object of the digits.
	for _, rev := range []string{"main-g" + digits, "main-g" + digits + "^{commit}"} {
		got, err := ResolveCommit(context.Background(), repo, rev)
		if !(errors.Is(err, ErrAmbiguous) && got == "") && !(err == nil && got == one) {
			t.Errorf("%s is %q, %v", rev, got, err)
		}
	}

	// The log of a ref by number is the ref that was named.
	script(t, repo, "git -c core.logAllRefUpdates=always update-ref -m moved refs/remotes/origin/logged HEAD~2 && git -c core.logAllRefUpdates=always update-ref -m moved refs/remotes/origin/logged HEAD")
	check("with a log", map[string]string{"origin/logged": three, "origin/logged@{0}": three, "origin/logged@{1}": one, "refs/remotes/origin/logged@{1}~0": one, "logged@{1}": one})
}

// Git takes a ref before the first digits of an ID and says nothing, from four
// digits on and in capitals as well. A ref of such a name beside an object that
// begins so is not clear, as with seven digits.
func TestRefOfTheDigitsOfAnID(t *testing.T) {
	repo := t.TempDir()
	script(t, repo, `git init -q -b main . && git commit -q --allow-empty -m one && git commit -q --allow-empty -m two`)
	id := func(rev string) string {
		out, err := exec.Command("git", "-C", repo, "rev-parse", "--verify", rev).Output()
		if err != nil {
			t.Fatalf("%s: %v", rev, err)
		}
		return strings.TrimSpace(string(out))
	}
	one, two := id("HEAD~1"), id("HEAD")
	free := "cafe" // digits that no object begins with
	for _, word := range []string{"beef", "f00d", "dead"} {
		if out, err := exec.Command("git", "-C", repo, "rev-parse", "--disambiguate="+free).Output(); err == nil && len(out) == 0 {
			break
		}
		free = word
	}
	if one[:4] == two[:4] {
		t.Skip("both commits begin alike")
	}
	script(t, repo, "git tag "+two[:4]+" HEAD~1 && git tag "+strings.ToUpper(two[:7])+" HEAD~1 && git tag "+two[:5]+" HEAD~1 && git tag "+two[:12]+" HEAD~1"+
		" && git tag "+one[:4]+" HEAD~1 && git tag "+strings.ToUpper(one[:6])+" HEAD~1 && git tag "+free+" HEAD~1 && git tag "+strings.ToUpper(free)+" HEAD")
	for rev, want := range map[string]string{
		// A tag on another commit than the one that begins so.
		two[:4]: "", strings.ToUpper(two[:7]): "", two[:5]: "", two[:12]: "", two[:4] + "~0": "", strings.ToUpper(two[:7]) + "^{commit}": "",
		// A tag on the commit that begins so: both say the same.
		one[:4]: one, strings.ToUpper(one[:6]): one,
		// No object begins so: it is the tag.
		free: one, strings.ToUpper(free): two,
		// Digits that no ref has are the object, as before.
		two[:8]: two, strings.ToUpper(two[:8]): two, two: two,
	} {
		got, err := ResolveCommit(context.Background(), repo, rev)
		if want == "" && (!errors.Is(err, ErrAmbiguous) || got != "") || want != "" && (err != nil || got != want) {
			t.Errorf("%s is %q, %v; want %q", rev, got, err, want)
		}
	}
}

// A name of the form of a whole ID is that object or nothing, in a repository
// of either length of IDs, and with steps behind it.
func TestWholeIDOfTheOtherLength(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			repo := t.TempDir()
			if out, err := exec.Command("git", "init", "-q", "-b", "main", "--object-format="+format, repo).CombinedOutput(); err != nil {
				t.Skipf("this git makes no repository of %s: %s", format, out)
			}
			script(t, repo, `git commit -q --allow-empty -m one && git commit -q --allow-empty -m two && git remote add origin /nowhere`)
			out, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD", "HEAD~1").Output()
			ids := strings.Fields(string(out))
			if err != nil || len(ids) != 2 {
				t.Fatal(err, ids)
			}
			two, one := ids[0], ids[1]
			if !ofThisRepository(context.Background(), repo, two) || !ofThisRepository(context.Background(), repo, strings.ToUpper(two)) {
				t.Fatalf("%s is not taken for an ID of this repository", two)
			}
			// The other length: a tag of such a name, a branch of origin of
			// one, and the first digits of an ID.
			length := 104 - len(two)
			tag, branch, both := strings.Repeat("a", length), strings.Repeat("b", length), strings.Repeat("c", length)
			script(t, repo, "git tag "+tag+" HEAD~1 && git update-ref refs/remotes/origin/"+branch+" HEAD~1 && git tag "+both+" HEAD && git branch "+both+" HEAD~1")
			refused := []string{tag, tag + "~0", tag + "^{commit}", "origin/" + tag, branch, branch + "~0", both, both + "^"}
			if length < len(two) {
				refused = append(refused, two[:length], two[:length]+"~1")
			}
			for _, rev := range refused {
				if ofThisRepository(context.Background(), repo, nameOf(rev)) {
					t.Errorf("%s is taken for an ID of this repository", rev)
				}
				got, err := ResolveCommit(context.Background(), repo, rev)
				if rev == "origin/"+tag {
					if err == nil || errors.Is(err, ErrAmbiguous) || got != "" {
						t.Errorf("%s is %q, %v", rev, got, err)
					}
					continue
				}
				if !errors.Is(err, ErrNotThatCommit) || got != "" {
					t.Errorf("%s is %q, %v", rev, got, err)
				}
				if _, exact, err := ExactCommit(context.Background(), repo, rev); exact || err != nil {
					t.Errorf("%s as the commit itself: %v, %v", rev, exact, err)
				}
			}
			for rev, want := range map[string]string{two: two, two + "~1": one, two + "~0": two, "refs/tags/" + tag + "~0": one, "tags/" + tag: one, "origin/" + branch: one} {
				if got, err := ResolveCommit(context.Background(), repo, rev); err != nil || got != want {
					t.Errorf("%s is %q, %v; want %s", rev, got, err, want)
				}
			}
		})
	}
}
