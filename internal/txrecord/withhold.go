package txrecord

import (
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// Withheld stands in a key for the ID of an object that is not printed.
const Withheld = "(withheld)"

// ownValues are the types of event whose ID value tfbraid made itself: an
// epoch, a count, an approval, or a keyed digest (DESIGN.md 13.3). The value
// of any other type, one that a newer tfbraid writes among them, can be the
// ID that a provider gave an object.
var ownValues = map[string]bool{
	"journal_begun": true, "journal_complete": true, "journal_settled": true,
	"write_planned": true, "state_base": true, "state_kept": true, eventApprovalChecked: true,
}

// withhold takes the IDs of objects out of a record: of the events of the
// engine, and of the keys on real objects, which are made of IDs, ARNs, and
// natural keys (13.5). The keys are cloned: the registry that they came from
// is not changed.
func (r *Record) withhold() {
	for i := range r.Events {
		if e := &r.Events[i]; e.IDValue != "" && !ownValues[e.Type] {
			e.IDValue, e.IDWithheld = "", true
		}
	}
	if r.Transaction != nil {
		withholdKeys(r.Transaction.Footprint)
	}
	if r.Ticket != nil {
		withholdKeys(r.Ticket.Footprint)
	}
}

func withholdKeys(claims []Claim) {
	for i := range claims {
		c := &claims[i]
		rest, real := strings.CutPrefix(c.Key, "real:")
		if !real || c.Key == string(footprint.Opaque) {
			continue
		}
		// The scope and the type have no slash in them; the ID keeps its own.
		parts := strings.SplitN(rest, "/", 3)
		kept := "real:"
		if len(parts) == 3 {
			kept += parts[0] + "/" + parts[1] + "/"
		}
		c.Key, c.IDWithheld = kept+Withheld, true
	}
}

// validText reports whether every text in v is UTF-8.
func validText(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.String:
		return utf8.ValidString(v.String())
	case reflect.Pointer, reflect.Interface:
		return v.IsNil() || validText(v.Elem())
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if !validText(v.Index(i)) {
				return false
			}
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() && !validText(v.Field(i)) {
				return false
			}
		}
	}
	return true
}
