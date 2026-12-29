package config

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// repositoryFiles puts the files of a repository into a directory, with a
// commit of its own as main. Git must not tidy up behind the commit while the
// files are copied.
func repositoryFiles(t *testing.T, dir, worktree string) {
	t.Helper()
	script(t, dir, `
tmp=$(mktemp -d) && git init -q -b main "$tmp" && (cd "$tmp" && echo other > other && git add -A && git -c maintenance.auto=false commit -qm other)
cp -R "$tmp/.git/." . && rm -rf "$tmp"`)
	if worktree != "" {
		script(t, dir, `git config --file config core.bare false && git config --file config core.worktree "`+worktree+`"`)
	}
}

// A directory of the checkout that has the files of a repository is not the
// repository of the checkout, with the option of git that says so and without
// it, as in an older git.
func TestDirectoryWithTheFilesOfARepository(t *testing.T) {
	const want = "for a repository of its own"
	for _, option := range []string{"with the option", "without the option"} {
		t.Run(option, func(t *testing.T) {
			if option == "without the option" {
				before := namedOnly
				namedOnly = nil
				t.Cleanup(func() { namedOnly = before })
			}
			for _, at := range []string{"env/prod", "env"} {
				for _, worktree := range []string{"", ".", "the top"} {
					t.Run(at+", work tree "+worktree, func(t *testing.T) {
						repo, err := filepath.EvalSymlinks(t.TempDir())
						if err != nil {
							t.Fatal(err)
						}
						script(t, repo, `git init -q -b main && mkdir -p env/prod/deep && echo x > env/prod/deep/a.tf && git add -A && git commit -qm base`)
						if worktree == "the top" {
							worktree = repo
						}
						repositoryFiles(t, filepath.Join(repo, at), worktree)
						for _, dir := range []string{"env/prod", "env/prod/deep"} {
							full := filepath.Join(repo, dir)
							if got, err := Locate(context.Background(), full); err == nil || !strings.Contains(err.Error(), want) {
								t.Errorf("%s: %+v, %v", dir, got, err)
							}
							if _, _, err := Load(context.Background(), full, "main"); err == nil || !strings.Contains(err.Error(), want) {
								t.Errorf("settings of %s: %v", dir, err)
							}
						}
						// The top itself is not concerned.
						if got, err := Locate(context.Background(), repo); err != nil || got.Repo != repo {
							t.Errorf("the top: %+v, %v", got, err)
						}
					})
				}
			}
		})
	}
}

// A submodule is one whatever files are beside it or above it, and wherever in
// it the root module is. A clone inside of another repository is none.
func TestSubmoduleBelowOtherFiles(t *testing.T) {
	const want = "in a submodule of another repository"
	for name, files := range map[string]string{
		"nothing":                     "true",
		"the files of a repository":   `mkdir -p env/objects env/refs && touch env/objects/x env/refs/x && echo 'ref: refs/heads/x' > env/HEAD && printf '[core]\n repositoryformatversion = 0\n' > env/config`,
		"files that git cannot read":  `mkdir -p env/objects env/refs && touch env/objects/x env/refs/x && echo 'ref: refs/heads/x' > env/HEAD && echo '[' > env/config`,
		"a name with a line break in": `echo x > "$(printf 'env/a\nb')"`,
	} {
		t.Run(name, func(t *testing.T) {
			outer, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			script(t, outer, `git init -q -b main sub && (cd sub && mkdir deep && echo x > deep/x && git add -A && git commit -qm sub)
git init -q -b main repo && cd repo && echo x > x && git add -A && git commit -qm base
git -c protocol.file.allow=always submodule --quiet add "$PWD/../sub" env/prod
`+files+`
git add -A && git commit -qm change && git clone -q ../sub env/clone`)
			for _, dir := range []string{"env/prod", "env/prod/deep"} {
				if at, err := Locate(context.Background(), filepath.Join(outer, "repo", dir)); err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("%s: %+v, %v", dir, at, err)
				}
			}
			clone := filepath.Join(outer, "repo", "env", "clone")
			if at, err := Locate(context.Background(), clone); err != nil || at.Repo != clone {
				t.Errorf("a clone inside of the repository: %+v, %v", at, err)
			}
		})
	}
}

// Git leaves the work tree of a submodule where it is when another commit is
// checked out. git clean removes it with -ff, unless files are tracked there.
func TestSubmoduleOfAnEarlierCheckout(t *testing.T) {
	const start = `
git init -q -b main sub && (cd sub && echo sub > main.tf && git add -A && git commit -qm sub)
git init -q -b main repo && cd repo && mkdir -p env/prod && echo x > x && echo base > env/prod/main.tf && git add -A && git commit -qm base
git branch gone && git checkout -q -b pr && git rm -q -r env/prod && git commit -qm none && git branch -f gone
`
	const end = `
git add -A && git commit -qm change
git checkout -q -f $BRANCH 2>/dev/null; git clean $CLEAN; git reset -q --hard; test -e env/prod/.git`
	const added = `git -c protocol.file.allow=always submodule --quiet add "$PWD/../sub" env/prod`
	// One that has its repository inside, as old versions of git made them.
	const inside = `git clone -q ../sub env/prod && git add env/prod 2>/dev/null`
	for name, tt := range map[string]struct{ add, branch, clean string }{
		"files are there now":                        {added, "main", "-ffdxq"},
		"nothing is there now":                       {added, "gone", "-fdxq"},
		"files are there now, with a .git directory": {inside, "main", "-ffdxq"},
	} {
		t.Run(name, func(t *testing.T) {
			outer, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			script(t, outer, "CLEAN="+tt.clean+" BRANCH="+tt.branch+start+tt.add+end)
			dir := filepath.Join(outer, "repo", "env", "prod")
			if at, err := Locate(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "of an earlier checkout was left there") {
				t.Errorf("%+v, %v", at, err)
			}
			if _, _, err := Load(context.Background(), dir, "HEAD"); err == nil || errors.Is(err, ErrNoRepository) {
				t.Errorf("settings: %v", err)
			}
		})
	}
}

// Two of them, one above the other: the nearest repository above is then not
// the one that has the files.
func TestSubmodulesOfEarlierCheckouts(t *testing.T) {
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	script(t, outer, `
for r in above below; do git init -q -b main $r && (cd $r && echo $r > $r.tf && git add -A && git commit -qm $r); done
add() { git -c protocol.file.allow=always submodule --quiet add --name "$1" "$PWD/../$1" "$2" && git commit -qm "$1"; }
git init -q -b main repo && cd repo && mkdir -p env/prod && echo base > env/prod/main.tf && git add -A && git commit -qm base
git checkout -q -b one && git rm -q -r env && add above env
git checkout -q -f main 2>/dev/null; git checkout -q -b two && git rm -q -r env/prod && add below env/prod
git checkout -q -f main 2>/dev/null; git clean -ffdxq; git reset -q --hard; test -e env/.git && test -e env/prod/.git`)
	if at, err := Locate(context.Background(), filepath.Join(outer, "repo", "env", "prod")); err == nil || !strings.Contains(err.Error(), "of an earlier checkout was left there") {
		t.Errorf("%+v, %v", at, err)
	}
}

// The index has a submodule at a place that is reached through a link now.
func TestSubmoduleBehindALink(t *testing.T) {
	outer := t.TempDir()
	script(t, outer, `git init -q -b main repo && cd repo && git commit -q --allow-empty -m one
git clone -q . y/z/sub && git update-index --add --cacheinfo "160000,$(git rev-parse HEAD),x/sub" && git commit -qm two && ln -s y/z x`)
	if at, err := Locate(context.Background(), filepath.Join(outer, "repo/y/z/sub")); err == nil || !strings.Contains(err.Error(), "in a submodule of another repository") {
		t.Errorf("%+v, %v", at, err)
	}
}

// A repository around the one of the root module that cannot be read is an
// error, and not the answer that there is no repository.
func TestRepositoryAroundIsDamaged(t *testing.T) {
	outer := t.TempDir()
	script(t, outer, "mkdir .git && git init -q -b main repo && git -C repo commit -q --allow-empty -m one")
	if at, err := Locate(context.Background(), filepath.Join(outer, "repo")); err == nil || errors.Is(err, ErrNoRepository) || !strings.Contains(err.Error(), "cannot be read") {
		t.Errorf("%+v, %v", at, err)
	}
}

// The option alone, on a git that knows it: no command works with such a
// directory.
func TestGitCommandTakesNoFilesForARepository(t *testing.T) {
	out, err := exec.Command("git", "version").Output()
	if m := regexp.MustCompile(`version 2\.(\d+)`).FindSubmatch(out); err != nil || m != nil && len(m[1]) == 2 && string(m[1]) < "38" {
		t.Skipf("%s does not know safe.bareRepository", out)
	}
	dir := t.TempDir()
	repositoryFiles(t, dir, ".")
	if out, err := GitCommand(context.Background(), dir, "rev-parse", "main").CombinedOutput(); err == nil {
		t.Errorf("git read a commit there: %s", out)
	}
	if out, err := exec.Command("git", "-C", dir, "rev-parse", "main").CombinedOutput(); err != nil {
		t.Errorf("the test needs a directory that git takes for a repository: %v %s", err, out)
	}
}

// What people have goes on working.
func TestOwnRepository(t *testing.T) {
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	script(t, outer, `
git init -q -b main repo && cd repo && mkdir -p env/prod head/refs && echo x > env/prod/a.tf && echo x > env/HEAD && echo x > head/refs/x
git add -A && git commit -qm base
git clone -q . ../clone && git worktree add -q ../linked && git clone -q --separate-git-dir ../elsewhere . ../separate
git init -q -b main ../sub && (cd ../sub && echo x > x && git add -A && git commit -qm sub)
git -c protocol.file.allow=always submodule --quiet add "$PWD/../sub" sub && git commit -qm submodule
git clone -q --bare . ../bare.git && git -C ../bare.git worktree add -q ../ofbare main
git clone -q . ../moved && mkdir ../moved/w && git -C ../moved config core.worktree "$PWD/../moved/w"`)
	locate := func(name, dir, want string) {
		t.Helper()
		at, err := Locate(context.Background(), filepath.Join(outer, dir))
		if want == "" {
			if err != nil || filepath.ToSlash(at.Dir) != "env/prod" {
				t.Errorf("%s: %+v, %v", name, at, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %+v, %v; want %q", name, at, err, want)
		}
	}
	for _, name := range []string{"repo", "clone", "linked", "separate", "ofbare"} {
		locate(name, name+"/env/prod", "")
	}
	if at, err := Locate(context.Background(), filepath.Join(outer, "repo/head/refs")); err != nil {
		t.Errorf("a directory named refs: %+v, %v", at, err)
	}
	if _, err := Locate(context.Background(), filepath.Join(outer, "bare.git")); !errors.Is(err, ErrNoRepository) {
		t.Errorf("a bare repository has no root module: %v", err)
	}
	locate("a work tree elsewhere", "moved/env/prod", "for a repository of its own")

	// A repository that the user names counts wherever git runs.
	t.Setenv("GIT_DIR", filepath.Join(outer, "repo", ".git"))
	t.Setenv("GIT_WORK_TREE", filepath.Join(outer, "repo"))
	locate("GIT_DIR", "repo/env/prod", "")
	for _, tree := range []string{"", ".", "repo"} {
		t.Setenv("GIT_WORK_TREE", tree)
		locate("GIT_DIR alone", "repo/env/prod", "GIT_WORK_TREE is not set to an absolute path")
	}
	t.Setenv("GIT_WORK_TREE", filepath.Join(outer, "repo"))
	t.Setenv("GIT_DIR", ".git")
	locate("a relative GIT_DIR", "repo/env/prod", "GIT_DIR is set to a relative path")
	t.Setenv("GIT_DIR", "")
	os.Unsetenv("GIT_DIR")
	t.Setenv("GIT_WORK_TREE", filepath.Join(outer, "clone"))
	locate("another GIT_WORK_TREE", "repo/env/prod", "for a repository of its own")
}

// Every git command of tfbraid is made by GitCommand, so that none lacks the
// option.
func TestGitRunsInOnePlace(t *testing.T) {
	runs := regexp.MustCompile(`exec\.Command(Context)?\((ctx, )?"git"`)
	found := 0
	for _, root := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path)
			for range runs.FindAll(src, -1) {
				if found++; filepath.Base(path) != "repository.go" {
					t.Errorf("%s runs git by itself", path)
				}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if found != 1 {
		t.Errorf("found %d places that run git, want 1", found)
	}
}
