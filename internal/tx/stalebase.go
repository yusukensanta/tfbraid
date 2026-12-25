package tx

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// baseLacks returns the landings among those given whose commit the commit
// base does not contain, in the order given (DESIGN.md 13.1, "Snapshot
// order"). The base commit of a plan comes from the clone, which is as old as
// its last fetch. If it lacks the commit of a landing, it is from before that
// landing: the state has what the transaction wrote, the base configuration
// does not, and the plan would undo it.
//
// A commit that the clone does not have at all is not contained: the fetch
// that brings a base branch with it brings the commit, too. That includes a
// commit beyond what a shallow clone fetched, which is the safe side.
func baseLacks(ctx context.Context, repo, base string, landings []registry.Landing) ([]registry.Landing, error) {
	var lacking []registry.Landing
	contained := map[string]bool{} // many landings record one commit
	for _, l := range landings {
		in, known := contained[l.SHA]
		if !known {
			var err error
			if in, err = contains(ctx, repo, base, l.SHA); err != nil {
				return nil, err
			}
			contained[l.SHA] = in
		}
		if !in {
			lacking = append(lacking, l)
		}
	}
	return lacking, nil
}

// contains reports whether commit is base or one of its ancestors.
func contains(ctx context.Context, repo, base, commit string) (bool, error) {
	if !fullSHA(commit) {
		// Nothing that tfbraid records. Given to git, it could be read as an
		// option or as another name.
		return false, nil
	}
	_, err := git(ctx, repo, "merge-base", "--is-ancestor", commit, base)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.As(err, &exit) && exit.ExitCode() > 0:
		// 1: not an ancestor. Any other status: git does not know the commit.
		return false, nil
	}
	return false, err // git did not run, or was killed
}

// fullSHA reports whether s is the full name of a git object, in SHA-1 or
// SHA-256.
func fullSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

// staleBase is the finding of a plan that was refused because its base commit
// is older than transactions that have landed. base has the option as it was
// given: if that names a remote-tracking branch, the next action has the
// command that fetches it.
//
// The message names commits and no branch: the name of a branch is text from
// the repository (13.10).
func staleBase(ctx context.Context, repo string, base baseBranch, lacking []registry.Landing) report.Finding {
	f := report.Finding{Code: "STALE_BASE", Blocking: true}
	for _, l := range lacking {
		f.ConflictsWith = append(f.ConflictsWith, report.TxRef{Tx: l.TxID, Status: string(registry.Landed), PRRef: l.PRRef})
	}
	newest := lacking[len(lacking)-1]
	what := "a transaction that has landed"
	if len(lacking) > 1 {
		what = fmt.Sprintf("%d transactions that have landed", len(lacking))
	}
	f.Message = fmt.Sprintf("The base commit %.12s is older than %s: it does not contain commit %.12s, which was recorded as the commit of "+
		"the base branch when the newest of them landed. The state has what they changed, and a plan on this base would undo it, "+
		"so nothing was planned. Fetch the base branch, as \"git fetch origin main\" does for origin/main, and run the command again; "+
		"in CI, run the job again. If the base branch is up to date and still lacks that commit, the landing ran in a checkout of "+
		"something else, and the base branch needs the commit.", base.sha, what, newest.SHA)
	action := report.Action{Action: "fetch"}
	if remote, branch := trackedBranch(ctx, repo, base.name); remote != "" {
		action.Command = []string{"git", "fetch", remote, "+refs/heads/" + branch + ":refs/remotes/" + remote + "/" + branch}
	}
	f.NextActions = []report.Action{action}
	return f
}

// trackedBranch returns the remote and the branch that the name ref stands
// for, if it is a remote-tracking branch such as origin/main; else "".
func trackedBranch(ctx context.Context, repo, ref string) (remote, branch string) {
	full, err := git(ctx, repo, "rev-parse", "--symbolic-full-name", "--verify", "--quiet", ref)
	name, ok := strings.CutPrefix(full, "refs/remotes/")
	if err != nil || !ok {
		return "", ""
	}
	remotes, err := git(ctx, repo, "remote")
	if err != nil {
		return "", ""
	}
	// The name of a remote can have a slash: take the one that is there.
	for r := range strings.SplitSeq(remotes, "\n") {
		if b, ok := strings.CutPrefix(name, r+"/"); ok && r != "" && b != "" && len(r) > len(remote) {
			remote, branch = r, b
		}
	}
	return remote, branch
}
