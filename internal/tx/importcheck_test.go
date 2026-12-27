//go:build unix

package tx

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/state"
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
		if !strings.Contains(message, adviceInState("replace")) || strings.Contains(message, harmful) {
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
		if !strings.Contains(message, adviceInState("create")) || strings.Contains(message, harmful) || f.raw() != before {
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
		if strings.Contains(got, "only what you know that this change made") != tt.general || strings.Contains(got, harmful) || strings.Contains(strings.ToLower(got), "reason") != tt.own || !strings.Contains(got, "release the transaction") {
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

// gated makes the creation of what depends on it wait behind a resource that
// fails.
func gated(p plugin) (before, after string) {
	p.will("boom", "fails")
	return stubObject("g", inUS), renamed(stubObject("g", inUS), "g", "boom")
}

// takenBySomebody makes another object with the ID of one that is gone. The
// provider reads it back as an object of somebody.
func (p plugin) takenBySomebody(id string) (file string) {
	p.t.Helper()
	file = filepath.Join(p.dir, "objects", id)
	if err := os.WriteFile(file, []byte("us"), 0o600); err != nil {
		p.t.Fatal(err)
	}
	p.will("us", "named")
	return file
}

// The change deleted an object, as the journal says, and nothing was created
// after it. What has its ID now is not in the state after a recover, for a
// type with a rule and for one without, and the report says that something is
// there.
func TestRecoverLeavesOutWhatTheChangeDeleted(t *testing.T) {
	const trigger = "  depends_on = [stub_object.g]\n  lifecycle {\n    replace_triggered_by = [terraform_data.v]\n  }\n"
	for _, rules := range []string{"version: 1\n", importsChecked + "[name]\n"} {
		for name, tt := range map[string]struct {
			p     string
			ends  registry.Status
			moves string
		}{
			"replaced":           {stubObject("p", inUS+trigger), registry.Partial, ""},
			"deleted":            {"", registry.Partial, ""}, // the gate is left
			"moved and replaced": {strings.Replace(stubObject("p", inUS+trigger), `"p" {`, `"m" {`, 1), registry.Partial, "moved {\n  from = stub_object.p\n  to   = stub_object.m\n}\n"},
		} {
			t.Run(name+", rules "+strconv.Itoa(len(rules)), func(t *testing.T) {
				f, p := newSettingsFixture(t, stubUS, map[string]string{policyFile: rules, "g.tf": stubObject("g", inUS), "p.tf": stubObject("p", inUS+trigger), "v.tf": strings.Replace(newVersion, "2", "1", 1)})
				_, gate := gated(p)
				f.branch("other", map[string]string{"g.tf": gate, "v.tf": newVersion, "p.tf": tt.p + tt.moves})
				was := p.objects("p")
				id := f.dies(f.options("other"))
				if len(p.objects("p")) != 0 {
					t.Fatal("p was not deleted")
				}
				p.takenBySomebody(was[0])
				rep, log := f.recoverLogged(id)
				if f.status(id) != tt.ends || strings.Contains(f.raw(), was[0]) {
					t.Fatalf("%s %+v\n%s\n%s", f.status(id), rep.Findings, f.raw(), log)
				}
				address := "stub_object.p"
				if tt.moves != "" {
					address = "stub_object.m"
				}
				note := finding(rep, "DRIFT_IN_RANGE")
				if !slices.Equal(note.Addresses, []string{address}) || note.Blocking || strings.Contains(note.Message, "stub") || strings.Contains(note.Message, was[0]) {
					t.Errorf("%+v", rep.Findings)
				}
			})
		}
	}
}

// Nothing has the name, and the report has no note.
func TestRecoverOfADeletionWithoutAnother(t *testing.T) {
	f, p := newSettingsFixture(t, stubUS, map[string]string{"g.tf": stubObject("g", inUS), "p.tf": stubObject("p", inUS+"  depends_on = [stub_object.g]\n")})
	_, gate := gated(p)
	f.branch("other", map[string]string{"g.tf": gate, "p.tf": ""})
	id := f.dies(f.options("other"))
	rep, _ := f.recoverLogged(id)
	if finding(rep, "DRIFT_IN_RANGE").Code != "" || strings.Contains(f.raw(), `"p"`) {
		t.Errorf("%+v\n%s", rep.Findings, f.raw())
	}
}

// A replacement under another name was made, and somebody took the old one: the
// new object gets the address, and the old name is no reason for a doubt.
func TestRecoverImportsTheNewWhereTheOldNameIsTaken(t *testing.T) {
	f, p := newSettingsFixture(t, stubUS, map[string]string{policyFile: importsByName})
	f.branch("other", map[string]string{"p.tf": renamed(stubObject("p", inUS+"  lifecycle {\n    replace_triggered_by = [terraform_data.v]\n  }\n"), "p", "p2"), "v.tf": newVersion})
	f.commit(map[string]string{"v.tf": strings.Replace(newVersion, "2", "1", 1)})
	f.run(f.root, f.bin, "apply", "-auto-approve")
	f.branch("again", map[string]string{"p.tf": renamed(stubObject("p", inUS+"  lifecycle {\n    replace_triggered_by = [terraform_data.v]\n  }\n"), "p", "p2"), "v.tf": newVersion})
	was := p.objects("p")
	id := f.dies(f.options("again"))
	if len(p.objects("p2")) != 1 || slices.Contains(p.objects("p"), was[0]) {
		t.Fatalf("not replaced: %v, %v", p.objects("p"), p.objects("p2"))
	}
	if err := os.WriteFile(filepath.Join(p.dir, "objects", was[0]), []byte("us"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, _ := f.recoverLogged(id)
	if finding(rep, "IN_DOUBT").Code != "" || !strings.Contains(f.raw(), p.objects("p2")[0]) || strings.Contains(f.raw(), was[0]) {
		t.Errorf("%s %+v\n%s", f.status(id), rep.Findings, f.raw())
	}
}

// leftOver puts a deposed object into the shared state, beside the current one
// of a stub_object.
func (f *applyFixture) leftOver(name, old string) {
	f.t.Helper()
	var st map[string]any
	file := filepath.Join(f.root, "terraform.tfstate")
	if err := json.Unmarshal([]byte(f.raw()), &st); err != nil {
		f.t.Fatal(err)
	}
	for _, r := range st["resources"].([]any) {
		if r := r.(map[string]any); r["name"] == name {
			r["instances"] = append(r["instances"].([]any), map[string]any{"schema_version": 0, "deposed": "abcd1234", "attributes": map[string]any{"id": old, "name": "old"}})
		}
	}
	data, err := json.Marshal(st)
	if err == nil {
		err = os.WriteFile(file, data, 0o600)
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

// An earlier replacement left an old object behind, deposed. The change updates
// the current one, and the engine deletes the deposed one beside it, under the
// same address. The current one lives, and stays.
func TestRecoverKeepsTheCurrentObjectWhereADeposedOneWent(t *testing.T) {
	f, p := newSettingsFixture(t, stubUS, nil)
	const old = "p-1"
	if err := os.WriteFile(filepath.Join(p.dir, "objects", old), []byte("us"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.leftOver("p", old)
	f.branch("other", map[string]string{"p.tf": renamed(stubObject("p", inUS), "p", "p2")})
	current := ""
	for _, o := range p.objects("p") {
		if o != old {
			current = o
		}
	}
	id := f.dies(f.options("other"))
	if !slices.Equal(p.objects("p"), []string{current}) {
		t.Fatalf("the deposed object was to go alone: %v", p.objects("p"))
	}
	rep, _ := f.recoverLogged(id)
	if !strings.Contains(f.raw(), current) || finding(rep, "DRIFT_IN_RANGE").Code != "" {
		t.Errorf("%+v\n%s", rep.Findings, f.raw())
	}
}

func TestDeletedByLast(t *testing.T) {
	st := func(objects ...string) []byte { // the current one first; "" for none
		var all []string
		for i, id := range objects {
			switch {
			case id == "":
			case i == 0:
				all = append(all, `{"attributes": {"id": "`+id+`"}}`)
			default:
				all = append(all, `{"deposed": "d`+strconv.Itoa(i)+`", "attributes": {"id": "`+id+`"}}`)
			}
		}
		return []byte(`{"version": 4, "serial": 1, "lineage": "l", "outputs": {}, "resources": [{"mode": "managed", "type": "t", "name": "a", "provider": "provider[\"x/y/z\"]", "instances": [` + strings.Join(all, ",") + `]}]}`)
	}
	start := func(id string) coord.Event {
		return coord.Event{Type: "apply_start", Action: "delete", Address: "t.a", IDKey: "id", IDValue: id}
	}
	end := coord.Event{Type: "apply_complete", Action: "delete", Address: "t.a"}
	for name, tt := range map[string]struct {
		state  []byte
		events []coord.Event
		want   bool
	}{
		"deleted":                       {st("x"), []coord.Event{start("x"), end}, true},
		"no end":                        {st("x"), []coord.Event{start("x")}, false},
		"the end alone":                 {st("x"), []coord.Event{end}, true},
		"the end alone, one is deposed": {st("x", "y"), []coord.Event{end}, false},
		"the deposed one":               {st("x", "y"), []coord.Event{start("y"), end}, false},
		"the deposed one, of one name":  {st("x", "x"), []coord.Event{start("x"), end}, false},
		"both":                          {st("x", "y"), []coord.Event{start("y"), start("x"), end, end}, true},
		"both, of one name":             {st("x", "x"), []coord.Event{start("x"), start("x"), end, end}, true},
		"both, and one end":             {st("x", "y"), []coord.Event{start("y"), start("x"), end}, false},
		"a start that tells no ID":      {st("x", "y"), []coord.Event{start(""), end}, false},
		"the state has no current one":  {st("", "y"), []coord.Event{start("y"), end}, false},
		"of an attempt before the last": {st("x"), []coord.Event{start("x"), end, {Type: eventJournalBegun}}, false},
		"of another address":            {st("x"), []coord.Event{{Type: "apply_complete", Action: "delete", Address: "t.b"}}, false},
	} {
		if got, err := deletedByLast(tt.events, tt.state, "t.a", "t.a"); err != nil || got != tt.want {
			t.Errorf("%s: %t, %v", name, got, err)
		}
	}
}

// A creation that failed can have failed because somebody has the name. What
// the report says does not lead to that object, nor to the old one.
func TestRecoverOfARefusedCreation(t *testing.T) {
	f, p := newReplacing(t, "name")
	f.branch("more", map[string]string{"v.tf": newVersion, "q.tf": stubObject("q", inUS)})
	p.will("q", "fails")
	id := f.dies(f.options("more"))
	rep, _ := f.recoverLogged(id)
	message := finding(rep, "IN_DOUBT").Message
	if !slices.Equal(finding(rep, "IN_DOUBT").Addresses, []string{"stub_object.q"}) || !strings.Contains(message, adviceFailed) || strings.Contains(message, "or delete only") {
		t.Errorf("%+v", rep.Findings)
	}
}

// Somebody puts an object of another kind into the state, for one that the
// change was to create, and recovers again: a certain difference is a doubt.
func TestRecoverComparesWhatWasPutIntoTheState(t *testing.T) {
	f, p := newSettingsFixture(t, stubUS, map[string]string{policyFile: importsChecked + "[name]\n"})
	f.branch("other", map[string]string{"q.tf": stubObject("q", inUS)})
	p.will("q", "fails")
	id := f.dies(f.options("other"))
	p.takenBySomebody("q-1")
	f.recoverLogged(id)
	f.run(f.repo, "git", "checkout", "-q", "other")
	f.run(f.root, f.bin, "import", "stub_object.q", "q")
	f.run(f.repo, "git", "checkout", "-q", "main")
	if message := f.inDoubt(id, "stub_object.q"); !strings.Contains(message, adviceInState("create")) || strings.Contains(message, "was to be replaced") {
		t.Errorf("%s", message)
	}
	// The right one is taken.
	p.wont("us", "named")
	f.run(f.repo, "git", "checkout", "-q", "other")
	f.run(f.root, f.bin, "state", "rm", "stub_object.q")
	f.run(f.root, f.bin, "import", "stub_object.q", "q")
	f.run(f.repo, "git", "checkout", "-q", "main")
	rep, _ := f.recoverLogged(id)
	if finding(rep, "IN_DOUBT").Code != "" {
		t.Errorf("%+v", rep.Findings)
	}
}

// No advice that a report can give tells to import or delete without asking
// whose the object is, or ends without a way on.
func TestAdviceAsksWhoseItIs(t *testing.T) {
	for _, advice := range []string{adviceOther, adviceCompare, adviceElsewhere, adviceFailed, adviceInState("create"), adviceInState("replace"), settleAdvice, whatToDo(2, 0), whatToDo(2, 1)} {
		if strings.Contains(advice, harmful) || strings.Contains(advice, "delete it only if it is yours") {
			t.Errorf("%s", advice)
		}
	}
	for _, advice := range []string{adviceOther, adviceElsewhere, adviceFailed, adviceInState("create"), adviceInState("replace")} {
		if !strings.Contains(advice, "another name") || !strings.Contains(advice, "release the transaction") {
			t.Errorf("no way on: %s", advice)
		}
	}
	if strings.Contains(adviceInState("create"), "old object") {
		t.Error("a creation has no old object")
	}
}

// What a person put at the address of a deleted object since stays: the entry
// is not the one of the object that went.
func TestRecoverKeepsWhatWasPutAfterADeletion(t *testing.T) {
	const trigger = "  depends_on = [stub_object.g]\n  lifecycle {\n    replace_triggered_by = [terraform_data.v]\n  }\n"
	f, p := newSettingsFixture(t, stubUS, map[string]string{"g.tf": stubObject("g", inUS), "p.tf": stubObject("p", inUS+trigger), "v.tf": strings.Replace(newVersion, "2", "1", 1)})
	_, gate := gated(p)
	f.branch("other", map[string]string{"g.tf": gate, "v.tf": newVersion})
	was := p.objects("p")
	id := f.dies(f.options("other"))
	if err := os.WriteFile(filepath.Join(p.dir, "objects", "p-new"), []byte("us"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.run(f.root, f.bin, "state", "rm", "stub_object.p")
	f.run(f.root, f.bin, "import", "stub_object.p", "p")
	rep, _ := f.recoverLogged(id)
	if !strings.Contains(f.raw(), "p-new") || strings.Contains(f.raw(), was[0]) {
		t.Errorf("%+v\n%s", rep.Findings, f.raw())
	}
}

func TestAsItWasFound(t *testing.T) {
	key := []byte("key")
	st := func(engine, tags string) []byte {
		return []byte(`{"version": 4, "serial": 1, "lineage": "l", "outputs": {}, "resources": [{"mode": "managed", "type": "t", "name": "a", "provider": "provider[\"x/y/z\"]",
			"instances": [{"schema_version": 0, "attributes": {"id": "x", "engine": "` + engine + `", "tags": ` + tags + `}}]}]}`)
	}
	digest := func(data []byte) origin {
		d, err := state.Digests(data, key, []string{"t.a"})
		if err != nil {
			t.Fatal(err)
		}
		return origin{said: true, digest: d["t.a"]}
	}
	found := st("docdb", "null")
	for name, tt := range map[string]struct {
		was            origin
		snapshot, ours []byte
		want           bool
	}{
		"the same":                             {digest(found), found, found, true},
		"null reads back as empty":             {digest(found), found, st("docdb", "{}"), true},
		"another value":                        {digest(found), found, st("aurora", "{}"), false},
		"not empty":                            {digest(found), found, st("docdb", `{"a": "b"}`), false},
		"the state has another than was found": {digest(found), st("aurora", "null"), st("aurora", "{}"), false},
		"the log does not say what was found":  {origin{}, found, found, false},
		"the attempt found nothing":            {origin{said: true}, found, found, false},
	} {
		if got := asItWasFound(tt.was, tt.snapshot, tt.ours, key, "t.a"); got != tt.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

// The old object was deleted, the end of the creation is lost, and what has
// the old ID now is somebody else's. The type has no rule, so a person looks
// for the new object. The entry of the old one goes meanwhile: with it, a later
// apply would take the object of somebody else for it.
func TestRecoverDropsTheDeletedObjectOfADoubt(t *testing.T) {
	const trigger = "  lifecycle {\n    replace_triggered_by = [terraform_data.v]\n  }\n"
	f, p := newSettingsFixture(t, stubUS, map[string]string{"p.tf": stubObject("p", inUS+trigger), "v.tf": strings.Replace(newVersion, "2", "1", 1)})
	f.branch("other", map[string]string{"v.tf": newVersion})
	was := p.objects("p")
	f.c = &lossy{Coordinator: f.c, lost: []string{"stub_object.p"}}
	id := f.dies(f.options("other"))
	p.takenBySomebody(was[0])
	message := f.inDoubt(id, "stub_object.p")
	if strings.Contains(f.raw(), was[0]) || strings.Contains(message, stillOld) {
		t.Errorf("%s\n%s", message, f.raw())
	}
}

// The ID is the name, and the journal has the deletion of the old object and
// the ID of the new one. Somebody has deleted that and made one of another kind:
// neither it nor the entry of the old object stays in the state, for a retry
// would destroy what has the name.
func TestRecoverDropsTheDeletedObjectOfAJournalledCreation(t *testing.T) {
	const trigger = "  lifecycle {\n    replace_triggered_by = [terraform_data.v]\n  }\n"
	for name, taken := range map[string]bool{"taken": true, "the right one": false} {
		t.Run(name, func(t *testing.T) {
			f, p := newSettingsFixture(t, stubUS, map[string]string{policyFile: importsChecked + "[name]\n"})
			p.will("ids", "names")
			f.commit(map[string]string{"n.tf": stubObject("n", inUS+trigger), "v.tf": strings.Replace(newVersion, "2", "1", 1)})
			f.run(f.root, f.bin, "apply", "-auto-approve")
			f.branch("other", map[string]string{"v.tf": newVersion})
			id := f.dies(f.options("other"))
			if !slices.Equal(p.objects("n"), []string{"n-1"}) {
				t.Fatal(p.objects("n"))
			}
			if !taken {
				if rep, _ := f.recoverLogged(id); finding(rep, "IN_DOUBT").Code != "" || !strings.Contains(f.raw(), "n-1") {
					t.Errorf("%+v\n%s", rep.Findings, f.raw())
				}
				return
			}
			p.takenBySomebody("n-1")
			rep, _ := f.recoverLogged(id)
			doubt := finding(rep, "IN_DOUBT")
			if !slices.Contains(doubt.Addresses, "stub_object.n") || !strings.Contains(doubt.Message, adviceOther) || strings.Contains(f.raw(), "n-1") {
				t.Errorf("%+v\n%s", rep.Findings, f.raw())
			}
		})
	}
}

// What reads back just like the old object is not the old one if the journal
// has the end of its deletion: it is compared like any other.
func TestRecoverDropsTheDeletedObjectThatLooksTheSame(t *testing.T) {
	const trigger = "  lifecycle {\n    replace_triggered_by = [terraform_data.v]\n  }\n"
	f, p := newSettingsFixture(t, stubUS, map[string]string{policyFile: importsChecked + "[id]\n"}) // which no plan knows
	p.will("ids", "names")
	f.commit(map[string]string{"n.tf": stubObject("n", inUS+trigger), "v.tf": strings.Replace(newVersion, "2", "1", 1)})
	f.run(f.root, f.bin, "apply", "-auto-approve")
	f.branch("other", map[string]string{"v.tf": newVersion})
	f.c = &lossy{Coordinator: f.c, lost: []string{"stub_object.n"}}
	id := f.dies(f.options("other"))
	rep, _ := f.recoverLogged(id)
	if doubt := finding(rep, "IN_DOUBT"); !slices.Contains(doubt.Addresses, "stub_object.n") || !strings.Contains(doubt.Message, adviceCompare) {
		t.Errorf("%+v", rep.Findings)
	}
}

// The current object was deleted, the deposed one beside it was not, and
// somebody has the ID of the current one since. Its entry goes, whether or not a
// creation is in doubt, and the deposed one stays: nothing else knows of it.
// Another recover does not take that for the object of the creation.
func TestRecoverKeepsTheDeposedObjectWhereTheCurrentOneWent(t *testing.T) {
	const trigger = "  depends_on = [stub_object.g]\n  lifecycle {\n    replace_triggered_by = [terraform_data.v]\n  }\n"
	for _, doubt := range []bool{false, true} {
		t.Run(map[bool]string{false: "nothing created", true: "a creation in doubt"}[doubt], func(t *testing.T) {
			f, p := newSettingsFixture(t, stubUS, map[string]string{"g.tf": stubObject("g", inUS), "p.tf": stubObject("p", inUS+trigger), "v.tf": strings.Replace(newVersion, "2", "1", 1)})
			was := p.objects("p")[0]
			const old = "older-1"
			if err := os.WriteFile(filepath.Join(p.dir, "objects", old), []byte("us"), 0o600); err != nil {
				t.Fatal(err)
			}
			f.leftOver("p", old)
			files := map[string]string{"v.tf": newVersion}
			if doubt {
				files["p.tf"] = renamed(stubObject("p", inUS+trigger), "p", "p2")
				p.will("p2", "killed")
			} else {
				_, files["g.tf"] = gated(p)
			}
			f.branch("other", files)
			id := f.dies(f.options("other"))
			if slices.Contains(p.objects("p"), was) || !slices.Equal(p.objects("older"), []string{old}) {
				t.Fatalf("the current object was to go alone: %v, %v", p.objects("p"), p.objects("older"))
			}
			p.takenBySomebody(was)
			// The first recover dies between its commit and its record, so the
			// log does not say what it left there.
			done := make(chan struct{})
			crashPoint = func(point string) {
				if point == "recover:committed" {
					runtime.Goexit()
				}
			}
			go func() {
				defer close(done)
				f.recover(id, 24*time.Hour)
			}()
			<-done
			crashPoint = nil
			for i := range 2 {
				rep, err := f.recover(id, time.Duration(i+2)*24*time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				current, exists, deposed, err := state.IDs([]byte(f.raw()), "stub_object.p", "id")
				if err != nil || exists || !slices.Equal(deposed, []string{old}) {
					t.Fatalf("the state has %q, and deposed %q, %v", current, deposed, err)
				}
				if strings.Contains(finding(rep, "IN_DOUBT").Message, stillOld) {
					t.Errorf("the state has no old object that was to be replaced: %+v", rep.Findings)
				}
				if got := slices.Contains(finding(rep, "IN_DOUBT").Addresses, "stub_object.p"); got != doubt {
					t.Errorf("in doubt: %t, want %t: %+v", got, doubt, rep.Findings)
				}
				if f.status(id) != registry.Quarantined {
					break // a transaction that has ended is not recovered again
				}
			}
		})
	}
}
