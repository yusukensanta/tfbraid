// Package footprint decides whether two transactions may run at the same time.
//
// It implements the conflict rule of DESIGN.md 13.2 and does no I/O. Together
// with package registry it carries the safety argument of the design, so a
// doubtful case must always count as a conflict.
package footprint

import (
	"strings"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// Mode is how a transaction uses a key.
type Mode string

const (
	Read   Mode = "r"
	Change Mode = "c" // a change that commutes with other Change claims
	Write  Mode = "w" // exclusive
)

func (m Mode) valid() bool { return m == Read || m == Change || m == Write }

func compatible(a, b Mode) bool { return a != Write && b != Write }

// Claim is one entry of a footprint.
type Claim struct {
	Key  Key  `json:"key"`
	Mode Mode `json:"mode"`
	// Changed narrows a Write on an addr key to the attribute paths that change
	// or are unknown until apply. Empty means any attribute may change, which is
	// the right value for create, delete, and replace.
	Changed []string `json:"changed,omitempty"`
	// Reason says where the claim comes from. For humans only.
	Reason string `json:"reason,omitempty"`
	// Addresses are the resource instances whose writes make a claim on a
	// real object. They play no part in a conflict. They are for the report
	// of the plan that makes the claim, which names the writes that are in
	// the way, and they are not stored with a reservation.
	Addresses []string `json:"-"`
}

// Code classifies a conflict. The values are part of the report format.
type Code string

const (
	WriteWrite      Code = "WRITE_WRITE"
	ReadWrite       Code = "READ_WRITE"
	ConfigSymbol    Code = "CONFIG_SYMBOL"
	RealResource    Code = "REAL_RESOURCE"
	ExclusiveChange Code = "EXCLUSIVE_CHANGE"
	OpaqueEffect    Code = "OPAQUE_EFFECT"
)

// Conflict is a pair of claims that cannot be held together.
type Conflict struct {
	Code   Code  `json:"code"`
	Mine   Claim `json:"mine"`
	Theirs Claim `json:"theirs"`
}

// Footprint is a validated, indexed set of claims. The zero value is empty.
type Footprint struct {
	claims []parsedClaim
	under  map[string][]int // path -> claims at that path or below it
	at     map[string][]int // path -> claims at exactly that path
}

type parsedClaim struct {
	Claim
	key     parsedKey
	changed [][]string
}

// New validates claims and indexes them.
func New(claims []Claim) (*Footprint, error) {
	f := &Footprint{under: map[string][]int{}, at: map[string][]int{}}
	for i, c := range claims {
		p, err := parseClaim(c)
		if err != nil {
			return nil, err
		}
		f.claims = append(f.claims, p)
		for n := range len(p.key.path) + 1 {
			id := pathID(p.key.path[:n])
			f.under[id] = append(f.under[id], i)
		}
		id := pathID(p.key.path)
		f.at[id] = append(f.at[id], i)
	}
	return f, nil
}

func parseClaim(c Claim) (parsedClaim, error) {
	if !c.Mode.valid() {
		return parsedClaim{}, errtext.Errorf("key %q: invalid mode %q", errtext.Name(c.Key), errtext.Name(c.Mode))
	}
	key, err := c.Key.parse()
	if err != nil {
		return parsedClaim{}, err
	}
	p := parsedClaim{Claim: c, key: key}
	if len(key.attr) > 0 && c.Mode != Read {
		// Providers send whole objects, so writes are never per attribute.
		return parsedClaim{}, errtext.Errorf("key %q: only reads can name an attribute", errtext.Name(c.Key))
	}
	if len(c.Changed) > 0 && (c.Mode != Write || !strings.HasPrefix(string(c.Key), "addr:")) {
		return parsedClaim{}, errtext.Errorf("key %q: changed attributes need a write on an address", errtext.Name(c.Key))
	}
	for _, path := range c.Changed {
		tokens, attr, err := tokenize(path)
		if err != nil || attr != nil {
			return parsedClaim{}, errtext.Errorf("key %q: invalid attribute path %q", errtext.Name(c.Key), errtext.Name(path))
		}
		p.changed = append(p.changed, tokens)
	}
	return p, nil
}

func pathID(path []string) string { return strings.Join(path, "\x00") }

// Conflicts returns every pair of claims in mine and theirs that conflict, in
// the order of mine. The result is empty if and only if both may be held.
func Conflicts(mine, theirs *Footprint) []Conflict {
	var out []Conflict
	for _, m := range mine.claims {
		add := func(candidates []int) {
			for _, i := range candidates {
				if t := theirs.claims[i]; conflict(m, t) {
					out = append(out, Conflict{Code: code(m, t), Mine: m.Claim, Theirs: t.Claim})
				}
			}
		}
		for n := range len(m.key.path) {
			add(theirs.at[pathID(m.key.path[:n])])
		}
		add(theirs.under[pathID(m.key.path)])
	}
	return out
}

func conflict(a, b parsedClaim) bool {
	return !compatible(a.Mode, b.Mode) && nested(a.key.path, b.key.path) &&
		touchesAttr(a, b) && touchesAttr(b, a)
}

// touchesAttr reports whether write w can affect what r reads. It is true
// unless r reads one attribute and w is known to leave that attribute alone.
func touchesAttr(w, r parsedClaim) bool {
	if len(r.key.attr) == 0 || len(w.changed) == 0 {
		return true
	}
	for _, c := range w.changed {
		if nested(c, r.key.attr) {
			return true
		}
	}
	return false
}

func code(a, b parsedClaim) Code {
	if len(a.key.path) == 0 || len(b.key.path) == 0 {
		return ExclusiveChange
	}
	if a.Key == Opaque && b.Key == Opaque {
		return OpaqueEffect
	}
	switch a.key.path[0] {
	case "cfg":
		return ConfigSymbol
	case "real":
		return RealResource
	}
	if a.Mode == Read || b.Mode == Read {
		return ReadWrite
	}
	return WriteWrite
}
