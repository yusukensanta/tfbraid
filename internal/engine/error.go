package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	// Signaled says that the process of the engine did not end by itself: a
	// signal ended it, as when the kernel kills it for its memory. Known on
	// Unix only: elsewhere a process that was killed looks like one that
	// ended with a status of its own.
	Signaled bool
	// Forced says that the engine was interrupted again after it had been
	// told to stop. It then does not wait for what is under way.
	Forced bool
	// StateDumped says that the engine printed its whole state, which it does
	// when it could write it nowhere. The state itself is in no field: it has
	// every secret.
	StateDumped bool
	// Halted says that the engine was told to stop, and that neither tfbraid
	// told it nor the engine said when: it is known only from its errors.
	Halted bool
}

// What the engines call the errors by which they say that a request to a
// provider has no answer, or that they gave up. These are the summaries of
// their diagnostics, compared as a whole. Seen with Terraform 1.6.6 and
// 1.17.3 and with OpenTofu 1.6.0 and 1.13.11, which have them alike, by a
// provider whose process was killed, one that answered with an error of the
// protocol in place of a result, and an engine that was interrupted twice.
// An engine that calls them otherwise is not recognized: the failure then
// counts as one that the provider reported (DESIGN.md 13.7).
const (
	noAnswer      = "Plugin did not respond" // the process of the provider is gone
	wrongAnswer   = "Plugin error"           // an answer that is none, such as one that is too large
	takenBack     = "Request cancelled"      // the engine did not wait for the answer
	gaveUpSummary = "operation canceled"     // of the whole apply: interrupted twice
	halted        = "execution halted"       // of the whole apply: interrupted
	notSaved      = "Failed to persist state to backend"
)

// says reports whether the engine printed an error with the summary that is
// about no resource.
func (e *Error) says(summary string) bool {
	return slices.ContainsFunc(e.Diagnostics, func(d tfjson.Diagnostic) bool { return d.Summary == summary && d.Address == "" })
}

// NotSaved reports whether the engine says that it could not write its state.
// It then left it in the file for errors, or printed it (StateDumped).
func (e *Error) NotSaved() bool { return e.StateDumped || e.says(notSaved) }

// Unanswered returns the addresses at which a command that ended with err
// failed because a provider did not answer: it may have done what it was
// asked for or not, and the state of the engine has nothing of it. all is
// true if there is such an error that names no address, so that it can be
// about any.
func Unanswered(err error) (addresses []string, all bool) {
	var failed *Error
	if !errors.As(err, &failed) {
		return nil, false
	}
	for _, d := range failed.Diagnostics {
		switch {
		case d.Summary != noAnswer && d.Summary != wrongAnswer && d.Summary != takenBack:
		case d.Address == "":
			all = true
		default:
			addresses = append(addresses, d.Address)
		}
	}
	return addresses, all
}

// EndedByItself reports whether a command that returned err ran to its end:
// it succeeded, or it failed and said why. An engine that fails prints the
// errors that made it fail at its very end, after it has finished what was
// under way and written its state; Terraform 1.6.6 and 1.17.3 and OpenTofu
// 1.13.11 do, and the state had the object of a failed creation whenever the
// first of those errors was read. So an engine did not get to its end if
//   - a signal ended its process (Error.Signaled), or
//   - its output was not read to its end (ErrOutputCut), or
//   - it failed and its output has no error of its own: it was stopped, or a
//     program that stands before it was, before it could say anything, or
//   - it was interrupted more than once, which makes it exit without waiting
//     for what is under way: tfbraid passed the interrupts on (Error.Forced),
//     or the engine says that it gave up, or
//   - it printed its state because it could not write it (Error.StateDumped).
//
// The third holds on every system, and for an engine that runs behind a
// wrapper, whose own end hides how the engine ended. An error that is not of
// a command of the engine says nothing about one, and counts as not ended.
func EndedByItself(err error) bool { return Stopped(err) == "" }

// Stopped says which of these shows that a command that returned err did not
// run to its end, in words for a log, or returns "" if none does
// (EndedByItself). The words are tfbraid's own, and hold nothing that the
// engine printed.
func Stopped(err error) string {
	var failed *Error
	switch {
	case err == nil:
		return ""
	case !errors.As(err, &failed):
		return "the error is not one of a command of the engine"
	case failed.Signaled:
		return "a signal ended its process"
	case errors.Is(err, ErrOutputCut):
		return "its output was not read to its end"
	case len(failed.Diagnostics) == 0:
		return "it failed and printed no error of its own"
	case failed.Forced:
		return "it was interrupted again before it had finished what was under way"
	case failed.says(gaveUpSummary):
		return "it says that it gave up what was under way"
	case failed.StateDumped:
		return "it could write its state nowhere"
	}
	return ""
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
//
// What begins like JSON and is no such message can be a state that was cut
// off, or data of a command that failed, and has secrets: it is left out, up
// to the next message, and the output says that something was.
func newError(command string, err error, stdout, stderr []byte) *Error {
	e := &Error{Command: command, Err: err}
	var other []string
	dropping := false
	for line := range bytes.Lines(stdout) {
		var message struct {
			Type       string            `json:"type"`
			Diagnostic tfjson.Diagnostic `json:"diagnostic"`
			State      json.RawMessage   `json:"state"`
		}
		noMessage := json.Unmarshal(line, &message) != nil || message.Type == ""
		switch {
		case noMessage && !dropping && bytes.HasPrefix(bytes.TrimSpace(line), []byte("{")):
			dropping = true
			other = append(other, "(tfbraid left out output that begins like JSON and is no message: it can hold secrets)\n")
		case noMessage && dropping:
		case noMessage:
			other = append(other, string(line))
		case message.Type == "diagnostic" && message.Diagnostic.Severity == tfjson.DiagnosticSeverityError:
			e.Diagnostics = append(e.Diagnostics, message.Diagnostic)
		case message.Type == "log" && len(message.State) > 0:
			e.StateDumped = true
		}
		dropping = dropping && noMessage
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
// and how it ended are left, and of any other error with the output of a
// program what its method Brief says, such as that of a filter of git. The
// whole text is for standard error.
func Public(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	var failed []withOutput
	var walk func(error)
	walk = func(err error) {
		if e, ok := err.(withOutput); ok {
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
		brief := e.Brief()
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

// withOutput is an error whose text has what a program printed.
type withOutput interface {
	error
	// Brief is the text without that.
	Brief() string
}

// Brief says which command failed and how it ended, in words of tfbraid and
// of the operating system only.
func (e *Error) Brief() string {
	return fmt.Sprintf("%s: %s (%s)", e.Command, strings.Join(strings.Fields(fmt.Sprint(e.Err)), " "), InTheLog)
}
