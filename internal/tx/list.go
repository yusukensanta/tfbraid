package tx

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/logline"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// ListOptions say which transactions to list. Actor or PRRef is given.
type ListOptions struct {
	Coordinator coord.Coordinator
	// Actor is "kind:name", compared as it is. It names whoever the job said
	// it was, which proves nothing (DESIGN.md 13.10).
	Actor string
	PRRef string
	// Since bounds what has ended: a transaction that holds nothing is listed
	// if its status changed at this time or later.
	Since time.Time
	Now   time.Time
	Log   io.Writer
}

// The roles in which an actor is found.
const (
	roleStarted    = "started"     // asked for the transaction
	roleRanRecover = "ran_recover" // ran recover for it
	roleRanRelease = "ran_release" // ran recover -release for it
)

// List returns the transactions of an actor, of a pull request, or of both,
// the newest first: those that hold or wait for a footprint, and those that
// ended since a time. It only reads.
func List(ctx context.Context, opt ListOptions) (out report.Report, _ error) {
	defer finish(&out, opt.Log)
	rep := report.New("status", opt.Now)
	rep.Transactions = []report.TxInfo{}
	rep.Query = &report.Query{Actor: opt.Actor, PRRef: opt.PRRef, Since: opt.Since.UTC()}
	// The history first and the registry after it, so that what was reserved
	// in between is taken from the registry and not left out.
	past, err := opt.Coordinator.Transactions(ctx, opt.Since)
	switch {
	case errors.Is(err, coord.ErrDamaged):
		// Say that the list may lack something, and give the rest.
		rep.Query.Incomplete = true
		logline.Printf(opt.Log, "tfbraid status: ", "warning: %v", err)
	case err != nil:
		return rep, fmt.Errorf("read the history of the coordinator: %w", err)
	}
	reg, _, err := opt.Coordinator.Load(ctx)
	if err != nil {
		return rep, fmt.Errorf("read the coordinator: %w", err)
	}
	reg = registry.Expire(reg, opt.Now) // as the next reservation would see it
	found := map[string]registry.Tx{}
	for _, tx := range past {
		found[tx.ID] = tx
	}
	for _, tx := range reg.Txs {
		if tx.Status.Holds() || !tx.UpdatedAt.Before(opt.Since) {
			found[tx.ID] = tx
		}
	}
	for _, tx := range found {
		if opt.PRRef != "" && tx.PRRef != opt.PRRef {
			continue
		}
		var roles []string
		if opt.Actor != "" {
			roles, err = rolesOf(ctx, opt.Coordinator, tx, opt.Actor)
			switch {
			case errors.Is(err, coord.ErrDamaged):
				// One journal does not hide the rest: the roles that could
				// be told stay, and the list says that it may lack something.
				rep.Query.Incomplete = true
				logline.Printf(opt.Log, "tfbraid status: ", "warning: %v", err)
			case err != nil:
				return rep, err
			}
			if len(roles) == 0 {
				continue
			}
		}
		updated := tx.UpdatedAt.UTC()
		rep.Transactions = append(rep.Transactions, report.TxInfo{
			ID: tx.ID, Kind: tx.Kind, Status: string(tx.Status), PRRef: tx.PRRef, Actor: tx.Actor.Kind + ":" + tx.Actor.Name,
			HeadSHA: tx.HeadSHA, Since: tx.CreatedAt.UTC(), Updated: &updated, Roles: roles,
		})
	}
	// A run that waits has a pull request, and no actor on record.
	for _, t := range reg.Tickets {
		if _, known := found[t.TxID]; !known && opt.Actor == "" && t.PRRef == opt.PRRef {
			rep.Transactions = append(rep.Transactions, report.TxInfo{ID: t.TxID, Status: "WAITING", PRRef: t.PRRef, Since: t.Since.UTC()})
		}
	}
	slices.SortFunc(rep.Transactions, func(a, b report.TxInfo) int {
		return cmp.Or(b.Since.Compare(a.Since), cmp.Compare(b.ID, a.ID))
	})
	return rep, nil
}

// rolesOf returns the roles in which actor has to do with tx. Who ran recover
// is in the journal only, which is read just for a transaction that recover
// can have touched: recover takes a transaction over, which raises its epoch,
// and recover -release ends one that was never committed.
func rolesOf(ctx context.Context, c coord.Coordinator, tx registry.Tx, actor string) ([]string, error) {
	var roles []string
	if tx.Actor.Kind+":"+tx.Actor.Name == actor {
		roles = append(roles, roleStarted)
	}
	if tx.Epoch <= 1 && tx.CommittedSeq != 0 {
		return roles, nil
	}
	events, err := c.Events(ctx, tx.ID)
	if err != nil {
		return roles, fmt.Errorf("read the journal of transaction %s: %w", tx.ID, err)
	}
	for _, run := range [][2]string{{coord.EventRecoverRun, roleRanRecover}, {coord.EventReleaseRun, roleRanRelease}} {
		if slices.ContainsFunc(events, func(e coord.Event) bool {
			return e.Type == run[0] && e.IDKey == coord.EventActor && e.IDValue == actor
		}) {
			roles = append(roles, run[1])
		}
	}
	return roles, nil
}
