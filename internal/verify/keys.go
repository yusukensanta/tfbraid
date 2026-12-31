package verify

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// This file is layer 1 of DESIGN.md 13.5: it turns one planned write into the
// `real:` keys of the real objects that the write touches.
//
// What it must keep: two transactions derive the same key for one real
// object, each from its own plan alone. A key that only one of them can
// compute is a missed conflict. So a key is made of nothing but the type name
// of the provider, a type name, and planned values, and where a value that a
// key needs cannot be used, the write gets no narrower key: the change then
// needs the whole state.

// Change is one planned write as the plan JSON has it.
type Change struct {
	Address string
	// Type is the resource type, and Provider the address of its provider as
	// the plan writes it, such as registry.terraform.io/hashicorp/aws.
	Type, Provider string
	// Before and After are the objects before and after the change. One of
	// them is nil for a create and for a delete.
	Before, After any
	// Replaced says that the write ends the object before and makes a new one, in
	// either order, so that After is of an object that does not exist yet.
	Replaced bool
	// AfterUnknown marks the values that are not known before the apply, and
	// the other two the sensitive ones, in the shape of the plan JSON: true in
	// place of a value, or of anything that holds it.
	AfterUnknown, BeforeSensitive, AfterSensitive any
	// OwnCreate reports whether the value of an attribute, which the plan does
	// not know, comes only from resources that the same plan creates, or
	// replaces while it claims the object that goes away (Identified). Nobody
	// else can refer to the new object yet, so it needs no key. Nil means
	// that this cannot be told.
	OwnCreate func(attribute string) bool
	// Generated reports whether the configuration leaves an attribute unset,
	// so that an unknown value of it is one that the provider makes up. It
	// matters for a natural key, where a made-up name is new, so that no other
	// create can have it, and for an entry that says what an argument that is
	// left out means (Touch.UnsetNone). Nil means that this cannot be told.
	Generated func(attribute string) bool
	// Filled reports the same of an argument that the configuration sets: it is
	// certain to come to null, or to something empty that the provider takes for
	// it. It does not tell a made-up name from a default that exists, so it counts
	// only where that is certain, too (madeUp, leftOut). Nil means that this
	// cannot be told.
	Filled func(attribute string) bool
}

// maxID is the length up to which an ID is part of a key as it is. A longer
// one is replaced by its digest: keys are stored with every reservation.
const maxID = 512

// identity are the attributes that hold the ID of the object itself. A parent
// is referred to by ID in some types and by ARN in others, so a write claims
// both, and either meets the reference.
var identity = []string{"id", "arn"}

// Scope returns the scope of the keys of a provider's resources: the type
// name of the provider, which is the last part of its address in the plan.
// registry.terraform.io/hashicorp/aws and registry.opentofu.org/hashicorp/aws
// both give "aws".
//
// The design asks for account and region (DESIGN.md 13.5). A plan does not
// tell them reliably, and two forms of the scope for one object would be two
// keys. The type name alone only blocks more: one ID in two accounts.
func Scope(provider string) string {
	return provider[strings.LastIndex(provider, "/")+1:]
}

// manages has the providers that manage the objects of another one, by their
// scopes: what google-beta calls google_compute_network is what google calls
// so, with the same ID.
var manages = map[string]string{"google-beta": "google", "awscc": "aws"}

// namespace is where the keys of the objects of a type stand.
type namespace struct{ scope, typ string }

// namespaces returns every namespace under which an object of a type is
// claimed. The first is the scope of the provider and the type that the policy has for such
// objects (Policy.Kind). The others only add keys, all in the same mode:
//   - under the type itself, where the policy has another one: a transaction
//     that was reserved before the rule got its `same_as` has that key;
//   - under the scope of the provider whose objects these are (manages), for a
//     type that is named as that provider names its own.
//
// So no key is ever left out in favour of another, and a claim that an older
// version stored is met as before.
func (p *Policy) namespaces(scope, typ string) []namespace {
	kind, _ := p.Kind(typ) // derive has made sure that there is one
	out := []namespace{{scope, kind}}
	if kind != typ {
		out = append(out, namespace{scope, typ})
	}
	if other, ok := manages[scope]; ok {
		for _, at := range slices.Clone(out) {
			if strings.HasPrefix(at.typ, other+"_") {
				out = append(out, namespace{other, at.typ})
			}
		}
	}
	return out
}

// Keys returns the claims on real objects for one write: the object itself by
// ID and by ARN, the objects that the rule of its type says it touches, and
// its natural key. Each comes from the values before the change and from
// those after it, and is made under every name that the kind of object has
// (namespaces).
//
// If exclusive is not empty, no such claims can stand for the write, and the
// change must hold the whole state. It says why, and names the address and
// the attribute, never a value.
func (p *Policy) Keys(c Change) (claims []footprint.Claim, exclusive string) {
	k := p.derive(c)
	if k.exclusive != "" {
		return nil, k.exclusive
	}
	return k.claims, ""
}

// WithoutRule reports whether the policy has no rule for the objects of a
// resource type, and returns the type that a rule would have to name: the
// type itself, or the one that its rule says it is the same as (DESIGN.md
// 13.4). It is false for a type without a single name, whose every change
// holds the whole state.
func (p *Policy) WithoutRule(typ string) (kind string, without bool) {
	kind, single := p.Kind(typ)
	if _, listed := p.Rule(kind); listed || !single {
		return "", false
	}
	return kind, true
}

// TypeKey returns the claims that every write of a type without a rule makes on
// the type as a whole (DESIGN.md 13.4): nobody has said which other objects
// such a write touches. It is a shared change, in every mode, so that a
// transaction that was reserved before a switch to strict mode is met by one
// that comes after it. There is none for a type that has a rule. Where a rule
// says that a type is the same as one without a rule, the write is one of
// that type.
func (p *Policy) TypeKey(c Change) []footprint.Claim {
	kind, without := p.WithoutRule(c.Type)
	if !without {
		return nil
	}
	var claims []footprint.Claim
	for _, at := range p.namespaces(Scope(c.Provider), kind) {
		claims = append(claims, footprint.Claim{
			Key: footprint.Type(at.scope, at.typ), Mode: footprint.Change,
			Reason: "the policy has no rule for the type " + kind, Addresses: []string{c.Address},
		})
	}
	return claims
}

// Unfit returns the attribute paths that the rule of the write's type names
// and that the planned object does not fit: it has no such attribute, or has
// there what cannot name an object. Each is a reason for which Keys gives the
// write no keys (DESIGN.md 13.5). The usual cause is a provider whose schema
// is not the one that the rule was written for, or a mistyped rule. Sorted,
// and empty for a write whose rule fits.
func (p *Policy) Unfit(c Change) []string {
	unfit := p.derive(c).unfit
	slices.Sort(unfit)
	return slices.Compact(unfit)
}

// derive makes the keys of one write, or finds why there are none.
func (p *Policy) derive(c Change) keys {
	k := keys{change: c, scope: Scope(c.Provider), policy: p}
	if k.scope == "" || c.Type == "" {
		k.exclusive = c.Address + ": the plan does not name the provider or the type of the resource"
		return k
	}
	rule, _ := p.Rule(c.Type)
	// Every type that a key of this write is made under, before any key is
	// made: one that has no single name gives no key at all.
	for _, typ := range append([]string{c.Type}, touched(rule)...) {
		if _, ok := p.Kind(typ); !ok {
			named, _ := p.Rule(typ)
			k.exclusive = fmt.Sprintf("%s: the policy says that %s is the same as %s, which is itself the same as another type; "+
				"same_as must name a type whose rule has no same_as", c.Address, typ, named.SameAs)
			return k
		}
	}
	for _, s := range []side{
		{values: c.Before, sensitive: c.BeforeSensitive},
		{values: c.After, unknown: c.AfterUnknown, sensitive: c.AfterSensitive},
	} {
		if s.values == nil {
			continue // a create has nothing before, a delete nothing after
		}
		for _, attribute := range identity {
			k.own(s, attribute)
		}
		for _, t := range rule.Touches {
			if len(t.Attributes) == 1 {
				k.parent(s, rule, t)
			} else {
				k.domain(s, rule, t.Attributes, t.As, t.Mode, false, strings.Join(t.Attributes, ", ")+" of "+c.Address)
			}
		}
		if len(rule.NaturalKey) > 0 {
			k.natural(s, rule)
		}
	}
	return k
}

// touched returns the types that the entries of a rule name with `as`.
func touched(rule Rule) []string {
	var out []string
	for _, t := range rule.Touches {
		out = append(out, t.As)
	}
	return out
}

// Identified reports whether a write claims the object that it finds, by one
// of its identity attributes: before are the values before the change, and
// sensitive their marks, as in a Change.
//
// It is what must hold of a resource that a plan replaces before a value
// from the new object can go without a key (DESIGN.md 13.5): the replacement
// itself then holds the old object in mode w, against everyone who touches
// it, so nothing that names the old object can slip past the change.
func Identified(before, sensitive any) bool {
	s := side{values: before, sensitive: sensitive}
	for _, attribute := range identity {
		if v := s.look(attribute); v.state == isKnown {
			if id, ok := text(v.value); ok && id != "" {
				return true
			}
		}
	}
	return false
}

// keys collects the claims of one write.
type keys struct {
	change    Change
	scope     string
	policy    *Policy
	claims    []footprint.Claim
	exclusive string // the first reason why no keys can stand for the write
	// unfit are the paths of the rule that the planned object does not fit.
	unfit []string
}

// add claims the object id of the type typ, under every name that such an
// object has, so that two names of one kind of object meet.
func (k *keys) add(typ, id string, mode footprint.Mode, reason string) {
	if len(id) > maxID {
		sum := sha256.Sum256([]byte(id))
		id = "sha256:" + hex.EncodeToString(sum[:])
	}
	for _, at := range k.policy.namespaces(k.scope, typ) {
		claim := footprint.Claim{
			Key: footprint.Real(at.scope, at.typ, id), Mode: mode, Reason: reason, Addresses: []string{k.change.Address},
		}
		if !slices.ContainsFunc(k.claims, func(have footprint.Claim) bool { return have.Key == claim.Key && have.Mode == claim.Mode }) {
			k.claims = append(k.claims, claim) // else the same before and after the change
		}
	}
}

// byName is the end of the reason of a claim that is made of the name in an
// ARN. The key has the name alone, so it is also that of another object.
const byName = ", by the name in its ARN; an object of that name in another account or region has the same key"

// inLowerCase and byRecord are the ends of the reasons of claims that are made of
// a name in another form than the plan has it.
const (
	inLowerCase = ", in lower case; the names of its type are the same in both"
	inOneForm   = ", as DNS reads it"
	byRecord    = ", which a record can be called without the name of its zone"
)

// object claims the object that a value names under the type typ: by the
// value as it stands, and, where the rule of that type says how its ARN has
// the name (`arn_name`), by the name as well. So whoever has the name meets
// whoever has the ARN. All of these claims have the mode of the entry: one of
// two changes that meet here can be c on both sides, which no weaker claim
// for one of them would tell from w.
func (k *keys) object(typ, attribute, id string, mode footprint.Mode) {
	reason := attribute + " of " + k.change.Address
	add := func(id, reason string) {
		k.add(typ, id, mode, reason)
		if lower := strings.ToLower(id); lower != id && k.policy.lowerCase(typ) {
			k.add(typ, lower, mode, reason+inLowerCase)
		}
	}
	add(id, reason)
	pattern, ok := k.policy.arnName(typ)
	if !ok {
		return
	}
	r, err := pattern.read(id)
	if err != nil {
		k.fail(attribute, whyForm)
		return
	}
	for _, arn := range r.arns {
		add(arn, reason)
	}
	for _, name := range r.names {
		if name != id {
			add(name, reason+byName)
		}
	}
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

// refersToLower reports the same of a type whose names are one in upper and lower
// case.
func (p *Policy) refersToLower(rule Rule, attribute string) bool {
	return slices.ContainsFunc(rule.Touches, func(t Touch) bool {
		return len(t.Attributes) == 1 && t.Attributes[0] == attribute && p.lowerCase(t.As)
	})
}

// aspect is what is known of one of the attributes that name a place.
type aspect struct {
	arn   *arnPattern // of the type that the value refers to, or nil
	lower bool        // upper and lower case are one
	dns   bool        // it is a DNS name in a zone
}

func (p *Policy) aspect(rule Rule, attribute string) aspect {
	out := aspect{lower: p.refersToLower(rule, attribute), dns: attribute == rule.DNSName}
	if pattern, ok := p.refersTo(rule, attribute); ok {
		out.arn = &pattern
	}
	return out
}

func (k *keys) fail(attribute, why string) {
	if k.exclusive == "" {
		k.exclusive = fmt.Sprintf("%s: %s %s", k.change.Address, attribute, why)
	}
	if why == whyAbsent || why == whyShape || why == whyNotOne || why == whyLists {
		// The rule and the object disagree, which no other plan of the
		// same resource would mend: worth telling apart from a value that
		// this one plan does not show.
		k.unfit = append(k.unfit, attribute)
	}
}

// Why a value cannot be part of a key.
const (
	whySensitive = "is sensitive, and keys are published"
	whyUnknown   = "is not known before the apply, so the plan does not tell which real object it names"
	whyAbsent    = "is named by the policy, and the planned object does not fit that path"
	whyShape     = "is named by the policy and is neither a value nor a list of values"
	whyForm      = "is neither a name nor an ARN that the policy can read (arn_name), so the plan does not tell which real object it names"
	whyDNS       = "is longer than a DNS name can be"
	whyNotOne    = "is named by the policy with other attributes and is not a single value"
	whyLists     = "is a second list among the attributes that the policy names together"
)

// own claims the object itself by one of its identity attributes. A type
// need not have the attribute. A value that is not known yet belongs to an
// object that the apply creates or gives a new identity, which nobody else
// can refer to before that.
func (k *keys) own(s side, attribute string) {
	switch v := s.look(attribute); v.state {
	case isSensitive:
		k.fail(attribute, whySensitive)
	case isKnown:
		if id, ok := text(v.value); ok && id != "" {
			k.object(k.change.Type, attribute, id, Self)
		}
	}
}

// parent claims the objects that one attribute names: one for a value, one
// for each element of a list or set.
func (k *keys) parent(s side, rule Rule, t Touch) {
	attribute := t.Attributes[0]
	v := s.each(attribute)
	switch v.state {
	case isSensitive:
		k.fail(attribute, whySensitive)
		return
	case isAbsent:
		k.fail(attribute, whyAbsent)
		return
	case isUnknown:
		if !t.UnsetNone || !k.leftOut(attribute) {
			k.unknown(attribute)
		}
		return
	case isNull:
		return
	}
	values, isList := v.value.([]any)
	if !isList {
		values = []any{v.value}
	}
	ids, unknown, ok := texts(values, v.unknown) // a single value has no marks: it is known
	if !ok {
		k.fail(attribute, whyShape)
		return
	}
	for _, id := range ids { // beside an unknown one, the others still name their objects
		if _, ok := k.policy.arnName(t.As); !ok && !k.policy.lowerCase(t.As) {
			if p := k.policy.aspect(rule, attribute); p.arn != nil || p.lower {
				k.place(t.Attributes, t.As, t.Mode, []string{id}, []aspect{p}, func(parts []string) string { return parts[0] }, attribute+" of "+k.change.Address)
				continue
			}
		}
		k.object(t.As, attribute, id, t.Mode)
	}
	if unknown {
		k.unknown(attribute)
	}
}

// leftOut reports whether the write makes a new object and its configuration
// gives the argument no value, so that the plan does not know it only because the
// provider will report one. What an object had that is replaced is claimed from
// the values before.
func (k *keys) leftOut(attribute string) bool {
	return (k.change.Before == nil || k.change.Replaced) && k.unvalued(attribute)
}

// unvalued reports whether the configuration leaves an argument out or sets it to
// nothing.
func (k *keys) unvalued(attribute string) bool {
	return k.change.Generated != nil && k.change.Generated(attribute) || k.change.Filled != nil && k.change.Filled(attribute)
}

// madeUp reports whether a part of a natural key that the plan does not know is a
// name that the provider makes up, so that no other creation can ask for it.
//
// Where the configuration has the argument and it comes to nothing, the part must
// be certain to be a name and not a parent that a default stands for: the object
// has an attribute for the beginning of it, as name has name_prefix, and no entry of
// the rule touches an object by it.
func (k *keys) madeUp(s side, rule Rule, attribute string) bool {
	if k.change.Generated != nil && k.change.Generated(attribute) {
		return true
	}
	parent := slices.ContainsFunc(rule.Touches, func(t Touch) bool { return len(t.Attributes) == 1 && t.Attributes[0] == attribute })
	return !parent && k.change.Filled != nil && s.look(attribute+"_prefix").state != isAbsent && k.change.Filled(attribute)
}

// unknown decides about a value that the plan does not know.
func (k *keys) unknown(attribute string) {
	if k.change.OwnCreate == nil || !k.change.OwnCreate(attribute) {
		k.fail(attribute, whyUnknown)
	}
}

// natural claims the natural key of the object.
//
// Where the rule says that a part stands for a default when it is left out, the
// plan of an object that leaves it out does not know the whole key. So the other
// parts are a key of their own. An object without the part claims it for writing,
// and one that names its parent shares it. The two meet, whatever the parent is
// called, and two objects that both name their parents do not.
func (k *keys) natural(s side, rule Rule) {
	reason := "natural key of " + k.change.Address
	if len(rule.DefaultParts) > 0 {
		mode := footprint.Change
		for _, attribute := range rule.DefaultParts {
			v := s.look(attribute)
			if v.state == isNull || v.state == isKnown && v.value == "" || v.state == isUnknown && k.unvalued(attribute) {
				mode = footprint.Write
			}
		}
		k.domain(s, rule, rule.rest(), k.change.Type, mode, true, reason+", without "+strings.Join(rule.DefaultParts, ", "))
		if mode == footprint.Write {
			return
		}
	}
	k.domain(s, rule, rule.NaturalKey, k.change.Type, Self, true, reason)
}

// domain claims what several attributes name together, or the natural key of
// the object: the ID is name=value for each attribute, in the order of the
// rule. If one of them has no value, null or empty, the domain does not apply
// to the object, and nothing is claimed, whatever the other parts are. Null
// and empty count alike, because what one plan has as null another has as an
// empty string.
//
// One of the attributes can hold a list or a set, such as the groups that a
// user is added to: each element is then a domain with the others. The natural
// key has one value for each attribute, since it names one object.
//
// natural says that the attributes are the natural key. Then a part that is
// unknown because the configuration does not set it is a name that the
// provider makes up (as with name_prefix): it is new, nobody else can ask for
// it, and no key is needed. For a parent this does not hold: what a provider
// fills in there can be an object that exists, such as the default network.
func (k *keys) domain(s side, rule Rule, attributes []string, typ string, mode footprint.Mode, natural bool, reason string) {
	found := make([]looked, len(attributes))
	absent := false
	for i, attribute := range attributes {
		found[i] = s.look(attribute)
		if found[i].state == isAbsent {
			k.fail(attribute, whyAbsent) // every such part, for Unfit
			absent = true
		}
	}
	if absent {
		return
	}
	parts := make([]string, len(attributes))
	list, elements, unknownElement := -1, []string(nil), false
	about := make([]aspect, len(attributes))
	for i, attribute := range attributes {
		about[i] = k.policy.aspect(rule, attribute)
		if natural && k.policy.lowerCase(typ) {
			about[i].lower = true // the names of the type itself
		}
		switch found[i].state {
		case isNull:
			return
		case isKnown:
			if values, isList := found[i].value.([]any); isList && !natural {
				if list >= 0 {
					k.fail(attribute, whyLists)
					return
				}
				list = i
				var ok bool
				if elements, unknownElement, ok = texts(values, found[i].unknown); !ok {
					k.fail(attribute, whyNotOne)
					return
				}
				if len(elements) == 0 && !unknownElement {
					return
				}
				continue
			}
			value, ok := text(found[i].value)
			if !ok {
				k.fail(attribute, whyNotOne)
				return
			}
			if value == "" && !about[i].dns { // an empty one is the name of the zone
				return
			}
			parts[i] = value
		}
	}
	// Every part has a value. Those that cannot be used decide now.
	unknown := false
	for i, attribute := range attributes {
		switch found[i].state {
		case isSensitive:
			k.fail(attribute, whySensitive)
			return
		case isUnknown:
			// With a part that only this plan's own creates decide, nobody
			// else can name the same domain yet.
			if !natural || !k.madeUp(s, rule, attribute) {
				k.unknown(attribute)
			}
			unknown = true
		}
	}
	if unknown {
		return
	}
	if unknownElement {
		k.unknown(attributes[list]) // the others still name their domains
	}
	if list < 0 {
		list, elements = 0, parts[:1]
	}
	for _, element := range slices.Clone(elements) {
		parts[list] = element
		k.place(attributes, typ, mode, parts, about, func(parts []string) string {
			var b strings.Builder
			for i, part := range parts {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(attributes[i] + "=" + encode(part))
			}
			return b.String()
		}, reason)
	}
}

// texts returns the elements of a list as they stand in a key, without those
// that are null or empty, and whether one is not known. ok is false if one is
// no single value.
func texts(values []any, marks any) (out []string, unknown, ok bool) {
	for i, value := range values {
		if anyTrue(child(marks, strconv.Itoa(i))) {
			unknown = true
			continue
		}
		if value == nil {
			continue
		}
		s, ok := text(value)
		if !ok {
			return nil, false, false
		}
		if s != "" {
			out = append(out, s)
		}
	}
	return out, unknown, true
}

// maxTails is how many values with a part behind the name one entry of a rule
// may join. Each can stand for two objects or more, and a key is made of every
// combination.
const maxTails = 4

// Check says which rule would need too many keys for one change. Parse has
// asked it for a file by itself; a policy that Merge made has to be asked
// again, since a rule can refer to a type that the other file describes.
func (p *Policy) Check() error {
	for _, typ := range p.Types() {
		if p.tails(p.rules[typ]) {
			return errtext.Errorf("the rule for %s: an entry of touches, or natural_key, joins more than four attributes that refer to types whose arn_name has a part in brackets", errtext.Name(typ))
		}
	}
	return nil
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

// A DNS name has 255 bytes at most, and so 127 parts between dots. Each makes a
// key, so a longer one is not taken for a name.
const maxName, maxLabels = 255, 127

// dnsForm returns a DNS name as every writing of it gives it: in lower case and
// without the dot at the end.
func dnsForm(name string) string { return strings.ToLower(strings.TrimSuffix(name, ".")) }

// shorter returns what a record can be called in place of its whole name, whatever
// its zone is: www.example.com is "www" in the zone example.com, "www.example" in
// the zone com, and nothing at all in a zone of its own name.
func shorter(name string) []string {
	out := []string{""}
	for i := range len(name) {
		if name[i] == '.' {
			out = append(out, name[:i])
		}
	}
	return out
}

// place claims what values name together under typ, or one value that names a
// place and no parent. about says what is known of each value: the pattern of the
// object that it refers to, and in which forms a name can be written; join makes
// the ID.
//
// The place is claimed by the values as they stand, and by the names in them.
// Whoever claims a place excludes everybody else there, so the claim by name
// can be weaker for two whole ARNs than for a name: it meets every claim that
// was made from a name alone, which does not tell the account and the region,
// and not the claim from an ARN of another account or region.
//
// Every such claim is made once more with the names in the one form that upper and
// lower case, or the writings of a DNS name, have in common. A record is then also
// claimed by what it can be called without the name of its zone, which no plan
// tells. That claim is weaker again: it meets a record that is written so, and not
// another whole name that begins alike.
func (k *keys) place(attributes []string, typ string, mode footprint.Mode, values []string, about []aspect, join func([]string) string, reason string) {
	same, named := [][]string{nil}, [][]string{nil}
	refers, whole := false, true
	for i, value := range values {
		if about[i].dns && (len(value) > maxName || strings.Count(value, ".") > maxLabels) {
			k.fail(attributes[i], whyDNS)
			return
		}
		r := reading{names: []string{value}, whole: true}
		if about[i].arn != nil {
			var err error
			if r, err = about[i].arn.read(value); err != nil {
				k.fail(attributes[i], whyForm)
				return
			}
			if r.names == nil {
				r.names = []string{value} // it refers to something else
			} else {
				refers, whole = true, whole && r.whole
			}
		}
		same, named = times(same, append([]string{value}, r.arns...)), times(named, r.names)
	}
	weaker := mode
	if mode == footprint.Write && k.policy.onlyWritten(typ, attributes) {
		weaker = footprint.Change
	}
	have := map[string]bool{}
	claim := func(rows [][]string, mode footprint.Mode, reason string) {
		for _, row := range rows {
			if id := join(row); !have[id] {
				have[id] = true
				k.add(typ, id, mode, reason)
			}
			one, why := oneForm(row, about)
			if id := join(one); !have[id] {
				have[id] = true
				k.add(typ, id, mode, reason+why)
			}
			for i, p := range about {
				if !p.dns || one[i] == "" {
					continue
				}
				for _, name := range shorter(one[i]) {
					called := slices.Clone(one)
					called[i] = name
					k.add(typ, join(called), weaker, reason+byRecord)
				}
			}
		}
	}
	claim(same, mode, reason)
	if !refers {
		return
	}
	if whole {
		mode = weaker
	}
	claim(named, mode, reason+byName)
}

// oneForm returns what values name together in the form that all writings of it
// have in common, and why it is not as it stands, if it is not.
func oneForm(row []string, about []aspect) (out []string, why string) {
	out = slices.Clone(row)
	for i, p := range about {
		switch {
		case p.dns:
			out[i] = dnsForm(row[i])
		case p.lower:
			out[i] = strings.ToLower(row[i])
		}
		switch {
		case out[i] == row[i]:
		case p.dns:
			why = inOneForm
		case why == "":
			why = inLowerCase
		}
	}
	return out, why
}

// times returns every row with each of the values behind it.
func times(rows [][]string, values []string) [][]string {
	var out [][]string
	for _, row := range rows {
		for _, v := range values {
			out = append(out, append(slices.Clone(row), v))
		}
	}
	return out
}

// onlyWritten reports whether every rule that claims a place of this form
// under a type does so in mode w.
func (p *Policy) onlyWritten(typ string, attributes []string) bool {
	kind, _ := p.Kind(typ)
	for _, rule := range p.rules {
		if own, _ := p.Kind(rule.Type); own == kind && len(rule.DefaultParts) > 0 && slices.Equal(attributes, rule.rest()) {
			return false // natural shares it
		}
		for _, t := range rule.Touches {
			if as, _ := p.Kind(t.As); as != kind || t.Mode == footprint.Write {
				continue
			}
			if len(attributes) == 1 && len(t.Attributes) == 1 || slices.Equal(attributes, t.Attributes) {
				return false
			}
		}
	}
	return true
}

// encode makes a value safe as one part of a joined ID: the characters that
// separate the parts, the slash, and control characters are percent-encoded,
// and so is the percent sign, so that two different values never read the
// same.
func encode(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune("%,=/", r) || unicode.IsControl(r) {
			for _, c := range []byte(string(r)) {
				fmt.Fprintf(&b, "%%%02X", c)
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// text renders a single value for a key. A number is written without an
// exponent, so that 42 reads the same wherever it comes from. Lists and
// objects have no such form.
func text(v any) (string, bool) {
	switch v := v.(type) {
	case string:
		return v, true
	case bool:
		return strconv.FormatBool(v), true
	case json.Number:
		if f, _, err := big.ParseFloat(v.String(), 10, 512, big.ToNearestEven); err == nil {
			return f.Text('f', -1), true
		}
		return v.String(), true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	}
	return "", false
}

// side is the object before or after a change, with the marks of the plan.
type side struct {
	values, unknown, sensitive any
}

const (
	isNull      = iota // no value: null, or a block that is not there
	isKnown            // value holds it; for a list, unknown marks its elements
	isUnknown          // not known before the apply
	isSensitive        // must not be looked at
	isAbsent           // the object has no such attribute, or another shape than the path
)

type looked struct {
	state   int
	value   any
	unknown any
}

// look finds the value at an attribute path: names joined by dots, with a
// number for an element of a list (DESIGN.md 13.4).
func (s side) look(path string) looked {
	steps := strings.Split(path, ".")
	// First of all: a sensitive value is not read, whatever else holds.
	marks := s.sensitive
	for _, step := range steps {
		if marks == true {
			break
		}
		marks = child(marks, step)
	}
	if anyTrue(marks) {
		return looked{state: isSensitive}
	}
	v, unknown := s.values, s.unknown
	for _, step := range steps {
		if unknown == true {
			return looked{state: isUnknown}
		}
		unknown = child(unknown, step)
		switch node := v.(type) {
		case map[string]any:
			next, ok := node[step]
			switch {
			case ok:
				v = next
			case anyTrue(unknown):
				// The plan leaves a value that it does not know out of the object.
				return looked{state: isUnknown}
			default:
				return looked{state: isAbsent}
			}
		case []any:
			i, err := strconv.Atoi(step)
			switch {
			case err != nil || i < 0:
				return looked{state: isAbsent}
			case i >= len(node):
				return looked{state: isNull}
			}
			v = node[i]
		case nil:
			if anyTrue(unknown) {
				return looked{state: isUnknown}
			}
			return looked{state: isNull}
		default:
			return looked{state: isAbsent} // a value where the path goes on
		}
	}
	if unknown == true {
		return looked{state: isUnknown}
	}
	switch v.(type) {
	case []any:
		return looked{state: isKnown, value: v, unknown: unknown}
	case map[string]any:
		return looked{state: isAbsent} // an object names nothing
	}
	if anyTrue(unknown) {
		return looked{state: isUnknown}
	}
	if v == nil {
		return looked{state: isNull}
	}
	return looked{state: isKnown, value: v}
}

// each finds the values at a path that has the step "*", which stands for every
// element of a list or set of blocks: vpc.*.vpc_id is a list of the vpc_id of each
// block. Without the step it is look.
//
// An answer is a list of all that the blocks have there, or none: a list of blocks
// that is not known is not known here, one element that is not known is marked in
// the answer, and one that is sensitive, or lacks the attribute, decides for all.
func (s side) each(path string) looked {
	before, after, found := strings.Cut(path, "."+every+".")
	if !found {
		return s.look(path)
	}
	marks := s.sensitive
	for _, step := range strings.Split(before, ".") {
		if marks == true {
			break
		}
		marks = child(marks, step)
	}
	if marks == true {
		return looked{state: isSensitive}
	}
	blocks := side{values: s.values, unknown: s.unknown}.look(before)
	if blocks.state != isKnown {
		return blocks
	}
	list, ok := blocks.value.([]any)
	if !ok {
		return looked{state: isAbsent}
	}
	values, unknown := []any{}, []any{}
	for i, block := range list {
		at := strconv.Itoa(i)
		v := side{values: block, unknown: child(blocks.unknown, at), sensitive: child(marks, at)}.look(after)
		switch v.state {
		case isSensitive, isAbsent:
			return v
		case isUnknown:
			values, unknown = append(values, nil), append(unknown, true)
		case isKnown:
			elements, isList := v.value.([]any)
			if !isList {
				elements = []any{v.value}
			}
			for j, element := range elements {
				values, unknown = append(values, element), append(unknown, anyTrue(child(v.unknown, strconv.Itoa(j))))
			}
		}
	}
	return looked{state: isKnown, value: values, unknown: unknown}
}

// child returns the marks below one step of a path. Marks have the shape of
// the value, and what is not marked may be left out.
func child(marks any, step string) any {
	switch node := marks.(type) {
	case map[string]any:
		return node[step]
	case []any:
		if i, err := strconv.Atoi(step); err == nil && i >= 0 && i < len(node) {
			return node[i]
		}
	}
	return nil
}

// anyTrue reports whether anything at or below marks is marked.
func anyTrue(marks any) bool {
	switch node := marks.(type) {
	case bool:
		return node
	case map[string]any:
		for _, m := range node {
			if anyTrue(m) {
				return true
			}
		}
	case []any:
		for _, m := range node {
			if anyTrue(m) {
				return true
			}
		}
	}
	return false
}
