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

// maxClaimsOfApply bounds what one apply adds to its footprint, so that what a
// provider sends cannot grow the registry without end.
const maxClaimsOfApply = 1000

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
	notClaimed                               int
	full                                     bool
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
func (g *writeGuard) claimsOf(service string, t proxy.Target) []footprint.Claim {
	mode := footprint.Write
	if t.Child {
		mode = footprint.Change
	}
	// The proxy decodes the calls of AWS alone, whose provider is aws.
	if len(t.Attributes) > 0 {
		return g.policy.WrittenTogether("aws", t.Type, t.Attributes, t.Values, mode, service)
	}
	return g.policy.Written("aws", t.Type, t.ID, t.Name, mode, service)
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
		if len(claims) == 0 || g.own[t.Type+"\x00"+t.ID] || g.covers(claims) {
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
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), guardDeadline)
	defer cancel()
	all := slices.Concat(need, secret)
	full := g.added+len(need) > maxClaimsOfApply
	blockers, err := g.claim(ctx, need, secret, full)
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
	}
	if full {
		g.full = true
		if g.enforce {
			// Nobody holds it now, and nothing would keep it that way.
			g.note(g.unchecked, all)
			g.refusedUnchecked = true
			return true
		}
	} else {
		g.added += len(need)
		g.permit(need)
	}
	g.notClaimed += hidden
	g.note(g.unpredicted, all)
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
		into[c.Key] = c
	}
}

// findings are what the report of the apply says of the writes, and whether one
// was refused. Every key is written as a digest.
func (g *writeGuard) findings(shown verify.Shown, retry []string) (out []report.Finding, refusedAny bool) {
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
			out = append(out, of[id])
		}
		return out
	}
	reconcile := []report.Action{{Action: "ask_human", Command: []string{"tfbraid", "reconcile"}}}
	again := report.Action{Action: "retry", Command: retry}
	if len(g.refused) > 0 {
		by := holders(g.refusedBy)
		out = append(out, report.Finding{
			Code: "REAL_RESOURCE", Blocking: true, Keys: keys(g.refused), ConflictsWith: by,
			NextActions: append(afterHolders(by, nil, nil), again),
			Message: "tfbraid refused calls of the apply that write what another transaction holds, and which the plan had not predicted. " +
				"What the apply did before them is done. A rule is missing in " + policyFile + " for the types in the keys.",
		})
	}
	if g.refusedUnchecked {
		out = append(out, report.Finding{
			Code: "REAL_RESOURCE", Blocking: true, Keys: keys(g.unchecked), NextActions: []report.Action{again},
			Message: "tfbraid refused calls of the apply that the plan had not predicted, because it could not claim what they write: " +
				"the coordinator did not answer, the transaction was no longer held, or the apply had claimed as much as it may.",
		})
	}
	var notes []string
	if g.notClaimed > 0 {
		notes = append(notes, fmt.Sprintf("%d of the objects are named by a sensitive value and were checked and not claimed.", g.notClaimed))
	}
	if g.full {
		notes = append(notes, fmt.Sprintf("The apply claimed as much as it may, %d claims: further writes were not claimed.", maxClaimsOfApply))
	}
	if len(g.unpredicted) > 0 {
		out = append(out, report.Finding{
			Code: "UNPREDICTED_CALL", Keys: keys(g.unpredicted), NextActions: reconcile,
			Message: strings.Join(append([]string{"The apply wrote objects that its plan had not predicted. A rule is missing or incomplete in " +
				policyFile + " for the types in the keys."}, notes...), " "),
		})
	}
	if len(g.crossed) > 0 {
		out = append(out, report.Finding{
			Code: "UNPREDICTED_CALL", Keys: keys(g.crossed), ConflictsWith: holders(g.crossedWith), NextActions: reconcile,
			Message: "Two transactions wrote one object: this apply wrote what another transaction holds, and its plan had not predicted it. " +
				"Reconcile after both have landed repairs the state.",
		})
	}
	if !g.refusedUnchecked && len(g.unchecked) > 0 {
		out = append(out, report.Finding{
			Code: "UNPREDICTED_CALL", Keys: keys(g.unchecked), NextActions: reconcile,
			Message: "The apply wrote objects that its plan had not predicted, and the coordinator could not be asked who holds them.",
		})
	}
	return out, len(g.refused) > 0 || g.refusedUnchecked
}
