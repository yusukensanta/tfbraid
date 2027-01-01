//go:build !windows

package action

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every git command about the repository goes through git_in_dir.
func TestRunAsksGitInOnePlace(t *testing.T) {
	t.Parallel()
	script, err := os.ReadFile("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, line := range strings.Split(string(script), "\n") {
		if strings.Contains(line, "git -") {
			if found++; !strings.HasPrefix(line, "git_in_dir() { git --no-replace-objects -c safe.bareRepository=explicit -c core.fsmonitor=false -c core.hooksPath=/dev/null -C ") {
				t.Errorf("%s", line)
			}
		}
	}
	if found != 1 {
		t.Errorf("%d places", found)
	}
}

// inEnvProd is an action whose working-directory is env/prod of a repository,
// after text has run at the top. tfbraid leaves a mark when it is started for
// the command.
func inEnvProd(t *testing.T, command, text string) (a *action, started func() bool) {
	t.Helper()
	a = newAction(t, command)
	sh(t, a.dir, "mkdir -p env/prod && echo x > env/prod/a.tf && git add -A && git commit -qm base\n"+text)
	a.env["INPUT_WORKING_DIRECTORY"] = filepath.Join(a.dir, "env", "prod")
	mark := filepath.Join(a.fake, "started")
	wrapped := filepath.Join(a.fake, "marking")
	if err := os.WriteFile(wrapped, []byte("#!/bin/sh\n[ \"$1\" = check-directory ] || touch '"+mark+"'\nexec '"+a.env["TFBRAID_BIN"]+"' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	a.env["TFBRAID_BIN"] = wrapped
	return a, func() bool { _, err := os.Stat(mark); return err == nil }
}

// changed replaces the script of the step by a copy with one text exchanged.
func (a *action) changed(from, to string) {
	a.t.Helper()
	src, err := os.ReadFile("run.sh")
	if err != nil {
		a.t.Fatal(err)
	}
	if !strings.Contains(string(src), from) {
		a.t.Fatalf("run.sh has no %q", from)
	}
	// Beside the other scripts, which it finds from its own place.
	dir := filepath.Join(a.fake, "action")
	sh(a.t, ".", "cp -R . '"+dir+"'")
	a.script = filepath.Join(dir, "run.sh")
	if err := os.WriteFile(a.script, []byte(strings.ReplaceAll(string(src), from, to)), 0o700); err != nil {
		a.t.Fatal(err)
	}
}

// repositoryIn puts the files of another, shallow repository into $1, whose
// work tree is $2 if that is given.
const repositoryIn = `
put() {
  tmp=$(mktemp -d); git init -q -b main "$tmp"; (cd "$tmp" && git -c maintenance.auto=false commit -q --allow-empty -m other)
  cp -R "$tmp/.git/." "$1"; rm -rf "$tmp"
  git --git-dir="$1" rev-parse main > "$1/shallow"
  [ -z "${2:-}" ] || { git config --file "$1/config" core.bare false; git config --file "$1/config" core.worktree "$2"; }
}
`

// The script runs git before it starts the command, and does so in the
// repository of the checkout alone: whatever else tfbraid finds there ends the
// step, with the reason. internal/config has the tests of what it finds.
func TestRunUsesTheRepositoryOfTheCheckout(t *testing.T) {
	t.Parallel()
	const own, link = "for a repository of its own", "goes through a symbolic link in the work tree of a repository"
	for name, tt := range map[string]struct{ text, want string }{
		"the directory":                      {"put env/prod", own},
		"with a work tree":                   {"put env/prod .", own},
		"with the work tree of the top":      {`put env/prod "$PWD"`, own},
		"a directory above it":               {"put env", own},
		"above it, with the top":             {`put env "$PWD"`, own},
		"a link":                             {"mv env/prod env/new && ln -s new env/prod", link},
		"a link above it":                    {"mv env other && ln -s other env", link},
		"a submodule of an earlier checkout": {`git init -q -b main ../sub-$$ && git -C ../sub-$$ commit -q --allow-empty -m s && git checkout -q -b with && rm -r env/prod && git add -A && git -c protocol.file.allow=always submodule --quiet add "$PWD/../sub-$$" env/prod && git commit -qm with && git checkout -q -f - 2>/dev/null && test -e env/prod/.git`, "in a submodule of another repository"},
		"two submodules of earlier checkouts": {`for r in above below; do git init -q -b main ../$r-$$ && git -C ../$r-$$ commit -q --allow-empty -m $r; done
add() { git -c protocol.file.allow=always submodule --quiet add --name "$1" "$PWD/../$1" "$2" && git commit -qm "$1"; }
git checkout -q -b base && git checkout -q -b one && git rm -q -r env && add above-$$ env && git checkout -q -f base 2>/dev/null
git checkout -q -b two && git rm -q -r env/prod && add below-$$ env/prod && git checkout -q -f base 2>/dev/null; test -e env/.git && test -e env/prod/.git`, "in a submodule of another repository"},
		"a submodule below the files of a repository": {`git init -q -b main ../sub-$$ && git -C ../sub-$$ commit -q --allow-empty -m s && rm -r env/prod && git add -A && git -c protocol.file.allow=always submodule --quiet add "$PWD/../sub-$$" env/prod && mkdir env/objects env/refs && echo 'ref: refs/heads/x' > env/HEAD && printf '[core]\n repositoryformatversion = 0\n' > env/config`, "in a submodule of another repository"},
		"a repository inside, a submodule":            {`git init -q -b main ../sub-$$ && git -C ../sub-$$ commit -q --allow-empty -m s && rm -r env/prod && git add -A && git -c protocol.file.allow=always submodule --quiet add "$PWD/../sub-$$" env/prod`, "in a submodule of another repository"},
	} {
		for _, command := range []string{"plan", "land", "status"} {
			t.Run(name+"/"+command, func(t *testing.T) {
				t.Parallel()
				a, started := inEnvProd(t, command, repositoryIn+tt.text)
				out, code := a.run()
				if code != 1 || !strings.Contains(out, tt.want) || !strings.Contains(out, "\n::error title=tfbraid::working-directory cannot be used") || started() {
					t.Errorf("exit code %d, tfbraid started: %t\n%s", code, started(), out)
				}
			})
		}
	}
	t.Run("with the option alone", func(t *testing.T) {
		t.Parallel()
		// Git says no, where it would have said that the repository of the
		// directory is shallow. tfbraid has checks of its own.
		a, _ := inEnvProd(t, "plan", repositoryIn+"put env/prod .")
		a.changed("\nask_tfbraid check-directory ", "\n: ")
		if out, _ := a.run(); strings.Contains(out, "the checkout is shallow") {
			t.Errorf("git read the other repository\n%s", out)
		}
	})
}

// What people have goes on working.
func TestRunInTheRepositoryOfTheCheckout(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"a clone":               "",
		"an unused submodule":   `git init -q -b main ../sub-$$ && git -C ../sub-$$ commit -q --allow-empty -m s && git -c protocol.file.allow=always submodule --quiet add "$PWD/../sub-$$" sub`,
		"a file with that name": "echo x > env/prod/HEAD",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, started := inEnvProd(t, "plan", text)
			if out, code := a.run(); code != 0 || !started() {
				t.Errorf("exit code %d\n%s", code, out)
			}
		})
	}
	t.Run("a linked work tree, through a link of the user, relative", func(t *testing.T) {
		t.Parallel()
		a, started := inEnvProd(t, "plan", `git worktree add -q "$PWD-linked" && ln -s "$PWD-linked" "$PWD-home"`)
		a.env["INPUT_WORKING_DIRECTORY"] = filepath.Base(a.dir) + "-home/env/prod"
		if out, code := a.runIn(filepath.Dir(a.dir)); code != 0 || !started() {
			t.Errorf("exit code %d\n%s", code, out)
		}
	})
}

// A binary that an earlier step of the job installed stays in place, also where
// that step used the action at an older commit. Such a tfbraid does not know
// what the script asks, and nothing is run by git or by tfbraid on that.
func TestRunNeedsATfbraidThatKnowsTheQuestion(t *testing.T) {
	t.Parallel()
	const old = "echo \"tfbraid: unknown command \\\"$1\\\". Run \\\"tfbraid help\\\".\" >&2; exit 1"
	for name, tt := range map[string]struct{ answer, isolate, want string }{
		"older":                       {old, "false", "older than this action"},
		"older, with isolate":         {old, "true", "older than this action"},
		"older, but for the settings": {`[ "$1" = check-settings ] && exit 0; ` + old, "true", "older than this action"},
		"one that cannot be run":      {"exit 126", "false", "ended with exit code 126"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAction(t, "plan")
			a.env["INPUT_ISOLATE"] = tt.isolate
			for name, script := range map[string]string{
				"tfbraid": "case $1 in check-*) ;; *) echo \"$*\" >>\"$FAKE/args\" ;; esac\n" + tt.answer,
				"bin/git": "echo \"$*\" >>\"$FAKE/git\"",
			} {
				if err := os.WriteFile(filepath.Join(a.fake, name), []byte("#!/usr/bin/env bash\n"+script+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			out, code := a.run()
			if code != 1 || !strings.Contains(out, "\n::error title=tfbraid::") || !strings.Contains(out, tt.want) || a.read("git") != "" || a.read("args") != "" {
				t.Errorf("exit code %d, git: %q, tfbraid: %q\n%s", code, a.read("git"), a.read("args"), out)
			}
		})
	}
}

// What tfbraid says about the directory can have a name that a commit chose.
// The runner takes no line of it for a command.
func TestRunPrintsNoCommandOfARefusal(t *testing.T) {
	t.Parallel()
	a, _ := inEnvProd(t, "plan", "mkdir 'env/##[error]x' && ln -s '../prod' 'env/##[error]x/way'")
	a.env["INPUT_WORKING_DIRECTORY"] = filepath.Join(a.dir, "env", "##[error]x", "way")
	out, code := a.run()
	lines := strings.Split(out, "\n")
	token, ok := strings.CutPrefix(lines[0], "::stop-commands::")
	if code != 1 || !ok || len(token) != 32 || !strings.Contains(lines[1], "##[error]x") || lines[2] != "::"+token+"::" || !strings.HasPrefix(lines[3], "::error title=tfbraid::") {
		t.Errorf("exit code %d\n%s", code, out)
	}
}
