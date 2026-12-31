package verify

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

type object = map[string]any

const awsProvider = "registry.terraform.io/hashicorp/aws"

// testPolicy has a rule for every form that a key can come from.
const testPolicy = `
version: 1
rules:
  - type: aws_rule
    touches:
      - { attribute: group_id, as: aws_group, mode: c }
  - type: aws_instance
    touches:
      - { attribute: group_ids, as: aws_group, mode: c }
      - { attribute: net.0.subnet_id, as: aws_subnet, mode: r }
  - type: aws_record
    touches:
      - { attribute: zone_id, as: aws_zone, mode: c }
      - { attributes: [zone_id, name, kind], as: aws_record_name, mode: w }
  - type: aws_role
    natural_key: [name]
  - type: aws_object
    natural_key: [bucket, key]
  - type: aws_one
    touches:
      - { attributes: [group_id], as: aws_group, mode: c }
  - type: aws_alias
    touches:
      - { attribute: id, as: aws_group, mode: w }
`

// claimed lists the claims of a write as "mode key", sorted.
func claimed(t *testing.T, c Change) []string {
	t.Helper()
	claims, exclusive := mustParse(t, testPolicy).Keys(c)
	if exclusive != "" {
		t.Fatalf("exclusive: %s", exclusive)
	}
	if _, err := footprint.New(claims); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, claim := range claims {
		if claim.Reason == "" || !strings.Contains(claim.Reason, c.Address) {
			t.Errorf("the reason of %s does not name the address: %q", claim.Key, claim.Reason)
		}
		// The report of a conflict names the write behind a key.
		if !slices.Equal(claim.Addresses, []string{c.Address}) {
			t.Errorf("%s is the claim of %q, want of %s", claim.Key, claim.Addresses, c.Address)
		}
		out = append(out, string(claim.Mode)+" "+string(claim.Key))
	}
	slices.Sort(out)
	return out
}

func wantClaims(t *testing.T, c Change, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := claimed(t, c); !slices.Equal(got, want) {
		t.Errorf("claims = %q\n    want   %q", got, want)
	}
}

func TestScope(t *testing.T) {
	for provider, want := range map[string]string{
		"registry.terraform.io/hashicorp/aws": "aws",
		"registry.opentofu.org/hashicorp/aws": "aws", // the same object under both engines
		"registry.example.com/acme/aws":       "aws",
		"terraform.io/builtin/terraform":      "terraform",
		"aws":                                 "aws",
		"":                                    "",
	} {
		if got := Scope(provider); got != want {
			t.Errorf("Scope(%q) = %q, want %q", provider, got, want)
		}
	}
	// A plan without a provider cannot say where an ID is unique.
	if _, exclusive := (*Policy)(nil).Keys(Change{Address: "aws_x.a", Type: "aws_x", After: object{"id": "1"}}); exclusive == "" {
		t.Error("a write without a provider got keys")
	}
}

// The object itself, by ID and by ARN, before and after the change.
func TestKeysOfTheObjectItself(t *testing.T) {
	const arn = "arn:aws:iam::123456789012:role/app/deploy"
	change := func(before, after, unknown object) Change {
		c := Change{Address: "aws_x.a", Type: "aws_x", Provider: awsProvider}
		if before != nil {
			c.Before = before
		}
		if after != nil {
			c.After, c.AfterUnknown = after, unknown
		}
		return c
	}
	t.Run("update", func(t *testing.T) {
		both := object{"id": "x-1", "arn": arn, "name": "n"}
		wantClaims(t, change(both, both, object{}), "w real:aws/aws_x/x-1", "w real:aws/aws_x/"+arn)
	})
	t.Run("a type without an ARN", func(t *testing.T) {
		wantClaims(t, change(object{"id": "x-1"}, object{"id": "x-1"}, object{}), "w real:aws/aws_x/x-1")
	})
	t.Run("create: the apply gives the ID", func(t *testing.T) {
		wantClaims(t, change(nil, object{"name": "n"}, object{"id": true, "arn": true}))
	})
	t.Run("delete: the ID before", func(t *testing.T) {
		wantClaims(t, change(object{"id": "x-1", "arn": arn}, nil, nil), "w real:aws/aws_x/x-1", "w real:aws/aws_x/"+arn)
	})
	t.Run("replace: the old ID, and the new one is not known", func(t *testing.T) {
		wantClaims(t, change(object{"id": "x-1"}, object{}, object{"id": true}), "w real:aws/aws_x/x-1")
	})
	t.Run("an ID that changes: both", func(t *testing.T) {
		wantClaims(t, change(object{"id": "old", "arn": arn}, object{"id": "new", "arn": arn}, object{}),
			"w real:aws/aws_x/old", "w real:aws/aws_x/new", "w real:aws/aws_x/"+arn)
	})
	t.Run("empty and null", func(t *testing.T) {
		wantClaims(t, change(object{"id": "", "arn": nil}, object{"id": "", "arn": nil}, object{}))
	})
	t.Run("a number", func(t *testing.T) {
		// It reads like the string that a reference to it holds.
		wantClaims(t, change(object{"id": json.Number("4.2e1")}, object{"id": float64(42)}, object{}), "w real:aws/aws_x/42")
	})
	t.Run("an ID that is no value", func(t *testing.T) {
		wantClaims(t, change(object{"id": []any{"a"}, "arn": object{"a": "b"}}, nil, nil))
	})
	t.Run("no rule and no policy", func(t *testing.T) {
		claims, exclusive := (*Policy)(nil).Keys(change(object{"id": "x-1"}, nil, nil))
		if exclusive != "" || len(claims) != 1 || claims[0].Key != "real:aws/aws_x/x-1" || claims[0].Mode != footprint.Write {
			t.Errorf("%+v, %q", claims, exclusive)
		}
	})
}

func rule(after, unknown object) Change {
	return Change{Address: "aws_rule.r", Type: "aws_rule", Provider: awsProvider, After: after, AfterUnknown: unknown}
}

func TestKeysOfParents(t *testing.T) {
	t.Run("the parent, in the mode of the rule", func(t *testing.T) {
		wantClaims(t, rule(object{"group_id": "sg-1"}, object{"id": true}), "c real:aws/aws_group/sg-1")
	})
	t.Run("meets the key of the parent itself", func(t *testing.T) {
		group := Change{Address: "aws_group.g", Type: "aws_group", Provider: awsProvider, Before: object{"id": "sg-1"}, After: object{"id": "sg-1"}}
		wantClaims(t, group, "w real:aws/aws_group/sg-1")
	})
	t.Run("before and after", func(t *testing.T) {
		c := rule(object{"id": "r-1", "group_id": "sg-2"}, object{})
		c.Before = object{"id": "r-1", "group_id": "sg-1"}
		wantClaims(t, c, "w real:aws/aws_rule/r-1", "c real:aws/aws_group/sg-1", "c real:aws/aws_group/sg-2")
	})
	t.Run("delete", func(t *testing.T) {
		c := Change{Address: "aws_rule.r", Type: "aws_rule", Provider: awsProvider, Before: object{"id": "r-1", "group_id": "sg-1"}}
		wantClaims(t, c, "w real:aws/aws_rule/r-1", "c real:aws/aws_group/sg-1")
	})
	t.Run("null and empty name nothing", func(t *testing.T) {
		wantClaims(t, rule(object{"group_id": nil}, object{}))
		wantClaims(t, rule(object{"group_id": ""}, object{}))
	})
	t.Run("one path in attributes is the same as attribute", func(t *testing.T) {
		c := Change{Address: "aws_one.o", Type: "aws_one", Provider: awsProvider, After: object{"group_id": "sg-1"}}
		wantClaims(t, c, "c real:aws/aws_group/sg-1")
	})
	instance := func(after, unknown object) Change {
		return Change{Address: "aws_instance.i", Type: "aws_instance", Provider: awsProvider, After: after, AfterUnknown: unknown}
	}
	t.Run("a list: one key for each element", func(t *testing.T) {
		wantClaims(t, instance(object{"group_ids": []any{"sg-1", "sg-2", "sg-1", nil, ""}, "net": []any{}}, object{}),
			"c real:aws/aws_group/sg-1", "c real:aws/aws_group/sg-2")
	})
	t.Run("an empty list", func(t *testing.T) {
		wantClaims(t, instance(object{"group_ids": []any{}, "net": []any{}}, object{}))
	})
	t.Run("a nested path", func(t *testing.T) {
		wantClaims(t, instance(object{"group_ids": nil, "net": []any{object{"subnet_id": "subnet-1"}}}, object{}), "r real:aws/aws_subnet/subnet-1")
	})
	t.Run("a nested block that is not there", func(t *testing.T) {
		wantClaims(t, instance(object{"group_ids": nil, "net": []any{}}, object{}))
		wantClaims(t, instance(object{"group_ids": nil, "net": nil}, object{}))
	})
}

func TestKeysOfDomainsAndNaturalKeys(t *testing.T) {
	record := func(before, after object) Change {
		c := Change{Address: "aws_record.r", Type: "aws_record", Provider: awsProvider}
		if before != nil {
			c.Before = before
		}
		if after != nil {
			c.After, c.AfterUnknown = after, object{"id": true}
		}
		return c
	}
	t.Run("several attributes name one domain, in the order of the rule", func(t *testing.T) {
		wantClaims(t, record(nil, object{"zone_id": "Z1", "name": "www", "kind": "A"}),
			"c real:aws/aws_zone/Z1", "w real:aws/aws_record_name/zone_id=Z1,name=www,kind=A")
	})
	t.Run("the encoding keeps the parts apart", func(t *testing.T) {
		wantClaims(t, record(nil, object{"zone_id": "Z1", "name": "a,kind=b/c%\n\u0085", "kind": json.Number("1")}),
			"c real:aws/aws_zone/Z1", "w real:aws/aws_record_name/zone_id=Z1,name=a%2Ckind%3Db%2Fc%25%0A%C2%85,kind=1")
		// Without it these two would read the same.
		a := claimed(t, record(nil, object{"zone_id": "Z1", "name": "a,kind=b", "kind": "c"}))
		b := claimed(t, record(nil, object{"zone_id": "Z1", "name": "a", "kind": "b,kind=c"}))
		if len(a) != 2 || len(b) != 2 || slices.Equal(a, b) {
			t.Errorf("different values, one key: %q", a)
		}
	})
	t.Run("a part without a value: the domain does not apply", func(t *testing.T) {
		wantClaims(t, record(nil, object{"zone_id": "Z1", "name": "www", "kind": nil}), "c real:aws/aws_zone/Z1")
		// Null in one plan is an empty string in another.
		wantClaims(t, record(nil, object{"zone_id": "Z1", "name": "www", "kind": ""}), "c real:aws/aws_zone/Z1")
		wantClaims(t, record(nil, object{"zone_id": nil, "name": "", "kind": nil}))
	})
	t.Run("and then no other part matters", func(t *testing.T) {
		unknown := record(nil, object{"zone_id": "Z1", "kind": nil})
		unknown.AfterUnknown = object{"id": true, "name": true}
		wantClaims(t, unknown, "c real:aws/aws_zone/Z1")
		sensitive := record(nil, object{"zone_id": "Z1", "name": "www", "kind": nil})
		sensitive.AfterSensitive = object{"name": true}
		wantClaims(t, sensitive, "c real:aws/aws_zone/Z1")
	})
	t.Run("before and after", func(t *testing.T) {
		wantClaims(t, record(object{"id": "r", "zone_id": "Z1", "name": "old", "kind": "A"}, object{"zone_id": "Z1", "name": "new", "kind": "A"}),
			"w real:aws/aws_record/r", "c real:aws/aws_zone/Z1",
			"w real:aws/aws_record_name/zone_id=Z1,name=old,kind=A", "w real:aws/aws_record_name/zone_id=Z1,name=new,kind=A")
	})

	role := func(before, after object) Change {
		return Change{Address: "aws_role.r", Type: "aws_role", Provider: awsProvider, Before: before, After: after}
	}
	t.Run("natural key of a create", func(t *testing.T) {
		c := role(nil, object{"name": "deploy"})
		c.Before = nil
		wantClaims(t, c, "w real:aws/aws_role/name=deploy")
	})
	t.Run("natural key of an update: it must meet a create of the name", func(t *testing.T) {
		wantClaims(t, role(object{"id": "deploy", "name": "deploy"}, object{"id": "deploy", "name": "deploy"}),
			"w real:aws/aws_role/deploy", "w real:aws/aws_role/name=deploy")
	})
	t.Run("natural key of a delete", func(t *testing.T) {
		c := role(object{"id": "deploy", "name": "deploy"}, nil)
		c.After = nil
		wantClaims(t, c, "w real:aws/aws_role/deploy", "w real:aws/aws_role/name=deploy")
	})
	t.Run("natural key of several attributes", func(t *testing.T) {
		c := Change{Address: "aws_object.o", Type: "aws_object", Provider: awsProvider, After: object{"bucket": "b", "key": "dir/file"}}
		wantClaims(t, c, "w real:aws/aws_object/bucket=b,key=dir%2Ffile")
		c.After = object{"bucket": "b", "key": nil}
		wantClaims(t, c)
	})
	t.Run("a name that the object does not have", func(t *testing.T) {
		c := role(nil, object{"name": nil})
		c.Before = nil
		wantClaims(t, c)
	})
}

// An ID of any length must not end up in every reservation.
func TestKeysOfLongIDs(t *testing.T) {
	long := strings.Repeat("x", maxID+1)
	claims := claimed(t, rule(object{"group_id": long}, object{}))
	if len(claims) != 1 || !strings.HasPrefix(claims[0], "c real:aws/aws_group/sha256:") || len(claims[0]) > 120 {
		t.Errorf("%q", claims)
	}
	if again := claimed(t, rule(object{"group_id": long}, object{})); !slices.Equal(again, claims) {
		t.Errorf("two keys for one ID: %q and %q", claims, again)
	}
	if other := claimed(t, rule(object{"group_id": long + "y"}, object{})); slices.Equal(other, claims) {
		t.Errorf("one key for two IDs: %q", claims)
	}
	if short := claimed(t, rule(object{"group_id": long[:maxID]}, object{})); short[0] != "c real:aws/aws_group/"+long[:maxID] {
		t.Errorf("%q", short)
	}
}

// A value that the plan does not know: no key if only the plan's own creates
// decide it, and the whole state in every other case.
func TestKeysWithUnknownValues(t *testing.T) {
	own := func(attributes ...string) func(string) bool {
		return func(attribute string) bool { return slices.Contains(attributes, attribute) }
	}
	tests := []struct {
		name      string
		change    Change
		own       func(string) bool
		want      []string
		exclusive string // part of the reason; empty: not exclusive
	}{
		{"parent from an own create", rule(object{}, object{"id": true, "group_id": true}), own("group_id"), nil, ""},
		{"parent unknown otherwise", rule(object{}, object{"id": true, "group_id": true}), own(), nil, "aws_rule.r: group_id is not known"},
		{"nobody can tell", rule(object{}, object{"id": true, "group_id": true}), nil, nil, "aws_rule.r: group_id is not known"},
		{
			"the value before is still claimed",
			Change{
				Address: "aws_rule.r", Type: "aws_rule", Provider: awsProvider, Before: object{"id": "r-1", "group_id": "sg-1"},
				After: object{"id": "r-1"}, AfterUnknown: object{"group_id": true},
			},
			own("group_id"), []string{"w real:aws/aws_rule/r-1", "c real:aws/aws_group/sg-1"}, "",
		},
		{
			"a list with one unknown element from an own create",
			Change{
				Address: "aws_instance.i", Type: "aws_instance", Provider: awsProvider,
				After: object{"group_ids": []any{nil, "sg-1"}, "net": []any{}}, AfterUnknown: object{"group_ids": []any{true, false}},
			},
			own("group_ids"), []string{"c real:aws/aws_group/sg-1"}, "",
		},
		{
			"a list with one unknown element otherwise",
			Change{
				Address: "aws_instance.i", Type: "aws_instance", Provider: awsProvider,
				After: object{"group_ids": []any{nil, "sg-1"}, "net": []any{}}, AfterUnknown: object{"group_ids": []any{true, false}},
			},
			own(), nil, "aws_instance.i: group_ids is not known",
		},
		{
			"a nested block that is unknown as a whole",
			Change{
				Address: "aws_instance.i", Type: "aws_instance", Provider: awsProvider,
				After: object{"group_ids": nil}, AfterUnknown: object{"net": true},
			},
			own(), nil, "aws_instance.i: net.0.subnet_id is not known",
		},
		{
			"a nested value that is unknown",
			Change{
				Address: "aws_instance.i", Type: "aws_instance", Provider: awsProvider,
				After: object{"group_ids": nil, "net": []any{object{}}}, AfterUnknown: object{"net": []any{object{"subnet_id": true}}},
			},
			own("net.0.subnet_id"), nil, "",
		},
		{
			"a domain with a part from an own create: nobody else can name it",
			Change{
				Address: "aws_record.r", Type: "aws_record", Provider: awsProvider,
				After: object{"name": "www", "kind": "A"}, AfterUnknown: object{"zone_id": true},
			},
			own("zone_id"), nil, "",
		},
		{
			"a domain with a part that is unknown otherwise",
			Change{
				Address: "aws_record.r", Type: "aws_record", Provider: awsProvider,
				After: object{"zone_id": "Z1", "kind": "A"}, AfterUnknown: object{"name": true},
			},
			own("zone_id"), nil, "aws_record.r: name is not known",
		},
		{
			// A rule that says "this type is another name for that type".
			// A plan cannot tell a create from the adoption of an object
			// that exists, so the ID of a create is unknown like any other.
			"a touch on the ID of the object itself, at a create",
			Change{Address: "aws_alias.a", Type: "aws_alias", Provider: awsProvider, After: object{}, AfterUnknown: object{"id": true}},
			own(), nil, "aws_alias.a: id is not known",
		},
		{
			"a touch on the ID of the object itself, once it exists",
			Change{
				Address: "aws_alias.a", Type: "aws_alias", Provider: awsProvider,
				Before: object{"id": "sg-1"}, After: object{"id": "sg-1"}, AfterUnknown: object{},
			},
			own(), []string{"w real:aws/aws_alias/sg-1", "w real:aws/aws_group/sg-1"}, "",
		},
		{
			"natural key from an own create",
			Change{Address: "aws_role.r", Type: "aws_role", Provider: awsProvider, After: object{}, AfterUnknown: object{"name": true}},
			own("name"), nil, "",
		},
		{
			"natural key that comes from somewhere else",
			Change{Address: "aws_role.r", Type: "aws_role", Provider: awsProvider, After: object{}, AfterUnknown: object{"name": true}},
			own(), nil, "aws_role.r: name is not known",
		},
		{
			"natural key that the provider makes up: it is new, so nobody else has it",
			Change{
				Address: "aws_role.r", Type: "aws_role", Provider: awsProvider, After: object{}, AfterUnknown: object{"name": true},
				Generated: func(attribute string) bool { return attribute == "name" },
			},
			own(), nil, "",
		},
		{
			"a parent that the provider fills in may exist: that it is not set does not help",
			func() Change {
				c := rule(object{}, object{"id": true, "group_id": true})
				c.Generated = func(string) bool { return true }
				return c
			}(),
			own(), nil, "aws_rule.r: group_id is not known",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.change.OwnCreate = tt.own
			claims, exclusive := mustParse(t, testPolicy).Keys(tt.change)
			if tt.exclusive != "" {
				if !strings.Contains(exclusive, tt.exclusive) || claims != nil {
					t.Errorf("exclusive = %q with %d claims, want %q and none", exclusive, len(claims), tt.exclusive)
				}
				return
			}
			tt.change.OwnCreate = tt.own
			wantClaims(t, tt.change, tt.want...)
		})
	}
}

// A sensitive value is never part of a key, and never printed.
func TestKeysWithSensitiveValues(t *testing.T) {
	const secret = "hunter2-secret"
	tests := []struct {
		name   string
		change Change
		want   string
	}{
		{
			"a parent",
			Change{Address: "aws_rule.r", Type: "aws_rule", Provider: awsProvider, After: object{"group_id": secret}, AfterSensitive: object{"group_id": true}},
			"aws_rule.r: group_id is sensitive",
		},
		{
			"a parent, before the change only",
			Change{
				Address: "aws_rule.r", Type: "aws_rule", Provider: awsProvider, Before: object{"group_id": secret}, BeforeSensitive: object{"group_id": true},
				After: object{"group_id": "sg-1"}, AfterSensitive: object{},
			},
			"aws_rule.r: group_id is sensitive",
		},
		{
			"one element of a list",
			Change{
				Address: "aws_instance.i", Type: "aws_instance", Provider: awsProvider,
				After: object{"group_ids": []any{"sg-1", secret}, "net": []any{}}, AfterSensitive: object{"group_ids": []any{false, true}},
			},
			"aws_instance.i: group_ids is sensitive",
		},
		{
			"what holds the value",
			Change{
				Address: "aws_instance.i", Type: "aws_instance", Provider: awsProvider,
				After: object{"group_ids": nil, "net": []any{object{"subnet_id": secret}}}, AfterSensitive: object{"net": true},
			},
			"aws_instance.i: net.0.subnet_id is sensitive",
		},
		{
			"a part of a domain",
			Change{
				Address: "aws_record.r", Type: "aws_record", Provider: awsProvider,
				After: object{"zone_id": "Z1", "name": secret, "kind": "A"}, AfterSensitive: object{"name": true},
			},
			"aws_record.r: name is sensitive",
		},
		{
			"a natural key",
			Change{Address: "aws_role.r", Type: "aws_role", Provider: awsProvider, After: object{"name": secret}, AfterSensitive: object{"name": true}},
			"aws_role.r: name is sensitive",
		},
		{
			"the ID itself",
			Change{Address: "aws_x.a", Type: "aws_x", Provider: awsProvider, Before: object{"id": secret}, BeforeSensitive: object{"id": true}},
			"aws_x.a: id is sensitive",
		},
		{
			"a value that is sensitive and unknown",
			Change{
				Address: "aws_rule.r", Type: "aws_rule", Provider: awsProvider, After: object{},
				AfterUnknown: object{"group_id": true}, AfterSensitive: object{"group_id": true},
				OwnCreate: func(string) bool { return true },
			},
			"aws_rule.r: group_id is sensitive",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claims, exclusive := mustParse(t, testPolicy).Keys(tt.change)
			if !strings.Contains(exclusive, tt.want) || claims != nil {
				t.Errorf("exclusive = %q with %d claims, want %q and none", exclusive, len(claims), tt.want)
			}
			if strings.Contains(exclusive, secret) {
				t.Errorf("the reason holds the value: %q", exclusive)
			}
		})
	}
	t.Run("other sensitive attributes do not matter", func(t *testing.T) {
		c := Change{
			Address: "aws_rule.r", Type: "aws_rule", Provider: awsProvider,
			After: object{"group_id": "sg-1", "password": secret}, AfterSensitive: object{"password": true},
		}
		wantClaims(t, c, "c real:aws/aws_group/sg-1")
	})
}

// What the policy names and the plan does not have that way: a mistyped rule
// must not pass as "no parent".
func TestKeysWithARuleThatDoesNotFit(t *testing.T) {
	tests := []struct {
		name   string
		change Change
		want   string
	}{
		{"no such attribute", rule(object{"group": "sg-1"}, object{}), "aws_rule.r: group_id is named by the policy"},
		{"an object", rule(object{"group_id": object{"a": "sg-1"}}, object{}), "aws_rule.r: group_id is named by the policy"},
		{"a list of lists", rule(object{"group_id": []any{[]any{"sg-1"}}}, object{}), "aws_rule.r: group_id is named by the policy"},
		{
			"a name where the plan has a list",
			Change{Address: "aws_instance.i", Type: "aws_instance", Provider: awsProvider, After: object{"group_ids": nil, "net": []any{[]any{"x"}}}},
			"aws_instance.i: net.0.subnet_id is named by the policy",
		},
		{
			"a path through a value",
			Change{Address: "aws_instance.i", Type: "aws_instance", Provider: awsProvider, After: object{"group_ids": nil, "net": "x"}},
			"aws_instance.i: net.0.subnet_id is named by the policy",
		},
		{
			"a list of lists as a part of a domain",
			Change{Address: "aws_record.r", Type: "aws_record", Provider: awsProvider, After: object{"zone_id": "Z1", "name": []any{[]any{"a"}}, "kind": "A"}},
			"aws_record.r: name is named by the policy with other attributes",
		},
		{
			"a natural key that the type does not have",
			Change{Address: "aws_role.r", Type: "aws_role", Provider: awsProvider, After: object{"title": "x"}},
			"aws_role.r: name is named by the policy",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claims, exclusive := mustParse(t, testPolicy).Keys(tt.change)
			if !strings.Contains(exclusive, tt.want) || claims != nil {
				t.Errorf("exclusive = %q with %d claims, want %q and none", exclusive, len(claims), tt.want)
			}
			// Unfit names the attribute of the reason, by itself.
			_, attribute, _ := strings.Cut(tt.want, ": ")
			attribute, _, _ = strings.Cut(attribute, " ")
			if got := mustParse(t, testPolicy).Unfit(tt.change); !slices.Equal(got, []string{attribute}) {
				t.Errorf("Unfit = %q, want %q", got, attribute)
			}
		})
	}
}

// Unfit tells a rule that does not fit the objects of its type from a value
// that one plan does not show. Only the first is a matter of the rule.
func TestUnfit(t *testing.T) {
	policy := mustParse(t, testPolicy)
	record := func(after object) Change {
		return Change{Address: "aws_record.r", Type: "aws_record", Provider: awsProvider, After: after, AfterUnknown: object{"id": true}}
	}
	for _, tt := range []struct {
		name   string
		change Change
		want   []string
	}{
		{"the rule fits", rule(object{"group_id": "sg-1"}, object{"id": true}), nil},
		{"a parent that is not set", rule(object{"group_id": nil}, object{}), nil},
		{"no rule for the type", Change{Address: "aws_x.a", Type: "aws_x", Provider: awsProvider, After: object{"name": "n"}}, nil},
		{"a value that the plan does not know", rule(object{}, object{"id": true, "group_id": true}), nil},
		{"a value that is sensitive", Change{
			Address: "aws_rule.r", Type: "aws_rule", Provider: awsProvider, After: object{"group_id": "sg-1"}, AfterSensitive: object{"group_id": true},
		}, nil},
		{"a plan without a provider", Change{Address: "aws_rule.r", Type: "aws_rule", After: object{"name": "n"}}, nil},
		{"every part of a domain that is missing, and the parent", record(object{"name": "www"}), []string{"kind", "zone_id"}},
		{"before and after the change: once", Change{
			Address: "aws_rule.r", Type: "aws_rule", Provider: awsProvider, Before: object{"id": "r-1"}, After: object{"id": "r-1"},
		}, []string{"group_id"}},
		{"a delete", Change{Address: "aws_rule.r", Type: "aws_rule", Provider: awsProvider, Before: object{"id": "r-1"}}, []string{"group_id"}},
		{"several entries of a rule", Change{
			Address: "aws_instance.i", Type: "aws_instance", Provider: awsProvider, After: object{"net": "x"},
		}, []string{"group_ids", "net.0.subnet_id"}},
		// What cannot be used and what does not fit, in one write: the
		// reason is the first, and Unfit still names the second.
		{"beside a value that is not known", Change{
			Address: "aws_instance.i", Type: "aws_instance", Provider: awsProvider, After: object{"net": "x"}, AfterUnknown: object{"group_ids": true},
		}, []string{"net.0.subnet_id"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := policy.Unfit(tt.change)
			if !slices.Equal(got, tt.want) {
				t.Errorf("Unfit = %q, want %q", got, tt.want)
			}
			// Whatever is unfit leaves the write without keys.
			if claims, exclusive := policy.Keys(tt.change); len(got) > 0 && (exclusive == "" || claims != nil) {
				t.Errorf("unfit %q, and Keys gives %d claims", got, len(claims))
			}
		})
	}
	if got := (*Policy)(nil).Unfit(rule(object{}, object{})); got != nil {
		t.Errorf("without a policy: %q", got)
	}
}

// The property that everything rests on: two plans that mean one object get
// one key, and the modes decide whether they may run together.
func TestKeysMeet(t *testing.T) {
	policy := mustParse(t, testPolicy)
	keys := func(c Change) *footprint.Footprint {
		claims, exclusive := policy.Keys(c)
		if exclusive != "" {
			t.Fatal(exclusive)
		}
		f, err := footprint.New(claims)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	codes := func(a, b Change) string {
		var out []string
		for _, c := range footprint.Conflicts(keys(a), keys(b)) {
			out = append(out, string(c.Code))
		}
		slices.Sort(out)
		return strings.Join(slices.Compact(out), " ")
	}
	rule1 := Change{Address: "aws_rule.one", Type: "aws_rule", Provider: awsProvider, After: object{"group_id": "sg-1"}}
	// The other plan was made by OpenTofu, in a module.
	rule2 := Change{Address: "module.m.aws_rule.two", Type: "aws_rule", Provider: "registry.opentofu.org/hashicorp/aws", After: object{"group_id": "sg-1"}}
	other := Change{Address: "aws_rule.other", Type: "aws_rule", Provider: awsProvider, After: object{"group_id": "sg-2"}}
	group := Change{Address: "aws_group.g", Type: "aws_group", Provider: awsProvider, Before: object{"id": "sg-1"}, After: object{"id": "sg-1"}}
	if got := codes(rule1, rule2); got != "" {
		t.Errorf("two rules of one group: %q", got)
	}
	for _, r := range []Change{rule1, rule2} {
		if got := codes(r, group); got != "REAL_RESOURCE" {
			t.Errorf("%s and its group: %q", r.Address, got)
		}
	}
	if got := codes(other, group); got != "" {
		t.Errorf("a rule of another group: %q", got)
	}
	create := Change{Address: "aws_role.a", Type: "aws_role", Provider: awsProvider, After: object{"name": "deploy"}, AfterUnknown: object{"id": true}}
	second := Change{Address: "aws_role.b", Type: "aws_role", Provider: awsProvider, After: object{"name": "deploy"}, AfterUnknown: object{"id": true}}
	existing := Change{
		Address: "aws_role.c", Type: "aws_role", Provider: awsProvider,
		Before: object{"id": "deploy", "name": "deploy"}, After: object{"id": "deploy", "name": "deploy"},
	}
	for _, c := range []Change{second, existing} {
		if got := codes(create, c); got != "REAL_RESOURCE" {
			t.Errorf("a create and %s of one name: %q", c.Address, got)
		}
	}
	elsewhere := Change{Address: "aws_role.d", Type: "aws_role", Provider: awsProvider, After: object{"name": "other"}}
	if got := codes(create, elsewhere); got != "" {
		t.Errorf("creates of two names: %q", got)
	}
}

// kindPolicy has two types for one kind of object, and children that name
// that kind by either type.
const kindPolicy = `
version: 1
rules:
  - type: aws_balancer
    natural_key: [name]
  - type: aws_old_balancer
    same_as: aws_balancer
    natural_key: [name]
  - type: aws_listener
    touches:
      - { attribute: balancer, as: aws_balancer, mode: c }
  - type: aws_old_listener
    touches:
      - { attribute: balancer, as: aws_old_balancer, mode: c }
      - { attributes: [balancer, port], as: aws_old_balancer, mode: w }
`

// Two types for one kind of object (`same_as`): both give one key for one
// object, by ID, by ARN, and by its name before it exists, and a create is a
// create like any other. The type that has the field gives the same key under
// its own name as well, for claims from before it had the field.
func TestKeysOfTwoTypesForOneKind(t *testing.T) {
	policy := mustParse(t, kindPolicy)
	const arn = "arn:aws:lb:eu-west-1:123456789012:balancer/app"
	keys := func(t *testing.T, c Change) []string {
		t.Helper()
		claims, exclusive := policy.Keys(c)
		if exclusive != "" {
			t.Fatalf("exclusive: %s", exclusive)
		}
		var out []string
		for _, claim := range claims {
			out = append(out, string(claim.Mode)+" "+string(claim.Key))
		}
		slices.Sort(out)
		return out
	}
	balancer := func(typ string, before, after, unknown object) Change {
		c := Change{Address: typ + ".b", Type: typ, Provider: awsProvider}
		if before != nil {
			c.Before = before
		}
		if after != nil {
			c.After, c.AfterUnknown = after, unknown
		}
		return c
	}
	existing := object{"id": arn, "arn": arn, "name": "app"}
	common := []string{"w real:aws/aws_balancer/" + arn, "w real:aws/aws_balancer/name=app"}
	want := append(slices.Clone(common), "w real:aws/aws_old_balancer/"+arn, "w real:aws/aws_old_balancer/name=app")

	t.Run("an update under either name: the same keys", func(t *testing.T) {
		for typ, want := range map[string][]string{"aws_balancer": common, "aws_old_balancer": want} {
			if got := keys(t, balancer(typ, existing, existing, object{})); !slices.Equal(got, want) {
				t.Errorf("%s: %q, want %q", typ, got, want)
			}
		}
	})
	t.Run("a delete and a replace claim the old object under the one type", func(t *testing.T) {
		if got := keys(t, balancer("aws_old_balancer", existing, nil, nil)); !slices.Equal(got, want) {
			t.Errorf("delete: %q, want %q", got, want)
		}
		got := keys(t, balancer("aws_old_balancer", existing, object{"name": "app"}, object{"id": true, "arn": true}))
		if !slices.Equal(got, want) {
			t.Errorf("replace: %q, want %q", got, want)
		}
	})
	t.Run("a create needs no key for an identity that does not exist yet", func(t *testing.T) {
		// Nobody can tell where the values come from, and nobody has to.
		c := balancer("aws_old_balancer", nil, object{"name": "app"}, object{"id": true, "arn": true})
		c.OwnCreate = func(string) bool { return false }
		if got := keys(t, c); !slices.Equal(got, []string{"w real:aws/aws_balancer/name=app", "w real:aws/aws_old_balancer/name=app"}) {
			t.Errorf("%q", got)
		}
	})
	t.Run("two creates of one name under the two types collide", func(t *testing.T) {
		a := keys(t, balancer("aws_balancer", nil, object{"name": "app"}, object{"id": true, "arn": true}))
		b := keys(t, balancer("aws_old_balancer", nil, object{"name": "app"}, object{"id": true, "arn": true}))
		if len(a) != 1 || !slices.Contains(b, a[0]) {
			t.Errorf("%q and %q", a, b)
		}
	})
	listener := func(typ string) Change {
		return Change{Address: typ + ".l", Type: typ, Provider: awsProvider, After: object{"balancer": arn, "port": json.Number("443")}, AfterUnknown: object{"id": true}}
	}
	t.Run("a child meets the object under either name of either", func(t *testing.T) {
		if got := keys(t, listener("aws_listener")); !slices.Equal(got, []string{"c real:aws/aws_balancer/" + arn}) {
			t.Errorf("%q", got)
		}
		// `as` names the other type: the key is made under the one type all
		// the same, and so is the domain that is named like it.
		got := keys(t, listener("aws_old_listener"))
		if !slices.Equal(got, []string{
			"c real:aws/aws_balancer/" + arn, "c real:aws/aws_old_balancer/" + arn,
			"w real:aws/aws_balancer/balancer=" + encode(arn) + ",port=443", "w real:aws/aws_old_balancer/balancer=" + encode(arn) + ",port=443",
		}) {
			t.Errorf("%q", got)
		}
		for _, child := range []string{"aws_listener", "aws_old_listener"} {
			for _, parent := range []string{"aws_balancer", "aws_old_balancer"} {
				mine, err := footprint.New(mustClaims(t, policy, listener(child)))
				if err != nil {
					t.Fatal(err)
				}
				theirs, err := footprint.New(mustClaims(t, policy, balancer(parent, existing, existing, object{})))
				if err != nil {
					t.Fatal(err)
				}
				want := 1
				if child == "aws_old_listener" && parent == "aws_old_balancer" {
					want = 2 // under their own name as well
				}
				if cs := footprint.Conflicts(mine, theirs); len(cs) != want || cs[0].Code != footprint.RealResource {
					t.Errorf("%s and an update of its %s: %+v", child, parent, cs)
				}
			}
		}
	})
	t.Run("a claim from before the rule had same_as is met", func(t *testing.T) {
		before := mustParse(t, strings.Replace(kindPolicy, "    same_as: aws_balancer\n", "", 1))
		for _, c := range []Change{balancer("aws_old_balancer", existing, existing, object{}), balancer("aws_old_balancer", nil, object{"name": "app"}, object{"id": true, "arn": true})} {
			old, err := footprint.New(mustClaims(t, before, c))
			if err != nil {
				t.Fatal(err)
			}
			now, err := footprint.New(mustClaims(t, policy, c))
			if err != nil {
				t.Fatal(err)
			}
			if len(footprint.Conflicts(now, old)) == 0 || len(footprint.Conflicts(old, now)) == 0 {
				t.Errorf("%+v runs beside what an older version reserved for it", c)
			}
		}
	})
	t.Run("the key under the own name is one under the common name", func(t *testing.T) {
		for _, c := range []Change{balancer("aws_old_balancer", existing, existing, object{}), listener("aws_old_listener")} {
			got := keys(t, c)
			for _, key := range got {
				if common := strings.Replace(key, "/aws_old_balancer/", "/aws_balancer/", 1); !slices.Contains(got, common) {
					t.Errorf("%s: %s and not %s: it would make something wait of its own", c.Address, key, common)
				}
			}
		}
	})

	// A chain, which only two files can make (TestKind): the type has no
	// single name, and neither has a child that names it. No key is the
	// safe side, and the reason says what to change.
	chained := Merge(policy, mustParse(t, "version: 1\nrules:\n  - type: aws_balancer\n    same_as: acme_balancer\n"))
	for _, c := range []Change{balancer("aws_old_balancer", existing, existing, object{}), listener("aws_old_listener")} {
		claims, exclusive := chained.Keys(c)
		if claims != nil || !strings.Contains(exclusive, c.Address+": the policy says that aws_old_balancer is the same as aws_balancer, which is itself the same as another type") {
			t.Errorf("%s in a chain: %d claims, %q", c.Address, len(claims), exclusive)
		}
	}
	for _, c := range []Change{balancer("aws_balancer", existing, existing, object{}), listener("aws_listener")} {
		for _, key := range mustClaims(t, chained, c) {
			if !strings.HasPrefix(string(key.Key), "real:aws/acme_balancer/") && !strings.HasPrefix(string(key.Key), "real:aws/aws_balancer/") {
				t.Errorf("%s at the end of the chain: %s", c.Address, key.Key)
			}
		}
	}
}

func mustClaims(t *testing.T, policy *Policy, c Change) []footprint.Claim {
	t.Helper()
	claims, exclusive := policy.Keys(c)
	if exclusive != "" {
		t.Fatalf("%s: exclusive: %s", c.Address, exclusive)
	}
	return claims
}

// Identified is true exactly when Keys claims the object before the change
// by one of its identity attributes.
func TestIdentified(t *testing.T) {
	const arn = "arn:aws:iam::123456789012:role/app"
	for _, tt := range []struct {
		name              string
		before, sensitive any
		want              bool
	}{
		{"an ID", object{"id": "x-1"}, object{}, true},
		{"an ARN only", object{"arn": arn, "name": "n"}, nil, true},
		{"a number", object{"id": json.Number("42")}, nil, true},
		{"an empty ID", object{"id": "", "arn": nil}, nil, false},
		{"neither attribute", object{"name": "n"}, nil, false},
		{"an ID that is no value", object{"id": []any{"x-1"}}, nil, false},
		{"a sensitive ID", object{"id": "x-1"}, object{"id": true}, false},
		{"a sensitive ID beside an ARN", object{"id": "x-1", "arn": arn}, object{"id": true}, true},
		{"everything is sensitive", object{"id": "x-1", "arn": arn}, true, false},
		{"nothing before: a create", nil, nil, false},
	} {
		if got := Identified(tt.before, tt.sensitive); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
		// What it promises: the write holds the old object in mode w, by
		// a key of its own or, where an identity must not be shown, by
		// the whole state.
		c := Change{Address: "aws_x.a", Type: "aws_x", Provider: awsProvider, Before: tt.before, BeforeSensitive: tt.sensitive}
		claims, exclusive := mustParse(t, testPolicy).Keys(c)
		held := slices.ContainsFunc(claims, func(c footprint.Claim) bool { return c.Mode == footprint.Write })
		if tt.want && !held && exclusive == "" {
			t.Errorf("%s: Identified, and Keys claims nothing: %+v", tt.name, claims)
		}
	}
}

// Every write of a type without a rule claims the type, and a rule with
// nothing but the type ends that.
func TestTypeKey(t *testing.T) {
	policy, err := Parse([]byte("version: 1\nrules:\n  - type: known\n  - type: variant\n    same_as: other\n"))
	if err != nil {
		t.Fatal(err)
	}
	for typ, want := range map[string]string{"known": "", "unknown": "real:test/unknown/*", "variant": "real:test/other/*", "other": "real:test/other/*"} {
		var got string
		for _, c := range policy.TypeKey(Change{Address: typ + ".a", Type: typ, Provider: "example.com/x/test"}) {
			got += string(c.Key)
			if c.Mode != footprint.Change || !slices.Equal(c.Addresses, []string{typ + ".a"}) {
				t.Errorf("%s: %+v", typ, c)
			}
		}
		if got != want {
			t.Errorf("%s: %q, want %q", typ, got, want)
		}
		// The type that a rule would have to name is that of the key.
		kind, without := policy.WithoutRule(typ)
		if wantKind := strings.TrimSuffix(strings.TrimPrefix(want, "real:test/"), "/*"); kind != wantKind || without != (want != "") {
			t.Errorf("WithoutRule(%s): %q, %v, want %q", typ, kind, without, wantKind)
		}
	}
	// No policy is one without rules. A type whose rule makes a chain has no
	// single name: its changes hold the whole state, and it is not listed.
	if kind, without := (*Policy)(nil).WithoutRule("unknown"); kind != "unknown" || !without {
		t.Errorf("no policy: %q, %v", kind, without)
	}
	chain := Merge(policy, mustParse(t, "version: 1\nrules:\n  - type: other\n    same_as: third\n"))
	if kind, without := chain.WithoutRule("variant"); kind != "" || without {
		t.Errorf("a chain: %q, %v", kind, without)
	}
	if claims := chain.TypeKey(Change{Address: "variant.a", Type: "variant", Provider: "example.com/x/test"}); len(claims) != 0 {
		t.Errorf("a chain: %+v", claims)
	}
	// It holds no ID, so it is shown as it is; the ID of an object is not.
	if got := (Shown{Policy: policy}).Key("real:test/unknown/*"); got != "real:test/unknown/*" {
		t.Error(got)
	}
	if got := (Shown{Policy: policy}).Key("real:test/unknown/secret"); got != "real:test/unknown/(withheld)" {
		t.Error(got)
	}
}

// Two providers that manage the same objects: what the one claims is met by
// what the other claims, by ID, by name, through a parent, and by the type as a
// whole. What an older version made, under the scope of each provider alone, is
// still made.
func TestKeysOfTwoProvidersOfOneObject(t *testing.T) {
	const beta, google = "registry.terraform.io/hashicorp/google-beta", "registry.terraform.io/hashicorp/google"
	policy := mustParse(t, `
version: 1
rules:
  - type: google_network
    natural_key: [name]
  - type: google_route
    touches:
      - { attribute: network, as: google_network, mode: c }
  - type: awscc_bucket
    same_as: aws_bucket
`)
	const id = "projects/p/global/networks/main"
	network := func(provider string) Change {
		v := object{"id": id, "name": "main"}
		return Change{Address: "google_network.n", Type: "google_network", Provider: provider, Before: v, After: v}
	}
	created := func(provider string) Change {
		return Change{Address: "google_network.new", Type: "google_network", Provider: provider, After: object{"name": "main"}, AfterUnknown: object{"id": true}}
	}
	route := func(provider string) Change {
		return Change{Address: "google_route.r", Type: "google_route", Provider: provider, After: object{"network": id}, AfterUnknown: object{"id": true}}
	}
	for _, one := range []string{beta, google} {
		for _, other := range []string{beta, google} {
			for _, pair := range [][2]Change{{network(one), network(other)}, {created(one), created(other)}, {route(one), network(other)}} {
				if !meet(t, policy, pair[0], pair[1]) {
					t.Errorf("%s of %s and %s of %s do not meet", pair[0].Address, one, pair[1].Address, other)
				}
			}
			if meet(t, policy, route(one), route(other)) {
				t.Errorf("two routes of one network wait: %s and %s", one, other)
			}
		}
	}
	keys := func(c Change) string {
		var out []string
		for _, claim := range mustClaims(t, policy, c) {
			out = append(out, string(claim.Mode)+" "+string(claim.Key))
		}
		return strings.Join(out, ", ")
	}
	for _, tt := range []struct {
		c    Change
		want string
	}{
		{route(google), "c real:google/google_network/" + id},
		{route(beta), "c real:google-beta/google_network/" + id + ", c real:google/google_network/" + id},
		// The IDs of the two providers for AWS are compared only where a rule
		// says that the types are one.
		{Change{Address: "awscc_x.a", Type: "awscc_x", Provider: "registry.terraform.io/hashicorp/awscc", Before: object{"id": "x"}}, "w real:awscc/awscc_x/x"},
		{Change{Address: "awscc_bucket.a", Type: "awscc_bucket", Provider: "registry.terraform.io/hashicorp/awscc", Before: object{"id": "b"}},
			"w real:awscc/aws_bucket/b, w real:awscc/awscc_bucket/b, w real:aws/aws_bucket/b"},
	} {
		if got := keys(tt.c); got != tt.want {
			t.Errorf("%s: %s, want %s", tt.c.Address, got, tt.want)
		}
	}
	// A type without a rule, for strict mode.
	var got []string
	for _, c := range policy.TypeKey(Change{Address: "google_x.a", Type: "google_x", Provider: beta}) {
		got = append(got, string(c.Mode)+" "+string(c.Key))
	}
	if !slices.Equal(got, []string{"c real:google-beta/google_x/*", "c real:google/google_x/*"}) {
		t.Errorf("%q", got)
	}
}

// `unset: none`: an argument that the configuration of a new object leaves out
// names nothing. Every other unknown value is what it was.
func TestKeysOfAnArgumentThatIsLeftOut(t *testing.T) {
	policy := mustParse(t, `
version: 1
rules:
  - type: aws_gate
    touches:
      - { attribute: net_id, as: aws_net, mode: c, unset: none }
  - type: aws_plain
    touches:
      - { attribute: net_id, as: aws_net, mode: c }
`)
	yes, no := func(string) bool { return true }, func(string) bool { return false }
	unknown := object{"id": true, "net_id": true}
	for _, tt := range []struct {
		name      string
		c         Change
		exclusive bool
		want      []string
	}{
		{"left out", Change{Type: "aws_gate", After: object{}, AfterUnknown: unknown, Generated: yes}, false, nil},
		{"left out, without the field", Change{Type: "aws_plain", After: object{}, AfterUnknown: unknown, Generated: yes}, true, nil},
		{"written, and not known", Change{Type: "aws_gate", After: object{}, AfterUnknown: unknown, Generated: no}, true, nil},
		{"nobody can tell", Change{Type: "aws_gate", After: object{}, AfterUnknown: unknown}, true, nil},
		{"an update", Change{Type: "aws_gate", Before: object{"id": "g", "net_id": "n"}, After: object{"id": "g"}, AfterUnknown: object{"net_id": true}, Generated: yes}, true, nil},
		{"a replacement", Change{Type: "aws_gate", Before: object{"id": "g", "net_id": "n"}, After: object{}, AfterUnknown: unknown, Replaced: true, Generated: yes}, false,
			[]string{"w real:aws/aws_gate/g", "c real:aws/aws_net/n"}},
		{"a replacement that sets it to nothing", Change{Type: "aws_gate", Before: object{"id": "g", "net_id": nil}, After: object{}, AfterUnknown: unknown, Replaced: true, Filled: yes}, false,
			[]string{"w real:aws/aws_gate/g"}},
		{"a replacement that keeps the value of the state", Change{Type: "aws_gate", Before: object{"id": "g", "net_id": "n"}, After: object{"net_id": "n"}, AfterUnknown: object{"id": true}, Replaced: true, Generated: yes}, false,
			[]string{"w real:aws/aws_gate/g", "c real:aws/aws_net/n"}},
		{"a replacement, written and not known", Change{Type: "aws_gate", Before: object{"id": "g", "net_id": "n"}, After: object{}, AfterUnknown: unknown, Replaced: true, Generated: no}, true, nil},
		{"a replacement, without the field", Change{Type: "aws_plain", Before: object{"id": "g", "net_id": "n"}, After: object{}, AfterUnknown: unknown, Replaced: true, Generated: yes}, true, nil},
		{"known", Change{Type: "aws_gate", After: object{"net_id": "n"}, AfterUnknown: object{"id": true}, Generated: no}, false, []string{"c real:aws/aws_net/n"}},
		{"sensitive", Change{Type: "aws_gate", After: object{}, AfterUnknown: unknown, AfterSensitive: object{"net_id": true}, Generated: yes}, true, nil},
		{"set to nothing", Change{Type: "aws_gate", After: object{}, AfterUnknown: unknown, Generated: no, Filled: yes}, false, nil},
		{"set to nothing, in an update", Change{Type: "aws_gate", Before: object{"id": "g", "net_id": "n"}, After: object{"id": "g"}, AfterUnknown: object{"net_id": true}, Filled: yes}, true, nil},
		{"set to nothing, without the field", Change{Type: "aws_plain", After: object{}, AfterUnknown: unknown, Filled: yes}, true, nil},
		{"a list with an unknown element", Change{Type: "aws_gate", After: object{"net_id": []any{"n", nil}}, AfterUnknown: object{"net_id": []any{false, true}}, Generated: yes}, true, nil},
	} {
		tt.c.Address, tt.c.Provider = tt.c.Type+".a", awsProvider
		claims, why := policy.Keys(tt.c)
		var got []string
		for _, claim := range claims {
			got = append(got, string(claim.Mode)+" "+string(claim.Key))
		}
		if (why != "") != tt.exclusive || !slices.Equal(got, tt.want) {
			t.Errorf("%s: %q, %q; want %q, exclusive %t", tt.name, got, why, tt.want, tt.exclusive)
		}
	}
}

// `lower_case`: MyDB and mydb are one object of such a type, wherever a value names
// it, and two objects of any other type.
func TestKeysInLowerCase(t *testing.T) {
	policy := mustParse(t, `
version: 1
rules:
  - type: aws_db
    natural_key: [name]
    lower_case: true
    arn_name: "arn:*:db:*:*:db/{name}"
  - type: aws_other_db
    same_as: aws_db
    natural_key: [name]
  - type: aws_shot
    natural_key: [db, title]
    touches:
      - { attribute: db, as: aws_db, mode: c }
      - { attribute: db, as: aws_shot_place, mode: w }
  - type: aws_box
    natural_key: [name]
`)
	const arn = "arn:aws:db:eu-west-1:123456789012:db/"
	create := func(typ, name string) Change { return newChild(typ, object{"name": name}) }
	shot := func(db, title string) Change { return newChild("aws_shot", object{"db": db, "title": title}) }
	existing := func(typ, name string) Change {
		return Change{Address: typ + ".old", Type: typ, Provider: awsProvider, Before: object{"id": name, "arn": arn + name, "name": name}}
	}
	for _, tt := range []struct {
		name string
		a, b Change
		want bool
	}{
		{"two creates", create("aws_db", "MyDB"), create("aws_db", "mydb"), true},
		{"two creates in two mixed forms", create("aws_db", "MyDB"), create("aws_db", "MYDB"), true},
		{"under the other type", create("aws_other_db", "MyDB"), create("aws_db", "mydb"), true},
		{"a reference and the object", shot("MyDB", "a"), existing("aws_db", "mydb"), true},
		{"the other way round", shot("mydb", "a"), existing("aws_db", "MyDB"), true},
		{"an ARN and a name", shot(arn+"MyDB", "a"), existing("aws_db", "mydb"), true},
		{"a place", shot("MyDB", "a"), shot("mydb", "b"), true},
		{"a place by an ARN", shot(arn+"MyDB", "a"), shot("mydb", "b"), true},
		{"another name", create("aws_db", "MyDB"), create("aws_db", "mydb2"), false},
		{"a type without the field", create("aws_box", "MyBox"), create("aws_box", "mybox"), false},
	} {
		if got := meet(t, policy, tt.a, tt.b); got != tt.want {
			t.Errorf("%s: they meet: %t, want %t", tt.name, got, tt.want)
		}
	}
	// A part that refers to no such type keeps its case.
	for _, claim := range mustClaims(t, policy, shot("MyDB", "Title")) {
		if strings.Contains(string(claim.Key), "title=title") {
			t.Errorf("%s: %s", claim.Key, claim.Reason)
		}
	}
	// One more key for each, and none for a name that is in lower case.
	if few, more := len(mustClaims(t, policy, create("aws_db", "mydb"))), len(mustClaims(t, policy, create("aws_db", "MyDB"))); few != 1 || more != 2 {
		t.Errorf("%d and %d keys, want 1 and 2", few, more)
	}
}

// docs/policy-aws.md lists the types whose names are one in upper and lower case.
func TestBuiltinAWSLowerCaseDocumented(t *testing.T) {
	page, err := os.ReadFile("../../docs/policy-aws.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(page), "\n## Upper and lower case\n")
	section, _, _ = strings.Cut(section, "\n## ")
	policy := builtinPolicy(t)
	n := 0
	for _, typ := range awsTypes(policy) {
		if rule, _ := policy.Rule(typ); rule.LowerCase {
			if n++; !strings.Contains(section, "`"+typ+"`") {
				t.Errorf("docs/policy-aws.md does not list %s", typ)
			}
		}
	}
	_, list, _ := strings.Cut(section, "\n- ")
	if listed := strings.Count(list, "`aws_"); n == 0 || listed != n {
		t.Errorf("docs/policy-aws.md lists %d types, and %d rules have lower_case", listed, n)
	}
}

// `dns_name`: a record is one whichever way it is written, and the plan does not
// tell the zone.
func TestKeysOfADNSName(t *testing.T) {
	policy := builtinPolicy(t)
	record := func(name, typ string) Change {
		return newChild("aws_route53_record", object{"zone_id": "Z1", "name": name, "type": typ})
	}
	for _, tt := range []struct {
		name string
		a, b Change
		want bool
	}{
		{"short and whole", record("www", "A"), record("www.example.com", "A"), true},
		{"a dot at the end", record("www.example.com.", "A"), record("www.example.com", "A"), true},
		{"upper case", record("WWW.Example.com", "A"), record("www.example.com", "A"), true},
		{"all of it", record("WWW", "A"), record("www.example.com.", "A"), true},
		{"a zone of one label", record("db", "A"), record("db.internal", "A"), true},
		{"a longer name in the zone", record("a.b", "A"), record("a.b.example.com", "A"), true},
		{"a wildcard", record("*", "A"), record("*.example.com", "A"), true},
		{"the zone itself, left empty", record("", "A"), record("example.com", "A"), true},
		{"the zone itself, twice empty", record("", "A"), record(".", "A"), true},
		{"what cannot be told: b could be a zone", record("a", "A"), record("a.b", "A"), true},

		{"two whole names", record("a.example.com", "A"), record("b.example.com", "A"), false},
		{"two whole names that begin alike", record("a.b.example.com", "A"), record("a.c.example.com", "A"), false},
		{"the zone and a name in it", record("example.com", "A"), record("www.example.com", "A"), false},
		{"two short names", record("a", "A"), record("b", "A"), false},
		{"two types", record("www", "A"), record("www.example.com", "TXT"), false},
		{"two zones", record("www", "A"), newChild("aws_route53_record", object{"zone_id": "Z2", "name": "www.example.com", "type": "A"}), false},
	} {
		if got := meet(t, policy, tt.a, tt.b); got != tt.want {
			t.Errorf("%s: they meet: %t, want %t", tt.name, got, tt.want)
		}
	}
	// The zone, the name, and one for each dot in it and for none of it. A name of
	// the greatest length that DNS has makes 128, and a longer one no key.
	for name, want := range map[string]int{"www": 3, "www.example.com": 5, "WWW.example.com": 6, strings.Repeat("a.", 126) + "a": 129} {
		if got := len(mustClaims(t, policy, record(name, "A"))); got != want {
			t.Errorf("%d keys for %.20s, want %d", got, name, want)
		}
	}
	for _, name := range []string{strings.Repeat("a", 256), strings.Repeat(".", 128)} {
		if claims, why := policy.Keys(record(name, "A")); claims != nil || !strings.Contains(why, whyDNS) || strings.Contains(why, name[:9]) {
			t.Errorf("a name of %d bytes: %d claims, %q", len(name), len(claims), why)
		}
	}
	// Where a rule claims the place in a mode that others can share, the shorter
	// names are claimed no weaker than the whole one.
	shared := mustParse(t, `
version: 1
rules:
  - type: aws_one
    dns_name: name
    touches:
      - { attributes: [zone, name], as: aws_place, mode: w }
  - type: aws_many
    dns_name: name
    touches:
      - { attributes: [zone, name], as: aws_place, mode: c }
`)
	if !meet(t, shared, newChild("aws_one", object{"zone": "Z", "name": "www.example.com"}), newChild("aws_many", object{"zone": "Z", "name": "www"})) {
		t.Error("a shared claim by the short name does not meet the whole name")
	}
}

// The step "*": each block of a list gives what an element of a list gives, and
// nothing about a block is passed over.
func TestKeysOfEachBlock(t *testing.T) {
	policy := mustParse(t, `
version: 1
rules:
  - type: aws_zone
    touches:
      - { attribute: vpc.*.vpc_id, as: aws_vpc, mode: c }
`)
	block := func(id any) object { return object{"vpc_id": id, "region": "r"} }
	own, notOwn := func(a string) bool { return a == "vpc.*.vpc_id" }, func(string) bool { return false }
	for _, tt := range []struct {
		name               string
		after              object
		unknown, sensitive any
		own                func(string) bool
		want, why          string
		unfit              bool
	}{
		{name: "each block", after: object{"vpc": []any{block("a"), block("b")}}, want: "aws_vpc/a aws_vpc/b"},
		{name: "no block", after: object{"vpc": []any{}}},
		{name: "null", after: object{"vpc": nil}},
		{name: "a block without a value", after: object{"vpc": []any{block(nil), block(""), block("b")}}, want: "aws_vpc/b"},
		{name: "a list in each block", after: object{"vpc": []any{block([]any{"a", "b"}), block([]any{"c"})}}, want: "aws_vpc/a aws_vpc/b aws_vpc/c"},
		{name: "a VPC that the plan creates", after: object{"vpc": []any{block("a"), object{"region": "r"}}}, unknown: object{"vpc": []any{object{}, object{"vpc_id": true}}}, own: own, want: "aws_vpc/a"},
		{name: "another part that is not known", after: object{"vpc": []any{object{"vpc_id": "a"}}}, unknown: object{"vpc": []any{object{"region": true}}}, want: "aws_vpc/a"},
		{name: "another part that is sensitive", after: object{"vpc": []any{block("a")}}, sensitive: object{"vpc": []any{object{"region": true}}}, want: "aws_vpc/a"},

		{name: "an ID that is not known", after: object{"vpc": []any{block("a"), object{"region": "r"}}}, unknown: object{"vpc": []any{object{}, object{"vpc_id": true}}}, own: notOwn, why: whyUnknown},
		{name: "a block that is not known", after: object{"vpc": []any{block("a"), nil}}, unknown: object{"vpc": []any{object{}, true}}, own: notOwn, why: whyUnknown},
		{name: "a list in a block that is not known", after: object{"vpc": []any{block([]any{"a", nil})}}, unknown: object{"vpc": []any{object{"vpc_id": []any{false, true}}}}, own: notOwn, why: whyUnknown},
		{name: "blocks that are not known", after: object{}, unknown: object{"vpc": true}, own: notOwn, why: whyUnknown},
		{name: "an ID that is sensitive", after: object{"vpc": []any{block("a"), block("hidden")}}, sensitive: object{"vpc": []any{object{}, object{"vpc_id": true}}}, why: whySensitive},
		{name: "blocks that are sensitive", after: object{"vpc": []any{block("hidden")}}, sensitive: object{"vpc": true}, why: whySensitive},
		{name: "everything is sensitive", after: object{"vpc": []any{block("hidden")}}, sensitive: true, why: whySensitive},
		{name: "a block without the attribute", after: object{"vpc": []any{block("a"), object{"id": "b"}}}, why: whyAbsent, unfit: true},
		{name: "no such block", after: object{"net": nil}, why: whyAbsent, unfit: true},
		{name: "one block and no list", after: object{"vpc": block("a")}, why: whyAbsent, unfit: true},
		{name: "an object where the ID is", after: object{"vpc": []any{block(object{"x": "y"})}}, why: whyAbsent, unfit: true},
	} {
		c := Change{Address: "aws_zone.z", Type: "aws_zone", Provider: awsProvider, After: tt.after, AfterUnknown: tt.unknown, AfterSensitive: tt.sensitive, OwnCreate: tt.own}
		claims, why := policy.Keys(c)
		var got []string
		for _, claim := range claims {
			got = append(got, strings.TrimPrefix(string(claim.Key), "real:aws/"))
		}
		if strings.Join(got, " ") != tt.want || (why == "") != (tt.why == "") || !strings.Contains(why, tt.why) || strings.Contains(why, "hidden") {
			t.Errorf("%s: %q, %q; want %q, %q", tt.name, got, why, tt.want, tt.why)
		}
		if unfit := policy.Unfit(c); (len(unfit) > 0) != tt.unfit {
			t.Errorf("%s: unfit %q", tt.name, unfit)
		}
	}
}

// A part of a natural key that the configuration sets to nothing is a name that the
// provider makes up only where it is certain to be a name. A parent that a default
// can stand for is none.
func TestKeysOfANameThatIsSetToNothing(t *testing.T) {
	policy := mustParse(t, `
version: 1
rules:
  - type: aws_role
    natural_key: [name]
  - type: aws_grp
    natural_key: [net_id, name]
  - type: aws_child
    natural_key: [net_id, name]
    touches:
      - { attribute: net_id, as: aws_net, mode: c }
  - type: aws_gate
    natural_key: [net_id, name]
    touches:
      - { attribute: net_id, as: aws_net, mode: c, unset: none }
  - type: aws_place
    touches:
      - { attributes: [net_id, name], as: aws_place, mode: w }
`)
	filled := func(attributes ...string) func(string) bool {
		return func(a string) bool { return slices.Contains(attributes, a) }
	}
	for _, tt := range []struct {
		name, typ      string
		after, unknown object
		filled         func(string) bool
		want           string
	}{
		{"a name with a prefix", "aws_role", object{"name_prefix": "x-"}, object{"name": true}, filled("name"), ""},
		{"beside a parent", "aws_grp", object{"net_id": "n", "name_prefix": "x-"}, object{"name": true}, filled("name"), ""},
		{"a prefix that is not set", "aws_grp", object{"net_id": "n", "name_prefix": nil}, object{"name": true}, filled("name"), ""},
		{"a prefix that is not known", "aws_grp", object{"net_id": "n"}, object{"name": true, "name_prefix": true}, filled("name"), ""},

		{"a type that knows no prefix", "aws_role", object{}, object{"name": true}, filled("name"), "name is not known"},
		{"a parent that can be a default", "aws_grp", object{"name": "a", "name_prefix": nil}, object{"net_id": true}, filled("net_id"), "net_id is not known"},
		{"both", "aws_grp", object{"name_prefix": nil}, object{"net_id": true, "name": true}, filled("net_id", "name"), "net_id is not known"},
		{"a parent with something like a prefix", "aws_child", object{"name": "a", "net_id_prefix": nil}, object{"net_id": true}, filled("net_id"), "net_id is not known"},
		{"a parent that names nothing, and has something like a prefix", "aws_gate", object{"name": "a", "net_id_prefix": nil}, object{"net_id": true}, filled("net_id"), "net_id is not known"},
		{"a domain that is no natural key", "aws_place", object{"net_id": "n", "name_prefix": nil}, object{"name": true}, filled("name"), "name is not known"},
		{"a value that may be known later", "aws_role", object{"name_prefix": nil}, object{"name": true}, filled(), "name is not known"},
		{"nobody can tell", "aws_role", object{"name_prefix": nil}, object{"name": true}, nil, "name is not known"},
	} {
		c := Change{Address: tt.typ + ".a", Type: tt.typ, Provider: awsProvider, After: tt.after, AfterUnknown: tt.unknown, Filled: tt.filled}
		_, why := policy.Keys(c)
		if (why == "") != (tt.want == "") || !strings.Contains(why, tt.want) {
			t.Errorf("%s: %q, want %q", tt.name, why, tt.want)
		}
	}
}

// A VPC has one gateway of each kind, whichever type attaches it.
func TestBuiltinAWSOneGatewayOfAVPC(t *testing.T) {
	policy := builtinPolicy(t)
	in := func(typ, vpc string) Change {
		return newChild(typ, object{"vpc_id": vpc, "internet_gateway_id": "igw-" + vpc, "vpn_gateway_id": "vgw-" + vpc})
	}
	kinds := map[string]string{
		"aws_internet_gateway": "internet", "aws_internet_gateway_attachment": "internet",
		"aws_vpn_gateway": "vpn", "aws_vpn_gateway_attachment": "vpn", "aws_egress_only_internet_gateway": "egress",
	}
	for a, kind := range kinds {
		for b, other := range kinds {
			if got := meet(t, policy, in(a, "vpc-1"), in(b, "vpc-1")); got != (kind == other) {
				t.Errorf("%s and %s in one VPC meet: %t", a, b, got)
			}
			if meet(t, policy, in(a, "vpc-1"), in(b, "vpc-2")) {
				t.Errorf("%s and %s in two VPCs meet", a, b)
			}
		}
	}
}

// `default_parts`: a creation that leaves out a part which stands for a default
// meets every other one that has the rest of the key.
func TestKeysWithoutADefaultPart(t *testing.T) {
	policy := builtinPolicy(t)
	yes := func(a string) bool { return a == "vpc_id" }
	in := func(vpc, name string) Change {
		return newChild("aws_security_group", object{"vpc_id": vpc, "name": name, "name_prefix": nil})
	}
	loose := func(name string) Change {
		c := newChild("aws_security_group", object{"name": name, "name_prefix": nil})
		c.AfterUnknown, c.Generated = object{"id": true, "arn": true, "vpc_id": true}, yes
		return c
	}
	nothing := loose("web")
	nothing.Generated, nothing.Filled = nil, yes
	replaced := loose("web")
	replaced.Before = object{"id": "sg-1", "arn": nil, "vpc_id": "vpc-1", "name": "old"}
	old := object{"id": "sg-2", "arn": nil, "vpc_id": "vpc-9", "name": "web"}
	existing := Change{Address: "aws_security_group.old", Type: "aws_security_group", Provider: awsProvider, Before: old, After: old}
	for _, tt := range []struct {
		name string
		a, b Change
		want bool
	}{
		{"two without a VPC", loose("web"), loose("web"), true},
		{"one without, one with", loose("web"), in("vpc-1", "web"), true},
		{"one that sets it to nothing", nothing, in("vpc-1", "web"), true},
		{"a replacement without a VPC", replaced, loose("web"), true},
		{"one without, and a group that exists", loose("web"), existing, true},
		{"two in one VPC", in("vpc-1", "web"), in("vpc-1", "web"), true},
		{"two in two VPCs", in("vpc-1", "web"), in("vpc-2", "web"), false},
		{"another name", loose("web"), in("vpc-1", "db"), false},
	} {
		if got := meet(t, policy, tt.a, tt.b); got != tt.want {
			t.Errorf("%s: they meet: %t, want %t", tt.name, got, tt.want)
		}
	}
	// A made-up name is nobody else's in any VPC.
	prefixed := loose("")
	prefixed.After, prefixed.AfterUnknown = object{"name_prefix": "web-"}, object{"id": true, "arn": true, "vpc_id": true, "name": true}
	prefixed.Generated = func(a string) bool { return a == "vpc_id" || a == "name" }
	if claims := mustClaims(t, policy, prefixed); len(claims) != 0 {
		t.Errorf("a made-up name: %+v", claims)
	}
	// A VPC that is written and not known is none that was left out.
	unknown := loose("web")
	unknown.Generated = nil
	if _, why := policy.Keys(unknown); !strings.Contains(why, "vpc_id "+whyUnknown) {
		t.Errorf("a VPC that is not known: %q", why)
	}
	// By a name in an ARN the shared key is no weaker.
	byARN := mustParse(t, `
version: 1
rules:
  - type: aws_box
    arn_name: "arn:*:x:*:*:box/{name}"
  - type: aws_thing
    natural_key: [net, box]
    default_parts: [net]
    touches:
      - { attribute: box, as: aws_box, mode: c }
`)
	thing := newChild("aws_thing", object{"net": nil, "box": "arn:aws:x:eu-west-1:123456789012:box/b"})
	if !meet(t, byARN, thing, newChild("aws_thing", object{"net": "n", "box": "b"})) {
		t.Error("the rest of the key by an ARN does not meet it by the name")
	}
}

// The arguments that the built-in rules say this of. A new one needs its reason
// in docs/policy-aws.md, "Arguments that are left out".
func TestBuiltinAWSArgumentsThatAreLeftOut(t *testing.T) {
	policy := builtinPolicy(t)
	var got []string
	for _, typ := range awsTypes(policy) {
		rule, _ := policy.Rule(typ)
		for _, touch := range rule.Touches {
			if touch.UnsetNone {
				got = append(got, typ+" "+touch.Attributes[0])
			}
		}
	}
	want := []string{"aws_elasticache_cluster replication_group_id", "aws_internet_gateway vpc_id", "aws_network_acl subnet_ids", "aws_vpc_endpoint route_table_ids", "aws_vpn_gateway vpc_id"}
	if slices.Sort(got); !slices.Equal(slices.Compact(got), want) {
		t.Errorf("%q, want %q", got, want)
	}
	page, err := os.ReadFile("../../docs/policy-aws.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(page), "## Arguments that are left out\n")
	section, _, _ = strings.Cut(section, "\n## ")
	for _, entry := range want {
		typ, attribute, _ := strings.Cut(entry, " ")
		if !strings.Contains(section, "| `"+typ+"` | `"+attribute+"` | ") {
			t.Errorf("docs/policy-aws.md does not say why %s names nothing when it is left out", entry)
		}
	}
	if strings.Count(section, "\n| `") != len(want) {
		t.Error("docs/policy-aws.md lists something that no rule says")
	}
}

// A domain of one value and each element of a list: two transactions that add
// one user to one group meet, whatever else each of them lists.
func TestKeysOfAListInADomain(t *testing.T) {
	policy := mustParse(t, `
version: 1
rules:
  - type: aws_member
    touches:
      - { attributes: [user, groups], as: aws_membership, mode: w }
  - type: aws_two_lists
    touches:
      - { attributes: [users, groups], as: aws_membership, mode: w }
  - type: aws_named_by_list
    natural_key: [user, groups]
`)
	member := func(typ string, after, unknown object) Change {
		return Change{Address: typ + ".m", Type: typ, Provider: awsProvider, After: after, AfterUnknown: unknown}
	}
	keys := func(c Change) string {
		t.Helper()
		var out []string
		for _, claim := range mustClaims(t, policy, c) {
			out = append(out, string(claim.Mode)+" "+strings.TrimPrefix(string(claim.Key), "real:aws/aws_membership/"))
		}
		return strings.Join(out, "; ")
	}
	own, notOwn := func(string) bool { return true }, func(string) bool { return false }
	for _, tt := range []struct {
		name           string
		after, unknown object
		own            func(string) bool
		want           string
	}{
		{"each element", object{"user": "u", "groups": []any{"a", "b,c"}}, nil, nil, "w user=u,groups=a; w user=u,groups=b%2Cc"},
		{"null and empty elements", object{"user": "u", "groups": []any{nil, "", "a"}}, nil, nil, "w user=u,groups=a"},
		{"an empty list", object{"user": "u", "groups": []any{}}, nil, nil, ""},
		{"no list", object{"user": "u", "groups": nil}, nil, nil, ""},
		{"no user", object{"user": nil, "groups": []any{"a"}}, nil, nil, ""},
		{"one value where a list can be", object{"user": "u", "groups": "a"}, nil, nil, "w user=u,groups=a"},
		{"a group that the plan creates", object{"user": "u", "groups": []any{"a", nil}}, object{"groups": []any{false, true}}, own, "w user=u,groups=a"},
		{"a user that the plan creates", object{"groups": []any{"a"}}, object{"user": true}, own, ""},
	} {
		c := member("aws_member", tt.after, tt.unknown)
		c.OwnCreate = tt.own
		if got := keys(c); got != tt.want {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
		}
	}
	if !meet(t, policy, member("aws_member", object{"user": "u", "groups": []any{"a", "b"}}, nil), member("aws_member", object{"user": "u", "groups": []any{"c", "b"}}, nil)) {
		t.Error("two memberships of one user in one group do not meet")
	}
	if meet(t, policy, member("aws_member", object{"user": "u", "groups": []any{"a"}}, nil), member("aws_member", object{"user": "u", "groups": []any{"b"}}, nil)) {
		t.Error("memberships in two groups wait for each other")
	}
	// What cannot be told is no smaller claim.
	for _, tt := range []struct {
		name, want string
		c          Change
		unfit      []string
	}{
		{"an element that is not known", "groups is not known", member("aws_member", object{"user": "u", "groups": []any{"a", nil}}, object{"groups": []any{false, true}}), nil},
		{"a list that is not known", "groups is not known", member("aws_member", object{"user": "u"}, object{"groups": true}), nil},
		{"an element that is no value", "groups " + whyNotOne, member("aws_member", object{"user": "u", "groups": []any{object{"x": "y"}}}, nil), []string{"groups"}},
		{"two lists", "groups " + whyLists, member("aws_two_lists", object{"users": []any{"u"}, "groups": []any{"a"}}, nil), []string{"groups"}},
		{"a list in a natural key", "groups " + whyNotOne, member("aws_named_by_list", object{"user": "u", "groups": []any{"a"}}, nil), []string{"groups"}},
	} {
		tt.c.OwnCreate = notOwn
		claims, why := policy.Keys(tt.c)
		if claims != nil || !strings.HasPrefix(why, tt.c.Address+": "+tt.want) {
			t.Errorf("%s: %d claims, %q, want %q", tt.name, len(claims), why, tt.want)
		}
		if got := policy.Unfit(tt.c); !slices.Equal(got, tt.unfit) {
			t.Errorf("%s: unfit %q, want %q", tt.name, got, tt.unfit)
		}
	}
	secret := member("aws_member", object{"user": "u", "groups": []any{"hidden"}}, nil)
	secret.AfterSensitive = object{"groups": []any{true}}
	if claims, why := policy.Keys(secret); claims != nil || !strings.Contains(why, whySensitive) || strings.Contains(why, "hidden") {
		t.Errorf("a sensitive element: %d claims, %q", len(claims), why)
	}
}
