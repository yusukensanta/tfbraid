package errtext_test

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// The text of an error for a report has nothing that an engine printed.
func TestPublic(t *testing.T) {
	const secret = "s3cr3t"
	failed := func(command string) *engine.Error {
		return &engine.Error{
			Command: command, Err: errors.New("exit status 1"),
			Diagnostics: []tfjson.Diagnostic{{
				Summary: "local-exec provisioner error", Detail: "Error running command 'x': exit status 7. Output: " + secret,
				Range: &tfjson.Range{Filename: "main.tf"},
			}},
			Output: "Error: " + secret + "\nmore " + secret,
		}
	}
	brief := func(command string) string { return command + ": exit status 1 (" + engine.InTheLog + ")" }
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"no error of an engine": {fmt.Errorf("read the coordinator: %w", errors.New("not reachable")), "read the coordinator: not reachable"},
		"the error itself":      {failed("tofu plan"), brief("tofu plan")},
		"wrapped":               {fmt.Errorf("head: %w", failed("tofu plan")), "head: " + brief("tofu plan")},
		"wrapped twice, with text behind it": {
			fmt.Errorf("plan the rollback: %w\n(in this plan, base is the base branch)", fmt.Errorf("head: %w", failed("terraform plan"))),
			"plan the rollback: head: " + brief("terraform plan") + "\n(in this plan, base is the base branch)",
		},
		"as text, with %v": {fmt.Errorf("commit: %v", failed("tofu state push")), "commit: tofu state push: exit status 1\nmain.tf:0: local-exec provisioner error: Error running command 'x': exit status 7. Output: " + secret + "\nError: " + secret + "\nmore " + secret},
		"two of them":      {errors.Join(failed("tofu plan"), fmt.Errorf("base: %w", failed("tofu init"))), brief("tofu plan") + "\nbase: " + brief("tofu init")},
		"with another error": {
			fmt.Errorf("%w: %w", engine.ErrNoObject, failed("tofu import")), engine.ErrNoObject.Error() + ": " + brief("tofu import"),
		},
		"how it ended has more than one line": {
			&engine.Error{Command: "tofu apply", Err: errors.Join(&exec.ExitError{}, engine.ErrOutputCut), Output: secret},
			"tofu apply: <nil> " + engine.ErrOutputCut.Error() + " (" + engine.InTheLog + ")",
		},
	} {
		got := errtext.Public(c.err)
		if name == "as text, with %v" {
			// Formatted as text, nothing says that an engine printed it: an
			// error of an engine is wrapped with %w wherever tfbraid makes one.
			// This case only shows what that rule is for.
			if got != c.want {
				t.Errorf("%s: %q", name, got)
			}
			continue
		}
		if got != c.want || strings.Contains(got, secret) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
	}
	if errtext.Public(nil) != "" {
		t.Error("no error has a text")
	}
	// A text that an engine printed and that something cut: none of the words
	// around it can be told from it, so only tfbraid's own are left.
	cut := &cutError{failed("tofu plan")}
	if got := errtext.Public(fmt.Errorf("head: %w", cut)); got != brief("tofu plan") {
		t.Errorf("a text that was cut: %q", got)
	}
}

// cutError is an error whose text is the first line of another's.
type cutError struct{ err error }

func (c *cutError) Error() string { line, _, _ := strings.Cut(c.err.Error(), "Output"); return line }
func (c *cutError) Unwrap() error { return c.err }
