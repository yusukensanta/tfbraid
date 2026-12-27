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
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// ForeignWriteError means that instances which a transaction wrote were also
// changed by someone else since its snapshot.
type ForeignWriteError struct{ Addresses []string }

func (e *ForeignWriteError) Error() string {
	return "changed by someone else since the snapshot: " + strings.Join(e.Addresses, ", ")
}

// Brief is the text for a report, which has the addresses in a finding.
func (e *ForeignWriteError) Brief() string {
	return "resources were changed by someone else since the snapshot " + errtext.Named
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
				return nil, errtext.Errorf("decode state: instance of %s: %w", errtext.Name(block), err)
			}
			address := block
			if k := bytes.TrimSpace(key.IndexKey); len(k) > 0 && string(k) != "null" {
				var s string
				if json.Unmarshal(k, &s) == nil {
					address += "[" + footprint.InstanceKey(s) + "]"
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

// Current returns the addresses at which a state has a current object. One that
// has nothing but deposed ones is not among them.
func Current(data []byte) ([]string, error) {
	f, err := parse(data)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range f.Resources {
		for _, i := range r.instances {
			if deposed, err := i.deposed(); err != nil {
				return nil, err
			} else if !deposed {
				out = append(out, i.address)
			}
		}
	}
	return out, nil
}

// deposed reports whether an instance is an object that waits for its deletion
// beside the current one of its address.
func (i instance) deposed() (bool, error) {
	var fields struct{ Deposed string }
	if err := json.Unmarshal(i.raw, &fields); err != nil {
		return false, errtext.Errorf("decode state: instance of %s: %w", errtext.Name(i.address), err)
	}
	return fields.Deposed != "", nil
}

// A Provider is a provider configuration as a state names it: the source
// address, such as registry.terraform.io/hashicorp/aws, the alias, and the
// module that has the block. Key is the instance of an alias that has many
// (for_each), as the state writes it, such as ["eu"], or empty.
type Provider struct{ Source, Alias, Module, Key string }

// String writes the provider as a state names it.
func (p Provider) String() string {
	name := `provider["` + p.Source + `"]`
	if p.Module != "" {
		name = p.Module + "." + name
	}
	if p.Alias != "" {
		name += "." + p.Alias
	}
	return name + p.Key
}

// Providers returns the provider of every managed resource instance in a
// state, by address, and the source address of every provider that the state
// needs, those of data sources included, in order. OpenTofu writes the
// provider at the instance where the instances of a resource can have
// different ones. A provider in a form without a source, as engines before
// 0.13 wrote it, is left out: no engine that is supported can plan with such
// a state.
func Providers(data []byte) (of map[string]Provider, sources []string, err error) {
	f, err := parse(data)
	if err != nil {
		return nil, nil, err
	}
	of = map[string]Provider{}
	for _, r := range f.Resources {
		whole, known := parseProvider(r.fields["provider"])
		if known {
			sources = append(sources, whole.Source)
		}
		for _, i := range r.instances {
			var fields struct{ Provider json.RawMessage }
			if err := json.Unmarshal(i.raw, &fields); err != nil {
				return nil, nil, errtext.Errorf("decode state: instance of %s: %w", errtext.Name(r.id), err)
			}
			p, ok := parseProvider(fields.Provider)
			if ok {
				sources = append(sources, p.Source)
			} else if p, ok = whole, known; !ok {
				continue
			}
			if !r.data {
				of[i.address] = p
			}
		}
	}
	slices.Sort(sources)
	return of, slices.Compact(sources), nil
}

// parseProvider reads module.a.provider["example.com/x/y"].alias["key"].
func parseProvider(raw json.RawMessage) (Provider, bool) {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return Provider{}, false
	}
	m := providerAddress.FindStringSubmatch(text)
	if m == nil {
		return Provider{}, false
	}
	return Provider{Module: m[1], Source: m[2], Alias: m[3], Key: m[4]}, true
}

var providerAddress = regexp.MustCompile(`^(?:(.+)\.)?provider\["([^"\\]+)"\](?:\.([^\[]+))?(\[.+\])?`)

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

// IDs returns the value that the attribute name has in each object at an
// address, as text: that of the current object, and those of deposed ones. An
// object without it gives an empty one; exists is false without a current one.
func IDs(data []byte, address, name string) (current string, exists bool, deposed []string, err error) {
	f, err := parse(data)
	if err != nil {
		return "", false, nil, err
	}
	for _, raw := range f.at(address) {
		var inst struct {
			Deposed    string
			Attributes map[string]json.RawMessage
		}
		if err := json.Unmarshal(raw, &inst); err != nil {
			return "", false, nil, fmt.Errorf("decode state: an object: %w", err)
		}
		var id string
		json.Unmarshal(inst.Attributes[name], &id) // one that is no text stays empty
		if inst.Deposed != "" {
			deposed = append(deposed, id)
		} else {
			current, exists = id, true
		}
	}
	return current, exists, deposed, nil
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
	return digests(data, key, addresses, false)
}

// ObjectDigests is Digests without the key of the instance: two states give
// the same digest for the objects at two addresses if the objects are the
// same and only the place differs. An engine that moves an object to another
// address writes it there as it was, with the key of the new instance, so
// this is the digest by which an object is known again after a move
// (DESIGN.md 13.7, "Moves"). For an instance without a key it is the digest
// of Digests.
func ObjectDigests(data, key []byte, addresses []string) (map[string]string, error) {
	return digests(data, key, addresses, true)
}

func digests(data, key []byte, addresses []string, keyless bool) (map[string]string, error) {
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
			canonical, err := canonical(raw, keyless)
			if err != nil {
				return nil, errtext.Errorf("decode state: instance of %s: %w", errtext.Name(address), err)
			}
			// The canonical form has no line break, so this keeps objects apart.
			sum.Write(append(canonical, '\n'))
		}
		out[address] = "hmac-sha256:" + hex.EncodeToString(sum.Sum(nil))
	}
	return out, nil
}

// canonical returns JSON in one form for one content: keys sorted, no space,
// numbers as they were written. keyless leaves out the key of the instance.
func canonical(raw []byte, keyless bool) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if object, ok := v.(map[string]any); ok && keyless {
		delete(object, "index_key")
	}
	return json.Marshal(v) // maps are written with sorted keys
}

// Same reports whether two states have the same objects at the given addresses,
// and whether b names the provider of their resources as a does: Merge writes
// both.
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
	for _, r := range y.Resources {
		into := slices.IndexFunc(x.Resources, func(o resource) bool { return o.id == r.id })
		if into < 0 || !r.hasAny(addresses) {
			continue
		}
		merged := x.Resources[into]
		merged.takeProvider(r, !merged.hasOnly(addresses))
		if merged.provider() != x.Resources[into].provider() {
			return false, nil
		}
	}
	return true, nil
}

func (r resource) hasAny(addresses []string) bool {
	return slices.ContainsFunc(r.instances, func(i instance) bool { return slices.Contains(addresses, i.address) })
}

func (r resource) hasOnly(addresses []string) bool {
	return !slices.ContainsFunc(r.instances, func(i instance) bool { return !slices.Contains(addresses, i.address) })
}

// provider returns the provider that the state names for the whole resource,
// or "" if it names none there.
func (r resource) provider() string {
	var name string
	json.Unmarshal(r.fields["provider"], &name)
	return name
}

// foreignName reports whether someone else gave the resource r of ours another
// provider: ours has another than the snapshot, and theirs has neither.
func foreignName(snap, theirs *file, r resource) bool {
	of := func(f *file) (string, bool) {
		i := slices.IndexFunc(f.Resources, func(x resource) bool { return x.id == r.id })
		if i < 0 {
			return "", false
		}
		return f.Resources[i].provider(), true
	}
	was, had := of(snap)
	is, has := of(theirs)
	return had && has && r.provider() != was && is != was && is != r.provider()
}

// configured are the fields of an object in a state that say what the
// configuration is and not what the real object is: a refresh can write them
// anew although nothing about the object changed.
var configured = []string{"dependencies", "sensitive_attributes", "create_before_destroy"}

// Changed returns those of the addresses at which after does not have the
// objects that before has, in the order given. It is for a state that was
// refreshed: what it returns is what the refresh found changed.
//
// An address has the same objects if both states have an object there, as many
// in the one as in the other, the current one and each deposed one under its
// key, and each is the same in both. Two objects are the same if alike holds
// for their attributes and every other field of the two is equal, but for
// those that the configuration decides (configured). So an object that is
// gone, one more or one less, another ID of a deposed object, and an address
// that neither state has all count as changed.
//
// alike compares the attributes as JSON decodes them, with numbers as they are
// written. A state writes a value of a fixed type as a plan does: null, lists,
// and objects as they are. It writes a value of no fixed type, such as the
// input of terraform_data, as an object of value and type, and a null of no
// type at all as plain null. Nothing is done about that here: alike gets what
// the state has. The values of sensitive attributes are in the state in full
// and are compared like the others; which paths are sensitive is not.
func Changed(before, after []byte, addresses []string, alike func(a, b any) bool) ([]string, error) {
	x, err := parse(before)
	if err != nil {
		return nil, err
	}
	y, err := parse(after)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, address := range addresses {
		was, err := objects(x.at(address))
		if err != nil {
			return nil, errtext.Errorf("decode state: instance of %s: %w", errtext.Name(address), err)
		}
		is, err := objects(y.at(address))
		if err != nil {
			return nil, errtext.Errorf("decode state: instance of %s: %w", errtext.Name(address), err)
		}
		if was == nil || is == nil || len(was) != len(is) {
			out = append(out, address)
			continue
		}
		for key, a := range was {
			if b, ok := is[key]; !ok || !sameObject(a, b, alike) {
				out = append(out, address)
				break
			}
		}
	}
	return out, nil
}

// objects returns the objects of an address by their deposed key, which is
// empty for the current one. The result is nil if there is none, or if two
// have one key: then nothing can be compared.
func objects(raws []json.RawMessage) (map[string]map[string]any, error) {
	out := map[string]map[string]any{}
	for _, raw := range raws {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var object map[string]any
		if err := dec.Decode(&object); err != nil {
			return nil, err
		}
		key, _ := object["deposed"].(string)
		if _, twice := out[key]; twice || object == nil {
			return nil, nil
		}
		out[key] = object
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func sameObject(a, b map[string]any, alike func(a, b any) bool) bool {
	// Without attributes on both sides there is nothing that alike could call
	// the same, as for an object from before the state had them in this form.
	x, _ := a["attributes"].(map[string]any)
	y, _ := b["attributes"].(map[string]any)
	if x == nil || y == nil || !alike(x, y) {
		return false
	}
	for name := range union(a, b) {
		if name != "attributes" && !slices.Contains(configured, name) && !reflect.DeepEqual(a[name], b[name]) {
			return false
		}
	}
	return true
}

// union returns the keys of both maps.
func union(a, b map[string]any) map[string]bool {
	out := map[string]bool{}
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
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
// provider that a resource names is that of ours where an instance of it is
// (takeProvider). The serial is one higher, so that a push fails if the shared
// state moves again.
//
// snapshot is the shared state that the transaction started from. If a written
// instance to replace differs from it, someone else wrote what was reserved,
// and Merge returns a ForeignWriteError. An instance that already equals ours
// is fine: an earlier push got through although it reported an error. The same
// holds for the provider that a resource names, where ours has another than the
// snapshot. A data source instance is never a reason for that error.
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
		return nil, errtext.Errorf("the shared state was replaced: lineage %q, was %q", errtext.Name(t.Lineage), errtext.Name(snap.Lineage))
	}
	var foreign []string
	for _, address := range written {
		if now := t.at(address); !same(now, snap.at(address)) && !same(now, o.at(address)) {
			foreign = append(foreign, address)
		}
	}
	for _, r := range o.Resources {
		if r.data || !foreignName(snap, t, r) {
			continue
		}
		for _, i := range r.instances {
			if slices.Contains(written, i.address) && !slices.Contains(foreign, i.address) {
				foreign = append(foreign, i.address)
			}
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
		kept := len(t.Resources[into].instances)
		for _, i := range r.instances {
			if slices.Contains(replaced, i.address) {
				t.Resources[into].instances = append(t.Resources[into].instances, i)
			}
		}
		if len(t.Resources[into].instances) > kept {
			t.Resources[into].takeProvider(r, kept > 0)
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

// takeProvider gives r the provider that ours names for the resource. The
// address stands for the whole resource, and an engine writes it anew with
// every instance: under the old one, an instance that another provider or
// alias wrote would later be destroyed with the wrong one. OpenTofu can name
// it at the instances in place of the resource, and an instance that has its
// own goes by that. shared says that r has instances which are not from ours:
// they can need the one that r has.
func (r *resource) takeProvider(ours resource, shared bool) {
	provider, ok := ours.fields["provider"]
	if !ok && shared {
		return
	}
	r.fields = maps(r.fields)
	if ok {
		r.fields["provider"] = provider
	} else {
		delete(r.fields, "provider")
	}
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

// Without returns a state without the current object at an address. Deposed ones
// have the same address and stay: they are other objects, and the state is all
// that knows of them. A resource that has no other object goes, too.
func Without(data []byte, address string) ([]byte, error) {
	f, err := parse(data)
	if err != nil || f.fields == nil {
		return data, err
	}
	resources := []map[string]json.RawMessage{}
	for _, r := range f.Resources {
		raws := []json.RawMessage{}
		for _, i := range r.instances {
			if i.address == address {
				if deposed, err := i.deposed(); err != nil {
					return nil, err
				} else if !deposed {
					continue
				}
			}
			raws = append(raws, i.raw)
		}
		if len(raws) == 0 && len(r.instances) > 0 {
			continue
		}
		fields := maps(r.fields)
		if fields["instances"], err = json.Marshal(raws); err != nil {
			return nil, err
		}
		resources = append(resources, fields)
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
