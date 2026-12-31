package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/report"
)

// exitOfRefusal is the exit code of a command that refuses settings which a
// change can alter, or a base whose name is not clear: plan, apply, rollback,
// and reconcile end blocked, with a finding, and every other command with an
// error (DESIGN.md 13.11).
func exitOfRefusal(command string) int {
	if slices.Contains([]string{"plan", "apply", "rollback", "reconcile"}, command) {
		return report.Report{Result: report.Blocked}.ExitCode()
	}
	return exitError
}

// refusal runs a command with -json and requires the answer of a refusal with
// the given code: for plan, apply, rollback, and reconcile a report that is
// blocked, with that one finding and ask_human, and for the others a report
// with an error and no finding. No engine ran for it. It returns the finding
// and the log.
func refusal(t *testing.T, calls func() []string, code string, args ...string) (report.Finding, string) {
	t.Helper()
	var out bytes.Buffer
	var errs lockedBuffer
	before := len(calls())
	exit := run(context.Background(), append(args, "-json"), &out, &errs)
	var rep report.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("%v: %v\n%s%s", args, err, out.String(), errs.String())
	}
	if exit != exitOfRefusal(args[0]) || exit != rep.ExitCode() || len(calls()) > before || rep.Command != args[0] || rep.Transaction != nil {
		t.Errorf("%v: exit %d, and the report says %s for %s\n%s", args, exit, rep.Result, rep.Command, errs.String())
	}
	if exit == exitError {
		if rep.Result != report.Error || rep.Error == "" || len(rep.Findings) != 0 {
			t.Errorf("%v: %s", args, out.String())
		}
		return report.Finding{}, errs.String()
	}
	if rep.Result != report.Blocked || rep.Error != "" || len(rep.Findings) != 1 {
		t.Fatalf("%v: %s", args, out.String())
	}
	f := rep.Findings[0]
	if f.Code != code || !f.Blocking || len(f.NextActions) != 1 || f.NextActions[0].Action != "ask_human" {
		t.Errorf("%v: %s", args, out.String())
	}
	// A next action is an array in the JSON, for a program to read.
	if !strings.Contains(out.String(), `"next_actions": [`) {
		t.Errorf("%v: %s", args, out.String())
	}
	return f, errs.String()
}

// A change that brings a file with settings of AWS, and a base whose name is
// not clear, are answered with a finding and a next action by plan, apply,
// rollback, and reconcile: exit code 3 where it was 1. The other commands end
// with the error as before. The names are in the log, and in the key.
func TestRefusalsAreFindings(t *testing.T) {
	const tx = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	plainEnvironment(t)
	bin, calls := fakeEngines(t)
	repo := gitRepository(t, `
echo .terraform > .gitignore
echo 'resource "terraform_data" "a" {}' > main.tf
mkdir ci; printf '[default]\nregion = us-east-1\n' > ci/aws.conf
git add -A && git commit -q -m base
git checkout -q -b change
printf '[default]\nregion = eu-west-1\n' > ci/aws.conf
git commit -q -a -m change
git branch rel main && git tag rel change`)
	where := []string{"-dir", repo, "-coordinator", "sqlite:" + filepath.Join(t.TempDir(), "log.db")}
	with := func(args ...string) []string { return append(args, where...) }
	engine := []string{"-engine", filepath.Join(bin, "tofu")}

	t.Run("settings of AWS that the change brings", func(t *testing.T) {
		t.Setenv("AWS_CONFIG_FILE", filepath.Join(repo, "ci", "aws.conf"))
		for _, args := range [][]string{
			append(with("plan", "-base", "main"), engine...), append(with("apply", "-base", "main", "-auto-approve"), engine...),
			append(with("rollback", tx, "-base", "main", "-auto-approve"), engine...), append(with("reconcile", "-base", "main"), engine...),
			with("land", tx, "-base", "main"), with("recover", tx, "-base", "main"),
		} {
			f, log := refusal(t, calls, "SETTINGS_IN_REPOSITORY", args...)
			if !strings.Contains(log, "the base does not have it as it is here") || !strings.Contains(log, "the variable AWS_CONFIG_FILE") || !strings.Contains(log, "aws.conf") {
				t.Errorf("%s: the log does not name the file and what leads to it: %s", args[0], log)
			}
			if f.Code == "" {
				continue
			}
			if len(f.Keys) != 1 || f.Keys[0] != (report.Key{Key: "cfg:file:ci/aws.conf", Mode: "r"}) || strings.Contains(f.Message, "aws.conf") {
				t.Errorf("%s: %+v", args[0], f)
			}
		}
		// What is checked out is not committed: status, show, export, and mode
		// have no base but that, and end with the error.
		gitScript(t, repo, "printf '[default]\\nregion = ap-northeast-1\\n' > ci/aws.conf")
		defer gitScript(t, repo, "git checkout -q -f change")
		for _, args := range [][]string{with("status"), with("mode")} {
			if _, log := refusal(t, calls, "", args...); !strings.Contains(log, "the base does not have it as it is here") {
				t.Errorf("%s: %s", args[0], log)
			}
		}
		// show and export print no report of a command.
		for _, args := range [][]string{with("show", tx), with("export")} {
			var out bytes.Buffer
			var errs lockedBuffer
			if code := run(context.Background(), args, &out, &errs); code != exitError || out.Len() > 0 || !strings.Contains(errs.String(), "the base does not have it as it is here") {
				t.Errorf("%s: exit %d\n%s%s", args[0], code, out.String(), errs.String())
			}
		}
	})

	t.Run("a base whose name is not clear", func(t *testing.T) {
		for _, args := range [][]string{
			append(with("plan", "-base", "rel"), engine...), append(with("apply", "-base", "rel", "-auto-approve"), engine...),
			append(with("rollback", tx, "-base", "rel", "-auto-approve"), engine...), append(with("reconcile", "-base", "rel"), engine...),
			with("land", tx, "-base", "rel"), with("recover", tx, "-base", "rel"),
		} {
			f, log := refusal(t, calls, "BASE_NOT_CLEAR", args...)
			if !strings.Contains(log, `"rel" can be refs/heads/rel or refs/tags/rel, which are different commits`) {
				t.Errorf("%s: the log does not say what the name can be: %s", args[0], log)
			}
			if len(f.Keys) != 0 || strings.Contains(f.Message, "rel ") || strings.Contains(f.Message, `"rel"`) {
				t.Errorf("%s: %+v", args[0], f)
			}
		}
		// A name that is no commit is an error for every command, as it was.
		for _, command := range []string{"plan", "reconcile"} {
			var out bytes.Buffer
			var errs lockedBuffer
			if code := run(context.Background(), append(with(command, "-base", "none"), engine...), &out, &errs); code != exitError {
				t.Errorf("%s -base none: exit %d\n%s", command, code, errs.String())
			}
		}
	})

	// Without -json the answer is the comment, on standard output.
	var out bytes.Buffer
	var errs lockedBuffer
	if code := run(context.Background(), append(with("plan", "-base", "rel"), engine...), &out, &errs); code != exitOfRefusal("plan") ||
		!strings.Contains(out.String(), "**Blocked: BASE_NOT_CLEAR.**") || !strings.Contains(out.String(), "ask human") {
		t.Errorf("exit %d\n%s%s", code, out.String(), errs.String())
	}
}
