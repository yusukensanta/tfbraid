package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

func TestModeCommand(t *testing.T) {
	plainEnvironment(t)
	t.Setenv("GITHUB_ACTOR", "")
	t.Setenv("USER", "alice")
	repo := gitRepository(t, `
printf 'terraform {\n  backend "local" {}\n}\n' > main.tf
echo .terraform > .gitignore && git add -A && git commit -q -m base`)
	path := filepath.Join(t.TempDir(), "log.db")
	where := aLog(t, path)
	strict := func() {
		t.Helper()
		c, err := sqlite.Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := coord.Update(t.Context(), c, func(reg registry.Registry) (registry.Registry, error) {
			return registry.SwitchMode(reg, registry.ModeChange{
				To: registry.Strict, At: time.Now(), Actor: registry.Actor{Kind: "system", Name: "tfbraid reconcile"}, Drift: &registry.DriftCount{Landed: 100, Drifted: 1},
			})
		}); err != nil {
			t.Fatal(err)
		}
	}
	mode := func(want int, args ...string) (stdout, stderr string) {
		t.Helper()
		code, stdout, stderr := runCommand(t, append([]string{args[0], "-dir", repo, "-coordinator", where}, args[1:]...)...)
		if code != want {
			t.Fatalf("%v: exit code %d, want %d\n%s%s", args, code, want, stdout, stderr)
		}
		return stdout, stderr
	}
	strict()
	// Who is logged in is not taken for who decides.
	const required = "-actor is required, as -actor human:name: only a person switches strict mode off: the actor has to be human:name"
	if _, stderr := mode(exitError, "mode", "aggressive", "-reason", "x"); !strings.Contains(stderr, required) {
		t.Error(stderr)
	}
	t.Setenv("GITHUB_ACTOR", "alice")
	if _, stderr := mode(exitError, "mode", "aggressive", "-reason", "x"); !strings.Contains(stderr, required) {
		t.Error(stderr)
	}
	t.Setenv("GITHUB_ACTIONS", "true")
	if out, _ := mode(exitOK, "mode"); !strings.Contains(out, "The mode is strict: strict in the coordinator, aggressive in the file") || !strings.Contains(out, "1 of 100 changes caused drift") {
		t.Error(out)
	}
	if out, _ := mode(exitOK, "status"); !strings.Contains(out, "**Note: STRICT_MODE.**") {
		t.Error(out)
	}
	if out, _ := mode(exitOK, "export"); !strings.Contains(out, `"mode": "strict"`) {
		t.Error(out)
	}
	for want, args := range map[string][]string{
		"a reason is required":       {"mode", "aggressive"},
		"without control characters": {"mode", "aggressive", "-reason", "a\nb"},
		`-actor "agent:claude": only a person switches strict mode off: the actor has to be human:name`: {"mode", "aggressive", "-reason", "x", "-actor", "agent:claude"},
		`-actor "system:ci": only a person switches strict mode off: the actor has to be human:name`:    {"mode", "aggressive", "-reason", "x", "-actor", "system:ci"},
		`-actor "alice": only a person switches strict mode off: the actor has to be human:name`:        {"mode", "aggressive", "-reason", "x", "-actor", "alice"},
		`mode "strict": only "aggressive"`: {"mode", "strict", "-reason", "x"},
		"-reason is why strict mode ends":  {"mode", "-reason", "x"},
		`unexpected argument "now"`:        {"mode", "aggressive", "now", "-reason", "x"},
	} {
		if _, stderr := mode(exitError, args...); !strings.Contains(stderr, want) {
			t.Errorf("%v: %s", args, stderr)
		}
	}
	if out, _ := mode(exitOK, "mode"); !strings.Contains(out, "The mode is strict") {
		t.Errorf("a refused command switched: %s", out)
	}
	out, stderr := mode(exitOK, "mode", "aggressive", "-reason", "it was `a` script", "-json")
	var rep struct {
		Mode struct {
			Effective  string
			LastChange struct{ To, Actor, Reason string } `json:"last_change"`
		}
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil || rep.Mode.Effective != "aggressive" || rep.Mode.LastChange.Actor != "human:alice" || rep.Mode.LastChange.Reason != "it was `a` script" {
		t.Errorf("%v\n%s", err, out)
	}
	if !strings.Contains(stderr, "strict mode is off since log position") || strings.Contains(stderr, "still asks") {
		t.Error(stderr)
	}

	// The file of the base branch keeps it, whatever is stored.
	gitScript(t, repo, `mkdir .tfbraid && echo 'mode: strict' > .tfbraid/config.yaml && git add -A && git commit -q -m strict`)
	if out, stderr := mode(exitOK, "mode", "aggressive", "-reason", "x"); !strings.Contains(out, "The mode is strict: aggressive in the coordinator, strict in the file") ||
		!strings.Contains(stderr, "aggressive already") || !strings.Contains(stderr, "still asks for strict mode") {
		t.Errorf("%s%s", out, stderr)
	}
	if out, _ := mode(exitOK, "export", "-format", "prometheus"); !strings.Contains(out, "tfbraid_strict_mode 1") {
		t.Error(out)
	}
}

// A mode that cannot be read is an error of every command that asks for it.
func TestUnreadableMode(t *testing.T) {
	plainEnvironment(t)
	t.Chdir(t.TempDir())
	doc := map[string]any{
		"registry.json": map[string]any{"registry": map[string]any{"version": 4, "mode_changes": []any{map[string]string{"to": "careful"}}}},
		"probe.json":    map[string]string{},
	}
	readOnlyStore(t, "/log/scope/", doc)
	for _, command := range []string{"mode", "status", "export"} {
		if code, stdout, stderr := runCommand(t, command, "-coordinator", "s3://log/scope"); code != exitError || !strings.Contains(stderr, `the stored mode cannot be read: "careful"`) {
			t.Errorf("%s: exit code %d\n%s%s", command, code, stdout, stderr)
		}
	}
}

// Every command that reserves takes "mode: strict" from the base commit, and
// not from the change.
func TestStrictModeOfTheBaseBranch(t *testing.T) {
	engine := os.Getenv("TFBRAID_TEST_ENGINE")
	if engine == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	plainEnvironment(t)
	repo := gitRepository(t, `
echo 'resource "terraform_data" "a" { input = "0" }' > main.tf
printf '.terraform\n.terraform.lock.hcl\nterraform.tfstate*\n' > .gitignore
mkdir .tfbraid && echo 'mode: strict' > .tfbraid/config.yaml
git add -A && git commit -q -m base
git checkout -q -b pr
echo 'resource "terraform_data" "a" { input = "1" }' > main.tf
rm .tfbraid/config.yaml && git add -A && git commit -q -m change && git checkout -q main`)
	for _, args := range [][]string{{"init"}, {"apply", "-auto-approve"}} {
		cmd := exec.Command(engine, args...)
		cmd.Dir, cmd.Env = repo, append(os.Environ(), "CHECKPOINT_DISABLE=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	gitScript(t, repo, "git checkout -q pr")
	where := "sqlite:" + filepath.Join(t.TempDir(), "log.db")
	configured := func(want string, args ...string) string {
		t.Helper()
		_, stdout, stderr := runCommand(t, append(args, "-dir", repo, "-engine", engine, "-coordinator", where, "-json")...)
		var rep struct {
			Transaction struct{ ID, Status string }
			Mode        struct{ Configured string }
		}
		if err := json.Unmarshal([]byte(stdout), &rep); err != nil || rep.Mode.Configured != want {
			t.Errorf("%s: configured %q, want %q: %v\n%s%s", args[0], rep.Mode.Configured, want, err, stdout, stderr)
		}
		if args[0] == "apply" && rep.Transaction.Status != "COMMITTED" {
			t.Errorf("%s%s", stdout, stderr)
		}
		return rep.Transaction.ID
	}
	configured("strict", "plan", "-base", "main")
	id := configured("strict", "apply", "-base", "main", "-auto-approve")
	configured("strict", "rollback", id, "-base", "main", "-auto-approve")
	gitScript(t, repo, "git checkout -q main")
	configured("strict", "reconcile", "-base", "main")
}
