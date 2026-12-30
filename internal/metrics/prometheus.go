package metrics

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/coord"
)

// Prometheus returns the export in the text exposition format 0.0.4. All of
// it are gauges: a window moves, so every number can fall. A rate or a
// quantile of nothing has no sample.
func (e Export) Prometheus() string {
	var out strings.Builder
	family := func(name, help string, samples ...string) {
		if len(samples) == 0 {
			return
		}
		fmt.Fprintf(&out, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
		for _, s := range samples {
			out.WriteString(name + s + "\n")
		}
	}
	// each returns the samples of all kinds of transactions, one after another.
	each := func(samples func(kind string, k Kind) []string) (all []string) {
		for _, kind := range coord.Kinds {
			all = append(all, samples(kind, e.Kinds[kind])...)
		}
		return all
	}
	one := func(value func(Kind) *float64) []string {
		return each(func(kind string, k Kind) []string { return sample(value(k), "kind", kind) })
	}
	count := func(value func(Kind) int) []string {
		return one(func(k Kind) *float64 { v := float64(value(k)); return &v })
	}

	family("tfbraid_window_seconds", "Length of the time that all tfbraid metrics cover, up to now.", sample(&e.Window.Seconds)...)
	if e.Mode != "" {
		strict := 0.0
		if e.Mode == "strict" {
			strict = 1
		}
		family("tfbraid_strict_mode", "1 if reservations are made in strict mode, else 0.", sample(&strict)...)
	}
	family("tfbraid_block_ratio", "Attempts that waited for another transaction or were refused for one / attempts.",
		one(func(k Kind) *float64 { return k.Rates.Block.Rate })...)
	family("tfbraid_conflict_ratio", "Attempts whose plan was invalidated after it was made / attempts.",
		one(func(k Kind) *float64 { return k.Rates.Conflict.Rate })...)
	family("tfbraid_drift_repair_ratio", "Landed transactions that reconcile found at fault for a difference / landed transactions.",
		one(func(k Kind) *float64 { return k.Rates.DriftRepair.Rate })...)
	family("tfbraid_attempts", "Attempts to apply, by how they ended.", each(func(kind string, k Kind) (all []string) {
		for _, outcome := range coord.Outcomes {
			n := float64(k.Outcomes[outcome])
			all = append(all, sample(&n, "kind", kind, "outcome", outcome)...)
		}
		return all
	})...)
	family("tfbraid_attempts_by_actor", "Attempts to apply, by the kind of who asked.", each(func(kind string, k Kind) (all []string) {
		for _, actor := range coord.ActorKinds {
			n := float64(k.Actors[actor])
			all = append(all, sample(&n, "kind", kind, "actor", actor)...)
		}
		return all
	})...)
	family("tfbraid_attempts_blocked", "Attempts that waited for another transaction or were refused for one.",
		count(func(k Kind) int { return k.Rates.Block.Numerator })...)
	family("tfbraid_attempts_conflicted", "Attempts whose plan was invalidated after it was made.",
		count(func(k Kind) int { return k.Rates.Conflict.Numerator })...)
	family("tfbraid_attempts_whole_state", "Attempts whose transaction holds or held the whole state.",
		count(func(k Kind) int { return k.WholeState.Numerator })...)
	family("tfbraid_whole_state_ratio", "Attempts whose transaction holds or held the whole state / attempts.",
		one(func(k Kind) *float64 { return k.WholeState.Rate })...)
	family("tfbraid_transactions_landed", "Transactions that landed.",
		count(func(k Kind) int { return k.Rates.DriftRepair.Denominator })...)
	family("tfbraid_transactions_drifted", "Landed transactions that reconcile found at fault for a difference.",
		count(func(k Kind) int { return k.Rates.DriftRepair.Numerator })...)
	family("tfbraid_transactions_not_reconciled", "Landed transactions that reconcile has not looked at yet.",
		count(func(k Kind) int { return k.NotReconciled })...)
	runs, outside := float64(len(e.Reconcile.Runs)), float64(e.Reconcile.Outside)
	family("tfbraid_reconcile_runs", "Runs of reconcile that recorded what they found.", sample(&runs)...)
	family("tfbraid_reconcile_differences_outside", "Differences that these runs put down to a change from outside, all together.", sample(&outside)...)
	for _, d := range []struct {
		name, what string
		of         func(Kind) Durations
	}{
		{"queue", "Time that an attempt waited for other transactions, of those that waited", func(k Kind) Durations { return k.Queue }},
		{"plan", "Time that the plans of an attempt took", func(k Kind) Durations { return k.Plan }},
		{"apply", "Time that the apply of the engine took, of attempts that started it", func(k Kind) Durations { return k.Apply }},
	} {
		family("tfbraid_"+d.name+"_seconds", d.what+".", each(func(kind string, k Kind) []string {
			return slices.Concat(sample(d.of(k).Median, "kind", kind, "quantile", "0.5"), sample(d.of(k).P95, "kind", kind, "quantile", "0.95"))
		})...)
		family("tfbraid_"+d.name+"_sum_seconds", d.what+", all together.", one(func(k Kind) *float64 { v := d.of(k).Sum; return &v })...)
		family("tfbraid_"+d.name+"_attempts", "Attempts that tfbraid_"+d.name+"_seconds is about.", count(func(k Kind) int { return d.of(k).Count })...)
	}
	return out.String()
}

// sample returns the labels and the value of a sample, or nothing without a
// value. The labels are words of tfbraid, which need no escaping.
func sample(value *float64, labels ...string) []string {
	if value == nil {
		return nil
	}
	var pairs []string
	for i := 0; i < len(labels); i += 2 {
		pairs = append(pairs, labels[i]+`="`+labels[i+1]+`"`)
	}
	set := ""
	if len(pairs) > 0 {
		set = "{" + strings.Join(pairs, ",") + "}"
	}
	return []string{set + " " + strconv.FormatFloat(*value, 'g', -1, 64)}
}
