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
	for rev, want := range map[string]string{
		"main": `It was looked for where git looks for a ref of that name (main, refs/main, refs/tags/main, refs/heads/main, refs/remotes/main, refs/remotes/main/HEAD), ` +
			`as the branch of origin (refs/remotes/origin/main), and as the ID of an object.`,
		"origin/main~2": `It was looked for where git looks for a ref of that name (origin/main, refs/origin/main, refs/tags/origin/main, refs/heads/origin/main, ` +
			`refs/remotes/origin/main, refs/remotes/origin/main/HEAD), and as the ID of an object.`,
		"refs/heads/gone":       `(refs/heads/gone, refs/refs/heads/gone, refs/tags/refs/heads/gone, refs/heads/refs/heads/gone, refs/remotes/refs/heads/gone, refs/remotes/refs/heads/gone/HEAD), and as the ID of an object.`,
		strings.Repeat("1", 40): "It was looked for as it is, and under no other name.",
	} {
		_, err := ResolveCommit(context.Background(), repo, rev)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v\nwant %s", rev, err, want)
		}
		if brief := errtext.Public(err); strings.Contains(brief, "refs/tags/") || strings.Contains(brief, "(refs/remotes/origin/main)") || !strings.Contains(brief, "It was looked for") {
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
