package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// The commands that only read (DESIGN.md 13.6), each with what it needs to
// get as far as the coordinator. applying is a transaction that the log may
// have; a plan stops later, at the engine, which is not there.
const applying = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

func readingCommands(repo string) map[string][]string {
	return map[string][]string{
		"plan":               {"plan", "-dir", repo, "-base", "main"},
		"status":             {"status", "-dir", repo},
		"status -json":       {"status", "-dir", repo, "-json"},
		"export":             {"export", "-dir", repo},
		"export prometheus":  {"export", "-dir", repo, "-format", "prometheus"},
		"reconcile -dry-run": {"reconcile", "-dir", repo, "-dry-run"},
		"recover -show":      {"recover", "-dir", repo, "-show", applying},
	}
}

// aRepository is a root module with a change that is checked out, and no
// engine: the ones in PATH fail.
func aRepository(t *testing.T) string {
	t.Helper()
	plainEnvironment(t)
	fakeEngines(t)
	return gitRepository(t, `
echo 'resource "terraform_data" "a" { input = "0" }' > main.tf
echo .terraform > .gitignore && git add -A && git commit -q -m base
git checkout -q -b pr
echo 'resource "terraform_data" "a" { input = "1" }' > main.tf
git commit -q -a -m change`)
}

// files is what a directory holds: the name, the size, the time of the last
// change, and a digest of the content of every file in it, but for what git
// keeps of a repository.
func files(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		if e.Name() == ".git" {
			continue // a plan adds and removes a work tree there
		}
		sum := ""
		if !e.IsDir() {
			body, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(body)
			sum = hex.EncodeToString(digest[:8])
		}
		fmt.Fprintf(&out, "%s %d %s %s\n", e.Name(), info.Size(), info.ModTime().Format(time.RFC3339Nano), sum)
	}
	return out.String()
}

// aLog makes a log with a transaction whose process went silent during its
// apply, an attempt, and a verification, and returns its place.
func aLog(t *testing.T, path string) string {
	t.Helper()
	c, err := sqlite.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fill(t, c)
	return "sqlite:" + path
}

func fill(t *testing.T, c coord.Coordinator) {
	t.Helper()
	ctx, began, opt := t.Context(), time.Now().Add(-time.Hour), registry.DefaultOptions()
	if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		reg, _, err := registry.Reserve(reg, coordtest.Tx(applying, "terraform_data.a"), false, began, opt)
		if err != nil {
			return reg, err
		}
		return registry.Advance(reg, applying, 1, registry.Applying, began, opt)
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.AppendEvent(ctx, applying, coord.Event{At: began, Type: "apply_start", Address: "terraform_data.a", Action: "update"}); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordAttempt(ctx, coordtest.Attempt(began, 1)); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordVerification(ctx, coord.Verification{Seq: 1, CommitSHA: "c0ffee", Checked: 1, At: began}); err != nil {
		t.Fatal(err)
	}
}

func runCommand(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errs bytes.Buffer
	code = run(context.Background(), args, &out, &errs)
	return code, out.String(), errs.String()
}

// A command that only reads leaves a place without a log as it is: no file,
// and no directory for one. It names the place, and has nothing on standard
// output that could be taken for an answer. A dry run of reconcile goes on.
// Only a plan makes a log, to hold the key for its digest, and says so.
func TestReadingCommandsMakeNoLog(t *testing.T) {
	for name, args := range readingCommands("") {
		for _, place := range []string{"given", "beside the state"} {
			t.Run(name+", "+place, func(t *testing.T) {
				repo := aRepository(t)
				args := append([]string{}, args...)
				args[2] = repo
				dir, path := t.TempDir(), filepath.Join(repo, ".terraform", "tfbraid.db")
				if place == "given" {
					path = filepath.Join(dir, "typo.db")
					args = append(args, "-coordinator", "sqlite:"+path)
				}
				before := files(t, repo)
				code, stdout, stderr := runCommand(t, args...)
				if code != exitError {
					t.Errorf("exit code %d\n%s%s", code, stdout, stderr)
				}
				if args[0] == "plan" {
					// It went on to the engine, which is not there.
					if !exists(path) || strings.Count(stderr, "there was no log at sqlite:"+path+": this plan made one") != 1 ||
						!strings.Contains(stderr, "Nothing was ever reserved there, so no conflicts are forecast") || !strings.Contains(stderr, "version: exit status 1") {
						t.Errorf("made a log: %t\n%s", exists(path), stderr)
					}
					return
				}
				if exists(path) || files(t, dir) != "" || files(t, repo) != before {
					t.Errorf("the command left something behind:\n%s%s", files(t, dir), files(t, repo))
				}
				if !strings.Contains(stderr, "nothing was ever written") || !strings.Contains(stderr, "sqlite:"+path) {
					t.Errorf("the place without a log is not named: %s", stderr)
				}
				switch {
				case args[0] == "reconcile":
					// It went on to the engine.
					if !strings.Contains(stderr, "tfbraid reconcile: warning: ") || !strings.Contains(stderr, "version: exit status 1") {
						t.Errorf("stderr = %s", stderr)
					}
				case strings.HasSuffix(name, "-json"):
					var rep struct {
						Result       string
						Transactions []struct{}
					}
					if err := json.Unmarshal([]byte(stdout), &rep); err != nil || rep.Result != "error" || rep.Transactions != nil {
						t.Errorf("%v\n%s", err, stdout)
					}
				case stdout != "":
					t.Errorf("stdout = %s", stdout)
				}
			})
		}
	}
}

// older takes a log back to the schema that tfbraid v0.1.0 wrote, version 4:
// it had no attempts.
func older(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, statement := range []string{"DROP TABLE attempts", "PRAGMA user_version = 4"} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(statement, err)
		}
	}
}

// A command that only reads changes nothing of a log: not its content, not
// the time of its last change, and no file appears beside it. That holds for
// a log of this version and for one of an older schema, which is read where
// it has what the command asks for and is never migrated.
func TestReadingCommandsLeaveTheLogAsItWas(t *testing.T) {
	for _, schema := range []string{"this version", "older"} {
		for name, args := range readingCommands("") {
			t.Run(schema+", "+name, func(t *testing.T) {
				repo := aRepository(t)
				args := append([]string{}, args...)
				args[2] = repo
				dir := t.TempDir()
				where := aLog(t, filepath.Join(dir, "log.db"))
				if schema == "older" {
					older(t, filepath.Join(dir, "log.db"))
				}
				before := files(t, dir)
				code, stdout, stderr := runCommand(t, append(args, "-coordinator", where)...)
				if got := files(t, dir); got != before {
					t.Errorf("the log changed:\n%s\nbefore:\n%s", got, before)
				}
				refused := strings.Contains(stderr, "schema version 4") && strings.Contains(stderr, "version 5") && strings.Contains(stderr, "command that writes")
				switch {
				case args[0] == "plan":
					// As far as the engine, which is not there.
					if code != exitError || refused || strings.Contains(stderr, "nothing was ever written") {
						t.Errorf("exit code %d\n%s", code, stderr)
					}
				case args[0] == "status":
					if code != exitOK || !strings.Contains(stdout, applying) || !strings.Contains(stdout, "QUARANTINED") {
						t.Errorf("exit code %d\n%s%s", code, stdout, stderr)
					}
				case args[0] == "recover":
					if code != 4 || !strings.Contains(stdout, applying) {
						t.Errorf("exit code %d\n%s%s", code, stdout, stderr)
					}
				case args[0] == "export" && schema == "older":
					// The attempts came with version 5: there is nothing to count.
					if code != exitError || stdout != "" || !refused {
						t.Errorf("exit code %d\n%s%s", code, stdout, stderr)
					}
				case args[0] == "export":
					if code != exitOK || !strings.Contains(stdout, "tfbraid_attempts") && !strings.Contains(stdout, `"attempts"`) || stderr != "" {
						t.Errorf("exit code %d\n%s%s", code, stdout, stderr)
					}
				default:
					// A dry run of reconcile gets to the engine, too.
					if code != exitError || refused || strings.Contains(stderr, "nothing was ever written") {
						t.Errorf("exit code %d\n%s", code, stderr)
					}
				}
			})
		}
	}
}

const holdEnv = "TFBRAID_TEST_HOLD_LOG"

// TestMain is also the process that holds a log open and writes to it: it
// reserves the log, says so, and keeps its change uncommitted until its
// standard input ends.
func TestMain(m *testing.M) {
	path := os.Getenv(holdEnv)
	if path == "" {
		os.Exit(m.Run())
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate")
	if err == nil {
		var tx *sql.Tx
		if tx, err = db.Begin(); err == nil {
			_, err = tx.Exec("UPDATE registry SET version = version + 100")
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println("holding")
	os.Stdin.Read(make([]byte, 1))
	os.Exit(0) // without a commit
}

// While another process holds the log for writing, a command that only reads
// is answered with what was committed last.
func TestReadingCommandsBesideAWriter(t *testing.T) {
	repo, dir := aRepository(t), t.TempDir()
	where := aLog(t, filepath.Join(dir, "log.db"))
	writer := exec.Command(os.Args[0])
	writer.Env = append(os.Environ(), holdEnv+"="+filepath.Join(dir, "log.db"))
	stdin, err := writer.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := writer.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	writer.Stderr = os.Stderr
	if err := writer.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close()
		writer.Wait()
	}()
	if said := make([]byte, 7); true {
		if _, err := stdout.Read(said); err != nil || string(said) != "holding" {
			t.Fatalf("the writer said %q, %v", said, err)
		}
	}
	began := time.Now()
	for name, want := range map[string]int{"status": exitOK, "export": exitOK, "recover -show": 4} {
		code, out, errs := runCommand(t, append(readingCommands(repo)[name], "-coordinator", where)...)
		if code != want || name != "export" && !strings.Contains(out, applying) {
			t.Errorf("%s: exit code %d\n%s%s", name, code, out, errs)
		}
	}
	// Not after waiting for the writer to give up, which it never does.
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the commands took %s", took)
	}
}

// On a runner that GitHub hosts, a SQLite coordinator is refused for a
// command that writes, and only warned about for one that reads: that is one
// question, with one answer for every command (DESIGN.md 13.11).
func TestReadingCommandsOnAHostedRunner(t *testing.T) {
	repo := aRepository(t)
	where := aLog(t, filepath.Join(t.TempDir(), "log.db"))
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
	const refusal = "a SQLite coordinator is a file on this runner"
	for name, args := range readingCommands(repo) {
		_, _, stderr := runCommand(t, append(args, "-coordinator", where)...)
		if !strings.Contains(stderr, "tfbraid "+args[0]+": warning: "+refusal) {
			t.Errorf("%s was refused, or not warned:\n%s", name, stderr)
		}
	}
	for name, args := range map[string][]string{
		"reconcile":       {"reconcile", "-dir", repo},
		"reconcile apply": {"reconcile", "-dir", repo, "-apply"},
		"recover":         {"recover", "-dir", repo, applying},
		"recover release": {"recover", "-dir", repo, "-release", applying},
		"forget the base": {"recover", "-dir", repo, "-forget-base"},
	} {
		code, _, stderr := runCommand(t, append(args, "-coordinator", where)...)
		if code != exitError || !strings.Contains(stderr, "tfbraid "+args[0]+": "+refusal) {
			t.Errorf("%s was not refused: exit code %d\n%s", name, code, stderr)
		}
	}
}

// The same rule in object storage (DESIGN.md 13.6): a place where nothing was
// ever written is an error for the commands whose answer is what the log
// holds; a plan and a dry run of reconcile go on and say so. A registry that
// is gone where the place was written is an error for all of them. The store
// answers reads only: anything else fails the test.
func TestReadingCommandsWithoutALogInObjectStorage(t *testing.T) {
	for state, objects := range map[string]map[string]any{
		"never written":    {},
		"registry deleted": {"probe.json": map[string]string{"purpose": "x"}, "attempts/" + applying + ".json": coordtest.Attempt(time.Now(), 1)},
	} {
		for name, args := range readingCommands("") {
			t.Run(state+", "+name, func(t *testing.T) {
				repo := aRepository(t)
				args := append([]string{}, args...)
				args[2] = repo
				readOnlyStore(t, "/log/team/scope/", objects)
				code, stdout, stderr := runCommand(t, append(args, "-coordinator", "s3://log/team/scope")...)
				if code != exitError || stdout != "" && !strings.HasSuffix(name, "-json") {
					t.Errorf("exit code %d\n%s%s", code, stdout, stderr)
				}
				switch {
				case state == "registry deleted":
					if !strings.Contains(stderr, "registry.json was deleted") {
						t.Errorf("stderr = %s", stderr)
					}
				case args[0] == "plan", args[0] == "reconcile":
					if !strings.Contains(stderr, "warning: the coordinator s3://log/team/scope has no log: nothing was ever written there") || !strings.Contains(stderr, "version: exit status 1") {
						t.Errorf("stderr = %s", stderr)
					}
				default:
					if !strings.Contains(stderr, "nothing was ever written") || !strings.Contains(stderr, "s3://log/team/scope") {
						t.Errorf("stderr = %s", stderr)
					}
				}
			})
		}
	}
}

// With a log in object storage, showing a transaction whose lease has run
// out sends no write: it is told as QUARANTINED and stays as it is.
func TestRecoverShowOnlyReadsObjectStorage(t *testing.T) {
	repo := aRepository(t)
	began, opt := time.Now().Add(-time.Hour), registry.DefaultOptions()
	reg, _, err := registry.Reserve(registry.New(), coordtest.Tx(applying, "terraform_data.a"), false, began, opt)
	if err == nil {
		reg, err = registry.Advance(reg, applying, 1, registry.Applying, began, opt)
	}
	if err != nil {
		t.Fatal(err)
	}
	readOnlyStore(t, "/log/team/scope/", map[string]any{"registry.json": map[string]any{"writes": []string{}, "registry": reg}})
	code, stdout, stderr := runCommand(t, "recover", "-dir", repo, "-show", applying, "-coordinator", "s3://log/team/scope")
	if code != 4 || !strings.Contains(stdout, applying) || !strings.Contains(stdout, "QUARANTINED") {
		t.Errorf("exit code %d\n%s%s", code, stdout, stderr)
	}
}
