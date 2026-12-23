package footprint

import (
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
)

func mustNew(t testing.TB, claims ...Claim) *Footprint {
	t.Helper()
	f, err := New(claims)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func r(k Key) Claim                    { return Claim{Key: k, Mode: Read} }
func c(k Key) Claim                    { return Claim{Key: k, Mode: Change} }
func w(k Key, changed ...string) Claim { return Claim{Key: k, Mode: Write, Changed: changed} }

func TestConflicts(t *testing.T) {
	const sg = "aws"
	tests := []struct {
		name string
		a, b Claim
		want Code // empty: no conflict
	}{
		{"different resources", w(Addr("aws_x.a")), w(Addr("aws_x.b")), ""},
		{"same resource", w(Addr("aws_x.a")), w(Addr("aws_x.a")), WriteWrite},
		{"same resource, different attributes", w(Addr("aws_x.a"), "tags"), w(Addr("aws_x.a"), "size"), WriteWrite},
		{"shared name prefix is not containment", w(Addr("aws_x.a")), w(Addr("aws_x.ab")), ""},
		{"different instances", w(Addr("aws_x.a[0]")), w(Addr("aws_x.a[1]")), ""},
		{"number and string index differ", w(Addr("aws_x.a[0]")), w(Addr(`aws_x.a["0"]`)), ""},
		{"block contains instance", w(Addr("aws_x.a")), w(Addr("aws_x.a[1]")), WriteWrite},
		{"module contains resource", w(Addr("module.m")), w(Addr(`module.m["k"].aws_x.a`)), WriteWrite},
		{"other module", w(Addr("module.m")), w(Addr("module.n.aws_x.a")), ""},
		{"managed and data differ", w(Addr("aws_x.a")), r(Addr("data.aws_x.a")), ""},
		{"quoted index with dots", w(Addr(`aws_x.a["p.q"]`)), w(Addr(`aws_x.a["p"]`)), ""},
		{"quoted index with special characters", w(Addr(`aws_x.a["#]\"."]`)), r(AddrAttr(`aws_x.a["#]\"."]`, "id")), ReadWrite},

		{"read of a changed attribute", w(Addr("aws_x.a"), "tags"), r(AddrAttr("aws_x.a", "tags")), ReadWrite},
		{"read of an unchanged attribute", w(Addr("aws_x.a"), "tags"), r(AddrAttr("aws_x.a", "id")), ""},
		{"read below a changed attribute", w(Addr("aws_x.a"), "tags"), r(AddrAttr("aws_x.a", "tags.Name")), ReadWrite},
		{"read above a changed attribute", w(Addr("aws_x.a"), "rule[0].port"), r(AddrAttr("aws_x.a", "rule")), ReadWrite},
		{"read of the whole resource", w(Addr("aws_x.a"), "tags"), r(Addr("aws_x.a")), ReadWrite},
		{"write with unknown extent", w(Addr("aws_x.a")), r(AddrAttr("aws_x.a", "id")), ReadWrite},
		{"splat read of a new instance", w(Addr("aws_x.a[3]")), r(AddrAttr("aws_x.a", "id")), ReadWrite},
		{"two reads", r(Addr("aws_x.a")), r(Addr("aws_x.a")), ""},

		{"symbol", w(Symbol("", "local.l")), r(Symbol("", "local.l")), ConfigSymbol},
		{"same symbol name in another module", w(Symbol("", "local.l")), r(Symbol("module.m", "local.l")), ""},
		{"file", w(File("a/b.tpl")), r(File("a/b.tpl")), ConfigSymbol},
		{"shared file name prefix is not containment", w(File("a")), r(File("a.b")), ""},
		{"directory contains file", r(File("a")), w(File("a/b.tpl")), ConfigSymbol},
		{"other directory", r(File("a/c")), w(File("a/b.tpl")), ""},
		{"every file", r(File("")), w(File("a/b.tpl")), ConfigSymbol},
		{"every file is not every symbol", r(File("")), w(Symbol("", "local.l")), ""},

		{"commuting changes of one real object", c(Real(sg, "sg", "1")), c(Real(sg, "sg", "1")), ""},
		{"exclusive write against a commuting change", w(Real(sg, "sg", "1")), c(Real(sg, "sg", "1")), RealResource},
		{"read beside a commuting change", r(Real(sg, "sg", "1")), c(Real(sg, "sg", "1")), ""},
		{"other real object", w(Real(sg, "sg", "1")), w(Real(sg, "sg", "2")), ""},
		{"real IDs have no containment", w(Real(sg, "role", "path")), w(Real(sg, "role", "path/name")), ""},
		{"namespaces are separate", w(Addr("aws_x.a")), w(Symbol("", "aws_x.a")), ""},

		{"exclusive against address", w(All), r(AddrAttr("aws_x.a", "id")), ExclusiveChange},
		{"exclusive against real object", w(All), c(Real(sg, "sg", "1")), ExclusiveChange},
		{"exclusive against exclusive", w(All), w(All), ExclusiveChange},

		{"two opaque effects", w(Opaque), w(Opaque), OpaqueEffect},
		{"opaque effect against address", w(Opaque), w(Addr("aws_x.a")), ""},
		{"opaque effect against a read", w(Opaque), r(AddrAttr("aws_x.a", "id")), ""},
		{"opaque effect against symbol", w(Opaque), w(Symbol("", "local.l")), ""},
		{"opaque effect against real object", w(Opaque), w(Real(sg, "sg", "1")), ""},
		{"opaque effect against a real object named like it", w(Opaque), w(Real("opaque", "opaque", "opaque")), ""},
		{"opaque effect against exclusive", w(Opaque), w(All), ExclusiveChange},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, b := mustNew(t, tt.a), mustNew(t, tt.b)
			for _, dir := range []struct {
				name         string
				mine, theirs *Footprint
			}{{"a-b", a, b}, {"b-a", b, a}} {
				var got Code
				if cs := Conflicts(dir.mine, dir.theirs); len(cs) > 0 {
					got = cs[0].Code
				}
				if got != tt.want {
					t.Errorf("%s: got %q, want %q", dir.name, got, tt.want)
				}
			}
		})
	}
}

func TestNewRejectsInvalidClaims(t *testing.T) {
	for _, claim := range []Claim{
		{Key: "", Mode: Read},
		{Key: "aws_x.a", Mode: Read},
		{Key: "other:x", Mode: Read},
		{Key: "addr:", Mode: Read},
		{Key: "addr:aws_x.", Mode: Read},
		{Key: "addr:.a", Mode: Read},
		{Key: "addr:aws_x.a[", Mode: Read},
		{Key: "addr:aws_x.a[]", Mode: Read},
		{Key: `addr:aws_x.a["x]`, Mode: Read},
		{Key: "addr:aws_x.a[0]b", Mode: Read},
		{Key: "addr:aws_x.a#", Mode: Read},
		{Key: "addr:aws_x.a#b#c", Mode: Read},
		{Key: "cfg:local.a#b", Mode: Read},
		{Key: "addr:aws_x.a", Mode: ""},
		{Key: "addr:aws_x.a#id", Mode: Write},
		{Key: "addr:aws_x.a", Mode: Read, Changed: []string{"id"}},
		{Key: "cfg:local.a", Mode: Write, Changed: []string{"id"}},
		{Key: "addr:aws_x.a", Mode: Write, Changed: []string{""}},
		{Key: "addr:aws_x.a", Mode: Write, Changed: []string{"a#b"}},
	} {
		if _, err := New([]Claim{claim}); err == nil {
			t.Errorf("New(%+v) succeeded, want an error", claim)
		}
	}
}

// The three parts of a real key can always be told apart, and nothing in a
// key breaks a line of a report.
func TestRealKey(t *testing.T) {
	for _, tt := range []struct {
		scope, typ, id string
		want           Key
	}{
		{"aws", "aws_security_group", "sg-0abc", "real:aws/aws_security_group/sg-0abc"},
		{"aws", "aws_iam_role", "arn:aws:iam::1234:role/path/name", "real:aws/aws_iam_role/arn:aws:iam::1234:role/path/name"},
		{"aws", "aws_s3_object", "100% of/it", "real:aws/aws_s3_object/100% of/it"},
		{"a/b", "c", "1", "real:a%2Fb/c/1"},
		{"a", "b/c", "1", "real:a/b%2Fc/1"},
		{"a%2Fb", "c", "1", "real:a%252Fb/c/1"},
		{"aws", "t", "line\nbreak\x00\x7f\u0085", "real:aws/t/line%0Abreak%00%7F%C2%85"},
	} {
		got := Real(tt.scope, tt.typ, tt.id)
		if got != tt.want {
			t.Errorf("Real(%q, %q, %q) = %q, want %q", tt.scope, tt.typ, tt.id, got, tt.want)
		}
		if _, err := New([]Claim{w(got)}); err != nil {
			t.Error(err)
		}
		if got == Opaque {
			t.Errorf("Real(%q, %q, %q) is the opaque key", tt.scope, tt.typ, tt.id)
		}
	}
}

// The index must find exactly the pairs that a pairwise comparison finds.
func TestIndexMatchesPairwiseComparison(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 1))
	keys := []Key{
		All, Addr("module.m"), Addr("module.m[0]"), Addr("module.m[0].aws_x.a"), Addr("module.m.aws_x.a"),
		Addr("aws_x.a"), Addr("aws_x.a[0]"), Addr("aws_x.a[1]"), Addr("aws_x.b"),
		Symbol("", "local.l"), Symbol("module.m", "local.l"), File("f"), Real("p", "t", "1"), Real("p", "t", "2"),
		Opaque,
	}
	attrs := []string{"id", "tags", "tags.Name"}
	random := func() []Claim {
		var claims []Claim
		for range rng.IntN(6) {
			k := keys[rng.IntN(len(keys))]
			isAddr := k != All && k[:5] == "addr:"
			switch {
			case isAddr && rng.IntN(3) == 0:
				claims = append(claims, r(k+Key("#"+attrs[rng.IntN(len(attrs))])))
			case isAddr && rng.IntN(3) == 0:
				claims = append(claims, w(k, attrs[rng.IntN(len(attrs))]))
			default:
				claims = append(claims, Claim{Key: k, Mode: []Mode{Read, Change, Write}[rng.IntN(3)]})
			}
		}
		return claims
	}
	found, opaque := 0, 0
	for range 20_000 {
		a, b := mustNew(t, random()...), mustNew(t, random()...)
		var want, got []string
		for _, x := range a.claims {
			for _, y := range b.claims {
				if conflict(x, y) {
					want = append(want, string(x.Key)+string(x.Mode)+string(y.Key)+string(y.Mode))
				}
			}
		}
		for _, cf := range Conflicts(a, b) {
			got = append(got, string(cf.Mine.Key)+string(cf.Mine.Mode)+string(cf.Theirs.Key)+string(cf.Theirs.Mode))
			// The opaque domain conflicts with itself and with the whole
			// state, and with nothing else.
			both := cf.Mine.Key == Opaque && cf.Theirs.Key == Opaque
			if either := cf.Mine.Key == Opaque || cf.Theirs.Key == Opaque; either && !both && cf.Code != ExclusiveChange ||
				both != (cf.Code == OpaqueEffect) {
				t.Fatalf("%s for %s and %s", cf.Code, cf.Mine.Key, cf.Theirs.Key)
			}
			if both {
				opaque++
			}
		}
		slices.Sort(want)
		slices.Sort(got)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("index found %v, pairwise %v", got, want)
		}
		found += len(want)
		if (len(Conflicts(b, a)) == 0) != (len(got) == 0) {
			t.Fatal("conflict is not symmetric")
		}
	}
	if found == 0 || opaque == 0 {
		t.Fatalf("the test generated %d conflicts, %d of them between opaque effects", found, opaque)
	}
}

func BenchmarkConflicts(b *testing.B) {
	build := func(module string) *Footprint {
		var claims []Claim
		for i := range 2000 {
			addr := module + ".aws_x.r" + string(rune('a'+i%26)) + "[" + string(rune('0'+i%10)) + "]"
			claims = append(claims, w(Addr(addr)), r(AddrAttr(addr, "id")))
		}
		return mustNew(b, claims...)
	}
	x, y := build("module.a"), build("module.b")
	for b.Loop() {
		if len(Conflicts(x, y)) != 0 {
			b.Fatal("unexpected conflict")
		}
	}
}
