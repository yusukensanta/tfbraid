package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"regexp"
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

// The logins that the tests of the action use, and names that are no login:
// the default is made of whatever the variable has, by one rule.
var logins = map[string]string{
	"someone":             "human:someone",
	"dependabot[bot]":     "agent:dependabot[bot]",
	"github-actions[bot]": "agent:github-actions[bot]",
	"merger[bot]":         "agent:merger[bot]",
	"my-app[bot]":         "agent:my-app[bot]",
	"[bot]":               "agent:[bot]",
	// Only the end of the login says that it is a bot.
	"[bot]someone":    "human:[bot]someone",
	"some[bot]one":    "human:some[bot]one",
	"someone[BOT]":    "human:someone[BOT]",
	"someone[bot] ":   "human:someone[bot] ",
	"someone bot":     "human:someone bot",
	"bot":             "human:bot",
	"agent:x":         "human:agent:x",
	"human:x[bot]":    "agent:human:x[bot]",
	"a b[bot]":        "agent:a b[bot]",
	"-actor":          "human:-actor",
	"x\ny[bot]":       "agent:x\ny[bot]",
	"*":               "human:*",
	"ü[bot]":          "agent:ü[bot]",
	"$(id)[bot]":      "agent:$(id)[bot]",
	"someone\n":       "human:someone\n",
	"someone[bot]\n":  "human:someone[bot]\n",
	"\"quoted\"[bot]": "agent:\"quoted\"[bot]",
}

func TestDefaultActor(t *testing.T) {
	env := func(vars map[string]string) func(string) string {
		return func(name string) string { return vars[name] }
	}
	for login, want := range logins {
		for _, actions := range []string{"true", ""} {
			// Who is logged in does not count beside a login.
			if got := defaultActor(env(map[string]string{"GITHUB_ACTOR": login, "USER": "runner[bot]", "GITHUB_ACTIONS": actions})); got != want {
				t.Errorf("GITHUB_ACTOR=%q: %q, want %q", login, got, want)
			}
		}
		// What it makes is an actor as -actor takes one, of that kind.
		if got, err := parseActor(want); err != nil || got.Kind+":"+got.Name != want {
			t.Errorf("%q: %+v, %v", want, got, err)
		}
	}
	for want, vars := range map[string]map[string]string{
		"human:alice":   {"USER": "alice"},
		"human:unknown": {},
		// A name of the machine ends as it likes: only a login is a bot.
		"human:svc[bot]": {"USER": "svc[bot]"},
	} {
		if got := defaultActor(env(vars)); got != want {
			t.Errorf("%v: %q, want %q", vars, got, want)
		}
		// On a runner, who is logged in is the runner.
		vars["GITHUB_ACTIONS"] = "true"
		if got := defaultActor(env(vars)); got != "human:unknown" {
			t.Errorf("%v: %q, want human:unknown", vars, got)
		}
	}
}

// The option has that default in every command that records who ran it: an
// apply that a bot started gets as far as the coordinator as an agent.
func TestTheDefaultOfActor(t *testing.T) {
	plainEnvironment(t)
	t.Setenv("USER", "alice")
	for login, want := range map[string]string{"": "human:alice", "someone": "human:someone", "dependabot[bot]": "agent:dependabot[bot]"} {
		t.Setenv("GITHUB_ACTOR", login)
		for _, name := range []string{"apply", "land", "recover", "rollback", "reconcile"} {
			var stdout, stderr bytes.Buffer
			if code := run(context.Background(), []string{name, "-help"}, &stdout, &stderr); code != exitOK || !strings.Contains(stderr.String(), `(default "`+want+`")`) {
				t.Errorf("GITHUB_ACTOR=%q: %s -help: exit code %d, default not %s:\n%s", login, name, code, want, stderr.String())
			}
		}
	}
}

// A bot that starts "mode aggressive" in GitHub Actions is no default for
// it: an agent does not switch, and the error says what to give.
func TestModeHasNoDefaultForABot(t *testing.T) {
	plainEnvironment(t)
	t.Chdir(t.TempDir())
	t.Setenv("GITHUB_ACTIONS", "true")
	const noCoordinator = "want s3://bucket/prefix"
	for login, person := range map[string]bool{"someone": true, "dependabot[bot]": false, "github-actions[bot]": false, "[bot]": false, "": false} {
		t.Setenv("GITHUB_ACTOR", login)
		code, _, stderr := runCommand(t, "mode", "aggressive", "-reason", "x", "-coordinator", "redis://x")
		required := strings.Contains(stderr, "-actor is required, as -actor human:name: only a person switches strict mode off: the actor has to be human:name")
		if code != exitError || required == person || strings.Contains(stderr, noCoordinator) != person {
			t.Errorf("GITHUB_ACTOR=%q: exit code %d\n%s", login, code, stderr)
		}
		// Said, a person switches whoever started the workflow.
		if code, _, stderr := runCommand(t, "mode", "aggressive", "-reason", "x", "-coordinator", "redis://x", "-actor", "human:alice"); code != exitError || !strings.Contains(stderr, noCoordinator) {
			t.Errorf("GITHUB_ACTOR=%q with -actor: exit code %d\n%s", login, code, stderr)
		}
	}
}

// The action names who started the workflow by a rule of its own, in its
// script, and passes -actor always: the tfbraid of a job can be older than
// the default of the binary, and would record a bot as a person. So the rule
// is written twice, and both make the same actor of the same login. A script
// without the rule fails here, and is not passed over: then a job with an
// older tfbraid has lost what the script said for it.
func TestTheActionNamesTheActorAlike(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	script, err := os.ReadFile("../../action/run.sh")
	if err != nil {
		t.Fatal(err)
	}
	rule := regexp.MustCompile(`(?ms)^add_actor\(\) \{\n.*?^\}\n`).Find(script)
	if rule == nil || !bytes.Contains(rule, []byte("GITHUB_ACTOR")) || !bytes.Contains(rule, []byte("\n  args+=(-actor \"$actor\")\n}\n")) {
		t.Fatalf("action/run.sh has no rule of its own for who started the workflow, or does not always pass -actor:\n%s", rule)
	}
	// Printed with a mark behind it: a line break at the end of a name counts.
	program := string(rule) + `INPUT_ACTOR=""; args=(); add_actor; printf '%s|' "${args[@]}"`
	for login, want := range logins {
		cmd := exec.Command(bash, "-c", program)
		cmd.Env = []string{"GITHUB_ACTOR=" + login, "GITHUB_ACTIONS=true", "USER=runner"}
		out, err := cmd.Output()
		if got := string(out); err != nil || got != "-actor|"+want+"|" {
			t.Errorf("GITHUB_ACTOR=%q: the script says %q, and the binary %q: %v", login, got, want, err)
		}
	}
	// Without a login, too.
	for _, env := range [][]string{{"GITHUB_ACTIONS=true", "USER=runner"}, {"GITHUB_ACTOR=", "GITHUB_ACTIONS=true", "USER=runner"}} {
		cmd := exec.Command(bash, "-c", program)
		cmd.Env = env
		out, err := cmd.Output()
		want := defaultActor(func(name string) string {
			return map[string]string{"GITHUB_ACTIONS": "true", "USER": "runner"}[name]
		})
		if got := string(out); err != nil || got != "-actor|"+want+"|" {
			t.Errorf("no login: the script says %q, and the binary %q: %v", got, want, err)
		}
	}
}
