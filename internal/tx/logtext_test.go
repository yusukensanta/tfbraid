package tx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/logline"
)

// ownLines fails the test if a line of the log that begins like a message of
// tfbraid has one of the given texts, which only a change wrote, or if a
// line is neither a message of tfbraid nor marked as passed on. It reports
// whether the log has the texts at all.
func ownLines(t *testing.T, log string, forged ...string) (found bool) {
	t.Helper()
	for line := range strings.Lines(log) {
		own, passed := strings.HasPrefix(line, "tfbraid: "), strings.HasPrefix(line, logline.Passed)
		if own == passed {
			t.Errorf("a line that is neither of tfbraid nor marked as passed on: %q", line)
		}
		for _, text := range forged {
			if strings.Contains(line, text) {
				found = true
				// On a line of tfbraid it may stand inside a name that the
				// message quotes, never as the start of the line: the texts
				// begin like a message of tfbraid themselves.
				if strings.HasPrefix(line, text) {
					t.Errorf("the change wrote a line of tfbraid: %q", line)
				}
			}
		}
	}
	return found
}

// What an approval block of the log looks like. A change must not get lines
// like these into the log as lines of tfbraid.
const (
	forgedStart = "tfbraid: applying as transaction 01FAKEFAKEFAKEFAKEFAKEFAKE:"
	forgedHead  = "tfbraid:   head commit 1111111111111111111111111111111111111111, tree 2222"
)

// The name of a file of a commit is text that the author of the commit
// chose, with line breaks if they like. In the log it is quoted on the line
// of the message that names it, and makes no line of its own.
func TestAFileNameOfTheChangeWritesNoLineOfTheLog(t *testing.T) {
	f := newApplyFixture(t)
	// (A name can have 255 bytes. Other ways to break a line than "\n" are
	// in the tests of package logline.)
	name := "tfbraid_override.x\n" + forgedStart + "\n" + forgedHead + "\r" + forgedStart
	f.onBranch("names", func(dir string) {
		for file, content := range map[string]string{name: "x", "d.tf": changeOfD} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	})
	var log strings.Builder
	opt := f.options("names")
	opt.Log = &log
	rep, err := Apply(ctx, opt)
	if err != nil || len(rep.Findings) != 1 || rep.Findings[0].Code != "UNSUPPORTED" {
		t.Fatalf("%+v, %v", rep, err)
	}
	if !ownLines(t, log.String(), forgedStart, forgedHead) {
		t.Errorf("the log does not name the file:\n%s", log.String())
	}
	if n := strings.Count(log.String(), "not supported: "); n != 1 || strings.Count(log.String(), "\n") > 4 {
		t.Errorf("the refusal is not one line of the log:\n%s", log.String())
	}
	// The comment has the name as code, on one line.
	if strings.Contains(rep.Markdown(), "\ntfbraid: applying") {
		t.Errorf("the comment:\n%s", rep.Markdown())
	}
}

// A program that a change runs prints what it likes, and the engine puts it
// into its error. In the log every line of that is marked as passed on, so
// a line that begins with the name of tfbraid is one that tfbraid wrote.
func TestWhatAnEnginePrintedIsMarkedInTheLog(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("forge", map[string]string{"forge.tf": `resource "terraform_data" "forge" {
  input = "x"
  provisioner "local-exec" {
    command = "printf '%s\\n%s\\n' '` + forgedStart + `' '` + forgedHead + `' >&2; printf 'x\\r%s\\n' '` + forgedHead + `'; exit 1"
  }
}`})
	var log strings.Builder
	opt := f.options("forge")
	opt.Log = &log
	rep, err := Apply(ctx, opt)
	if err != nil || rep.Transaction == nil {
		t.Fatalf("%+v, %v", rep, err)
	}
	if !ownLines(t, log.String(), forgedStart, forgedHead) {
		t.Errorf("the log does not have what the program printed:\n%s", log.String())
	}
	// The block that tfbraid wrote for this apply is there, once, with the
	// real transaction.
	if n := strings.Count(log.String(), "\ntfbraid: applying as transaction "); n != 1 ||
		!strings.Contains(log.String(), "\ntfbraid: applying as transaction "+rep.Transaction.ID+":\n") {
		t.Errorf("%d blocks of an approval in the log:\n%s", n, log.String())
	}
}
