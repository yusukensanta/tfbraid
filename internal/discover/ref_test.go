package discover

import (
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// A reference to one instance names it by its key. The key becomes part of an
// address that is compared with the addresses of a plan, so it is written as
// the engines write it there: a reference to the instance with the key a${b}
// reads the address that a plan gives the write of that instance. With Go's
// quoting the two differed, and the read met no write.
func TestReferenceToAnInstanceWithAnUnusualKey(t *testing.T) {
	for source, want := range map[string]string{
		`terraform_data.k["plain"].output`:      `terraform_data k ["plain"] output`,
		`terraform_data.k["a$${b}"].output`:     `terraform_data k ["a$${b}"] output`,
		`terraform_data.k["c%%{d}"].output`:     `terraform_data k ["c%%{d}"] output`,
		`terraform_data.k["q\"uote"].output`:    `terraform_data k ["q\"uote"] output`,
		`terraform_data.k["back\\slash"].id`:    `terraform_data k ["back\\slash"] id`,
		`terraform_data.k["tab\tkey"].id`:       `terraform_data k ["tab\tkey"] id`,
		`terraform_data.k["ünï"].id`:            `terraform_data k ["ünï"] id`,
		`terraform_data.k["bell\u0007"].id`:     `terraform_data k ["bell\u0007"] id`,
		`terraform_data.k[3].id`:                `terraform_data k [3] id`,
		`module.m["a$${b}"].out`:                `module m ["a$${b}"] out`,
		`aws_instance.web["x$"].tags["a$${b}"]`: `aws_instance web ["x$"] tags ["a$${b}"]`,
	} {
		expr, diags := hclsyntax.ParseExpression([]byte(source), "test.tf", hcl.InitialPos)
		if diags.HasErrors() {
			t.Fatalf("%s: %v", source, diags)
		}
		traversal, ok := expr.(*hclsyntax.ScopeTraversalExpr)
		if !ok {
			t.Fatalf("%s is a %T, not a reference with a constant key", source, expr)
		}
		ref := toRef(traversal.Traversal)
		if got := ref.Root + " " + strings.Join(ref.Path, " "); got != want {
			t.Errorf("%s:\n got %s\nwant %s", source, got, want)
		}
	}
}
