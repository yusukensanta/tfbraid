package tx

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// This file is layer 3 of DESIGN.md 13.5. A write that the plan predicted is
// under a claim of the reservation, which has kept everyone else off it: it is
// sent on without a question. Any other write that can be decoded is claimed
// before it is sent, in one swap of the registry, and is refused where that
// cannot be done and the mode is enforce.

// maxClaimsOfApply bounds what one attempt of an apply adds to its footprint,
// so that what a provider sends cannot grow the registry without end.
const maxClaimsOfApply = 1000

// maxListedKeys bounds the keys that the guard keeps for each finding.
const maxListedKeys = 100

// guardDeadline is how long a write waits for the coordinator. A test shortens
// it.
var guardDeadline = 30 * time.Second

type writeGuard struct {
	coordinator coord.Coordinator
	now         func() time.Time
	id          string
	epoch       int64
	enforce     bool
	policy      *verify.Policy
	sensitive   sensitiveValues

	mu sync.Mutex // one write is looked at at a time
	// held is the footprint, each key with its strongest mode.
	held map[footprint.Key]footprint.Mode
	// own are objects that this apply created, by type and ID.
	own   map[string]bool
	added int
	// What the report says, each claim once by its key.
	unpredicted, refused, crossed, unchecked map[footprint.Key]footprint.Claim
	refusedBy, crossedWith                   map[string]report.TxRef
	refusedUnchecked                         bool
	// more counts the claims that no finding lists, since it has enough.
	notClaimed, more int
	full             bool
}

func newWriteGuard(c coord.Coordinator, now func() time.Time, tx registry.Tx, epoch int64, enforce bool, policy *verify.Policy, sensitive sensitiveValues) *writeGuard {
	g := &writeGuard{
		coordinator: c, now: now, id: tx.ID, epoch: epoch, enforce: enforce, policy: policy, sensitive: sensitive,
		held: map[footprint.Key]footprint.Mode{}, own: map[string]bool{},
		unpredicted: map[footprint.Key]footprint.Claim{}, refused: map[footprint.Key]footprint.Claim{},
		crossed: map[footprint.Key]footprint.Claim{}, unchecked: map[footprint.Key]footprint.Claim{},
		refusedBy: map[string]report.TxRef{}, crossedWith: map[string]report.TxRef{},
	}
	g.permit(tx.Claims)
	return g
}

// permit adds claims to what a write is sent on under.
func (g *writeGuard) permit(claims []footprint.Claim) {
	for _, c := range claims {
		// A read keeps nobody from reading, and permits no write.
		if c.Mode == footprint.Write || c.Mode == footprint.Change && g.held[c.Key] != footprint.Write {
			g.held[c.Key] = c.Mode
		}
	}
}

// covers reports whether the footprint already permits a write of an object,
// of which claims are the keys: one of them is held in a mode that is as strong.
func (g *writeGuard) covers(claims []footprint.Claim) bool {
	if g.held[footprint.All] == footprint.Write {
		return true
	}
	return slices.ContainsFunc(claims, func(c footprint.Claim) bool {
		return g.held[c.Key] == footprint.Write || g.held[c.Key] == footprint.Change && c.Mode == footprint.Change
	})
}

// claimsOf are the claims that a write of a target needs.
func (g *writeGuard) claimsOf(service string, t proxy.Target) (claims []footprint.Claim) {
	mode := footprint.Write
	if t.Child {
		mode = footprint.Change
	}
	// The proxy decodes the calls of AWS alone, whose provider is aws.
	if t.ID != "" {
		for _, typ := range append([]string{t.Type}, t.Also...) {
			claims = append(claims, g.policy.Written("aws", typ, t.ID, t.Name, mode, service)...)
		}
	}
	if len(t.Attributes) > 0 {
		claims = append(claims, g.policy.WrittenTogether("aws", t.Type, t.Attributes, t.Values, mode, service)...)
	}
	return claims
}

// made reports whether a target is an object that this apply made, or is made
// of one: nobody else can have known it.
func (g *writeGuard) made(t proxy.Target) bool {
	ofOwn := func(typ string) bool { return t.ID != "" && g.own[typ+"\x00"+t.ID] }
	return ofOwn(t.Type) || slices.ContainsFunc(t.Also, ofOwn) || slices.ContainsFunc(t.Parts, g.made)
}

// predicted reports whether the footprint has a write of a target: the object
// itself, or one of those that it is part of, held alone.
func (g *writeGuard) predicted(service string, t proxy.Target, claims []footprint.Claim) bool {
	return g.covers(claims) || slices.ContainsFunc(t.Parts, func(part proxy.Target) bool {
		part.Child = false
		return g.covers(g.claimsOf(service, part))
	})
}

// Created is proxy.Guard: an object that this apply made is its own.
func (g *writeGuard) Created(typ, id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.own[typ+"\x00"+id] = true
}

// Write is proxy.Guard.
func (g *writeGuard) Write(r *http.Request, call proxy.Call) (refuse bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	// need are the claims to add; secret those that are only checked, since
	// their key would store a sensitive value.
	var need, secret []footprint.Claim
	hidden := 0
	for _, t := range call.Targets {
		claims := g.claimsOf(call.Service, t)
		if len(claims) == 0 || g.made(t) || g.predicted(call.Service, t, claims) {
			continue
		}
		if slices.ContainsFunc(append([]string{t.ID}, t.Values...), func(id string) bool { _, marked := g.sensitive.names(id); return marked }) {
			secret, hidden = append(secret, claims...), hidden+1
			continue
		}
		need = append(need, claims...)
	}
	if len(need)+len(secret) == 0 {
		return false
	}
	all := slices.Concat(need, secret)
	if g.full {
		// The coordinator is not asked any more: nothing further is claimed.
		return g.beyond(all)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), guardDeadline)
	defer cancel()
	g.full = g.added+len(need) > maxClaimsOfApply
	blockers, err := g.claim(ctx, need, secret, g.full)
	switch {
	case err != nil:
		g.note(g.unchecked, all)
		g.refusedUnchecked = g.refusedUnchecked || g.enforce
		return g.enforce
	case len(blockers) > 0:
		into, by := g.crossed, g.crossedWith
		if g.enforce {
			into, by = g.refused, g.refusedBy
		}
		g.note(into, all)
		for _, b := range blockers {
			by[b.TxID] = report.TxRef{Tx: b.TxID, Status: string(b.Status), PRRef: b.PRRef}
		}
		return g.enforce
	case g.full:
		return g.beyond(all)
	}
	g.added += len(need)
	g.permit(need)
	g.notClaimed += hidden
	g.note(g.unpredicted, all)
	return false
}

// beyond is the answer to a write that was not predicted, after the apply has
// claimed as much as it may: enforce refuses it, since nothing would keep
// others off the object.
func (g *writeGuard) beyond(claims []footprint.Claim) (refuse bool) {
	if g.enforce {
		g.note(g.unchecked, claims)
		g.refusedUnchecked = true
		return true
	}
	g.note(g.unpredicted, claims)
	return false
}

// claim adds need to the footprint in one swap, if nobody holds it, after it
// has looked whether anybody holds secret. With full, need is only looked at as
// well.
func (g *writeGuard) claim(ctx context.Context, need, secret []footprint.Claim, full bool) ([]registry.Blocker, error) {
	check := secret
	if full {
		check = slices.Concat(secret, need)
	}
	if len(check) > 0 {
		reg, _, err := g.coordinator.Load(ctx)
		if err != nil {
			return nil, err
		}
		blockers, err := registry.Conflicting(registry.Expire(reg, g.now()), g.id, check)
		if err != nil || len(blockers) > 0 {
			return blockers, err
		}
	}
	if full || len(need) == 0 {
		return nil, nil
	}
	var blockers []registry.Blocker
	_, err := coord.Update(ctx, g.coordinator, func(reg registry.Registry) (next registry.Registry, err error) {
		next, blockers, err = registry.Extend(reg, g.id, g.epoch, need, g.now())
		return next, err
	})
	if err == nil && len(blockers) == 0 {
		crash("guard:claimed")
	}
	return blockers, err
}

func (g *writeGuard) note(into map[footprint.Key]footprint.Claim, claims []footprint.Claim) {
	for _, c := range claims {
		if _, listed := into[c.Key]; !listed && len(into) >= maxListedKeys {
			g.more++
			continue
		}
		into[c.Key] = c
	}
}

// ruleHint ends what a finding says of a write that was not predicted.
const ruleHint = " Where a rule of " + policyFile + " for the type could have told the plan, it is missing or incomplete; " +
	"a name or ID that the plan did not know cannot be predicted."

// refusedActions say how to go on after a refusal. A holder that moves by
// itself is waited for. One that is PARTIAL does not: it can be waiting for
// what this transaction holds, and then neither ends until a person rolls one
// of the two back, or lands the holder.
func (g *writeGuard) refusedActions(by []report.TxRef, retry []string) []report.Action {
	again := report.Action{Action: "retry", Command: retry}
	undo := func(id string) report.Action {
		return report.Action{Action: "ask_human", Command: []string{"tfbraid", "rollback", id}}
	}
	var stuck []report.Action
	for _, ref := range by {
		if ref.Status == string(registry.Partial) {
			stuck = append(stuck, undo(ref.Tx))
		}
	}
	if len(stuck) > 0 {
		return append(stuck, undo(g.id))
	}
	// What has landed is not waited for.
	holding := slices.DeleteFunc(slices.Clone(by), func(ref report.TxRef) bool { return ref.Status == string(registry.Landed) })
	return append(afterHolders(holding, nil, nil), again)
}

// findings are what the report of the apply says of the writes, and whether one
// was refused. Every key is written as a digest. now is the registry as it is
// when the apply has ended, for the status of the holders, or the zero value.
func (g *writeGuard) findings(now registry.Registry, shown verify.Shown, retry []string) (out []report.Finding, refusedAny bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	keys := func(of map[footprint.Key]footprint.Claim) (out []report.Key) {
		for _, k := range slices.Sorted(maps.Keys(of)) {
			key := report.Key{Key: shown.Claim(k, of[k].Reason), Mode: string(of[k].Mode)}
			if !slices.Contains(out, key) {
				out = append(out, key)
			}
		}
		return out
	}
	holders := func(of map[string]report.TxRef) (out []report.TxRef) {
		for _, id := range slices.Sorted(maps.Keys(of)) {
			ref := of[id]
			if tx, ok := now.Find(id); ok {
				ref.Status = string(tx.Status)
			}
			out = append(out, ref)
		}
		return out
	}
	reconcile := []report.Action{{Action: "ask_human", Command: []string{"tfbraid", "reconcile"}}}
	var notes []string
	if g.notClaimed > 0 {
		notes = append(notes, fmt.Sprintf("%d of the objects are named by a sensitive value and were checked and not claimed.", g.notClaimed))
	}
	if g.full {
		notes = append(notes, fmt.Sprintf("The apply claimed as much as one attempt may, %d claims: further writes were not claimed.", maxClaimsOfApply))
	}
	if g.more > 0 {
		notes = append(notes, fmt.Sprintf("%d further claims are not listed.", g.more))
	}
	with := func(message string) string { return strings.Join(append([]string{message}, notes...), " ") }
	if len(g.refused) > 0 {
		by := holders(g.refusedBy)
		out = append(out, report.Finding{
			Code: "REAL_RESOURCE", Blocking: true, Keys: keys(g.refused), ConflictsWith: by, NextActions: g.refusedActions(by, retry),
			Message: with("tfbraid refused calls of the apply that write what another transaction holds, or has written since the state was " +
				"read, and which the plan had not predicted. What the apply did before them is done. A transaction that is PARTIAL " +
				"does not move by itself: do not wait for it." + ruleHint),
		})
	}
	if g.refusedUnchecked {
		out = append(out, report.Finding{
			Code: "REAL_RESOURCE", Blocking: true, Keys: keys(g.unchecked), NextActions: []report.Action{{Action: "retry", Command: retry}},
			Message: with("tfbraid refused calls of the apply that the plan had not predicted, because it could not claim what they write: " +
				"the coordinator did not answer, the transaction was no longer held, or the apply had claimed as much as it may."),
		})
	}
	if len(g.unpredicted) > 0 {
		out = append(out, report.Finding{
			Code: "UNPREDICTED_CALL", Keys: keys(g.unpredicted), NextActions: reconcile,
			Message: with("The apply wrote objects that its plan had not predicted." + ruleHint),
		})
	}
	if len(g.crossed) > 0 {
		out = append(out, report.Finding{
			Code: "UNPREDICTED_CALL", Keys: keys(g.crossed), ConflictsWith: holders(g.crossedWith), NextActions: reconcile,
			Message: "Two transactions wrote one object: this apply wrote what another transaction holds, or has written since the state " +
				"was read, and its plan had not predicted it. Reconcile after both have landed repairs the state.",
		})
	}
	if !g.refusedUnchecked && len(g.unchecked) > 0 {
		out = append(out, report.Finding{
			Code: "UNPREDICTED_CALL", Keys: keys(g.unchecked), NextActions: reconcile,
			Message: with("The apply wrote objects that its plan had not predicted, and the coordinator could not be asked who holds them."),
		})
	}
	return out, len(g.refused) > 0 || g.refusedUnchecked
}
