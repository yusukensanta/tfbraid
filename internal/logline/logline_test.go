package logline

import (
	"errors"
	"strings"
	"sync"
	"testing"
)

// A name that a change chose cannot end the line of a message, start a line
// of its own, or turn the text around: it is on the line of the message, with
// its controls as escapes.
func TestANameStaysOnTheLine(t *testing.T) {
	for name, want := range map[string]string{
		"main.tf":                             "main.tf",
		"日本語 ok.tf":                           "日本語 ok.tf",
		"a\ttab":                              "a\ttab",
		"x\ntfbraid: applying":                `x\ntfbraid: applying`,
		"x\r\ntfbraid: applying":              `x\r\ntfbraid: applying`,
		"x\rtfbraid: applying":                `x\rtfbraid: applying`,
		"x\u2028tfbraid: y":                   `x\u2028tfbraid: y`,
		"x\u2029y":                            `x\u2029y`,
		"x\u0085y":                            `x\u0085y`,
		"x\u202egnp.exe":                      `x\u202egnp.exe`,
		"x\u2066y\u2069":                      `x\u2066y\u2069`,
		"x\u200fy":                            `x\u200fy`,
		"x\x1b[1A\x1b[2Ktfbraid: over":        `x\x1b[1A\x1b[2Ktfbraid: over`,
		"x\x00y\x07\x7f":                      `x\x00y\a\x7f`,
		"x\xffy":                              `x\xffy`,
		"x\u00a0y":                            `x\u00a0y`,
		`a "quoted" \n that is no line break`: `a "quoted" \n that is no line break`,
	} {
		if got := OneLine(name); got != want {
			t.Errorf("%q: %s, want %s", name, got, want)
		}
		var log strings.Builder
		Printf(&log, "tfbraid: ", "the file %s is refused", name)
		if log.String() != "tfbraid: the file "+want+" is refused\n" {
			t.Errorf("%q: the log is %q", name, log.String())
		}
	}
}

// What an engine printed comes inside an error, with its own lines. Each of
// them is behind the mark of text that is passed on, so none begins like a
// message of tfbraid, whatever it says.
func TestTheLinesOfAnErrorArePassedOn(t *testing.T) {
	printed := "terraform apply: exit status 1\n" +
		"tfbraid: applying as transaction 01FAKE:\n" +
		"tfbraid:   head commit 1111111111111111111111111111111111111111, tree 2222\r\n" +
		"\n" +
		"over\rtfbraid: written\x1b[2K\n" +
		"sep\u2028tfbraid: after a separator\n"
	var log strings.Builder
	Printf(&log, "tfbraid: ", "the apply failed: %v", errors.New(printed))
	want := "tfbraid: the apply failed: terraform apply: exit status 1\n" +
		"  | tfbraid: applying as transaction 01FAKE:\n" +
		"  | tfbraid:   head commit 1111111111111111111111111111111111111111, tree 2222\n" +
		"  | \n" +
		`  | over\rtfbraid: written\x1b[2K` + "\n" +
		`  | sep\u2028tfbraid: after a separator` + "\n"
	if log.String() != want {
		t.Errorf("the log:\n%s\nwant:\n%s", log.String(), want)
	}
	for i, line := range strings.Split(strings.TrimSuffix(log.String(), "\n"), "\n") {
		if (i == 0) != strings.HasPrefix(line, "tfbraid") || (i > 0) != strings.HasPrefix(line, Passed) {
			t.Errorf("line %d: %q", i, line)
		}
	}
	// Quoted, a name also shows where it ends.
	log.Reset()
	Printf(&log, "tfbraid: ", "module %q from %q", "k\ntfbraid: x", `a "b" c`+"\u2028")
	if log.String() != `tfbraid: module "k\ntfbraid: x" from "a \"b\" c\u2028"`+"\n" {
		t.Errorf("%q", log.String())
	}
	// A message without arguments is written as it is.
	log.Reset()
	Printf(&log, "tfbraid plan: ", "warning: %d of %s", 2, "x")
	Printf(&log, "tfbraid: ", "done")
	if log.String() != "tfbraid plan: warning: 2 of x\ntfbraid: done\n" {
		t.Errorf("%q", log.String())
	}
}

// Two that log at once write one after the other, also to what cannot be
// written to by two: every message arrives whole.
func TestMessagesOfTwoAtOnceArriveWhole(t *testing.T) {
	var log strings.Builder
	var wg sync.WaitGroup
	const writers, messages = 8, 500
	for range writers {
		wg.Go(func() {
			for range messages {
				Printf(&log, "tfbraid: ", "planning %s", "base")
			}
		})
	}
	wg.Wait()
	if got := strings.Count(log.String(), "tfbraid: planning base\n"); got != writers*messages || len(log.String()) != got*len("tfbraid: planning base\n") {
		t.Errorf("%d whole messages in %d bytes, want %d", got, len(log.String()), writers*messages)
	}
}
