package tx

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/footprint"
)

func gitRepo(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	gitScript(t, dir, "git init -q -b main\n"+script)
	return dir
}

// gitScript runs a shell script in dir and returns what it prints. In it, g
// is git with leave to clone a submodule from a directory.
func gitScript(t *testing.T, dir, script string) string {
	t.Helper()
	cmd := exec.Command("sh", "-ec", "g() { git -c protocol.file.allow=always \"$@\"; }\n"+script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestGit(t *testing.T) {
	repo := gitRepo(t, `
mkdir -p env/prod scripts
echo one > env/prod/main.tf; echo x > shared.txt; printf '#!/bin/sh\n' > scripts/run.sh; chmod +x scripts/run.sh
echo y > env/prod/policy.json; printf 'env/prod/policy.json export-ignore\nscripts export-ignore\n' > .gitattributes
: > empty.txt
ln -s ../../shared.txt env/prod/link
git add -A; git commit -q -m base
git checkout -q -b ours; echo two > env/prod/main.tf; echo new > 'odd name.txt'; git rm -q shared.txt; git add -A; git commit -q -m ours
git checkout -q -b theirs main; echo three > env/prod/main.tf; git commit -q -a -m theirs
git checkout -q -b other main; echo y > other.txt; git add -A; git commit -q -m other
git checkout -q main`)

	if _, err := mergedTree(ctx, repo, "main", "nope"); err == nil || errors.Is(err, errMergeConflict) {
		t.Errorf("unknown commit: %v", err)
	}
	if _, err := mergedTree(ctx, repo, "ours", "theirs"); !errors.Is(err, errMergeConflict) {
		t.Errorf("err = %v, want a merge conflict", err)
	}
	tree, err := mergedTree(ctx, repo, "other", "ours")
	if err != nil {
		t.Fatal(err)
	}
	files, err := changedFiles(ctx, repo, "other", tree)
	if want := []string{"env/prod/main.tf", "odd name.txt", "shared.txt"}; err != nil || !slices.Equal(files, want) {
		t.Errorf("changed files = %q, %v", files, err)
	}
	if files, err := changedFiles(ctx, repo, "main", "main"); err != nil || files != nil {
		t.Errorf("no change: %q, %v", files, err)
	}

	dest := filepath.Join(t.TempDir(), "checkout")
	if err := extract(ctx, repo, tree, dest); err != nil {
		t.Fatal(err)
	}
	// A checkout has the files marked export-ignore, so the private workspace
	// has them, too: policy.json and scripts.
	for name, want := range map[string]string{
		"env/prod/main.tf": "two\n", "other.txt": "y\n", "odd name.txt": "new\n", "env/prod/policy.json": "y\n", "empty.txt": "",
	} {
		if got, err := os.ReadFile(filepath.Join(dest, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}
	if info, err := os.Stat(filepath.Join(dest, "scripts/run.sh")); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("script: %v, %v", info, err)
	}
	if target, err := os.Readlink(filepath.Join(dest, "env/prod/link")); err != nil || target != "../../shared.txt" {
		t.Errorf("link: %q, %v", target, err)
	}
	if out, _ := git(ctx, repo, "status", "--porcelain"); out != "" {
		t.Errorf("the work tree changed: %s", out)
	}
	if err := extract(ctx, repo, "nope", t.TempDir()); err == nil {
		t.Error("extracting an unknown commit succeeded")
	}
}

// A tree must not be able to write outside its directory. Git does not make
// such trees from a work tree, but they can be written by other means.
func TestExtractStaysInside(t *testing.T) {
	repo := gitRepo(t, "echo x > f; git add f; git commit -q -m base")
	inner := "$(printf '100644 blob %s\\tescaped\\n' $(echo x | git hash-object -w --stdin) | git mktree)"
	for name, script := range map[string]string{
		"parent directory": `printf '040000 tree %s\t..\n' ` + inner + ` | git mktree`,
		"through a link": `link=$(printf .. | git hash-object -w --stdin)
printf '120000 blob %s\tlink\n040000 tree %s\tlink\n' $link ` + inner + ` | git mktree`,
	} {
		t.Run(name, func(t *testing.T) {
			tree := gitScript(t, repo, script)
			if files, err := git(ctx, repo, "ls-tree", "-r", "--name-only", tree); err != nil || !strings.HasSuffix(files, "/escaped") {
				t.Fatalf("the tree of the test: %q, %v", files, err)
			}
			parent := t.TempDir()
			if err := extract(ctx, repo, tree, filepath.Join(parent, "dest")); err == nil {
				t.Error("no error")
			}
			if _, err := os.Stat(filepath.Join(parent, "escaped")); err == nil {
				t.Error("a file was written outside the directory")
			}
		})
	}
}

// A submodule is extracted at the commit that the tree records, and so are the
// submodules in it. Their repositories are the ones of the work tree.
func TestExtractSubmodules(t *testing.T) {
	deep := gitRepo(t, "echo d1 > deep.txt; git add -A; git commit -q -m d1; echo d2 > deep.txt; git commit -q -a -m d2")
	sub := gitRepo(t, `
g submodule -q add `+deep+` deep
git -C deep checkout -q HEAD~1; echo s1 > main.tf; git add -A; git commit -q -m s1
git -C deep checkout -q main; echo s2 > main.tf; git add -A; git commit -q -m s2`)
	repo := gitRepo(t, `
echo top > top.txt
g submodule -q add `+sub+` modules/sub
git -C modules/sub checkout -q HEAD~1; g -C modules/sub submodule -q update --init
git add -A; git commit -q -m base
git checkout -q -b bump
git -C modules/sub checkout -q main; g -C modules/sub submodule -q update
git add -A; git commit -q -m bump
git checkout -q main`)

	for commit, want := range map[string][2]string{"main": {"s1\n", "d1\n"}, "bump": {"s2\n", "d2\n"}} {
		dest := filepath.Join(t.TempDir(), "checkout")
		if err := extract(ctx, repo, commit, dest); err != nil {
			t.Fatal(err)
		}
		for i, name := range []string{"modules/sub/main.tf", "modules/sub/deep/deep.txt"} {
			if got, err := os.ReadFile(filepath.Join(dest, name)); err != nil || string(got) != want[i] {
				t.Errorf("%s: %s = %q, %v, want %q", commit, name, got, err, want[i])
			}
		}
		if got, err := os.ReadFile(filepath.Join(dest, "top.txt")); err != nil || string(got) != "top\n" {
			t.Errorf("%s: top.txt = %q, %v", commit, got, err)
		}
	}

	// The new commit of a submodule is a change of its path. As a file key,
	// that covers every file below it (DESIGN.md 13.1).
	files, err := changedFiles(ctx, repo, "main", "bump")
	if err != nil || !slices.Equal(files, []string{"modules/sub"}) {
		t.Fatalf("changed files = %q, %v", files, err)
	}
	bump, err := footprint.New([]footprint.Claim{{Key: footprint.File(files[0]), Mode: footprint.Write}})
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]bool{"modules/sub/deep/deep.txt": true, "modules/sub/main.tf": true, "modules/other/main.tf": false} {
		reader, err := footprint.New([]footprint.Claim{{Key: footprint.File(file), Mode: footprint.Read}})
		if err != nil {
			t.Fatal(err)
		}
		if got := len(footprint.Conflicts(bump, reader)) > 0; got != want {
			t.Errorf("a reader of %s: conflict = %v, want %v", file, got, want)
		}
	}

	// A clone without its submodules cannot give their files.
	clone := filepath.Join(t.TempDir(), "clone")
	gitScript(t, t.TempDir(), "git clone -q "+repo+" "+clone)
	fails := func(what, commit string, want ...string) {
		t.Helper()
		parent := t.TempDir()
		err := extract(ctx, clone, commit, filepath.Join(parent, "dest"))
		if err == nil {
			t.Fatalf("%s: no error", what)
		}
		for _, text := range append(want, "git submodule update --init --recursive") {
			if !strings.Contains(err.Error(), text) {
				t.Errorf("%s: the error %q does not say %q", what, err, text)
			}
		}
	}
	fails("no submodule", "main", `submodule "modules/sub" is not checked out`)
	gitScript(t, clone, "g submodule -q update --init")
	fails("no nested submodule", "main", `submodule "modules/sub/deep" is not checked out`)
	gitScript(t, clone, "g submodule -q update --init --recursive")
	if err := extract(ctx, clone, "main", filepath.Join(t.TempDir(), "checkout")); err != nil {
		t.Errorf("after the update: %v", err)
	}
	unknown := strings.Repeat("1", 40)
	gitScript(t, clone, "git update-index --cacheinfo 160000,"+unknown+",modules/sub; git commit -q -m unknown")
	fails("unknown commit", "HEAD", `submodule "modules/sub" lacks commit `+unknown)
}

// A root module uses a module from a submodule, and a pull request moves the
// submodule to another commit: base and head are planned with different
// commits of it.
func TestPlanWithSubmodule(t *testing.T) {
	engineBinary(t)
	module := gitRepo(t, `
echo 'resource "terraform_data" "r" { input = "s1" }' > main.tf; git add -A; git commit -q -m s1
echo 'resource "terraform_data" "r" { input = "s2" }' > main.tf; git commit -q -a -m s2`)
	f := newFixture(t, ".", "", withNamedTypes(map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d0" }`}))
	gitScript(t, f.repo, `
g submodule -q add `+module+` modules/sub; git -C modules/sub checkout -q HEAD~1
echo 'module "m" { source = "./modules/sub" }' > main.tf; git add -A; git commit -q -m module
git checkout -q -b bump; git -C modules/sub checkout -q main; git add -A; git commit -q -m bump
git checkout -q main; g submodule -q update`)
	f.run(f.root, f.bin, "init")
	f.run(f.root, f.bin, "apply", "-auto-approve")
	f.branch("d", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" }`})

	bump := f.plan("bump", nil)
	if got := writes(bump); got != "module.m.terraform_data.r update diff" {
		t.Errorf("writes %q", got)
	}
	if !has(bump, "w", "cfg:file:modules/sub") {
		t.Errorf("footprint: %+v", bump.Footprint)
	}
	// The base branch has the submodule, too, at its own commit.
	d := f.plan("d", nil)
	if got := writes(d); got != "d update diff" {
		t.Errorf("writes %q", got)
	}
	if got := conflicts(t, bump, d); got != "" {
		t.Errorf("conflicts %q", got)
	}
}

// A read of the state during the push of another process can come back empty.
func TestPullStateReadsAgain(t *testing.T) {
	script := filepath.Join(t.TempDir(), "terraform")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
case "$1" in
version) echo "Terraform v1.17.0" ;;
state)
  n=$(cat count 2>/dev/null || echo 0)
  echo $((n + 1)) >count
  if [ "$n" -ge "$EMPTY_READS" ]; then echo '{"version": 4, "serial": 7}'; fi
  ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		empty, want string
		reads       string
	}{{"0", `{"version": 4, "serial": 7}`, "1"}, {"2", `{"version": 4, "serial": 7}`, "3"}, {"99", "", "4"}} {
		dir := t.TempDir()
		t.Setenv("EMPTY_READS", tt.empty)
		d, err := engine.Open(ctx, script, dir)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pullState(ctx, d)
		if err != nil || strings.TrimSpace(string(got)) != tt.want {
			t.Errorf("%s empty reads: got %q, %v", tt.empty, got, err)
		}
		if reads, _ := os.ReadFile(filepath.Join(dir, "count")); strings.TrimSpace(string(reads)) != tt.reads {
			t.Errorf("%s empty reads: the state was read %s times, want %s", tt.empty, reads, tt.reads)
		}
	}
}

// How a change is merged into its base is not for the change to say. Git
// reads the attributes of a merge from the work tree, which in the job of an
// apply is the checkout of the change: with merge=union there, lines that
// both sides changed would be put together without a word, where the merge
// has a conflict. The attributes of the base commit are the ones that count.
func TestMergeTakesItsAttributesFromTheBase(t *testing.T) {
	repo := gitRepo(t, `
printf 'a\nb\nc\n' > main.tf; git add -A; git commit -q -m base
git checkout -q -b pr
printf 'a\nof the change\nc\n' > main.tf; echo '*.tf merge=union' > .gitattributes; git add -A; git commit -q -m change
git checkout -q main
printf 'a\nof the base\nc\n' > main.tf; git commit -q -a -m base
git checkout -q --detach pr
`)
	if version := gitScript(t, repo, "git version"); !attrSourceKnown(version) {
		t.Skipf("%s does not know GIT_ATTR_SOURCE", version)
	}
	if _, err := mergedTree(ctx, repo, "main", "pr"); !errors.Is(err, errMergeConflict) {
		t.Errorf("the merge of a change that sets merge=union for itself: %v, want a conflict", err)
	}
	if _, conflicts, err := mergeOnto(ctx, repo, "main", "main~1", "pr"); err != nil || len(conflicts) != 1 {
		t.Errorf("the same change put onto the base: conflicts %v, %v", conflicts, err)
	}
	// The base can say so, for itself and for what is merged into it.
	gitScript(t, repo, "git checkout -q main; echo '*.tf merge=union' > .gitattributes; git add -A; git commit -q -m union; git checkout -q --detach pr")
	if tree, err := mergedTree(ctx, repo, "main", "pr"); err != nil || tree == "" {
		t.Errorf("the merge by the attributes of the base: %q, %v", tree, err)
	}
}

// attrSourceKnown reports whether a git of this version reads its attributes
// from GIT_ATTR_SOURCE: 2.41 and newer.
func attrSourceKnown(version string) bool {
	var major, minor int
	if _, err := fmt.Sscanf(version, "git version %d.%d", &major, &minor); err != nil {
		return false
	}
	return major > 2 || major == 2 && minor >= 41
}
