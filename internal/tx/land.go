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

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// LandOptions says which transaction to land.
type LandOptions struct {
	// Dir is the initialized root module, checked out at the base branch after
	// the change was merged. Outputs are settled with its configuration.
	Dir         string
	Engine      string
	Coordinator coord.Coordinator
	// TxID or PRRef selects the transaction.
	TxID, PRRef string
	// SkipOutputs releases without bringing outputs up to date.
	SkipOutputs bool
	Now         func() time.Time
	Log         io.Writer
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
// (DESIGN.md 13.7).
func Land(ctx context.Context, opt LandOptions) (report.Report, error) {
	reg, _, err := opt.Coordinator.Load(ctx)
	if err != nil {
		return report.Report{}, fmt.Errorf("read the coordinator: %w", err)
	}
	tx, err := find(reg, opt.TxID, opt.PRRef, registry.Committed, registry.Partial, registry.Landed)
	if err != nil {
		return report.Report{}, err
	}
	rep := txReport("land", opt.plan().now(), tx)
	switch tx.Status {
	case registry.Landed:
		return rep, nil // a second run of the same job
	case registry.Committed, registry.Partial:
	default:
		return rep, fmt.Errorf("transaction %s is %s: only a committed or partial transaction can land", tx.ID, tx.Status)
	}
	if !opt.SkipOutputs {
		if err := opt.settle(ctx, tx); err != nil {
			return rep, fmt.Errorf("settle outputs (-skip-outputs lands without): %w", err)
		}
	}
	_, err = coord.Update(ctx, opt.Coordinator, func(reg registry.Registry) (registry.Registry, error) {
		if now, ok := reg.Find(tx.ID); ok && now.Status == registry.Landed {
			return reg, nil
		}
		return registry.Advance(reg, tx.ID, tx.Epoch, registry.Landed, opt.plan().now(), registry.DefaultOptions())
	})
	if err != nil {
		return rep, err
	}
	rep.Transaction.Status = string(registry.Landed)
	return rep, nil
}

// settle applies a plan that changes outputs only. Two transactions that ran
// in parallel each left the outputs as they were; whoever lands when all
// inputs of an output are applied writes it.
func (opt LandOptions) settle(ctx context.Context, tx registry.Tx) error {
	logf := opt.plan().logf
	written := writtenAddresses(tx)
	if len(written) == 0 {
		return nil
	}
	repo, err := git(ctx, opt.Dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	rootDir, err := git(ctx, opt.Dir, "rev-parse", "--show-prefix")
	if err != nil {
		return err
	}
	shared, err := engine.Open(ctx, opt.Engine, opt.Dir)
	if err != nil {
		return err
	}
	cfg, err := discover.Load(repo, filepath.Clean(rootDir), shared.Kind == engine.OpenTofu)
	if err != nil {
		return err
	}
	current, err := shared.StatePull(ctx)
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
	tmp, err := os.MkdirTemp("", "tfbraid-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	file := filepath.Join(tmp, "settle.plan")
	plan, err := planAndShow(ctx, shared, file, engine.PlanOptions{Targets: targets})
	if err != nil {
		return err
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

// Status lists the transactions that hold or wait for a footprint.
func Status(ctx context.Context, c coord.Coordinator, now time.Time) (report.Report, error) {
	rep := report.New("status", now)
	reg, _, err := c.Load(ctx)
	if err != nil {
		return rep, fmt.Errorf("read the coordinator: %w", err)
	}
	reg = registry.Expire(reg, now) // as the next reservation would see it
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

// RecoverOptions says which transaction needs a decision.
type RecoverOptions struct {
	Coordinator coord.Coordinator
	TxID        string
	// Release ends the transaction and frees its footprint. It is for a person
	// who has made sure that the state matches the real resources.
	Release bool
	Now     func() time.Time
}

// Recover shows what is known about a transaction that stopped part way, and
// releases it on request. It does not repair anything by itself yet.
func Recover(ctx context.Context, opt RecoverOptions) (report.Report, error) {
	now := PlanOptions{Now: opt.Now}.now()
	c := opt.Coordinator
	var tx registry.Tx
	// A dead process is only noticed when its lease is looked at.
	_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		reg = registry.Expire(reg, now)
		var err error
		tx, err = find(reg, opt.TxID, "")
		return reg, err
	})
	if err != nil {
		return report.Report{}, err
	}
	rep := txReport("recover", now, tx)
	if tx.Status != registry.Quarantined && tx.Status != registry.Partial {
		return rep, fmt.Errorf("transaction %s is %s: there is nothing to recover. "+
			"One that stops being renewed becomes QUARANTINED when its lease runs out, at %s",
			tx.ID, tx.Status, tx.LeaseUntil.Format(time.RFC3339))
	}
	events, err := c.Events(ctx, tx.ID)
	if err != nil {
		return rep, err
	}
	var started, finished []string
	for _, e := range events {
		switch e.Type {
		case "apply_start":
			started = append(started, e.Address)
		case "apply_complete":
			finished = append(finished, e.Address)
		}
	}
	doubt := slices.DeleteFunc(slices.Clone(started), func(a string) bool { return slices.Contains(finished, a) })
	var never []string
	for _, a := range writtenAddresses(tx) {
		if !slices.Contains(started, a) {
			never = append(never, a)
		}
	}
	if !opt.Release {
		rep.Result = report.NeedsAttention
		rep.Findings = []report.Finding{{
			Code: "IN_DOUBT", Blocking: true, Addresses: doubt,
			Message: fmt.Sprintf("The transaction is %s. The log shows %d resources finished, %d not started, and the listed ones started without a recorded end: "+
				"their real objects may or may not exist. Compare the real resources with the state, repair the state, and then release the transaction.",
				tx.Status, len(finished), len(never)),
			NextActions: []report.Action{{Action: "ask_human", Command: []string{"tfbraid", "recover", "-release", tx.ID}}},
		}}
		return rep, nil
	}
	_, err = coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		current, ok := reg.Find(tx.ID)
		if !ok {
			return reg, registry.ErrNotFound
		}
		epoch := current.Epoch
		var err error
		if current.Status == registry.Quarantined {
			// Taking over shuts out the process that held it, should it still run.
			if reg, epoch, err = registry.TakeOver(reg, tx.ID, now); err != nil {
				return reg, err
			}
			if reg, err = registry.Advance(reg, tx.ID, epoch, registry.Partial, now, registry.DefaultOptions()); err != nil {
				return reg, err
			}
		}
		return registry.Advance(reg, tx.ID, epoch, registry.Landed, now, registry.DefaultOptions())
	})
	if err != nil && !errors.Is(err, registry.ErrNotFound) {
		return rep, err
	}
	rep.Transaction.Status = string(registry.Landed)
	return rep, nil
}
