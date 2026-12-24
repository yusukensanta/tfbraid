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
		return nil, fmt.Errorf("not YAML: %s", strings.TrimPrefix(err.Error(), "yaml: "))
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, errors.New("the file holds more than one YAML document, or something unreadable after the first")
	}
	// The tree is walked as written. An alias would need to be followed, and a
	// file of nested aliases can stand for far more than its size.
	if n := anchored(&doc); n != nil {
		return nil, fail(n, "", "anchors and aliases are not supported")
	}
	if len(doc.Content) != 1 {
		return nil, errors.New(`the file is empty: it must say "version: 1"`)
	}
	root := doc.Content[0]
	top, err := fields(root, "", "field", "version", "rules")
	if err != nil {
		return nil, err
	}
	if err := checkVersion(root, top["version"]); err != nil {
		return nil, err
	}
	p := &Policy{rules: map[string]Rule{}}
	if top["rules"] == nil {
		return p, nil
	}
	items, err := list(top["rules"], "rules")
	if err != nil {
		return nil, err
	}
	lines := map[string]int{}
	labels := map[string]string{}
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
	}
	// Once every rule is read: `same_as` names the one type under which the
	// keys are made. A chain would need a rule about which end counts, and
	// two readers of the file could take different ones.
	for _, typ := range p.Types() {
		r := p.rules[typ]
		if other, ok := p.rules[r.SameAs]; ok && other.SameAs != "" {
			return nil, fmt.Errorf("line %d: %s: same_as: %s has same_as itself, on line %d; name the type that it names, %s",
				lines[typ], labels[typ], r.SameAs, lines[r.SameAs], other.SameAs)
		}
	}
	return p, nil
}

func checkVersion(root, n *yaml.Node) error {
	if n == nil {
		return fail(root, "version", `missing; the file must say "version: %d"`, Version)
	}
	var v int
	if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!int" || n.Decode(&v) != nil {
		return fail(n, "version", "must be the number %d", Version)
	}
	if v != Version {
		return fail(n, "version", "this tfbraid reads version %d of the policy format only, found %d", Version, v)
	}
	return nil
}

// A type name, and one step of an attribute path. They are kept narrow: what
// is refused today can be allowed later, but not the other way round.
var (
	typeName      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)
	attributePath = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*(\.[A-Za-z0-9_-]+)*$`)
)

// ruleLabel names a rule in an error by its position and, where it can be
// read, its type, so that the message helps even if the rule is malformed.
func ruleLabel(n *yaml.Node, i int) string {
	if n.Kind == yaml.MappingNode {
		for k := 0; k+1 < len(n.Content); k += 2 {
			if v := n.Content[k+1]; n.Content[k].Value == "type" && v.Kind == yaml.ScalarNode && v.Value != "" {
				return fmt.Sprintf("rule %d (%s)", i+1, quoteIfNeeded(v.Value))
			}
		}
	}
	return fmt.Sprintf("rule %d", i+1)
}

// quoteIfNeeded keeps a well-formed name readable and makes anything else,
// such as a name with a line break, harmless in a message.
func quoteIfNeeded(s string) string {
	if typeName.MatchString(s) {
		return s
	}
	return fmt.Sprintf("%q", s)
}

func parseRule(n *yaml.Node, at string) (Rule, error) {
	var r Rule
	f, err := fields(n, at, "field", "type", "touches", "natural_key", "rollback", "one_way", "stores_data", "import_id", "same_as")
	if err != nil {
		return r, err
	}
	if f["type"] == nil {
		return r, fail(n, at, "type: missing; a rule is for one resource type")
	}
	if r.Type, err = name(f["type"], at+": type"); err != nil {
		return r, err
	}
	if v := f["same_as"]; v != nil {
		if r.SameAs, err = name(v, at+": same_as"); err != nil {
			return r, err
		}
		if r.SameAs == r.Type {
			return r, fail(v, at+": same_as", "names the type of the rule itself; it is for a type that is another name for the objects of a second type")
		}
	}
	if v := f["touches"]; v != nil {
		items, err := list(v, at+": touches")
		if err != nil {
			return r, err
		}
		for i, item := range items {
			t, err := parseTouch(item, fmt.Sprintf("%s: touches, entry %d", at, i+1))
			if err != nil {
				return r, err
			}
			r.Touches = append(r.Touches, t)
		}
	}
	if v := f["natural_key"]; v != nil {
		if r.NaturalKey, err = paths(v, at+": natural_key"); err != nil {
			return r, err
		}
	}
	if v := f["one_way"]; v != nil {
		if r.OneWay, err = paths(v, at+": one_way"); err != nil {
			return r, err
		}
	}
	if v := f["rollback"]; v != nil {
		if r.Rollback, err = parseRollback(v, at+": rollback"); err != nil {
			return r, err
		}
	}
	if v := f["stores_data"]; v != nil {
		if v.Kind != yaml.ScalarNode || v.ShortTag() != "!!bool" || v.Decode(&r.StoresData) != nil {
			return r, fail(v, at+": stores_data", "must be true or false")
		}
	}
	if v := f["import_id"]; v != nil {
		if r.ImportID, err = str(v, at+": import_id"); err != nil {
			return r, err
		}
		if _, err := template(r.ImportID); err != nil {
			return r, fail(v, at+": import_id", "%v", err)
		}
	}
	return r, nil
}

func parseTouch(n *yaml.Node, at string) (Touch, error) {
	var t Touch
	f, err := fields(n, at, "field", "attribute", "attributes", "as", "mode")
	if err != nil {
		return t, err
	}
	one, several := f["attribute"], f["attributes"]
	switch {
	case one != nil && several != nil:
		return t, fail(n, at, "has both attribute and attributes; write one of them")
	case one != nil:
		p, err := path(one, at+": attribute")
		if err != nil {
			return t, err
		}
		t.Attributes = []string{p}
	case several != nil:
		if t.Attributes, err = paths(several, at+": attributes"); err != nil {
			return t, err
		}
		if len(t.Attributes) == 0 {
			return t, fail(several, at+": attributes", "must name at least one attribute")
		}
	default:
		return t, fail(n, at, "has neither attribute nor attributes; one of them must say which object is touched")
	}
	if f["as"] == nil {
		return t, fail(n, at, "as: missing; it is the type of the object touched, such as aws_security_group")
	}
	if t.As, err = name(f["as"], at+": as"); err != nil {
		return t, err
	}
	if f["mode"] == nil {
		return t, fail(n, at, "mode: missing; write r, c, or w")
	}
	mode, err := str(f["mode"], at+": mode")
	if err != nil {
		return t, err
	}
	t.Mode = footprint.Mode(mode)
	if !slices.Contains([]footprint.Mode{footprint.Read, footprint.Change, footprint.Write}, t.Mode) {
		return t, fail(f["mode"], at+": mode", "unknown mode %q; write r (read), c (shared change), or w (exclusive write)", mode)
	}
	return t, nil
}

func parseRollback(n *yaml.Node, at string) (map[string]Class, error) {
	f, err := fields(n, at, "action", rollbackActions...)
	if err != nil {
		return nil, err
	}
	var out map[string]Class // nil if nothing is set, as in a rule without the field
	for action, v := range f {
		class, err := str(v, at+": "+action)
		if err != nil {
			return nil, err
		}
		if c := Class(class); c != Reversible && c != Lossy && c != Irreversible {
			return nil, fail(v, at+": "+action, "unknown class %q; write %s, %s, or %s", class, Reversible, Lossy, Irreversible)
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
func fields(n *yaml.Node, at, what string, known ...string) (map[string]*yaml.Node, error) {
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
			return nil, fail(k, at, "unknown %s %q; known are %s", what, k.Value, strings.Join(known, ", "))
		}
		if _, twice := out[k.Value]; twice {
			return nil, fail(k, at, "%s %q is written twice", what, k.Value)
		}
		out[k.Value] = v
	}
	return out, nil
}

func list(n *yaml.Node, at string) ([]*yaml.Node, error) {
	if n.Kind != yaml.SequenceNode {
		return nil, fail(n, at, "must be a list; write [] for none")
	}
	return n.Content, nil
}

// str reads a string. A number or a boolean is not taken for one: `type: 1`
// is more likely a mistake than a name.
func str(n *yaml.Node, at string) (string, error) {
	if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!str" {
		return "", fail(n, at, "must be a string")
	}
	return n.Value, nil
}

func name(n *yaml.Node, at string) (string, error) {
	s, err := str(n, at)
	if err != nil {
		return "", err
	}
	if !typeName.MatchString(s) {
		return "", fail(n, at, "%q is not the name of a resource type, such as aws_security_group", s)
	}
	return s, nil
}

func path(n *yaml.Node, at string) (string, error) {
	s, err := str(n, at)
	if err != nil {
		return "", err
	}
	if !attributePath.MatchString(s) {
		return "", fail(n, at, "%q is not an attribute path, such as vpc_id or vpc_config.0.vpc_id", s)
	}
	return s, nil
}

// paths reads a list of attribute paths without repeats.
func paths(n *yaml.Node, at string) ([]string, error) {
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
			return nil, fail(item, at, "%q is listed twice", p)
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

func fail(n *yaml.Node, at, format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	if at != "" {
		// A message that starts with a field name reads "rule 1: type: missing".
		msg = at + ": " + msg
	}
	return fmt.Errorf("line %d: %s", n.Line, msg)
}
