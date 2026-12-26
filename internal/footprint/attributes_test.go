package footprint

import "testing"

// The key of the attributes has to be one that the grammar of every release
// has, whatever a directory is called, and it goes by the whole path.
func TestAttributes(t *testing.T) {
	names := []string{"", "a", "a/b", "a b/[x]/c.d", `it's "q" \\`, "a#b", "a[b", "..x", "line\nbreak"}
	for i, name := range names {
		wrote, err := New([]Claim{{Key: Attributes(name), Mode: Write}})
		if err != nil {
			t.Errorf("%q: %v", name, err)
			continue
		}
		for j, other := range append(names, "all") {
			key := Attributes(other)
			if j == len(names) {
				key = AllAttributes
			}
			read, err := New([]Claim{{Key: key, Mode: Read}, {Key: File(""), Mode: Write}, {Key: Symbol("", "local.attributes"), Mode: Write}})
			if err != nil {
				t.Fatal(err)
			}
			if got, want := len(Conflicts(read, wrote)) > 0, i == j || j == len(names); got != want {
				t.Errorf("%q and %q: conflict %v, want %v", name, other, got, want)
			}
		}
	}
	if got := Attributes("a/b"); got != `cfg:attributes["a/b"]` {
		t.Errorf("%s", got)
	}
}
