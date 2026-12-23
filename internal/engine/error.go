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
