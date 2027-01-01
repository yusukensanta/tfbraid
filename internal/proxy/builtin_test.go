package proxy

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// guardedTypes are the actions of the table by which each type of the built-in
// policy writes, for the types of S3, IAM, and EC2 that are guarded. "S3" stands
// for the calls of S3, which are not told apart by an action.
var guardedTypes = map[string]string{
	"aws_iam_role":             "CreateRole UpdateRole DeleteRole",
	"aws_iam_policy":           "CreatePolicy CreatePolicyVersion DeletePolicy",
	"aws_iam_user":             "CreateUser UpdateUser DeleteUser",
	"aws_iam_group":            "CreateGroup UpdateGroup DeleteGroup",
	"aws_iam_instance_profile": "CreateInstanceProfile AddRoleToInstanceProfile DeleteInstanceProfile",

	"aws_iam_role_policy_attachment":             "AttachRolePolicy DetachRolePolicy",
	"aws_iam_user_policy_attachment":             "AttachUserPolicy DetachUserPolicy",
	"aws_iam_group_policy_attachment":            "AttachGroupPolicy DetachGroupPolicy",
	"aws_iam_policy_attachment":                  "AttachRolePolicy DetachRolePolicy",
	"aws_iam_role_policy":                        "PutRolePolicy DeleteRolePolicy",
	"aws_iam_user_policy":                        "PutUserPolicy DeleteUserPolicy",
	"aws_iam_group_policy":                       "PutGroupPolicy DeleteGroupPolicy",
	"aws_iam_role_policies_exclusive":            "PutRolePolicy DeleteRolePolicy",
	"aws_iam_role_policy_attachments_exclusive":  "AttachRolePolicy DetachRolePolicy",
	"aws_iam_user_policies_exclusive":            "PutUserPolicy DeleteUserPolicy",
	"aws_iam_user_policy_attachments_exclusive":  "AttachUserPolicy DetachUserPolicy",
	"aws_iam_group_policies_exclusive":           "PutGroupPolicy DeleteGroupPolicy",
	"aws_iam_group_policy_attachments_exclusive": "AttachGroupPolicy DetachGroupPolicy",

	"aws_s3_bucket": "S3", "aws_s3_bucket_abac": "S3", "aws_s3_bucket_accelerate_configuration": "S3", "aws_s3_bucket_acl": "S3",
	"aws_s3_bucket_analytics_configuration": "S3", "aws_s3_bucket_cors_configuration": "S3",
	"aws_s3_bucket_intelligent_tiering_configuration": "S3", "aws_s3_bucket_inventory": "S3",
	"aws_s3_bucket_lifecycle_configuration": "S3", "aws_s3_bucket_logging": "S3", "aws_s3_bucket_metric": "S3",
	"aws_s3_bucket_notification": "S3", "aws_s3_bucket_object_lock_configuration": "S3", "aws_s3_bucket_ownership_controls": "S3",
	"aws_s3_bucket_policy": "S3", "aws_s3_bucket_public_access_block": "S3", "aws_s3_bucket_replication_configuration": "S3",
	"aws_s3_bucket_request_payment_configuration": "S3", "aws_s3_bucket_server_side_encryption_configuration": "S3",
	"aws_s3_bucket_versioning": "S3", "aws_s3_bucket_website_configuration": "S3", "aws_s3_object": "S3",
	"aws_s3_object_copy": "S3", "aws_s3_bucket_object": "S3",

	"aws_vpc": "CreateVpc ModifyVpcAttribute DeleteVpc", "aws_default_vpc": "ModifyVpcAttribute",
	"aws_subnet": "CreateSubnet ModifySubnetAttribute DeleteSubnet", "aws_default_subnet": "ModifySubnetAttribute",
	"aws_route_table": "CreateRouteTable DeleteRouteTable CreateRoute", "aws_default_route_table": "CreateRoute DeleteRoute",
	"aws_route":                              "CreateRoute ReplaceRoute DeleteRoute",
	"aws_route_table_association":            "AssociateRouteTable",
	"aws_internet_gateway":                   "CreateInternetGateway AttachInternetGateway DeleteInternetGateway",
	"aws_internet_gateway_attachment":        "AttachInternetGateway DetachInternetGateway",
	"aws_network_acl":                        "CreateNetworkAcl DeleteNetworkAcl",
	"aws_security_group":                     "DeleteSecurityGroup AuthorizeSecurityGroupIngress",
	"aws_default_security_group":             "AuthorizeSecurityGroupIngress AuthorizeSecurityGroupEgress",
	"aws_security_group_rule":                "AuthorizeSecurityGroupIngress AuthorizeSecurityGroupEgress",
	"aws_vpc_security_group_ingress_rule":    "AuthorizeSecurityGroupIngress RevokeSecurityGroupIngress",
	"aws_vpc_security_group_egress_rule":     "AuthorizeSecurityGroupEgress RevokeSecurityGroupEgress",
	"aws_vpc_security_group_rules_exclusive": "AuthorizeSecurityGroupIngress RevokeSecurityGroupIngress",
	"aws_vpc_endpoint":                       "CreateVpcEndpoint DeleteVpcEndpoints",
	"aws_ebs_volume":                         "CreateVolume ModifyVolume DeleteVolume",
}

// of the services whose calls are guarded, by how a type begins. Route 53 is
// not one of them.
var typesOfGuarded = regexp.MustCompile(`^aws_(iam|s3|vpc|vpn|subnet|route_|route$|security_group|internet_gateway|nat_gateway|network_|` +
	`default_|egress_only|main_route|eip|ebs|instance|ami|launch|key_pair|ec2_|volume|flow_log|placement|spot)`)

// A type that the built-in policy names for S3, IAM, or EC2 is either guarded,
// or is named among those that are not, so that a rule that is added does not
// go unguarded unnoticed.
func TestEveryTypeOfThePolicyIsGuardedOrSaidNotToBe(t *testing.T) {
	builtin, err := os.ReadFile("../verify/builtin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	page, err := os.ReadFile("../../docs/usage/proxy.md")
	if err != nil {
		t.Fatal(err)
	}
	_, unguarded, ok := strings.Cut(string(page), "### What is not guarded")
	unguarded, _, _ = strings.Cut(unguarded, "\n## ")
	if !ok {
		t.Fatal("the page has no list of what is not guarded")
	}
	types := 0
	for _, m := range regexp.MustCompile(`(?m)^  - type: (aws_\w+)`).FindAllStringSubmatch(string(builtin), -1) {
		typ := m[1]
		if !typesOfGuarded.MatchString(typ) {
			continue
		}
		types++
		by, guarded := guardedTypes[typ]
		said := strings.Contains(unguarded, "`"+typ+"`")
		if guarded == said {
			t.Errorf("%s: guarded %t, named as not guarded %t: it is one of the two", typ, guarded, said)
		}
		for _, action := range strings.Fields(by) {
			_, iam := actions["IAM"][action]
			_, ec2 := actions["EC2"][action]
			if action != "S3" && !iam && !ec2 {
				t.Errorf("%s: %s is not in the table", typ, action)
			}
		}
	}
	if types < 80 {
		t.Errorf("only %d types were found", types)
	}
}
