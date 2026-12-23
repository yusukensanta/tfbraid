package verify

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// These tests are about the rules in builtin.yaml for the provider
// hashicorp/aws. policy_test.go is about the format.

const (
	awsSchemaFile = "testdata/aws-schema.json"
	awsSchemaHelp = "see internal/verify/testdata/awsschema/main.go for how to write " + awsSchemaFile + " again"
)

// awsSchema is the extract of the provider's schema that the script in
// testdata/awsschema writes: for each resource type, the kind of every
// attribute and block by its path.
type awsSchema struct {
	Version   string
	Resources map[string]map[string]string
}

func loadAWSSchema(t *testing.T) awsSchema {
	t.Helper()
	data, err := os.ReadFile(awsSchemaFile)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Provider  string                       `json:"provider"`
		Version   string                       `json:"version"`
		Resources map[string]map[string]string `json:"resources"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("%s: %v", awsSchemaFile, err)
	}
	if file.Provider != "hashicorp/aws" || file.Version == "" || len(file.Resources) == 0 {
		t.Fatalf("%s: want the provider hashicorp/aws, a version, and resources; got %q, %q, %d resources",
			awsSchemaFile, file.Provider, file.Version, len(file.Resources))
	}
	// The file has kind to paths, which is shorter; the tests ask for the
	// kind of a path.
	out := awsSchema{Version: file.Version, Resources: map[string]map[string]string{}}
	for typ, byKind := range file.Resources {
		kinds := map[string]string{}
		for kind, paths := range byKind {
			for _, path := range strings.Fields(paths) {
				kinds[path] = kind
			}
		}
		out.Resources[typ] = kinds
	}
	return out
}

func builtinPolicy(t *testing.T) *Policy {
	t.Helper()
	p, err := Builtin()
	if err != nil {
		t.Fatalf("the policy in the binary does not load: %v", err)
	}
	return p
}

// kindOf returns the kind of an attribute path of a type. A number in the
// path is an element of a list, as DESIGN.md 13.4 writes it, and is allowed
// only below something that is a list.
func (s awsSchema) kindOf(typ, path string) (string, error) {
	kinds := s.Resources[typ]
	var at []string
	for _, step := range strings.Split(path, ".") {
		if !isNumber(step) {
			at = append(at, step)
			continue
		}
		parent := strings.Join(at, ".")
		if k := kinds[parent]; k != "block list" && !strings.HasPrefix(k, "list of ") {
			return "", fmt.Errorf("%q takes an element of %q, which is %s and not a list", path, parent, orMissing(k))
		}
	}
	kind, ok := kinds[strings.Join(at, ".")]
	if !ok {
		return "", fmt.Errorf("%s has no attribute %q", typ, path)
	}
	return kind, nil
}

func isNumber(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

func orMissing(kind string) string {
	if kind == "" {
		return "missing"
	}
	return "a " + kind
}

var (
	scalarKinds = []string{"string", "number", "bool"}
	// The value of a parent's attribute is one ID or several.
	parentKinds = []string{"string", "list of string", "set of string"}
)

// Every rule must be true of the provider: a mistyped type or attribute would
// be a rule that never applies, and nobody would notice.
func TestBuiltinMatchesAWSSchema(t *testing.T) {
	schema := loadAWSSchema(t)
	policy := builtinPolicy(t)
	if len(policy.Types()) == 0 {
		t.Fatal("the built-in policy has no rules")
	}

	named := map[string]bool{}
	for _, typ := range policy.Types() {
		named[typ] = true
		rule, _ := policy.Rule(typ)
		if !strings.HasPrefix(typ, "aws_") {
			t.Errorf("%s: the built-in policy has rules for hashicorp/aws only; add the schema of another provider before a rule for it", typ)
			continue
		}
		if schema.Resources[typ] == nil {
			t.Errorf("%s: not a resource type in %s (hashicorp/aws %s); %s", typ, awsSchemaFile, schema.Version, awsSchemaHelp)
			continue
		}
		check := func(field, path string, allowed []string) {
			t.Helper()
			kind, err := schema.kindOf(typ, path)
			if err != nil {
				t.Errorf("%s: %s: %v", typ, field, err)
				return
			}
			if allowed != nil && !slices.Contains(allowed, kind) {
				t.Errorf("%s: %s: %q is a %s; want one of %v", typ, field, path, kind, allowed)
			}
		}
		for i, touch := range rule.Touches {
			field := fmt.Sprintf("touches, entry %d", i+1)
			named[touch.As] = true
			if schema.Resources[touch.As] == nil {
				t.Errorf("%s: %s: as: %s is not a resource type in %s; %s", typ, field, touch.As, awsSchemaFile, awsSchemaHelp)
			}
			if len(touch.Attributes) == 1 {
				check(field, touch.Attributes[0], parentKinds)
				continue
			}
			// Several values name one thing together, so each is one value.
			for _, path := range touch.Attributes {
				check(field, path, scalarKinds)
			}
		}
		for _, path := range rule.NaturalKey {
			check("natural_key", path, scalarKinds)
		}
		for _, path := range rule.OneWay {
			check("one_way", path, nil)
		}
	}
	// The extract holds what the policy names and nothing else, so that it
	// was written for this policy and stays small.
	for typ := range schema.Resources {
		if !named[typ] {
			t.Errorf("%s holds %s, which the policy does not name; %s", awsSchemaFile, typ, awsSchemaHelp)
		}
	}
}

// parentMode returns the mode in which a write of an instance of typ claims
// an object of the type parent that it belongs to: Self for the object itself,
// the mode of the rule's entry for a parent, and "" if the rule names none.
func parentMode(t *testing.T, policy *Policy, typ, parent string) footprint.Mode {
	t.Helper()
	if typ == parent {
		return Self
	}
	rule, _ := policy.Rule(typ)
	var mode footprint.Mode
	for _, touch := range rule.Touches {
		if touch.As != parent || len(touch.Attributes) != 1 {
			continue
		}
		if mode != "" && mode != touch.Mode {
			t.Fatalf("%s touches %s in two modes", typ, parent)
		}
		mode = touch.Mode
	}
	return mode
}

// Two changes that meet on one real object: do they run together? The keys
// are made here by hand, one object "x" of the parent type; making them from
// a plan is the work of another package. What this fixes is the mode of
// every rule, which is where a mistake lets two changes run that must not.
func TestBuiltinAWSClasses(t *testing.T) {
	policy := builtinPolicy(t)
	const together, conflict = false, true
	tests := []struct {
		a, b, on string
		want     bool
	}{
		// IAM: attachments and inline policies commute on the role.
		{"aws_iam_role_policy_attachment", "aws_iam_role_policy_attachment", "aws_iam_role", together},
		{"aws_iam_role_policy_attachment", "aws_iam_role_policy", "aws_iam_role", together},
		{"aws_iam_role_policy", "aws_iam_instance_profile", "aws_iam_role", together},
		{"aws_iam_role_policy_attachment", "aws_iam_policy_attachment", "aws_iam_role", together},
		{"aws_iam_role_policy_attachment", "aws_iam_role", "aws_iam_role", conflict},
		{"aws_iam_role_policy", "aws_iam_role", "aws_iam_role", conflict},
		{"aws_iam_instance_profile", "aws_iam_role", "aws_iam_role", conflict},
		{"aws_iam_role_policy_attachment", "aws_iam_role_policy_attachments_exclusive", "aws_iam_role", conflict},
		{"aws_iam_role_policy", "aws_iam_role_policies_exclusive", "aws_iam_role", conflict},
		{"aws_iam_role_policy_attachment", "aws_iam_user_policy_attachment", "aws_iam_policy", together},
		{"aws_iam_role_policy_attachment", "aws_iam_policy", "aws_iam_policy", conflict},
		{"aws_iam_group_policy_attachment", "aws_iam_policy_attachment", "aws_iam_policy", conflict},
		{"aws_iam_user_policy_attachment", "aws_iam_user_policy", "aws_iam_user", together},
		{"aws_iam_access_key", "aws_iam_user_group_membership", "aws_iam_user", together},
		{"aws_iam_user_policy", "aws_iam_user", "aws_iam_user", conflict},
		{"aws_iam_user_policy_attachment", "aws_iam_user_policy_attachments_exclusive", "aws_iam_user", conflict},
		{"aws_iam_group_policy", "aws_iam_group_policy_attachment", "aws_iam_group", together},
		{"aws_iam_group_policy", "aws_iam_group", "aws_iam_group", conflict},
		{"aws_iam_user_group_membership", "aws_iam_group_membership", "aws_iam_group", conflict},
		{"aws_iam_group_membership", "aws_iam_user_group_membership", "aws_iam_user", together},

		// KMS: aliases and grants commute; the key policy is the key's.
		{"aws_kms_alias", "aws_kms_grant", "aws_kms_key", together},
		{"aws_kms_alias", "aws_kms_key", "aws_kms_key", conflict},
		{"aws_kms_grant", "aws_kms_key_policy", "aws_kms_key", conflict},
		{"aws_kms_key_policy", "aws_kms_key", "aws_kms_key", conflict},

		// VPC: what it contains commutes; a change of the VPC waits.
		{"aws_subnet", "aws_subnet", "aws_vpc", together},
		{"aws_subnet", "aws_route_table", "aws_vpc", together},
		{"aws_network_acl", "aws_vpc_endpoint", "aws_vpc", together},
		{"aws_subnet", "aws_vpc", "aws_vpc", conflict},
		{"aws_route_table", "aws_vpc", "aws_vpc", conflict},
		{"aws_network_acl", "aws_default_vpc", "aws_vpc", conflict},
		{"aws_subnet", "aws_vpc_dhcp_options_association", "aws_vpc", conflict},
		{"aws_route_table", "aws_main_route_table_association", "aws_vpc", conflict},
		{"aws_internet_gateway_attachment", "aws_internet_gateway", "aws_internet_gateway", conflict},
		{"aws_internet_gateway_attachment", "aws_internet_gateway_attachment", "aws_internet_gateway", conflict},

		// Route tables and network ACLs.
		{"aws_route", "aws_route", "aws_route_table", together},
		{"aws_route", "aws_route_table_association", "aws_route_table", together},
		{"aws_route", "aws_route_table", "aws_route_table", conflict},
		{"aws_route", "aws_default_route_table", "aws_route_table", conflict},
		{"aws_route_table_association", "aws_network_acl_association", "aws_subnet", together},
		{"aws_route_table_association", "aws_subnet", "aws_subnet", conflict},
		{"aws_network_acl_rule", "aws_network_acl_rule", "aws_network_acl", together},
		{"aws_network_acl_rule", "aws_network_acl_association", "aws_network_acl", together},
		{"aws_network_acl_rule", "aws_network_acl", "aws_network_acl", conflict},
		{"aws_network_acl_rule", "aws_default_network_acl", "aws_network_acl", conflict},

		// Security groups: the example of the issue.
		{"aws_vpc_security_group_ingress_rule", "aws_vpc_security_group_ingress_rule", "aws_security_group", together},
		{"aws_vpc_security_group_ingress_rule", "aws_vpc_security_group_egress_rule", "aws_security_group", together},
		{"aws_vpc_security_group_ingress_rule", "aws_security_group_rule", "aws_security_group", together},
		{"aws_vpc_security_group_ingress_rule", "aws_security_group", "aws_security_group", conflict},
		{"aws_vpc_security_group_egress_rule", "aws_security_group", "aws_security_group", conflict},
		{"aws_security_group_rule", "aws_security_group", "aws_security_group", conflict},
		{"aws_vpc_security_group_ingress_rule", "aws_vpc_security_group_rules_exclusive", "aws_security_group", conflict},
		{"aws_security_group_rule", "aws_default_security_group", "aws_security_group", conflict},
		{"aws_network_interface_sg_attachment", "aws_network_interface_sg_attachment", "aws_network_interface", conflict},
		// A group does not touch its VPC (DESIGN.md 13.4).
		{"aws_security_group", "aws_vpc", "aws_vpc", together},

		// Load balancers, under both names of the types.
		{"aws_lb_listener_rule", "aws_lb_listener_rule", "aws_lb_listener", together},
		{"aws_lb_listener_rule", "aws_alb_listener_rule", "aws_lb_listener", together},
		{"aws_lb_listener_rule", "aws_lb_listener_certificate", "aws_lb_listener", together},
		{"aws_lb_listener_rule", "aws_lb_listener", "aws_lb_listener", conflict},
		{"aws_lb_listener_rule", "aws_alb_listener", "aws_lb_listener", conflict},
		{"aws_alb_listener_rule", "aws_alb_listener", "aws_lb_listener", conflict},
		{"aws_lb_listener", "aws_alb_listener", "aws_lb", together},
		{"aws_lb_listener", "aws_lb", "aws_lb", conflict},
		{"aws_lb_listener", "aws_alb", "aws_lb", conflict},
		{"aws_lb_target_group_attachment", "aws_alb_target_group_attachment", "aws_lb_target_group", together},
		{"aws_lb_target_group_attachment", "aws_alb_target_group", "aws_lb_target_group", conflict},

		// DNS.
		{"aws_route53_record", "aws_route53_record", "aws_route53_zone", together},
		{"aws_route53_record", "aws_route53_zone_association", "aws_route53_zone", together},
		{"aws_route53_record", "aws_route53_zone", "aws_route53_zone", conflict},
		{"aws_route53_record", "aws_route53_records_exclusive", "aws_route53_zone", conflict},
		{"aws_route53_record", "aws_route53_hosted_zone_dnssec", "aws_route53_zone", conflict},

		// S3: the parts of a bucket's configuration exclude each other;
		// objects commute with each other and with nothing else.
		{"aws_s3_bucket_policy", "aws_s3_bucket_versioning", "aws_s3_bucket", conflict},
		{"aws_s3_bucket_policy", "aws_s3_bucket_policy", "aws_s3_bucket", conflict},
		{"aws_s3_bucket_lifecycle_configuration", "aws_s3_bucket", "aws_s3_bucket", conflict},
		{"aws_s3_object", "aws_s3_object", "aws_s3_bucket", together},
		{"aws_s3_object", "aws_s3_bucket_object", "aws_s3_bucket", together},
		{"aws_s3_object", "aws_s3_bucket_policy", "aws_s3_bucket", conflict},
		{"aws_s3_object", "aws_s3_bucket", "aws_s3_bucket", conflict},
		{"aws_s3_bucket_policy", "aws_s3_directory_bucket", "aws_s3_bucket", conflict},

		// A type without a rule claims itself and no parent.
		{"aws_instance", "aws_security_group", "aws_security_group", together},
		{"aws_instance", "aws_instance", "aws_instance", conflict},
	}
	for _, tt := range tests {
		t.Run(tt.a+"+"+tt.b+" on "+tt.on, func(t *testing.T) {
			key := footprint.Real("aws", tt.on, "x")
			claims := func(typ string) *footprint.Footprint {
				var cs []footprint.Claim
				if mode := parentMode(t, policy, typ, tt.on); mode != "" {
					cs = append(cs, footprint.Claim{Key: key, Mode: mode})
				}
				fp, err := footprint.New(cs)
				if err != nil {
					t.Fatal(err)
				}
				return fp
			}
			a, b := claims(tt.a), claims(tt.b)
			// Which side asks must not matter.
			got, reverse := len(footprint.Conflicts(a, b)) > 0, len(footprint.Conflicts(b, a)) > 0
			if got != tt.want || reverse != tt.want {
				t.Errorf("%s (%q) and %s (%q) on one %s: conflict is %v, and %v asked the other way; want %v",
					tt.a, parentMode(t, policy, tt.a, tt.on), tt.b, parentMode(t, policy, tt.b, tt.on), tt.on, got, reverse, tt.want)
			}
		})
	}
}

// A domain is what identifies an instance at AWS where its `id` does not.
// Each is exclusive, and types that write the same kind of thing share one.
func TestBuiltinAWSDomains(t *testing.T) {
	policy := builtinPolicy(t)
	want := map[string]string{
		"aws_iam_role_policy_attachment":  "aws_iam_role_policy_attachment: role policy_arn",
		"aws_iam_user_policy_attachment":  "aws_iam_user_policy_attachment: user policy_arn",
		"aws_iam_group_policy_attachment": "aws_iam_group_policy_attachment: group policy_arn",
		"aws_route_table_association":     "aws_route_table_association: subnet_id",
		"aws_network_acl_association":     "aws_network_acl_association: subnet_id",
		"aws_lb_target_group_attachment":  "aws_lb_target_group_attachment: target_group_arn target_id",
		"aws_alb_target_group_attachment": "aws_lb_target_group_attachment: target_group_arn target_id",
		"aws_route53_record":              "aws_route53_record: zone_id name type",
		"aws_s3_object":                   "aws_s3_object: bucket key",
		"aws_s3_object_copy":              "aws_s3_object: bucket key",
		"aws_s3_bucket_object":            "aws_s3_object: bucket key",
	}
	got := map[string]string{}
	for _, typ := range policy.Types() {
		rule, _ := policy.Rule(typ)
		for _, touch := range rule.Touches {
			// An entry names a domain if it has several attributes, or if it
			// is named like the type of its own rule; anything else is a parent.
			if len(touch.Attributes) == 1 && touch.As != typ {
				continue
			}
			if touch.Mode != footprint.Write {
				t.Errorf("%s: the domain %s is in mode %q; a domain names one thing, and two writes of one thing never commute", typ, touch.As, touch.Mode)
			}
			if got[typ] != "" {
				t.Errorf("%s has two domains", typ)
			}
			got[typ] = touch.As + ": " + strings.Join(touch.Attributes, " ")
		}
	}
	for typ, w := range want {
		if got[typ] != w {
			t.Errorf("%s: domain %q, want %q", typ, got[typ], w)
		}
	}
	for typ, g := range got {
		if want[typ] == "" {
			t.Errorf("%s has the domain %q, which this test does not expect: add it here if it is meant", typ, g)
		}
	}
}

func TestBuiltinAWSNaturalKeys(t *testing.T) {
	policy := builtinPolicy(t)
	tests := map[string]string{
		"aws_s3_bucket":            "bucket",
		"aws_iam_role":             "name",
		"aws_iam_policy":           "name",
		"aws_iam_user":             "name",
		"aws_iam_group":            "name",
		"aws_iam_instance_profile": "name",
		"aws_iam_role_policy":      "role name",
		"aws_dynamodb_table":       "name",
		"aws_db_instance":          "identifier",
		"aws_kms_alias":            "name",
		"aws_lb":                   "name",
		"aws_security_group":       "vpc_id name",
		"aws_network_acl_rule":     "network_acl_id egress rule_number",
		"aws_lb_listener_rule":     "listener_arn priority",
		"aws_lambda_function":      "function_name",
		// Not unique at AWS, or named by the provider only.
		"aws_route53_zone": "",
		"aws_vpc":          "",
		"aws_subnet":       "",
		"aws_ebs_volume":   "",
		"aws_kms_key":      "",
	}
	for typ, want := range tests {
		rule, listed := policy.Rule(typ)
		if !listed {
			t.Errorf("%s has no rule", typ)
		}
		if got := strings.Join(rule.NaturalKey, " "); got != want {
			t.Errorf("%s: natural key %q, want %q", typ, got, want)
		}
	}
}

func TestBuiltinAWSRollback(t *testing.T) {
	policy := builtinPolicy(t)
	tests := []struct {
		typ, action string
		changed     []string
		want        Class
	}{
		// Types that hold data.
		{"aws_s3_bucket", "create", nil, Lossy},
		{"aws_s3_bucket", "update", []string{"tags"}, Reversible},
		{"aws_s3_bucket", "delete", nil, Irreversible},
		{"aws_s3_bucket", "replace", nil, Irreversible},
		{"aws_dynamodb_table", "delete", nil, Irreversible},
		{"aws_rds_cluster", "replace", nil, Irreversible},
		{"aws_ebs_volume", "delete", nil, Irreversible},
		{"aws_efs_file_system", "delete", nil, Irreversible},
		{"aws_elasticache_replication_group", "delete", nil, Irreversible},
		{"aws_cloudwatch_log_group", "delete", nil, Irreversible},
		{"aws_secretsmanager_secret", "delete", nil, Irreversible},
		// A key that is created again is another key.
		{"aws_kms_key", "create", nil, Lossy},
		{"aws_kms_key", "update", []string{"description"}, Reversible},
		{"aws_kms_key", "delete", nil, Irreversible},
		{"aws_kms_key", "replace", nil, Irreversible},
		// What only goes one way.
		{"aws_db_instance", "update", []string{"engine_version"}, Irreversible},
		{"aws_db_instance", "update", []string{"allocated_storage"}, Irreversible},
		{"aws_db_instance", "update", []string{"instance_class"}, Reversible},
		{"aws_db_instance", "update", nil, Irreversible}, // anything may change
		{"aws_db_instance", "delete", nil, Irreversible},
		{"aws_rds_cluster", "update", []string{"engine_version"}, Irreversible},
		{"aws_ebs_volume", "update", []string{"size"}, Irreversible},
		{"aws_ebs_volume", "update", []string{"iops"}, Reversible},
		{"aws_eks_cluster", "update", []string{"version"}, Irreversible},
		{"aws_elasticache_cluster", "update", []string{"engine_version"}, Irreversible},
		{"aws_opensearch_domain", "update", []string{"engine_version"}, Irreversible},
		{"aws_msk_cluster", "update", []string{"kafka_version"}, Irreversible},
		// An account cannot be taken back.
		{"aws_organizations_account", "create", nil, Irreversible},
		{"aws_organizations_account", "delete", nil, Irreversible},
		{"aws_organizations_account", "update", []string{"name"}, Reversible},
		// Types that hold nothing keep the classes of the action.
		{"aws_s3_object", "delete", nil, Lossy},
		{"aws_s3_bucket_policy", "delete", nil, Lossy},
		{"aws_iam_role", "create", nil, Reversible},
		{"aws_iam_role", "delete", nil, Lossy},
		{"aws_security_group", "replace", nil, Lossy},
		{"aws_route53_record", "delete", nil, Lossy},
		{"aws_instance", "delete", nil, Lossy}, // no rule
	}
	for _, tt := range tests {
		rule, _ := policy.Rule(tt.typ)
		if got := rule.RollbackClass(tt.action, tt.changed); got != tt.want {
			t.Errorf("%s, %s of %v: %s, want %s", tt.typ, tt.action, tt.changed, got, tt.want)
		}
	}
}

// What must hold for every rule of a kind, so that a type added later is
// held to it as well.
func TestBuiltinAWSInvariants(t *testing.T) {
	policy := builtinPolicy(t)
	objects := []string{"aws_s3_object", "aws_s3_object_copy", "aws_s3_bucket_object"}
	for _, typ := range policy.Types() {
		rule, _ := policy.Rule(typ)
		// Whatever manages all children of a parent commutes with none.
		if strings.HasSuffix(typ, "_exclusive") {
			if !slices.ContainsFunc(rule.Touches, func(touch Touch) bool { return touch.Mode == footprint.Write }) {
				t.Errorf("%s removes what it does not list, and its rule claims no parent in mode w", typ)
			}
		}
		// DESIGN.md 13.4: the parts of a bucket's configuration are w.
		if strings.HasPrefix(typ, "aws_s3_bucket_") && !slices.Contains(objects, typ) {
			if mode := parentMode(t, policy, typ, "aws_s3_bucket"); mode != footprint.Write {
				t.Errorf("%s touches its bucket in mode %q, want w", typ, mode)
			}
		}
		// Mode r is for references, which the configuration gives.
		for _, touch := range rule.Touches {
			if touch.Mode == footprint.Read {
				t.Errorf("%s reads %s: references are found in the configuration (DESIGN.md 13.1), not written as rules", typ, touch.As)
			}
		}
	}
}

// docs/policy-aws.md lists the rules for people. It cannot drift: every rule
// has its row there, word for word, and every row is a rule.
func TestBuiltinAWSDocumented(t *testing.T) {
	const file = "../../docs/policy-aws.md"
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	policy := builtinPolicy(t)
	schema := loadAWSSchema(t)

	lines := map[string]bool{}
	for _, line := range strings.Split(doc, "\n") {
		lines[line] = true
	}
	for _, typ := range policy.Types() {
		rule, _ := policy.Rule(typ)
		if row := docRow(rule); !lines[row] {
			t.Errorf("docs/policy-aws.md has no row for %s that says what its rule says; it must be:\n%s", typ, row)
		}
	}
	for _, m := range regexp.MustCompile("(?m)^\\| `([a-z0-9_]+)` \\|").FindAllStringSubmatch(doc, -1) {
		if _, listed := policy.Rule(m[1]); !listed {
			t.Errorf("docs/policy-aws.md has a row for %s, which has no rule", m[1])
		}
	}
	if note := "hashicorp/aws " + schema.Version; !strings.Contains(doc, note) {
		t.Errorf("docs/policy-aws.md does not say which provider the rules were checked against: %q", note)
	}
	// Its example of a repository's file is a policy that loads.
	_, example, found := strings.Cut(doc, "```yaml\n")
	example, _, closed := strings.Cut(example, "```")
	if !found || !closed {
		t.Fatal("docs/policy-aws.md has no YAML example")
	}
	if _, err := Parse([]byte(example)); err != nil {
		t.Errorf("the example of docs/policy-aws.md does not load: %v\n%s", err, example)
	}
	// The documents that must lead to it.
	for _, from := range []string{"../../docs/DESIGN.md", "../../docs/README.md"} {
		text, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(text), "(policy-aws.md)") {
			t.Errorf("%s has no link to policy-aws.md", from)
		}
	}
}

// docRow is the row of docs/policy-aws.md for a rule: the type, what it
// claims beside itself, its natural key, and what the rule says about undoing.
func docRow(rule Rule) string {
	code := func(names []string) string {
		quoted := make([]string, len(names))
		for i, n := range names {
			quoted[i] = "`" + n + "`"
		}
		return strings.Join(quoted, ", ")
	}
	var touches []string
	for _, touch := range rule.Touches {
		touches = append(touches, fmt.Sprintf("`%s` %s by %s", touch.As, touch.Mode, code(touch.Attributes)))
	}
	var undo []string
	if rule.StoresData {
		undo = append(undo, "stores data")
	}
	if len(rule.OneWay) > 0 {
		undo = append(undo, "one-way: "+code(rule.OneWay))
	}
	for _, action := range rollbackActions {
		if class, ok := rule.Rollback[action]; ok {
			undo = append(undo, action+": "+string(class))
		}
	}
	cells := []string{"`" + rule.Type + "`", strings.Join(touches, "; "), code(rule.NaturalKey), strings.Join(undo, "; ")}
	return "| " + strings.Join(cells, " | ") + " |"
}
