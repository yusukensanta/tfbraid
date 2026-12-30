package tx

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

var digestKeyOfAnObject = regexp.MustCompile(`^real:terraform/terraform_data/hmac:[0-9a-f]{16}$`)

// A key on a real object of a type that no rule names goes into a report as a
// digest: the same for the same object in every report, so that a conflict can
// be matched, and never with the ID (DESIGN.md 13.5). The built-in resource
// has an ID and no rule.
func TestReportsDoNotHaveTheIDOfATypeWithoutARule(t *testing.T) {
	f := newApplyFixture(t)
	id := f.id("a")
	raw := "real:terraform/terraform_data/" + id
	f.branch("a2", data("a", `input = "a2"`))
	text := func(rep report.Report) string {
		t.Helper()
		doc, err := json.Marshal(rep)
		if err != nil {
			t.Fatal(err)
		}
		return string(doc) + rep.Markdown()
	}
	key := func(rep report.Report) string {
		t.Helper()
		if strings.Contains(text(rep), id) {
			t.Errorf("the ID is in the report:\n%s", text(rep))
		}
		// The key of a; an engine may also plan to update what reads it.
		i := slices.IndexFunc(rep.Footprint, func(k report.Key) bool { return k.Reason == "id of terraform_data.a" })
		if i < 0 {
			t.Fatalf("no key of the object: %+v", rep)
		}
		return rep.Footprint[i].Key
	}
	first, second := key(f.plan("a", f.c)), key(f.plan("a2", f.c))
	if !digestKeyOfAnObject.MatchString(first) || first != second {
		t.Errorf("two plans of one object: %q and %q", first, second)
	}
	// Without a coordinator there is nothing to key a digest with.
	if got := key(f.plan("a", nil)); got != "real:terraform/terraform_data/(withheld)" {
		t.Errorf("without a coordinator: %q", got)
	}
	applied := f.apply(f.options("a"))
	if applied.Result != report.OK || key(applied) != first {
		t.Errorf("the apply: %+v", applied)
	}
	// The registry has the key as it is: every version derives the same one.
	reg, _, err := f.c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	held, _ := reg.Find(applied.Transaction.ID)
	if !slices.ContainsFunc(held.Claims, func(c footprint.Claim) bool { return string(c.Key) == raw }) {
		t.Errorf("the registry has %+v", held.Claims)
	}
	// The other change is blocked, and its report says the same.
	blocked := f.apply(f.options("a2"))
	if blocked.Result != report.Blocked || key(blocked) != first {
		t.Errorf("the blocked apply: %+v", blocked)
	}
}

// The keys of a finding are written like those of the footprint: a conflict on
// an object reads the same from both sides.
func TestKeysOfAFindingAreShown(t *testing.T) {
	shown := builtinShown(t)
	shown.Secret = []byte("0123456789abcdef0123456789abcdef")
	secret := "S3cretValue"
	object := footprint.Real("x", "x_generated", secret)
	claim := func(address string) []footprint.Claim {
		return []footprint.Claim{{Key: object, Mode: footprint.Write, Addresses: []string{address}}}
	}
	var keys []string
	for _, pair := range [][2]string{{"x_generated.a", "x_generated.b"}, {"x_generated.b", "x_generated.a"}} {
		theirs := registry.Tx{ID: "other", Status: registry.Committed, Claims: claim(pair[1])}
		got := forecast(refused(t, claim(pair[0]), theirs), nil, shown, nil)
		doc, err := json.Marshal(got)
		if err != nil || len(got) != 1 || len(got[0].Keys) != 1 || strings.Contains(string(doc), secret) {
			t.Fatalf("%s, %v", doc, err)
		}
		keys = append(keys, got[0].Keys[0].Key)
	}
	if keys[0] != keys[1] || keys[0] != shown.Key(object) || !strings.HasPrefix(keys[0], "real:x/x_generated/hmac:") {
		t.Errorf("%q", keys)
	}
}
