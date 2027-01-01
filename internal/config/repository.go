package config

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// namedOnly is a variable for the test of OwnRepository without it.
var namedOnly = []string{"-c", "safe.bareRepository=explicit"}

// startsNothing turns off the programs that git starts beside the command that
// it was asked for. No command of tfbraid needs one.
var startsNothing = []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}

// GitCommand returns a git command that runs in dir. Every git command of
// tfbraid is made here.
//
// Git takes a directory for a repository by the files in it, and a checkout
// can have such files. With safe.bareRepository=explicit (git 2.38 and newer)
// only a .git entry counts, or a GIT_DIR of the user. And an ID stands for the
// object that has it: refs/replace of the clone do not count. Hooks and the
// monitor of files are off.
func GitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", slices.Concat(namedOnly, startsNothing, []string{"-C", dir}, args)...)
	// With GIT_CONFIG, git config alone reads another file than all of git does,
	// so its answer would not be about the other commands.
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_CONFIG=") }), "GIT_NO_REPLACE_OBJECTS=1")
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
// that it runs in. So is one without a GIT_WORK_TREE.
//
// dir has no links in it (follow). Without a repository, the error is
// ErrNoRepository.
func OwnRepository(ctx context.Context, dir string) (string, error) {
	named := os.Getenv("GIT_DIR")
	if named != "" && !filepath.IsAbs(named) {
		return "", errors.New("GIT_DIR is set to a relative path, which is another place for every directory that git runs in: set it to an absolute path, or unset it")
	}
	if named != "" && !filepath.IsAbs(os.Getenv("GIT_WORK_TREE")) {
		// Git then takes the directory that it runs in for the top, and the
		// root module of a commit would be its top directory.
		return "", errors.New("GIT_DIR is set, and GIT_WORK_TREE is not set to an absolute path, so nothing says where in the repository the root module is: set both, or unset GIT_DIR")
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

// inSubmodule reports whether the work tree with the top is a submodule of a
// repository around it, or is where one of them has files of its own. All of
// them are asked: the nearest can be one that was left there, too. The answer
// of git (--show-superproject-working-tree) is empty also where git could not
// tell, and where the submodule is of a commit that was checked out before:
// git leaves its work tree there.
func inSubmodule(ctx context.Context, top string) (bool, error) {
	for at := top; filepath.Dir(at) != at; {
		if at = repositoryAround(filepath.Dir(at)); at == "" {
			break
		}
		if is, err := hasAt(ctx, at, top); is || err != nil {
			return is, err
		}
	}
	return false, nil
}

// hasAt reports whether the repository around has the one with the top as a
// submodule, or tracks anything at its place.
func hasAt(ctx context.Context, around, top string) (bool, error) {
	// Not ErrNoRepository, which would read as: there are no settings.
	unread := func(err error) error {
		return errtext.Errorf("the repository around the one of the root module, %s, cannot be read: %v", around, errtext.Reason(err))
	}
	// Git keeps the repository of a submodule in that of the one around it.
	own, err := git(ctx, top, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return false, err
	}
	for _, which := range []string{"--absolute-git-dir", "--git-common-dir"} {
		dir, err := git(ctx, around, "rev-parse", which)
		if err != nil {
			return false, unread(err)
		}
		if dir = strings.TrimSuffix(dir, "\n"); !filepath.IsAbs(dir) {
			dir = filepath.Join(around, dir)
		}
		modules := filepath.Join(dir, "modules")
		for d := strings.TrimSuffix(own, "\n"); filepath.Dir(d) != d; d = filepath.Dir(d) {
			if sameFile(d, modules) {
				return true, nil
			}
		}
	}
	// Whatever is tracked at the place of the top or below it.
	rel, err := filepath.Rel(around, top)
	if err != nil {
		return false, err
	}
	depth := strings.Count(filepath.ToSlash(rel), "/") + 1
	out, err := git(ctx, around, "ls-files", "--stage", "-z")
	if err != nil {
		return false, unread(err)
	}
	seen := map[string]bool{}
	for entry := range strings.SplitSeq(out, "\x00") {
		// <mode> <object> <stage>\t<path>. A submodule counts at any depth: a
		// link in the work tree can lead to it from another place.
		mode, name, _ := strings.Cut(entry, "\t")
		if strings.HasPrefix(mode, "160000 ") && sameFile(filepath.Join(around, filepath.FromSlash(name)), top) {
			return true, nil
		}
		parts := strings.SplitN(name, "/", depth+1)
		if len(parts) < depth || name == "" {
			continue
		}
		place := strings.Join(parts[:depth], "/")
		if seen[place] {
			continue
		}
		seen[place] = true
		if sameFile(filepath.Join(around, filepath.FromSlash(place)), top) {
			return true, nil
		}
	}
	return false, nil
}

// notItsOwn is about the root module or a submodule, whose path a commit chose.
func notItsOwn(dir string) error {
	return errtext.Errorf("git takes %q, or a directory above it in the checkout, for a repository of its own, and tfbraid uses the repository that the checkout belongs to. "+
		"Take the files that a repository consists of (HEAD with config, objects, or refs) out of that directory. "+
		"If the repository keeps its work tree elsewhere (core.worktree), run tfbraid in an ordinary clone", errtext.Name(dir))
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

// InRepository is the error of NotInRepository and of NothingInRepository for
// a file that a repository has. At is what the repository has: the file or the
// directory, or a link on the way to it. Its directory has no link in it.
type InRepository struct {
	error
	At string
}

func (e InRepository) Unwrap() error { return e.error }

// NotInRepository fails if the file, or a link on the way to it, is one that a
// repository has: a commit can have made or altered it, or have chosen where
// the way leads. A file that only lies in the checkout, such as one with
// credentials that a step of the job wrote there, is none of the repository.
//
// The way is gone as the system goes it, one step after the other: in
// "a/../b", a link a counts, and ".." is where that leads. Nothing is cleaned
// before that.
func NotInRepository(ctx context.Context, name string) error {
	return notInRepository(ctx, name, "")
}

// NotInRepositoryBelow is NotInRepository for the repositories in the directory
// below and under it alone: that of a work tree, and those of its submodules.
// A file that another repository has, such as one of a home directory that is
// kept in git, is none that a change of this work tree can alter. below has no
// links in it.
func NotInRepositoryBelow(ctx context.Context, name, below string) error {
	return notInRepository(ctx, name, below)
}

// Under reports whether at is the directory dir or something in it, by the
// files and not by the names: a system can take two spellings for one name.
// Neither has a link in it.
func Under(dir, at string) bool {
	for {
		if sameFile(at, dir) {
			return true
		}
		up := filepath.Dir(at)
		if up == at {
			return false
		}
		at = up
	}
}

// Way returns where a name leads, as the system goes there, and the links on
// the way. The directory of each link has no link in it.
func Way(name string) (real string, links []string, err error) { return follow(name) }

// Tracked reports whether a repository tracks the entry at, whose directory
// has no link in it.
func Tracked(ctx context.Context, at string) (bool, error) {
	return tracked(ctx, filepath.Dir(at), filepath.Base(at))
}

func notInRepository(ctx context.Context, name, below string) error {
	if name == "" {
		return nil
	}
	real, links, err := follow(name)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil // whoever reads it says so
	} else if err != nil {
		return err
	}
	for _, at := range append(links, real) {
		if below != "" && !Under(below, at) {
			continue
		}
		if top := repositoryAround(filepath.Dir(at)); top != "" {
			// No commit can have an entry of that name. Above the top it says
			// nothing: a further work tree can be in the .git of the first one.
			if below, err := filepath.Rel(top, at); err == nil && slices.Contains(strings.Split(filepath.ToSlash(below), "/"), ".git") {
				continue
			}
		}
		// Everything above it is a directory and no link.
		if is, err := tracked(ctx, filepath.Dir(at), filepath.Base(at)); err != nil {
			return err
		} else if is {
			return InRepository{errtext.Errorf("the file %s, or a link on the way to it, is one of the repository, so a change can have altered it. Name a file that a step of the job wrote", errtext.Name(name)), at}
		}
	}
	return nil
}

// NothingInRepository fails if a repository has the directory, anything below
// it, or a link on the way to it. It is for a directory with settings of a
// program, of which any file can decide what the program does. A link counts
// also where it leads to nothing yet.
func NothingInRepository(ctx context.Context, dir string) error {
	if dir == "" {
		return nil
	}
	real, links, err := follow(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	at := "" // what the repository has
	if err == nil {
		// The directory can be the top of a repository.
		is, err := tracked(ctx, real, ".")
		if err != nil {
			return err
		}
		if is {
			at = real
		}
	}
	for _, link := range links {
		if at != "" {
			break
		}
		is, err := tracked(ctx, filepath.Dir(link), filepath.Base(link))
		if err != nil {
			return err
		}
		if is {
			at = link
		}
	}
	if at != "" {
		return InRepository{errtext.Errorf("the directory %s, something in it, or a link on the way to it is of the repository, so a change can have altered it. Use one outside of the repository", errtext.Name(dir)), at}
	}
	return nil
}

// tracked reports whether git tracks name in dir, or anything below it. dir has
// no links in it.
func tracked(ctx context.Context, dir, name string) (bool, error) {
	in, err := Locate(ctx, dir)
	if errors.Is(err, ErrNoRepository) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	// In any case of its letters, for systems that make no difference.
	what := ":(top,literal,icase)" + filepath.ToSlash(filepath.Join(in.Dir, name))
	if filepath.Join(in.Dir, name) == "." {
		what = ":(top)"
	}
	found, err := git(ctx, in.Repo, "ls-files", "-z", "--", what)
	return found != "", err
}

// GitSettingsNotInRepository fails if git reads settings for dir from a file
// that a repository has, such as a .gitconfig where the home directory is in
// the checkout, or a file that the settings include. Settings of git can name
// programs in many ways, so what they say does not count.
func GitSettingsNotInRepository(ctx context.Context, dir string) error {
	for _, variable := range []string{"HOME", "XDG_CONFIG_HOME", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM"} {
		value := os.Getenv(variable)
		if value != "" && value != os.DevNull && value[0] != '/' && !filepath.IsAbs(value) {
			return errtext.Errorf("%s is set to a relative path, which is another place for every directory that git runs in, one with the files of a change included: set it to an absolute path", variable)
		}
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return err
	}
	own, err := ownSettings(ctx, dir)
	if err != nil {
		return err
	}
	out, err := git(ctx, dir, "config", "--list", "--show-origin", "--name-only", "-z")
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	fields := strings.Split(out, "\x00") // the origin, the name, the origin, ...
	for i := 0; i+1 < len(fields); i += 2 {
		name, isFile := strings.CutPrefix(fields[i], "file:")
		if !isFile || seen[name] {
			continue
		}
		seen[name] = true
		places := []string{name}
		if !filepath.IsAbs(name) {
			// From where git is when it reads the file, which is the top of the
			// work tree or dir. Every directory above dir is looked at, and
			// nothing is made shorter: in .git/../x, .git can be a link.
			places = nil
			for at := dir; ; at = filepath.Dir(at) {
				places = append(places, strings.TrimSuffix(at, string(filepath.Separator))+string(filepath.Separator)+name)
				if filepath.Dir(at) == at {
					break
				}
			}
		}
		found := false
		for _, place := range places {
			if slices.ContainsFunc(own, func(file string) bool { return sameFile(file, place) }) {
				found = true
				continue
			}
			if err := NotInRepository(ctx, place); err != nil {
				return fmt.Errorf("settings of git: %w. If that repository has nothing to do with the change, such as one of the files of a home directory, "+
					"name a copy of the file outside of it with GIT_CONFIG_GLOBAL", err)
			}
			_, err := os.Stat(place)
			found = found || err == nil
		}
		if !found {
			return errtext.Errorf("git reads settings from %s, and there is no such file where it was looked for", errtext.Name(name))
		}
	}
	return nil
}

// ownSettings returns the files with the settings of the clone that dir is in.
// They can be in a directory of any name that a .git file leads to. Files that a
// commit has are left out, as one can where that directory is in a work tree.
func ownSettings(ctx context.Context, dir string) ([]string, error) {
	if _, err := OwnRepository(ctx, dir); errors.Is(err, ErrNoRepository) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var files []string
	for _, which := range []string{"--absolute-git-dir", "--git-common-dir"} {
		at, err := git(ctx, dir, "rev-parse", which)
		if err != nil {
			return nil, err
		}
		if at = strings.TrimSuffix(at, "\n"); !filepath.IsAbs(at) {
			at = filepath.Join(dir, at)
		}
		if at, err = filepath.EvalSymlinks(at); err != nil {
			return nil, err
		}
		for _, name := range []string{"config", "config.worktree"} {
			// A link is not taken for what it leads to.
			file := filepath.Join(at, name)
			if info, err := os.Lstat(file); err != nil || !info.Mode().IsRegular() {
				continue
			}
			if is, err := trackedAbove(ctx, file); err != nil {
				return nil, err
			} else if !is {
				files = append(files, file)
			}
		}
	}
	return files, nil
}

// trackedAbove reports whether any repository around the file has it. The file
// can be in a directory that git takes for a repository, so that one is not
// asked. The path has no links in it.
func trackedAbove(ctx context.Context, file string) (bool, error) {
	for at := filepath.Dir(file); ; at = filepath.Dir(at) {
		if at = repositoryAround(at); at == "" {
			return false, nil
		}
		rel, err := filepath.Rel(at, file)
		if err != nil {
			return false, err
		}
		rel = filepath.ToSlash(rel)
		// Without a work tree it has nothing here, as a bare one with its work
		// trees beside it.
		if in, err := git(ctx, at, "rev-parse", "--is-inside-work-tree"); err != nil {
			return false, err
		} else if strings.TrimSpace(in) == "true" && !slices.Contains(strings.Split(rel, "/"), ".git") {
			if found, err := git(ctx, at, "ls-files", "-z", "--", ":(top,literal,icase)"+rel); err != nil || found != "" {
				return found != "", err
			}
		}
		if filepath.Dir(at) == at {
			return false, nil
		}
	}
}
