package tx

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/errtext"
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
	// mergeDropped: the commit contains the head commit that was applied, and
	// no commit of the base branch since the apply has its change as it was
	// applied: the pull request took it out again before it was merged, or
	// something touched the same or neighbouring lines.
	mergeDropped
	// mergeOlder: the commit is from before the base commit of the apply, and
	// does not contain the head. That merging the head changes nothing there
	// would prove nothing: a change that only removes something is without
	// effect where the thing does not exist yet.
	mergeOlder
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
// person knows. What cannot be told refuses nothing, unless Checked asks for
// that (notChecked). Checked asks two things more of a commit that has the
// change (doubtOfBase). One of them can be left without an answer, and that
// is a note in the report of a landing that goes on (undoneUntold).
//
// A repair of reconcile applied a commit of the base branch: there is no merge
// to look for. It has no retry either. What it left is found by the next
// reconcile, once it has landed (13.9).
func (opt LandOptions) check(ctx context.Context, rep *report.Report, tx registry.Tx, commit string) (refused bool, err error) {
	if tx.Kind == "repair" {
		return false, nil
	}
	// What the report has already is of another transaction, and refuses
	// nothing here (passedOver).
	before := len(rep.Findings)
	if tx.Status == registry.Partial {
		rep.Findings = append(rep.Findings, opt.unfinished(ctx, tx))
	}
	answer, why, err := opt.mergeOf(ctx, tx, commit)
	if err != nil {
		return false, fmt.Errorf("look for the change of transaction %s in the base branch: %w", tx.ID, err)
	}
	// What Checked could not tell and does not refuse, after what refuses.
	var note *report.Finding
	if opt.Checked && (answer == mergeFound || answer == mergeDropped) {
		// What the merge alone does not say: that the commit is of the base
		// branch since the apply, and for a rollback of a change that was not
		// merged, that the change did not get there since.
		found, err := opt.doubtOfBase(ctx, tx, commit)
		if err != nil {
			return false, fmt.Errorf("look whether the commit to record follows the base of transaction %s: %w", tx.ID, err)
		}
		if f := opt.doubted(ctx, tx, commit, found); f != nil && f.Blocking {
			rep.Findings = append(rep.Findings, *f)
			return true, nil
		} else if f != nil {
			note = f
		}
	}
	if answer == mergeFound || answer == mergeDropped || opt.Unmerged {
		// Before what else is said, since that is about a landing that goes on.
		if f, err := opt.elsewhere(ctx, tx, commit); err != nil {
			return false, err
		} else if f != nil {
			rep.Findings = append(rep.Findings, *f)
			return true, nil
		}
	}
	switch answer {
	case mergeUnknown:
		if opt.Checked {
			opt.plan().logf("could not check that the change of transaction %s is merged, and -checked lands only what was checked: %s", tx.ID, why)
			rep.Findings = append(rep.Findings, opt.notChecked(ctx, tx, commit, why))
			break
		}
		opt.plan().logf("could not check that the change of transaction %s is merged: %s", tx.ID, why)
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "NOT_MERGED", Message: "Whether the base branch has the change of transaction " + tx.ID + " could not be checked: " + why +
				" The landing is not refused for this: that the change is merged is for the caller to know.",
		})
	case mergeDropped:
		opt.plan().logf("the base branch contains commit %s, which transaction %s applied, and none of its commits since has that change as it was applied", tx.HeadSHA, tx.ID)
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "NOT_MERGED", Message: fmt.Sprintf("The base branch contains commit %s, which transaction %s applied, but never had its change in that form. "+
				"Mostly a later commit of the pull request, or the merge, touched the same or neighbouring lines, as with a comment beside them or a conflict resolved, and nothing is wrong. "+
				"Or it took the change out again: then the resources are not as the base branch wants them. Git cannot tell the two apart. The landing is not refused for this. "+
				"\"tfbraid reconcile\", in a checkout of the base branch, shows a difference if there is one.",
				shortSHA(tx.HeadSHA), tx.ID),
		})
	case mergeAbsent, mergeOlder:
		rep.Findings = append(rep.Findings, opt.notMerged(ctx, tx, commit, answer == mergeOlder))
	}
	if note != nil {
		rep.Findings = append(rep.Findings, *note)
	}
	for _, f := range rep.Findings[before:] {
		refused = refused || f.Blocking
	}
	return refused, nil
}

// elsewhere looks at a landing without Base whose checkout contains the
// commit that was applied. So does the checkout of the pull request, whose
// commit the base branch may never get, and once it is recorded every plan is
// refused (13.1). The default branch of origin, if the clone tracks one, says
// whether the checkout is of it. It need not be the base branch, or can be
// from before the merge, so by itself this is a warning.
//
// With Unmerged it is refused. Who gives that says that the base branch does
// not have the change, and the checkout has the very commit: it is not the
// base branch, or the option is not needed. The same goes for a checkout that
// is not in the default branch and lacks the commit: that of a pull request
// which got other commits since the apply.
func (opt LandOptions) elsewhere(ctx context.Context, tx registry.Tx, commit string) (*report.Finding, error) {
	if opt.Base != "" || commit == "" || tx.HeadSHA == tx.BaseSHA {
		return nil, nil
	}
	code, err := gitStatus(ctx, opt.Dir, "merge-base", "--is-ancestor", tx.HeadSHA, commit)
	if err != nil {
		return nil, err
	}
	contains := code == 0 // a commit that the clone lacks is in no history
	if !contains && !opt.Unmerged {
		return nil, nil
	}
	tracked, _ := config.ResolveCommit(ctx, opt.Dir, "refs/remotes/origin/HEAD")
	if tracked != "" {
		if code, err := gitStatus(ctx, opt.Dir, "merge-base", "--is-ancestor", commit, tracked); err != nil || code == 0 {
			return nil, err
		}
	}
	if !contains && tracked == "" {
		opt.plan().logf("warning: -unmerged records the commit that is checked out, %s, as one of the base branch, and nothing in this clone says whether it is. "+
			"If it is not, every plan will be refused: land again with -base, such as -base origin/main after a fetch", commit)
		return nil, nil
	}
	if !opt.Unmerged {
		if tracked != "" {
			opt.plan().logf("warning: the commit that is checked out, %s, is not in the default branch of origin as this clone has it. "+
				"If this is no checkout of the base branch, every plan will be refused: land again with -base, such as -base origin/main after a fetch", commit)
		}
		return nil, nil
	}
	why := fmt.Sprintf("contains the commit %s that was applied", shortSHA(tx.HeadSHA))
	if !contains {
		why = "is not in the default branch of origin as this clone has it"
	}
	// No command: which branch it is, only the reader knows. One that names
	// another branch would land, and have every later plan refused.
	return &report.Finding{
		Code: "NOT_MERGED", Blocking: true, NextActions: []report.Action{{Action: "fetch"}, {Action: "retry"}},
		Message: fmt.Sprintf("-unmerged says that the base branch does not have the change of transaction %s, and commit %.12s, which is checked out, "+
			"%s: this can be the checkout of the pull request. Recorded as the commit of the base branch, it would "+
			"have every later plan refused. Nothing was landed. Fetch the branch that the pull request is for and add it to the command, "+
			"as in \"tfbraid land -unmerged -base origin/BRANCH %s\" with its name for BRANCH.",
			tx.ID, commit, why, tx.ID),
	}, nil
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
			"since it has the change. "
		if opt.canRollBack(ctx, tx) {
			f.Message += "To give the change up instead, use \"tfbraid rollback -base origin/main " + tx.ID + "\". "
		}
	}
	f.Message += "If another run finds nothing left to do, or what is left is to stay undone, land with -unfinished, in a checkout of the base branch or with -base."
	return f
}

// notMerged is the finding for a commit that does not have the change of the
// transaction, which is certain, or that is older than what the transaction
// was applied on.
func (opt LandOptions) notMerged(ctx context.Context, tx registry.Tx, commit string, older bool) report.Finding {
	f := report.Finding{Code: "NOT_MERGED", Blocking: !opt.Unmerged}
	f.Message = fmt.Sprintf("The base branch does not have the change of transaction %s: commit %.12s, which this landing would record, "+
		"does not contain the commit %s that was applied, and no commit of its history since the base commit of the apply makes the same change. ",
		tx.ID, commit, shortSHA(tx.HeadSHA))
	if older {
		f.Message = fmt.Sprintf("This landing would record commit %.12s of the base branch, which is older than commit %s, the base that transaction %s was applied on: "+
			"the checkout is from before the apply, as when a job is run again. ", commit, shortSHA(tx.BaseSHA), tx.ID)
	}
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
	if older {
		f.NextActions = []report.Action{fetch, {Action: "retry"}}
		f.Message += "Fetch the base branch, and land in a checkout of it as it is now, or name it with -base, " +
			"as in \"tfbraid land -base origin/main " + tx.ID + "\"."
		return f
	}
	f.NextActions = []report.Action{fetch, {Action: "ask_human"}}
	if tx.Kind == "rollback" {
		if tx.HeadSHA != tx.BaseSHA {
			f.NextActions[1] = report.Action{Action: "repair_config", Command: pushRevert(tx.HeadSHA, tx.Reverts)}
		}
		f.Message += "It is a rollback, and that commit is the base branch as the rollback applied it. If it is on the base branch by now, " +
			"fetch and land in a checkout that has it. If not, put it there first, with a pull request or a push. "
	} else {
		// The harmless case first: it is the most common one, and nothing is
		// wrong in it.
		f.Message += "If the pull request is merged, and this checkout has the merge, a later commit of it, or whoever merged it, " +
			"has touched the same or neighbouring lines: a comment beside them, a block added to the same new file, a file renamed or formatted, a conflict resolved. " +
			"Git then cannot tell that the change is there. That is mostly harmless, and -unmerged is the way: land with it, in this checkout of the base branch or with -base, " +
			"and \"tfbraid reconcile\" shows what is left to apply, if anything is. " +
			"If this checkout does not have the merge, fetch the base branch and land in one that does. If the pull request is not merged, merge it first. "
		if opt.canRollBack(ctx, tx) {
			f.Message += "If the change is given up, \"tfbraid rollback -base origin/main " + tx.ID + "\" undoes it and ends this transaction. "
		}
		f.Message = strings.TrimSpace(f.Message)
		return f
	}
	f.Message += "If it was merged with other content than was applied, land with -unmerged; \"tfbraid reconcile\" then shows what is left to apply."
	return f
}

// notChecked is the finding for a landing with Checked for which the clone
// cannot tell whether the base branch has the change: it is refused, whatever
// the clone lacks (mergeOf lists it). The ways out are to bring what is
// missing, or the word of a person who looked, which is -unmerged.
//
// The fetch has a command where the clone lacks something that a fetch can
// bring: the history of a shallow clone, or the commit that was applied, by
// its ID. For a rollback that commit is on a branch only if someone pushed
// it, and the command fetches the branch that pushRevert names. A rollback
// that applied the base branch as it was has a commit of the base branch.
func (opt LandOptions) notChecked(ctx context.Context, tx registry.Tx, commit, why string) report.Finding {
	fetch := report.Action{Action: "fetch"}
	if commit != "" && fullSHA(tx.HeadSHA) {
		shallow, _ := git(ctx, opt.Dir, "rev-parse", "--is-shallow-repository")
		code, err := gitStatus(ctx, opt.Dir, "cat-file", "-e", tx.HeadSHA+"^{commit}")
		switch {
		case shallow == "true":
			fetch.Command = []string{"git", "fetch", "--unshallow", "origin"}
		case err == nil && code != 0 && tx.Kind == "rollback" && tx.Reverts != "" && tx.HeadSHA != tx.BaseSHA:
			// Where the push of the report of the rollback put it.
			fetch.Command = fetchCommand("origin", revertBranch(tx.Reverts))
		case err == nil && code != 0:
			fetch.Command = []string{"git", "fetch", "origin", tx.HeadSHA}
		}
	}
	f := report.Finding{Code: "NOT_MERGED", Blocking: true, NextActions: []report.Action{fetch, {Action: "retry"}, {Action: "ask_human"}}}
	f.Message = "Whether the base branch has the change of transaction " + tx.ID + " could not be checked: " + why +
		" Nothing was landed, and the transaction keeps its reservation: -checked lands only where this clone can tell. " +
		"Bring what is missing into the clone, and land again. "
	if tx.Kind == "rollback" && tx.HeadSHA != tx.BaseSHA {
		f.Message += "It is a rollback, and the commit that it applied was written where the rollback ran, on no branch: " +
			"if it was pushed to a branch, fetch that branch, and keep the branch until the rollback has landed. "
	}
	f.Message += "Or a person looks whether the base branch has the change, and lands at a machine with -unmerged and without -checked, " +
		"as in \"tfbraid land -unmerged -base origin/main " + tx.ID + "\"; \"tfbraid reconcile\" then shows a difference if there is one."
	return f
}

// baseDoubt is what Checked finds wrong with a commit that has the change of
// a transaction (doubtOfBase).
type baseDoubt int

const (
	doubtNone baseDoubt = iota
	// doubtUnknown: the clone cannot tell whether the commit follows the base
	// commit of the apply.
	doubtUnknown
	// doubtApart: the commit does not contain the base commit of the apply.
	doubtApart
	// doubtUndone: the transaction is a rollback that applied the base
	// branch as it was, and the commit has all of the change that it undid.
	doubtUndone
	// doubtUndoneUntold: such a rollback, and whether the commit has the
	// change that it undid cannot be told. It refuses nothing, and is said.
	doubtUndoneUntold
)

// baseAnswer is what doubtOfBase found. why is a sentence for the doubts that
// could not be told. fetch is the command that can bring what the clone
// lacks, if one can, and person says that nothing but a person can go on.
type baseAnswer struct {
	doubt  baseDoubt
	why    string
	fetch  []string
	person bool
}

// doubtOfBase asks, for a landing with Checked, what mergeOf does not: whether
// a commit that has the change of tx can be the base branch after the merge.
// Which branch is the base branch, the clone does not say, and nothing here
// reads the name of one. Two things can be told from the commits.
//
// The commit must contain the base commit that the transaction recorded:
// every commit of the base branch since the apply does, where that base
// commit is one of the base branch. A branch that left the base branch before
// that commit does not, and mergeOf says nothing true about it. That merging
// the head changes no file there can mean that the branch never had what the
// change removes: the commit that a rollback applied, which takes a change
// out, merges into a branch from before that change without a difference.
// Where the clone does not have the base commit, or its history is cut, this
// cannot be told.
//
// The base commit that is recorded is what the apply was given for -base. For
// a change that is stacked on the branch of another pull request, it is a
// commit of that branch. If that branch is merged with a squash or a rebase,
// the base branch never contains the commit, and the landing is refused
// although nothing is wrong: the clone cannot tell this from a branch that
// left the base branch. A person lands it at a machine, without Checked.
//
// This does not refuse the head commit of the transaction itself, or the
// branch that it was pushed to: after a fast-forward that commit is the base
// branch, and it follows the base commit either way. Who lands for a job
// names the base branch, and the action takes no other name for it
// (DESIGN.md 13.11).
//
// A rollback whose head is its base applied the base branch as it was: the
// change that it undid was not merged. If the commit to record has that
// change, it was merged since, and a plan from the base branch would write it
// again: the rollback is not what the base branch says (hasUndone). Only the
// whole change refuses. Where that cannot be told, the landing goes on with a
// note in the report: the pull request of a change that was rolled back is
// closed before its rollback lands, and that is for people to see to.
func (opt LandOptions) doubtOfBase(ctx context.Context, tx registry.Tx, commit string) (baseAnswer, error) {
	repo := opt.Dir
	if !fullSHA(tx.BaseSHA) {
		return baseAnswer{doubt: doubtUnknown, person: true,
			why: "the transaction does not say which commit of the base branch it was applied on, so nothing says whether the commit to record follows it. No fetch brings that."}, nil
	}
	if code, err := gitStatus(ctx, repo, "cat-file", "-e", tx.BaseSHA+"^{commit}"); err != nil {
		return baseAnswer{doubt: doubtUnknown}, err
	} else if code != 0 {
		return baseAnswer{doubt: doubtUnknown, fetch: []string{"git", "fetch", "origin", tx.BaseSHA},
			why: "this clone does not have the commit " + tx.BaseSHA + " that the transaction was applied on, " +
				"so it cannot tell whether the commit to record follows it. Fetch that commit by its ID, with \"git fetch origin " + tx.BaseSHA + "\". " +
				"If origin does not have it any more, as after its branch was deleted, no fetch brings it."}, nil
	}
	switch code, err := gitStatus(ctx, repo, "merge-base", "--is-ancestor", tx.BaseSHA, commit); {
	case err != nil:
		return baseAnswer{doubt: doubtUnknown}, err
	case code == 1:
		if shallow, _ := git(ctx, repo, "rev-parse", "--is-shallow-repository"); shallow != "false" {
			return baseAnswer{doubt: doubtUnknown, fetch: []string{"git", "fetch", "--unshallow", "origin"},
				why: "the history that would show whether the commit to record follows the base commit of the apply is not in this clone. " +
					"This clone is shallow. Fetch its history, with \"git fetch --unshallow origin\", or with fetch-depth: 0 for actions/checkout."}, nil
		}
		return baseAnswer{doubt: doubtApart}, nil
	case code != 0:
		return baseAnswer{doubt: doubtUnknown, person: true, why: "git could not compare the commit to record with the base commit of the apply."}, nil
	}
	if tx.Kind != "rollback" || tx.Reverts == "" || tx.HeadSHA != tx.BaseSHA {
		return baseAnswer{}, nil
	}
	has, untold, err := opt.hasUndone(ctx, tx, commit)
	switch {
	case err != nil:
		return baseAnswer{doubt: doubtUnknown}, err
	case untold != "":
		return baseAnswer{doubt: doubtUndoneUntold, why: untold}, nil
	case has:
		return baseAnswer{doubt: doubtUndone}, nil
	}
	return baseAnswer{}, nil
}

// hasUndone reports whether commit has the whole change of the transaction
// that the rollback tx undid, and the base commit of the rollback has nothing
// of it. untold is a sentence where that cannot be told, and then has is
// false.
//
// The change is what that transaction applied, as one commit on its base
// (revertTarget). Two questions are asked of a commit. Taking the change out
// of it gives other files: it has some of the change. Putting the change in
// gives the same files: it lacks none of it. The whole change is there where
// both hold, and only that refuses a landing: another commit that makes one
// of the same edits, as to one of two files, is no merge of the change.
//
// It counts only where taking the change out of the base commit of the
// rollback changes nothing, so that what the commit has came after it. A
// transaction that changed no file, as for an empty commit, has no change
// that a commit could have: the answer is no, and nothing is untold. What
// is not told: a clone or a coordinator without the commits of the change, a
// part of the change, and lines that were changed again since, for which git
// gives a conflict.
//
// Commits of the change that the clone lacks are fetched from origin by their
// ID first (fetchUndone): a squash or a rebase leaves them on no branch once
// the branch of the pull request is deleted. Only where origin does not give
// them is the clone one "without the commits of the change".
func (opt LandOptions) hasUndone(ctx context.Context, tx registry.Tx, commit string) (has bool, untold string, err error) {
	repo := opt.Dir
	reg, _, err := opt.Coordinator.Load(ctx)
	if err != nil {
		return false, "", fmt.Errorf("read the coordinator: %w", err)
	}
	undone, err := findAnywhere(ctx, opt.Coordinator, reg, tx.Reverts)
	if err != nil {
		return false, "the coordinator does not have transaction " + tx.Reverts + ", so nothing says which commits its change is of.", ctx.Err()
	}
	if !fullSHA(undone.BaseSHA) || !fullSHA(undone.HeadSHA) {
		return false, "transaction " + tx.Reverts + " does not say which commits its change is of.", nil
	}
	// One time for all that is fetched for this landing.
	bounded, cancel := context.WithTimeout(ctx, undoneFetchTime)
	defer cancel()
	if untold, err := opt.bringUndone(ctx, bounded, tx.Reverts, []string{undone.BaseSHA, undone.HeadSHA}); err != nil || untold != "" {
		return false, untold, err
	}
	// A transaction whose last attempt added nothing stands for the change of
	// an earlier one (changeOf), so the commits of those are needed as well.
	// What cannot be read here is for changeOf to say.
	if empty, err := addsNothing(ctx, repo, undone.BaseSHA, undone.HeadSHA); err == nil && empty {
		events, err := opt.Coordinator.Events(ctx, undone.ID)
		if err != nil {
			return false, "", errtext.Errorf("read the journal of transaction %s: %w", errtext.Name(undone.ID), err)
		}
		var earlier []string
		for _, e := range attemptEvents(events) {
			var a approval
			if e.Type == eventApprovalChecked && json.Unmarshal([]byte(e.IDValue), &a) == nil && fullSHA(a.Base) && fullSHA(a.Head) && a.Base != a.Head {
				earlier = append(earlier, a.Base, a.Head)
			}
		}
		if untold, err := opt.bringUndone(ctx, bounded, tx.Reverts, earlier); err != nil || untold != "" {
			return false, untold, err
		}
	}
	undone, err = changeOf(ctx, opt.Coordinator, repo, undone)
	switch {
	case ctx.Err() != nil:
		return false, "", ctx.Err()
	case errors.Is(err, errNoOwnChange):
		// It applied its base commit as it was, as for an empty commit: it
		// changed no file, so no commit can have got its change since. That
		// is an answer, and not something that could not be told.
		return false, "", nil
	case errors.Is(err, errNoChange):
		// The commits are there and were read. What they do not say is which
		// change the transaction stands for.
		return false, "transaction " + tx.Reverts + " was applied in attempts of commits that do not follow each other, so nothing says which change it stands for.", nil
	case err != nil || !fullSHA(undone.BaseSHA) || !fullSHA(undone.HeadSHA):
		return false, "git could not read the change of transaction " + tx.Reverts + " from its commits in this clone.", nil
	}
	// What it applied as a commit on its base, as revertTarget makes it: the
	// change is from that base to this commit, whatever the history is.
	applied, err := mergedTree(ctx, repo, undone.BaseSHA, undone.HeadSHA)
	if err == nil {
		applied, err = objects{repo: repo, date: "@0 +0000"}.commit(ctx, applied, "tfbraid: the configuration that transaction "+undone.ID+" applied", undone.BaseSHA)
	}
	if err != nil {
		return false, "git could not read the change of transaction " + tx.Reverts + " from its commits in this clone.", ctx.Err()
	}
	// changes: 1 if the change between two commits, made to at, gives other
	// files than at has, 0 if it gives the same, and -1 where git gives no
	// plain answer, as for a conflict.
	changes := func(at, from, to string) int {
		with, conflicts, err := mergeOnto(ctx, repo, at, from, to)
		if err != nil || len(conflicts) > 0 {
			return -1
		}
		tree, err := git(ctx, repo, "rev-parse", "--verify", at+"^{tree}")
		switch {
		case err != nil:
			return -1
		case tree == with:
			return 0
		}
		return 1
	}
	before := changes(tx.BaseSHA, applied, undone.BaseSHA)
	takenOut, putIn := changes(commit, applied, undone.BaseSHA), changes(commit, undone.BaseSHA, applied)
	if err := ctx.Err(); err != nil {
		return false, "", err
	}
	switch {
	case before != 0:
		return false, "the commit that the rollback ran on has a part of that change itself, or git gives no plain answer for it, so what the base branch got since cannot be told.", nil
	case takenOut < 0 || putIn < 0:
		return false, "git gives no plain answer for that commit: it changed the same lines as that change, in another way or again.", nil
	case takenOut == 0:
		return false, "", nil
	case putIn != 0:
		return false, "that commit has a part of that change and not all of it, as when another commit made one of the same edits. That is no merge of the change.", nil
	}
	return true, "", nil
}

// undoneFetchTime bounds the fetches of fetchUndone, all of them together. A
// landing does not wait longer for commits whose lack refuses nothing. It is a
// variable for the test.
var undoneFetchTime = 2 * time.Minute

// bringUndone sees that the clone has the commits, which are of the change
// that a rollback undid, and fetches those that it lacks (fetchUndone).
// bounded ends when the time for fetching is over. untold is a sentence where
// a commit is still missing.
func (opt LandOptions) bringUndone(ctx, bounded context.Context, reverts string, commits []string) (untold string, err error) {
	var missing []string
	for _, c := range commits {
		// An ID of the other length is a name like any other to git: a ref
		// of origin can have it, and a fetch would bring what that ref has.
		if !config.OfThisRepository(ctx, opt.Dir, c) {
			return "transaction " + reverts + " names a commit by an ID of another length than the IDs of this repository have, " +
				"so it was neither looked for nor fetched.", ctx.Err()
		}
		if has, err := hasCommit(ctx, opt.Dir, c); err != nil {
			return "", err
		} else if !has && !slices.Contains(missing, c) {
			missing = append(missing, c)
		}
	}
	if len(missing) == 0 {
		return "", nil
	}
	// After a squash or a rebase whose branch was deleted, no branch has
	// these commits, and origin can still give them by their ID.
	return opt.fetchUndone(ctx, bounded, reverts, missing)
}

// fetchUndone brings commits of the change that a rollback undid into the
// clone of a landing with Checked, from origin and by their ID. Each of
// missing is a whole ID of the length that the repository has (bringUndone).
// untold is a sentence where a commit is still missing afterwards, and says
// why.
//
// This is the one fetch of commits that tfbraid makes by itself. It is made
// because nobody else can make it in time: what is missing here refuses
// nothing, so no caller is told to fetch before the landing is done, and the
// IDs are in the coordinator, where a job does not read them. It only adds
// objects. No ref is written, no tag, no FETCH_HEAD, and nothing that the
// clone is set up to fetch along, so no name stands for another commit
// afterwards. An ID names one commit, whatever origin answers. git asks
// nothing at a terminal.
//
// The options are those of git 2.29 and newer. An older git refuses the
// fetch, and could not answer what it is for anyway: that needs git 2.40, as
// a rollback does.
//
// GitHub gives a commit by its ID while a ref has it, and the head of a pull
// request stays under refs/pull/N/head after its branch is deleted. A server
// that has the commit on no ref, or gives none by ID, refuses, and so does
// one that wants credentials which the clone does not have. A shallow clone
// is not fetched into: the commit could bring a long history along.
func (opt LandOptions) fetchUndone(ctx, bounded context.Context, reverts string, missing []string) (untold string, err error) {
	repo := opt.Dir
	const lacks = "this clone does not have the commits of that change, as after the branch of its pull request was deleted, and "
	shallow, err := git(ctx, repo, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return "", cmp.Or(ctx.Err(), err)
	}
	if shallow != "false" {
		return lacks + "they are not fetched into a shallow clone. Fetch its history, with \"git fetch --unshallow origin\", or with fetch-depth: 0 for actions/checkout.", nil
	}
	if url, _ := git(ctx, repo, "config", "--get", "remote.origin.url"); url == "" {
		return lacks + "it has no remote that is called origin to fetch them from.", ctx.Err()
	}
	args := []string{"-c", "remote.origin.followRemoteHEAD=never", "-c", "gc.auto=0", "-c", "maintenance.auto=false",
		"fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--refmap=", "--no-write-fetch-head", "origin"}
	for _, c := range missing {
		opt.plan().logf("this clone does not have commit %s of the change of transaction %s, which the rollback undid: fetching it from origin by its ID", c, reverts)
		err := fetchFrom(bounded, repo, append(slices.Clip(args), c))
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		has, herr := hasCommit(ctx, repo, c)
		switch {
		case herr != nil:
			return "", herr
		case has:
			continue
		case bounded.Err() != nil:
			opt.plan().logf("the fetch of commit %s did not end in %s and was stopped", c, undoneFetchTime)
			return lacks + "the fetch of commit " + c + " from origin by its ID did not end within the two minutes that a landing has for fetching, and was stopped.", nil
		case err != nil:
			opt.plan().logf("origin did not give commit %s: %v", c, err)
			return lacks + "origin did not give commit " + c + " by its ID, with \"git fetch origin " + c + "\": " +
				"it has the commit on no ref any more, or gives no commit by its ID, or the clone has no credentials for it, " +
				"or origin was not reached, as for a failure of the network or of DNS. What git said is in the log of this run.", nil
		}
		return lacks + "the fetch of " + c + " from origin ended well and brought no commit of that ID, so it is the ID of something else.", nil
	}
	return "", nil
}

// fetchFrom runs a fetch of git, which asks nothing at a terminal. When its
// context ends, what git started ends with it, as the program that speaks to
// the server; on Windows git alone is ended (engine.Together).
func fetchFrom(ctx context.Context, repo string, args []string) error {
	cmd := config.GitCommand(ctx, repo, args...)
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	// A process that the fetch leaves behind, such as a connection of ssh
	// that is kept, holds the pipe of standard error.
	cmd.WaitDelay = heldOutput
	end, err := engine.Together(cmd)
	if err != nil {
		return err
	}
	err = cmd.Run()
	end(ctx.Err() != nil)
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		// git can name the URL of origin, with what it holds of a credential.
		return errtext.Errorf("git fetch: %w: %s", err, errtext.Printed(withoutSecrets(strings.TrimSpace(stderr.String()))))
	}
	return nil
}

// hasCommit reports whether the clone has a commit of that ID. In a partial
// clone git would else fetch a missing one by itself, without the bound of
// fetchUndone; git before 2.45 does so all the same.
func hasCommit(ctx context.Context, repo, id string) (bool, error) {
	_, err := gitWith(ctx, repo, []string{"GIT_NO_LAZY_FETCH=1"}, "cat-file", "-e", id+"^{commit}")
	var exit *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.As(err, &exit) && exit.ExitCode() > 0:
		return false, nil
	}
	return false, err
}

// doubted is the finding of a landing with Checked for what doubtOfBase
// found, or nil. It blocks, but for doubtUndoneUntold, which is a note of a
// landing that goes on.
func (opt LandOptions) doubted(ctx context.Context, tx registry.Tx, commit string, found baseAnswer) *report.Finding {
	var f report.Finding
	switch found.doubt {
	case doubtNone:
		return nil
	case doubtUndoneUntold:
		f = opt.undoneUntold(tx, commit, found.why)
	case doubtUnknown:
		opt.plan().logf("could not check that commit %s is of the base branch since the apply of transaction %s, and -checked lands only what was checked: %s", commit, tx.ID, found.why)
		f = baseNotChecked(tx, commit, found)
	case doubtApart:
		opt.plan().logf("commit %s does not contain commit %s, the base that transaction %s was applied on: -checked does not record it", commit, tx.BaseSHA, tx.ID)
		fetch := report.Action{Action: "fetch"}
		if remote, branch := trackedBranch(ctx, opt.Dir, opt.Base); opt.Base != "" && remote != "" {
			fetch.Command = fetchCommand(remote, branch)
		}
		f = report.Finding{Code: "NOT_MERGED", Blocking: true, NextActions: []report.Action{fetch, {Action: "ask_human"}}}
		f.Message = fmt.Sprintf("Commit %.12s, which this landing would record, does not contain commit %s, the commit that transaction %s was applied on: "+
			"it is no commit of the base branch since the apply, as the commit of a branch that left the base branch before that. "+
			"That merging the change there changes no file proves nothing: a change that only takes something out changes nothing where it never was. "+
			"Nothing was landed, and the transaction keeps its reservation: -checked records only a commit that follows the base commit of the apply. "+
			"Name the base branch with -base, after a fetch. If it is the base branch, the base commit of the apply was never in it or is not any more: "+
			"the change was applied on the branch of another pull request that was merged with a squash or a rebase since, or the history of the base branch was written anew. "+
			"A person then looks whether the base branch has the change, and lands at a machine without -checked.", commit, shortSHA(tx.BaseSHA), tx.ID)
	case doubtUndone:
		opt.plan().logf("commit %s has the change of transaction %s, which the rollback %s undid: -checked does not land it", commit, tx.Reverts, tx.ID)
		f = report.Finding{Code: "NOT_MERGED", Blocking: true, NextActions: []report.Action{{Action: "ask_human"}}}
		f.Message = fmt.Sprintf("Transaction %s is a rollback of transaction %s, whose change the base branch did not have when the rollback ran, "+
			"and commit %.12s, which this landing would record, has all of that change: it was merged since. A plan from the base branch would write again what the rollback undid. "+
			"Nothing was landed, and the rollback keeps its reservation. Take the change out of the base branch, with a pull request that reverts it, "+
			"and land then. Or, if the change is wanted after all, a person lands the rollback at a machine without -checked, and \"tfbraid reconcile\" then shows what the base branch wants applied.",
			tx.ID, tx.Reverts, commit)
	}
	return &f
}

// undoneUntold is the note of a landing with Checked of a rollback that
// applied the base branch as it was, where nothing says whether the commit
// that is recorded has the change that the rollback undid (hasUndone). The
// landing is not refused for it.
func (opt LandOptions) undoneUntold(tx registry.Tx, commit, why string) report.Finding {
	opt.plan().logf("could not check whether commit %s has the change of transaction %s, which the rollback %s undid: %s "+
		"The landing is not refused for this: close the pull request of that change before its rollback lands", commit, tx.Reverts, tx.ID, why)
	return report.Finding{
		Code: "NOT_MERGED",
		Message: fmt.Sprintf("Transaction %s is a rollback of transaction %s, whose change the base branch did not have when the rollback ran. "+
			"Whether commit %.12s, which this landing records, has that change by now could not be checked: %s "+
			"The landing is not refused for this: that the pull request of that change was closed, and not merged, before its rollback landed is for people to see to. "+
			"If it was merged, a plan from the base branch writes again what the rollback undid; \"tfbraid reconcile\", in a checkout of the base branch, shows a difference if there is one.",
			tx.ID, tx.Reverts, commit, why),
	}
}

// baseNotChecked is the finding of a landing with Checked that found the
// change in the commit, and for which the clone cannot tell whether that
// commit follows the base commit of the apply (doubtOfBase). The merge was
// found, so -unmerged is no way out: the way is what the clone lacks, where a
// fetch can bring it, and else a person who lands without -checked.
func baseNotChecked(tx registry.Tx, commit string, found baseAnswer) report.Finding {
	f := report.Finding{Code: "NOT_MERGED", Blocking: true, NextActions: []report.Action{{Action: "ask_human"}}}
	f.Message = fmt.Sprintf("Commit %.12s, which this landing would record, has the change of transaction %s. Whether it is a commit of the base branch since the apply could not be checked: %s "+
		"Nothing was landed, and the transaction keeps its reservation: -checked lands only where this clone can tell. ", commit, tx.ID, found.why)
	if !found.person {
		f.NextActions = []report.Action{{Action: "fetch", Command: found.fetch}, {Action: "retry"}, {Action: "ask_human"}}
		f.Message += "Bring what is missing into the clone, and land again. Or a "
	} else {
		f.Message += "A "
	}
	f.Message += "person looks whether that commit is the base branch, and lands at a machine without -checked, as in \"tfbraid land -base origin/main " + tx.ID + "\"."
	return f
}

// notMoved is the finding of a second landing with Checked that would record
// another commit for a transaction that has landed, and for which the clone
// does not say what a first landing with Checked asks (correct).
func (opt LandOptions) notMoved(ctx context.Context, tx registry.Tx, commit, why string) report.Finding {
	fetch := report.Action{Action: "fetch"}
	if remote, branch := trackedBranch(ctx, opt.Dir, opt.Base); opt.Base != "" && remote != "" {
		fetch.Command = fetchCommand(remote, branch)
	}
	recorded := "no commit"
	if tx.LandedSHA != "" {
		recorded = "commit " + shortSHA(tx.LandedSHA)
	}
	return report.Finding{
		Code: "NOT_MERGED", Blocking: true, NextActions: []report.Action{fetch, {Action: "ask_human"}},
		Message: fmt.Sprintf("Transaction %s has landed, with %s recorded as the one of the base branch that has its change, and this run would record commit %.12s in its place: %s "+
			"The record stays as it is: -checked moves it only to a commit that a first landing with -checked would record. "+
			"Fetch the base branch and name it with -base. Or a person who knows the commit records it at a machine, with -base and without -checked.",
			tx.ID, recorded, commit, why),
	}
}

// canRollBack reports whether "tfbraid rollback" has a change of the
// transaction to take out, so that a message can offer it (changeOf).
func (opt LandOptions) canRollBack(ctx context.Context, tx registry.Tx) bool {
	_, err := changeOf(ctx, opt.Coordinator, opt.Dir, tx)
	return !errors.Is(err, errNoChange)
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
// one with the change in it. A commit from before that base is asked for the
// head commit alone (mergeOlder).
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
	const deepen = "This clone is shallow. Fetch its history, with \"git fetch --unshallow origin\", or with fetch-depth: 0 for actions/checkout."
	if code, err := gitStatus(ctx, repo, "cat-file", "-e", head+"^{commit}"); err != nil {
		return mergeUnknown, "", err
	} else if code != 0 {
		why = "this clone does not have the commit " + head + " that was applied, as when the branch of a pull request is deleted after a squash. " +
			"Fetch it before the landing, with \"git fetch origin " + head + "\" or, on GitHub, the ref refs/pull/<number>/head."
		// A rollback has no pull request. Its commit is on the branch that
		// pushRevert names, or it is a commit of the base branch.
		if tx.Kind == "rollback" && tx.Reverts != "" && tx.HeadSHA != tx.BaseSHA {
			why = "this clone does not have the commit " + head + " that was applied, and no branch that it has brought it. " +
				"The push of the report of the rollback puts it on the branch " + revertBranch(tx.Reverts) + " of origin: fetch that branch before the landing."
		} else if tx.Kind == "rollback" {
			why = "this clone does not have the commit " + head + " that was applied, which is the commit of the base branch that the rollback ran on. " +
				"Fetch the base branch before the landing."
		}
		if shallow != "false" {
			why += " " + deepen
		}
		return mergeUnknown, why, nil
	}
	if code, err := gitStatus(ctx, repo, "merge-base", "--is-ancestor", head, commit); err != nil {
		return mergeUnknown, "", err
	} else if code == 0 {
		if dropped, err := opt.dropped(ctx, tx, commit); err != nil || !dropped {
			return mergeFound, "", err
		}
		return mergeDropped, "", nil
	}
	if fullSHA(tx.BaseSHA) && commit != tx.BaseSHA {
		// Another status than 0 is no answer that it is older, as where the
		// clone does not have the base commit.
		if code, err := gitStatus(ctx, repo, "merge-base", "--is-ancestor", commit, tx.BaseSHA); err != nil {
			return mergeUnknown, "", err
		} else if code == 0 {
			return mergeOlder, "", nil
		}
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

// dropped reports whether a base branch that contains the head commit of a
// transaction never had what it changed: neither the commit nor any since the
// apply does. The merge of the head says nothing here, because git takes all
// that it contains for merged. So the change itself is what is merged, from
// the base commit of the apply to what was applied. It only makes a note, and
// where something is in doubt there is none.
func (opt LandOptions) dropped(ctx context.Context, tx registry.Tx, commit string) (bool, error) {
	repo := opt.Dir
	if shallow, _ := git(ctx, repo, "rev-parse", "--is-shallow-repository"); shallow != "false" || !fullSHA(tx.BaseSHA) {
		return false, nil
	}
	if code, err := gitStatus(ctx, repo, "merge-base", "--is-ancestor", tx.BaseSHA, commit); err != nil || code != 0 {
		return false, err
	}
	commits, whole, err := sinceApply(ctx, repo, tx.BaseSHA, commit)
	if err != nil || !whole {
		return false, err
	}
	applied, err := mergedTree(ctx, repo, tx.BaseSHA, tx.HeadSHA)
	if err == nil {
		applied, err = objects{repo: repo, date: "@0 +0000"}.commit(ctx, applied, "tfbraid: the configuration that transaction "+tx.ID+" applied", tx.BaseSHA)
	}
	for _, c := range commits {
		var tree, merged string
		var conflicts []string
		if err == nil {
			merged, conflicts, err = mergeOnto(ctx, repo, c, tx.BaseSHA, applied)
		}
		if err == nil {
			tree, err = git(ctx, repo, "rev-parse", "--verify", c+"^{tree}")
		}
		if err != nil {
			if ctx.Err() == nil {
				opt.plan().logf("could not compare what was applied with the base branch: %v", err)
			}
			return false, ctx.Err()
		}
		if len(conflicts) == 0 && merged == tree {
			return false, nil
		}
	}
	return true, nil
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
	return []string{"git", "push", "origin", commit + ":refs/heads/" + revertBranch(reverts)}
}

// revertBranch is the branch of pushRevert, named by the transaction that
// the rollback undoes.
func revertBranch(reverts string) string { return "tfbraid-rollback-" + reverts }
