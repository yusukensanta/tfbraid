package main

import (
	_ "embed"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

//go:embed types.txt
var typesText string

// exception is one line of types.txt: something that the run finds, and that
// is meant to be so for the reason that the line gives.
type exception struct {
	// Kind is attempt, exclusive, unpredicted, or unseen, as types.txt says.
	Kind, Type string
	// About is what the exception is for: for unpredicted, the action and the
	// type that it touches; for unseen, the part of the rule.
	About  string
	Reason string
}

// ruled returns the types that the run is about: those with a built-in rule
// that the provider hashicorp/aws has. The policy has the rules of other
// providers as well, which no case here applies.
func ruled(policy *verify.Policy) []string {
	var out []string
	for _, typ := range policy.Types() {
		if strings.HasPrefix(typ, "aws_") {
			out = append(out, typ)
		}
	}
	return out
}

// parseTypes reads types.txt.
func parseTypes(text string) ([]exception, error) {
	about := map[string]int{"attempt": 0, "exclusive": 0, "unpredicted": 2, "unseen": 1}
	var out []exception
	for i, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		what, reason, _ := strings.Cut(line, ": ")
		fields := strings.Fields(what)
		if n, ok := about[fields[0]]; !ok || len(fields) != 2+n || strings.TrimSpace(reason) == "" {
			return nil, fmt.Errorf("types.txt, line %d cannot be read: %s", i+1, line)
		}
		out = append(out, exception{Kind: fields[0], Type: fields[1], About: strings.Join(fields[2:], " "), Reason: strings.TrimSpace(reason)})
	}
	return out, nil
}

// check compares what a run recorded with the policy and with types.txt.
type check struct {
	api        api
	policy     *verify.Policy
	exceptions []exception
	used       map[exception]bool
}

func newCheck(without string) (*check, error) {
	c := &check{used: map[exception]bool{}}
	var err error
	if c.policy, err = verify.Builtin(); err != nil {
		return nil, err
	}
	if without != "" {
		if _, listed := c.policy.Rule(without); !listed {
			return nil, fmt.Errorf("the policy has no rule for %s", without)
		}
		if c.policy, err = withRule(c.policy, verify.Rule{Type: without}); err != nil {
			return nil, err
		}
	}
	if c.api, err = parseAPI(apiText); err != nil {
		return nil, err
	}
	c.exceptions, err = parseTypes(typesText)
	return c, err
}

// excepted reports whether types.txt has an exception, and marks it as used:
// one that nothing uses any more is a problem of its own.
func (c *check) excepted(kind, typ, about string) bool {
	for _, e := range c.exceptions {
		if e.Kind == kind && e.Type == typ && e.About == about {
			c.used[e] = true
			return true
		}
	}
	return false
}

// compare returns what is wrong. all says that every case has run, so that
// what is missing can be told as well.
func (c *check) compare(steps []applied, all bool, out io.Writer) ([]string, error) {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	writes := 0
	for _, s := range steps {
		m, err := newMatcher(c.api, c.policy, s)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.Name, err)
		}
		for typ, why := range m.exclusive {
			if !c.excepted("exclusive", typ, "") {
				add("%s: the plan takes the whole state, which shows nothing about the rules: %s", s.Name, why)
			}
		}
		for _, missed := range m.misses() {
			if !c.excepted("unpredicted", missed.Type, missed.about()) {
				add("%s", missed)
			}
		}
		writes += m.writeCalls()
		if s.Failed != nil {
			fmt.Fprintf(out, "%s, %d write calls: %s\n", s.Name, m.writeCalls(), short(s.Failed))
		}
	}
	fmt.Fprintf(out, "%d write calls in %d applies\n", writes, len(steps))
	if !all {
		return problems, nil
	}
	unseen, err := c.unseen(steps)
	if err != nil {
		return nil, err
	}
	for _, u := range unseen {
		if !c.excepted("unseen", u[0], u[1]) {
			add("%s: without %q in its rule the run finds nothing", u[0], u[1])
		}
	}
	problems = append(problems, c.types(steps, out)...)
	for _, e := range c.exceptions {
		if !c.used[e] {
			add("types.txt has %s %s %s, which no longer happens", e.Kind, e.Type, e.About)
		}
	}
	return problems, nil
}

// short is the message of an error that an engine printed, on one line and
// without what is around it.
func short(err error) string {
	if err == nil {
		return "nothing"
	}
	text := err.Error()
	if _, after, ok := strings.Cut(text, "Error: "); ok {
		text = after
	}
	text, _, _ = strings.Cut(text, "\n\n  with ")
	text = strings.Join(strings.Fields(text), " ")
	return text[:min(len(text), 300)]
}

// about names a miss in types.txt.
func (m miss) about() string {
	_, action, _ := strings.Cut(m.Operation, "/")
	if m.Touches == "" {
		return action + " -"
	}
	return action + " " + m.Touches
}

// types compares the types that have run with those of the policy.
func (c *check) types(steps []applied, out io.Writer) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	actions, attempted := map[string]map[string]bool{}, map[string]error{}
	for _, s := range steps {
		if s.Attempt {
			typ, _, _ := strings.Cut(s.Name, ",")
			attempted[typ] = s.Failed // of the last step in the end
			continue
		}
		for _, rc := range s.Input.Final.ResourceChanges {
			if actions[rc.Type] == nil {
				actions[rc.Type] = map[string]bool{}
			}
			for _, a := range rc.Change.Actions {
				actions[rc.Type][string(a)] = true
			}
		}
	}
	for typ, failed := range attempted {
		if failed == nil {
			add("%s: is in attempts/ and ran to its end: move it to cases/", typ)
		}
		if !c.excepted("attempt", typ, "") {
			add("%s: is in attempts/ and types.txt does not say why; it fails with: %s", typ, short(failed))
		}
	}
	var updated, whole int
	for _, typ := range ruled(c.policy) {
		_, tried := attempted[typ]
		switch have := actions[typ]; {
		case have == nil && !tried:
			add("%s: has a rule and is in no case; write one, or an attempt", typ)
		case have == nil:
		case !have["create"] || !have["delete"]:
			add("%s: was not created and destroyed", typ)
		default:
			whole++
			if have["update"] {
				updated++
			}
		}
	}
	fmt.Fprintf(out, "%d types with a rule: %d were created and destroyed, %d of them updated in between; %d could only be attempted\n",
		len(ruled(c.policy)), whole, updated, len(attempted))
	return problems
}

// unseen takes each part of each rule out of the policy and compares again.
// A part whose absence nothing shows has no witness among the calls: the rule
// is not wrong for that, but nothing here says that it is right. It returns
// the type and the part.
func (c *check) unseen(steps []applied) ([][2]string, error) {
	before := make([]map[miss]bool, len(steps))
	for i, s := range steps {
		m, err := newMatcher(c.api, c.policy, s)
		if err != nil {
			return nil, err
		}
		before[i] = map[miss]bool{}
		for _, missed := range m.misses() {
			before[i][missed] = true
		}
	}
	var out [][2]string
	for _, typ := range ruled(c.policy) {
		rule, _ := c.policy.Rule(typ)
		for _, part := range partsOf(rule) {
			policy, err := withRule(c.policy, part.without)
			if err != nil {
				return nil, err
			}
			seen := false
			for i, s := range steps {
				if seen || !involves(s, typ) {
					continue
				}
				m, err := newMatcher(c.api, policy, s)
				if err != nil {
					return nil, err
				}
				seen = slices.ContainsFunc(m.misses(), func(x miss) bool { return !before[i][x] })
			}
			if !seen {
				out = append(out, [2]string{typ, part.name})
			}
		}
	}
	return out, nil
}

func involves(s applied, typ string) bool {
	is := func(o object) bool { return o.Type == typ }
	if slices.ContainsFunc(s.Before, is) || slices.ContainsFunc(s.After, is) {
		return true
	}
	return s.Input.Final != nil && slices.ContainsFunc(s.Calls, func(c call) bool { return c.Type == typ })
}

// part is one statement of a rule about keys, and the rule without it. How a name
// can be written (lower_case, dns_name) is none: the cases write each in one way.
type part struct {
	name    string
	without verify.Rule
}

func partsOf(rule verify.Rule) []part {
	var out []part
	if rule.SameAs != "" {
		less := rule
		less.SameAs = ""
		out = append(out, part{"same_as", less})
	}
	if rule.ARNName != "" {
		less := rule
		less.ARNName = ""
		out = append(out, part{"arn_name", less})
	}
	if len(rule.NaturalKey) > 0 {
		less := rule
		less.NaturalKey, less.DefaultParts = nil, nil
		out = append(out, part{"natural_key", less})
	}
	for i, t := range rule.Touches {
		less := rule
		less.Touches = slices.Delete(slices.Clone(rule.Touches), i, i+1)
		name := strings.Join(t.Attributes, "+") + "=" + t.As
		out = append(out, part{name, less})
		if t.Mode == footprint.Write {
			// A mode that is too weak is as wrong as no claim.
			less.Touches = slices.Clone(rule.Touches)
			less.Touches[i].Mode = footprint.Change
			out = append(out, part{name + ":w", less})
		}
	}
	return out
}

// withRule returns the policy with one rule in place of the one for its type.
func withRule(policy *verify.Policy, rule verify.Rule) (*verify.Policy, error) {
	one, err := verify.Parse(ruleText(rule))
	if err != nil {
		return nil, err
	}
	return verify.Merge(policy, one), nil
}

// ruleText writes a rule in the format of a policy file, as far as it decides
// about keys.
func ruleText(rule verify.Rule) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "version: 1\nrules:\n  - type: %s\n", rule.Type)
	if rule.SameAs != "" {
		fmt.Fprintf(&b, "    same_as: %s\n", rule.SameAs)
	}
	if rule.ARNName != "" {
		fmt.Fprintf(&b, "    arn_name: %q\n", rule.ARNName)
	}
	if len(rule.NaturalKey) > 0 {
		fmt.Fprintf(&b, "    natural_key: [%s]\n", strings.Join(rule.NaturalKey, ", "))
	}
	if len(rule.DefaultParts) > 0 {
		fmt.Fprintf(&b, "    default_parts: [%s]\n", strings.Join(rule.DefaultParts, ", "))
	}
	if rule.LowerCase {
		b.WriteString("    lower_case: true\n")
	}
	// The field needs an entry that has the attribute, which can be the part that
	// is taken out.
	if slices.ContainsFunc(rule.Touches, func(t verify.Touch) bool { return len(t.Attributes) > 1 && slices.Contains(t.Attributes, rule.DNSName) }) ||
		len(rule.NaturalKey) > 1 && slices.Contains(rule.NaturalKey, rule.DNSName) {
		fmt.Fprintf(&b, "    dns_name: %s\n", rule.DNSName)
	}
	for i, t := range rule.Touches {
		if i == 0 {
			b.WriteString("    touches:\n")
		}
		field := "attribute: " + t.Attributes[0]
		if len(t.Attributes) > 1 {
			field = "attributes: [" + strings.Join(t.Attributes, ", ") + "]"
		}
		if t.UnsetNone {
			field += ", unset: none"
		}
		fmt.Fprintf(&b, "      - { %s, as: %s, mode: %s }\n", field, t.As, t.Mode)
	}
	return []byte(b.String())
}
