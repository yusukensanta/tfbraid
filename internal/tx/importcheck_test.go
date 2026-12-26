//go:build unix

package tx

import (
	"errors"
	"os"
	"path/filepath"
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
		"not in the object":     {"kind", create(`{"kind": "aurora"}`, `{}`, `{}`), "its kind could not be compared: the object does not have it as a text"},
		"no text in the object": {"size", create(`{"size": 3}`, `{}`, `{}`), "its size could not be compared: the object does not have it as a text"},
		"not a create": {"engine", planOf(t, `{"actions": ["no-op"], "before": {"engine": "aurora"}, "after": {"engine": "aurora"}, "after_unknown": {}}`),
			"its engine could not be compared: a plan of the change does not create the resource"},
		"no plan": {"engine", func() (*tfjson.Plan, error) { return nil, errors.New("aurora") }, "its engine could not be compared: the change could not be planned"},
	} {
		l := &lookup{plan: tt.plan, ours: func() []byte { return []byte(found) }}
		got, differs := l.checked("aws_s3_object.o", verify.Rule{ImportCheck: []string{tt.attribute}})
		if got != tt.want || differs != (name == "another value") {
			t.Errorf("%s: %q, %t, want %q", name, got, differs, tt.want)
		}
	}
}

const (
	importsChecked = "version: 1\nrules:\n  - type: stub_object\n    natural_key: [name]\n    import_id: \"{name}\"\n    import_check: "
	harmful        = "import or delete what you find"
	newVersion     = "resource \"terraform_data\" \"v\" { input = \"2\" }\n"
)

// newReplacing has a resource p that a change of v.tf replaces, under a rule
// that checks an attribute.
func newReplacing(t *testing.T, check string) (*applyFixture, plugin) {
	const trigger = "  lifecycle {\n    replace_triggered_by = [terraform_data.v]\n  }\n"
	f, p := newSettingsFixture(t, stubUS, map[string]string{policyFile: importsChecked + "[" + check + "]\n",
		"p.tf": stubObject("p", inUS+trigger), "v.tf": strings.Replace(newVersion, "2", "1", 1)})
	f.branch("other", map[string]string{"v.tf": newVersion})
	return f, p
}

// inDoubt recovers and wants one address in doubt. It returns the message,
// which holds no name of the change and no value.
func (f *applyFixture) inDoubt(id, address string) string {
	f.t.Helper()
	rep, err := f.recover(id, 24*time.Hour)
	if err != nil {
		f.t.Fatal(err)
	}
	d := finding(rep, "IN_DOUBT")
	if !slices.Equal(d.Addresses, []string{address}) || f.status(id) != registry.Quarantined {
		f.t.Fatalf("%s %+v", f.status(id), rep.Findings)
	}
	for _, name := range []string{"stub", "somebody", "p-", "q-"} {
		if strings.Contains(strings.ReplaceAll(d.Message, "somebody else", ""), name) {
			f.t.Errorf("the message has %q: %s", name, d.Message)
		}
	}
	return d.Message
}

// An object that recover finds and does not take leaves the private state
// again. The old object of a replacement is gone, so its entry goes, and a
// person can put the right one there.
func TestRecoverRefusesAndTheOldEntryGoes(t *testing.T) {
	t.Run("it could not be compared", func(t *testing.T) {
		f, p := newReplacing(t, "id") // which no plan knows
		old := p.objects("p")[0]
		f.c = &lossy{Coordinator: f.c, lost: []string{"stub_object.p"}}
		id := f.dies(f.options("other"))
		message := f.inDoubt(id, "stub_object.p")
		if !strings.Contains(message, "the planned id is not known") || !strings.Contains(message, adviceCompare) || strings.Contains(message, harmful) {
			t.Errorf("%s", message)
		}
		if now := f.raw(); strings.Contains(now, old) || strings.Contains(now, p.objects("p")[0]) {
			t.Fatalf("the state has the deleted object or the one that is in doubt: %s", now)
		}
		f.run(f.repo, "git", "checkout", "-q", "other")
		f.run(f.root, f.bin, "import", "stub_object.p", "p")
		f.run(f.repo, "git", "checkout", "-q", "main")
		rep, err := f.recover(id, 48*time.Hour)
		if err != nil || finding(rep, "IN_DOUBT").Code != "" || !strings.Contains(f.raw(), p.objects("p")[0]) {
			t.Errorf("after the import by hand: %v, %+v", err, rep.Findings)
		}
	})
	t.Run("it is at another address", func(t *testing.T) {
		f, p := newReplacing(t, "name")
		old := p.objects("p")[0]
		f.commit(map[string]string{"z.tf": renamed(stubObject("z", inUS), "z", "p")})
		f.run(f.root, f.bin, "apply", "-auto-approve")
		f.c = &lossy{Coordinator: f.c, lost: []string{"stub_object.p"}}
		f.branch("again", map[string]string{"v.tf": newVersion})
		others := p.objects("p")
		id := f.dies(f.options("again"))
		for _, o := range p.objects("p") { // the creation never happened
			if !slices.Contains(others, o) {
				os.Remove(filepath.Join(p.dir, "objects", o))
			}
		}
		message := f.inDoubt(id, "stub_object.p")
		if !strings.Contains(message, "at another address") || !strings.Contains(message, adviceElsewhere) || strings.Contains(message, harmful) {
			t.Errorf("%s", message)
		}
		if strings.Contains(f.raw(), old) || !strings.Contains(f.raw(), "\"z\"") {
			t.Errorf("the entry of the deleted object stays, or the other one went: %s", f.raw())
		}
	})
}

// Reading again finds an object at the address of a replacement. It is the old
// one, as it was, and nothing is in doubt; or it is another one, and then it
// has to be compared.
func TestRecoverComparesWhatHasTheNameNow(t *testing.T) {
	t.Run("the old object", func(t *testing.T) {
		f, _ := newReplacing(t, "id")
		before := f.raw()
		id := f.diesBefore(f.options("other"))
		rep, err := f.recover(id, 24*time.Hour)
		if err != nil || finding(rep, "IN_DOUBT").Code != "" || f.status(id) != registry.Partial {
			t.Errorf("%v: %s %+v", err, f.status(id), rep.Findings)
		}
		if !strings.Contains(before, "stub_object") || !strings.Contains(f.raw(), "stub_object") {
			t.Errorf("the state: %s", f.raw())
		}
	})
	t.Run("another object", func(t *testing.T) {
		f, p := newReplacing(t, "id")
		before := f.raw()
		id := f.diesBefore(f.options("other"))
		p.will("us", "other")
		message := f.inDoubt(id, "stub_object.p")
		if !strings.Contains(message, adviceInState) || strings.Contains(message, harmful) {
			t.Errorf("%s", message)
		}
		if f.raw() != before {
			t.Errorf("the state was written: %s", f.raw())
		}
	})
}

// The same without an engine, for an object whose ID is its name.
func TestHeldNeedsThePlannedValue(t *testing.T) {
	const found = `{"version": 4, "terraform_version": "1.13.0", "serial": 1, "lineage": "l", "outputs": {}, "resources": [
		{"mode": "managed", "type": "aws_s3_object", "name": "o", "provider": "provider[\"registry.opentofu.org/hashicorp/aws\"]",
		 "instances": [{"schema_version": 0, "attributes": {"id": "x", "name": "x", "engine": "docdb"}}]}]}`
	policy := must(verify.Parse([]byte("version: 1\nrules:\n  - type: aws_s3_object\n    natural_key: [name]\n    import_id: \"{name}\"\n    import_check: [engine]\n")))
	// Beside the object, a plan gives an engine that the configuration leaves
	// out the value of that object.
	beside := planOf(t, `{"actions": ["no-op"], "before": {"name": "x", "engine": "docdb"}, "after": {"name": "x", "engine": "docdb"}, "after_unknown": {}}`)
	without := func(after, unknown string) func(string) (*tfjson.Plan, error) {
		plan := planOf(t, `{"actions": ["create"], "before": null, "after": `+after+`, "after_unknown": `+unknown+`}`)
		return func(string) (*tfjson.Plan, error) { return plan() }
	}
	for name, tt := range map[string]struct {
		without   func(string) (*tfjson.Plan, error)
		untouched bool
		want      sighting
	}{
		"the planned engine":        {without(`{"name": "x", "engine": "docdb"}`, `{}`), false, held},
		"another engine":            {without(`{"name": "x", "engine": "aurora"}`, `{}`), false, unsure},
		"left to the provider":      {without(`{"name": "x"}`, `{"engine": true}`), false, unsure},
		"no plan":                   {func(string) (*tfjson.Plan, error) { return nil, errors.New("docdb") }, false, unsure},
		"another engine, as it was": {without(`{"name": "x", "engine": "aurora"}`, `{}`), true, held},
	} {
		l := &lookup{policy: policy, logf: t.Logf, plan: beside, without: tt.without, ours: func() []byte { return []byte(found) }, untouched: func(string) bool { return tt.untouched }}
		seen, why := l.forDoubt("aws_s3_object.o", journalled{started: true, doubt: true}, true)
		if seen != tt.want || (why == "") != (tt.want == held) || strings.Contains(why, "docdb") || strings.Contains(why, "aurora") {
			t.Errorf("%s: %d %q, want %d", name, seen, why, tt.want)
		}
	}
}

// The journal has the ID of what was created, and an object of another kind
// has the name by now: somebody deleted the one and made the other.
func TestRecoverComparesWhatTheJournalNames(t *testing.T) {
	start := func(t *testing.T) (f *applyFixture, p plugin, id string) {
		f, p = newSettingsFixture(t, stubUS, map[string]string{policyFile: importsChecked + "[name]\n"})
		f.branch("other", map[string]string{"q.tf": stubObject("q", inUS)})
		return f, p, f.dies(f.options("other"))
	}
	t.Run("to import", func(t *testing.T) {
		f, p, id := start(t)
		p.will("us", "named")
		before := f.raw()
		message := f.inDoubt(id, "stub_object.q")
		if !strings.Contains(message, adviceOther) || strings.Contains(message, harmful) || f.raw() != before {
			t.Errorf("%s\n%s", message, f.raw())
		}
	})
	t.Run("in the state", func(t *testing.T) {
		f, p, id := start(t)
		f.run(f.repo, "git", "checkout", "-q", "other")
		f.run(f.root, f.bin, "import", "stub_object.q", "q")
		f.run(f.repo, "git", "checkout", "-q", "main")
		p.will("us", "named")
		before := f.raw()
		message := f.inDoubt(id, "stub_object.q")
		if !strings.Contains(message, adviceInState) || strings.Contains(message, harmful) || f.raw() != before {
			t.Errorf("%s\n%s", message, f.raw())
		}
	})
	t.Run("nothing to compare", func(t *testing.T) { // the ID counts
		f, p := newSettingsFixture(t, stubUS, map[string]string{policyFile: importsChecked + "[id]\n"})
		f.branch("other", map[string]string{"q.tf": stubObject("q", inUS)})
		id := f.dies(f.options("other"))
		rep, err := f.recover(id, 24*time.Hour)
		if err != nil || f.status(id) != registry.Committed || !strings.Contains(f.raw(), p.objects("q")[0]) {
			t.Errorf("%v: %s %+v", err, f.status(id), rep.Findings)
		}
	})
}

func TestWhatToDo(t *testing.T) {
	for _, tt := range []struct {
		doubt, advised int
		general, own   bool
	}{{2, 0, true, false}, {2, 1, true, true}, {2, 2, false, true}} {
		got := whatToDo(tt.doubt, tt.advised)
		if strings.Contains(got, harmful) != tt.general || strings.Contains(strings.ToLower(got), "reason") != tt.own || !strings.Contains(got, "release the transaction") {
			t.Errorf("%d of %d: %s", tt.advised, tt.doubt, got)
		}
	}
}

// After a write of the private state that failed, nothing may be committed.
func TestLookupRemembersAFailedWrite(t *testing.T) {
	fails := true
	l := &lookup{set: func([]byte) error {
		if fails {
			return errors.New("no space")
		}
		return nil
	}}
	l.undo([]byte("{}"))
	fails = false
	l.undo([]byte("{}"))
	if l.broken == nil {
		t.Error("the failure is forgotten")
	}
}
