package verify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// The ID of an object can be a secret value. It is written for the types that
// a rule names, and for no other.
func TestShownKey(t *testing.T) {
	policy, err := Parse([]byte(`version: 1
rules:
  - type: x_group
  - type: x_alias
    same_as: x_target
  - type: x_rule
    touches:
      - { attribute: group_id, as: x_parent, mode: c }
`))
	if err != nil {
		t.Fatal(err)
	}
	shown := Shown{Policy: policy, Secret: []byte("0123456789abcdef0123456789abcdef")}
	const secret = "S3cret/Value"
	for _, typ := range []string{"x_group", "x_alias", "x_target", "x_rule", "x_parent"} {
		if key := footprint.Real("x", typ, secret); shown.Key(key) != string(key) {
			t.Errorf("%s, which a rule names: %q", typ, shown.Key(key))
		}
	}
	for _, key := range []footprint.Key{footprint.Opaque, footprint.All, footprint.Addr(`x_random.a["b"]`), footprint.File("a.tf")} {
		if shown.Key(key) != string(key) {
			t.Errorf("%q became %q", key, shown.Key(key))
		}
	}
	key := footprint.Real("x", "x_random", secret)
	digest := shown.Key(key)
	if !regexp.MustCompile(`^real:x/x_random/hmac:[0-9a-f]{16}$`).MatchString(digest) || shown.Key(key) != digest {
		t.Errorf("%q", digest)
	}
	other := Shown{Policy: policy, Secret: []byte("another secret of 32 bytes......")}
	for name, got := range map[string]string{
		"another object":      shown.Key(footprint.Real("x", "x_random", secret+"2")),
		"another scope":       shown.Key(footprint.Real("y", "x_random", secret)),
		"another coordinator": other.Key(key),
	} {
		if got[len(got)-16:] == digest[len(digest)-16:] {
			t.Errorf("%s has the same digest: %q", name, got)
		}
	}
	// The digests of attribute values are made with the same key, and none of
	// them may be the digest of a key.
	plain := hmac.New(sha256.New, shown.Secret)
	plain.Write([]byte(key))
	if strings.HasSuffix(digest, hex.EncodeToString(plain.Sum(nil))[:16]) {
		t.Errorf("the digest of a key is that of a value with the same text: %q", digest)
	}
	for typ, want := range map[string]bool{"x_group": true, "x_target": true, "x_parent": true, "x_random": false} {
		if shown.ID(typ) != want || (Shown{}).ID(typ) {
			t.Errorf("ID(%s) = %t", typ, !want)
		}
	}
	for name, s := range map[string]Shown{"no secret": {Policy: policy}, "nothing": {}} {
		if got := s.Key(key); got != "real:x/x_random/(withheld)" {
			t.Errorf("%s: %q", name, got)
		}
	}
	// Without a policy no type is named, and a key in a form that nothing
	// makes is not taken at its word.
	if got := (Shown{}).Key(footprint.Real("x", "x_group", secret)); got != "real:x/x_group/(withheld)" {
		t.Errorf("no policy: %q", got)
	}
	if got := (Shown{Policy: policy}).Key("real:" + secret); got != "real:(withheld)" {
		t.Errorf("an odd key: %q", got)
	}
}
