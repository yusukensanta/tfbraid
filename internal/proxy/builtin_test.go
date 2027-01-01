package proxy

import (
	"os"
	"regexp"
	"slices"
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
	"aws_iam_instance_profile": "CreateInstanceProfile AddRoleToInstanceProfile",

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
	"aws_subnet":      "CreateSubnet",
	"aws_route_table": "CreateRouteTable CreateRoute", "aws_default_route_table": "CreateRoute DeleteRoute",
	"aws_route":                              "CreateRoute ReplaceRoute DeleteRoute",
	"aws_route_table_association":            "AssociateRouteTable",
	"aws_internet_gateway":                   "CreateInternetGateway AttachInternetGateway",
	"aws_internet_gateway_attachment":        "AttachInternetGateway DetachInternetGateway",
	"aws_network_acl":                        "CreateNetworkAcl",
	"aws_security_group":                     "DeleteSecurityGroup AuthorizeSecurityGroupIngress",
	"aws_default_security_group":             "AuthorizeSecurityGroupIngress AuthorizeSecurityGroupEgress",
	"aws_vpc_security_group_ingress_rule":    "AuthorizeSecurityGroupIngress RevokeSecurityGroupIngress",
	"aws_vpc_security_group_egress_rule":     "AuthorizeSecurityGroupEgress RevokeSecurityGroupEgress",
	"aws_vpc_security_group_rules_exclusive": "AuthorizeSecurityGroupIngress RevokeSecurityGroupIngress",
	"aws_vpc_endpoint":                       "CreateVpcEndpoint",
	"aws_ebs_volume":                         "CreateVolume ModifyVolume DeleteVolume",
}

// otherServices are the types of the built-in policy whose calls go to none of
// S3, IAM, and EC2.
const otherServices = `
	aws_kms_key aws_kms_external_key aws_kms_replica_key aws_kms_replica_external_key aws_kms_alias aws_kms_grant
	aws_kms_key_policy aws_lb aws_lb_target_group aws_lb_listener aws_lb_listener_rule aws_lb_listener_certificate
	aws_lb_target_group_attachment aws_alb aws_alb_target_group aws_alb_listener aws_alb_listener_rule
	aws_alb_listener_certificate aws_alb_target_group_attachment aws_route53_zone aws_route53_record
	aws_route53_records_exclusive aws_route53_zone_association aws_route53_vpc_association_authorization
	aws_route53_query_log aws_route53_hosted_zone_dnssec aws_route53_key_signing_key aws_dynamodb_table
	aws_db_instance aws_rds_cluster aws_db_snapshot aws_db_cluster_snapshot aws_docdb_cluster_snapshot
	aws_neptune_cluster_snapshot aws_docdb_cluster aws_neptune_cluster aws_redshift_cluster
	aws_elasticache_replication_group aws_elasticache_cluster aws_elasticache_serverless_cache aws_memorydb_cluster
	aws_opensearch_domain aws_elasticsearch_domain aws_efs_file_system aws_fsx_lustre_file_system
	aws_fsx_windows_file_system aws_fsx_ontap_file_system aws_fsx_ontap_volume aws_fsx_openzfs_file_system
	aws_fsx_openzfs_volume aws_backup_vault aws_glacier_vault aws_ecr_repository aws_cloudwatch_log_group
	aws_secretsmanager_secret aws_kinesis_stream aws_sqs_queue aws_msk_cluster aws_mq_broker aws_keyspaces_table
	aws_timestreamwrite_table aws_qldb_ledger aws_cognito_user_pool aws_eks_cluster aws_organizations_account
	aws_lambda_function aws_ecs_cluster aws_autoscaling_group aws_sfn_state_machine aws_cloudformation_stack
	aws_cloudwatch_metric_alarm aws_sns_topic aws_ssm_parameter aws_rds_cluster_instance aws_docdb_cluster_instance
	aws_neptune_cluster_instance aws_timestreamwrite_database aws_db_subnet_group aws_docdb_subnet_group
	aws_neptune_subnet_group aws_db_parameter_group aws_neptune_parameter_group aws_db_option_group
	aws_rds_cluster_parameter_group aws_docdb_cluster_parameter_group aws_neptune_cluster_parameter_group
	aws_elasticache_subnet_group aws_elasticache_parameter_group aws_sqs_queue_policy aws_sqs_queue_redrive_policy
	aws_sqs_queue_redrive_allow_policy aws_sns_topic_policy aws_sns_topic_data_protection_policy
	aws_sns_topic_subscription aws_secretsmanager_secret_version aws_secretsmanager_secret_policy
	aws_secretsmanager_secret_rotation aws_lambda_permission aws_lambda_alias aws_lambda_function_url
	aws_lambda_function_event_invoke_config aws_lambda_provisioned_concurrency_config aws_lambda_resource_policy
	aws_lambda_event_source_mapping aws_cloudwatch_log_subscription_filter aws_cloudwatch_log_metric_filter
	aws_cloudwatch_log_stream aws_cloudwatch_log_data_protection_policy aws_ecs_service
	aws_ecs_cluster_capacity_providers
`

// Every type of the built-in policy is one of another service, is guarded, or is
// named among those that are not, so that a rule that is added does not go
// unguarded unnoticed.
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
		by, guarded := guardedTypes[typ]
		said := strings.Contains(unguarded, "`"+typ+"`")
		if slices.Contains(strings.Fields(otherServices), typ) {
			if guarded {
				t.Errorf("%s is guarded, and said to be of another service", typ)
			}
			continue
		}
		types++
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
