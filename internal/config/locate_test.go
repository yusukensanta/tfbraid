package config

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func script(t *testing.T, dir, text string) {
	t.Helper()
	cmd := exec.Command("sh", "-ec", text)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

// The script of the action goes on where there is no repository, and leaves it
// to the command to say so, but not where one is damaged.
func TestCheckDirectory(t *testing.T) {
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	script(t, outer, `
git init -q -b main repo && mkdir -p repo/env/prod plain && ln -s prod repo/env/link
mkdir -p damaged/.git damaged/env/prod file/env/prod && echo "gitdir: $PWD/gone" > file/.git
mkdir -p repo/env/own && git init -q --bare repo/env/own`)
	for dir, want := range map[string]string{
		"repo/env/prod": "", "plain": "",
		"nowhere":          "no such file",
		"repo/env/link":    "goes through a symbolic link",
		"repo/env/own":     "for a repository of its own",
		"damaged/env/prod": "git finds no repository by it",
		// Newer versions of git say by themselves that the file leads nowhere.
		"file/env/prod": filepath.Join(outer, "file"),
	} {
		if err := CheckDirectory(context.Background(), filepath.Join(outer, dir)); (want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", dir, err, want)
		}
	}
	t.Run("GIT_DIR", func(t *testing.T) {
		t.Setenv("GIT_DIR", filepath.Join(outer, "gone"))
		t.Setenv("GIT_WORK_TREE", filepath.Join(outer, "damaged"))
		if err := CheckDirectory(context.Background(), filepath.Join(outer, "damaged/env/prod")); err != nil {
			t.Errorf("the repository is what the user named: %v", err)
		}
	})
	// status and export need git for nothing else. What needs no git to be
	// seen is refused all the same.
	t.Run("without git", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if err := CheckDirectory(context.Background(), filepath.Join(outer, "repo/env/prod")); err != nil {
			t.Error(err)
		}
		if err := CheckDirectory(context.Background(), filepath.Join(outer, "repo/env/own")); err == nil {
			t.Error("a directory with the files of a repository was taken")
		}
	})
}

func TestLocate(t *testing.T) {
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	script(t, outer, `
git init -q -b main other && (cd other && mkdir -p env/deep && echo x > env/deep/a.tf && git add -A && git commit -qm other)
git init -q -b main repo && cd repo
mkdir -p env/prod env/stage && echo x > env/prod/a.tf && echo x > env/stage/a.tf
ln -s prod env/link && ln -s env top && ln -s ../../other/env env/out && ln -s ../../plain env/plain
git add -A && git commit -qm base
git -c protocol.file.allow=always submodule --quiet add "$PWD/../other" sub
git commit -qm submodule
cd .. && mkdir plain && ln -s repo home && ln -s home/env/link into && ln -s "$PWD/repo/env" absolute && ln -s loop loop`)
	repo := filepath.Join(outer, "repo")
	for dir, want := range map[string]string{
		"repo": ".", "repo/env/prod": "env/prod", "repo/env/../env/prod/": "env/prod",
		// Above the top, links are the user's own.
		"home/env/prod": "env/prod", "home": ".", "absolute/stage": "env/stage", "home/../repo/env/prod": "env/prod",
	} {
		at, err := Locate(context.Background(), outer+"/"+dir)
		if err != nil || at.Repo != repo || filepath.ToSlash(at.Dir) != want {
			t.Errorf("%s: %+v, %v; want %s", dir, at, err, want)
		}
	}
	const link, submodule = "through a symbolic link in the work tree of a repository", "in a submodule of another repository"
	for dir, want := range map[string]string{
		"repo/env/link": link, "repo/top/prod": link, "home/top/prod": link,
		"repo/env/link/../prod": link, // where a clean path would not show it
		"into":                  link, // the link of the repository is behind one that is not
		"repo/env/out/deep":     link, // into another repository
		"repo/env/plain":        link, // out of every repository
		"repo/sub":              submodule, "repo/sub/env/deep": submodule,
	} {
		if at, err := Locate(context.Background(), outer+"/"+dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %+v, %v; want %q", dir, at, err, want)
		}
		// The settings are read by the same rule.
		if _, _, err := Load(context.Background(), outer+"/"+dir, "HEAD"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("settings of %s: %v; want %q", dir, err, want)
		}
	}
	if _, err := Locate(context.Background(), outer+"/plain"); !errors.Is(err, ErrNoRepository) {
		t.Errorf("outside of a repository: %v", err)
	}
	if _, err := Locate(context.Background(), outer+"/loop"); err == nil {
		t.Error("a link to itself was followed")
	}

	// Started in the directory: PWD has the way there, if the shell kept it.
	t.Chdir(filepath.Join(outer, "repo", "env", "link"))
	if _, err := Locate(context.Background(), "."); err == nil || !strings.Contains(err.Error(), link) {
		t.Errorf("a process that was started behind the link: %v", err)
	}
	t.Chdir(filepath.Join(outer, "home", "env"))
	if at, err := Locate(context.Background(), "prod"); err != nil || at.Repo != repo || filepath.ToSlash(at.Dir) != "env/prod" {
		t.Errorf("a relative directory: %+v, %v", at, err)
	}
}
