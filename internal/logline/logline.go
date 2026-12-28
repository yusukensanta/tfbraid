// Package logline writes the log of a run, on standard error, so that a
// reader can tell what tfbraid says from what it passes on (DESIGN.md 13.10).
//
// A message of tfbraid begins a line with its prefix, "tfbraid: " or
// "tfbraid <command>: ", and stays on that line. Text that tfbraid did not
// write, which is what an engine, a program that the engine started, or git
// printed, comes to the log only inside an error, and an error can have many
// lines: each line after the first is written behind Passed. So no line that
// begins with "tfbraid" was written by anything but tfbraid's own code, as far
// as the text went through tfbraid: a process of the same user can write to
// the terminal of the job by itself.
//
// Names that a change chooses (a file, an address, the source of a module)
// are in messages, too. They cannot break a line or hide what follows them:
// every character that is not printable is written as its escape, the line
// separators and the controls of text direction of Unicode among them.
package logline

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Passed begins every line that is the continuation of a message: text that
// tfbraid passes on. No message of tfbraid begins with it.
const Passed = "  | "

// Printf writes one message. The format is tfbraid's own wording. An argument
// that is a string is a name or a value and stays on the line; an argument
// that is an error can bring lines of its own, which follow behind Passed.
func Printf(w io.Writer, prefix, format string, args ...any) {
	held := make([]any, len(args))
	for i, a := range args {
		if s, ok := a.(string); ok {
			a = name(s)
		}
		held[i] = a
	}
	first, rest, _ := strings.Cut(strings.TrimRight(fmt.Sprintf(format, held...), "\r\n"), "\n")
	var b strings.Builder
	b.WriteString(prefix + OneLine(strings.TrimSuffix(first, "\r")) + "\n")
	if rest != "" {
		for line := range strings.SplitSeq(rest, "\n") {
			b.WriteString(Passed + OneLine(strings.TrimSuffix(line, "\r")) + "\n")
		}
	}
	// One message at a time, whatever takes it: a plan logs for its two sides
	// at once, and not every writer can be written to by two.
	writing.Lock()
	defer writing.Unlock()
	io.WriteString(w, b.String())
}

var writing sync.Mutex

// name is a string argument of a message. With %q it is quoted as Go quotes
// a string, which says where it ends as well; with any other verb it is
// written as it is, on one line.
type name string

func (n name) Format(f fmt.State, verb rune) {
	if verb == 'q' {
		io.WriteString(f, strconv.Quote(string(n)))
		return
	}
	io.WriteString(f, OneLine(string(n)))
}

// OneLine returns s with every character escaped that is not printable, a
// tab excepted: a line break, a carriage return, an escape sequence of a
// terminal, a line separator of Unicode, a control of the direction of text,
// a byte that is no UTF-8. What is left cannot end the line it is written on
// and shows as what it is.
func OneLine(s string) string {
	clean := true
	for _, r := range s {
		if r == utf8.RuneError || (r != '\t' && !unicode.IsPrint(r)) {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, s[0])
		case r == '\t' || unicode.IsPrint(r):
			b.WriteRune(r)
		default:
			quoted := strconv.QuoteRune(r) // 'x' with the escape of Go
			b.WriteString(quoted[1 : len(quoted)-1])
		}
		s = s[size:]
	}
	return b.String()
}
