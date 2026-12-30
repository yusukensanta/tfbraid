package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/logline"
	"github.com/yusukensanta/tfbraid/internal/metrics"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/tx"
)

func export(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := bareCommand("export", `export [options]

Prints how often changes were in each other's way, computed from the log of
the coordinator: the block rate, the conflict rate, and the drift repair rate,
with the numbers behind them. It only reads, and what it prints has counts and
times but no name, address, or ID.`, stdout, stderr)
	dir := c.flags.String("dir", ".", "root module `directory`: without -coordinator, its repository and backend say where the coordinator is")
	format := c.flags.String("format", "json", "`json` (docs/spec/export.schema.json) or prometheus, the text format for its textfile collector or push gateway")
	// An export is JSON unless -format says otherwise. Every command with a
	// report has -json, so whoever writes it here means the same.
	asJSON := c.flags.Bool("json", false, "the same as -format json, as the other commands have it")
	since := span(28 * day)
	c.flags.Var(&since, "since", "count what happened in this `time` up to now, such as 28d or 72h")
	if err := c.flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitError
	}
	out, err := func() (string, error) {
		if c.flags.NArg() > 0 {
			return "", fmt.Errorf("unexpected argument %q", c.flags.Arg(0))
		}
		if *format != "json" && *format != "prometheus" {
			return "", fmt.Errorf("-format %q: want json or prometheus", *format)
		}
		if *asJSON && *format != "json" {
			return "", fmt.Errorf("-json and -format %s name two formats: give one of them", *format)
		}
		if err := c.configure(ctx, *dir, "HEAD", nil, nil); err != nil {
			return "", err
		}
		store, err := c.coordinator(ctx, true)
		if err != nil {
			return "", err
		}
		defer store.Close()
		now := time.Now()
		from := now.Add(-time.Duration(since))
		attempts, err := store.Attempts(ctx, from)
		if err != nil {
			return "", fmt.Errorf("read the attempts: %w", err)
		}
		txs, err := store.Transactions(ctx, from)
		if err != nil {
			return "", fmt.Errorf("read the transactions: %w", err)
		}
		if txs, err = withHolders(ctx, store, attempts, txs); err != nil {
			return "", err
		}
		verifications, err := store.Verifications(ctx)
		if err != nil {
			return "", fmt.Errorf("read the verifications: %w", err)
		}
		e := metrics.Compute(from, now, attempts, txs, verifications)
		if e.Mode, err = tx.EffectiveMode(ctx, store, c.strict); err != nil {
			return "", err
		}
		if *format == "prometheus" {
			return e.Prometheus(), nil
		}
		doc, err := json.MarshalIndent(e, "", "  ")
		return string(doc) + "\n", err
	}()
	if err == nil {
		_, err = io.WriteString(stdout, out)
	}
	if err != nil {
		logline.Printf(stderr, "tfbraid export: ", "%v", err)
		return exitError
	}
	return exitOK
}

// withHolders adds to the transactions of the window those that an attempt
// of the window worked on and that changed their status last before it: a
// transaction that holds what it reserved and was only tried again since, as
// a PARTIAL one whose retry was blocked. The export counts such a retry with
// what its transaction holds (metrics.HoldsWholeState), and the list of the
// window does not have it.
//
// They are taken from the registry: a transaction that holds anything is
// there, and one that has ended changed its status when it did, after every
// attempt that went on with it, so the window has it if it has the attempt.
// One that ended before the window and that the registry has not forgotten
// yet is added as well, where a later run named it, as an apply that was
// told to continue it: it counts with the footprint that it had, like a
// transaction of the window that has landed. A transaction that landed
// before the window counts for no rate, so adding one changes nothing else.
//
// The registry is read for every export, which is one read more. Asking
// first whether every attempt names a transaction of the window would save
// it almost never: a run that was refused before it reserved has an ID that
// no transaction got, and nearly every window has such a run.
func withHolders(ctx context.Context, store coord.Coordinator, attempts []coord.Attempt, txs []registry.Tx) ([]registry.Tx, error) {
	known := map[string]bool{}
	for _, tx := range txs {
		known[tx.ID] = true
	}
	reg, _, err := store.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the coordinator: %w", err)
	}
	for _, a := range attempts {
		if tx, ok := reg.Find(a.TxID); ok && !known[a.TxID] {
			known[a.TxID], txs = true, append(txs, tx)
		}
	}
	return txs, nil
}
