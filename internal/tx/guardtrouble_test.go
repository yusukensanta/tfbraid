package tx

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/proxy"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// unheard is a coordinator that counts what it is asked, and fails while err
// is set.
type unheard struct {
	coord.Coordinator
	err   error
	loads int
}

func (c *unheard) Load(ctx context.Context) (registry.Registry, coord.Version, error) {
	c.loads++
	if c.err != nil {
		var v coord.Version
		return registry.Registry{}, v, c.err
	}
	return c.Coordinator.Load(ctx)
}

// After the coordinator fails, the writes that follow are not held up for it:
// enforce refuses them at once, and observe-writes sends them on, until the
// cooldown has passed. The log says which kind of failure it was, once.
func TestGuardAfterAFailureDoesNotAskForAWhile(t *testing.T) {
	for _, enforce := range []bool{true, false} {
		c := guardStore(t)
		mine := holds(t, c, true, roleClaims(t, "planned")...)
		g := guardOf(t, c, enforce, mine)
		store := &unheard{Coordinator: c, err: errors.New("no route")}
		at := time.Now()
		var said []string
		g.coordinator, g.now = store, func() time.Time { return at }
		g.logf = func(format string, args ...any) { said = append(said, fmt.Sprintf(format, args...)) }
		for i := range 5 {
			if got := writeRole(g, fmt.Sprint("app", i), false); got != enforce {
				t.Fatalf("enforce %t: refused %t", enforce, got)
			}
		}
		if store.loads != 1 || len(said) != 1 || !strings.Contains(said[0], "did not answer") {
			t.Errorf("enforce %t: asked %d times, said %q", enforce, store.loads, said)
		}
		store.err, at = nil, at.Add(guardCooldown+time.Second)
		if writeRole(g, "later", false) {
			t.Errorf("enforce %t: refused after the coordinator is back", enforce)
		}
		findings, _ := g.findings(registry.Registry{}, verify.Shown{}, nil)
		if len(findings) != 2 {
			t.Errorf("enforce %t: the unchecked and the claimed: %+v", enforce, findings)
		}
	}
}

// The log tells a transaction that was taken over from one that is no longer
// applied.
func TestGuardSaysWhyItCannotClaim(t *testing.T) {
	for want, change := range map[string]func(*writeGuard, coord.Coordinator){
		"epoch is another":   func(g *writeGuard, _ coord.Coordinator) { g.epoch++ },
		"no longer APPLYING": func(g *writeGuard, c coord.Coordinator) { moveTo(t, c, g.id, registry.Partial) },
	} {
		c := guardStore(t)
		g := guardOf(t, c, true, holds(t, c, true, roleClaims(t, "planned")...))
		var said []string
		g.logf = func(format string, args ...any) { said = append(said, fmt.Sprintf(format, args...)) }
		change(g, c)
		if !writeRole(g, "app", false) || len(said) != 1 || !strings.Contains(said[0], want) {
			t.Errorf("%s: %q", want, said)
		}
	}
}

// In strict mode a claim to add to a parent is one to write it alone, as Reserve
// makes it, whether the mode is stored or asked for by the configuration.
func TestGuardInStrictMode(t *testing.T) {
	for name, strict := range map[string]bool{"configuration": true, "aggressive": false} {
		c := guardStore(t)
		parent := footprint.Real("aws", "aws_iam_role", "app")
		holds(t, c, false, footprint.Claim{Key: parent, Mode: footprint.Change})
		mine := holds(t, c, true, roleClaims(t, "planned")...)
		g := guardOf(t, c, true, mine)
		g.strict = strict
		if got := writeRole(g, "app", true); got != strict {
			t.Errorf("%s: refused %t", name, got)
		}
		alone := holds(t, c, true, roleClaims(t, "other")...)
		g = guardOf(t, c, true, alone)
		g.strict = strict
		writeRole(g, "free", true)
		at := slices.IndexFunc(footprintOf(t, c, alone), func(c footprint.Claim) bool { return c.Key == footprint.Real("aws", "aws_iam_role", "free") })
		want := footprint.Change
		if strict {
			want = footprint.Write
		}
		if at < 0 || footprintOf(t, c, alone)[at].Mode != want {
			t.Errorf("%s: %+v", name, footprintOf(t, c, alone))
		}
	}
}

// After a refusal, a retry with -wait does not queue behind the holder for what
// its plan does not have: it is granted at once, and the refusal of it says
// what to do.
func TestARetryAfterARefusalDoesNotQueue(t *testing.T) {
	c := guardStore(t)
	x := holds(t, c, true, roleClaims(t, "x")...)
	y := holds(t, c, true, roleClaims(t, "y")...)
	if !writeRole(guardOf(t, c, true, x), "y", false) {
		t.Fatal("not refused")
	}
	moveTo(t, c, y, registry.Partial)
	reg := moveTo(t, c, x, registry.Partial)
	old, _ := reg.Find(x)
	retry := registry.Tx{ID: x, Kind: "change", Actor: old.Actor, PRRef: old.PRRef, Claims: roleClaims(t, "x"),
		SnapshotSeq: reg.Seq, Continues: old.Epoch}
	_, d, err := registry.Reserve(reg, retry, true, time.Now(), registry.DefaultOptions())
	if err != nil || d.Outcome != registry.Granted {
		t.Errorf("%v %+v", err, d)
	}
}

// With a NO_PROXY of the job that keeps AWS from the proxy, no write is seen:
// enforce refuses before anything is applied, and observe-writes says so.
func TestTheProxyOfAnApplyThatNoProxyGoesAround(t *testing.T) {
	c := guardStore(t)
	mine := holds(t, c, true, roleClaims(t, "planned")...)
	reg, _, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("NO_PROXY", "amazonaws.com")
	t.Setenv("AWS_CA_BUNDLE", "")
	old := proxyOptions
	t.Cleanup(func() { proxyOptions = old })
	proxyOptions = func() proxy.Options { return proxy.Options{} }
	p := &prepared{planFile: "plan", policy: builtinPolicy(t)}
	opt := ApplyOptions{PlanOptions: PlanOptions{Dir: t.TempDir(), Coordinator: c, Observe: true, ObserveWrites: true, Enforce: true}}
	if watch, _, err := opt.guardApply(t.TempDir(), reg, mine, 1, p); watch != nil || err == nil || !strings.Contains(err.Error(), "NO_PROXY") {
		t.Errorf("enforce: %v %v", watch, err)
	}
	opt.Enforce = false
	watch, guard, err := opt.guardApply(t.TempDir(), reg, mine, 1, p)
	if err != nil {
		t.Fatal(err)
	}
	defer watch.proxy.Close()
	findings, refused := guard.findings(registry.Registry{}, verify.Shown{}, nil)
	if refused || len(findings) != 1 || findings[0].Blocking || !strings.Contains(findings[0].Message, "No write of the apply was seen") {
		t.Errorf("observe-writes: %+v", findings)
	}
}

// A refused rollback is advised to run again, and not to be rolled back.
func TestARefusedRollbackIsRunAgain(t *testing.T) {
	c := guardStore(t)
	other := holds(t, c, true, roleClaims(t, "app")...)
	mine := holds(t, c, true, roleClaims(t, "planned")...)
	g := guardOf(t, c, true, mine)
	if !writeRole(g, "app", false) {
		t.Fatal("not refused")
	}
	now := moveTo(t, c, other, registry.Partial)
	retry := []string{"tfbraid", "rollback", "the-reverted"}
	findings, _ := g.findings(now, verify.Shown{}, retry)
	actions := findings[0].NextActions
	if len(actions) != 2 || actions[0].Command != nil || !slices.Equal(actions[1].Command, retry) || actions[1].Action != "ask_human" {
		t.Errorf("%+v", actions)
	}
}

// A policy that gives a type no single name gives its object no key: nobody can
// be asked who holds it, which is not the same as nobody holding it.
func TestGuardOfAnObjectWithoutAKey(t *testing.T) {
	// aws_alb is another name of aws_lb in the built-in policy.
	repository, err := verify.Parse([]byte("version: 1\nrules:\n  - type: aws_iam_role\n    same_as: aws_alb\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, enforce := range []bool{true, false} {
		c := guardStore(t)
		g := guardOf(t, c, enforce, holds(t, c, true, footprint.Claim{Key: footprint.Addr("a.b"), Mode: footprint.Write}))
		g.policy = verify.Merge(builtinPolicy(t), repository)
		if got := writeRole(g, "app", false); got != enforce {
			t.Errorf("enforce %t: refused %t", enforce, got)
		}
		findings, refused := g.findings(registry.Registry{}, verify.Shown{}, nil)
		if refused != enforce || len(findings) != 1 || !strings.Contains(findings[0].Message, "no key under the policy") {
			t.Errorf("enforce %t: %+v", enforce, findings)
		}
	}
}
