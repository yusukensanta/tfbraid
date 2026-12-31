package txrecord

import (
	"reflect"
	"unicode/utf8"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// Withheld stands in the text for an ID value of the journal that is not
// printed.
const Withheld = "(withheld)"

// ownValues are the types of event whose ID value tfbraid made itself: an
// epoch, a count, an approval, or a keyed digest (DESIGN.md 13.3). The value
// of any other type, one that a newer tfbraid writes among them, can be the
// ID that a provider gave an object.
var ownValues = map[string]bool{
	"journal_begun": true, coord.EventRecoverRun: true, coord.EventReleaseRun: true, coord.EventLandRun: true, coord.EventAcceptLoss: true, "journal_complete": true, "journal_settled": true,
	"write_planned": true, "state_base": true, "state_kept": true, eventApprovalChecked: true,
}

// withhold takes the IDs of objects out of a record: of the events of the
// engine, and of the keys on real objects, which are written as a report
// writes them. The keys are cloned: the registry that they came from is not
// changed.
func (r *Record) withhold(shown verify.Shown) {
	for i := range r.Events {
		if e := &r.Events[i]; e.IDValue != "" && !ownValues[e.Type] {
			e.IDValue, e.IDWithheld = "", true
		}
	}
	if r.Transaction != nil {
		withholdKeys(r.Transaction.Footprint, shown)
	}
	if r.Ticket != nil {
		withholdKeys(r.Ticket.Footprint, shown)
	}
}

func withholdKeys(claims []Claim, shown verify.Shown) {
	for i := range claims {
		c := &claims[i]
		if written := shown.Claim(footprint.Key(c.Key), c.Reason); written != c.Key {
			c.Key, c.IDWithheld = written, true
		}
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
