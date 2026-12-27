package verify

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// Parse reads a policy file in the format of DESIGN.md 13.4. It refuses
// whatever it does not understand, an unknown field and another version
// included: a mistyped line in a file that exists to make changes safe must
// not be skipped in silence.
//
// An error names the line, the rule, and the field. It does not name the file,
// which only the caller knows.
func Parse(data []byte) (*Policy, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	switch err := dec.Decode(&doc); {
	case errors.Is(err, io.EOF):
		return nil, errors.New(`the file is empty: it must say "version: 1"`)
	case err != nil:
		return nil, errtext.Errorf("not YAML: %s", errtext.Reason(err))
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, errors.New("the file holds more than one YAML document, or something unreadable after the first")
	}
	// The tree is walked as written. An alias would need to be followed, and a
	// file of nested aliases can stand for far more than its size.
	if n := anchored(&doc); n != nil {
		return nil, fail(n, errtext.Text{}, "anchors and aliases are not supported")
	}
	if len(doc.Content) != 1 {
		return nil, errors.New(`the file is empty: it must say "version: 1"`)
	}
	root := doc.Content[0]
	top, err := fields(root, errtext.Text{}, "field", "version", "rules")
	if err != nil {
		return nil, err
	}
	if err := checkVersion(root, top["version"]); err != nil {
		return nil, err
	}
	p := &Policy{rules: map[string]Rule{}, arns: map[string]arnPattern{}}
	if top["rules"] == nil {
		return p, nil
	}
	items, err := list(top["rules"], errtext.Own("rules"))
	if err != nil {
		return nil, err
	}
	lines := map[string]int{}
	labels := map[string]errtext.Text{}
	for i, n := range items {
		at := ruleLabel(n, i)
		r, err := parseRule(n, at)
		if err != nil {
			return nil, err
		}
		if first, ok := lines[r.Type]; ok {
			return nil, fail(n, at, "a second rule for this type; the first is on line %d", first)
		}
		lines[r.Type], labels[r.Type] = n.Line, at
		p.rules[r.Type] = r
		if r.ARNName != "" {
			p.arns[r.Type], _ = parseARNName(r.ARNName) // parseRule has checked it
		}
	}
	// Once every rule is read: `same_as` names the one type under which the
	// keys are made. A chain would need a rule about which end counts, and
	// two readers of the file could take different ones.
	for _, typ := range p.Types() {
		r := p.rules[typ]
		if other, ok := p.rules[r.SameAs]; ok && other.SameAs != "" {
			return nil, errtext.Errorf("line %d: %s: same_as: %s has same_as itself, on line %d; name the type that it names, %s",
				lines[typ], labels[typ], shown(r.SameAs), lines[r.SameAs], shown(other.SameAs))
		}
	}
	for _, typ := range p.Types() {
		if p.tails(p.rules[typ]) {
			return nil, errtext.Errorf("line %d: %s: an entry of touches, or natural_key, joins more than four attributes that refer to types whose arn_name has a part in brackets", lines[typ], labels[typ])
		}
	}
	return p, nil
}

func checkVersion(root, n *yaml.Node) error {
	if n == nil {
		return fail(root, errtext.Own("version"), `missing; the file must say "version: %d"`, Version)
	}
	var v int
	if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!int" || n.Decode(&v) != nil {
		return fail(n, errtext.Own("version"), "must be the number %d", Version)
	}
	if v != Version {
		return fail(n, errtext.Own("version"), "this tfbraid reads version %d of the policy format only, found %d", Version, v)
	}
	return nil
}

// A type name, and one step of an attribute path. They are kept narrow: what
// is refused today can be allowed later, but not the other way round.
var (
	typeName      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)
	attributePath = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*(\.[A-Za-z0-9_-]+)*$`)
)

// every is the step of an attribute path that stands for each element of a list
// or set of blocks.
const every = "*"

// ruleLabel names a rule in an error by its position and, where it can be
// read, its type, so that the message helps even if the rule is malformed.
func ruleLabel(n *yaml.Node, i int) errtext.Text {
	rule := errtext.Own(fmt.Sprintf("rule %d", i+1))
	if n.Kind == yaml.MappingNode {
		for k := 0; k+1 < len(n.Content); k += 2 {
			if v := n.Content[k+1]; n.Content[k].Value == "type" && v.Kind == yaml.ScalarNode && v.Value != "" {
				return rule.Then(errtext.Aside(shown(v.Value)))
			}
		}
	}
	return rule
}

// shown is the name of a type in an error. The log has a well-formed one as it
// is, and quotes anything else, such as a name with a line break.
func shown(name string) errtext.Text {
	if typeName.MatchString(name) {
		return errtext.Plain(name)
	}
	return errtext.Name(name)
}

func parseRule(n *yaml.Node, at errtext.Text) (Rule, error) {
	var r Rule
	f, err := fields(n, at, "field", "type", "touches", "natural_key", "rollback", "one_way", "stores_data", "import_id", "same_as", "arn_name", "import_check", "lower_case", "dns_name", "default_parts")
	if err != nil {
		return r, err
	}
	if f["type"] == nil {
		return r, fail(n, at, "type: missing; a rule is for one resource type")
	}
	if r.Type, err = name(f["type"], at.Then(errtext.Own(": type"))); err != nil {
		return r, err
	}
	if v := f["same_as"]; v != nil {
		if r.SameAs, err = name(v, at.Then(errtext.Own(": same_as"))); err != nil {
			return r, err
		}
		if r.SameAs == r.Type {
			return r, fail(v, at.Then(errtext.Own(": same_as")), "names the type of the rule itself; it is for a type that is another name for the objects of a second type")
		}
	}
	if v := f["touches"]; v != nil {
		items, err := list(v, at.Then(errtext.Own(": touches")))
		if err != nil {
			return r, err
		}
		for i, item := range items {
			t, err := parseTouch(item, at.Then(errtext.Own(fmt.Sprintf(": touches, entry %d", i+1))))
			if err != nil {
				return r, err
			}
			r.Touches = append(r.Touches, t)
		}
	}
	if v := f["natural_key"]; v != nil {
		if r.NaturalKey, err = paths(v, at.Then(errtext.Own(": natural_key"))); err != nil {
			return r, err
		}
	}
	if v := f["default_parts"]; v != nil {
		if r.DefaultParts, err = paths(v, at.Then(errtext.Own(": default_parts"))); err != nil {
			return r, err
		}
		if len(r.DefaultParts) == 0 {
			return r, fail(v, at.Then(errtext.Own(": default_parts")), "must name at least one attribute")
		}
		if i := slices.IndexFunc(r.DefaultParts, func(p string) bool { return !slices.Contains(r.NaturalKey, p) }); i >= 0 {
			return r, fail(v, at.Then(errtext.Own(": default_parts")), "%q is not in natural_key", errtext.Name(r.DefaultParts[i]))
		}
		if len(r.rest()) == 0 {
			return r, fail(v, at.Then(errtext.Own(": default_parts")), "names every attribute of natural_key; one must be left that tells the objects of one parent apart")
		}
	}
	if v := f["one_way"]; v != nil {
		if r.OneWay, err = paths(v, at.Then(errtext.Own(": one_way"))); err != nil {
			return r, err
		}
	}
	if v := f["rollback"]; v != nil {
		if r.Rollback, err = parseRollback(v, at.Then(errtext.Own(": rollback"))); err != nil {
			return r, err
		}
	}
	if v := f["stores_data"]; v != nil {
		if v.Kind != yaml.ScalarNode || v.ShortTag() != "!!bool" || v.Decode(&r.StoresData) != nil {
			return r, fail(v, at.Then(errtext.Own(": stores_data")), "must be true or false")
		}
	}
	if v := f["import_id"]; v != nil {
		if r.ImportID, err = str(v, at.Then(errtext.Own(": import_id"))); err != nil {
			return r, err
		}
		if _, err := template(r.ImportID); err != nil {
			return r, fail(v, at.Then(errtext.Own(": import_id")), "%w", err)
		}
	}
	if v := f["import_check"]; v != nil {
		if r.ImportCheck, err = paths(v, at.Then(errtext.Own(": import_check"))); err != nil {
			return r, err
		}
		if len(r.NaturalKey) == 0 || r.ImportID == "" {
			return r, fail(v, at.Then(errtext.Own(": import_check")), "needs a natural_key and an import_id beside it; without them nothing is looked for")
		}
		if i := slices.IndexFunc(r.ImportCheck, func(p string) bool { return strings.Contains(p, ".") }); i >= 0 {
			return r, fail(v, at.Then(errtext.Own(": import_check")), "%q is inside another attribute; only an attribute of the object itself can be compared", errtext.Name(r.ImportCheck[i]))
		}
	}
	if v := f["arn_name"]; v != nil {
		if r.ARNName, err = str(v, at.Then(errtext.Own(": arn_name"))); err != nil {
			return r, err
		}
		if r.SameAs != "" {
			return r, fail(v, at.Then(errtext.Own(": arn_name")), "stands beside same_as; write it in the rule of the type that same_as names")
		}
		if _, err := parseARNName(r.ARNName); err != nil {
			return r, fail(v, at.Then(errtext.Own(": arn_name")), "%w", err)
		}
	}
	if v := f["lower_case"]; v != nil {
		if v.Kind != yaml.ScalarNode || v.ShortTag() != "!!bool" || v.Decode(&r.LowerCase) != nil {
			return r, fail(v, at.Then(errtext.Own(": lower_case")), "must be true or false")
		}
		if r.SameAs != "" {
			return r, fail(v, at.Then(errtext.Own(": lower_case")), "stands beside same_as; write it in the rule of the type that same_as names")
		}
	}
	if v := f["dns_name"]; v != nil {
		if r.DNSName, err = path(v, at.Then(errtext.Own(": dns_name"))); err != nil {
			return r, err
		}
		part := slices.Contains(r.NaturalKey, r.DNSName)
		for _, t := range r.Touches {
			if !slices.Contains(t.Attributes, r.DNSName) {
				continue
			}
			if len(t.Attributes) == 1 {
				return r, fail(v, at.Then(errtext.Own(": dns_name")), "%q is the attribute of an entry of touches by itself; a DNS name is told apart only together with its zone", errtext.Name(r.DNSName))
			}
			part = true
		}
		if !part || slices.Equal(r.NaturalKey, []string{r.DNSName}) {
			return r, fail(v, at.Then(errtext.Own(": dns_name")), "%q must be one of several attributes in an entry of touches or in natural_key, beside its zone", errtext.Name(r.DNSName))
		}
	}
	return r, nil
}

func parseTouch(n *yaml.Node, at errtext.Text) (Touch, error) {
	var t Touch
	f, err := fields(n, at, "field", "attribute", "attributes", "as", "mode", "unset")
	if err != nil {
		return t, err
	}
	one, several := f["attribute"], f["attributes"]
	switch {
	case one != nil && several != nil:
		return t, fail(n, at, "has both attribute and attributes; write one of them")
	case one != nil:
		p, err := eachPath(one, at.Then(errtext.Own(": attribute")))
		if err != nil {
			return t, err
		}
		t.Attributes = []string{p}
	case several != nil:
		if t.Attributes, err = paths(several, at.Then(errtext.Own(": attributes"))); err != nil {
			return t, err
		}
		if len(t.Attributes) == 0 {
			return t, fail(several, at.Then(errtext.Own(": attributes")), "must name at least one attribute")
		}
	default:
		return t, fail(n, at, "has neither attribute nor attributes; one of them must say which object is touched")
	}
	if f["as"] == nil {
		return t, fail(n, at, "as: missing; it is the type of the object touched, such as aws_security_group")
	}
	if t.As, err = name(f["as"], at.Then(errtext.Own(": as"))); err != nil {
		return t, err
	}
	if f["mode"] == nil {
		return t, fail(n, at, "mode: missing; write r, c, or w")
	}
	mode, err := str(f["mode"], at.Then(errtext.Own(": mode")))
	if err != nil {
		return t, err
	}
	t.Mode = footprint.Mode(mode)
	if !slices.Contains([]footprint.Mode{footprint.Read, footprint.Change, footprint.Write}, t.Mode) {
		return t, fail(f["mode"], at.Then(errtext.Own(": mode")), "unknown mode %q; write r (read), c (shared change), or w (exclusive write)", errtext.Name(mode))
	}
	if v := f["unset"]; v != nil {
		word, err := str(v, at.Then(errtext.Own(": unset")))
		if err != nil {
			return t, err
		}
		if word != "none" {
			return t, fail(v, at.Then(errtext.Own(": unset")), "unknown word %q; write none if an argument that is left out names nothing, and leave the field out otherwise", errtext.Name(word))
		}
		if len(t.Attributes) > 1 {
			return t, fail(v, at.Then(errtext.Own(": unset")), "stands beside several attributes; it is for an entry with one")
		}
		t.UnsetNone = true
	}
	return t, nil
}

func parseRollback(n *yaml.Node, at errtext.Text) (map[string]Class, error) {
	f, err := fields(n, at, "action", rollbackActions...)
	if err != nil {
		return nil, err
	}
	var out map[string]Class // nil if nothing is set, as in a rule without the field
	for action, v := range f {
		class, err := str(v, at.Then(errtext.Own(": "+action)))
		if err != nil {
			return nil, err
		}
		if c := Class(class); c != Reversible && c != Lossy && c != Irreversible {
			return nil, fail(v, at.Then(errtext.Own(": "+action)), "unknown class %q; write %s, %s, or %s", errtext.Name(class), Reversible, Lossy, Irreversible)
		}
		if out == nil {
			out = map[string]Class{}
		}
		out[action] = Class(class)
	}
	return out, nil
}

// fields returns the values of a mapping by key. It refuses a key that is not
// known and a key that is written twice, which YAML libraries tend to resolve
// in silence. what is the word for a key in messages.
func fields(n *yaml.Node, at errtext.Text, what string, known ...string) (map[string]*yaml.Node, error) {
	if n.Kind != yaml.MappingNode {
		return nil, fail(n, at, "must be a mapping with the %ss %s", what, strings.Join(known, ", "))
	}
	out := map[string]*yaml.Node{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			return nil, fail(k, at, "a list or mapping stands where the name of a %s must be; known are %s", what, strings.Join(known, ", "))
		}
		if !slices.Contains(known, k.Value) {
			return nil, fail(k, at, "unknown %s %q; known are %s", what, errtext.Name(k.Value), strings.Join(known, ", "))
		}
		if _, twice := out[k.Value]; twice {
			return nil, fail(k, at, "%s %q is written twice", what, errtext.Name(k.Value))
		}
		out[k.Value] = v
	}
	return out, nil
}

func list(n *yaml.Node, at errtext.Text) ([]*yaml.Node, error) {
	if n.Kind != yaml.SequenceNode {
		return nil, fail(n, at, "must be a list; write [] for none")
	}
	return n.Content, nil
}

// str reads a string. A number or a boolean is not taken for one: `type: 1`
// is more likely a mistake than a name.
func str(n *yaml.Node, at errtext.Text) (string, error) {
	if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!str" {
		return "", fail(n, at, "must be a string")
	}
	return n.Value, nil
}

func name(n *yaml.Node, at errtext.Text) (string, error) {
	s, err := str(n, at)
	if err != nil {
		return "", err
	}
	if !typeName.MatchString(s) {
		return "", fail(n, at, "%q is not the name of a resource type, such as aws_security_group", errtext.Name(s))
	}
	return s, nil
}

func path(n *yaml.Node, at errtext.Text) (string, error) {
	s, err := str(n, at)
	if err != nil {
		return "", err
	}
	if !attributePath.MatchString(s) {
		return "", fail(n, at, "%q is not an attribute path, such as vpc_id or vpc_config.0.vpc_id", errtext.Name(s))
	}
	return s, nil
}

// eachPath reads an attribute path in which one step can be "*". It has a list of
// blocks before it and an attribute of the blocks behind it.
func eachPath(n *yaml.Node, at errtext.Text) (string, error) {
	s, err := str(n, at)
	if err != nil {
		return "", err
	}
	before, after, found := strings.Cut(s, "."+every+".")
	if !found {
		return path(n, at)
	}
	if !attributePath.MatchString(before) || !attributePath.MatchString(after) {
		return "", fail(n, at, "%q is not an attribute path; the step * stands once, between a list of blocks and an attribute of each, as in vpc.*.vpc_id", errtext.Name(s))
	}
	return s, nil
}

// paths reads a list of attribute paths without repeats.
func paths(n *yaml.Node, at errtext.Text) ([]string, error) {
	items, err := list(n, at)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, item := range items {
		p, err := path(item, at)
		if err != nil {
			return nil, err
		}
		if slices.Contains(out, p) {
			return nil, fail(item, at, "%q is listed twice", errtext.Name(p))
		}
		out = append(out, p)
	}
	return out, nil
}

// anchored returns the first node that is an alias or carries an anchor.
func anchored(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		return n
	}
	for _, c := range n.Content {
		if found := anchored(c); found != nil {
			return found
		}
	}
	return nil
}

// fail is the error about a node. A value of the file among args is an
// errtext.Name: a report has the line and the rule, and not what stands there.
func fail(n *yaml.Node, at errtext.Text, format string, args ...any) error {
	if at != (errtext.Text{}) {
		// A message that starts with a field name reads "rule 1: type: missing".
		format, args = "%s: "+format, append([]any{at}, args...)
	}
	return errtext.Errorf("line %d: "+format, append([]any{n.Line}, args...)...)
}
