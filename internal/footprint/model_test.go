package footprint

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
)

// This is the model of spikes/footprint-model run against the real conflict
// function (guarantee G3, DESIGN.md 3.8). A configuration is a random DAG of
// resources, each computing a value from its parents. Changes are planned alone
// against one snapshot. If they are judged conflict-free, merging their writes
// must equal evaluating the merged configuration.

type modelFunc map[string]int // parent values -> own value

type modelGraph struct {
	parents [][]int // always lower-numbered
	funcs   []modelFunc
}

func (g modelGraph) eval(change map[int]modelFunc) []int {
	values := make([]int, len(g.parents))
	for n, ps := range g.parents {
		f := g.funcs[n]
		if c, ok := change[n]; ok {
			f = c
		}
		values[n] = f[modelInput(values, ps)]
	}
	return values
}

func modelInput(values, parents []int) string {
	s := ""
	for _, p := range parents {
		s += fmt.Sprint(values[p])
	}
	return s
}

// Few distinct results, so that a change is often absorbed downstream: that is
// where write skew hides.
func randomFunc(rng *rand.Rand, parents int) modelFunc {
	f := modelFunc{}
	for i := range 1 << parents {
		key := ""
		for b := range parents {
			key += fmt.Sprint(i >> b & 1)
		}
		f[key] = 0
		if rng.IntN(3) == 0 {
			f[key] = 1
		}
	}
	return f
}

func modelClaims(g modelGraph, before, after []int, change map[int]modelFunc, reads bool) []Claim {
	addr := func(n int) Key { return Addr(fmt.Sprintf("t.n%d", n)) }
	writes := map[int]bool{}
	for n := range g.parents {
		if _, seed := change[n]; seed || before[n] != after[n] {
			writes[n] = true
		}
	}
	var claims []Claim
	for n, ps := range g.parents {
		evaluated := writes[n] || slices.ContainsFunc(ps, func(p int) bool { return before[p] != after[p] })
		if writes[n] {
			claims = append(claims, w(addr(n)))
		}
		if evaluated && reads {
			for _, p := range ps {
				claims = append(claims, r(addr(p)))
			}
		}
	}
	return claims
}

func runModel(t *testing.T, trials int, reads bool) (disjoint, broken int) {
	rng := rand.New(rand.NewPCG(7, 7))
	for range trials {
		g := modelGraph{}
		for n := range 4 + rng.IntN(9) {
			ps := rng.Perm(n)
			ps = ps[:min(len(ps), rng.IntN(4))]
			g.parents = append(g.parents, ps)
			g.funcs = append(g.funcs, randomFunc(rng, len(ps)))
		}
		base := g.eval(nil)
		merged := slices.Clone(base)
		all := map[int]modelFunc{}
		var held []*Footprint
		ok := true
		for range 2 + rng.IntN(3) {
			change := map[int]modelFunc{}
			for range 1 + rng.IntN(2) {
				n := rng.IntN(len(g.parents))
				change[n] = randomFunc(rng, len(g.parents[n]))
			}
			after := g.eval(change)
			f := mustNew(t, modelClaims(g, base, after, change, reads)...)
			ok = ok && !slices.ContainsFunc(held, func(h *Footprint) bool { return len(Conflicts(f, h)) > 0 })
			held = append(held, f)
			for n := range after {
				if after[n] != base[n] {
					merged[n] = after[n]
				}
			}
			maps.Copy(all, change)
		}
		if !ok {
			continue
		}
		disjoint++
		if !slices.Equal(merged, g.eval(all)) {
			broken++
		}
	}
	return disjoint, broken
}

func TestConflictFreeChangesAreSerializable(t *testing.T) {
	const trials = 20_000
	disjoint, broken := runModel(t, trials, true)
	t.Logf("%d of %d groups conflict-free", disjoint, trials)
	if disjoint < trials/100 {
		t.Fatalf("only %d conflict-free groups: the test proves little", disjoint)
	}
	if broken > 0 {
		t.Errorf("%d of %d conflict-free groups gave a wrong result", broken, disjoint)
	}
	// Without read claims the same check must fail, or it could not detect skew.
	if _, broken := runModel(t, trials, false); broken == 0 {
		t.Error("the model does not notice missing read claims")
	}
}
