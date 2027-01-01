package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// plainEnvironment takes away what the commands read from the environment, so
// that a test gives the same result on a laptop and on a runner of GitHub.
func plainEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{"GITHUB_BASE_REF", "TFBRAID_COORDINATOR", "TFBRAID_ENGINE", "GITHUB_ACTIONS",
		"RUNNER_ENVIRONMENT", "TFBRAID_ALLOW_LOCAL_COORDINATOR", "TF_WORKSPACE",
		"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"} {
		t.Setenv(name, "")
	}
}

func TestRun(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		code           int
		stdout, stderr string
	}{
		{"help", []string{"--help"}, exitOK, "Usage:", ""},
		{"version", []string{"version"}, exitOK, "tfbraid ", ""},
		{"no command", nil, exitError, "", "Usage:"},
		{"unknown command", []string{"aply"}, exitError, "", `unknown command "aply"`},
		{"check-settings of nothing", []string{"check-settings"}, exitError, "", "tfbraid check-settings: want the directory"},
		{"check-directory of nothing", []string{"check-directory"}, exitError, "", "tfbraid check-directory: want the directory"},
		{"check-directory of two", []string{"check-directory", ".", "."}, exitError, "", "tfbraid check-directory: want the directory"},
		{"check-directory", []string{"check-directory", "."}, exitOK, "", ""},
		{"check-directory that is refused", []string{"check-directory", "nowhere"}, exitRefused, "", "tfbraid check-directory: "},
		{"check-settings that is refused", []string{"check-settings", "nowhere"}, exitRefused, "", "tfbraid check-settings: "},
		{"plan help", []string{"plan", "-help"}, exitOK, "", "-coordinator"},
		{"plan without base", []string{"plan"}, exitError, "", "-base is required"},
		{"plan with a stray argument", []string{"plan", "-base", "main", "now"}, exitError, "", `unexpected argument "now"`},
		{"plan with an unknown option", []string{"plan", "-target", "x"}, exitError, "", "not defined: -target"},
		{"plan with an unknown coordinator", []string{"plan", "-base", "main", "-coordinator", "redis://x"}, exitError, "", "want s3://bucket/prefix"},
		{"plan failure as JSON", []string{"plan", "-json"}, exitError, `"result": "error"`, "-base is required"},
		// No usage error any more: it plans, and here it gets as far as the coordinator.
		{"apply without approval", []string{"apply", "-base", "main"}, exitError, "", "-coordinator is required"},
		{"apply without a coordinator", []string{"apply", "-base", "main", "-auto-approve"}, exitError, "", "-coordinator is required"},
		{"apply with a bad actor", []string{"apply", "-base", "main", "-auto-approve", "-actor", "claude"}, exitError, "", "want kind:name"},
		{"land without a transaction", []string{"land"}, exitError, "", "name the transaction"},
		{"recover without a transaction", []string{"recover"}, exitError, "", "name the transaction"},
		{"status without a coordinator", []string{"status"}, exitError, "", "-coordinator is required"},
		{"apply help", []string{"apply", "-help"}, exitOK, "", "-wait"},
		{"options after the transaction", []string{"recover", "tx1", "-json", "-coordinator", "x://y"}, exitError, `"result": "error"`, "want s3://bucket/prefix"},
		{"two transactions", []string{"land", "tx1", "-skip-outputs", "tx2"}, exitError, "", `unexpected argument "tx2"`},
		{"plan with an input outside the root module", []string{"plan", "-base", "main", "-input", "../terraform.tfvars"}, exitError, "", `input "../terraform.tfvars"`},
		{"recover help", []string{"recover", "-help"}, exitOK, "", "-input"},
		{"recover help has the kept state", []string{"recover", "-help"}, exitOK, "", "-state file"},
		{"recover help has the way out of a stale base", []string{"recover", "-help"}, exitOK, "", "-forget-base"},
		{"recover -forget-base with a transaction", []string{"recover", "-forget-base", "tx1"}, exitError, "", "-forget-base is about no transaction"},
		{"recover -forget-base with -release", []string{"recover", "-forget-base", "-release"}, exitError, "", "-forget-base is about no transaction"},
		{"recover -forget-base with a kept state", []string{"recover", "-state", "x.tfstate", "-forget-base"}, exitError, "", "-forget-base is about no transaction"},
		{"recover -forget-base without a coordinator", []string{"recover", "-forget-base"}, exitError, "", "-coordinator is required"},
		{"land help has the commit to record", []string{"land", "-help"}, exitOK, "", "-base commit"},
		{"land help has the word about the apply", []string{"land", "-help"}, exitOK, "", "-unfinished"},
		{"land help has the word about the merge", []string{"land", "-help"}, exitOK, "", "-unmerged"},
		{"land help has the landing that is checked", []string{"land", "-help"}, exitOK, "", "-checked"},
		{"apply help has the place for a refused state", []string{"apply", "-help"}, exitOK, "", "-keep-state directory"},
		{"rollback help has the place for a refused state", []string{"rollback", "-help"}, exitOK, "", "-keep-state directory"},
		{"plan keeps no state", []string{"plan", "-base", "main", "-keep-state", "x"}, exitError, "", "not defined: -keep-state"},
		{"help names rollback", []string{"help"}, exitOK, "rollback   Undo what a transaction wrote", ""},
		{"rollback help", []string{"rollback", "-help"}, exitOK, "", "rollback [options] <transaction>"},
		{"rollback help has the consent to a loss", []string{"rollback", "-help"}, exitOK, "", "-accept-loss address"},
		{"rollback help has the approval", []string{"rollback", "-help"}, exitOK, "", "-digest digest"},
		{"rollback help has the approval of anything", []string{"rollback", "-help"}, exitOK, "", "-auto-approve"},
		{"rollback help has the base", []string{"rollback", "-help"}, exitOK, "", "-base commit"},
		{"rollback help has the rest", []string{"rollback", "-help"}, exitOK, "", "-wait"},
		{"rollback help has the inputs", []string{"rollback", "-help"}, exitOK, "", "-input path"},
		{"rollback help has the actor", []string{"rollback", "-help"}, exitOK, "", "-actor kind:name"},
		{"rollback help has the engine", []string{"rollback", "-help"}, exitOK, "", "-engine binary"},
		{"rollback without a transaction", []string{"rollback", "-auto-approve"}, exitError, "", "name the transaction"},
		{"rollback of two transactions", []string{"rollback", "tx1", "-accept-loss", "aws_x.y", "tx2"}, exitError, "", `unexpected argument "tx2"`},
		{"rollback without a coordinator", []string{"rollback", "tx1"}, exitError, "", "-coordinator is required"},
		{"rollback with a bad actor", []string{"rollback", "tx1", "-actor", "claude"}, exitError, "", "want kind:name"},
		{"rollback has no head", []string{"rollback", "tx1", "-head", "x"}, exitError, "", "not defined: -head"},
		{"rollback failure as JSON", []string{"rollback", "tx1", "-json", "-coordinator", "x://y"}, exitError, `"command": "rollback"`, "want s3://bucket/prefix"},
		{"apply with a short lease", []string{"apply", "-base", "main", "-auto-approve", "-lease", "10ms"}, exitError, "", "at least 1s"},
		// One parser reads every time, with days: -since, -wait, and -lease.
		{"apply with a wait and a lease in days", []string{"apply", "-base", "main", "-auto-approve", "-wait", "1d12h", "-lease", "2d"}, exitError, "", `"coordinator" in .tfbraid/config.yaml`},
		{"apply with a wait of nothing", []string{"apply", "-base", "main", "-auto-approve", "-wait", "0"}, exitError, "", `"coordinator" in .tfbraid/config.yaml`},
		{"apply with a wait below nothing", []string{"apply", "-base", "main", "-auto-approve", "-wait", "-5m"}, exitError, "", `invalid value "-5m" for flag -wait: want a time such as 28d or 72h`},
		{"apply with a wait that is no time", []string{"apply", "-base", "main", "-auto-approve", "-wait", "soon"}, exitError, "", "for flag -wait: want a time such as 28d or 72h"},
		{"apply with a lease of nothing", []string{"apply", "-base", "main", "-auto-approve", "-lease", "0d"}, exitError, "", "for flag -lease: must be more than nothing"},
		{"apply with a lease below nothing", []string{"apply", "-base", "main", "-auto-approve", "-lease", "-1h"}, exitError, "", "for flag -lease: want a time such as 28d or 72h"},
		{"apply help has the lease", []string{"apply", "-help"}, exitOK, "", "such as 5m or 1d (default 5m0s)"},
		{"rollback with a wait in days", []string{"rollback", "tx1", "-wait", "2d"}, exitError, "", "-coordinator is required"},
		{"rollback with a wait that is no time", []string{"rollback", "tx1", "-wait", "1w"}, exitError, "", "for flag -wait: want a time such as 28d or 72h"},
		{"status with a window that is no time", []string{"status", "-pr", "o/r#1", "-since", "1w"}, exitError, "", "for flag -since: want a time such as 28d or 72h"},
		{"apply without a coordinator names the file", []string{"apply", "-base", "main", "-auto-approve"}, exitError, "", `"coordinator" in .tfbraid/config.yaml`},
		{"land without a coordinator", []string{"land", "tx1"}, exitError, "", "-coordinator is required"},
		{"recover without a coordinator", []string{"recover", "tx1"}, exitError, "", "-coordinator is required"},
		{"status in a directory that does not exist", []string{"status", "-dir", "nowhere"}, exitError, "", "nowhere"},
		{"help names reconcile", []string{"help"}, exitOK, "reconcile  Compare state", ""},
		{"reconcile help", []string{"reconcile", "-help"}, exitOK, "", "-dry-run"},
		{"reconcile help has the inputs", []string{"reconcile", "-help"}, exitOK, "", "-input"},
		{"reconcile help has the base", []string{"reconcile", "-help"}, exitOK, "", "-base"},
		{"reconcile without a coordinator", []string{"reconcile"}, exitError, "", "-coordinator is required"},
		{"reconcile with a stray argument", []string{"reconcile", "now"}, exitError, "", `unexpected argument "now"`},
		{"reconcile with an unknown option", []string{"reconcile", "-head", "x"}, exitError, "", "not defined: -head"},
		{"reconcile help has the repair", []string{"reconcile", "-help"}, exitOK, "", "-apply"},
		{"reconcile help has the approval", []string{"reconcile", "-help"}, exitOK, "", "-digest digest"},
		{"reconcile help has the approval of anything", []string{"reconcile", "-help"}, exitOK, "", "-auto-approve"},
		{"reconcile help has the actor", []string{"reconcile", "-help"}, exitOK, "", "-actor kind:name"},
		{"reconcile help has the untested engines", []string{"reconcile", "-help"}, exitOK, "", "-allow-untested-engine"},
		{"reconcile with an approval of nothing", []string{"reconcile", "-auto-approve"}, exitError, "", "give -apply with them"},
		{"reconcile with a digest for nothing", []string{"reconcile", "-digest", "sha256:x"}, exitError, "", "give -apply with them"},
		{"reconcile that applies in a dry run", []string{"reconcile", "-apply", "-dry-run"}, exitError, "", "exclude each other"},
		{"reconcile with two approvals", []string{"reconcile", "-apply", "-digest", "sha256:x", "-auto-approve"}, exitError, "", "-digest and -auto-approve exclude each other"},
		{"apply with two approvals", []string{"apply", "-base", "main", "-digest", "sha256:x", "-auto-approve"}, exitError, "", "-digest and -auto-approve exclude each other"},
		{"rollback with two approvals", []string{"rollback", "tx1", "-digest", "sha256:x", "-auto-approve"}, exitError, "", "-digest and -auto-approve exclude each other"},
		{"apply help has the run without an approval", []string{"apply", "-help"}, exitOK, "", "Without -digest and -auto-approve it plans the change"},
		{"reconcile with a bad actor", []string{"reconcile", "-apply", "-actor", "claude"}, exitError, "", "want kind:name"},
		{"reconcile that applies without a coordinator", []string{"reconcile", "-apply", "-auto-approve"}, exitError, "", "-coordinator is required"},
		{"reconcile failure as JSON", []string{"reconcile", "-json", "-dry-run", "-coordinator", "x://y"}, exitError, `"command": "reconcile"`, "want s3://bucket/prefix"},
		{"help names export", []string{"help"}, exitOK, "export     Print how often", ""},
		{"export help", []string{"export", "-help"}, exitOK, "", "-format json"},
		{"export help has the window", []string{"export", "-help"}, exitOK, "", "such as 28d or 72h (default 28d)"},
		{"export help has the directory", []string{"export", "-help"}, exitOK, "", "-dir directory"},
		{"export without a coordinator", []string{"export"}, exitError, "", "tfbraid export: -coordinator is required"},
		{"export with an unknown coordinator", []string{"export", "-coordinator", "redis://x"}, exitError, "", "want s3://bucket/prefix"},
		{"export in an unknown format", []string{"export", "-format", "csv"}, exitError, "", `-format "csv": want json or prometheus`},
		{"export with a stray argument", []string{"export", "prometheus"}, exitError, "", `unexpected argument "prometheus"`},
		{"export of a time that is none", []string{"export", "-since", "yesterday"}, exitError, "", "want a time such as 28d or 72h"},
		{"export of no time", []string{"export", "-since", "0d"}, exitError, "", "must be more than nothing"},
		{"export writes no report", []string{"export", "-markdown", "x"}, exitError, "", "not defined: -markdown"},
		{"export in a directory that does not exist", []string{"export", "-dir", "nowhere"}, exitError, "", "nowhere"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout bytes.Buffer
			var stderr lockedBuffer
			plainEnvironment(t)
			// Not in a repository: the one of tfbraid has nothing to say here.
			t.Chdir(t.TempDir())
			if code := run(context.Background(), tt.args, &stdout, &stderr); code != tt.code {
				t.Errorf("exit code = %d, want %d", code, tt.code)
			}
			for _, s := range []struct {
				name, got, want string
			}{{"stdout", stdout.String(), tt.stdout}, {"stderr", stderr.String(), tt.stderr}} {
				if !strings.Contains(s.got, s.want) || (s.want == "" && s.got != "") {
					t.Errorf("%s = %q, want it to contain %q", s.name, s.got, s.want)
				}
			}
		})
	}
}

// TestPlanCommand runs the command in a small repository. It needs a real
// engine, which TFBRAID_TEST_ENGINE names.
func TestPlanCommand(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	dir := t.TempDir()
	sh := func(script string) {
		t.Helper()
		cmd := exec.Command("sh", "-ec", script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "TF="+bin, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	sh(`git init -q -b main
printf '.terraform/\nterraform.tfstate*\n' > .gitignore
echo 'resource "terraform_data" "a" { input = "0" }' > main.tf
git add -A && git commit -q -m base
"$TF" init >/dev/null && "$TF" apply -auto-approve >/dev/null
git checkout -q -b pr
echo 'resource "terraform_data" "a" { input = "1" }' > main.tf
git commit -q -a -m change`)
	plainEnvironment(t)
	t.Setenv("TFBRAID_ENGINE", bin)
	comment := filepath.Join(t.TempDir(), "comment.md")
	var stdout bytes.Buffer
	var stderr lockedBuffer
	args := []string{"plan", "-dir", dir, "-base", "main", "-json", "-markdown", comment, "-coordinator", "sqlite:" + filepath.Join(t.TempDir(), "log.db")}
	if code := run(context.Background(), args, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code %d\n%s", code, stderr.String())
	}
	var rep struct {
		Result      string
		Writes      []struct{ Address, Action string }
		Transaction struct{ ID string }
	}
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("%v\n%s", err, stdout.String())
	}
	if rep.Result != "ok" || len(rep.Writes) != 1 || rep.Writes[0].Address != "terraform_data.a" || len(rep.Transaction.ID) != 26 {
		t.Errorf("%s", stdout.String())
	}
	if md, err := os.ReadFile(comment); err != nil || !strings.Contains(string(md), "| update | `terraform_data.a` |") {
		t.Errorf("comment: %v\n%s", err, md)
	}
	if !strings.Contains(stderr.String(), "planning 1 resources with refresh") {
		t.Errorf("stderr = %s", stderr.String())
	}

	// The whole way: apply what was approved, look, merge, land.
	log := "sqlite:" + filepath.Join(t.TempDir(), "log.db")
	tfbraid := func(wantCode int, args ...string) string {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		if code := run(context.Background(), append(args, "-coordinator", log), &stdout, &stderr); code != wantCode {
			t.Fatalf("%v: exit code %d\n%s%s", args, code, stdout.String(), stderr.String())
		}
		return stdout.String()
	}
	// The word for a loss gets there, and is refused where nothing is lost.
	for _, args := range [][]string{{"plan"}, {"apply", "-auto-approve"}} {
		stderr.Reset()
		args = append(args, "-dir", dir, "-base", "main", "-accept-loss", "terraform_data.a", "-coordinator", "sqlite:"+filepath.Join(t.TempDir(), "log.db"))
		if code := run(context.Background(), args, &stdout, &stderr); code != exitError || !strings.Contains(stderr.String(), "-accept-loss terraform_data.a: this run keeps no entry there") {
			t.Errorf("%v: %s", args, stderr.String())
		}
	}
	var planned struct {
		HeadSHA     string `json:"head_sha"`
		Transaction struct {
			PlanDigest string `json:"plan_digest"`
		}
		ApplyCommand []string `json:"apply_command"`
	}
	if err := json.Unmarshal([]byte(tfbraid(exitOK, "plan", "-dir", dir, "-base", "main", "-json", "-markdown", comment)), &planned); err != nil {
		t.Fatal(err)
	}
	// It is the first command at this place. It makes the log to hold the key
	// for its digest, and says so, once: the next plan finds the log and has
	// the same digest.
	const made = "this plan made one, to hold the key for its digest"
	if !strings.Contains(stderr.String(), "tfbraid plan: warning: there was no log at "+log+", and "+made) || planned.Transaction.PlanDigest == "" {
		t.Errorf("the first plan: digest %q\n%s", planned.Transaction.PlanDigest, stderr.String())
	}
	if again := tfbraid(exitOK, "plan", "-dir", dir, "-base", "main", "-json"); !strings.Contains(again, planned.Transaction.PlanDigest) || strings.Contains(stderr.String(), made) {
		t.Errorf("the second plan: %s%s", again, stderr.String())
	}
	// The plan says what an approval of it is: the commit and the digest, in
	// the report and in the comment, as the apply takes them.
	approval := []string{"tfbraid", "apply", "-head", planned.HeadSHA, "-digest", planned.Transaction.PlanDigest}
	if len(planned.HeadSHA) != 40 || !slices.Equal(planned.ApplyCommand, approval) {
		t.Errorf("the plan names commit %q and the apply %v", planned.HeadSHA, planned.ApplyCommand)
	}
	if md, err := os.ReadFile(comment); err != nil || !strings.Contains(string(md), "Commit of the change: `"+planned.HeadSHA+"`") ||
		!strings.Contains(string(md), "```\n"+strings.Join(approval, " ")+"\n```") {
		t.Errorf("comment: %v\n%s", err, md)
	}
	tfbraid(3, "apply", "-dir", dir, "-base", "main", "-head", planned.HeadSHA, "-digest", "sha256:"+strings.Repeat("0", 64), "-pr", "o/r#1")
	// Without an approval the apply plans, and answers blocked with what to
	// approve: the commit and the digest of the plan, as the apply that takes
	// them. The head may be a name, since no approval binds a commit yet.
	// Nothing is reserved.
	var asked struct {
		Result       string
		HeadSHA      string   `json:"head_sha"`
		ApplyCommand []string `json:"apply_command"`
		Transaction  struct {
			Status     string
			PlanDigest string `json:"plan_digest"`
		}
		Findings []struct {
			Code        string
			Blocking    bool
			NextActions []struct {
				Action  string
				Command []string
			} `json:"next_actions"`
		}
	}
	if err := json.Unmarshal([]byte(tfbraid(3, "apply", "-dir", dir, "-base", "main", "-head", "pr", "-pr", "o/r#1", "-json", "-markdown", comment)), &asked); err != nil ||
		asked.Result != "blocked" || asked.HeadSHA != planned.HeadSHA || asked.Transaction.Status != "PLANNED" || asked.Transaction.PlanDigest != planned.Transaction.PlanDigest ||
		!slices.Equal(asked.ApplyCommand, approval) || len(asked.Findings) != 1 || asked.Findings[0].Code != "PLAN_CHANGED" || !asked.Findings[0].Blocking ||
		len(asked.Findings[0].NextActions) != 1 || asked.Findings[0].NextActions[0].Action != "reapprove" || !slices.Equal(asked.Findings[0].NextActions[0].Command, approval) {
		t.Errorf("apply without an approval: %v\n%s", err, stdout.String())
	}
	if md, err := os.ReadFile(comment); err != nil || !strings.Contains(string(md), "```\n"+strings.Join(approval, " ")+"\n```") || !strings.Contains(string(md), "given no approval") {
		t.Errorf("comment: %v\n%s", err, md)
	}
	if got := tfbraid(exitOK, "status"); strings.Contains(got, "o/r#1") {
		t.Errorf("an apply without an approval left a transaction: %s", got)
	}
	// With a digest, a name in place of the commit is refused before anything
	// is planned: HEAD, which is the default, a branch, and a short ID.
	for _, head := range [][]string{nil, {"-head", "pr"}, {"-head", planned.HeadSHA[:12]}} {
		args := append([]string{"apply", "-dir", dir, "-base", "main", "-digest", planned.Transaction.PlanDigest, "-pr", "o/r#1", "-json"}, head...)
		var refused struct {
			Result      string
			HeadSHA     string `json:"head_sha"`
			Transaction *struct{}
			Findings    []struct {
				Code        string
				NextActions []struct {
					Action  string
					Command []string
				} `json:"next_actions"`
			}
		}
		if err := json.Unmarshal([]byte(tfbraid(3, args...)), &refused); err != nil || refused.Result != "blocked" || refused.Transaction != nil ||
			refused.HeadSHA != "" || len(refused.Findings) != 1 || refused.Findings[0].Code != "PLAN_CHANGED" ||
			refused.Findings[0].NextActions[0].Action != "reapprove" || len(refused.Findings[0].NextActions[0].Command) != 0 {
			t.Errorf("apply %v: %v\n%s", head, err, stdout.String())
		}
		if strings.Contains(stderr.String(), "planning") {
			t.Errorf("apply %v planned:\n%s", head, stderr.String())
		}
	}
	// The refusal comes before the coordinator is opened: a place that does
	// not exist yet is not made, and no key is asked of it.
	fresh := filepath.Join(t.TempDir(), "fresh.db")
	stdout.Reset()
	stderr.Reset()
	if code := run(context.Background(), []string{"apply", "-dir", dir, "-base", "main", "-head", "pr", "-digest", planned.Transaction.PlanDigest,
		"-pr", "o/r#1", "-coordinator", "sqlite:" + fresh}, &stdout, &stderr); code != 3 || !strings.Contains(stdout.String(), "PLAN_CHANGED") {
		t.Errorf("exit code %d\n%s%s", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(fresh); !os.IsNotExist(err) {
		t.Errorf("the coordinator was opened for an apply that was refused for its head: %v", err)
	}
	if got := tfbraid(exitOK, append(planned.ApplyCommand[1:], "-dir", dir, "-base", "main", "-pr", "o/r#1", "-actor", "agent:test")...); !strings.Contains(got, "is `COMMITTED`") {
		t.Errorf("apply: %s", got)
	}
	if got := tfbraid(exitOK, "status"); !strings.Contains(got, "| `COMMITTED` | `o/r#1` | `agent:test` |") {
		t.Errorf("status: %s", got)
	}
	sh("git checkout -q main && git merge -q pr")
	if got := tfbraid(exitOK, "land", "-dir", dir, "-pr", "o/r#1"); !strings.Contains(got, "is `LANDED`") {
		t.Errorf("land: %s", got)
	}
	if got := tfbraid(exitOK, "status"); !strings.Contains(got, "No transaction holds") {
		t.Errorf("status: %s", got)
	}
	sh(`"$TF" plan -detailed-exitcode >/dev/null`)
	tfbraid(exitError, "recover", "nope")

	// Nothing differs after that. Reconcile says so and records the position.
	var reconciled struct {
		Result         string
		Reconciliation struct {
			Seq, Checked int
			Recorded     bool
			DryRun       bool `json:"dry_run"`
		}
	}
	if err := json.Unmarshal([]byte(tfbraid(exitOK, "reconcile", "-dir", dir, "-json", "-dry-run")), &reconciled); err != nil ||
		reconciled.Result != "ok" || !reconciled.Reconciliation.DryRun || reconciled.Reconciliation.Recorded {
		t.Errorf("reconcile -dry-run: %v\n%s", err, stdout.String())
	}
	// Without a log it compares all the same, says so, and makes none.
	nowhere := filepath.Join(t.TempDir(), "nowhere.db")
	stdout.Reset()
	stderr.Reset()
	if code := run(context.Background(), []string{"reconcile", "-dir", dir, "-dry-run", "-coordinator", "sqlite:" + nowhere}, &stdout, &stderr); code != exitOK ||
		!strings.Contains(stderr.String(), "nothing was ever recorded at the coordinator sqlite:"+nowhere) || exists(nowhere) {
		t.Errorf("reconcile -dry-run without a log: exit code %d, made one: %t\n%s%s", code, exists(nowhere), stdout.String(), stderr.String())
	}
	if err := json.Unmarshal([]byte(tfbraid(exitOK, "reconcile", "-dir", dir, "-json")), &reconciled); err != nil ||
		reconciled.Result != "ok" || reconciled.Reconciliation.Checked != 1 || reconciled.Reconciliation.Seq != 2 || !reconciled.Reconciliation.Recorded {
		t.Errorf("reconcile: %v\n%s", err, stdout.String())
	}
	// A change that nobody applied: the base branch wants what is not there.
	sh(`echo 'resource "terraform_data" "a" { input = "2" }' > main.tf && git commit -q -a -m ahead`)
	if got := tfbraid(4, "reconcile", "-dir", dir); !strings.Contains(got, "**Difference: CONFIG_DRIFT.**") ||
		!strings.Contains(got, "- `terraform_data.a`") || !strings.Contains(got, "repair config, or apply base") {
		t.Errorf("reconcile: %s", got)
	}
	// An apply of a head that this base branch has already, as of a pull
	// request that was merged without being applied, has nothing to compare,
	// and the state lacks what the base branch says: it is refused and names
	// the resource, and a plan says the same in a note.
	if got := tfbraid(3, "apply", "-dir", dir, "-base", "main", "-auto-approve"); !strings.Contains(got, "**Blocked: MERGED_NOT_APPLIED.**") ||
		!strings.Contains(got, "No pull request was named (-pr)") || !strings.Contains(got, "- `terraform_data.a`\n\nWhat can be done: apply base.") {
		t.Errorf("apply of a merged head: %s", got)
	}
	if got := tfbraid(exitOK, "plan", "-dir", dir, "-base", "main"); !strings.Contains(got, "**Note: MERGED_NOT_APPLIED.**") || strings.Contains(got, "No changes to apply.") {
		t.Errorf("plan of a merged head: %s", got)
	}
	// The base branch is applied with an approval, as any change is. Without
	// one, the repair is planned and its digest shown.
	var repair struct {
		Result      string
		Writes      []struct{ Address, Action string }
		Transaction struct {
			Kind, Status string
			PlanDigest   string `json:"plan_digest"`
		}
		Reconciliation struct{ Applied int }
	}
	if err := json.Unmarshal([]byte(tfbraid(3, "reconcile", "-dir", dir, "-apply", "-json")), &repair); err != nil ||
		repair.Result != "blocked" || repair.Transaction.Status != "PLANNED" || repair.Transaction.Kind != "repair" ||
		len(repair.Writes) != 1 || repair.Writes[0].Address != "terraform_data.a" {
		t.Fatalf("reconcile -apply: %v\n%s", err, stdout.String())
	}
	if got := tfbraid(exitOK, "reconcile", "-dir", dir, "-apply", "-digest", repair.Transaction.PlanDigest, "-actor", "agent:test"); !strings.Contains(got, "is `LANDED`") ||
		!strings.Contains(got, "**Note: CONFIG_DRIFT.**") || !strings.Contains(got, "| update | `terraform_data.a` |") {
		t.Errorf("reconcile -apply -digest: %s", got)
	}
	sh(`"$TF" plan -detailed-exitcode >/dev/null`)
	if got := tfbraid(exitOK, "status"); !strings.Contains(got, "No transaction holds") {
		t.Errorf("status: %s", got)
	}
	// And back, with whatever the plan is. The base branch goes back by a
	// commit on top, and not by a reset: the repair has landed, and a base
	// commit that does not contain the one that it applied is refused as
	// older than that landing (STALE_BASE).
	sh("git revert --no-edit HEAD >/dev/null")
	if err := json.Unmarshal([]byte(tfbraid(exitOK, "reconcile", "-dir", dir, "-apply", "-auto-approve", "-json")), &repair); err != nil ||
		repair.Result != "ok" || repair.Transaction.Status != "LANDED" || repair.Reconciliation.Applied != 1 {
		t.Errorf("reconcile -apply -auto-approve: %v\n%s", err, stdout.String())
	}
	sh(`"$TF" plan -detailed-exitcode >/dev/null`)
	sh("git checkout -q pr")

	// Applied and merged: nothing is left to do, and the log says which
	// transaction of the pull request applied it.
	if got := tfbraid(exitOK, "plan", "-dir", dir, "-base", "main", "-pr", "o/r#1"); !strings.HasPrefix(got, "### tfbraid plan: ok") ||
		!strings.Contains(got, "No changes to apply.") || strings.Contains(got, "MERGED_NOT_APPLIED") ||
		!strings.Contains(stderr.String(), "the change is in the base branch already, and transaction") {
		t.Errorf("stdout = %s\nstderr = %s", got, stderr.String())
	}
	if got := tfbraid(exitOK, "apply", "-dir", dir, "-base", "main", "-pr", "o/r#1", "-head", planned.HeadSHA, "-digest", planned.Transaction.PlanDigest); !strings.Contains(got, "No changes to apply.") {
		t.Errorf("apply of what is applied and merged: %s", got)
	}
	// Without the pull request and without a coordinator, tfbraid knows of no
	// transaction: the state has what the base branch says, and that is the
	// answer.
	stdout.Reset()
	stderr.Reset()
	if code := run(context.Background(), []string{"plan", "-dir", dir, "-base", "main"}, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code %d\n%s", code, stderr.String())
	}
	if got := stdout.String(); !strings.HasPrefix(got, "### tfbraid plan: ok") || !strings.Contains(got, "No changes to apply.") || strings.Contains(got, "MERGED_NOT_APPLIED") ||
		!strings.Contains(stderr.String(), "the state has what the base branch says: nothing is left to apply") {
		t.Errorf("stdout = %s\nstderr = %s", got, stderr.String())
	}

	// What git ignores is named, each path with its own -input.
	sh(`printf '*.auto.tfvars\ngen/\n' >> .gitignore; git commit -q -a -m ignore
echo 'v = "x"' > ignored.auto.tfvars; mkdir gen; echo y > gen/y.txt`)
	inputs := []string{"plan", "-dir", dir, "-base", "main", "-input", "ignored.auto.tfvars", "-input"}
	if code := run(context.Background(), append(inputs, "gen"), &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code %d\n%s", code, stderr.String())
	}
	stderr.Reset()
	if code := run(context.Background(), append(inputs, "gen/none"), &stdout, &stderr); code != exitError || !strings.Contains(stderr.String(), `input "gen/none"`) {
		t.Errorf("an input that is not there: exit code %d\n%s", code, stderr.String())
	}
}

// TestConfigFileCommand goes the whole way with no option and no variable for
// the engine or the coordinator: .tfbraid/config.yaml of the base branch names
// the engine, and the coordinator follows from the backend. It needs a real
// engine, which TFBRAID_TEST_ENGINE names.
func TestConfigFileCommand(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		t.Fatal(err)
	}
	if bin, err = filepath.Abs(bin); err != nil {
		t.Fatal(err)
	}
	plainEnvironment(t)
	// The engine under its plain name, and under the other name a program that
	// fails: "auto" would take terraform, and a file that is not of the base
	// names the other one.
	kind, other := "terraform", "tofu"
	if out, _ := exec.Command(bin, "version").Output(); strings.Contains(string(out), "OpenTofu") {
		kind, other = other, kind
	}
	path := t.TempDir()
	if err := os.Symlink(bin, filepath.Join(path, kind)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, other), []byte("#!/bin/sh\necho the wrong engine >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", path+string(os.PathListSeparator)+os.Getenv("PATH"))

	elsewhere := filepath.Join(t.TempDir(), "elsewhere.db")
	dir := gitRepository(t, `
printf '.terraform/\nterraform.tfstate*\n' > .gitignore
mkdir .tfbraid && printf 'version: 1\nengine: `+kind+`\ncoordinator: auto\n' > .tfbraid/config.yaml
echo 'resource "terraform_data" "a" { input = "0" }' > main.tf
git add -A && git commit -q -m base
`+kind+` init >/dev/null && `+kind+` apply -auto-approve >/dev/null

# A change that also changes the settings, to the engine that fails.
git checkout -q -b settings
printf 'engine: `+other+`\ncoordinator: sqlite:`+elsewhere+`\nallow_untested_engine: true\n' > .tfbraid/config.yaml
echo 'resource "terraform_data" "a" { input = "2" }' > main.tf
git commit -q -a -m 'change with settings'

# A base branch that allows engines that tfbraid was not tested with.
git checkout -q -b allowed main
printf 'engine: `+kind+`\nallow_untested_engine: true\n' > .tfbraid/config.yaml
git commit -q -a -m 'allow untested engines'

git checkout -q -b pr main
echo 'resource "terraform_data" "a" { input = "1" }' > main.tf
git commit -q -a -m change
# The work tree does not count either.
echo 'engine: `+other+`' > .tfbraid/config.yaml`)
	tfbraid := func(wantCode int, args ...string) string {
		t.Helper()
		var stdout bytes.Buffer
		var stderr lockedBuffer
		if code := run(context.Background(), args, &stdout, &stderr); code != wantCode {
			t.Fatalf("%v: exit code %d\n%s%s", args, code, stdout.String(), stderr.String())
		}
		return stdout.String()
	}
	// approved is the commit that a plan was made of. An approval names it
	// with the digest.
	approved := ""
	digest := func(report string) string {
		t.Helper()
		var planned struct {
			Result      string
			HeadSHA     string `json:"head_sha"`
			Transaction struct {
				PlanDigest string `json:"plan_digest"`
			}
		}
		if err := json.Unmarshal([]byte(report), &planned); err != nil || planned.Result != "ok" || planned.Transaction.PlanDigest == "" {
			t.Fatalf("%v\n%s", err, report)
		}
		approved = planned.HeadSHA
		return planned.Transaction.PlanDigest
	}
	commitOf := func(ref string) string {
		t.Helper()
		out, err := exec.Command("git", "-C", dir, "rev-parse", "--verify", ref+"^{commit}").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}

	// The security property with a real plan: the change that names another
	// engine and another coordinator is planned with those of the base.
	digest(tfbraid(exitOK, "plan", "-dir", dir, "-base", "main", "-head", "settings", "-json"))
	if exists(elsewhere) {
		t.Error("the coordinator that the change names was opened")
	}
	if !exists(filepath.Join(dir, ".terraform", "tfbraid.db")) {
		t.Error("no coordinator beside the state")
	}

	// allow_untested_engine, with the engine behind a program that gives a
	// version of the future. The digest is not the one of the plan, so nothing
	// is applied: exit code 3 says that the engine was let through, 5 that it
	// was refused.
	title := map[string]string{"terraform": "Terraform", "tofu": "OpenTofu"}[kind]
	future := filepath.Join(t.TempDir(), "future")
	script := "#!/bin/sh\nif [ \"$1\" = version ]; then echo '" + title + " v99.0.0'; exit 0; fi\nexec '" + bin + "' \"$@\"\n"
	if err := os.WriteFile(future, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name       string
		base, head string
		option     string
		code       int
	}{
		{"the file of the base does not allow it", "main", "pr", "", 5},
		{"an option allows it", "main", "pr", "-allow-untested-engine", 3},
		{"the file of the base allows it", "allowed", "pr", "", 3},
		{"an option says no against the file", "allowed", "pr", "-allow-untested-engine=false", 5},
		{"the change cannot allow it for itself", "main", "settings", "", 5},
	} {
		args := []string{"apply", "-dir", dir, "-base", tt.base, "-head", commitOf(tt.head), "-engine", future, "-pr", "o/r#9",
			"-digest", "sha256:" + strings.Repeat("0", 64)}
		if tt.option != "" {
			args = append(args, tt.option)
		}
		var stdout bytes.Buffer
		var stderr lockedBuffer
		if code := run(context.Background(), args, &stdout, &stderr); code != tt.code {
			t.Errorf("%s: exit code %d, want %d\n%s%s", tt.name, code, tt.code, stdout.String(), stderr.String())
		}
	}
	if got := tfbraid(exitOK, "status", "-dir", dir); !strings.Contains(got, "No transaction holds") {
		t.Errorf("status: %s", got)
	}

	plan := digest(tfbraid(exitOK, "plan", "-dir", dir, "-base", "main", "-json"))
	if got := tfbraid(exitOK, "apply", "-dir", dir, "-base", "main", "-head", approved, "-digest", plan, "-pr", "o/r#1"); !strings.Contains(got, "is `COMMITTED`") {
		t.Errorf("apply: %s", got)
	}
	if got := tfbraid(exitOK, "status", "-dir", dir); !strings.Contains(got, "| `COMMITTED` | `o/r#1` |") {
		t.Errorf("status: %s", got)
	}
	gitScript(t, dir, "git checkout -q -f main && git merge -q pr")
	if got := tfbraid(exitOK, "land", "-dir", dir, "-pr", "o/r#1"); !strings.Contains(got, "is `LANDED`") {
		t.Errorf("land: %s", got)
	}
	if got := tfbraid(exitOK, "status", "-dir", dir); !strings.Contains(got, "No transaction holds") {
		t.Errorf("status: %s", got)
	}
	gitScript(t, dir, kind+" plan -detailed-exitcode >/dev/null")
}

// git runs a script in a new repository and returns its directory.
func gitRepository(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	gitScript(t, dir, "git init -q -b main\n"+script)
	return dir
}

func gitScript(t *testing.T, dir, script string) {
	t.Helper()
	cmd := exec.Command("sh", "-ec", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

// fakeEngines puts programs named terraform, tofu, and other first in PATH.
// Each writes its name to a file and fails, so a test sees which engine a
// command chose without having one. calls returns the names.
func fakeEngines(t *testing.T) (bin string, calls func() []string) {
	t.Helper()
	bin = t.TempDir()
	log := filepath.Join(t.TempDir(), "calls")
	for _, name := range []string{"terraform", "tofu", "other"} {
		script := "#!/bin/sh\necho " + name + " >> '" + log + "'\nexit 1\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return bin, func() []string {
		data, _ := os.ReadFile(log)
		names := strings.Fields(string(data))
		slices.Sort(names)
		return slices.Compact(names)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// TestConfigFile shows where the commands take the engine and the coordinator
// from, without an engine: the engines here only record that they were called.
func TestConfigFile(t *testing.T) {
	// fixture is a repository whose base branch says "tofu" and the
	// coordinator a. The change, which is checked out, says "terraform" and b,
	// and the work tree has a file that would be refused.
	type fixture struct {
		repo, a, b, bin string
		calls           func() []string
	}
	setup := func(t *testing.T) fixture {
		plainEnvironment(t)
		f := fixture{a: filepath.Join(t.TempDir(), "a.db"), b: filepath.Join(t.TempDir(), "b.db")}
		f.bin, f.calls = fakeEngines(t)
		f.repo = gitRepository(t, `
mkdir .tfbraid
printf 'engine: tofu\ncoordinator: sqlite:`+f.a+`\n' > .tfbraid/config.yaml
echo 'resource "terraform_data" "a" { input = "0" }' > main.tf
git add -A && git commit -q -m base
git checkout -q -b pr
printf 'engine: terraform\ncoordinator: sqlite:`+f.b+`\n' > .tfbraid/config.yaml
echo 'resource "terraform_data" "a" { input = "1" }' > main.tf
git commit -q -a -m change
echo 'checks: none' > .tfbraid/config.yaml`)
		return f
	}
	tfbraid := func(t *testing.T, wantCode int, args ...string) string {
		t.Helper()
		var stdout bytes.Buffer
		var stderr lockedBuffer
		if code := run(context.Background(), args, &stdout, &stderr); code != wantCode {
			t.Fatalf("%v: exit code %d, want %d\n%s%s", args, code, wantCode, stdout.String(), stderr.String())
		}
		return stdout.String() + stderr.String()
	}
	check := func(t *testing.T, f fixture, engines string, a, b bool) {
		t.Helper()
		if got := strings.Join(f.calls(), ","); got != engines {
			t.Errorf("engines called: %q, want %q", got, engines)
		}
		if exists(f.a) != a || exists(f.b) != b {
			t.Errorf("coordinator of the base opened: %t, want %t; of the change: %t, want %t", exists(f.a), a, exists(f.b), b)
		}
	}

	// The security property (DESIGN.md 13.10) for plan and apply: the file of
	// the change and the work tree do not count.
	t.Run("plan reads the file of the base", func(t *testing.T) {
		f := setup(t)
		tfbraid(t, exitError, "plan", "-dir", f.repo, "-base", "main")
		check(t, f, "tofu", true, false)
	})
	t.Run("apply reads the file of the base", func(t *testing.T) {
		f := setup(t)
		tfbraid(t, exitError, "apply", "-dir", f.repo, "-base", "main", "-auto-approve")
		check(t, f, "tofu", true, false)
	})
	t.Run("the file of the base is refused", func(t *testing.T) {
		f := setup(t)
		gitScript(t, f.repo, `git checkout -q -f main && git checkout -q -b merging
printf 'apply_on: merge\n' > .tfbraid/config.yaml && git commit -q -a -m merging && git checkout -q pr`)
		for _, args := range [][]string{
			{"plan", "-dir", f.repo, "-base", "merging"},
			{"apply", "-dir", f.repo, "-base", "merging", "-auto-approve"},
		} {
			got := tfbraid(t, exitError, args...)
			if !strings.Contains(got, `.tfbraid/config.yaml at merging: line 1: apply_on: "merge" is not built yet`) {
				t.Errorf("%s: %s", args[0], got)
			}
		}
		check(t, f, "", false, false)
	})
	t.Run("a base that is not there", func(t *testing.T) {
		f := setup(t)
		got := tfbraid(t, exitError, "plan", "-dir", f.repo, "-base", "origin/main")
		if !strings.Contains(got, `.tfbraid/config.yaml is read from the commit "origin/main", which is not in the repository`) {
			t.Error(got)
		}
		check(t, f, "", false, false)
	})

	// land, status, and recover have no base: HEAD is read.
	t.Run("status, land, and recover read the file of HEAD", func(t *testing.T) {
		f := setup(t)
		// A list makes no log: it names the place that has none.
		if got := tfbraid(t, exitError, "status", "-dir", f.repo); !strings.Contains(got, "nothing was ever recorded at the coordinator sqlite:"+f.b) {
			t.Error(got) // HEAD is the change here
		}
		gitScript(t, f.repo, "git checkout -q -f main && echo 'checks: none' > .tfbraid/config.yaml")
		if got := tfbraid(t, exitError, "status", "-dir", f.repo); !strings.Contains(got, "nothing was ever recorded at the coordinator sqlite:"+f.a) {
			t.Error(got)
		}
		check(t, f, "", false, false)
		for _, cmd := range []string{"land", "recover"} {
			// It gets as far as the coordinator, which has no such transaction.
			if got := tfbraid(t, exitError, cmd, "-dir", f.repo, "01ARZ3NDEKTSV4RRFFQ69G5FAV"); !strings.Contains(got, "transaction not found") {
				t.Errorf("%s: %s", cmd, got)
			}
		}
		check(t, f, "", true, false)
	})
	// In a job for a pull request, what is checked out is the change. A
	// command whose base is HEAD has the base of the pull request there: for
	// the file as for the settings of AWS.
	t.Run("in a job for a pull request, HEAD is no base", func(t *testing.T) {
		const tx = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
		reading := [][]string{{"status"}, {"show", tx}, {"export"}, {"mode"}, {"reconcile", "-dry-run"}}
		writing := [][]string{{"land", tx}, {"recover", tx}, {"rollback", tx}, {"mode", "aggressive", "-actor", "human:a", "-reason", "r"}, {"recover", "-forget-base"}}
		inJob := func(t *testing.T) fixture {
			f := setup(t) // HEAD is the change
			gitScript(t, f.repo, "git update-ref refs/remotes/origin/main main")
			t.Setenv("GITHUB_BASE_REF", "main")
			return f
		}
		for _, args := range reading {
			f := inJob(t)
			got := tfbraid(t, exitError, slices.Insert(slices.Clone(args), 1, "-dir", f.repo)...)
			if !strings.Contains(got, "sqlite:"+f.a) || strings.Contains(got, f.b) {
				t.Errorf("%v does not name the coordinator of the base: %s", args, got)
			}
			engines := ""
			if args[0] == "reconcile" {
				engines = "tofu" // that of the base, too
			}
			check(t, f, engines, false, false)
		}
		for _, args := range writing {
			f := inJob(t)
			code := exitError // no such transaction
			if args[0] == "mode" || args[1] == "-forget-base" {
				code = exitOK // the mode is what it is switched to, and nothing is there to forget
			}
			tfbraid(t, code, slices.Insert(slices.Clone(args), 1, "-dir", f.repo)...)
			check(t, f, "", true, false)
		}
		// A base that the command is given is its base, as anywhere.
		for _, args := range [][]string{{"land", tx}, {"recover", tx}, {"rollback", tx}, {"reconcile"}} {
			f := inJob(t)
			tfbraid(t, exitError, slices.Insert(slices.Clone(args), 1, "-dir", f.repo, "-base", "pr")...)
			if !exists(f.b) || exists(f.a) {
				t.Errorf("%v -base pr: the coordinator of that commit was opened: %t; of the base of the pull request: %t", args, exists(f.b), exists(f.a))
			}
		}
		// Only the name HEAD is replaced. Another name of the same commit is
		// what the command was told, and that commit is read.
		for _, base := range []string{"@", "HEAD~0", "pr^{commit}"} {
			f := inJob(t)
			got := tfbraid(t, exitError, "reconcile", "-dry-run", "-dir", f.repo, "-base", base)
			if !strings.Contains(got, "sqlite:"+f.b) || strings.Contains(got, f.a) {
				t.Errorf("reconcile -dry-run -base %s does not name the coordinator of that commit: %s", base, got)
			}
		}
		// HEAD that is given is HEAD that is the default: a plan and an apply
		// with it have the settings of the base of the pull request.
		for _, args := range [][]string{{"plan"}, {"apply", "-auto-approve"}, {"reconcile", "-dry-run"}} {
			f := inJob(t)
			tfbraid(t, exitError, slices.Insert(slices.Clone(args), 1, "-dir", f.repo, "-base", "HEAD")...)
			check(t, f, "tofu", args[0] != "reconcile", false)
		}
		// A coordinator that an option or the environment names is the one,
		// whatever a file says.
		for _, args := range [][]string{{"status"}, {"land", tx}} {
			for _, by := range []string{"option", "environment"} {
				f := inJob(t)
				named := filepath.Join(t.TempDir(), "named.db")
				args := slices.Insert(slices.Clone(args), 1, "-dir", f.repo)
				if by == "option" {
					args = slices.Insert(args, 1, "-coordinator", "sqlite:"+named)
				} else {
					t.Setenv("TFBRAID_COORDINATOR", "sqlite:"+named)
				}
				if got := tfbraid(t, exitError, args...); strings.Contains(got, f.a) || strings.Contains(got, f.b) || args[0] == "status" && !strings.Contains(got, "sqlite:"+named) {
					t.Errorf("%v with a coordinator by the %s: %s", args, by, got)
				}
				check(t, f, "", false, false)
				if args[0] == "land" && !exists(named) {
					t.Errorf("%v with a coordinator by the %s: it was not opened", args, by)
				}
				t.Setenv("TFBRAID_COORDINATOR", "")
			}
		}
		// A clone without the base branch: no command goes on with the
		// settings of the change, and each says the same.
		for _, args := range slices.Concat(reading, writing) {
			f := setup(t)
			t.Setenv("GITHUB_BASE_REF", "main")
			gitScript(t, f.repo, "git checkout -q -f --detach pr && git branch -D -q main")
			got := tfbraid(t, exitError, slices.Insert(slices.Clone(args), 1, "-dir", f.repo)...)
			if !strings.Contains(got, "in a job for a pull request (GITHUB_BASE_REF), .tfbraid/config.yaml and the settings of AWS are read from the base of the pull request") ||
				!strings.Contains(got, "Fetch the base branch into the clone before this command: git cannot take \"refs/remotes/origin/main\" for one commit of this clone") ||
				!strings.Contains(got, "fetch it if the clone may lack it") {
				t.Errorf("%v without the base branch: %s", args, got)
			}
			check(t, f, "", false, false)
		}
		// Outside of a repository there is no change, and nothing to fetch.
		t.Setenv("GITHUB_BASE_REF", "main")
		if got := tfbraid(t, exitError, "status", "-dir", t.TempDir()); strings.Contains(got, "GITHUB_BASE_REF") {
			t.Error(got)
		}
	})
	t.Run("land and recover with -base read the file of that commit", func(t *testing.T) {
		for _, cmd := range []string{"land", "recover"} {
			f := setup(t) // HEAD is the change
			if got := tfbraid(t, exitError, cmd, "-dir", f.repo, "-base", "main", "01ARZ3NDEKTSV4RRFFQ69G5FAV"); !strings.Contains(got, "transaction not found") {
				t.Errorf("%s: %s", cmd, got)
			}
			check(t, f, "", true, false)
		}
	})
	t.Run("a tag with the name of the base branch is refused", func(t *testing.T) {
		f := setup(t)
		gitScript(t, f.repo, "git update-ref refs/remotes/origin/main main && git tag origin/main HEAD")
		for _, args := range [][]string{{"plan"}, {"reconcile", "-dry-run"}, {"land", "01ARZ3NDEKTSV4RRFFQ69G5FAV"}, {"recover", "01ARZ3NDEKTSV4RRFFQ69G5FAV"}, {"rollback", "01ARZ3NDEKTSV4RRFFQ69G5FAV"}} {
			args = slices.Insert(args, 1, "-dir", f.repo, "-base", "origin/main")
			if got := tfbraid(t, exitOfRefusal(args[0]), args...); !strings.Contains(got, "which are different commits") {
				t.Errorf("%s: %s", args[0], got)
			}
		}
		check(t, f, "", false, false)
		// The base of the pull request in GitHub Actions is the branch.
		t.Setenv("GITHUB_BASE_REF", "main")
		if got := tfbraid(t, exitError, "plan", "-dir", f.repo); strings.Contains(got, "different commits") {
			t.Error(got)
		}
		check(t, f, "tofu", true, false)
	})

	// Both names of the base branch, in every command that has -base, in a
	// clone as a job has it: HEAD on no branch, and the branch under origin.
	t.Run("the bare name of the base branch is the branch of the remote", func(t *testing.T) {
		const tx = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
		commands := [][]string{{"plan"}, {"apply", "-auto-approve"}, {"reconcile"}, {"land", tx}, {"recover", tx}, {"rollback", tx}}
		for _, base := range []string{"main", "origin/main", "refs/remotes/origin/main"} {
			for _, args := range commands {
				f := setup(t)
				gitScript(t, f.repo, "git remote add origin /nowhere && git update-ref refs/remotes/origin/main main && git checkout -q -f --detach pr && git branch -D -q main pr")
				tfbraid(t, exitError, slices.Insert(args, 1, "-dir", f.repo, "-base", base)...)
				// The coordinator of the base branch was opened, by its settings.
				if !exists(f.a) || exists(f.b) {
					t.Errorf("%s -base %s: the coordinator of the base was opened: %t; of the change: %t", args[0], base, exists(f.a), exists(f.b))
				}
			}
		}
		for _, args := range commands {
			f := setup(t)
			gitScript(t, f.repo, `git remote add origin /nowhere && git remote add fork /nowhere && git update-ref refs/remotes/origin/main main
git update-ref refs/remotes/fork/theirs pr && git update-ref refs/remotes/origin/FETCH_HEAD pr && git tag main pr && git checkout -q -f --detach pr && git branch -D -q main pr`)
			args = slices.Insert(args, 1, "-dir", f.repo, "-base", "main")
			// A tag of that name on another commit: it is not clear. The
			// commands that plan, and reconcile, say so with a finding.
			if got := tfbraid(t, exitOfRefusal(args[0]), args...); !strings.Contains(got, `"main" can be refs/tags/main or the branch of origin, refs/remotes/origin/main, which are different commits`) {
				t.Errorf("%s: %s", args[0], got)
			}
			// No commit: the error says where it was looked for. Another
			// remote is not asked, and a name that git keeps for itself is no
			// branch.
			for base, branch := range map[string]bool{"nowhere": true, "theirs": true, "FETCH_HEAD": false} {
				args[4] = base
				got := tfbraid(t, exitError, args...)
				if !strings.Contains(got, `the commit "`+base+`", which is not in the repository. It was looked for where git looks for a ref of that name (`+base+`, refs/`+base+`, `) ||
					strings.Contains(got, "and as the branch of origin (refs/remotes/origin/"+base+")") != branch || strings.Contains(got, "as the ID of an object") || strings.Contains(got, "fork") {
					t.Errorf("%s -base %s: %s", args[0], base, got)
				}
			}
			check(t, f, "", false, false)
		}
	})

	// Precedence: an option, the environment, the file.
	t.Run("the environment wins over the file", func(t *testing.T) {
		f := setup(t)
		c := filepath.Join(t.TempDir(), "c.db")
		t.Setenv("TFBRAID_ENGINE", filepath.Join(f.bin, "other"))
		t.Setenv("TFBRAID_COORDINATOR", "sqlite:"+c)
		tfbraid(t, exitError, "plan", "-dir", f.repo, "-base", "main")
		check(t, f, "other", false, false)
		if !exists(c) {
			t.Error("the coordinator of the environment was not opened")
		}
	})
	t.Run("an option wins over the environment and the file", func(t *testing.T) {
		f := setup(t)
		c, d := filepath.Join(t.TempDir(), "c.db"), filepath.Join(t.TempDir(), "d.db")
		t.Setenv("TFBRAID_ENGINE", "tofu")
		t.Setenv("TFBRAID_COORDINATOR", "sqlite:"+c)
		tfbraid(t, exitError, "plan", "-dir", f.repo, "-base", "main", "-engine", filepath.Join(f.bin, "other"), "-coordinator", "sqlite:"+d)
		check(t, f, "other", false, false)
		if exists(c) || !exists(d) {
			t.Errorf("coordinator of the environment opened: %t; of the option: %t", exists(c), exists(d))
		}
	})
	t.Run("an option says auto against the file", func(t *testing.T) {
		f := setup(t)
		// Whichever is installed: terraform comes first.
		tfbraid(t, exitError, "plan", "-dir", f.repo, "-base", "main", "-engine", "auto")
		check(t, f, "terraform", true, false)
	})
	// The setup actions of GitHub put a wrapper script under the name of the
	// engine, and the engine beside it with "-bin" added to its name.
	t.Run("the engine behind a wrapper script", func(t *testing.T) {
		f := setup(t)
		behind := filepath.Join(f.bin, "tofu-bin")
		script := "#!/bin/sh\necho tofu-bin >> \"$(dirname \"$0\")/behind\"\nexit 1\n"
		if err := os.WriteFile(behind, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		ran := func() bool {
			defer os.Remove(filepath.Join(f.bin, "behind"))
			return exists(filepath.Join(f.bin, "behind"))
		}
		said := "tfbraid plan: engine " + behind + ", the binary behind the wrapper script tofu\n"
		// The file of the base says tofu.
		if got := tfbraid(t, exitError, "plan", "-dir", f.repo, "-base", "main"); !ran() || !strings.Contains(got, said) {
			t.Errorf("by the file: the engine behind ran: %t\n%s", ran(), got)
		}
		check(t, f, "", true, false)
		// A name is a name, wherever it comes from.
		if got := tfbraid(t, exitError, "plan", "-dir", f.repo, "-base", "main", "-engine", "tofu"); !ran() || !strings.Contains(got, said) {
			t.Errorf("by the option: %s", got)
		}
		t.Setenv("TFBRAID_ENGINE", "tofu")
		if got := tfbraid(t, exitError, "plan", "-dir", f.repo, "-base", "main"); !ran() || !strings.Contains(got, said) {
			t.Errorf("by the variable: %s", got)
		}
		check(t, f, "", true, false)
		// A path is the file that is meant, and an engine without such a
		// neighbour is itself.
		if got := tfbraid(t, exitError, "plan", "-dir", f.repo, "-base", "main", "-engine", filepath.Join(f.bin, "tofu")); ran() || strings.Contains(got, "behind the wrapper script") {
			t.Errorf("by a path: the engine behind ran, or was named: %s", got)
		}
		check(t, f, "tofu", true, false)
		if got := tfbraid(t, exitError, "plan", "-dir", f.repo, "-base", "main", "-engine", "auto"); ran() || strings.Contains(got, "behind the wrapper script") {
			t.Errorf("terraform, which has none: %s", got)
		}
		check(t, f, "terraform,tofu", true, false)
	})
	t.Run("an option that is not a coordinator", func(t *testing.T) {
		f := setup(t)
		if got := tfbraid(t, exitError, "status", "-dir", f.repo, "-coordinator", "redis://x"); !strings.Contains(got, "want s3://bucket/prefix") {
			t.Error(got)
		}
		check(t, f, "", false, false)
	})

	// Inputs: the list of the file of the base, and the option adds to it.
	t.Run("the inputs of the file and of the option", func(t *testing.T) {
		f := setup(t)
		gitScript(t, f.repo, `git checkout -q -f main && git checkout -q -b listed
printf 'engine: tofu\ncoordinator: sqlite:`+f.a+`\ninputs:\n  - from-file.tfvars\n' > .tfbraid/config.yaml
git commit -q -a -m 'inputs' && git checkout -q -b other
printf 'inputs: [of-the-change.tfvars]\n' > .tfbraid/config.yaml && git commit -q -a -m 'other inputs'
printf 'inputs: [of-the-work-tree.tfvars]\n' > .tfbraid/config.yaml`)
		commands := [][]string{
			{"plan", "-dir", f.repo, "-base", "listed", "-head", "other"},
			{"apply", "-dir", f.repo, "-base", "listed", "-head", "other", "-auto-approve"},
			{"reconcile", "-dir", f.repo, "-base", "listed", "-dry-run"},
		}
		// The file that the base lists is not there: nothing runs.
		for _, args := range commands {
			if got := tfbraid(t, exitError, args...); !strings.Contains(got, `input "from-file.tfvars"`) || strings.Contains(got, "of-the-") {
				t.Errorf("%s: %s", args[0], got)
			}
		}
		check(t, f, "", true, false)
		// The option adds to the list: both are looked at.
		gitScript(t, f.repo, "echo 'v = 1' > from-file.tfvars")
		for _, args := range commands {
			if got := tfbraid(t, exitError, append(args, "-input", "from-option.tfvars")...); !strings.Contains(got, `input "from-option.tfvars"`) {
				t.Errorf("%s with the option: %s", args[0], got)
			}
		}
		check(t, f, "", true, false)
		gitScript(t, f.repo, "echo 'w = 1' > from-option.tfvars && rm from-file.tfvars")
		for _, args := range commands {
			if got := tfbraid(t, exitError, append(args, "-input", "from-option.tfvars")...); !strings.Contains(got, `input "from-file.tfvars"`) {
				t.Errorf("%s with the option, without the file of the list: %s", args[0], got)
			}
		}
		check(t, f, "", true, false)
		// With everything there, the commands get as far as the engine.
		gitScript(t, f.repo, "echo 'v = 1' > from-file.tfvars")
		for _, args := range commands {
			tfbraid(t, exitError, append(args, "-input", "from-option.tfvars")...)
		}
		check(t, f, "tofu", true, false)
	})
	t.Run("a list of inputs that is refused", func(t *testing.T) {
		f := setup(t)
		gitScript(t, f.repo, `git checkout -q -f main && git checkout -q -b escaping
printf 'inputs: [../shared.tfvars]\n' > .tfbraid/config.yaml && git commit -q -a -m 'inputs' && git checkout -q pr`)
		got := tfbraid(t, exitError, "plan", "-dir", f.repo, "-base", "escaping")
		if !strings.Contains(got, `.tfbraid/config.yaml at escaping: line 1: inputs: input "../shared.tfvars": want the path of a file or directory inside the root module`) {
			t.Error(got)
		}
		check(t, f, "", false, false)
	})

	// SQLite on a runner that GitHub hosts (DESIGN.md 13.11).
	t.Run("a hosted runner", func(t *testing.T) {
		f := setup(t)
		t.Setenv("GITHUB_ACTIONS", "true")
		t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
		for _, args := range [][]string{
			{"apply", "-dir", f.repo, "-base", "main", "-auto-approve"},
			{"land", "-dir", f.repo, "-pr", "o/r#1", "-coordinator", "sqlite:" + f.a},
			{"recover", "-dir", f.repo, "tx1", "-coordinator", "sqlite:" + f.a},
		} {
			got := tfbraid(t, exitError, args...)
			if !strings.Contains(got, "TFBRAID_ALLOW_LOCAL_COORDINATOR=1") || strings.Contains(got, "warning") {
				t.Errorf("%s: %s", args[0], got)
			}
		}
		check(t, f, "", false, false)

		// A plan and a list go on, with a warning. The list then finds no
		// log, as on every new machine, and says that, too.
		if got := tfbraid(t, exitError, "status", "-dir", f.repo, "-coordinator", "sqlite:"+f.a); !strings.Contains(got, "tfbraid status: warning: a SQLite coordinator") || !strings.Contains(got, "nothing was ever recorded") {
			t.Errorf("status: %s", got)
		}
		if got := tfbraid(t, exitError, "plan", "-dir", f.repo, "-base", "main"); !strings.Contains(got, "tfbraid plan: warning: a SQLite coordinator") {
			t.Errorf("plan: %s", got)
		}
		check(t, f, "tofu", true, false)
	})
	t.Run("a hosted runner with one job", func(t *testing.T) {
		f := setup(t)
		t.Setenv("GITHUB_ACTIONS", "true")
		t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
		t.Setenv("TFBRAID_ALLOW_LOCAL_COORDINATOR", "1")
		if got := tfbraid(t, exitError, "apply", "-dir", f.repo, "-base", "main", "-auto-approve"); strings.Contains(got, "TFBRAID_ALLOW_LOCAL_COORDINATOR") {
			t.Error(got)
		}
		check(t, f, "tofu", true, false)
	})
}

// TestCoordinatorFromBackend is "coordinator: auto", the default: beside the
// state, as the backend block of the base says.
func TestCoordinatorFromBackend(t *testing.T) {
	// The base has the backend block base; the change, checked out, has
	// another one, and no file says anything.
	setup := func(t *testing.T, base, change string) (repo string, calls func() []string) {
		plainEnvironment(t)
		_, calls = fakeEngines(t)
		repo = gitRepository(t, `
echo .terraform > .gitignore
cat > main.tf <<'END'
`+base+`
END
git add -A && git commit -q -m base
git checkout -q -b pr
cat > main.tf <<'END'
`+change+`
END
git commit -q -a -m change`)
		return repo, calls
	}
	backend := func(kind string, lines ...string) string {
		return "terraform {\n  backend \"" + kind + "\" {\n" + strings.Join(lines, "\n") + "\n  }\n}"
	}
	tfbraid := func(t *testing.T, wantCode int, args ...string) string {
		t.Helper()
		var stdout bytes.Buffer
		var stderr lockedBuffer
		if code := run(context.Background(), args, &stdout, &stderr); code != wantCode {
			t.Fatalf("%v: exit code %d, want %d\n%s%s", args, code, wantCode, stdout.String(), stderr.String())
		}
		return stdout.String() + stderr.String()
	}

	t.Run("no backend block", func(t *testing.T) {
		repo, calls := setup(t, `resource "terraform_data" "a" {}`, backend("gcs", `bucket = "of-the-change"`))
		db := filepath.Join(repo, ".terraform", "tfbraid.db")
		tfbraid(t, exitError, "apply", "-dir", repo, "-base", "main", "-auto-approve")
		if !exists(db) || len(calls()) == 0 {
			t.Errorf("coordinator beside the state: %t; engines called: %v", exists(db), calls())
		}
	})
	t.Run("local backend", func(t *testing.T) {
		repo, _ := setup(t, backend("local"), backend("gcs", `bucket = "of-the-change"`))
		tfbraid(t, exitError, "plan", "-dir", repo, "-base", "main")
		if db := filepath.Join(repo, ".terraform", "tfbraid.db"); !exists(db) {
			t.Error("no coordinator beside the state")
		}
	})
	t.Run("a backend without a coordinator", func(t *testing.T) {
		// The change says local: only the base counts.
		repo, calls := setup(t, backend("gcs", `bucket = "b"`), backend("local"))
		for _, args := range [][]string{
			{"apply", "-dir", repo, "-base", "main", "-auto-approve"},
			{"land", "-dir", repo, "-pr", "o/r#1"},
			{"recover", "-dir", repo, "tx1"},
			{"status", "-dir", repo},
		} {
			if args[0] != "apply" {
				gitScript(t, repo, "git checkout -q main")
			}
			got := tfbraid(t, exitError, args...)
			for _, want := range []string{"-coordinator is required", `"coordinator" in .tfbraid/config.yaml`, `cannot take the coordinator from the backend "gcs"`} {
				if !strings.Contains(got, want) {
					t.Errorf("%s: %s\nwant %q", args[0], got, want)
				}
			}
		}
		if exists(filepath.Join(repo, ".terraform", "tfbraid.db")) || len(calls()) != 0 {
			t.Errorf("a coordinator was opened, or an engine called: %v", calls())
		}
		// A plan goes on without a forecast, as without a coordinator before.
		gitScript(t, repo, "git checkout -q pr")
		got := tfbraid(t, exitError, "plan", "-dir", repo, "-base", "main")
		if !strings.Contains(got, "tfbraid plan: no coordinator, so no conflicts are forecast") || !strings.Contains(got, `backend "gcs"`) || len(calls()) == 0 {
			t.Errorf("plan: %s\nengines called: %v", got, calls())
		}
	})
	t.Run("partial configuration", func(t *testing.T) {
		repo, _ := setup(t, backend("s3", `key = "k.tfstate"`), backend("local"))
		if got := tfbraid(t, exitError, "apply", "-dir", repo, "-base", "main", "-auto-approve"); !strings.Contains(got, `the s3 backend does not set "bucket" in the configuration`) {
			t.Error(got)
		}
	})
	// emptyStore is an S3 store without objects, which records what is asked
	// of it. The environment then points the AWS SDK at it.
	emptyStore := func(t *testing.T) (asked func() []string) {
		var mu sync.Mutex
		var paths []string
		store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>no</Message></Error>`))
		}))
		t.Cleanup(store.Close)
		for name, value := range map[string]string{
			"AWS_ENDPOINT_URL": store.URL, "AWS_ENDPOINT_URL_S3": "", "AWS_REGION": "us-east-1", "AWS_ACCESS_KEY_ID": "test",
			"AWS_SECRET_ACCESS_KEY": "test", "AWS_SESSION_TOKEN": "", "AWS_PROFILE": "", "AWS_MAX_ATTEMPTS": "1",
			"AWS_EC2_METADATA_DISABLED": "true", "AWS_CONFIG_FILE": os.DevNull, "AWS_SHARED_CREDENTIALS_FILE": os.DevNull,
		} {
			t.Setenv(name, value)
		}
		return func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(paths)
		}
	}
	t.Run("s3 backend", func(t *testing.T) {
		repo, _ := setup(t, backend("s3", `bucket = "state-of-the-base"`, `key = "prod/terraform.tfstate"`),
			backend("s3", `bucket = "state-of-the-change"`, `key = "prod/terraform.tfstate"`))
		asked := emptyStore(t)
		tfbraid(t, exitError, "plan", "-dir", repo, "-base", "main")
		paths := asked()
		if len(paths) == 0 {
			t.Fatal("the store was not asked")
		}
		for _, p := range paths {
			if !strings.HasPrefix(p, "/state-of-the-base/tfbraid/v1/prod/terraform/") || strings.Contains(p, "/workspaces/") {
				t.Errorf("asked for %s, want only objects under /state-of-the-base/tfbraid/v1/prod/terraform/", p)
			}
		}
	})

	// Every workspace but the default has a coordinator of its own, by the
	// name that the engines would find: TF_WORKSPACE, else .terraform/environment.
	selectWorkspace := func(t *testing.T, repo, name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(repo, ".terraform"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".terraform", "environment"), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	databases := func(t *testing.T, repo string) string {
		t.Helper()
		found, err := filepath.Glob(filepath.Join(repo, ".terraform", "*.db"))
		if err != nil {
			t.Fatal(err)
		}
		for i, f := range found {
			found[i] = filepath.Base(f)
		}
		return strings.Join(found, ",")
	}
	t.Run("a workspace of a local backend", func(t *testing.T) {
		repo, _ := setup(t, backend("local"), backend("local")+"\n# a change")
		selectWorkspace(t, repo, "stage")
		tfbraid(t, exitError, "plan", "-dir", repo, "-base", "main")
		if got := databases(t, repo); got != "tfbraid-stage.db" {
			t.Errorf("coordinators beside the state: %s, want tfbraid-stage.db", got)
		}
		// The variable wins over the file, as for the engines.
		t.Setenv("TF_WORKSPACE", "prod")
		tfbraid(t, exitError, "plan", "-dir", repo, "-base", "main")
		if got := tfbraid(t, exitError, "status", "-dir", repo); !strings.Contains(got, "tfbraid-prod.db, so there is nothing to read") {
			t.Error(got) // only a plan was ever there
		}
		if got := databases(t, repo); got != "tfbraid-prod.db,tfbraid-stage.db" {
			t.Errorf("coordinators beside the state: %s, want one more for prod", got)
		}
		t.Setenv("TF_WORKSPACE", "default")
		tfbraid(t, exitError, "plan", "-dir", repo, "-base", "main")
		if got := databases(t, repo); got != "tfbraid-prod.db,tfbraid-stage.db,tfbraid.db" {
			t.Errorf("coordinators beside the state: %s, want the one of default as before", got)
		}
	})
	t.Run("a workspace of an s3 backend", func(t *testing.T) {
		repo, _ := setup(t, backend("s3", `bucket = "state"`, `key = "prod/terraform.tfstate"`), backend("local"))
		selectWorkspace(t, repo, "stage\n")
		asked := emptyStore(t)
		tfbraid(t, exitError, "plan", "-dir", repo, "-base", "main")
		paths := asked()
		if len(paths) == 0 {
			t.Fatal("the store was not asked")
		}
		for _, p := range paths {
			if !strings.HasPrefix(p, "/state/tfbraid/v1/prod/terraform/workspaces/stage/") {
				t.Errorf("asked for %s, want only objects under /state/tfbraid/v1/prod/terraform/workspaces/stage/", p)
			}
		}
	})
	t.Run("a workspace name that cannot be part of a place", func(t *testing.T) {
		repo, calls := setup(t, backend("local"), backend("local")+"\n# a change")
		t.Setenv("TF_WORKSPACE", "../../elsewhere")
		gitScript(t, repo, "git checkout -q main")
		for _, args := range [][]string{
			{"apply", "-dir", repo, "-base", "main", "-head", "pr", "-auto-approve"},
			{"land", "-dir", repo, "-pr", "o/r#1"},
			{"recover", "-dir", repo, "tx1"},
			{"status", "-dir", repo},
		} {
			got := tfbraid(t, exitError, args...)
			for _, want := range []string{"-coordinator is required", `the workspace name "../../elsewhere" cannot be part of the place of a coordinator`} {
				if !strings.Contains(got, want) {
					t.Errorf("%s: %s\nwant %q", args[0], got, want)
				}
			}
		}
		if got := databases(t, repo); got != "" || len(calls()) != 0 {
			t.Errorf("coordinators opened: %s; engines called: %v", got, calls())
		}
	})
	// The directory of the engine is of the job. Where the commit that is
	// checked out has it, no command takes the workspace from it for a
	// coordinator that follows from the backend; one that is named is used.
	t.Run("the directory of the engine in the commit that is checked out", func(t *testing.T) {
		const tx = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
		commands := [][]string{
			{"plan", "-base", "main"}, {"apply", "-base", "main", "-auto-approve"},
			{"status"}, {"show", tx}, {"export"}, {"mode"}, {"reconcile", "-dry-run"},
			{"mode", "aggressive", "-actor", "human:a", "-reason", "r"},
			{"land", tx}, {"recover", tx}, {"recover", "-forget-base"}, {"rollback", tx}, {"reconcile"},
		}
		inCommit := func(t *testing.T) (string, func() []string, func() []string) {
			plainEnvironment(t)
			_, calls := fakeEngines(t)
			repo := gitRepository(t, `
cat > main.tf <<'END'
`+backend("s3", `bucket = "state"`, `key = "prod/terraform.tfstate"`)+`
END
git add -A && git commit -q -m base
git checkout -q -b pr
mkdir .terraform && echo stage > .terraform/environment
git add -A && git commit -q -m change`)
			return repo, calls, emptyStore(t)
		}
		refused := func(t *testing.T, repo string, calls, asked func() []string, why string) {
			t.Helper()
			for _, args := range commands {
				got := tfbraid(t, exitError, slices.Insert(slices.Clone(args), 1, "-dir", repo)...)
				if !strings.Contains(got, `".terraform" is in the commit that is checked out`) || !strings.Contains(got, "or name the coordinator: -coordinator, TFBRAID_COORDINATOR") {
					t.Errorf("%s, %v: %s", why, args, got)
				}
			}
			if len(asked()) != 0 || len(calls()) != 0 {
				t.Errorf("%s: the store was asked for %v, and engines were called: %v", why, asked(), calls())
			}
		}
		repo, calls, asked := inCommit(t)
		refused(t, repo, calls, asked, "checked out")
		// In a job for a pull request, too: the file is that of the checkout.
		gitScript(t, repo, "git update-ref refs/remotes/origin/main main")
		t.Setenv("GITHUB_BASE_REF", "main")
		refused(t, repo, calls, asked, "in a job for a pull request")
		t.Setenv("GITHUB_BASE_REF", "")
		// And with the variable, by which the file is not read: a log beside
		// a local state would be in that directory all the same, so the rule
		// does not ask which backend it is.
		t.Setenv("TF_WORKSPACE", "prod")
		refused(t, repo, calls, asked, "with TF_WORKSPACE")
		t.Setenv("TF_WORKSPACE", "")

		// A coordinator that is named is not taken from anything there.
		given := aLog(t, filepath.Join(t.TempDir(), "given.db"))
		for _, args := range [][]string{{"status"}, {"export"}, {"mode"}, {"recover", "-forget-base"}} {
			tfbraid(t, exitOK, slices.Insert(slices.Clone(args), 1, "-dir", repo, "-coordinator", given)...)
		}
		const none = "01KD4Z0000000000000000000Z" // no transaction of the log
		for _, args := range [][]string{{"land", none}, {"recover", none}, {"rollback", none}, {"show", none}} {
			got := tfbraid(t, exitError, slices.Insert(slices.Clone(args), 1, "-dir", repo, "-coordinator", given)...)
			if strings.Contains(got, "is in the commit that is checked out") {
				t.Errorf("%v with -coordinator: %s", args, got)
			}
		}
		t.Setenv("TFBRAID_COORDINATOR", given)
		tfbraid(t, exitOK, "status", "-dir", repo)
		t.Setenv("TFBRAID_COORDINATOR", "")
		if len(asked()) != 0 {
			t.Errorf("the store was asked for %v", asked())
		}

		// What an engine wrote there and git does not track is read, as
		// after "workspace select": in a checkout of the base, which has no
		// such directory.
		gitScript(t, repo, "git checkout -q -f main")
		selectWorkspace(t, repo, "stage")
		if got := tfbraid(t, exitError, "status", "-dir", repo); strings.Contains(got, "is in the commit that is checked out") {
			t.Error(got)
		}
		paths := asked()
		if len(paths) == 0 {
			t.Fatal("the store was not asked")
		}
		for _, p := range paths {
			if !strings.HasPrefix(p, "/state/tfbraid/v1/prod/terraform/workspaces/stage/") {
				t.Errorf("asked for %s, want only objects under /state/tfbraid/v1/prod/terraform/workspaces/stage/", p)
			}
		}
	})
	t.Run("a coordinator that is given is the same for every workspace", func(t *testing.T) {
		repo, _ := setup(t, backend("local"), backend("local")+"\n# a change")
		given := filepath.Join(t.TempDir(), "given.db")
		selectWorkspace(t, repo, "stage")
		tfbraid(t, exitError, "plan", "-dir", repo, "-base", "main", "-coordinator", "sqlite:"+given)
		aLog(t, given)
		tfbraid(t, exitOK, "status", "-dir", repo, "-coordinator", "sqlite:"+given)
		t.Setenv("TFBRAID_COORDINATOR", "sqlite:"+given)
		t.Setenv("TF_WORKSPACE", "prod")
		tfbraid(t, exitOK, "status", "-dir", repo)
		if got := databases(t, repo); got != "" || !exists(given) {
			t.Errorf("coordinators beside the state: %q; the given one opened: %t", got, exists(given))
		}
	})
}

// TestWorkspaceCoordinators applies one change to two workspaces of a root
// module with a local backend, with no coordinator named: each workspace has
// its own beside the state, so the second apply is not held up by the first,
// and "land -pr" finds the transaction of the workspace that is selected. It
// needs a real engine, which TFBRAID_TEST_ENGINE names.
func TestWorkspaceCoordinators(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		t.Fatal(err)
	}
	if bin, err = filepath.Abs(bin); err != nil {
		t.Fatal(err)
	}
	plainEnvironment(t)
	t.Setenv("TFBRAID_ENGINE", bin)
	// stage is selected in the directory; prod is named by the variable.
	dir := gitRepository(t, `
printf '.terraform/\nterraform.tfstate*\n' > .gitignore
echo 'resource "terraform_data" "a" { input = "0" }' > main.tf
git add -A && git commit -q -m base
'`+bin+`' init >/dev/null
for w in prod stage; do '`+bin+`' workspace new $w >/dev/null && '`+bin+`' apply -auto-approve >/dev/null; done
git checkout -q -b pr
echo 'resource "terraform_data" "a" { input = "1" }' > main.tf
git commit -q -a -m change`)
	tfbraid := func(wantCode int, args ...string) string {
		t.Helper()
		var stdout bytes.Buffer
		var stderr lockedBuffer
		if code := run(context.Background(), args, &stdout, &stderr); code != wantCode {
			t.Fatalf("%v: exit code %d\n%s%s", args, code, stdout.String(), stderr.String())
		}
		return stdout.String()
	}
	// selected says which workspace the commands below are for, and checks
	// that tfbraid and the engine agree about it: the coordinator is chosen
	// by the first and the state by the second.
	selected := func(variable, want string) {
		t.Helper()
		t.Setenv("TF_WORKSPACE", variable)
		out, err := exec.Command(bin, "-chdir="+dir, "workspace", "show").Output()
		if err != nil {
			t.Fatal(err)
		}
		got, err := config.Workspace(dir, os.Getenv)
		if err != nil || got != want || strings.TrimSpace(string(out)) != want {
			t.Fatalf("workspace: tfbraid finds %q, %v, and the engine %q; want %q", got, err, strings.TrimSpace(string(out)), want)
		}
	}
	transaction := func(report string) string {
		t.Helper()
		var rep struct {
			Result      string
			Transaction struct{ ID, Status string }
		}
		if err := json.Unmarshal([]byte(report), &rep); err != nil || rep.Result != "ok" || rep.Transaction.ID == "" {
			t.Fatalf("%v\n%s", err, report)
		}
		return rep.Transaction.ID + " " + rep.Transaction.Status
	}

	selected("", "stage")
	stage := transaction(tfbraid(exitOK, "apply", "-dir", dir, "-base", "main", "-auto-approve", "-pr", "o/r#1", "-json"))
	// The same addresses and the same pull request, in another state. In one
	// registry this apply would wait for the first to land.
	selected("prod", "prod")
	prod := transaction(tfbraid(exitOK, "apply", "-dir", dir, "-base", "main", "-auto-approve", "-pr", "o/r#1", "-json"))
	if !strings.HasSuffix(stage, " COMMITTED") || !strings.HasSuffix(prod, " COMMITTED") || stage == prod {
		t.Fatalf("transactions: stage %s, prod %s", stage, prod)
	}
	for _, name := range []string{"tfbraid-stage.db", "tfbraid-prod.db"} {
		if !exists(filepath.Join(dir, ".terraform", name)) {
			t.Errorf("no coordinator %s beside the state", name)
		}
	}
	if exists(filepath.Join(dir, ".terraform", "tfbraid.db")) {
		t.Error("the coordinator of the default workspace was opened")
	}

	gitScript(t, dir, "git checkout -q main && git merge -q pr")
	// Each workspace lands its own transaction of the pull request.
	if got := transaction(tfbraid(exitOK, "land", "-dir", dir, "-pr", "o/r#1", "-json")); got != strings.Replace(prod, "COMMITTED", "LANDED", 1) {
		t.Errorf("land in prod: %s, want the transaction %s", got, prod)
	}
	if got := tfbraid(exitOK, "status", "-dir", dir); !strings.Contains(got, "No transaction holds") {
		t.Errorf("status in prod: %s", got)
	}
	selected("", "stage")
	if got := tfbraid(exitOK, "status", "-dir", dir); !strings.Contains(got, "| `COMMITTED` | `o/r#1` |") {
		t.Errorf("status in stage: %s", got)
	}
	if got := transaction(tfbraid(exitOK, "land", "-dir", dir, "-pr", "o/r#1", "-json")); got != strings.Replace(stage, "COMMITTED", "LANDED", 1) {
		t.Errorf("land in stage: %s, want the transaction %s", got, stage)
	}
	if got := tfbraid(exitOK, "status", "-dir", dir); !strings.Contains(got, "No transaction holds") {
		t.Errorf("status in stage: %s", got)
	}
	// Both states have the change, and the default workspace was left alone.
	gitScript(t, dir, `for w in prod stage; do TF_WORKSPACE=$w '`+bin+`' plan -detailed-exitcode >/dev/null; done
test ! -e terraform.tfstate`)
}

// recover -forget-base removes every recorded commit of a landing, says which,
// and recovers no transaction. It needs no engine and no repository.
func TestRecoverForgetBase(t *testing.T) {
	plainEnvironment(t)
	t.Chdir(t.TempDir())
	path := filepath.Join(t.TempDir(), "log.db")
	ctx := context.Background()
	const commit = "0b7d3e1f5a9c8b2d4e6f7a8b9c0d1e2f3a4b5c6d"
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = coord.Update(ctx, store, func(reg registry.Registry) (registry.Registry, error) {
		now, opt := time.Now(), registry.DefaultOptions()
		reg, _, err := registry.Reserve(reg, registry.Tx{
			ID: "TX1", Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "test"}, PRRef: "o/r#1",
			Claims: []footprint.Claim{{Key: footprint.Addr("terraform_data.a"), Mode: footprint.Write}},
		}, false, now, opt)
		for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed} {
			if err == nil {
				reg, err = registry.Advance(reg, "TX1", 1, to, now, opt)
			}
		}
		if err != nil {
			return reg, err
		}
		return registry.Land(reg, "TX1", 1, commit, now, opt)
	})
	if err != nil {
		t.Fatal(err)
	}
	store.Close()

	var stdout bytes.Buffer
	var stderr lockedBuffer
	args := []string{"recover", "-forget-base", "-coordinator", "sqlite:" + path}
	if code := run(ctx, args, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code %d\n%s%s", code, stdout.String(), stderr.String())
	}
	for _, want := range []string{"### tfbraid recover: ok", "**Note: STALE_BASE.**", commit[:12], "- transaction `TX1` (`LANDED`) of `o/r#1`", "nothing checks"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("missing %q in:\n%s", want, stdout.String())
		}
	}
	if !strings.Contains(stderr.String(), "removed the record of commit "+commit+", of the landing of transaction TX1") {
		t.Errorf("stderr = %s", stderr.String())
	}
	store, err = sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	reg, _, err := store.Load(ctx)
	if tx, ok := reg.Find("TX1"); err != nil || !ok || tx.Status != registry.Landed || tx.LandedSHA != "" || len(reg.Landings(reg.Seq)) != 0 {
		t.Errorf("%+v, %v", reg, err)
	}
	// As JSON, and with nothing left to remove.
	stdout.Reset()
	var rep struct {
		Result   string
		Findings []struct {
			Code     string
			Blocking bool
			Message  string
		}
	}
	if code := run(ctx, append(args, "-json"), &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code %d\n%s", code, stderr.String())
	}
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil || rep.Result != "ok" || len(rep.Findings) != 1 ||
		rep.Findings[0].Code != "STALE_BASE" || rep.Findings[0].Blocking || !strings.Contains(rep.Findings[0].Message, "nothing was removed") {
		t.Errorf("%v\n%s", err, stdout.String())
	}
}
