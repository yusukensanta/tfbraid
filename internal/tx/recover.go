package tx

import (
	"context"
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
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// RecoverOptions says which transaction to recover.
type RecoverOptions struct {
	// Dir is the initialized root module. The commits of the transaction must
	// be in its repository.
	Dir         string
	Engine      string
	Coordinator coord.Coordinator
	TxID        string
	// Show only reports what the journal knows.
	Show bool
	// Release ends the transaction and frees its footprint without looking at
	// anything. It is for a person who has made sure that the state matches
	// the real resources.
	Release bool
	Now     func() time.Time
	Log     io.Writer
	// Inputs are the inputs outside git that the transaction was planned
	// with (PlanOptions.Inputs).
	Inputs []string
}

// journalled is what the journal says about one address.
type journalled struct {
	started bool
	// A create that ended tells the ID of the new object.
	idKey, id string
	// doubt: a create began and no end is recorded, so an object may exist that
	// nothing knows the ID of.
	doubt bool
	// errored: the create was reported as failed. The engine then keeps the
	// object, if there is one, in its state and marks it.
	errored bool
}

// journal reads the events of an apply. A replacement shows as a delete and a
// create of the same address, in either order.
func journal(events []coord.Event) map[string]journalled {
	out := map[string]journalled{}
	for _, e := range events {
		j := out[e.Address]
		switch {
		case e.Type == "apply_start":
			j.started = true
			if e.Action == "create" {
				j.doubt, j.errored = true, false
			}
		case e.Type == "apply_complete" && e.Action == "create":
			j.idKey, j.id, j.doubt = e.IDKey, e.IDValue, e.IDValue == ""
		case e.Type == "apply_errored" && e.Action == "create":
			// It can leave an object behind, too. Its ID is only in the state
			// of the process that applied.
			j.errored = true
		}
		out[e.Address] = j
	}
	return out
}

// Recover deals with a transaction whose process stopped during the apply: its
// state is lost, and the shared state does not have what it changed. Recover
// changes no real resource. It makes the shared state follow reality as far
// as the journal allows (DESIGN.md 13.7):
//
//   - What the state knows is read again, which covers updates and deletes,
//     finished or not.
//   - What was created with a recorded ID is imported.
//   - A create without a recorded end is left to a person: the object may
//     exist, and creating it again blindly could make a second one.
//
// Then the transaction becomes COMMITTED if the plan of its change has nothing
// left to do, and PARTIAL if a retry has to finish it.
func Recover(ctx context.Context, opt RecoverOptions) (report.Report, error) {
	plan := PlanOptions{Now: opt.Now, Log: opt.Log}
	now, logf, c := plan.now(), plan.logf, opt.Coordinator
	inputs, err := findInputs(ctx, opt.Dir, opt.Inputs)
	if err != nil {
		return report.Report{}, err
	}
	var tx registry.Tx
	// A dead process is only noticed when its lease is looked at.
	_, err = coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		reg = registry.Expire(reg, now)
		var err error
		tx, err = find(reg, opt.TxID, "")
		return reg, err
	})
	if err != nil {
		return report.Report{}, err
	}
	rep := txReport("recover", now, tx)
	switch {
	case tx.Status == registry.Quarantined, tx.Status == registry.Partial && (opt.Release || opt.Show):
	case tx.Status == registry.Partial:
		return rep, fmt.Errorf("transaction %s is PARTIAL: what it did is in the state already. Apply its change again, or land it", tx.ID)
	default:
		return rep, fmt.Errorf("transaction %s is %s: there is nothing to recover. "+
			"One that stops being renewed becomes QUARANTINED when its lease runs out, at %s",
			tx.ID, tx.Status, tx.LeaseUntil.Format(time.RFC3339))
	}
	events, err := c.Events(ctx, tx.ID)
	if err != nil {
		return rep, err
	}
	known := journal(events)
	written := writtenAddresses(tx)

	if opt.Show {
		var doubt []string
		started := 0
		for _, a := range written {
			if known[a].started {
				started++
			}
			if known[a].doubt {
				doubt = append(doubt, a)
			}
		}
		rep.Result = report.NeedsAttention
		rep.Findings = []report.Finding{{
			Code: "IN_DOUBT", Blocking: true, Addresses: doubt,
			Message: fmt.Sprintf("The transaction is %s. Of %d resources it was to change, %d were started. "+
				"The listed ones were being created when the record ends: their real objects may or may not exist.", tx.Status, len(written), started),
			NextActions: []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", tx.ID}}},
		}}
		return rep, nil
	}
	if opt.Release {
		err := opt.finish(ctx, &rep, tx, registry.Landed)
		return rep, err
	}

	// Shut out the process that held it, should it still run.
	var epoch int64
	if _, err := coord.Update(ctx, c, func(reg registry.Registry) (next registry.Registry, err error) {
		next, epoch, err = registry.TakeOver(reg, tx.ID, now)
		return next, err
	}); err != nil {
		return rep, err
	}
	tx.Epoch = epoch
	crash("recover:taken-over")

	repo, err := git(ctx, opt.Dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return rep, err
	}
	rootDir, err := git(ctx, opt.Dir, "rev-parse", "--show-prefix")
	if err != nil {
		return rep, err
	}
	// The configuration that was applied: it has the blocks of what was created.
	tree, err := mergedTree(ctx, repo, tx.BaseSHA, tx.HeadSHA)
	if err != nil {
		return rep, fmt.Errorf("the commits of the transaction are needed (for a pull request: git fetch origin pull/N/head): %w", err)
	}
	shared, err := engine.Open(ctx, opt.Engine, opt.Dir)
	if err != nil {
		return rep, err
	}
	workspace, err := shared.Workspace(ctx)
	if err != nil {
		return rep, err
	}
	snapshot, err := pullState(ctx, shared)
	if err != nil {
		return rep, err
	}
	tmp, err := os.MkdirTemp("", "tfbraid-")
	if err != nil {
		return rep, err
	}
	defer os.RemoveAll(tmp)
	if err := extract(ctx, repo, tree, filepath.Join(tmp, "head")); err != nil {
		return rep, err
	}
	root := filepath.Join(tmp, "head", filepath.Clean(rootDir))
	if err := copyInputs(opt.Dir, root, inputs); err != nil {
		return rep, err
	}
	head, err := private(ctx, opt.Engine, root, workspace, snapshot)
	if err != nil {
		return rep, err
	}
	stateFile := statePath(root, workspace)
	ours := func() []byte {
		data, _ := os.ReadFile(stateFile)
		return data
	}

	// 1. What the state knows: read it again.
	inState, err := state.Addresses(snapshot)
	if err != nil {
		return rep, err
	}
	var touched []string
	for _, a := range written {
		if slices.Contains(inState, a) {
			touched = append(touched, a)
		}
	}
	if len(touched) > 0 {
		logf("reading %d resources again", len(touched))
		if err := head.Refresh(ctx, touched); err != nil {
			return rep, fmt.Errorf("read the real resources: %w", err)
		}
	}
	crash("recover:refreshed")

	// 2. What was created: import it by the recorded ID.
	var doubt, notes []string
	for _, a := range written {
		j := known[a]
		current, exists, err := state.Attribute(ours(), a, j.idKey)
		if err != nil {
			return rep, err
		}
		after, _ := state.Addresses(ours())
		// A creation that failed leaves its object marked in the state. If that
		// state was pushed before the process died, the object is known.
		tainted, err := state.Tainted(ours(), a)
		if err != nil {
			return rep, err
		}
		switch {
		case j.doubt && !(j.errored && tainted):
			doubt = append(doubt, a)
			notes = append(notes, a+": its creation began and no end is recorded")
		case j.id == "" || exists && current == j.id:
			// Nothing was created, or the state has it.
		case slices.Contains(after, a):
			// The replacement was created, and the object it replaces is still
			// there. One address cannot hold both.
			doubt = append(doubt, a)
			notes = append(notes, fmt.Sprintf("%s: the new object %s exists beside the one in the state", a, j.id))
		default:
			logf("importing %s", a)
			if err := head.Import(ctx, a, j.id); err != nil {
				doubt = append(doubt, a)
				notes = append(notes, fmt.Sprintf("%s: the object %s was created but could not be imported: %s", a, j.id, firstLine(err)))
				continue
			}
			touched = append(touched, a)
		}
	}

	crash("recover:imported")

	// 3. Commit what is known now, as an apply does.
	if len(touched) > 0 {
		if err := commit(ctx, shared, tmp, snapshot, ours(), touched); err != nil {
			return rep, fmt.Errorf("commit the recovered state: %w", err)
		}
	}
	crash("recover:committed")
	if len(doubt) > 0 {
		rep.Result = report.NeedsAttention
		rep.Transaction.Status = string(registry.Quarantined)
		rep.Findings = []report.Finding{{
			Code: "IN_DOUBT", Blocking: true, Addresses: doubt,
			Message: "The rest is recovered and in the state. For these resources the real object may exist without the state knowing it: " +
				strings.Join(notes, "; ") + ". Look for them, import or delete what you find, and then release the transaction.",
			NextActions: []report.Action{{Action: "ask_human", Command: []string{"tfbraid", "recover", "-release", tx.ID}}},
		}}
		return rep, nil
	}

	// 4. Is the change done? The plan of its own writes says so.
	final := registry.Partial
	check, err := planAndShow(ctx, head, filepath.Join(tmp, "check.plan"), engine.PlanOptions{Targets: written})
	if pending := pendingChanges(check); err != nil {
		logf("warning: could not plan the change again, so a retry has to: %s", firstLine(err))
	} else if len(pending) == 0 {
		final = registry.Committed
	} else {
		rep.Result = report.NeedsAttention
		rep.Findings = []report.Finding{{
			Code: "PARTIAL_APPLY", Blocking: true, Addresses: pending,
			Message:     "The state follows the real resources again. The change was not applied completely: these are left.",
			NextActions: []report.Action{{Action: "retry", Command: []string{"tfbraid", "apply", "-tx", tx.ID}}},
		}}
	}
	if err := opt.finish(ctx, &rep, tx, final); err != nil {
		return rep, err
	}
	return rep, nil
}

// pendingChanges returns the addresses among targets that a plan without
// refresh would still change.
func pendingChanges(plan *tfjson.Plan) []string {
	var out []string
	if plan == nil {
		return nil
	}
	for _, rc := range plan.ResourceChanges {
		if rc.Mode == tfjson.ManagedResourceMode && !rc.Change.Actions.NoOp() {
			out = append(out, rc.Address)
		}
	}
	slices.Sort(out)
	return out
}

// finish moves a recovered transaction to its final status. A quarantined one
// is released by way of PARTIAL.
func (opt RecoverOptions) finish(ctx context.Context, rep *report.Report, tx registry.Tx, to registry.Status) error {
	now := PlanOptions{Now: opt.Now}.now()
	_, err := coord.Update(ctx, opt.Coordinator, func(reg registry.Registry) (registry.Registry, error) {
		current, ok := reg.Find(tx.ID)
		if !ok {
			return reg, registry.ErrNotFound
		}
		epoch := current.Epoch
		var err error
		if to == registry.Landed && current.Status == registry.Quarantined {
			if reg, epoch, err = registry.TakeOver(reg, tx.ID, now); err != nil {
				return reg, err
			}
			if reg, err = registry.Advance(reg, tx.ID, epoch, registry.Partial, now, registry.DefaultOptions()); err != nil {
				return reg, err
			}
		}
		return registry.Advance(reg, tx.ID, epoch, to, now, registry.DefaultOptions())
	})
	if err != nil && !(to == registry.Landed && errors.Is(err, registry.ErrNotFound)) {
		return err
	}
	rep.Transaction.Status = string(to)
	return nil
}
