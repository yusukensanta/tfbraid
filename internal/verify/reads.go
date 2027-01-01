package verify

import (
	"strings"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// This file makes the `real:` keys of what a plan reads, which the proxy saw
// (layer 2 of DESIGN.md 13.5). They are made by the code that makes the keys
// of writes, so that a read and a write of one object meet.

// ObservedRead begins the reason of a claim on an object that the proxy saw
// being read, and of no other claim. Such a claim has its ID from a request,
// which does not say whether the value is sensitive, so it is never written for
// people as it is (Shown.Claim).
const ObservedRead = "read by the plan"

// Read returns the claims, in mode r, on the object of the type typ with the ID
// id, for the provider scope. name says that id is the name of the object: the
// natural key of the rule, if it is one attribute, is then claimed as well, which
// is what the creation of the object claims. service is one of tfbraid's own
// words.
func (p *Policy) Read(scope, typ, id string, name bool, service string) []footprint.Claim {
	if _, ok := p.Kind(typ); !ok {
		// The policy gives the type no single name. Then every write that would
		// claim an object of it holds the whole state (13.4), and meets the
		// reader by what else the reader claims.
		return nil
	}
	k := keys{scope: scope, policy: p}
	k.object(typ, "", id, footprint.Read)
	if rule, _ := p.Rule(typ); name && len(rule.NaturalKey) == 1 && len(rule.DefaultParts) == 0 {
		k.domain(side{values: map[string]any{rule.NaturalKey[0]: id}}, rule, rule.NaturalKey, typ, footprint.Read, true, "")
	}
	return observed(k.claims, service)
}

// ReadTogether returns the claims, in mode r, on what several attributes of the
// type typ name together, such as the bucket and key of an object.
func (p *Policy) ReadTogether(scope, typ string, attributes, values []string, service string) []footprint.Claim {
	k := keys{scope: scope, policy: p}
	object := map[string]any{}
	for i, a := range attributes {
		object[a] = values[i]
	}
	rule, _ := p.Rule(typ)
	if _, ok := p.Kind(typ); !ok {
		return nil
	}
	k.domain(side{values: object}, rule, attributes, typ, footprint.Read, false, "")
	return observed(k.claims, service)
}

func observed(claims []footprint.Claim, service string) []footprint.Claim {
	for i := range claims {
		claims[i].Reason = ObservedRead + ": " + service
		claims[i].Addresses = nil
	}
	return claims
}

// Claim is Key for the key of a claim that has a reason: the ID of an object
// that the proxy saw being read is written as a digest, whatever its type.
func (s Shown) Claim(key footprint.Key, reason string) string {
	if strings.HasPrefix(reason, ObservedRead) {
		s.Policy = nil // no type is named
	}
	return s.Key(key)
}
