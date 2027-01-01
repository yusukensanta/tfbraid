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

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/isolate"
	"github.com/yusukensanta/tfbraid/internal/logline"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/regular"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/trace"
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
	// LeaveLFS are directories of the repository whose files in Git LFS stay
	// pointers (config.File.LeaveLFS).
	LeaveLFS []string
	// Coordinator is asked which transactions are in the way. Nil plans without
	// a forecast.
	Coordinator coord.Coordinator
	Now         func() time.Time
	// Log receives progress messages and warnings.
	Log io.Writer
	// Strict says that the configuration of the base branch asks for strict
	// mode, whatever mode the coordinator has stored (DESIGN.md 13.9).
	Strict bool
	// Observe says that the configuration of the base branch asks for
	// "proxy: observe": the plan that reads the real objects goes through a
	// proxy, and what it reads is added to the read set (DESIGN.md 13.5).
	Observe bool
	// ObserveWrites says that the configuration asks for "proxy:
	// observe-writes" or more: the apply goes through the proxy as well
	// (13.5, layer 3). Observe is true then.
	ObserveWrites bool
	// Enforce says that the configuration asks for "proxy: enforce": an apply
	// refuses a write of what another transaction holds. ObserveWrites is true
	// then.
	Enforce bool
	// AcceptLoss are addresses at which the plan is refused because the object
	// that it does not find may be where its provider looked before
	// (lookedBefore), and at which it goes on all the same.
	AcceptLoss []string
	// Isolate runs the engines of the private workspaces apart from the job
	// (DESIGN.md 13.10). The engine in Dir, which reads the shared state and
	// starts nothing of the change, stays where it is. Only for Plan.
	Isolate *isolate.Settings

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
	// builds are transactions that can hold what they wrote and whose writes the
	// state of the plan has, beside the one that is retried: for a rollback, the
	// one that it undoes.
	builds []string
	// away are the addresses at which reconcile keeps the entries of objects
	// that may be where their provider looked before (lookBack).
	away []string
}

// baseBranch is a commit of the base branch, and how the user named it.
type baseBranch struct{ name, sha string }

// Plan computes what a change would write, what its plan depends on, and
// whether another transaction is in the way. It reserves nothing and changes
// nothing outside a temporary directory.
func Plan(ctx context.Context, opt PlanOptions) (out report.Report, _ error) {
	defer finish(&out, opt.Log)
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
		rep.ApplyCommand = approvedBy(rep.HeadSHA, tx.PlanDigest, p.bound.lost)
	}
	reg, _, err := opt.Coordinator.Load(ctx)
	if err != nil {
		return rep, fmt.Errorf("read the coordinator: %w", err)
	}
	decision, err := opt.wouldReserve(reg, tx, p.continues)
	if err == nil {
		err = noteMode(&rep, reg, opt.Strict)
	}
	if err != nil {
		return rep, err
	}
	if decision.Outcome != registry.Granted {
		rep.Result = report.Blocked
		rep.Findings = append(rep.Findings, opt.refusedIn(reg, decision, rep.Writes, p.shown)...)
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
// blocked by the transaction that the retry continues. Whatever else holds
// something of either footprint is in the way as before. Who waits for what
// the transaction keeps is not.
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
	// missed are the addresses without a write at which another provider, or
	// other settings of it, did not find what the state has. unmade are those
	// at which the apply was to create an object in place of such a one, and
	// did not (notMade).
	missed, unmade []string
	planFile       string // the saved plan; empty if there is nothing to apply
	snapshot       []byte // the shared state that the plan started from
	serial         int64
	lineage        string
	seq            int64 // log position read before the snapshot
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
	// rebound are the instances to which earlier attempts of that transaction
	// gave another provider (approval.Rebound).
	rebound []string
	// appliedDigest is the digest of the plan that a transaction of the pull
	// request applied, if the head is in the base branch already and that
	// transaction is the record that it was applied (PlanOptions.merged);
	// else empty. Nothing is left of that plan, and an apply that is given
	// its digest is not told that the plan has changed.
	appliedDigest string
	// sensitive are the values that the plans mark, for the proxy of the
	// apply; empty without the proxy.
	sensitive sensitiveValues
	// bound is what the digest of the plan covers beside its writes.
	bound bound
	// unlike says that the commit does not show each file of the head as it
	// is (conversions.unlike).
	unlike bool
	// headTree is the tree of the commit that is planned as the head, and
	// fetchedBy what init fetched for its workspace, by name: for the record
	// of what an apply ran with (approval), whatever the digest covers.
	headTree string
	// mergedTree is the tree of that commit merged into the base: what runs.
	mergedTree string
	fetchedBy  fetchedSet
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
		Strict: opt.Strict,
	}
}

// side is one of the two configurations of a plan, base or head.
type side struct {
	name, tree, checkout string
	missing              bool // the commit does not have the root module
	backend              []discover.Backend
	plan                 **tfjson.Plan
	config               *discover.Config
	dir                  **engine.Dir
	strange              []string // providers that only the state needs
	converted            conversions
	lineEnds             []string // parts.lineEnds
}

// isolation is how the engines of the private workspaces in tmp are run
// apart, and says in the log what they are not given.
func (opt PlanOptions) isolation(tmp string) (*isolate.Settings, error) {
	apart := *opt.Isolate
	if err := apart.CheckFiles(tmp); err != nil {
		return nil, err
	}
	apart.Mount = filepath.Join(tmp, "root")
	if err := os.Mkdir(apart.Mount, 0o700); err != nil {
		return nil, err
	}
	if os.Getuid() == 0 {
		opt.logf("-isolate: tfbraid runs as root, and so does the engine that is kept apart: an ordinary user is safer")
	}
	env := os.Environ()
	inputs := make([]isolate.Shown, len(opt.Inputs))
	for i, name := range opt.Inputs { // each is copied to where the engine works
		inputs[i] = isolate.Shown{By: "the input", Path: filepath.Join(opt.Dir, name)}
	}
	if err := apart.CheckKeys(env, inputs...); err != nil {
		return nil, err
	}
	_, left := apart.Variables(env, isolate.Run)
	_, never := apart.Variables(env, isolate.Init)
	if apart.Keys != nil {
		withheld := slices.DeleteFunc(slices.Clone(never), func(name string) bool { return !apart.Withheld(name) })
		left, never = without(left, withheld), without(never, withheld)
		opt.logf("-isolate-credentials: the engine is given credentials of its own")
		if len(withheld) > 0 {
			opt.logf("-isolate-credentials: the engine is not given these variables of the job, which can lead to the credentials of tfbraid: %s", strings.Join(withheld, ", "))
		}
	}
	if fetching := without(left, never); len(fetching) > 0 {
		opt.logf("-isolate: only init is given these variables, and not the engine that plans: %s", strings.Join(fetching, ", "))
	}
	if left = never; len(left) > 0 {
		opt.logf("-isolate: the engine is not given these variables of the job: %s. If a provider needs one, name it with -isolate-env", strings.Join(left, ", "))
	}
	there := func(path string) bool { _, err := os.Stat(path); return err == nil }
	if unseen := apart.Unseen(env, there); len(unseen) > 0 {
		opt.logf("-isolate: warning: these variables name a file or a directory that the engine cannot see: %s. If a provider needs it, name its path with -isolate-file", strings.Join(unseen, ", "))
	}
	return &apart, nil
}

// errAddsRoot is the error of a plan with credentials of its own for the engine
// where the base commit does not have the root module (DESIGN.md 13.10).
var errAddsRoot = errors.New("-isolate-credentials: the base commit does not have this root module, so the change alone says which state is read. " +
	"It could name the state of another root module, and tfbraid would read that with its own credentials and give it to the code of the change. " +
	"Merge the root module with its backend block and without resources first, or plan it without -isolate-credentials and with a role that can read nothing else")

// refuse turns the error of a configuration that tfbraid cannot work with
// into the result of the report, and says so. So it does with the error of
// settings of the repository that a change can alter, which is blocked: a
// person changes the job (refusals.go). Any other error it returns.
func refuse(rep *report.Report, err error, logf func(string, ...any)) (refused bool, _ error) {
	if settings := (settingsOfRepository{}); errors.As(err, &settings) {
		// The report has the rule and the file; the log has what leads to it.
		logf("%v", err)
		rep.Result, rep.Findings = report.Blocked, []report.Finding{settings.finding()}
		return true, nil
	}
	var feature unsupported
	if !errors.As(err, &feature) {
		return false, err
	}
	// The report has the rule and the file; the log has the rest.
	logf("%v", feature)
	rep.Result, rep.Findings = report.Unsupported, []report.Finding{feature.finding()}
	return true, nil
}

// prepare runs steps 1 to 3 of DESIGN.md 3.0 in the directory tmp.
func prepare(ctx context.Context, opt PlanOptions, tmp, command string) (_ *prepared, err error) {
	p := &prepared{rep: report.New(command, opt.now())}
	rep, logf := &p.rep, opt.logf
	span := trace.Start(ctx, "plan")
	defer func() {
		if err != nil {
			span.Fail()
		}
		span.End()
	}()
	var apart *isolate.Settings
	if opt.Isolate != nil {
		var err error
		if apart, err = opt.isolation(tmp); err != nil {
			return p, err
		}
	}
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
		if p.continues.id != "" {
			if p.rebound, err = reboundBy(ctx, opt.Coordinator, p.continues.id); err != nil {
				return p, err
			}
		}
	}
	at, err := config.Locate(ctx, opt.Dir)
	if err != nil {
		return p, err
	}
	repo, rootDir := at.Repo, at.Dir
	if rep.BaseSHA, err = config.ResolveCommit(ctx, repo, opt.Base); err != nil {
		_, err := refuseBase(rep, err, logf) // a name that is not clear is a finding
		return p, err
	}
	// For an approval the head has to be the commit itself, by the rule that
	// RefuseHead asked with. A name of the form of an ID that is another
	// object is an error elsewhere, and here it is the finding below.
	exact := true
	if opt.exactHead {
		rep.HeadSHA, exact, err = config.ExactCommit(ctx, repo, opt.Head)
	} else {
		rep.HeadSHA, err = config.ResolveCommit(ctx, repo, opt.Head)
	}
	if err != nil {
		return p, err
	}
	if !exact {
		// This is the resolution that the plan is made of, so it is the one
		// that has to give the approved ID: a tag of the name of an ID can
		// have appeared since the apply was let in. Nothing of the commit
		// was read yet, and the report does not name it.
		logf("the head of an apply with -digest has to be the ID of a commit, and git resolves %s to another object", opt.Head)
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
	p.mergedTree = tree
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
	var named []string // the files that the backend of the work tree names
	if opt.Isolate != nil {
		// Before this engine reads the backend: it runs with everything that
		// the job has.
		//
		// This check and asTheBaseHas below compare with the base of the plan,
		// and not with the commit of the base branch (branch.sha), as
		// programsOfTheBase does. The two are one commit here: only a rollback
		// plans a base that tfbraid made (PlanOptions.branch), and a rollback
		// has no Isolate (RollbackOptions.apply). Should it get one, both have
		// to ask for branch.sha: a checkout of the change can be as a base
		// that was made from the change has it.
		if err := CheckSettings(ctx, opt.Dir, rep.BaseSHA); err != nil {
			return p, err
		}
	}
	{
		work, err := discover.WorkTreeOf(repo, rootDir)
		if err != nil {
			return p, err
		}
		named, err = work.NamedFiles(rootDir, shared.Kind == engine.OpenTofu)
		if err != nil && !errors.As(err, new(*discover.UnreadableBackend)) { // that is refused below
			return p, err
		}
		if opt.Isolate != nil {
			if err := startNothing(named, "the backend", true, ""); err != nil {
				return p, err
			}
		}
	}
	if shared.Untested() {
		logf("warning: tfbraid was not tested with %s; apply will refuse it", shared)
	}
	workspace, err := shared.Workspace(ctx)
	if err != nil {
		return p, err
	}
	in := discover.Input{ChangedFiles: files, Policy: p.policy, Earlier: p.earlier}
	var base, head *engine.Dir
	sides := []*side{
		{name: "base", tree: rep.BaseSHA, plan: &in.Base, config: &in.BaseConfig, dir: &base},
		{name: "head", tree: tree, plan: &in.Head, config: &in.HeadConfig, dir: &head},
	}
	// Both sides at once, or in turn. A configuration that tfbraid cannot work
	// with ends the command with a finding: refused is true then.
	run := func(limit int, step func(context.Context, *side) error) (refused bool, err error) {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(limit)
		for _, s := range sides {
			g.Go(func() error {
				if err := step(gctx, s); err != nil {
					return fmt.Errorf("%s: %w", s.name, err)
				}
				return nil
			})
		}
		return refuse(rep, g.Wait(), logf)
	}
	each := func(step func(context.Context, *side) error) (bool, error) { return run(len(sides), step) }
	inTurn := func(step func(context.Context, *side) error) (bool, error) { return run(1, step) }
	tofu := shared.Kind == engine.OpenTofu
	making := staging{opt: opt, repo: repo, rootDir: rootDir, tofu: tofu, apart: apart, from: staged, inputs: inputs}
	refused, err := each(func(ctx context.Context, s *side) error {
		s.checkout = filepath.Join(tmp, s.name)
		made, err := making.stage(ctx, s.tree, s.checkout, s.name)
		if s.converted, s.lineEnds, s.backend = made.converted, made.lineEnds, made.backend; err != nil {
			if made.step == stepRoot && errors.Is(err, fs.ErrNotExist) && s.name == "base" {
				s.missing = true // the change adds this root module
				return nil
			}
		}
		return err
	})
	if refused || err != nil {
		return p, err
	}
	other, err := refiltered(files, sides[0].checkout, sides[1].checkout)
	if err != nil {
		return p, err
	}
	in.ChangedFiles = slices.Concat(files, other)
	// What runs is what the filters gave, and the tree does not say what that
	// is. Bound where the tree is.
	p.unlike = len(sides[1].converted.unlike()) > 0
	if p.bound.tree != "" {
		p.bound.converted = sides[1].converted.digest()
		p.bound.lineEnds = strings.Join(sides[1].lineEnds, ", ")
	}
	// Before the state is read, and so before anything is planned: the change
	// keeps the backend, and the work tree has it, too. A root module that
	// the base does not have is compared with the change itself.
	warnOfInitArguments(files, logf)
	if sides[0].missing && opt.Isolate != nil && opt.Isolate.Keys != nil {
		return p, errAddsRoot
	}
	want, of := sides[1].backend, "the change, which adds this root module"
	if !sides[0].missing {
		if refused, err := refuse(rep, changesBackend(rootDir, sides[0].backend, sides[1].backend), logf); refused || err != nil {
			return p, err
		}
		want, of = sides[0].backend, "the base commit"
	}
	if err := (workTree{repo: repo, rootDir: rootDir, tofu: tofu, logf: logf}).has(want, of); errors.As(err, new(otherBackendError)) {
		return p, fmt.Errorf("%w%s", err, inputHint)
	} else if err != nil {
		return p, err
	}
	if opt.Isolate != nil {
		// Where the base has this root module, the comparison above has said so
		// already, as a finding. One that the change adds was compared with
		// itself. Without Isolate that stands: the files of a root module that
		// is new are new, and the plan runs code of the change in any case.
		// What such a file may not do there is name a program (programsOfTheBase).
		if err := asTheBaseHas(ctx, repo, rep.BaseSHA, filesBy(named, "the backend"), true); err != nil {
			return p, err
		}
	} else if refused, err := refuse(rep, programsOfTheBase(ctx, repo, branch.sha, named, "the backend"), logf); refused || err != nil {
		// After the comparison of the backends, which says as a finding that a
		// change alters such a file. Left is a file as the base has it.
		//
		// The checkout is asked for, so the commit is the one of the base
		// branch, and not the base of the plan where a rollback made that one
		// (target.base): a checkout of the base branch has nothing of a change
		// for a rollback either, and one of a commit that tfbraid made from the
		// change does. With a checkout of the change it is a finding.
		return p, err
	}
	if !sides[0].missing {
		// What such a file names in turn, as a token or certificates, the engine
		// finds from the root module. It is compared with the base branch as
		// the checkout is above. In a root module that the change adds, these
		// files are new as the others are.
		// So are the files that the backend names outside of the repository,
		// as the base has the block, as the work tree has it, and as init
		// recorded it: their settings can name a file of the repository.
		work, err := discover.WorkTreeOf(repo, rootDir)
		if err != nil {
			return p, err
		}
		all := append(filesBy(named, "the backend"), namedByBackend(repo, rootDir, work, sides[0].backend, sides[1].backend)...)
		for _, tofu := range []bool{false, true} {
			if read, err := discover.BackendsIn(repo, rootDir, tofu, work); err == nil {
				all = append(all, namedByBackend(repo, rootDir, work, read)...)
			}
		}
		if refused, err := refuse(rep, filesOfSettings(ctx, repo, branch.sha, all, engineIn(repo, rootDir)), logf); refused || err != nil {
			return p, err
		}
	}
	was, noState, err := readShared(ctx, shared, reg)
	if err != nil {
		return p, err
	}
	if noState != nil {
		rep.Result, rep.Findings = report.Unsupported, []report.Finding{*noState}
		return p, nil
	}
	state := was.data

	// The versions of providers that only the state needs: each side looks in
	// its own commit first, then in the other one, so that both plan with the
	// same.
	locks := map[string]selection{} // by the side that looks there
	for i, s := range sides {
		other := sides[1-i]
		lock, err := lockAt(ctx, repo, other.tree, rootDir)
		if err != nil {
			return p, err
		}
		locks[s.name] = selection{"the lock file of " + other.name, lock}
	}
	used, err := sharedSelection(opt.Dir)
	if err != nil {
		return p, err
	}
	// One after the other, and both before anything is planned: init can write a
	// provider into the plugin cache (TF_PLUGIN_CACHE_DIR) that is there, and an
	// engine that installs or runs the same one at that time fails.
	refused, err = inTurn(func(ctx context.Context, s *side) error {
		if s.missing {
			return nil
		}
		begun, err := making.start(ctx, opt.Engine, s.checkout, s.converted, workspace, state,
			selections{side: s.name, others: []selection{locks[s.name], used}, logf: logf})
		if *s.dir, s.strange, *s.config = begun.dir, begun.strange, begun.config; begun.step == stepInit && err != nil {
			return err
		}
		if s.name == "head" {
			// What init has just fetched is what the plans and the apply
			// run with: nothing is fetched again in this workspace. Asked
			// also where the configuration is refused after init, and
			// before that counts: load reads, and writes nothing.
			fetched, err := fetchedBy(filepath.Join(s.checkout, rootDir))
			if err != nil {
				return err
			}
			p.fetchedBy, p.bound.fetched = fetched, fetched.digest
		}
		return err
	})
	if !refused && err == nil {
		refused, err = each(func(ctx context.Context, s *side) (err error) {
			if s.missing {
				return nil
			}
			logf("planning %s", s.name)
			*s.plan, err = planAndShow(ctx, *s.dir, filepath.Join(tmp, s.name+".plan"), engine.PlanOptions{})
			return explain(s.strange, err)
		})
	}
	if errors.As(err, new(strangeProvider)) {
		held, ok := opt.wholeStateHeld(reg, command)
		if !ok {
			return p, err
		}
		logf("%v", err)
		rep.Result, rep.Findings = report.Blocked, []report.Finding{held}
		return p, nil
	}
	if refused || err != nil {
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

	strangeInBase, strangeInHead := sides[0].strange, sides[1].strange
	// Before the objects are read: a provider without its settings can find
	// that they are gone, and then nothing of them is left in the plan.
	unknownSettings := func(addresses []string) (bool, error) {
		without, err := settingless(in, state, tofu, strangeInHead, strangeInBase, addresses)
		if len(without) > 0 {
			rep.Result, rep.Findings = report.Unsupported, []report.Finding{settinglessFinding(without)}
		}
		return len(without) > 0, err
	}
	side := func(s *side, cfg discover.Config) discover.Side {
		return discover.Side{Config: cfg, Checkout: s.checkout, Root: rootDir, Workspace: workspace}
	}
	in.Resettled = !sides[0].missing &&
		(discover.SettingsDiffer(withValues(side(sides[0], in.BaseConfig)), withValues(side(sides[1], in.HeadConfig)), tofu) ||
			discover.ReadsSomewhere(withValues(side(sides[0], in.BaseConfig)), withValues(side(sides[1], in.HeadConfig)), tofu, in.ChangedFiles))
	delta, err := discover.Diff(in)
	if err != nil {
		return p, err
	}
	if refused, err := unknownSettings(delta.Targets); refused || err != nil {
		return p, err
	}

	// Steps 2 to 5 of 13.1, again if the real objects are not what the plans
	// without refresh took them for.
	others, err := rebound(in, state, tofu, p.rebound, opt.repair)
	if err != nil {
		return p, err
	}
	for _, r := range others {
		logf("%s: the state names the provider %s, and the configuration %s: reading it through that", r.address, r.from, r.to)
	}
	under := origins(in.Head) // on the state as it is: a later round can have lost it
	rounds := planner{opt: opt, tmp: tmp, workspace: workspace, base: base, head: head, rebound: reboundAddresses(others)}
	var watch *observation
	if opt.Observe {
		// Only the plan with refresh goes through the proxy: it reads what the
		// change depends on. The plans of base and head read every data source
		// of the state, and init fetches what no plan depends on.
		if watch, err = opt.observe(tmp); err != nil {
			return p, err
		}
		defer watch.proxy.Close()
		rounds.observed = watch.engine(head)
	}
	found, learned, err := rounds.rounds(ctx, &in)
	if watch != nil {
		// The base branch asked for observation: a plan that the proxy did not
		// last through is refused, and not used without it.
		if died := watch.proxy.Err(); died != nil {
			return p, errtext.Errorf("proxy: observe: the proxy stopped during the plan, which is therefore not used: %w", died)
		}
		err = watch.reached(err, logf)
	}
	if err != nil {
		return p, explain(strangeInHead, err)
	}
	// A change of the whole state plans what others left as well.
	var writes []string
	for _, w := range found.Writes {
		writes = append(writes, w.Address)
	}
	if writes, err = opt.heldByNone(reg, writes); err != nil {
		return p, err
	}
	if refused, err := unknownSettings(writes); refused || err != nil {
		return p, err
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

	private, err := readState(head.Path, statePath(head.Path, workspace))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return p, err
	}
	// Of what the change drops and nothing finds, no write is left, and where only
	// a value drops it, no claim either: the targets have it.
	missing, err := notFound(union(union(addresses(found.Writes), read), in.Delta.Targets), in.Final, state, private, under)
	if err != nil {
		return p, err
	}
	var resettled []string // what was read with other settings of its provider
	if !sides[0].missing {
		if resettled, err = withOtherSettings(&found, side(sides[0], in.BaseConfig), side(sides[1], in.HeadConfig), state, read, tofu, command == "rollback"); err != nil {
			return p, err
		}
	}
	if kept := filter(found.Touched(), func(a string) bool { return slices.Contains(opt.away, a) }); len(kept) > 0 {
		rep.Result, rep.Findings = report.Blocked, []report.Finding{writesAtKept(kept)}
		return p, nil
	}
	// An object that was not found although this change gives its provider no
	// other settings: a change from before it may have.
	told := setOf(union(resettled, found.Rebound)) // these have notes of their own
	for _, w := range found.Writes {
		told[w.Address] = told[w.Address] || w.Again
	}
	compared := rep.BaseSHA
	if opt.branch.sha != "" {
		compared = opt.branch.sha // the commits of the plan are not of the base branch
	}
	earlier := &lookBack{
		from: applications{
			plan: opt, c: opt.Coordinator, binary: opt.Engine, dir: staged, repo: repo, rootDir: rootDir, tmp: tmp, tofu: tofu,
			inputs: inputs, named: inputPaths(opt.Inputs), others: []selection{used}, workspace: workspace, snapshot: state, apart: apart,
		},
		base: compared, tree: tree, now: side(sides[1], in.HeadConfig), reg: registry.Expire(reg, opt.now()), seq: p.seq,
		own: append(slices.Clone(opt.builds), p.continues.id), under: under, drift: learned.changed, // of every round, and not what differs in representation only
	}
	away, uncompared, err := earlier.lookedBefore(ctx, filter(missing, func(a string) bool { return !told[a] }))
	if err != nil {
		return p, err
	}
	if err := refusedLoss(opt.AcceptLoss, away); err != nil {
		return p, err
	}
	// A rollback has its own way to ask for a loss, by the class of the write.
	if refused := without(away, opt.AcceptLoss); len(refused) > 0 && command != "rollback" {
		rep.Result = report.Blocked
		rep.Findings, err = p.mayBeElsewhere(opt, reg, refused, under)
		return p, err
	}
	p.bound.lost = union(opt.AcceptLoss, nil)
	for i, w := range found.Writes {
		found.Writes[i].Again = w.Again || w.Action == "create" && w.Deposed == "" && slices.Contains(away, w.Address)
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
	// Without a plan with refresh, nothing was to be seen.
	if watch != nil && in.Final != nil {
		watch.add(&found, in, p.policy, logf)
	}
	if opt.Observe {
		p.sensitive = sensitiveIn(in.Base, in.Head, in.Final)
	}
	for _, c := range found.Claims {
		rep.Footprint = append(rep.Footprint, report.Key{Key: p.shown.Claim(c.Key, c.Reason), Mode: string(c.Mode), Reason: c.Reason})
	}
	// No finding: it is true of the change whatever becomes of it, it asks
	// for nothing, and the answer of the command does not depend on it.
	rep.TypesWithoutRule = found.WithoutRule
	rep.Findings = append(rep.Findings, unfitRules(found.Unfit)...)
	if command == "plan" && len(found.Opaque) > 0 {
		// For whoever approves this plan. The report of an apply that was
		// approved does not repeat it; one that is not approved does (Apply).
		rep.Findings = append(rep.Findings, opaqueNote(found.Opaque, p.unlike))
	}
	elsewhere := filter(read, func(a string) bool { return slices.Contains(found.Rebound, a) })
	if resettled = filter(resettled, func(a string) bool { return !slices.Contains(elsewhere, a) }); len(resettled) > 0 {
		rep.Findings = append(rep.Findings, readWithOtherSettings(resettled))
	}
	if outside := filter(read, func(a string) bool {
		return !slices.Contains(elsewhere, a) && !slices.Contains(resettled, a) && !slices.Contains(away, a) && !slices.Contains(uncompared, a)
	}); len(outside) > 0 {
		// A note, not a block: the plan is in line with the real objects.
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "DRIFT_IN_RANGE", Addresses: outside,
			Message: "These resources, which the plan depends on, were changed outside tfbraid. The plan is made from what they are now.",
		})
	}
	if len(away) > 0 {
		rep.Findings = append(rep.Findings, goesElsewhere(away, command == "rollback"))
	}
	if len(uncompared) > 0 {
		rep.Findings = append(rep.Findings, neverLooked(uncompared))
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
	p.found, p.shared, p.head, p.snapshot, p.serial, p.lineage = found, shared, head, state, was.serial, was.lineage
	// An approval is of the moves of the plan as well (bound).
	p.bound.moves = found.Moves
	if p.bound.read, err = readObjects(found, in.Final, state, private); err != nil {
		return p, err
	}
	gone, err := leavers(found, in.Final, private)
	if err != nil {
		return p, err
	}
	p.missed = without(union(resettled, gone), addresses(found.Writes))
	for _, w := range found.Writes {
		if w.Other && w.Action == "delete" {
			// What the state had can be alive in the other place.
			p.missed = append(p.missed, w.Address)
		}
	}
	if elsewhere = filter(elsewhere, func(a string) bool { return !slices.Contains(gone, a) }); len(elsewhere) > 0 {
		rep.Findings = append(rep.Findings, readElsewhere(elsewhere))
	}
	if len(gone) > 0 {
		rep.Findings = append(rep.Findings, leftBehind(gone))
	}
	if p.bound.tree == "" {
		p.bound.rebound = others
	}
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
	at, err := config.Locate(ctx, dir)
	if err != nil {
		return nil, err
	}
	return policyAt(ctx, at.Repo, rev)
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
			return nil, errtext.Errorf("git ls-tree %s: unexpected entry %q", base, errtext.Name(entry))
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
	merged := verify.Merge(builtin, repository)
	if err := merged.Check(); err != nil {
		return nil, fmt.Errorf("%s at %s, with the built-in rules: %w", policyFile, base, err)
	}
	return merged, nil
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

// readState reads a state file of the private workspace in root, where an
// engine has run: only a file in its own place, whatever code of the change
// put there (package regular).
func readState(root, file string) ([]byte, error) {
	name, err := filepath.Rel(root, file)
	if err != nil {
		return nil, err
	}
	return regular.ReadBelow(root, filepath.ToSlash(name))
}

// privateApart makes root a private workspace: the configuration as it is, but
// with a local backend that starts from the given state (DESIGN.md 13.7).
// Inputs outside git must be in root already: init and the plans read them.
// The engine is run apart from the job, if apart is not nil. staging.start is
// the one that calls it.
//
// root is the root module of a checkout that stagedRoot and supported have
// passed. What is written here is written as new files below root, never
// through a link and never over something that is there; and no engine runs
// anything but init before the backend is known to be the one written here.
//
// The state is put there after that, and can need providers that init did not
// install, since nothing in the configuration uses them. They are installed
// then, in the versions that from has, and returned (selections.provide).
func privateApart(ctx context.Context, apart *engine.Isolated, binary, root, workspace string, state []byte, from selections) (dir *engine.Dir, strange []string, err error) {
	files, err := os.OpenRoot(root)
	if err != nil {
		return nil, nil, err
	}
	defer files.Close()
	if err := writeNew(files, overrideFile, []byte(override)); err != nil {
		return nil, nil, fmt.Errorf("give the private workspace its backend: %w", err)
	}
	own, err := regular.Read(files, lockFile) // before init takes out what the configuration does not use
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	// Init first, and without the workspace: it would try to migrate a state
	// that is already there.
	if dir, err = engine.OpenIsolated(ctx, binary, root, apart, "TF_WORKSPACE=default"); err != nil {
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
	return planThenShow(ctx, dir, dir, file, opt)
}

// planThenShow is planAndShow with the plan made in dir and read in show.
func planThenShow(ctx context.Context, dir, show *engine.Dir, file string, opt engine.PlanOptions) (*tfjson.Plan, error) {
	if err := dir.Plan(ctx, file, opt); err != nil {
		return nil, err
	}
	plan, err := show.Show(ctx, file)
	if err == nil && (plan.Config == nil || plan.Config.RootModule == nil) {
		return nil, errors.New("the engine printed a plan without its configuration")
	}
	return plan, err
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
	if class == verify.Reversible && w.Other {
		// What it wrote need not be the object that the state had, and a
		// rollback looks where that one is.
		return string(verify.Lossy)
	}
	if class == verify.Reversible && w.Again {
		// The object of before is in no state any more, and a rollback does not
		// bring it back: it reads what this one created, does not find that
		// through the old provider, and creates a third.
		return string(verify.Lossy)
	}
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

// refusedIn is refusedBy with the registry that the decision was made on: a
// wait gets from it the time before which the command is not worth running
// again, where the registry has one (waitsFrom).
func (opt PlanOptions) refusedIn(reg registry.Registry, d registry.Decision, writes []report.Write, shown verify.Shown) []report.Finding {
	findings := opt.refusedBy(d, writes, shown)
	waitsFrom(findings, reg)
	return findings
}

// refusedBy is forecast for a change that may be in its own way: an earlier
// commit of the pull request was applied, and its transaction, which is
// COMMITTED, holds what this one writes. Only a PARTIAL one is continued. To
// wait for it is no way out, because it ends when the pull request is merged,
// which is to follow this apply. Both ways out cost something, so a person
// chooses.
//
// A QUARANTINED one of this pull request is recovered and not waited for:
// what it is after that, COMMITTED or PARTIAL, ends with the merge or with
// this apply, and the next run says which.
func (opt PlanOptions) refusedBy(d registry.Decision, writes []report.Write, shown verify.Shown) []report.Finding {
	if opt.PRRef == "" || d.Outcome == registry.Stale {
		return forecast(d, writes, shown, nil)
	}
	findings := forecast(d, writes, shown, func(ref report.TxRef) bool { return ref.PRRef == opt.PRRef })
	for i := range findings {
		f := &findings[i]
		own := slices.IndexFunc(f.ConflictsWith, func(ref report.TxRef) bool {
			return ref.PRRef == opt.PRRef && ref.Status == string(registry.Committed)
		})
		if own < 0 {
			continue
		}
		id := f.ConflictsWith[own].Tx
		// Recover first, as everywhere: it takes no decision, and the person
		// who is asked decides on what recover found.
		var first, rest []report.Action
		for _, a := range f.NextActions {
			if a.Action == "recover" {
				first = append(first, a)
				continue
			}
			if a.Action == "wait" {
				a.AfterTx = filter(a.AfterTx, func(tx string) bool { return tx != id })
				if len(a.AfterTx) == 0 {
					continue
				}
			}
			if len(f.ConflictsWith) > 1 { // else splitting is no way either: the rest waits for the merge
				rest = append(rest, a)
			}
		}
		f.NextActions = slices.Concat(first, askHuman(), rest)
		f.Message += " Transaction " + id + " is of this pull request: it applied an earlier commit of it and holds what it wrote until that is merged, so waiting for it does not help. " +
			"Fetch the base branch first; where it is not origin/main, name it in its place. " +
			"If this commit keeps what was applied, run \"tfbraid land -unmerged -base origin/main " + id + "\" and apply this commit right after it. " +
			"Between the two nothing holds those resources, and a plan from the base branch can undo them; and what the earlier commit created and this one no longer has stays, " +
			"until \"tfbraid reconcile\" shows it. Otherwise \"tfbraid rollback -base origin/main " + id + "\" undoes the earlier commit first, with the loss that its plan shows; " +
			"\"tfbraid land -base origin/main <rollback>\" ends the rollback, and then this commit is applied. " +
			"Without -base both take what is checked out for the base branch, and after a landing in the checkout of a pull request every plan is refused."
	}
	return findings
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
//
// own says which transactions in the way are of the pull request that asks,
// or is nil where no pull request asks: a QUARANTINED one of them is
// recovered and not waited for.
func forecast(d registry.Decision, writes []report.Write, shown verify.Shown, own func(report.TxRef) bool) []report.Finding {
	if d.Outcome == registry.Stale && len(d.Blockers) == 0 {
		return []report.Finding{{
			Code: "STALE_SNAPSHOT", Blocking: true, NextActions: []report.Action{{Action: "retry"}},
			Message: "Too much has landed since the state was read.",
		}}
	}
	// A conflict on a type as a whole has the code of one on a real object,
	// and a finding of its own: another step ends it.
	type kind struct {
		code   footprint.Code
		ofType bool
	}
	byCode := map[kind]*report.Finding{}
	var codes []kind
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
			// A holder of the whole state is in the way of any type.
			k := kind{c.Code, c.Code == footprint.RealResource && c.Mine.Key.OfType()}
			f := byCode[k]
			if f == nil {
				f = &report.Finding{Code: string(c.Code), Blocking: true, Message: messages[c.Code]}
				if k.ofType {
					f.Message = typeMessage
				}
				byCode[k], codes = f, append(codes, k)
			}
			if key := (report.Key{Key: shown.Claim(c.Mine.Key, c.Mine.Reason), Mode: string(c.Mine.Mode)}); !slices.Contains(f.Keys, key) {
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
			// A transaction that is QUARANTINED ends by recover, and never
			// by waiting; and it holds its footprint after that. One of
			// the pull request that asks is not waited for then. One of it
			// that moves is: another apply of the pull request has it.
			cut := func(ref report.TxRef) bool {
				return own != nil && own(ref) && ref.Status == string(registry.Quarantined)
			}
			f.NextActions = append(f.NextActions, afterHolders(f.ConflictsWith, cut, nil)...)
			f.Message += holdsAfterRecover(f.ConflictsWith, cut)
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
