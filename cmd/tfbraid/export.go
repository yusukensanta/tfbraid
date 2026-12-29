package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/yusukensanta/tfbraid/internal/logline"
	"github.com/yusukensanta/tfbraid/internal/metrics"
	"github.com/yusukensanta/tfbraid/internal/tx"
)

// span is a duration that can also be given in days, as in 28d or 1d12h: Go
// has no unit above the hour.
type span time.Duration

const day = 24 * time.Hour

func (s *span) String() string {
	d := time.Duration(*s)
	if d%day == 0 {
		return fmt.Sprintf("%dd", d/day)
	}
	return d.String()
}

func (s *span) Set(text string) error {
	rest, total := text, time.Duration(0)
	if days, after, ok := strings.Cut(text, "d"); ok {
		n, err := strconv.ParseUint(days, 10, 16) // up to 179 years
		if err != nil {
			return errors.New("want a duration such as 28d or 72h")
		}
		rest, total = after, time.Duration(n)*day
	}
	if rest != "" {
		d, err := time.ParseDuration(rest)
		if err != nil || d < 0 {
			return errors.New("want a duration such as 28d or 72h")
		}
		total += d
	}
	if total <= 0 {
		return errors.New("must be more than nothing")
	}
	*s = span(total)
	return nil
}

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
