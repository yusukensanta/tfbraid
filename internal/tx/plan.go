// Package tx runs the steps of a transaction (DESIGN.md 3.0).
package tx

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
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
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// PlanOptions says what to plan.
type PlanOptions struct {
	// Dir is the root module, in a git work tree. Its backend must be
	// initialized: the state is read through it.
	Dir string
	// Base and Head are commits. The plan is for Head merged into Base, compared
	// with Base.
	Base, Head string
	// Engine is the terraform or tofu binary.
	Engine string
	PRRef  string
	// Coordinator is asked which transactions are in the way. Nil plans without
	// a forecast.
	Coordinator coord.Coordinator
	Now         func() time.Time
	// Log receives progress messages and warnings.
	Log io.Writer
}

// Plan computes what a change would write, what its plan depends on, and
// whether another transaction is in the way. It reserves nothing and changes
// nothing outside a temporary directory.
func Plan(ctx context.Context, opt PlanOptions) (report.Report, error) {
	now := opt.Now
	if now == nil {
		now = time.Now
	}
	rep := report.New("plan", now())
	logf := func(format string, args ...any) {
		if opt.Log != nil {
			fmt.Fprintf(opt.Log, "tfbraid: "+format+"\n", args...)
		}
	}

	// The order matters: log position, then base commit, then state. A
	// transaction that lands in between then counts as concurrent (13.1).
	var snapshotSeq int64
	if opt.Coordinator != nil {
		reg, _, err := opt.Coordinator.Load(ctx)
		if err != nil {
			return rep, fmt.Errorf("read the coordinator: %w", err)
		}
		snapshotSeq = reg.Seq
	}
	repo, err := git(ctx, opt.Dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return rep, err
	}
	rootDir, err := git(ctx, opt.Dir, "rev-parse", "--show-prefix")
	if err != nil {
		return rep, err
	}
	rootDir = filepath.Clean(rootDir) // "." for a root module at the top
	if rep.BaseSHA, err = git(ctx, repo, "rev-parse", "--verify", opt.Base+"^{commit}"); err != nil {
		return rep, err
	}
	if rep.HeadSHA, err = git(ctx, repo, "rev-parse", "--verify", opt.Head+"^{commit}"); err != nil {
		return rep, err
	}
	if dirty, _ := git(ctx, repo, "status", "--porcelain", "--untracked-files=no"); dirty != "" {
		logf("warning: uncommitted changes are not part of the plan")
	}
	tree, err := mergedTree(ctx, repo, rep.BaseSHA, rep.HeadSHA)
	if errors.Is(err, errMergeConflict) {
		rep.Result = report.Blocked
		rep.Findings = []report.Finding{{
			Code: "MERGE_CONFLICT", Blocking: true, NextActions: []report.Action{{Action: "rebase"}},
			Message: "The change does not merge into the base branch.",
		}}
		return rep, nil
	}
	if err != nil {
		return rep, err
	}
	files, err := changedFiles(ctx, repo, rep.BaseSHA, tree)
	if err != nil {
		return rep, err
	}

	shared, err := engine.Open(ctx, opt.Engine, opt.Dir)
	if err != nil {
		return rep, err
	}
	rep.Engine = shared.String()
	if shared.Untested() {
		logf("warning: tfbraid was not tested with %s; apply will refuse it", shared)
	}
	workspace, err := shared.Workspace(ctx)
	if err != nil {
		return rep, err
	}
	state, err := shared.StatePull(ctx)
	if err != nil {
		return rep, fmt.Errorf("read the state (is the directory initialized?): %w", err)
	}
	var header struct {
		Version int
		Serial  int64
		Lineage string
	}
	if len(state) > 0 {
		if err := json.Unmarshal(state, &header); err != nil {
			return rep, fmt.Errorf("decode the state: %w", err)
		}
		if header.Version != 4 {
			rep.Result = report.Unsupported
			rep.Findings = []report.Finding{{
				Code: "UNSUPPORTED", Blocking: true, Message: fmt.Sprintf("State format version %d is not supported.", header.Version),
			}}
			return rep, nil
		}
	}

	// The state holds secrets: keep it in a directory of our own and delete it.
	tmp, err := os.MkdirTemp("", "tfbraid-")
	if err != nil {
		return rep, err
	}
	defer os.RemoveAll(tmp)
	in := discover.Input{ChangedFiles: files}
	var head *engine.Dir
	sides := []struct {
		name, tree string
		plan       **tfjson.Plan
		config     *discover.Config
	}{{"base", rep.BaseSHA, &in.Base, &in.BaseConfig}, {"head", tree, &in.Head, &in.HeadConfig}}
	g, gctx := errgroup.WithContext(ctx)
	for _, side := range sides {
		g.Go(func() error {
			checkout := filepath.Join(tmp, side.name)
			if err := extract(gctx, repo, side.tree, checkout); err != nil {
				return err
			}
			root := filepath.Join(checkout, rootDir)
			if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) && side.name == "base" {
				return nil // the change adds this root module
			}
			dir, err := private(gctx, opt.Engine, root, workspace, state)
			if err != nil {
				return fmt.Errorf("%s: %w", side.name, err)
			}
			if side.name == "head" {
				head = dir
			}
			if *side.config, err = discover.Load(checkout, rootDir, dir.Kind == engine.OpenTofu); err != nil {
				return fmt.Errorf("%s: %w", side.name, err)
			}
			logf("planning %s", side.name)
			*side.plan, err = planAndShow(gctx, dir, filepath.Join(tmp, side.name+".plan"), engine.PlanOptions{})
			if err != nil {
				return fmt.Errorf("%s: %w", side.name, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return rep, err
	}

	if in.Delta, err = discover.Diff(in); err != nil {
		return rep, err
	}
	switch {
	case in.Delta.Exclusive != "":
		logf("planning everything with refresh: %s", in.Delta.Exclusive)
		in.Final, err = planAndShow(ctx, head, filepath.Join(tmp, "final.plan"), engine.PlanOptions{Refresh: true})
	case len(in.Delta.Targets) > 0:
		logf("planning %d resources with refresh", len(in.Delta.Targets))
		in.Final, err = planAndShow(ctx, head, filepath.Join(tmp, "final.plan"), engine.PlanOptions{Refresh: true, Targets: in.Delta.Targets})
	}
	if err != nil {
		return rep, err
	}
	found, err := discover.Footprint(in)
	if err != nil {
		return rep, err
	}

	for _, w := range found.Writes {
		rep.Writes = append(rep.Writes, report.Write{
			Address: w.Address, Action: w.Action, Origin: w.Origin, ChangedPaths: w.Changed, RollbackClass: rollbackClass(w.Action),
		})
	}
	for _, c := range found.Claims {
		rep.Footprint = append(rep.Footprint, report.Key{Key: string(c.Key), Mode: string(c.Mode), Reason: c.Reason})
	}
	if len(found.Drift) > 0 {
		rep.Findings = append(rep.Findings, report.Finding{
			Code: "DRIFT_IN_RANGE", Addresses: found.Drift,
			Message: "These resources were changed outside the configuration. The plan includes what is needed to bring them back.",
		})
	}
	if opt.Coordinator == nil || len(found.Claims) == 0 {
		return rep, nil
	}

	tx := registry.Tx{
		ID: newID(now()), Kind: "change", Actor: registry.Actor{Kind: "system", Name: "tfbraid plan"}, PRRef: opt.PRRef,
		BaseSHA: rep.BaseSHA, HeadSHA: rep.HeadSHA, Lineage: header.Lineage, BaseSerial: header.Serial,
		SnapshotSeq: snapshotSeq, Engine: shared.String(), Claims: found.Claims,
	}
	key, err := opt.Coordinator.DigestKey(ctx)
	switch {
	case errors.Is(err, coord.ErrReadOnly):
		// Without the key there is no digest. The first apply creates it.
	case err != nil:
		return rep, fmt.Errorf("read the coordinator: %w", err)
	default:
		tx.PlanDigest = planDigest(key, found.Writes)
		rep.Transaction = &report.Transaction{
			ID: tx.ID, Kind: tx.Kind, Status: "PLANNED", PRRef: tx.PRRef, BaseSerial: tx.BaseSerial, PlanDigest: tx.PlanDigest,
		}
	}
	reg, _, err := opt.Coordinator.Load(ctx)
	if err != nil {
		return rep, fmt.Errorf("read the coordinator: %w", err)
	}
	// Reserve is a pure function: the result is never stored, so this only asks.
	_, decision, err := registry.Reserve(reg, tx, false, now(), registry.DefaultOptions())
	if err != nil {
		return rep, err
	}
	if decision.Outcome != registry.Granted {
		rep.Result = report.Blocked
		rep.Findings = append(rep.Findings, forecast(decision, len(rep.Writes))...)
	}
	return rep, nil
}

// private makes root a private workspace: the configuration as it is, but with
// a local backend that starts from the given state (DESIGN.md 13.7).
func private(ctx context.Context, binary, root, workspace string, state []byte) (*engine.Dir, error) {
	override := "terraform {\n  backend \"local\" {}\n}\n"
	if err := os.WriteFile(filepath.Join(root, "tfbraid_override.tf"), []byte(override), 0o600); err != nil {
		return nil, err
	}
	// Init first, and without the workspace: it would try to migrate a state
	// that is already there.
	dir, err := engine.Open(ctx, binary, root, "TF_WORKSPACE=default")
	if err != nil {
		return nil, err
	}
	if err := dir.Init(ctx); err != nil {
		return nil, err
	}
	stateDir := root
	if workspace != "default" {
		stateDir = filepath.Join(root, "terraform.tfstate.d", workspace)
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return nil, err
		}
	}
	if len(state) > 0 {
		if err := os.WriteFile(filepath.Join(stateDir, "terraform.tfstate"), state, 0o600); err != nil {
			return nil, err
		}
	}
	return dir.With("TF_WORKSPACE=" + workspace), nil
}

func planAndShow(ctx context.Context, dir *engine.Dir, file string, opt engine.PlanOptions) (*tfjson.Plan, error) {
	if err := dir.Plan(ctx, file, opt); err != nil {
		return nil, err
	}
	return dir.Show(ctx, file)
}

// rollbackClass is the class of DESIGN.md 13.8 as far as the action alone
// tells. The policy file, which knows the types that hold data, is not
// implemented yet.
func rollbackClass(action string) string {
	switch action {
	case "replace", "delete", "forget":
		return "lossy"
	}
	return "reversible"
}

// planDigest identifies what a plan would do, so that an approval can be bound
// to it. Values enter through a keyed digest: without the key, nobody can test
// a guess of a secret against a published digest (DESIGN.md 13.2, 13.10).
func planDigest(key []byte, writes []discover.Write) string {
	sum := sha256.New()
	for _, w := range writes {
		values := hmac.New(sha256.New, key)
		json.NewEncoder(values).Encode([]any{w.Change.After, w.Change.AfterUnknown})
		json.NewEncoder(sum).Encode([]any{w.Address, w.Deposed, w.Action, w.Changed, hex.EncodeToString(values.Sum(nil))})
	}
	return "sha256:" + hex.EncodeToString(sum.Sum(nil))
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
}

// forecast turns a refused reservation into findings, one for each kind of
// conflict.
func forecast(d registry.Decision, writes int) []report.Finding {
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
		for _, c := range b.Conflicts {
			f := byCode[c.Code]
			if f == nil {
				f = &report.Finding{Code: string(c.Code), Blocking: true, Message: messages[c.Code]}
				byCode[c.Code], codes = f, append(codes, c.Code)
			}
			if key := (report.Key{Key: string(c.Mine.Key), Mode: string(c.Mine.Mode)}); !slices.Contains(f.Keys, key) {
				f.Keys = append(f.Keys, key)
			}
			address, isAddress := strings.CutPrefix(string(c.Mine.Key), "addr:")
			if isAddress && c.Mine.Mode == footprint.Write && !slices.Contains(f.Addresses, address) {
				f.Addresses = append(f.Addresses, address)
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
			// Splitting helps if only some of the writes are in the way.
			if n := len(f.Addresses); n > 0 && n < writes {
				f.NextActions = append(f.NextActions, report.Action{Action: "split", SplitAddresses: f.Addresses})
			}
			f.NextActions = append(f.NextActions, report.Action{Action: "wait", AfterTx: txs})
		}
		out = append(out, *f)
	}
	return out
}
