package tx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// relation is how a base commit stands to the commit that a landing recorded.
type relation int

const (
	// within: the commit is the base commit or one of its ancestors.
	within relation = iota
	// behind: the base commit may be older than the commit. The clone has the
	// commit and the base commit is one of its ancestors, or the clone does
	// not have the commit at all. A fetch of the base branch can help.
	behind
	// apart: the clone has both, and neither contains the other. No fetch
	// brings the commit into this base: the record does not fit it.
	apart
)

// baseLacks sorts out the landings among those given whose commit the commit
// base does not contain, in the order given (DESIGN.md 13.1, "Snapshot
// order"). The base commit of a plan comes from the clone, which is as old as
// its last fetch. If it lacks the commit of a landing, it is from before that
// landing: the state has what the transaction wrote, the base configuration
// does not, and the plan would undo it.
//
// behind are those that a fetch can bring: a commit that the clone does not
// have at all, which the fetch of a base branch with it brings, too, and one
// that the base commit is an ancestor of. apart are those that no fetch
// brings: see relation.
func baseLacks(ctx context.Context, repo, base string, landings []registry.Landing) (lacksBehind, lacksApart []registry.Landing, err error) {
	known := map[string]relation{} // many landings record one commit
	shallow := ""
	for _, l := range landings {
		rel, ok := known[l.SHA]
		if !ok {
			if rel, err = relate(ctx, repo, base, l.SHA); err != nil {
				return nil, nil, err
			}
			if rel == apart {
				// A shallow clone has a part of the history only: what looks
				// apart there can be an ancestor in the whole of it.
				if shallow == "" {
					shallow, _ = git(ctx, repo, "rev-parse", "--is-shallow-repository")
				}
				if shallow != "false" {
					rel = behind
				}
			}
			known[l.SHA] = rel
		}
		switch rel {
		case behind:
			lacksBehind = append(lacksBehind, l)
		case apart:
			lacksApart = append(lacksApart, l)
		}
	}
	return lacksBehind, lacksApart, nil
}

// relate says how base stands to commit. Whatever is not a clear answer of
// git counts as behind, which refuses the plan and asks for a fetch.
func relate(ctx context.Context, repo, base, commit string) (relation, error) {
	if !fullSHA(commit) {
		// Nothing that tfbraid records. Given to git, it could be read as an
		// option or as another name.
		return behind, nil
	}
	if code, err := gitStatus(ctx, repo, "cat-file", "-e", commit+"^{commit}"); err != nil || code != 0 {
		return behind, err // the clone does not have it
	}
	if code, err := gitStatus(ctx, repo, "merge-base", "--is-ancestor", commit, base); err != nil || code == 0 {
		return within, err
	}
	switch code, err := gitStatus(ctx, repo, "merge-base", "--is-ancestor", base, commit); {
	case err != nil:
		return behind, err
	case code == 1:
		return apart, nil
	}
	return behind, nil
}

// gitStatus runs a git command that answers with its exit status. An error is
// a question that was not answered: git did not run, or was stopped.
func gitStatus(ctx context.Context, repo string, args ...string) (int, error) {
	_, err := git(ctx, repo, args...)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case errors.As(err, &exit) && exit.ExitCode() > 0:
		return exit.ExitCode(), nil
	}
	return 0, err
}

// shortSHA is a commit that was read from a store as a message has it.
func shortSHA(sha string) string {
	if !fullSHA(sha) {
		return "(recorded in another form than that of a commit)"
	}
	return sha[:12]
}

// fullSHA reports whether s is the full name of a git object, in SHA-1 or
// SHA-256.
func fullSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

// maxForgotten is how many commits the report of ForgetBase names.
const maxForgotten = 10

// forgetBaseCommand is what a person runs when a record does not fit the base
// branch and landing again cannot correct it.
var forgetBaseCommand = []string{"tfbraid", "recover", "-forget-base"}

// correctTheRecord says what a person does about a recorded commit that the
// base branch will not get. It names no transaction: the finding lists them.
const correctTheRecord = "fetch the base branch and run \"tfbraid land\" for the transaction again with -base, such as -base origin/main: " +
	"that records the commit that is named in place of this one. For a transaction that the registry has forgotten, or to drop every record at once, " +
	"a person runs \"tfbraid recover -forget-base\"; until the next landing, nothing then checks the base commit."

// checkBase checks that the commit base, which was read after the registry
// reg, is as new as the log position seq: it has to contain the commit of
// every landing up to there. It returns the findings that refuse a plan on
// it, and none for a base that is fresh enough.
//
// There are two findings at most, with one code and different ways out. One
// is for the landings that the base may only be behind: fetch. The other is
// for those whose commit and the base have gone apart, which no fetch mends:
// a person has to look.
func checkBase(ctx context.Context, repo string, base baseBranch, reg registry.Registry, seq int64) ([]report.Finding, error) {
	lacksBehind, lacksApart, err := baseLacks(ctx, repo, base.sha, reg.Landings(seq))
	if err != nil {
		return nil, err
	}
	var out []report.Finding
	if len(lacksBehind) > 0 {
		// A shallow clone can lack nothing but the history that would show
		// that the base has the commit: the finding says how to get it.
		shallow, _ := git(ctx, repo, "rev-parse", "--is-shallow-repository")
		out = append(out, staleBase(ctx, repo, base, lacksBehind, shallow == "true"))
	}
	if len(lacksApart) > 0 {
		out = append(out, baseApart(base, lacksApart))
	}
	return out, nil
}

// landed says how many transactions a finding is about, and returns the one
// that landed last.
func landed(landings []registry.Landing) (what string, newest registry.Landing) {
	what = "a transaction that has landed"
	if len(landings) > 1 {
		what = fmt.Sprintf("%d transactions that have landed", len(landings))
	}
	return what, landings[len(landings)-1]
}

func landedRefs(landings []registry.Landing) []report.TxRef {
	var out []report.TxRef
	for _, l := range landings {
		out = append(out, report.TxRef{Tx: l.TxID, Status: string(registry.Landed), PRRef: l.PRRef})
	}
	return out
}

// staleBase is the finding of a plan that was refused because its base commit
// may be older than transactions that have landed. base has the option as it
// was given: if that names a remote-tracking branch, the next action has the
// command that fetches it.
//
// The message names commits and no branch: the name of a branch is text from
// the repository (13.10). In a shallow clone the fetch is one of the whole
// history: with a part of it, the base can have the commit and not show it.
func staleBase(ctx context.Context, repo string, base baseBranch, lacking []registry.Landing, shallow bool) report.Finding {
	what, newest := landed(lacking)
	f := report.Finding{Code: "STALE_BASE", Blocking: true, ConflictsWith: landedRefs(lacking)}
	f.Message = fmt.Sprintf("The base commit %.12s is older than %s: it does not contain commit %s, which was recorded as the commit of "+
		"the base branch when the newest of them landed. The state has what they changed, and a plan on this base would undo it, "+
		"so nothing was planned. Fetch the base branch, as \"git fetch origin main\" does for origin/main, and run the command again; "+
		"in CI, run the job again. If the base branch is up to date and still lacks that commit, the record does not fit the base branch: "+
		"the landing ran in a checkout of something else, or the base branch was rewritten. Then %s", base.sha, what, shortSHA(newest.SHA), correctTheRecord)
	action := report.Action{Action: "fetch"}
	if remote, branch := trackedBranch(ctx, repo, base.name); remote != "" {
		action.Command = fetchCommand(remote, branch)
		if shallow {
			action.Command = slices.Insert(action.Command, 2, "--unshallow")
		}
	}
	if shallow {
		f.Message += " This clone is shallow: it may have the base branch as it is now and lack only the history that shows the commit. " +
			"Fetch all of it, with \"git fetch --unshallow\", or with fetch-depth: 0 for actions/checkout."
	}
	f.NextActions = []report.Action{action}
	return f
}

// baseApart is the finding of a plan that was refused because the clone has
// the commit that a landing recorded, and the base commit neither contains it
// nor is contained in it. A fetch moves the base forward and cannot bring in
// what is beside it, so the next action is a person's.
func baseApart(base baseBranch, lacking []registry.Landing) report.Finding {
	_, newest := landed(lacking)
	when := "the transaction listed here landed"
	if n := len(lacking); n > 1 {
		when = fmt.Sprintf("the newest of the %d transactions listed here landed", n)
	}
	return report.Finding{
		Code: "STALE_BASE", Blocking: true, ConflictsWith: landedRefs(lacking),
		NextActions: []report.Action{{Action: "ask_human", Command: forgetBaseCommand}},
		Message: fmt.Sprintf("Commit %s is not in the history of the base commit %.12s, although this clone has it: neither contains the other, "+
			"so a fetch does not help. It was recorded as the commit of the base branch when %s. Nothing was planned. "+
			"If the base that was given is not the base branch, or has commits of its own and lacks some of the base branch, name the base branch "+
			"or bring this one up to date with it. Otherwise the record does not fit the base branch: land was run in a checkout that was not "+
			"the base branch, or the base branch was rewritten or set back. Then %s", shortSHA(newest.SHA), base.sha, when, correctTheRecord),
	}
}

// trackedBranch returns the remote and the branch that the name ref stands
// for, if it is a remote-tracking branch such as origin/main; else "".
func trackedBranch(ctx context.Context, repo, ref string) (remote, branch string) {
	// As the commit was taken from it: a bare name can be a branch of a remote.
	ref, err := config.Revision(ctx, repo, ref)
	if err != nil {
		return "", ""
	}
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

// ForgetBaseOptions says where the records are that ForgetBase removes.
type ForgetBaseOptions struct {
	Coordinator coord.Coordinator
	Now         func() time.Time
	Log         io.Writer
}

// ForgetBase removes every commit that a landing recorded from the registry,
// with the one that stands for the landings that the registry has forgotten,
// in one swap. It is the way out when such a record does not fit the base
// branch, so that every plan is refused (STALE_BASE), and landing again
// cannot correct it. It changes nothing else: no transaction, no state, no
// resource.
//
// It is for a person. What it removes is what tells a base commit from before
// a landing from a fresh one: until the next landing records a commit, a plan
// on an old base is not refused, and can undo what landed (13.1). The report
// and the log say which records are gone.
func ForgetBase(ctx context.Context, opt ForgetBaseOptions) (report.Report, error) {
	plan := PlanOptions{Now: opt.Now, Log: opt.Log}
	rep := report.New("recover", plan.now())
	if opt.Coordinator == nil {
		return rep, errors.New("recover -forget-base needs a coordinator")
	}
	var gone []registry.Landing
	_, err := coord.Update(ctx, opt.Coordinator, func(reg registry.Registry) (registry.Registry, error) {
		reg, gone = registry.ForgetBase(reg)
		return reg, nil
	})
	if err != nil {
		return rep, err
	}
	note := report.Finding{Code: "STALE_BASE", ConflictsWith: landedRefs(gone)}
	if len(gone) == 0 {
		note.Message = "No landing has a recorded commit of the base branch: nothing was removed."
		plan.logf("no landing has a recorded commit: nothing was removed")
	} else {
		// The commits are named in full in the log, and the first few in the
		// report: they are what somebody may want to put back.
		var commits []string
		for _, l := range gone {
			plan.logf("removed the record of commit %s, of the landing of transaction %s", l.SHA, l.TxID)
			if short := shortSHA(l.SHA); !slices.Contains(commits, short) {
				commits = append(commits, short)
			}
		}
		list := strings.Join(commits[:min(len(commits), maxForgotten)], ", ")
		if more := len(commits) - maxForgotten; more > 0 {
			list += fmt.Sprintf(", and %d more that the log of this run names", more)
		}
		note.Message = fmt.Sprintf("The records of %d landings were removed, which named these commits of the base branch: %s. "+
			"Until the next landing records a commit, nothing checks that a base commit is as new as what has landed: "+
			"fetch the base branch before every plan and apply, and land the next change in a checkout of the base branch.", len(gone), list)
		plan.logf("until the next landing, nothing checks that a base commit is as new as what has landed")
	}
	rep.Findings = []report.Finding{note}
	return rep, nil
}
