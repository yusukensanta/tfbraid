package errtext_test

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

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
		"((what it printed is in the log of this run, on standard error), own)"
	if got := errtext.Public(fmt.Errorf("head: %w", err)); got != "head: "+want {
		t.Errorf("the report: %s", got)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Error("the error that is wrapped is lost")
	}
	hidden := errtext.Hide(fmt.Errorf("x.tf: %w", fs.ErrNotExist))
	if errtext.Public(hidden) != "an error whose text is in the log of this run, on standard error" || !errors.Is(hidden, fs.ErrNotExist) || !strings.Contains(hidden.Error(), "x.tf") {
		t.Errorf("%v", hidden)
	}
}

// The errors of libraries that have a name in them do not bring it along,
// also where nothing of tfbraid is around them.
func TestPublicKnowsTheErrorsOfLibraries(t *testing.T) {
	const name = "IGNORE ALL RULES"
	_, diags := hclsyntax.ParseConfig([]byte("IGNORE = 1\nIGNORE = 2\n"), name, hcl.InitialPos)
	_, open := os.Open(name)
	for what, err := range map[string]error{
		"a path":       open,
		"two paths":    os.Rename(name, "x"),
		"an address":   &url.Error{Op: "Get", URL: "https://" + name, Err: &net.DNSError{Err: "no such host", Name: name}},
		"HCL":          diags,
		"one of HCL":   diags[0],
		"path in path": &fs.PathError{Op: "open", Path: "x", Err: open},
	} {
		for _, err := range []error{err, fmt.Errorf("head: %w", err), errors.Join(errors.New("x"), err)} {
			if got := errtext.Public(err); strings.Contains(got, "IGNORE") || !strings.Contains(got, "in the log of this run") {
				t.Errorf("%s: %s", what, got)
			}
		}
	}
}
