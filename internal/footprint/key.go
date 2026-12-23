package footprint

import (
	"errors"
	"fmt"
	"strings"
)

// Key names something a transaction can depend on or change. The grammar is in
// DESIGN.md 13.2:
//
//   - the whole state
//     addr:module.net.aws_subnet.a["x"]#id   an instance, or one attribute of it
//     cfg:module.net.local.tags              a configuration symbol
//     cfg:file:templates/app.tpl             a file or directory that the configuration reads
//     real:aws/1234/us-east-1/aws_vpc/vpc-1  a real object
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

// SplitAddress splits an address such as `module.m["a.b"].aws_x.y[0]` into
// names and index tokens. An index token keeps its brackets.
func SplitAddress(address string) ([]string, error) {
	path, attr, err := tokenize(address)
	if err == nil && attr != nil {
		err = errors.New("unexpected attribute")
	}
	if err != nil {
		return nil, fmt.Errorf("invalid address %q: %w", address, err)
	}
	return path, nil
}

// Real is the key of a real object. The scope identifies where its ID is
// unique, for example "aws/123456789012/us-east-1".
func Real(scope, typ, id string) Key { return Key("real:" + scope + "/" + typ + "/" + id) }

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
		return parsedKey{}, fmt.Errorf("invalid key %q", k)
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
			return parsedKey{}, fmt.Errorf("invalid key %q: %w", k, err)
		}
		if ns == "cfg" && attr != nil {
			return parsedKey{}, fmt.Errorf("invalid key %q: a symbol has no attributes", k)
		}
		return parsedKey{path: append([]string{ns}, path...), attr: attr}, nil
	default:
		return parsedKey{}, fmt.Errorf("invalid key %q: unknown namespace", k)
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
