package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
	t.Setenv("TF_CLI_ARGS_plan", "-var=n=9007199254740993")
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
	t.Run("invalid configuration", func(t *testing.T) {
		write(config + `resource "terraform_data" "c" { input = nope.x }`)
		err := d.Plan(ctx, filepath.Join(t.TempDir(), "plan"), PlanOptions{})
		var failed *Error
		if !errors.As(err, &failed) || len(failed.Diagnostics) != 1 || failed.Diagnostics[0].Range == nil || failed.Output != "" {
			t.Errorf("err = %v", err)
		}
	})
}
