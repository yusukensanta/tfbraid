package tx

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// LandOptions says which transaction to land.
type LandOptions struct {
	// Dir is the initialized root module, checked out at the base branch after
	// the change was merged. Outputs are settled with its configuration, and
	// the commit that is checked out is recorded as the one that has the
	// change.
	Dir         string
	Engine      string
	Coordinator coord.Coordinator
	// TxID or PRRef selects the transaction.
	TxID, PRRef string
	// Base names the commit to record as the one of the base branch that has
	// the change, for a landing that does not run in a checkout of the base
	// branch. Empty records what is checked out. Outputs are settled only if
	// what is checked out has the files of that commit.
	Base string
	// SkipOutputs releases without bringing outputs up to date.
	SkipOutputs bool
	// LeaveLFS is PlanOptions.LeaveLFS, for the files of the work tree.
	LeaveLFS []string
	// Unfinished lands a PARTIAL transaction as it is, and Unmerged one whose
	// change the base branch does not have. Each is the word of a person who
	// knows it: without, the landing is refused (check).
	Unfinished, Unmerged bool
	// Checked refuses a landing for which this clone cannot tell whether the
	// base branch has the change: without it, such a landing goes on with a
	// note. It is for a caller that nobody watches, such as a job, and it is
	// refused together with Unmerged (Land).
	Checked bool
	// Actor is who runs this, for the journal of a transaction that this run
	// is about to end (recordLanding).
	Actor registry.Actor
	Now   func() time.Time
	Log   io.Writer
}

func (opt LandOptions) plan() PlanOptions { return PlanOptions{Now: opt.Now, Log: opt.Log} }

// find returns the transaction that id or pr selects: for a pull request, the
// newest one in one of the given statuses.
func find(reg registry.Registry, id, pr string, statuses ...registry.Status) (registry.Tx, error) {
	if id != "" {
		if tx, ok := reg.Find(id); ok {
			return tx, nil
		}
		return registry.Tx{}, fmt.Errorf("transaction %s: %w", id, registry.ErrNotFound)
	}
	var found registry.Tx
	for _, tx := range reg.Txs {
		if tx.PRRef == pr && pr != "" && slices.Contains(statuses, tx.Status) && tx.UpdatedAt.After(found.UpdatedAt) {
			found = tx
		}
	}
	if found.ID == "" {
		return found, fmt.Errorf("no transaction of %q to act on: %w", pr, registry.ErrNotFound)
	}
	return found, nil
}

func txReport(command string, now time.Time, tx registry.Tx) report.Report {
	rep := report.New(command, now)
	rep.BaseSHA, rep.HeadSHA, rep.Engine = tx.BaseSHA, tx.HeadSHA, tx.Engine
	rep.Transaction = &report.Transaction{
		ID: tx.ID, Kind: tx.Kind, Status: string(tx.Status), PRRef: tx.PRRef, BaseSerial: tx.BaseSerial, PlanDigest: tx.PlanDigest,
	}
	return rep
}

// Land ends a transaction after its change is merged: it brings the outputs
// that depend on its writes up to date, and releases the footprint
// (DESIGN.md 13.7). It refuses a transaction whose apply is not finished, and
// one whose change is certainly not in the base branch (check). With the release it records the commit of the base branch
// that has the change. For a transaction that has landed already, it only
// puts that record right, if this run would record another commit.
func Land(ctx context.Context, opt LandOptions) (out report.Report, _ error) {
	defer finish(&out, opt.Log)
	// One says that nothing lands unless the merge was checked, and the other
	// that it lands whatever the check says. A caller that gives both gets
	// neither: nothing guesses which of the two was meant.
	if opt.Checked && opt.Unmerged {
		return report.Report{}, errors.New("-checked and -unmerged are not for the same landing, and nothing was landed: " +
			"-checked lands only where the clone can tell that the base branch has the change, and -unmerged lands without that. Give one of them")
	}
	// The commit that is recorded is one of this repository. Without one, a
	// landing that touches no state goes on (landedCommit).
	if opt.Dir != "" {
		if _, err := config.Locate(ctx, opt.Dir); err != nil && !errors.Is(err, config.ErrNoRepository) {
			return report.Report{}, err
		}
	}
	reg, _, err := opt.Coordinator.Load(ctx)
	if err != nil {
		return report.Report{}, fmt.Errorf("read the coordinator: %w", err)
	}
	// As the next reservation will see them: an apply that fell silent is
	// QUARANTINED (DESIGN.md 13.2, "Leases").
	expired := registry.Expire(reg, opt.plan().now())
	tx, err := find(reg, opt.TxID, opt.PRRef, registry.Committed, registry.Partial, registry.Landed)
	if errors.Is(err, registry.ErrNotFound) && opt.TxID == "" {
		// The pull request has nothing that can land, and a transaction
		// whose apply was cut off: that one is the answer, and not that
		// there is none.
		if cut, none := find(expired, "", opt.PRRef, registry.Quarantined); none == nil {
			tx, err = cut, nil
		}
	}
	if errors.Is(err, registry.ErrNotFound) {
		tx, err = opt.forgotten(ctx, reg, err)
	}
	if err != nil {
		return report.Report{}, err
	}
	if now, ok := expired.Find(tx.ID); ok && now.Status == registry.Quarantined {
		tx = now
	}
	rep := txReport("land", opt.plan().now(), tx)
	if tx.Status == registry.Quarantined {
		quarantined(&rep, tx, "So nothing says whether its apply is finished, and nothing was landed.")
		return rep, nil
	}
	// Landed by its pull request, the transaction was chosen for the caller.
	// One of the same pull request whose apply was cut off was passed over.
	// It is another transaction, and it does not stop this landing: the one
	// that lands holds nothing that the other needs released, and the other
	// keeps what it holds whatever lands here (passedOver). But nobody asked
	// for it by name, and a landing that says nothing of it would leave it
	// to be found by whoever it blocks next. So the landing is done and does
	// not end ok: an apply of the pull request is cut off (attention).
	//
	// The finding stands in the report from here on, so that a landing that
	// is refused or fails names the transaction as well. Until the landing
	// is done it says that it was not: that is what is true of every way out
	// of this function but the ones through attention.
	var cut []registry.Tx
	if opt.TxID == "" {
		cut = passedOver(expired, tx)
		for _, other := range cut {
			rep.Findings = append(rep.Findings, passedOverFinding(other, tx, false))
		}
	}
	// attention is for a landing that is done, or was done before and whose
	// record stands: it ends needs_attention (exit code 4) while a
	// transaction of the pull request is passed over, and only then the
	// findings say that the landing is done. One that is refused or fails
	// ends as that, and does not come here.
	attention := func() {
		for i, other := range cut {
			// They are the first of the report, in this order.
			rep.Findings[i] = passedOverFinding(other, tx, true)
			rep.Result = report.NeedsAttention
		}
	}
	switch tx.Status {
	case registry.Landed:
		// A second run of the same job, or a record to put right.
		refused, err := opt.correct(ctx, &rep, reg, tx)
		if refused {
			rep.Result = report.Blocked
		} else if err == nil {
			attention()
		}
		return rep, err
	case registry.Committed, registry.Partial:
	default:
		return rep, fmt.Errorf("transaction %s is %s: only a committed or partial transaction can land", tx.ID, tx.Status)
	}
	// Read before the outputs are settled: the commit whose configuration
	// they are settled with, unless Base names another.
	commit, err := opt.landedCommit(ctx, tx)
	if err != nil {
		return rep, err
	}
	if commit == "" {
		opt.plan().logf("warning: %s is no checkout of a git repository, so the landing records no commit of the base branch: "+
			"a plan on a base commit from before this landing cannot be refused for it", cmpOr(opt.Dir, "the directory"))
	}
	// Before the outputs are settled: that would be with a configuration that
	// does not have the change.
	if refused, err := opt.check(ctx, &rep, tx, commit); err != nil {
		return rep, err
	} else if refused {
		rep.Result = report.Blocked
		return rep, nil
	}
	if !opt.SkipOutputs {
		apart, err := opt.apart(ctx, commit)
		if err == nil && !apart {
			// What Base names is settled with as the commit that is recorded.
			with := ""
			if opt.Base != "" {
				with = commit
			}
			err = opt.settle(ctx, tx, with)
		}
		var pointer unsupported
		if errors.As(err, &pointer) && pointer.what == pointerInTree {
			opt.plan().logf("outputs are left as they are: %v", pointer)
			rep.Findings, err = append(rep.Findings, outputsLeft()), nil
		}
		if err != nil {
			return rep, fmt.Errorf("settle outputs (-skip-outputs lands without): %w", err)
		}
		if apart {
			rep.Findings = append(rep.Findings, report.Finding{
				Code: "NOT_SETTLED",
				Message: fmt.Sprintf("The outputs were not brought up to date: the landing records commit %.12s, and another one with other files is checked out. "+
					"Settled with those, an output that was changed since would go back to its old value. "+
					"\"tfbraid reconcile\", in a checkout of the base branch, brings the outputs up to date.", commit),
			})
		}
	}
	crash("land:settled")
	// Before the transaction ends: what cannot be recorded is not done.
	if err := opt.recordLanding(ctx, tx); err != nil {
		return rep, err
	}
	_, err = coord.Update(ctx, opt.Coordinator, func(reg registry.Registry) (registry.Registry, error) {
		// It held when it was read. If it is gone, another run has landed it.
		if now, ok := reg.Find(tx.ID); !ok || now.Status == registry.Landed {
			return reg, nil
		}
		return registry.Land(reg, tx.ID, tx.Epoch, commit, opt.plan().now(), registry.DefaultOptions())
	})
	if err != nil {
		return rep, err
	}
	rep.Transaction.Status = string(registry.Landed)
	attention()
	return rep, nil
}

// passedOver returns the other transactions of the pull request of a landing
// by pull request that are QUARANTINED, the newest first. Each gets a finding
// (passedOverFinding).
//
// Transactions of one pull request block each other like any two: a
// reservation leaves out only the transaction that it continues. So the one
// that lands and a QUARANTINED one are side by side in two cases. The first
// landed before, as with "land -unmerged" to let a later commit of the pull
// request be applied: it holds nothing any more, and the apply of the later
// commit, which was cut off, can hold the same resources. Or the two hold
// different resources, where the later apply wrote nothing that the first
// holds. After the merge the landing by pull request finds the first one,
// as the newest that can land or has landed: it lands it, or only moves its
// record to the commit of the merge.
//
// Either way the landing touches nothing of the QUARANTINED one. It
// releases the footprint of its own transaction, or nothing, and the commit
// that it records says nothing of the other, which stays QUARANTINED with
// all that it holds until recover (DESIGN.md 13.2, "Leases", and 13.7). So
// refusing the landing would protect nothing. But the pull request is not
// done: the finding blocks in the sense of the result, needs_attention,
// and the landing itself went through. It comes again with every landing of
// the pull request until the transaction is recovered and lands, or is
// released: a recover that cannot settle it leaves it QUARANTINED.
func passedOver(reg registry.Registry, landing registry.Tx) []registry.Tx {
	var cut []registry.Tx
	for _, tx := range reg.Txs {
		if tx.PRRef == landing.PRRef && tx.PRRef != "" && tx.ID != landing.ID && tx.Status == registry.Quarantined {
			cut = append(cut, tx)
		}
	}
	slices.SortStableFunc(cut, func(a, b registry.Tx) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	return cut
}

// passedOverFinding is the finding of a landing by pull request for cut, a
// QUARANTINED transaction of the pull request that it passed over
// (passedOver). landing is the transaction that the landing is of, as it was
// read.
//
// done says how the landing ended, and the finding must not say more than
// that. Done, the transaction has landed, by this run or before it with a
// record that stands, and the result is needs_attention. Not done, the
// landing was refused or failed: the report has the reason in another finding
// or in its error, and its result is that of the reason. A transaction that
// had landed before stays landed then, and what was not done is this run.
func passedOverFinding(cut, landing registry.Tx, done bool) report.Finding {
	what := fmt.Sprintf("This landing is of transaction %s, and it is done. It does not touch transaction %s, which keeps what it holds, and is in the way of every change of those resources. ", landing.ID, cut.ID)
	until := "every landing of this pull request ends like this one, with the result needs_attention."
	if !done {
		what = fmt.Sprintf("This landing is of transaction %s, and it was not done: ", landing.ID)
		if landing.Status == registry.Landed {
			what = fmt.Sprintf("This landing is of transaction %s, which had landed before, and this run did not finish: ", landing.ID)
		}
		what += fmt.Sprintf("another finding of this report, or its error, says why. Transaction %s is cut off whatever becomes of this landing: "+
			"it keeps what it holds, and is in the way of every change of those resources. ", cut.ID)
		until = "no landing of this pull request ends with the result ok."
	}
	return report.Finding{
		Code: "IN_DOUBT", Blocking: true,
		ConflictsWith: []report.TxRef{{Tx: cut.ID, Status: string(registry.Quarantined), PRRef: cut.PRRef}},
		NextActions:   []report.Action{{Action: "recover", Command: recoverCommand(cut.ID)}},
		Message: fmt.Sprintf("Transaction %s of the same pull request is QUARANTINED: an apply of the pull request was cut off, and nobody knows yet what it changed. ", cut.ID) + what +
			fmt.Sprintf("\"tfbraid recover %s\" finds out what it did and brings the state up to date; then land it as well, by running this command again. "+
				"Until the transaction is recovered and has landed, or is released with \"tfbraid recover -release %s\", ", cut.ID, cut.ID) + until,
	}
}

// recordLanding adds to the journal of tx who lands it (coord.EventLandRun),
// as the last thing before the release.
//
// The event is of a run that set out to end the transaction, as the events of
// recover are: it stays where the release fails, and where another landing
// released first, so two runs can each leave one (DESIGN.md 13.3).
//
// It comes late, and not for every transaction, because of the versions that
// do not know the event and take it for one of an attempt (v0.5.0 and
// older). Their recover -state wants the kept state to be the last event, so
// a landing that fails while it settles outputs must not have written
// anything. And their show takes a journal with any event for one that an
// attempt wrote: for a repair that only read resources again, which has no
// journal, it would report writes as missing. So a journal that has no event
// of an attempt gets none here: who landed such a transaction is not on
// record.
func (opt LandOptions) recordLanding(ctx context.Context, tx registry.Tx) error {
	events, err := opt.Coordinator.Events(ctx, tx.ID)
	if err != nil {
		return fmt.Errorf("read the journal of transaction %s: %w", tx.ID, err)
	}
	if len(attemptEvents(events)) == 0 {
		return nil
	}
	if err := recordActor(ctx, opt.Coordinator, tx.ID, coord.EventLandRun, opt.Actor, opt.plan().now()); err != nil {
		return fmt.Errorf("record who lands transaction %s: %w", tx.ID, err)
	}
	return nil
}

// landedCommit returns the commit of the base branch that has the change of
// tx, for the registry to record: from then on a plan is refused on a base
// commit that does not contain it (DESIGN.md 13.1, "Snapshot order").
//
// A landing runs in a checkout of the base branch after the merge, so the
// commit is the one that is checked out, unless Base names it. Whether it has
// the change is for check to say. A repair applied a commit of
// the base branch, and without Base that is the one, wherever its landing
// runs.
//
// Without a checkout to ask it returns no commit, and the landing records
// none. A Base that names no commit is an error: who gives one wants it
// recorded.
//
// The command reads the settings of the commit that Base names before it
// lands (configure), so in a repository a name that is no commit ends there,
// with the error of the settings. The error here is what is left: for a
// directory that is in no repository, where no settings are read and the
// landing goes on to this point, and for a caller that is not the command.
// Both say where the name was looked for in the same words (config.LookedFor).
func (opt LandOptions) landedCommit(ctx context.Context, tx registry.Tx) (string, error) {
	if opt.Base != "" {
		commit, err := config.ResolveCommit(ctx, opt.Dir, opt.Base)
		if errors.Is(err, config.ErrAmbiguous) {
			return "", err
		}
		if err != nil || !fullSHA(commit) {
			return "", errtext.Errorf("-base %q names no commit in the repository of %s: the landing records the commit of the base branch "+
				"that has the change, such as origin/main after a fetch. %s", opt.Base, cmpOr(opt.Dir, "this directory"), config.LookedFor(ctx, opt.Dir, opt.Base))
		}
		return commit, nil
	}
	if tx.Kind == "repair" && fullSHA(tx.BaseSHA) {
		return tx.BaseSHA, nil
	}
	if opt.Dir == "" {
		return "", nil
	}
	commit, _ := git(ctx, opt.Dir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if !fullSHA(commit) {
		return "", nil
	}
	return commit, nil
}

// correct puts the record of a transaction that has landed right: if this
// run would record another commit of the base branch than the landing did,
// that one is recorded in its place (DESIGN.md 13.7, "Landing"). It is the
// way out for a landing that ran in a checkout that was not the base branch,
// after which every plan is refused (13.1): land again where it should have
// run, or with Base.
//
// A run in the same checkout as before changes nothing, so a job can be run
// again. A run that can read no commit changes nothing either. A transaction
// that the registry has forgotten has no record of its own to correct.
//
// The transaction has ended, so by default nothing is refused: a person who
// names a commit with Base gets it recorded. With Checked, the record moves
// only to a commit that a first landing with Checked would record: one that
// the clone can tell has the change, and that follows the base commit of the
// apply (check, doubtOfBase). Else the record stays, and the run is blocked
// with a finding in rep: a job that names an old or a wrong commit must not
// open the base branch to plans from before the change (13.1). A repair is
// not asked, as in a first landing.
func (opt LandOptions) correct(ctx context.Context, rep *report.Report, reg registry.Registry, tx registry.Tx) (refused bool, err error) {
	logf := opt.plan().logf
	if _, listed := reg.Find(tx.ID); !listed {
		if f := reg.ForgottenBase; f.TxID == tx.ID {
			logf("transaction %s landed, and the registry has forgotten it: the commit that it recorded, %s, stands for all landings up to it "+
				"and is not corrected by landing again. If no base commit can contain it, a person removes it with \"tfbraid recover -forget-base\"", tx.ID, f.SHA)
		}
		return false, nil
	}
	commit, err := opt.landedCommit(ctx, tx)
	if err != nil || commit == "" || commit == tx.LandedSHA {
		return false, err
	}
	if opt.Base == "" && tx.LandedSHA != "" {
		// Without Base, the record only moves forward, or away from a commit
		// that this history does not lead to. A checkout from before the
		// landing, or one that does not have the recorded commit at all, must
		// not put an older commit in its place: plans on a base from before
		// the change would pass again (13.1).
		rel, err := relate(ctx, opt.Dir, commit, tx.LandedSHA)
		if err != nil {
			return false, err
		}
		if rel == behind {
			logf("transaction %s keeps commit %s as the one of the base branch that has its change: this checkout is at %s, which is older, "+
				"or its clone does not have that commit. To record another commit all the same, name it with -base", tx.ID, tx.LandedSHA, commit)
			return false, nil
		}
	}
	if opt.Base == "" && !opt.Unmerged {
		// The transaction has ended, so nothing is refused. But a commit that
		// certainly lacks the change is no better record than the one that is
		// there, or none.
		answer, _, err := opt.mergeOf(ctx, tx, commit)
		if err != nil {
			return false, err
		}
		if answer == mergeAbsent || answer == mergeOlder {
			logf("transaction %s has landed, and its record stays as it is: this checkout is at %s, which does not have its change. "+
				"To record that commit all the same, name it with -base", tx.ID, commit)
			return false, nil
		}
	}
	var note *report.Finding
	if opt.Checked && tx.Kind != "repair" {
		var why string
		why, note, err = opt.unchecked(ctx, tx, commit)
		if err != nil {
			return false, err
		}
		if why != "" {
			logf("transaction %s has landed, and its record stays as it is: -checked does not record commit %s in its place", tx.ID, commit)
			rep.Findings = append(rep.Findings, opt.notMoved(ctx, tx, commit, why))
			return true, nil
		}
	}
	was, changed := tx.LandedSHA, false
	_, err = coord.Update(ctx, opt.Coordinator, func(reg registry.Registry) (registry.Registry, error) {
		// If it is gone, the registry has forgotten it since. If another run
		// has recorded this commit, there is nothing left to do.
		now, ok := reg.Find(tx.ID)
		if changed = ok && now.LandedSHA != commit; !changed {
			return reg, nil
		}
		was = now.LandedSHA
		return registry.LandedAt(reg, tx.ID, tx.Epoch, commit)
	})
	if err != nil || !changed {
		return false, err
	}
	if note != nil {
		rep.Findings = append(rep.Findings, *note)
	}
	if was == "" {
		logf("transaction %s had landed without a recorded commit of the base branch: it is now recorded with commit %s", tx.ID, commit)
	} else {
		logf("transaction %s had landed with commit %s recorded as that of the base branch: it is now recorded with commit %s", tx.ID, was, commit)
	}
	return false, nil
}

// unchecked says why a landing with Checked would not record commit for tx,
// in a sentence, or nothing if it would: what check asks of a first landing,
// for a transaction that has landed already. note is what a first landing
// would say without refusing (undoneUntold).
func (opt LandOptions) unchecked(ctx context.Context, tx registry.Tx, commit string) (why string, note *report.Finding, err error) {
	answer, why, err := opt.mergeOf(ctx, tx, commit)
	if err != nil {
		return "", nil, fmt.Errorf("look for the change of transaction %s in the base branch: %w", tx.ID, err)
	}
	switch answer {
	case mergeUnknown:
		return "whether that commit has the change could not be checked: " + why, nil, nil
	case mergeOlder:
		return "that commit is older than commit " + shortSHA(tx.BaseSHA) + ", the base that the transaction was applied on.", nil, nil
	case mergeAbsent:
		return "that commit does not have the change of the transaction.", nil, nil
	}
	found, err := opt.doubtOfBase(ctx, tx, commit)
	if err != nil {
		return "", nil, fmt.Errorf("look whether the commit to record follows the base of transaction %s: %w", tx.ID, err)
	}
	switch found.doubt {
	case doubtUnknown:
		return "whether that commit is of the base branch since the apply could not be checked: " + found.why, nil, nil
	case doubtApart:
		return "that commit does not contain commit " + shortSHA(tx.BaseSHA) + ", the commit that the transaction was applied on, " +
			"as the commit of a branch that left the base branch before that.", nil, nil
	case doubtUndone:
		return "that commit has all of the change of transaction " + tx.Reverts + ", which this rollback undid and which the base branch did not have when the rollback ran.", nil, nil
	case doubtUndoneUntold:
		f := opt.undoneUntold(tx, commit, found.why)
		return "", &f, nil
	}
	return "", nil, nil
}

// apart reports whether the checkout has other files than the commit that the
// landing records. What an output reads can be anywhere in the repository, as
// in a local module or a file that it reads, so all of it counts.
func (opt LandOptions) apart(ctx context.Context, commit string) (bool, error) {
	if commit == "" {
		return false, nil // nothing to compare with; settling says what is wrong
	}
	recorded, err := git(ctx, opt.Dir, "rev-parse", "--verify", commit+"^{tree}")
	if err != nil {
		return false, err
	}
	here, err := git(ctx, opt.Dir, "rev-parse", "--verify", "HEAD^{tree}")
	return here != recorded, err
}

// landedWindow is how far back a landing by pull request looks in the history.
// It covers a job that is run again, and keeps the landing of a pull request
// without a transaction from reading all that ever was.
const landedWindow = 30 * 24 * time.Hour

// forgotten finds the transaction to land when the registry does not have it,
// which is the case for one that landed long ago: a second run of the same job
// then finds that there is nothing to do, as it does right after the first.
// notFound is what to return if there is none.
func (opt LandOptions) forgotten(ctx context.Context, reg registry.Registry, notFound error) (registry.Tx, error) {
	if opt.TxID != "" {
		return findAnywhere(ctx, opt.Coordinator, reg, opt.TxID)
	}
	if reg.Floor == 0 {
		return registry.Tx{}, notFound // nothing was ever forgotten
	}
	txs, err := opt.Coordinator.Transactions(ctx, opt.plan().now().Add(-landedWindow))
	if err != nil {
		return registry.Tx{}, fmt.Errorf("read the history of the coordinator: %w", err)
	}
	tx, err := find(registry.Registry{Txs: txs}, "", opt.PRRef, registry.Landed)
	if err != nil {
		return tx, fmt.Errorf("%w. None holds anything, and none landed in the last %d days: "+
			"if its change was applied and landed before that, nothing is left to do", notFound, landedWindow/(24*time.Hour))
	}
	return tx, nil
}

// settle applies a plan that changes outputs only. Two transactions that ran
// in parallel each left the outputs as they were; whoever lands when all
// inputs of an output are applied writes it.
//
// It writes the shared state through the backend of the work tree, which has
// to be that of the commit to land with: Base, or what is checked out. The
// commits of the transaction do not count. A clone that lands need not have
// them, and the state can have been moved since they were applied. It must
// be the state that the transaction was planned on, by its lineage.
func (opt LandOptions) settle(ctx context.Context, tx registry.Tx, with string) error {
	written := writtenAddresses(tx)
	if len(written) == 0 {
		return nil
	}
	at, err := config.Locate(ctx, opt.Dir)
	if err != nil {
		return err
	}
	shared, err := engine.Open(ctx, opt.Engine, opt.Dir)
	if err != nil {
		return err
	}
	tree := workTree{repo: at.Repo, rootDir: at.Dir, tofu: shared.Kind == engine.OpenTofu, logf: opt.plan().logf}
	// With what Base names, by the ID that is recorded: the name is not read
	// a second time. Else with what is checked out.
	if with == "" {
		if with, err = config.ResolveCommit(ctx, opt.Dir, "HEAD"); err != nil {
			return err
		}
	}
	if err := tree.hasCommit(ctx, with, opt.Dir, tx.Inputs); err != nil {
		return err
	}
	current, err := pullState(ctx, shared)
	if err != nil {
		return err
	}
	lineage, err := lineageOf(current)
	if err != nil {
		return err
	}
	if err := checkLineage(registry.Registry{Txs: []registry.Tx{tx}}, lineage); err != nil {
		return err
	}
	return opt.settleOutputs(ctx, written)
}

// settleOutputs brings the outputs that read the written addresses up to
// date, if no resource has to change for it. Reconcile calls it, too, with
// the addresses that it compared (DESIGN.md 13.9).
func (opt LandOptions) settleOutputs(ctx context.Context, written []string) error {
	logf := opt.plan().logf
	if len(written) == 0 {
		return nil
	}
	at, err := config.Locate(ctx, opt.Dir)
	if err != nil {
		return err
	}
	shared, err := engine.Open(ctx, opt.Engine, opt.Dir)
	if err != nil {
		return err
	}
	cfg, err := discover.LoadWorkTree(at.Repo, at.Dir, shared.Kind == engine.OpenTofu)
	if err != nil {
		return err
	}
	current, err := pullState(ctx, shared)
	if err != nil {
		return err
	}
	instances, err := state.Addresses(current)
	if err != nil {
		return err
	}
	targets, err := discover.OutputTargets(cfg, instances, written)
	if err != nil || len(targets) == 0 {
		return err
	}
	if err := wholeWorkTree(ctx, at.Repo, cfg, opt.LeaveLFS); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "tfbraid-")
	if err != nil {
		return err
	}
	defer removeWorkspace(tmp, logf)
	file := filepath.Join(tmp, "settle.plan")
	plan, err := planAndShow(ctx, shared, file, engine.PlanOptions{Targets: targets})
	if err != nil {
		return notInstalled(shared, current, err)
	}
	for _, rc := range plan.ResourceChanges {
		if rc.Mode == tfjson.ManagedResourceMode && !rc.Change.Actions.NoOp() {
			// Its transaction is still under way, or its change is not merged
			// yet. That transaction settles the outputs when it lands.
			logf("outputs are left as they are: %s is not applied yet", rc.Address)
			return nil
		}
	}
	changed := false
	for _, c := range plan.OutputChanges {
		changed = changed || !c.Actions.NoOp()
	}
	if !changed {
		return nil
	}
	logf("bringing outputs up to date")
	return shared.Apply(ctx, file, nil)
}

// outputsLeft is the note that outputs were not settled because of a pointer
// (wholeWorkTree). The log names the file.
func outputsLeft() report.Finding {
	return report.Finding{
		Code: "NOT_SETTLED",
		Message: "The outputs were not brought up to date: a file of Git LFS is only a pointer in the work tree, " +
			"and an output could get a value of that. The log of this run names the file. " + pointerInTreeFix,
	}
}

// Status lists the transactions that hold or wait for a footprint.
func Status(ctx context.Context, c coord.Coordinator, strict bool, now time.Time) (out report.Report, _ error) {
	defer finish(&out, nil) // it has no log, and makes no finding that blocks
	rep := report.New("status", now)
	reg, _, err := c.Load(ctx)
	if err != nil {
		return rep, fmt.Errorf("read the coordinator: %w", err)
	}
	reg = registry.Expire(reg, now) // as the next reservation would see it
	if err := noteMode(&rep, reg, strict); err != nil {
		return rep, err
	}
	rep.Transactions = []report.TxInfo{}
	for _, tx := range reg.Txs {
		if tx.Status.Holds() {
			rep.Transactions = append(rep.Transactions, report.TxInfo{
				ID: tx.ID, Kind: tx.Kind, Status: string(tx.Status), PRRef: tx.PRRef, Actor: tx.Actor.Kind + ":" + tx.Actor.Name,
				Since: tx.CreatedAt, Writes: writtenAddresses(tx),
			})
		}
	}
	for _, t := range reg.Tickets {
		rep.Transactions = append(rep.Transactions, report.TxInfo{ID: t.TxID, Status: "WAITING", PRRef: t.PRRef, Since: t.Since})
	}
	slices.SortFunc(rep.Transactions, func(a, b report.TxInfo) int { return cmp.Compare(a.ID, b.ID) })
	return rep, nil
}
