package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// Location says where a root module is.
type Location struct {
	// Repo is the top of the work tree of its repository.
	Repo string
	// Dir is the root module below Repo, clean: "." at the top.
	Dir string
}

// Locate finds the repository and the root module of a directory. Every
// command and the settings go by it, so that all of them read the same root
// module of the same commits.
//
// The directory must be the one that it was named as. Git resolves links, and
// answers for the innermost repository. The root module is therefore refused
// if a link that a repository holds is on the way to it, and if it is in a
// submodule: a commit decides what both lead to. Links outside of every
// repository, such as one to a home directory, are the user's own.
//
// A process that was started in the resolved directory does not know of the
// link. Where the shell says how it got there (PWD), that is used.
//
// Outside of a repository the error is ErrNoRepository.
func Locate(ctx context.Context, dir string) (Location, error) {
	real, links, err := follow(dir)
	if err != nil {
		return Location{}, err
	}
	for _, link := range links {
		if repositoryAround(filepath.Dir(link)) != "" {
			return Location{}, throughALink(link)
		}
	}
	top, err := OwnRepository(ctx, real)
	if err != nil {
		return Location{}, err
	}
	for _, link := range links {
		// The work tree of a GIT_DIR has no .git entry.
		if rel, err := filepath.Rel(top, link); err == nil && filepath.IsLocal(rel) {
			return Location{}, throughALink(link)
		}
	}
	prefix, err := git(ctx, real, "rev-parse", "--show-prefix")
	if err != nil {
		return Location{}, err
	}
	around, err := git(ctx, real, "rev-parse", "--show-superproject-working-tree")
	if err != nil {
		return Location{}, err
	}
	inside := around != ""
	if !inside && os.Getenv("GIT_DIR") == "" {
		if inside, err = inSubmodule(ctx, top); err != nil {
			return Location{}, err
		}
	}
	if inside {
		return Location{}, errors.New("the root module is in a submodule of another repository. " +
			"Which commit of it is checked out is the choice of the repository around it, and tfbraid compares the commits of one repository. " +
			"Run tfbraid in a clone of the repository of the root module itself. " +
			"If it is in no submodule now, the repository around it has files at the same place: a submodule of an earlier checkout was left there, so remove that directory and check out again; or a clone was made there, which has to be elsewhere")
	}
	return Location{Repo: top, Dir: filepath.Clean(strings.TrimSuffix(prefix, "\n"))}, nil
}

// CheckDirectory refuses a directory that Locate refuses. It is for a caller
// that runs git there by itself afterwards: the script of the action.
//
// Where there is no repository, or no git, nothing is wrong with the directory,
// and whoever needs them says so. A .git entry that git finds no repository by
// is refused all the same: a checkout was there.
func CheckDirectory(ctx context.Context, dir string) error {
	_, err := Locate(ctx, dir)
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return nil
	case !errors.Is(err, ErrNoRepository):
		return err
	case os.Getenv("GIT_DIR") != "":
		return nil
	}
	real, _, err := follow(dir)
	if err != nil {
		return err
	}
	if top := repositoryAround(real); top != "" {
		return errtext.Errorf("there is a .git entry in %q, and git finds no repository by it. It is damaged, or leads to a directory that is not there, "+
			"or git does not go up to it (GIT_CEILING_DIRECTORIES, or another file system between the two)", errtext.Name(top))
	}
	return nil
}

func throughALink(link string) error {
	return fmt.Errorf("the way to the root module goes through a symbolic link in the work tree of a repository, %q. "+
		"A commit decides where such a link leads. Name the directory of the root module itself, without the link", link)
}

// follow goes to dir part by part, as the system does. It returns where that
// is, and the links on the way: with an error, those up to there.
func follow(dir string) (real string, links []string, err error) {
	const sep = string(filepath.Separator)
	path := filepath.FromSlash(dir)
	if !filepath.IsAbs(path) {
		// By PWD, if that is where the process is. The two are not cleaned:
		// "link/.." is not where the link is.
		wd, err := os.Getwd()
		if err != nil {
			return "", nil, err
		}
		path = wd + sep + path
	}
	volume := filepath.VolumeName(path)
	rest := strings.Split(path[len(volume):], sep)
	real = volume + sep
	for len(rest) > 0 {
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			real = filepath.Dir(real)
			continue
		}
		at := filepath.Join(real, part)
		info, err := os.Lstat(at)
		if err != nil {
			return "", links, err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			real = at
			continue
		}
		if links = append(links, at); len(links) > 255 {
			return "", nil, fmt.Errorf("too many links on the way to %q", dir)
		}
		target, err := os.Readlink(at)
		if err != nil {
			return "", nil, err
		}
		if filepath.IsAbs(target) {
			volume = filepath.VolumeName(target)
			real, target = volume+sep, target[len(volume):]
		}
		rest = append(strings.Split(filepath.FromSlash(target), sep), rest...)
	}
	return real, links, nil
}

// prefix is Dir as git writes the directory of a path: "" or "a/b/".
func (l Location) prefix() string {
	if l.Dir == "." {
		return ""
	}
	return filepath.ToSlash(l.Dir) + "/"
}
