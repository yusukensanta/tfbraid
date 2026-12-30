package tx

import (
	"context"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/metrics"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// This file is strict mode as DESIGN.md 13.9 has it: when reconcile switches to
// it, how a person switches back, and what reports say. What the mode does is
// decided in package registry, where a reservation is made.

const strictMode = "STRICT_MODE"

// typeMessage is the message of a conflict on the key of a type without a rule.
const typeMessage = "Both transactions write resources of a type that has no rule in the policy, and in strict mode these run one at a time. " +
	"A rule for the type in .tfbraid/policy.yaml of the base branch ends that, also one that has only the type."

// switchBack is the command of the person who has looked at the causes.
var switchBack = report.Action{Action: "ask_human", Command: []string{"tfbraid", "mode", "aggressive", "-actor", "human:<name>", "-reason", "<why>"}}

// noteMode says in a report which mode reg has, and in strict mode adds a note,
// unless the report says that this run switched it on. A command that waits
// asks again with every look at the registry: the note is about the last one.
// configured is "mode: strict" of the base branch.
func noteMode(rep *report.Report, reg registry.Registry, configured bool) error {
	stored, err := reg.Mode()
	if err != nil {
		return err
	}
	named := map[bool]registry.Mode{false: registry.Aggressive, true: registry.Strict}
	rep.Mode = &report.Mode{
		Effective: string(named[configured || stored == registry.Strict]), Stored: string(stored), Configured: string(named[configured]),
	}
	if n := len(reg.ModeChanges); n > 0 {
		last := shownChange(reg.ModeChanges[n-1])
		rep.Mode.LastChange = &last
	}
	rep.Findings = slices.DeleteFunc(slices.Clone(rep.Findings), func(f report.Finding) bool { return f.Code == strictMode && !f.Blocking })
	if rep.Mode.Effective != string(registry.Strict) || slices.ContainsFunc(rep.Findings, func(f report.Finding) bool { return f.Code == strictMode }) {
		return nil
	}
	message := "Strict mode is on: changes that add to one shared object, and changes to resources of one type without a rule in the policy, run one at a time. "
	if stored == registry.Strict {
		message += "tfbraid switched it on because too many of the changes that landed were found to have caused drift. A person switches it off with \"tfbraid mode aggressive\". "
	}
	if configured {
		message += "\"mode: strict\" in .tfbraid/config.yaml of the base branch asks for it. "
	}
	rep.Findings = append(rep.Findings, report.Finding{Code: strictMode, Message: message[:len(message)-1]})
	return nil
}

func shownChange(c registry.ModeChange) report.ModeChange {
	return report.ModeChange{
		To: string(c.To), At: c.At, Seq: c.Seq, Actor: c.Actor.Kind + ":" + c.Actor.Name, Reason: c.Reason, Drift: shownDrift(c.Drift),
	}
}

func shownDrift(d *registry.DriftCount) *report.DriftCount {
	if d == nil {
		return nil
	}
	shown := report.DriftCount(*d)
	return &shown
}

// driftSince computes what the switch to strict mode is decided by: the changes
// that landed in the last 28 days and after the last switch back. It reads the
// history, one object for each transaction in a store like S3. If the log has
// fewer than atLeast positions in that time, the history is not read and ok is
// false: every landing takes a position.
func driftSince(ctx context.Context, c coord.Coordinator, reg registry.Registry, verified []coord.Verification, now time.Time, atLeast int64) (d registry.DriftCount, ok bool, err error) {
	from, after := now.Add(-metrics.DriftWindow), reg.CountFrom()
	// Everything that ended after this verification is looked at: what ended
	// before it is before the window or the switch, and no later verification
	// names it.
	begin := past{c: c, incomplete: true}
	for _, v := range verified {
		if (!v.At.After(from) || v.Seq <= after) && v.Seq > begin.after {
			begin.after, begin.since = v.Seq, v.At.Add(-clockSkew)
		}
	}
	first := max(begin.after, after)
	if reg.Seq-first < atLeast {
		return d, false, nil
	}
	view, _, err := begin.with(ctx, reg)
	if err != nil {
		return d, false, err
	}
	return metrics.CountDrift(from, now, after, view.Txs, missing(view, first), verified), true, nil
}

// judge switches to strict mode if too many of the changes that landed caused
// drift, and says in the report which mode there is. It comes last in a run of
// reconcile, when all that the run repaired is done and recorded. A dry run
// says what a run would do. own is what this run found.
func (opt ReconcileOptions) judge(ctx context.Context, rep *report.Report, now time.Time, verified []coord.Verification, own coord.Verification) error {
	reg, _, err := opt.Coordinator.Load(ctx)
	if err != nil {
		return fmt.Errorf("read the coordinator for the drift repair rate: %w", err)
	}
	stored, err := reg.Mode()
	if err != nil {
		return err
	}
	if stored == registry.Strict {
		return noteMode(rep, reg, opt.Strict) // the history is not needed
	}
	if !slices.ContainsFunc(verified, func(v coord.Verification) bool { return v.Seq == own.Seq }) {
		verified = append(slices.Clone(verified), own) // a position has one
	}
	count, ok, err := driftSince(ctx, opt.Coordinator, reg, verified, now, metrics.MinLanded)
	if err != nil {
		return fmt.Errorf("compute the drift repair rate: %w", err)
	}
	if !ok || !metrics.TooMuchDrift(count) {
		err := noteMode(rep, reg, opt.Strict)
		if ok && err == nil {
			rep.Mode.Current = shownDrift(&count)
		}
		return err
	}
	finding := report.Finding{Code: strictMode, NextActions: []report.Action{switchBack}}
	numbers := fmt.Sprintf("Of the %d changes that landed in the last 28 days, or since a person last switched strict mode off, %d were found to have caused drift: 1%% or more. ", count.Landed, count.Drifted)
	if count.Missing > 0 {
		numbers += fmt.Sprintf("The history has lost %d positions of the log, which are in neither number. ", count.Missing)
	}
	if opt.DryRun {
		finding.Message = numbers + "A run without -dry-run switches to strict mode."
		err := noteMode(rep, reg, opt.Strict)
		if err == nil {
			rep.Mode.Current = shownDrift(&count)
		}
		rep.Findings = append(rep.Findings, finding) // a note of its own, which noteMode would replace
		return err
	}
	var switched bool
	if reg, switched, err = opt.toStrict(ctx, reg, count, now); err != nil {
		return fmt.Errorf("switch to strict mode: %w", err)
	}
	if !switched {
		return noteMode(rep, reg, opt.Strict) // somebody else did, in one way or the other
	}
	finding.Blocking = true
	finding.Message = numbers + "tfbraid has switched to strict mode: changes that add to one shared object, and changes to resources of one type " +
		"without a rule in the policy, run one at a time from now on. The transactions in last_change were named as causes. " +
		"It stays so until a person has looked at them and switches back."
	if rep.Result == report.OK {
		rep.Result = report.NeedsAttention
	}
	rep.Findings = append(rep.Findings, finding)
	err = noteMode(rep, reg, opt.Strict)
	if rep.Mode != nil {
		rep.Mode.Current = shownDrift(&count)
	}
	return err
}

// toStrict stores the switch, unless the mode was switched since reg was read:
// then the numbers are not of the time that counts any more. The registry that
// it returns is the one that is stored now.
func (opt ReconcileOptions) toStrict(ctx context.Context, reg registry.Registry, count registry.DriftCount, now time.Time) (stored registry.Registry, switched bool, err error) {
	seen := reg.ModeChanges
	stored, err = coord.Update(ctx, opt.Coordinator, func(reg registry.Registry) (registry.Registry, error) {
		if switched = slices.EqualFunc(seen, reg.ModeChanges, sameSwitch); !switched {
			return reg, nil
		}
		return registry.SwitchMode(reg, registry.ModeChange{To: registry.Strict, At: now.UTC(), Actor: reconcileActor, Drift: &count})
	})
	return stored, switched, err
}

func sameSwitch(a, b registry.ModeChange) bool {
	return a.To == b.To && a.Seq == b.Seq && a.At.Equal(b.At)
}

// ModeOptions says whose mode to show or to switch.
type ModeOptions struct {
	Coordinator coord.Coordinator
	// Strict is PlanOptions.Strict.
	Strict bool
	// Actor and Reason are who switches back and why.
	Actor  registry.Actor
	Reason string
	Now    func() time.Time
	Log    io.Writer
}

// ShowMode reports the mode, its switches, and the drift repair rate that the
// next switch is decided by. It writes nothing.
func ShowMode(ctx context.Context, opt ModeOptions) (out report.Report, _ error) {
	defer finish(&out, opt.Log)
	now := PlanOptions{Now: opt.Now}.now()
	rep := report.New("mode", now)
	reg, _, err := opt.Coordinator.Load(ctx)
	if err != nil {
		return rep, fmt.Errorf("read the coordinator: %w", err)
	}
	err = opt.show(ctx, &rep, reg, now)
	return rep, err
}

func (opt ModeOptions) show(ctx context.Context, rep *report.Report, reg registry.Registry, now time.Time) error {
	if err := noteMode(rep, reg, opt.Strict); err != nil {
		return err
	}
	for _, c := range reg.ModeChanges {
		rep.Mode.Changes = append(rep.Mode.Changes, shownChange(c))
	}
	verified, err := opt.Coordinator.Verifications(ctx)
	if err != nil {
		return fmt.Errorf("read the coordinator: %w", err)
	}
	count, _, err := driftSince(ctx, opt.Coordinator, reg, verified, now, 0)
	if err != nil {
		return fmt.Errorf("compute the drift repair rate: %w", err)
	}
	rep.Mode.Current = shownDrift(&count)
	return nil
}

// SwitchBack ends the stored strict mode, for a person who has looked at what
// caused it. Where the stored mode is aggressive already, nothing is written.
func SwitchBack(ctx context.Context, opt ModeOptions) (out report.Report, _ error) {
	defer finish(&out, opt.Log)
	plan := PlanOptions{Now: opt.Now, Log: opt.Log}
	now := plan.now()
	rep := report.New("mode", now)
	if err := registry.CheckReason(opt.Reason); err != nil {
		return rep, fmt.Errorf("-reason: %w", err)
	}
	if err := registry.MaySwitchBack(opt.Actor); err != nil {
		return rep, fmt.Errorf("-actor: %w", err)
	}
	switched := false
	reg, err := coord.Update(ctx, opt.Coordinator, func(reg registry.Registry) (registry.Registry, error) {
		stored, err := reg.Mode()
		if switched = err == nil && stored == registry.Strict; !switched {
			return reg, err
		}
		return registry.SwitchMode(reg, registry.ModeChange{To: registry.Aggressive, At: now.UTC(), Actor: opt.Actor, Reason: opt.Reason})
	})
	if err != nil {
		return rep, fmt.Errorf("switch the mode: %w", err)
	}
	if switched {
		plan.logf("strict mode is off since log position %d, by %s: %s", reg.Seq, opt.Actor.Kind+":"+opt.Actor.Name, opt.Reason)
	} else {
		plan.logf("the stored mode is aggressive already: nothing was changed")
	}
	if opt.Strict {
		plan.logf("\"mode: strict\" in .tfbraid/config.yaml of the base branch still asks for strict mode, and that counts")
	}
	if err := opt.show(ctx, &rep, reg, now); err != nil {
		// The mode is what was asked for by now. Without the numbers, an error
		// would say that it is not.
		plan.logf("warning: the mode is stored, and the numbers for the next switch could not be read: %v", err)
	}
	return rep, nil
}

// EffectiveMode returns the mode that reservations are made in: strict if either
// the coordinator or the base branch says so.
func EffectiveMode(ctx context.Context, c coord.Coordinator, configured bool) (string, error) {
	reg, _, err := c.Load(ctx)
	if err != nil {
		return "", fmt.Errorf("read the coordinator: %w", err)
	}
	var rep report.Report
	if err := noteMode(&rep, reg, configured); err != nil {
		return "", err
	}
	return rep.Mode.Effective, nil
}

// atFault says at which addresses the transaction that a difference is put down
// to has done something wrong, which is what counts for the drift repair rate
// (DESIGN.md 13.9). That takes a write of its own that the log has there: one
// that only read the address, or whose claim merely contains it, came last and
// changed nothing. A state that is not as the object really is then counts,
// unless the write was never begun. A configuration that differs counts if the transaction did not finish its
// write there, or if base, the commit that was compared, certainly never had
// what it applied. Where the base branch had it, something else was merged on
// top of it and not applied: the transaction only came last. Where git cannot
// tell, it does not count: a switch for no reason costs more than a late one.
func (opt ReconcileOptions) atFault(ctx context.Context, repo, base string, causes map[string]report.Cause, drifted []string, candidates []candidate) map[string]bool {
	land := LandOptions{Dir: repo, Coordinator: opt.Coordinator, Now: opt.Now, Log: opt.Log}
	absent := map[string]bool{} // by transaction
	out := map[string]bool{}
	for address, cause := range causes {
		i := slices.IndexFunc(candidates, func(c candidate) bool { return c.tx.ID == cause.Tx })
		if cause.Kind != "transaction" || i < 0 {
			continue
		}
		by := candidates[i]
		w, wrote := by.wrote(address)
		if !wrote {
			continue
		}
		if slices.Contains(drifted, address) {
			out[address] = w.Outcome != "not_started"
			continue
		}
		if slices.Contains([]string{"failed", "not_started", "in_doubt"}, w.Outcome) {
			out[address] = true
			continue
		}
		if _, asked := absent[cause.Tx]; !asked {
			answer, _, err := land.mergeOf(ctx, by.tx, base)
			if err != nil {
				land.plan().logf("could not look for the change of transaction %s in the base branch, so it does not count as the cause of drift: %v", cause.Tx, err)
			}
			absent[cause.Tx] = err == nil && answer == mergeAbsent
		}
		out[address] = absent[cause.Tx]
	}
	return out
}
