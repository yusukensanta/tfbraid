package config

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// ErrAmbiguous says that a name stands for more than one commit, or that only
// a ref has it which is not the one that the name is for.
var ErrAmbiguous = errors.New("the name of the commit is not clear")

// ErrNotThatCommit is the ErrAmbiguous of a name that has the form of the
// whole ID of a commit and stands for another object.
var ErrNotThatCommit = fmt.Errorf("%w", ErrAmbiguous)

// ResolveCommit returns the ID of the commit that a person named, in the
// repository that dir is in. Every name of a commit goes through here.
//
// Where a short name fits more than one ref, git takes the first by a rule of
// its own and only warns. A name of a commit has to be clear here, so one that
// fits refs on different commits is refused.
//
// A branch can be named as the clone has it, origin/main, or by its bare name,
// main. The bare name is what git takes it for, a local branch or a tag, where
// the clone has one. Where git can take it for nothing, it is the branch of
// that name of origin (Revision, and DESIGN.md 13.7 for the whole rule).
func ResolveCommit(ctx context.Context, dir, rev string) (string, error) {
	ask, err := Revision(ctx, dir, rev)
	if err != nil {
		return "", err
	}
	id, err := git(ctx, dir, "rev-parse", "--verify", ask+"^{commit}")
	if err != nil && !errors.Is(err, ErrNoRepository) {
		return "", errtext.Errorf("git cannot take %q for one commit of this clone: it is not there, it is no commit, or a short ID fits more than one object. "+
			"%s. Name the commit by its whole ID, and fetch it if the clone may lack it: %w", rev, LookedFor(ctx, dir, rev), err)
	}
	id = strings.TrimSuffix(id, "\n")
	// The form of an ID is not enough. In a repository of SHA-1, 64 digits
	// are a name that a tag or a branch can have, and the ID of an annotated
	// tag stands for the commit that the tag points to.
	if err == nil && wholeID.MatchString(strings.ToLower(rev)) && !strings.EqualFold(id, rev) { // git reads capitals as well
		return "", errtext.Errorf("%w: %s has the form of the whole ID of a commit, and git resolves it to another object: "+
			"it is the name of a tag or a branch, or the ID of an annotated tag. Name the commit by its own ID", ErrNotThatCommit, errtext.Name(rev))
	}
	return id, err
}

// Revision returns the name to ask git with for the commit that a person
// named: rev as it is, or, for the bare name of a branch that only origin
// has, with the whole name of that ref in its place, so that main~1 becomes
// refs/remotes/origin/main~1. A name that is not clear is an error
// (ErrAmbiguous). Whether the name is a commit at all is not asked here.
func Revision(ctx context.Context, dir, rev string) (string, error) {
	// git would take a name with a dash for an option, ^ for "without this
	// commit", and : for a path, or for a search in every message.
	if rev == "" || strings.ContainsRune("-^:", rune(rev[0])) {
		return "", fmt.Errorf("%q is no name of a commit", rev)
	}
	name := nameOf(rev)
	whole, err := unambiguous(ctx, dir, name)
	if err != nil {
		return "", err
	}
	return whole + rev[len(name):], nil
}

// nameOf returns the name of a ref that rev begins with.
func nameOf(rev string) string {
	if i := afterName.FindStringIndex(rev); i != nil {
		return rev[:i[0]]
	}
	return rev
}

// LookedFor says where a name of a commit was looked for, as a sentence
// without its full stop, for the error of a name that is none. The names of
// the refs are for the log: a report says that they are there.
func LookedFor(ctx context.Context, dir, rev string) errtext.Text {
	name := nameOf(rev)
	if name == "" || name == "HEAD" || name == "@" || wholeID.MatchString(name) || strings.ContainsRune("-^:", rune(rev[0])) {
		return errtext.Own("It was looked for as it is, and under no other name")
	}
	list := func(names []string) errtext.Text { return errtext.Aside(errtext.Plain(strings.Join(names, ", "))) }
	said := errtext.Own("It was looked for where git looks for a ref of that name").Then(list(places(name)))
	if bare(ctx, dir, name) {
		said = said.Then(errtext.Own(", as the branch of origin")).Then(list([]string{originBranch + name}))
	}
	return said.Then(errtext.Own(", and as the ID of an object"))
}

// places are where git looks for a name, in its order (gitrevisions(7)).
func places(name string) []string {
	return []string{name, "refs/" + name, "refs/tags/" + name, "refs/heads/" + name, "refs/remotes/" + name, "refs/remotes/" + name + "/HEAD"}
}

// originBranch is where the branches of the remote origin are in a clone.
const originBranch = "refs/remotes/origin/"

// bare reports whether name is the bare name of a branch: one that says
// nothing about where the branch is, and that git keeps for nothing of its
// own. Only such a name can stand for the branch of origin.
//
// A name that begins as the name of a ref in full does, or with the name of
// any remote of the clone, is for one place, and is looked for nowhere else.
// A name of capital letters, digits, "_", and "-" is one that git can keep a
// ref of its own under, beside refs/: HEAD, FETCH_HEAD, ORIG_HEAD,
// MERGE_HEAD. Whether git has one at the moment changes with what the job did
// before, so such a name is never the name of a branch here.
func bare(ctx context.Context, dir, name string) bool {
	if name == "" || rootRef.MatchString(name) || name == "origin" {
		return false
	}
	for _, prefix := range []string{"refs/", "heads/", "tags/", "remotes/", "origin/"} {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	out, err := git(ctx, dir, "remote")
	if err != nil {
		return false
	}
	for r := range strings.Lines(out) {
		if r = strings.TrimSuffix(r, "\n"); r != "" && (name == r || strings.HasPrefix(name, r+"/")) {
			return false
		}
	}
	return true
}

// ofOrigin returns the commit of the branch name of origin, or "" if the
// clone has no such branch.
func ofOrigin(ctx context.Context, dir, name string) (string, error) {
	out, err := git(ctx, dir, "for-each-ref", "--format=%(refname) %(objectname)", "--", originBranch+name)
	if err != nil {
		return "", err
	}
	// A pattern also matches what is below it, so the names are compared.
	for line := range strings.Lines(out) {
		if f := strings.Fields(line); len(f) == 2 && f[0] == originBranch+name {
			return f[1], nil
		}
	}
	return "", nil
}

var (
	wholeID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	shortID = regexp.MustCompile(`^[0-9a-f]{7,63}$`)
	// anyID is what git can take for the first digits of an ID: four or more.
	anyID = regexp.MustCompile(`^[0-9a-f]{4,64}$`)
	// rootRef is a name that git can keep a ref under outside of refs/: git
	// takes capital letters, "_", and "-" for one. Digits are refused with them.
	rootRef = regexp.MustCompile(`^[A-Z0-9_-]+$`)
	// afterName is where the name of a ref ends in main~1, main^2, main@{1}.
	afterName = regexp.MustCompile(`[~^:]|@\{`)
)

// unambiguous returns an error if the ref name can be taken for another one,
// by the places where git looks for a name (gitrevisions(7)). It returns the
// name to ask git with: name, or the whole name of the branch of a remote.
func unambiguous(ctx context.Context, dir, name string) (string, error) {
	if name == "" || name == "HEAD" || name == "@" || wholeID.MatchString(name) {
		return name, nil // git looks for these before any other ref
	}
	places := places(name)
	// A pattern also matches what is below it, so the names are compared.
	out, err := git(ctx, dir, append([]string{"for-each-ref", "--format=%(refname) %(objectname) %(*objectname)", "--"}, places...)...)
	if err != nil {
		return "", err
	}
	var refs, commits []string
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) < 2 || !slices.Contains(places, f[0]) {
			continue
		}
		refs, commits = append(refs, f[0]), append(commits, f[len(f)-1]) // of an annotated tag, what it is on
	}
	switch {
	case len(refs) == 0:
		return ofARemote(ctx, dir, name)
	case slices.Contains(refs, name):
		return name, nil // the ref of that full name, which git takes first
	}
	// A bare name is also a way to name the branch of origin. Where the clone
	// has a local branch of that name, it is that one, as git has it: it is
	// the user's own. A tag or another ref of that name on another commit
	// than the branch of origin is not clear: whoever may push a tag would
	// choose the commit.
	if !slices.Contains(refs, "refs/heads/"+name) && bare(ctx, dir, name) {
		is, err := ofOrigin(ctx, dir, name)
		if err != nil {
			return "", err
		}
		if is != "" && slices.ContainsFunc(commits, func(c string) bool { return c != is }) {
			return "", errtext.Errorf("%w: %s can be %s or the branch of origin, %s, which are different commits. Name the one that is meant in full, such as refs/remotes/origin/main",
				ErrAmbiguous, errtext.Name(name), errtext.Plain(strings.Join(refs, " or ")), errtext.Plain(originBranch+name))
		}
	}
	switch {
	case len(slices.Compact(slices.Sorted(slices.Values(commits)))) > 1:
		return "", fmt.Errorf("%w: %q can be %s, which are different commits. Name the one that is meant in full, such as refs/remotes/origin/main", ErrAmbiguous, name, strings.Join(refs, " or "))
	case shortID.MatchString(name):
		if ids, err := git(ctx, dir, "rev-parse", "--disambiguate="+name); err != nil || strings.TrimSpace(ids) != "" && !strings.HasPrefix(commits[0], name) {
			return "", errors.Join(err, fmt.Errorf("%w: %q begins the ID of an object, and %s has that name, too. Name the commit with its whole ID, or the ref in full", ErrAmbiguous, name, refs[0]))
		}
	}
	// One ref, but not the one that the name is for: a name in full that does
	// not exist, or one of a remote that was not fetched.
	meant := ""
	if strings.HasPrefix(name, "refs/") {
		meant = name
	} else if strings.HasPrefix(name, "heads/") || strings.HasPrefix(name, "tags/") || strings.HasPrefix(name, "remotes/") {
		meant = "refs/" + name // a tag that is called heads/main is not the branch
	} else if remotes, err := git(ctx, dir, "remote"); err != nil {
		return "", err
	} else {
		for r := range strings.Lines(remotes) {
			if strings.HasPrefix(name, strings.TrimSuffix(r, "\n")+"/") {
				meant = "refs/remotes/" + name
			}
		}
	}
	if meant != "" && !slices.Contains(refs, meant) {
		return "", fmt.Errorf("%w: this clone has no %s, and %q is %s here. Fetch the branch first, or name the ref in full", ErrAmbiguous, meant, name, strings.Join(refs, " and "))
	}
	return name, nil
}

// ofARemote is for a name that no ref has where git looks for it. If it is
// the bare name of a branch, and origin has a branch of that name, it returns
// the whole name of that ref: main is refs/remotes/origin/main in a clone
// without a local branch main, as the checkout of a job is one. Else it
// returns name, for git to say what it is. No other remote is looked at:
// which of them has the base branch is not for a name to say.
//
// The branch is taken only where nothing else can be meant. Git also takes a
// name for the ID of an object, by its first digits, and for other things
// that are no ref. An object comes into a clone with any commit that is
// fetched, so a change could make one that a name of a branch fits, and be the
// base. So a name that git can take for anything else is refused.
func ofARemote(ctx context.Context, dir, name string) (string, error) {
	if !bare(ctx, dir, name) {
		return name, nil
	}
	if is, err := ofOrigin(ctx, dir, name); err != nil || is == "" {
		return name, err
	}
	other := errtext.Errorf("%w: no ref of this clone is named %s, and git can take the name for something else than the branch %s: "+
		"for an object by the first digits of its ID, or for a name that is no ref. Name the branch as origin has it, such as origin/main, or the commit by its whole ID",
		ErrAmbiguous, errtext.Name(name), errtext.Plain(originBranch+name))
	if anyID.MatchString(name) {
		// Also where the digits fit more than one object, which git takes
		// for none.
		if ids, err := git(ctx, dir, "rev-parse", "--disambiguate="+name); err != nil || strings.TrimSpace(ids) != "" {
			return "", errors.Join(err, other)
		}
	}
	if is, err := git(ctx, dir, "rev-parse", "--verify", "--quiet", name); err == nil && strings.TrimSpace(is) != "" {
		return "", other
	}
	return originBranch + name, nil
}
