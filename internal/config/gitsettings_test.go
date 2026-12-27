package config

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Settings of git that a commit has are refused, on whatever way git comes to
// them, and those of the machine and of the job are not.
func TestGitSettingsNotInRepository(t *testing.T) {
	outside := t.TempDir()
	write := func(name, text string) string {
		t.Helper()
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	repo := repository(t, `
mkdir -p home/git sub
printf '[user]\n\tname = x\n' | tee .gitconfig home/.gitconfig home/git/config > included
git add -A && git commit -q -m base
printf '[user]\n\tname = x\n' > untracked
`)
	slash := filepath.ToSlash
	tests := map[string]struct {
		variable, value string
		refused         bool
	}{
		"nothing":                  {"GIT_CONFIG_GLOBAL", os.DevNull, false},
		"outside":                  {"GIT_CONFIG_GLOBAL", write(filepath.Join(outside, "own"), "[user]\n\tname = x\n"), false},
		"of the job":               {"GIT_CONFIG_GLOBAL", filepath.Join(repo, "untracked"), false},
		"named":                    {"GIT_CONFIG_GLOBAL", filepath.Join(repo, "included"), true},
		"of the system":            {"GIT_CONFIG_SYSTEM", filepath.Join(repo, "included"), true},
		"the home is the checkout": {"HOME", repo, true},
		"the home is in it":        {"HOME", filepath.Join(repo, "home"), true},
		"XDG":                      {"XDG_CONFIG_HOME", filepath.Join(repo, "home"), true},
		"included": {"GIT_CONFIG_GLOBAL",
			write(filepath.Join(outside, "includes"), "[include]\n\tpath = \""+slash(filepath.Join(repo, "included"))+"\"\n"), true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", outside)
			t.Setenv("XDG_CONFIG_HOME", outside)
			t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
			t.Setenv(tt.variable, tt.value)
			err := GitSettingsNotInRepository(context.Background(), filepath.Join(repo, "sub"))
			if (err != nil) != tt.refused || err != nil && !strings.Contains(err.Error(), "one of the repository") {
				t.Errorf("%v", err)
			}
		})
	}
	t.Run("the clone and a further work tree of it", func(t *testing.T) {
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
		other := filepath.Join(t.TempDir(), "other")
		for _, args := range [][]string{{"config", "extensions.worktreeConfig", "true"}, {"worktree", "add", "-q", "--detach", other}, {"-C", other, "config", "--worktree", "user.name", "y"}} {
			if out, err := GitCommand(context.Background(), repo, args...).CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		}
		for _, dir := range []string{repo, other} {
			if err := GitSettingsNotInRepository(context.Background(), dir); err != nil {
				t.Error(err)
			}
		}
	})
	t.Run("the clone includes it", func(t *testing.T) {
		t.Setenv("HOME", outside)
		t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
		if err := GitCommand(context.Background(), repo, "config", "include.path", "../included").Run(); err != nil {
			t.Fatal(err)
		}
		// git names the file from the top of the work tree, wherever it is asked.
		link := filepath.Join(outside, "link")
		if err := os.Symlink(filepath.Join(repo, "home"), link); err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{repo, filepath.Join(repo, "home"), filepath.Join(repo, "home", "git"), link} {
			if err := GitSettingsNotInRepository(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "one of the repository") {
				t.Errorf("for %s: %v", dir, err)
			}
		}
		// git config alone would read this, and nothing else.
		t.Setenv("GIT_CONFIG", os.DevNull)
		if err := GitSettingsNotInRepository(context.Background(), repo); err == nil {
			t.Error("accepted with GIT_CONFIG")
		}
	})
	t.Run("a further work tree in the .git of the first", func(t *testing.T) {
		t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
		inside := filepath.Join(repo, ".git", "wt", "x")
		if out, err := GitCommand(context.Background(), repo, "worktree", "add", "-q", "--detach", inside).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if err := NotInRepository(context.Background(), filepath.Join(inside, "included")); err == nil {
			t.Error("a file of it is accepted")
		}
		if err := NotInRepository(context.Background(), filepath.Join(repo, ".git", "config")); err != nil {
			t.Errorf("the settings of the clone: %v", err)
		}
	})
	t.Run("other places of a clone", func(t *testing.T) {
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
		top := t.TempDir()
		script(t, top, `
git init -q -b main src; cd src; mkdir sub; echo x > sub/x; printf '[user]\n\tname = x\n' > included
git add -A; git -c user.name=t -c user.email=t@example.invalid commit -q -m base; cd ..
mkdir p; git clone -q --bare src p/.bare; echo 'gitdir: ./.bare' > p/.git; git -C p worktree add -q main2 main
git -C src worktree add -q --detach ../wt; mkdir wt/build; git clone -q src wt/build/clone
git clone -q --separate-git-dir elsewhere src apart`)
		for _, dir := range []string{"p/main2", "wt", "wt/build/clone", "apart", "src"} {
			for _, at := range []string{dir, dir + "/sub"} {
				at = filepath.Join(top, filepath.FromSlash(at))
				if err := GitSettingsNotInRepository(context.Background(), at); err != nil {
					t.Errorf("%s: %v", at, err)
				}
			}
		}
		// Such a directory can be where a commit has files.
		script(t, top, `
git init -q -b main inside; cd inside; mv .git gd; echo 'gitdir: gd' > .git; git add -f gd/config; cd ..
git init -q -b main around; cp -R p around/p; cd around; mv p/.git kept; git add -f p/.bare/config; mv kept p/.git; echo "gitdir: $PWD/p/.bare/worktrees/main2" > p/main2/.git; echo "$PWD/p/main2/.git" > p/.bare/worktrees/main2/gitdir`)
		for _, dir := range []string{"inside", "around/p/main2"} {
			if err := GitSettingsNotInRepository(context.Background(), filepath.Join(top, filepath.FromSlash(dir))); err == nil {
				t.Errorf("%s: accepted", dir)
			}
		}
		for _, dir := range []string{"p/main2", "wt/build/clone", "apart"} {
			at := filepath.Join(top, filepath.FromSlash(dir))
			script(t, at, `git config include.path "$PWD/included"`)
			if err := GitSettingsNotInRepository(context.Background(), filepath.Join(at, "sub")); err == nil {
				t.Errorf("%s includes a file of its own: accepted", dir)
			}
		}
	})
	t.Run("a relative path", func(t *testing.T) {
		t.Setenv("HOME", outside)
		t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
		for _, variable := range []string{"HOME", "XDG_CONFIG_HOME", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM"} {
			t.Run(variable, func(t *testing.T) {
				t.Setenv(variable, "nowhere")
				if err := GitSettingsNotInRepository(context.Background(), outside); err == nil || !strings.Contains(err.Error(), variable+" is set to a relative path") {
					t.Errorf("%v", err)
				}
			})
		}
	})
}

// No git command of tfbraid starts a hook or a monitor of files.
func TestGitStartsNothingBeside(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the program is a script of sh")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	mark := filepath.Join(t.TempDir(), "started")
	repo := repository(t, `
echo a > a
mkdir hooks
printf '#!/bin/sh\ntouch "`+mark+`"\nexit 1\n' | tee hooks/post-index-change > monitor
chmod +x hooks/post-index-change monitor
git add -A && git commit -q -m base
git config core.hooksPath "$PWD/hooks"
git config core.fsmonitor "$PWD/monitor"
`)
	for _, args := range [][]string{{"status", "--porcelain"}, {"ls-files"}, {"add", "-A"}} {
		if out, err := GitCommand(context.Background(), repo, args...).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if _, err := os.Stat(mark); err == nil {
			t.Fatalf("git %s started a program", args[0])
		}
	}
	// The programs do start without that, so the test can fail.
	before := startsNothing
	t.Cleanup(func() { startsNothing = before })
	startsNothing = nil
	_ = GitCommand(context.Background(), repo, "status", "--porcelain").Run()
	if _, err := os.Stat(mark); err != nil {
		t.Error("nothing was started without the options either")
	}
}
