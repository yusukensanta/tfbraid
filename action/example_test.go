//go:build !windows

package action

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The example of an apply in docs/usage.md begins with a job that shows the
// reviewer what is to be applied. Its script runs here as the page has it.

type exampleJob struct {
	Needs       string
	If          string
	Environment string
	Permissions map[string]string
	Steps       []struct {
		Uses, Run string
		Env       map[string]string
	}
}

// exampleOf returns the jobs of the workflow of that name on the page.
func exampleOf(t *testing.T, name string) map[string]exampleJob {
	t.Helper()
	page, err := os.ReadFile(filepath.Join("..", "docs", "usage.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(page), "\n```yaml\nname: "+name+"\n")
	text, _, closed := strings.Cut(rest, "\n```\n")
	if !found || !closed {
		t.Fatalf("docs/usage.md has no workflow %q", name)
	}
	var workflow struct{ Jobs map[string]exampleJob }
	if err := yaml.Unmarshal([]byte(text), &workflow); err != nil {
		t.Fatal(err)
	}
	return workflow.Jobs
}

func TestExampleShowsTheReviewerWhatWasChecked(t *testing.T) {
	jobs := exampleOf(t, "tfbraid apply")
	check, apply := jobs["check"], jobs["apply"]
	if check.Environment != "" || len(check.Permissions) != 1 || check.Permissions["pull-requests"] != "read" || len(check.Steps) != 1 || check.Steps[0].Uses != "" {
		t.Errorf("the job check has more than it needs: %+v", check)
	}
	if apply.Needs != "check" || apply.Environment != "tfbraid-apply" {
		t.Errorf("the job apply needs %q, in the environment %q", apply.Needs, apply.Environment)
	}
	if want := "${{ !cancelled() && needs.apply.result != 'skipped' }}"; jobs["comment"].If != want {
		t.Errorf("the job comment runs if %q", jobs["comment"].If)
	}
	step := check.Steps[0]
	if strings.Contains(step.Run, "${{") {
		t.Error("the script has an expression in its text, which would be run as code")
	}
	for name, value := range map[string]string{"NUMBER": "${{ inputs.pr }}", "COMMIT": "${{ inputs.commit }}", "DIGEST": "${{ inputs.digest }}", "BASE": "main"} {
		if step.Env[name] != value {
			t.Errorf("%s is %q", name, step.Env[name])
		}
	}

	const pull = `{"state": "open", "head": {"sha": "` + approvedCommit + `", "repo": {"id": 99}}, "base": {"ref": "main"}}`
	run := func(t *testing.T, input, value, answer string) (out, summary string, code int) {
		a := newAction(t, "plan")
		// As gh does it: the answer through the program of --jq.
		gh := "#!/usr/bin/env bash\necho \"$*\" >>\"$FAKE/gh\"\n[ \"$2\" = repos/o/r/pulls/7 ] || exit 1\njq -r \"$4\" <\"$FAKE/pull.json\"\n"
		for name, content := range map[string]string{"bin/gh": gh, "pull.json": answer, "check.sh": step.Run} {
			if err := os.WriteFile(filepath.Join(a.fake, name), []byte(content), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		env := map[string]string{
			"PATH": a.env["PATH"], "FAKE": a.fake, "GITHUB_REPOSITORY": "o/r", "GITHUB_REPOSITORY_ID": "99", "GITHUB_SERVER_URL": "https://github.com",
			"GITHUB_STEP_SUMMARY": a.env["GITHUB_STEP_SUMMARY"], "NUMBER": "7", "COMMIT": approvedCommit, "DIGEST": approvedDigest, "BASE": "main",
		}
		if input != "" {
			env[input] = value
		}
		// A step without "shell" is run with bash -e.
		cmd := exec.Command("bash", "-e", filepath.Join(a.fake, "check.sh"))
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		raw, err := cmd.CombinedOutput()
		if err != nil {
			code = 1
		}
		return string(raw), a.read("summary"), code
	}

	out, summary, code := run(t, "", "", pull)
	want := "### To be applied, if you approve\n\n- Pull request: https://github.com/o/r/pull/7, for `main`\n" +
		"- Commit: https://github.com/o/r/commit/" + approvedCommit + "\n- Plan digest: `" + approvedDigest + "`\n"
	if code != 0 || summary != want {
		t.Errorf("exit %d\n%s\nsummary:\n%s", code, out, summary)
	}
	for name, c := range map[string]struct{ input, value, from, to, want string }{
		"a number with a text":    {"NUMBER", "7 at " + approvedCommit, "", "", "pr is not"},
		"a number with a line":    {"NUMBER", "7\nx", "", "", "pr is not"},
		"a branch":                {"COMMIT", "main", "", "", "commit is not the full ID"},
		"a commit with a text":    {"COMMIT", approvedCommit + " x", "", "", "commit is not the full ID"},
		"a digest with a text":    {"DIGEST", approvedDigest + " x", "", "", "digest is not"},
		"a digest without a name": {"DIGEST", approvedDigest[7:], "", "", "digest is not"},
		"another commit":          {"COMMIT", strings.Repeat("e", 40), "", "", "the commit is not the last one"},
		"closed":                  {"", "", `"open"`, `"closed"`, "the commit is not the last one"},
		"a fork":                  {"", "", `{"id": 99}`, `{"id": 98}`, "the commit is not the last one"},
		"a fork that is gone":     {"", "", `{"id": 99}`, `null`, "the commit is not the last one"},
		"another branch":          {"", "", `"main"`, `"release"`, "the commit is not the last one"},
		"another pull request":    {"NUMBER", "8", "", "", "cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			answer := pull
			if c.from != "" {
				answer = strings.Replace(pull, c.from, c.to, 1)
			}
			out, summary, code := run(t, c.input, c.value, answer)
			if code != 1 || !strings.HasPrefix(out, "::error::") || !strings.Contains(out, c.want) || summary != "" {
				t.Errorf("exit %d\n%s\nsummary:\n%s", code, out, summary)
			}
		})
	}
}
