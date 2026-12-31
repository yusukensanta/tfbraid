package tx

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// Recover makes the checkout of the commit that a transaction applied as a
// plan makes one, and the last step of that is the read of its backend
// configuration (staging.stage). A commit whose block cannot be read is
// refused there as a commit with a name of the private workspace is: before
// the transaction is taken over, with the error that says that recover has
// done nothing and what a person does.
//
// The engine of this test answers "version" and nothing else, so the test
// runs without a real one: a recover that went on past the checkout would
// fail in another way, at the first thing that it asks of the engine.
func TestRecoverRefusesAChangeWhoseBackendCannotBeRead(t *testing.T) {
	repo := gitRepo(t, `
echo 'resource "terraform_data" "a" {}' > main.tf; git add -A; git commit -q -m base
git checkout -q -b unread; printf 'terraform {\n backend "local" {\n  path = local.nowhere\n }\n}\n' > backend.tf; git add -A; git commit -q -m unread
git checkout -q main`)
	sha := func(ref string) string { return gitScript(t, repo, "git rev-parse "+ref) }
	bin := filepath.Join(t.TempDir(), "engine")
	asked := filepath.Join(t.TempDir(), "asked")
	script := "#!/bin/sh\necho \"$1\" >> '" + asked + "'\ncase \"$1\" in\nversion) echo 'Terraform v1.6.6' ;;\n*) exit 1 ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })

	// A transaction that was applying the commit when its job died, as the
	// registry has it once the lease has run out.
	const id = "T1"
	before, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		reg, _, err := registry.Reserve(reg, registry.Tx{
			ID: id, Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "test"}, SnapshotSeq: reg.Seq,
			BaseSHA: sha("main"), HeadSHA: sha("unread"),
			Claims: []footprint.Claim{claim("w", "addr:terraform_data.a")},
		}, false, time.Now(), registry.DefaultOptions())
		if err != nil {
			return reg, err
		}
		if reg, err = registry.Advance(reg, id, 1, registry.Applying, time.Now(), registry.DefaultOptions()); err != nil {
			return reg, err
		}
		return registry.Expire(reg, time.Now().Add(time.Hour)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	tx, _ := before.Find(id)
	if tx.Status != registry.Quarantined {
		t.Fatalf("the transaction is %s before recover", tx.Status)
	}
	events, err := c.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	var log strings.Builder
	rep, err := Recover(ctx, RecoverOptions{
		Dir: repo, Engine: bin, Coordinator: c, TxID: id, Log: &log, Now: func() time.Time { return time.Now().Add(time.Hour) },
	})
	if err == nil {
		t.Fatalf("recover went on: %+v", rep)
	}
	for _, part := range []string{"cannot be made a private workspace", "a file from which tfbraid cannot read where the state is kept",
		"Recover has done nothing", "the transaction stays QUARANTINED", "tfbraid recover -show " + id, "tfbraid recover -release " + id} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("the error does not say %q: %v", part, err)
		}
	}
	// The file is named by the key of the finding, and by the error only
	// where it is not part of a report.
	if len(rep.Findings) != 1 || rep.Findings[0].Code != "UNSUPPORTED" || !rep.Findings[0].Blocking ||
		len(rep.Findings[0].Keys) != 1 || rep.Findings[0].Keys[0].Key != "cfg:file:backend.tf" {
		t.Errorf("findings: %+v", rep.Findings)
	}
	if len(rep.Findings) == 1 {
		next := rep.Findings[0].NextActions
		if len(next) != 1 || next[0].Action != "ask_human" || !slices.Equal(next[0].Command, []string{"tfbraid", "recover", "-show", id}) {
			t.Errorf("next actions: %+v", next)
		}
		if strings.Contains(rep.Findings[0].Message, "backend.tf") {
			t.Errorf("the message names the file: %s", rep.Findings[0].Message)
		}
	}
	if strings.Contains(errtext.Public(err), "backend.tf") || !strings.Contains(err.Error(), "backend.tf") {
		t.Errorf("the file in the error: public %q, whole %q", errtext.Public(err), err)
	}

	// Nothing was taken over, written, or asked of the engine but its version.
	reg, _, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if now, _ := reg.Find(id); now.Epoch != tx.Epoch || now.Status != registry.Quarantined {
		t.Errorf("the transaction was taken over: epoch %d, was %d; %s", now.Epoch, tx.Epoch, now.Status)
	}
	if after, err := c.Events(ctx, id); err != nil || len(after) != len(events) {
		t.Errorf("recover wrote %d events (%v)", len(after)-len(events), err)
	}
	said, err := os.ReadFile(asked)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(said)); slices.ContainsFunc(got, func(command string) bool { return command != "version" }) || len(got) == 0 {
		t.Errorf("the engine was asked %v, want its version alone", got)
	}
	if out := gitScript(t, repo, "git status --porcelain --ignored"); out != "" {
		t.Errorf("recover left files in the work tree:\n%s", out)
	}
}
