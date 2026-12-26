package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	if err := checkLinks(ctx, dir); err != nil {
		return Location{}, err
	}
	top, err := git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return Location{}, err
	}
	prefix, err := git(ctx, dir, "rev-parse", "--show-prefix")
	if err != nil {
		return Location{}, err
	}
	around, err := git(ctx, dir, "rev-parse", "--show-superproject-working-tree")
	if err != nil {
		return Location{}, err
	}
	if around != "" {
		return Location{}, errors.New("the root module is in a submodule of another repository. " +
			"Which commit of it is checked out is the choice of the repository around it, and tfbraid compares the commits of one repository. " +
			"Run tfbraid in a clone of the repository of the root module itself")
	}
	return Location{Repo: strings.TrimSuffix(top, "\n"), Dir: filepath.Clean(strings.TrimSuffix(prefix, "\n"))}, nil
}

// checkLinks follows dir part by part, as the system does, and refuses a link
// that is in the work tree of a repository.
func checkLinks(ctx context.Context, dir string) error {
	const sep = string(filepath.Separator)
	path := filepath.FromSlash(dir)
	if !filepath.IsAbs(path) {
		// By PWD, if that is where the process is. The two are not cleaned:
		// "link/.." is not where the link is.
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		path = wd + sep + path
	}
	volume := filepath.VolumeName(path)
	real, rest := volume+sep, strings.Split(path[len(volume):], sep)
	for links := 0; len(rest) > 0; {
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
			return err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			real = at
			continue
		}
		if links++; links > 255 {
			return fmt.Errorf("too many links on the way to %q", dir)
		}
		switch _, err := git(ctx, real, "rev-parse", "--show-toplevel"); {
		case err == nil:
			return fmt.Errorf("the way to the root module goes through a symbolic link in the work tree of a repository, %q. "+
				"A commit decides where such a link leads. Name the directory of the root module itself, without the link", at)
		case !errors.Is(err, ErrNoRepository):
			return err
		}
		target, err := os.Readlink(at)
		if err != nil {
			return err
		}
		if filepath.IsAbs(target) {
			volume = filepath.VolumeName(target)
			real, target = volume+sep, target[len(volume):]
		}
		rest = append(strings.Split(filepath.FromSlash(target), sep), rest...)
	}
	return nil
}

// prefix is Dir as git writes the directory of a path: "" or "a/b/".
func (l Location) prefix() string {
	if l.Dir == "." {
		return ""
	}
	return filepath.ToSlash(l.Dir) + "/"
}
