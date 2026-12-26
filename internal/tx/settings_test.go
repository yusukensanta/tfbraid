//go:build unix

package tx

import (
	"encoding/json"
	"os"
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
	}{
		{"the block", stubUS, nil, map[string]string{"us.tf": stubUSWith(`"far"`), "p.tf": p2}, "stub_object.p", false},
		{"a local", stubUSWith("local.r"), map[string]string{"l.tf": "locals { r = \"us\" }\n"}, map[string]string{"l.tf": "locals { r = \"far\" }\n", "p.tf": p2}, "stub_object.p", false},
		{"the value of a variable", stubUSWith("var.r"), map[string]string{"l.tf": "variable \"r\" {}\n", "terraform.tfvars": "r = \"us\"\n"},
			map[string]string{"terraform.tfvars": "r = \"far\"\n", "p.tf": p2}, "stub_object.p", false},
		{"a file", stubUSWith(`file("${path.module}/r.txt")`), map[string]string{"r.txt": "us"}, map[string]string{"r.txt": "far", "p.tf": p2}, "stub_object.p", false},
		{"a module that gets the provider", stubUS, inM, map[string]string{"us.tf": stubUSWith(`"far"`), "m/m.tf": pluginTF + renamed(stubObject("p", ""), "p", "p2")}, "module.m.stub_object.p", false},
		{"the resource is dropped", stubUS, nil, map[string]string{"us.tf": stubUSWith(`"far"`), "p.tf": ""}, "stub_object.p", false},
		{"with a move", stubUS, nil, map[string]string{"us.tf": stubUSWith(`"far"`),
			"p.tf": strings.Replace(p2, `"stub_object" "p"`, `"stub_object" "q"`, 1) + "moved {\n  from = stub_object.p\n  to   = stub_object.q\n}\n"}, "stub_object.q", false},
		// Nothing in the configuration says what the region is.
		{"the value of a resource", stubUSWith("terraform_data.r.output"), map[string]string{"l.tf": "resource \"terraform_data\" \"r\" { input = \"us\" }\n"},
			map[string]string{"p.tf": p2}, "stub_object.p", false},
		// The provider looked where it looked before: what is not found is gone.
		{"the same settings", stubUS, nil, map[string]string{"p.tf": p2}, "stub_object.p", true},
		{"the same settings in other words", stubUS, nil, map[string]string{"us.tf": "# moved\n", "z.tf": "# the same\n\n" + stubUS, "p.tf": p2}, "stub_object.p", true},
		{"the block of another provider", stubUS, nil, map[string]string{"a_stub.tf": stubRegion + strings.Replace(stubEU, `= "eu"`+"\n}", `= "far"`+"\n}", 1), "p.tf": p2}, "stub_object.p", true},
		{"another version", stubUS, nil, map[string]string{"versions.tf": strings.Replace(pluginTF, "stub\" }", "stub\", version = \"~> 1.0\" }", 1), "p.tf": p2}, "stub_object.p", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, p := newSettingsFixture(t, tt.block, tt.files)
			f.branch("other", tt.other)
			before := f.raw()
			id := f.diesBefore(f.options("other"))
			p.will("far", "empty")
			if tt.goes || tt.name == "the value of a resource" {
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
	opt := f.rollbackOptions(x)
	opt.Log = diesAt("applying 1 changes as transaction")
	done := make(chan struct{})
	go func() {
		defer close(done)
		Rollback(ctx, opt)
	}()
	<-done
	txs := f.txs()
	id := txs[len(txs)-1].ID
	if id == x || f.status(id) != registry.Applying {
		t.Fatalf("%+v", txs)
	}
	p.will("us", "empty")
	if err := os.WriteFile(filepath.Join(p.dir, "objects", p.objects("p")[0]), []byte("far"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := f.recover(id, 24*time.Hour)
	if err != nil || f.raw() != before || !slices.Equal(finding(rep, "DRIFT_IN_RANGE").Addresses, []string{"stub_object.p"}) {
		t.Errorf("%v: %+v; %s", err, rep.Findings, f.raw())
	}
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
		value, err := json.Marshal(approval{Base: f.sha("main"), Head: f.sha(branch)})
		if err != nil {
			t.Fatal(err)
		}
		return coord.Event{Type: eventApprovalChecked, IDValue: string(value)}
	}
	tree := func(branch string) string {
		return strings.TrimSpace(f.run(f.repo, "git", "rev-parse", branch+"^{tree}"))
	}
	first := registry.Tx{BaseSHA: f.sha("main"), HeadSHA: f.sha("a")}
	retry := first
	retry.Dirty = true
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
		{"an attempt that did not say its commits", retry, []coord.Event{begun, begun, approved("a")}, ".", nil, false},
		{"a journal without attempts", retry, nil, ".", nil, false},
		{"the rollback of what the log has forgotten", rollback, nil, ".", nil, false},
		{"a commit that is not there", gone, nil, ".", nil, false},
		{"a base without the root module", first, nil, "infra", nil, false},
	} {
		from := applications{
			plan: PlanOptions{}, c: f.c, engine: f.bin, dir: f.root, repo: f.repo, rootDir: tt.rootDir, tmp: t.TempDir(),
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
