package discover

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// The types of the writes for which the policy has no rule (DESIGN.md 13.4):
// each once and sorted, by the built-in rules and by those of the repository
// together. A data source is no write and is never among them.
func TestFootprintTypesWithoutRule(t *testing.T) {
	builtin, err := verify.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	if _, listed := builtin.Rule("aws_s3_bucket"); !listed {
		t.Fatal("the test assumes a built-in rule for aws_s3_bucket")
	}
	repository, err := verify.Parse([]byte("version: 1\nrules:\n  - type: google_named\n  - type: google_variant\n    same_as: google_plain\n" +
		"  - type: google_alias\n    same_as: google_named\n  - type: google_unfit\n    touches:\n      - { attribute: absent, as: google_named, mode: c }\n"))
	if err != nil {
		t.Fatal(err)
	}
	policy := verify.Merge(builtin, repository)
	create := func(address string) *tfjson.ResourceChange {
		c := change(address, nil, attrs{"name": "n", "bucket": "b"}) // what the rule of a bucket names
		c.Change.AfterUnknown = attrs{"id": true}
		return c
	}
	read := func(address string) *tfjson.ResourceChange {
		c := create(address)
		c.Mode, c.Change.Actions = tfjson.DataResourceMode, tfjson.Actions{tfjson.ActionRead}
		return c
	}
	var many, manyTypes []*tfjson.ResourceChange
	var wantMany []string
	for i := range 300 {
		typ := fmt.Sprintf("azurerm_kind_%03d", 299-i) // not in order
		many = append(many, create(typ+".a"), create(typ+".b"))
		wantMany = append(wantMany, typ)
		manyTypes = append(manyTypes, create(typ+".a"))
	}
	slices.Sort(wantMany)
	for _, tt := range []struct {
		name    string
		changes []*tfjson.ResourceChange
		policy  *verify.Policy
		want    []string
		whole   bool
	}{
		{name: "nothing is written", changes: noop("google_x.a"), policy: policy},
		{name: "a built-in rule", changes: one(create("aws_s3_bucket.a")), policy: policy},
		{name: "a rule of the repository with nothing but the type", changes: one(create("google_named.a")), policy: policy},
		{name: "a type that is the same as one with a rule", changes: one(create("google_alias.a")), policy: policy},
		{name: "no rule", changes: one(create("google_x.a")), policy: policy, want: []string{"google_x"}},
		{name: "the same without the rules of the repository", changes: []*tfjson.ResourceChange{create("google_named.a"), create("aws_s3_bucket.a")},
			policy: builtin, want: []string{"google_named"}},
		{name: "no policy at all", changes: []*tfjson.ResourceChange{create("google_named.a"), create("aws_s3_bucket.a")},
			want: []string{"aws_s3_bucket", "google_named"}},
		// The rule that is missing is that of the type whose keys are made.
		{name: "a type that is the same as one without a rule", changes: []*tfjson.ResourceChange{create("google_variant.a"), create("google_plain.a")},
			policy: policy, want: []string{"google_plain"}},
		{name: "some with and some without, each once and sorted", policy: policy, want: []string{"azurerm_b", "google_x"},
			changes: []*tfjson.ResourceChange{create("google_x.b"), create("aws_s3_bucket.a"), create("azurerm_b.a"), create("google_x.a"), create("google_named.a"),
				change("azurerm_b.old", attrs{"id": "1"}, nil)}},
		{name: "a data source", policy: policy, want: []string{"google_x"},
			changes: []*tfjson.ResourceChange{read("data.google_read.a"), create("google_x.a")}},
		{name: "a data source alone", changes: one(read("data.google_read.a")), policy: policy},
		{name: "hundreds", changes: many, policy: policy, want: wantMany},
		{name: "hundreds, one of each", changes: manyTypes, policy: policy, want: wantMany},
		// It runs beside no other change, so nothing is left unfound.
		{name: "a change of the whole state", policy: policy, whole: true,
			changes: []*tfjson.ResourceChange{create("google_unfit.a"), create("google_x.a")}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var files []string
			for _, rc := range tt.changes {
				if rc.Mode == tfjson.DataResourceMode {
					rc.Address = "data." + strings.TrimPrefix(rc.Address, "data.")
					typ, name, _ := strings.Cut(strings.TrimPrefix(rc.Address, "data."), ".")
					rc.Type = typ
					files = append(files, fmt.Sprintf("data %q %q {}\n", typ, name))
					continue
				}
				typ, name, _ := strings.Cut(rc.Address, ".")
				files = append(files, fmt.Sprintf("resource %q %q {}\n", typ, name))
			}
			cfg := config(t, "main.tf", strings.Join(files, ""))
			in := Input{Base: plan(), Head: plan(tt.changes), Final: plan(tt.changes), BaseConfig: cfg, HeadConfig: cfg, Policy: tt.policy}
			for _, rc := range tt.changes {
				if rc.Mode == tfjson.ManagedResourceMode && !rc.Change.Actions.NoOp() {
					in.Delta.Targets = append(in.Delta.Targets, rc.Address)
				}
			}
			slices.Sort(in.Delta.Targets)
			res, err := Footprint(in)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(res.WithoutRule, tt.want) {
				t.Errorf("types without a rule: %q, want %q", res.WithoutRule, tt.want)
			}
			// The list and the claims on types say the same.
			var claimed []string
			for _, c := range res.Claims {
				if c.Key.OfType() {
					claimed = append(claimed, strings.Split(string(c.Key), "/")[1])
				}
			}
			slices.Sort(claimed)
			if claimed = slices.Compact(claimed); !slices.Equal(claimed, tt.want) {
				t.Errorf("claims on types: %q, want %q", claimed, tt.want)
			}
			if whole := len(res.Claims) > 0 && res.Claims[0].Key == footprint.All; whole != tt.whole {
				t.Errorf("whole state: %v, want %v: %q", whole, tt.whole, keys(res.Claims))
			}
		})
	}
}
