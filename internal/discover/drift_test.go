package discover

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// entry reads an entry of resource_drift as the engine prints it, with
// numbers as the plans of tfbraid have them.
func entry(t *testing.T, doc string) *tfjson.ResourceChange {
	t.Helper()
	var rc tfjson.ResourceChange
	dec := json.NewDecoder(strings.NewReader(doc))
	dec.UseNumber()
	if err := dec.Decode(&rc); err != nil {
		t.Fatalf("%s: %v", doc, err)
	}
	return &rc
}

// drifted is an update of a managed resource in resource_drift.
func drifted(t *testing.T, before, after string, more ...string) *tfjson.ResourceChange {
	t.Helper()
	return entry(t, `{"address": "t.a", "mode": "managed", "type": "t", "name": "a", "change": {"actions": ["update"], "after_unknown": {},
		"before": `+before+`, "after": `+after+strings.Join(more, "")+`}}`)
}

// What the AWS provider 6.75.0 gave for a queue that nobody had changed,
// against the emulator moto: tags is null in the state that its creation left
// and {} when it is read. The marks of what is sensitive differ with it.
func TestRepresentationOnlyAsAProviderGaveIt(t *testing.T) {
	doc, err := os.ReadFile("testdata/drift-aws-sqs-queue.json")
	if err != nil {
		t.Fatal(err)
	}
	rc := entry(t, string(doc))
	if before, after := rc.Change.Before.(map[string]any), rc.Change.After.(map[string]any); before["tags"] != nil || len(after) != len(before) ||
		len(after["tags"].(map[string]any)) != 0 || rc.Change.Actions[0] != tfjson.ActionUpdate {
		t.Fatalf("the entry is not what the test takes it for: %s", doc)
	}
	if !RepresentationOnly(rc) {
		t.Error("tags null in the state and {} when read: taken for a change of the queue")
	}
	// The same queue with its timeout changed outside, beside the tags.
	changed := entry(t, string(bytes.Replace(doc, []byte(`"visibility_timeout_seconds": 30`), []byte(`"visibility_timeout_seconds": 31`), 1)))
	if RepresentationOnly(changed) {
		t.Error("a queue whose timeout was changed, with tags null and {} beside it, was taken for unchanged")
	}
}

func TestRepresentationOnly(t *testing.T) {
	for name, tt := range map[string]struct {
		before, after string
		more          string // further members of the change
		want          bool
	}{
		"null and an empty map":              {`{"id": "1", "tags": null}`, `{"id": "1", "tags": {}}`, "", true},
		"an empty map and null":              {`{"id": "1", "tags": {}}`, `{"id": "1", "tags": null}`, "", true},
		"null and an empty list":             {`{"id": "1", "rules": null}`, `{"id": "1", "rules": []}`, "", true},
		"nothing differs":                    {`{"id": "1", "n": 5, "tags": {"a": "b"}}`, `{"id": "1", "n": 5, "tags": {"a": "b"}}`, "", true},
		"inside a list of blocks":            {`{"rule": [{"cidrs": null, "ports": [], "n": 1}]}`, `{"rule": [{"cidrs": [], "ports": null, "n": 1}]}`, "", true},
		"inside a map, three levels down":    {`{"a": {"b": {"c": null, "d": [1, 2]}}}`, `{"a": {"b": {"c": {}, "d": [1, 2]}}}`, "", true},
		"a block that is null and empty":     {`{"timeouts": null, "tags": null}`, `{"timeouts": {}, "tags": {}}`, "", true},
		"a real change beside it":            {`{"n": 30, "tags": null}`, `{"n": 31, "tags": {}}`, "", false},
		"a real change in a nested block":    {`{"rule": [{"cidrs": null, "n": 1}]}`, `{"rule": [{"cidrs": [], "n": 2}]}`, "", false},
		"a tag was set":                      {`{"tags": null}`, `{"tags": {"owner": "x"}}`, "", false},
		"a tag was removed":                  {`{"tags": {"owner": "x"}}`, `{"tags": {}}`, "", false},
		"null and the empty string":          {`{"policy": null}`, `{"policy": ""}`, "", false},
		"null and zero":                      {`{"n": null}`, `{"n": 0}`, "", false},
		"null and false":                     {`{"on": null}`, `{"on": false}`, "", false},
		"the empty string and an empty map":  {`{"x": ""}`, `{"x": {}}`, "", false},
		"an empty list and an empty map":     {`{"x": []}`, `{"x": {}}`, "", false},
		"null and a list of one null":        {`{"x": null}`, `{"x": [null]}`, "", false},
		"null and a list of one empty map":   {`{"x": null}`, `{"x": [{}]}`, "", false},
		"null and a map with a null":         {`{"x": null}`, `{"x": {"a": null}}`, "", false},
		"an element more":                    {`{"x": [1]}`, `{"x": [1, null]}`, "", false},
		"an attribute that one side lacks":   {`{"id": "1"}`, `{"id": "1", "tags": null}`, "", false},
		"another attribute of the same size": {`{"id": "1", "a": null}`, `{"id": "1", "b": null}`, "", false},
		"numbers as they are written":        {`{"n": 30}`, `{"n": 30.0}`, "", false},
		"a large number":                     {`{"n": 9007199254740993, "t": null}`, `{"n": 9007199254740993, "t": []}`, "", true},
		"two large numbers":                  {`{"n": 9007199254740993}`, `{"n": 9007199254740992}`, "", false},

		// The marks follow the values and are not compared themselves.
		"marks of what is sensitive differ with it": {
			`{"tags": null, "tags_all": {}}`, `{"tags": {}, "tags_all": {}}`,
			`, "before_sensitive": {"tags_all": {}}, "after_sensitive": {"tags": {}, "tags_all": {}}`, true,
		},
		"a sensitive value that is the same": {
			`{"password": "p", "tags": null}`, `{"password": "p", "tags": {}}`,
			`, "before_sensitive": {"password": true}, "after_sensitive": {"password": true, "tags": {}}`, true,
		},
		"a sensitive value that was changed": {
			`{"password": "p", "tags": null}`, `{"password": "q", "tags": {}}`,
			`, "before_sensitive": {"password": true}, "after_sensitive": {"password": true, "tags": {}}`, false,
		},
		"a sensitive value that was null and is empty": {
			`{"secrets": null}`, `{"secrets": {}}`, `, "before_sensitive": {"secrets": true}, "after_sensitive": {"secrets": true}`, true,
		},
	} {
		if got := RepresentationOnly(drifted(t, tt.before, tt.after, tt.more)); got != tt.want {
			t.Errorf("%s: %v, want %v", name, got, tt.want)
		}
	}
}

// Only a plain update of an object that has both sides can be a difference of
// representation. Everything else is what it was before the rule: a difference.
func TestRepresentationOnlyOfOtherEntries(t *testing.T) {
	same := func(t *testing.T) *tfjson.ResourceChange {
		return drifted(t, `{"id": "1", "tags": null}`, `{"id": "1", "tags": {}}`)
	}
	if !RepresentationOnly(same(t)) {
		t.Fatal("the entry that the cases below change is not one of representation only")
	}
	for name, change := range map[string]func(*tfjson.ResourceChange){
		"the object is gone": func(rc *tfjson.ResourceChange) {
			rc.Change.Actions, rc.Change.After = tfjson.Actions{tfjson.ActionDelete}, nil
		},
		"a deletion of an empty object": func(rc *tfjson.ResourceChange) {
			rc.Change.Actions, rc.Change.Before, rc.Change.After = tfjson.Actions{tfjson.ActionDelete}, map[string]any{}, nil
		},
		"an update without the object after":      func(rc *tfjson.ResourceChange) { rc.Change.After = nil },
		"an update of an empty object to nothing": func(rc *tfjson.ResourceChange) { rc.Change.Before, rc.Change.After = map[string]any{}, nil },
		"an update with objects that are nil": func(rc *tfjson.ResourceChange) {
			rc.Change.Before, rc.Change.After = map[string]any(nil), map[string]any(nil)
		},
		"an update without objects": func(rc *tfjson.ResourceChange) { rc.Change.Before, rc.Change.After = nil, nil },
		"a move alone": func(rc *tfjson.ResourceChange) {
			rc.Change.Actions, rc.PreviousAddress = tfjson.Actions{tfjson.ActionNoop}, "t.old"
		},
		"a move with it":    func(rc *tfjson.ResourceChange) { rc.PreviousAddress = "t.old" },
		"no action":         func(rc *tfjson.ResourceChange) { rc.Change.Actions = tfjson.Actions{tfjson.ActionNoop} },
		"no actions at all": func(rc *tfjson.ResourceChange) { rc.Change.Actions = nil },
		"a replacement": func(rc *tfjson.ResourceChange) {
			rc.Change.Actions = tfjson.Actions{tfjson.ActionDelete, tfjson.ActionCreate}
		},
		"a creation":                func(rc *tfjson.ResourceChange) { rc.Change.Actions = tfjson.Actions{tfjson.ActionCreate} },
		"an import":                 func(rc *tfjson.ResourceChange) { rc.Change.Importing = &tfjson.Importing{ID: "1"} },
		"a deposed object":          func(rc *tfjson.ResourceChange) { rc.DeposedKey = "00000001" },
		"a data source":             func(rc *tfjson.ResourceChange) { rc.Mode = tfjson.DataResourceMode },
		"no mode":                   func(rc *tfjson.ResourceChange) { rc.Mode = "" },
		"no change":                 func(rc *tfjson.ResourceChange) { rc.Change = nil },
		"a value that is not known": func(rc *tfjson.ResourceChange) { rc.Change.AfterUnknown = map[string]any{"tags": true} },
		"a nested value that is not known": func(rc *tfjson.ResourceChange) {
			rc.Change.AfterUnknown = map[string]any{"rule": []any{map[string]any{"a": false}, map[string]any{"a": true}}}
		},
		"everything not known": func(rc *tfjson.ResourceChange) { rc.Change.AfterUnknown = true },
	} {
		rc := same(t)
		change(rc)
		if RepresentationOnly(rc) {
			t.Errorf("%s: taken for a difference of representation only", name)
		}
	}
	// Marks that say that every value is known are those of any such entry.
	for name, marks := range map[string]any{
		"none": nil, "false": false, "an empty object": map[string]any{},
		"nested": map[string]any{"tags": map[string]any{}, "rule": []any{map[string]any{"a": false}, false}},
	} {
		rc := same(t)
		rc.Change.AfterUnknown = marks
		if !RepresentationOnly(rc) {
			t.Errorf("marks of what is not known, %s: taken for a change", name)
		}
	}
	if RepresentationOnly(nil) {
		t.Error("no entry was taken for one")
	}
}

// The footprint has such an address among what differs, so that the plan is
// made again from what was read (Stale), and says apart that nobody changed it.
// One entry of an address that is a real difference makes the address one.
func TestFootprintTellsRepresentationFromChange(t *testing.T) {
	cfg := config(t, "main.tf", skew)
	at := func(address string, rc *tfjson.ResourceChange) *tfjson.ResourceChange {
		rc.Address = address
		return rc
	}
	final := plan(one(change("t.a", attrs{"input": "0"}, attrs{"input": "1"})), noop("t.g", "t.u", "t.b"))
	final.ResourceDrift = []*tfjson.ResourceChange{
		at("t.g", drifted(t, `{"tags": null}`, `{"tags": {}}`)),
		at("t.u", drifted(t, `{"tags": null, "n": 1}`, `{"tags": {}, "n": 2}`)),
		// Two entries of one address, as for an object and a deposed one of it.
		at("t.b", drifted(t, `{"tags": null}`, `{"tags": {}}`)),
		at("t.b", drifted(t, `{"tags": null}`, `{"tags": {"k": "v"}}`)),
		{Address: "t.old"}, // as little as an entry can say
	}
	res, err := Footprint(Input{
		Base: plan(noop("t.a", "t.g", "t.u", "t.b")), Head: plan(one(change("t.a", attrs{"input": "0"}, attrs{"input": "1"})), noop("t.g", "t.u", "t.b")),
		Final: final, Delta: Delta{Targets: []string{"t.a"}}, BaseConfig: cfg, HeadConfig: cfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(res.Drift, " "), "t.b t.g t.old t.u"; got != want {
		t.Errorf("drift = %q, want %q", got, want)
	}
	if got, want := strings.Join(res.RepresentationOnly, " "), "t.g"; got != want {
		t.Errorf("of representation only = %q, want %q", got, want)
	}
	// Whoever reads the object reads another value, so the plan is out of date
	// for it like for the one that was changed.
	res.Claims = []footprint.Claim{{Key: "addr:t.g#tags", Mode: footprint.Read}, {Key: "addr:t.u", Mode: footprint.Read}}
	stale, err := Stale(res)
	if err != nil || !slices.Equal(stale, []string{"t.g", "t.u"}) {
		t.Errorf("stale = %q, %v", stale, err)
	}
}
