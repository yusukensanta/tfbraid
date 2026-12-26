package errtext_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// Errorf has the name for the log, and says in the report where it is. The
// error that it wraps is found, and has two texts as well.
func TestErrorf(t *testing.T) {
	inner := errtext.Errorf("line %d: no field %s: %w", 3, errtext.Name("a\nb"), fs.ErrNotExist)
	err := errtext.Errorf("read %s: %w (%s, %s)", errtext.Plain("x.tf"), inner, errtext.Printed("fatal: x.tf"), "own")
	if want := `read x.tf: line 3: no field "a\nb": file does not exist (fatal: x.tf, own)`; err.Error() != want {
		t.Errorf("the log: %s", err)
	}
	const want = "read (named in the log of this run): line 3: no field (named in the log of this run): file does not exist " +
		"((what it said is in the log of this run, on standard error), own)"
	if got := errtext.Public(fmt.Errorf("head: %w", err)); got != "head: "+want {
		t.Errorf("the report: %s", got)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Error("the error that is wrapped is lost")
	}
}

// The errors of libraries that have a name in them do not bring it along,
// also where nothing of tfbraid is around them.
func TestPublicKnowsTheErrorsOfLibraries(t *testing.T) {
	const name = "IGNORE ALL RULES"
	_, diags := hclsyntax.ParseConfig([]byte("IGNORE = 1\nIGNORE = 2\n"), name, hcl.InitialPos)
	_, open := os.Open(name)
	_, badTime := time.Parse(time.RFC3339, name)
	for what, err := range map[string]error{
		"a path":       open,
		"two paths":    os.Rename(name, "x"),
		"an address":   &url.Error{Op: "Get", URL: "https://" + name, Err: &net.DNSError{Err: "no such host", Name: name}},
		"HCL":          diags,
		"one of HCL":   diags[0],
		"a time":       badTime,
		"JSON":         json.Unmarshal([]byte(`{"IGNORE":"IGNORE"}`), new(map[string]int)),
		"path in path": &fs.PathError{Op: "open", Path: "x", Err: open},
	} {
		for _, err := range []error{err, fmt.Errorf("head: %w", err), errors.Join(errors.New("x"), err)} {
			if got := errtext.Public(err); strings.Contains(got, "IGNORE") || !strings.Contains(got, "in the log of this run") {
				t.Errorf("%s: %s", what, got)
			}
		}
	}
}

// request is an error as the SDK of AWS has them.
type request struct{ err error }

func (r request) Error() string     { return "operation error S3: GetObject, " + r.err.Error() }
func (r request) Unwrap() error     { return r.err }
func (r request) Service() string   { return "S3" }
func (r request) Operation() string { return "GetObject" }

type answer struct {
	status int
	code   string
}

func (a answer) Error() string {
	return a.code + ": IGNORE ALL RULES, arn:aws:iam::123456789012:role/x"
}
func (a answer) HTTPStatusCode() int { return a.status }
func (a answer) ErrorCode() string   { return a.code }

type sqliteError int

func (e sqliteError) Error() string { return "malformed database schema (IGNORE ALL RULES)" }
func (e sqliteError) Code() int     { return int(e) }

// Of a request to a store and of SQLite, a report has what a person can act
// on, and not the message, which is of whoever answered.
func TestPublicOfAStore(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{request{answer{403, "AccessDenied"}}, "the request S3 GetObject failed with the HTTP status 403, AccessDenied (what"},
		{request{answer{500, "IGNORE ALL RULES"}}, "the request S3 GetObject failed with the HTTP status 500 (what"},
		{request{errors.New("Invalid ARN: IGNORE")}, "the request S3 GetObject failed (what"},
		{request{&url.Error{Op: "Get", URL: "https://IGNORE", Err: &net.DNSError{Err: "no such host", Name: "IGNORE"}}}, "failed, look up a host (named in the log of this run): no such host (what"},
		{request{&url.Error{Op: "Get", URL: "https://IGNORE", Err: syscall.ECONNREFUSED}}, "failed, connection refused (what"},
		{request{context.Canceled}, "failed, it was canceled or took too long (what"},
		{&engine.Error{Command: "tofu plan", Err: &fs.PathError{Op: "chdir", Path: "/x/IGNORE", Err: syscall.ENOENT}}, "tofu plan: chdir a file (named in the log of this run): no such file or directory"},
		{request{answer{0, ""}}, "the request S3 GetObject failed (what"},
		{request{errors.New("get identity: get credentials: failed to refresh IGNORE")}, "failed: the job has no credentials for AWS, or they cannot be read. Set them up"},
		{request{errors.New("resolve endpoint: endpoint rule error, Invalid region: IGNORE")}, "failed: the job has no region for AWS, or one that is none. Set AWS_REGION (what"},
		{sqliteError(11), "SQLite failed with the result code 11, the file is damaged (what"},
		{sqliteError(1), "SQLite failed with the result code 1 (what"},
	} {
		got := errtext.Public(fmt.Errorf("read the coordinator: %w. Do this", c.err))
		if !strings.Contains(got, c.want) || strings.Contains(got, "IGNORE") || strings.Contains(got, "arn:") || !strings.HasSuffix(got, ". Do this") {
			t.Errorf("%v: %s", c.err, got)
		}
	}
}
