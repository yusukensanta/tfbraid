package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/registry"
)

// -actor is read by one rule: kind:name, with a kind that a record can have.
func TestParseActor(t *testing.T) {
	for value, want := range map[string]registry.Actor{
		"human:alice": {Kind: "human", Name: "alice"}, "agent:claude": {Kind: "agent", Name: "claude"}, "system:ci": {Kind: "system", Name: "ci"},
		"agent:a:b": {Kind: "agent", Name: "a:b"},
	} {
		if got, err := parseActor(value); err != nil || got != want {
			t.Errorf("%q: %+v, %v", value, got, err)
		}
	}
	for _, value := range []string{"", "claude", "agent:", ":claude", "bot:claude", "Agent:claude", "agent :claude", "robot:x"} {
		got, err := parseActor(value)
		if err == nil || got != (registry.Actor{}) || !strings.Contains(err.Error(), "want kind:name with kind human, agent, or system, such as agent:claude") {
			t.Errorf("%q: %+v, %v", value, got, err)
		}
	}
}

// Every command refuses what is no actor in the same words, and before it
// reads a setting or opens the coordinator: the coordinator of these runs is
// none, and that is not what they end with. Before, apply, rollback, and
// reconcile took any kind, and the registry refused it after the plan.
func TestEveryCommandRefusesAnUnknownActor(t *testing.T) {
	commands := map[string][]string{
		"apply":            {"apply", "-base", "main", "-auto-approve"},
		"rollback":         {"rollback", "tx1"},
		"reconcile":        {"reconcile"},
		"reconcile -apply": {"reconcile", "-apply", "-auto-approve"},
		"land":             {"land", "tx1"},
		"land of a pull":   {"land", "-pr", "o/r#1"},
		"recover":          {"recover", "tx1"},
		"recover -release": {"recover", "-release", "tx1"},
		"status":           {"status"},
		"mode aggressive":  {"mode", "aggressive", "-reason", "x"},
	}
	ran := func(args []string) string {
		t.Helper()
		var stdout bytes.Buffer
		var stderr lockedBuffer
		plainEnvironment(t)
		// Not in a repository: the one of tfbraid has nothing to say here.
		t.Chdir(t.TempDir())
		if code := run(context.Background(), args, &stdout, &stderr); code != exitError {
			t.Errorf("%v: exit code %d, want %d", args, code, exitError)
		}
		return stderr.String()
	}
	const noCoordinator = "want s3://bucket/prefix"
	for name, args := range commands {
		args = append(args, "-coordinator", "redis://x")
		for _, actor := range []string{"bot:claude", "claude", "agent:", ":claude"} {
			got := ran(append(args, "-actor", actor))
			want := `-actor "` + actor + `": want kind:name with kind human, agent, or system, such as agent:claude`
			if strings.HasPrefix(name, "mode") {
				want = `-actor "` + actor + `": only a person switches strict mode off: the actor has to be human:name`
			}
			if !strings.Contains(got, want) || strings.Contains(got, noCoordinator) {
				t.Errorf("%s -actor %s: %s", name, actor, got)
			}
		}
		// An actor gets as far as the coordinator, whatever kind it is of.
		// A switch of the mode is for a person alone, and says so as early,
		// in the words of the registry.
		for _, actor := range []string{"human:alice", "agent:claude", "system:ci"} {
			got := ran(append(args, "-actor", actor))
			if strings.HasPrefix(name, "mode") && actor != "human:alice" {
				if want := `-actor "` + actor + `": ` + registry.ErrNotAPerson.Error(); !strings.Contains(got, want) || strings.Contains(got, noCoordinator) {
					t.Errorf("%s -actor %s: %s", name, actor, got)
				}
				continue
			}
			if !strings.Contains(got, noCoordinator) || strings.Contains(got, "-actor") {
				t.Errorf("%s -actor %s: %s", name, actor, got)
			}
		}
	}
	// Without a switch, mode has no actor, and reads none.
	if got := ran([]string{"mode", "-coordinator", "redis://x", "-actor", "bot:claude"}); !strings.Contains(got, noCoordinator) || strings.Contains(got, "-actor") {
		t.Errorf("mode -actor bot:claude: %s", got)
	}
}
