package verify

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// recorded is a planned change of e2e/predicted, with the keys that v0.3.3
// made of it.
type recorded struct {
	Step, Address, Type string
	Before, After       object
	Unknown, Sensitive  any
	SensitiveBefore     any      `json:"sensitive_before"`
	OwnCreate           []string `json:"own_create"`
	Generated           []string
	Keys                []string // "<mode> <key>"
	Exclusive           bool
}

const recordedFile = "testdata/aws-keys-v0.3.3.jsonl"

func loadRecorded(t *testing.T) []recorded {
	t.Helper()
	data, err := os.ReadFile(recordedFile)
	if err != nil {
		t.Fatal(err)
	}
	var out []recorded
	for i, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		if i == 0 {
			continue // the note
		}
		var r recorded
		d := json.NewDecoder(bytes.NewReader(line))
		d.UseNumber()
		if err := d.Decode(&r); err != nil {
			t.Fatalf("%s:%d: %v", recordedFile, i+1, err)
		}
		out = append(out, r)
	}
	return out
}

// later are attributes that a rule names since, and that the record was cut down
// by: for each address, what the configuration in e2e/predicted/cases gives them.
// "unset" stands for an argument that it leaves out, which a creation does not
// know and which is empty afterwards.
var later = map[string]object{
	"aws_vpc_endpoint.a":         {"route_table_ids": "unset"},
	"aws_vpc_endpoint.child":     {"route_table_ids": []any{"rtb-a"}},
	"aws_vpc_endpoint.interface": {"route_table_ids": "unset"},
	"aws_route53_zone.a":         {"vpc": []any{}},
	"aws_route53_zone.private":   {"vpc": []any{object{"vpc_id": "vpc-a"}}},
	"aws_elasticache_cluster.a":  {"replication_group_id": "attempt-group"},
}

func (r recorded) change() Change {
	for name, value := range later[r.Address] {
		if value == "unset" && r.Before == nil {
			unknown, _ := r.Unknown.(object)
			unknown[name], r.Generated = true, append(r.Generated, name)
			continue
		}
		if value == "unset" {
			value = nil
		}
		for _, side := range []object{r.Before, r.After} {
			if side != nil {
				side[name] = value
			}
		}
	}
	c := Change{
		Address: r.Address, Type: r.Type, Provider: awsProvider,
		AfterUnknown: r.Unknown, BeforeSensitive: r.SensitiveBefore, AfterSensitive: r.Sensitive,
		OwnCreate: func(a string) bool { return slices.Contains(r.OwnCreate, a) },
		Generated: func(a string) bool { return slices.Contains(r.Generated, a) },
	}
	if r.Before != nil {
		c.Before = r.Before
	}
	if r.After != nil {
		c.After = r.After
	}
	return c
}

// The types that got a `same_as` after v0.3.3. What that version reserved under
// their own name is met by a change of today, by the object and by its name,
// because the keys are made under both names (DESIGN.md 13.4). It is not met by
// the type as a whole, which strict mode reserves for a type without a rule:
// that claim stands for what no rule says, and these have one since.
func TestTypesThatGotAnotherName(t *testing.T) {
	policy := builtinPolicy(t)
	v := object{"id": "x", "identifier": "x", "cluster_identifier": "x", "domain_name": "x"}
	for _, typ := range []string{"aws_docdb_cluster", "aws_docdb_cluster_instance", "aws_elasticsearch_domain", "aws_neptune_cluster", "aws_neptune_cluster_instance"} {
		now, err := footprint.New(mustClaims(t, policy, Change{Address: typ + ".x", Type: typ, Provider: awsProvider, Before: v, After: v}))
		if err != nil {
			t.Fatal(err)
		}
		rule, _ := policy.Rule(typ)
		for key, want := range map[footprint.Key]bool{
			footprint.Real("aws", typ, "x"):                     true,
			footprint.Real("aws", typ, rule.NaturalKey[0]+"=x"): true,
			footprint.Type("aws", typ):                          false,
		} {
			old, err := footprint.New([]footprint.Claim{{Key: key, Mode: footprint.Write}})
			if err != nil {
				t.Fatal(err)
			}
			if got := len(footprint.Conflicts(now, old)) > 0; got != want {
				t.Errorf("%s meets %s: %t, want %t", typ, key, got, want)
			}
		}
	}
}

// Every key that v0.3.3 made for the changes of e2e/predicted is still made,
// in the same mode, whatever the type. A key that is gone is a conflict that
// nobody finds, now or with a transaction that an older version reserved.
// What came since is counted by type: a new kind of key is meant, or a mistake.
//
// There is no record of the types in notRecorded: all but one had no rule, and
// claimed their id and arn under their own type. TestTypesThatGotAnotherName and
// TestBuiltinAWSSharedNames have them.
func TestKeysOfV033(t *testing.T) {
	policy := builtinPolicy(t)
	seen, added := map[string]bool{}, map[string]int{}
	for _, r := range loadRecorded(t) {
		seen[r.Type] = true
		claims, why := policy.Keys(r.change())
		if (why != "") != r.Exclusive {
			t.Errorf("%s, %s: exclusive: %q; v0.3.3: %t", r.Step, r.Address, why, r.Exclusive)
			continue
		}
		var now []string
		for _, c := range claims {
			now = append(now, string(c.Mode)+" "+string(c.Key))
		}
		var before []string
		for _, key := range r.Keys {
			before = append(before, key)
			if !slices.Contains(now, key) {
				t.Errorf("%s, %s: the key %s is no longer made: %q", r.Step, r.Address, key, now)
			}
		}
		for _, key := range now {
			if !slices.Contains(before, key) {
				added[r.Type]++
			}
		}
	}
	for _, typ := range awsTypes(policy) {
		if !seen[typ] && !slices.Contains(notRecorded, typ) {
			t.Errorf("%s has a rule and no recorded change", typ)
		}
	}
	want := []string{
		// A name in two forms.
		"aws_db_instance", "aws_db_snapshot", "aws_ecs_cluster", "aws_ecs_cluster_capacity_providers", "aws_ecs_service",
		"aws_lambda_event_source_mapping", "aws_lambda_resource_policy",
		"aws_secretsmanager_secret", "aws_secretsmanager_secret_policy", "aws_secretsmanager_secret_rotation", "aws_secretsmanager_secret_version",
		// Another name for a type: a key under either name.
		"aws_alb", "aws_alb_listener", "aws_alb_listener_rule", "aws_alb_target_group", "aws_docdb_cluster", "aws_elasticsearch_domain",
		"aws_kms_external_key", "aws_kms_replica_external_key", "aws_kms_replica_key", "aws_neptune_cluster", "aws_rds_cluster_instance",
		"aws_s3_directory_bucket",
		// The user with each of the groups.
		"aws_iam_user_group_membership",
		// The URL of the function.
		"aws_lambda_permission",
		// The VPC of a private zone.
		"aws_route53_zone",
		// The one place of a VPC for a gateway of each kind.
		"aws_internet_gateway", "aws_internet_gateway_attachment", "aws_vpn_gateway", "aws_vpn_gateway_attachment", "aws_egress_only_internet_gateway",
		// The name without the VPC.
		"aws_security_group",
		// A record by what it is called without its zone.
		"aws_route53_record",
		// The route tables, and the replication group.
		"aws_vpc_endpoint", "aws_elasticache_cluster",
	}
	slices.Sort(want)
	var got []string
	for typ := range added {
		got = append(got, typ)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("new keys for %q, want %q", got, want)
	}
}

// What v0.4.1 reserved is met by what this version plans, for each rule and each
// form of a key that came since. The claims are those that the code of v0.4.1 made
// of a change of the object that is named first; they are not computed here.
func TestReservedByV041(t *testing.T) {
	const googleProvider, betaProvider = "registry.terraform.io/hashicorp/google", "registry.terraform.io/hashicorp/google-beta"
	policy := builtinPolicy(t)
	reserved := func(keys []string) *footprint.Footprint {
		var claims []footprint.Claim
		for _, k := range keys {
			mode, key, _ := strings.Cut(k, " ")
			claims = append(claims, footprint.Claim{Key: footprint.Key(key), Mode: footprint.Mode(mode)})
		}
		fp, err := footprint.New(claims)
		if err != nil {
			t.Fatal(err)
		}
		return fp
	}
	planned := func(c Change) *footprint.Footprint {
		c.Address = c.Type + ".new"
		if c.Provider == "" {
			c.Provider = awsProvider
		}
		fp, err := footprint.New(mustClaims(t, policy, c))
		if err != nil {
			t.Fatal(err)
		}
		return fp
	}
	for _, tt := range []struct {
		name string
		keys []string
		c    Change
	}{
		{"google-beta, and the object through google-beta", []string{"w real:google-beta/google_compute_network/projects/p/global/networks/n", "c real:google-beta/google_compute_network/*"},
			Change{Type: "google_compute_network", Provider: betaProvider, Before: object{"id": "projects/p/global/networks/n", "project": "p", "name": "n", "self_link": "https://www.googleapis.com/compute/v1/projects/p/global/networks/n"}}},
		{"google, and the object through google-beta", []string{"w real:google/google_compute_network/projects/p/global/networks/n", "c real:google/google_compute_network/*"},
			Change{Type: "google_compute_network", Provider: betaProvider, Before: object{"id": "projects/p/global/networks/n", "project": "p", "name": "n", "self_link": "https://www.googleapis.com/compute/v1/projects/p/global/networks/n"}}},
		{"a type that got same_as", []string{"w real:aws/aws_docdb_subnet_group/main", "w real:aws/aws_docdb_subnet_group/arn:aws:rds:eu-west-1:123456789012:subgrp:main", "c real:aws/aws_docdb_subnet_group/*"},
			Change{Type: "aws_docdb_subnet_group", Before: object{"id": "main", "arn": "arn:aws:rds:eu-west-1:123456789012:subgrp:main", "name": "main"}}},
		{"the type that same_as names", []string{"w real:aws/aws_db_subnet_group/name=main"},
			Change{Type: "aws_neptune_subnet_group", After: object{"name": "main"}, AfterUnknown: object{"id": true, "arn": true}}},
		{"a group, and a membership in it", []string{"w real:aws/aws_iam_group/ops", "w real:aws/aws_iam_group/arn:aws:iam::123456789012:group/ops", "w real:aws/aws_iam_group/name=ops"},
			Change{Type: "aws_iam_user_group_membership", After: object{"user": "u", "groups": []any{"dev", "ops"}}, AfterUnknown: object{"id": true}}},
		{"a URL, and a permission of its function", []string{"c real:aws/aws_lambda_function/f", "w real:aws/aws_lambda_function_url/f"},
			Change{Type: "aws_lambda_permission", After: object{"function_name": "f", "statement_id": "s"}, AfterUnknown: object{"id": true}}},
		{"a route table, and an endpoint with a route in it", []string{"w real:aws/aws_route_table/rtb-1", "w real:aws/aws_route_table/arn:aws:ec2:eu-west-1:123456789012:route-table/rtb-1", "c real:aws/aws_vpc/vpc-1"},
			Change{Type: "aws_vpc_endpoint", After: object{"vpc_id": "vpc-1", "route_table_ids": []any{"rtb-1"}}, AfterUnknown: object{"id": true, "arn": true}}},
		{"a VPC, and a private zone", []string{"w real:aws/aws_vpc/vpc-1", "w real:aws/aws_vpc/arn:aws:ec2:eu-west-1:123456789012:vpc/vpc-1"},
			Change{Type: "aws_route53_zone", After: object{"vpc": []any{object{"vpc_id": "vpc-1"}}}, AfterUnknown: object{"id": true, "arn": true}}},
		{"an instance, and a snapshot that names it in upper case", []string{"w real:aws/aws_db_instance/db-ABC", "w real:aws/aws_db_instance/arn:aws:rds:eu-west-1:123456789012:db:mydb", "w real:aws/aws_db_instance/mydb", "w real:aws/aws_db_instance/identifier=mydb"},
			Change{Type: "aws_db_snapshot", After: object{"db_instance_identifier": "MyDB", "db_snapshot_identifier": "s"}, AfterUnknown: object{"id": true}}},
		{"a record, and its whole name", []string{"c real:aws/aws_route53_zone/Z1", "w real:aws/aws_route53_record/zone_id=Z1,name=www,type=A"},
			Change{Type: "aws_route53_record", After: object{"zone_id": "Z1", "name": "WWW.example.com.", "type": "A"}, AfterUnknown: object{"id": true}}},
		{"a record, and the same one", []string{"c real:aws/aws_route53_zone/Z1", "w real:aws/aws_route53_record/zone_id=Z1,name=www.example.com,type=A"},
			Change{Type: "aws_route53_record", After: object{"zone_id": "Z1", "name": "www.example.com", "type": "A"}, AfterUnknown: object{"id": true}}},
	} {
		old, now := reserved(tt.keys), planned(tt.c)
		if len(footprint.Conflicts(now, old)) == 0 || len(footprint.Conflicts(old, now)) == 0 {
			t.Errorf("%s: what v0.4.1 reserved is not met", tt.name)
		}
	}
	// So does a group in a VPC, by the whole key.
	group := Change{Type: "aws_security_group", After: object{"vpc_id": "vpc-1", "name": "web"}, AfterUnknown: object{"id": true, "arn": true}}
	whole := reserved([]string{"w real:aws/aws_security_group/vpc_id=vpc-1,name=web"})
	if len(footprint.Conflicts(planned(group), whole)) == 0 {
		t.Error("a group of one name in one VPC: what v0.4.1 reserved is not met")
	}
	// Documented (DESIGN.md 13.4): it made no key of a shorter name, so a record that
	// is written short does not meet it until that transaction has ended.
	loose := Change{Type: "aws_security_group", After: object{"name": "web"}, AfterUnknown: object{"id": true, "arn": true, "vpc_id": true}, Generated: func(a string) bool { return a == "vpc_id" }}
	if len(footprint.Conflicts(planned(loose), whole)) > 0 {
		t.Error("a group without a VPC meets a named one that v0.4.1 reserved, and the documents say that it does not")
	}
	url := reserved([]string{"w real:aws/aws_lambda_function_url/arn:aws:lambda:eu-west-1:123456789012:function:f", "c real:aws/aws_lambda_function_url/f"})
	permission := Change{Type: "aws_lambda_permission", After: object{"function_name": "f", "statement_id": "s"}, AfterUnknown: object{"id": true}}
	if len(footprint.Conflicts(planned(permission), url)) > 0 {
		t.Error("a permission by name meets the URL by ARN that v0.4.1 reserved, and the documents say that it does not")
	}
	old := reserved([]string{"w real:aws/aws_route53_record/zone_id=Z1,name=www.example.com,type=A"})
	if len(footprint.Conflicts(planned(Change{Type: "aws_route53_record", After: object{"zone_id": "Z1", "name": "www", "type": "A"}}), old)) > 0 {
		t.Error("the short name of a record meets the whole one that v0.4.1 reserved, and the documents say that it does not")
	}
}

// notRecorded are the types with a rule of which v0.3.3 had no plan: those that
// have their rule since, and one that the emulator refuses to plan.
var notRecorded = []string{
	"aws_docdb_cluster_instance", "aws_neptune_cluster_instance", "aws_sfn_state_machine",
	"aws_docdb_cluster_snapshot", "aws_neptune_cluster_snapshot", "aws_docdb_subnet_group", "aws_neptune_subnet_group",
	"aws_docdb_cluster_parameter_group", "aws_neptune_cluster_parameter_group", "aws_neptune_parameter_group",
}

// waitSince are the pairs of resources in e2e/predicted of which some changes
// wait for each other and did not with the keys of v0.3.3, with the number of
// pairs of changes and the reason.
var waitSince = map[string]int{
	// The list of capacity providers is the cluster's, which has it once.
	"ecs: aws_ecs_cluster.a and ecs: aws_ecs_cluster_capacity_providers.a": 6,
	// A service is part of the cluster, and the list is w on it.
	"ecs: aws_ecs_cluster_capacity_providers.a and ecs: aws_ecs_service.a": 9,
	// A snapshot is taken of the instance.
	"rds: aws_db_instance.a and rds: aws_db_snapshot.a": 6,
	// The URL adds statements to the policy that the permission is one of.
	"lambda: aws_lambda_function_url.a and lambda: aws_lambda_permission.a": 9,
	// Two attempts that create domains of one name, under two types.
	"aws_elasticsearch_domain: aws_elasticsearch_domain.a and aws_opensearch_domain: aws_opensearch_domain.a": 1,
}

// What the keys that came since v0.3.3 cost: every two changes of
// e2e/predicted at two addresses are compared, with the old keys and with the
// new ones. None may run together that waited, and each new wait has a reason.
func TestWhatWaitsSinceV033(t *testing.T) {
	policy := builtinPolicy(t)
	type side struct {
		r        recorded
		old, now *footprint.Footprint
	}
	var sides []side
	for _, r := range loadRecorded(t) {
		if r.Exclusive {
			continue
		}
		var old []footprint.Claim
		for _, key := range r.Keys {
			mode, key, _ := strings.Cut(key, " ")
			old = append(old, footprint.Claim{Key: footprint.Key(key), Mode: footprint.Mode(mode)})
		}
		before, err := footprint.New(old)
		if err != nil {
			t.Fatal(err)
		}
		now, err := footprint.New(mustClaims(t, policy, r.change()))
		if err != nil {
			t.Fatal(err)
		}
		sides = append(sides, side{r, before, now})
	}
	pairs, waited, found := 0, 0, map[string]int{}
	for i, a := range sides {
		for _, b := range sides[i+1:] {
			caseOf := func(r recorded) string { name, _, _ := strings.Cut(r.Step, ","); return name }
			if a.r.Address == b.r.Address && caseOf(a.r) == caseOf(b.r) {
				continue // one resource in two steps
			}
			pairs++
			old, now := len(footprint.Conflicts(a.old, b.old)) > 0, len(footprint.Conflicts(a.now, b.now)) > 0
			switch {
			case old && !now:
				t.Errorf("%s, %s and %s, %s ran apart and run together now", a.r.Step, a.r.Address, b.r.Step, b.r.Address)
			case old:
				waited++
			case now:
				names := []string{caseOf(a.r) + ": " + a.r.Address, caseOf(b.r) + ": " + b.r.Address}
				slices.Sort(names)
				found[names[0]+" and "+names[1]]++
			}
		}
	}
	if !maps.Equal(found, waitSince) {
		t.Errorf("of %d pairs %d waited, and these do since:\n%v\nwant\n%v", pairs, waited, found, waitSince)
	}
}
