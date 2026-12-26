//go:build unix

package tx

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// diesBefore applies a branch and stops like a process that is killed before
// its engine was started.
func (f *applyFixture) diesBefore(opt ApplyOptions) (id string) {
	f.t.Helper()
	done := make(chan struct{})
	crashPoint = func(point string) {
		if point == "apply:applying" {
			runtime.Goexit()
		}
	}
	defer func() { crashPoint = nil }()
	go func() {
		defer close(done)
		Apply(ctx, opt)
	}()
	<-done
	txs := f.txs()
	if last := txs[len(txs)-1]; last.Status == registry.Applying {
		return last.ID
	}
	f.t.Fatalf("no transaction is APPLYING: %+v", txs)
	return ""
}

// The change gives a resource another provider, which does not have the
// object, and the process dies before the engine did anything. The object is
// where it was, and the state is all that knows of it.
func TestRecoverKeepsWhatAnotherProviderDoesNotFind(t *testing.T) {
	const us, eu = "provider \"stub\" {\n  alias  = \"us\"\n  region = \"us\"\n}\n", "provider \"stub\" {\n  alias  = \"eu\"\n  region = \"eu\"\n}\n"
	object := func(name, value, alias string) string {
		return "resource \"stub_object\" \"" + name + "\" {\n  name     = \"" + value + "\"\n  provider = stub." + alias + "\n}\n"
	}
	start := func(t *testing.T) (*applyFixture, plugin) {
		f, p := newProviderFixture(t)
		f.commit(map[string]string{"versions.tf": pluginTF + us + eu, "p.tf": object("p", "p", "us")})
		f.run(f.root, f.bin, "init")
		f.run(f.root, f.bin, "apply", "-auto-approve")
		f.commit(nil)
		return f, p
	}
	for name, files := range map[string]map[string]string{
		"in its place": {"p.tf": object("p", "p2", "eu")},
		"and moved":    {"p.tf": object("q", "p2", "eu") + "moved {\n  from = stub_object.p\n  to   = stub_object.q\n}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := start(t)
			p.will("eu", "empty")
			f.branch("other", files)
			before, now := f.raw(), "stub_object.p"
			if name == "and moved" {
				now = "stub_object.q"
			}
			id := f.diesBefore(f.options("other"))
			rep, err := f.recover(id, 24*time.Hour)
			// Whether the engine began to create is not known.
			if err != nil || rep.Result != report.NeedsAttention || f.status(id) != registry.Quarantined {
				t.Fatalf("%v: %+v %+v", err, rep, rep.Findings)
			}
			if f.raw() != before {
				t.Errorf("the state was written: %s", f.raw())
			}
			fd := finding(rep, "DRIFT_IN_RANGE")
			if !slices.Equal(fd.Addresses, []string{now}) || strings.Contains(fd.Message, "stub") || !slices.Equal(finding(rep, "IN_DOUBT").Addresses, []string{now}) {
				t.Errorf("%+v", rep.Findings)
			}
		})
	}
	// The engine had created the object, and the process died before the log
	// had a word of it. It is found by its name, and takes the entry's place.
	for name, files := range map[string]map[string]string{
		"created":           {"p.tf": object("p", "p2", "eu")},
		"moved and created": {"p.tf": object("q", "p2", "eu") + "moved {\n  from = stub_object.p\n  to   = stub_object.q\n}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := start(t)
			f.commit(map[string]string{policyFile: "version: 1\nrules:\n  - type: stub_object\n    natural_key: [name]\n    import_id: \"{name}\"\n"})
			p.will("eu", "empty")
			f.branch("other", files)
			id := f.diesBefore(f.options("other"))
			if err := os.WriteFile(filepath.Join(p.dir, "objects", "p2-made"), []byte("eu"), 0o600); err != nil {
				t.Fatal(err)
			}
			rep, err := f.recover(id, 24*time.Hour)
			if err != nil || rep.Result != report.OK || f.status(id) != registry.Committed || finding(rep, "DRIFT_IN_RANGE").Code != "" {
				t.Fatalf("%v: %+v %+v", err, rep, rep.Findings)
			}
			if now := f.raw(); !strings.Contains(now, "p2-made") || strings.Contains(now, p.objects("p")[0]) {
				t.Errorf("the state: %s", now)
			}
		})
	}
	// The engine ended before it came to the resource, and the journal says so.
	t.Run("not begun", func(t *testing.T) {
		f, p := start(t)
		f.commit(map[string]string{"q.tf": object("q", "q", "us")})
		f.run(f.root, f.bin, "apply", "-auto-approve")
		p.will("eu", "empty")
		p.will("first", "fails")
		f.branch("other", map[string]string{"q.tf": object("q", "first", "us"),
			"p.tf": strings.Replace(object("p", "p2", "eu"), "}\n", "  depends_on = [stub_object.q]\n}\n", 1)})
		before := f.raw()
		id := f.dies(f.options("other"))
		rep, err := f.recover(id, 24*time.Hour)
		if err != nil || f.status(id) != registry.Partial || f.raw() != before || !slices.Equal(finding(rep, "DRIFT_IN_RANGE").Addresses, []string{"stub_object.p"}) {
			t.Fatalf("%v: %+v %+v; %s", err, rep, rep.Findings, f.raw())
		}
		if w := f.recorded(id)["stub_object.p"]; w.Outcome != "not_started" || w.AfterDigest != w.BeforeDigest {
			t.Errorf("the record: %+v", w)
		}
		// The retry does what the plan said.
		p.wont("first", "fails")
		if rep := f.apply(f.options("other")); rep.Result != report.OK || rep.Transaction.ID != id || len(p.objects("p2")) != 1 || len(p.objects("p")) != 1 {
			t.Errorf("%+v %+v; %v %v", rep, rep.Findings, p.objects("p"), p.objects("p2"))
		}
	})
	// With the provider that the state names, an object that is not found is
	// gone.
	t.Run("the same provider", func(t *testing.T) {
		f, p := start(t)
		f.branch("other", map[string]string{"p.tf": object("p", "p2", "us")})
		id := f.diesBefore(f.options("other"))
		if err := os.Remove(filepath.Join(p.dir, "objects", p.objects("p")[0])); err != nil {
			t.Fatal(err)
		}
		if rep, err := f.recover(id, 24*time.Hour); err != nil || f.hasP() || finding(rep, "DRIFT_IN_RANGE").Code != "" {
			t.Errorf("%v: %+v %+v", err, rep, rep.Findings)
		}
	})
}
