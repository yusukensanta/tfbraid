package footprint

import (
	"fmt"
	"strings"
	"unicode"
)

// InstanceKey writes the string key of an instance as the engines write it
// in an address, which is the quoting of HCL and not that of Go: the two
// characters that begin a template, "${" and "%{", are escaped by doubling
// the first, and a character that cannot be printed is written as \uXXXX or
// \UXXXXXXXX. Whatever builds an address itself, from a state or from a
// reference in the configuration, must write the key in this way: addresses
// are compared with those of a plan, which the engine wrote. An instance of a
// state under any other spelling is one that the plan does not know, and its
// write would be left out of what is committed; a reference under any other
// spelling reads an instance that no write is found to change.
func InstanceKey(key string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i, r := range key {
		switch r {
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '$', '%':
			b.WriteRune(r)
			if strings.HasPrefix(key[i+1:], "{") {
				b.WriteRune(r)
			}
		default:
			switch {
			case unicode.IsPrint(r):
				b.WriteRune(r)
			case r < 0x10000:
				fmt.Fprintf(&b, `\u%04x`, r)
			default:
				fmt.Fprintf(&b, `\U%08x`, r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
