//go:build unix

package tx

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// The tests in this file are about issue 143: a change keeps the provider of a
// resource and gives that provider other settings.

// stubUSWith is the provider block stub.us with another region, as an
// expression.
func stubUSWith(region string) string { return strings.Replace(stubUS, `"us"`+"\n}", region+"\n}", 1) }

func renamed(object, from, to string) string {
	return strings.Replace(object, `= "`+from+`"`, `= "`+to+`"`, 1)
}

// newSettingsFixture has stub.us in a file of its own, and in it the block.
func newSettingsFixture(t *testing.T, block string, files map[string]string) (*applyFixture, plugin) {
	t.Helper()
	all := map[string]string{"a_stub.tf": stubRegion + stubEU, "us.tf": block, "p.tf": stubObject("p", inUS)}
	for name, content := range files {
		all[name] = content
	}
	return newAliasFixture(t, all)
}

// The change gives the provider other settings, and the process dies before
// the engine did anything. What is not found with the new settings may be
// where the old ones look, and the state is all that knows of it.
func TestRecoverKeepsWhatOtherSettingsDoNotFind(t *testing.T) {
	p2 := renamed(stubObject("p", inUS), "p", "p2")
	inM := map[string]string{"p.tf": moduleM("  providers = { stub = stub.us }\n"), "m/m.tf": pluginTF + stubObject("p", "")}
	for _, tt := range []struct {
		name         string
		block        string
		files, other map[string]string
		address      string
		goes         bool
		untold       bool // or not in the region: the object is taken away, and nothing shows that
	}{
		{"the block", stubUS, nil, map[string]string{"us.tf": stubUSWith(`"far"`), "p.tf": p2}, "stub_object.p", false, false},
		{"a local", stubUSWith("local.r"), map[string]string{"l.tf": "locals { r = \"us\" }\n"}, map[string]string{"l.tf": "locals { r = \"far\" }\n", "p.tf": p2}, "stub_object.p", false, false},
		{"the value of a variable", stubUSWith("var.r"), map[string]string{"l.tf": "variable \"r\" {}\n", "terraform.tfvars": "r = \"us\"\n"},
			map[string]string{"terraform.tfvars": "r = \"far\"\n", "p.tf": p2}, "stub_object.p", false, false},
		{"a file", stubUSWith(`file("${path.module}/r.txt")`), map[string]string{"r.txt": "us"}, map[string]string{"r.txt": "far", "p.tf": p2}, "stub_object.p", false, false},
		{"a module that gets the provider", stubUS, inM, map[string]string{"us.tf": stubUSWith(`"far"`), "m/m.tf": pluginTF + renamed(stubObject("p", ""), "p", "p2")}, "module.m.stub_object.p", false, false},
		{"the resource is dropped", stubUS, nil, map[string]string{"us.tf": stubUSWith(`"far"`), "p.tf": ""}, "stub_object.p", false, false},
		{"with a move", stubUS, nil, map[string]string{"us.tf": stubUSWith(`"far"`),
			"p.tf": strings.Replace(p2, `"stub_object" "p"`, `"stub_object" "q"`, 1) + "moved {\n  from = stub_object.p\n  to   = stub_object.q\n}\n"}, "stub_object.q", false, false},
		// Nothing in the configuration says what the region is.
		{"the value of a resource", stubUSWith("terraform_data.r.output"), map[string]string{"l.tf": "resource \"terraform_data\" \"r\" { input = \"us\" }\n"},
			map[string]string{"p.tf": p2}, "stub_object.p", false, true},
		{"how many modules", stubUSWith(`length(module.e) > 0 ? "far" : "us"`), map[string]string{"l.tf": "module \"e\" {\n  source = \"./e\"\n  count  = 0\n}\n", "e/e.tf": "output \"x\" { value = 1 }\n"},
			map[string]string{"l.tf": "module \"e\" {\n  source = \"./e\"\n  count  = 1\n}\n", "p.tf": p2}, "stub_object.p", false, false},
		{"the directory of a module", stubUSWith(`basename(module.e.dir)`), map[string]string{"l.tf": "module \"e\" { source = \"./envs/us\" }\n",
			"envs/us/e.tf": "output \"dir\" { value = path.module }\n", "envs/far/e.tf": "output \"dir\" { value = path.module }\n"},
			map[string]string{"l.tf": "module \"e\" { source = \"./envs/far\" }\n", "p.tf": p2}, "stub_object.p", false, false},
		{"a file that the provider reads", stubUSWith(`"config"`), map[string]string{"config": "us"}, map[string]string{"config": "far", "p.tf": p2}, "stub_object.p", false, true},
		{"such a file in a list of values", stubUSWith("var.r[0]"), map[string]string{"l.tf": "variable \"r\" {}\n", "config": "us", "terraform.tfvars": "r = [\"config\"]\n"}, map[string]string{"config": "far", "p.tf": p2}, "stub_object.p", false, true},
		{"such a file in an object of values", stubUSWith("var.r.path"), map[string]string{"l.tf": "variable \"r\" {}\n", "config": "us", "terraform.tfvars.json": `{"r": {"path": "config"}}`}, map[string]string{"config": "far", "p.tf": p2}, "stub_object.p", false, true},
		{"such a file under a path", stubUSWith(`"${path.module}/config"`), map[string]string{"config": "us"}, map[string]string{"config": "far", "p.tf": p2}, "stub_object.p", false, true},
		// The provider looked where it looked before: what is not found is gone.
		{"the same settings", stubUS, nil, map[string]string{"p.tf": p2}, "stub_object.p", true, false},
		{"the same file for the workspace", stubUSWith(`file("env/${terraform.workspace}")`), map[string]string{"env/default": "us", "env/prod": "us"},
			map[string]string{"env/prod": "far", "p.tf": p2}, "stub_object.p", true, false},
		{"the same settings in other words", stubUS, nil, map[string]string{"us.tf": "# moved\n", "z.tf": "# the same\n\n" + stubUS, "p.tf": p2}, "stub_object.p", true, false},
		{"the block of another provider", stubUS, nil, map[string]string{"a_stub.tf": stubRegion + strings.Replace(stubEU, `= "eu"`+"\n}", `= "far"`+"\n}", 1), "p.tf": p2}, "stub_object.p", true, false},
		{"another version", stubUS, nil, map[string]string{"versions.tf": strings.Replace(pluginTF, "stub\" }", "stub\", version = \"~> 1.0\" }", 1), "p.tf": p2}, "stub_object.p", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, p := newSettingsFixture(t, tt.block, tt.files)
			f.branch("other", tt.other)
			before := f.raw()
			id := f.diesBefore(f.options("other"))
			p.will("far", "empty")
			if tt.goes || tt.untold {
				if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
					t.Fatal(err)
				}
			}
			rep, err := f.recover(id, 24*time.Hour)
			if err != nil {
				t.Fatalf("%v: %+v", err, rep.Findings)
			}
			fd := finding(rep, "DRIFT_IN_RANGE")
			if tt.goes {
				if f.hasP() || fd.Code != "" {
					t.Errorf("%+v; %s", rep.Findings, f.raw())
				}
				return
			}
			if f.raw() != before || !slices.Equal(fd.Addresses, []string{tt.address}) || strings.Contains(fd.Message, "stub") || f.status(id) == registry.Quarantined {
				t.Errorf("%s: %+v; %s", f.status(id), rep.Findings, f.raw())
			}
		})
	}
}

// The object that the change created is found, and takes the entry's place.
func TestRecoverImportsWhatOtherSettingsCreated(t *testing.T) {
	f, p := newSettingsFixture(t, stubUS, map[string]string{policyFile: "version: 1\nrules:\n  - type: stub_object\n    natural_key: [name]\n    import_id: \"{name}\"\n"})
	p.will("far", "empty")
	f.branch("other", map[string]string{"us.tf": stubUSWith(`"far"`), "p.tf": renamed(stubObject("p", inUS), "p", "p2")})
	id := f.diesBefore(f.options("other"))
	if err := os.WriteFile(filepath.Join(p.dir, "objects", "p2-made"), []byte("far"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := f.recover(id, 24*time.Hour)
	if err != nil || rep.Result != report.OK || f.status(id) != registry.Committed || finding(rep, "DRIFT_IN_RANGE").Code != "" {
		t.Fatalf("%v: %+v %+v", err, rep, rep.Findings)
	}
	if now := f.raw(); !strings.Contains(now, "p2-made") || strings.Contains(now, p.objects("p")[0]) {
		t.Errorf("the state: %s", now)
	}
}

// This run has another file of values than the transaction recorded: nothing
// says with which region the object was made.
func TestRecoverWithOtherInputs(t *testing.T) {
	f, p := newSettingsFixture(t, stubUSWith("var.r"), map[string]string{"l.tf": "variable \"r\" { default = \"us\" }\n"})
	f.branch("other", map[string]string{"p.tf": renamed(stubObject("p", inUS), "p", "p2")})
	before, id := f.raw(), f.diesBefore(f.options("other"))
	p.will("far", "empty")
	if err := os.WriteFile(filepath.Join(f.root, "x.auto.tfvars"), []byte("r = \"far\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Inputs: []string{"x.auto.tfvars"},
		Now: func() time.Time { return time.Now().Add(24 * time.Hour) }})
	if err != nil || f.raw() != before || !slices.Equal(finding(rep, "DRIFT_IN_RANGE").Addresses, []string{"stub_object.p"}) {
		t.Errorf("%v: %+v; %s", err, rep.Findings, f.raw())
	}
}

// The last attempt has the same settings as its base commit, and the one
// before it had others: the object can have been made with those.
func TestRecoverOfARetryAfterOtherSettings(t *testing.T) {
	f, p := newSettingsFixture(t, stubUS, map[string]string{"q.tf": stubObject("q", "")})
	f.branch("other", map[string]string{"us.tf": stubUSWith(`"far"`), "p.tf": renamed(stubObject("p", inUS), "p", "p2"),
		"q.tf": renamed(stubObject("q", ""), "q", "q2")})
	p.will("far", "empty")
	p.will("q2", "fails")
	id := f.apply(f.options("other")).Transaction.ID
	if f.status(id) != registry.Partial || len(p.objects("p2")) != 1 {
		t.Fatalf("%s, %v", f.status(id), p.objects("p2"))
	}
	p.wont("q2", "fails")
	f.run(f.repo, "git", "checkout", "-q", "other")
	f.commit(map[string]string{"us.tf": stubUS})
	f.run(f.repo, "git", "checkout", "-q", "main")
	before := f.raw()
	if again := f.diesBefore(f.options("other")); again != id {
		t.Fatalf("another transaction: %s", again)
	}
	p.will("us", "empty")
	rep, err := f.recover(id, 24*time.Hour)
	if err != nil || f.raw() != before || !slices.Equal(finding(rep, "DRIFT_IN_RANGE").Addresses, []string{"stub_object.p"}) {
		t.Errorf("%v: %+v; %s", err, rep.Findings, f.raw())
	}
}

// A rollback of a change that was not merged applies the base branch as it is,
// and its two commits are one. The state has the objects of the change.
func TestRecoverOfARollbackOfOtherSettings(t *testing.T) {
	f, p := newSettingsFixture(t, stubUS, nil)
	f.branch("other", map[string]string{"us.tf": stubUSWith(`"far"`), "p.tf": renamed(stubObject("p", inUS), "p", "p2")})
	x := f.ok(f.apply(f.options("other")), "update stub_object.p").Transaction.ID
	before := f.raw()
	id := f.rollbackDies(x)
	p.will("us", "empty")
	if err := os.WriteFile(filepath.Join(p.dir, "objects", p.objects("p")[0]), []byte("far"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := f.recover(id, 24*time.Hour)
	if err != nil || f.raw() != before || !slices.Equal(finding(rep, "DRIFT_IN_RANGE").Addresses, []string{"stub_object.p"}) {
		t.Errorf("%v: %+v; %s", err, rep.Findings, f.raw())
	}
}

// rollbackDies rolls a transaction back and stops like a process that is killed
// before its engine has done anything.
func (f *applyFixture) rollbackDies(x string) (id string) {
	f.t.Helper()
	opt := f.rollbackOptions(x)
	opt.Log = diesAt("applying 1 changes as transaction")
	done := make(chan struct{})
	go func() {
		defer close(done)
		Rollback(ctx, opt)
	}()
	<-done
	txs := f.txs()
	if id = txs[len(txs)-1].ID; id == x || f.status(id) != registry.Applying {
		f.t.Fatalf("%+v", txs)
	}
	return id
}

// diesAt is a log that ends the process, as far as a test can, at a line.
type diesAt string

func (at diesAt) Write(line []byte) (int, error) {
	if strings.Contains(string(line), string(at)) {
		runtime.Goexit()
	}
	return len(line), nil
}

// A plan with other settings of a provider says so where it creates an object
// that the state has already, and nobody rolls that back without a word.
func TestPlanWithOtherSettings(t *testing.T) {
	for name, tt := range map[string]struct {
		block string
		files map[string]string
		other map[string]string
	}{
		"the block": {stubUS, nil, map[string]string{"us.tf": stubUSWith(`"far"`)}},
		"a local": {stubUSWith("local.r"), map[string]string{"l.tf": "locals { r = \"us\" }\n"},
			map[string]string{"l.tf": "locals { r = \"far\" }\n", "p.tf": renamed(stubObject("p", inUS), "p", "p2")}},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newSettingsFixture(t, tt.block, tt.files)
			p.will("far", "empty")
			p.will("us", "empty")
			f.branch("other", tt.other)
			rep := f.ok(f.apply(f.options("other")), "create stub_object.p")
			fd := finding(rep, "DRIFT_IN_RANGE")
			if len(rep.Findings) != 1 || !slices.Equal(fd.Addresses, []string{"stub_object.p"}) || !strings.Contains(fd.Message, "other settings") || strings.Contains(fd.Message, "stub") {
				t.Errorf("%+v", rep.Findings)
			}
			if rep.Writes[0].RollbackClass != "lossy" {
				t.Errorf("%+v", rep.Writes)
			}
			before := f.raw()
			back := f.rollback(f.rollbackOptions(rep.Transaction.ID))
			if fd := finding(back, "NOT_REVERSIBLE"); back.Result != report.Blocked || !slices.Equal(fd.Addresses, []string{"stub_object.p"}) || f.raw() != before {
				t.Errorf("%+v %+v", back, back.Findings)
			}
		})
	}
	// Nothing but what the block reads is changed, and no text of a resource: the
	// whole state is read with the new settings, and held.
	t.Run("only what the block reads", func(t *testing.T) {
		inM := map[string]string{"us.tf": moduleM("  r = local.r\n"), "l.tf": "locals { r = \"us\" }\n",
			"m/m.tf": pluginTF + "variable \"r\" {}\nprovider \"stub\" { region = var.r }\n" + stubObject("p", ""), "p.tf": ""}
		for name, tt := range map[string]struct {
			files, other map[string]string
			address      string
		}{
			"a local":     {map[string]string{"us.tf": stubUSWith("local.r"), "l.tf": "locals { r = \"us\" }\n"}, map[string]string{"l.tf": "locals { r = \"far\" }\n"}, "stub_object.p"},
			"a default":   {map[string]string{"us.tf": stubUSWith("var.r"), "l.tf": "variable \"r\" { default = \"us\" }\n"}, map[string]string{"l.tf": "variable \"r\" { default = \"far\" }\n"}, "stub_object.p"},
			"a value":     {map[string]string{"us.tf": stubUSWith("var.r"), "l.tf": "variable \"r\" {}\n", "terraform.tfvars": "r = \"us\"\n"}, map[string]string{"terraform.tfvars": "r = \"far\"\n"}, "stub_object.p"},
			"an argument": {inM, map[string]string{"l.tf": "locals { r = \"far\" }\n"}, "module.m.stub_object.p"},
		} {
			t.Run(name, func(t *testing.T) {
				f, p := newSettingsFixture(t, tt.files["us.tf"], tt.files)
				p.will("far", "empty")
				f.branch("other", tt.other)
				rep := f.ok(f.apply(f.options("other")), "create "+tt.address)
				if fd := finding(rep, "DRIFT_IN_RANGE"); !slices.Equal(fd.Addresses, []string{tt.address}) || !strings.Contains(fd.Message, "other settings") || rep.Writes[0].RollbackClass != "lossy" {
					t.Errorf("%+v %+v", rep.Writes, rep.Findings)
				}
				if !slices.ContainsFunc(rep.Footprint, func(k report.Key) bool {
					return k.Key == "*" && k.Mode == "w" && k.Reason == "what a provider block reads changed"
				}) {
					t.Errorf("%+v", rep.Footprint)
				}
			})
		}
	})
	t.Run("a local that no provider reads", func(t *testing.T) {
		f, _ := newSettingsFixture(t, stubUSWith("local.r"), map[string]string{"l.tf": "locals {\n  r = \"us\"\n  n = 1\n}\n"})
		f.branch("other", map[string]string{"l.tf": "locals {\n  r = \"us\"\n  n = 2\n}\n"})
		rep := must(Plan(ctx, f.options("other").PlanOptions))
		if rep.Result != report.OK || len(rep.Writes) != 0 || slices.ContainsFunc(rep.Footprint, func(k report.Key) bool { return k.Key == "*" }) {
			t.Errorf("%+v", rep)
		}
	})
	// The change drops the resource as well. Nothing destroys the object, so the
	// state keeps it.
	t.Run("dropped", func(t *testing.T) {
		f, p := newSettingsFixture(t, stubUS, nil)
		p.will("far", "empty")
		f.branch("other", map[string]string{"us.tf": stubUSWith(`"far"`), "p.tf": ""})
		rep := f.apply(f.options("other"))
		if fd := finding(rep, "DRIFT_IN_RANGE"); rep.Result != report.OK || len(rep.Writes) != 0 || !slices.Equal(fd.Addresses, []string{"stub_object.p"}) || !strings.Contains(fd.Message, "other settings") || !f.hasP() || len(p.objects("p")) != 1 {
			t.Errorf("%+v %+v; %s", rep, rep.Findings, f.raw())
		}
	})
	// The settings are the same: somebody deleted the object.
	t.Run("the same settings", func(t *testing.T) {
		f, p := newSettingsFixture(t, stubUS, nil)
		if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
			t.Fatal(err)
		}
		f.branch("other", map[string]string{"p.tf": renamed(stubObject("p", inUS), "p", "p2"), "a_stub.tf": stubRegion + stubEU + "# more\n"})
		rep := f.ok(f.apply(f.options("other")), "create stub_object.p")
		if fd := finding(rep, "DRIFT_IN_RANGE"); !strings.Contains(fd.Message, "were changed outside tfbraid") || rep.Writes[0].RollbackClass == "lossy" {
			t.Errorf("%+v %+v", rep.Writes, rep.Findings)
		}
	})
}

// Which configurations the objects in the state can have been made with is
// told only if every attempt is in the journal, and each of them can be loaded.
func TestEarlierConfigurations(t *testing.T) {
	f := newApplyFixture(t)
	begun := coord.Event{Type: eventJournalBegun, IDKey: epochKey, IDValue: "1"}
	approved := func(branch string) coord.Event {
		value, err := json.Marshal(approval{Base: f.sha("main"), Head: f.sha(branch), Inputs: []string{}})
		if err != nil {
			t.Fatal(err)
		}
		return coord.Event{Type: eventApprovalChecked, IDValue: string(value)}
	}
	tree := func(branch string) string {
		return strings.TrimSpace(f.run(f.repo, "git", "rev-parse", branch+"^{tree}"))
	}
	with := func(e coord.Event, inputs string) coord.Event { // null: from before the field
		e.IDValue = strings.Replace(e.IDValue, `"inputs":[]`, `"inputs":`+inputs, 1)
		return e
	}
	first := registry.Tx{BaseSHA: f.sha("main"), HeadSHA: f.sha("a")}
	retry := first
	retry.Dirty = true
	given := retry
	given.Inputs = []string{"x"}
	rollback := registry.Tx{BaseSHA: f.sha("main"), HeadSHA: f.sha("main"), Reverts: "01ARZ3NDEKTSV4RRFFQ69G5FAV"}
	gone := first
	gone.BaseSHA = strings.Repeat("0", 40)
	for _, tt := range []struct {
		name    string
		tx      registry.Tx
		events  []coord.Event
		rootDir string
		trees   []string
		all     bool
	}{
		{"a first attempt", first, []coord.Event{begun, approved("a")}, ".", []string{tree("main")}, true},
		{"a retry", retry, []coord.Event{begun, approved("b"), begun, approved("a")}, ".", []string{tree("main"), tree("b")}, true},
		{"a retry that died before it began", retry, []coord.Event{begun, approved("b")}, ".", []string{tree("main"), tree("b")}, true},
		{"a retry with other inputs", retry, []coord.Event{begun, with(approved("b"), `["x"]`), begun, approved("a")}, ".", nil, false},
		{"a retry of an older version", retry, []coord.Event{begun, with(approved("b"), "null"), begun, approved("a")}, ".", []string{tree("main"), tree("b")}, true},
		{"an older version with inputs", given, []coord.Event{begun, with(approved("b"), "null"), begun, with(approved("a"), `["x"]`)}, ".", []string{tree("main"), tree("b")}, true},
		{"an attempt that did not say its commits", retry, []coord.Event{begun, begun, approved("a")}, ".", nil, false},
		{"a journal without attempts", retry, nil, ".", nil, false},
		{"the rollback of what the log has forgotten", rollback, nil, ".", nil, false},
		{"a commit that is not there", gone, nil, ".", nil, false},
		{"a base without the root module", first, nil, "infra", nil, false},
	} {
		from := applications{
			plan: PlanOptions{}, c: f.c, binary: f.bin, dir: f.root, repo: f.repo, rootDir: tt.rootDir, tmp: t.TempDir(),
			tx: tt.tx, events: tt.events, applied: tree(tt.tx.HeadSHA),
		}
		trees, _, err := from.trees(ctx)
		if err != nil || tt.trees != nil && !slices.Equal(trees, tt.trees) {
			t.Errorf("%s: %v, %v; want %v", tt.name, trees, err, tt.trees)
		}
		sides, all, err := from.sides(ctx)
		if err != nil || all != tt.all || len(sides) != len(tt.trees) {
			t.Errorf("%s: %d, %t, %v", tt.name, len(sides), all, err)
		}
	}
}

// The plan creates an object in the new place, for it finds none there, and the
// creation does not happen. Nothing takes the place of the old object, so its
// entry stays, and the retry goes on from it.
func TestFailedCreationKeepsTheEntry(t *testing.T) {
	p2 := renamed(stubObject("p", inUS), "p", "p2")
	after := "  depends_on = [stub_object.q]\n"
	q2 := renamed(stubObject("q", ""), "q", "q2")
	for name, tt := range map[string]struct {
		other   map[string]string
		fails   string
		address string
	}{
		"other settings":            {map[string]string{"us.tf": stubUSWith(`"far"`), "p.tf": p2}, "p2", "stub_object.p"},
		"another provider":          {map[string]string{"p.tf": renamed(stubObject("p", "  provider = stub.far\n"), "p", "p2"), "far.tf": strings.ReplaceAll(stubUS, `"us"`, `"far"`)}, "p2", "stub_object.p"},
		"what it depends on failed": {map[string]string{"us.tf": stubUSWith(`"far"`), "p.tf": renamed(stubObject("p", inUS+after), "p", "p2"), "q.tf": q2}, "q2", "stub_object.p"},
		"with a move": {map[string]string{"us.tf": stubUSWith(`"far"`),
			"p.tf": strings.Replace(p2, `"stub_object" "p"`, `"stub_object" "n"`, 1) + "moved {\n  from = stub_object.p\n  to   = stub_object.n\n}\n"}, "p2", "stub_object.n"},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newSettingsFixture(t, stubUS, map[string]string{"q.tf": stubObject("q", "")})
			p.will("far", "empty")
			p.will(tt.fails, "fails")
			f.branch("other", tt.other)
			old := p.objects("p")[0]
			rep := f.apply(f.options("other"))
			id := rep.Transaction.ID
			if f.status(id) != registry.Partial || !strings.Contains(f.raw(), old) {
				t.Fatalf("%s: %+v; %s", f.status(id), rep.Findings, f.raw())
			}
			fd := finding(rep, "DRIFT_IN_RANGE")
			if !slices.Equal(fd.Addresses, []string{tt.address}) || !strings.Contains(fd.Message, "The state keeps its entries") || strings.Contains(fd.Message, "stub") || len(rep.Findings) != 2 {
				t.Errorf("%+v", rep.Findings)
			}
			if w := f.recorded(id)[tt.address]; w.Outcome == "applied" || w.Outcome == "in_doubt" {
				t.Errorf("the record: %+v", w)
			}
			p.wont(tt.fails, "fails")
			if rep := f.apply(f.options("other")); rep.Result != report.OK || rep.Transaction.ID != id || strings.Contains(f.raw(), old) || len(p.objects("p2")) != 1 || len(p.objects("p")) != 1 {
				t.Errorf("the retry: %+v %+v; %s", rep, rep.Findings, f.raw())
			}
		})
	}
	settings := map[string]string{"us.tf": stubUSWith(`"far"`), "p.tf": p2}
	t.Run("a rollback", func(t *testing.T) {
		f, p := newSettingsFixture(t, stubUS, nil)
		p.will("far", "empty")
		p.will("us", "empty")
		f.branch("other", settings)
		x := f.ok(f.apply(f.options("other")), "create stub_object.p").Transaction.ID
		p.will("p", "fails")
		opt := f.rollbackOptions(x)
		opt.AcceptLoss = []string{"stub_object.p"}
		rep := f.rollback(opt)
		if f.status(rep.Transaction.ID) != registry.Partial || !strings.Contains(f.raw(), p.objects("p2")[0]) || !strings.Contains(finding(rep, "DRIFT_IN_RANGE").Message, "The state keeps its entries") {
			t.Errorf("%+v %+v; %s", rep, rep.Findings, f.raw())
		}
	})
	// The process dies after the creation failed: the log has its events.
	t.Run("and the process dies", func(t *testing.T) {
		f, p := newSettingsFixture(t, stubUS, nil)
		p.will("far", "empty")
		p.will("p2", "fails")
		f.branch("other", settings)
		before, id := f.raw(), f.dies(f.options("other"))
		rep, err := f.recover(id, 24*time.Hour)
		if err != nil || f.raw() != before || !slices.Equal(finding(rep, "DRIFT_IN_RANGE").Addresses, []string{"stub_object.p"}) {
			t.Errorf("%v: %+v; %s", err, rep.Findings, f.raw())
		}
	})
	t.Run("and the engine cannot write its state", func(t *testing.T) {
		f, p := newSettingsFixture(t, stubUS, map[string]string{"q.tf": stubObject("q", "")})
		p.will("far", "empty")
		p.will("p2", "fails")
		f.branch("other", map[string]string{"us.tf": settings["us.tf"], "p.tf": p2, "q.tf": q2})
		real := f.bin
		f.wrapped(`    cp terraform.tfstate saved
    "$engine" "$@"
    status=$?
    mv terraform.tfstate errored.tfstate
    mv saved terraform.tfstate
` + notSaved + `    exit $status`)
		old, rep := p.objects("p")[0], f.apply(f.options("other"))
		f.bin = real
		if id := rep.Transaction.ID; f.status(id) != registry.Quarantined || !strings.Contains(f.raw(), old) || !strings.Contains(f.raw(), `"q2"`) {
			t.Fatalf("%+v; %s", rep.Findings, f.raw())
		}
		if rep, err := f.recover(rep.Transaction.ID, 24*time.Hour); err != nil || !strings.Contains(f.raw(), old) {
			t.Errorf("%v: %+v; %s", err, rep.Findings, f.raw())
		}
	})
	t.Run("and the backend refuses the state", func(t *testing.T) {
		f, p := newSettingsFixture(t, stubUS, map[string]string{"q.tf": stubObject("q", "")})
		p.will("far", "empty")
		p.will("p2", "fails")
		f.branch("other", map[string]string{"us.tf": settings["us.tf"], "p.tf": p2, "q.tf": q2})
		dir := t.TempDir()
		opt, down := f.keeping("other", dir)
		old, rep := p.objects("p")[0], f.apply(opt)
		if err := os.Remove(down); err != nil {
			t.Fatal(err)
		}
		id := rep.Transaction.ID
		after, _, err := f.recoverKept(id, filepath.Join(dir, "tfbraid-"+id+".tfstate"))
		if err != nil || f.status(id) != registry.Partial || !strings.Contains(f.raw(), old) || !strings.Contains(f.raw(), `"q2"`) {
			t.Errorf("%v: %+v %+v; %s", err, rep.Findings, after.Findings, f.raw())
		}
	})
}

// The options of the engine name a file of values in a folder.
func TestRecoverWithAVarFile(t *testing.T) {
	f, p := newSettingsFixture(t, stubUSWith("var.r"), map[string]string{"l.tf": "variable \"r\" { default = \"us\" }\n", "envs/prod.tfvars": "r = \"us\"\n"})
	// An engine takes no values beside a saved plan, so not for an apply.
	t.Setenv("TF_CLI_ARGS_plan", "-var-file=envs/prod.tfvars")
	t.Setenv("TF_CLI_ARGS_import", "-var-file=envs/prod.tfvars")
	f.branch("other", map[string]string{"envs/prod.tfvars": "r = \"far\"\n", "p.tf": renamed(stubObject("p", inUS), "p", "p2")})
	before, id := f.raw(), f.diesBefore(f.options("other"))
	if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
		t.Fatal(err)
	}
	rep, err := f.recover(id, 24*time.Hour)
	if err != nil || f.raw() != before || !slices.Equal(finding(rep, "DRIFT_IN_RANGE").Addresses, []string{"stub_object.p"}) {
		t.Errorf("%v: %+v; %s", err, rep.Findings, f.raw())
	}
}

// The transaction that a rollback takes back was applied with an input that the
// rollback does not have.
func TestRecoverOfARollbackWithoutTheInputs(t *testing.T) {
	f, p := newSettingsFixture(t, stubUSWith("var.r"), map[string]string{"l.tf": "variable \"r\" { default = \"us\" }\n"})
	f.branch("other", map[string]string{"r.tf": stubObject("r", inUS)})
	input := filepath.Join(f.root, "x.auto.tfvars")
	if err := os.WriteFile(input, []byte("r = \"far\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opt := f.options("other")
	opt.Inputs = []string{"x.auto.tfvars"}
	x := f.ok(f.apply(opt), "create stub_object.r").Transaction.ID
	if err := os.Remove(input); err != nil {
		t.Fatal(err)
	}
	before, id := f.raw(), f.rollbackDies(x)
	p.will("us", "empty")
	rep, err := f.recover(id, 24*time.Hour)
	if err != nil || f.raw() != before || !slices.Equal(finding(rep, "DRIFT_IN_RANGE").Addresses, []string{"stub_object.r"}) {
		t.Errorf("%v: %+v; %s", err, rep.Findings, f.raw())
	}
}

// The new place has another object with the ID that the state has.
func TestRecoverDoesNotTakeAnotherObject(t *testing.T) {
	p2 := renamed(stubObject("p", inUS), "p", "p2")
	far := map[string]string{"far.tf": strings.ReplaceAll(stubUS, `"us"`, `"far"`)}
	for name, other := range map[string]map[string]string{
		"other settings":   {"us.tf": stubUSWith(`"far"`), "p.tf": p2},
		"another provider": {"far.tf": far["far.tf"], "p.tf": strings.Replace(p2, "stub.us", "stub.far", 1)},
		"nothing to write": {"far.tf": far["far.tf"], "p.tf": stubObject("p", "  provider = stub.far\n")},
		"with a move": {"us.tf": stubUSWith(`"far"`),
			"p.tf": strings.Replace(p2, `"stub_object" "p"`, `"stub_object" "q"`, 1) + "moved {\n  from = stub_object.p\n  to   = stub_object.q\n}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newSettingsFixture(t, stubUS, nil)
			f.branch("other", other)
			before, id := f.raw(), f.diesBefore(f.options("other"))
			p.will("far", "named")
			p.will("far", "other")
			rep, err := f.recover(id, 24*time.Hour)
			address := "stub_object.p"
			if name == "with a move" {
				address = "stub_object.q"
			}
			fd := finding(rep, "DRIFT_IN_RANGE")
			if err != nil || f.raw() != before || f.status(id) != registry.Partial || !slices.Equal(fd.Addresses, []string{address}) || !strings.Contains(fd.Message, "found something else") || strings.Contains(fd.Message, "stub") {
				t.Errorf("%v: %s %+v; %s", err, f.status(id), rep.Findings, f.raw())
			}
		})
	}
	t.Run("the same settings", func(t *testing.T) {
		f, p := newSettingsFixture(t, stubUS, nil)
		f.branch("other", map[string]string{"p.tf": p2})
		id := f.diesBefore(f.options("other"))
		p.will("us", "other")
		if rep, err := f.recover(id, 24*time.Hour); err != nil || !strings.Contains(f.raw(), "-other") || finding(rep, "DRIFT_IN_RANGE").Code != "" {
			t.Errorf("%v: %+v; %s", err, rep.Findings, f.raw())
		}
	})
}

// The transaction created an object where the settings of before do not look:
// it is alive, and the rollback did not restore anything there.
func TestRollbackThatDoesNotFindWhatWasCreated(t *testing.T) {
	f, p := newSettingsFixture(t, stubUS, nil)
	f.branch("other", map[string]string{"us.tf": stubUSWith(`"far"`), "r.tf": stubObject("r", inUS)})
	x := f.ok(f.apply(f.options("other")), "create stub_object.r").Transaction.ID
	p.will("us", "empty")
	rep := f.rollback(f.rollbackOptions(x))
	if fd := finding(rep, "NOT_RESTORED"); rep.Result != report.OK || rep.Rollback.Restored != 0 || rep.Rollback.Differing != 1 || !slices.Equal(fd.Addresses, []string{"stub_object.r"}) || !strings.Contains(fd.Message, "may still be there") {
		t.Errorf("%+v %+v", rep.Rollback, rep.Findings)
	}
	if len(p.objects("r")) != 1 || !strings.Contains(f.raw(), p.objects("r")[0]) {
		t.Errorf("%v; %s", p.objects("r"), f.raw())
	}
}

// The file of values changes, and not the value that the provider gets: the
// object is gone because somebody deleted it. Nor does a name in the settings
// make the plan wait for a pipe.
func TestPlanWithTheSameValue(t *testing.T) {
	pipe := filepath.Join(t.TempDir(), "pipe")
	if err := exec.Command("mkfifo", pipe).Run(); err != nil {
		t.Skip(err)
	}
	f, p := newSettingsFixture(t, stubUSWith("var.r"), map[string]string{"l.tf": "variable \"r\" {}\nvariable \"n\" {}\n", "terraform.tfvars": "r = \"us\"\nn = 1\n"})
	if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pipe, filepath.Join(f.root, "us")); err != nil {
		t.Fatal(err)
	}
	f.commit(map[string]string{"x": ""})
	f.branch("other", map[string]string{"terraform.tfvars": "r = \"us\"\nn = 2\n", "x.tfvars": "r = \"far\"\n", "p.tf": renamed(stubObject("p", inUS), "p", "p2")})
	rep := must(Plan(ctx, f.options("other").PlanOptions))
	if fd := finding(rep, "DRIFT_IN_RANGE"); !strings.Contains(fd.Message, "were changed outside tfbraid") || len(rep.Writes) != 1 || rep.Writes[0].RollbackClass == "lossy" {
		t.Errorf("%+v %+v", rep.Writes, rep.Findings)
	}
}

// The first attempt had a file of values that gave the provider another region,
// and the last one another file.
func TestRecoverOfARetryWithOtherInputs(t *testing.T) {
	f, p := newSettingsFixture(t, stubUSWith("var.r"), map[string]string{"l.tf": "variable \"r\" { default = \"us\" }\n", "q.tf": stubObject("q", "")})
	f.branch("other", map[string]string{"p.tf": renamed(stubObject("p", inUS), "p", "p2"), "q.tf": renamed(stubObject("q", ""), "q", "q2")})
	apply := func(name, region string) ApplyOptions {
		if err := os.WriteFile(filepath.Join(f.root, name), []byte("r = \""+region+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		opt := f.options("other")
		opt.Inputs = []string{name}
		return opt
	}
	p.will("far", "empty")
	p.will("q2", "fails")
	id := f.apply(apply("x.auto.tfvars", "far")).Transaction.ID
	if f.status(id) != registry.Partial || len(p.objects("p2")) != 1 {
		t.Fatalf("%s, %v", f.status(id), p.objects("p2"))
	}
	if got := f.approvalsOf(id); !slices.Equal(got[0].Inputs, []string{"x.auto.tfvars"}) {
		t.Errorf("the journal: %+v", got)
	}
	p.wont("q2", "fails")
	before := f.raw()
	if again := f.diesBefore(apply("y.auto.tfvars", "us")); again != id {
		t.Fatalf("another transaction: %s", again)
	}
	p.will("us", "empty")
	rep, err := f.recover(id, 24*time.Hour)
	if err != nil || f.raw() != before || !slices.Equal(finding(rep, "DRIFT_IN_RANGE").Addresses, []string{"stub_object.p"}) {
		t.Errorf("%v: %+v; %s", err, rep.Findings, f.raw())
	}
}

// olderJournal is a coordinator whose attempts do not say their inputs.
type olderJournal struct{ coord.Coordinator }

func (c olderJournal) Events(ctx context.Context, id string) ([]coord.Event, error) {
	events, err := c.Coordinator.Events(ctx, id)
	for i, e := range events {
		events[i].IDValue = strings.Replace(e.IDValue, `,"inputs":[]`, "", 1)
	}
	return events, err
}

// The registry has forgotten the transaction that a rollback takes back. The
// history does not say with which inputs it was applied, and its journal does.
func TestRecoverOfARollbackOfAForgottenTransaction(t *testing.T) {
	f, p := newSettingsFixture(t, stubUS, nil)
	f.branch("other", map[string]string{"r.tf": stubObject("r", inUS)})
	x := f.ok(f.apply(f.options("other")), "create stub_object.r").Transaction.ID
	id := f.rollbackDies(x)
	if _, err := coord.Update(ctx, f.c, func(reg registry.Registry) (registry.Registry, error) {
		reg.Txs = slices.DeleteFunc(slices.Clone(reg.Txs), func(tx registry.Tx) bool { return tx.ID == x })
		return reg, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("r")[0])); err != nil {
		t.Fatal(err)
	}
	tx := f.txs()[0]
	for _, tt := range []struct {
		c   coord.Coordinator
		all bool
	}{{f.c, true}, {olderJournal{f.c}, false}} {
		from := applications{c: tt.c, repo: f.repo, tx: tx, applied: "none"}
		if _, all, err := from.trees(ctx); err != nil || all != tt.all {
			t.Errorf("%T: %t, %v", tt.c, all, err)
		}
	}
	if rep, err := f.recover(id, 24*time.Hour); err != nil || strings.Contains(f.raw(), `"r"`) || finding(rep, "DRIFT_IN_RANGE").Code != "" {
		t.Errorf("%v: %+v; %s", err, rep.Findings, f.raw())
	}
}

// The rollback looks where the settings of before look, and finds another object
// with the ID of the one that the change created or changed. Nothing is done to
// it until a person has said so.
func TestRollbackThatFindsAnotherObject(t *testing.T) {
	const r = "stub_object.r"
	q := "  provider = stub.far\n"
	far := strings.ReplaceAll(stubUS, `"us"`, `"far"`)
	for name, tt := range map[string]struct {
		block         string
		files, other  map[string]string
		address, does string
	}{
		"destroys it":          {stubUS, nil, map[string]string{"us.tf": stubUSWith(`"far"`), "r.tf": stubObject("r", inUS)}, r, "delete " + r},
		"changes it":           {stubUS, nil, map[string]string{"us.tf": stubUSWith(`"far"`), "p.tf": renamed(stubObject("p", inUS), "p", "p2")}, "stub_object.p", "update stub_object.p"},
		"another provider":     {stubUS, map[string]string{"far.tf": far}, map[string]string{"p.tf": renamed(stubObject("p", q), "p", "p2")}, "stub_object.p", "update stub_object.p"},
		"which cannot be told": {stubUSWith("terraform_data.r.output"), map[string]string{"l.tf": "resource \"terraform_data\" \"r\" { input = \"us\" }\n"}, map[string]string{"r.tf": stubObject("r", inUS)}, r, "delete " + r},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newSettingsFixture(t, tt.block, tt.files)
			f.branch("other", tt.other)
			x := f.apply(f.options("other")).Transaction.ID
			if f.status(x) != registry.Committed {
				t.Fatal(f.status(x))
			}
			p.will("us", "other")
			p.will("us", "named")
			before, objects := f.raw(), append(p.objects("p"), p.objects("r")...)
			opt := f.rollbackOptions(x)
			rep := f.rollback(opt)
			fd := finding(rep, "NOT_REVERSIBLE")
			if rep.Result != report.Blocked || !slices.Equal(fd.Addresses, []string{tt.address}) || !strings.Contains(fd.Message, "another object with the same ID") || f.raw() != before ||
				!slices.Equal(objects, append(p.objects("p"), p.objects("r")...)) {
				t.Fatalf("%+v %+v", rep, rep.Findings)
			}
			opt.AcceptLoss = []string{tt.address, "stub_object.typo"}
			if _, err := Rollback(ctx, opt); err == nil || !strings.Contains(err.Error(), "stub_object.typo: transaction "+x+" wrote no such resource") {
				t.Errorf("a slip: %v", err)
			}
			opt.AcceptLoss = opt.AcceptLoss[:1]
			rep = f.rollback(opt)
			if rep.Result != report.OK || len(rep.Writes) != 1 || rep.Writes[0].Action+" "+rep.Writes[0].Address != tt.does || rep.Writes[0].RollbackClass != "lossy" {
				t.Errorf("accepted: %+v %+v", rep, rep.Findings)
			}
			if strings.HasPrefix(tt.does, "delete") && !slices.Equal(finding(rep, "NOT_RESTORED").Addresses, []string{tt.address}) {
				t.Errorf("%+v %+v", rep.Rollback, rep.Findings)
			}
		})
	}
	// The settings differ in something else, and what is found is what the state has.
	t.Run("the same object", func(t *testing.T) {
		f, p := newSettingsFixture(t, stubUS, nil)
		f.branch("other", map[string]string{"us.tf": stubUSWith(`"far"`), "r.tf": stubObject("r", inUS)})
		x := f.ok(f.apply(f.options("other")), "create "+r).Transaction.ID
		if rep := f.rollback(f.rollbackOptions(x)); rep.Result != report.OK || len(p.objects("r")) != 0 || finding(rep, "NOT_RESTORED").Code != "" {
			t.Errorf("%+v %+v", rep, rep.Findings)
		}
	})
	// The settings are the same, and somebody changed the object.
	t.Run("the same settings", func(t *testing.T) {
		f, p := newSettingsFixture(t, stubUS, nil)
		f.branch("other", map[string]string{"r.tf": stubObject("r", inUS)})
		x := f.ok(f.apply(f.options("other")), "create "+r).Transaction.ID
		p.will("us", "named")
		if rep := f.rollback(f.rollbackOptions(x)); rep.Result != report.OK || len(p.objects("r")) != 0 {
			t.Errorf("%+v %+v", rep, rep.Findings)
		}
	})
}

// A change makes the provider find another object with the ID that the state has,
// and changes or destroys it. A person approves that, and is told.
func TestPlanThatFindsAnotherObject(t *testing.T) {
	far := strings.ReplaceAll(stubUS, `"us"`, `"far"`)
	for name, tt := range map[string]struct {
		other map[string]string
		does  string
	}{
		"other settings":   {map[string]string{"us.tf": stubUSWith(`"far"`), "p.tf": renamed(stubObject("p", inUS), "p", "p2")}, "update"},
		"another provider": {map[string]string{"far.tf": far, "p.tf": renamed(stubObject("p", "  provider = stub.far\n"), "p", "p2")}, "update"},
		"it is dropped":    {map[string]string{"us.tf": stubUSWith(`"far"`), "p.tf": ""}, "delete"},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newSettingsFixture(t, stubUS, nil)
			p.will("far", "other")
			p.will("far", "named")
			f.branch("other", tt.other)
			rep := must(Plan(ctx, f.options("other").PlanOptions))
			fd := finding(rep, "DRIFT_IN_RANGE")
			if rep.Result != report.OK || len(rep.Writes) != 1 || rep.Writes[0].Action != tt.does || rep.Writes[0].RollbackClass != "lossy" ||
				!slices.Equal(fd.Addresses, []string{"stub_object.p"}) || !strings.Contains(fd.Message, "may be another one with the same ID") {
				t.Errorf("%+v %+v", rep.Writes, rep.Findings)
			}
		})
	}
}
