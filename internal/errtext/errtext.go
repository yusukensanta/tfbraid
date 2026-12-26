// Package errtext gives an error two texts: one for the log of a run, which
// says everything, and one for a report (DESIGN.md 13.10).
//
// A report becomes a comment on a pull request, and people and AI agents read
// its error as words of tfbraid. So it has no name that a commit chose, such
// as that of a file, a module, or a resource, and nothing that a program
// printed. Both are in the log, on standard error, and the text for the report
// says so in their place.
//
// Errorf is the one way to make such an error. An error that has more to it
// has a method Brief, which is its text for a report. Public gives the text
// for a report of any error, however it is wrapped.
package errtext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hashicorp/hcl/v2"
)

// What stands in a report in place of a name and of an output.
const (
	Named   = "(named in the log of this run)"
	printed = "(what it said is in the log of this run, on standard error)"
	reason  = "(the reason is in the log of this run, on standard error)"
)

// Text is an argument of Errorf that a report does not show.
type Text struct{ log, report string }

// Name is a name or a value that tfbraid did not choose. The log has it
// quoted, so that it shows where it ends.
func Name[S ~string](name S) Text { return Text{strconv.Quote(string(name)), Named} }

// Plain is a Name that needs no quotes in the log, since its form is known.
func Plain(name string) Text { return Text{name, Named} }

// Aside is a Name in parentheses behind what it names. A report has the one
// pair that is there already.
func Aside(name Text) Text { return Text{" (" + name.log + ")", " " + name.report} }

// Printed is what a program printed.
func Printed(text string) Text { return Text{text, printed} }

// Reason is the text of an error that can repeat a piece of a file, and that
// the error of Errorf shall not wrap.
func Reason(err error) Text { return Text{err.Error(), reason} }

// Own is a text of tfbraid's own, to build a Text from.
func Own(text string) Text { return Text{text, text} }

// Then returns t with more behind it.
func (t Text) Then(more Text) Text { return Text{t.log + more.log, t.report + more.report} }

// Format writes the text for the log, with any verb.
func (t Text) Format(f fmt.State, _ rune) { io.WriteString(f, t.log) }

// twoTexts is what Errorf returns.
type twoTexts struct {
	error  // for the log
	report string
}

func (e *twoTexts) Unwrap() error { return e.error }
func (e *twoTexts) Brief() string { return e.report }

// Errorf is fmt.Errorf with two texts. Arguments that are a Text are written
// as the log or the report has them, errors as Public has them for the report,
// and all others are in both. So a string that comes from a commit has to be
// given as a Name.
func Errorf(format string, args ...any) error {
	if false {
		_ = fmt.Errorf(format, args...) // so that go vet checks the calls
	}
	report := make([]any, len(args))
	for i, a := range args {
		switch a := a.(type) {
		case Text:
			report[i] = Own(a.report)
		case error:
			report[i] = errors.New(Public(a))
		default:
			report[i] = a
		}
	}
	return &twoTexts{fmt.Errorf(format, args...), fmt.Errorf(format, report...).Error()}
}

// Hide returns err with a text for a report that says of it only what, in
// words of tfbraid.
func Hide(what string, err error) error { return &twoTexts{err, what + " " + reason} }

// Public returns the text of err for a report: without names that a commit
// chose and without what a program printed. The whole text is for standard
// error.
func Public(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	var briefs []string
	whole := true
	var walk func(error)
	walk = func(err error) {
		if brief, ok := briefOf(err); ok {
			briefs = append(briefs, brief)
			if full := err.Error(); strings.Contains(text, full) {
				text = strings.ReplaceAll(text, full, brief)
			} else {
				whole = false
			}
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
	if !whole {
		// Something took the text of an error apart, so what is left of it
		// cannot be told from the words around it: those go as well.
		return strings.Join(briefs, "; ")
	}
	return text
}

// briefOf returns the text for a report of an error that has one. The errors
// of libraries that hold a path, an address, or a piece of a file are among
// them, so that one which is passed on as it is brings no name along.
func briefOf(err error) (string, bool) {
	switch e := err.(type) {
	case interface{ Brief() string }:
		return e.Brief(), true
	case interface {
		Service() string
		Operation() string
	}:
		return "the request " + e.Service() + " " + e.Operation() + " failed" + requestEnd(err) + " " + printed, true
	case interface{ Code() int }: // of SQLite, whose text can have a name of the file's schema
		return fmt.Sprintf("SQLite failed with the result code %d%s %s", e.Code(), sqliteCodes[e.Code()&0xff], printed), true
	case *fs.PathError:
		return e.Op + " a file " + Named + ": " + Public(e.Err), true
	case *os.LinkError:
		return e.Op + " a file " + Named + ": " + Public(e.Err), true
	case *url.Error:
		return e.Op + " an address " + Named + ": " + Public(e.Err), true
	case *net.DNSError:
		return "look up a host " + Named + ": " + e.Err, true
	case *time.ParseError:
		return "a time cannot be read " + reason, true
	case *json.UnmarshalTypeError:
		return "JSON has a value of another type than what belongs there " + reason, true
	case hcl.Diagnostics, *hcl.Diagnostic:
		return "a file of the configuration cannot be read " + Named + ", with the line and the reason", true
	}
	return "", false
}

// errorCode is the form of the code by which an API names an error, such as
// AccessDenied. A server can answer with any text in its place.
var errorCode = regexp.MustCompile(`^[A-Za-z0-9]{1,40}$`)

// requestEnd says how a request of the AWS SDK failed: with which status and
// code the server answered, or what kept the request from it. The message of
// the server or the SDK is not in it: it can have the names of the bucket, the
// object, the account, and the role.
func requestEnd(err error) string {
	var response interface{ HTTPStatusCode() int }
	var api interface{ ErrorCode() string }
	var host *net.DNSError
	var system syscall.Errno
	text := ""
	if errors.As(err, &response) && response.HTTPStatusCode() > 0 { // 0: nobody answered
		text = fmt.Sprintf(" with the HTTP status %d", response.HTTPStatusCode())
	}
	switch said := err.Error(); {
	// The SDK has no type for these two. Its words choose a text of ours.
	case strings.Contains(said, "get credentials: "):
		text += ": the job has no credentials for AWS, or they cannot be read. Set them up before this step, as with aws-actions/configure-aws-credentials"
	case strings.Contains(said, "Invalid region") || strings.Contains(said, "Missing Region"):
		text += ": the job has no region for AWS, or one that is none. Set AWS_REGION"
	case errors.As(err, &api) && errorCode.MatchString(api.ErrorCode()):
		text += ", " + api.ErrorCode()
	case errors.As(err, &host):
		text += ", " + Public(host)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		text += ", it was canceled or took too long"
	case errors.As(err, &system):
		text += ", " + system.Error()
	}
	return text
}

// sqliteCodes says what the primary result codes mean that a person can do
// something about.
var sqliteCodes = map[int]string{
	5: ", another process holds the file", 8: ", the file cannot be written", 10: ", the disk could not be read or written",
	11: ", the file is damaged", 13: ", the disk is full", 14: ", the file cannot be opened", 26: ", the file is no database",
}
