# The built-in policy for AWS

tfbraid ships with rules for the core resource types of the provider
`hashicorp/aws`. A rule says what a change of a resource contends on beyond the
resource itself, what names an object before it exists, by which ID it is found
again, and how far a change can be undone. [DESIGN.md 13.4](DESIGN.md#134-shared-resource-classification)
defines the format and the modes; this page lists the rules that ship.

The rules are in
[internal/verify/builtin.yaml](../internal/verify/builtin.yaml), with the reason
for each choice in a comment. Every type and attribute in them is checked
against the schema of hashicorp/aws 6.75.0 by a test. The rules take effect
where tfbraid derives the keys of real objects from a plan (DESIGN.md 13.5);
the table at the top of [DESIGN.md](DESIGN.md) says whether that is built.

With another version of the provider a type can lack an attribute that its
rule names. A change of a resource of that type then takes the whole state
for itself, and the plan carries a note, `EXCLUSIVE_CHANGE`, that names the
type and the attribute. A rule for the type in `.tfbraid/policy.yaml` that
fits the provider in use ends it ([Changing a rule](#changing-a-rule)).

## How to read the tables

Every write claims the object itself, exclusively. The tables do not repeat
that. A type that is in no table claims the object and nothing else.

| Column | Meaning |
|---|---|
| Also claims | `` `aws_x` c by `attr` ``: the object of type `aws_x` whose ID or ARN the attribute `attr` holds, in mode `c`. Two changes that claim one object in mode `c` run together. A claim in mode `w` runs together with no other claim on that object. An attribute that holds a list claims every element. `` same as `aws_x` ``: the objects of the type are objects of `aws_x`, so the claim on the object itself and the natural key are made under `aws_x`, and meet whatever claims an `aws_x` |
| Natural key | The attributes that name the object at AWS. Two transactions that both create an object with the same values wait for each other. A value that is unknown in the plan, such as a name that the provider generates, collides with nothing |
| Undo | `stores data`: a create is lossy to undo, a delete and a replace are irreversible. `one-way`: an update that changes the attribute is irreversible. `delete: irreversible`: the class of that action. Empty: the classes of DESIGN.md 13.8 for the action alone |

An entry by several attributes, or one that is named like the type of its own
row, is a domain and not a parent: the values that identify the instance at AWS
where its `id` does not. Bucket and key of an object are one. A domain is
always `w`: two transactions never write the same thing together.

## How the modes were chosen

A wrong `c` lets two changes run together that must not; a missing rule only
keeps the default. So:

- `c` is written only where every child is a call of its own at the API of AWS,
  so that adding or removing different children gives the same result in either
  order. Rules of a security group, routes of a route table, record sets of a
  zone, and attachments of policies to a role are such children.
- `w` is written where the provider reads a document or a list from the parent,
  changes it, and writes it back; where a resource sets the one value that the
  parent has of something, such as the DHCP options of a VPC; and for a
  resource that removes every child that it does not list, such as
  `aws_iam_role_policy_attachments_exclusive`.
- A parent is what contains the instance, or one of the two objects that an
  attachment joins. What an instance only refers to, such as the target group
  of a listener or the group that a rule lets in, gets no entry: tfbraid finds
  references in the configuration (DESIGN.md 13.1).
- The attribute of a parent is one that the configuration must set, or that is
  empty when it does not. An attribute that the provider fills in when it is
  left out gets no entry, because its value is unknown in a plan although
  nobody creates the parent.
- Some types are another name for a kind of object: `aws_alb` for `aws_lb`.
  Their rule says `same as`, and both names then give one claim for one
  object. A create of such a type makes a new object, like any create.
- Other types manage an object that exists already: `aws_default_vpc`,
  `aws_default_subnet`, `aws_default_security_group`,
  `aws_default_route_table`, `aws_default_network_acl`. The provider does not
  create that object: it adopts it, and for a security group, a route table,
  and a network ACL it removes at once every rule or route that the resource
  does not list. A plan shows the adoption as a create, and it must not run
  beside a change of the object. So these rules do not say `same as`: they
  claim the object under the usual type in mode `w`, by an attribute.
  - `aws_default_route_table` and `aws_default_network_acl` name the object
    in the configuration (`default_route_table_id`,
    `default_network_acl_id`), so the plan of the adoption knows which object
    it is and claims it.
  - `aws_default_vpc`, `aws_default_subnet`, and `aws_default_security_group`
    are claimed by their own `id`, which the plan of the adoption does not
    know. The adoption therefore takes the whole state for itself, and runs
    beside no other change. Later changes claim the object like any other.

## IAM

Roles, users, groups, and policies have names that are unique in the account.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_iam_role` |  | `name` |  |
| `aws_iam_policy` |  | `name` |  |
| `aws_iam_user` |  | `name` |  |
| `aws_iam_group` |  | `name` |  |
| `aws_iam_instance_profile` | `aws_iam_role` c by `role` | `name` |  |
| `aws_iam_openid_connect_provider` |  | `url` |  |
| `aws_iam_saml_provider` |  | `name` |  |
| `aws_iam_server_certificate` |  | `name` |  |

Attachments and inline policies run together on one role, user, or group, and
a change of the role itself waits for them. `role`, `user`, and `group` hold
names, and the name is the `id` of the parent. Attaching a policy twice
succeeds at AWS, so the pair of role and policy is a domain. A policy cannot be
deleted while it is attached, so an attachment claims it in mode `c`.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_iam_role_policy_attachment` | `aws_iam_role` c by `role`; `aws_iam_policy` c by `policy_arn`; `aws_iam_role_policy_attachment` w by `role`, `policy_arn` |  |  |
| `aws_iam_user_policy_attachment` | `aws_iam_user` c by `user`; `aws_iam_policy` c by `policy_arn`; `aws_iam_user_policy_attachment` w by `user`, `policy_arn` |  |  |
| `aws_iam_group_policy_attachment` | `aws_iam_group` c by `group`; `aws_iam_policy` c by `policy_arn`; `aws_iam_group_policy_attachment` w by `group`, `policy_arn` |  |  |
| `aws_iam_role_policy` | `aws_iam_role` c by `role` | `role`, `name` |  |
| `aws_iam_user_policy` | `aws_iam_user` c by `user` | `user`, `name` |  |
| `aws_iam_group_policy` | `aws_iam_group` c by `group` | `group`, `name` |  |
| `aws_iam_role_policies_exclusive` | `aws_iam_role` w by `role_name` |  |  |
| `aws_iam_role_policy_attachments_exclusive` | `aws_iam_role` w by `role_name`; `aws_iam_policy` c by `policy_arns` |  |  |
| `aws_iam_user_policies_exclusive` | `aws_iam_user` w by `user_name` |  |  |
| `aws_iam_user_policy_attachments_exclusive` | `aws_iam_user` w by `user_name`; `aws_iam_policy` c by `policy_arns` |  |  |
| `aws_iam_group_policies_exclusive` | `aws_iam_group` w by `group_name` |  |  |
| `aws_iam_group_policy_attachments_exclusive` | `aws_iam_group` w by `group_name`; `aws_iam_policy` c by `policy_arns` |  |  |
| `aws_iam_policy_attachment` | `aws_iam_policy` w by `policy_arn`; `aws_iam_role` c by `roles`; `aws_iam_user` c by `users`; `aws_iam_group` c by `groups` |  |  |
| `aws_iam_group_membership` | `aws_iam_group` w by `group`; `aws_iam_user` c by `users` |  |  |
| `aws_iam_user_group_membership` | `aws_iam_user` c by `user`; `aws_iam_group` c by `groups` |  |  |
| `aws_iam_access_key` | `aws_iam_user` c by `user` |  |  |
| `aws_iam_user_login_profile` | `aws_iam_user` c by `user` |  |  |
| `aws_iam_user_ssh_key` | `aws_iam_user` c by `username` |  |  |
| `aws_iam_service_specific_credential` | `aws_iam_user` c by `user_name` |  |  |
| `aws_iam_signing_certificate` | `aws_iam_user` c by `user_name` |  |  |

## KMS

A key holds key material. Its delete is scheduled, and a person can cancel it
until the waiting period ends. tfbraid cannot, and a key that is created again
is another key, so the classes are those of a type that stores data. Aliases,
grants, and the key policy meet `aws_kms_key` only, not the three other types
of keys.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_kms_key` |  |  | stores data |
| `aws_kms_external_key` |  |  | stores data |
| `aws_kms_replica_key` |  |  | stores data |
| `aws_kms_replica_external_key` |  |  | stores data |
| `aws_kms_alias` | `aws_kms_key` c by `target_key_id` | `name` |  |
| `aws_kms_grant` | `aws_kms_key` c by `key_id` |  |  |
| `aws_kms_key_policy` | `aws_kms_key` w by `key_id` |  |  |

## VPC

What a VPC contains runs together; a change of the VPC waits. A security group
does not claim its VPC: see [Security groups](#security-groups).

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_vpc` |  |  |  |
| `aws_subnet` | `aws_vpc` c by `vpc_id` |  |  |
| `aws_route_table` | `aws_vpc` c by `vpc_id` |  |  |
| `aws_network_acl` | `aws_vpc` c by `vpc_id` |  |  |
| `aws_egress_only_internet_gateway` | `aws_vpc` c by `vpc_id` |  |  |
| `aws_vpc_endpoint` | `aws_vpc` c by `vpc_id` |  |  |
| `aws_vpc_ipv4_cidr_block_association` | `aws_vpc` c by `vpc_id` |  |  |
| `aws_vpc_ipv6_cidr_block_association` | `aws_vpc` c by `vpc_id` |  |  |
| `aws_vpc_peering_connection` | `aws_vpc` c by `vpc_id`; `aws_vpc` c by `peer_vpc_id` |  |  |
| `aws_internet_gateway_attachment` | `aws_internet_gateway` w by `internet_gateway_id`; `aws_vpc` c by `vpc_id` |  |  |
| `aws_vpn_gateway_attachment` | `aws_vpn_gateway` w by `vpn_gateway_id`; `aws_vpc` c by `vpc_id` |  |  |
| `aws_vpc_dhcp_options_association` | `aws_vpc` w by `vpc_id` |  |  |
| `aws_main_route_table_association` | `aws_vpc` w by `vpc_id`; `aws_route_table` c by `route_table_id` |  |  |
| `aws_default_vpc` | `aws_vpc` w by `id` |  |  |
| `aws_default_subnet` | `aws_subnet` w by `id` |  |  |

## Route tables

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_route` | `aws_route_table` c by `route_table_id` |  |  |
| `aws_route_table_association` | `aws_route_table` c by `route_table_id`; `aws_subnet` c by `subnet_id`; `aws_route_table_association` w by `subnet_id` |  |  |
| `aws_vpn_gateway_route_propagation` | `aws_route_table` c by `route_table_id`; `aws_vpn_gateway` c by `vpn_gateway_id` |  |  |
| `aws_vpc_endpoint_route_table_association` | `aws_route_table` c by `route_table_id`; `aws_vpc_endpoint` c by `vpc_endpoint_id` |  |  |
| `aws_default_route_table` | `aws_route_table` w by `default_route_table_id` |  |  |

A subnet has one route table. The entry under the name
`aws_route_table_association` is that place: two associations of one subnet
never run together.

## Network ACLs

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_network_acl_rule` | `aws_network_acl` c by `network_acl_id` | `network_acl_id`, `egress`, `rule_number` |  |
| `aws_network_acl_association` | `aws_network_acl` c by `network_acl_id`; `aws_subnet` c by `subnet_id`; `aws_network_acl_association` w by `subnet_id` |  |  |
| `aws_default_network_acl` | `aws_network_acl` w by `default_network_acl_id` |  |  |

A subnet has one network ACL, and associating another replaces it without an
error. The entry under the name `aws_network_acl_association` is that place.

## Security groups

Two transactions that add rules to one group run together. A change of the
group waits for them, and so does a resource that lists all rules of the group.
The group claims the object only, as DESIGN.md 13.4 has it: `vpc_id` is filled
in by the provider when the configuration leaves it out.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_security_group` |  | `vpc_id`, `name` |  |
| `aws_vpc_security_group_ingress_rule` | `aws_security_group` c by `security_group_id` |  |  |
| `aws_vpc_security_group_egress_rule` | `aws_security_group` c by `security_group_id` |  |  |
| `aws_security_group_rule` | `aws_security_group` c by `security_group_id` |  |  |
| `aws_vpc_security_group_rules_exclusive` | `aws_security_group` w by `security_group_id` |  |  |
| `aws_default_security_group` | `aws_security_group` w by `id` |  |  |
| `aws_network_interface_sg_attachment` | `aws_network_interface` w by `network_interface_id` |  |  |

## Load balancers

The `id` of a load balancer, a listener, and a target group is its ARN. The
`aws_alb` types are the `aws_lb` types under an older name; the provider says
that the function is identical. A load balancer, a listener, and a target
group are therefore claimed as `aws_lb`, `aws_lb_listener`, and
`aws_lb_target_group` whichever name the resource has, and two creates of one
name collide across the two names. The other three `aws_alb` types need
nothing for that: they claim their parents under the `aws_lb` names already.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_lb` |  | `name` |  |
| `aws_lb_target_group` |  | `name` |  |
| `aws_lb_listener` | `aws_lb` c by `load_balancer_arn` |  |  |
| `aws_lb_listener_rule` | `aws_lb_listener` c by `listener_arn` | `listener_arn`, `priority` |  |
| `aws_lb_listener_certificate` | `aws_lb_listener` c by `listener_arn` |  |  |
| `aws_lb_target_group_attachment` | `aws_lb_target_group` c by `target_group_arn`; `aws_lb_target_group_attachment` w by `target_group_arn`, `target_id` |  |  |
| `aws_alb` | same as `aws_lb` | `name` |  |
| `aws_alb_target_group` | same as `aws_lb_target_group` | `name` |  |
| `aws_alb_listener` | same as `aws_lb_listener`; `aws_lb` c by `load_balancer_arn` |  |  |
| `aws_alb_listener_rule` | `aws_lb_listener` c by `listener_arn` | `listener_arn`, `priority` |  |
| `aws_alb_listener_certificate` | `aws_lb_listener` c by `listener_arn` |  |  |
| `aws_alb_target_group_attachment` | `aws_lb_target_group` c by `target_group_arn`; `aws_lb_target_group_attachment` w by `target_group_arn`, `target_id` |  |  |

## DNS

Record sets of one zone run together. Zone, name, and type are a domain,
because a create with `allow_overwrite` replaces what is there.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_route53_zone` |  |  |  |
| `aws_route53_record` | `aws_route53_zone` c by `zone_id`; `aws_route53_record` w by `zone_id`, `name`, `type` |  |  |
| `aws_route53_records_exclusive` | `aws_route53_zone` w by `zone_id` |  |  |
| `aws_route53_zone_association` | `aws_route53_zone` c by `zone_id`; `aws_vpc` c by `vpc_id` |  |  |
| `aws_route53_vpc_association_authorization` | `aws_route53_zone` c by `zone_id` |  |  |
| `aws_route53_query_log` | `aws_route53_zone` c by `zone_id` |  |  |
| `aws_route53_hosted_zone_dnssec` | `aws_route53_zone` w by `hosted_zone_id` |  |  |
| `aws_route53_key_signing_key` | `aws_route53_zone` w by `hosted_zone_id` |  |  |

## S3

The parts of the configuration of a bucket exclude each other and every other
change of the bucket, as DESIGN.md 13.4 has it. Objects run together with each
other, and wait for a change of the configuration: default encryption and
versioning change what an upload does. A directory bucket is managed by a
type of its own, and its policy, its objects, and the other parts by the same
types as those of a general purpose bucket, which name it by `bucket`. Its
name ends in `--x-s3`, as no general purpose bucket's may, so one name is one
bucket of either kind, and `aws_s3_directory_bucket` is the same as
`aws_s3_bucket` to the rules.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_s3_bucket` |  | `bucket` | stores data |
| `aws_s3_directory_bucket` | same as `aws_s3_bucket` | `bucket` | stores data |
| `aws_s3_bucket_abac` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_accelerate_configuration` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_acl` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_analytics_configuration` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_cors_configuration` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_intelligent_tiering_configuration` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_inventory` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_lifecycle_configuration` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_logging` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_metadata_configuration` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_metric` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_notification` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_object_lock_configuration` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_ownership_controls` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_policy` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_public_access_block` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_replication_configuration` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_request_payment_configuration` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_server_side_encryption_configuration` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_versioning` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_bucket_website_configuration` | `aws_s3_bucket` w by `bucket` |  |  |
| `aws_s3_object` | `aws_s3_bucket` c by `bucket`; `aws_s3_object` w by `bucket`, `key` |  |  |
| `aws_s3_object_copy` | `aws_s3_bucket` c by `bucket`; `aws_s3_object` w by `bucket`, `key` |  |  |
| `aws_s3_bucket_object` | `aws_s3_bucket` c by `bucket`; `aws_s3_object` w by `bucket`, `key` |  |  |

## Types that hold data

A delete of these loses what they hold. `one-way` is written only where AWS has
no way back: storage that cannot shrink, and versions that cannot go down
without a replacement.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_dynamodb_table` |  | `name` | stores data |
| `aws_db_instance` |  | `identifier` | stores data; one-way: `allocated_storage`, `engine_version` |
| `aws_rds_cluster` |  | `cluster_identifier` | stores data; one-way: `allocated_storage`, `engine_version` |
| `aws_db_snapshot` |  | `db_snapshot_identifier` | stores data |
| `aws_db_cluster_snapshot` |  | `db_cluster_snapshot_identifier` | stores data |
| `aws_docdb_cluster` |  | `cluster_identifier` | stores data |
| `aws_neptune_cluster` |  | `cluster_identifier` | stores data |
| `aws_redshift_cluster` |  | `cluster_identifier` | stores data |
| `aws_elasticache_replication_group` |  | `replication_group_id` | stores data; one-way: `engine_version` |
| `aws_elasticache_cluster` |  | `cluster_id` | stores data; one-way: `engine_version` |
| `aws_elasticache_serverless_cache` |  | `name` | stores data |
| `aws_memorydb_cluster` |  | `name` | stores data |
| `aws_opensearch_domain` |  | `domain_name` | stores data; one-way: `engine_version` |
| `aws_elasticsearch_domain` |  | `domain_name` | stores data; one-way: `elasticsearch_version` |
| `aws_ebs_volume` |  |  | stores data; one-way: `size` |
| `aws_ebs_snapshot` |  |  | stores data |
| `aws_efs_file_system` |  | `creation_token` | stores data |
| `aws_fsx_lustre_file_system` |  |  | stores data |
| `aws_fsx_windows_file_system` |  |  | stores data |
| `aws_fsx_ontap_file_system` |  |  | stores data |
| `aws_fsx_ontap_volume` |  |  | stores data |
| `aws_fsx_openzfs_file_system` |  |  | stores data |
| `aws_fsx_openzfs_volume` |  |  | stores data |
| `aws_backup_vault` |  | `name` | stores data |
| `aws_glacier_vault` |  | `name` | stores data |
| `aws_ecr_repository` |  | `name` | stores data |
| `aws_cloudwatch_log_group` |  | `name` | stores data |
| `aws_secretsmanager_secret` |  | `name` | stores data |
| `aws_kinesis_stream` |  | `name` | stores data |
| `aws_sqs_queue` |  | `name` | stores data |
| `aws_msk_cluster` |  | `cluster_name` | stores data; one-way: `kafka_version` |
| `aws_mq_broker` |  | `broker_name` | stores data |
| `aws_keyspaces_table` |  | `keyspace_name`, `table_name` | stores data |
| `aws_timestreamwrite_table` |  | `database_name`, `table_name` | stores data |
| `aws_qldb_ledger` |  | `name` | stores data |
| `aws_cognito_user_pool` |  |  | stores data |
| `aws_eks_cluster` |  | `name` | stores data; one-way: `version` |

## Other rollback classes

An AWS account that was created cannot be removed, only closed, and its email
address stays used.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_organizations_account` |  |  | create: irreversible; replace: irreversible; delete: irreversible |

## Other unique names

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_lambda_function` |  | `function_name` |  |
| `aws_ecs_cluster` |  | `name` |  |
| `aws_autoscaling_group` |  | `name` |  |
| `aws_launch_template` |  | `name` |  |
| `aws_key_pair` |  | `key_name` |  |
| `aws_sfn_state_machine` |  | `name` |  |
| `aws_cloudformation_stack` |  | `name` |  |
| `aws_cloudwatch_metric_alarm` |  | `alarm_name` |  |
| `aws_sns_topic` |  | `name` |  |
| `aws_ssm_parameter` |  | `name` |  |
| `aws_rds_cluster_instance` |  | `identifier` |  |
| `aws_db_subnet_group` |  | `name` |  |
| `aws_db_parameter_group` |  | `name` |  |
| `aws_db_option_group` |  | `name` |  |
| `aws_rds_cluster_parameter_group` |  | `name` |  |
| `aws_elasticache_subnet_group` |  | `name` |  |
| `aws_elasticache_parameter_group` |  | `name` |  |

## Import IDs

When a job dies while it creates an object, nothing has recorded the ID of the
object. `tfbraid recover` then looks for the object, if the rule of its type
has a natural key and an import ID
([DESIGN.md 13.7](DESIGN.md#137-workspace-commit-and-landing)): the natural key
says that at most one object has these values, and the import ID is how the
provider finds it. Recover imports by the same ID what a job had finished
creating. So every type above that has a natural key has an import ID here, or
the reason why it has none. `{name}` stands for the value that the plan has for
the attribute `name`.

How the IDs were written:

- Each is taken from the section "Import" of the page of the type in the
  documentation of the provider, at the version named above, and none from
  memory.
  [internal/verify/testdata/aws-import.json](../internal/verify/testdata/aws-import.json)
  quotes each page with its address, and a test compares the rules with it.
- An ID is made of the natural key of the type, in the order and with the text
  between the parts that the page shows. That of `aws_network_acl_rule` has the
  protocol as well, because the page makes it a part of the ID.
- An ID ends with `@{region}` for every type that has the attribute `region`,
  which is every type here outside IAM. The guide "Enhanced Region Support" of
  the provider says that an import names its Region this way. Without it the
  provider imports from the Region of its own configuration, where another
  object can have the name of one that a resource creates elsewhere. A plan
  has the Region of every such resource: the provider fills it in when the
  configuration leaves it out. What happens without the Region, and that a
  plan has it, is read from the source of the provider and not from its
  documentation.
- A type has no import ID when it is imported by something that only AWS
  knows: an ID that AWS makes, or an ARN or a URL with the account ID in it,
  which a rule cannot name. A create of such a type that is cut off stays
  IN_DOUBT, and a person looks.

What an import ID changes beside that:

- **Names that the provider makes up.** With `name_prefix`, or with no name at
  all, the name is not known in a plan, and the import ID cannot be made. An
  object whose creation had ended is then imported by the ID that the apply
  recorded, without the Region: that finds it where the `id` of the type is its
  name and the resource is in the provider's Region, and leaves it IN_DOUBT
  otherwise. A creation without a recorded end cannot be looked for.
- **Keys that cannot be read back.** An import of `aws_key_pair` does not have
  the public key, as its page says, and one of `aws_iam_server_certificate`
  does not have the private key. The plan after it replaces what was found.
- **Hardly tried.** The IDs were compared with the documentation and with the
  schema. Imports were run for two of them, `aws_s3_bucket` and `aws_iam_role`,
  against an emulator (docs/validation), and for none against AWS.

| Type | Import ID | Why none |
|---|---|---|
| `aws_iam_role` | `{name}` |  |
| `aws_iam_policy` | none | imported by its ARN, which holds the account ID |
| `aws_iam_user` | `{name}` |  |
| `aws_iam_group` | `{name}` |  |
| `aws_iam_instance_profile` | `{name}` |  |
| `aws_iam_openid_connect_provider` | none | imported by its ARN, which holds the account ID |
| `aws_iam_saml_provider` | none | imported by its ARN, which holds the account ID |
| `aws_iam_server_certificate` | `{name}` |  |
| `aws_iam_role_policy` | `{role}:{name}` |  |
| `aws_iam_user_policy` | `{user}:{name}` |  |
| `aws_iam_group_policy` | `{group}:{name}` |  |
| `aws_kms_alias` | `{name}@{region}` |  |
| `aws_network_acl_rule` | `{network_acl_id}:{rule_number}:{protocol}:{egress}@{region}` |  |
| `aws_security_group` | none | imported by its ID, which AWS makes |
| `aws_lb` | none | imported by its ARN, a part of which AWS makes |
| `aws_lb_target_group` | none | imported by its ARN, a part of which AWS makes |
| `aws_alb` | none | imported by its ARN, a part of which AWS makes |
| `aws_alb_target_group` | none | imported by its ARN, a part of which AWS makes |
| `aws_lb_listener_rule` | none | imported by its ARN, a part of which AWS makes |
| `aws_alb_listener_rule` | none | imported by its ARN, a part of which AWS makes |
| `aws_s3_bucket` | `{bucket}@{region}` |  |
| `aws_s3_directory_bucket` | `{bucket}@{region}` |  |
| `aws_dynamodb_table` | `{name}@{region}` |  |
| `aws_db_instance` | `{identifier}@{region}` |  |
| `aws_rds_cluster` | `{cluster_identifier}@{region}` |  |
| `aws_db_snapshot` | `{db_snapshot_identifier}@{region}` |  |
| `aws_db_cluster_snapshot` | `{db_cluster_snapshot_identifier}@{region}` |  |
| `aws_docdb_cluster` | `{cluster_identifier}@{region}` |  |
| `aws_neptune_cluster` | `{cluster_identifier}@{region}` |  |
| `aws_redshift_cluster` | `{cluster_identifier}@{region}` |  |
| `aws_elasticache_replication_group` | `{replication_group_id}@{region}` |  |
| `aws_elasticache_cluster` | `{cluster_id}@{region}` |  |
| `aws_elasticache_serverless_cache` | `{name}@{region}` |  |
| `aws_memorydb_cluster` | `{name}@{region}` |  |
| `aws_opensearch_domain` | `{domain_name}@{region}` |  |
| `aws_elasticsearch_domain` | `{domain_name}@{region}` |  |
| `aws_efs_file_system` | none | imported by its ID, which AWS makes |
| `aws_backup_vault` | `{name}@{region}` |  |
| `aws_glacier_vault` | `{name}@{region}` |  |
| `aws_ecr_repository` | `{name}@{region}` |  |
| `aws_cloudwatch_log_group` | `{name}@{region}` |  |
| `aws_secretsmanager_secret` | none | imported by its ARN, a part of which AWS makes |
| `aws_kinesis_stream` | `{name}@{region}` |  |
| `aws_sqs_queue` | none | imported by its URL, which holds the account ID |
| `aws_msk_cluster` | none | imported by its ARN, a part of which AWS makes |
| `aws_mq_broker` | none | imported by its ID, which AWS makes |
| `aws_keyspaces_table` | `{keyspace_name}/{table_name}@{region}` |  |
| `aws_timestreamwrite_table` | `{table_name}:{database_name}@{region}` |  |
| `aws_qldb_ledger` | `{name}@{region}` |  |
| `aws_eks_cluster` | `{name}@{region}` |  |
| `aws_lambda_function` | `{function_name}@{region}` |  |
| `aws_ecs_cluster` | `{name}@{region}` |  |
| `aws_autoscaling_group` | `{name}@{region}` |  |
| `aws_launch_template` | none | imported by its ID, which AWS makes |
| `aws_key_pair` | `{key_name}@{region}` |  |
| `aws_sfn_state_machine` | none | imported by its ARN, which holds the account ID |
| `aws_cloudformation_stack` | `{name}@{region}` |  |
| `aws_cloudwatch_metric_alarm` | `{alarm_name}@{region}` |  |
| `aws_sns_topic` | none | imported by its ARN, which holds the account ID |
| `aws_ssm_parameter` | `{name}@{region}` |  |
| `aws_rds_cluster_instance` | `{identifier}@{region}` |  |
| `aws_db_subnet_group` | `{name}@{region}` |  |
| `aws_db_parameter_group` | `{name}@{region}` |  |
| `aws_db_option_group` | `{name}@{region}` |  |
| `aws_rds_cluster_parameter_group` | `{name}@{region}` |  |
| `aws_elasticache_subnet_group` | `{name}@{region}` |  |
| `aws_elasticache_parameter_group` | `{name}@{region}` |  |

## What is left out

Nothing here makes a change less safe than it is without a rule. Each point is
a place where tfbraid blocks more than is needed, or keeps the default.

- **Region and account.** A natural key does not say where a name is unique.
  How far two equal names in different regions or accounts are kept apart is
  decided where the keys are made (DESIGN.md 13.5), not by a rule.
- **Parents that the provider fills in.** No entry for the VPC of
  `aws_security_group`, `aws_internet_gateway`, and `aws_vpn_gateway`, and none
  for the subnets that `aws_network_acl` and `aws_default_network_acl` list.
- **Parents of two types.** `gateway_id` of `aws_route_table_association` holds
  an internet gateway or a virtual private gateway. It has no entry.
- **What lives in a subnet.** Instances, network interfaces, NAT gateways, and
  load balancers do not claim their subnet or their security groups. They refer
  to them, and references are found in the configuration.
- **Other services.** Outside the classes of DESIGN.md 13.4 a type gets a
  natural key and rollback classes at most. `aws_lambda_permission`, the
  children of an ECS cluster or an API Gateway, and the like claim the object
  only.
- **Other kinds of one type.** Aliases, grants, and policies of an external or
  replica KMS key do not meet that key: the four types of keys are not marked
  as the same.
- **The adoption of a default VPC, subnet, or security group** takes the
  whole state, because its plan does not know which object it adopts.
- **Ranges.** Two subnets with overlapping CIDR blocks do not collide; AWS
  refuses the second.
- **Names written in two ways.** A record `www` and a record `www.example.com`
  in one zone are two domains to tfbraid.
- **Group memberships as pairs.** `aws_iam_user_group_membership` adds a user
  to several groups; the format has no domain of one value and each element of
  a list.
- **Data that depends on the configuration.** `aws_instance` is not marked as
  holding data, though its disks may. `aws_elasticache_cluster` is marked,
  though Memcached holds nothing that lasts. A rule cannot ask for the value of
  an attribute.
- **Updates that lose data in one direction.** A shorter retention of a log
  group, a stream, or a queue deletes what is older. `one-way` would mark the
  longer retention too, so these are not marked.
- **Versions where the way back is not certain.** `engine_version` of
  `aws_docdb_cluster`, `aws_neptune_cluster`, `aws_memorydb_cluster`, and
  `aws_mq_broker`, and the storage of the FSx types, are not marked one-way.
- **The state bucket, the lock table, and the coordinator** (DESIGN.md 13.4)
  are not types, and no rule names them.

## Changing a rule

A repository replaces the rule of a type as a whole in `.tfbraid/policy.yaml`:

```yaml
version: 1
rules:
  # Our instances keep data on their disks.
  - type: aws_instance
    stores_data: true
  # Give this type the default again: the object and nothing else.
  - type: aws_s3_object
```

To change the built-in policy, edit `internal/verify/builtin.yaml` and run
`go test ./internal/verify`. The tests say what is missing: a type or attribute
that the provider does not have, the row of this page for a new rule, and how
to write the extract of the schema again when a rule names a new type
([internal/verify/testdata/awsschema](../internal/verify/testdata/awsschema/main.go)).
A rule with a natural key needs an `import_id` from the documentation of the
provider, or a comment line `# no import_id:` with the reason; the extract of
the documentation is written by
[internal/verify/testdata/awsimport](../internal/verify/testdata/awsimport/main.go).
