package discover

import (
	"reflect"
	"slices"

	tfjson "github.com/hashicorp/terraform-json"
)

// RepresentationOnly reports whether an entry of the resource_drift of a plan
// says that the state writes an object in another way than the provider reads
// it, and not that the object was changed (DESIGN.md 13.1, "The repeat of step
// 5", and 13.9). That is so when the object before and the object after are
// equal once a null value and an empty collection, [] or {} in the JSON of the
// plan, count as the same, at any depth. A provider on the plugin SDK v2 cannot
// tell the two apart: tags that were never set are null in the state after the
// creation, and an empty map after the next read.
//
// Nothing else counts as the same: not null and "", 0, or false, not [] and {},
// and not an attribute that one side lacks. An entry that is no plain update of
// an object, such as a deletion, a move, an import, a deposed object, or one
// with a value that is not known, is what it was: a difference. So is an entry
// without both objects.
//
// The marks of what is sensitive are not compared. The values are in the plan
// in full, and a mark alone says nothing about the real object: it differs
// where one side has a value and the other has none.
//
// The values differ all the same, and a configuration can tell them apart, with
// `== null` or `length`. So whoever plans from the state must still plan from
// what was read. What this says is only that nobody changed the object.
func RepresentationOnly(rc *tfjson.ResourceChange) bool {
	if rc == nil || rc.Change == nil || rc.Mode != tfjson.ManagedResourceMode || rc.PreviousAddress != "" || rc.DeposedKey != "" {
		return false
	}
	c := rc.Change
	if len(c.Actions) != 1 || c.Actions[0] != tfjson.ActionUpdate || c.Importing != nil || unknown(c.AfterUnknown) {
		return false
	}
	// Both objects must be there: an entry that lacks one says nothing that
	// could be compared.
	before, ok := c.Before.(map[string]any)
	if !ok || before == nil {
		return false
	}
	after, ok := c.After.(map[string]any)
	return ok && after != nil && SameButEmpty(before, after)
}

// RepresentationOnlyAddresses returns the addresses in the resource_drift of a
// plan at which nobody changed the object: every entry of the address is one
// of representation only. Any other entry of the address makes it a
// difference, also one that says nothing about the object, such as a move.
// The result is sorted.
func RepresentationOnlyAddresses(drift []*tfjson.ResourceChange) []string {
	var same, changed []string
	for _, rc := range drift {
		switch {
		case rc == nil:
		case RepresentationOnly(rc):
			same = append(same, rc.Address)
		default:
			changed = append(changed, rc.Address)
		}
	}
	slices.Sort(same)
	return slices.DeleteFunc(slices.Compact(same), func(a string) bool { return slices.Contains(changed, a) })
}

// unknown reports whether the marks of a change say that a value is not known.
func unknown(marks any) bool {
	switch m := marks.(type) {
	case bool:
		return m
	case map[string]any:
		for _, v := range m {
			if unknown(v) {
				return true
			}
		}
	case []any:
		for _, v := range m {
			if unknown(v) {
				return true
			}
		}
	}
	return false
}

// SameButEmpty reports whether two values of a plan are equal once null and an
// empty collection count as the same. The values are JSON as encoding/json
// decodes it. The attributes of an object in a state file are compared with it
// as well (state.Changed): a state writes a value of a fixed type as a plan
// does.
func SameButEmpty(a, b any) bool {
	switch {
	case a == nil:
		return b == nil || empty(b)
	case b == nil:
		return empty(a)
	}
	switch a := a.(type) {
	case map[string]any:
		b, ok := b.(map[string]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for k, v := range a {
			// A key that one side lacks is no null: the plan writes those.
			if w, ok := b[k]; !ok || !SameButEmpty(v, w) {
				return false
			}
		}
		return true
	case []any:
		b, ok := b.([]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for i := range a {
			if !SameButEmpty(a[i], b[i]) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(a, b)
}

// empty reports whether a value of a plan is a collection without elements.
func empty(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		return len(v) == 0
	case []any:
		return len(v) == 0
	}
	return false
}
