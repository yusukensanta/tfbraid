//go:build !windows

package action

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/yusukensanta/tfbraid/internal/isolate"
)

// notForAll are the inputs that not every command takes and that are refused
// with another one, by their variable, with a value that asks for something.
var notForAll = map[string]string{
	"INPUT_ISOLATE": "true", "INPUT_ISOLATE_ENV": "SOME_NAME", "INPUT_ISOLATE_FILE": "/opt/some", "INPUT_ISOLATE_CREDENTIALS": "true",
	"INPUT_ACCEPT_LOSS": "terraform_data.a",
}

// newInputs is the first step of the action, as action.yml starts it when no
// input is given.
func newInputs(t *testing.T, command string) *action {
	a := newAction(t, command)
	a.script = "inputs.sh"
	for name := range notForAll {
		a.env[name] = ""
	}
	a.env["INPUT_ISOLATE"], a.env["INPUT_ISOLATE_CREDENTIALS"] = "false", "false"
	return a
}

// An input that is given with a command that it is not for is refused, for
// every command, and never ignored.
func TestInputsAreRefusedWithAnotherCommand(t *testing.T) {
	for _, command := range []string{"plan", "apply", "land", "status", "reconcile", "export", "comment", "approval", "", "Plan", "plan "} {
		if out, code := newInputs(t, command).run(); code != 0 || out != "" {
			t.Errorf("%q without such an input: exit %d\n%s", command, code, out)
		}
		for name, value := range notForAll {
			for _, value := range []string{value, "\n " + value + "\n"} {
				if value[0] == '\n' && strings.Contains(value, "true") {
					continue // one word, and not a list
				}
				a := newInputs(t, command)
				a.env[name] = value
				out, code := a.run()
				input := strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(name, "INPUT_")), "_", "-")
				if command == "plan" || command == "apply" && name == "INPUT_ACCEPT_LOSS" {
					if code != 0 || out != "" {
						t.Errorf("%s with %s: exit %d\n%s", command, input, code, out)
					}
				} else if code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::"+input+" is for ") {
					t.Errorf("%q with %s: exit %d\n%s", command, input, code, out)
				}
			}
		}
	}
}

// Whoever writes something else than "true" may have meant it: a plan without
// isolation is not the answer.
func TestInputsTakeTrueAndFalseOnly(t *testing.T) {
	for _, name := range []string{"INPUT_ISOLATE", "INPUT_ISOLATE_CREDENTIALS"} {
		for _, value := range []string{"", "True", "TRUE", "yes", "1", " true", "true\n", "true\nfalse"} {
			a := newInputs(t, "plan")
			a.env[name] = value
			if out, code := a.run(); code != 1 || !strings.Contains(out, ` must be "true" or "false"`) || strings.Count(out, "\n") != 1 {
				t.Errorf("%s=%q: exit %d\n%s", name, value, code, out)
			}
		}
	}
}

// isolate-env takes names. A value there is likely to be a secret, and is not
// printed; nor is a line that the runner would take for a command.
func TestInputsTakeNoValueOfAVariable(t *testing.T) {
	for _, value := range []string{"API=of-the-job", "GOOD\nAPI=of-the-job", "of-the-job", "::warning::of-the-job", "$(echo of-the-job)", "A B", "9A", "A*", "-isolate"} {
		a := newInputs(t, "plan")
		a.env["INPUT_ISOLATE"], a.env["INPUT_ISOLATE_ENV"] = "true", value
		if out, code := a.run(); code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::isolate-env takes the names") ||
			strings.Contains(out, "of-the-job") || strings.Count(out, "\n") != 1 {
			t.Errorf("%q: exit %d\n%s", value, code, out)
		}
	}
	a := newInputs(t, "plan")
	a.env["INPUT_ISOLATE"], a.env["INPUT_ISOLATE_ENV"] = "true", "\n  GOOD_1\r\n\n_also\n"
	if out, code := a.run(); code != 0 || out != "" {
		t.Errorf("exit %d\n%s", code, out)
	}
}

// stub puts a script in place of tfbraid, which notes each argument on a line
// of its own and ends with the code.
func (a *action) stub(code int) {
	a.t.Helper()
	script := strings.Replace(fakeTfbraid, `printf '%s\n' "$*"`, `printf '<%s>\n' "$@"`, 1)
	script = strings.Replace(script, `cat "$FAKE/report"`, fmt.Sprintf(`cat "$FAKE/report"; exit %d`, code), 1)
	if err := os.WriteFile(filepath.Join(a.fake, "tfbraid"), []byte(script), 0o700); err != nil {
		a.t.Fatal(err)
	}
}

// What the inputs have reaches tfbraid as one argument for each line, whatever
// is in it, and none of it is run or printed.
func TestRunPassesTheInputsOfIsolate(t *testing.T) {
	a := newAction(t, "plan")
	a.stub(0)
	made := filepath.Join(a.fake, "made")
	for name, value := range map[string]string{
		"INPUT_ISOLATE": "true", "INPUT_ISOLATE_CREDENTIALS": "true", "INPUT_ISOLATE_ENV": "ONE\n\n  TWO  \n",
		"INPUT_ISOLATE_FILE": "/opt/with space\n/opt/$(touch " + made + ")\n/opt/`touch " + made + "`; touch " + made + "\n::warning::/opt/*",
		"INPUT_ACCEPT_LOSS":  "aws_s3_bucket.logs[\"a b\"]\n-auto-approve\r\n",
	} {
		a.env[name] = value
	}
	out, code := a.run()
	if code != 0 || strings.Contains(out, "::warning::") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	args := strings.Split(strings.TrimSpace(a.read("args")), "\n")
	want := []string{
		"<-accept-loss>", `<aws_s3_bucket.logs["a b"]>`, "<-accept-loss>", "<-auto-approve>",
		"<-isolate>", "<-isolate-env>", "<ONE>", "<-isolate-env>", "<TWO>",
		"<-isolate-file>", "</opt/with space>", "<-isolate-file>", "</opt/$(touch " + made + ")>",
		"<-isolate-file>", "</opt/`touch " + made + "`; touch " + made + ">", "<-isolate-file>", "<::warning::/opt/*>",
		"<-isolate-credentials>",
	}
	if at := slices.Index(args, "<-accept-loss>"); at < 0 || len(args) < at+len(want) || !slices.Equal(args[at:at+len(want)], want) {
		t.Errorf("the arguments: %q", args)
	}
	if _, err := os.Stat(made); err == nil {
		t.Error("an input was run as code")
	}
}

// A loss is accepted only where a person named it in the input: not because
// the report of tfbraid, or a comment, has the option.
func TestRunAcceptsNoLossByItself(t *testing.T) {
	for _, command := range []string{"plan", "apply"} {
		for _, given := range []string{"", "terraform_data.a"} {
			a := newAction(t, command)
			a.stub(0)
			a.env["INPUT_AUTO_APPROVE"], a.env["INPUT_ACCEPT_LOSS"] = "true", given
			forged := `"apply_command": ["tfbraid", "apply", "-accept-loss", "terraform_data.forged"], "result": "ok"`
			a.report(`{"schema_version": "1", "command": "` + command + `", ` + forged + `}`)
			a.comments([3]string{"1", "github-actions[bot]", "tfbraid apply -accept-loss terraform_data.forged"})
			for range 2 { // the second finds the files of the first
				if out, code := a.run(); code != 0 {
					t.Fatalf("exit %d\n%s", code, out)
				}
			}
			args := a.read("args")
			want := 0
			if given != "" {
				want = 2
			}
			if strings.Contains(args, "forged") || strings.Count(args, "<-accept-loss>\n<terraform_data.a>\n") != want || strings.Count(args, "-accept-loss") != want {
				t.Errorf("%s with %q, the arguments:\n%s", command, given, args)
			}
			if strings.Contains(args, "-isolate") {
				t.Errorf("isolation that nobody asked for:\n%s", args)
			}
		}
	}
}

// Where the machine does not allow it, the step fails, tfbraid was started
// once and with -isolate, and the message says what is missing.
func TestRunSaysWhatIsolationNeeds(t *testing.T) {
	const setting = "sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0"
	for name, tt := range map[string]struct {
		isolate, err string
		want         bool
	}{
		"not allowed":      {"true", isolate.ErrNamespaces.Error() + ". The step that failed: x", true},
		"not Linux":        {"true", isolate.ErrSystem.Error(), false},
		"something else":   {"true", "tofu init: exit status 1", false},
		"not asked for it": {"false", isolate.ErrNamespaces.Error(), false},
	} {
		a := newAction(t, "plan")
		a.stub(1)
		a.env["INPUT_ISOLATE"], a.env["INPUT_FAIL_ON_BLOCKED"] = tt.isolate, "false"
		a.report(`{"schema_version": "1", "command": "plan", "result": "error", "error": "` + strings.ReplaceAll(tt.err, `"`, `\"`) + `"}`)
		out, code := a.run()
		if code != 1 || strings.Contains(out, setting) != tt.want {
			t.Errorf("%s: exit %d\n%s", name, code, out)
		}
		// ubuntu-latest was 26.04 when it was seen to need the setting.
		if strings.Contains(out, "On Ubuntu 24.04 and later a step of the workflow") != tt.want {
			t.Errorf("%s: it does not say where the setting is needed:\n%s", name, out)
		}
		args := a.read("args")
		if strings.Count(args, "<plan>") != 1 || strings.Contains(args, "<-isolate>") != (tt.isolate == "true") {
			t.Errorf("%s: the arguments:\n%s", name, args)
		}
	}
}

// The line for a blocked result names what blocks. A code that is none, as
// code of the change could write one, is not printed.
func TestRunNamesWhatBlocks(t *testing.T) {
	const general = "tfbraid: blocked: another transaction is in the way, or the base branch is behind; see the report\n"
	for findings, want := range map[string]string{
		`[{"code": "STATE_DRIFT", "blocking": true}]`: "tfbraid: blocked by STATE_DRIFT; see the report",
		`[{"code": "WRITE_WRITE", "blocking": true}, {"code": "OPAQUE_EFFECT", "blocking": false}, {"code": "STALE_BASE", "blocking": true}, {"code": "WRITE_WRITE", "blocking": true}]`: "tfbraid: blocked by STALE_BASE, WRITE_WRITE; see the report",
		`[]`: general,
		`[{"code": "STATE_DRIFT\n::warning::x", "blocking": true}]`:                                                 general,
		`[{"code": "STATE_DRIFT", "blocking": true}, {"code": "::warning::x", "blocking": true}]`:                   general,
		`[{"code": {"a": 1}, "blocking": true}]`:                                                                    general,
		`"::warning::x"`:                                                                                            general,
		`[{"code": "STATE_DRIFT", "blocking": true, "message": "::warning::x", "addresses": ["terraform_data.a"]}]`: "tfbraid: blocked by STATE_DRIFT; see the report",
	} {
		a := newAction(t, "plan")
		a.stub(3)
		a.report(`{"schema_version": "1", "command": "plan", "result": "blocked", "findings": ` + findings + `}`)
		out, code := a.run()
		if code != 0 || !strings.Contains(out, want) || strings.Contains(out, "::warning::") || strings.Contains(out, "terraform_data") ||
			want != general && strings.Contains(out, "another transaction") {
			t.Errorf("%s: exit %d\n%s", findings, code, out)
		}
	}
}

// The step that looks at the inputs is the first, runs for every command, and
// has each of them; the step that runs tfbraid has them as well. Credentials
// have no input: they are variables of the job.
func TestActionLooksAtTheInputsFirst(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var action struct {
		Inputs map[string]struct{ Default *string }
		Runs   struct {
			Steps []struct {
				ID, If, Run string
				Env         map[string]string
				Continue    any `yaml:"continue-on-error"`
			}
		}
	}
	if err := yaml.Unmarshal(data, &action); err != nil {
		t.Fatal(err)
	}
	first := action.Runs.Steps[0]
	if first.ID != "inputs" || first.If != "" || first.Continue != nil || first.Run != `"$GITHUB_ACTION_PATH/action/inputs.sh"` || first.Env["INPUT_COMMAND"] != "${{ inputs.command }}" {
		t.Errorf("the first step: %+v", first)
	}
	if len(first.Env) != len(notForAll)+1 {
		t.Errorf("the first step has the variables %v", first.Env)
	}
	run := action.Runs.Steps[slices.IndexFunc(action.Runs.Steps, func(s struct {
		ID, If, Run string
		Env         map[string]string
		Continue    any `yaml:"continue-on-error"`
	}) bool {
		return s.ID == "run"
	})]
	for name := range notForAll {
		input := strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(name, "INPUT_")), "_", "-")
		want := "${{ inputs." + input + " }}"
		if first.Env[name] != want || run.Env[name] != want {
			t.Errorf("%s is %q in the first step and %q where tfbraid runs, want %q", name, first.Env[name], run.Env[name], want)
		}
		off := ""
		if input == "isolate" || input == "isolate-credentials" {
			off = "false"
		}
		if d := action.Inputs[input].Default; d == nil || *d != off {
			t.Errorf("the default of %s is not %q", input, off)
		}
	}
	for _, step := range action.Runs.Steps {
		if strings.Contains(step.Run, "${{") {
			t.Errorf("the step %q has an expression in its script, which would be run as code", step.ID)
		}
		for name := range step.Env {
			if strings.HasPrefix(name, "TFBRAID_ISOLATED_") {
				t.Errorf("the step %q sets %s: the credentials are those of the environment", step.ID, name)
			}
		}
	}
	for name := range action.Inputs {
		if strings.Contains(name, "aws") || strings.Contains(name, "secret") || strings.Contains(name, "access-key") {
			t.Errorf("the input %s: credentials never come through an input", name)
		}
	}
}
