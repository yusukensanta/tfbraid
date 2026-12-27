package s3

import (
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord/object"
)

// A condition that is empty by mistake is never a write without one.
func TestNoWriteWithoutACondition(t *testing.T) {
	f, client := newFake(t)
	p := place{client, "bucket", prefix + "/"}
	for name, when := range map[string]object.Condition{"none": {}, "two": {Absent: true, Version: `"a"`}, "one, and always": {Version: `"a"`, Always: true}} {
		if err := p.Put(ctx, "a.json", []byte("{}"), when); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
	if n := f.count(""); n != 0 {
		t.Errorf("%d writes", n)
	}
	if err := p.Put(ctx, "a.json", []byte("{}"), object.Condition{Always: true}); err != nil {
		t.Error(err)
	}
}
