package tx

import (
	"strings"
	"testing"
)

// The engines read resource.TYPE.NAME as TYPE.NAME. A new reader of a resource
// and a change of that resource conflict in either form and in either order.
func TestAReferenceWithResourceInFront(t *testing.T) {
	for _, prefix := range []string{"", "resource."} {
		f := newApplyFixture(t)
		f.branch("reader", map[string]string{"n.tf": `resource "terraform_data" "n" { input = ` + prefix + `terraform_data.a.output }`})
		reader, writer := f.plan("reader", nil), f.plan("a", nil)
		for _, got := range []string{conflicts(t, reader, writer), conflicts(t, writer, reader)} {
			if !strings.Contains(got, "READ_WRITE") {
				t.Errorf("with %q in front: conflicts %q", prefix, got)
			}
		}
	}
}
