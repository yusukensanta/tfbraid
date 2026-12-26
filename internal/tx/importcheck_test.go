//go:build unix

package tx

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// A creation without a recorded end, and an object that has the name and is
// not what the creation was to make: AWS has one set of names for the clusters
// of RDS, DocumentDB, and Neptune, and an import by name finds any of them.
// The stand-in for the engine of the cluster is the name that the provider
// reads back.
func TestRecoverTakesNoObjectOfAnotherKind(t *testing.T) {
	const byName = "version: 1\nrules:\n  - type: stub_object\n    natural_key: [name]\n    import_id: \"{name}\"\n"
	for name, tt := range map[string]struct {
		check, how string
		taken      bool
	}{
		"another kind, without the check": {"", "named", true}, // why the check is needed
		"another kind":                    {"    import_check: [name]\n", "named", false},
		"the same kind":                   {"    import_check: [name]\n", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newSettingsFixture(t, stubUS, map[string]string{policyFile: byName + tt.check})
			f.branch("other", map[string]string{"q.tf": stubObject("q", inUS)})
			f.c = &lossy{Coordinator: f.c, lost: []string{"stub_object.q"}}
			id := f.dies(f.options("other"))
			if tt.how != "" {
				p.will("us", tt.how)
			}
			before := f.raw()
			rep, err := f.recover(id, 24*time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if has := strings.Contains(f.raw(), p.objects("q")[0]); has != tt.taken {
				t.Errorf("the object is in the state: %t, want %t: %s", has, tt.taken, f.raw())
			}
			if tt.taken {
				// Without the check the retry would change or replace it.
				if want := map[string]registry.Status{"": registry.Committed, "named": registry.Partial}[tt.how]; f.status(id) != want {
					t.Errorf("%s, want %s: %+v", f.status(id), want, rep.Findings)
				}
				return
			}
			doubt := finding(rep, "IN_DOUBT")
			if f.status(id) != registry.Quarantined || !slices.Equal(doubt.Addresses, []string{"stub_object.q"}) || f.raw() != before {
				t.Errorf("%s %+v; %s", f.status(id), rep.Findings, f.raw())
			}
			if !strings.Contains(doubt.Message, "name") || strings.Contains(doubt.Message, "somebody") {
				t.Errorf("the finding must name the attribute and no value: %s", doubt.Message)
			}
		})
	}
}

// What cannot be compared is not taken either, and no reason has a value.
func TestCheckedNeedsAPlannedValue(t *testing.T) {
	const found = `{"version": 4, "terraform_version": "1.13.0", "serial": 1, "lineage": "l", "outputs": {}, "resources": [
		{"mode": "managed", "type": "aws_s3_object", "name": "o", "provider": "provider[\"registry.opentofu.org/hashicorp/aws\"]",
		 "instances": [{"schema_version": 0, "attributes": {"id": "x", "engine": "aurora", "size": 3}}]}]}`
	create := func(after, unknown, sensitive string) func() (*tfjson.Plan, error) {
		return planOf(t, `{"actions": ["create"], "before": null, "after": `+after+`, "after_unknown": `+unknown+`, "after_sensitive": `+sensitive+`}`)
	}
	for name, tt := range map[string]struct {
		attribute string
		plan      func() (*tfjson.Plan, error)
		want      string
	}{
		"the planned value":     {"engine", create(`{"engine": "aurora"}`, `{}`, `{}`), ""},
		"another value":         {"engine", create(`{"engine": "docdb"}`, `{}`, `{}`), "its engine is not the planned one"},
		"unknown":               {"engine", create(`{}`, `{"engine": true}`, `{}`), "the planned engine is not known before the apply"},
		"sensitive":             {"engine", create(`{"engine": "aurora"}`, `{}`, `{"engine": true}`), "the planned engine is sensitive"},
		"null":                  {"engine", create(`{"engine": null}`, `{}`, `{}`), "the planned engine has no value"},
		"not in the object":     {"kind", create(`{"kind": "aurora"}`, `{}`, `{}`), "its kind is not the planned one"},
		"no text in the object": {"size", create(`{"size": 3}`, `{}`, `{}`), "its size is not the planned one"},
		"not a create": {"engine", planOf(t, `{"actions": ["no-op"], "before": {"engine": "aurora"}, "after": {"engine": "aurora"}, "after_unknown": {}}`),
			"its engine could not be compared: a plan of the change does not create the resource"},
		"no plan": {"engine", func() (*tfjson.Plan, error) { return nil, errors.New("aurora") }, "its engine could not be compared: the change could not be planned"},
	} {
		l := &lookup{plan: tt.plan, ours: func() []byte { return []byte(found) }}
		got := ""
		if err := l.checked("aws_s3_object.o", verify.Rule{ImportCheck: []string{tt.attribute}}); err != nil {
			got = err.Error()
		}
		if got != tt.want {
			t.Errorf("%s: %q, want %q", name, got, tt.want)
		}
	}
}
