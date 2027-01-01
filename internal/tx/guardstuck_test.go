package tx

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// moveTo advances a transaction that the test holds at epoch 1.
func moveTo(t *testing.T, c coord.Coordinator, id string, statuses ...registry.Status) registry.Registry {
	t.Helper()
	var reg registry.Registry
	for _, s := range statuses {
		var err error
		reg, err = coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
			return registry.Advance(reg, id, 1, s, time.Now(), registry.DefaultOptions())
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

func actionsOf(t *testing.T, g *writeGuard, now registry.Registry) []string {
	t.Helper()
	findings, refused := g.findings(now, verify.Shown{}, []string{"tfbraid", "apply", "-tx", g.id})
	if !refused || len(findings) != 1 || findings[0].Code != "REAL_RESOURCE" {
		t.Fatalf("%t %+v", refused, findings)
	}
	var out []string
	for _, a := range findings[0].NextActions {
		out = append(out, strings.Join(strings.Fields(a.Action+" "+strings.Join(a.AfterTx, ",")+" "+strings.Join(a.Command, " ")), " "))
	}
	return out
}

// Two applies that each write what the other holds are both refused, and both
// end PARTIAL. Waiting ends neither: the report of the one that ends last, and
// that of any later attempt, say to roll one back and not to wait.
func TestTwoAppliesThatRefuseEachOther(t *testing.T) {
	c := guardStore(t)
	x := holds(t, c, true, roleClaims(t, "x")...)
	y := holds(t, c, true, roleClaims(t, "y")...)
	a, b := guardOf(t, c, true, x), guardOf(t, c, true, y)
	if !writeRole(a, "y", false) || !writeRole(b, "x", false) {
		t.Fatal("a write of what the other holds was sent")
	}
	// Both are still applying: each can end by itself, as far as can be told.
	now := moveTo(t, c, x)
	if got, want := actionsOf(t, a, now), []string{"wait " + y, "retry tfbraid apply -tx " + x}; !slices.Equal(got, want) {
		t.Errorf("while the other applies: %q", got)
	}
	// The first has ended: the second, which ends after it, sees that.
	now = moveTo(t, c, x, registry.Partial)
	if got, want := actionsOf(t, b, now), []string{"ask_human", "ask_human tfbraid rollback " + y}; !slices.Equal(got, want) {
		t.Errorf("while the other is PARTIAL: %q", got)
	}
	// A retry of the first is refused for the same write, and does not wait.
	moveTo(t, c, y, registry.Partial)
	reg, _, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := actionsOf(t, a, reg), []string{"ask_human", "ask_human tfbraid rollback " + x}; !slices.Equal(got, want) {
		t.Errorf("both PARTIAL: %q", got)
	}
}

// What another wrote and landed since the state was read is refused by enforce,
// with no wait, and said by observe.
func TestGuardOfWhatHasLandedSince(t *testing.T) {
	for _, enforce := range []bool{true, false} {
		c := guardStore(t)
		mine := holds(t, c, true, roleClaims(t, "planned")...)
		other := holds(t, c, true, roleClaims(t, "app")...)
		now := moveTo(t, c, other, registry.Applied, registry.Committed, registry.Landed)
		g := guardOf(t, c, enforce, mine)
		if got := writeRole(g, "app", false); got != enforce {
			t.Errorf("enforce %t: refused %t", enforce, got)
		}
		if enforce {
			if got, want := actionsOf(t, g, now), []string{"retry tfbraid apply -tx " + mine}; !slices.Equal(got, want) {
				t.Errorf("%q", got)
			}
			continue
		}
		findings, _ := g.findings(now, verify.Shown{}, nil)
		if len(findings) != 1 || len(findings[0].ConflictsWith) != 1 || findings[0].ConflictsWith[0].Tx != other ||
			findings[0].ConflictsWith[0].Status != "LANDED" {
			t.Errorf("%+v", findings)
		}
	}
}

// A read is no permission to write: the object is claimed, and another's read
// of it refuses that.
func TestAHeldReadPermitsNoWrite(t *testing.T) {
	c := guardStore(t)
	read := builtinPolicy(t).Read("aws", "aws_iam_role", "app", true, "IAM")
	holds(t, c, false, read...)
	mine := holds(t, c, true, read...)
	if !writeRole(guardOf(t, c, true, mine), "app", false) {
		t.Error("a write was sent under a read")
	}
}

// A provider that gives up on a call does not stop the claim half way: the
// coordinator is asked to the end.
func TestGuardClaimsForACancelledCall(t *testing.T) {
	c := guardStore(t)
	mine := holds(t, c, true, roleClaims(t, "planned")...)
	g := guardOf(t, c, true, mine)
	g.coordinator = cancellable{c}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	r := httptest.NewRequest("POST", "https://iam.amazonaws.com/", nil).WithContext(gone)
	if g.Write(r, proxy.Call{Service: "IAM", Targets: []proxy.Target{{Type: "aws_iam_role", ID: "app", Name: true}}}) {
		t.Error("refused")
	}
	if !slices.ContainsFunc(footprintOf(t, c, mine), func(c footprint.Claim) bool { return c.Key == footprint.Real("aws", "aws_iam_role", "app") }) {
		t.Error("not claimed")
	}
}

// cancellable answers nothing of a context that has ended.
type cancellable struct{ coord.Coordinator }

func (c cancellable) Load(ctx context.Context) (registry.Registry, coord.Version, error) {
	if err := ctx.Err(); err != nil {
		var v coord.Version
		return registry.Registry{}, v, err
	}
	return c.Coordinator.Load(ctx)
}

// counting counts how often the registry is read.
type counting struct {
	coord.Coordinator
	loads *int
}

func (c counting) Load(ctx context.Context) (registry.Registry, coord.Version, error) {
	*c.loads++
	return c.Coordinator.Load(ctx)
}

// After the bound, the coordinator is not asked any more, and what is kept for
// the report stays small.
func TestGuardAfterTheBound(t *testing.T) {
	for _, enforce := range []bool{true, false} {
		c := guardStore(t)
		mine := holds(t, c, true, roleClaims(t, "planned")...)
		g := guardOf(t, c, enforce, mine)
		loads := 0
		g.coordinator, g.added = counting{c, &loads}, maxClaimsOfApply
		writeRole(g, "first", false)
		seen := loads
		for i := range 3 * maxListedKeys {
			if got := writeRole(g, fmt.Sprint("app", i), false); got != enforce {
				t.Fatalf("enforce %t: refused %t", enforce, got)
			}
		}
		if loads != seen {
			t.Errorf("enforce %t: the coordinator was read %d more times", enforce, loads-seen)
		}
		findings, _ := g.findings(registry.Registry{}, verify.Shown{}, nil)
		if len(findings) != 1 || len(findings[0].Keys) > maxListedKeys || !strings.Contains(findings[0].Message, "are not listed") {
			t.Errorf("enforce %t: %d findings, %d keys, %s", enforce, len(findings), len(findings[0].Keys), findings[0].Message)
		}
	}
}

// recover releases a claim whose write was never sent like any other claim.
func TestRecoverReleasesAClaimWhoseWriteWasNotSent(t *testing.T) {
	c := guardStore(t)
	mine := holds(t, c, true, roleClaims(t, "planned")...)
	g := guardOf(t, c, true, mine)
	ended := errors.New("tfbraid ended here")
	crashPoint = func(point string) {
		if point == "guard:claimed" {
			panic(ended)
		}
	}
	t.Cleanup(func() { crashPoint = nil })
	func() {
		defer func() {
			if got := recover(); got != ended {
				t.Errorf("%v", got)
			}
		}()
		writeRole(g, "app", false)
	}()
	claimed := func(c footprint.Claim) bool { return c.Key == footprint.Real("aws", "aws_iam_role", "app") }
	if !slices.ContainsFunc(footprintOf(t, c, mine), claimed) {
		t.Fatal("not claimed at the crash")
	}
	later := func() time.Time { return time.Now().Add(24 * time.Hour) }
	rep, err := Recover(ctx, RecoverOptions{Coordinator: c, TxID: mine, Release: true, Now: later})
	if err != nil || rep.Transaction == nil || rep.Transaction.Status != "LANDED" {
		t.Fatalf("%v %+v", err, rep)
	}
	reg, _, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tx, _ := reg.Find(mine); tx.Status.Holds() {
		t.Errorf("still held: %s", tx.Status)
	}
}

// An apply without the setting starts nothing, and one whose proxy cannot
// listen does not go on: both without an engine.
func TestTheProxyOfAnApplyIsStartedOnlyWhereAsked(t *testing.T) {
	c := guardStore(t)
	mine := holds(t, c, true, roleClaims(t, "planned")...)
	reg, _, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	old := proxyOptions
	t.Cleanup(func() { proxyOptions = old })
	started := 0
	proxyOptions = func() proxy.Options {
		started++
		return proxy.Options{Listen: func() (net.Listener, error) { return nil, errors.New("no port") }}
	}
	p := &prepared{planFile: "plan", policy: builtinPolicy(t)}
	opt := ApplyOptions{PlanOptions: PlanOptions{Dir: t.TempDir(), Coordinator: c}}
	if watch, guard, err := opt.guardApply(t.TempDir(), reg, mine, 1, p); watch != nil || guard != nil || err != nil || started != 0 {
		t.Errorf("without the setting: %v %v %v, %d", watch, guard, err, started)
	}
	opt.Observe = true
	if watch, _, err := opt.guardApply(t.TempDir(), reg, mine, 1, p); watch != nil || err != nil || started != 0 {
		t.Errorf("with observe, which is of the plans: %v %v, %d", watch, err, started)
	}
	opt.ObserveWrites = true
	if watch, _, err := opt.guardApply(t.TempDir(), reg, mine, 1, p); watch != nil || err == nil ||
		!strings.Contains(err.Error(), "the proxy of the apply") || started != 1 {
		t.Errorf("a proxy that cannot start: %v %v, %d", watch, err, started)
	}
}

// A hold of the whole is not a hold of a part: the part is claimed, so that
// whoever holds it refuses the write. Only where the reservation holds the
// whole alone is the claim not listed as unpredicted.
func TestAPartIsClaimedByItsOwnKey(t *testing.T) {
	route := proxy.Target{Type: "aws_route", Attributes: []string{"route_table_id", "destination_cidr_block"},
		Values: []string{"rtb-1", "10.0.0.0/8"}, Parts: []proxy.Target{{Type: "aws_route_table", ID: "rtb-1"}}}
	write := func(g *writeGuard) bool {
		return g.Write(httptest.NewRequest("POST", "https://ec2.us-east-1.amazonaws.com/", nil),
			proxy.Call{Service: "EC2", Targets: []proxy.Target{route}})
	}
	for _, mode := range []footprint.Mode{footprint.Write, footprint.Change} {
		c := guardStore(t)
		mine := holds(t, c, true, builtinPolicy(t).Written("aws", "aws_route_table", "rtb-1", false, mode, "EC2")...)
		g := guardOf(t, c, true, mine)
		before := len(footprintOf(t, c, mine))
		if write(g) || len(footprintOf(t, c, mine)) != before+1 {
			t.Fatalf("the table held %s: not claimed", mode)
		}
		findings, _ := g.findings(registry.Registry{}, verify.Shown{}, nil)
		if listed := len(findings) == 1; listed != (mode == footprint.Change) {
			t.Errorf("the table held %s: %+v", mode, findings)
		}
	}
	// Another holds the part: a hold of the whole does not permit its write.
	c := guardStore(t)
	part := builtinPolicy(t).WrittenTogether("aws", route.Type, route.Attributes, route.Values, footprint.Write, "EC2")
	holds(t, c, true, part...)
	mine := holds(t, c, true, builtinPolicy(t).Written("aws", "aws_route_table", "rtb-2", false, footprint.Write, "EC2")...)
	g := guardOf(t, c, true, mine)
	g.Created("aws_route_table", "rtb-1")
	if !write(g) {
		t.Error("a route that another holds was sent, since the apply holds or made its table")
	}
}

// No command of a refusal acts on another transaction, whatever state the
// holder is in.
func TestARefusalNamesNoCommandOnAnotherTransaction(t *testing.T) {
	c := guardStore(t)
	g := guardOf(t, c, true, holds(t, c, true, roleClaims(t, "mine")...))
	again := []string{"tfbraid", "apply", "-tx", g.id}
	own := []string{"tfbraid", "rollback", g.id}
	for _, status := range []registry.Status{registry.Reserved, registry.Applying, registry.Applied, registry.Committed,
		registry.Quarantined, registry.Partial, registry.Landed} {
		actions := g.refusedActions([]report.TxRef{{Tx: "other", Status: string(status)}}, again)
		still := status == registry.Quarantined || status == registry.Partial
		for _, a := range actions {
			if a.Command != nil && !slices.Equal(a.Command, again) && !slices.Equal(a.Command, own) {
				t.Errorf("%s: %+v", status, a)
			}
			if a.Action == "wait" && (still || status == registry.Landed) || a.Action == "recover" {
				t.Errorf("%s: %+v", status, a)
			}
		}
		if still != (actions[0].Action == "ask_human" && actions[0].Command == nil) {
			t.Errorf("%s: %+v", status, actions)
		}
	}
	if got := g.statesOf([]report.TxRef{{Tx: "other", Status: "QUARANTINED"}}); got != " Transaction other is QUARANTINED." {
		t.Errorf("%q", got)
	}
}

// What a call created is claimed before its answer goes on, so that no other
// transaction gets it, and the writes of it that follow are sent as before.
func TestWhatTheApplyCreatedIsClaimed(t *testing.T) {
	c := guardStore(t)
	mine := holds(t, c, true, roleClaims(t, "planned")...)
	g := guardOf(t, c, true, mine)
	g.Created("aws_vpc", "vpc-new")
	key := footprint.Real("aws", "aws_vpc", "vpc-new")
	claimed := func(c footprint.Claim) bool { return c.Key == key && c.Mode == footprint.Write }
	if !slices.ContainsFunc(footprintOf(t, c, mine), claimed) {
		t.Fatalf("not claimed: %+v", footprintOf(t, c, mine))
	}
	reg, _, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if blockers, err := registry.Conflicting(reg, "", []footprint.Claim{{Key: key, Mode: footprint.Write}}, false); err != nil || len(blockers) != 1 {
		t.Errorf("another can have it: %v %+v", err, blockers)
	}
	if findings, refused := g.findings(registry.Registry{}, verify.Shown{}, nil); refused || len(findings) != 0 {
		t.Errorf("it is listed: %+v", findings)
	}
	// It does not count for the bound of the writes.
	if g.added != 0 {
		t.Errorf("added %d", g.added)
	}
}

// An answer that names what another holds, as that of a call sent before can,
// does not make the object the apply's own: it is said, and a later write of it
// is refused.
func TestAnAnswerThatNamesWhatAnotherHolds(t *testing.T) {
	c := guardStore(t)
	other := holds(t, c, false, roleClaims(t, "theirs")...)
	mine := holds(t, c, true, roleClaims(t, "planned")...)
	g := guardOf(t, c, true, mine)
	g.Created("aws_iam_role", "theirs")
	if len(g.own) != 0 {
		t.Errorf("taken for the apply's own: %v", g.own)
	}
	if !writeRole(g, "theirs", false) {
		t.Error("written since an answer named it")
	}
	findings, _ := g.findings(registry.Registry{}, verify.Shown{}, nil)
	at := slices.IndexFunc(findings, func(f report.Finding) bool { return f.Code == "UNPREDICTED_CALL" })
	if at < 0 || findings[at].Blocking || len(findings[at].ConflictsWith) != 1 || findings[at].ConflictsWith[0].Tx != other {
		t.Errorf("%+v", findings)
	}
	// Where the coordinator does not answer, it is not the apply's either.
	g = guardOf(t, c, true, mine)
	g.coordinator = &unheard{Coordinator: c, err: errors.New("no route")}
	g.Created("aws_vpc", "vpc-lost")
	if len(g.own) != 0 {
		t.Errorf("%v", g.own)
	}
}

// A failure on the call that would cross the bound is said as what it is.
func TestAFailureAtTheBound(t *testing.T) {
	c := guardStore(t)
	g := guardOf(t, c, true, holds(t, c, true, roleClaims(t, "planned")...))
	g.added, g.coordinator = maxClaimsOfApply, &unheard{Coordinator: c, err: errors.New("no route")}
	writeRole(g, "app", false)
	findings, _ := g.findings(registry.Registry{}, verify.Shown{}, nil)
	if len(findings) != 1 || strings.Contains(findings[0].Message, "claimed as much as one attempt") {
		t.Errorf("%+v", findings)
	}
}
