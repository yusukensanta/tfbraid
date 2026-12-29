//go:build !windows

package action

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/yusukensanta/tfbraid/internal/registry"
)

// rolledBackTx is the transaction that a test of command rollback undoes, and
// theRollback the transaction that the rollback itself is.
const (
	rolledBackTx = someTransaction
	theRollback  = "01KD4N7C3W5X8Y0Z2A4B6D8F9G"
)

// planned is the report of a rollback that is planned and waits for its
// approval, as tfbraid answers without -digest, with exit code 3.
const planned = `{"schema_version": "1", "command": "rollback", "result": "blocked",
	"transaction": {"id": "` + theRollback + `", "kind": "rollback", "status": "PLANNED", "plan_digest": "` + approvedDigest + `"},
	"rollback": {"reverts": "` + rolledBackTx + `"},
	"findings": [{"code": "PLAN_CHANGED", "blocking": true}]}`

// refused is the report of a rollback that tfbraid refuses: there is no
// transaction, and so no digest.
const refused = `{"schema_version": "1", "command": "rollback", "result": "blocked",
	"rollback": {"reverts": "` + rolledBackTx + `"}, "findings": [{"code": "DEPENDENT_TX", "blocking": true}]}`

const waits = "tfbraid: the rollback is planned, and nothing is reserved or applied: it waits for its approval."

// A rollback without a digest is tfbraid rollback with the transaction, the
// directory, the coordinator, and who asks, and nothing that approves. tfbraid
// plans and answers blocked: the step does not fail for that, and the digest,
// the result, the report, and the summary are there for whoever approves.
func TestRunRollbackPlansWithoutADigest(t *testing.T) {
	a := newAction(t, "rollback")
	a.stub(3)
	a.report(planned)
	// What a job could give as well: a pull request, and a token.
	a.env["INPUT_PR"], a.env["PR_NUMBER"] = "o/r#7", "7"
	out, code := a.run()
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	want := []string{
		"rollback", "-coordinator", "s3://bucket/prefix", "-dir", a.dir, "-actor", "human:someone", rolledBackTx,
		"-json", "-markdown", filepath.Join(a.fake, "tfbraid-rollback-comment.md"),
	}
	if got := a.arguments(); !slices.Equal(got, want) {
		t.Errorf("tfbraid was started with\n%q\nwant\n%q", got, want)
	}
	if got, want := ended(out), "tfbraid rollback: ended with exit code 3, result blocked, transaction "+theRollback+" PLANNED, findings PLAN_CHANGED"; !slices.Equal(got, []string{want}) {
		t.Errorf("the log says %q, want %q\n%s", got, want, out)
	}
	if strings.Count(out, waits) != 1 || strings.Contains(out, "blocked by") {
		t.Errorf("the log does not say that the rollback waits for its approval:\n%s", out)
	}
	if summary := a.read("summary"); summary != "### tfbraid\n" {
		t.Errorf("the summary of the run: %q", summary)
	}
	outputs := a.read("output")
	for _, line := range []string{
		"result=blocked\n", "exit-code=3\n", "transaction=" + theRollback + "\n", "digest=" + approvedDigest + "\n", "commit=\n",
		"report=" + filepath.Join(a.fake, "tfbraid-rollback-report.json") + "\n", "comment-file=" + filepath.Join(a.fake, "tfbraid-rollback-comment.md") + "\n",
	} {
		if !strings.Contains(outputs, line) {
			t.Errorf("the outputs lack %q:\n%s", line, outputs)
		}
	}
	if report, err := os.ReadFile(filepath.Join(a.fake, "tfbraid-rollback-report.json")); err != nil || !strings.Contains(string(report), `"command": "rollback"`) {
		t.Errorf("the report: %v\n%s", err, report)
	}
	if calls := a.read("gh"); calls != "" || strings.Contains(out, "comment") {
		t.Errorf("a rollback writes no comment: %q\n%s", calls, out)
	}
	if strings.Contains(out, "warning") || strings.Contains(out, "::error") || strings.Contains(out, rolledBackTx) {
		t.Errorf("a warning, an error, or the ID that was given:\n%s", out)
	}
}

// With the digest of that plan, the rollback is tfbraid rollback -digest, and
// tfbraid applies the plan if it is that one. The digest goes on as it was
// given, and how long to queue with it.
func TestRunRollbackAppliesTheDigest(t *testing.T) {
	a := newAction(t, "rollback")
	a.stub(0)
	a.report(`{"schema_version": "1", "command": "rollback", "result": "ok",
		"transaction": {"id": "` + theRollback + `", "kind": "rollback", "status": "COMMITTED", "plan_digest": "` + approvedDigest + `"},
		"findings": [{"code": "NOT_RESTORED"}, {"code": "CONFIG_DRIFT"}]}`)
	a.env["INPUT_DIGEST"], a.env["INPUT_WAIT"], a.env["INPUT_INPUTS"] = approvedDigest, "15m", "terraform.tfvars\n  -auto-approve \n\nsecrets/\n"
	a.env["INPUT_PR"], a.env["PR_NUMBER"] = "o/r#7", "7"
	out, code := a.run()
	want := []string{
		"rollback", "-coordinator", "s3://bucket/prefix", "-dir", a.dir, "-input", "terraform.tfvars", "-input", "-auto-approve", "-input", "secrets/",
		"-actor", "human:someone", "-digest", approvedDigest, "-wait", "15m", rolledBackTx,
		"-json", "-markdown", filepath.Join(a.fake, "tfbraid-rollback-comment.md"),
	}
	if got := a.arguments(); code != 0 || !slices.Equal(got, want) {
		t.Errorf("exit %d, tfbraid was started with\n%q\nwant\n%q\n%s", code, got, want, out)
	}
	if got, want := ended(out), "tfbraid rollback: ended with exit code 0, result ok, transaction "+theRollback+" COMMITTED, findings CONFIG_DRIFT, NOT_RESTORED"; !slices.Equal(got, []string{want}) {
		t.Errorf("the log says %q, want %q\n%s", got, want, out)
	}
	outputs := a.read("output")
	for _, line := range []string{"result=ok\n", "exit-code=0\n", "transaction=" + theRollback + "\n", "digest=" + approvedDigest + "\n"} {
		if !strings.Contains(outputs, line) {
			t.Errorf("the outputs lack %q:\n%s", line, outputs)
		}
	}
	if calls := a.read("gh"); calls != "" || strings.Contains(out, "comment") || strings.Contains(out, waits) || a.read("summary") == "" {
		t.Errorf("a comment, a word about waiting, or no summary: %q\n%s", calls, out)
	}
}

// When a blocked rollback fails the step. Without a digest, the plan that
// waits for its approval is what the run was asked for, and no failure; a
// rollback that tfbraid refuses has no digest, and fails. With a digest the
// run is an apply, and every blocked answer fails, the plan that changed
// among them. The input decides for all of them where it is given, and no
// other exit code is ever taken away.
func TestRunRollbackFailsForWhatIsNoPlanToApprove(t *testing.T) {
	changed := strings.Replace(planned, approvedDigest, "sha256:"+strings.Repeat("e", 64), 1)
	for name, c := range map[string]struct {
		digest, report, input string
		exit, want            int
		says                  string
	}{
		"planned":                         {"", planned, "", 3, 0, waits},
		"planned, the input empty space":  {"", planned, " ", 3, 0, waits},
		"planned, fail-on-blocked":        {"", planned, "true", 3, 3, ""},
		"planned, not fail-on-blocked":    {"", planned, "false", 3, 0, waits},
		"refused":                         {"", refused, "", 3, 3, ""},
		"refused, fail-on-blocked":        {"", refused, "true", 3, 3, ""},
		"refused, not fail-on-blocked":    {"", refused, "false", 3, 0, "tfbraid: blocked by DEPENDENT_TX; see the report"},
		"no report":                       {"", `{}`, "", 3, 3, ""},
		"planned, and more blocks":        {"", strings.Replace(planned, `"findings": [`, `"findings": [{"code": "DEPENDENT_TX", "blocking": true}, `, 1), "", 3, 3, ""},
		"planned, with a note":            {"", strings.Replace(planned, `"findings": [`, `"findings": [{"code": "UNKNOWN_PROVIDER", "blocking": false}, `, 1), "", 3, 0, waits},
		"a digest, and nothing blocks":    {"", strings.Replace(planned, `"blocking": true`, `"blocking": false`, 1), "", 3, 3, ""},
		"planned, the result an error":    {"", strings.Replace(planned, `"result": "blocked"`, `"result": "error"`, 1), "", 3, 3, ""},
		"planned, the result ok":          {"", strings.Replace(planned, `"result": "blocked"`, `"result": "ok"`, 1), "", 3, 3, ""},
		"planned, no result":              {"", strings.Replace(planned, `"result": "blocked",`, ``, 1), "", 3, 3, ""},
		"planned, a result that is none":  {"", strings.Replace(planned, `"result": "blocked"`, `"result": ["blocked"]`, 1), "", 3, 3, ""},
		"more blocks, without a code":     {"", strings.Replace(planned, `"findings": [`, `"findings": [{"blocking": true}, `, 1), "", 3, 3, ""},
		"more blocks, the code null":      {"", strings.Replace(planned, `"findings": [`, `"findings": [{"code": null, "blocking": true}, `, 1), "", 3, 3, ""},
		"more blocks, the code a number":  {"", strings.Replace(planned, `"findings": [`, `"findings": [{"code": 7, "blocking": true}, `, 1), "", 3, 3, ""},
		"more blocks, the code a list":    {"", strings.Replace(planned, `"findings": [`, `"findings": [{"code": ["PLAN_CHANGED"], "blocking": true}, `, 1), "", 3, 3, ""},
		"only a code that is no text":     {"", strings.Replace(planned, `{"code": "PLAN_CHANGED", "blocking": true}`, `{"code": ["PLAN_CHANGED"], "blocking": true}`, 1), "", 3, 3, ""},
		"the plan asked for twice":        {"", strings.Replace(planned, `"findings": [`, `"findings": [{"code": "PLAN_CHANGED", "blocking": true}, `, 1), "", 3, 0, waits},
		"reserved, not planned":           {"", strings.Replace(planned, `"status": "PLANNED"`, `"status": "RESERVED"`, 1), "", 3, 3, ""},
		"partial, not planned":            {"", strings.Replace(planned, `"status": "PLANNED"`, `"status": "PARTIAL"`, 1), "", 3, 3, ""},
		"no status":                       {"", strings.Replace(planned, `"status": "PLANNED", `, ``, 1), "", 3, 3, ""},
		"a status in small letters":       {"", strings.Replace(planned, `"status": "PLANNED"`, `"status": "planned"`, 1), "", 3, 3, ""},
		"a digest that is none":           {"", strings.Replace(planned, approvedDigest, "sha256:xyz\\n::error::x", 1), "", 3, 3, ""},
		"another plan":                    {approvedDigest, changed, "", 3, 3, ""},
		"another plan, fail-on-blocked":   {approvedDigest, changed, "true", 3, 3, ""},
		"another plan, not failing":       {approvedDigest, changed, "false", 3, 0, "tfbraid: blocked by PLAN_CHANGED; see the report"},
		"the same plan, blocked":          {approvedDigest, planned, "", 3, 3, ""},
		"planned, an error":               {"", planned, "", 1, 1, ""},
		"planned, needs attention":        {"", planned, "false", 4, 4, ""},
		"planned, unsupported":            {"", planned, "false", 5, 5, ""},
		"applied, needs attention":        {approvedDigest, planned, "false", 4, 4, ""},
		"nothing left to do":              {"", `{"schema_version": "1", "command": "rollback", "result": "ok"}`, "", 0, 0, ""},
		"applied":                         {approvedDigest, planned, "", 0, 0, ""},
		"planned, the word in capitals":   {"", planned, "TRUE", 3, 0, waits},
		"refused, the word in capitals":   {"", refused, "TRUE", 3, 0, "tfbraid: blocked by DEPENDENT_TX; see the report"},
		"another plan, a word that is no": {approvedDigest, changed, "no", 3, 0, "tfbraid: blocked by PLAN_CHANGED; see the report"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, "rollback")
			a.stub(c.exit)
			a.report(c.report)
			a.env["INPUT_DIGEST"], a.env["INPUT_FAIL_ON_BLOCKED"] = c.digest, c.input
			out, code := a.run()
			if code != c.want || !slices.Contains(a.arguments(), rolledBackTx) || slices.Contains(a.arguments(), "-digest") != (c.digest != "") {
				t.Errorf("exit %d, want %d, arguments %q\n%s", code, c.want, a.arguments(), out)
			}
			if c.says == "" && (strings.Contains(out, waits) || strings.Contains(out, "tfbraid: blocked")) || c.says != "" && !strings.Contains(out, c.says) {
				t.Errorf("the log, which is to say %q:\n%s", c.says, out)
			}
			if strings.Contains(out, waits) != (c.says == waits) || strings.Contains(out, "::error") {
				t.Errorf("the log says that the rollback waits, or has an error:\n%s", out)
			}
			if !strings.Contains(a.read("output"), "exit-code="+strconv.Itoa(c.exit)+"\n") {
				t.Errorf("the outputs: %q", a.read("output"))
			}
		})
	}
	// The table of the inputs has the input for a rollback, so the first step
	// does not warn about it.
	for _, value := range []string{"true", "false"} {
		a := newInputs(t, "rollback")
		a.env["INPUT_FAIL_ON_BLOCKED"] = value
		if out, code := a.run(); code != 0 || out != "" {
			t.Errorf("fail-on-blocked %q with rollback: exit %d\n%s", value, code, out)
		}
	}
}

// The parts of the script that the cases above are about: a plan that waits
// is told by the result, the status, and every finding that blocks, whatever
// its code is.
func TestRunRollbackTellsThePlanByAllOfIt(t *testing.T) {
	script, err := os.ReadFile("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{
		`[ -n "$digest" ] && [ "$result" = blocked ] && [ "$status" = PLANNED ]; then`,
		`blocking=$(jq -c '[.findings[]? | select(.blocking == true) | .code] | unique' <<<"$report_json" 2>/dev/null) || blocking=""`,
		`[ "$blocking" != '["PLAN_CHANGED"]' ] || waits_for_approval=true`,
	} {
		if strings.Count(string(script), part) != 1 {
			t.Errorf("run.sh does not have %q once", part)
		}
	}
}

// writesBack is tfbraid, or what it starts, as code that writes to every
// file that the runner reads back from a step, if it is told where they are.
const writesBack = `env >"$FAKE/env"
for name in GITHUB_OUTPUT GITHUB_STEP_SUMMARY GITHUB_ENV GITHUB_PATH GITHUB_STATE; do
  file=$(printenv "$name") || continue
  echo "$name" >>"$FAKE/found"
  printf '%s\n' "digest=sha256:` + "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee" + "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee" + `" "written by the plan" >>"$file"
done
`

// A recover and a rollback run configuration before anybody approved a plan
// of it, and what the runner reads back from the step is written by the
// script alone. So tfbraid, and whatever it starts, is not told where the
// files of the runner are: code that would write to them has no path. The
// script still writes the outputs and the summary itself, once. Hardening,
// not a boundary: the test says nothing of a file that is found another way.
func TestRunRecoverAndRollbackWithholdTheFilesOfTheRunner(t *testing.T) {
	files := []string{"GITHUB_OUTPUT", "GITHUB_STEP_SUMMARY", "GITHUB_ENV", "GITHUB_PATH", "GITHUB_STATE"}
	for command, report := range map[string]string{"recover": "", "rollback": planned, "rollback with a digest": ""} {
		t.Run(command, func(t *testing.T) {
			command, withDigest := strings.CutSuffix(command, " with a digest")
			a := newAction(t, command)
			exit := 0
			if report != "" {
				a.report(report)
				exit = 3
			}
			a.stub(exit)
			script := a.read("tfbraid")
			if !strings.Contains(script, "env >\"$FAKE/env\"\n") {
				t.Fatal("the stand-in does not note its environment")
			}
			if err := os.WriteFile(filepath.Join(a.fake, "tfbraid"), []byte(strings.Replace(script, "env >\"$FAKE/env\"\n", writesBack, 1)), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, name := range files[2:] {
				a.env[name] = filepath.Join(a.fake, strings.ToLower(name))
			}
			if withDigest {
				a.env["INPUT_DIGEST"] = approvedDigest
			}
			out, code := a.run()
			if code != 0 || !slices.Contains(a.arguments(), rolledBackTx) {
				t.Fatalf("exit %d, arguments %q\n%s", code, a.arguments(), out)
			}
			env := a.read("env")
			for _, name := range files {
				if strings.Contains(env, name+"=") || strings.Contains(env, a.env[name]) {
					t.Errorf("tfbraid was started with %s", name)
				}
			}
			if found := a.read("found"); found != "" {
				t.Errorf("tfbraid found the files of %q", strings.Fields(found))
			}
			// What the job has for its providers stays, and where the report goes.
			for _, line := range []string{"AWS_SECRET_ACCESS_KEY=of-the-job\n", "TF_VAR_name=x\n", "RUNNER_TEMP=" + a.fake + "\n", "GITHUB_ACTOR=someone\n"} {
				if !strings.Contains(env, line) {
					t.Errorf("tfbraid was started without %q", line)
				}
			}
			// The script wrote the outputs and the summary, and nobody else did.
			outputs := a.read("output")
			if strings.Count(outputs, "digest=") != 1 || !strings.Contains(outputs, "digest="+approvedDigest+"\n") || !strings.Contains(outputs, "exit-code="+strconv.Itoa(exit)+"\n") {
				t.Errorf("the outputs: %q", outputs)
			}
			if summary := a.read("summary"); summary != "### tfbraid\n" {
				t.Errorf("the summary of the run: %q", summary)
			}
			for _, name := range files[2:] {
				if got := a.read(strings.ToLower(name)); got != "" {
					t.Errorf("%s was written: %q", name, got)
				}
			}
		})
	}
	// The stand-in does write where it is told a place: a plan is started as
	// before, with the variables of the step.
	a := newAction(t, "plan")
	a.stub(0)
	if err := os.WriteFile(filepath.Join(a.fake, "tfbraid"), []byte(strings.Replace(a.read("tfbraid"), "env >\"$FAKE/env\"\n", writesBack, 1)), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, code := a.run(); code != 0 || !slices.Equal(strings.Fields(a.read("found")), files[:2]) {
		t.Errorf("a plan: exit %d, the stand-in found %q\n%s", code, strings.Fields(a.read("found")), out)
	}
}

// The ID of the transaction is taken as for a recover: only in the form that
// tfbraid asks of one, as one argument, and printed nowhere.
func TestRunRollbackTakesOnlyTheIDOfATransaction(t *testing.T) {
	for name, value := range map[string]string{
		"an ID":                     rolledBackTx,
		"one letter":                "a",
		"small letters":             "01kd4m2y1f5g8h0j3k6m9p2r4s",
		"40 characters":             strings.Repeat("Z", 40),
		"41 characters":             strings.Repeat("Z", 41),
		"nothing":                   "",
		"space":                     " ",
		"the option to approve":     "-auto-approve",
		"an option with two":        "--auto-approve",
		"an option behind it":       rolledBackTx + " -auto-approve",
		"an option before it":       "-auto-approve " + rolledBackTx,
		"an option with a value":    "-accept-loss=terraform_data.a",
		"space behind it":           rolledBackTx + " ",
		"a line behind it":          rolledBackTx + "\n",
		"a second line":             rolledBackTx + "\n-auto-approve",
		"a command of the runner":   "::error::" + rolledBackTx,
		"a line with such a one":    rolledBackTx + "\n::error::x",
		"a path":                    "../" + rolledBackTx,
		"a pattern":                 "*",
		"a substitution":            "$(echo " + rolledBackTx + ")",
		"a hyphen":                  "01KD4M2Y-1F5G8H0J3K6M9P2R4S",
		"a letter with an accent":   "01KD4M2Y1F5G8H0J3K6M9P2R4é",
		"a letter of full width":    "01KD4M2Y1F5G8H0J3K6M9P2R4Ｓ",
		"a digit of another script": "٠1KD4M2Y1F5G8H0J3K6M9P2R4S",
	} {
		for _, locale := range []string{"C", "en_US.UTF-8", "tr_TR.UTF-8"} {
			a := newAction(t, "rollback")
			a.stub(0)
			a.env["INPUT_TX"], a.env["LC_ALL"], a.env["LANG"] = value, locale, locale
			out, code := a.run()
			args := a.arguments()
			if registry.ValidID(value) {
				if code != 0 || !slices.Contains(args, value) || slices.Contains(args, "-auto-approve") {
					t.Errorf("%s in %s: exit %d, arguments %q\n%s", name, locale, code, args, out)
				}
				continue
			}
			// A locale that the machine does not have gives warnings of bash.
			if code != 1 || args != nil || strings.Count(out, "::error title=tfbraid::set tx: the ID of the transaction to roll back") != 1 || strings.Count(out, "::") != 2 {
				t.Errorf("%s in %s: exit %d, arguments %q\n%s", name, locale, code, args, out)
			}
			if value != "" && value != " " && value != "*" && strings.Contains(out, strings.TrimSpace(value)) {
				t.Errorf("%s in %s: the script prints what it was given:\n%s", name, locale, out)
			}
		}
	}
}

// A digest is taken only in the form of one, which is the form that the
// script gives as an output, and reaches tfbraid as one argument behind
// -digest. Anything else ends the step before tfbraid is started, and is
// printed nowhere. Nothing at all is no digest: the run then plans.
func TestRunRollbackTakesOnlyADigest(t *testing.T) {
	// The form of the outputs and that of the input are one.
	script, err := os.ReadFile("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	const form = `'^sha256:[0-9a-f]{64}$'`
	if !strings.Contains(string(script), `matches "$digest" `+form+` || digest=""`) || !strings.Contains(string(script), `matches "$INPUT_DIGEST" `+form) {
		t.Error("run.sh does not take the digest of a rollback in the form in which it gives the output digest")
	}
	const said = "::error title=tfbraid::digest is not the digest of a plan, which is sha256: and 64 digits, and nothing was run"
	for name, value := range map[string]string{
		"a digest":                  approvedDigest,
		"nothing":                   "",
		"space":                     " ",
		"a line":                    "\n",
		"the word true":             "true",
		"the option to approve":     "-auto-approve",
		"an option behind it":       approvedDigest + " -auto-approve",
		"a line behind it":          approvedDigest + "\n",
		"a second line":             approvedDigest + "\n-auto-approve",
		"space before it":           " " + approvedDigest,
		"without the algorithm":     strings.TrimPrefix(approvedDigest, "sha256:"),
		"another algorithm":         "sha512:" + strings.TrimPrefix(approvedDigest, "sha256:"),
		"63 digits":                 approvedDigest[:len(approvedDigest)-1],
		"65 digits":                 approvedDigest + "0",
		"capital digits":            "sha256:" + strings.Repeat("A", 64),
		"the algorithm in capitals": "SHA256:" + strings.Repeat("a", 64),
		"a letter that is no digit": "sha256:" + strings.Repeat("g", 64),
		"a letter with an accent":   "sha256:" + strings.Repeat("a", 63) + "é",
		"a digit of full width":     "sha256:" + strings.Repeat("a", 63) + "１",
		"a command of the runner":   "::error::" + approvedDigest,
		"a pattern":                 "sha256:*",
		"the ID of a commit":        approvedCommit,
	} {
		for _, locale := range []string{"C", "en_US.UTF-8", "tr_TR.UTF-8"} {
			a := newAction(t, "rollback")
			a.stub(0)
			a.env["INPUT_DIGEST"], a.env["LC_ALL"], a.env["LANG"] = value, locale, locale
			out, code := a.run()
			args := a.arguments()
			i := slices.Index(args, "-digest")
			switch {
			case value == "":
				if code != 0 || i >= 0 || !slices.Contains(args, rolledBackTx) {
					t.Errorf("%s in %s: exit %d, arguments %q\n%s", name, locale, code, args, out)
				}
			case value == approvedDigest:
				if code != 0 || i < 0 || args[i+1] != value || strings.Count(strings.Join(args, "\n"), value) != 1 {
					t.Errorf("%s in %s: exit %d, arguments %q\n%s", name, locale, code, args, out)
				}
			default:
				if code != 1 || args != nil || strings.Count(out, said) != 1 || strings.Count(out, "::") != 2 {
					t.Errorf("%s in %s: exit %d, arguments %q\n%s", name, locale, code, args, out)
				}
				if given := strings.TrimSpace(value); given != "" && given != "true" && strings.Contains(out, given) {
					t.Errorf("%s in %s: the script prints what it was given:\n%s", name, locale, out)
				}
			}
			if slices.Contains(args, "-auto-approve") {
				t.Errorf("%s in %s: tfbraid was started with %q", name, locale, args)
			}
		}
	}
}

// A rollback is for one transaction, in a run started by hand or through the
// API, as a recover is: workflow_dispatch is the one event that the action
// runs it on, with a digest and without.
func TestRunRollbackNeedsAPersonToStartIt(t *testing.T) {
	events := []string{
		"workflow_dispatch", "", " ", "workflow_call", "merge_group", "schedule", "workflow_run", "issue_comment", "push", "pull_request",
		"pull_request_target", "pull_request_review", "repository_dispatch", "deployment", "deployment_status", "check_suite", "release", "dynamic",
		"Workflow_Dispatch", "WORKFLOW_DISPATCH", "workflow_dispatch ", " workflow_dispatch", "workflow_dispatch\n", "workflow_dispatch\npush",
		"push\nworkflow_dispatch", "workflow_dispatch,push", "workflow-dispatch", "workflow_dispatc", "workflow_dispatchh", "*", "workflow_*",
	}
	for _, digest := range []string{"", approvedDigest} {
		var accepted []string
		for _, event := range events {
			a := newAction(t, "rollback")
			a.stub(0)
			a.env["GITHUB_EVENT_NAME"], a.env["INPUT_DIGEST"] = event, digest
			out, code := a.run()
			if code == 0 && slices.Contains(a.arguments(), rolledBackTx) {
				accepted = append(accepted, event)
				continue
			}
			// The script refuses pull_request_target for every command, before
			// it looks at the command.
			said := "rollback is for a run started by hand or through the API"
			if event == "pull_request_target" {
				said = "tfbraid does not run on pull_request_target"
			}
			if code != 1 || a.read("args") != "" || !strings.HasPrefix(out, "::error title=tfbraid::"+said) {
				t.Errorf("on %q: exit %d, arguments %q\n%s", event, code, a.read("args"), out)
			}
		}
		if !slices.Equal(accepted, []string{"workflow_dispatch"}) {
			t.Errorf("a rollback with the digest %q runs on %q, want on workflow_dispatch and on nothing else", digest, accepted)
		}
	}
	// A run that has no name of an event at all.
	a := newAction(t, "rollback")
	delete(a.env, "GITHUB_EVENT_NAME")
	if out, code := a.run(); code != 1 || a.read("args") != "" || !strings.HasPrefix(out, "::error title=tfbraid::rollback is for a run started by hand or through the API") {
		t.Errorf("without an event: exit %d, arguments %q\n%s", code, a.read("args"), out)
	}
}

// Nothing that the action is given makes a rollback apply without the digest
// of its plan, accept a loss, keep a state, or take an engine that was not
// tested: every input set, and the variables that such an input would have.
func TestRunRollbackPassesNothingElse(t *testing.T) {
	hostile := []string{
		"ACCEPT_LOSS", "KEEP_STATE", "ALLOW_UNTESTED_ENGINE", "RELEASE", "STATE", "SHOW", "FORGET_BASE", "APPROVE", "AUTOAPPROVE", "YES", "FORCE", "LEASE", "HEAD",
	}
	for _, digest := range []string{"", approvedDigest} {
		a := newAction(t, "rollback")
		a.stub(0)
		for _, row := range inputsTable(t) {
			if row.forAll || notForAll[row.variable] != "" || slices.Contains([]string{"tx", "base", "comment-author", "working-directory", "digest", "auto-approve"}, row.name) {
				continue
			}
			a.env[row.variable] = "true"
		}
		for _, name := range hostile {
			a.env["INPUT_"+name] = "true"
		}
		// Every spelling of a yes but the one that the step refuses, below.
		a.env["INPUT_AUTO_APPROVE"], a.env["AUTO_APPROVE"], a.env["TF_CLI_ARGS"] = "TRUE", "true", ""
		a.env["INPUT_ACTOR"], a.env["INPUT_ENGINE"], a.env["INPUT_DIGEST"] = "agent:undoer", "/opt/tofu", digest
		out, code := a.run()
		want := []string{"rollback", "-coordinator", "true", "-dir", a.dir, "-engine", "/opt/tofu", "-input", "true", "-actor", "agent:undoer"}
		if digest != "" {
			want = append(want, "-digest", digest)
		}
		want = append(want, "-wait", "true", rolledBackTx, "-json", "-markdown", filepath.Join(a.fake, "tfbraid-rollback-comment.md"))
		if got := a.arguments(); code != 0 || !slices.Equal(got, want) {
			t.Errorf("with the digest %q: exit %d, tfbraid was started with\n%q\nwant\n%q\n%s", digest, code, got, want, out)
		}
		if calls := a.read("gh"); calls != "" {
			t.Errorf("a rollback writes no comment: %q", calls)
		}
	}

	// What says that whatever the plan is may be applied is refused, with a
	// digest and without, and tfbraid is not started: whoever set it expects
	// an apply. Any other value is no yes, for this command as for the others.
	for _, digest := range []string{"", approvedDigest} {
		for value, refusedHere := range map[string]bool{"true": true, "false": false, "": false, "TRUE": false, "True": false, "1": false, "yes": false, " true": false, "true\n": false, "true\nfalse": false} {
			a := newAction(t, "rollback")
			a.stub(0)
			a.env["INPUT_AUTO_APPROVE"], a.env["INPUT_DIGEST"] = value, digest
			out, code := a.run()
			args := a.arguments()
			if slices.Contains(args, "-auto-approve") {
				t.Fatalf("auto-approve %q: tfbraid was started with %q", value, args)
			}
			if refusedHere {
				if code != 1 || args != nil || !strings.HasPrefix(out, "::error title=tfbraid::a rollback from the action is approved by the digest of its plan only, and nothing was run") {
					t.Errorf("auto-approve %q, digest %q: exit %d, arguments %q\n%s", value, digest, code, args, out)
				}
			} else if code != 0 || !slices.Contains(args, rolledBackTx) {
				t.Errorf("auto-approve %q, digest %q: exit %d, arguments %q\n%s", value, digest, code, args, out)
			}
		}
	}
	// The first step refuses the input of a loss with a rollback, as with
	// every command that it is not for, and warns about auto-approve.
	for variable, value := range notForAll {
		a := newInputs(t, "rollback")
		a.env[variable] = value
		if out, code := a.run(); code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::") {
			t.Errorf("%s with rollback: exit %d\n%s", variable, code, out)
		}
	}
	a := newInputs(t, "rollback")
	a.env["INPUT_AUTO_APPROVE"] = "true"
	if out, code := a.run(); code != 0 || !strings.Contains(out, "::warning title=tfbraid::the command rollback does not use the input auto-approve") {
		t.Errorf("auto-approve with rollback, in the first step: exit %d\n%s", code, out)
	}
	for _, row := range inputsTable(t) {
		uses := slices.Contains(row.commands, "rollback")
		want := slices.Contains([]string{"command", "working-directory", "coordinator", "base", "digest", "wait", "actor", "tx", "engine", "inputs", "fail-on-blocked", "github-token"}, row.name)
		if uses != want {
			t.Errorf("action/inputs.txt: rollback uses %s: %t, want %t", row.name, uses, want)
		}
	}

	// The action has no input of such a name, and the part of the script that
	// is for a rollback has no such option: it does not use what approves an
	// apply or a repair, and names no option of tfbraid but these.
	data, err := os.ReadFile(filepath.Join("..", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var action struct{ Inputs map[string]any }
	if err := yaml.Unmarshal(data, &action); err != nil {
		t.Fatal(err)
	}
	for name := range action.Inputs {
		for _, word := range []string{"keep", "untested", "force", "lease"} {
			if strings.Contains(name, word) {
				t.Errorf("action.yml has the input %s", name)
			}
		}
	}
	script, err := os.ReadFile("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, part, found := strings.Cut(string(script), "\n  recover | rollback)\n")
	part, _, closed := strings.Cut(part, "\n    ;;\n")
	if !found || !closed {
		t.Fatal("run.sh has no part for recover and rollback")
	}
	var options []string
	for _, line := range strings.Split(part, "\n") {
		code, _, _ := strings.Cut(line, "#")
		if strings.Contains(code, "add_approval") || strings.Contains(code, "add_lines") {
			t.Errorf("run.sh has the line %q for a rollback", line)
		}
		// Not what a message says in words: only what becomes an argument.
		if strings.Contains(code, "fail \"") {
			continue
		}
		for _, m := range regexp.MustCompile(`args\+=\(([^)]*)\)`).FindAllStringSubmatch(code, -1) {
			options = append(options, strings.Fields(m[1])[0])
		}
	}
	if want := []string{"-dir", "-engine", "-base", "-digest", "-wait", `"$tx"`}; !slices.Equal(options, want) {
		t.Errorf("the part of run.sh for recover and rollback gives tfbraid %q, want %q, beside the inputs and who asks", options, want)
	}
	// One place of the script has the option that applies whatever the plan
	// is, and it is not in that part.
	if n := strings.Count(string(script), "(-auto-approve)"); n != 1 || strings.Contains(part, "(-auto-approve)") || strings.Count(string(script), "-accept-loss \"") != 1 {
		t.Errorf("run.sh has -auto-approve as an argument %d times", n)
	}
}

// A rollback applies the base branch without the change, so it takes the
// base as a landing and a recover do: the branch of origin, which is fetched,
// or the whole ID of a commit, and nothing that may be old.
func TestRunRollbackTakesTheBaseBranchAsItIsNow(t *testing.T) {
	remote := t.TempDir()
	sh(t, remote, "git init -q -b main . && git commit -q --allow-empty -m one")
	const cannot = "could not fetch the base branch from origin, and a rollback must not apply a commit of it that may be old"
	const notForm = "base is not a branch of origin in the form origin/NAME, and not the whole ID of a commit. A rollback applies the base branch as origin has it now, without the change of the transaction"
	for name, tt := range map[string]struct {
		base, before string
		want         string // what tfbraid is given, or what is said for a refusal
		fetched      bool
	}{
		"none":                   {"", "", "", false},
		"the branch of origin":   {"origin/main", "", "refs/remotes/origin/main", true},
		"the whole name":         {"refs/remotes/origin/main", "", "refs/remotes/origin/main", true},
		"the whole ID":           {"<ID>", "", "<ID>", false},
		"the bare name":          {"main", "", notForm, false},
		"a commit before it":     {"origin/main~1", "", notForm, false},
		"HEAD":                   {"HEAD", "", notForm, false},
		"a part of an ID":        {"0123456", "", notForm, false},
		"an origin out of reach": {"origin/main", "git remote set-url origin /nowhere", cannot, false},
		"origin/HEAD":            {"origin/HEAD", "", cannot, false},
	} {
		for _, digest := range []string{"", approvedDigest} {
			t.Run(name+" "+digest, func(t *testing.T) {
				a := newAction(t, "rollback")
				a.stub(0)
				dir := t.TempDir()
				sh(t, dir, "git clone -q file://"+remote+" .")
				old := sh(t, dir, "git rev-parse HEAD")
				now := sh(t, remote, "git commit -q --allow-empty -m 'for "+name+"' && git rev-parse HEAD")
				if tt.before != "" {
					sh(t, dir, tt.before)
				}
				base, want := strings.Replace(tt.base, "<ID>", old, 1), strings.Replace(tt.want, "<ID>", old, 1)
				a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_BASE"], a.env["INPUT_DIGEST"] = dir, base, digest
				out, code := a.run()
				args := a.arguments()
				if strings.Contains(want, " ") {
					if code != 1 || args != nil || !strings.Contains(out, "::error title=tfbraid::"+want) {
						t.Errorf("exit %d, arguments %q\n%s", code, args, out)
					}
				} else if i := slices.Index(args, "-base"); code != 0 || (i < 0) != (want == "") || i >= 0 && args[i+1] != want || !slices.Contains(args, rolledBackTx) {
					t.Errorf("exit %d, arguments %q\n%s", code, args, out)
				}
				if got := sh(t, dir, "git rev-parse refs/remotes/origin/main") == now; got != tt.fetched {
					t.Errorf("origin/main is as origin has it: %t, want %t\n%s", got, tt.fetched, out)
				}
			})
		}
	}
}

// A rollback takes the change of the transaction out of the base branch: a
// shallow clone does not have its commits, and the step says what to change.
func TestRunRollbackRefusesAShallowClone(t *testing.T) {
	remote := t.TempDir()
	sh(t, remote, "git init -q -b main . && git commit -q --allow-empty -m one && git commit -q --allow-empty -m two")
	a := newAction(t, "rollback")
	dir := t.TempDir()
	sh(t, dir, "git clone -q --depth 1 file://"+remote+" .")
	a.env["INPUT_WORKING_DIRECTORY"] = dir
	out, code := a.run()
	if code != 1 || a.read("args") != "" || !strings.Contains(out, "::error title=tfbraid::the checkout is shallow, so the commits of the transaction are missing: set fetch-depth: 0") {
		t.Errorf("exit %d, arguments %q\n%s", code, a.read("args"), out)
	}
}

// The binary is asked about the directory before the script runs git, for a
// rollback as for every command.
func TestRunRollbackAsksAboutTheDirectoryFirst(t *testing.T) {
	a := newAction(t, "rollback")
	a.wrapTools("git")
	out, code := a.run()
	if code != 0 || !strings.HasPrefix(a.read("checked"), "check-directory "+a.dir+"\n") || strings.Contains(a.read("checked"), "check-settings") {
		t.Errorf("exit %d, asked %q\n%s", code, a.read("checked"), out)
	}
	// A directory that a link leads out of the repository: tfbraid refuses
	// it, and the script runs no git and does not start the command.
	a = newAction(t, "rollback")
	outside := t.TempDir()
	sh(t, outside, "git init -q -b main .")
	if err := os.Symlink(outside, filepath.Join(a.dir, "module")); err != nil {
		t.Fatal(err)
	}
	a.env["INPUT_WORKING_DIRECTORY"], a.env["INPUT_DIGEST"] = filepath.Join(a.dir, "module"), approvedDigest
	out, code = a.run()
	if code != 1 || a.read("args") != "" || !strings.Contains(out, "::error title=tfbraid::working-directory cannot be used") {
		t.Errorf("exit %d, arguments %q\n%s", code, a.read("args"), out)
	}
	// Without an engine the step ends before tfbraid is started, as for an apply.
	a = newAction(t, "rollback")
	delete(a.env, "TFBRAID_ENGINE")
	a.env["PATH"] = filepath.Join(a.fake, "bin") + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin"
	if _, err := os.Stat("/usr/bin/terraform"); err == nil {
		t.Skip("an engine is installed beside the tools of the system")
	}
	if _, err := os.Stat("/usr/bin/tofu"); err == nil {
		t.Skip("an engine is installed beside the tools of the system")
	}
	if out, code := a.run(); code != 1 || a.read("args") != "" || !strings.Contains(out, "neither terraform nor tofu is installed") {
		t.Errorf("without an engine: exit %d, arguments %q\n%s", code, a.read("args"), out)
	}
}

// How a rollback ended is in the log with what it found, in the known forms
// only, and nothing that a report worded.
func TestRunRollbackSaysWhatItFound(t *testing.T) {
	transaction := func(status string) string {
		return `"transaction": {"id": "` + theRollback + `", "status": "` + status + `", "plan_digest": "` + approvedDigest + `"}`
	}
	for name, c := range map[string]struct {
		fields, result string
		code           int
		want           string
	}{
		"committed":          {transaction("COMMITTED"), "ok", 0, "result ok, transaction " + theRollback + " COMMITTED"},
		"partial":            {transaction("PARTIAL") + `, "findings": [{"code": "PARTIAL_APPLY"}]`, "needs_attention", 4, "result needs_attention, transaction " + theRollback + " PARTIAL, findings PARTIAL_APPLY"},
		"in doubt":           {transaction("QUARANTINED") + `, "findings": [{"code": "IN_DOUBT"}]`, "needs_attention", 4, "result needs_attention, transaction " + theRollback + " QUARANTINED, findings IN_DOUBT"},
		"not reversible":     {`"findings": [{"code": "NOT_REVERSIBLE", "blocking": true}]`, "unsupported", 5, "result unsupported, findings NOT_REVERSIBLE"},
		"an error":           {`"error": "transaction has ended"`, "error", 1, "result error"},
		"a code with a line": {transaction("PARTIAL") + `, "findings": [{"code": "PARTIAL_APPLY\n::error::worded"}]`, "needs_attention", 4, "result needs_attention, transaction " + theRollback + " PARTIAL"},
		"a status of words":  {`"transaction": {"id": "` + theRollback + `", "status": "worded"}`, "needs_attention", 4, "result needs_attention, transaction " + theRollback},
		"an ID of words":     {`"transaction": {"id": "worded", "status": "PARTIAL"}`, "needs_attention", 4, "result needs_attention"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, "rollback")
			a.stub(c.code)
			a.report(`{"schema_version": "1", "command": "rollback", "result": "` + c.result + `", ` + c.fields + `}`)
			a.env["INPUT_DIGEST"] = approvedDigest
			out, code := a.run()
			want := "tfbraid rollback: ended with exit code " + strconv.Itoa(c.code) + ", " + c.want
			if got := ended(out); code != c.code || !slices.Equal(got, []string{want}) || strings.Contains(out, "worded") || strings.Contains(out, "::error::") {
				t.Errorf("exit %d, the log says %q, want %q\n%s", code, got, want, out)
			}
			if !strings.Contains(a.read("output"), "exit-code="+strconv.Itoa(c.code)+"\n") || a.read("summary") == "" {
				t.Errorf("outputs %q, summary %q", a.read("output"), a.read("summary"))
			}
		})
	}
}

// The output revert-commit is the commit that the report of a rollback names
// as the base branch without the change, and only a value that is the whole
// ID of a commit becomes one: it is what a later step pushes. A rollback that
// applied the base branch as it is has none, and no other command has the
// output at all.
func TestRunRollbackGivesTheRevertCommit(t *testing.T) {
	const prefix = `{"schema_version": "1", "command": "rollback", "result": "ok", "head_sha": "` + approvedCommit + `",
		"transaction": {"id": "` + theRollback + `", "kind": "rollback", "status": "COMMITTED", "plan_digest": "` + approvedDigest + `"}`
	other := strings.Repeat("b", 40)
	for name, c := range map[string]struct{ rollback, want string }{
		"a commit":                {`{"reverts": "` + rolledBackTx + `", "revert_commit": "` + other + `"}`, other},
		"a commit of 64 digits":   {`{"revert_commit": "` + strings.Repeat("c", 64) + `"}`, strings.Repeat("c", 64)},
		"none":                    {`{"reverts": "` + rolledBackTx + `"}`, ""},
		"empty":                   {`{"revert_commit": ""}`, ""},
		"no rollback":             {`null`, ""},
		"a part of an ID":         {`{"revert_commit": "` + other[:39] + `"}`, ""},
		"too long":                {`{"revert_commit": "` + other + `b"}`, ""},
		"capital letters":         {`{"revert_commit": "` + strings.ToUpper(other) + `"}`, ""},
		"a branch":                {`{"revert_commit": "main"}`, ""},
		"a refspec":               {`{"revert_commit": "` + other + `:refs/heads/main"}`, ""},
		"an option":               {`{"revert_commit": "--force"}`, ""},
		"a second line":           {`{"revert_commit": "` + other + `\nresult=ok"}`, ""},
		"a line before it":        {`{"revert_commit": "digest=x\n` + other + `"}`, ""},
		"space behind it":         {`{"revert_commit": "` + other + ` "}`, ""},
		"a number":                {`{"revert_commit": 7}`, ""},
		"a list":                  {`{"revert_commit": ["` + other + `"]}`, ""},
		"the head of the report":  {`{}`, ""},
		"a rollback that is text": {`"` + other + `"`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAction(t, "rollback")
			a.stub(0)
			a.report(prefix + `, "rollback": ` + c.rollback + `}`)
			a.env["INPUT_DIGEST"] = approvedDigest
			out, code := a.run()
			outputs := a.read("output")
			if code != 0 || strings.Count(outputs, "revert-commit=") != 1 || !strings.Contains(outputs, "\nrevert-commit="+c.want+"\n") {
				t.Errorf("exit %d, outputs %q, want revert-commit=%s\n%s", code, outputs, c.want, out)
			}
			// The output commit is for a plan and an apply, and stays empty.
			if !strings.Contains(outputs, "\ncommit=\n") || strings.Count(outputs, "\n") != 8 {
				t.Errorf("the outputs: %q", outputs)
			}
		})
	}
	// A rollback that only plans has the commit as well: the report of the
	// plan names it.
	a := newAction(t, "rollback")
	a.stub(3)
	a.report(strings.Replace(planned, `"rollback": {`, `"rollback": {"revert_commit": "`+other+`", `, 1))
	if out, code := a.run(); code != 0 || !strings.Contains(a.read("output"), "\nrevert-commit="+other+"\n") {
		t.Errorf("a plan: exit %d, outputs %q\n%s", code, a.read("output"), out)
	}
	// No other command has the output, whatever its report says.
	for _, command := range []string{"plan", "apply", "land", "recover", "reconcile", "status"} {
		a := newAction(t, command)
		a.report(`{"schema_version": "1", "command": "` + command + `", "result": "ok", "rollback": {"revert_commit": "` + other + `"}}`)
		a.env["GITHUB_EVENT_NAME"] = "workflow_dispatch"
		if out, _ := a.run(); strings.Contains(a.read("output"), "revert") || !strings.Contains(a.read("output"), "result=") {
			t.Errorf("%s: outputs %q\n%s", command, a.read("output"), out)
		}
	}
}

// The example of docs/usage/github-actions.md for a rollback: a person starts
// it with the ID of the transaction. One job plans and gives the digest, the
// other applies that digest and no other. Both are behind the environment of
// the applies, whose reviewers approve each of them, both run where an apply
// by hand runs, and both may read the repository and take a role, and nothing
// else.
func TestRollbackExample(t *testing.T) {
	w := handExample(t, "tfbraid rollback")
	want := map[string]any{"workflow_dispatch": map[string]any{"inputs": map[string]any{
		"tx": map[string]any{"description": "ID of the transaction to undo, as tfbraid status and the report of its apply show it", "required": true},
	}}}
	if !reflect.DeepEqual(w.On, want) {
		t.Errorf("it runs on %v", w.On)
	}
	// One group for each transaction, as for a recover, and no variable for
	// the whole workflow.
	if w.RunName != "roll back transaction ${{ inputs.tx }}" || w.Concurrency != "tfbraid-rollback-${{ inputs.tx }}" || w.Env != nil {
		t.Errorf("named %q, concurrency %v, env %v", w.RunName, w.Concurrency, w.Env)
	}
	if names := slices.Sorted(maps.Keys(w.Jobs)); !slices.Equal(names, []string{"apply", "plan"}) {
		t.Fatalf("the jobs are %v", names)
	}
	plan, apply := w.Jobs["plan"], w.Jobs["apply"]
	byHand, reconcile := handExample(t, "tfbraid apply").Jobs["apply"], handExample(t, "tfbraid reconcile").Jobs["reconcile"]
	for name, job := range w.Jobs {
		// Each job says where the coordinator is, and sets nothing else: no
		// step has a variable, so no input and no secret is one.
		if !maps.Equal(job.Env, map[string]string{"TFBRAID_COORDINATOR": "s3://my-bucket/tfbraid/v1/prod"}) {
			t.Errorf("the job %s sets %v", name, job.Env)
		}
		if !maps.Equal(job.Permissions, map[string]string{"contents": "read", "id-token": "write"}) || !maps.Equal(job.Permissions, byHand.Permissions) {
			t.Errorf("the job %s may %v", name, job.Permissions)
		}
		// A runner of GitHub, which is new for every job, as for an apply by
		// hand: none that is kept, where a job leaves something for the next.
		// And no limit of time that the example of the apply does not have: a
		// job that is cancelled in an apply leaves a transaction to recover.
		if job.RunsOn != "ubuntu-latest" || job.RunsOn != byHand.RunsOn || job.Timeout != nil || job.Timeout != byHand.Timeout {
			t.Errorf("the job %s runs on %v for %v minutes, want as the apply by hand: on %v for %v", name, job.RunsOn, job.Timeout, byHand.RunsOn, byHand.Timeout)
		}
		id := map[string]string{"plan": "plan", "apply": "rollback"}[name]
		checkSequence(t, name, job.Steps, checkout, "run: terraform init", id+": "+tfbraidAction, upload)
		if len(job.Steps) != 4 {
			t.Fatalf("the steps of the job %s: %+v", name, job.Steps)
		}
		// The upload is the one step with a condition: it keeps the report
		// of a run that failed, too, and does not run where there is none.
		for n, s := range job.Steps {
			if want := map[bool]string{true: "${{ !cancelled() && steps." + id + ".outputs.report != '' }}"}[n == 3]; s.If != want || s.Env != nil || s.ContinueOnError != nil {
				t.Errorf("the job %s, step %d: if %q, env %v, continue-on-error %v", name, n, s.If, s.Env, s.ContinueOnError)
			}
		}
		// The default branch, with the history and the branches: no ref.
		if checkout := job.Steps[0]; !strings.HasPrefix(checkout.Uses, "actions/checkout@") || !maps.Equal(checkout.With, map[string]string{"fetch-depth": "0"}) {
			t.Errorf("the checkout of the job %s: %+v", name, checkout)
		}
		if job.Steps[2].Uses != ownUses || job.Steps[2].ID != id {
			t.Errorf("the job %s: the step of the action is %+v", name, job.Steps[2])
		}
		// The two artifacts of the run have names of their own, and that of
		// the plan is not the name that the plan of a pull request has.
		upload := uploadOf(id, "30")
		upload["name"] = map[string]string{"plan": "tfbraid-rollback-plan", "apply": "tfbraid-rollback"}[name]
		if with := job.Steps[3].With; !maps.Equal(with, upload) {
			t.Errorf("the upload of the job %s: %v", name, with)
		}
	}

	// The plan: behind the environment of the applies as well, and not that
	// of the landing and of reconcile, which asks nobody. It runs
	// configuration with a role of the cloud and opens the coordinator as a
	// writer. It is given no digest and nothing that approves, and its one
	// output is the digest of the step.
	if plan.Environment != "tfbraid-apply" || plan.Environment != byHand.Environment || plan.Environment == reconcile.Environment || plan.If != nil || plan.Needs != nil {
		t.Errorf("the job plan: environment %v, if %v, needs %v", plan.Environment, plan.If, plan.Needs)
	}
	if !maps.Equal(plan.Outputs, map[string]string{"digest": "${{ steps.plan.outputs.digest }}"}) {
		t.Errorf("the job plan gives %v", plan.Outputs)
	}
	if with := plan.Steps[2].With; !maps.Equal(with, map[string]string{"command": "rollback", "tx": "${{ inputs.tx }}", "base": "origin/main"}) {
		t.Errorf("the plan: %v", with)
	}

	// The apply: behind the environment of the applies, after the plan, and
	// only where the plan gave a digest. The digest is that of the job plan,
	// and no input of the workflow: nobody types what is applied.
	if apply.Environment != "tfbraid-apply" || apply.Environment != byHand.Environment || apply.Needs != "plan" || apply.If != "${{ needs.plan.outputs.digest != '' }}" || len(apply.Outputs) != 0 {
		t.Errorf("the job apply: environment %v, needs %v, if %v, outputs %v", apply.Environment, apply.Needs, apply.If, apply.Outputs)
	}
	if with := apply.Steps[2].With; !maps.Equal(with, map[string]string{
		"command": "rollback", "tx": "${{ inputs.tx }}", "base": "origin/main", "digest": "${{ needs.plan.outputs.digest }}", "wait": byHand.Steps[2].With["wait"],
	}) || with["wait"] != "15m" {
		t.Errorf("the apply: %v", with)
	}
	// Both jobs name the same transaction and the same base, and neither is
	// given what the action refuses or does not use for a rollback.
	text := exampleText(t, "tfbraid rollback")
	for _, word := range []string{"auto-approve", "accept-loss", "fail-on-blocked", "github-token", "inputs.digest", "contents: write", "pull-requests", "continue-on-error", "self-hosted", "timeout-minutes"} {
		if strings.Contains(text, word) {
			t.Errorf("the example has %q", word)
		}
	}
	if n := strings.Count(text, "inputs.tx"); n != 4 {
		t.Errorf("the example reads the input tx %d times, want in the name, in the group, and in the two steps", n)
	}
}

// The step that pushes the commit of a rollback is an option of the page, and
// no part of the example, which may only read the repository. It runs only
// where the step rollback gave a commit, takes the commit and the transaction
// as variables and never as text of the script, and pushes that commit to the
// branch that the report of the rollback names for it, without force. A
// landing with tx needs the commit in its clone, and the branch brings it.
func TestRollbackPushStep(t *testing.T) {
	page := readPage(t, examplesPage)
	_, section, found := strings.Cut(page, "\n**Option: push the commit of the rollback.**")
	section, _, _ = strings.Cut(section, "\n## ")
	_, block, opened := strings.Cut(section, "\n```yaml\n")
	block, _, closed := strings.Cut(block, "\n```\n")
	if !found || !opened || !closed {
		t.Fatalf("%s has no step that pushes the commit of a rollback", examplesPage)
	}
	var steps []workflowStep
	if err := yaml.Unmarshal([]byte(block), &steps); err != nil || len(steps) != 1 {
		t.Fatalf("the step: %v\n%s", err, block)
	}
	step := steps[0]
	if step.If != "${{ steps.rollback.outputs.revert-commit != '' }}" || step.Uses != "" || step.With != nil || step.ContinueOnError != nil || step.ID != "" {
		t.Errorf("the step: %+v", step)
	}
	if !maps.Equal(step.Env, map[string]string{"COMMIT": "${{ steps.rollback.outputs.revert-commit }}", "TX": "${{ inputs.tx }}"}) {
		t.Errorf("the step is given %v", step.Env)
	}
	if step.Run != `git push origin "$COMMIT:refs/heads/tfbraid-rollback-$TX"` || strings.Contains(step.Run, "${{") || strings.Contains(block, "force") {
		t.Errorf("the step runs %q", step.Run)
	}
	// The step of the example that it follows has that ID, and the example
	// itself has neither the step nor what it needs.
	example := exampleText(t, "tfbraid rollback")
	if handExample(t, "tfbraid rollback").Jobs["apply"].Steps[2].ID != "rollback" || strings.Contains(example, "git push") || strings.Contains(example, "revert-commit") {
		t.Errorf("the example of the rollback has the step, or no step rollback")
	}
	// The page says what the step needs and what that costs, and what the
	// landing does without it.
	for _, text := range []string{"`contents: write` in place of `contents: read`", "The price:", "may then write to the repository", "keep the branch until the rollback has landed"} {
		if !strings.Contains(strings.Join(strings.Fields(section), " "), text) {
			t.Errorf("%s does not say %q beside the step", examplesPage, text)
		}
	}

	// What it does: the commit, which is on no branch, gets to the branch of
	// origin that tfbraid names for the rollback of that transaction.
	origin, clone := t.TempDir(), t.TempDir()
	sh(t, origin, "git init -q --bare -b main .")
	commit := sh(t, clone, "git clone -q file://"+origin+` . 2>/dev/null; git commit -q --allow-empty -m base; git push -q origin HEAD:refs/heads/main
git checkout -q --detach; git commit -q --allow-empty -m 'the base branch without the change'; git rev-parse HEAD; git checkout -q main 2>/dev/null || git checkout -q -`)
	run := func(commit, tx string) (string, error) {
		cmd := exec.Command("bash", "-ec", step.Run)
		cmd.Dir = clone
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "COMMIT="+commit, "TX="+tx)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := run(commit, rolledBackTx); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := sh(t, origin, "git rev-parse refs/heads/tfbraid-rollback-"+rolledBackTx); got != commit {
		t.Errorf("the branch of origin is at %q, want the commit of the rollback, %s", got, commit)
	}
	if got, want := sh(t, origin, "git for-each-ref --format='%(refname)'"), "refs/heads/main\nrefs/heads/tfbraid-rollback-"+rolledBackTx; got != want {
		t.Errorf("origin has %q, want %q", got, want)
	}
	// The branch is the one that the binary names: the push of its report,
	// and the fetch of a landing that was refused.
	source, err := os.ReadFile(filepath.Join("..", "internal", "tx", "landcheck.go"))
	if err != nil || !strings.Contains(string(source), `return "tfbraid-rollback-" + reverts`) {
		t.Errorf("internal/tx/landcheck.go names another branch for the commit of a rollback: %v", err)
	}
	// A branch that has another commit is not overwritten.
	other := sh(t, clone, "git checkout -q --detach origin/main; git commit -q --allow-empty -m another; git rev-parse HEAD")
	if out, err := run(other, rolledBackTx); err == nil {
		t.Errorf("a branch with another commit was overwritten:\n%s", out)
	}
	if got := sh(t, origin, "git rev-parse refs/heads/tfbraid-rollback-"+rolledBackTx); got != commit {
		t.Errorf("after a second push the branch is at %q", got)
	}
}
