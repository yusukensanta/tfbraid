package verify

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

// These tests are about the rules in builtin.yaml for the provider
// hashicorp/aws. policy_test.go is about the format, google_test.go about the
// rules for hashicorp/google, and azure_test.go about those for
// hashicorp/azurerm.

const (
	awsSchemaFile = "testdata/aws-schema.json"
	awsSchemaHelp = "see internal/verify/testdata/awsschema/main.go for how to write " + awsSchemaFile + " again"
	awsImportFile = "testdata/aws-import.json"
	awsImportHelp = "see internal/verify/testdata/awsimport/main.go for how to write " + awsImportFile + " again"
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
	return loadSchema(t, awsSchemaFile, "hashicorp/aws")
}

// loadSchema reads the extract of the schema of a provider.
func loadSchema(t *testing.T, awsSchemaFile, provider string) awsSchema {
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
	if file.Provider != provider || file.Version == "" || len(file.Resources) == 0 {
		t.Fatalf("%s: want the provider %s, a version, and resources; got %q, %q, %d resources",
			awsSchemaFile, provider, file.Provider, file.Version, len(file.Resources))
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

// awsTypes returns the types of hashicorp/aws that have a built-in rule.
func awsTypes(policy *Policy) []string { return typesOf(policy, "aws_") }

// typesOf returns the types with a rule whose names begin with prefix, which
// is how a provider names its own.
func typesOf(policy *Policy, prefix string) []string {
	var out []string
	for _, typ := range policy.Types() {
		if strings.HasPrefix(typ, prefix) {
			out = append(out, typ)
		}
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
		if step == every {
			if k := kinds[strings.Join(at, ".")]; k != "block list" && k != "block set" && !strings.HasPrefix(k, "list of object") && !strings.HasPrefix(k, "set of object") {
				return "", fmt.Errorf("%q takes each element of what is %s and not a list of blocks", path, orMissing(k))
			}
			continue
		}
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

	for _, typ := range policy.Types() {
		if !strings.HasPrefix(typ, "aws_") && !strings.HasPrefix(typ, "google_") && !strings.HasPrefix(typ, "azurerm_") {
			t.Errorf("%s: the built-in policy has rules for hashicorp/aws, hashicorp/google, and hashicorp/azurerm only; add the schema of another provider before a rule for it", typ)
		}
	}
	matchesSchema(t, policy, schema, awsTypes(policy), awsSchemaFile, awsSchemaHelp)
}

// matchesSchema holds the rules of the types of one provider to the extract
// of its schema.
func matchesSchema(t *testing.T, policy *Policy, schema awsSchema, types []string, awsSchemaFile, awsSchemaHelp string) {
	t.Helper()
	named := map[string]bool{}
	for _, typ := range types {
		named[typ] = true
		rule, _ := policy.Rule(typ)
		if schema.Resources[typ] == nil {
			t.Errorf("%s: not a resource type in %s (version %s); %s", typ, awsSchemaFile, schema.Version, awsSchemaHelp)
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
		if rule.SameAs != "" {
			// The other type must exist, and hold its identity where this
			// one does: the keys of both are made from `id` and `arn`.
			named[rule.SameAs] = true
			if schema.Resources[rule.SameAs] == nil {
				t.Errorf("%s: same_as: %s is not a resource type in %s; %s", typ, rule.SameAs, awsSchemaFile, awsSchemaHelp)
			}
			for _, attribute := range identity {
				mine, other := schema.Resources[typ][attribute], schema.Resources[rule.SameAs][attribute]
				if mine != other {
					t.Errorf("%s: same_as: %s has %q as %s, and %s has it as %s; one object would get two keys",
						typ, typ, attribute, orMissing(mine), rule.SameAs, orMissing(other))
				}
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
			// Several values name one thing together, so each is one value,
			// but for one list, whose elements each name one with the others.
			lists := 0
			for _, path := range touch.Attributes {
				check(field, path, slices.Concat(scalarKinds, parentKinds))
				if kind, _ := schema.kindOf(typ, path); !slices.Contains(scalarKinds, kind) {
					lists++
				}
			}
			if lists > 1 {
				t.Errorf("%s: %s: %d lists; every write would take the whole state", typ, field, lists)
			}
		}
		for _, path := range rule.NaturalKey {
			check("natural_key", path, scalarKinds)
		}
		for _, path := range rule.OneWay {
			check("one_way", path, nil)
		}
		for _, path := range rule.ImportCheck {
			check("import_check", path, []string{"string"})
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
// under its own name or the one that `same_as` gives it, the mode of the
// rule's entry for a parent, and "" if the rule names none.
func parentMode(t *testing.T, policy *Policy, typ, parent string) footprint.Mode {
	t.Helper()
	if kind, ok := policy.Kind(typ); !ok {
		t.Fatalf("%s has no single type for its keys", typ)
	} else if kind == parent {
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

		// KMS has one kind of key: the other types meet what belongs to it.
		{"aws_kms_alias", "aws_kms_external_key", "aws_kms_key", conflict},
		{"aws_kms_grant", "aws_kms_replica_key", "aws_kms_key", conflict},
		{"aws_kms_key_policy", "aws_kms_replica_external_key", "aws_kms_key", conflict},

		// Queues, topics, and secrets: what sets a part of one is w.
		{"aws_sqs_queue_policy", "aws_sqs_queue", "aws_sqs_queue", conflict},
		{"aws_sqs_queue_policy", "aws_sqs_queue_redrive_policy", "aws_sqs_queue", conflict},
		{"aws_sqs_queue_redrive_allow_policy", "aws_sqs_queue", "aws_sqs_queue", conflict},
		{"aws_sns_topic_policy", "aws_sns_topic", "aws_sns_topic", conflict},
		{"aws_sns_topic_data_protection_policy", "aws_sns_topic", "aws_sns_topic", conflict},
		{"aws_sns_topic_subscription", "aws_sns_topic", "aws_sns_topic", conflict},
		{"aws_sns_topic_subscription", "aws_sns_topic_subscription", "aws_sns_topic", together},
		{"aws_secretsmanager_secret_version", "aws_secretsmanager_secret", "aws_secretsmanager_secret", conflict},
		{"aws_secretsmanager_secret_policy", "aws_secretsmanager_secret_version", "aws_secretsmanager_secret", conflict},
		{"aws_secretsmanager_secret_rotation", "aws_secretsmanager_secret", "aws_secretsmanager_secret", conflict},

		// Lambda, log groups, ECS: each part is a call of its own.
		{"aws_lambda_permission", "aws_lambda_permission", "aws_lambda_function", together},
		{"aws_lambda_permission", "aws_lambda_alias", "aws_lambda_function", together},
		{"aws_lambda_permission", "aws_lambda_resource_policy", "aws_lambda_function", conflict},
		{"aws_lambda_permission", "aws_lambda_function", "aws_lambda_function", conflict},
		{"aws_lambda_alias", "aws_lambda_function", "aws_lambda_function", conflict},
		{"aws_lambda_function_url", "aws_lambda_function", "aws_lambda_function", conflict},
		{"aws_lambda_function_event_invoke_config", "aws_lambda_function", "aws_lambda_function", conflict},
		{"aws_lambda_provisioned_concurrency_config", "aws_lambda_function", "aws_lambda_function", conflict},
		{"aws_lambda_event_source_mapping", "aws_lambda_function", "aws_lambda_function", conflict},
		{"aws_cloudwatch_log_subscription_filter", "aws_cloudwatch_log_metric_filter", "aws_cloudwatch_log_group", together},
		{"aws_cloudwatch_log_subscription_filter", "aws_cloudwatch_log_group", "aws_cloudwatch_log_group", conflict},
		{"aws_cloudwatch_log_stream", "aws_cloudwatch_log_group", "aws_cloudwatch_log_group", conflict},
		{"aws_cloudwatch_log_metric_filter", "aws_cloudwatch_log_data_protection_policy", "aws_cloudwatch_log_group", conflict},
		{"aws_ecs_service", "aws_ecs_service", "aws_ecs_cluster", together},
		{"aws_ecs_service", "aws_ecs_cluster", "aws_ecs_cluster", conflict},

		// A cluster and what it contains.
		{"aws_rds_cluster_instance", "aws_rds_cluster_instance", "aws_rds_cluster", together},
		{"aws_rds_cluster_instance", "aws_rds_cluster", "aws_rds_cluster", conflict},
		{"aws_db_cluster_snapshot", "aws_rds_cluster", "aws_rds_cluster", conflict},
		{"aws_rds_cluster_instance", "aws_db_instance", "aws_db_instance", conflict},
		{"aws_fsx_ontap_volume", "aws_fsx_ontap_volume", "aws_fsx_ontap_storage_virtual_machine", together},
		{"aws_fsx_ontap_volume", "aws_fsx_ontap_storage_virtual_machine", "aws_fsx_ontap_storage_virtual_machine", conflict},
		{"aws_keyspaces_table", "aws_keyspaces_keyspace", "aws_keyspaces_keyspace", conflict},
		{"aws_timestreamwrite_table", "aws_timestreamwrite_database", "aws_timestreamwrite_database", conflict},

		// VPC: what it contains commutes; a change of the VPC waits.
		{"aws_vpc_endpoint_policy", "aws_vpc_endpoint", "aws_vpc_endpoint", conflict},
		{"aws_vpc_endpoint_policy", "aws_vpc_endpoint_route_table_association", "aws_vpc_endpoint", conflict},
		{"aws_internet_gateway", "aws_vpc", "aws_vpc", conflict},
		{"aws_vpn_gateway", "aws_vpc", "aws_vpc", conflict},
		{"aws_internet_gateway", "aws_subnet", "aws_vpc", together},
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
		{"aws_route_table_association", "aws_internet_gateway", "aws_internet_gateway", conflict},
		{"aws_route_table_association", "aws_vpn_gateway", "aws_vpn_gateway", conflict},
		{"aws_network_acl", "aws_subnet", "aws_subnet", conflict},
		{"aws_network_acl", "aws_network_acl_association", "aws_subnet", together},
		// They set the one network ACL of the subnet, all three.
		{"aws_network_acl", "aws_network_acl_association", "aws_network_acl_association", conflict},
		{"aws_network_acl", "aws_default_network_acl", "aws_network_acl_association", conflict},
		{"aws_default_network_acl", "aws_subnet", "aws_subnet", conflict},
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
	want := map[string][]string{
		"aws_iam_role_policy_attachment":            {"aws_iam_role_policy_attachment: role policy_arn"},
		"aws_iam_user_policy_attachment":            {"aws_iam_user_policy_attachment: user policy_arn"},
		"aws_iam_group_policy_attachment":           {"aws_iam_group_policy_attachment: group policy_arn"},
		"aws_iam_user_group_membership":             {"aws_iam_user_group_membership: user groups"},
		"aws_route_table_association":               {"aws_route_table_association: subnet_id", "aws_route_table_association: gateway_id"},
		"aws_network_acl_association":               {"aws_network_acl_association: subnet_id"},
		"aws_lb_target_group_attachment":            {"aws_lb_target_group_attachment: target_group_arn target_id"},
		"aws_alb_target_group_attachment":           {"aws_lb_target_group_attachment: target_group_arn target_id"},
		"aws_lb_listener_certificate":               {"aws_lb_listener_certificate: listener_arn certificate_arn"},
		"aws_alb_listener_certificate":              {"aws_lb_listener_certificate: listener_arn certificate_arn"},
		"aws_internet_gateway_attachment":           {"aws_internet_gateway_attachment: vpc_id"},
		"aws_vpn_gateway_attachment":                {"aws_vpn_gateway_attachment: vpc_id"},
		"aws_egress_only_internet_gateway":          {"aws_egress_only_internet_gateway: vpc_id"},
		"aws_vpn_gateway_route_propagation":         {"aws_vpn_gateway_route_propagation: route_table_id vpn_gateway_id"},
		"aws_vpc_endpoint_route_table_association":  {"aws_vpc_endpoint_route_table_association: route_table_id vpc_endpoint_id"},
		"aws_kms_grant":                             {"aws_kms_grant: key_id name"},
		"aws_route53_record":                        {"aws_route53_record: zone_id name type"},
		"aws_route53_zone_association":              {"aws_route53_zone_association: zone_id vpc_id"},
		"aws_route53_vpc_association_authorization": {"aws_route53_vpc_association_authorization: zone_id vpc_id"},
		"aws_route53_query_log":                     {"aws_route53_query_log: zone_id"},
		"aws_s3_object":                             {"aws_s3_object: bucket key"},
		"aws_s3_object_copy":                        {"aws_s3_object: bucket key"},
		"aws_s3_bucket_object":                      {"aws_s3_object: bucket key"},
		"aws_fsx_openzfs_volume":                    {"aws_fsx_openzfs_volume: parent_volume_id"},
		"aws_lambda_function_url":                   {"aws_lambda_function_url: function_name"},
		"aws_lambda_function_event_invoke_config":   {"aws_lambda_function_event_invoke_config: function_name"},
		"aws_lambda_provisioned_concurrency_config": {"aws_lambda_provisioned_concurrency_config: function_name"},
		// A route has one of three kinds of destination.
		"aws_route": {
			"aws_route: route_table_id destination_cidr_block",
			"aws_route: route_table_id destination_ipv6_cidr_block",
			"aws_route: route_table_id destination_prefix_list_id",
		},
	}
	got := map[string][]string{}
	for _, typ := range awsTypes(policy) {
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
			got[typ] = append(got[typ], touch.As+": "+strings.Join(touch.Attributes, " "))
		}
	}
	for typ, w := range want {
		if !slices.Equal(got[typ], w) {
			t.Errorf("%s: domains %q, want %q", typ, got[typ], w)
		}
	}
	for typ, g := range got {
		if want[typ] == nil {
			t.Errorf("%s has the domains %q, which this test does not expect: add them here if they are meant", typ, g)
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
		// CreateListener returns the listener that is there, and the filters
		// of a log group are created or updated by their name.
		"aws_lb_listener":                        "load_balancer_arn port",
		"aws_lambda_permission":                  "function_name statement_id",
		"aws_lambda_alias":                       "function_name name",
		"aws_cloudwatch_log_subscription_filter": "log_group_name name",
		"aws_cloudwatch_log_metric_filter":       "log_group_name name",
		"aws_cloudwatch_log_stream":              "log_group_name name",
		"aws_ecs_service":                        "cluster name",
		"aws_iam_user_login_profile":             "user",
		"aws_timestreamwrite_database":           "database_name",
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
		if rule.SameAs == "" {
			continue
		}
		// Two names of one kind of object: a create under either name must
		// collide with a create of the same name under the other, which it
		// does only if both rules have one natural key.
		other, listed := policy.Rule(rule.SameAs)
		if !listed || !slices.Equal(rule.NaturalKey, other.NaturalKey) || !slices.Equal(rule.DefaultParts, other.DefaultParts) {
			t.Errorf("%s is the same as %s, with the natural key %v against %v: one name would get two keys",
				typ, rule.SameAs, rule.NaturalKey, other.NaturalKey)
		}
		// `same_as` is for a type whose create makes a new object. A type
		// that adopts an object which exists needs the touch that makes its
		// create exclusive (DESIGN.md 13.5), and these are such types.
		if strings.HasPrefix(typ, "aws_default_") {
			t.Errorf("%s adopts an object that exists; its rule must not say same_as", typ)
		}
		// The touch on its own identity is what same_as replaces. Both
		// together would make every create of the type take the whole state.
		for _, touch := range rule.Touches {
			if len(touch.Attributes) == 1 && slices.Contains(identity, touch.Attributes[0]) {
				t.Errorf("%s has same_as and touches %s by its own %s", typ, touch.As, touch.Attributes[0])
			}
		}
	}
}

// docs/policy-aws.md lists the rules for people. It cannot drift: every rule
// has its row there, word for word, and every row is a rule. So it is for the
// import IDs, and for the reasons why a type has none.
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
	for _, typ := range awsTypes(policy) {
		rule, _ := policy.Rule(typ)
		if row := docRow(rule); !lines[row] {
			t.Errorf("docs/policy-aws.md has no row for %s that says what its rule says; it must be:\n%s", typ, row)
		}
	}
	for _, m := range regexp.MustCompile("(?m)^\\| `([a-z0-9_]+)` \\|").FindAllStringSubmatch(doc, -1) {
		if _, listed := policy.Rule(m[1]); !listed || !strings.HasPrefix(m[1], "aws_") {
			t.Errorf("docs/policy-aws.md has a row for %s, which has no rule for hashicorp/aws", m[1])
		}
	}
	// The import IDs have a table of their own, with the reason where a type
	// has none.
	_, section, found := strings.Cut(doc, "\n## Import IDs\n")
	section, _, _ = strings.Cut(section, "\n## ")
	if !found {
		t.Fatal("docs/policy-aws.md has no section \"Import IDs\"")
	}
	reasons := withoutImportID(t)
	inSection := map[string]bool{}
	for _, line := range strings.Split(section, "\n") {
		inSection[line] = true
	}
	for _, typ := range awsTypes(policy) {
		if rule, _ := policy.Rule(typ); rule.ARNName != "" && !lines[fmt.Sprintf("| `%s` | `%s` |", typ, rule.ARNName)] {
			t.Errorf("docs/policy-aws.md has no row under \"One object, two forms\" for %s and %s", typ, rule.ARNName)
		}
	}
	for _, typ := range awsTypes(policy) {
		rule, _ := policy.Rule(typ)
		switch {
		case slices.Contains(importIDPending, typ):
			if !strings.Contains(section, "`"+typ+"`") {
				t.Errorf("docs/policy-aws.md does not say under \"Import IDs\" that %s is not decided yet", typ)
			}
		case len(rule.NaturalKey) == 0 && rule.ImportID == "":
		case !inSection[docImportRow(rule, reasons[typ])]:
			t.Errorf("docs/policy-aws.md has no row under \"Import IDs\" for %s that says what its rule says; it must be:\n%s", typ, docImportRow(rule, reasons[typ]))
		}
	}
	for _, m := range regexp.MustCompile("(?m)^\\| `([a-z0-9_]+)` \\|").FindAllStringSubmatch(section, -1) {
		if rule, _ := policy.Rule(m[1]); len(rule.NaturalKey) == 0 && rule.ImportID == "" {
			t.Errorf("docs/policy-aws.md has a row under \"Import IDs\" for %s, whose rule has neither a natural key nor an import ID", m[1])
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

// docRow is the row of docs/policy-aws.md for a rule: the type, the type
// that it is another name for and what it claims beside itself, its natural
// key, and what the rule says about undoing.
func docRow(rule Rule) string {
	code := func(names []string) string {
		quoted := make([]string, len(names))
		for i, n := range names {
			quoted[i] = "`" + n + "`"
		}
		return strings.Join(quoted, ", ")
	}
	var touches []string
	if rule.SameAs != "" {
		touches = append(touches, "same as `"+rule.SameAs+"`")
	}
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

// docImportRow is the row of docs/policy-aws.md for the import ID of a rule:
// the template with what recover compares before it takes the object, or
// "none" and the reason that builtin.yaml gives.
func docImportRow(rule Rule, reason string) string {
	if rule.ImportID != "" {
		// A bar would end the cell, in code as well.
		check := ""
		if len(rule.ImportCheck) > 0 {
			check = "only with the planned `" + strings.Join(rule.ImportCheck, "`, `") + "`"
		}
		return fmt.Sprintf("| `%s` | `%s` | %s |", rule.Type, strings.ReplaceAll(rule.ImportID, "|", `\|`), check)
	}
	return fmt.Sprintf("| `%s` | none | %s |", rule.Type, reason)
}

// awsImportPage is what one page of the provider's documentation says about
// importing, as the script in testdata/awsimport quotes it.
type awsImportPage struct {
	URL string `json:"url"`
	// Alias is set for a type that is documented on the page of another.
	Alias string `json:"alias"`
	// Says is the sentence that tells what the ID is made of.
	Says string `json:"says"`
	// Import holds every example: terraform import <address> <ID>.
	Import []string `json:"import"`
	// Identity holds the example that names the parts of the identity, for a
	// page that has one.
	Identity map[string]string `json:"identity"`
}

// ids returns the IDs of the examples.
func (p awsImportPage) ids() []string {
	var out []string
	for _, example := range p.Import {
		if f := strings.Fields(example); len(f) == 4 {
			out = append(out, f[3])
		}
	}
	return out
}

// awsImport is the extract of the documentation: the guide that says how an
// import names its Region, and the page of every type that the policy gives a
// natural key or an import ID.
type awsImport struct {
	Region    awsImportPage
	Resources map[string]awsImportPage
}

func loadAWSImport(t *testing.T, schema awsSchema) awsImport {
	t.Helper()
	data, err := os.ReadFile(awsImportFile)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Provider  string                   `json:"provider"`
		Version   string                   `json:"version"`
		Region    awsImportPage            `json:"region"`
		Resources map[string]awsImportPage `json:"resources"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("%s: %v", awsImportFile, err)
	}
	// The documentation is that of the provider whose schema the rules are
	// checked against.
	if file.Provider != "hashicorp/aws" || file.Version != schema.Version || len(file.Resources) == 0 {
		t.Fatalf("%s: want the provider hashicorp/aws %s, as %s has it, and resources; got %q, %q, %d resources; %s",
			awsImportFile, schema.Version, awsSchemaFile, file.Provider, file.Version, len(file.Resources), awsImportHelp)
	}
	docs := "https://raw.githubusercontent.com/hashicorp/terraform-provider-aws/v" + file.Version + "/website/docs/"
	check := func(name string, page awsImportPage, below string) {
		t.Helper()
		if !strings.HasPrefix(page.URL, docs+below) || page.Says == "" || len(page.Import) == 0 || len(page.ids()) != len(page.Import) {
			t.Fatalf("%s: %s: want a page below %s, the sentence that says what the ID is, and examples of `terraform import <address> <ID>`; got %+v; %s",
				awsImportFile, name, docs+below, page, awsImportHelp)
		}
	}
	check("region", file.Region, "guides/")
	if !strings.Contains(file.Region.Says, "`@<region>`") || !strings.Contains(file.Region.ids()[0], "@") {
		t.Fatalf("%s: region: the guide does not say that an import ID ends with @ and a Region: %+v", awsImportFile, file.Region)
	}
	for typ, page := range file.Resources {
		check(typ, page, "r/")
	}
	return awsImport{Region: file.Region, Resources: file.Resources}
}

// Another change edits the rules of these types while the import IDs are
// written, so theirs are not decided: the rules have a natural key, no import
// ID, and no reason. Take a type out of this list with the change that gives
// its rule one or the other.
var importIDPending = []string{}

// ruleLine is the first line of a rule in builtin.yaml.
var ruleLine = regexp.MustCompile(`^  - type: (\S+)$`)

// withoutImportID returns the reason that builtin.yaml gives for a rule
// without an import ID, by type: the text after "# no import_id:", a comment
// among the fields of the rule. The parser of the policy does not read
// comments, so the file is read by its lines here.
func withoutImportID(t *testing.T) map[string]string {
	t.Helper()
	const marker = "    # no import_id:"
	reasons := map[string]string{}
	rules, typ, going := 0, "", false
	for _, line := range strings.Split(string(builtinYAML), "\n") {
		if m := ruleLine.FindStringSubmatch(line); m != nil {
			rules, typ, going = rules+1, m[1], false
			continue
		}
		if reason, ok := strings.CutPrefix(line, marker); ok {
			if _, twice := reasons[typ]; twice || typ == "" {
				t.Errorf("builtin.yaml: %q stands outside a rule, or twice in the rule of %q", line, typ)
			}
			reasons[typ], going = strings.TrimSpace(reason), true
			continue
		}
		// A reason goes on in the comment lines below it that are indented.
		if more, ok := strings.CutPrefix(line, "    #   "); ok && going {
			reasons[typ] += " " + strings.TrimSpace(more)
			continue
		}
		going = false
	}
	if n := len(builtinPolicy(t).Types()); rules != n {
		t.Fatalf("builtin.yaml: %d lines of the form \"  - type: name\" for %d rules: this test reads the comments of a rule by such lines", rules, n)
	}
	return reasons
}

// A person read these pages: the sentence names the parts of the ID in words
// or under other names than the attributes have. Each entry holds for the
// template beside it, without the Region, and for no other.
var importIDReadByAPerson = map[string]struct{ says, id string }{
	"aws_iam_group_policy":         {"using the `group_name:group_policy_name`", "{group}:{name}"},
	"aws_db_snapshot":              {"using the snapshot identifier", "{db_snapshot_identifier}"},
	"aws_db_cluster_snapshot":      {"using the cluster snapshot identifier", "{db_cluster_snapshot_identifier}"},
	"aws_docdb_cluster_snapshot":   {"using the cluster snapshot identifier", "{db_cluster_snapshot_identifier}"},
	"aws_neptune_cluster_snapshot": {"using the cluster snapshot identifier", "{db_cluster_snapshot_identifier}"},
	"aws_iam_user_login_profile":   {"via the IAM User name", "{user}"},
	"aws_neptune_cluster":          {"using the cluster identifier", "{cluster_identifier}"},
	"aws_neptune_cluster_instance": {"using the instance identifier", "{identifier}"},
	// The page's example of the identity is of another bucket than its
	// example of the ID, so the two cannot be compared.
	"aws_s3_directory_bucket": {"import S3 bucket using `bucket`", "{bucket}"},
}

// importIDProblems says what is wrong with the import ID of a rule, measured
// by the schema of the provider and by its documentation. Recover takes an
// object that the ID finds for the one that a create was to make (DESIGN.md
// 13.7), so an ID that can find another object is the mistake to keep out.
func importIDProblems(rule Rule, schema awsSchema, docs awsImport) []string {
	var problems []string
	bad := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	parts, err := template(rule.ImportID)
	if err != nil {
		return []string{err.Error()}
	}

	// The Region. An import without it looks in the Region of the provider,
	// where another object can have the same name.
	_, regional := schema.Resources[rule.Type]["region"]
	n := len(parts)
	suffix := n >= 3 && parts[n-3].attribute != "" && parts[n-2].text == "@" && parts[n-1].attribute == "region"
	switch {
	case regional && !suffix:
		bad("the type has the attribute `region`, and the template does not end with @{region} after an attribute: the import would look in the Region of the provider")
	case suffix && !regional:
		bad("the template ends with @{region}, and the type has no attribute `region`")
	}
	if suffix {
		parts = parts[:n-2]
	}

	var placeholders []string
	pattern, own := "^", ""
	for _, p := range parts {
		pattern += regexp.QuoteMeta(p.text)
		own += p.text
		if p.attribute != "" {
			placeholders = append(placeholders, p.attribute)
			pattern += "(.+)"
			own += "{" + p.attribute + "}"
		}
	}
	page, documented := docs.Resources[rule.Type]
	if !documented {
		return append(problems, fmt.Sprintf("%s has no entry for the type; %s", awsImportFile, awsImportHelp))
	}

	// What the ID is made of: attributes that the type has, one value each;
	// all of the natural key, so that the ID names one object; and nothing
	// else, unless the page makes it a part of the identity.
	for _, p := range placeholders {
		kind, err := schema.kindOf(rule.Type, p)
		switch _, identifies := page.Identity[p]; {
		case err != nil:
			bad("%v", err)
		case !slices.Contains(scalarKinds, kind):
			bad("%q is a %s; want one of %v", p, kind, scalarKinds)
		case !slices.Contains(rule.NaturalKey, p) && !identifies:
			bad("%q is not part of the natural key %v, and the page does not name it as a part of the identity", p, rule.NaturalKey)
		}
	}
	for _, k := range rule.NaturalKey {
		if !slices.Contains(placeholders, k) {
			bad("the natural key has %q and the template does not: the ID would not name one object", k)
		}
	}

	// The page names these parts, in this order.
	read := importIDReadByAPerson[rule.Type]
	switch {
	case read.id != "":
		if read.id != own || !strings.Contains(page.Says, read.says) {
			bad("importIDReadByAPerson holds for the template %q and a page that says %q; the template is %q, and the page says %q", read.id, read.says, own, page.Says)
		}
	case page.Identity != nil:
		// It has an example of the identity by its parts, and the same
		// object as an example of the ID: the template must make one from
		// the other.
		names := slices.Sorted(maps.Keys(page.Identity))
		if want := slices.Sorted(slices.Values(placeholders)); !slices.Equal(names, want) {
			bad("the page identifies an object by %v, and the template is made of %v", names, want)
			break
		}
		var id strings.Builder
		for _, p := range parts {
			id.WriteString(p.text + page.Identity[p.attribute])
		}
		if !slices.Contains(page.ids(), id.String()) {
			bad("with the values of the page's example of the identity the template gives %q, and the page imports by %q", id.String(), page.ids())
		}
	default:
		at := 0
		for _, p := range placeholders {
			i := strings.Index(page.Says[at:], "`"+p+"`")
			if i < 0 {
				bad("the page does not name `%s` here, or not in this place: %q. If it names the attribute in other words, add the type to importIDReadByAPerson", p, page.Says)
				break
			}
			at += i + len(p) + 2
		}
	}
	// The text between the attributes is what the examples have there.
	for _, id := range page.ids() {
		if !regexp.MustCompile(pattern + "$").MatchString(id) {
			bad("the page has the example %q, which the template %q cannot give", id, own)
		}
	}
	return problems
}

// Every rule with a natural key says how recover finds the object: by an
// import ID that the documentation of the provider gives, or not at all,
// with the reason.
func TestBuiltinAWSImportIDs(t *testing.T) {
	schema := loadAWSSchema(t)
	docs := loadAWSImport(t, schema)
	policy := builtinPolicy(t)
	reasons := withoutImportID(t)

	templates := 0
	for _, typ := range awsTypes(policy) {
		rule, _ := policy.Rule(typ)
		reason, marked := reasons[typ]
		switch {
		case slices.Contains(importIDPending, typ):
			if rule.ImportID != "" || marked {
				t.Errorf("%s: its import ID is decided: take the type out of importIDPending", typ)
			}
		case rule.ImportID != "" && marked:
			t.Errorf("%s: the rule has an import ID and a reason for having none", typ)
		case rule.ImportID != "":
			templates++
			for _, problem := range importIDProblems(rule, schema, docs) {
				t.Errorf("%s: import_id %q: %s", typ, rule.ImportID, problem)
			}
		case len(rule.NaturalKey) == 0:
			if marked {
				t.Errorf("%s: \"# no import_id:\" is for a rule with a natural key: without one recover does not look for the object", typ)
			}
		case reason == "":
			t.Errorf("%s: the rule has a natural key and no import_id. Take the ID from the documentation (%s), or say why there is none in a comment line of the rule: \"    # no import_id: reason\"", typ, awsImportHelp)
		default:
			if _, ok := docs.Resources[typ]; !ok {
				t.Errorf("%s: %s has no entry for the type, so nothing shows what the reason was read from; %s", typ, awsImportFile, awsImportHelp)
			}
		}
	}
	if templates == 0 {
		t.Error("no built-in rule has an import ID")
	}
	// The extract holds what the policy asks for and nothing else.
	for typ := range docs.Resources {
		rule, _ := policy.Rule(typ)
		if len(rule.NaturalKey) == 0 && rule.ImportID == "" && !slices.Contains(importIDPending, typ) {
			t.Errorf("%s holds %s, whose rule has neither a natural key nor an import ID; %s", awsImportFile, typ, awsImportHelp)
		}
	}

	// A few by name, so that a change of one is seen as such. "" is none.
	tests := map[string]string{
		"aws_iam_role":              "{name}",
		"aws_iam_role_policy":       "{role}:{name}",
		"aws_s3_bucket":             "{bucket}@{region}",
		"aws_dynamodb_table":        "{name}@{region}",
		"aws_db_instance":           "{identifier}@{region}",
		"aws_lambda_function":       "{function_name}@{region}",
		"aws_keyspaces_table":       "{keyspace_name}/{table_name}@{region}",
		"aws_timestreamwrite_table": "{table_name}:{database_name}@{region}",
		"aws_network_acl_rule":      "{network_acl_id}:{rule_number}:{protocol}:{egress}@{region}",
		// Imported by what only AWS knows.
		"aws_iam_policy":            "",
		"aws_security_group":        "",
		"aws_lb":                    "",
		"aws_sqs_queue":             "",
		"aws_sns_topic":             "",
		"aws_secretsmanager_secret": "",
		// No natural key.
		"aws_vpc":       "",
		"aws_s3_object": "",
	}
	for typ, want := range tests {
		if rule, _ := policy.Rule(typ); rule.ImportID != want {
			t.Errorf("%s: import ID %q, want %q", typ, rule.ImportID, want)
		}
	}

	// Filled in with planned values, a template gives an ID of the form that
	// the page of the type has: a number and a boolean as the page writes
	// them, and the Region as the guide does.
	rule, _ := policy.Rule("aws_network_acl_rule")
	planned := map[string]any{"network_acl_id": "acl-7aaabd18", "rule_number": json.Number("100"), "protocol": "tcp", "egress": false, "region": "eu-west-1"}
	got, err := rule.FillImportID(func(attribute string) (string, error) { return Value(planned, nil, nil, attribute) })
	if want := docs.Resources["aws_network_acl_rule"].ids()[0] + "@eu-west-1"; got != want || err != nil {
		t.Errorf("aws_network_acl_rule: import ID %q, %v; want %q", got, err, want)
	}
}

// The check of the import IDs must refuse what would find another object, or
// none.
func TestImportIDProblems(t *testing.T) {
	schema := loadAWSSchema(t)
	docs := loadAWSImport(t, schema)
	policy := builtinPolicy(t)
	tests := []struct {
		typ, template, want string
	}{
		{"aws_iam_role", "{name}", ""},
		{"aws_dynamodb_table", "{name}@{region}", ""},
		{"aws_iam_group_policy", "{group}:{name}", ""},
		// The Region.
		{"aws_dynamodb_table", "{name}", "the import would look in the Region of the provider"},
		{"aws_dynamodb_table", "{region}@{name}", "does not end with @{region}"},
		{"aws_dynamodb_table", "{name}:{region}", "does not end with @{region}"},
		{"aws_dynamodb_table", "x@{region}", "does not end with @{region}"},
		{"aws_iam_role", "{name}@{region}", "the type has no attribute `region`"},
		// Attributes that the type does not have, or that are not one value.
		{"aws_iam_role", "{nam}", `aws_iam_role has no attribute "nam"`},
		{"aws_dynamodb_table", "{tags}@{region}", `"tags" is a map of string`},
		// More or less than the natural key.
		{"aws_iam_role", "{path}{name}", `"path" is not part of the natural key`},
		{"aws_iam_role_policy", "{name}", `the natural key has "role" and the template does not`},
		{"aws_keyspaces_table", "{table_name}@{region}", `the natural key has "keyspace_name" and the template does not`},
		// Imported by something else than the name.
		{"aws_lb", "{name}@{region}", "the page identifies an object by [arn]"},
		{"aws_security_group", "{vpc_id}/{name}@{region}", "the page identifies an object by [id]"},
		{"aws_sqs_queue", "{name}@{region}", "the page identifies an object by [url]"},
		{"aws_mq_broker", "{broker_name}@{region}", "the page does not name `broker_name`"},
		// Another order, or other text between the parts, than the page has.
		{"aws_iam_role_policy", "{name}:{role}", "with the values of the page's example"},
		{"aws_iam_role_policy", "{role}/{name}", "with the values of the page's example"},
		{"aws_network_acl_rule", "{network_acl_id}:{rule_number}:{egress}:{protocol}@{region}", "with the values of the page's example"},
		{"aws_timestreamwrite_table", "{database_name}:{table_name}@{region}", "the page does not name `table_name` here, or not in this place"},
		{"aws_timestreamwrite_table", "{table_name}/{database_name}@{region}", "which the template"},
		{"aws_keyspaces_table", "{keyspace_name}.{table_name}@{region}", "which the template"},
		{"aws_iam_group_policy", "{name}:{group}", "importIDReadByAPerson holds for the template"},
		{"aws_iam_group_policy", "{group}/{name}", "importIDReadByAPerson holds for the template"},
		// Not a template.
		{"aws_iam_role", "name", "names no attribute"},
	}
	for _, tt := range tests {
		rule, listed := policy.Rule(tt.typ)
		if !listed {
			t.Fatalf("%s has no rule", tt.typ)
		}
		rule.ImportID = tt.template
		got := strings.Join(importIDProblems(rule, schema, docs), "; ")
		if (tt.want == "") != (got == "") || !strings.Contains(got, tt.want) {
			t.Errorf("%s, %q: problems %q, want %q", tt.typ, tt.template, got, tt.want)
		}
	}
	// A type that the extract does not have.
	if got := importIDProblems(Rule{Type: "aws_vpc", ImportID: "{id}@{region}"}, schema, docs); len(got) != 1 || !strings.Contains(got[0], "has no entry for the type") {
		t.Errorf("aws_vpc: problems %q, want the missing entry", got)
	}
}

// What a rule names gets into keys, which are published, and a value that is
// not known at an ordinary change makes that change take the whole state.
func TestBuiltinAWSNamesNothingToKeepOut(t *testing.T) {
	policy := builtinPolicy(t)
	never := map[string]string{
		"endpoint":  "an email address, a phone number, or a URL with a token",
		"qualifier": "usually the version that a function publishes at every deploy",
		"password":  "a secret", "secret_string": "a secret", "policy": "a document",
	}
	for _, typ := range policy.Types() {
		rule, _ := policy.Rule(typ)
		paths := slices.Clone(rule.NaturalKey)
		for _, touch := range rule.Touches {
			paths = append(paths, touch.Attributes...)
		}
		for _, path := range paths {
			if why := never[path]; why != "" {
				t.Errorf("%s: the rule names %q, which can hold %s", typ, path, why)
			}
		}
	}
}

// The types that are another name for a kind of object, and the types that
// adopt an object which exists (DESIGN.md 13.4, 13.5): what a plan of each
// claims under the rules that ship.
func TestBuiltinAWSOtherNames(t *testing.T) {
	policy := builtinPolicy(t)
	const provider = "registry.terraform.io/hashicorp/aws"
	keys := func(t *testing.T, c Change) []string {
		t.Helper()
		c.Provider = provider
		// Nothing is created beside it, and the configuration sets what it must.
		c.OwnCreate = func(string) bool { return false }
		claims, exclusive := policy.Keys(c)
		if exclusive != "" {
			t.Fatalf("%s: exclusive: %s", c.Address, exclusive)
		}
		var out []string
		for _, claim := range claims {
			out = append(out, string(claim.Mode)+" "+string(claim.Key))
		}
		slices.Sort(out)
		// The same keys under the type's own name, for claims from before the
		// rule had same_as, are left out: each has one under the usual type.
		return slices.DeleteFunc(out, func(key string) bool {
			kind, _ := policy.Kind(c.Type)
			return kind != c.Type && slices.Contains(out, strings.Replace(key, "/"+c.Type+"/", "/"+kind+"/", 1)) && strings.Contains(key, "/"+c.Type+"/")
		})
	}
	conflict := func(t *testing.T, a, b Change) bool {
		t.Helper()
		var sides [2]*footprint.Footprint
		for i, c := range []Change{a, b} {
			c.Provider = provider
			claims, exclusive := policy.Keys(c)
			if exclusive != "" {
				t.Fatalf("%s: exclusive: %s", c.Address, exclusive)
			}
			fp, err := footprint.New(claims)
			if err != nil {
				t.Fatal(err)
			}
			sides[i] = fp
		}
		return len(footprint.Conflicts(sides[0], sides[1])) > 0 && len(footprint.Conflicts(sides[1], sides[0])) > 0
	}
	created := object{"id": true, "arn": true}

	const lbARN = "arn:aws:elasticloadbalancing:eu-west-1:123456789012:loadbalancer/app/web/50dc6c495c0c9188"
	lb := object{"id": lbARN, "arn": lbARN, "name": "web"}
	t.Run("aws_alb is an aws_lb", func(t *testing.T) {
		create := Change{Address: "aws_alb.web", Type: "aws_alb", After: object{"name": "web"}, AfterUnknown: created}
		if got := keys(t, create); !slices.Equal(got, []string{"w real:aws/aws_lb/name=web"}) {
			t.Errorf("a create: %q", got)
		}
		update := Change{Address: "aws_alb.web", Type: "aws_alb", Before: lb, After: lb}
		if got := keys(t, update); !slices.Equal(got, []string{"w real:aws/aws_lb/" + lbARN, "w real:aws/aws_lb/name=web"}) {
			t.Errorf("an update: %q", got)
		}
		same := Change{Address: "aws_lb.web", Type: "aws_lb", Before: lb, After: lb}
		if !slices.Equal(keys(t, same), keys(t, update)) {
			t.Errorf("one load balancer under two types: %q and %q", keys(t, same), keys(t, update))
		}
		other := Change{Address: "aws_lb.new", Type: "aws_lb", After: object{"name": "web"}, AfterUnknown: created}
		if !conflict(t, create, other) {
			t.Error("two creates of one name, as aws_alb and as aws_lb, do not collide")
		}
		for _, typ := range []string{"aws_lb_listener", "aws_alb_listener"} {
			listener := Change{Address: typ + ".l", Type: typ, After: object{"load_balancer_arn": lbARN, "port": nil}, AfterUnknown: created}
			if !conflict(t, listener, update) {
				t.Errorf("a new %s and an update of its aws_alb do not meet", typ)
			}
		}
	})
	t.Run("the other aws_alb types", func(t *testing.T) {
		const listenerARN = "arn:aws:elasticloadbalancing:eu-west-1:123456789012:listener/app/web/50dc6c495c0c9188/f2f7dc8efc522ab2"
		listener := object{"id": listenerARN, "arn": listenerARN, "load_balancer_arn": lbARN, "port": json.Number("443")}
		update := Change{Address: "aws_alb_listener.l", Type: "aws_alb_listener", Before: listener, After: listener}
		if got := keys(t, update); !slices.Equal(got, []string{"c real:aws/aws_lb/" + lbARN, "w real:aws/aws_lb_listener/" + listenerARN, "w real:aws/aws_lb_listener/load_balancer_arn=" + strings.ReplaceAll(lbARN, "/", "%2F") + ",port=443"}) {
			t.Errorf("an update of a listener: %q", got)
		}
		rule := Change{Address: "aws_lb_listener_rule.r", Type: "aws_lb_listener_rule", After: object{"listener_arn": listenerARN, "priority": nil}, AfterUnknown: created}
		if !conflict(t, rule, update) {
			t.Error("a new rule and an update of its aws_alb_listener do not meet")
		}
		// A priority is unique in the listener, under either name.
		at := object{"listener_arn": listenerARN, "priority": json.Number("10")}
		one := Change{Address: "aws_lb_listener_rule.r", Type: "aws_lb_listener_rule", After: at, AfterUnknown: created}
		two := Change{Address: "aws_alb_listener_rule.r", Type: "aws_alb_listener_rule", After: at, AfterUnknown: created}
		if !conflict(t, one, two) {
			t.Error("two new rules with one priority, as aws_alb_listener_rule and as aws_lb_listener_rule, do not collide")
		}
		create := Change{Address: "aws_alb_target_group.g", Type: "aws_alb_target_group", After: object{"name": "web"}, AfterUnknown: created}
		if got := keys(t, create); !slices.Equal(got, []string{"w real:aws/aws_lb_target_group/name=web"}) {
			t.Errorf("a create of a target group: %q", got)
		}
	})
	t.Run("a directory bucket is a bucket to what names it", func(t *testing.T) {
		const name = "logs--euw1-az1--x-s3"
		create := Change{Address: "aws_s3_directory_bucket.logs", Type: "aws_s3_directory_bucket", After: object{"bucket": name}, AfterUnknown: created}
		if got := keys(t, create); !slices.Equal(got, []string{"w real:aws/aws_s3_bucket/bucket=" + name}) {
			t.Errorf("a create: %q", got)
		}
		bucket := object{"id": name, "arn": "arn:aws:s3express:eu-west-1:123456789012:bucket/" + name, "bucket": name}
		update := Change{Address: "aws_s3_directory_bucket.logs", Type: "aws_s3_directory_bucket", Before: bucket, After: bucket}
		policyOf := Change{Address: "aws_s3_bucket_policy.logs", Type: "aws_s3_bucket_policy", After: object{"bucket": name}, AfterUnknown: object{"id": true}}
		if !conflict(t, policyOf, update) {
			t.Error("a policy and an update of its directory bucket do not meet")
		}
	})

	// The types that adopt: a create must exclude whoever changes the object.
	t.Run("a create that adopts an object which the plan cannot name takes the whole state", func(t *testing.T) {
		for typ, after := range map[string]object{
			"aws_default_vpc":            {},
			"aws_default_subnet":         {"availability_zone": "eu-west-1a"},
			"aws_default_security_group": {"vpc_id": "vpc-1"},
		} {
			c := Change{Address: typ + ".d", Type: typ, Provider: provider, After: after, AfterUnknown: created, OwnCreate: func(string) bool { return false }}
			if claims, exclusive := policy.Keys(c); claims != nil || !strings.Contains(exclusive, typ+".d: id is not known") {
				t.Errorf("%s: %d claims, %q", typ, len(claims), exclusive)
			}
		}
	})
	t.Run("once it is managed it is an object of the usual type", func(t *testing.T) {
		group := object{"id": "sg-1", "arn": "arn:aws:ec2:eu-west-1:123456789012:security-group/sg-1", "vpc_id": "vpc-1"}
		update := Change{Address: "aws_default_security_group.d", Type: "aws_default_security_group", Before: group, After: group}
		rule := Change{Address: "aws_security_group_rule.r", Type: "aws_security_group_rule", After: object{"security_group_id": "sg-1"}, AfterUnknown: object{"id": true}}
		if !conflict(t, rule, update) {
			t.Error("a rule and an update of its default security group do not meet")
		}
	})
	t.Run("a create that adopts an object which the configuration names claims it", func(t *testing.T) {
		table := Change{Address: "aws_default_route_table.d", Type: "aws_default_route_table", After: object{"default_route_table_id": "rtb-1"}, AfterUnknown: created}
		if got := keys(t, table); !slices.Equal(got, []string{"w real:aws/aws_route_table/rtb-1"}) {
			t.Errorf("the default route table: %q", got)
		}
		route := Change{Address: "aws_route.r", Type: "aws_route", After: object{"route_table_id": "rtb-1", "destination_cidr_block": "10.0.0.0/8", "destination_ipv6_cidr_block": nil, "destination_prefix_list_id": nil}, AfterUnknown: object{"id": true}}
		if !conflict(t, route, table) {
			t.Error("a new route and the adoption of its table do not meet")
		}
		acl := Change{Address: "aws_default_network_acl.d", Type: "aws_default_network_acl", After: object{"default_network_acl_id": "acl-1", "subnet_ids": nil}, AfterUnknown: created}
		if got := keys(t, acl); !slices.Equal(got, []string{"w real:aws/aws_network_acl/acl-1"}) {
			t.Errorf("the default network ACL: %q", got)
		}
	})
}
