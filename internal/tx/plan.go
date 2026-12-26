// Package tx runs the steps of a transaction (DESIGN.md 3.0).
package tx

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tfjson "github.com/hashicorp/terraform-json"
	"golang.org/x/sync/errgroup"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/logline"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// PlanOptions says what to plan.
type PlanOptions struct {
	// Dir is the root module, in a git work tree. Its backend must be
	// initialized: the state is read through it.
	Dir string
	// Base and Head are commits. The plan is for Head merged into Base, compared
	// with Base. Both are resolved in the clone, which nothing fetches: a Base
	// that is older than a transaction that has landed is refused (STALE_BASE).
	// A Head that Base has already, as after the merge of the pull request,
	// leaves nothing to compare. Unless a transaction of PRRef applied it,
	// the plan of Base on the state decides: if that changes something, an
	// apply is refused and a plan has a note (MERGED_NOT_APPLIED).
	Base, Head string
	// Engine is the terraform or tofu binary.
	Engine string
	PRRef  string
	// Inputs are files or directories of the root module that git does not
	// track and that the plan needs, such as an ignored terraform.tfvars. They
	// are copied from the work tree into the private workspaces of base and
	// head alike, so a change to one is never taken for the change of Head.
	// The transaction records the paths.
	Inputs []string
	// DefaultInputs says that Inputs holds only what .tfbraid/config.yaml
	// lists, and nobody named inputs for this run. A PARTIAL transaction that
	// is continued is then planned with the inputs that it recorded.
	DefaultInputs bool
	// Coordinator is asked which transactions are in the way. Nil plans without
	// a forecast.
	Coordinator coord.Coordinator
	Now         func() time.Time
	// Log receives progress messages and warnings.
	Log io.Writer

	// retry is the ID of the PARTIAL transaction that an apply was told to
	// continue. Without it, the PARTIAL transaction of PRRef is the one.
	retry string
	// branch is the commit of the base branch that the plan is of, and the
	// name that it was given by, where Base is not that commit: a rollback
	// plans commits that it made for the plan, and Base can be the
	// configuration with the change (DESIGN.md 13.8). The check that the base
	// branch is as new as the log goes by this commit (13.1).
	branch baseBranch
	// exactHead says that Head is the approval of one commit, and has to be
	// the ID that git resolves it to (ApplyOptions.RefuseHead).
	exactHead bool
	// repair are the addresses that reconcile applies the base branch to
	// (DESIGN.md 13.9, step 4). Base and Head are then the same commit, and
	// the plans of both change these addresses alike: they belong to the
	// transaction all the same, as what an earlier attempt wrote belongs to a
	// retry, and the transaction is of kind repair.
	repair []string
}

// baseBranch is a commit of the base branch, and how the user named it.
type baseBranch struct{ name, sha string }

// Plan computes what a change would write, what its plan depends on, and
// whether another transaction is in the way. It reserves nothing and changes
// nothing outside a temporary directory.
func Plan(ctx context.Context, opt PlanOptions) (report.Report, error) {
	// The state holds secrets: keep it in a directory of our own and delete it.
	tmp, err := os.MkdirTemp("", "tfbraid-")
	if err != nil {
		return report.Report{}, err
	}
	defer removeWorkspace(tmp, opt.logf)
	p, err := prepare(ctx, opt, tmp, "plan")
	if err != nil || p.rep.Result != report.OK || opt.Coordinator == nil || len(p.found.Claims) == 0 {
		return p.rep, err
	}
	rep, tx := p.rep, p.tx(opt, newID(opt.now()))
	key, err := opt.Coordinator.DigestKey(ctx)
	switch {
	case errors.Is(err, coord.ErrReadOnly):
		opt.logf("warning: the plan has no digest to approve: the coordinator has no digest key yet, and this role may not create it. " +
			"Run tfbraid once with a role that may write to the coordinator")
	case err != nil:
		return rep, fmt.Errorf("read the coordinator: %w", err)
	default:
		tx.PlanDigest = planDigest(key, p.found.Writes, p.bound)
		rep.Transaction = &report.Transaction{
			ID: tx.ID, Kind: tx.Kind, Status: "PLANNED", PRRef: tx.PRRef, BaseSerial: tx.BaseSerial, PlanDigest: tx.PlanDigest,
		}
		// What an approval of this plan is passed on as: the digest, and the
		// commit that it is the digest of.
		rep.ApplyCommand = []string{"tfbraid", "apply", "-head", rep.HeadSHA, "-digest", tx.PlanDigest}
	}
	reg, _, err := opt.Coordinator.Load(ctx)
	if err != nil {
		return rep, fmt.Errorf("read the coordinator: %w", err)
	}
	decision, err := opt.wouldReserve(reg, tx, p.continues)
	if err != nil {
		return rep, err
	}
	if decision.Outcome != registry.Granted {
		rep.Result = report.Blocked
		rep.Findings = append(rep.Findings, forecast(decision, rep.Writes, p.shown)...)
	}
	return rep, nil
}

// wouldReserve asks what an apply of the change would be told when it
// reserves tx. Reserve is a pure function, and the registry that it returns is
// dropped: this only asks.
//
// An apply of a pull request that has a PARTIAL transaction goes on with that
// one, under its ID, and so does the question (DESIGN.md 13.7, "Retry"). The
// transaction is then the change's own and not in its way, and the footprint
// that it kept from its earlier attempt is asked for with the new one, as the
// retry will ask. Under an ID of its own, the plan of every retry would be
// blocked by the transaction that the retry continues. Whatever else holds or
// waits for something of either footprint is in the way as before.
//
// continues is the attempt that the plan was made after. If the transaction
// has been through another one since, the answer is that the plan is stale,
// as the apply would be told.
func (opt PlanOptions) wouldReserve(reg registry.Registry, tx registry.Tx, continues attemptOf) (registry.Decision, error) {
	if id := partialOf(reg, tx.PRRef); id != "" {
		tx.ID = id
	}
	_, decision, err := registry.Reserve(reg, continues.retryOf(tx), false, opt.now(), registry.DefaultOptions())
	return decision, err
}

// partialOf returns the ID of the PARTIAL transaction of a pull request, or
// "". It is the one that an apply of the pull request continues by itself
// (ApplyOptions.attempt), which is the newest if there are several.
func partialOf(reg registry.Registry, pr string) string {
	id := ""
	for _, old := range reg.Txs {
		if pr != "" && old.PRRef == pr && old.Status == registry.Partial {
			id = old.ID
		}
	}
	return id
}

func (opt PlanOptions) now() time.Time {
	if opt.Now != nil {
		return opt.Now()
	}
	return time.Now()
}

// A message is one line that begins with "tfbraid: ". What an engine printed
// comes in an error, and its lines follow behind a mark of their own; a name
// that a change chose stays on the line (package logline).
func (opt PlanOptions) logf(format string, args ...any) {
	if opt.Log != nil {
		logline.Printf(opt.Log, "tfbraid: ", format, args...)
	}
}

// prepared is a change that is planned and ready to be reserved and applied.
type prepared struct {
	rep report.Report // Result is not OK if the change cannot go on
	// shown is how the keys of rep were written.
	shown verify.Shown
	found discover.Result
	// shared runs in the user's directory, with the real backend; head in the
	// private workspace, whose state file is headState.
	shared, head *engine.Dir
	headState    string
	private      []byte // what headState had when the apply began
	planFile     string // the saved plan; empty if there is nothing to apply
	snapshot     []byte // the shared state that the plan started from
	serial       int64
	lineage      string
	seq          int64 // log position read before the snapshot
	// policy is what holds for resource types: the built-in rules and those
	// of the repository at the base commit.
	policy *verify.Policy
	// earlier are the addresses that an earlier attempt of the transaction
	// wrote or was about to write, if this plan is for a retry.
	earlier []string
	// continues is the PARTIAL transaction that this plan is a retry of, as
	// the registry had it before the state was read; the zero value if it is
	// a retry of none. A reservation under that ID says so (registry.Tx,
	// "Continues"), and is told to plan again if the transaction has been
	// through another attempt since.
	continues attemptOf
	// appliedDigest is the digest of the plan that a transaction of the pull
	// request applied, if the head is in the base branch already and that
	// transaction is the record that it was applied (PlanOptions.merged);
	// else empty. Nothing is left of that plan, and an apply that is given
	// its digest is not told that the plan has changed.
	appliedDigest string
	// bound is what the digest of the plan covers beside its writes.
	bound bound
	// headTree is the tree of the commit that is planned as the head, and
	// fetchedBy what init fetched for its workspace, by name: for the record
	// of what an apply ran with (approval), whatever the digest covers.
	headTree  string
	fetchedBy fetchedSet
	// movedObjects has, for each address to which the plan moves an object,
	// the digest of that object as the snapshot has it under the address
	// that it comes from, without the key of its instance. recordPlanned
	// sets it.
	movedObjects map[string]string
	// movedPrivate is the same of the private state as it is before the
	// apply, where planning may have read the object again: what tells
	// afterwards whether the apply changed a moved object (recordOutcomes).
	movedPrivate map[string]string
}

// attemptOf names one attempt of a transaction: the epoch grows with each.
type attemptOf struct {
	id    string
	epoch int64
}

// retryOf sets on tx which attempt its plan continues, if tx has the ID of
// that transaction. Under any other ID the plan is a retry of nothing.
func (a attemptOf) retryOf(tx registry.Tx) registry.Tx {
	tx.Continues = 0
	if a.id != "" && a.id == tx.ID {
		tx.Continues = a.epoch
	}
	return tx
}

// tx returns the transaction to register for p.
func (p *prepared) tx(opt PlanOptions, id string) registry.Tx {
	kind := "change"
	if len(opt.repair) > 0 {
		kind = "repair"
	}
	return registry.Tx{
		ID: id, Kind: kind, Actor: registry.Actor{Kind: "system", Name: "tfbraid plan"}, PRRef: opt.PRRef,
		BaseSHA: p.rep.BaseSHA, HeadSHA: p.rep.HeadSHA, Lineage: p.lineage, BaseSerial: p.serial,
		SnapshotSeq: p.seq, Engine: p.shared.String(), Claims: p.found.Claims, Inputs: inputPaths(opt.Inputs),
	}
}

// prepare runs steps 1 to 3 of DESIGN.md 3.0 in the directory tmp.
func prepare(ctx context.Context, opt PlanOptions, tmp, command string) (*prepared, error) {
	p := &prepared{rep: report.New(command, opt.now())}
	rep, logf := &p.rep, opt.logf
	// Copy the inputs once, so that base and head get the same content even
	// if a file changes while they are planned.
	inputs, err := findInputs(ctx, opt.Dir, opt.Inputs)
	if err != nil {
		return p, err
	}
	staged := filepath.Join(tmp, "inputs")
	if err := os.Mkdir(staged, 0o700); err != nil {
		return p, err
	}
	if err := copyInputs(opt.Dir, staged, inputs); err != nil {
		return p, err
	}

	// The order matters: log position, then base commit, then state. A
	// transaction that lands in between then counts as concurrent (13.1).
	// That holds only for a base commit that is as new as the position: it
	// has to contain what the landings up to there recorded.
	var reg registry.Registry
	if opt.Coordinator != nil {
		if reg, _, err = opt.Coordinator.Load(ctx); err != nil {
			return p, fmt.Errorf("read the coordinator: %w", err)
		}
		p.seq = reg.Seq
		if p.earlier, p.continues, err = opt.earlier(ctx, reg); err != nil {
			return p, err
		}
	}
	repo, err := git(ctx, opt.Dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return p, err
	}
	rootDir, err := git(ctx, opt.Dir, "rev-parse", "--show-prefix")
	if err != nil {
		return p, err
	}
	rootDir = filepath.Clean(rootDir) // "." for a root module at the top
	if rep.BaseSHA, err = git(ctx, repo, "rev-parse", "--verify", opt.Base+"^{commit}"); err != nil {
		return p, err
	}
	if rep.HeadSHA, err = git(ctx, repo, "rev-parse", "--verify", opt.Head+"^{commit}"); err != nil {
		return p, err
	}
	if opt.exactHead && rep.HeadSHA != opt.Head {
		// This is the resolution that the plan is made of, so it is the one
		// that has to give the approved ID: a tag of the name of an ID can
		// have appeared since the apply was let in. Nothing of the commit
		// was read yet, and the report does not name it.
		logf("the head of an apply with -digest has to be the ID of a commit, and git resolves %s to another object, the commit %s", opt.Head, rep.HeadSHA)
		rep.Result, rep.BaseSHA, rep.HeadSHA, rep.Findings = report.Blocked, "", "", []report.Finding{unnamedCommit()}
		return p, nil
	}
	// The content that an approval of this plan is an approval of (13.2).
	// Where the head is the base branch itself, or a commit that tfbraid made
	// from it, the base branch is what is trusted, and nothing is bound.
	if p.headTree, err = git(ctx, repo, "rev-parse", "--verify", rep.HeadSHA+"^{tree}"); err != nil {
		return p, err
	}
	if opt.comparesAChange(command) {
		p.bound.tree = p.headTree
	}
	// Before anything is made of the base commit: on one from before a
	// landing, the merge, the footprint, and the plan are all of a
	// configuration that the state has left behind.
	branch := baseBranch{name: opt.Base, sha: rep.BaseSHA}
	if opt.branch.sha != "" {
		branch = opt.branch
	}
	refusal, err := checkBase(ctx, repo, branch, reg, p.seq)
	if err != nil {
		return p, err
	}
	if len(refusal) > 0 {
		rep.Result, rep.Findings = report.Blocked, refusal
		return p, nil
	}
	if dirty, _ := git(ctx, repo, "status", "--porcelain", "--untracked-files=no"); dirty != "" {
		logf("warning: uncommitted changes are not part of the plan")
	}
	if p.policy, err = policyAt(ctx, repo, rep.BaseSHA); err != nil {
		return p, err
	}
	tree, err := mergedTree(ctx, repo, rep.BaseSHA, rep.HeadSHA)
	if errors.Is(err, errMergeConflict) {
		rep.Result = report.Blocked
		rep.Findings = []report.Finding{{
			Code: "MERGE_CONFLICT", Blocking: true, NextActions: []report.Action{{Action: "rebase"}},
			Message: "The change does not merge into the base branch.",
		}}
		return p, nil
	}
	if err != nil {
		return p, err
	}
	files, err := changedFiles(ctx, repo, rep.BaseSHA, tree)
	if err != nil {
		return p, err
	}
	// A merge that changes no file: the base branch has the head already, as
	// when the pull request is merged. The two plans below are then one and
	// the same, and their difference says nothing about whether the change
	// was applied. The log is asked, and where it leaves that open, the plan
	// of the base on the state (13.1, "A head that the base has already").
	var inBase *mergedRecord
	if len(files) == 0 && opt.comparesAChange(command) {
		rec, err := opt.merged(ctx, reg, rep.HeadSHA)
		if err != nil {
			return p, err
		}
		if rec.applied != nil {
			p.appliedDigest = rec.applied.PlanDigest
		}
		if rec.open() {
			inBase = &rec
		}
	}

	shared, err := engine.Open(ctx, opt.Engine, opt.Dir)
	if err != nil {
		return p, err
	}
	rep.Engine = shared.String()
	if shared.Untested() {
		logf("warning: tfbraid was not tested with %s; apply will refuse it", shared)
	}
	workspace, err := shared.Workspace(ctx)
	if err != nil {
		return p, err
	}
	state, err := pullState(ctx, shared)
	if err != nil {
		return p, fmt.Errorf("read the state (is the directory initialized?): %w", err)
	}
	var header struct {
		Version int
		Serial  int64
		Lineage string
	}
	if len(state) > 0 {
		if err := json.Unmarshal(state, &header); err != nil {
			return p, fmt.Errorf("decode the state: %w", err)
		}
		if header.Version != 4 {
			rep.Result = report.Unsupported
			rep.Findings = []report.Finding{{
				Code: "UNSUPPORTED", Blocking: true, Message: fmt.Sprintf("State format version %d is not supported.", header.Version),
			}}
			return p, nil
		}
	}

	// The versions of providers that only the state needs: each side looks in
	// its own commit first, then in the other one, so that both plan with the
	// same.
	locks := map[string]selection{}
	for side, of := range map[string]string{"base": rep.BaseSHA, "head": tree} {
		lock, err := lockAt(ctx, repo, of, rootDir)
		if err != nil {
			return p, err
		}
		locks[side] = selection{"the lock file of " + side, lock}
	}
	used, err := sharedSelection(opt.Dir)
	if err != nil {
		return p, err
	}
	var strangeInBase, strangeInHead []string

	in := discover.Input{ChangedFiles: files, Policy: p.policy, Earlier: p.earlier}
	var base, head *engine.Dir
	sides := []struct {
		name, tree, other string
		plan              **tfjson.Plan
		config            *discover.Config
		strange           *[]string
	}{{"base", rep.BaseSHA, "head", &in.Base, &in.BaseConfig, &strangeInBase}, {"head", tree, "base", &in.Head, &in.HeadConfig, &strangeInHead}}
	g, gctx := errgroup.WithContext(ctx)
	for _, side := range sides {
		g.Go(func() error {
			checkout := filepath.Join(tmp, side.name)
			if err := extract(gctx, repo, side.tree, checkout); err != nil {
				return err
			}
			root := filepath.Join(checkout, rootDir)
			// Before anything but the commit is written there.
			if err := stagedRoot(checkout, rootDir); errors.Is(err, fs.ErrNotExist) && side.name == "base" {
				return nil // the change adds this root module
			} else if err != nil {
				return fmt.Errorf("%s: %w", side.name, err)
			}
			if err := copyInputs(staged, root, inputs); err != nil {
				return fmt.Errorf("%s: %w", side.name, err)
			}
			if err := supported(checkout, rootDir, shared.Kind == engine.OpenTofu); err != nil {
				return fmt.Errorf("%s: %w", side.name, err)
			}
			dir, strange, err := private(gctx, opt.Engine, root, workspace, state,
				selections{side: side.name, others: []selection{locks[side.other], used}, logf: logf})
			if err != nil {
				return fmt.Errorf("%s: %w", side.name, err)
			}
			*side.strange = strange
			if side.name == "head" {
				head = dir
				// What init has just fetched is what the plans and the apply
				// run with: nothing is fetched again in this workspace.
				if p.fetchedBy, err = fetchedBy(root); err != nil {
					return fmt.Errorf("%s: %w", side.name, err)
				}
				p.bound.fetched = p.fetchedBy.digest
			} else {
				base = dir
			}
			if *side.config, err = discover.Load(checkout, rootDir, dir.Kind == engine.OpenTofu); err != nil {
				return fmt.Errorf("%s: %w", side.name, err)
			}
			if file := lfsPointerRead(checkout, *side.config); file != "" {
				return unsupported{file: file, what: "a file that Git LFS keeps: a plan would read its pointer in place of its content"}
			}
			logf("planning %s", side.name)
			*side.plan, err = planAndShow(gctx, dir, filepath.Join(tmp, side.name+".plan"), engine.PlanOptions{})
			if err != nil {
				return fmt.Errorf("%s: %w", side.name, explain(strange, err))
			}
			return nil
		})
	}
	var feature unsupported
	var strange strangeProvider
	if err := g.Wait(); errors.As(err, &strange) {
		held, ok := opt.wholeStateHeld(reg, command)
		if !ok {
			return p, err
		}
		logf("%v", err)
		rep.Result, rep.Findings = report.Blocked, []report.Finding{held}
		return p, nil
	} else if errors.As(err, &feature) {
		// The report has the rule and the file; the log has the rest.
		logf("%s", feature.logLine())
		rep.Result, rep.Findings = report.Unsupported, []report.Finding{feature.finding()}
		return p, nil
	} else if err != nil {
		return p, err
	}

	if inBase != nil {
		// The plan of the base is that of the head, too: what it changes is
		// in the base branch and not in the state.
		missing, err := opt.unapplied(ctx, repo, reg, p.seq, *inBase, in.Base, rep.BaseSHA, rep.HeadSHA)
		switch {
		case err != nil:
			return p, err
		case len(missing) > 0 && command == "apply":
			for i := range missing {
				missing[i].Blocking = true
			}
			rep.Result, rep.Findings = report.Blocked, missing
			return p, nil
		default:
			// A plan changes nothing, and a job that plans after the merge
			// must not begin to fail: notes.
			rep.Findings = append(rep.Findings, missing...)
		}
	}

	// Before the objects are read: a provider without its settings can find
	// that they are gone, and then nothing of them is left in the plan.
	refuse := func(addresses []string) bool {
		without := settingless(in, strangeInHead, strangeInBase, addresses)
		if len(without) > 0 {
			rep.Result, rep.Findings = report.Unsupported, []report.Finding{settinglessFinding(without)}
		}
		return len(without) > 0
	}
	if len(strangeInHead) > 0 {
		delta, err := discover.Diff(in)
		if err != nil {
			return p, err
		}
		if refuse(delta.Targets) {
			return p, nil
		}
	}

	// Steps 2 to 5 of 13.1, again if the real objects are not what the plans
	// without refresh took them for.
	found, learned, err := planner{opt: opt, tmp: tmp, workspace: workspace, base: base, head: head}.rounds(ctx, &in)
	if err != nil {
		return p, explain(strangeInHead, err)
	}
	if len(strangeInHead) > 0 {
		// A change of the whole state plans what others left as well.
		var writes []string
		for _, w := range found.Writes {
			writes = append(writes, w.Address)
		}
		if writes, err = opt.heldByNone(reg, writes); err != nil {
			return p, err
		}
		if refuse(writes) {
			return p, nil
		}
	}
	read, stale := learned.read, learned.stale
	if len(stale) > 0 {
		// Still out of date after the last round: what the plan lists may be
		// incomplete, so nobody gets to see or apply it.
		rep.Result = report.Blocked
		rep.Findings = []report.Finding{{
			Code: "DRIFT_IN_RANGE", Blocking: true, Addresses: stale, NextActions: []report.Action{{Action: "retry"}},
			Message: fmt.Sprintf("The real objects that the plan depends on kept changing outside tfbraid while it was made: "+
				"after %d rounds of planning, the plan was still out of date for these resources. Find out what changes them, then plan again.", maxRounds),
		}}
		return p, nil
	}

	for _, w := range found.Writes {
		rep.Writes = append(rep.Writes, report.Write{
			Address: w.Address, Action: w.Action, Origin: w.Origin, ChangedPaths: w.Changed, RollbackClass: rollbackClass(p.policy, w),
		})
	}
	// Every key on a real object that gets into a report goes through shown:
	// here and in forecast (13.5). A coordinator that has no digest key to
	// give leaves the IDs out.
	p.shown = verify.Shown{Policy: p.policy}
	if opt.Coordinator != nil {
		if secret, err := opt.Coordinator.DigestKey(ctx); err == nil {
			p.shown.Secret = secret
		}
	}
	for _, c := range found.Claims {
		rep.Footprint = append(rep.Footprint, report.Key{Key: p.shown.Key(c.Key), Mode: string(c.Mode), Reason: c.Reason})
	}
	rep.Findings = append(rep.Findings, unfitRules(found.Unfit)...)
	if command == "plan" && len(found.Opaque) > 0 {
		// For whoever approves this plan. The report of an apply that was
		// approved does not repeat it; one that is not approved does (Apply).
		rep.Findings = append(rep.Findings, opaqueNote(found.Opaque))
	}
	if len(read) > 0 {
		// A note, not a block: the plan is in line with the real objects.
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "DRIFT_IN_RANGE", Addresses: read,
			Message: "These resources, which the plan depends on, were changed outside tfbraid. The plan is made from what they are now.",
		})
	}
	rest := filter(learned.changed, func(a string) bool { return !slices.Contains(read, a) })
	if len(rest) > 0 {
		logf("%d resources were changed outside tfbraid, and nothing in this plan depends on them: they are left to reconciliation", len(rest))
	}
	// Not a finding, and no change from outside: the state writes these
	// objects in another way than the provider reads them. One that a round
	// found changed as well was changed.
	if form := filter(learned.form, func(a string) bool { return !slices.Contains(learned.changed, a) }); len(form) > 0 {
		logf("%d resources were read again and are as they were: the state has a null value where the provider reads an empty collection, "+
			"or the other way round. Where the plan depends on them, it is made from what was read; reconciliation brings the state up to date",
			len(form))
	}
	p.found, p.shared, p.head, p.snapshot, p.serial, p.lineage = found, shared, head, state, header.Serial, header.Lineage
	// An approval is of the moves of the plan as well (bound).
	p.bound.moves = found.Moves
	if in.Final != nil {
		p.planFile = filepath.Join(tmp, "final.plan")
	}
	p.headState = statePath(head.Path, workspace)
	return p, nil
}

// earlier returns the addresses that belong to the transaction because an
// earlier attempt of it was applied in part (DESIGN.md 13.7, "Retry"): what
// that attempt recorded as its writes. The transaction is the one that the
// apply was told to continue, and else the PARTIAL one of the pull request,
// which is the one that an apply continues by itself. A plan that is not a
// retry has none.
//
// A PARTIAL transaction without a record, as recover leaves one whose record
// was never stored (13.3), is taken by the addresses that it holds for
// writing: nothing else says what it touched.
//
// It also returns which attempt of that transaction the plan continues. The
// caller reads the state after this, so the plan is of a state that has all
// that the attempt wrote, and of no later attempt unless the epoch says so.
func (opt PlanOptions) earlier(ctx context.Context, reg registry.Registry) ([]string, attemptOf, error) {
	if len(opt.repair) > 0 {
		// A repair of the base branch: what is kept is what reconcile found.
		return opt.repair, attemptOf{}, nil
	}
	id := cmpOr(opt.retry, partialOf(reg, opt.PRRef))
	tx, ok := reg.Find(id)
	if !ok || tx.Status != registry.Partial {
		return nil, attemptOf{}, nil // nothing to continue; reserving says so if that is an error
	}
	continues := attemptOf{id: tx.ID, epoch: tx.Epoch}
	recorded, err := opt.Coordinator.Writes(ctx, id)
	if err != nil {
		return nil, attemptOf{}, fmt.Errorf("read what transaction %s wrote: %w", id, err)
	}
	if len(recorded) == 0 {
		return writtenAddresses(tx), continues, nil
	}
	var out []string
	for _, w := range recorded {
		out = append(out, w.Address)
	}
	return out, continues, nil
}

// policyFile is where a repository keeps its rules for resource types.
const (
	policyDir  = ".tfbraid"
	policyFile = policyDir + "/policy.yaml"
)

// RepositoryPolicy is policyAt for the repository that dir is in: what a
// command that only shows a record reads, to write keys as reports do.
func RepositoryPolicy(ctx context.Context, dir, rev string) (*verify.Policy, error) {
	repo, err := git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	return policyAt(ctx, repo, rev)
}

// policyAt returns the policy that holds for a change on the commit base: the
// built-in rules, and over them the rules of the repository's file as that
// commit has it. The file is never read from the change or from the work
// tree: a pull request must not choose the checks that are run on it
// (DESIGN.md 13.10). A commit without the file has the built-in rules only.
//
// A file that cannot be read as a policy is an error and not a reason to go
// on with the built-in rules: that would drop checks that the repository
// relies on without anyone noticing.
func policyAt(ctx context.Context, repo, base string) (*verify.Policy, error) {
	builtin, err := verify.Builtin()
	if err != nil {
		return nil, err
	}
	// With both paths git prints what the directory holds if it is one, and
	// else what stands in its place.
	out, err := git(ctx, repo, "ls-tree", "-z", "--full-tree", base, "--", policyDir, policyFile)
	if err != nil {
		return nil, err
	}
	var content []byte
	for entry := range strings.SplitSeq(out, "\x00") {
		if entry == "" {
			continue
		}
		// <mode> SP <type> SP <object> TAB <path>
		meta, name, _ := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		switch {
		case len(fields) != 3:
			return nil, fmt.Errorf("git ls-tree %s: unexpected entry %q", base, entry)
		case name == policyDir && fields[1] != "tree":
			// A link is read from a commit as the name that it points to, and
			// the rules behind it would go unread.
			return nil, fmt.Errorf("%s at %s: %s is not a directory", policyFile, base, policyDir)
		case name != policyFile:
			continue // another file of the directory
		case fields[0] != "100644" && fields[0] != "100755":
			return nil, fmt.Errorf("%s at %s is not a regular file", policyFile, base)
		}
		text, err := git(ctx, repo, "cat-file", "blob", fields[2])
		if err != nil {
			return nil, err
		}
		content = []byte(text)
	}
	if content == nil {
		return builtin, nil
	}
	repository, err := verify.Parse(content)
	if err != nil {
		return nil, fmt.Errorf("%s at %s: %w", policyFile, base, err)
	}
	return verify.Merge(builtin, repository), nil
}

// pullState reads the shared state. The local backend writes its file in
// place, so a read during the push of another process can find it empty or cut
// off. An empty state would look like nothing was ever applied, and the plan
// would create everything again. So an empty or unreadable state is read
// again before it is believed.
func pullState(ctx context.Context, shared *engine.Dir) ([]byte, error) {
	var data []byte
	var err error
	for try := 0; try < 4; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(300 * time.Millisecond):
			}
		}
		data, err = shared.StatePull(ctx)
		if err == nil && len(bytes.TrimSpace(data)) > 0 && json.Valid(data) {
			return data, nil
		}
	}
	if err == nil && len(bytes.TrimSpace(data)) > 0 {
		err = errors.New("the state is not valid JSON")
	}
	return data, err
}

// statePath returns where the local backend of a private workspace keeps the
// state.
func statePath(root, workspace string) string {
	return filepath.Join(root, filepath.FromSlash(stateName(workspace)))
}

// private makes root a private workspace: the configuration as it is, but with
// a local backend that starts from the given state (DESIGN.md 13.7). Inputs
// outside git must be in root already: init and the plans read them.
//
// root is the root module of a checkout that stagedRoot and supported have
// passed. What is written here is written as new files below root, never
// through a link and never over something that is there; and no engine runs
// anything but init before the backend is known to be the one written here.
//
// The state is put there after that, and can need providers that init did not
// install, since nothing in the configuration uses them. They are installed
// then, in the versions that from has, and returned (selections.provide).
func private(ctx context.Context, binary, root, workspace string, state []byte, from selections) (dir *engine.Dir, strange []string, err error) {
	files, err := os.OpenRoot(root)
	if err != nil {
		return nil, nil, err
	}
	defer files.Close()
	if err := writeNew(files, overrideFile, []byte(override)); err != nil {
		return nil, nil, fmt.Errorf("give the private workspace its backend: %w", err)
	}
	own, err := readIn(files, lockFile) // before init takes out what the configuration does not use
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	// Init first, and without the workspace: it would try to migrate a state
	// that is already there.
	if dir, err = engine.Open(ctx, binary, root, "TF_WORKSPACE=default"); err != nil {
		return nil, nil, err
	}
	if err := dir.Init(ctx); err != nil {
		return nil, nil, err
	}
	if err := ownBackend(files); err != nil {
		return nil, nil, err
	}
	if workspace != "default" {
		// New, like the state: init makes neither directory.
		for _, name := range []string{stateDir, path.Dir(stateName(workspace))} {
			if err := files.Mkdir(name, 0o700); err != nil {
				return nil, nil, fmt.Errorf("give the private workspace its state: %w", err)
			}
		}
	}
	if len(state) > 0 {
		if err := writeNew(files, stateName(workspace), state); err != nil {
			return nil, nil, fmt.Errorf("give the private workspace its state: %w", err)
		}
	}
	dir = dir.With("TF_WORKSPACE=" + workspace)
	if strange, err = from.provide(ctx, dir, files, own, state); err != nil {
		return nil, nil, err
	}
	return dir, strange, nil
}

func planAndShow(ctx context.Context, dir *engine.Dir, file string, opt engine.PlanOptions) (*tfjson.Plan, error) {
	if err := dir.Plan(ctx, file, opt); err != nil {
		return nil, err
	}
	return dir.Show(ctx, file)
}

// rollbackClass is the class of DESIGN.md 13.8 for one write: what the action
// gives, with what the rule of the type says about data, one-way attributes,
// and classes of its own. A type without a rule gets what the action alone
// tells. A write to an object that a moved block brought to its address is
// never reversible.
func rollbackClass(policy *verify.Policy, w discover.Write) string {
	if w.Opaque {
		// What a provisioner or an action did is in no state, so nothing can
		// take it back, whatever the policy says about the type.
		return string(verify.Irreversible)
	}
	rule, _ := policy.Rule(w.Type)
	class := rule.RollbackClass(w.Action, w.Changed)
	if class == verify.Reversible && w.Previous != "" && !(discover.Move{From: w.Previous, To: w.Address}).Implied() {
		// A moved block brought the object to this address. The rollback
		// applies the configuration without the change, which need not have
		// a block that moves the object back: the engine then destroys it
		// here and creates another under the old address (DESIGN.md 13.8).
		return string(verify.Lossy)
	}
	return string(class)
}

// newID returns a ULID: 48 bits of time and 80 random bits, so that IDs sort by
// creation time.
func newID(now time.Time) string {
	var b [16]byte
	ms := now.UnixMilli()
	for i := range 6 {
		b[i] = byte(ms >> (8 * (5 - i)))
	}
	rand.Read(b[6:])
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	n, out := new(big.Int).SetBytes(b[:]), make([]byte, 26)
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = alphabet[new(big.Int).And(n, big.NewInt(31)).Int64()]
		n.Rsh(n, 5)
	}
	return string(out)
}

var messages = map[footprint.Code]string{
	footprint.WriteWrite:      "Another transaction changes the same resource.",
	footprint.ReadWrite:       "One transaction changes what the plan of the other depends on.",
	footprint.ConfigSymbol:    "One transaction changes a definition or file that the other depends on.",
	footprint.RealResource:    "Another transaction changes the same real object.",
	footprint.ExclusiveChange: "One of the transactions needs the whole state for itself.",
	footprint.OpaqueEffect:    "Both transactions run a provisioner, an external program, or an action. No plan shows what these change, so they run one at a time.",
}

// unfitRules turns the places where the policy does not fit the planned
// objects into notes, one for each rule and attribute. The change holds the
// whole state because of them (13.5), and its footprint gives one address
// and attribute as the reason. The note says what that reason does not: that
// it is no accident of this plan, that every change of the type is exclusive
// until the rule or the provider changes, and where to look.
//
// It blocks nothing, and it has no next action: no step that tfbraid knows
// of mends a rule. The type and the attribute in the text are names from the
// policy of the base branch, which is read with a pattern for each
// (verify.Parse), and from no value of a resource.
func unfitRules(unfit []discover.Unfit) []report.Finding {
	var out []report.Finding
	for _, u := range unfit {
		out = append(out, report.Finding{
			Code: string(footprint.ExclusiveChange), Addresses: u.Addresses,
			Keys: []report.Key{{Key: string(footprint.All), Mode: string(footprint.Write)}},
			Message: fmt.Sprintf("The rule of the policy for the type %s names the attribute %s, and the planned objects of that type "+
				"do not have it, or have something there that names no object. tfbraid cannot tell what a change of such an object touches, "+
				"so this change takes the whole state for itself, as will every change of a resource of the type. "+
				"Look at the rule, in %s or among the built-in rules, and at the version of the provider: "+
				"an older or newer provider can lack an attribute that the rule was written for.", u.Type, u.Attribute, policyFile),
		})
	}
	return out
}

// forecast turns a refused reservation into findings, one for each kind of
// conflict.
//
// A finding names the addresses of this change that are in the way: those
// that it writes and the other transaction holds, and those whose writes
// claim a real object that the other transaction claims too (13.5). A
// conflict on a real object is left out when it says nothing new: both
// transactions write the address behind it, and the conflict on that address
// is reported already, with the same way out.
func forecast(d registry.Decision, writes []report.Write, shown verify.Shown) []report.Finding {
	if d.Outcome == registry.Stale && len(d.Blockers) == 0 {
		return []report.Finding{{
			Code: "STALE_SNAPSHOT", Blocking: true, NextActions: []report.Action{{Action: "retry"}},
			Message: "Too much has landed since the state was read.",
		}}
	}
	byCode := map[footprint.Code]*report.Finding{}
	var codes []footprint.Code
	for _, b := range d.Blockers {
		status := string(b.Status)
		if status == "" {
			status = "WAITING" // a ticket in the queue
		}
		// The addresses that this change and the blocker both write.
		var both []string
		for _, c := range b.Conflicts {
			if address, ok := strings.CutPrefix(string(c.Mine.Key), "addr:"); ok && c.Code == footprint.WriteWrite {
				both = append(both, address)
			}
		}
		for _, c := range b.Conflicts {
			if c.Code == footprint.RealResource && coveredBy(c.Mine.Addresses, both) {
				continue
			}
			f := byCode[c.Code]
			if f == nil {
				f = &report.Finding{Code: string(c.Code), Blocking: true, Message: messages[c.Code]}
				byCode[c.Code], codes = f, append(codes, c.Code)
			}
			if key := (report.Key{Key: shown.Key(c.Mine.Key), Mode: string(c.Mine.Mode)}); !slices.Contains(f.Keys, key) {
				f.Keys = append(f.Keys, key)
			}
			// The writes of this change behind the key: of an address, the
			// address; of a real object, those that claim it.
			behind := c.Mine.Addresses
			if address, ok := strings.CutPrefix(string(c.Mine.Key), "addr:"); ok && c.Mine.Mode == footprint.Write {
				behind = []string{address}
			}
			for _, address := range behind {
				if !slices.Contains(f.Addresses, address) {
					f.Addresses = append(f.Addresses, address)
				}
			}
			if ref := (report.TxRef{Tx: b.TxID, Status: status, PRRef: b.PRRef}); !slices.Contains(f.ConflictsWith, ref) {
				f.ConflictsWith = append(f.ConflictsWith, ref)
			}
		}
	}
	var out []report.Finding
	for _, code := range codes {
		f := byCode[code]
		var txs []string
		for _, ref := range f.ConflictsWith {
			txs = append(txs, ref.Tx)
		}
		if d.Outcome == registry.Stale {
			// The other transaction has landed: plan again on the new state.
			f.Code, f.Message = "STALE_SNAPSHOT", "A transaction that conflicts with this one landed after the state was read."
			f.NextActions = []report.Action{{Action: "retry"}}
		} else {
			// Splitting helps if only some of the writes are in the way, and
			// if this change is what causes them: a pending write of the base
			// branch comes back in whatever is split off.
			ours := !slices.ContainsFunc(writes, func(w report.Write) bool {
				return w.Origin != "diff" && slices.Contains(f.Addresses, w.Address)
			})
			if n := len(f.Addresses); n > 0 && n < len(writes) && ours {
				f.NextActions = append(f.NextActions, report.Action{Action: "split", SplitAddresses: f.Addresses})
			}
			f.NextActions = append(f.NextActions, report.Action{Action: "wait", AfterTx: txs})
		}
		out = append(out, *f)
	}
	return out
}

// coveredBy reports whether a claim on a real object repeats a conflict that
// is reported by address: every write that makes the claim is of an address
// in both, which the blocker writes as well. A claim that does not say which
// writes make it, as one that a retry kept from its first attempt, repeats
// nothing.
func coveredBy(addresses, both []string) bool {
	if len(addresses) == 0 {
		return false
	}
	for _, address := range addresses {
		if !slices.Contains(both, address) {
			return false
		}
	}
	return true
}
