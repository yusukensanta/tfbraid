//go:build unix

package tx

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// A retried transaction creates again an object that its first attempt
// created and that was deleted outside since, and dies while that creation is
// under way. The shared state still has the entry of the object that is gone.
// Recover must not take that entry for the object of the creation: reading
// again finds it gone, the creation that began has no end, and the address is
// in doubt. Otherwise nothing is looked for, and the next retry creates
// blindly beside whatever the killed creation left.
func TestRecoverDoesNotSettleACreationByAnObjectThatIsGone(t *testing.T) {
	f := newApplyFixture(t)
	dir := t.TempDir()
	gate, ready, gone := filepath.Join(dir, "gate"), filepath.Join(dir, "ready"), filepath.Join(dir, "gone")
	f.branch("pr", map[string]string{"new.tf": `resource "terraform_data" "ok" {
  input = "ok1"
  provisioner "local-exec" {
    command = "while [ ! -e '` + gate + `' ]; do sleep 0.1; done"
  }
}
`, "e.tf": `resource "terraform_data" "e" {
  count = 0
  input = "e0"
  depends_on = [terraform_data.ok]
  provisioner "local-exec" {
    when    = destroy
    command = "test -e '` + ready + `'"
  }
}
`, "out.tf": `output "both" { value = terraform_data.d.output }
`})
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	first := f.apply(f.options("pr"))
	if first.Transaction == nil || first.Transaction.Status != "PARTIAL" {
		t.Fatalf("first attempt: %+v %+v", first, first.Findings)
	}
	id := first.Transaction.ID
	firstID := f.attribute("ok", "id")

	// The object of ok is deleted outside: every command that reads real
	// objects finds it gone.
	real := f.bin
	script := "#!/bin/sh\ncase \" $* \" in\n*' -refresh=true '*|*' -refresh-only '*) if [ -e '" + gone + "' ]; then '" + real + "' state rm terraform_data.ok >/dev/null 2>&1; fi ;;\nesac\nexec '" + real + "' \"$@\"\n"
	f.bin = filepath.Join(dir, "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{gone, ready} {
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	os.Remove(gate)

	// The retry plans ok as a create, and is killed when its creation began.
	f.killedAt(crashRun{Op: "apply", Point: "apply:apply_start:create", Head: "pr", PR: "o/r#pr"})

	var log strings.Builder
	rep, err := Recover(ctx, RecoverOptions{
		Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Log: &log, Now: func() time.Time { return time.Now().Add(10 * time.Minute) },
	})
	if err != nil {
		t.Fatalf("recover: %v\n%s", err, log.String())
	}
	doubt := false
	for _, fd := range rep.Findings {
		if fd.Code == "IN_DOUBT" && slices.Contains(fd.Addresses, "terraform_data.ok") {
			doubt = true
		}
	}
	if !doubt || f.status(id) != registry.Quarantined || f.recorded(id)["ok"].Outcome != "in_doubt" {
		t.Fatalf("recover took the creation for settled: result %s, transaction %s, in doubt %t, recorded %+v, state [%s]\n%s",
			rep.Result, f.status(id), doubt, f.recorded(id)["ok"], f.state(), log.String())
	}
	// The entry of the object that is gone is out of the state, and no apply
	// of the pull request goes on until a person has looked.
	if got := f.attribute("ok", "id"); got == firstID {
		t.Errorf("the state still has the object that is gone: %s", got)
	}
	if again, err := Apply(ctx, f.options("pr")); err != nil || again.Result != report.Blocked {
		t.Errorf("an apply beside the transaction in doubt: %+v, %v", again, err)
	}
}
