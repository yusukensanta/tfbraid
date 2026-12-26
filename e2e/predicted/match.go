package main

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// provider is the address of the provider as the keys need it.
const provider = "registry.terraform.io/hashicorp/aws"

// object is a resource instance as the state has it.
type object struct {
	Address, Type string
	Values        map[string]any
}

// applied is one apply: what was planned, what the state had before and
// after, and what the provider sent.
type applied struct {
	Name          string
	Input         discover.Input // without the policy
	Before, After []object
	Calls         []call
	Associations  associations // as they were before the apply and during it
	Attempt       bool
	Failed        error // of an attempt
}

// miss is a call, or one effect of it, that the plan did not predict.
type miss struct {
	Step, Type, Operation string
	Touches               string // the type of the object that is touched, or empty
	Why                   string
}

func (m miss) String() string {
	return fmt.Sprintf("%s: %s sent %s: %s", m.Step, m.Type, m.Operation, m.Why)
}

// matcher compares the calls of one apply with the claims of its plan.
type matcher struct {
	api    api
	policy *verify.Policy
	step   applied
	result discover.Result
	known  map[string]bool // every value that the plan or the state before has
	// exclusive has the types whose writes make the plan take the whole state,
	// each with the first reason. Their own calls are not compared; those of
	// the other types are, as if the plan had no such write.
	exclusive map[string]string
}

func newMatcher(a api, policy *verify.Policy, step applied) (*matcher, error) {
	m := &matcher{api: a, step: step, known: map[string]bool{}, exclusive: map[string]string{}}
	// A plan names one reason for taking the whole state. The rule of that
	// type is emptied, and the plan read again, until none is left.
	for {
		in := step.Input
		in.Policy = policy
		result, err := discover.Footprint(in)
		if err != nil {
			return nil, err
		}
		m.result, m.policy = result, policy
		why := wholeState(result)
		if why == "" {
			break
		}
		typ, _, _ := strings.Cut(why, ".") // the reason begins with an address
		if _, twice := m.exclusive[typ]; twice {
			return nil, fmt.Errorf("the plan takes the whole state without a rule: %s", why)
		}
		m.exclusive[typ] = why
		if policy, err = withRule(policy, verify.Rule{Type: typ}); err != nil {
			return nil, err
		}
	}
	result := m.result
	for _, o := range step.Before {
		m.learn(o.Values)
	}
	for _, w := range result.Writes {
		m.learn(w.Change.Before)
		m.learn(w.Change.After)
	}
	return m, nil
}

func (m *matcher) learn(v any) {
	switch v := v.(type) {
	case map[string]any:
		for _, inner := range v {
			m.learn(inner)
		}
	case []any:
		for _, inner := range v {
			m.learn(inner)
		}
	case nil:
	default:
		m.known[normal(fmt.Sprint(v))] = true
	}
}

// normal writes a value as every side writes it: AWS ends the name of a DNS
// record with a dot, and the provider leaves it out.
func normal(s string) string { return strings.TrimSuffix(s, ".") }

// wholeState returns why a plan holds the whole state, or "". Such a plan
// predicts everything and so shows nothing about the rules.
func wholeState(result discover.Result) string {
	for _, c := range result.Claims {
		if c.Key == footprint.All {
			return c.Reason
		}
	}
	return ""
}

// writeCalls counts the calls that change something.
func (m *matcher) writeCalls() int {
	n := 0
	for _, c := range m.step.Calls {
		if op, ok := m.api.lookup(c.Operation); !ok || !op.Reads {
			n++
		}
	}
	return n
}

// misses returns what the plan did not predict.
func (m *matcher) misses() []miss {
	var out []miss
	for _, c := range m.step.Calls {
		add := func(touches, why string) {
			missed := miss{Step: m.step.Name, Type: c.Type, Operation: c.Operation, Touches: touches, Why: why}
			if !slices.Contains(out, missed) {
				out = append(out, missed)
			}
		}
		op, ok := m.api.lookup(c.Operation)
		if !ok {
			add("", "api.txt does not say what this action does")
			continue
		}
		if op.Reads || m.exclusive[c.Type] != "" {
			continue
		}
		if !m.writes(c.Type) {
			add("", "the plan has no write of that type")
			continue
		}
		p, err := decode(c.Request, op.Path)
		if err != nil {
			add("", err.Error())
			continue
		}
		for _, id := range p["AssociationId"] {
			for name, values := range m.step.Associations[id] {
				p[name] = append(p[name], values...)
			}
		}
		for _, e := range op.Effects {
			if e.If != "" && len(p[e.If]) == 0 {
				continue
			}
			for _, values := range combinations(p, e.Params) {
				if why := m.effect(c.Type, e, values); why != "" {
					add(e.Type, why)
				}
			}
			for _, name := range e.Params {
				if _, optional := strings.CutSuffix(name, "?"); !optional && len(p[name]) == 0 {
					add(e.Type, "the call has no parameter "+name)
				}
			}
		}
	}
	return out
}

func (m *matcher) writes(typ string) bool {
	return slices.ContainsFunc(m.result.Writes, func(w discover.Write) bool { return w.Type == typ })
}

// combinations returns the values of the parameters, one set for every way to
// choose where a parameter is a list. Without a value for one there is none.
func combinations(p params, names []string) [][]string {
	out := [][]string{nil}
	for _, name := range names {
		var next [][]string
		for _, have := range out {
			for _, v := range p[strings.TrimSuffix(name, "?")] {
				next = append(next, append(slices.Clone(have), v))
			}
		}
		out = next
	}
	return out
}

// effect says why the claims of the writes of type typ do not cover an
// effect, or returns "".
func (m *matcher) effect(typ string, e effect, values []string) string {
	switch e.Verb {
	case "on":
		return m.on(typ, e, values[0])
	case "name":
		return m.name(typ, e, values)
	case "only":
		return m.only(typ, e)
	}
	return "" // a new object under an ID that AWS chooses
}

// on checks a change of an object that exists. What counts is whether the
// change would meet another one of that object: so the claim must be on a key
// that a write of the object itself makes.
func (m *matcher) on(typ string, e effect, value string) string {
	before, after := m.find(m.step.Before, e.Type, value), m.find(m.step.After, e.Type, value)
	for _, o := range after {
		if len(before) == 0 && m.api.adopts[o.Type] {
			before = append(before, o)
		}
	}
	if len(before) == 0 && len(after) > 0 {
		return "" // this apply created it, and "name" checks what it is called
	}
	if len(before) == 0 && e.Type == "*" {
		return "changes " + value + ", which is no object of the case"
	}
	keys, why := m.keysOf(before)
	if why != "" {
		return why
	}
	if len(before) == 0 {
		keys[footprint.Real("aws", e.Type, value)] = true
	}
	if m.holds(typ, keys, e.Mode) {
		return ""
	}
	return fmt.Sprintf("changes %s %s, and no write of the type claims it in mode %s", e.Type, value, e.Mode)
}

// holds reports whether the writes of one type claim one of the keys, in the
// mode or a stronger one.
func (m *matcher) holds(typ string, keys map[footprint.Key]bool, mode footprint.Mode) bool {
	return slices.ContainsFunc(m.claims(typ), func(c footprint.Claim) bool {
		return keys[c.Key] && (c.Mode == footprint.Write || c.Mode == mode)
	})
}

// keysOf returns the keys that a write of any of the objects claims for the
// object itself, or why there are none.
func (m *matcher) keysOf(objects []object) (map[footprint.Key]bool, string) {
	keys := map[footprint.Key]bool{}
	for _, o := range objects {
		own, exclusive := m.policy.Keys(verify.Change{
			Address: o.Address, Type: o.Type, Provider: provider, Before: o.Values, After: o.Values,
		})
		if exclusive != "" {
			return nil, exclusive
		}
		for _, c := range own {
			// Under the usual type of the kind: whoever refers to the object
			// does not know which other type manages it.
			if t, _ := typeAndID(c.Key); t == m.api.kind(o.Type) && c.Mode == footprint.Write {
				keys[c.Key] = true
			}
		}
	}
	return keys, ""
}

// ownNames are the attributes that hold the ID or the ARN of an object itself.
// Some types have a name of their own for it.
var ownNames = []string{"id", "arn", "db_snapshot_arn", "db_cluster_snapshot_arn", "key_pair_id"}

// find returns the objects of a kind that a value names: by ID, ARN, name, or
// whatever else the type calls it.
func (m *matcher) find(objects []object, kind, value string) []object {
	var out []object
	for _, o := range objects {
		if kind == "*" {
			if slices.ContainsFunc(ownNames, func(name string) bool { return o.Values[name] == value }) {
				out = append(out, o)
			}
			continue
		}
		if m.api.kind(o.Type) != kind {
			continue
		}
		for _, v := range o.Values {
			if s, ok := v.(string); ok && s == value {
				out = append(out, o)
				break
			}
		}
	}
	return out
}

// name checks that the plan claims a name: a key of the type must consist of
// values that make the name at AWS. One that has another part as well would
// let two changes take one name.
func (m *matcher) name(typ string, e effect, values []string) string {
	var want []string
	for _, v := range values {
		if before := m.find(m.step.Before, "*", v); len(before) > 0 {
			// A name inside an object that the write claims as a whole: who
			// else takes a name there claims the object too, which "on" checks.
			if keys, _ := m.keysOf(before); m.holds(typ, keys, footprint.Write) {
				return ""
			}
		} else if m.isNew(v, e, len(values)) {
			return ""
		}
		want = append(want, normal(v))
	}
	for _, c := range m.claims(typ) {
		if t, id := typeAndID(c.Key); t == e.Type && c.Mode == footprint.Write && within(parts(id), want) {
			return ""
		}
	}
	return fmt.Sprintf("takes the %s that %q names, and no write of the type claims that name", e.Type, values)
}

// isNew reports whether one part of a name is an object that this apply
// created, so that nobody else can ask for the name. The plan does not know
// the ID of such an object. Where the ID is a name that the plan knows, as
// that of a bucket, it must be the one of something that contains the name,
// and not the name itself.
func (m *matcher) isNew(value string, e effect, parts int) bool {
	return slices.ContainsFunc(m.find(m.step.After, "*", value), func(o object) bool {
		return !m.known[normal(value)] || parts > 1 && m.api.kind(o.Type) != e.Type
	})
}

// only checks a change of the one object of its type that an account has.
func (m *matcher) only(typ string, e effect) string {
	keys, why := m.keysOf(slices.DeleteFunc(slices.Clone(m.step.Before), func(o object) bool { return o.Type != e.Type }))
	if why == "" && !m.holds(typ, keys, footprint.Write) {
		why = "changes the one " + e.Type + ", and no write of the type claims it"
	}
	return why
}

// within reports whether every part is among the values.
func within(parts, values []string) bool {
	return !slices.ContainsFunc(parts, func(p string) bool { return !slices.Contains(values, p) })
}

// parts returns the values that an ID in a key consists of.
func parts(id string) []string {
	var out []string
	for part := range strings.SplitSeq(id, ",") {
		_, value, ok := strings.Cut(part, "=")
		if !ok {
			return []string{normal(id)}
		}
		if plain, err := url.PathUnescape(value); err == nil {
			value = plain
		}
		out = append(out, normal(value))
	}
	return out
}

// claims returns the claims on real objects that the writes of one type make.
// Another type's claim on the same object is no excuse: in the next change
// that other resource is not there.
func (m *matcher) claims(typ string) []footprint.Claim {
	var out []footprint.Claim
	for _, c := range m.result.Claims {
		if !strings.HasPrefix(string(c.Key), "real:") {
			continue
		}
		if slices.ContainsFunc(c.Addresses, func(a string) bool { return strings.HasPrefix(a, typ+".") }) {
			out = append(out, c)
		}
	}
	return out
}

// typeAndID splits the key of a real object, real:<scope>/<type>/<ID>.
func typeAndID(key footprint.Key) (typ, id string) {
	_, rest, _ := strings.Cut(string(key), "/")
	typ, id, _ = strings.Cut(rest, "/")
	return typ, id
}
