package main

import (
	"crypto/rand"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// An address of Postgres is a place and nothing else. One with a user, a
// password, or an option is refused before anything is opened, and is
// repeated nowhere: not in the log, and not in a report.
func TestAddressesOfPostgres(t *testing.T) {
	plainEnvironment(t)
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	const written = "is written postgres://host:port/database/schema"
	for _, where := range []string{
		"postgres://role:HIDDEN@db.example.com/tfbraid/prod",
		"postgres://role:HIDDEN@db.example.com:5432/tfbraid/prod",
		"postgres://:HIDDEN@db.example.com/tfbraid/prod",
		"postgres://HIDDEN@db.example.com/tfbraid/prod",
		"postgres://db.example.com/tfbraid/prod?password=HIDDEN",
		"postgres://db.example.com/tfbraid/prod?sslmode=disable&x=HIDDEN",
		"postgres://db.example.com/tfbraid?password=HIDDEN",
		"postgres://db.example.com/tfbraid?options=HIDDEN/prod",
		"postgresql://role:HIDDEN@db.example.com/tfbraid/prod",
		"postgresql://db.example.com/tfbraid/HIDDEN",
		"POSTGRES://db.example.com/tfbraid/HIDDEN",
		"postgres:host=db.example.com user=role password=HIDDEN dbname=tfbraid",
		"postgres://db.example.com/tfbraid/HIDDEN-1",
		"postgres://db.example.com/tfbraid/pg_hidden",
		"postgres://db.example.com,HIDDEN.example.com/tfbraid/prod",
		"postgres://db.example.com/tfbraid",
		"pg://db.example.com/tfbraid/HIDDEN",
	} {
		for _, args := range [][]string{{"status"}, {"status", "-json"}, {"plan", "-base", "main"}, {"apply", "-base", "main", "-auto-approve", "-json"}} {
			code, stdout, stderr := runCommand(t, append(args, "-coordinator", where)...)
			if code != exitError || !strings.Contains(stderr, written) || strings.Contains(strings.ToUpper(stdout+stderr), "HIDDEN") {
				t.Errorf("%s, %v: exit code %d; want %q\n%s%s", where, args, code, written, stdout, stderr)
			}
		}
	}
	// As a setting, too.
	t.Setenv("TFBRAID_COORDINATOR", "postgres://role:HIDDEN@db.example.com/tfbraid/prod")
	if code, stdout, stderr := runCommand(t, "status", "-json"); code != exitError || !strings.Contains(stderr, "the value of TFBRAID_COORDINATOR is no address of a coordinator: a coordinator in Postgres "+written) || strings.Contains(stdout+stderr, "HIDDEN") {
		t.Errorf("exit code %d\n%s%s", code, stdout, stderr)
	}
	t.Setenv("TFBRAID_COORDINATOR", "")

	// Nobody listens there. The password of the environment is in nothing
	// that is said, and a report has neither the address nor the role.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "postgres://" + l.Addr().String() + "/tfbraid/prod"
	l.Close()
	t.Setenv("PGUSER", "role_of_the_job")
	t.Setenv("PGPASSWORD", "HIDDEN-password")
	for _, args := range [][]string{{"status", "-json"}, {"apply", "-base", "main", "-auto-approve", "-json"}} {
		code, stdout, stderr := runCommand(t, append(args, "-coordinator", closed)...)
		if code != exitError || !strings.Contains(stderr, "open the log in Postgres") || strings.Contains(stdout+stderr, "HIDDEN") {
			t.Errorf("%v: exit code %d\n%s%s", args, code, stdout, stderr)
		}
		if !strings.Contains(stdout, "open the log in Postgres: the connection failed") || strings.Contains(stdout, "127.0.0.1") || strings.Contains(stdout, "role_of_the_job") {
			t.Errorf("%v: the report:\n%s", args, stdout)
		}
	}

	// A file with the password that the repository has is one that a change
	// can have made.
	repo := gitRepository(t, `
echo 'resource "terraform_data" "a" {}' > a.tf
echo '*:*:*:*:HIDDEN' > pgpass
git add -A && git commit -q -m base`)
	t.Setenv("PGPASSFILE", filepath.Join(repo, "pgpass"))
	t.Chdir(repo)
	if code, stdout, stderr := runCommand(t, "status", "-coordinator", closed); code != exitError || !strings.Contains(stderr, "the settings for Postgres in the environment") || !strings.Contains(stderr, "is one of the repository") || strings.Contains(stdout+stderr, "HIDDEN") {
		t.Errorf("exit code %d\n%s%s", code, stdout, stderr)
	}
}

// A change from plan to land with the coordinator in Postgres, on the server
// that TFBRAID_POSTGRES_TEST names (host:port/database). The password of the
// environment gets into no report and no log.
func TestFlowWithPostgres(t *testing.T) {
	server := os.Getenv("TFBRAID_POSTGRES_TEST")
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if server == "" || bin == "" {
		t.Skip("TFBRAID_POSTGRES_TEST and TFBRAID_TEST_ENGINE are not both set")
	}
	bin, err := exec.LookPath(bin)
	if err == nil {
		bin, err = filepath.Abs(bin)
	}
	if err != nil {
		t.Fatal(err)
	}
	plainEnvironment(t)
	repo := gitRepository(t, `
printf '.terraform/\n.terraform.lock.hcl\nterraform.tfstate*\n' > .gitignore
echo 'resource "terraform_data" "a" { input = "0" }' > a.tf
git add -A && git commit -q -m base
'`+bin+`' init >/dev/null && '`+bin+`' apply -auto-approve >/dev/null
git checkout -q -b change
echo 'resource "terraform_data" "a" { input = "1" }' > a.tf
git commit -q -a -m change`)
	// The passwords that the job has: that of the variable, and those of the file.
	secrets := []string{os.Getenv("PGPASSWORD")}
	if file, err := os.ReadFile(os.Getenv("PGPASSFILE")); err == nil {
		for line := range strings.Lines(string(file)) {
			fields := strings.Split(strings.TrimSpace(line), ":")
			secrets = append(secrets, fields[len(fields)-1])
		}
	}
	secrets = slices.DeleteFunc(secrets, func(s string) bool { return len(s) < 4 })
	said := func(all string) bool {
		return slices.ContainsFunc(secrets, func(s string) bool { return strings.Contains(all, s) })
	}
	where := "postgres://" + server + "/t_" + strings.ToLower(rand.Text())
	comment := filepath.Join(t.TempDir(), "comment.md")
	tfbraid := func(args ...string) (stdout, stderr string) {
		t.Helper()
		code, stdout, stderr := runCommand(t, append(args, "-coordinator", where)...)
		if code != exitOK {
			t.Fatalf("%v: exit code %d\n%s%s", args, code, stdout, stderr)
		}
		text, _ := os.ReadFile(comment)
		if all := stdout + stderr + string(text); said(all) {
			t.Errorf("%v: the password is in what it says:\n%s", args, all)
		}
		return stdout, stderr
	}
	// Before anything: a command that only reads says that nothing is there,
	// and makes nothing.
	if code, stdout, stderr := runCommand(t, "status", "-dir", repo, "-coordinator", where); code != exitError || !strings.Contains(stderr, "nothing was ever recorded at the coordinator "+where) || said(stdout+stderr) {
		t.Errorf("status before anything: exit code %d\n%s%s", code, stdout, stderr)
	}
	// The first plan makes the tables, to hold the key for its digest.
	planned, stderr := tfbraid("plan", "-dir", repo, "-base", "main", "-engine", bin, "-json", "-markdown", comment, "-pr", "o/r#1")
	if !strings.Contains(stderr, "there was no log at "+where+", and this plan made one") || !strings.Contains(planned, `"plan_digest": "sha256:`) {
		t.Errorf("the first plan:\n%s%s", planned, stderr)
	}
	if _, stderr := tfbraid("plan", "-dir", repo, "-base", "main", "-engine", bin, "-pr", "o/r#1"); strings.Contains(stderr, "this plan made one") || !strings.Contains(stderr, "nothing was ever recorded at the coordinator "+where) {
		t.Errorf("the second plan:\n%s", stderr)
	}
	if out, _ := tfbraid("apply", "-dir", repo, "-base", "main", "-engine", bin, "-auto-approve", "-pr", "o/r#1", "-json", "-markdown", comment); !strings.Contains(out, "COMMITTED") {
		t.Errorf("%s", out)
	}
	// A plan sees what the apply holds, and says no more that nothing is there.
	if code, stdout, stderr := runCommand(t, "plan", "-dir", repo, "-base", "main", "-engine", bin, "-pr", "o/r#2", "-coordinator", where); code != 3 || !strings.Contains(stdout, "WRITE_WRITE") || strings.Contains(stderr, "nothing was ever recorded") {
		t.Errorf("a plan after the apply: exit code %d\n%s%s", code, stdout, stderr)
	}
	gitScript(t, repo, "git checkout -q main && git merge -q change")
	tfbraid("land", "-dir", repo, "-engine", bin, "-pr", "o/r#1")
	out, _ := tfbraid("status", "-dir", repo, "-since", "1h", "-pr", "o/r#1", "-json")
	if !strings.Contains(out, "LANDED") {
		t.Errorf("%s", out)
	}
	if out, _ := tfbraid("export", "-dir", repo, "-since", "1h"); !strings.Contains(out, "committed") {
		t.Errorf("export:\n%s", out)
	}
}
