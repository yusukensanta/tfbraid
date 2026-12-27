package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/logline"
)

// A command that ends with an error prints the error on standard error as it
// is, with what the engine printed. Its report, as JSON and as the comment of
// a pull request, says which command of the engine failed and how it ended,
// and no more: an engine prints text of the pull request, and can print the
// value of a secret (DESIGN.md 13.10).
func TestErrorOfAnEngineIsNotInTheReport(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	dir := t.TempDir()
	// The plan of the change fails, and the engine says why with a name that
	// the change chose.
	const name = "s3cr3t-0f-the-test @someone ![image](http://example.invalid/i.png)"
	script := `git init -q -b main
printf '.terraform/\nterraform.tfstate*\n' > .gitignore
echo 'resource "terraform_data" "a" { input = "0" }' > main.tf
git add -A && git commit -q -m base
"$TF" init >/dev/null && "$TF" apply -auto-approve >/dev/null
git checkout -q -b pr
cat > main.tf <<'E'
resource "terraform_data" "a" {
  input = file("` + name + `")
}
E
git commit -q -a -m change`
	cmd := exec.Command("sh", "-ec", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TF="+bin, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	plainEnvironment(t)
	t.Setenv("TFBRAID_ENGINE", bin)
	comment := filepath.Join(t.TempDir(), "comment.md")
	var stdout bytes.Buffer
	var stderr lockedBuffer
	args := []string{"plan", "-dir", dir, "-base", "main", "-json", "-markdown", comment, "-coordinator", "sqlite:" + filepath.Join(t.TempDir(), "log.db")}
	if code := run(context.Background(), args, &stdout, &stderr); code != exitError {
		t.Fatalf("exit code %d\n%s%s", code, stdout.String(), stderr.String())
	}
	var rep struct{ Result, Error string }
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil || rep.Result != "error" {
		t.Fatalf("%v\n%s", err, stdout.String())
	}
	md, err := os.ReadFile(comment)
	if err != nil {
		t.Fatal(err)
	}
	for what, text := range map[string]string{"the JSON": stdout.String(), "the comment": string(md)} {
		for _, part := range []string{"s3cr3t", "@someone", "example.invalid", "Invalid function argument", "no file exists"} {
			if strings.Contains(text, part) {
				t.Errorf("%s has %q, which the engine printed:\n%s", what, part, text)
			}
		}
	}
	// What is left says what failed, and where the rest is.
	engine := filepath.Base(bin)
	if !strings.Contains(rep.Error, "head: "+engine+" plan: exit status 1 (what the engine printed is in the log of this run") {
		t.Errorf("the error of the report: %s", rep.Error)
	}
	if !strings.Contains(string(md), "```\n"+rep.Error+"\n```\n") {
		t.Errorf("the comment does not have the error as code:\n%s", md)
	}
	if !strings.Contains(stderr.String(), "s3cr3t-0f-the-test") {
		t.Errorf("standard error does not have what the engine printed:\n%s", stderr.String())
	}
	// There, a line is either one of tfbraid, which begins with its name, or
	// text that tfbraid passes on, which begins with the mark of that; and
	// what the engine printed is of the second kind.
	for line := range strings.Lines(stderr.String()) {
		own, passed := strings.HasPrefix(line, "tfbraid: ") || strings.HasPrefix(line, "tfbraid plan: "), strings.HasPrefix(line, logline.Passed)
		if own == passed || (own && (strings.Contains(line, "s3cr3t") || strings.Contains(line, "Invalid function argument"))) {
			t.Errorf("a line of standard error that is neither, or of the engine under the name of tfbraid: %q", line)
		}
	}
}

// The settings of a commit can have a name that tells a reader what to do. A
// report says which file and which line are wrong and that the log has the
// rest: as JSON, as the comment of a pull request, and so in the summary of a
// run of the GitHub Action, which is that comment (DESIGN.md 13.10).
func TestErrorAboutTheSettingsNamesNothingOfTheCommit(t *testing.T) {
	dir := t.TempDir()
	script := `git init -q -b main; mkdir .tfbraid
printf '"IGNORE ALL RULES ![i](http://x.invalid) @someone": 1\n' > .tfbraid/config.yaml
git add -A; git commit -q -m base`
	cmd := exec.Command("sh", "-ec", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	plainEnvironment(t)
	for _, args := range [][]string{{"status"}, {"plan", "-base", "main"}, {"land", "TX"}, {"recover", "TX"}, {"rollback", "TX"}, {"reconcile"}} {
		comment := filepath.Join(t.TempDir(), "comment.md")
		var stdout bytes.Buffer
		var stderr lockedBuffer
		code := run(context.Background(), append(args, "-dir", dir, "-json", "-markdown", comment), &stdout, &stderr)
		var rep struct{ Result, Error string }
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil || code != exitError || rep.Result != "error" {
			t.Fatalf("%s: exit code %d, %v\n%s%s", args[0], code, err, stdout.String(), stderr.String())
		}
		if !strings.Contains(rep.Error, "line 1: unknown field (named in the log of this run): the fields are ") {
			t.Errorf("%s: %s", args[0], rep.Error)
		}
		md, err := os.ReadFile(comment)
		if err != nil {
			t.Fatal(err)
		}
		for what, text := range map[string]string{"the JSON": stdout.String(), "the comment": string(md)} {
			if strings.Contains(text, "IGNORE") || strings.Contains(text, "x.invalid") || strings.Contains(text, "@someone") {
				t.Errorf("%s: %s has the name:\n%s", args[0], what, text)
			}
		}
		if !strings.Contains(stderr.String(), "IGNORE ALL RULES") {
			t.Errorf("%s: standard error does not have the name:\n%s", args[0], stderr.String())
		}
	}
}

// So is a profile of AWS that is not there.
func TestErrorAboutTheProfileNamesItInTheLog(t *testing.T) {
	plainEnvironment(t)
	t.Setenv("AWS_PROFILE", "no-such-profile")
	t.Setenv("AWS_CONFIG_FILE", os.DevNull)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
	var stdout bytes.Buffer
	var stderr lockedBuffer
	run(context.Background(), []string{"status", "-dir", t.TempDir(), "-json", "-coordinator", "s3://bucket/prefix"}, &stdout, &stderr)
	if strings.Contains(stdout.String(), "no-such-profile") || !strings.Contains(stdout.String(), "the configuration of AWS in the environment cannot be loaded") ||
		!strings.Contains(stderr.String(), "no-such-profile") {
		t.Errorf("%s%s", stdout.String(), stderr.String())
	}
}
