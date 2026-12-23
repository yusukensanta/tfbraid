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

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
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
	Coordinator coord.Coordinator
	// DryRun reports what a run would do. Nothing is reserved, written to the
	// state, or recorded.
	DryRun bool
	// Registry holds the time limits; the zero value stands for the defaults.
	Registry registry.Options
	Now      func() time.Time
	Log      io.Writer

	// fake is for tests. The built-in resources, which are all that the tests
	// have, are no real objects: nothing can differ from their state.
	fake *fakeReality
}

// fakeReality stands for real objects that are not as the state has them.
type fakeReality struct {
	// drifted are addresses to treat as the resource_drift of the plan.
	drifted []string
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
//     read into the shared state. No resource is changed.
//   - Where the configuration differs from reality, it only reports: that
//     would change a resource, which is for a person or an agent to decide.
//
// Addresses that a transaction holds, or released after the run began, are
// left out: what differs there is not settled yet. Each difference is put
// down to the latest transaction that touched the address since the last
// verified position of the log, else to a change from outside. At the end
// the position that was read first is recorded as verified.
func Reconcile(ctx context.Context, opt ReconcileOptions) (report.Report, error) {
	plan := PlanOptions{Coordinator: opt.Coordinator, Now: opt.Now, Log: opt.Log}
	logf, c := plan.logf, opt.Coordinator
	rep := report.New("reconcile", plan.now())
	if c == nil {
		return rep, errors.New("reconcile needs a coordinator")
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
	var last int64 // the last verified position; nothing is released at 0
	if n := len(verified); n > 0 {
		last = verified[n-1].Seq
		summary.LastVerifiedSeq = &last
	}
	repo, err := git(ctx, opt.Dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return rep, err
	}
	rootDir, err := git(ctx, opt.Dir, "rev-parse", "--show-prefix")
	if err != nil {
		return rep, err
	}
	rootDir = filepath.Clean(rootDir)
	if rep.BaseSHA, err = git(ctx, repo, "rev-parse", "--verify", opt.Base+"^{commit}"); err != nil {
		return rep, err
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
	summary.Serial = header.Serial

	// The state holds secrets: keep it in a directory of our own and delete it.
	tmp, err := os.MkdirTemp("", "tfbraid-")
	if err != nil {
		return rep, err
	}
	defer os.RemoveAll(tmp)
	checkout := filepath.Join(tmp, "base")
	if err := extract(ctx, repo, rep.BaseSHA, checkout); err != nil {
		return rep, err
	}
	root := filepath.Join(checkout, rootDir)
	if _, err := os.Stat(root); err != nil {
		return rep, fmt.Errorf("the commit %s has no root module %s: %w", opt.Base, rootDir, err)
	}
	if err := copyInputs(opt.Dir, root, inputs); err != nil {
		return rep, err
	}
	tofu := shared.Kind == engine.OpenTofu
	if why, err := discover.Unsupported(checkout, rootDir, tofu); err != nil {
		return rep, err
	} else if why != "" {
		return notSupported(rep, "The configuration uses "+why+", which tfbraid does not support."), nil
	}
	priv, err := private(ctx, opt.Engine, root, workspace, snapshot)
	if err != nil {
		return rep, err
	}
	cfg, err := discover.Load(checkout, rootDir, tofu)
	if err != nil {
		return rep, err
	}
	if file := lfsPointerRead(checkout, cfg); file != "" {
		return notSupported(rep, "The configuration uses the file "+file+", which Git LFS keeps: a plan would read its pointer in place of its content."), nil
	}
	logf("planning the base branch with refresh")
	full, err := planAndShow(ctx, priv, filepath.Join(tmp, "full.plan"), engine.PlanOptions{Refresh: true})
	if err != nil {
		return rep, err
	}
	found := planDifferences(full)
	if opt.fake != nil {
		for _, a := range opt.fake.drifted {
			found.add(a, true, false)
		}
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
	var drifted, differing []string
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
			summary.Checked++
			if d.drift {
				drifted = append(drifted, a)
			}
			if d.change {
				differing = append(differing, a)
			}
		}
	}
	summary.Drifted = len(drifted)

	// State differs from reality: bring the state up to date.
	var repaired []string
	if len(drifted) > 0 && !opt.DryRun {
		w := &reconcileWorkspace{
			shared: shared, private: priv, stateFile: statePath(root, workspace), tmp: tmp, snapshot: snapshot,
			tx: registry.Tx{
				ID: newID(plan.now()), Kind: "repair", Actor: reconcileActor, BaseSHA: rep.BaseSHA, HeadSHA: rep.BaseSHA,
				Lineage: header.Lineage, BaseSerial: header.Serial, SnapshotSeq: seq, Engine: shared.String(),
			},
		}
		refused, err := opt.repair(ctx, plan, w, drifted)
		// The transaction is shown even if it failed: the log has it.
		if tx, ok := w.registered(ctx, c); ok {
			rep.Transaction = &report.Transaction{
				ID: tx.ID, Kind: tx.Kind, Status: string(tx.Status), BaseSerial: tx.BaseSerial, PlanDigest: tx.PlanDigest,
			}
		}
		if err != nil {
			return rep, err
		}
		for a, refs := range refused {
			skipped[a] = refs
			summary.Checked--
		}
		settled := func(a string) bool { return refused[a] == nil }
		repaired = filter(drifted, settled)
		drifted, differing = repaired, filter(differing, settled)
	}
	summary.Repaired, summary.ConfigDifferences, summary.Skipped = len(repaired), len(differing), len(skipped)

	// Who caused what is left, and what was repaired.
	var candidates []candidate
	if len(drifted)+len(differing) > 0 {
		if candidates, err = attributable(ctx, c, reg, last, seq); err != nil {
			return rep, err
		}
	}
	pruned := reg.Floor > last
	stateDrift := report.Finding{
		Code:    "STATE_DRIFT",
		Message: "The state did not have these resources as they really are. It is up to date now; no resource was changed.",
	}
	if opt.DryRun {
		stateDrift.Blocking = true
		stateDrift.Message = "The state does not have these resources as they really are. A run without -dry-run brings it up to date and changes no resource."
		stateDrift.NextActions = []report.Action{{Action: "retry", Command: []string{"tfbraid", "reconcile"}}}
	}
	configDrift := report.Finding{
		Code: "CONFIG_DRIFT", Blocking: true,
		Message: "The configuration of the base branch and the real resources differ here. tfbraid does not apply this by itself: " +
			"change the configuration to what is there with a pull request, or have the base branch applied to these resources.",
		NextActions: []report.Action{{Action: "repair_config"}, {Action: "apply_base"}},
	}
	rep.Findings = append(byCause(configDrift, differing, candidates, pruned), byCause(stateDrift, drifted, candidates, pruned)...)
	if len(skipped) > 0 {
		rep.Findings = append(rep.Findings, notSettled(skipped))
	}
	if len(differing) > 0 || opt.DryRun && len(drifted) > 0 {
		rep.Result = report.NeedsAttention
	}
	rep.Reconciliation = summary
	if opt.DryRun {
		return rep, nil
	}

	v := coord.Verification{
		Seq: seq, Serial: header.Serial, CommitSHA: rep.BaseSHA, Drifted: summary.Drifted, Repaired: summary.Repaired, At: rep.GeneratedAt,
	}
	if summary.Recorded, err = recordVerification(ctx, c, v); err != nil {
		return rep, fmt.Errorf("record the verification: %w", err)
	}
	if !summary.Recorded {
		logf("position %d of the log was verified before; this run is not recorded", seq)
	}
	return rep, nil
}

func notSupported(rep report.Report, message string) report.Report {
	rep.Result = report.Unsupported
	rep.Findings = []report.Finding{{Code: "UNSUPPORTED", Blocking: true, Message: message}}
	return rep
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
	writes []string // the addresses of its recorded writes
	fp     *footprint.Footprint
}

// attributable returns the transactions that were released after the last
// verified position and up to seq, the latest first, with what they wrote.
// Earlier ones were looked at by the run that verified that position, and
// later ones are in flight. The transactions of Reconcile itself are left
// out: they change no resource.
func attributable(ctx context.Context, c coord.Coordinator, reg registry.Registry, last, seq int64) ([]candidate, error) {
	var out []candidate
	for _, tx := range reg.Txs {
		own := tx.Kind == "repair" && tx.Actor == reconcileActor
		// An aborted transaction never started.
		if tx.Status != registry.Landed || tx.ReleasedSeq <= last || tx.ReleasedSeq > seq || own {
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
		cand := candidate{tx: tx, fp: fp}
		for _, w := range writes {
			cand.writes = append(cand.writes, w.Address)
		}
		out = append(out, cand)
	}
	slices.SortFunc(out, func(a, b candidate) int { return int(b.tx.ReleasedSeq - a.tx.ReleasedSeq) })
	return out, nil
}

// attribute names the likely cause of a difference at an address: the latest
// candidate that wrote it, else the latest that read it, else a change from
// outside. pruned says that the log has forgotten transactions that could
// have been candidates; without a match the cause is then not known.
func attribute(address string, candidates []candidate, pruned bool) (report.Cause, error) {
	var reader *registry.Tx
	for _, cand := range candidates {
		by := ""
		if slices.Contains(cand.writes, address) {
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

// byCause returns one finding like kind for each cause of the differences at
// the addresses, in the order of the addresses. If the cause of an address
// cannot be told because a footprint in the log is invalid, it is unknown.
func byCause(kind report.Finding, addresses []string, candidates []candidate, pruned bool) []report.Finding {
	var out []report.Finding
	for _, a := range addresses {
		cause, err := attribute(a, candidates, pruned)
		if err != nil {
			cause = report.Cause{Kind: "unknown"}
		}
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
	if tx, ok := reg.Find(w.tx.ID); ok {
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
	for {
		w.tx.Claims, w.tx.PlanDigest = nil, refreshDigest(addresses)
		for _, a := range addresses {
			w.tx.Claims = append(w.tx.Claims, footprint.Claim{Key: footprint.Addr(a), Mode: footprint.Write, Reason: "reconcile: the state differs from the real object"})
		}
		var decision registry.Decision
		_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
			next, d, err := registry.Reserve(reg, w.tx, false, plan.now(), opt.Registry)
			decision = d
			return next, err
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
				if a := strings.TrimPrefix(string(conflict.Mine.Key), "addr:"); !slices.Contains(refused[a], ref) {
					refused[a] = append(refused[a], ref)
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

	held := &holder{opt: ApplyOptions{PlanOptions: plan, Registry: opt.Registry}, id: w.tx.ID}
	if err := held.load(ctx); err != nil {
		return refused, err
	}
	stop := held.keepAlive()
	defer stop()
	logf("reading %d resources again as transaction %s", len(addresses), w.tx.ID)
	err = w.private.Refresh(ctx, addresses)
	if err == nil && opt.fake != nil && opt.fake.refreshed != nil {
		err = opt.fake.refreshed(w.stateFile)
	}
	var ours []byte
	if err == nil {
		// No file: the state was empty and still is.
		if ours, err = os.ReadFile(w.stateFile); errors.Is(err, os.ErrNotExist) {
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
	if err := commit(after, w.shared, w.tmp, w.snapshot, ours, addresses); err != nil {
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
