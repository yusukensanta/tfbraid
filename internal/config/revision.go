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

// errNoRef says that a name is no ref of the clone and has not the form of
// an ID. Git is not asked what else such a name can be.
var errNoRef = errors.New("no ref of this clone has that name, and it has not the form of the ID of an object")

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
//
// Git is asked for the commit only with a name that Revision returns: a ref
// that the clone has, a name that git keeps for itself, or the digits of an
// ID, and behind it nothing but steps from that commit.
//
// A name of the form of a whole ID has to be that object (ErrNotThatCommit),
// with steps behind it as well.
func ResolveCommit(ctx context.Context, dir, rev string) (string, error) {
	id, another, err := resolve(ctx, dir, rev)
	if another {
		return "", errtext.Errorf("%w: %s has the form of the whole ID of a commit, and git resolves it to another object: "+
			"it is the name of a tag or a branch, or the ID of an annotated tag. Name the commit by its own ID", ErrNotThatCommit, errtext.Name(rev))
	}
	return id, err
}

// WholeID reports whether s has the form of the whole ID of an object as git
// prints it, of SHA-1 or of SHA-256. The form says nothing about what git
// takes s for (ExactCommit).
func WholeID(s string) bool { return wholeID.MatchString(s) }

// ExactCommit is the rule for a name that has to be a commit itself, as the
// head of an approval is: exact reports whether rev is the whole ID of a
// commit as git prints it, and git resolves it to that very commit. A name of
// that form that is another object, such as a tag of that name or the ID of
// an annotated tag, is not, and neither is any other name of a commit. id is
// the commit that git takes rev for, where that is known. An error is of a
// name that is resolved to nothing.
func ExactCommit(ctx context.Context, dir, rev string) (id string, exact bool, err error) {
	id, another, err := resolve(ctx, dir, rev)
	return id, err == nil && !another && id == rev, err
}

// resolve is ResolveCommit. another says that rev has the form of a whole ID
// and is not that object; id is then the commit that git takes it for, or ""
// where refs of that name do not agree on one.
func resolve(ctx context.Context, dir, rev string) (id string, another bool, err error) {
	ofAnID := WholeID(strings.ToLower(nameOf(rev))) // git reads capitals as well
	ask, err := Revision(ctx, dir, rev)
	if ofAnID && errors.Is(err, ErrAmbiguous) {
		return "", true, nil // refs have that name, or the first digits of an object are these
	}
	if err != nil && !errors.Is(err, errNoRef) {
		return "", false, err
	}
	if err == nil {
		id, err = git(ctx, dir, "rev-parse", "--verify", ask+"^{commit}")
	}
	if err != nil && !errors.Is(err, ErrNoRepository) {
		return "", false, errtext.Errorf("git cannot take %q for one commit of this clone: it is not there, it is no commit, or a short ID fits more than one object. "+
			"%s. Name the commit by its whole ID, and fetch it if the clone may lack it: %w", rev, LookedFor(ctx, dir, rev), err)
	}
	id = strings.TrimSuffix(id, "\n")
	if err != nil || !ofAnID {
		return id, false, err
	}
	// The form of an ID is not enough. In a repository of SHA-1, 64 digits
	// are a name that a tag or a branch can have, and the ID of an annotated
	// tag stands for the commit that the tag points to. With steps behind it,
	// the name is asked for alone: the steps lead on from whatever it is.
	if name := nameOf(rev); name != rev {
		is, err := git(ctx, dir, "rev-parse", "--verify", nameOf(ask))
		if err != nil {
			return "", false, err
		}
		return id, !strings.EqualFold(strings.TrimSuffix(is, "\n"), name), nil
	}
	return id, !strings.EqualFold(id, rev), nil
}

// OfThisRepository is ofThisRepository, for an ID that was read from a store.
func OfThisRepository(ctx context.Context, dir, id string) bool {
	return ofThisRepository(ctx, dir, id)
}

// ofThisRepository reports whether name is the whole ID of an object by the
// length that the IDs of this repository have. Git takes such a name for the
// object before any ref, in capitals as well. One of the other length is a
// name like any other to git: a ref can have it, and it can be the first
// digits of an ID.
func ofThisRepository(ctx context.Context, dir, name string) bool {
	if !WholeID(strings.ToLower(name)) {
		return false
	}
	length := 40
	if format, err := git(ctx, dir, "rev-parse", "--show-object-format"); err == nil && strings.TrimSpace(format) == "sha256" {
		length = 64
	}
	return len(name) == length
}

// Revision returns the name to ask git with for the commit that a person
// named: rev as it is, or, for the bare name of a branch that only origin
// has, with the whole name of that ref in its place, so that main~1 becomes
// refs/remotes/origin/main~1. A name that is not clear is an error
// (ErrAmbiguous). Whether the name is a commit at all is not asked here.
//
// A name that says where it is, as refs/remotes/origin/main, origin/main, or
// heads/main do, has to be that ref: it is returned as the whole name of the
// ref, which the clone has. A name that no ref has is returned only if git
// keeps it for itself or it has the form of an ID. Any other name is an error:
// it is not returned for git to resolve. Git is asked about one such name, and
// only to refuse it: the bare name of a branch of origin that git resolves
// without a ref (ofARemote).
//
// Behind the name only steps from its commit can follow: ~, ^, ^{...}, and
// @{...}. Behind a ref that is named in full, or that the bare name of a
// branch of origin was taken for, @{...} is an entry of the log of that ref
// by its number, and nothing that leads to another ref. Behind any other
// name, and with no name before it, as in @{-1} and @{u}, @{...} is what git
// takes it for.
func Revision(ctx context.Context, dir, rev string) (string, error) {
	// git would take a name with a dash for an option, ^ for "without this
	// commit", and : for a path, or for a search in every message.
	if rev == "" || strings.ContainsRune("-^:", rune(rev[0])) {
		return "", fmt.Errorf("%q is no name of a commit", rev)
	}
	name := nameOf(rev)
	steps := rev[len(name):]
	if !stepsOnly.MatchString(steps) {
		return "", fmt.Errorf("%q is no name of a commit: behind the name of a ref or an ID, only ~, ^, ^{...}, and @{...} can follow", rev)
	}
	whole, err := unambiguous(ctx, dir, name)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(whole, "refs/") {
		for _, at := range logEntry.FindAllStringSubmatch(steps, -1) {
			if !number.MatchString(at[1]) {
				return "", fmt.Errorf("%q is no name of a commit: behind the name of a ref in full, @{...} takes only the number of an entry of its log", rev)
			}
		}
	}
	return whole + steps, nil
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
//
// It says what unambiguous and ofARemote do. A name that says where it is
// (spelt) was looked for as that one ref. Any other was looked for in the
// places of git, as the branch of origin if it is a bare name, and as the ID
// of an object only if it is digits that git can read as one.
func LookedFor(ctx context.Context, dir, rev string) errtext.Text {
	name := nameOf(rev)
	if name == "" || name == "HEAD" || name == "@" || strings.ContainsRune("-^:", rune(rev[0])) || ofThisRepository(ctx, dir, name) {
		return errtext.Own("It was looked for as it is, and under no other name")
	}
	list := func(names ...string) errtext.Text { return errtext.Aside(errtext.Plain(strings.Join(names, ", "))) }
	if ref, err := spelt(ctx, dir, name); err == nil && ref != "" {
		return errtext.Own("It was looked for as the one ref that it spells").Then(list(ref)).Then(errtext.Own(", and nowhere else"))
	}
	more := []errtext.Text{}
	if bare(ctx, dir, name) {
		more = append(more, errtext.Own("as the branch of origin").Then(list(originBranch+name)))
	}
	if digitsOfID.MatchString(name) {
		more = append(more, errtext.Own("as the ID of an object"))
	}
	said := errtext.Own("It was looked for where git looks for a ref of that name").Then(list(places(name)...))
	for i, m := range more {
		if i == len(more)-1 {
			m = errtext.Own("and ").Then(m)
		}
		said = said.Then(errtext.Own(", ")).Then(m)
	}
	return said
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
	if name == "" || rootRef.MatchString(name) || name == "origin" || strings.HasPrefix(name, "origin/") {
		return false
	}
	if ref, err := spelt(ctx, dir, name); err != nil || ref != "" {
		return false
	}
	remotes, err := remoteNames(ctx, dir)
	return err == nil && !slices.Contains(remotes, name)
}

// spelt returns the whole name of the one ref that name stands for, if name
// says where it is: it begins as the name of a ref in full does, or with the
// name of a remote of the clone. Else it returns "". This is the one place
// that says so. Such a name is that ref and nothing else: a tag that is
// called heads/main is not the branch, and where the clone has no such ref,
// the name is no commit.
func spelt(ctx context.Context, dir, name string) (string, error) {
	switch {
	case strings.HasPrefix(name, "refs/"):
		return name, nil
	case strings.HasPrefix(name, "heads/"), strings.HasPrefix(name, "tags/"), strings.HasPrefix(name, "remotes/"):
		return "refs/" + name, nil
	}
	remotes, err := remoteNames(ctx, dir)
	if err != nil {
		return "", err
	}
	for _, r := range remotes {
		if strings.HasPrefix(name, r+"/") {
			return "refs/remotes/" + name, nil
		}
	}
	return "", nil
}

// remoteNames returns the names of the remotes of the clone.
func remoteNames(ctx context.Context, dir string) ([]string, error) {
	out, err := git(ctx, dir, "remote")
	if err != nil {
		return nil, err
	}
	var names []string
	for r := range strings.Lines(out) {
		if r = strings.TrimSuffix(r, "\n"); r != "" {
			names = append(names, r)
		}
	}
	return names, nil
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
	// anyID is what git can take for the first digits of an ID: four or more.
	anyID = regexp.MustCompile(`^[0-9a-f]{4,64}$`)
	// rootRef is a name that git can keep a ref under outside of refs/: git
	// takes capital letters, "_", and "-" for one. Digits are refused with them.
	rootRef = regexp.MustCompile(`^[A-Z0-9_-]+$`)
	// afterName is where the name of a ref ends in main~1, main^2, main@{1}.
	afterName = regexp.MustCompile(`[~^:]|@\{`)
	// stepsOnly is what can follow the name: main~2, main^, main^{commit},
	// main^{/text}, main@{1}, and several of them. Nothing else can, so that
	// no part of what was given is left for git to read in another way.
	stepsOnly = regexp.MustCompile(`^(~[0-9]*|\^[0-9]*|\^\{([a-z]*|/[^{}]*)\}|@\{[^{}]*\})*$`)
	logEntry  = regexp.MustCompile(`@\{([^{}]*)\}`)
	number    = regexp.MustCompile(`^[0-9]+$`)
	// digitsOfID is what git reads as the first digits of an ID, in capitals
	// as well.
	digitsOfID = regexp.MustCompile(`^[0-9a-fA-F]{4,64}$`)
)

// unambiguous returns an error if the ref name can be taken for another one,
// by the places where git looks for a name (gitrevisions(7)). It returns the
// name to ask git with: name, or the whole name of the branch of a remote.
func unambiguous(ctx context.Context, dir, name string) (string, error) {
	if name == "" || name == "HEAD" || name == "@" || ofThisRepository(ctx, dir, name) {
		return name, nil // git looks for these before any other ref
	}
	// What the name has to be, if it says where it is.
	meant, err := spelt(ctx, dir, name)
	if err != nil {
		return "", err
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
	case len(refs) == 0 && meant != "":
		return "", errNoRef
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
	case digitsOfID.MatchString(name):
		// Git takes the ref and says nothing. As few as four digits and
		// capitals are the first digits of an ID to it as well.
		if ids, err := git(ctx, dir, "rev-parse", "--disambiguate="+name); err != nil || strings.TrimSpace(ids) != "" && !strings.HasPrefix(commits[0], strings.ToLower(name)) {
			return "", errors.Join(err, fmt.Errorf("%w: %q begins the ID of an object, and %s has that name, too. Name the commit with its whole ID, or the ref in full", ErrAmbiguous, name, refs[0]))
		}
	}
	// A ref, but not the one that the name is for: a name in full that does
	// not exist, or one of a remote that was not fetched.
	switch {
	case meant == "":
		return name, nil
	case !slices.Contains(refs, meant):
		return "", fmt.Errorf("%w: this clone has no %s, and %q is %s here. Fetch the branch first, or name the ref in full", ErrAmbiguous, meant, name, strings.Join(refs, " and "))
	}
	return meant, nil // by its whole name, which git takes before every other
}

// ofARemote is for a name that no ref has where git looks for it. If it is
// the bare name of a branch, and origin has a branch of that name, it returns
// the whole name of that ref: main is refs/remotes/origin/main in a clone
// without a local branch main, as the checkout of a job is one. No other
// remote is looked at: which of them has the base branch is not for a name to
// say. Else it returns name, for git to say what it is, only if git keeps the
// name for itself or it has the form of an ID. Any other name that no ref has
// is no commit (errNoRef): git would read some of them as something else.
//
// The branch is taken only where nothing else can be meant. Git also takes a
// name for the ID of an object, by its first digits, and for other things
// that are no ref. An object comes into a clone with any commit that is
// fetched, so a change could make one that a name of a branch fits, and be the
// base. So a name that git can take for anything else is refused.
func ofARemote(ctx context.Context, dir, name string) (string, error) {
	asItIs := func() (string, error) {
		if name == "" || rootRef.MatchString(name) || digitsOfID.MatchString(name) {
			return name, nil
		}
		return "", errNoRef
	}
	if !bare(ctx, dir, name) {
		return asItIs()
	}
	if is, err := ofOrigin(ctx, dir, name); err != nil {
		return "", err
	} else if is == "" {
		return asItIs()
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
