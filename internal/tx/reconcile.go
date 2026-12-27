package tx

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// ReconcileOptions says what to compare.
type ReconcileOptions struct {
	// Dir is the initialized root module, in a git work tree. The state is
	// read and written through its backend.
	Dir string
	// Base is the commit of the base branch. Its configuration is what the
	// state and the real resources are compared with.
	Base   string
	Engine string
	// Inputs are the inputs outside git that the plan needs (PlanOptions.Inputs).
	Inputs      []string
	LeaveLFS    []string // PlanOptions.LeaveLFS
	Coordinator coord.Coordinator
	// DryRun reports what a run would do. Nothing is reserved, written to the
	// state, or recorded.
	DryRun bool
	// Apply makes the real resources follow the base branch where the two
	// differ (DESIGN.md 13.9, step 4): one transaction of kind repair applies
	// those differences, on the word of Actor and with the approval of any
	// apply. Digest is the digest of its plan that was approved, and
	// AutoApprove applies whatever the plan is. Without either, the repair is
	// planned and reported, and nothing of it is reserved or applied.
	Apply       bool
	Digest      string
	AutoApprove bool
	// AcceptLoss are addresses at which the run keeps an entry because its
	// object may be in another place (lookBack), and at which what the base
	// branch finds is to be believed all the same, on the word of Actor.
	AcceptLoss          []string
	Actor               registry.Actor
	AllowUntestedEngine bool
	// Registry holds the time limits; the zero value stands for the defaults.
	Registry registry.Options
	Now      func() time.Time
	Log      io.Writer
	// Strict is PlanOptions.Strict.
	Strict bool

	// fake is for tests. The built-in resources, which are all that the tests
	// have, are no real objects: nothing can differ from their state.
	fake *fakeReality
}

// fakeReality stands for real objects that are not as the state has them.
type fakeReality struct {
	// drifted are addresses to treat as the resource_drift of the plan.
	drifted []string
	// form are addresses to treat as entries of resource_drift that differ in
	// representation only (discover.RepresentationOnly).
	form []string
	// refreshed is called when the engine has read the real objects again,
	// with the file of the private state, to put there what it would have
	// found.
	refreshed func(stateFile string) error
}

// reconcileActor is who holds the transactions of Reconcile. The log knows
// the kinds human, agent, and system.
var reconcileActor = registry.Actor{Kind: "system", Name: "tfbraid reconcile"}

// Reconcile compares the configuration of the base branch, the shared state,
// and the real resources with one full plan (DESIGN.md 13.9).
//
//   - Where the state differs from reality, it reserves the addresses, lets
//     the engine read them again in a private workspace, and merges what was
//     read into the shared state. No resource is changed. Where the two differ
//     in representation only, a null value against an empty collection, it
//     does the same and counts it apart: nobody changed anything there, so it
//     is no drift and has no cause. What decides that is what the repair read
//     and wrote, not what the plan saw before it: an object that was changed
//     in between is drift like any other.
//   - Where the configuration differs from reality, it only reports: that
//     would change a resource, which is for a person or an agent to decide.
//     With Apply, and the approval of an apply, it applies the base branch
//     there, as one more transaction.
//   - Outputs that read what was compared are brought up to date as at a
//     landing, where no resource has to change for it.
//
// Addresses that a transaction holds, or released after the run began, are
// left out: what differs there is not settled yet. Each difference is put
// down to a transaction that touched the address since the last verified
// position of the log, else to a change from outside. At the end the position
// that was read first is recorded as verified, with what was found.
func Reconcile(ctx context.Context, opt ReconcileOptions) (report.Report, error) {
	plan := PlanOptions{Coordinator: opt.Coordinator, LeaveLFS: opt.LeaveLFS, Now: opt.Now, Log: opt.Log}
	logf, c := plan.logf, opt.Coordinator
	rep := report.New("reconcile", plan.now())
	switch {
	case c == nil:
		return rep, errors.New("reconcile needs a coordinator")
	case opt.Apply && opt.DryRun:
		return rep, errors.New("-apply and -dry-run exclude each other: a dry run changes nothing")
	case !opt.Apply && (opt.Digest != "" || opt.AutoApprove):
		return rep, errors.New("-digest and -auto-approve approve what -apply does, and -apply is not given")
	}
	if opt.Actor == (registry.Actor{}) {
		opt.Actor = reconcileActor
	}
	if opt.Registry == (registry.Options{}) {
		opt.Registry = registry.DefaultOptions()
	}
	inputs, err := findInputs(ctx, opt.Dir, opt.Inputs)
	if err != nil {
		return rep, err
	}

	// The order matters, as for a plan (13.1): log position, then base commit,
	// then state. A transaction that lands in between counts as in flight.
	reg, _, err := c.Load(ctx)
	if err != nil {
		return rep, fmt.Errorf("read the coordinator: %w", err)
	}
	seq := reg.Seq
	verified, err := c.Verifications(ctx)
	if err != nil {
		return rep, fmt.Errorf("read the coordinator: %w", err)
	}
	summary := &report.Reconciliation{Seq: seq, DryRun: opt.DryRun}
	var last int64         // the last verified position; nothing is released at 0
	var lastTime time.Time // and when that was
	if n := len(verified); n > 0 {
		last, lastTime = verified[n-1].Seq, verified[n-1].At.Add(-clockSkew)
		summary.LastVerifiedSeq = &last
	}
	at, err := config.Locate(ctx, opt.Dir)
	if err != nil {
		return rep, err
	}
	repo, rootDir := at.Repo, at.Dir
	if rep.BaseSHA, err = config.ResolveCommit(ctx, repo, opt.Base); err != nil {
		return rep, err
	}
	// On a commit from before a landing, what that transaction applied would
	// be a difference between the configuration and the real resources, and
	// with Apply the repair would undo it. As for a plan, the commit has to
	// be as new as the log position (13.1): nothing is compared otherwise.
	refusal, err := checkBase(ctx, repo, baseBranch{name: opt.Base, sha: rep.BaseSHA}, reg, seq)
	if err != nil {
		return rep, err
	}
	if len(refusal) > 0 {
		rep.Result, rep.Findings = report.Blocked, refusal
		return rep, nil
	}
	shared, err := engine.Open(ctx, opt.Engine, opt.Dir)
	if err != nil {
		return rep, err
	}
	rep.Engine = shared.String()
	workspace, err := shared.Workspace(ctx)
	if err != nil {
		return rep, err
	}
	// The state holds secrets: keep it in a directory of our own and delete it.
	tmp, err := os.MkdirTemp("", "tfbraid-")
	if err != nil {
		return rep, err
	}
	defer removeWorkspace(tmp, logf)
	checkout := filepath.Join(tmp, "base")
	files, err := plan.extract(ctx, repo, rep.BaseSHA, checkout, "the base branch")
	if refused, err := refuse(&rep, err, logf); refused || err != nil {
		return rep, err
	}
	root := filepath.Join(checkout, rootDir)
	var feature unsupported
	// Before anything but the commit is written there.
	if err := stagedRoot(checkout, rootDir); errors.As(err, &feature) {
		logf("%v", feature)
		rep.Result, rep.Findings = report.Unsupported, []report.Finding{feature.finding()}
		return rep, nil
	} else if err != nil {
		return rep, fmt.Errorf("the commit %s has no root module %s: %w", opt.Base, rootDir, err)
	}
	if err := copyInputs(opt.Dir, root, inputs); err != nil {
		return rep, err
	}
	tofu := shared.Kind == engine.OpenTofu
	if err := supported(checkout, rootDir, tofu); errors.As(err, &feature) {
		logf("%v", feature)
		rep.Result, rep.Findings = report.Unsupported, []report.Finding{feature.finding()}
		return rep, nil
	} else if err != nil {
		return rep, err
	}
	if refused, err := refuse(&rep, files.configuration(checkout, rootDir), logf); refused || err != nil {
		return rep, err
	}
	// Before the state is read, as for a plan: the work tree has the backend
	// of the commit that is compared.
	backend, err := backendOf(repo, checkout, rootDir, tofu)
	if refused, err := refuse(&rep, err, logf); refused || err != nil {
		return rep, err
	}
	if err := (workTree{repo: repo, rootDir: rootDir, tofu: tofu, logf: logf}).has(backend, "the commit to compare"); errors.As(err, new(otherBackendError)) {
		return rep, fmt.Errorf("%w%s", err, inputHint)
	} else if err != nil {
		return rep, err
	}
	snapshot, err := pullState(ctx, shared)
	if err != nil {
		return rep, fmt.Errorf("read the state (is the directory initialized?): %w", err)
	}
	var header struct {
		Version int
		Serial  int64
		Lineage string
	}
	if len(snapshot) > 0 {
		if err := json.Unmarshal(snapshot, &header); err != nil {
			return rep, fmt.Errorf("decode the state: %w", err)
		}
		if header.Version != 4 {
			return notSupported(rep, fmt.Sprintf("State format version %d is not supported.", header.Version)), nil
		}
	}
	if err := checkLineage(reg, header.Lineage); err != nil {
		return rep, err
	}
	summary.Serial = header.Serial

	used, err := sharedSelection(opt.Dir)
	if err != nil {
		return rep, err
	}
	priv, strange, err := private(ctx, opt.Engine, root, workspace, snapshot, selections{side: "base", others: []selection{used}, logf: logf})
	if err != nil {
		return rep, err
	}
	cfg, err := discover.Load(checkout, rootDir, tofu)
	if err != nil {
		return rep, err
	}
	if file := lfsPointerRead(checkout, cfg); file != "" {
		feature = unsupported{file: file, what: pointerRead}
		rep.Result, rep.Findings = report.Unsupported, []report.Finding{feature.finding()}
		return rep, nil
	}
	if refused, err := refuse(&rep, files.configuration(checkout, modules(cfg)...), logf); refused || err != nil {
		return rep, err
	}
	logf("planning the base branch with refresh")
	full, err := planAndShow(ctx, priv, filepath.Join(tmp, "full.plan"), engine.PlanOptions{Refresh: true})
	if err != nil {
		return rep, explain(strange, err)
	}
	found := planDifferences(full)
	unread, err := notBelieved(full, snapshot, tofu)
	if err != nil {
		return rep, err
	}
	if len(unread) > 0 {
		found.unread(unread)
		logf("%d resources are not in the configuration, and their provider has no settings there: it was asked without any, so what it said of them is not believed, "+
			"and the state keeps them. That the configuration lacks them is a difference", len(unread))
	}
	// Of what the engine lists as drift, the addresses that nobody changed
	// when the plan read them: the state has them in another form than the
	// provider reads them.
	form := discover.RepresentationOnlyAddresses(full.ResourceDrift)
	if opt.fake != nil {
		for _, a := range opt.fake.drifted {
			found.add(a, true, false)
		}
		for _, a := range opt.fake.form {
			found.add(a, true, false)
		}
		form = union(form, opt.fake.form)
	}

	// Leave out what is in flight: a transaction that holds an address has
	// not ended, and one that released it after the position was read may
	// have changed it while the plan was made.
	reg, _, err = c.Load(ctx)
	if err != nil {
		return rep, fmt.Errorf("read the coordinator: %w", err)
	}
	reg = registry.Expire(reg, plan.now()) // as the next reservation would see it
	if reg.Floor > seq {
		return rep, fmt.Errorf("the log has forgotten transactions that ended after position %d, where this run began: run reconcile again", seq)
	}
	flying, err := inFlight(reg, seq)
	if err != nil {
		return rep, err
	}
	skipped := map[string][]report.TxRef{}
	// same are the addresses that the state has in another form than the
	// provider reads them, and that nobody changed. The state is brought up to
	// date there like at the drifted ones, and that is all they share. The
	// plan says which they are for a dry run; for a run that reads the objects
	// again, what it reads does (below).
	var compared, drifted, same, differing []string
	for _, a := range found.addresses() {
		d := found[a]
		holders, err := flying.holders(a)
		switch {
		case err != nil:
			return rep, err
		case len(holders) > 0 && (d.drift || d.change):
			skipped[a] = holders
		case len(holders) > 0:
		default:
			compared = append(compared, a)
			switch {
			case d.drift && slices.Contains(form, a):
				same = append(same, a)
			case d.drift:
				drifted = append(drifted, a)
			}
			if d.change {
				differing = append(differing, a)
			}
		}
	}
	summary.Drifted = len(drifted)
	w := &reconcileWorkspace{
		shared: shared, private: priv, stateFile: statePath(root, workspace), tmp: tmp, snapshot: snapshot, origins: origins(full),
		tx: registry.Tx{
			ID: newID(plan.now()), Kind: "repair", Actor: reconcileActor, BaseSHA: rep.BaseSHA, HeadSHA: rep.BaseSHA,
			Lineage: header.Lineage, BaseSerial: header.Serial, SnapshotSeq: seq, Engine: shared.String(),
		},
	}
	// Of what drifted, the entries that stay as they are: the provider can have
	// looked in another place than where the objects are.
	var away, uncompared []string
	if len(drifted) > 0 {
		tree, err := git(ctx, repo, "rev-parse", "--verify", rep.BaseSHA+"^{tree}")
		if err != nil {
			return rep, err
		}
		earlier := &lookBack{
			from: applications{
				plan: plan, c: c, binary: opt.Engine, dir: opt.Dir, repo: repo, rootDir: rootDir, tmp: tmp, tofu: tofu,
				inputs: inputs, others: []selection{used}, workspace: workspace, snapshot: snapshot,
			},
			base: rep.BaseSHA, tree: tree, now: discover.Side{Config: cfg, Checkout: checkout, Root: rootDir, Workspace: workspace},
			reg: reg, seq: seq, verified: verified, under: w.origins, drift: filter(found.addresses(), func(a string) bool { return found[a].drift }),
			again: func(ctx context.Context, addresses []string) ([]byte, error) {
				return w.readAgain(ctx, root, workspace, addresses)
			},
		}
		if away, uncompared, err = earlier.elsewhere(ctx, drifted); err != nil {
			return rep, err
		}
		uncompared = filter(uncompared, func(a string) bool { return slices.Contains(goneFrom(full), a) })
	}
	if err := refusedLoss(opt.AcceptLoss, away); err != nil {
		return rep, err
	}
	away = without(away, opt.AcceptLoss)
	drifted = without(drifted, away)
	// What the state had where something differs, for the cause: afterwards
	// the state has what was read.
	before, err := digestsBefore(ctx, c, snapshot, slices.Concat(drifted, same, differing))
	if err != nil {
		return rep, err
	}

	// State differs from reality: bring the state up to date.
	var repaired []string
	if len(drifted)+len(same) > 0 && !opt.DryRun {
		refused, err := opt.repair(ctx, plan, w, union(drifted, same))
		// The transaction is shown even if it failed: the log has it.
		if tx, ok := w.registered(ctx, c); ok {
			rep.Transaction = &report.Transaction{
				ID: tx.ID, Kind: tx.Kind, Status: string(tx.Status), BaseSerial: tx.BaseSerial, PlanDigest: tx.PlanDigest,
			}
			summary.StateRepairTx = tx.ID
		}
		if err != nil {
			rep.Findings = append(rep.Findings, foreignWrite(err, report.Action{Action: "retry", Command: []string{"tfbraid", "reconcile"}})...)
			return rep, err
		}
		for a, refs := range refused {
			skipped[a] = refs
		}
		settled := func(a string) bool { return refused[a] == nil }
		// The plan read the objects, and the repair has read them a second
		// time and written what it read. An object that was changed or deleted
		// in between is in the state as it is now: that is drift, whatever the
		// plan called it. So what was read is compared with what the state
		// had, by the rule that the plan's entries were told apart with.
		changed, err := state.Changed(snapshot, w.refreshed, filter(same, settled), discover.SameButEmpty)
		if err != nil {
			return rep, fmt.Errorf("the state is up to date, but what was read could not be compared with what it had: %w", err)
		}
		if len(changed) > 0 {
			logf("%d resources that the plan found in another form only are not what the state had when they were read again: they are drift", len(changed))
			drifted = union(drifted, changed)
			same = filter(same, func(a string) bool { return !slices.Contains(changed, a) })
			summary.Drifted += len(changed)
		}
		repaired = filter(drifted, settled)
		compared, drifted, differing = filter(compared, settled), repaired, filter(differing, settled)
		same = filter(same, settled)
	}
	summary.Checked, summary.Repaired, summary.ConfigDifferences, summary.Skipped = len(compared), len(repaired), len(differing), len(skipped)
	if summary.RepresentationOnly = len(same); len(same) > 0 {
		how := "It is up to date now"
		if opt.DryRun {
			how = "A run without -dry-run brings it up to date"
		}
		logf("the state had %d resources in another form than the provider reads them, a null value against an empty collection. "+
			"%s. Nobody changed them: they are no drift", len(same), how)
	}

	// Config differs from reality: apply the base branch, if that was asked
	// for. The state has what is real at these addresses by now.
	var applied []string
	var repair report.Report
	if ask := without(differing, away); opt.Apply && len(ask) > 0 {
		if repair, err = opt.applyBase(ctx, rep.BaseSHA, ask, away); repair.Transaction != nil {
			rep.Transaction = repair.Transaction
		}
		rep.Writes, rep.Footprint = repair.Writes, repair.Footprint
		if err != nil {
			rep.Findings = repair.Findings
			return rep, err
		}
		if ended(repair) && repair.Result == report.OK {
			wrote := func(a string) bool {
				return slices.ContainsFunc(repair.Writes, func(w report.Write) bool { return w.Address == a })
			}
			applied = filter(differing, wrote)
		}
	}
	summary.Applied = len(applied)
	left := filter(differing, func(a string) bool { return !slices.Contains(applied, a) })

	var outputs []report.Finding
	// Outputs follow, as at a landing: after a repair, and whenever the plan
	// showed one that is not as the state has it.
	if !opt.DryRun && (len(repaired)+len(same) > 0 || ended(repair) || outputsDiffer(full)) {
		outputs = opt.settleOutputs(ctx, plan, rep.BaseSHA, without(compared, away))
	}

	// Who caused what is left, and what was repaired.
	var candidates []candidate
	whole := true // every transaction that could be the cause is known
	if len(drifted)+len(differing) > 0 {
		// What the registry has forgotten since the last verified position is
		// in the history.
		sinceLast := past{c: c, after: last, since: lastTime}
		var view registry.Registry
		if view, whole, err = sinceLast.with(ctx, reg); err != nil {
			return rep, err
		}
		if candidates, err = attributable(ctx, c, view, last, seq); err != nil {
			return rep, err
		}
	}
	causes := attributeAll(union(drifted, differing), candidates, !whole, func(a string) *stateAt {
		if before == nil {
			return nil
		}
		// At an address of representation only the real object was as the
		// state had it.
		return &stateAt{digest: before[a], drift: found[a].drift && !slices.Contains(same, a)}
	})
	for _, a := range away {
		// Nobody changed the object, as far as anybody knows, and it is not
		// put down to a transaction, however often it is reported.
		causes[a] = report.Cause{Kind: "unknown"}
	}
	stateDrift := report.Finding{
		Code:    "STATE_DRIFT",
		Message: "The state did not have these resources as they really are. It is up to date now; no resource was changed.",
	}
	if opt.DryRun {
		stateDrift.Blocking = true
		stateDrift.Message = "The state does not have these resources as they really are. A run without -dry-run brings it up to date and changes no resource."
		stateDrift.NextActions = []report.Action{{Action: "retry", Command: []string{"tfbraid", "reconcile"}}}
	}
	applyBase := report.Action{Action: "apply_base", Command: []string{"tfbraid", "reconcile", "-apply"}}
	if t := repair.Transaction; t != nil && !ended(repair) && t.PlanDigest != "" {
		// The plan of the repair is made, and this approves it.
		applyBase.Command = append(applyBase.Command, "-digest", t.PlanDigest)
	}
	configDrift := report.Finding{
		Code: "CONFIG_DRIFT", Blocking: true,
		Message: "The configuration of the base branch and the real resources differ here. Changing a resource needs an approval: " +
			"change the configuration to what is there with a pull request, or have the base branch applied to these resources " +
			"with \"tfbraid reconcile -apply\".",
		NextActions: []report.Action{{Action: "repair_config"}, applyBase},
	}
	// Whoever approves the repair has to know with what it would destroy.
	withoutSettings := configDrift
	withoutSettings.Message = "The configuration of the base branch does not have these resources, and it has no settings for their provider either. " +
		"The state has them; whether they exist was asked without settings, and nothing says where the provider looked. " +
		"\"tfbraid reconcile -apply\" would destroy what it finds that way, which can be another object of the same name in another region or account. " +
		"Unless the provider takes its settings from the environment, or needs none, put its provider block back into the base branch first."
	if len(away) > 0 {
		configDrift.Message += " This run keeps the entries of other resources (STATE_DRIFT with the next action ask_human). " +
			"Settle those first: where one of the resources here reads such an entry, -apply changes nothing until then, or changes it by what may be the wrong object."
	}
	kept := configDrift
	kept.Message, kept.NextActions = keptInConfig, []report.Action{{Action: "ask_human"}}
	isAway := func(a string) bool { return slices.Contains(away, a) }
	isUnread := func(a string) bool { return slices.Contains(unread, a) }
	isRead := func(a string) bool { return !isUnread(a) && !isAway(a) }
	nowApplied := report.Finding{
		Code:    "CONFIG_DRIFT",
		Message: "The real resources were not as the configuration of the base branch wants them here. They are now: the base branch was applied to them.",
	}
	rep.Findings = slices.Concat(byCause(configDrift, filter(left, isRead), causes), byCause(withoutSettings, filter(left, isUnread), causes),
		byCause(kept, filter(left, isAway), causes),
		byCause(nowApplied, applied, causes), byCause(stateDrift, without(drifted, uncompared), causes))
	stateDrift.Message += neverCompared
	rep.Findings = append(rep.Findings, byCause(stateDrift, filter(drifted, func(a string) bool { return slices.Contains(uncompared, a) }), causes)...)
	if len(away) > 0 {
		rep.Findings = append(rep.Findings, staysElsewhere(away))
	}
	if len(skipped) > 0 {
		rep.Findings = append(rep.Findings, notSettled(skipped))
	}
	rep.Findings = slices.Concat(rep.Findings, outputs, repair.Findings)
	if len(left)+len(away) > 0 || opt.DryRun && len(drifted) > 0 {
		rep.Result = report.NeedsAttention
	}
	if repair.Result != "" && repair.Result != report.OK {
		// The repair waits for an approval or for another transaction, or it
		// failed: that is what there is to do next.
		rep.Result = repair.Result
	}
	rep.Reconciliation = summary
	v := coord.Verification{
		Seq: seq, Serial: header.Serial, CommitSHA: rep.BaseSHA, At: rep.GeneratedAt,
		Checked: summary.Checked, Drifted: summary.Drifted, Repaired: summary.Repaired,
		ConfigDifferences: summary.ConfigDifferences, Skipped: summary.Skipped,
	}
	atFault := opt.atFault(ctx, repo, rep.BaseSHA, causes, drifted, candidates)
	for a, cause := range causes {
		switch {
		case cause.Kind == "transaction" && atFault[a]:
			v.ByTransaction++
			v.Transactions = union(v.Transactions, []string{cause.Tx})
		case cause.Kind == "outside":
			v.ByOutside++
		default:
			v.ByUnknown++
		}
	}
	if opt.DryRun {
		err = opt.judge(ctx, &rep, plan.now(), verified, v)
		return rep, err
	}
	if summary.Recorded, err = recordVerification(ctx, c, v); err != nil {
		return rep, fmt.Errorf("record the verification: %w", err)
	}
	if !summary.Recorded {
		logf("position %d of the log was verified before; this run is not recorded", seq)
	}
	err = opt.judge(ctx, &rep, plan.now(), verified, v)
	return rep, err
}

func notSupported(rep report.Report, message string) report.Report {
	rep.Result = report.Unsupported
	rep.Findings = []report.Finding{{Code: "UNSUPPORTED", Blocking: true, Message: message}}
	return rep
}

// digestsBefore returns the digests, as tx_writes has them (DESIGN.md 13.3),
// of what the state has at the addresses. The result is nil if they cannot
// be told: a coordinator that may only be read, as for a dry run, has no key
// before a run that may write has made one. The causes are then told by
// position alone.
func digestsBefore(ctx context.Context, c coord.Coordinator, snapshot []byte, addresses []string) (map[string]string, error) {
	if len(addresses) == 0 {
		return nil, nil
	}
	key, err := c.DigestKey(ctx)
	if errors.Is(err, coord.ErrReadOnly) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the coordinator: %w", err)
	}
	return state.Digests(snapshot, key, addresses)
}

// ended reports whether the transaction of a report has ended as LANDED.
func ended(rep report.Report) bool {
	return rep.Transaction != nil && rep.Transaction.Status == string(registry.Landed)
}

// outputsDiffer reports whether a plan changes an output.
func outputsDiffer(plan *tfjson.Plan) bool {
	for _, c := range plan.OutputChanges {
		if c != nil && !c.Actions.NoOp() {
			return true
		}
	}
	return false
}

// settleOutputs brings the outputs that read the compared addresses up to
// date, the way a landing does (DESIGN.md 13.7): with a plan of their inputs
// without refresh, and only if that plan changes no resource. So an output
// whose input still differs from the configuration, or belongs to a
// transaction that has not landed, is left as it is.
//
// The plan is made in the work tree, as a landing makes it. If that is not at
// the commit that was compared, nothing is done. A failure is a warning: the
// run has done what it is for, and the next one sees the outputs again. A
// work tree with a pointer of Git LFS does not pass by itself, so there is a
// note in the report for it.
func (opt ReconcileOptions) settleOutputs(ctx context.Context, plan PlanOptions, base string, compared []string) []report.Finding {
	head, err := git(ctx, opt.Dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err == nil && head != base {
		plan.logf("outputs are left as they are: the work tree is not at the commit that was compared (%s)", base)
		return nil
	}
	if err == nil {
		err = LandOptions{Dir: opt.Dir, Engine: opt.Engine, LeaveLFS: opt.LeaveLFS, Now: opt.Now, Log: opt.Log}.settleOutputs(ctx, compared)
	}
	var pointer unsupported
	if errors.As(err, &pointer) && pointer.what == pointerInTree {
		plan.logf("outputs are left as they are: %v", pointer)
		return []report.Finding{outputsLeft()}
	}
	if err != nil {
		plan.logf("warning: outputs could not be brought up to date. A plan shows them as changes, and the next run tries again: %v", err)
	}
	return nil
}

// applyBase applies the configuration of the base commit to the addresses
// where reconcile found it to differ from the real resources (DESIGN.md 13.9,
// step 4). It is an apply like any other, with base and head the same commit
// and the addresses as what belongs to the transaction: footprint with real
// objects, approval by plan digest, reservation, journal, record of writes,
// and commit are those of Apply. The transaction is of kind repair.
//
// What it applied is the base branch, so there is no merge to wait for: the
// transaction lands at once, also when the apply failed part way. What is
// left then differs still, and the next run finds it.
//
// away are the entries that the run keeps because their objects may be in
// another place. A repair that writes at one of them is refused (writesAtKept).
//
// The report is that of the apply, with the findings worded for a repair.
func (opt ReconcileOptions) applyBase(ctx context.Context, base string, addresses, away []string) (report.Report, error) {
	plan := PlanOptions{
		Dir: opt.Dir, Base: base, Head: base, Engine: opt.Engine, Inputs: opt.Inputs, Coordinator: opt.Coordinator,
		LeaveLFS: opt.LeaveLFS, Now: opt.Now, Log: opt.Log, Strict: opt.Strict, repair: addresses, away: away,
	}
	plan.logf("planning the base branch for %d resources that are not as it wants them", len(addresses))
	rep, err := Apply(ctx, ApplyOptions{
		PlanOptions: plan, Actor: opt.Actor, Digest: opt.Digest, AutoApprove: opt.AutoApprove,
		AllowUntestedEngine: opt.AllowUntestedEngine, Registry: opt.Registry,
	})
	again := []string{"tfbraid", "reconcile", "-apply"}
	for i, f := range rep.Findings {
		switch {
		case f.Code == "PLAN_CHANGED" && opt.Digest == "":
			rep.Findings[i].Message = "The repair is planned, and nothing of it is reserved or applied. Review what it would write, " +
				"then run reconcile again with -apply, -digest, and the digest of this plan."
		case f.Code == "PLAN_CHANGED":
			rep.Findings[i].Message = "The plan of the repair is not the one that was approved. Review it and approve its digest."
		case f.Code == "PARTIAL_APPLY":
			rep.Findings[i].Message += " Reconcile lands it all the same: what it applied is the base branch, which waits for no merge. " +
				"The next run finds what still differs."
			rep.Findings[i].NextActions = []report.Action{{Action: "retry", Command: again}}
		}
	}
	if err != nil || rep.Transaction == nil {
		return rep, err
	}
	id := rep.Transaction.ID
	switch rep.Transaction.Status {
	case "PLANNED":
		if len(rep.Writes) == 0 {
			// The differences are gone since they were found: nothing is
			// planned, and there is nothing to approve.
			rep.Result, rep.Transaction = report.OK, nil
			rep.Findings = slices.DeleteFunc(rep.Findings, func(f report.Finding) bool { return f.Code == "PLAN_CHANGED" })
		}
	case string(registry.Committed), string(registry.Partial):
		// The outputs are settled by the run, with all that it compared.
		landed, err := Land(ctx, LandOptions{Dir: opt.Dir, Engine: opt.Engine, Coordinator: opt.Coordinator, TxID: id, SkipOutputs: true, Now: opt.Now, Log: opt.Log})
		if err != nil {
			return rep, fmt.Errorf("the base branch is applied as transaction %s, which still holds what it wrote: \"tfbraid land %s\" releases it: %w", id, id, err)
		}
		rep.Transaction.Status = landed.Transaction.Status
	}
	return rep, nil
}

func filter(list []string, keep func(string) bool) []string {
	var out []string
	for _, s := range list {
		if keep(s) {
			out = append(out, s)
		}
	}
	return out
}

// differences is what a full plan with refresh says about each managed
// resource instance. drift: the state is not as the real object, or the real
// object is gone. change: the configuration would change what is there.
type differences map[string]struct{ drift, change bool }

func (d differences) add(address string, drift, change bool) {
	e := d[address]
	e.drift, e.change = e.drift || drift, e.change || change
	d[address] = e
}

func (d differences) addresses() []string {
	out := make([]string, 0, len(d))
	for a := range d {
		out = append(out, a)
	}
	slices.Sort(out)
	return out
}

// planDifferences reads a plan that was made with refresh. An address without
// a difference is in the result, too: it was looked at.
func planDifferences(plan *tfjson.Plan) differences {
	d := differences{}
	for _, rc := range plan.ResourceChanges {
		if rc.Mode != tfjson.ManagedResourceMode || rc.Change == nil {
			continue
		}
		// An import that changes nothing else still changes the state.
		d.add(rc.Address, false, !rc.Change.Actions.NoOp() || rc.Change.Importing != nil)
	}
	for _, rc := range plan.ResourceDrift {
		if rc.Mode != tfjson.ManagedResourceMode || rc.Change == nil {
			continue
		}
		// A move alone is listed here, too, without a difference.
		d.add(rc.Address, !rc.Change.Actions.NoOp(), false)
	}
	return d
}

// goneFrom returns the addresses at which a plan with refresh found no object
// any more.
func goneFrom(plan *tfjson.Plan) (out []string) {
	for _, rc := range plan.ResourceDrift {
		if rc.Change != nil && rc.Change.Actions.Delete() {
			out = append(out, rc.Address)
		}
	}
	return out
}

// unread corrects d for the objects that the configuration does not have and
// that the engine read without settings (notBelieved): that one was not found,
// or is another, says nothing about the object, and must not reach the state.
// That the configuration does not have them is certain, whatever
// was read. A plan does not even list one that it did not find, so the
// addresses are those of the state.
func (d differences) unread(addresses []string) {
	for _, a := range addresses {
		d[a] = struct{ drift, change bool }{false, true}
	}
}

// flight are the transactions whose footprints are not settled.
type flight []struct {
	ref report.TxRef
	fp  *footprint.Footprint
}

// inFlight returns the transactions that hold their footprint, or released it
// after the log position seq.
func inFlight(reg registry.Registry, seq int64) (flight, error) {
	var out flight
	for _, tx := range reg.Txs {
		if !tx.Status.Holds() && tx.ReleasedSeq <= seq {
			continue
		}
		fp, err := footprint.New(tx.Claims)
		if err != nil {
			return nil, fmt.Errorf("transaction %s: %w", tx.ID, err)
		}
		out = append(out, struct {
			ref report.TxRef
			fp  *footprint.Footprint
		}{report.TxRef{Tx: tx.ID, Status: string(tx.Status), PRRef: tx.PRRef}, fp})
	}
	return out, nil
}

// touches reports whether a footprint has a claim that a claim on the address
// in the given mode conflicts with. Asked with a write, that is any claim on
// the address, on a module or block that holds it, or on the whole state;
// asked with a read, it is a write among those.
func touches(fp *footprint.Footprint, address string, mode footprint.Mode) (bool, error) {
	probe, err := footprint.New([]footprint.Claim{{Key: footprint.Addr(address), Mode: mode}})
	if err != nil {
		return false, err
	}
	return len(footprint.Conflicts(probe, fp)) > 0, nil
}

// holders returns the transactions in flight that read or write the address:
// those that a reservation of it would be refused for.
func (f flight) holders(address string) ([]report.TxRef, error) {
	var out []report.TxRef
	for _, t := range f {
		hit, err := touches(t.fp, address, footprint.Write)
		if err != nil {
			return nil, err
		}
		if hit {
			out = append(out, t.ref)
		}
	}
	return out, nil
}

// candidate is a transaction that a difference can be put down to.
type candidate struct {
	tx     registry.Tx
	writes []coord.Write // what it recorded as written
	fp     *footprint.Footprint
}

// wrote returns the record of the candidate for an address.
func (c candidate) wrote(address string) (coord.Write, bool) {
	i := slices.IndexFunc(c.writes, func(w coord.Write) bool { return w.Address == address })
	if i < 0 {
		return coord.Write{}, false
	}
	return c.writes[i], true
}

// left returns the record of the candidate for an address if it says what
// the transaction left there: its apply ended, and it got as far as this
// address.
func (c candidate) left(address string) (coord.Write, bool) {
	w, ok := c.wrote(address)
	return w, ok && w.Outcome != "" && w.Outcome != "not_started"
}

// refreshOnly reports whether a transaction is a repair that changed no
// resource: one that read real objects again and wrote them to the state. Its
// digest says so, and names what it read. The other repairs apply the base
// branch, and are transactions like any other.
func refreshOnly(tx registry.Tx) bool {
	return tx.Kind == "repair" && tx.PlanDigest == refreshDigest(writtenAddresses(tx))
}

// attributable returns the transactions that were released after the last
// verified position and up to seq, the latest first, with what they wrote.
// Earlier ones were looked at by the run that verified that position, and
// later ones are in flight. The repairs of the state are left out: they
// change no resource. A repair that applied the base branch is in. reg is the
// registry with what it has forgotten since that position (past.with).
func attributable(ctx context.Context, c coord.Coordinator, reg registry.Registry, last, seq int64) ([]candidate, error) {
	var out []candidate
	for _, tx := range reg.Txs {
		// An aborted transaction never started.
		if tx.Status != registry.Landed || tx.ReleasedSeq <= last || tx.ReleasedSeq > seq || refreshOnly(tx) {
			continue
		}
		fp, err := footprint.New(tx.Claims)
		if err != nil {
			return nil, fmt.Errorf("transaction %s: %w", tx.ID, err)
		}
		writes, err := c.Writes(ctx, tx.ID)
		if err != nil {
			return nil, fmt.Errorf("read what transaction %s wrote: %w", tx.ID, err)
		}
		out = append(out, candidate{tx: tx, writes: writes, fp: fp})
	}
	slices.SortFunc(out, func(a, b candidate) int { return int(b.tx.ReleasedSeq - a.tx.ReleasedSeq) })
	return out, nil
}

// stateAt is what a run knows about an address beyond the log.
type stateAt struct {
	// digest is the digest, as tx_writes has them, of what the state had at
	// the address when the run read it.
	digest string
	// drift says that the real object was not as that state had it.
	drift bool
}

// attribute names the likely cause of a difference at an address.
//
// By digest, where the log has what a candidate left at the address (13.3)
// and st says what the state had: see byDigest. Else by position: the latest
// candidate that wrote the address, else the latest that read it, else a
// change from outside. pruned says that transactions that could have been
// candidates are gone, from the history as well; without a match the cause is
// then not known.
func attribute(address string, candidates []candidate, pruned bool, st *stateAt) (report.Cause, error) {
	if st != nil {
		if cause, ok := byDigest(address, candidates, *st); ok {
			return cause, nil
		}
	}
	var reader *registry.Tx
	for _, cand := range candidates {
		by := ""
		if _, ok := cand.wrote(address); ok {
			by = "writes"
		} else if wrote, err := touches(cand.fp, address, footprint.Read); err != nil {
			return report.Cause{}, err
		} else if wrote {
			by = "footprint"
		}
		if by != "" {
			return report.Cause{Kind: "transaction", Tx: cand.tx.ID, PRRef: cand.tx.PRRef, By: by}, nil
		}
		if read, err := touches(cand.fp, address, footprint.Write); err != nil {
			return report.Cause{}, err
		} else if read && reader == nil {
			reader = &cand.tx
		}
	}
	switch {
	case reader != nil:
		return report.Cause{Kind: "transaction", Tx: reader.ID, PRRef: reader.PRRef, By: "read"}, nil
	case pruned:
		return report.Cause{Kind: "unknown"}, nil
	}
	return report.Cause{Kind: "outside"}, nil
}

// byDigest tells the cause of a difference at an address from what the
// candidates, the latest first, recorded as left there. ok is false if the
// records do not tell, and the position decides.
//
//   - No candidate recorded what it left: the position decides.
//   - The state had what the latest of them left, and the real object was not
//     as that: the transaction ended with state and object in line, and the
//     object changed afterwards. A change from outside. Only a write that the
//     transaction recorded as applied says so: after one that failed or is in
//     doubt, the object may never have been as the state had it.
//   - The state had what the latest left, and the real object was as that:
//     what the transaction applied is what differs from the configuration.
//     The transaction.
//   - The state had what none of them left: something wrote the state after
//     them that recorded nothing. Not known.
//   - The state had what an earlier one left: the position decides.
func byDigest(address string, candidates []candidate, st stateAt) (cause report.Cause, ok bool) {
	var latest *candidate
	var write coord.Write
	known := false // the state had what one of them left
	for i, cand := range candidates {
		w, ok := cand.left(address)
		if !ok {
			continue
		}
		if latest == nil {
			latest, write = &candidates[i], w
		}
		known = known || w.AfterDigest == st.digest
	}
	switch {
	case latest == nil:
		return report.Cause{}, false
	case !known:
		return report.Cause{Kind: "unknown"}, true
	case write.AfterDigest != st.digest:
		return report.Cause{}, false
	case st.drift && write.Outcome == "applied":
		return report.Cause{Kind: "outside"}, true
	}
	return report.Cause{Kind: "transaction", Tx: latest.tx.ID, PRRef: latest.tx.PRRef, By: "writes"}, true
}

// attributeAll returns the likely cause of the difference at each address.
// at says what the state had there, or nil if that is not known. If a cause
// cannot be told because a footprint in the log is invalid, it is unknown.
func attributeAll(addresses []string, candidates []candidate, pruned bool, at func(string) *stateAt) map[string]report.Cause {
	causes := map[string]report.Cause{}
	for _, a := range addresses {
		cause, err := attribute(a, candidates, pruned, at(a))
		if err != nil {
			cause = report.Cause{Kind: "unknown"}
		}
		causes[a] = cause
	}
	return causes
}

// byCause returns one finding like kind for each cause of the differences at
// the addresses, in the order of the addresses.
func byCause(kind report.Finding, addresses []string, causes map[string]report.Cause) []report.Finding {
	var out []report.Finding
	for _, a := range addresses {
		cause := causes[a]
		i := slices.IndexFunc(out, func(f report.Finding) bool { return *f.Cause == cause })
		if i < 0 {
			f := kind
			f.Cause = &cause
			out, i = append(out, f), len(out)
		}
		out[i].Addresses = append(out[i].Addresses, a)
	}
	return out
}

// notSettled is the finding for differences that were left alone because a
// transaction is in the way.
func notSettled(skipped map[string][]report.TxRef) report.Finding {
	f := report.Finding{
		Code: "NOT_SETTLED",
		Message: "A transaction holds these resources, waits for them, or released them while reconcile ran. " +
			"What differs here is not settled yet and was left alone. The next run looks at it again.",
	}
	var holding []string
	for a, refs := range skipped {
		f.Addresses = append(f.Addresses, a)
		for _, ref := range refs {
			if !slices.Contains(f.ConflictsWith, ref) {
				f.ConflictsWith = append(f.ConflictsWith, ref)
				// A waiting one is no transaction of the log yet.
				if status := registry.Status(ref.Status); status.Holds() && ref.Status != "WAITING" {
					holding = append(holding, ref.Tx)
				}
			}
		}
	}
	slices.Sort(f.Addresses)
	slices.SortFunc(f.ConflictsWith, func(a, b report.TxRef) int { return strings.Compare(a.Tx, b.Tx) })
	slices.Sort(holding)
	again := []string{"tfbraid", "reconcile"}
	if len(holding) > 0 {
		f.NextActions = []report.Action{{Action: "wait", AfterTx: holding, Command: again}}
	} else {
		f.NextActions = []report.Action{{Action: "retry", Command: again}}
	}
	return f
}

// reconcileWorkspace is what the repair of the state works with.
type reconcileWorkspace struct {
	shared, private *engine.Dir
	stateFile       string // of the private workspace
	tmp             string
	snapshot        []byte
	tx              registry.Tx
	reserved        bool
	// refreshed is the private state as the repair read it after the engine
	// had read the real objects again: what was committed.
	refreshed []byte
	// origins has, for each address to which the plan of the base branch
	// moves an object, the address that the state has the object under.
	origins map[string]string
}

// bothAddresses returns the addresses with those that their objects are moved
// from, sorted. The repair holds, reads, and commits both addresses of such an
// object (DESIGN.md 13.9): the engine reads a moved object only if it is told
// both, and writes it under the new address. Committed there alone, it would
// stay in the shared state under the old address as well, and the next plan
// would destroy the one object for being there twice.
func (w *reconcileWorkspace) bothAddresses(addresses []string) []string {
	out := slices.Clone(addresses)
	for _, a := range addresses {
		if from, moved := w.origins[a]; moved {
			out = append(out, from)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// origins reads from a plan which objects it moves: new address to old.
func origins(plan *tfjson.Plan) map[string]string {
	out := map[string]string{}
	if plan == nil {
		return out
	}
	for _, rc := range plan.ResourceChanges {
		if rc.Mode == tfjson.ManagedResourceMode && rc.PreviousAddress != "" && rc.PreviousAddress != rc.Address {
			out[rc.Address] = rc.PreviousAddress
		}
	}
	return out
}

// registered returns the transaction of the repair as the log has it now.
func (w *reconcileWorkspace) registered(ctx context.Context, c coord.Coordinator) (registry.Tx, bool) {
	if !w.reserved {
		return registry.Tx{}, false
	}
	reg, _, err := c.Load(context.WithoutCancel(ctx))
	if err != nil {
		return w.tx, true
	}
	if tx, err := findAnywhere(context.WithoutCancel(ctx), c, reg, w.tx.ID); err == nil {
		return tx, true
	}
	return w.tx, true
}

// refreshDigest identifies what a repair does, in the place of a plan digest:
// it reads these addresses again. No value is part of it.
func refreshDigest(addresses []string) string {
	sum := sha256.New()
	json.NewEncoder(sum).Encode([]any{"refresh", addresses})
	return "sha256:" + hex.EncodeToString(sum.Sum(nil))
}

// repair brings the shared state up to date at the given addresses, as a
// transaction of its own. It changes no resource: the engine reads the real
// objects again in the private workspace, and what it read is merged into the
// shared state like the writes of an apply (DESIGN.md 13.7, 13.9).
//
// Addresses that cannot be reserved are left alone and returned as refused,
// with the transactions in the way; the rest is repaired.
func (opt ReconcileOptions) repair(ctx context.Context, plan PlanOptions, w *reconcileWorkspace, addresses []string) (refused map[string][]report.TxRef, err error) {
	c, logf := opt.Coordinator, plan.logf
	refused = map[string][]report.TxRef{}
	var reserved registry.Registry
	// read are the addresses with those that their objects are moved from.
	var read []string
	for {
		read = w.bothAddresses(addresses)
		w.tx.Claims, w.tx.PlanDigest = nil, refreshDigest(read)
		for _, a := range read {
			w.tx.Claims = append(w.tx.Claims, footprint.Claim{Key: footprint.Addr(a), Mode: footprint.Write, Reason: "reconcile: the state differs from the real object"})
		}
		var decision registry.Decision
		reserved, err = coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
			if err := checkLineage(reg, w.tx.Lineage); err != nil {
				return reg, err
			}
			now := plan.now() // one reading of the clock for both, as in apply
			next, d, err := registry.Reserve(reg, w.tx, false, now, opt.Registry)
			decision = d
			return reserveAndForget(next, d, now, opt.Registry), err
		})
		if err != nil {
			return refused, fmt.Errorf("reserve: %w", err)
		}
		if decision.Outcome == registry.Granted {
			break
		}
		// Something came in the way since the registry was read. Leave those
		// addresses to the next run and go on with the others.
		before := len(refused)
		for _, b := range decision.Blockers {
			ref := report.TxRef{Tx: b.TxID, Status: cmpOr(string(b.Status), "WAITING"), PRRef: b.PRRef}
			for _, conflict := range b.Conflicts {
				held := strings.TrimPrefix(string(conflict.Mine.Key), "addr:")
				// An object is left alone under both of its addresses.
				for _, a := range addresses {
					if (a == held || w.origins[a] == held) && !slices.Contains(refused[a], ref) {
						refused[a] = append(refused[a], ref)
					}
				}
			}
		}
		if len(refused) == before {
			// Refused without a name, as when the log was pruned: all of it.
			for _, a := range addresses {
				refused[a] = []report.TxRef{}
			}
		}
		addresses = filter(addresses, func(a string) bool { return refused[a] == nil })
		if len(addresses) == 0 {
			return refused, nil
		}
	}
	w.reserved = true

	held, err := holderOf(ApplyOptions{PlanOptions: plan, Registry: opt.Registry}, reserved, w.tx.ID)
	if err != nil {
		return refused, err
	}
	stop := held.keepAlive()
	defer stop()
	for _, a := range opt.AcceptLoss {
		// Who took the word of the base branch for it is on record before the
		// state follows. Refused ones are left as they are.
		if !slices.Contains(addresses, a) {
			continue
		}
		who := coord.Event{At: plan.now(), Type: coord.EventAcceptLoss, Address: a, IDKey: coord.EventActor, IDValue: opt.Actor.Kind + ":" + opt.Actor.Name}
		if err := c.AppendEvent(ctx, w.tx.ID, who); err != nil {
			held.giveUp()
			return refused, fmt.Errorf("record who accepted what the base branch finds; nothing was changed: %w", err)
		}
		logf("%s: the state follows what the base branch finds, on the word of %s", a, who.IDValue)
	}
	logf("reading %d resources again as transaction %s", len(addresses), w.tx.ID)
	err = w.private.Refresh(ctx, read)
	if err == nil && opt.fake != nil && opt.fake.refreshed != nil {
		err = opt.fake.refreshed(w.stateFile)
	}
	var ours []byte
	if err == nil {
		// No file: the state was empty and still is.
		if ours, err = readState(w.private.Path, w.stateFile); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
	}
	if err != nil {
		held.giveUp() // nothing was written anywhere
		return refused, fmt.Errorf("read the real resources: %w", err)
	}
	// From here on the shared state is written. Entering APPLYING is a
	// compare-and-swap on the epoch: a process whose lease ran out while it
	// read cannot write what another transaction holds by now.
	if err := held.advance(registry.Applying); err != nil {
		return refused, fmt.Errorf("the reservation was lost before the state was written: %w", err)
	}
	after := context.WithoutCancel(ctx)
	w.refreshed = ours
	if err := commit(after, w.shared, w.tmp, w.snapshot, ours, read); err != nil {
		// No resource was changed, so there is nothing to recover: release.
		// The next run compares again whatever the state has by then.
		if end := held.advance(registry.Partial, registry.Landed); end != nil {
			logf("warning: could not release transaction %s; release it with \"tfbraid recover -release\": %v", w.tx.ID, end)
		}
		return refused, fmt.Errorf("write the refreshed state: %w", err)
	}
	if err := held.advance(registry.Applied, registry.Committed, registry.Landed); err != nil {
		return refused, fmt.Errorf("the state is up to date, but the transaction log could not be updated: %w", err)
	}
	return refused, nil
}

// recordVerification stores v. A position has one verification: if an earlier
// run stored one for it, this run is not recorded, and that is no error.
func recordVerification(ctx context.Context, c coord.Coordinator, v coord.Verification) (bool, error) {
	all, err := c.Verifications(ctx)
	if err != nil {
		return false, err
	}
	known := func(all []coord.Verification) bool {
		return slices.ContainsFunc(all, func(o coord.Verification) bool { return o.Seq == v.Seq })
	}
	if known(all) {
		return false, nil
	}
	if err := c.RecordVerification(ctx, v); err != nil {
		// Another run may have stored one in between.
		if all, again := c.Verifications(ctx); again == nil && known(all) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
