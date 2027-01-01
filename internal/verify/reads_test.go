package verify

import (
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// A read that the proxy saw and a write of the same object make one key, or
// nothing conflicts.
func TestReadMeetsWrite(t *testing.T) {
	p, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	const aws = "registry.opentofu.org/hashicorp/aws"
	read := func(typ, id string, name bool) []footprint.Claim { return p.Read("aws", typ, id, name, "X") }
	object := p.ReadTogether("aws", "aws_s3_object", []string{"bucket", "key"}, []string{"logs", "a/b,c"}, "S3")
	for what, c := range map[string]struct {
		typ           string
		before, after map[string]any
		reads         []footprint.Claim
		meet          bool
	}{
		"an update of a role, read by its name": {"aws_iam_role", map[string]any{"id": "App", "name": "App"}, map[string]any{"id": "App", "name": "App"}, read("aws_iam_role", "App", true), true},
		"a role read in other letters":          {"aws_iam_role", map[string]any{"id": "App", "name": "App"}, nil, read("aws_iam_role", "app", true), true},
		"the creation of a role":                {"aws_iam_role", nil, map[string]any{"name": "app"}, read("aws_iam_role", "app", true), true},
		"the creation of a bucket":              {"aws_s3_bucket", nil, map[string]any{"bucket": "logs"}, read("aws_s3_bucket", "logs", true), true},
		"a group by its ID":                     {"aws_security_group", map[string]any{"id": "sg-1", "name": "web", "vpc_id": "vpc-1"}, nil, read("aws_security_group", "sg-1", false), true},
		"an object of a bucket":                 {"aws_s3_object", nil, map[string]any{"bucket": "logs", "key": "a/b,c"}, object, true},
		"another role":                          {"aws_iam_role", map[string]any{"id": "other", "name": "other"}, nil, read("aws_iam_role", "app", true), false},
		// A child that is added to a parent commutes with a reading of it.
		"a rule added to a group": {"aws_vpc_security_group_ingress_rule", nil, map[string]any{"security_group_id": "sg-1"}, read("aws_security_group", "sg-1", false), false},
	} {
		writes, whole := p.Keys(Change{Address: c.typ + ".x", Type: c.typ, Provider: aws, Before: anyOrNil(c.before), After: anyOrNil(c.after), AfterUnknown: map[string]any{}})
		if whole != "" {
			t.Fatalf("%s: %s", what, whole)
		}
		mine, err := footprint.New(c.reads)
		if err != nil {
			t.Fatal(err)
		}
		theirs, err := footprint.New(writes)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(footprint.Conflicts(mine, theirs)) > 0; got != c.meet {
			t.Errorf("%s: meet %t; read %v, written %v", what, got, c.reads, writes)
		}
		for _, r := range c.reads {
			if r.Mode != footprint.Read || !strings.HasPrefix(r.Reason, ObservedRead+": ") || r.Addresses != nil {
				t.Errorf("%s: claim %+v", what, r)
			}
		}
	}
}

func anyOrNil(m map[string]any) any {
	if m == nil {
		return nil
	}
	return m
}

// The ID of an object that was seen being read comes from a request, which
// does not say whether the value is sensitive, so it is not written out.
func TestShownRead(t *testing.T) {
	p, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	s := Shown{Policy: p, Secret: []byte("k")}
	key := footprint.Real("aws", "aws_iam_role", "the-value")
	if got := s.Claim(key, "natural key of aws_iam_role.x"); got != string(key) {
		t.Errorf("a write: %s", got)
	}
	for _, shown := range []Shown{s, {Policy: p}} {
		if got := shown.Claim(key, ObservedRead+": IAM"); strings.Contains(got, "the-value") || !strings.HasPrefix(got, "real:aws/aws_iam_role/") {
			t.Errorf("a read: %s", got)
		}
	}
}

// A type to which a policy gives no single name gets no key of an empty type.
func TestReadOfATypeWithoutOneName(t *testing.T) {
	builtin, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	// aws_alb is another name for aws_lb, so a type that is another name for
	// it has a chain, which only the two files together show.
	repository, err := Parse([]byte("version: 1\nrules:\n  - type: aws_iam_role\n    same_as: aws_alb\n"))
	if err != nil {
		t.Fatal(err)
	}
	p := Merge(builtin, repository)
	if _, ok := p.Kind("aws_iam_role"); ok {
		t.Fatal("the type has one name")
	}
	if claims := p.Read("aws", "aws_iam_role", "app", true, "IAM"); len(claims) != 0 {
		t.Errorf("claims %v", claims)
	}
	if claims := p.ReadTogether("aws", "aws_iam_role", []string{"a", "b"}, []string{"1", "2"}, "IAM"); len(claims) != 0 {
		t.Errorf("claims %v", claims)
	}
}
