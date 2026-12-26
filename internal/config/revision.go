package config

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// ErrAmbiguous says that a name stands for more than one commit, or that only
// a ref has it which is not the one that the name is for.
var ErrAmbiguous = errors.New("the name of the commit is not clear")

// ResolveCommit returns the ID of the commit that a person named, in the
// repository that dir is in. Every name of a commit goes through here.
//
// Where a short name fits more than one ref, git takes the first by a rule of
// its own and only warns. A name of a commit has to be clear here, so one that
// fits refs on different commits is refused.
func ResolveCommit(ctx context.Context, dir, rev string) (string, error) {
	// git would take a name with a dash for an option, ^ for "without this
	// commit", and : for a path, or for a search in every message.
	if rev == "" || strings.ContainsRune("-^:", rune(rev[0])) {
		return "", fmt.Errorf("%q is no name of a commit", rev)
	}
	if err := unambiguous(ctx, dir, rev); err != nil {
		return "", err
	}
	id, err := git(ctx, dir, "rev-parse", "--verify", rev+"^{commit}")
	if err != nil && !errors.Is(err, ErrNoRepository) {
		return "", fmt.Errorf("git cannot take %q for one commit of this clone: it is not there, it is no commit, or a short ID fits more than one object. "+
			"Name the commit by its whole ID, and fetch it if the clone may lack it: %w", rev, err)
	}
	return strings.TrimSuffix(id, "\n"), err
}

var (
	wholeID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	shortID = regexp.MustCompile(`^[0-9a-f]{7,63}$`)
	// afterName is where the name of a ref ends in main~1, main^2, main@{1}.
	afterName = regexp.MustCompile(`[~^:]|@\{`)
)

// unambiguous returns an error if the ref that rev begins with can be taken
// for another one, by the places where git looks for a name (gitrevisions(7)).
func unambiguous(ctx context.Context, dir, rev string) error {
	name := rev
	if i := afterName.FindStringIndex(rev); i != nil {
		name = rev[:i[0]]
	}
	if name == "" || name == "HEAD" || name == "@" || wholeID.MatchString(name) {
		return nil // git looks for these before any other ref
	}
	places := []string{name, "refs/" + name, "refs/tags/" + name, "refs/heads/" + name, "refs/remotes/" + name, "refs/remotes/" + name + "/HEAD"}
	// A pattern also matches what is below it, so the names are compared.
	out, err := git(ctx, dir, append([]string{"for-each-ref", "--format=%(refname) %(objectname) %(*objectname)", "--"}, places...)...)
	if err != nil {
		return err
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
	case len(refs) == 0, slices.Contains(refs, name):
		return nil // no ref; or the ref of that full name, which git takes first
	case len(slices.Compact(slices.Sorted(slices.Values(commits)))) > 1:
		return fmt.Errorf("%w: %q can be %s, which are different commits. Name the one that is meant in full, such as refs/remotes/origin/main", ErrAmbiguous, name, strings.Join(refs, " or "))
	case shortID.MatchString(name):
		if ids, err := git(ctx, dir, "rev-parse", "--disambiguate="+name); err != nil || strings.TrimSpace(ids) != "" && !strings.HasPrefix(commits[0], name) {
			return errors.Join(err, fmt.Errorf("%w: %q begins the ID of an object, and %s has that name, too. Name the commit with its whole ID, or the ref in full", ErrAmbiguous, name, refs[0]))
		}
	}
	// One ref, but not the one that the name is for: a name in full that does
	// not exist, or one of a remote that was not fetched.
	meant := ""
	if strings.HasPrefix(name, "refs/") {
		meant = name
	} else if remotes, err := git(ctx, dir, "remote"); err != nil {
		return err
	} else {
		for r := range strings.Lines(remotes) {
			if strings.HasPrefix(name, strings.TrimSuffix(r, "\n")+"/") {
				meant = "refs/remotes/" + name
			}
		}
	}
	if meant != "" && !slices.Contains(refs, meant) {
		return fmt.Errorf("%w: this clone has no %s, and %q is %s here. Fetch the branch first, or name the ref in full", ErrAmbiguous, meant, name, strings.Join(refs, " and "))
	}
	return nil
}
