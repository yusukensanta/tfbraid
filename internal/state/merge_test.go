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
	"slices"
	"strings"
	"testing"
)

// st builds a state from "address=value" pairs. A value of "-" gives a
// resource without instances; "a+b" a current object and a deposed one. An
// address like data.t.name is an instance of a data source.
func st(serial int, pairs ...string) []byte {
	type res struct {
		Module    string           `json:"module,omitempty"`
		Mode      string           `json:"mode"`
		Type      string           `json:"type"`
		Name      string           `json:"name"`
		Provider  string           `json:"provider"`
		Instances []map[string]any `json:"instances"`
	}
	var resources []*res
	for _, pair := range pairs {
		address, value, _ := strings.Cut(pair, "=")
		r := &res{Mode: "managed", Provider: "p", Instances: []map[string]any{}}
		rest := address
		if i := strings.LastIndex(address, ".t."); i >= 0 {
			r.Module, rest = address[:i], address[i+1:]
		}
		if module, ok := strings.CutSuffix(r.Module, "data"); ok && (module == "" || strings.HasSuffix(module, ".")) {
			r.Module, r.Mode = strings.TrimSuffix(module, "."), "data"
		}
		var key any
		if name, index, ok := strings.Cut(rest, "["); ok {
			rest = name
			json.Unmarshal([]byte(strings.TrimSuffix(index, "]")), &key)
		}
		r.Type, r.Name, _ = strings.Cut(rest, ".")
		if i := slices.IndexFunc(resources, func(x *res) bool { return x.Module == r.Module && x.Mode == r.Mode && x.Name == r.Name }); i >= 0 {
			r = resources[i]
		} else {
			resources = append(resources, r)
		}
		if value == "-" {
			continue
		}
		for i, v := range strings.Split(value, "+") {
			inst := map[string]any{"schema_version": 0, "attributes": map[string]any{"v": v, "big": json.Number("9007199254740993")}}
			if key != nil {
				inst["index_key"] = key
			}
			if i > 0 {
				inst["deposed"] = "abc"
			}
			r.Instances = append(r.Instances, inst)
		}
	}
	doc, err := json.Marshal(map[string]any{
		"version": 4, "terraform_version": "1.0.0", "serial": serial, "lineage": "L",
		"outputs": map[string]any{"o": map[string]any{"value": fmt.Sprint("out", serial)}}, "resources": resources,
		"check_results": nil, "future_field": "kept",
	})
	if err != nil {
		panic(err)
	}
	return doc
}

// show lists a state as "address=value" in a fixed order.
func show(t *testing.T, data []byte) string {
	t.Helper()
	f, err := parse(data)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range f.Resources {
		if len(r.instances) == 0 {
			out = append(out, r.id+"=-")
		}
		for _, i := range r.instances {
			var inst struct {
				Deposed    string
				Attributes struct {
					V   string
					Big json.Number
				}
			}
			if err := json.Unmarshal(i.raw, &inst); err != nil || inst.Attributes.Big != "9007199254740993" {
				t.Fatalf("instance %s: %v", i.raw, err)
			}
			out = append(out, i.address+"="+inst.Attributes.V+strings.Repeat("(deposed)", len(inst.Deposed)/3))
		}
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func TestMerge(t *testing.T) {
	snapshot := st(5, "t.a=a0", "t.b=b0", `t.c["k"]=c0`, "t.c[0]=c0", `module.m["x"].t.r=r0`, "t.gone=g0")
	tests := []struct {
		name          string
		theirs, ours  []byte
		written, want string
	}{
		{"update", snapshot, st(6, "t.a=a1", "t.b=b0"), "t.a",
			`module.m["x"].t.r=r0 t.a=a1 t.b=b0 t.c["k"]=c0 t.c[0]=c0 t.gone=g0`},
		{"others moved on", st(9, "t.a=a0", "t.b=b9", `t.c["k"]=c0`, "t.c[0]=c0", `module.m["x"].t.r=r0`, "t.gone=g0", "t.new=n9"),
			st(6, "t.a=a1", "t.b=b0", "t.gone=g0"), "t.a",
			`module.m["x"].t.r=r0 t.a=a1 t.b=b9 t.c["k"]=c0 t.c[0]=c0 t.gone=g0 t.new=n9`},
		{"create and delete", snapshot, st(6, "t.a=a0", "t.created=x"), "t.created t.gone",
			`module.m["x"].t.r=r0 t.a=a0 t.b=b0 t.c["k"]=c0 t.c[0]=c0 t.created=x`},
		{"one instance of several", snapshot, st(6, `t.c["k"]=c1`, "t.c[0]=cX"), `t.c["k"]`,
			`module.m["x"].t.r=r0 t.a=a0 t.b=b0 t.c["k"]=c1 t.c[0]=c0 t.gone=g0`},
		{"new instance", snapshot, st(6, `t.c["k"]=c0`, `t.c["new"]=c1`), `t.c["new"]`,
			`module.m["x"].t.r=r0 t.a=a0 t.b=b0 t.c["k"]=c0 t.c["new"]=c1 t.c[0]=c0 t.gone=g0`},
		{"in a module", snapshot, st(6, `module.m["x"].t.r=r1`, `module.m["y"].t.r=r1`), `module.m["x"].t.r module.m["y"].t.r`,
			`module.m["x"].t.r=r1 module.m["y"].t.r=r1 t.a=a0 t.b=b0 t.c["k"]=c0 t.c[0]=c0 t.gone=g0`},
		{"deposed object left behind", snapshot, st(6, "t.a=a1+a0"), "t.a",
			`module.m["x"].t.r=r0 t.a=a0(deposed) t.a=a1 t.b=b0 t.c["k"]=c0 t.c[0]=c0 t.gone=g0`},
		{"count goes to zero", snapshot, st(6, "t.a=-"), "t.a",
			`module.m["x"].t.r=r0 t.a=- t.b=b0 t.c["k"]=c0 t.c[0]=c0 t.gone=g0`},
		{"nothing written", snapshot, st(6, "t.a=a1"), "",
			`module.m["x"].t.r=r0 t.a=a0 t.b=b0 t.c["k"]=c0 t.c[0]=c0 t.gone=g0`},
		{"an earlier push got through", st(6, "t.a=a1", "t.b=b0"), st(6, "t.a=a1", "t.b=b0"), "t.a", "t.a=a1 t.b=b0"},
		// An object that the engine moved is taken from both of its addresses
		// (DESIGN.md 13.7, "Moves"): with the new one alone it would stay under
		// the old one as well.
		{"moved to an instance of the same resource", snapshot, st(6, "t.a[0]=a0", "t.b=b0"), "t.a t.a[0]",
			`module.m["x"].t.r=r0 t.a[0]=a0 t.b=b0 t.c["k"]=c0 t.c[0]=c0 t.gone=g0`},
		{"moved and changed", snapshot, st(6, "t.a=a0", "t.b=b0", "t.c=c1", `t.c["k"]=c0`), "t.c t.c[0]",
			`module.m["x"].t.r=r0 t.a=a0 t.b=b0 t.c=c1 t.c["k"]=c0 t.gone=g0`},
		{"moved to another resource, and deleted there", snapshot, st(6, "t.a=a0", "t.b=b0"), "t.gone t.renamed",
			`module.m["x"].t.r=r0 t.a=a0 t.b=b0 t.c["k"]=c0 t.c[0]=c0`},
		{"moved into a module", snapshot, st(6, "t.b=b0", "module.n.t.a=a1"), "t.a module.n.t.a",
			`module.m["x"].t.r=r0 module.n.t.a=a1 t.b=b0 t.c["k"]=c0 t.c[0]=c0 t.gone=g0`},
		{"a push of a move got through", st(6, "t.a[0]=a0", "t.b=b0"), st(6, "t.a[0]=a0", "t.b=b0"), "t.a t.a[0]", "t.a[0]=a0 t.b=b0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			merged, err := Merge(snapshot, tt.theirs, tt.ours, strings.Fields(tt.written))
			if err != nil {
				t.Fatal(err)
			}
			if got := show(t, merged); got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
			var head struct {
				Serial      int
				Lineage     string
				FutureField string `json:"future_field"`
				Outputs     map[string]struct{ Value string }
			}
			json.Unmarshal(merged, &head)
			theirs, _ := Serial(tt.theirs)
			if head.Serial != int(theirs)+1 || head.Lineage != "L" || head.FutureField != "kept" || head.Outputs["o"].Value != fmt.Sprint("out", theirs) {
				t.Errorf("the rest must be theirs with the next serial: %+v", head)
			}
		})
	}
}

func TestMergeRefusesForeignWrites(t *testing.T) {
	snapshot := st(5, "t.a=a0", "t.b=b0")
	ours := st(6, "t.a=a1", "t.b=b0", "t.new=n1")
	for name, theirs := range map[string][]byte{
		"changed": st(6, "t.a=aX", "t.b=b0"), "deleted": st(6, "t.b=b0"), "created": st(6, "t.a=a0", "t.b=b0", "t.new=nX"),
		"replaced, old object deposed": st(6, "t.a=aX+a0", "t.b=b0"),
	} {
		_, err := Merge(snapshot, theirs, ours, []string{"t.a", "t.new"})
		var foreign *ForeignWriteError
		if !errors.As(err, &foreign) || len(foreign.Addresses) != 1 {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := Merge(snapshot, st(6, "t.a=a0", "t.b=bX"), ours, []string{"t.a"}); err != nil {
		t.Errorf("a change outside the written addresses is not ours to judge: %v", err)
	}
}

// The old address of a moved object is one that the transaction writes: what
// someone else did there or at the new address since the snapshot is a
// foreign write, and nothing is merged.
func TestMergeRefusesForeignWritesWhereAnObjectMoved(t *testing.T) {
	snapshot := st(5, "t.a=a0", "t.b=b0")
	ours := st(6, "t.a[0]=a1", "t.b=b0")
	for name, tt := range map[string]struct {
		theirs []byte
		want   string
	}{
		"the old address was changed":   {st(6, "t.a=aX", "t.b=b0"), "t.a"},
		"the old address was emptied":   {st(6, "t.b=b0"), ""}, // as ours has it: nothing to refuse there
		"the new address was taken":     {st(6, "t.a=a0", "t.a[0]=aX", "t.b=b0"), "t.a[0]"},
		"both were written":             {st(6, "t.a=aX", "t.a[0]=aX", "t.b=b0"), "t.a t.a[0]"},
		"moved by someone else as well": {st(6, "t.a[0]=a0", "t.b=b0"), "t.a[0]"},
	} {
		merged, err := Merge(snapshot, tt.theirs, ours, []string{"t.a", "t.a[0]"})
		var foreign *ForeignWriteError
		switch {
		case tt.want == "" && err == nil:
			if got := show(t, merged); got != "t.a[0]=a1 t.b=b0" {
				t.Errorf("%s: merged %s", name, got)
			}
		case tt.want == "" || !errors.As(err, &foreign) || strings.Join(foreign.Addresses, " ") != tt.want:
			t.Errorf("%s: err = %v, want a foreign write at %q", name, err, tt.want)
		}
	}
}

// What a data source returned is a cache: the transaction that read it again
// brings its copy, and nobody is asked (DESIGN.md 13.7).
func TestMergeDataSources(t *testing.T) {
	snapshot := st(5, "t.a=a0", "t.b=b0", "data.t.read=r0", "data.t.kept=k0", `data.t.each["x"]=x0`, `data.t.each["y"]=y0`,
		"module.m.data.t.in=m0", "data.t.gone=g0")
	// The transaction wrote t.a. Its plan read some data sources again.
	ours := st(6, "t.a=a1", "t.b=b0", "data.t.read=r1", "data.t.kept=k0", `data.t.each["x"]=x0`, `data.t.each["y"]=y1`,
		"module.m.data.t.in=m1", "data.t.gone=g0")
	tests := []struct {
		name               string
		theirs, ours       []byte
		written, want, why string
	}{
		{"read again", snapshot, ours, "t.a",
			`data.t.each["x"]=x0 data.t.each["y"]=y1 data.t.gone=g0 data.t.kept=k0 data.t.read=r1 module.m.data.t.in=m1 t.a=a1 t.b=b0`,
			"what was read again is copied, in a module and one instance of several, too"},
		{"not read again", st(9, "t.a=a0", "t.b=b9", "data.t.read=r0", "data.t.kept=k9", `data.t.each["x"]=x9`, `data.t.each["y"]=y0`,
			"module.m.data.t.in=m0", "data.t.gone=g9", "data.t.theirs=t9"), ours, "t.a",
			`data.t.each["x"]=x9 data.t.each["y"]=y1 data.t.gone=g9 data.t.kept=k9 data.t.read=r1 data.t.theirs=t9 module.m.data.t.in=m1 t.a=a1 t.b=b9`,
			"an instance that is as in the snapshot stays as the shared state has it"},
		{"changed by others meanwhile", st(9, "t.a=a0", "t.b=b0", "data.t.read=r9", "data.t.kept=k0", `data.t.each["x"]=x0`, `data.t.each["y"]=y9+y8`,
			"data.t.gone=g0"), ours, "t.a",
			`data.t.each["x"]=x0 data.t.each["y"]=y1 data.t.gone=g0 data.t.kept=k0 data.t.read=r1 module.m.data.t.in=m1 t.a=a1 t.b=b0`,
			"ours wins without an error, also over one that others removed"},
		{"new", st(9, "t.a=a0", "t.b=b0", "data.t.read=r0", "data.t.both=n9"),
			st(6, "t.a=a1", "data.t.read=r0", "data.t.new=n1", "data.t.both=n1", `module.m["k"].data.t.in=m1`, "data.t.none=-"), "t.a",
			`data.t.both=n1 data.t.new=n1 data.t.none=- data.t.read=r0 module.m["k"].data.t.in=m1 t.a=a1 t.b=b0`,
			"an instance that the snapshot did not have is copied"},
		{"dropped", snapshot, st(6, "t.a=a1", "t.b=b0", "data.t.read=r0", `data.t.each["x"]=x0`), "t.a",
			`data.t.each["x"]=x0 data.t.read=r0 t.a=a1 t.b=b0`,
			"what the private state has no more goes, with its resource if that is empty"},
		{"dropped, changed by others", st(9, "t.a=a0", "t.b=b0", "data.t.read=r0", "data.t.kept=k9", `data.t.each["y"]=y9`, "data.t.gone=g0"),
			st(6, "t.a=a1", "t.b=b0", "data.t.read=r0"), "t.a",
			`data.t.each["y"]=y9 data.t.kept=k9 data.t.read=r0 t.a=a1 t.b=b0`,
			"what others changed since the snapshot is left to them"},
		{"count goes to zero", snapshot, st(6, "t.a=a1", "data.t.each=-"), "t.a",
			`data.t.each=- t.a=a1 t.b=b0`, "the resource stays without instances"},
		{"no private state", snapshot, nil, "",
			`data.t.each["x"]=x0 data.t.each["y"]=y0 data.t.gone=g0 data.t.kept=k0 data.t.read=r0 module.m.data.t.in=m0 t.a=a0 t.b=b0`,
			"a state that does not exist dropped nothing"},
		{"nothing written", snapshot, ours, "",
			`data.t.each["x"]=x0 data.t.each["y"]=y1 data.t.gone=g0 data.t.kept=k0 data.t.read=r1 module.m.data.t.in=m1 t.a=a0 t.b=b0`,
			"only data sources and the written addresses are taken from ours"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			merged, err := Merge(snapshot, tt.theirs, tt.ours, strings.Fields(tt.written))
			if err != nil {
				t.Fatal(err)
			}
			if got := show(t, merged); got != tt.want {
				t.Errorf("%s:\ngot  %s\nwant %s", tt.why, got, tt.want)
			}
			var head struct {
				Serial  int
				Outputs map[string]struct{ Value string }
			}
			json.Unmarshal(merged, &head)
			if theirs, _ := Serial(tt.theirs); head.Serial != int(theirs)+1 || head.Outputs["o"].Value != fmt.Sprint("out", theirs) {
				t.Errorf("the rest must be theirs with the next serial: %+v", head)
			}
			// The instance is copied whole, with the mode of its resource.
			var doc struct {
				Resources []struct {
					Mode, Name string
					Instances  []json.RawMessage
				}
			}
			if err := json.Unmarshal(merged, &doc); err != nil {
				t.Fatal(err)
			}
			for _, r := range doc.Resources {
				if data := slices.Contains([]string{"read", "kept", "each", "in", "gone", "theirs", "new", "both", "none"}, r.Name); data != (r.Mode == "data") {
					t.Errorf("%s has the mode %q", r.Name, r.Mode)
				}
			}
		})
	}

	// A data source instance is never a foreign write. A written instance that
	// others changed still is, whatever happened to the data sources.
	theirs := st(9, "t.a=aX", "t.b=b0", "data.t.read=r9", "data.t.kept=k9")
	_, err := Merge(snapshot, theirs, ours, []string{"t.a"})
	var foreign *ForeignWriteError
	if !errors.As(err, &foreign) || !slices.Equal(foreign.Addresses, []string{"t.a"}) {
		t.Errorf("err = %v", err)
	}

	// The first apply ever brings its data sources along.
	merged, err := Merge(nil, nil, st(1, "t.a=a1", "data.t.read=r1"), []string{"t.a"})
	if err != nil || show(t, merged) != "data.t.read=r1 t.a=a1" {
		t.Errorf("%v %s", err, merged)
	}
}

func TestMergeFirstApply(t *testing.T) {
	ours := st(1, "t.a=a1", "t.b=b1")
	merged, err := Merge(nil, nil, ours, []string{"t.a", "t.b"})
	if err != nil {
		t.Fatal(err)
	}
	if got := show(t, merged); got != "t.a=a1 t.b=b1" {
		t.Error(got)
	}
	if serial, _ := Serial(merged); serial != 1 {
		t.Errorf("serial = %d", serial)
	}
	// Another transaction created the state first.
	merged, err = Merge(nil, st(1, "t.x=x1"), ours, []string{"t.a", "t.b"})
	if err != nil || show(t, merged) != "t.a=a1 t.b=b1 t.x=x1" {
		t.Errorf("%v %s", err, merged)
	}
	if _, err := Merge(nil, st(1, "t.a=other"), ours, []string{"t.a"}); err == nil {
		t.Error("two first applies of one address were merged")
	}
}

func TestMergeErrors(t *testing.T) {
	good := st(5, "t.a=a0")
	other := []byte(strings.Replace(string(good), `"lineage":"L"`, `"lineage":"M"`, 1))
	old := []byte(strings.Replace(string(good), `"version":4`, `"version":3`, 1))
	for name, args := range map[string][3][]byte{
		"replaced state": {good, other, good}, "old format": {good, good, old}, "not JSON": {good, []byte("x"), good},
		"nothing at all": {nil, nil, nil},
	} {
		if _, err := Merge(args[0], args[1], args[2], []string{"t.a"}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	for _, tt := range []struct {
		a, b []byte
		want bool
	}{
		{st(1, "t.a=1", "t.b=1"), st(9, "t.a=1", "t.b=2"), true}, {st(1, "t.a=1"), st(1, "t.a=2"), false},
		{st(1, "t.a=1"), st(1, "t.b=1"), false}, {nil, st(1, "t.b=1"), true}, {nil, nil, true},
	} {
		if got, err := Same(tt.a, tt.b, []string{"t.a"}); err != nil || got != tt.want {
			t.Errorf("Same(%s, %s) = %t, %v", tt.a, tt.b, got, err)
		}
	}
	for address, want := range map[string]string{"t.a": "a1", "t.none": "", "t.d": "new"} {
		got, found, err := Attribute(st(1, "t.a=a1", "t.d=new+old"), address, "v")
		if err != nil || got != want || found != (want != "") {
			t.Errorf("Attribute(%s) = %q, %t, %v", address, got, found, err)
		}
	}
	marked := []byte(strings.Replace(string(st(1, "t.a=a1", "t.b=b1")), `"schema_version":0`, `"schema_version":0,"status":"tainted"`, 1))
	for address, want := range map[string]bool{"t.a": true, "t.b": false, "t.none": false} {
		if got, err := Tainted(marked, address); err != nil || got != want {
			t.Errorf("Tainted(%s) = %t, %v", address, got, err)
		}
	}
	addresses, err := Addresses(st(1, `module.m["x"].t.r=1`, "t.c[0]=1", "t.e=-"))
	if err != nil || !slices.Equal(addresses, []string{`module.m["x"].t.r`, "t.c[0]"}) {
		t.Errorf("%q %v", addresses, err)
	}
}

func TestDigests(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	digests := func(data, key []byte, addresses ...string) map[string]string {
		t.Helper()
		got, err := Digests(data, key, addresses)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	state := st(5, "t.a=hunter2", "t.b=b0", `t.c["k"]=c0`, "t.c[0]=c0", "t.dep=new+old", "t.none=-")
	all := []string{"t.a", "t.b", `t.c["k"]`, "t.c[0]", "t.dep", "t.none", "t.missing"}
	got := digests(state, key, all...)

	// The definition, which every version of tfbraid has to agree on: the
	// object as the state has it, without insignificant space, and a line
	// break after each object.
	object := `{"attributes":{"big":9007199254740993,"v":"hunter2"},"schema_version":0}` + "\n"
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(object))
	if want := "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil)); got["t.a"] != want {
		t.Errorf("digest of t.a = %s, want %s", got["t.a"], want)
	}
	seen := map[string]string{}
	for _, address := range all[:5] {
		d := got[address]
		if len(d) != len("hmac-sha256:")+64 || seen[d] != "" {
			t.Errorf("%s: digest %q, the same as for %q", address, d, seen[d])
		}
		seen[d] = address
	}
	if got["t.none"] != "" || got["t.missing"] != "" || len(got) != len(all) {
		t.Errorf("addresses without an object: %q", got)
	}

	// The same objects give the same digests, however the file is laid out
	// and whatever else it holds.
	var indented bytes.Buffer
	if err := json.Indent(&indented, state, " ", "\t"); err != nil {
		t.Fatal(err)
	}
	for name, other := range map[string][]byte{
		"indented": indented.Bytes(),
		"moved on": st(9, "t.new=n", "t.dep=new+old", "t.b=b0", "t.a=hunter2", `t.c["k"]=c0`, "t.c[0]=c0"),
	} {
		if again := digests(other, key, all...); !reflect.DeepEqual(again, got) {
			t.Errorf("%s:\ngot  %v\nwant %v", name, again, got)
		}
	}
	// A digest differs exactly where Same says that the objects differ.
	changed := st(5, "t.a=hunter3", "t.b=b0", `t.c["k"]=c0`, "t.dep=new", "t.none=n")
	after := digests(changed, key, all...)
	for _, address := range all {
		same, err := Same(state, changed, []string{address})
		if err != nil || same != (after[address] == got[address]) {
			t.Errorf("%s: Same = %t (%v), digests %q and %q", address, same, err, got[address], after[address])
		}
	}
	if d := digests(nil, key, "t.a"); d["t.a"] != "" {
		t.Errorf("an empty state has an object: %q", d)
	}

	// No value in the log (DESIGN.md 13.10): the digest does not contain it,
	// and without the key a guess of the value cannot be checked against it.
	if doc, _ := json.Marshal(got); strings.Contains(string(doc), "hunter2") {
		t.Errorf("a value is in the digests: %s", doc)
	}
	otherKey := digests(state, []byte("another key of thirty-two bytes!"), "t.a")
	plain := sha256.Sum256([]byte(object))
	if otherKey["t.a"] == got["t.a"] || strings.HasSuffix(got["t.a"], hex.EncodeToString(plain[:])) {
		t.Error("the digest does not depend on the key")
	}
	for name, key := range map[string][]byte{"nil": nil, "empty": {}} {
		if _, err := Digests(state, key, all); err == nil {
			t.Errorf("%s key: a digest that anyone can compute was made", name)
		}
	}
	if _, err := Digests([]byte(`{"version": 3}`), key, all); err == nil {
		t.Error("a state of another format was accepted")
	}
}

// An engine writes the whole state again when it saves it. An instance that it
// did not touch must keep its digest, however the engine orders its keys.
// The digest of an object without the key of its instance is the same
// wherever the object is: under another key, without one, under another name,
// or in a module.
func TestObjectDigests(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	state := st(5, "t.a=x", "t.b[0]=x", `t.c["k"]=x`, "module.m.t.a=x", "t.other[0]=y", "t.dep=x+old", "t.dep2[1]=x+old", "t.none=-")
	all := []string{"t.a", "t.b[0]", `t.c["k"]`, "module.m.t.a", "t.other[0]", "t.dep", "t.dep2[1]", "t.none", "t.missing"}
	objects, err := ObjectDigests(state, key, all)
	if err != nil {
		t.Fatal(err)
	}
	byAddress, err := Digests(state, key, all)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range all[1:4] {
		if objects[a] != objects["t.a"] || objects[a] == "" {
			t.Errorf("the object at %s has the digest %q, and at t.a %q", a, objects[a], objects["t.a"])
		}
	}
	if objects["t.other[0]"] == objects["t.a"] || objects["t.dep"] == objects["t.a"] || objects["t.dep"] != objects["t.dep2[1]"] {
		t.Errorf("other objects: %v", objects)
	}
	if objects["t.none"] != "" || objects["t.missing"] != "" {
		t.Errorf("no object: %q, %q", objects["t.none"], objects["t.missing"])
	}
	// Without a key there is nothing to leave out, and with one the digest by
	// address is another.
	if objects["t.a"] != byAddress["t.a"] || objects["t.b[0]"] == byAddress["t.b[0]"] || byAddress["t.b[0]"] == byAddress[`t.c["k"]`] {
		t.Errorf("by address: %v", byAddress)
	}
	if _, err := ObjectDigests(state, nil, all); err == nil {
		t.Error("no key")
	}
}

func TestDigestsAreOfTheContent(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	state := func(instance string) []byte {
		return []byte(`{"version":4,"serial":1,"lineage":"l","resources":[{"mode":"managed","type":"t","name":"a","provider":"p","instances":[` + instance + `]}]}`)
	}
	digest := func(instance string) string {
		t.Helper()
		got, err := Digests(state(instance), key, []string{"t.a"})
		if err != nil {
			t.Fatal(err)
		}
		return got["t.a"]
	}
	one := digest(`{"schema_version":0,"attributes":{"id":"1","size":10.50,"tags":{"b":"2","a":"1"}}}`)
	if other := digest(`{ "attributes": {"tags": {"a": "1", "b": "2"}, "size": 10.50, "id": "1"}, "schema_version": 0 }`); other != one {
		t.Error("the order of keys and the space between them changed the digest")
	}
	for name, instance := range map[string]string{
		"a value":             `{"schema_version":0,"attributes":{"id":"2","size":10.50,"tags":{"b":"2","a":"1"}}}`,
		"a number as written": `{"schema_version":0,"attributes":{"id":"1","size":10.5,"tags":{"b":"2","a":"1"}}}`,
		"a key":               `{"schema_version":0,"attributes":{"id":"1","size":10.50,"tags":{"b":"2","c":"1"}}}`,
		"the order of a list": `{"schema_version":0,"attributes":{"id":"1","size":10.50,"tags":{"b":"2","a":"1"}},"dependencies":["x"]}`,
	} {
		if digest(instance) == one {
			t.Errorf("%s changed and the digest did not", name)
		}
	}
}

// Recover takes the written instances from a state that was kept after a
// refused push (DESIGN.md 13.7), and nothing else of it: without their data
// sources, a merge of two states copies no data source instance and drops
// none.
func TestWithout(t *testing.T) {
	all := st(9, "t.a=a0", "t.b[0]=b0", "t.b[1]=b1", "data.t.read=r9")
	for address, want := range map[string]string{
		"t.a":    "data.t.read=r9 t.b[0]=b0 t.b[1]=b1",
		"t.b[0]": "data.t.read=r9 t.a=a0 t.b[1]=b1",
		"t.c":    "data.t.read=r9 t.a=a0 t.b[0]=b0 t.b[1]=b1",
	} {
		less, err := Without(all, address)
		if err != nil {
			t.Fatal(err)
		}
		if got := show(t, less); got != want {
			t.Errorf("without %s: %s, want %s", address, got, want)
		}
	}
	if less, err := Without(nil, "t.a"); err != nil || len(less) != 0 {
		t.Errorf("an empty state: %s, %v", less, err)
	}
}

// The deposed objects of an address are other objects than the current one.
func TestWithoutKeepsDeposedObjects(t *testing.T) {
	const in = `{"version": 4, "serial": 1, "lineage": "l", "outputs": {}, "resources": [
		{"mode": "managed", "type": "t", "name": "a", "provider": "provider[\"x/y/z\"]", "instances": [
			{"index_key": 0, "attributes": {"id": "current"}}, {"index_key": 0, "deposed": "abcd1234", "attributes": {"id": "old"}},
			{"index_key": 1, "attributes": {"id": "other"}}]}]}`
	less, err := Without([]byte(in), "t.a[0]")
	if err != nil {
		t.Fatal(err)
	}
	current, exists, deposed, err := IDs(less, "t.a[0]", "id")
	if err != nil || exists || current != "" || !slices.Equal(deposed, []string{"old"}) {
		t.Errorf("%q, %t, %q, %v", current, exists, deposed, err)
	}
	for text, want := range map[string][]string{in: {"t.a[0]", "t.a[1]"}, string(less): {"t.a[1]"}} {
		if got, err := Current([]byte(text)); err != nil || !slices.Equal(got, want) {
			t.Errorf("current objects at %q, %v, want %q", got, err, want)
		}
	}
	if all, err := Addresses(less); err != nil || !slices.Equal(all, []string{"t.a[0]", "t.a[1]"}) {
		t.Errorf("all addresses: %q, %v", all, err)
	}
}

func TestWithoutData(t *testing.T) {
	theirs := st(9, "t.a=a0", "t.b=b9", "data.t.read=r9", "data.t.theirs=t9", "module.m.data.t.in=m9")
	kept := st(6, "t.a=a1", "t.b=b0", "t.old=o0", "data.t.read=r1", "data.t.new=n1", "data.t.none=-")
	snapshot, err := WithoutData(theirs)
	if err != nil {
		t.Fatal(err)
	}
	ours, err := WithoutData(kept)
	if err != nil {
		t.Fatal(err)
	}
	if got := show(t, ours); got != "t.a=a1 t.b=b0 t.old=o0" {
		t.Errorf("the kept state without its data sources: %s", got)
	}
	// The rest of the file is as it was.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(ours, &fields); err != nil || string(fields["future_field"]) != `"kept"` || string(fields["lineage"]) != `"L"` || string(fields["serial"]) != "6" {
		t.Errorf("fields: %s, %v", ours, err)
	}
	merged, err := Merge(snapshot, theirs, ours, []string{"t.a"})
	if err != nil {
		t.Fatal(err)
	}
	// t.old, which the shared state has no more, comes back as a resource
	// without instances, as in any commit.
	if got, want := show(t, merged), "data.t.read=r9 data.t.theirs=t9 module.m.data.t.in=m9 t.a=a1 t.b=b9 t.old=-"; got != want {
		t.Errorf("merged: %s\n     want %s", got, want)
	}
	// The check against a foreign write is the one of any merge.
	moved := st(10, "t.a=a9", "t.b=b9")
	var foreign *ForeignWriteError
	if _, err := Merge(snapshot, moved, ours, []string{"t.a"}); !errors.As(err, &foreign) || strings.Join(foreign.Addresses, " ") != "t.a" {
		t.Errorf("err = %v", err)
	}

	// No state at all stays that, and what is not a state is an error.
	if got, err := WithoutData(nil); err != nil || got != nil {
		t.Errorf("of no state: %q, %v", got, err)
	}
	if _, err := WithoutData([]byte("{")); err == nil {
		t.Error("of what is no state: no error")
	}
	// The first state ever: the shared state is empty, and the written
	// instances are all that the merge takes.
	first, err := Merge(nil, nil, ours, []string{"t.a"})
	if err != nil {
		t.Fatal(err)
	}
	if got := show(t, first); got != "t.a=a1 t.b=- t.old=-" {
		t.Errorf("into no state: %s", got)
	}
}

// Changed says what a refresh found changed: the objects of an address in two
// states, compared by a rule for their attributes.
func TestChanged(t *testing.T) {
	// nullIsEmpty is the rule of discover.SameButEmpty for flat attributes.
	var nullIsEmpty func(a, b any) bool
	empty := func(v any) bool {
		switch v := v.(type) {
		case nil:
			return true
		case map[string]any:
			return len(v) == 0
		case []any:
			return len(v) == 0
		}
		return false
	}
	nullIsEmpty = func(a, b any) bool {
		x, isMap := a.(map[string]any)
		y, alsoMap := b.(map[string]any)
		if empty(a) && empty(b) {
			return (a == nil || b == nil) || isMap == alsoMap
		}
		if !isMap || !alsoMap {
			return reflect.DeepEqual(a, b)
		}
		if len(x) != len(y) {
			return false
		}
		for k, v := range x {
			if w, ok := y[k]; !ok || !nullIsEmpty(v, w) {
				return false
			}
		}
		return true
	}
	file := func(resources string) []byte {
		return []byte(`{"version": 4, "serial": 3, "lineage": "l", "resources": [` + resources + `]}`)
	}
	res := func(name, instances string) string {
		return `{"mode": "managed", "type": "t", "name": "` + name + `", "provider": "p", "instances": [` + instances + `]}`
	}
	const null = `{"schema_version": 0, "attributes": {"id": "1", "n": 9007199254740993, "tags": null, "tags_all": {}}, "sensitive_attributes": [], "private": "cA==", "dependencies": ["t.x"]}`
	for name, tt := range map[string]struct {
		before, after string
		changed       bool
	}{
		"the same":                     {res("a", null), res("a", null), false},
		"null and an empty map":        {res("a", null), res("a", strings.Replace(null, `"tags": null`, `"tags": {}`, 1)), false},
		"an empty map and null":        {res("a", null), res("a", strings.Replace(null, `"tags_all": {}`, `"tags_all": null`, 1)), false},
		"a tag was set":                {res("a", null), res("a", strings.Replace(null, `"tags": null`, `"tags": {"k": "v"}`, 1)), true},
		"another value beside it":      {res("a", null), res("a", strings.NewReplacer(`"tags": null`, `"tags": {}`, `"id": "1"`, `"id": "2"`).Replace(null)), true},
		"a large number, off by one":   {res("a", null), res("a", strings.Replace(null, "9007199254740993", "9007199254740992", 1)), true},
		"an attribute less":            {res("a", null), res("a", strings.Replace(null, `"tags": null, `, ``, 1)), true},
		"the object is gone":           {res("a", null), ``, true},
		"the resource has no instance": {res("a", null), res("a", ``), true},
		"there was none before":        {``, res("a", null), true},
		"neither state has it":         {res("b", null), res("b", null), true},
		"no attributes":                {res("a", `{"schema_version": 0}`), res("a", `{"schema_version": 0}`), true},
		// What the configuration decides is not the object.
		"other dependencies":    {res("a", null), res("a", strings.Replace(null, `["t.x"]`, `["t.y", "t.x"]`, 1)), false},
		"other sensitive paths": {res("a", null), res("a", strings.Replace(null, `"sensitive_attributes": []`, `"sensitive_attributes": [[{"type": "get_attr", "value": "tags"}]]`, 1)), false},
		"create before destroy": {res("a", null), res("a", strings.Replace(null, `"private"`, `"create_before_destroy": true, "private"`, 1)), false},
		// Everything else is.
		"other private data":     {res("a", null), res("a", strings.Replace(null, `"cA=="`, `"cQ=="`, 1)), true},
		"another schema version": {res("a", null), res("a", strings.Replace(null, `"schema_version": 0`, `"schema_version": 1`, 1)), true},
		"marked as failed":       {res("a", null), res("a", strings.Replace(null, `"private"`, `"status": "tainted", "private"`, 1)), true},
		"another identity":       {res("a", strings.Replace(null, `"private"`, `"identity": {"id": "1"}, "private"`, 1)), res("a", strings.Replace(null, `"private"`, `"identity": {"id": "2"}, "private"`, 1)), true},
		// A deposed object is one more object of the address.
		"a deposed object beside it, the same": {
			res("a", null+`, `+strings.Replace(null, `"private"`, `"deposed": "ab12", "private"`, 1)),
			res("a", strings.Replace(null, `"tags": null`, `"tags": {}`, 1)+`, `+strings.Replace(null, `"private"`, `"deposed": "ab12", "private"`, 1)), false,
		},
		"the deposed object changed": {
			res("a", null+`, `+strings.Replace(null, `"private"`, `"deposed": "ab12", "private"`, 1)),
			res("a", null+`, `+strings.NewReplacer(`"private"`, `"deposed": "ab12", "private"`, `"id": "1"`, `"id": "0"`).Replace(null)), true,
		},
		"the deposed object is gone": {res("a", null+`, `+strings.Replace(null, `"private"`, `"deposed": "ab12", "private"`, 1)), res("a", null), true},
		"a deposed object under another key": {
			res("a", null+`, `+strings.Replace(null, `"private"`, `"deposed": "ab12", "private"`, 1)),
			res("a", null+`, `+strings.Replace(null, `"private"`, `"deposed": "cd34", "private"`, 1)), true,
		},
		"the current object became the deposed one": {res("a", null), res("a", strings.Replace(null, `"private"`, `"deposed": "ab12", "private"`, 1)), true},
		"two objects under one key":                 {res("a", null+`, `+null), res("a", null+`, `+null), true},
		// A value without a fixed type: the state writes its null plainly and
		// anything else as value and type. Nothing is done about it.
		"a null without a type and an empty object": {
			res("a", `{"attributes": {"id": "1", "output": null}}`),
			res("a", `{"attributes": {"id": "1", "output": {"value": {}, "type": ["object", {}]}}}`), true,
		},
		"a null with a type and an empty map": {
			res("a", `{"attributes": {"id": "1", "output": {"value": null, "type": ["map", "string"]}}}`),
			res("a", `{"attributes": {"id": "1", "output": {"value": {}, "type": ["map", "string"]}}}`), false,
		},
		"another type of the same null": {
			res("a", `{"attributes": {"id": "1", "output": {"value": null, "type": ["map", "string"]}}}`),
			res("a", `{"attributes": {"id": "1", "output": {"value": null, "type": ["list", "string"]}}}`), true,
		},
	} {
		got, err := Changed(file(tt.before), file(tt.after), []string{"t.a"}, nullIsEmpty)
		if err != nil || (len(got) == 1) != tt.changed || len(got) > 1 {
			t.Errorf("%s: changed %q, %v; want %v", name, got, err, tt.changed)
		}
	}

	// Several instances of one resource, and a module: each address by itself,
	// in the order asked.
	set := strings.Replace(null, `"tags": null`, `"tags": {"k": "v"}`, 1)
	keyed := func(key, object string) string {
		return strings.Replace(object, `{"schema_version"`, `{"index_key": `+key+`, "schema_version"`, 1)
	}
	module := func(resource string) string {
		return strings.Replace(resource, `{"mode"`, `{"module": "module.m", "mode"`, 1)
	}
	before := file(res("e", keyed(`"x"`, null)+`, `+keyed(`"y"`, null)+`, `+keyed(`0`, null)) + `, ` + module(res("e", null)))
	after := file(res("e", keyed(`"x"`, null)+`, `+keyed(`"y"`, set)+`, `+keyed(`0`, strings.Replace(null, `"tags": null`, `"tags": {}`, 1))) + `, ` + module(res("e", set)))
	got, err := Changed(before, after, []string{"module.m.t.e", `t.e["y"]`, `t.e["x"]`, "t.e[0]", "t.e"}, nullIsEmpty)
	if want := []string{"module.m.t.e", `t.e["y"]`, "t.e"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("changed %q, %v; want %q", got, err, want)
	}
	if _, err := Changed([]byte("{"), after, []string{"t.a"}, nullIsEmpty); err == nil {
		t.Error("a state that cannot be read was compared")
	}
	if got, err := Changed(nil, nil, []string{"t.a"}, nullIsEmpty); err != nil || !slices.Equal(got, []string{"t.a"}) {
		t.Errorf("of two empty states: %q, %v", got, err)
	}
}

func TestProviders(t *testing.T) {
	of, sources, err := Providers([]byte(`{"version": 4, "resources": [
		{"mode": "managed", "type": "p", "name": "a", "provider": "provider[\"registry.terraform.io/hashicorp/random\"]",
			"instances": [{"index_key": 0}, {"index_key": 1}, {"index_key": 1, "deposed": "abcd"}]},
		{"module": "module.a.module.b", "mode": "data", "type": "y", "name": "d", "provider": "module.a.module.b.provider[\"example.invalid/x/y\"].eu",
			"instances": [{}]},
		{"module": "module.m[\"k\"]", "mode": "managed", "type": "p", "name": "b", "provider": "module.m.provider[\"registry.terraform.io/hashicorp/random\"].other", "instances": [{}]},
		{"mode": "managed", "type": "each", "name": "f", "instances": [
			{"index_key": "x", "provider": "provider[\"example.invalid/x/each\"].all[\"x\"]"}]},
		{"mode": "managed", "type": "each", "name": "g", "provider": "provider[\"example.invalid/x/each\"].all", "instances": [
			{"index_key": "x", "provider": "provider[\"example.invalid/x/other\"].all[\"x\"]"}, {"index_key": "y"}]},
		{"mode": "managed", "type": "aws_vpc", "name": "old", "provider": "provider.aws", "instances": [{}]}]}`))
	random := Provider{Source: "registry.terraform.io/hashicorp/random"}
	want := map[string]Provider{
		"p.a[0]": random, "p.a[1]": random, `module.m["k"].p.b`: {Source: random.Source, Alias: "other", Module: "module.m"},
		`each.f["x"]`: {Source: "example.invalid/x/each", Alias: "all", Key: `["x"]`},
		`each.g["x"]`: {Source: "example.invalid/x/other", Alias: "all", Key: `["x"]`}, `each.g["y"]`: {Source: "example.invalid/x/each", Alias: "all"},
	}
	if err != nil || !reflect.DeepEqual(of, want) {
		t.Errorf("%+v, %v; want %+v", of, err, want)
	}
	if want := []string{"example.invalid/x/each", "example.invalid/x/other", "example.invalid/x/y", random.Source}; !reflect.DeepEqual(sources, want) {
		t.Errorf("%q, want %q", sources, want)
	}
	if of, sources, err := Providers(nil); err != nil || len(of)+len(sources) != 0 {
		t.Errorf("no state: %v, %q, %v", of, sources, err)
	}
	if _, _, err := Providers([]byte("{")); err == nil {
		t.Error("a state that is cut off")
	}
}

// The provider that a resource names is that of the engine that wrote an
// instance of it last.
func TestMergeTakesTheProvider(t *testing.T) {
	st := func(provider, x, y string) []byte {
		if provider != "" {
			provider = `"provider": "` + provider + `", `
		}
		return []byte(`{"version": 4, "serial": 1, "lineage": "l", "outputs": {}, "resources": [{"mode": "managed", "type": "t", "name": "r", ` + provider +
			`"instances": [{"index_key": "x", ` + x + `}, {"index_key": "y", ` + y + `}]}]}`)
	}
	for _, tt := range []struct {
		name, theirs, ours, want string
		written                  []string
	}{
		{"one instance", "old", "new", "new", []string{`t.r["x"]`}},
		{"none", "old", "new", "old", nil},
		{"OpenTofu names it at every instance", "old", "", "", []string{`t.r["x"]`, `t.r["y"]`}},
		{"OpenTofu names it at one, and the other needs that of the resource", "old", "", "old", []string{`t.r["x"]`}},
	} {
		snapshot := st(tt.theirs, `"a": 1`, `"a": 1`)
		merged, err := Merge(snapshot, snapshot, st(tt.ours, `"a": 2`, `"a": 2`), tt.written)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Resources []struct{ Provider string }
		}
		if err := json.Unmarshal(merged, &got); err != nil || len(got.Resources) != 1 || got.Resources[0].Provider != tt.want {
			t.Errorf("%s: %+v, %v; want %q", tt.name, got, err, tt.want)
		}
	}
}

// A transaction that gives a resource another provider and changes nothing
// else has that to write, and does not write over a third name.
func TestNameOfAProvider(t *testing.T) {
	// st has the provider of the resource, and one for each instance.
	st := func(resource string, instances ...string) []byte {
		var list []string
		for i, own := range instances {
			if own != "" {
				own = `, "provider": "` + own + `"`
			}
			list = append(list, fmt.Sprintf(`{"index_key": %d, "a": 1%s}`, i, own))
		}
		if resource != "" {
			resource = `"provider": "` + resource + `", `
		}
		return []byte(`{"version": 4, "serial": 1, "lineage": "l", "outputs": {}, "resources": [{"mode": "managed", "type": "t", "name": "r", ` +
			resource + `"instances": [` + strings.Join(list, ", ") + `]}]}`)
	}
	both := []string{"t.r[0]", "t.r[1]"}
	for _, tt := range []struct {
		name                   string
		snapshot, theirs, ours []byte
		written                []string
		same, foreign          bool
	}{
		{"another one", st("old", "", ""), st("old", "", ""), st("new", "", ""), both, false, false},
		{"it is there already", st("old", "", ""), st("new", "", ""), st("new", "", ""), both, true, false},
		{"nothing of it is written", st("old", "", ""), st("old", "", ""), st("new", "", ""), nil, true, false},
		{"a third one", st("old", "", ""), st("third", "", ""), st("new", "", ""), both, false, true},
		{"a third one, and ours is the old one", st("old", "", ""), st("third", "", ""), st("old", "", ""), both, false, false},
		{"at each instance", st("old", "", ""), st("old", "", ""), st("", "x", "y"), both, false, false},
		{"at each instance, and a third one", st("old", "", ""), st("third", "", ""), st("", "x", "y"), both, false, true},
		{"at each instance, and a third one there", st("", "x", "y"), st("", "x", "z"), st("new", "", ""), both, false, true},
		{"the other instance needs that of the resource", st("old", "", ""), st("old", "x", ""), st("", "x", "old"), both[:1], true, false},
	} {
		if same, err := Same(tt.theirs, tt.ours, tt.written); err != nil || same != tt.same {
			t.Errorf("%s: same %t, %v", tt.name, same, err)
		}
		merged, err := Merge(tt.snapshot, tt.theirs, tt.ours, tt.written)
		var foreign *ForeignWriteError
		if errors.As(err, &foreign) != tt.foreign || err != nil && !tt.foreign {
			t.Errorf("%s: %v", tt.name, err)
		}
		if err == nil {
			if same, err := Same(merged, tt.ours, tt.written); err != nil || !same {
				t.Errorf("%s: the merge is not what was asked for, %v: %s", tt.name, err, merged)
			}
		}
	}
	for _, name := range []string{`provider["h/n/t"]`, `module.a.provider["h/n/t"].eu`, `provider["h/n/t"].all["a.b"]`} {
		of, _, err := Providers(st(strings.ReplaceAll(name, `"`, `\"`), ""))
		if err != nil || of["t.r[0]"].String() != name {
			t.Errorf("%s: %s, %v", name, of["t.r[0]"], err)
		}
	}
}
