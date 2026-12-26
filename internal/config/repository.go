package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// namedOnly is a variable for the test of OwnRepository without it.
var namedOnly = []string{"-c", "safe.bareRepository=explicit"}

// GitCommand returns a git command that runs in dir. Every git command of
// tfbraid is made here.
//
// Git takes a directory for a repository by the files in it, and a checkout
// can have such files. With safe.bareRepository=explicit (git 2.38 and newer)
// only a .git entry counts, or a GIT_DIR of the user. And an ID stands for the
// object that has it: refs/replace of the clone do not count.
func GitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", slices.Concat(namedOnly, []string{"-C", dir}, args)...)
	cmd.Env = append(os.Environ(), "GIT_NO_REPLACE_OBJECTS=1")
	return cmd
}

// OwnRepository returns the top of the work tree that dir belongs to, which
// is the nearest directory with a .git entry. No commit can have an entry of
// that name. It is an error if git would take dir, or a directory between dir
// and the top, for a repository of its own, whatever version git has: the
// files are looked at before git is asked, and its answer is compared.
//
// If the user names the repository with GIT_DIR, git looks for none, and that
// one counts. A relative GIT_DIR is refused: git takes it from the directory
// that it runs in.
//
// dir has no links in it (follow). Without a repository, the error is
// ErrNoRepository.
func OwnRepository(ctx context.Context, dir string) (string, error) {
	named := os.Getenv("GIT_DIR")
	if named != "" && !filepath.IsAbs(named) {
		return "", errors.New("GIT_DIR is set to a relative path, which is another place for every directory that git runs in: set it to an absolute path, or unset it")
	}
	top := ""
	if named == "" {
		if top = repositoryAround(dir); top == "" {
			return "", ErrNoRepository
		}
		for at := dir; at != top; at = filepath.Dir(at) {
			if looksLikeRepository(at) {
				return "", notItsOwn(at)
			}
		}
	}
	answer, err := absolute(ctx, dir, "--show-toplevel")
	if err != nil {
		return "", err
	}
	if named != "" {
		return answer, nil
	}
	if !sameFile(answer, top) {
		return "", notItsOwn(dir)
	}
	here, err := absolute(ctx, dir, "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	there, err := absolute(ctx, top, "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	if !sameFile(here, there) {
		return "", notItsOwn(dir)
	}
	return answer, nil
}

func notItsOwn(dir string) error {
	return fmt.Errorf("git takes %q, or a directory above it in the checkout, for a repository of its own, and tfbraid uses the repository that the checkout belongs to. "+
		"Take the files that a repository consists of (HEAD with config, objects, or refs) out of that directory. "+
		"If the repository keeps its work tree elsewhere (core.worktree), run tfbraid in an ordinary clone", dir)
}

// repositoryAround returns the nearest directory with a .git entry, from dir
// up, or "".
func repositoryAround(dir string) string {
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			return ""
		}
		dir = up
	}
}

// looksLikeRepository goes by less than what git asks for.
func looksLikeRepository(dir string) bool {
	has := func(name string) bool { _, err := os.Lstat(filepath.Join(dir, name)); return err == nil }
	return has("HEAD") && (has("objects") || has("refs") || has("commondir"))
}

// absolute asks git for a path.
func absolute(ctx context.Context, dir, what string) (string, error) {
	out, err := git(ctx, dir, "rev-parse", what)
	if err != nil {
		return "", err
	}
	out = strings.TrimSuffix(out, "\n")
	if out == "" {
		return "", fmt.Errorf("git rev-parse %s gave no path", what)
	}
	return filepath.FromSlash(out), nil
}

func sameFile(a, b string) bool {
	x, errX := os.Stat(a)
	y, errY := os.Stat(b)
	return errX == nil && errY == nil && os.SameFile(x, y)
}
