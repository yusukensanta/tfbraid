package tx

import (
	"errors"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/verify"
)

// The log of recover has the ID of an object for a type that a rule names. For
// any other type it has the command that prints it.
func TestIDsInTheLogOfRecover(t *testing.T) {
	policy, err := verify.Parse([]byte("version: 1\nrules:\n  - type: x_group\n"))
	if err != nil {
		t.Fatal(err)
	}
	look := &lookup{policy: policy}
	failed := errors.New(`import: Importing from ID "s3cret" is not possible`)
	for address, open := range map[string]bool{"x_group.a": true, "x_random.a": false, "module.m.x_random.a[0]": false} {
		said := look.idOf(address, journalled{id: "s3cret"}, "TX")
		if strings.Contains(said, "s3cret") != open || strings.Contains(said, "tfbraid show -object-ids TX") == open {
			t.Errorf("%s: %s", address, said)
		}
		why := look.failure(address, "s3cret", failed)
		if strings.Contains(why, "s3cret") != open || !strings.Contains(why, "is not possible") {
			t.Errorf("%s: %s", address, why)
		}
	}
}
