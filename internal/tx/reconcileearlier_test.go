//go:build unix

package tx

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// The tests in this file are about what the log and the clone say of earlier
// configurations (earlier.go), and about ordinary drift beside that.

// prune takes the commits of a branch out of the clone, as in that of a
// scheduled job after a squash.
func (f *applyFixture) prune(name string) {
	f.t.Helper()
	f.run(f.repo, "git", "branch", "-D", name)
	f.run(f.repo, "git", "reflog", "expire", "--expire=now", "--all")
	f.run(f.repo, "git", "-c", "maintenance.auto=false", "gc", "-q", "--prune=now")
}

// withoutMerged is the journal as a version from before that field wrote it.
type withoutMerged struct{ coord.Coordinator }

func (c withoutMerged) Events(ctx context.Context, id string) ([]coord.Event, error) {
	events, err := c.Coordinator.Events(ctx, id)
	for i, e := range events {
		var a approval
		if e.Type == eventApprovalChecked && json.Unmarshal([]byte(e.IDValue), &a) == nil {
			a.Merged = ""
			value, _ := json.Marshal(a)
			events[i].IDValue = string(value)
		}
	}
	return events, err
}

// A change of the settings was applied and squashed, its commit is gone, and the
// base branch took it back. The journal has the tree, which the squash has, too.
// Without it, the commits between say that something changed, although the ends
// do not.
func TestReconcileAfterASquashOfSettings(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(map[bool]string{false: "with the tree in the journal", true: "without"}[old], func(t *testing.T) {
			f, p := newPlaceFixture(t, nil)
			p.will("eu", "empty")
			p.will("us", "empty")
			id := f.squash("eu", map[string]string{"l.tf": "locals { r = \"eu\" }\n"})
			f.prune("eu")
			f.merge(map[string]string{"l.tf": "locals { r = \"us\" }\n"})
			f.land(LandOptions{TxID: id}) // once more, by a job that ran again
			if old {
				f.c = withoutMerged{f.c}
			}
			f.stays(f.compare(), f.raw())
			for _, made := range p.objects("p") {
				if err := os.Remove(filepath.Join(p.dir, "objects", made)); err != nil {
					t.Fatal(err)
				}
			}
			if rep := f.compare(); old {
				f.stays(rep, f.raw())
			} else {
				f.repaired(rep)
			}
		})
	}
}

// What a data source is asked with is a part of the settings: for the plan, and
// for two earlier configurations that differ in nothing else.
func TestReconcileWhereADataSourceSaysThePlace(t *testing.T) {
	dir := t.TempDir()
	for _, region := range []string{"us", "eu", "far"} {
		content := `{"version":4,"terraform_version":"1.6.0","serial":1,"lineage":"x","outputs":{"r":{"value":"` + region + `","type":"string"}},"resources":[]}`
		if err := os.WriteFile(filepath.Join(dir, region), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	from := func(region string) map[string]string {
		return map[string]string{"us.tf": stubUSWith("data.terraform_remote_state.r.outputs.r"),
			"l.tf": "data \"terraform_remote_state\" \"r\" {\n  backend = \"local\"\n  config  = { path = \"" + filepath.Join(dir, region) + "\" }\n}\n"}
	}
	f, p := newPlaceFixture(t, from("us"))
	p.will("eu", "empty")
	p.will("us", "empty")
	f.branch("eu", from("eu"))
	rep := f.ok(f.apply(f.options("eu")), "create stub_object.p")
	if !slices.ContainsFunc(rep.Footprint, func(k report.Key) bool { return k.Key == "*" }) {
		t.Errorf("%+v", rep.Footprint)
	}
	f.run(f.repo, "git", "merge", "-q", "eu")
	f.land(LandOptions{TxID: rep.Transaction.ID})
	f.merge(from("far"))
	f.stays(f.compare(), f.raw())
}

// The first run of all. The oldest transaction was applied again on a newer
// base, which had the new settings, and the registry has that one alone.
func TestEarlierOfARetryOnANewerBase(t *testing.T) {
	f, p := newSettingsFixture(t, stubUSWith("local.r"), map[string]string{"l.tf": "locals { r = \"us\" }\n"})
	p.will("q", "fails")
	f.branch("q", map[string]string{"q.tf": stubObject("q", ""), "w.tf": "resource \"terraform_data\" \"w\" {}\n"})
	id := f.apply(f.options("q")).Transaction.ID
	if f.status(id) != registry.Partial {
		t.Fatalf("%s", f.status(id))
	}
	f.merge(map[string]string{"l.tf": "locals { r = \"far\" }\n"})
	reg, _, err := f.c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	first := reg.Txs[0].BaseSHA
	reg.Txs[0].BaseSHA = f.sha("main") // what a retry writes there
	l := &lookBack{from: applications{c: f.c, repo: f.repo, rootDir: "."}, base: f.sha("main"), tree: "now", reg: reg, seq: 9}
	l.remember()
	trees, _, known, all, err := l.earlier(ctx, "stub_object.p")
	if want := strings.TrimSpace(f.run(f.repo, "git", "rev-parse", first+"^{tree}")); err != nil || !known || !all || !slices.Contains(trees, want) {
		t.Errorf("%q, %t, %t, %v; want %s among them", trees, known, all, err, want)
	}
}

// Drift that has nothing to do with the settings of a provider is repaired,
// whatever else was applied since the last run.
func TestReconcileRepairsOrdinaryDrift(t *testing.T) {
	const object = `{"resource": {"stub_object": {"p": {"name": "p", "provider": "stub.us"}}}}`
	twice := strings.Replace(pluginTF, "    stub =", "    acme = { source = \"example.invalid/test/stub\" }\n    stub =", 1)
	for name, files := range map[string]map[string]string{
		"a file in JSON":                   {"x.tf.json": `{"locals": {"x": "${path.module}"}}`},
		"the resource in JSON":             {"p.tf": "", "p.tf.json": object},
		"two names in an unrelated module": {"m.tf": moduleM(""), "m/m.tf": twice},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newPlaceFixture(t, files)
			f.moveOn("one")
			if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
				t.Fatal(err)
			}
			f.repaired(f.compare())
		})
	}
}

// A pull request brought a module with its own provider block. Its base has
// nothing of it, and the object is gone.
func TestReconcileAfterAModuleCame(t *testing.T) {
	module := func(region string) map[string]string {
		return map[string]string{"m.tf": moduleM(""), "m/m.tf": pluginTF + "provider \"stub\" { region = \"" + region + "\" }\n" + stubObject("n", "")}
	}
	start := func(t *testing.T) (*applyFixture, plugin, string) {
		f, p := newPlaceFixture(t, nil)
		f.branch("m", module("us"))
		id := f.ok(f.apply(f.options("m")), "create module.m.stub_object.n").Transaction.ID
		f.run(f.repo, "git", "merge", "-q", "--squash", "m")
		f.run(f.repo, "git", "commit", "-q", "-m", "squash")
		f.run(f.root, f.bin, "init")
		return f, p, id
	}
	t.Run("and is gone", func(t *testing.T) {
		f, p, id := start(t)
		f.land(LandOptions{TxID: id})
		f.merge(map[string]string{"doc.md": "x"})
		if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("n")[0])); err != nil {
			t.Fatal(err)
		}
		if rep := f.compare(); rep.Reconciliation.Repaired != 1 || strings.Contains(f.raw(), `"n-`) {
			t.Errorf("%+v", rep.Findings)
		}
	})
	// The commit is gone, and the module had another region when it landed: that
	// commit does not stand for what was applied.
	t.Run("and its commit is gone", func(t *testing.T) {
		f, p, id := start(t)
		f.prune("m")
		f.merge(module("far"))
		f.land(LandOptions{TxID: id})
		f.c = withoutMerged{f.c}
		if rep := f.compare(); rep.Reconciliation.Repaired != 0 || !strings.Contains(f.raw(), p.objects("n")[0]) {
			t.Errorf("%+v; %s", rep.Findings, f.raw())
		}
	})
}

// The file that a provider reads is chosen by a function, which is not followed. A
// change of a file that it can be is one of the settings, and then of the whole
// state, and no other change is.
func TestPlanWithAFileThatNobodyKnows(t *testing.T) {
	f, _ := newSettingsFixture(t, stubUSWith(`file("${path.module}/env/${sort(["prod"])[0]}")`), map[string]string{"env/prod": "us"})
	whole := func(files map[string]string, name string) bool {
		f.branch(name, files)
		rep := must(Plan(ctx, f.options(name).PlanOptions))
		return slices.ContainsFunc(rep.Footprint, func(k report.Key) bool { return k.Key == "*" })
	}
	if !whole(map[string]string{"env/prod": "far"}, "file") {
		t.Error("a change of a file does not hold the whole state")
	}
	if whole(map[string]string{"x.tf": "resource \"terraform_data\" \"x\" {}\n", "env/README.md": "x", "app/x.py": "x"}, "other") {
		t.Error("a change of something else holds it")
	}
}

// The file of the workspace that is used counts, and that of another does not.
func TestPlanWithAFileForTheWorkspace(t *testing.T) {
	f, _ := newSettingsFixture(t, stubUSWith(`file("env/${terraform.workspace}")`), map[string]string{"env/prod": "us", "env/default": "us"})
	f.run(f.root, f.bin, "workspace", "new", "prod")
	for name, want := range map[string]bool{"prod": true, "default": false} {
		f.branch(name, map[string]string{"env/" + name: "far"})
		rep := must(Plan(ctx, f.options(name).PlanOptions))
		if got := slices.ContainsFunc(rep.Footprint, func(k report.Key) bool { return k.Key == "*" }); got != want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

// ordinary are providers as many repositories have them, whose settings no
// change here touches: with a file for the workspace, with credentials outside of
// the repository or without any, and with a data source that waits for a module.
func ordinary(t *testing.T) map[string]map[string]string {
	dir := t.TempDir()
	key, remote := filepath.Join(dir, "key.json"), filepath.Join(dir, "net.tfstate")
	for name, content := range map[string]string{key: "us",
		remote: `{"version":4,"terraform_version":"1.6.0","serial":1,"lineage":"x","outputs":{"r":{"value":"us","type":"string"}},"resources":[]}`} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return map[string]map[string]string{
		"a file for the workspace": {"us.tf": stubUSWith(`yamldecode(file("env/${terraform.workspace}.yaml")).r`), "env/default.yaml": "r: us\n"},
		"credentials":              {"us.tf": stubUSWith("file(var.x)"), "x.tf": "variable \"x\" { default = \"" + key + "\" }\n"},
		"no credentials":           {"us.tf": stubUSWith(`var.x == null ? "us" : file(var.x)`), "x.tf": "variable \"x\" { default = null }\n"},
		"a remote state": {"us.tf": stubUSWith("data.terraform_remote_state.r.outputs.r"),
			"x.tf": "data \"terraform_remote_state\" \"r\" {\n  backend    = \"local\"\n  config     = { path = \"" + remote + "\" }\n  depends_on = [terraform_data.w]\n}\n"},
	}
}

// Two changes that have nothing to do with each other go side by side.
func TestPlanWithOrdinaryProviders(t *testing.T) {
	for name, files := range ordinary(t) {
		t.Run(name, func(t *testing.T) {
			files["w.tf"] = "resource \"terraform_data\" \"w\" { input = 1 }\n"
			f, _ := newSettingsFixture(t, files["us.tf"], files)
			f.branch("one", map[string]string{"w.tf": "resource \"terraform_data\" \"w\" { input = 2 }\n", "app/one.py": "1", "README.md": "1"})
			f.branch("two", map[string]string{"two.tf": "resource \"terraform_data\" \"two\" {}\n", "app/two.py": "2"})
			f.ok(f.apply(f.options("one")), "update terraform_data.w")
			f.ok(f.apply(f.options("two")), "create terraform_data.two")
		})
	}
}

// With the same providers, reconcile takes out what somebody deleted: after many
// commits, a squash with others between, and another change under way.
func TestReconcileWithOrdinaryProviders(t *testing.T) {
	for name, files := range ordinary(t) {
		t.Run(name, func(t *testing.T) {
			files["w.tf"], files["q.tf"] = "resource \"terraform_data\" \"w\" {}\n", stubObject("q", inUS)
			f, p := newPlaceFixture(t, files)
			gone := func(object string) {
				id := p.objects(object)[0]
				if err := os.Remove(filepath.Join(p.dir, "objects", id)); err != nil {
					t.Fatal(err)
				}
				if rep := f.compare(); rep.Reconciliation.Repaired != 1 || strings.Contains(f.raw(), id) {
					t.Errorf("%s: %+v", object, rep.Findings)
				}
			}
			f.branch("q", map[string]string{"q.tf": renamed(stubObject("q", inUS), "q", "q2")})
			f.branch("v", map[string]string{"v.tf": "resource \"terraform_data\" \"v\" {}\n"})
			id := f.apply(f.options("q")).Transaction.ID
			for i := range maxBetween + 5 {
				f.merge(map[string]string{fmt.Sprintf("app%d.py", i): "x"})
			}
			f.run(f.repo, "git", "merge", "-q", "--squash", "q")
			f.run(f.repo, "git", "commit", "-q", "-m", "squash")
			f.prune("q")
			f.land(LandOptions{TxID: id})
			f.ok(f.apply(f.options("v")), "create terraform_data.v")
			gone("q")
			gone("p")
		})
	}
}

// Which tree stands for a commit that is gone: none where the settings were
// another in between, on whatever way, and none where the landing says nothing.
func TestWhatStandsForACommit(t *testing.T) {
	region := func(r string) map[string]string { return map[string]string{"l.tf": "locals { r = \"" + r + "\" }\n"} }
	other := map[string]string{"n.tf": "resource \"terraform_data\" \"n\" {}\n"}
	for name, tt := range map[string]struct {
		do   func(f *applyFixture)
		want bool
	}{
		"nothing between":  {func(*applyFixture) {}, false},
		"another resource": {func(f *applyFixture) { f.merge(other) }, true},
		"there and back":   {func(f *applyFixture) { f.merge(region("eu")); f.merge(region("us")) }, false},
		"many of other files": {func(f *applyFixture) {
			for i := range maxBetween + 5 {
				f.merge(map[string]string{fmt.Sprintf("app%d.py", i): "x"})
			}
		}, true},
		"many of the configuration": {func(f *applyFixture) {
			for i := range maxBetween + 1 {
				f.merge(map[string]string{fmt.Sprintf("n%d.tf", i): "# x\n"})
			}
		}, false},
		"there and back in a branch": {func(f *applyFixture) {
			f.run(f.repo, "git", "checkout", "-q", "-b", "side")
			f.commit(region("eu"))
			f.commit(region("us"))
			f.run(f.repo, "git", "checkout", "-q", "main")
			f.merge(other)
			f.run(f.repo, "git", "merge", "-q", "--no-ff", "--no-edit", "side")
		}, false},
		"a file that can be read": {func(f *applyFixture) { f.merge(map[string]string{"env/a": "x"}) }, false},
		"there and back in a branch that is cut off": {func(f *applyFixture) {
			f.run(f.repo, "git", "checkout", "-q", "-b", "side")
			f.commit(region("eu"))
			f.commit(region("us"))
			cut := f.sha("side")
			f.run(f.repo, "git", "checkout", "-q", "main")
			f.run(f.repo, "git", "merge", "-q", "--no-ff", "--no-edit", "side")
			if err := os.WriteFile(filepath.Join(f.repo, ".git", "shallow"), []byte(cut+"\n"), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}, false},
		"a branch from before the base": {func(f *applyFixture) {
			f.run(f.repo, "git", "checkout", "-q", "-b", "side", "main~1")
			f.commit(map[string]string{"app.py": "x"}) // it has the region of that time
			f.run(f.repo, "git", "checkout", "-q", "main")
			f.run(f.repo, "git", "merge", "-q", "--no-ff", "--no-edit", "side")
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newSettingsFixture(t, stubUSWith("local.r"), region("eu"))
			f.merge(map[string]string{"l.tf": region("us")["l.tf"], "z.tf": "provider \"stub\" {\n  alias  = \"z\"\n  region = file(\"env/${terraform_data.z.id}\")\n}\n"})
			base := f.sha("main")
			tt.do(f)
			landed := f.sha("main")
			l := &lookBack{from: applications{c: f.c, repo: f.repo, rootDir: ".", tmp: t.TempDir(), binary: "/no/engine"}, base: landed}
			l.remember()
			tree, ok := l.stands(ctx, base, "", landed)
			if want := strings.TrimSpace(f.run(f.repo, "git", "rev-parse", landed+"^{tree}")); ok != tt.want || ok && tree != want {
				t.Errorf("%q, %t; want %t", tree, ok, tt.want)
			}
		})
	}
}

// An apply says which tree it applied, and a version that does not know the
// field reads the rest of the event.
func TestApprovalHasTheTreeThatWasApplied(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("x", map[string]string{"x.tf": "resource \"terraform_data\" \"x\" {}\n"})
	f.merge(map[string]string{"doc.md": "x"})
	id := f.ok(f.apply(f.options("x")), "create terraform_data.x").Transaction.ID
	got := f.approvalsOf(id)[0]
	merged, err := mergedTree(ctx, f.repo, got.Base, got.Head)
	if err != nil || got.Merged != merged || got.Merged == got.Tree {
		t.Errorf("%+v, %v; want %s", got, err, merged)
	}
	var older struct {
		Epoch                int64
		By, Base, Head, Tree string
		Inputs               []string
	}
	value, err := json.Marshal(got)
	if err != nil || json.Unmarshal(value, &older) != nil || older.Head != got.Head || older.Tree != got.Tree || older.Inputs == nil {
		t.Errorf("%s: %+v, %v", value, older, err)
	}
}

// Code that ran while objects were read, such as an external program of an
// earlier commit, puts a link to another state in the place of the private one.
// That one has no resource: read, it would say that the object is gone.
func TestReconcileReadsAStateInItsOwnPlace(t *testing.T) {
	linked := func(t *testing.T, f *applyFixture) string {
		forged := filepath.Join(t.TempDir(), "state")
		if err := os.WriteFile(forged, []byte(`{"version":4,"terraform_version":"1.6.0","serial":99,"lineage":"x","outputs":{},"resources":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		bin := filepath.Join(t.TempDir(), "engine")
		script := "#!/bin/sh\n'" + f.bin + "' \"$@\"\nstatus=$?\ncase \"$*\" in\n*-refresh-only*) rm -f terraform.tfstate; ln -s '" + forged + "' terraform.tfstate;;\nesac\nexit $status\n"
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		return bin
	}
	t.Run("of an earlier configuration", func(t *testing.T) {
		f, _ := newPlaceFixture(t, nil)
		f.merge(map[string]string{"l.tf": "locals { r = \"far\" }\n"})
		f.stays(f.reconcile(ReconcileOptions{Engine: linked(t, f)}), f.raw())
	})
	t.Run("of the repair", func(t *testing.T) {
		f, p := newPlaceFixture(t, nil)
		p.will("us", "named")
		before := f.raw()
		_, err := Reconcile(ctx, ReconcileOptions{Dir: f.root, Base: "main", Coordinator: f.c, Engine: linked(t, f)})
		if err == nil || !strings.Contains(err.Error(), "not a regular file in its own place") || f.raw() != before {
			t.Errorf("%v; %s", err, f.raw())
		}
	})
}
