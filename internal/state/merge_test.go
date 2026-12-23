package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// st builds a state from "address=value" pairs. A value of "-" gives a
// resource without instances; "a+b" a current object and a deposed one.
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
		var key any
		if name, index, ok := strings.Cut(rest, "["); ok {
			rest = name
			json.Unmarshal([]byte(strings.TrimSuffix(index, "]")), &key)
		}
		r.Type, r.Name, _ = strings.Cut(rest, ".")
		if i := slices.IndexFunc(resources, func(x *res) bool { return x.Module == r.Module && x.Name == r.Name }); i >= 0 {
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
