package discover

import (
	"slices"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// Instances that get another provider are claimed, whatever holds the rest,
// and a commit takes them.
func TestReboundInstances(t *testing.T) {
	cfg := config(t, "main.tf", `resource "t" "x" { input = "x" }`)
	p := plan(noop("t.x", "t.y"), one(change("t.w", attrs{"input": "1"}, attrs{"input": "2"})))
	in := Input{Base: plan(noop("t.x", "t.y")), Head: p, Final: p, BaseConfig: cfg, HeadConfig: cfg, Rebound: []string{"t.w", "t.x"}}
	for exclusive, want := range map[string][]string{"": {"w addr:t.w input", "w addr:t.x"}, "why": {"w *", "w addr:t.w input", "w addr:t.x"}} {
		in.Delta = Delta{Targets: []string{"t.w", "t.x"}, Exclusive: exclusive}
		res, err := Footprint(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := keys(res.Claims); !slices.Equal(got, want) || len(res.Writes) != 1 || !slices.Equal(res.Touched(), []string{"t.w", "t.x"}) {
			t.Errorf("exclusive %q: claims %q, want %q; %d writes; touched %q", exclusive, got, want, len(res.Writes), res.Touched())
		}
		if i := slices.IndexFunc(res.Claims, func(c footprint.Claim) bool { return c.Key == "addr:t.x" }); i >= 0 && res.Claims[i].Reason != footprint.Rebound {
			t.Errorf("the reason is %q", res.Claims[i].Reason)
		}
	}
}
