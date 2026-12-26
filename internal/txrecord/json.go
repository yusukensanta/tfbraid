package txrecord

import (
	"bytes"
	"encoding/json"
	"fmt"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// JSON returns the document as indented JSON with a line break at its end. A
// terminal may get it, so every character that is not printable is written as
// its \u escape: encoding/json leaves DEL, the C1 controls, and the controls of
// the direction of text as they are. The value that a reader decodes is the
// same.
func (d Document) JSON() ([]byte, error) {
	out, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	for len(out) > 0 {
		r, size := utf8.DecodeRune(out)
		switch {
		// The only line breaks are those of the indentation: in a text they
		// are escaped already.
		case r == '\n' || unicode.IsPrint(r):
			b.Write(out[:size])
		case r > 0xffff:
			high, low := utf16.EncodeRune(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, high, low)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
		out = out[size:]
	}
	b.WriteByte('\n')
	return b.Bytes(), nil
}
