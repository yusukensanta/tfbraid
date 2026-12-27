// Package reader041 is how tfbraid v0.4.1 reads a policy file: parse.go,
// arnname.go, and importid.go of its package verify as they were, and what they
// need of the rest in this file. A test of package verify shows with it that this
// version refuses a file with a field that came later, and does not pass over it.
// It is a record of that version: do not change it.
package reader041

import (
	"maps"
	"slices"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

const Version = 1

const maxTails = 4

// Class says how well an action can be undone (DESIGN.md 13.8).
type Class string

const (
	Reversible   Class = "reversible"
	Lossy        Class = "lossy"        // undone, but not to the same object or content
	Irreversible Class = "irreversible" // cannot be undone
)

// The actions that `rollback` can name. They are the actions of a plan as
// package discover writes them; "forget" and "import" have a fixed class.
var rollbackActions = []string{"create", "update", "replace", "delete"}

// Touch names one other real object, or one domain inside it, that an instance
// of a type contends on.
type Touch struct {
	// Attributes are the paths whose planned values identify the object. One
	// path is the usual case: the ID of a parent. Several paths name one domain
	// together, such as zone, name, and type of a DNS record.
	Attributes []string
	// As is the type of the object touched, such as aws_security_group. Two
	// rules that touch one object must use the same name for it.
	As string
	// Mode is how the instance uses the object.
	Mode footprint.Mode
}

// Rule is what the policy says about one resource type. The zero value, with
// the type filled in, is the default for a type that the policy does not name.
// A Rule shares its slices and its map with the Policy: do not change them.
type Rule struct {
	Type string
	// SameAs says that the objects of the type are objects of another type,
	// which it names: aws_alb is another name for aws_lb. The keys of the
	// object itself and its natural key are then made under that type, so
	// that both names give one key for one object, and whatever touches the
	// other type meets this one. Empty means that the type stands for itself.
	// The type that it names has no SameAs of its own: use Policy.Kind.
	SameAs string
	// Touches are the objects other than the instance itself.
	Touches []Touch
	// NaturalKey lists the attributes that name an object before it exists. Two
	// creates with equal values for all of them collide. Empty means none.
	NaturalKey []string
	// Rollback holds the classes that the policy sets by action, for "create",
	// "update", "replace", and "delete". Use RollbackClass to ask for a class.
	Rollback map[string]Class
	// OneWay lists the attributes whose update cannot be undone.
	OneWay []string
	// StoresData says that the type holds data which a delete loses.
	StoresData bool
	// ARNName says where the ARN of an object of the type has the name that
	// others can refer to it by, such as "arn:*:ecs:*:*:cluster/{name}".
	// Everything that a value of a rule names under this type is then claimed
	// under that name as well (arnname.go). Empty means that the objects of
	// the type are referred to in one form. A type with SameAs has none: that
	// of the other type counts.
	ARNName string
	// ImportCheck lists the attributes that an object must have as planned
	// before recover takes it for the one that a creation was to make. It is
	// for a type whose names are shared with objects of another kind.
	ImportCheck []string
	// ImportID is the template of the ID by which the engine imports an object
	// of the type, with {attribute path} for the value of an attribute, such
	// as "{bucket}/{key}". Empty means that an object is imported by the ID
	// that the engine reported when it was created. Use FillImportID.
	ImportID string
}

// Policy is a set of rules by resource type. It is not changed after it is
// made, so one Policy can be shared. A nil Policy has no rules.
type Policy struct {
	rules map[string]Rule
	arns  map[string]arnPattern // by type, for the rules with ARNName
}

// Rule returns the rule for a resource type, and whether the policy names the
// type. For a type that it does not name, the rule is the default: the object
// itself in mode Self, nothing else touched, no natural key, and the rollback
// classes that the action alone gives.
func (p *Policy) Rule(typ string) (rule Rule, listed bool) {
	if p != nil {
		if r, ok := p.rules[typ]; ok {
			return r, true
		}
	}
	return Rule{Type: typ}, false
}

// Kind returns the type under which the keys of the objects of a type are
// made: the type that its rule names with `same_as`, and the type itself
// without one. Every key goes through it, the `as` of a touch included, so
// that all rules agree on one name for one kind of object.
//
// It is false if the type that `same_as` names has a `same_as` itself. Parse
// refuses that in one file; a rule of the repository can still make such a
// chain with a built-in rule. Nothing says which end of a chain counts, so
// no key is made for such a type (DESIGN.md 13.4).
func (p *Policy) Kind(typ string) (kind string, ok bool) {
	rule, _ := p.Rule(typ)
	if rule.SameAs == "" {
		return typ, true
	}
	if other, _ := p.Rule(rule.SameAs); other.SameAs != "" {
		return "", false
	}
	return rule.SameAs, true
}

// arnName returns the pattern by which values name objects of a type: that of
// the type under which its keys are made.
func (p *Policy) arnName(typ string) (pattern arnPattern, ok bool) {
	if p == nil {
		return pattern, false
	}
	kind, _ := p.Kind(typ)
	pattern, ok = p.arns[kind]
	return pattern, ok
}

// Types returns the resource types that the policy names, sorted.
func (p *Policy) Types() []string {
	if p == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(p.rules))
}

// refersTo returns the pattern for the values of an attribute of a rule: that
// of the object which the rule touches by this attribute alone. It holds for
// every entry with the attribute, since a value has one meaning.
func (p *Policy) refersTo(rule Rule, attribute string) (pattern arnPattern, ok bool) {
	for _, t := range rule.Touches {
		if len(t.Attributes) == 1 && t.Attributes[0] == attribute {
			if pattern, ok = p.arnName(t.As); ok {
				return pattern, true
			}
		}
	}
	return pattern, false
}

// tails reports whether an entry of a rule joins too many such values.
func (p *Policy) tails(rule Rule) bool {
	many := func(attributes []string) bool {
		n := 0
		for _, a := range attributes {
			if pattern, ok := p.refersTo(rule, a); ok && pattern.sep != "" {
				n++
			}
		}
		return n > maxTails
	}
	return many(rule.NaturalKey) || slices.ContainsFunc(rule.Touches, func(t Touch) bool { return many(t.Attributes) })
}
