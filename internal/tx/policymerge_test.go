package tx

import (
	"fmt"
	"strings"
	"testing"
)

// A rule of the repository can ask for too many keys with a type that only the
// built-in rules describe: the policy of both is checked, too.
func TestPolicyIsCheckedWithTheBuiltinRules(t *testing.T) {
	names, touches := []string{}, ""
	for i := range 5 {
		names = append(names, fmt.Sprintf("a%d", i))
		touches += fmt.Sprintf("      - { attribute: a%d, as: aws_secretsmanager_secret, mode: c }\n", i)
	}
	policy := "version: 1\nrules:\n  - type: aws_private\n    natural_key: [" + strings.Join(names, ", ") + "]\n    touches:\n" + touches
	t.Setenv("CONTENT", policy)
	p, err := policyAt(ctx, gitRepo(t, `mkdir .tfbraid; printf %s "$CONTENT" > `+policyFile+`; git add -A; git commit -qm x`), "HEAD")
	if err == nil || p != nil || !strings.Contains(err.Error(), "more than four attributes") || !strings.Contains(err.Error(), policyFile) {
		t.Errorf("%v", err)
	}
}
