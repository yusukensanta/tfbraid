package tx

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/report"
)

// What must never be in a report: the value of a secret that an engine
// printed, and text of a pull request that would act as markup in a comment.
const (
	leakedSecret = "s3cr3t-0f-the-test-4711"
	markup       = "`tick` @someone ![image](http://example.invalid/i.png) [link](http://example.invalid/)"
)

var (
	codeFence = regexp.MustCompile("^ {0,3}(`{3,})")
	codeSpan  = regexp.MustCompile("`[^`]*`")
)

// outsideCode returns the text of a comment that is not inside a code block
// or a code span: what a reader of Markdown takes for markup.
func outsideCode(markdown string) string {
	var out []string
	fence := 0
	for line := range strings.Lines(markdown) {
		marks := 0
		if m := codeFence.FindStringSubmatch(line); m != nil {
			marks = len(m[1])
		}
		switch {
		case fence == 0 && marks > 0:
			fence = marks
		case fence > 0 && marks >= fence && strings.Trim(strings.TrimSpace(line), "`") == "":
			fence = 0
		case fence == 0:
			out = append(out, codeSpan.ReplaceAllString(line, ""))
		}
	}
	return strings.Join(out, "")
}

// publishable fails the test if the JSON or the comment of a report has the
// secret, or if the comment has text of the pull request as markup. It
// returns both.
func publishable(t *testing.T, what string, rep report.Report) (doc, comment string) {
	t.Helper()
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	doc, comment = string(raw), rep.Markdown()
	for name, text := range map[string]string{"JSON": doc, "comment": comment} {
		if strings.Contains(text, leakedSecret) {
			t.Errorf("%s: the %s has what the engine printed, with the secret:\n%s", what, name, text)
		}
		// What the engine printed around it: its own words for a provisioner
		// that failed.
		for _, engineText := range []string{"Error running command", "Output:", "exit status 7"} {
			if strings.Contains(text, engineText) {
				t.Errorf("%s: the %s has text of the engine (%q):\n%s", what, name, engineText, text)
			}
		}
	}
	plain := outsideCode(comment)
	for _, mark := range []string{"`", "@someone", "![", "](", "tick"} {
		if strings.Contains(plain, mark) {
			t.Errorf("%s: the comment has %q outside of code:\n%s", what, mark, comment)
		}
	}
	return doc, comment
}

func TestOutsideCode(t *testing.T) {
	comment := "a `b @x` c\n\n````\n@y ``` ![i](u)\n```\nstill @z\n````\nd @w `e`\n"
	if got := outsideCode(comment); got != "a  c\n\nd @w \n" {
		t.Errorf("%q", got)
	}
}

// leaking is a change whose resource runs a program that gets a secret
// through its environment, prints it, and fails. The engines put what such a
// program printed into their error, and the command with it.
func leaking() map[string]string {
	return map[string]string{"leak.tf": `variable "token" {
  type      = string
  sensitive = true
  default   = "` + leakedSecret + `"
}
resource "terraform_data" "leak" {
  input = "x"
  provisioner "local-exec" {
    command     = "echo \"$TOKEN\" >&2; echo '` + markup + `'; exit 7"
    environment = { TOKEN = var.token }
  }
}`}
}

// An apply that fails says that it failed and where, and not what the engine
// printed: a report becomes a comment on a pull request, which nobody masks,
// and the engine prints the output of the program that failed, with whatever
// secret it was given, and its command, which is text of the pull request
// (DESIGN.md 13.10). The log of the run has it.
func TestReportOfAFailedApplyHasNoEngineText(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("leak", leaking())
	var log strings.Builder
	opt := f.options("leak")
	opt.Log = &log
	rep := f.apply(opt)
	if rep.Result != report.NeedsAttention || rep.Transaction.Status != "PARTIAL" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	publishable(t, "apply", rep)
	fd := rep.Findings[len(rep.Findings)-1]
	if fd.Code != "PARTIAL_APPLY" || strings.Join(fd.Addresses, " ") != "terraform_data.leak" ||
		!strings.Contains(fd.Message, "The apply failed part way.") || !strings.Contains(fd.Message, "in the log of this run") {
		t.Errorf("%+v", fd)
	}
	// The log is where it is, for whoever may read the job.
	if !strings.Contains(log.String(), "the apply failed: ") || !strings.Contains(log.String(), leakedSecret) {
		t.Errorf("the log does not have what the engine printed:\n%s", log.String())
	}
}

// failingEngine is the engine of the fixture, except that the command that
// when names ends with an error that has the secret and the markup in it, on
// standard error and as a diagnostic of the machine-readable output. when is
// a test of the shell on the arguments, such as `[ "$1" = import ]`.
func (f *applyFixture) failingEngine(when string) string {
	f.t.Helper()
	if runtime.GOOS == "windows" {
		f.t.Skip("the engine that fails is a shell script")
	}
	wrapper := filepath.Join(f.t.TempDir(), "engine")
	script := "#!/bin/sh\nif " + when + "; then\n" +
		`  echo '{"@level":"error","@message":"Error: boom","type":"diagnostic","diagnostic":{"severity":"error","summary":"local-exec provisioner error","detail":"Error running command: exit status 7. Output: ` + leakedSecret + `"}}'` + "\n" +
		"  cat >&2 <<'E'\nError: Error running command '" + markup + "': exit status 7. Output: " + leakedSecret + "\nE\n  exit 1\nfi\nexec '" + f.bin + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
	return wrapper
}

// appliesAPlan is true for the apply of a saved plan, and not for the one that
// only reads the resources again.
const appliesAPlan = `[ "$1" = apply ] && ! echo " $* " | grep -q -- " -refresh-only "`

func TestReportOfAFailedRollbackHasNoEngineText(t *testing.T) {
	f := newApplyFixture(t)
	id := f.apply(f.options("d")).Transaction.ID
	var log strings.Builder
	opt := f.rollbackOptions(id)
	opt.Engine, opt.Log = f.failingEngine(appliesAPlan), &log
	rep := f.rollback(opt)
	if rep.Result != report.NeedsAttention || rep.Transaction.Status != "PARTIAL" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	publishable(t, "rollback", rep)
	fd := rep.Findings[len(rep.Findings)-1]
	if fd.Code != "PARTIAL_APPLY" || !strings.Contains(fd.Message, "The rollback failed part way.") || !strings.Contains(fd.Message, "in the log of this run") {
		t.Errorf("%+v", fd)
	}
	if !strings.Contains(log.String(), leakedSecret) {
		t.Errorf("the log does not have what the engine printed:\n%s", log.String())
	}
}

// Recover reports what is in doubt and what is left without the words of an
// engine: neither those of the plan that it could not make, nor those of an
// import that failed.
func TestReportOfRecoverHasNoEngineText(t *testing.T) {
	t.Run("the plan of what is left fails", func(t *testing.T) {
		f := newApplyFixture(t)
		f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": changeOfD})
		id := f.dies(f.options("pr"))
		f.bin = f.failingEngine(`[ "$1" = plan ] && echo " $* " | grep -q -- "/check.plan "`)
		rep, log := f.recoverLogged(id)
		if rep.Result != report.NeedsAttention || len(rep.Findings) != 1 || rep.Findings[0].Code != "PARTIAL_APPLY" {
			t.Fatalf("%+v %+v\n%s", rep, rep.Findings, log)
		}
		publishable(t, "recover", rep)
		if !strings.Contains(log, leakedSecret) {
			t.Errorf("the log does not have what the engine printed:\n%s", log)
		}
	})
	t.Run("an import fails", func(t *testing.T) {
		f := newApplyFixture(t)
		f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": changeOfD})
		id := f.dies(f.options("pr"))
		created := createdID(t, f.c, id, "terraform_data.ok")
		f.bin = f.failingEngine(`[ "$1" = import ] && echo " $* " | grep -q -- " terraform_data.ok "`)
		rep, log := f.recoverLogged(id)
		if rep.Result != report.NeedsAttention || len(rep.Findings) != 1 || rep.Findings[0].Code != "IN_DOUBT" ||
			!strings.Contains(strings.Join(rep.Findings[0].Addresses, " "), "terraform_data.ok") {
			t.Fatalf("%+v %+v\n%s", rep, rep.Findings, log)
		}
		doc, _ := publishable(t, "recover", rep)
		// No rule names the type: neither the report nor the log has the ID
		// of the object, and the log says how to read it.
		if strings.Contains(doc, created) || strings.Contains(log, created) || !strings.Contains(log, "tfbraid show -object-ids "+id) || !strings.Contains(log, leakedSecret) {
			t.Errorf("the ID %s of the created object: in the report %t\n%s", created, strings.Contains(doc, created), log)
		}
		if why, doubt := doubtAbout(rep, "terraform_data.ok"); !doubt || !strings.Contains(why, "could not be imported") || strings.Contains(why, "terraform_data") {
			t.Errorf("the reason for terraform_data.ok: %q", why)
		}
	})
}

// Names of a pull request are data of a report, and code in its comment: an
// instance key can be any string.
func TestNamesOfTheChangeAreNoMarkup(t *testing.T) {
	f := newApplyFixture(t)
	const key = "k` @someone ![image](http://example.invalid/i.png) `"
	f.branch("keys", map[string]string{"keys.tf": `resource "terraform_data" "keyed" {
  for_each = toset([` + string(must(json.Marshal(key))) + `])
  input    = "x"
  provisioner "local-exec" {
    command = "exit 7"
  }
}`})
	planned := f.plan("keys", f.c)
	if planned.Result != report.OK || len(planned.Writes) != 1 || !strings.Contains(planned.Writes[0].Address, "@someone") || len(planned.Findings) != 1 {
		t.Fatalf("%+v", planned)
	}
	publishable(t, "plan", planned)
	applied := f.apply(f.options("keys"))
	if applied.Result != report.NeedsAttention || !strings.Contains(strings.Join(applied.Findings[len(applied.Findings)-1].Addresses, " "), "@someone") {
		t.Fatalf("%+v", applied)
	}
	publishable(t, "apply", applied)
	for _, rep := range []report.Report{planned, applied} {
		for _, fd := range rep.Findings {
			if strings.Contains(fd.Message, "someone") || strings.Contains(fd.Message, "keyed") {
				t.Errorf("%s: a name of the change is in a message: %s", fd.Code, fd.Message)
			}
		}
	}
}
