package tx

import (
	"context"
	"errors"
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

// maxMadeObjects bounds the claims on what the apply created, beside that of
// the writes. Beyond it an object is not taken to be the apply's own. A test
// lowers it.
var maxMadeObjects = 20000

// guardDeadline is how long a write waits for the coordinator, and
// guardCooldown how long after it failed the writes that follow are taken not
// to be checkable, without asking again. A test shortens them.
var (
	guardDeadline = 30 * time.Second
	guardCooldown = 10 * time.Second
)

type writeGuard struct {
	coordinator coord.Coordinator
	now         func() time.Time
	id          string
	epoch       int64
	enforce     bool
	policy      *verify.Policy
	sensitive   sensitiveValues
	// strict is "mode: strict" of the configuration (13.9).
	strict bool
	logf   func(string, ...any)
	// blind says why no write of the apply is seen, or is empty.
	blind string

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
	// downUntil is the end of the cooldown, and said what the log has had.
	downUntil time.Time
	said      string
	// more counts the claims that no finding lists, since it has enough.
	notClaimed, more int
	full, unkeyed    bool
	// lost counts the created objects that could not be claimed, and unread
	// says that the status of the holders could not be read at the end.
	lost   int
	unread bool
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
		claims = append(claims, g.policy.Written("aws", t.Type, t.ID, t.Name, mode, service)...)
	}
	if len(t.Attributes) > 0 {
		claims = append(claims, g.policy.WrittenTogether("aws", t.Type, t.Attributes, t.Values, mode, service)...)
	}
	return claims
}

// made reports whether a target is an object that this apply made: nobody else
// can have known it.
func (g *writeGuard) made(t proxy.Target) bool {
	return t.ID != "" && g.own[t.Type+"\x00"+t.ID]
}

// couldNotBePlanned reports whether no plan could have named a target that has
// parts: the apply made one of them, or the reservation holds one alone, which
// is all that a plan that writes inside it says. Such a target is claimed like
// any other, and refused like any other; it is only not listed as unpredicted.
func (g *writeGuard) couldNotBePlanned(service string, t proxy.Target) bool {
	return slices.ContainsFunc(t.Parts, func(part proxy.Target) bool {
		part.Child = false
		return g.made(part) || g.covers(g.claimsOf(service, part))
	})
}

// Created is proxy.Guard. What the answer to a creating call names is claimed
// before the answer reaches the provider, so that it is this transaction's
// like everything else that it wrote: nobody else can reserve it then. It is
// the apply's own only where that claim is stored. The answer can be that of a
// call which was sent before, and name what another holds by now.
func (g *writeGuard) Created(typ, id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.own) >= maxMadeObjects {
		return
	}
	service := "EC2"
	if strings.HasPrefix(typ, "aws_iam_") {
		service = "IAM"
	}
	claims := g.claimsOf(service, proxy.Target{Type: typ, ID: id})
	if _, marked := g.sensitive.names(id); marked || len(claims) == 0 {
		return
	}
	if !g.covers(claims) {
		if g.now().Before(g.downUntil) {
			g.lost++
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), guardDeadline)
		defer cancel()
		blockers, err := g.claim(ctx, claims, nil, false)
		switch {
		case err != nil:
			g.failed(err)
			g.lost++
			return
		case len(blockers) > 0:
			// The call has been made: it is said, and not refused.
			g.note(g.crossed, claims)
			for _, b := range blockers {
				if len(g.crossedWith) < maxListedKeys {
					g.crossedWith[b.TxID] = report.TxRef{Tx: b.TxID, Status: string(b.Status), PRRef: b.PRRef}
				}
			}
			return
		}
		g.permit(claims)
	}
	g.own[typ+"\x00"+id] = true
}

// Write is proxy.Guard.
func (g *writeGuard) Write(r *http.Request, call proxy.Call) (refuse bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	// need are the claims to add; secret those that are only checked, since
	// their key would store a sensitive value; and quiet those of need that are
	// not listed as unpredicted.
	var need, secret []footprint.Claim
	quiet := map[footprint.Key]bool{}
	hidden, unkeyed := 0, false
	for _, t := range call.Targets {
		if g.held[footprint.All] == footprint.Write {
			continue
		}
		claims := g.claimsOf(call.Service, t)
		if len(claims) == 0 {
			unkeyed = true
			continue
		}
		// The object's own key, and no other, permits its write.
		if g.covers(claims) {
			continue
		}
		if slices.ContainsFunc(append([]string{t.ID}, t.Values...), func(id string) bool { _, marked := g.sensitive.names(id); return marked }) {
			secret, hidden = append(secret, claims...), hidden+1
			continue
		}
		if g.couldNotBePlanned(call.Service, t) {
			for _, c := range claims {
				quiet[c.Key] = true
			}
		}
		need = append(need, claims...)
	}
	// A policy that gives a type no single name gives its object no key, and
	// nothing can be checked of it.
	if unkeyed {
		g.refusedUnchecked = g.refusedUnchecked || g.enforce
		g.unkeyed = true
		if g.enforce {
			return true
		}
	}
	if len(need)+len(secret) == 0 {
		return false
	}
	all := slices.Concat(need, secret)
	if g.full {
		// The coordinator is not asked any more: nothing further is claimed.
		return g.beyond(all)
	}
	if g.now().Before(g.downUntil) {
		return g.notChecked(all)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), guardDeadline)
	defer cancel()
	full := g.added+len(need) > maxClaimsOfApply
	blockers, err := g.claim(ctx, need, secret, full)
	switch {
	case err != nil:
		g.failed(err)
		return g.notChecked(all)
	}
	g.full = full
	switch {
	case len(blockers) > 0:
		into, by := g.crossed, g.crossedWith
		if g.enforce {
			into, by = g.refused, g.refusedBy
		}
		g.note(into, all)
		for _, b := range blockers {
			// A PARTIAL holder decides what the report advises, so it is kept.
			if len(by) < maxListedKeys || b.Status == registry.Partial {
				by[b.TxID] = report.TxRef{Tx: b.TxID, Status: string(b.Status), PRRef: b.PRRef}
			}
		}
		return g.enforce
	case g.full:
		return g.beyond(all)
	}
	g.said = ""
	g.added += len(need)
	g.permit(need)
	g.notClaimed += hidden
	g.note(g.unpredicted, slices.DeleteFunc(all, func(c footprint.Claim) bool { return quiet[c.Key] }))
	return false
}

// notChecked is the answer to a write of which it cannot be told who holds the
// object.
func (g *writeGuard) notChecked(claims []footprint.Claim) (refuse bool) {
	g.note(g.unchecked, claims)
	g.refusedUnchecked = g.refusedUnchecked || g.enforce
	return g.enforce
}

// failed starts the cooldown, and says once in the log what kind of failure it
// was.
func (g *writeGuard) failed(err error) {
	g.downUntil = g.now().Add(guardCooldown)
	why := "the coordinator did not answer"
	switch {
	case errors.Is(err, registry.ErrStaleEpoch):
		why = "the transaction was taken over: its epoch is another"
	case errors.Is(err, registry.ErrTransition), errors.Is(err, registry.ErrNotFound):
		why = "the transaction is no longer APPLYING"
	}
	if why != g.said && g.logf != nil {
		g.logf("warning: proxy: a write that the plan did not predict could not be claimed: %s", why)
	}
	g.said = why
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
		blockers, err := registry.Conflicting(registry.Expire(reg, g.now()), g.id, check, g.strict)
		if err != nil || len(blockers) > 0 {
			return blockers, err
		}
	}
	if full || len(need) == 0 {
		return nil, nil
	}
	var blockers []registry.Blocker
	_, err := coord.Update(ctx, g.coordinator, func(reg registry.Registry) (next registry.Registry, err error) {
		next, blockers, err = registry.Extend(reg, g.id, g.epoch, need, g.strict, g.now())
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

// motionless reports whether a holder does not move by itself: a PARTIAL one waits
// for someone to run it again, and a QUARANTINED one for recover.
func motionless(ref report.TxRef) bool {
	return ref.Status == string(registry.Partial) || ref.Status == string(registry.Quarantined)
}

// refusedActions say how to go on after a refusal. A holder that moves by
// itself is waited for. One that does not can be waiting for what this
// transaction holds: a person chooses what becomes of it, or rolls this
// transaction back. No command acts on another transaction.
func (g *writeGuard) refusedActions(by []report.TxRef, retry []string) []report.Action {
	// A holder of which the status could not be read at the end may be one that
	// does not move any more.
	if slices.ContainsFunc(by, motionless) || g.unread && len(by) > 0 {
		// A rollback is not rolled back: it is run again.
		own := []string{"tfbraid", "rollback", g.id}
		if len(retry) > 1 && retry[1] == "rollback" {
			own = retry
		}
		return []report.Action{{Action: "ask_human"}, {Action: "ask_human", Command: own}}
	}
	// What has landed is not waited for.
	var wait []string
	for _, ref := range by {
		if ref.Status != string(registry.Landed) {
			wait = append(wait, ref.Tx)
		}
	}
	again := report.Action{Action: "retry", Command: retry}
	if len(wait) == 0 {
		return []report.Action{again}
	}
	return []report.Action{{Action: "wait", AfterTx: wait}, again}
}

// statesOf says in which status each holder is.
func (g *writeGuard) statesOf(by []report.TxRef) (out string) {
	if g.unread {
		return " In which status the transactions in the way are now could not be read."
	}
	for _, ref := range by {
		out += fmt.Sprintf(" Transaction %s is %s.", ref.Tx, ref.Status)
	}
	return out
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
	if g.unkeyed {
		notes = append(notes, "Some writes have no key under the policy, so nobody could be asked who holds their objects.")
	}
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
				"read, and which the plan had not predicted. What the apply did before them is done." + g.statesOf(by) + " A transaction " +
				"that is PARTIAL or QUARANTINED does not move by itself: do not wait for it. Where a holder is one of these, there are " +
				"two ways, one of them: the holder is brought to its end by its own pull request, or this transaction is rolled back." +
				ruleHint),
		})
	}
	if g.lost > 0 {
		out = append(out, report.Finding{
			Code: "UNPREDICTED_CALL", NextActions: []report.Action{{Action: "ask_human"}},
			Message: fmt.Sprintf("%d objects that the apply created could not be claimed, since the coordinator did not answer. "+
				"Until the state is committed another transaction can reserve them.", g.lost),
		})
	}
	if g.blind != "" {
		out = append(out, report.Finding{
			Code: "UNPREDICTED_CALL", NextActions: []report.Action{{Action: "ask_human"}},
			Message: "No write of the apply was seen, so none was claimed or checked: " + g.blind + ".",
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
	if !g.refusedUnchecked && (len(g.unchecked) > 0 || g.unkeyed && len(g.unpredicted) == 0) {
		out = append(out, report.Finding{
			Code: "UNPREDICTED_CALL", Keys: keys(g.unchecked), NextActions: reconcile,
			Message: with("The apply wrote objects that its plan had not predicted, and the coordinator could not be asked who holds them."),
		})
	}
	return out, len(g.refused) > 0 || g.refusedUnchecked
}
