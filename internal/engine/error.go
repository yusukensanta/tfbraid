package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	tfjson "github.com/hashicorp/terraform-json"
)

// Error is a command that failed.
type Error struct {
	Command string // for example "terraform plan"
	Err     error
	// Diagnostics are the errors that the engine reported in a structured way.
	Diagnostics []tfjson.Diagnostic
	// Output is everything else that the engine printed.
	Output string
}

func (e *Error) Unwrap() error { return e.Err }

func (e *Error) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %v", e.Command, e.Err)
	for _, d := range e.Diagnostics {
		b.WriteString("\n")
		if d.Range != nil {
			fmt.Fprintf(&b, "%s:%d: ", d.Range.Filename, d.Range.Start.Line)
		}
		b.WriteString(d.Summary)
		if d.Detail != "" {
			b.WriteString(": " + d.Detail)
		}
	}
	if e.Output != "" {
		b.WriteString("\n" + e.Output)
	}
	return b.String()
}

// newError separates the messages of the machine-readable UI from other output.
func newError(command string, err error, stdout, stderr []byte) *Error {
	e := &Error{Command: command, Err: err}
	var other []string
	for line := range bytes.Lines(stdout) {
		var message struct {
			Type       string            `json:"type"`
			Diagnostic tfjson.Diagnostic `json:"diagnostic"`
		}
		switch {
		case json.Unmarshal(line, &message) != nil || message.Type == "":
			other = append(other, string(line))
		case message.Type == "diagnostic" && message.Diagnostic.Severity == tfjson.DiagnosticSeverityError:
			e.Diagnostics = append(e.Diagnostics, message.Diagnostic)
		}
	}
	e.Output = strings.TrimSpace(strings.Join(other, "") + string(stderr))
	return e
}

// InTheLog is where a report sends its reader for what an engine printed.
const InTheLog = "what the engine printed is in the log of this run, on standard error, and not in this report"

// Public returns the text of err for a report: without what an engine
// printed. What an engine prints can hold the value of a secret, such as the
// output of a provisioner that failed, and text of the pull request, such as
// the command of one; a report is published more widely than the log of a
// job, and is not masked (DESIGN.md 13.10). Of an Error in err, the command
// and how it ended are left. The whole text is for standard error.
func Public(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	var failed []*Error
	var walk func(error)
	walk = func(err error) {
		if e, ok := err.(*Error); ok {
			failed = append(failed, e)
			return
		}
		switch x := err.(type) {
		case interface{ Unwrap() error }:
			if inner := x.Unwrap(); inner != nil {
				walk(inner)
			}
		case interface{ Unwrap() []error }:
			for _, inner := range x.Unwrap() {
				walk(inner)
			}
		}
	}
	walk(err)
	if len(failed) == 0 {
		return text
	}
	var briefs []string
	whole := true
	for _, e := range failed {
		brief := e.brief()
		briefs = append(briefs, brief)
		if full := e.Error(); strings.Contains(text, full) {
			text = strings.ReplaceAll(text, full, brief)
		} else {
			whole = false
		}
	}
	if !whole {
		// Something took the text of the engine apart, so what is left of
		// it cannot be told from the words around it: those go as well.
		return strings.Join(briefs, "; ")
	}
	return text
}

// brief says which command failed and how it ended, in words of tfbraid and
// of the operating system only.
func (e *Error) brief() string {
	return fmt.Sprintf("%s: %s (%s)", e.Command, strings.Join(strings.Fields(fmt.Sprint(e.Err)), " "), InTheLog)
}
