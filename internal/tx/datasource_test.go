package tx

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// waiting is a resource that waits for the data source of newDataFixture, so
// that a plan limited to the resource reads the data source, too. Its values
// do not depend on what the data source returns.
func waiting(name, input string) string {
	return `resource "terraform_data" "` + name + `" {
  input      = "` + input + `"
  depends_on = [data.terraform_remote_state.r]
}`
}

// newDataFixture is an applied configuration with a data source, for which d
// and e wait and a does not. The data source is terraform_remote_state, which
// both engines have built in, so no provider is downloaded. It reads the
// output v of another state: a file that set writes.
func newDataFixture(t *testing.T) (f *applyFixture, set func(value string)) {
	t.Helper()
	remote := filepath.Join(t.TempDir(), "remote.tfstate")
	set = func(value string) {
		t.Helper()
		doc := `{"version": 4, "terraform_version": "1.6.0", "serial": 1, "lineage": "remote",
  "outputs": {"v": {"value": "` + value + `", "type": "string"}}, "resources": []}`
		if err := os.WriteFile(remote, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	set("v0")
	fx := newFixture(t, ".", "", map[string]string{
		"data.tf": fmt.Sprintf("data \"terraform_remote_state\" \"r\" {\n  backend = \"local\"\n  config  = { path = %q }\n}", remote),
		"a.tf":    `resource "terraform_data" "a" { input = "a0" }`,
		"d.tf":    waiting("d", "d0"), "e.tf": waiting("e", "e0"),
	})
	db := filepath.Join(t.TempDir(), "log.db")
	c, err := sqlite.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	fx.branch("a", map[string]string{"a.tf": `resource "terraform_data" "a" { input = "a1" }`})
	fx.branch("d", map[string]string{"d.tf": waiting("d", "d1")})
	fx.branch("e", map[string]string{"e.tf": waiting("e", "e1")})
	return &applyFixture{fx, c, db}, set
}

// cached returns what the shared state says that the data source returned,
// "" if it has no instance of it, and the serial of the shared state.
func (f *applyFixture) cached() (value string, serial int64) {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "terraform.tfstate"))
	if err != nil {
		f.t.Fatal(err)
	}
	var st struct {
		Serial    int64
		Resources []struct {
			Mode, Type, Name string
			Instances        []struct {
				Attributes struct {
					Outputs struct{ Value struct{ V string } }
				}
			}
		}
	}
	if err := json.Unmarshal(data, &st); err != nil {
		f.t.Fatal(err)
	}
	found := 0
	for _, r := range st.Resources {
		if r.Mode == "data" && r.Type == "terraform_remote_state" && r.Name == "r" {
			for _, i := range r.Instances {
				value, found = i.Attributes.Outputs.Value.V, found+1
			}
		}
	}
	if found > 1 {
		f.t.Fatalf("the shared state has %d instances of the data source", found)
	}
	return value, st.Serial
}

// The plan of a transaction read a data source again. Its commit brings what
// the data source returned, beside the resources that were made from it
// (DESIGN.md 13.7).
func TestApplyCommitsDataSourcesReadAgain(t *testing.T) {
	f, set := newDataFixture(t)
	if got, _ := f.cached(); got != "v0" {
		t.Fatalf("the data source returned %q", got)
	}
	set("v1")
	rep := f.apply(f.options("d"))
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || writes(rep) != "d update diff" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got, _ := f.cached(); got != "v1" || !strings.Contains(f.state(), "d=d1") {
		t.Errorf("the shared state has %q of the data source, and %s", got, f.state())
	}
	// A data source is no write: nothing of it is reserved or recorded.
	if recorded := f.recorded(rep.Transaction.ID); len(recorded) != 1 || recorded["d"].Outcome != "applied" {
		t.Errorf("recorded %+v", recorded)
	}
	for _, k := range rep.Footprint {
		if k.Mode == "w" && strings.Contains(k.Key, "terraform_remote_state") {
			t.Errorf("the data source is reserved for writing: %+v", k)
		}
	}
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	f.land(LandOptions{TxID: rep.Transaction.ID})

	// The plan of a is limited to a, which does not wait for the data source.
	// What the shared state has of it stays, although it is out of date.
	set("v2")
	if rep := f.apply(f.options("a")); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got, _ := f.cached(); got != "v1" || !strings.Contains(f.state(), "a=a1 d=d1") {
		t.Errorf("the shared state has %q of the data source, and %s", got, f.state())
	}
}

// Two transactions read one data source again and got different results. None
// has reserved it, so both commit, and the shared state has what the one that
// committed last read: here the older result.
func TestApplyLastCommitWinsADataSource(t *testing.T) {
	f, set := newDataFixture(t)
	set("v1")
	opt := f.options("d")
	var other report.Report
	var between string
	// While d is being applied, with v1 in its plan, e reads v2 and commits.
	opt.Coordinator = &hooked{Coordinator: f.c, onStart: func() {
		set("v2")
		var err error
		if other, err = Apply(ctx, f.options("e")); err != nil {
			t.Error(err)
		}
		between, _ = f.cached()
	}}
	rep := f.apply(opt)
	for _, rep := range []report.Report{rep, other} {
		if rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.Status != "COMMITTED" {
			t.Fatalf("%+v %+v", rep, rep.Findings)
		}
	}
	if between != "v2" {
		t.Errorf("after the commit of e the shared state had %q of the data source", between)
	}
	if got, _ := f.cached(); got != "v1" {
		t.Errorf("after the commit of d the shared state has %q of the data source", got)
	}
	if got := f.state(); !strings.Contains(got, "d=d1 e=e1") {
		t.Errorf("state: %s", got)
	}
}

// A data source alone is not worth a push: a transaction that wrote nothing
// leaves the shared state as it is, whatever its plan read.
func TestApplyPushesNoDataSourceAlone(t *testing.T) {
	f, set := newDataFixture(t)
	_, before := f.cached()
	set("v1")
	// A changed terraform block is planned as a whole, with refresh, so every
	// data source is read again. It writes no resource.
	f.branch("whole", map[string]string{"versions.tf": "terraform {\n  required_version = \">= 1.0\"\n}"})
	rep := f.apply(f.options("whole"))
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || len(rep.Writes) != 0 || !has(rep, "w", "*") {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got, serial := f.cached(); got != "v0" || serial != before {
		t.Errorf("the shared state has %q of the data source and the serial %d, was %d", got, serial, before)
	}

	// The same for a commit whose written instances are in the shared state
	// already, as after a push that got through although it reported an error.
	shared, err := engine.Open(ctx, f.bin, f.root)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := os.ReadFile(filepath.Join(f.root, "terraform.tfstate"))
	if err != nil {
		t.Fatal(err)
	}
	ours := bytes.ReplaceAll(snapshot, []byte(`"v0"`), []byte(`"v9"`))
	written := []string{"terraform_data.d"}
	if same, err := state.Same(snapshot, ours, []string{"data.terraform_remote_state.r"}); err != nil || same {
		t.Fatalf("the private state has the data source as the snapshot has it (%v)", err)
	}
	if err := commit(ctx, shared, t.TempDir(), snapshot, ours, written); err != nil {
		t.Fatal(err)
	}
	if got, serial := f.cached(); got != "v0" || serial != before {
		t.Errorf("the shared state has %q of the data source and the serial %d, was %d", got, serial, before)
	}
	// With a written instance that differs, the same data source comes along.
	ours = bytes.ReplaceAll(ours, []byte(`"d0"`), []byte(`"d9"`))
	if err := commit(ctx, shared, t.TempDir(), snapshot, ours, written); err != nil {
		t.Fatal(err)
	}
	if got, serial := f.cached(); got != "v9" || serial <= before || !strings.Contains(f.state(), "d=d9") {
		t.Errorf("the shared state has %q of the data source, the serial %d, was %d, and %s", got, serial, before, f.state())
	}
}

// Recover commits like an apply: what it read again of a data source comes
// with the instances it recovered.
func TestRecoverCommitsDataSourcesReadAgain(t *testing.T) {
	f, set := newDataFixture(t)
	f.branch("pr", map[string]string{"d.tf": waiting("d", "d1"), "new.tf": waiting("ok", "ok1")})
	set("v1")
	id := f.dies(f.options("pr"))
	if got, _ := f.cached(); got != "v0" {
		t.Fatalf("the dead process left %q of the data source in the state", got)
	}
	created := createdID(t, f.c, id, "terraform_data.ok")
	// Recover reads d again, and with it the data source that d waits for.
	set("v2")
	if _, err := f.recover(id, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := f.attribute("ok", "id"); got != created {
		t.Errorf("ok has ID %q, the created object has %q", got, created)
	}
	if got, _ := f.cached(); got != "v2" {
		t.Errorf("the shared state has %q of the data source", got)
	}
}

// The read of a data source can have to wait for a resource. If the apply of
// that resource fails, the engine leaves the state without the data source,
// and so does the commit of what did happen: the result from before is not
// kept as if it still held.
func TestApplyPartialDropsADataSourceNotRead(t *testing.T) {
	f, set := newDataFixture(t)
	const up = `resource "terraform_data" "up" {
  input = "up1"
  provisioner "local-exec" {
    command = "exit %d"
  }
}`
	data, err := os.ReadFile(filepath.Join(f.repo, "data.tf"))
	if err != nil {
		t.Fatal(err)
	}
	f.branch("bad", map[string]string{
		"up.tf":   fmt.Sprintf(up, 3),
		"data.tf": strings.Replace(string(data), "  backend =", "  depends_on = [terraform_data.up]\n  backend =", 1),
		"d.tf":    `resource "terraform_data" "d" { input = data.terraform_remote_state.r.outputs.v }`,
	})
	set("v1")
	rep := f.apply(f.options("bad"))
	if rep.Result != report.NeedsAttention || rep.Transaction.Status != "PARTIAL" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got, _ := f.cached(); got != "" || !strings.Contains(f.state(), "d=d0") {
		t.Errorf("the shared state has %q of the data source, and %s", got, f.state())
	}

	// The retry reads the data source, and commits what it returned.
	f.run(f.repo, "git", "checkout", "-q", "bad")
	f.commit(map[string]string{"up.tf": fmt.Sprintf(up, 0)})
	f.run(f.repo, "git", "checkout", "-q", "main")
	again := f.apply(f.options("bad"))
	if again.Result != report.OK || again.Transaction.ID != rep.Transaction.ID || again.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	if got, _ := f.cached(); got != "v1" || !strings.Contains(f.state(), "d=v1") {
		t.Errorf("the shared state has %q of the data source, and %s", got, f.state())
	}
}
