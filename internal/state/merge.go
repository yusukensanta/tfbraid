// Package state merges what one transaction wrote into the shared state
// (DESIGN.md 13.7). It does no I/O.
package state

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// ForeignWriteError means that instances which a transaction wrote were also
// changed by someone else since its snapshot.
type ForeignWriteError struct{ Addresses []string }

func (e *ForeignWriteError) Error() string {
	return "changed by someone else since the snapshot: " + strings.Join(e.Addresses, ", ")
}

// file is a state file. Fields that are not listed pass through unchanged.
type file struct {
	fields    map[string]json.RawMessage
	Version   int
	Serial    int64
	Lineage   string
	Resources []resource
}

type resource struct {
	fields    map[string]json.RawMessage
	id        string // module, mode, type, and name
	data      bool   // a data source: its instances are what it returned last
	instances []instance
	emptied   bool
}

type instance struct {
	address string
	raw     json.RawMessage
}

func parse(data []byte) (*file, error) {
	f := &file{}
	if len(bytes.TrimSpace(data)) == 0 {
		return f, nil // nothing was applied yet
	}
	if err := json.Unmarshal(data, &f.fields); err != nil {
		return nil, fmt.Errorf("decode state: %w", err)
	}
	var head struct {
		Version   int
		Serial    int64
		Lineage   string
		Resources []map[string]json.RawMessage
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, fmt.Errorf("decode state: %w", err)
	}
	if head.Version != 4 {
		return nil, fmt.Errorf("state format version %d is not supported", head.Version)
	}
	f.Version, f.Serial, f.Lineage = head.Version, head.Serial, head.Lineage
	for _, fields := range head.Resources {
		var r struct {
			Module, Mode, Type, Name string
			Instances                []json.RawMessage
		}
		for name, target := range map[string]any{"module": &r.Module, "mode": &r.Mode, "type": &r.Type, "name": &r.Name, "instances": &r.Instances} {
			if raw, ok := fields[name]; ok {
				if err := json.Unmarshal(raw, target); err != nil {
					return nil, fmt.Errorf("decode state: %s of a resource: %w", name, err)
				}
			}
		}
		block := r.Type + "." + r.Name
		if r.Mode == "data" {
			block = "data." + block
		}
		if r.Module != "" {
			block = r.Module + "." + block
		}
		res := resource{fields: fields, id: block, data: r.Mode == "data"}
		for _, raw := range r.Instances {
			var key struct {
				IndexKey json.RawMessage `json:"index_key"`
			}
			if err := json.Unmarshal(raw, &key); err != nil {
				return nil, fmt.Errorf("decode state: instance of %s: %w", block, err)
			}
			address := block
			if k := bytes.TrimSpace(key.IndexKey); len(k) > 0 && string(k) != "null" {
				var s string
				if json.Unmarshal(k, &s) == nil {
					address += "[" + quoteKey(s) + "]"
				} else {
					address += "[" + string(k) + "]"
				}
			}
			res.instances = append(res.instances, instance{address, raw})
		}
		f.Resources = append(f.Resources, res)
	}
	return f, nil
}

// at returns the objects at an address: the current one and deposed ones.
func (f *file) at(address string) []json.RawMessage {
	var out []json.RawMessage
	for _, r := range f.Resources {
		for _, i := range r.instances {
			if i.address == address {
				out = append(out, i.raw)
			}
		}
	}
	return out
}

func same(a, b []json.RawMessage) bool {
	return slices.EqualFunc(a, b, func(x, y json.RawMessage) bool {
		var cx, cy bytes.Buffer
		return json.Compact(&cx, x) == nil && json.Compact(&cy, y) == nil && bytes.Equal(cx.Bytes(), cy.Bytes())
	})
}

// Addresses returns the addresses of all instances in a state.
func Addresses(data []byte) ([]string, error) {
	f, err := parse(data)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range f.Resources {
		for _, i := range r.instances {
			out = append(out, i.address)
		}
	}
	return out, nil
}

// Serial returns the serial of a state, or 0 for an empty one.
func Serial(data []byte) (int64, error) {
	f, err := parse(data)
	if err != nil {
		return 0, err
	}
	return f.Serial, nil
}

// Attribute returns the value of a top-level string attribute of the current
// object at an address. found is false if there is no such object or value.
func Attribute(data []byte, address, name string) (value string, found bool, err error) {
	f, err := parse(data)
	if err != nil {
		return "", false, err
	}
	for _, raw := range f.at(address) {
		var inst struct {
			Deposed    string
			Attributes map[string]json.RawMessage
		}
		if json.Unmarshal(raw, &inst) == nil && inst.Deposed == "" && json.Unmarshal(inst.Attributes[name], &value) == nil {
			return value, true, nil
		}
	}
	return "", false, nil
}

// Tainted reports whether the current object at an address is marked as the
// result of a creation that failed.
func Tainted(data []byte, address string) (bool, error) {
	f, err := parse(data)
	if err != nil {
		return false, err
	}
	for _, raw := range f.at(address) {
		var inst struct{ Deposed, Status string }
		if json.Unmarshal(raw, &inst) == nil && inst.Deposed == "" && inst.Status == "tainted" {
			return true, nil
		}
	}
	return false, nil
}

// Digests returns, for each address, a digest of the objects that a state has
// there: the current one and deposed ones, in the order of the state. Two
// states give the same digest for an address if Same holds for it. An address
// without an object has the empty digest.
//
// The digest is of the content, not of the bytes: the order of the keys of an
// object and the space between them do not count. An engine writes the whole
// state file again whenever it saves it, and nothing promises that every
// version writes an untouched instance byte for byte as it found it.
//
// The log is read more widely than the state, so the digest is keyed: without
// the key nobody can test a guess of a value against it (DESIGN.md 13.10).
func Digests(data, key []byte, addresses []string) (map[string]string, error) {
	if len(key) == 0 {
		return nil, errors.New("digests need a key")
	}
	f, err := parse(data)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(addresses))
	for _, address := range addresses {
		objects := f.at(address)
		if len(objects) == 0 {
			out[address] = ""
			continue
		}
		sum := hmac.New(sha256.New, key)
		for _, raw := range objects {
			canonical, err := canonical(raw)
			if err != nil {
				return nil, fmt.Errorf("decode state: instance of %s: %w", address, err)
			}
			// The canonical form has no line break, so this keeps objects apart.
			sum.Write(append(canonical, '\n'))
		}
		out[address] = "hmac-sha256:" + hex.EncodeToString(sum.Sum(nil))
	}
	return out, nil
}

// canonical returns JSON in one form for one content: keys sorted, no space,
// numbers as they were written.
func canonical(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return json.Marshal(v) // maps are written with sorted keys
}

// Same reports whether two states have the same objects at the given addresses.
func Same(a, b []byte, addresses []string) (bool, error) {
	x, err := parse(a)
	if err != nil {
		return false, err
	}
	y, err := parse(b)
	if err != nil {
		return false, err
	}
	for _, address := range addresses {
		if !same(x.at(address), y.at(address)) {
			return false, nil
		}
	}
	return true, nil
}

// readAgain returns the addresses of the data source instances that a
// transaction brings to the shared state (DESIGN.md 13.7): those that ours has
// and the snapshot has not, or has with another object, because the plan read
// the data source again and got something else; and those that ours has no
// more while theirs still has them as in the snapshot, because the
// configuration dropped them or an apply failed before it read them.
//
// An instance that ours has as the snapshot had it was not read again, or was
// read with the same result: theirs is as good or newer. What theirs has made
// of the others since the snapshot is not asked. They are caches of what a
// data source returned, every plan reads them again, and nobody reserves
// them, so the last one to commit wins.
func readAgain(snap, theirs, ours *file) []string {
	var out []string
	for _, r := range ours.Resources {
		for _, i := range r.instances {
			if r.data && !slices.Contains(out, i.address) && !same(ours.at(i.address), snap.at(i.address)) {
				out = append(out, i.address)
			}
		}
	}
	if ours.fields == nil {
		return out // no private state at all says nothing about what it dropped
	}
	for _, r := range snap.Resources {
		for _, i := range r.instances {
			if r.data && len(ours.at(i.address)) == 0 && same(theirs.at(i.address), snap.at(i.address)) {
				out = append(out, i.address)
			}
		}
	}
	return out
}

// Merge returns theirs, the shared state as it is now, with the instances at
// the written addresses replaced by those of ours, the private state after the
// apply, and with the data source instances that the transaction read again
// (see readAgain). Everything else, outputs included, stays as in theirs. The
// serial is one higher, so that a push fails if the shared state moves again.
//
// snapshot is the shared state that the transaction started from. If a written
// instance to replace differs from it, someone else wrote what was reserved,
// and Merge returns a ForeignWriteError. An instance that already equals ours
// is fine: an earlier push got through although it reported an error. A data
// source instance is never a reason for that error.
func Merge(snapshot, theirs, ours []byte, written []string) ([]byte, error) {
	snap, err := parse(snapshot)
	if err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	t, err := parse(theirs)
	if err != nil {
		return nil, fmt.Errorf("shared state: %w", err)
	}
	o, err := parse(ours)
	if err != nil {
		return nil, fmt.Errorf("private state: %w", err)
	}
	if snap.Lineage != "" && t.Lineage != snap.Lineage {
		return nil, fmt.Errorf("the shared state was replaced: lineage %q, was %q", t.Lineage, snap.Lineage)
	}
	var foreign []string
	for _, address := range written {
		if now := t.at(address); !same(now, snap.at(address)) && !same(now, o.at(address)) {
			foreign = append(foreign, address)
		}
	}
	if foreign != nil {
		return nil, &ForeignWriteError{foreign}
	}
	if t.fields == nil { // the first apply ever: there is nothing to merge into
		if o.fields == nil {
			return nil, errors.New("there is no state to commit")
		}
		t.fields, t.Serial = maps(o.fields), o.Serial-1
		t.fields["outputs"] = json.RawMessage("{}")
		delete(t.fields, "check_results")
	}

	replaced := slices.Concat(written, readAgain(snap, t, o))
	for i := range t.Resources {
		r := &t.Resources[i]
		before := len(r.instances)
		r.instances = slices.DeleteFunc(r.instances, func(i instance) bool { return slices.Contains(replaced, i.address) })
		r.emptied = before > 0 && len(r.instances) == 0
	}
	for _, r := range o.Resources {
		into := slices.IndexFunc(t.Resources, func(x resource) bool { return x.id == r.id })
		if into < 0 {
			// A resource without instances exists, too: one with count = 0.
			t.Resources = append(t.Resources, resource{fields: maps(r.fields), id: r.id})
			into = len(t.Resources) - 1
		}
		t.Resources[into].emptied = false
		for _, i := range r.instances {
			if slices.Contains(replaced, i.address) {
				t.Resources[into].instances = append(t.Resources[into].instances, i)
			}
		}
	}

	resources := []map[string]json.RawMessage{}
	for _, r := range t.Resources {
		if r.emptied {
			continue // deleted, and not in the private state any more
		}
		raws := make([]json.RawMessage, len(r.instances))
		for i, inst := range r.instances {
			raws[i] = inst.raw
		}
		fields := maps(r.fields)
		if fields["instances"], err = json.Marshal(raws); err != nil {
			return nil, err
		}
		resources = append(resources, fields)
	}
	if t.fields["resources"], err = json.Marshal(resources); err != nil {
		return nil, err
	}
	t.fields["serial"] = json.RawMessage(fmt.Sprint(t.Serial + 1))
	return json.MarshalIndent(t.fields, "", "  ")
}

// WithoutData returns a state without its data sources. Merge takes the data
// source instances that ours has otherwise than the snapshot, and drops those
// that ours lacks. Between two states that have none, it copies the written
// instances and nothing else: that is how recover takes them from a state
// that was kept after a refused push (DESIGN.md 13.7), whose data sources are
// older than those of the shared state. An empty state stays empty.
func WithoutData(data []byte) ([]byte, error) {
	f, err := parse(data)
	if err != nil || f.fields == nil {
		return data, err
	}
	resources := []map[string]json.RawMessage{}
	for _, r := range f.Resources {
		if !r.data {
			resources = append(resources, r.fields)
		}
	}
	fields := maps(f.fields)
	if fields["resources"], err = json.Marshal(resources); err != nil {
		return nil, err
	}
	return json.MarshalIndent(fields, "", "  ")
}

// maps returns a copy of m that can be changed, never nil.
func maps(m map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// quoteKey writes the string key of an instance as the engines write it in
// an address, which is the quoting of HCL and not that of Go: the two
// characters that begin a template, "${" and "%{", are escaped by doubling
// the first, and a character that cannot be printed is written as \uXXXX or
// \UXXXXXXXX. Addresses from a state are compared with addresses from a plan,
// which the engine wrote, so a key that is written in any other way would be
// an instance that the plan does not know: its write would not be found in
// the state and would be left out of what is committed.
func quoteKey(key string) string {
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
