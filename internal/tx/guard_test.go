package tx

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

func guardStore(t *testing.T) coord.Coordinator {
	t.Helper()
	c, err := sqlite.Open(ctx, t.TempDir()+"/log.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// holds reserves the claims for a transaction of another pull request, and
// with applying moves it on, and returns its ID.
func holds(t *testing.T, c coord.Coordinator, applying bool, claims ...footprint.Claim) string {
	t.Helper()
	id := newID(time.Now())
	tx := registry.Tx{ID: id, Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "other"}, PRRef: "o/r#other", Claims: claims}
	_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		tx.SnapshotSeq = reg.Seq
		next, d, err := registry.Reserve(reg, tx, false, time.Now(), registry.DefaultOptions())
		if err == nil && d.Outcome != registry.Granted {
			err = errors.New(string(d.Outcome))
		}
		if err != nil || !applying {
			return next, err
		}
		return registry.Advance(next, id, 1, registry.Applying, time.Now(), registry.DefaultOptions())
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func guardOf(t *testing.T, c coord.Coordinator, enforce bool, id string) *writeGuard {
	t.Helper()
	reg, _, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, _ := reg.Find(id)
	return newWriteGuard(c, time.Now, tx, tx.Epoch, enforce, builtinPolicy(t), sensitiveValues{map[string]string{"hidden-role": "a.b"}, map[string]string{}})
}

func roleClaims(t *testing.T, name string) []footprint.Claim {
	return builtinPolicy(t).Written("aws", "aws_iam_role", name, true, footprint.Write, "IAM")
}

func writeRole(g *writeGuard, name string, child bool) bool {
	r := httptest.NewRequest("POST", "https://iam.amazonaws.com/", nil)
	return g.Write(r, proxy.Call{Service: "IAM", Targets: []proxy.Target{{Type: "aws_iam_role", ID: name, Name: true, Child: child}}})
}

func footprintOf(t *testing.T, c coord.Coordinator, id string) []footprint.Claim {
	t.Helper()
	reg, _, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, _ := reg.Find(id)
	return tx.Claims
}

// silentStore is a coordinator that answers nothing.
type silentStore struct{ coord.Coordinator }

func (silentStore) Load(context.Context) (registry.Registry, coord.Version, error) {
	return registry.Registry{}, "", errors.New("unreachable")
}

// A write that the reservation predicted is sent on without a question, so it
// does not depend on the coordinator; any other is claimed first.
func TestGuardAsksOnlyForWhatWasNotPredicted(t *testing.T) {
	c := guardStore(t)
	mine := holds(t, c, true, roleClaims(t, "planned")...)
	g := guardOf(t, c, true, mine)
	g.coordinator = silentStore{c}
	if writeRole(g, "planned", false) || writeRole(g, "Planned", false) {
		t.Error("a predicted write needs the coordinator")
	}
	g.coordinator = c
	before := len(footprintOf(t, c, mine))
	if writeRole(g, "surprise", false) {
		t.Fatal("a write of what nobody holds was refused")
	}
	claims := footprintOf(t, c, mine)
	at := slices.IndexFunc(claims, func(c footprint.Claim) bool { return c.Key == footprint.Real("aws", "aws_iam_role", "surprise") })
	if len(claims) <= before || at < 0 || claims[at].Mode != footprint.Write || claims[at].Reason != verify.ObservedWrite+": IAM" {
		t.Errorf("not claimed: %+v", claims)
	}
	findings, refused := g.findings(registry.Registry{}, verify.Shown{Policy: builtinPolicy(t), Secret: []byte("k")}, []string{"tfbraid", "apply"})
	if refused || len(findings) != 1 || findings[0].Code != "UNPREDICTED_CALL" || findings[0].Blocking ||
		findings[0].NextActions[0].Action != "ask_human" || !slices.Equal(findings[0].NextActions[0].Command, []string{"tfbraid", "reconcile"}) {
		t.Fatalf("%t %+v", refused, findings)
	}
	for _, k := range findings[0].Keys {
		if !strings.HasPrefix(k.Key, "real:aws/aws_iam_role/hmac:") {
			t.Errorf("the ID is written out: %s", k.Key)
		}
	}
}

// A child that is added under a parent leaves the others, and writing the
// parent itself needs more than the claim of a child.
func TestGuardTellsAChildFromItsParent(t *testing.T) {
	c := guardStore(t)
	child := builtinPolicy(t).Written("aws", "aws_iam_role", "app", true, footprint.Change, "IAM")
	other := holds(t, c, false, child...)
	mine := holds(t, c, true, child...)
	g := guardOf(t, c, true, mine)
	if writeRole(g, "app", true) {
		t.Error("two that add to one role do not go together")
	}
	if !writeRole(g, "app", false) {
		t.Error("the role itself was written while another adds to it")
	}
	findings, refused := g.findings(registry.Registry{}, verify.Shown{}, []string{"tfbraid", "apply", "-tx", mine})
	if !refused || len(findings) != 1 || findings[0].Code != "REAL_RESOURCE" || !findings[0].Blocking ||
		len(findings[0].ConflictsWith) != 1 || findings[0].ConflictsWith[0].Tx != other {
		t.Fatalf("%t %+v", refused, findings)
	}
	actions := findings[0].NextActions
	if len(actions) != 2 || actions[0].Action != "wait" || !slices.Equal(actions[0].AfterTx, []string{other}) || actions[1].Action != "retry" {
		t.Errorf("%+v", actions)
	}
}

// What another holds, a reader among them, is refused in enforce and sent on in
// observe, which says that two wrote one object. Neither claims it.
func TestGuardOfWhatAnotherHolds(t *testing.T) {
	for _, enforce := range []bool{true, false} {
		c := guardStore(t)
		read := builtinPolicy(t).Read("aws", "aws_iam_role", "app", true, "IAM")
		other := holds(t, c, false, read...)
		mine := holds(t, c, true, roleClaims(t, "planned")...)
		g := guardOf(t, c, enforce, mine)
		before := len(footprintOf(t, c, mine))
		if got := writeRole(g, "app", false); got != enforce {
			t.Errorf("enforce %t: refused %t", enforce, got)
		}
		if len(footprintOf(t, c, mine)) != before {
			t.Errorf("enforce %t: claimed what another holds", enforce)
		}
		findings, refused := g.findings(registry.Registry{}, verify.Shown{}, []string{"tfbraid", "apply"})
		code, blocking := "UNPREDICTED_CALL", false
		if enforce {
			code, blocking = "REAL_RESOURCE", true
		}
		if refused != enforce || len(findings) != 1 || findings[0].Code != code || findings[0].Blocking != blocking ||
			len(findings[0].ConflictsWith) != 1 || findings[0].ConflictsWith[0].Tx != other {
			t.Errorf("enforce %t: %+v", enforce, findings)
		}
	}
}

// Of two applies that write one object which neither had predicted, one gets it.
func TestTwoGuardsOneObject(t *testing.T) {
	c := guardStore(t)
	guards := []*writeGuard{}
	for i := range 4 {
		guards = append(guards, guardOf(t, c, true, holds(t, c, true, roleClaims(t, "own"+strconv.Itoa(i))...)))
	}
	refused := make(chan bool, len(guards))
	for _, g := range guards {
		go func() { refused <- writeRole(g, "app", false) }()
	}
	through := 0
	for range guards {
		if !<-refused {
			through++
		}
	}
	if through != 1 {
		t.Errorf("%d writes went through", through)
	}
}

func TestGuardWhereTheCoordinatorDoesNotAnswer(t *testing.T) {
	for _, enforce := range []bool{true, false} {
		c := guardStore(t)
		g := guardOf(t, c, enforce, holds(t, c, true, roleClaims(t, "planned")...))
		g.coordinator = silentStore{c}
		if got := writeRole(g, "app", false); got != enforce {
			t.Errorf("enforce %t: refused %t", enforce, got)
		}
		findings, refused := g.findings(registry.Registry{}, verify.Shown{}, []string{"tfbraid", "apply"})
		code := "UNPREDICTED_CALL"
		if enforce {
			code = "REAL_RESOURCE"
		}
		if refused != enforce || len(findings) != 1 || findings[0].Code != code || len(findings[0].ConflictsWith) != 0 {
			t.Errorf("enforce %t: %+v", enforce, findings)
		}
	}
}

// An object that is named by a sensitive value is looked for and not claimed,
// and what this apply created is its own.
func TestGuardSensitiveAndOwn(t *testing.T) {
	c := guardStore(t)
	mine := holds(t, c, true, roleClaims(t, "planned")...)
	g := guardOf(t, c, true, mine)
	before := len(footprintOf(t, c, mine))
	if writeRole(g, "hidden-role", false) {
		t.Error("refused although nobody holds it")
	}
	if claims := footprintOf(t, c, mine); len(claims) != before {
		t.Errorf("a sensitive value was stored: %+v", claims)
	}
	other := holds(t, c, false, roleClaims(t, "hidden-role")...)
	if !writeRole(guardOf(t, c, true, mine), "hidden-role", false) {
		t.Errorf("not refused although %s holds it", other)
	}
	findings, _ := g.findings(registry.Registry{}, verify.Shown{}, nil)
	if len(findings) != 1 || !strings.Contains(findings[0].Message, "1 of the objects are named by a sensitive value") ||
		strings.Contains(findings[0].Message, "hidden") {
		t.Errorf("%+v", findings)
	}
	g.Created("aws_iam_role", "made-here")
	g.coordinator = silentStore{c}
	if writeRole(g, "made-here", false) {
		t.Error("what the apply created is not its own")
	}
}

// An apply adds only so many claims.
func TestGuardClaimsAreBounded(t *testing.T) {
	for _, enforce := range []bool{true, false} {
		c := guardStore(t)
		mine := holds(t, c, true, roleClaims(t, "planned")...)
		g := guardOf(t, c, enforce, mine)
		g.added = maxClaimsOfApply - 1
		before := len(footprintOf(t, c, mine))
		if got := writeRole(g, "app", false); got != enforce {
			t.Errorf("enforce %t: refused %t", enforce, got)
		}
		if len(footprintOf(t, c, mine)) != before {
			t.Errorf("enforce %t: claimed past the bound", enforce)
		}
		findings, _ := g.findings(registry.Registry{}, verify.Shown{}, nil)
		all := ""
		for _, f := range findings {
			all += f.Message
		}
		if !strings.Contains(all, "as much as one attempt may") {
			t.Errorf("enforce %t: %+v", enforce, findings)
		}
	}
}
