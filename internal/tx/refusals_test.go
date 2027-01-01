package tx

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// plainTime is when the reports of these tests are made.
var plainTime = time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)

// sameAsExample requires that a report is what a published example shows, but
// for the command, which the example has for one of the four.
func sameAsExample(t *testing.T, rep report.Report, name string) {
	t.Helper()
	doc, err := os.ReadFile(filepath.Join("../../docs/spec/examples", name))
	if err != nil {
		t.Fatal(err)
	}
	var example report.Report
	if err := json.Unmarshal(doc, &example); err != nil {
		t.Fatal(err)
	}
	rep.Command, rep.GeneratedAt = example.Command, example.GeneratedAt
	if a, b := must(json.Marshal(rep)), must(json.Marshal(example)); string(a) != string(b) {
		t.Errorf("the command gives\n%s\nand docs/spec/examples/%s shows\n%s", a, name, b)
	}
}

// Settings of AWS that a change can alter are refused with a finding: the
// report says what a person does, has the file as a key, and has no name in
// its message. The error, which the caller writes to the log, has the names.
func TestSettingsOfTheRepositoryAreAFinding(t *testing.T) {
	repo := gitRepo(t, `
mkdir root ci; touch root/main.tf; printf '[default]\nregion = us-east-1\n' > ci/aws.conf
printf '[default]\ncredential_process = sh ./keys.sh\n' > ci/program.conf
git add -A; git commit -q -m base; git checkout -q -b change
printf '[default]\nregion = eu-west-1\n' > ci/aws.conf; git commit -q -a -m change`)
	for name, tt := range map[string]struct {
		file, says, by, example string
	}{
		"a file that the change alters":     {"ci/aws.conf", "the base does not have it as it is here", "to which the variable AWS_CONFIG_FILE leads", "settings-in-repository.json"},
		"a program, as the base has it too": {"ci/program.conf", "names a program", "a variable of the environment or the home directory names it", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("AWS_CONFIG_FILE", filepath.Join(repo, tt.file))
			err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main")
			if err == nil || !strings.Contains(err.Error(), tt.file) || !strings.Contains(err.Error(), tt.by) {
				t.Fatalf("the error does not name the file and what leads to it: %v", err)
			}
			// However it is wrapped on its way.
			for _, err := range []error{err, errtext.Errorf("configure: %w", err)} {
				var log strings.Builder
				rep, refused := Refused("apply", plainTime, err, &log)
				if !refused || rep.Result != report.Blocked || rep.ExitCode() != 3 || rep.Error != "" || rep.Command != "apply" || len(rep.Findings) != 1 || log.Len() > 0 {
					t.Fatalf("%v %+v\n%s", refused, rep, log.String())
				}
				f := rep.Findings[0]
				if f.Code != "SETTINGS_IN_REPOSITORY" || !f.Blocking || !reflect.DeepEqual(f.NextActions, askHuman()) ||
					!reflect.DeepEqual(f.Keys, []report.Key{{Key: "cfg:file:" + tt.file, Mode: "r"}}) || !strings.Contains(f.Message, tt.says) {
					t.Errorf("%+v", f)
				}
				// Names are in data fields only (DESIGN.md 13.10).
				if text := f.Message + errtext.Public(err); strings.Contains(text, "aws.conf") || strings.Contains(text, "program.conf") || strings.Contains(text, repo) {
					t.Errorf("a name of the repository in a text for the report: %s", text)
				}
				if md := rep.Markdown(); !strings.Contains(md, "**Blocked: SETTINGS_IN_REPOSITORY.**") || !strings.Contains(md, "- `"+tt.file+"`") || !strings.Contains(md, "ask human") {
					t.Errorf("the comment:\n%s", md)
				}
				validReport(t, rep)
				if tt.example != "" {
					sameAsExample(t, rep, tt.example)
				}
			}
		})
	}
	// With a plan in isolation the refusal is of the isolation, and an error.
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(repo, "ci/aws.conf"))
	err := CheckSettings(ctx, filepath.Join(repo, "root"), "main")
	if rep, refused := Refused("plan", plainTime, err, nil); err == nil || refused || !reflect.DeepEqual(rep, report.Report{}) {
		t.Errorf("with Isolate: %v %+v", err, rep)
	}
	// As the base has it, nothing is refused.
	gitScript(t, repo, "git checkout -q -f main")
	if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main"); err != nil {
		t.Error(err)
	}
}

// A file with credentials of a coordinator that the repository has is a
// finding whose report follows the schema, and any other error stays as it is.
func TestCredentialsOfTheRepositoryFollowTheSchema(t *testing.T) {
	repo := gitRepo(t, `mkdir root ci; touch root/main.tf; echo '{}' > ci/creds.json; ln -s creds.json ci/link; git add -A; git commit -q -m base`)
	for name, key := range map[string]string{"ci/creds.json": "cfg:file:ci/creds.json", "ci/link": "cfg:file:ci/link"} {
		err := config.NotInRepository(ctx, filepath.Join(repo, name))
		rep, refused := Refused("apply", plainTime, CredentialsOfRepository(ctx, filepath.Join(repo, "root"), errtext.Errorf("the credentials: %w", err)), nil)
		if !refused || len(rep.Findings) != 1 || !reflect.DeepEqual(rep.Findings[0].Keys, []report.Key{{Key: key, Mode: "r"}}) ||
			!strings.Contains(rep.Findings[0].Message, "the file, the directory, or the link") {
			t.Fatalf("%s: %t %+v", name, refused, rep)
		}
		validReport(t, rep)
	}
	other := errors.New("no credentials")
	if got := CredentialsOfRepository(ctx, repo, other); got != other {
		t.Error(got)
	}
}

// A base whose name is not clear is refused with a finding by the commands
// that plan and by reconcile, before anything is read or planned.
func TestABaseThatIsNotClearIsAFinding(t *testing.T) {
	repo := gitRepo(t, `
touch main.tf; git add -A; git commit -q -m base; git checkout -q -b change
echo '# more' > main.tf; git commit -q -a -m change
git branch rel main; git tag rel change`)
	_, err := config.ResolveCommit(ctx, repo, "rel")
	if !errors.Is(err, config.ErrAmbiguous) {
		t.Fatalf("the name is clear, and the test tests nothing: %v", err)
	}
	said := func(rep report.Report, log string) bool {
		f := finding(rep, "BASE_NOT_CLEAR")
		return rep.Result == report.Blocked && len(rep.Findings) == 1 && f.Blocking && reflect.DeepEqual(f.NextActions, askHuman()) && rep.Transaction == nil &&
			rep.Error == "" && !strings.Contains(f.Message, "rel") && strings.Contains(log, `"rel" can be refs/heads/rel or refs/tags/rel, which are different commits`)
	}
	rep, refused := Refused("rollback", plainTime, errtext.Errorf("read the settings: %w", err), nil)
	if !refused || !said(rep, err.Error()) || rep.Command != "rollback" {
		t.Errorf("%v %+v", refused, rep)
	}
	validReport(t, rep)
	sameAsExample(t, rep, "base-not-clear.json")

	var log lockedBuffer
	rep, err = Plan(ctx, PlanOptions{Dir: repo, Base: "rel", Head: "change", Log: &log})
	if err != nil || !said(rep, log.String()) || rep.Command != "plan" {
		t.Errorf("plan: %v %+v\n%s", err, rep, log.String())
	}
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var applied, compared lockedBuffer
	rep, err = Apply(ctx, ApplyOptions{PlanOptions: PlanOptions{Dir: repo, Base: "rel", Head: "change", Coordinator: c, Log: &applied}, AutoApprove: true,
		Actor: reconcileActor})
	if err != nil || !said(rep, applied.String()) || rep.Command != "apply" {
		t.Errorf("apply: %v %+v\n%s", err, rep, applied.String())
	}
	rep, err = Reconcile(ctx, ReconcileOptions{Dir: repo, Base: "rel", Coordinator: c, DryRun: true, Log: &compared})
	if err != nil || !said(rep, compared.String()) || rep.Command != "reconcile" {
		t.Errorf("reconcile: %v %+v\n%s", err, rep, compared.String())
	}
	// Nothing was reserved.
	if reg, _, err := c.Load(ctx); err != nil || len(reg.Txs) != 0 {
		t.Errorf("the registry has %+v: %v", reg.Txs, err)
	}
	// A name that is no commit is an error, as it was.
	if rep, err := Plan(ctx, PlanOptions{Dir: repo, Base: "none", Head: "change"}); err == nil || len(rep.Findings) != 0 {
		t.Errorf("a name of no commit: %v %+v", err, rep)
	}
}

// Any other error is none of the two, and stays an error.
func TestRefusedLeavesOtherErrors(t *testing.T) {
	for _, err := range []error{nil, errors.New("the engine failed"), unsupported{what: "a thing"}, config.ErrNoRepository} {
		if rep, refused := Refused("plan", plainTime, err, nil); refused || !reflect.DeepEqual(rep, report.Report{}) {
			t.Errorf("%v: %+v", err, rep)
		}
	}
}
