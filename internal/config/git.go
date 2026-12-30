package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// ErrNoRepository says that a directory is in no git repository, or in one
// without a commit. Then there is no file to read.
var ErrNoRepository = errors.New("not in a git repository with a commit")

// Commit is a commit of the repository that a root module is in. Settings are
// read from it and not from the work tree, which may be the checkout of a pull
// request: what a pull request changes under .tfbraid/ must not apply to the
// pull request itself (DESIGN.md 13.10).
type Commit struct {
	dir    string // the root module, in the work tree
	id     string
	prefix string // the root module from the top of the repository: "" or "a/b/"
}

// Load reads .tfbraid/config.yaml from the commit rev of the repository that
// the root module dir is in. A commit without the file gives the defaults.
// With ErrNoRepository the defaults are returned, too, and no Commit.
func Load(ctx context.Context, dir, rev string) (File, *Commit, error) {
	at, err := Locate(ctx, dir)
	if err != nil {
		return Defaults(), nil, err
	}
	id, err := ResolveCommit(ctx, dir, rev)
	switch {
	case errors.Is(err, ErrAmbiguous):
		return Defaults(), nil, err
	case err != nil && rev == "HEAD":
		return Defaults(), nil, fmt.Errorf("%w: HEAD is no commit", ErrNoRepository)
	case err != nil:
		return Defaults(), nil, errtext.Errorf("%s is read from the commit %q, which is not in the repository. %s", Path, rev, LookedFor(ctx, dir, rev))
	}
	c := &Commit{dir: dir, id: id, prefix: at.prefix()}
	files, err := c.files(ctx, Path, func(string) bool { return true })
	if err != nil {
		return Defaults(), c, fmt.Errorf("%s at %s: %w", Path, rev, err)
	}
	f, err := Parse(files[path.Base(Path)]) // no file: no content
	if err != nil {
		return Defaults(), c, fmt.Errorf("%s at %s: %w", Path, rev, err)
	}
	return f, c, nil
}

// Coordinator returns the coordinator that follows from the backend of the
// root module as it is at the commit, for the given workspace: see Derive.
func (c *Commit) Coordinator(ctx context.Context, workspace string) (string, error) {
	if c == nil {
		return "", ErrNoRepository
	}
	files, err := c.files(ctx, c.prefix, IsConfiguration)
	if err != nil {
		return "", err
	}
	return Derive(files, c.dir, workspace)
}

// State returns the object that the s3 backend of the root module keeps the
// state of a workspace in: as init recorded it in the directory, or else as the
// backend block has it at the commit. An error says why that is not known.
func (c *Commit) State(ctx context.Context, workspace string) (StateObject, error) {
	if c == nil {
		return StateObject{}, ErrNoRepository
	}
	if at, ok, err := stateInRecord(c.dir, workspace); ok {
		return at, err
	}
	files, err := c.files(ctx, c.prefix, IsConfiguration)
	if err != nil {
		return StateObject{}, err
	}
	return stateInBlock(files, workspace)
}

// files returns the content of files at the commit by their name: the file at
// the path at, or with a path that ends in "/" or is empty, the files of that
// directory that want names. Nothing at the path gives no files.
func (c *Commit) files(ctx context.Context, at string, want func(name string) bool) (map[string][]byte, error) {
	args := []string{"ls-tree", "-z", "--full-tree", c.id}
	if at != "" {
		args = append(args, "--", at)
	}
	out, err := gitWith(ctx, c.dir, literalPaths, args...)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for _, entry := range strings.Split(out, "\x00") {
		// <mode> <type> <object>\t<path>
		meta, name, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if name = path.Base(name); !ok || len(fields) != 3 || !want(name) {
			continue
		}
		// A link would be read from the commit as the name it points to, and
		// by the engine as the content at that name.
		if mode := fields[0]; mode != "100644" && mode != "100755" {
			return nil, errtext.Errorf("%s is not a regular file", errtext.Name(name))
		}
		content, err := git(ctx, c.dir, "cat-file", "blob", fields[2])
		if err != nil {
			return nil, err
		}
		files[name] = []byte(content)
	}
	return files, nil
}

// git runs a git command in dir and returns what it prints.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	return gitWith(ctx, dir, nil, args...)
}

// literalPaths makes git take every path after "--" as the name that it is,
// for a call that passes a directory of the user: a name such as ":(top)x" or
// "a*" is else read as a pattern, and with it another path.
var literalPaths = []string{"GIT_LITERAL_PATHSPECS=1"}

// gitWith is git with more variables in the environment of this one call.
func gitWith(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := GitCommand(ctx, dir, args...)
	cmd.Env = append(cmd.Env, "LC_ALL=C") // the message below is matched
	cmd.Env = append(cmd.Env, env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	switch msg := strings.TrimSpace(stderr.String()); {
	case err != nil && strings.Contains(msg, "not a git repository"):
		return "", ErrNoRepository
	case err != nil:
		return "", errtext.Errorf("git %s: %w: %s", args[0], err, errtext.Printed(msg))
	}
	return string(out), nil
}
