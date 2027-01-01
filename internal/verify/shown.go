package verify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// Shown says how a key is written for people: in a report, a comment, and
// `tfbraid show` (DESIGN.md 13.5). The registry and the history keep the keys
// as they are, because every version must derive the same key.
//
// A key on a real object holds the ID that the provider gave the object, and
// for some types the ID is a secret value, as for random_string. It is written
// as it is only for a type that a rule of the policy names: the rules are about
// objects of a cloud, whose ID is what a person needs to find one. For every
// other type a digest stands for it. The zero value, which names no type and
// has no secret, writes no ID at all.
type Shown struct {
	// Policy is that of the base branch.
	Policy *Policy
	// Secret is the digest key of the coordinator, or nil if there is none.
	Secret []byte
}

// withheld stands in a key for an ID where there is nothing to key a digest
// with.
const withheld = "(withheld)"

// digestLength is the number of hexadecimal digits of the digest of an ID: 64
// bits, far more than are needed to tell the objects of one state apart.
const digestLength = 16

// Key returns key as it may be shown. Every key but one on a real object is
// returned as it is. The same key gives the same text with the same secret, so
// that a conflict can be matched between two reports.
func (s Shown) Key(key footprint.Key) string {
	text := string(key)
	rest, real := strings.CutPrefix(text, "real:")
	if !real || key == footprint.Opaque || key.OfType() { // no ID in it
		return text
	}
	// The scope and the type have no slash in them; the ID keeps its own.
	prefix := "real:"
	if parts := strings.SplitN(rest, "/", 3); len(parts) == 3 {
		if s.Policy.names(parts[1]) {
			return text
		}
		prefix += parts[0] + "/" + parts[1] + "/"
	}
	if len(s.Secret) == 0 {
		return prefix + withheld
	}
	sum := hmac.New(sha256.New, s.Secret)
	// Apart from the digests of attribute values that the same key makes.
	sum.Write([]byte("tfbraid key\x00" + text))
	return prefix + "hmac:" + hex.EncodeToString(sum.Sum(nil))[:digestLength]
}

// InstanceKey returns what stands for the key of an instance, such as
// ["alice@example.com"], where an address goes to somebody who need not know
// it (DESIGN.md 9, "Tracing"). It is keyed like the digests of the IDs, so the
// same key gives the same text with the same secret.
func (s Shown) InstanceKey(index string) string {
	if len(s.Secret) == 0 {
		return withheld
	}
	sum := hmac.New(sha256.New, s.Secret)
	sum.Write([]byte("tfbraid instance\x00" + index))
	return "hmac:" + hex.EncodeToString(sum.Sum(nil))[:digestLength]
}

// ID reports whether the ID of an object of the type may be written for people
// as it is, which it is where Key writes it.
func (s Shown) ID(typ string) bool { return s.Policy.names(typ) }

// names reports whether a rule names the type: as its own, as the type that
// another is the same as, or as what an entry of `touches` is.
func (p *Policy) names(typ string) bool {
	if p == nil {
		return false
	}
	if _, listed := p.rules[typ]; listed {
		return true
	}
	for _, rule := range p.rules {
		if rule.SameAs == typ || slices.ContainsFunc(rule.Touches, func(t Touch) bool { return t.As == typ }) {
			return true
		}
	}
	return false
}
