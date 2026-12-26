package footprint

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// Key names something a transaction can depend on or change. The grammar is in
// DESIGN.md 13.2:
//
//   - the whole state
//     addr:module.net.aws_subnet.a["x"]#id   an instance, or one attribute of it
//     cfg:module.net.local.tags              a configuration symbol
//     cfg:file:templates/app.tpl             a file or directory that the configuration reads
//     cfg:attributes["docs/img"]             the .gitattributes of a directory
//     real:aws/aws_vpc/vpc-1                 a real object
//     real:random/random_pet/*               a type without a rule (Type)
//     real:opaque                            what no plan shows (Opaque)
type Key string

// All is the key of the whole state. It overlaps every other key.
const All Key = "*"

// Opaque is the key of everything that an apply does and no plan shows: what
// provisioners, external programs, and provider actions change (DESIGN.md
// 13.4). Nobody can tell whether two such effects interfere, so a state has one
// domain for all of them, and a transaction that has such an effect claims this
// key with Write. It equals no key that Real builds, which all have slashes.
const Opaque Key = "real:opaque"

// Addr is the key of a module, resource, or resource instance address.
func Addr(address string) Key { return Key("addr:" + address) }

// Rebound is the reason of a write claim on an instance that gets another
// provider configuration and that no plan changes otherwise. The comment of a
// report goes by it (DESIGN.md 13.1, "Another provider").
const Rebound = "provider configuration changed"

// AddrAttr is the key of one attribute of a resource or instance.
func AddrAttr(address, attribute string) Key { return Addr(address + "#" + attribute) }

// Symbol is the key of a variable or local. The module is a static module path
// such as "module.net", or empty for the root module.
func Symbol(module, symbol string) Key {
	if module != "" {
		symbol = module + "." + symbol
	}
	return Key("cfg:" + symbol)
}

// File is the key of a file that the configuration reads, or of a directory
// and everything below it. The path is relative to the repository and uses
// slashes. The empty path stands for every file.
func File(path string) Key { return Key("cfg:file:" + path) }

// AllAttributes is the key of the .gitattributes of every directory.
const AllAttributes Key = "cfg:attributes"

// Attributes is the key of the .gitattributes file of a directory, which says
// how a checkout converts the files below it. The path is relative to the
// repository, and the top is the empty path. The file has a key of its own
// because a change of very many files claims all files and need not touch any
// attributes. The path is an index, which every release can read, whatever is
// in it: one that cannot read a key of another transaction stops.
func Attributes(dir string) Key {
	return AllAttributes + Key("["+InstanceKey(dir)+"]")
}

// SplitAddress splits an address such as `module.m["a.b"].aws_x.y[0]` into
// names and index tokens. An index token keeps its brackets.
func SplitAddress(address string) ([]string, error) {
	path, attr, err := tokenize(address)
	if err == nil && attr != nil {
		err = errors.New("unexpected attribute")
	}
	if err != nil {
		return nil, errtext.Errorf("invalid address %q: %w", errtext.Name(address), err)
	}
	return path, nil
}

// Real is the key of a real object: the scope in which its ID is unique, for
// example "aws", the type of the object, and its ID. Two callers that mean one
// object must pass the same three strings, because real keys match only when
// they are equal.
//
// The first two slashes of a key end the scope and the type, so a slash or a
// percent sign in one of them is percent-encoded. The ID comes last and keeps
// its slashes, as in an ARN. Control characters are percent-encoded in all
// three: a key is printed in reports and logs. Two IDs that differ only in
// that a control character is written out in one of them get one key, which
// can only block more.
func Real(scope, typ, id string) Key {
	return Key("real:" + escape(scope, "/%") + "/" + escape(typ, "/%") + "/" + escape(id, ""))
}

// Type is the key of all objects of a type for which the policy has no rule
// (DESIGN.md 13.4). It has the form of the key of an object whose ID is an
// asterisk, and like any such key it matches itself only: every write of such
// a type claims it beside the objects that it knows of.
func Type(scope, typ string) Key { return Real(scope, typ, allOfType) }

const allOfType = "*"

// OfType reports whether the key is one that Type returns.
func (k Key) OfType() bool {
	parts := strings.SplitN(string(k), "/", 3)
	return len(parts) == 3 && strings.HasPrefix(parts[0], "real:") && parts[2] == allOfType
}

// escape percent-encodes the control characters in s and the bytes in also.
func escape(s, also string) string {
	clean := func(r rune) bool { return !unicode.IsControl(r) && !strings.ContainsRune(also, r) }
	if strings.IndexFunc(s, func(r rune) bool { return !clean(r) }) < 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if clean(r) {
			b.WriteRune(r)
			continue
		}
		for _, c := range []byte(string(r)) {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// parsedKey is a key split into comparable parts. One key contains another
// when its path is a prefix of the other's path.
type parsedKey struct {
	path []string // namespace, then address tokens or one opaque name
	attr []string // attribute tokens; empty means the whole object
}

func (k Key) parse() (parsedKey, error) {
	if k == All {
		return parsedKey{}, nil // the empty path is a prefix of every path
	}
	ns, rest, ok := strings.Cut(string(k), ":")
	if !ok || rest == "" {
		return parsedKey{}, errtext.Errorf("invalid key %q", errtext.Name(k))
	}
	switch {
	case ns == "real":
		// IDs have no structure that we know of.
		return parsedKey{path: []string{ns, rest}}, nil
	case ns == "cfg" && strings.HasPrefix(rest, "file:"):
		// "file:" cannot be the name of a symbol, so the two never mix.
		path := []string{ns, "file:"}
		for part := range strings.SplitSeq(strings.TrimPrefix(rest, "file:"), "/") {
			if part != "" && part != "." {
				path = append(path, part)
			}
		}
		return parsedKey{path: path}, nil
	case ns == "cfg", ns == "addr":
		path, attr, err := tokenize(rest)
		if err != nil {
			return parsedKey{}, errtext.Errorf("invalid key %q: %w", errtext.Name(k), err)
		}
		if ns == "cfg" && attr != nil {
			return parsedKey{}, errtext.Errorf("invalid key %q: a symbol has no attributes", errtext.Name(k))
		}
		return parsedKey{path: append([]string{ns}, path...), attr: attr}, nil
	default:
		return parsedKey{}, errtext.Errorf("invalid key %q: unknown namespace", errtext.Name(k))
	}
}

// tokenize splits an address such as `module.m["a.b"].aws_x.y[0]#tags.Name`
// into names and index tokens. Dots, brackets, and '#' inside a quoted index
// belong to that index. Index tokens keep their brackets, so that [0], ["0"],
// and a name never compare equal.
func tokenize(s string) (path, attr []string, err error) {
	var tokens []string
	inAttr := false
	expectName := true // at the start and after '.' or '#'
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '[' && !expectName:
			end, err := indexEnd(s, i)
			if err != nil {
				return nil, nil, err
			}
			tokens = append(tokens, s[i:end])
			i = end
		case c == '.' && !expectName:
			expectName = true
			i++
		case c == '#' && !expectName && !inAttr:
			path, tokens = tokens, nil
			inAttr, expectName = true, true
			i++
		case expectName:
			n := strings.IndexAny(s[i:], ".[]#\"")
			if n < 0 {
				n = len(s) - i
			}
			if n == 0 {
				return nil, nil, fmt.Errorf("expected a name at offset %d", i)
			}
			tokens = append(tokens, s[i:i+n])
			expectName = false
			i += n
		default:
			return nil, nil, fmt.Errorf("unexpected %q at offset %d", c, i)
		}
	}
	if expectName {
		return nil, nil, fmt.Errorf("unexpected end")
	}
	if inAttr {
		return path, tokens, nil
	}
	return tokens, nil, nil
}

// indexEnd returns the offset just past the index that opens at s[start].
func indexEnd(s string, start int) (int, error) {
	quoted := false
	for i := start + 1; i < len(s); i++ {
		switch {
		case quoted && s[i] == '\\':
			i++
		case s[i] == '"':
			quoted = !quoted
		case !quoted && s[i] == ']':
			if i == start+1 {
				return 0, fmt.Errorf("empty index at offset %d", start)
			}
			return i + 1, nil
		}
	}
	return 0, fmt.Errorf("unclosed index at offset %d", start)
}

// nested reports whether one token list is a prefix of the other.
func nested(a, b []string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
