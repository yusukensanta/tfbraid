package tx

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// mergeAnswer is what a clone says about whether a base branch has the change
// of a transaction.
type mergeAnswer int

const (
	// mergeUnknown: the clone lacks something that an answer needs. It is
	// never read as "not merged".
	mergeUnknown mergeAnswer = iota
	mergeFound
	// mergeAbsent: the clone has all that the question needs, and no commit
	// that was looked at has the change.
	mergeAbsent
)

// maxMergeSearch is how many commits of the base branch are searched for the
// change of a transaction. Each costs a merge in memory. A landing follows
// its merge, and a merge its apply, so the change is near the first of them.
const maxMergeSearch = 500

// check asks what a landing needs beside a transaction that can land: that
// its apply is finished, and that the commit of the base branch that will be
// recorded has its change (DESIGN.md 13.7, "Landing"). It adds what it found
// to the report, and refuses the landing unless the options say that the
// person knows. What cannot be told refuses nothing.
//
// A repair of reconcile applied a commit of the base branch: there is no merge
// to look for. It has no retry either. What it left is found by the next
// reconcile, once it has landed (13.9).
func (opt LandOptions) check(ctx context.Context, rep *report.Report, tx registry.Tx, commit string) (refused bool, err error) {
	if tx.Kind == "repair" {
		return false, nil
	}
	if tx.Status == registry.Partial {
		rep.Findings = append(rep.Findings, opt.unfinished(ctx, tx))
	}
	answer, why, err := opt.mergeOf(ctx, tx, commit)
	if err != nil {
		return false, fmt.Errorf("look for the change of transaction %s in the base branch: %w", tx.ID, err)
	}
	switch answer {
	case mergeUnknown:
		opt.plan().logf("could not check that the change of transaction %s is merged: %s", tx.ID, why)
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "NOT_MERGED", Message: "Whether the base branch has the change of transaction " + tx.ID + " could not be checked: " + why +
				" The landing is not refused for this: that the change is merged is for the caller to know.",
		})
	case mergeAbsent:
		rep.Findings = append(rep.Findings, opt.notMerged(ctx, tx, commit))
	}
	for _, f := range rep.Findings {
		refused = refused || f.Blocking
	}
	return refused, nil
}

// unfinished is the finding for a transaction that is PARTIAL: with it, the
// landing is refused, or done on the word of a person.
func (opt LandOptions) unfinished(ctx context.Context, tx registry.Tx) report.Finding {
	f := report.Finding{Code: "PARTIAL_APPLY", Blocking: !opt.Unfinished}
	writes, err := opt.Coordinator.Writes(ctx, tx.ID)
	if err != nil {
		// The list only helps: the status alone says that something is left.
		opt.plan().logf("warning: could not read what transaction %s left undone: %v", tx.ID, err)
	}
	for _, w := range writes {
		if w.Outcome != "applied" {
			f.Addresses = append(f.Addresses, w.Address)
		}
	}
	slices.Sort(f.Addresses)
	f.Message = "Transaction " + tx.ID + " is PARTIAL: its apply did not finish. "
	if len(f.Addresses) > 0 {
		f.Message += "The log has no completed write for the resources listed here. "
	}
	if opt.Unfinished {
		opt.plan().logf("landing transaction %s although its apply is not finished: -unfinished", tx.ID)
		f.Message += "It is landed as it is, because -unfinished was given: nothing holds or continues what is left. " +
			"\"tfbraid reconcile\", in a checkout of the base branch, shows what differs from it."
		return f
	}
	f.Message += "Nothing was landed, and it keeps its reservation. "
	if tx.Kind == "rollback" {
		f.NextActions = []report.Action{{Action: "retry", Command: []string{"tfbraid", "rollback", tx.Reverts}}}
		f.Message += "Run the rollback of transaction " + tx.Reverts + " again: it goes on with this one. Then land it. "
	} else {
		f.NextActions = []report.Action{{Action: "retry", Command: []string{"tfbraid", "apply", "-tx", tx.ID}}}
		f.Message += "Apply it again with -tx, then land it. That works after the merge as well: fetch the base branch, and name it for both -base and -head, " +
			"since it has the change. To give the change up instead, use \"tfbraid rollback " + tx.ID + "\". "
	}
	f.Message += "If another run finds nothing left to do, or what is left is to stay undone, land with -unfinished."
	return f
}

// notMerged is the finding for a commit that does not have the change of the
// transaction, which is certain.
func (opt LandOptions) notMerged(ctx context.Context, tx registry.Tx, commit string) report.Finding {
	f := report.Finding{Code: "NOT_MERGED", Blocking: !opt.Unmerged}
	f.Message = fmt.Sprintf("The base branch does not have the change of transaction %s: commit %.12s, which this landing would record, "+
		"does not contain the commit %.12s that was applied, and no commit of its history since the base commit of the apply makes the same change. ",
		tx.ID, commit, tx.HeadSHA)
	if opt.Unmerged {
		opt.plan().logf("landing transaction %s although commit %s does not have its change: -unmerged", tx.ID, commit)
		f.Message += "It is landed all the same, because -unmerged was given: nothing holds what it wrote any more, " +
			"and a plan from the base branch can undo it."
		return f
	}
	f.Message += "Nothing was landed, and the transaction keeps its reservation: without it, a plan from the base branch could undo the change. "
	fetch := report.Action{Action: "fetch"}
	if remote, branch := trackedBranch(ctx, opt.Dir, opt.Base); opt.Base != "" && remote != "" {
		fetch.Command = fetchCommand(remote, branch)
	}
	f.NextActions = []report.Action{fetch, {Action: "ask_human"}}
	if tx.Kind == "rollback" {
		if tx.HeadSHA != tx.BaseSHA {
			f.NextActions[1] = report.Action{Action: "repair_config", Command: pushRevert(tx.HeadSHA, tx.Reverts)}
		}
		f.Message += "It is a rollback, and that commit is the base branch as the rollback applied it. If it is on the base branch by now, " +
			"fetch and land in a checkout that has it. If not, put it there first, with a pull request or a push. "
	} else {
		f.Message += "If the pull request is merged, fetch the base branch and land in a checkout that has the merge. If it is not, merge it first. " +
			"If the change is given up, \"tfbraid rollback " + tx.ID + "\" undoes it and ends this transaction. "
	}
	f.Message += "If it was merged with other content than was applied, land with -unmerged; \"tfbraid reconcile\" then shows what is left to apply."
	return f
}

// mergeOf asks git whether the base branch at commit has the change of a
// transaction. No hosting service is asked, and no message of a commit or name
// of a branch is read. The change is there if
//   - commit contains the head commit that was applied, as after a merge
//     commit or a fast-forward;
//   - or merging that head into commit changes no file, as after a squash or a
//     rebase (13.1, "A head that the base has already");
//   - or that holds for an earlier commit of the base branch. Later commits
//     may have changed the same lines, and the merge with the newest one then
//     changes files or conflicts, although the change was merged.
//
// The earlier commits are those of the first-parent history from the base
// commit of the apply on. That commit counts, too: a retry after the merge has
// one with the change in it.
//
// For mergeUnknown, why says what the clone lacks and what would bring it, in
// full sentences without a name from the repository.
func (opt LandOptions) mergeOf(ctx context.Context, tx registry.Tx, commit string) (answer mergeAnswer, why string, err error) {
	repo, head := opt.Dir, tx.HeadSHA
	if commit == "" {
		return mergeUnknown, "there is no commit of the base branch to look at. Land in a git checkout of the base branch.", nil
	}
	if !fullSHA(head) {
		return mergeUnknown, "the transaction does not say which commit it applied.", nil
	}
	shallow, _ := git(ctx, repo, "rev-parse", "--is-shallow-repository")
	const deepen = "This clone is shallow. Fetch its history, with \"git fetch --unshallow\", or with fetch-depth: 0 for actions/checkout."
	if code, err := gitStatus(ctx, repo, "cat-file", "-e", head+"^{commit}"); err != nil {
		return mergeUnknown, "", err
	} else if code != 0 {
		why = "this clone does not have the commit " + head + " that was applied, as when the branch of a pull request is deleted after a squash. " +
			"Fetch it before the landing, with \"git fetch origin " + head + "\" or, on GitHub, the ref refs/pull/<number>/head."
		if shallow != "false" {
			why += " " + deepen
		}
		return mergeUnknown, why, nil
	}
	if code, err := gitStatus(ctx, repo, "merge-base", "--is-ancestor", head, commit); err != nil || code == 0 {
		return mergeFound, "", err
	}
	commits, whole, err := sinceApply(ctx, repo, tx.BaseSHA, commit)
	if err != nil {
		return mergeUnknown, "", err
	}
	unread := false
	for _, c := range commits {
		has, err := makesNoChange(ctx, repo, c, head)
		switch {
		case ctx.Err() != nil:
			return mergeUnknown, "", ctx.Err()
		case err != nil:
			// Such as objects that a partial clone lacks, or histories that
			// have no common commit in this clone: no answer about this one.
			if !unread { // one is enough: they mostly have one cause
				opt.plan().logf("could not compare commit %s with the change: %v", c, err)
			}
			unread = true
		case has:
			return mergeFound, "", nil
		}
	}
	switch {
	case shallow != "false":
		return mergeUnknown, "the history that would show it is not in this clone. " + deepen, nil
	case !whole && len(commits) > maxMergeSearch:
		return mergeUnknown, fmt.Sprintf("it is not in the first %d commits of the base branch since the apply, and the later ones were not searched.", maxMergeSearch), nil
	case !whole:
		return mergeUnknown, "this clone does not have the base commit of the apply, so its history since then cannot be searched. Fetch the base branch.", nil
	case unread:
		return mergeUnknown, "git could not compare every commit of the base branch with the change. The log of this run says why.", nil
	}
	return mergeAbsent, "", nil
}

// sinceApply lists the commits that can have the change of an apply on the
// commit base: commit itself first, then base if commit contains it, and what
// followed on the first-parent history up to commit, the oldest first. whole
// is false if there are others: beyond the bound, or because the clone does
// not have base.
func sinceApply(ctx context.Context, repo, base, commit string) (commits []string, whole bool, err error) {
	commits = []string{commit}
	if !fullSHA(base) {
		return commits, false, nil
	}
	if code, err := gitStatus(ctx, repo, "cat-file", "-e", base+"^{commit}"); err != nil || code != 0 {
		return commits, false, err
	}
	if code, err := gitStatus(ctx, repo, "merge-base", "--is-ancestor", base, commit); err != nil {
		return commits, false, err
	} else if code == 0 && base != commit {
		commits = append(commits, base)
	}
	out, err := git(ctx, repo, "rev-list", "--first-parent", "--reverse", commit, "^"+base)
	if err != nil {
		return commits, false, err
	}
	for c := range strings.SplitSeq(out, "\n") {
		if c != "" && c != commit {
			commits = append(commits, c)
		}
	}
	if len(commits) > maxMergeSearch+1 {
		return commits[:maxMergeSearch+1], false, nil
	}
	return commits, true, nil
}

// makesNoChange reports whether merging head into commit gives the tree of
// commit: commit has all that head adds.
func makesNoChange(ctx context.Context, repo, commit, head string) (bool, error) {
	merged, err := mergedTree(ctx, repo, commit, head)
	if errors.Is(err, errMergeConflict) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	tree, err := git(ctx, repo, "rev-parse", "--verify", commit+"^{tree}")
	return err == nil && tree == merged, err
}

// fetchCommand brings a branch of a remote up to date in the clone.
func fetchCommand(remote, branch string) []string {
	return []string{"git", "fetch", remote, "+refs/heads/" + branch + ":refs/remotes/" + remote + "/" + branch}
}

// pushRevert puts the commit that a rollback applied on a branch of its own,
// for a pull request into the base branch.
func pushRevert(commit, reverts string) []string {
	return []string{"git", "push", "origin", commit + ":refs/heads/tfbraid-rollback-" + reverts}
}
