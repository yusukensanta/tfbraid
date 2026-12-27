package verify

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

const (
	lambdaARNs = "arn:*:lambda:*:*:function:{name}[:*]"
	secretARNs = "arn:*:secretsmanager:*:*:secret:{name}[-??????]"
	ecsARNs    = "arn:*:ecs:*:*:cluster/{name}"
	kmsARNs    = "arn:*:kms:*:*:key/{name}"
	s3ARNs     = "arn:*:s3:::{name}"
)

func TestParseARNName(t *testing.T) {
	for s, want := range map[string]arnPattern{
		lambdaARNs: {service: "lambda", prefix: "function:", sep: ":"},
		secretARNs: {service: "secretsmanager", prefix: "secret:", sep: "-", random: 6},
		ecsARNs:    {service: "ecs", prefix: "cluster/"},
	} {
		if got, err := parseARNName(s); err != nil || got != want {
			t.Errorf("%s: %+v, %v", s, got, err)
		}
	}
	for _, s := range []string{
		"", "{name}", "*", "arn", "arn:*:ecs:*:*:cluster/", "arn:*:ecs:*:*:{name}", "arn:*:ecs:*:*:/{name}",
		"arn:aws:ecs:*:*:cluster/{name}", "arn:*:*:*:*:cluster/{name}", "arn:*:ecs:eu-west-1:*:cluster/{name}", "arn:*:ecs:*:1:cluster/{name}",
		"arn:*:ecs:*:cluster/{name}", " arn:*:ecs:*:*:cluster/{name}", "arn:*:ecs:*:*:cluster/{name} ", "arn:*:ecs:*:*:cluster/{name}\n",
		"arn:*:ecs:*:*:cluster/{id}", "arn:*:ecs:*:*:cluster/{name}{name}", "arn:*:ecs:*:*:cluster/{name}/*", "arn:*:ecs:*:*:cluster//{name}",
		"arn:*:ecs:*:*:clu*er/{name}", "arn:*:ecs:*:*:.+/{name}", "arn:*:ecs:*:*:cluster/{name}[]", "arn:*:ecs:*:*:cluster/{name}[:]",
		"arn:*:ecs:*:*:cluster/{name}[:*", "arn:*:ecs:*:*:cluster/{name}:*]", "arn:*:ecs:*:*:cluster/{name}[*]", "arn:*:ecs:*:*:cluster/{name}[:?*]",
		"arn:*:ecs:*:*:cluster/{name}[:**]", "arn:*:ecs:*:*:cluster/{name}[:x]", "arn:*:ecs:*:*:cluster/{name}[:*][:*]", "arn:*:ecs:*:*:cluster/{name}[é*]",
	} {
		if got, err := parseARNName(s); err == nil {
			t.Errorf("%q is read as %+v", s, got)
		}
		if _, err := Parse([]byte("version: 1\nrules:\n  - type: aws_x\n    arn_name: \"" + strings.ReplaceAll(s, "\n", `\n`) + "\"\n")); err == nil || !strings.Contains(err.Error(), "arn_name") {
			t.Errorf("%q in a policy: %v", s, err)
		}
	}
	if _, err := Parse([]byte("version: 1\nrules:\n  - type: aws_x\n    same_as: aws_y\n    arn_name: \"" + ecsARNs + "\"\n")); err == nil || !strings.Contains(err.Error(), "same_as") {
		t.Errorf("beside same_as: %v", err)
	}
}

func TestReadARNName(t *testing.T) {
	const fn = "arn:aws:lambda:eu-west-1:123456789012:function:f"
	const secret = "arn:aws:secretsmanager:eu-west-1:123456789012:secret:"
	refused := reading{}
	tests := []struct {
		pattern, value string
		want           reading
		err            bool
	}{
		{lambdaARNs, "f", reading{names: []string{"f"}}, false},
		{lambdaARNs, fn, reading{names: []string{"f"}, whole: true}, false},
		{lambdaARNs, fn + ":live", reading{names: []string{"f"}, arns: []string{fn}, whole: true}, false},
		{lambdaARNs, fn + ":$LATEST", reading{names: []string{"f"}, arns: []string{fn}, whole: true}, false},
		{lambdaARNs, "f:live", reading{names: []string{"f"}}, false},
		{lambdaARNs, "function:f", reading{names: []string{"f", "function"}}, false},
		{lambdaARNs, "123456789012:function:f", reading{names: []string{"f"}}, false},
		{lambdaARNs, "123456789012:function:f:live", reading{names: []string{"f"}}, false},
		{lambdaARNs, "us-gov-west-1:123456789012:function:f", reading{names: []string{"f"}}, false},
		{lambdaARNs, "arn:aws:lambda:::function:f", reading{names: []string{"f"}}, false}, // not whole
		// Fields that are left out in the middle, or the kind.
		{lambdaARNs, "arn:aws:lambda:function:f", refused, true},
		{lambdaARNs, "arn:aws:lambda:eu-west-1:function:f", refused, true},
		{lambdaARNs, "arn:aws:lambda:123456789012:function:f:live", refused, true},
		{lambdaARNs, "arn:aws:lambda:eu-west-1:123456789012:f", refused, true},
		{lambdaARNs, "arn:aws:lambda:eu-west-1:123456789012:f:live", refused, true},
		{lambdaARNs, "arn:aws:lambda:eu-west-1:function:runtime/f", refused, true},
		{lambdaARNs, "arn:aws:states:eu-west-1:function:f", refused, true},
		{lambdaARNs, "123456789012:f", refused, true},
		{lambdaARNs, "eu-west-1:123456789012:f", refused, true},
		{lambdaARNs, "eu-west-1:f", refused, true},
		{lambdaARNs, "eu-west-1:function:f", reading{names: []string{"f"}}, false},
		{lambdaARNs, "arn:aws:lambda:eu-west-1:123456789012:layer:f", refused, true}, // no slash: it could be f, or its version
		{lambdaARNs, "a:b:c", refused, true},
		// Something else.
		{lambdaARNs, "arn:aws:lambda:eu-west-1::runtime/abc", refused, false},
		{lambdaARNs, "arn:aws:states:eu-west-1:123456789012:stateMachine:f", refused, false},

		{ecsARNs, "main", reading{names: []string{"main"}}, false},
		{ecsARNs, "arn:aws-cn:ecs:cn-north-1:123456789012:cluster/main", reading{names: []string{"main"}, whole: true}, false},
		{ecsARNs, "arn:aws:ecs:eu-west-1:123456789012:service/main/web", refused, false},
		{ecsARNs, "main:x", refused, true},

		// The alias of a key does not tell the key. A secret can be called so.
		{kmsARNs, "1234abcd-12ab-34cd-56ef-1234567890ab", reading{names: []string{"1234abcd-12ab-34cd-56ef-1234567890ab"}}, false},
		{kmsARNs, "alias/app", refused, true},
		{kmsARNs, "arn:aws:kms:eu-west-1:123456789012:alias/app", refused, true},
		{kmsARNs, "arn:aws:s3:::alias/app", refused, false}, // of another service
		{secretARNs, "alias/app", reading{names: []string{"alias/app"}}, false},

		{secretARNs, "app/db", reading{names: []string{"app/db"}}, false},
		{secretARNs, "app-abcdef", reading{names: []string{"app-abcdef"}}, false}, // the name itself: no ARN ends here
		{secretARNs, secret + "app-aB3dEf", reading{names: []string{"app-aB3dEf", "app"}, arns: []string{secret + "app"}, whole: true}, false},
		{secretARNs, secret + "app", reading{names: []string{"app"}, whole: true}, false},
		{secretARNs, secret + "my-secret-aB3dEf", reading{names: []string{"my-secret-aB3dEf", "my-secret"}, arns: []string{secret + "my-secret"}, whole: true}, false},
		{secretARNs, secret + "app-aB3_Ef", reading{names: []string{"app-aB3_Ef"}, whole: true}, false},
		{secretARNs, secret + "-aB3dEf", reading{names: []string{"-aB3dEf"}, whole: true}, false},
		{secretARNs, secret + "app-aB3dEf:password::", refused, true},

		// A bucket, and what leads to one without saying to which.
		{s3ARNs, "logs", reading{names: []string{"logs"}}, false},
		{s3ARNs, "logs.example.com", reading{names: []string{"logs.example.com"}}, false},
		{s3ARNs, "logs--euw1-az1--x-s3", reading{names: []string{"logs--euw1-az1--x-s3"}}, false}, // a directory bucket
		{s3ARNs, "arn:aws:s3:::logs", reading{names: []string{"logs"}}, false},
		{s3ARNs, "arn:aws:s3:eu-west-1:123456789012:accesspoint/ap", refused, true},
		{s3ARNs, "arn:aws:s3:eu-west-1:123456789012:accesspoint:ap", refused, true},
		{s3ARNs, "arn:aws:s3::123456789012:accesspoint/ap.mrap", refused, true},
		{s3ARNs, "arn:aws:s3:::logs/key", refused, true},
		{s3ARNs, "arn:aws:s3:::a:b", refused, true},
		{s3ARNs, "arn:aws:s3:::", refused, true},
		{s3ARNs, "a:b", refused, true},
		{s3ARNs, "ap-hrzrlukc5m36ft7okagglf3gmwluquse1b-s3alias", refused, true},
		{s3ARNs, "ap--ol-s3", refused, true},
		{s3ARNs, "ap--euw1-az1--xa-s3", refused, true},
		{s3ARNs, "arn:aws:s3express:eu-west-1:123456789012:bucket/logs--euw1-az1--x-s3", refused, false}, // the bucket itself, in another form
		{s3ARNs, "arn:aws:s3express:eu-west-1:123456789012:accesspoint/ap--euw1-az1--xa-s3", refused, true},
		{s3ARNs, "arn:aws:s3-object-lambda:eu-west-1:123456789012:accesspoint/ap", refused, true},
		{s3ARNs, "arn:aws:sqs:eu-west-1:123456789012:accesspoint", refused, false},
		{ecsARNs, "main-s3alias", reading{names: []string{"main-s3alias"}}, false},

		// Hostile values.
		{lambdaARNs, "arn:", refused, true},
		{lambdaARNs, "arn:::::", refused, true},
		{lambdaARNs, ":", refused, true},
		{lambdaARNs, ":::::::", refused, true},
		{lambdaARNs, ":f", refused, true},
		{lambdaARNs, "arn:aws:lambda:eu-west-1:123456789012:function:", refused, true},
		{lambdaARNs, "arn:aws:lambda:eu-west-1:123456789012:function::live", refused, true},
		{lambdaARNs, "function:", reading{names: []string{"function"}}, false},
		{ecsARNs, "main\narn:aws:ecs", refused, true},
		{ecsARNs, "main\n", reading{names: []string{"main\n"}}, false},
	}
	for _, tt := range tests {
		p, err := parseARNName(tt.pattern)
		if err != nil {
			t.Fatal(err)
		}
		got, err := p.read(tt.value)
		if !reflect.DeepEqual(got, tt.want) || (err != nil) != tt.err {
			t.Errorf("%q: %+v, %v; want %+v, error %t", tt.value, got, err, tt.want, tt.err)
		}
		if err != nil && err != errARNForm {
			t.Errorf("%q: the error is not the one without a value: %v", tt.value, err)
		}
	}
}

// Values are what a configuration says: reading a very long one takes time in
// proportion to it. A matcher that goes back would need hours for these.
func TestReadARNNameOfLongValues(t *testing.T) {
	const n = 4 << 20
	start := time.Now()
	for _, pattern := range []string{lambdaARNs, secretARNs, ecsARNs, s3ARNs} {
		p, _ := parseARNName(pattern)
		for _, value := range []string{
			strings.Repeat(":", n), strings.Repeat("a", n), strings.Repeat("arn:", n/4), strings.Repeat("function:", n/9),
			strings.Repeat("us-east-1:", n/10), "arn:aws:lambda:eu-west-1:123456789012:function:" + strings.Repeat("a:", n/2),
			"arn:aws:secretsmanager:eu-west-1:123456789012:secret:" + strings.Repeat("-abcdef", n/7), strings.Repeat("\n", n),
		} {
			p.read(value)
		}
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("%s", took)
	}
}

// meet reports whether two changes conflict, asked both ways.
func meet(t *testing.T, p *Policy, a, b Change) bool {
	t.Helper()
	var sides [2]*footprint.Footprint
	for i, c := range []Change{a, b} {
		fp, err := footprint.New(mustClaims(t, p, c))
		if err != nil {
			t.Fatal(err)
		}
		sides[i] = fp
	}
	one, other := len(footprint.Conflicts(sides[0], sides[1])) > 0, len(footprint.Conflicts(sides[1], sides[0])) > 0
	if one != other {
		t.Errorf("%s and %s: a conflict one way only", a.Address, b.Address)
	}
	return one
}

// newChild is a new resource that names its parent.
func newChild(typ string, after object) Change {
	return Change{Address: typ + ".x", Type: typ, Provider: awsProvider, After: after, AfterUnknown: object{"id": true, "arn": true}}
}

// Every form in which the types of the built-in policy name one parent meets
// every other form, in a child that takes the parent or a place of it for
// itself, and the parent. Children that commute still go side by side, and an
// object with another name is met by none.
func TestBuiltinAWSOneParentInTwoForms(t *testing.T) {
	policy := builtinPolicy(t)
	const region = ":eu-west-1:123456789012:"
	const (
		fn      = "arn:aws:lambda" + region + "function:f"
		key     = "arn:aws:kms" + region + "key/1234abcd"
		cluster = "arn:aws:ecs" + region + "cluster/main"
		secret  = "arn:aws:secretsmanager" + region + "secret:app"
		db      = "arn:aws:rds" + region + "db:db1"
	)
	existing := func(typ string, values object) Change {
		return Change{Address: typ + ".parent", Type: typ, Provider: awsProvider, Before: values, After: values}
	}
	tests := []struct {
		parent    Change
		forms     []string              // of one parent
		others    []string              // of other objects
		alone     []func(string) Change // children of which a parent has one
		commuting func(name string, form string) Change
	}{
		{
			existing("aws_lambda_function", object{"id": "f", "arn": fn, "function_name": "f"}),
			[]string{"f", fn, fn + ":live", "f:live", "123456789012:function:f"},
			[]string{"g", strings.Replace(fn, "function:f", "function:g", 1), "g:f"},
			[]func(string) Change{
				func(v string) Change { return newChild("aws_lambda_function_url", object{"function_name": v}) },
				func(v string) Change {
					return newChild("aws_lambda_function_event_invoke_config", object{"function_name": v})
				},
				func(v string) Change {
					return newChild("aws_lambda_provisioned_concurrency_config", object{"function_name": v})
				},
				func(v string) Change {
					return newChild("aws_lambda_permission", object{"function_name": v, "statement_id": "s"})
				},
				func(v string) Change { return newChild("aws_lambda_alias", object{"function_name": v, "name": "live"}) },
			},
			func(name, v string) Change {
				return newChild("aws_lambda_permission", object{"function_name": v, "statement_id": name})
			},
		},
		{
			existing("aws_kms_key", object{"id": "1234abcd", "arn": key}),
			[]string{"1234abcd", key},
			[]string{"5678abcd", strings.Replace(key, "key/1234", "key/5678", 1)},
			[]func(string) Change{
				func(v string) Change { return newChild("aws_kms_key_policy", object{"key_id": v}) },
				func(v string) Change { return newChild("aws_kms_grant", object{"key_id": v, "name": "g"}) },
			},
			func(name, v string) Change {
				return newChild("aws_kms_alias", object{"target_key_id": v, "name": "alias/" + name})
			},
		},
		{
			existing("aws_ecs_cluster", object{"id": cluster, "arn": cluster, "name": "main"}),
			[]string{"main", cluster},
			[]string{"other", strings.Replace(cluster, "main", "other", 1)},
			[]func(string) Change{
				func(v string) Change { return newChild("aws_ecs_service", object{"cluster": v, "name": "web"}) },
				func(v string) Change {
					return newChild("aws_ecs_cluster_capacity_providers", object{"cluster_name": v})
				},
			},
			func(name, v string) Change { return newChild("aws_ecs_service", object{"cluster": v, "name": name}) },
		},
		{
			existing("aws_secretsmanager_secret", object{"id": secret + "-aB3dEf", "arn": secret + "-aB3dEf", "name": "app"}),
			[]string{"app", secret, secret + "-aB3dEf"},
			[]string{"db", strings.Replace(secret, ":app", ":db", 1) + "-aB3dEf"},
			[]func(string) Change{
				func(v string) Change { return newChild("aws_secretsmanager_secret_version", object{"secret_id": v}) },
				func(v string) Change { return newChild("aws_secretsmanager_secret_policy", object{"secret_arn": v}) },
				func(v string) Change { return newChild("aws_secretsmanager_secret_rotation", object{"secret_id": v}) },
			},
			nil,
		},
		{
			existing("aws_db_instance", object{"id": "db-ABC", "arn": db, "identifier": "db1"}),
			[]string{"db1", db},
			[]string{"db2"},
			nil,
			func(name, v string) Change {
				return newChild("aws_db_snapshot", object{"db_instance_identifier": v, "db_snapshot_identifier": name})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.parent.Type, func(t *testing.T) {
			children := slices.Clone(tt.alone)
			if tt.commuting != nil {
				children = append(children, func(v string) Change { return tt.commuting("a", v) })
			}
			for _, a := range tt.forms {
				for i, one := range children {
					if !meet(t, policy, one(a), tt.parent) {
						t.Errorf("%s of %s and a change of it do not meet", one(a).Type, a)
					}
					for _, b := range tt.forms {
						if i < len(tt.alone) && !meet(t, policy, one(a), one(b)) {
							t.Errorf("two %s, of %s and of %s, do not meet", one(a).Type, a, b)
						}
					}
					for _, b := range tt.others {
						if i < len(tt.alone) && meet(t, policy, one(a), one(b)) || meet(t, policy, one(b), tt.parent) {
							t.Errorf("%s of %s meets that of %s, or the parent does", one(a).Type, a, b)
						}
					}
				}
				for _, b := range tt.forms {
					if tt.commuting != nil && meet(t, policy, tt.commuting("a", a), tt.commuting("b", b)) {
						t.Errorf("two children, of %s and of %s, wait for each other", a, b)
					}
				}
			}
		})
	}
}

// Two objects of one name, in two regions: whoever has the name alone meets
// both, and two that have an ARN each do not meet in a place that only one can
// have. A change of the object itself and a child do, which is the price.
func TestSameNameInTwoRegions(t *testing.T) {
	policy := builtinPolicy(t)
	cluster := func(region string) string { return "arn:aws:ecs:" + region + ":123456789012:cluster/main" }
	service := func(in string) Change { return newChild("aws_ecs_service", object{"cluster": in, "name": "web"}) }
	parent := func(region string) Change {
		v := object{"id": cluster(region), "arn": cluster(region), "name": "main"}
		return Change{Address: "aws_ecs_cluster." + region, Type: "aws_ecs_cluster", Provider: awsProvider, Before: v, After: v}
	}
	if meet(t, policy, service(cluster("eu-west-1")), service(cluster("us-east-1"))) {
		t.Error("one service in each of two regions wait for each other")
	}
	if !meet(t, policy, service("main"), service(cluster("us-east-1"))) || !meet(t, policy, service("main"), service(cluster("eu-west-1"))) {
		t.Error("the name does not tell the region, and must meet both")
	}
	if !meet(t, policy, parent("eu-west-1"), service(cluster("us-east-1"))) {
		t.Error("documented to wait (DESIGN.md 13.4); if that has changed, so must the documents")
	}
	for _, c := range mustClaims(t, policy, service(cluster("eu-west-1"))) {
		named := !strings.Contains(string(c.Key), "eu-west-1")
		if named != strings.Contains(c.Reason, "in another account or region") || strings.Contains(c.Reason, "main") {
			t.Errorf("%s: %s", c.Key, c.Reason)
		}
	}
}

// A place that some rule shares in mode c: a claim that is weaker for ARNs
// would then miss it, so it stays w.
func TestPlaceThatARuleShares(t *testing.T) {
	const rules = `version: 1
rules:
  - type: aws_ecs_cluster
    arn_name: "arn:*:ecs:*:*:cluster/{name}"
  - type: aws_a
    touches:
      - { attribute: cluster, as: aws_ecs_cluster, mode: c }
      - { attributes: [cluster, name], as: place, mode: w }
  - type: aws_b
    touches:
      - { attribute: cluster, as: aws_ecs_cluster, mode: c }
      - { attributes: [cluster, name], as: place, mode: c }
`
	policy := mustParse(t, rules)
	in := func(typ, cluster string) Change { return newChild(typ, object{"cluster": cluster, "name": "n"}) }
	const arn = "arn:aws:ecs:eu-west-1:123456789012:cluster/main"
	if !meet(t, policy, in("aws_a", arn), in("aws_b", "main")) || !meet(t, policy, in("aws_a", "main"), in("aws_b", arn)) {
		t.Error("the two forms of one place do not meet")
	}
	if meet(t, policy, in("aws_b", arn), in("aws_b", "main")) {
		t.Error("two shared claims wait for each other")
	}
}

// The URL of a function adds statements with fixed names to its policy, so a
// permission meets it, in whichever form each names the function, and also where
// an older version reserved the URL. Permissions go side by side.
func TestPermissionsAndTheURLOfAFunction(t *testing.T) {
	policy := builtinPolicy(t)
	const fn = "arn:aws:lambda:eu-west-1:123456789012:function:f"
	permission := func(v string) Change {
		return newChild("aws_lambda_permission", object{"function_name": v, "statement_id": "s-" + v})
	}
	for _, a := range []string{"f", fn, fn + ":live"} {
		for _, b := range []string{"f", fn, fn + ":live"} {
			if !meet(t, policy, permission(a), newChild("aws_lambda_function_url", object{"function_name": b})) {
				t.Errorf("a permission for %s and the URL of %s do not meet", a, b)
			}
		}
		if meet(t, policy, permission(a), permission("f:2")) {
			t.Errorf("two permissions wait: %s", a)
		}
		if meet(t, policy, permission(a), newChild("aws_lambda_function_url", object{"function_name": "g"})) {
			t.Errorf("a permission for %s meets the URL of another function", a)
		}
	}
	old, err := footprint.New([]footprint.Claim{{Key: footprint.Real("aws", "aws_lambda_function_url", "f"), Mode: footprint.Write}})
	if err != nil {
		t.Fatal(err)
	}
	now, err := footprint.New(mustClaims(t, policy, permission(fn)))
	if err != nil {
		t.Fatal(err)
	}
	if len(footprint.Conflicts(now, old)) == 0 {
		t.Error("a permission does not meet the URL that v0.4.1 reserved")
	}
}

// What cannot be read, or not be seen, is no reason to claim less.
func TestARNNameInDoubt(t *testing.T) {
	policy := builtinPolicy(t)
	const strange = "arn:aws:lambda:eu-west-1:function:private"
	for name, c := range map[string]Change{
		"a parent":   newChild("aws_lambda_event_source_mapping", object{"function_name": strange}),
		"a domain":   newChild("aws_lambda_function_url", object{"function_name": strange}),
		"the object": {Address: "aws_lambda_function.x", Type: "aws_lambda_function", Provider: awsProvider, Before: object{"id": "f", "arn": strange, "function_name": "f"}},
	} {
		claims, why := policy.Keys(c)
		if claims != nil || !strings.HasPrefix(why, c.Address+": ") || !strings.Contains(why, "name") && !strings.Contains(why, "arn") || strings.Contains(why, "private") || strings.Contains(why, "eu-west-1") {
			t.Errorf("%s: %v, %q", name, claims, why)
		}
		if unfit := policy.Unfit(c); len(unfit) != 0 {
			t.Errorf("%s: the rule fits the type, and the value is strange: %v", name, unfit)
		}
	}
	// Unknown and sensitive are what they were.
	unknown := newChild("aws_lambda_function_url", object{})
	unknown.AfterUnknown = object{"id": true, "function_name": true}
	if _, why := policy.Keys(unknown); !strings.Contains(why, whyUnknown) {
		t.Errorf("unknown: %q", why)
	}
	unknown.OwnCreate = func(string) bool { return true }
	if claims, why := policy.Keys(unknown); why != "" || len(claims) != 0 {
		t.Errorf("unknown, of a parent that the plan creates: %v, %q", claims, why)
	}
	sensitive := newChild("aws_lambda_function_url", object{"function_name": "private"})
	sensitive.AfterSensitive = object{"function_name": true}
	if _, why := policy.Keys(sensitive); !strings.Contains(why, whySensitive) || strings.Contains(why, "private") {
		t.Errorf("sensitive: %q", why)
	}
	// An alias stands for a key and does not tell which.
	for _, alias := range []string{"alias/private", "arn:aws:kms:eu-west-1:123456789012:alias/private"} {
		c := newChild("aws_kms_grant", object{"key_id": alias, "name": "g"})
		if claims, why := policy.Keys(c); claims != nil || !strings.HasPrefix(why, c.Address+": key_id "+whyForm) || strings.Contains(why, "private") {
			t.Errorf("an alias where a key is named: %v, %q", claims, why)
		}
	}
	// An access point leads to a bucket, and does not say to which.
	for _, bucket := range []string{"arn:aws:s3:eu-west-1:123456789012:accesspoint/private", "arn:aws:s3-object-lambda:eu-west-1:123456789012:accesspoint/private", "private-s3alias"} {
		c := newChild("aws_s3_object", object{"bucket": bucket, "key": "k"})
		if claims, why := policy.Keys(c); claims != nil || !strings.HasPrefix(why, c.Address+": bucket "+whyForm) || strings.Contains(why, "private") {
			t.Errorf("an access point where a bucket is named: %v, %q", claims, why)
		}
	}
	byARN, byName := newChild("aws_s3_object", object{"bucket": "arn:aws:s3:::logs", "key": "k"}), newChild("aws_s3_bucket_object", object{"bucket": "logs", "key": "k"})
	if !meet(t, policy, byARN, byName) || !meet(t, policy, byARN, Change{Address: "aws_s3_bucket.b", Type: "aws_s3_bucket", Provider: awsProvider, Before: object{"id": "logs", "bucket": "logs"}}) {
		t.Error("an object in a bucket that is named by its ARN does not meet the bucket, or the same object by the name")
	}
	directory := object{"id": "logs--euw1-az1--x-s3", "arn": "arn:aws:s3express:eu-west-1:123456789012:bucket/logs--euw1-az1--x-s3", "bucket": "logs--euw1-az1--x-s3"}
	mustClaims(t, policy, Change{Address: "aws_s3_directory_bucket.b", Type: "aws_s3_directory_bucket", Provider: awsProvider, Before: directory, After: directory})
	// The ARN of another kind keeps the one key that it has.
	runtime := newChild("aws_lambda_resource_policy", object{"resource_arn": "arn:aws:lambda:eu-west-1::runtime/abc"})
	if claims := mustClaims(t, policy, runtime); len(claims) != 1 {
		t.Errorf("a runtime: %v", claims)
	}
}

// A rule of the repository replaces the built-in one as a whole, its arn_name
// included.
func TestMergeARNName(t *testing.T) {
	base := mustParse(t, "version: 1\nrules:\n  - type: aws_x\n    arn_name: \"arn:*:x:*:*:thing/{name}\"\n")
	arn := Change{Address: "aws_x.a", Type: "aws_x", Provider: awsProvider, Before: object{"id": "arn:aws:x:eu-west-1:123456789012:thing/n"}}
	if n := len(mustClaims(t, Merge(base, mustParse(t, "version: 1\n")), arn)); n != 2 {
		t.Errorf("%d claims, want the ARN and the name", n)
	}
	if n := len(mustClaims(t, Merge(base, mustParse(t, "version: 1\nrules:\n  - type: aws_x\n")), arn)); n != 1 {
		t.Errorf("%d claims, want the ARN alone", n)
	}
}

// The types that make one kind of object share its names (issues 158 and 67).
func TestBuiltinAWSSharedNames(t *testing.T) {
	policy := builtinPolicy(t)
	for attribute, types := range map[string][]string{
		"cluster_identifier":                {"aws_rds_cluster", "aws_docdb_cluster", "aws_neptune_cluster"},
		"identifier":                        {"aws_db_instance", "aws_rds_cluster_instance", "aws_docdb_cluster_instance", "aws_neptune_cluster_instance"},
		"domain_name":                       {"aws_opensearch_domain", "aws_elasticsearch_domain"},
		"db_cluster_snapshot_identifier":    {"aws_db_cluster_snapshot", "aws_docdb_cluster_snapshot", "aws_neptune_cluster_snapshot"},
		"name of a subnet group":            {"aws_db_subnet_group", "aws_docdb_subnet_group", "aws_neptune_subnet_group"},
		"name of a cluster parameter group": {"aws_rds_cluster_parameter_group", "aws_docdb_cluster_parameter_group", "aws_neptune_cluster_parameter_group"},
		"name of a parameter group":         {"aws_db_parameter_group", "aws_neptune_parameter_group"},
	} {
		attribute, kind, _ := strings.Cut(attribute, " of ")
		create := func(typ, name string) Change {
			after := object{attribute: name}
			if strings.HasSuffix(typ, "_cluster_instance") {
				after["cluster_identifier"] = "in-" + typ
			}
			if strings.HasSuffix(typ, "_cluster_snapshot") {
				after["db_cluster_identifier"] = "of-" + typ
			}
			return newChild(typ, after)
		}
		for _, a := range types {
			for _, b := range types {
				if !meet(t, policy, create(a, "x"), create(b, "x")) {
					t.Errorf("two creates of one %s, as %s and as %s, do not collide", attribute, a, b)
				}
				if meet(t, policy, create(a, "x"), create(b, "y")) {
					t.Errorf("creates of two %s, as %s and as %s, wait for each other", attribute, a, b)
				}
			}
			// An import by the name can find any of them.
			if rule, _ := policy.Rule(a); len(rule.ImportCheck) == 0 && kind != "a subnet group" {
				t.Errorf("%s shares its names, and recover would take an object of another type for it", a)
			}
		}
	}
	for _, typ := range []string{"aws_docdb_cluster", "aws_neptune_cluster"} {
		// What v0.4.1 reserved for these types, which had no rule: the ID.
		for _, part := range []string{"_snapshot", "_parameter_group"} {
			v := object{"id": "x", "name": "x", "db_cluster_snapshot_identifier": "x", "db_cluster_identifier": nil}
			c := Change{Address: typ + part + ".x", Type: typ + part, Provider: awsProvider, Before: v, After: v}
			for _, claim := range mustClaims(t, mustParse(t, "version: 1\n"), c) {
				if !slices.ContainsFunc(mustClaims(t, policy, c), func(now footprint.Claim) bool { return now.Key == claim.Key && now.Mode == claim.Mode }) {
					t.Errorf("%s: the key %s is no longer made", c.Address, claim.Key)
				}
			}
		}
		member := newChild(typ+"_instance", object{"identifier": "i", "cluster_identifier": "x"})
		cluster := object{"id": "x", "cluster_identifier": "x"}
		if !meet(t, policy, member, Change{Address: typ + ".x", Type: typ, Provider: awsProvider, Before: cluster, After: cluster}) {
			t.Errorf("a new instance and a change of its %s do not meet", typ)
		}
	}
}

// A transaction that v0.3.3 or older reserved has the values as they stood. A
// change that names the object in another form meets it where the new keys
// have that form.
func TestReservedBeforeARNName(t *testing.T) {
	policy := builtinPolicy(t)
	const fn = "arn:aws:lambda:eu-west-1:123456789012:function:f"
	for _, tt := range []struct {
		reserved, planned string
		want              bool
	}{
		{"f", fn, true},
		{"f", fn + ":live", true},
		{fn, fn + ":live", true},
		{fn, "f", false}, // documented (DESIGN.md 13.4): until that transaction has ended
	} {
		old, err := footprint.New([]footprint.Claim{{Key: footprint.Real("aws", "aws_lambda_function", tt.reserved), Mode: footprint.Write}})
		if err != nil {
			t.Fatal(err)
		}
		now, err := footprint.New(mustClaims(t, policy, newChild("aws_lambda_event_source_mapping", object{"function_name": tt.planned})))
		if err != nil {
			t.Fatal(err)
		}
		if got := len(footprint.Conflicts(now, old)) > 0; got != tt.want {
			t.Errorf("%s, with %s reserved before: a conflict: %t, want %t", tt.planned, tt.reserved, got, tt.want)
		}
	}
}

func TestParseImportCheck(t *testing.T) {
	const head = "version: 1\nrules:\n  - type: aws_x\n"
	p := mustParse(t, head+"    natural_key: [name]\n    import_id: \"{name}\"\n    import_check: [engine, mode]\n")
	if rule, _ := p.Rule("aws_x"); !slices.Equal(rule.ImportCheck, []string{"engine", "mode"}) {
		t.Errorf("%+v", rule)
	}
	for name, text := range map[string]string{
		"no natural key": "    import_id: \"{name}\"\n    import_check: [engine]\n",
		"no import ID":   "    natural_key: [name]\n    import_check: [engine]\n",
		"a nested path":  "    natural_key: [name]\n    import_id: \"{name}\"\n    import_check: [a.b]\n",
		"no list":        "    natural_key: [name]\n    import_id: \"{name}\"\n    import_check: engine\n",
		"twice":          "    natural_key: [name]\n    import_id: \"{name}\"\n    import_check: [a, a]\n",
	} {
		if _, err := Parse([]byte(head + text)); err == nil || !strings.Contains(err.Error(), "import_check") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Each value with a part behind its name doubles the keys of an entry. A
// policy that asks for too many is refused, by itself or with the other file.
func TestTooManyParts(t *testing.T) {
	rules := func(n int, field string) string {
		var names, touches strings.Builder
		for i := range n {
			if i > 0 {
				names.WriteString(", ")
			}
			names.WriteString("a" + strconv.Itoa(i))
			touches.WriteString("      - { attribute: a" + strconv.Itoa(i) + ", as: aws_s, mode: c }\n")
		}
		if field == "natural_key" {
			return "  - type: aws_x\n    natural_key: [" + names.String() + "]\n    touches:\n" + touches.String()
		}
		return "  - type: aws_x\n    touches:\n" + touches.String() + "      - { attributes: [" + names.String() + "], as: place, mode: w }\n"
	}
	for _, pattern := range []string{secretARNs, lambdaARNs, ecsARNs} {
		described := "  - type: aws_s\n    arn_name: \"" + pattern + "\"\n"
		other := mustParse(t, "version: 1\nrules:\n"+described)
		for _, field := range []string{"natural_key", "attributes"} {
			for _, n := range []int{maxTails, maxTails + 1} {
				want := n > maxTails && pattern != ecsARNs // that one has a single form
				_, err := Parse([]byte("version: 1\nrules:\n" + described + rules(n, field)))
				if (err != nil) != want || want && !strings.Contains(err.Error(), "line 5: ") {
					t.Errorf("%s, %d in %s: %v", pattern, n, field, err)
				}
				if err := Merge(other, mustParse(t, "version: 1\nrules:\n"+rules(n, field))).Check(); (err != nil) != want {
					t.Errorf("%s, %d in %s, from two files: %v", pattern, n, field, err)
				}
			}
		}
	}
	if err := builtinPolicy(t).Check(); err != nil {
		t.Error(err)
	}
}
