package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestContract runs a real engine, which TFBRAID_TEST_ENGINE names. It needs
// no network: terraform_data is built in.
func TestContract(t *testing.T) {
	binary := os.Getenv("TFBRAID_TEST_ENGINE")
	if binary == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	ctx := context.Background()
	dir := t.TempDir()
	write := func(config string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const config = `
variable "n" { type = number }
resource "terraform_data" "a" { input = var.n }
resource "terraform_data" "b" {
  for_each = toset(["x"])
  input    = 1
}
`
	write(config)
	// What users may add to a plan (DESIGN.md 13.6).
	t.Setenv("TF_CLI_ARGS_plan", "-var=n=9007199254740993 -parallelism=5 -no-color")
	d, err := Open(ctx, binary, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Log(d)
	if d.Untested() {
		t.Error("CI tests this version: update newestTested")
	}
	if err := d.Init(ctx); err != nil {
		t.Fatal(err)
	}

	addresses := func(t *testing.T, opt PlanOptions) map[string]any {
		t.Helper()
		out := filepath.Join(t.TempDir(), "plan")
		if err := d.Plan(ctx, out, opt); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(out)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() == 0 || info.Mode().Perm() != 0o600 {
			t.Errorf("plan file: %d bytes, mode %v", info.Size(), info.Mode())
		}
		plan, err := d.Show(ctx, out)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]any{}
		for _, rc := range plan.ResourceChanges {
			if !rc.Change.Actions.Create() {
				t.Errorf("%s: %v", rc.Address, rc.Change.Actions)
			}
			found[rc.Address] = rc.Change.After.(map[string]any)["input"]
		}
		return found
	}

	t.Run("full plan", func(t *testing.T) {
		got := addresses(t, PlanOptions{Refresh: true})
		if len(got) != 2 || got["terraform_data.a"] != json.Number("9007199254740993") {
			t.Errorf("got %v", got)
		}
	})
	t.Run("target", func(t *testing.T) {
		got := addresses(t, PlanOptions{Targets: []string{`terraform_data.b["x"]`}})
		if _, ok := got[`terraform_data.b["x"]`]; !ok || len(got) != 1 {
			t.Errorf("got %v", got)
		}
	})
	t.Run("apply and push", func(t *testing.T) {
		write(config + `
resource "terraform_data" "bad" {
  input = terraform_data.a.output
  provisioner "local-exec" {
    command = "exit 3"
  }
}
resource "terraform_data" "never" { input = terraform_data.bad.output }`)
		defer write(config)
		out := filepath.Join(t.TempDir(), "plan")
		if err := d.Plan(ctx, out, PlanOptions{}); err != nil {
			t.Fatal(err)
		}
		var events []string
		err := d.Apply(ctx, out, func(e ApplyEvent) {
			id := ""
			if e.IDKey == "id" && len(e.IDValue) > 10 {
				id = " with id"
			}
			events = append(events, e.Type+" "+e.Address+" "+e.Action+id)
		})
		var failed *Error
		if !errors.As(err, &failed) || len(failed.Diagnostics) == 0 {
			t.Errorf("err = %v", err)
		}
		slices.Sort(events)
		want := []string{
			"apply_complete terraform_data.a create with id", `apply_complete terraform_data.b["x"] create with id`,
			"apply_errored terraform_data.bad create", "apply_start terraform_data.a create",
			`apply_start terraform_data.b["x"] create`, "apply_start terraform_data.bad create",
		}
		if !slices.Equal(events, want) {
			t.Errorf("events = %q", events)
		}

		// What happened is in the state, the failed resource included.
		state, err := d.StatePull(ctx)
		if err != nil || !strings.Contains(string(state), "tainted") {
			t.Fatalf("state: %v\n%s", err, state)
		}
		var head struct{ Serial int }
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(state, &fields); err != nil || json.Unmarshal(state, &head) != nil {
			t.Fatal(err)
		}
		n := 0
		stateFile := func(serial int) string {
			n++ // other content each time
			fields["serial"] = json.RawMessage(fmt.Sprint(serial))
			fields["outputs"] = json.RawMessage(fmt.Sprintf(`{"n":{"value":"%d","type":"string"}}`, n))
			next, _ := json.Marshal(fields)
			file := filepath.Join(t.TempDir(), "state")
			if err := os.WriteFile(file, next, 0o600); err != nil {
				t.Fatal(err)
			}
			return file
		}
		if err := d.StatePush(ctx, stateFile(head.Serial+1)); err != nil {
			t.Errorf("push of a newer state: %v", err)
		}
		if err := d.StatePush(ctx, stateFile(head.Serial+1)); err == nil {
			t.Error("a second push with the same serial and other content was accepted")
		}
		older := stateFile(head.Serial)
		if err := d.StatePush(ctx, older); err == nil {
			t.Error("a push with an older serial was accepted")
		}

		// Why the variables of every command are checked, and not only those
		// of a plan: "state push" reads TF_CLI_ARGS_state_push, and with
		// -force in it the engine drops the check that has just refused this
		// file. The engine is asked directly, because a Dir does not run it
		// so.
		forced := exec.CommandContext(ctx, d.binary, "state", "push", older)
		forced.Dir = dir
		forced.Env = append(os.Environ(), "TF_CLI_ARGS_state_push=-force")
		if out, err := forced.CombinedOutput(); err != nil {
			t.Errorf("the engine did not take -force from TF_CLI_ARGS_state_push: %v\n%s", err, out)
		}
		err = d.With("TF_CLI_ARGS_state_push=-force").StatePush(ctx, older)
		if err == nil || !strings.Contains(err.Error(), "TF_CLI_ARGS_state_push contains -force") {
			t.Errorf("push with -force in the environment: %v", err)
		}
	})
	t.Run("import", func(t *testing.T) {
		write(config + `resource "terraform_data" "found" {}`)
		defer write(config)
		// An import evaluates the configuration, and the options of a plan
		// are not passed to it.
		t.Setenv("TF_CLI_ARGS_import", "-var=n=1")
		// The built-in resource has no real object: whatever ID is asked for
		// is found.
		if err := d.Import(ctx, "terraform_data.found", "some-id"); err != nil {
			t.Fatal(err)
		}
		state, err := d.StatePull(ctx)
		if err != nil || !strings.Contains(string(state), `"some-id"`) {
			t.Errorf("state: %v\n%s", err, state)
		}
		// Another failure is not taken for an object that does not exist.
		err = d.Import(ctx, "terraform_data.found", "another-id")
		var failed *Error
		if !errors.As(err, &failed) || errors.Is(err, ErrNoObject) || !strings.Contains(failed.Output, "already managed") {
			t.Errorf("import to an address that the state has: %v", err)
		}
	})
	t.Run("invalid configuration", func(t *testing.T) {
		write(config + `resource "terraform_data" "c" { input = nope.x }`)
		err := d.Plan(ctx, filepath.Join(t.TempDir(), "plan"), PlanOptions{})
		var failed *Error
		if !errors.As(err, &failed) || len(failed.Diagnostics) != 1 || failed.Diagnostics[0].Range == nil || failed.Output != "" {
			t.Errorf("err = %v", err)
		}
	})
}
