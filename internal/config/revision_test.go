package config

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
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
