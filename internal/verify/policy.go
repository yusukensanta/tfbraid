// Package verify holds what tfbraid knows about resource types beyond their
// addresses: which other real objects an instance touches, which attributes
// name it before it exists, and how a change to it can be undone (DESIGN.md
// 13.4, 13.5, 13.8).
//
// It reads the policy, answers questions about it, and turns a planned write
// into the `real:` keys of the objects that the write touches (keys.go).
//
// The policy comes from two places: a file built into the binary, and
// `.tfbraid/policy.yaml` of the repository, whose rules replace the built-in
// ones by resource type. This package reads bytes only. The caller must take
// the repository's file from the base commit, never from the change that is
// planned or applied: otherwise a pull request could weaken the checks that
// are run on it (DESIGN.md 13.10).
package verify

import (
	_ "embed"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// Version is the only version of the policy format that this package reads.
const Version = 1

// Self is the mode in which a write claims the object itself. No rule changes
// it: two writes to one real object always conflict (DESIGN.md 13.2). A rule
// only adds what else the object touches, and a type without a rule touches
// nothing else (DESIGN.md 13.4, "Anything not listed").
const Self = footprint.Write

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
	// together, such as zone, name, and type of a DNS record. One path alone can
	// have the step "*", for each element of a list of blocks.
	Attributes []string
	// As is the type of the object touched, such as aws_security_group. Two
	// rules that touch one object must use the same name for it.
	As string
	// Mode is how the instance uses the object.
	Mode footprint.Mode
	// UnsetNone says that an argument which the configuration of a new object
	// leaves out names nothing: the provider reports a value for it that is empty,
	// and takes no object by default (`unset: none`). It stands beside one
	// attribute only.
	UnsetNone bool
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
	// DefaultParts are the attributes of NaturalKey that name an object which
	// exists when the configuration leaves them out, such as the default VPC for the
	// vpc_id of a security group (keys.natural). The others are never empty.
	DefaultParts []string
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
	// LowerCase says that names of objects of the type which differ in upper and
	// lower case only are one name. Everything that a value of a rule names under
	// this type is then claimed in lower case as well. Like ARNName it is said once,
	// in the rule of the type that is referred to, and not beside SameAs.
	LowerCase bool
	// DNSName is the attribute that holds a DNS name in a zone, which can be written
	// with and without the name of the zone. It is a part of an entry with several
	// attributes, or of the natural key (place in keys.go). Empty means none.
	DNSName string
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

// RollbackClass returns the class of DESIGN.md 13.8 for one planned action on
// an instance of the type. The action is one that package discover writes, and
// changed holds the attribute paths that an update changes.
//
// A class that the policy sets for the action wins over what the action and
// StoresData give. An update of a one-way attribute is irreversible whatever
// the policy sets, because that is the narrower statement.
func (r Rule) RollbackClass(action string, changed []string) Class {
	if action == "update" && r.changesOneWay(changed) {
		return Irreversible
	}
	if c, ok := r.Rollback[action]; ok {
		return c
	}
	switch action {
	case "create":
		// Undone by a delete, which loses what was stored in the meantime.
		if r.StoresData {
			return Lossy
		}
		return Reversible
	case "update", "import":
		return Reversible
	case "replace", "delete":
		// A replace contains a delete, so for a type that stores data it
		// loses that data too.
		if r.StoresData {
			return Irreversible
		}
		return Lossy
	case "forget":
		return Lossy
	}
	// An action that this package does not know: nothing says it can be undone.
	return Irreversible
}

// changesOneWay reports whether an update may change a one-way attribute. No
// changed paths means that anything may change. A path above or below a
// one-way attribute counts, since the doubtful case must be the careful one.
func (r Rule) changesOneWay(changed []string) bool {
	if len(r.OneWay) > 0 && len(changed) == 0 {
		return true
	}
	for _, one := range r.OneWay {
		for _, c := range changed {
			if within(one, c) || within(c, one) {
				return true
			}
		}
	}
	return false
}

// within reports whether the attribute path inner is outer or lies below it.
func within(inner, outer string) bool {
	return inner == outer || strings.HasPrefix(inner, outer+".")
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

// lowerCase reports whether names of objects of a type are one in upper and lower
// case. As for arnName, the type under which the keys are made says so.
func (p *Policy) lowerCase(typ string) bool {
	kind, _ := p.Kind(typ)
	rule, _ := p.Rule(kind)
	return rule.LowerCase
}

// rest returns the attributes of the natural key that are not default parts.
func (r Rule) rest() []string {
	return slices.DeleteFunc(slices.Clone(r.NaturalKey), func(a string) bool { return slices.Contains(r.DefaultParts, a) })
}

// Types returns the resource types that the policy names, sorted.
func (p *Policy) Types() []string {
	if p == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(p.rules))
}

// Merge returns the policy that applies to a repository. A rule of the
// repository replaces the built-in rule for the same type as a whole: fields
// are not combined, so that reading one rule tells everything about its type.
// Types that the repository does not name keep the built-in rule. Either
// argument may be nil.
func Merge(builtin, repository *Policy) *Policy {
	out := &Policy{rules: map[string]Rule{}, arns: map[string]arnPattern{}}
	for _, p := range []*Policy{builtin, repository} {
		if p == nil {
			continue
		}
		for typ, rule := range p.rules {
			out.rules[typ] = rule
			delete(out.arns, typ)
			if pattern, ok := p.arns[typ]; ok {
				out.arns[typ] = pattern
			}
		}
	}
	return out
}

//go:embed builtin.yaml
var builtinYAML []byte

var builtin = sync.OnceValues(func() (*Policy, error) {
	p, err := Parse(builtinYAML)
	if err != nil {
		// Only a broken build gets here; a test loads the file.
		return nil, fmt.Errorf("built-in policy: %w", err)
	}
	return p, nil
})

// Builtin returns the policy that ships with the binary.
func Builtin() (*Policy, error) { return builtin() }
