package txrecord

import (
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/verify"
)

// `tfbraid show` writes the ID of an object that the proxy saw being read as
// reports do: as a digest, also for a type that the policy names.
func TestWithholdObservedRead(t *testing.T) {
	policy, err := verify.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	claims := []Claim{
		{Key: "real:aws/aws_iam_role/the-value", Mode: "r", Reason: verify.ObservedRead + ": IAM"},
		{Key: "real:aws/aws_iam_role/written", Mode: "w", Reason: "natural key of aws_iam_role.a"},
	}
	withholdKeys(claims, verify.Shown{Policy: policy, Secret: []byte("k")})
	if strings.Contains(claims[0].Key, "the-value") || !claims[0].IDWithheld {
		t.Errorf("a read: %+v", claims[0])
	}
	if claims[1].Key != "real:aws/aws_iam_role/written" || claims[1].IDWithheld {
		t.Errorf("a write: %+v", claims[1])
	}
}
