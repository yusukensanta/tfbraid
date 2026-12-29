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

Whether the rules are complete is checked with the provider itself:
[e2e/predicted](../e2e/predicted) applies resources of these types against an
emulator, and fails when the provider changes an object that the keys of the
plan do not claim (DESIGN.md 13.5). Its file
[types.txt](../e2e/predicted/types.txt) says for which types and calls that is
not so, and why.

## How to read the tables

Every write claims the object itself, exclusively. The tables do not repeat
that. A type that is in no table claims the object and nothing else.

| Column | Meaning |
|---|---|
| Also claims | `` `aws_x` c by `attr` ``: the object of type `aws_x` whose ID or ARN the attribute `attr` holds, in mode `c`. Two changes that claim one object in mode `c` run together. A claim in mode `w` runs together with no other claim on that object. An attribute that holds a list claims every element, and `vpc.*.vpc_id` is the `vpc_id` of every `vpc` block. `` same as `aws_x` ``: the objects of the type are objects of `aws_x`, so the claim on the object itself and the natural key are made under `aws_x`, too, and meet whatever claims an `aws_x` |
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
  nobody creates the parent. There are two exceptions:
  - Where an argument that is left out makes no association and stands for no
    default, the entry says so (`unset: none`), and the creation claims nothing
    for it. [Arguments that are left out](#arguments-that-are-left-out) has the
    list, with the reasons.
  - `cluster` of an ECS service stands for the cluster `default` when it is left
    out. A call changes the parent and nothing else would say so, so the creation
    of a service without it takes the whole state.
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

## Arguments that are left out

For these the rule says `unset: none` ([DESIGN.md
13.4](DESIGN.md#134-shared-resource-classification)): a new object whose
configuration leaves the argument out makes no association, and takes no default
in its place. The plan shows the value as not known, because the provider reads it
back. Read from the calls that the provider makes (`e2e/predicted`) and from the
reference of the API.

| Type | Argument | Left out |
|---|---|---|
| `aws_network_acl` | `subnet_ids` | `CreateNetworkAcl` has no parameter for subnets. The provider calls `ReplaceNetworkAclAssociation` for the subnets of the configuration only, and the subnets of the VPC keep the ACL that they have |
| `aws_internet_gateway` | `vpc_id` | `CreateInternetGateway` has no parameter for a VPC, and `AttachInternetGateway` is not called |
| `aws_vpn_gateway` | `vpc_id` | the same with `CreateVpnGateway` and `AttachVpnGateway` |
| `aws_vpc_endpoint` | `route_table_ids` | `CreateVpcEndpoint` is sent without `RouteTableId`, and no table gets a route |
| `aws_elasticache_cluster` | `replication_group_id` | `CreateCacheCluster`: "otherwise, the cluster is a standalone primary that is not part of any replication group"; read only, since the emulator has no such clusters |

Not among them, because something that exists takes the place of what is left out:
`vpc_id` of a security group (the default VPC) and `cluster` of an ECS service
(the cluster `default`).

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
deleted while it is attached, so an attachment claims it in mode `c`. Adding a
user to a group twice succeeds as well, so the user with each of the groups is a
domain.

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
| `aws_iam_user_group_membership` | `aws_iam_user` c by `user`; `aws_iam_group` c by `groups`; `aws_iam_user_group_membership` w by `user`, `groups` |  |  |
| `aws_iam_access_key` | `aws_iam_user` c by `user` |  |  |
| `aws_iam_user_login_profile` | `aws_iam_user` c by `user` | `user` |  |
| `aws_iam_user_ssh_key` | `aws_iam_user` c by `username` |  |  |
| `aws_iam_service_specific_credential` | `aws_iam_user` c by `user_name` |  |  |
| `aws_iam_signing_certificate` | `aws_iam_user` c by `user_name` |  |  |

## KMS

A key holds key material. Its delete is scheduled, and a person can cancel it
until the waiting period ends. tfbraid cannot, and a key that is created again
is another key, so the classes are those of a type that stores data.

KMS has one kind of key. `CreateKey` makes an external one, `ReplicateKey` a
replica, and every other action takes any of them by its ID, so the four types
are one kind here, and an alias, a grant, or a key policy meets a change of the
key whichever type manages it. `ReplicateKey` is a call to the primary key,
which cannot be deleted before its replicas. A replica has the ID of its
primary key, in another Region, so changes to the two wait for each other.

A grant with a name is made once: for a second `CreateGrant` with the same
parameters "the original `GrantId` is returned without creating a new grant". So
key and name are a domain. Without a name every grant is a new one.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_kms_key` |  |  | stores data |
| `aws_kms_external_key` | same as `aws_kms_key` |  | stores data |
| `aws_kms_replica_key` | same as `aws_kms_key`; `aws_kms_key` c by `primary_key_arn` |  | stores data |
| `aws_kms_replica_external_key` | same as `aws_kms_key`; `aws_kms_key` c by `primary_key_arn` |  | stores data |
| `aws_kms_alias` | `aws_kms_key` c by `target_key_id` | `name` |  |
| `aws_kms_grant` | `aws_kms_key` c by `key_id`; `aws_kms_grant` w by `key_id`, `name` |  |  |
| `aws_kms_key_policy` | `aws_kms_key` w by `key_id` |  |  |

## VPC

What a VPC contains runs together; a change of the VPC waits. A security group
does not claim its VPC: see [Security groups](#security-groups).

- `AttachInternetGateway` and `AttachVpnGateway` are calls to the VPC as well,
  so the gateways claim it.
- A VPC has one internet gateway, one virtual private gateway, and one egress-only
  internet gateway at a time ([Amazon VPC
  quotas](https://docs.aws.amazon.com/vpc/latest/userguide/amazon-vpc-limits.html),
  [Site-to-Site VPN
  quotas](https://docs.aws.amazon.com/vpn/latest/s2svpn/vpn-limits.html), seen in the
  result of a search in December 2026). The entries under the names of the
  attachments, and of the egress-only gateway itself, are these places: two
  gateways of one kind for one VPC wait for each other.
- A gateway endpoint adds a route to each of its route tables, so it claims them.
- `subnet_ids` of a network ACL sets the one network ACL of each subnet:
  `ReplaceNetworkAclAssociation` "changes which network ACL a subnet is
  associated with", and the last call wins without an error. So the ACL claims
  that place of each subnet, as `aws_network_acl_association` does.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_vpc` |  |  |  |
| `aws_subnet` | `aws_vpc` c by `vpc_id` |  |  |
| `aws_route_table` | `aws_vpc` c by `vpc_id` |  |  |
| `aws_network_acl` | `aws_vpc` c by `vpc_id`; `aws_subnet` c by `subnet_ids`; `aws_network_acl_association` w by `subnet_ids` |  |  |
| `aws_egress_only_internet_gateway` | `aws_vpc` c by `vpc_id`; `aws_egress_only_internet_gateway` w by `vpc_id` |  |  |
| `aws_vpc_endpoint` | `aws_vpc` c by `vpc_id`; `aws_route_table` c by `route_table_ids` |  |  |
| `aws_vpc_endpoint_policy` | `aws_vpc_endpoint` w by `vpc_endpoint_id` |  |  |
| `aws_vpc_ipv4_cidr_block_association` | `aws_vpc` c by `vpc_id` |  |  |
| `aws_vpc_ipv6_cidr_block_association` | `aws_vpc` c by `vpc_id` |  |  |
| `aws_internet_gateway` | `aws_vpc` c by `vpc_id`; `aws_internet_gateway_attachment` w by `vpc_id` |  |  |
| `aws_vpn_gateway` | `aws_vpc` c by `vpc_id`; `aws_vpn_gateway_attachment` w by `vpc_id` |  |  |
| `aws_vpc_peering_connection` | `aws_vpc` c by `vpc_id`; `aws_vpc` c by `peer_vpc_id` |  |  |
| `aws_internet_gateway_attachment` | `aws_internet_gateway` w by `internet_gateway_id`; `aws_vpc` c by `vpc_id`; `aws_internet_gateway_attachment` w by `vpc_id` |  |  |
| `aws_vpn_gateway_attachment` | `aws_vpn_gateway` w by `vpn_gateway_id`; `aws_vpc` c by `vpc_id`; `aws_vpn_gateway_attachment` w by `vpc_id` |  |  |
| `aws_vpc_dhcp_options_association` | `aws_vpc` w by `vpc_id` |  |  |
| `aws_main_route_table_association` | `aws_vpc` w by `vpc_id`; `aws_route_table` c by `route_table_id` |  |  |
| `aws_default_vpc` | `aws_vpc` w by `id` |  |  |
| `aws_default_subnet` | `aws_subnet` w by `id` |  |  |

## Route tables

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_route` | `aws_route_table` c by `route_table_id`; `aws_route` w by `route_table_id`, `destination_cidr_block`; `aws_route` w by `route_table_id`, `destination_ipv6_cidr_block`; `aws_route` w by `route_table_id`, `destination_prefix_list_id` |  |  |
| `aws_route_table_association` | `aws_route_table` c by `route_table_id`; `aws_subnet` c by `subnet_id`; `aws_route_table_association` w by `subnet_id`; `aws_internet_gateway` c by `gateway_id`; `aws_vpn_gateway` c by `gateway_id`; `aws_route_table_association` w by `gateway_id` |  |  |
| `aws_vpn_gateway_route_propagation` | `aws_route_table` c by `route_table_id`; `aws_vpn_gateway` c by `vpn_gateway_id`; `aws_vpn_gateway_route_propagation` w by `route_table_id`, `vpn_gateway_id` |  |  |
| `aws_vpc_endpoint_route_table_association` | `aws_route_table` c by `route_table_id`; `aws_vpc_endpoint` c by `vpc_endpoint_id`; `aws_vpc_endpoint_route_table_association` w by `route_table_id`, `vpc_endpoint_id` |  |  |
| `aws_default_route_table` | `aws_route_table` w by `default_route_table_id` |  |  |

A subnet has one route table. The entry under the name
`aws_route_table_association` is that place: two associations of one subnet
never run together. The same holds for a gateway: `AssociateRouteTable` takes
"a subnet in your VPC or an internet gateway or virtual private gateway".
`gateway_id` can hold a gateway of either type, and is claimed under both: the
one that it is not names no object and is in nobody's way.

`DeleteRoute` names a route by its table and its destination, and removes it
whoever made it. So table and destination are a domain, for each of the three
kinds of destination. A route has one of them, and an entry whose attribute is
not set claims nothing. A propagation and an association with an endpoint are
on or off for a pair, so the pair is a domain.

## Network ACLs

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_network_acl_rule` | `aws_network_acl` c by `network_acl_id` | `network_acl_id`, `egress`, `rule_number` |  |
| `aws_network_acl_association` | `aws_network_acl` c by `network_acl_id`; `aws_subnet` c by `subnet_id`; `aws_network_acl_association` w by `subnet_id` |  |  |
| `aws_default_network_acl` | `aws_network_acl` w by `default_network_acl_id`; `aws_subnet` c by `subnet_ids`; `aws_network_acl_association` w by `subnet_ids` |  |  |

A subnet has one network ACL, and associating another replaces it without an
error. The entry under the name `aws_network_acl_association` is that place.
`aws_default_network_acl` claims it for each of its `subnet_ids`, too.

## Security groups

Two transactions that add rules to one group run together. A change of the
group waits for them, and so does a resource that lists all rules of the group.
The group claims the object only, as DESIGN.md 13.4 has it: `vpc_id` is filled
in by the provider when the configuration leaves it out. It is then the default
VPC, which the rule says with `default_parts`. So a new group without `vpc_id`
waits for every other change of a group with its name, in whichever VPC, because
that VPC can be the default one.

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
that the function is identical. A load balancer, a listener, a listener rule,
and a target group are therefore claimed as `aws_lb`, `aws_lb_listener`,
`aws_lb_listener_rule`, and `aws_lb_target_group` whichever name the resource
has, and two creates of one name, or of one priority in a listener, collide
across the two names. The other two `aws_alb` types need nothing for that: what
they claim is under the `aws_lb` names already.

A load balancer has one listener on a port, and `CreateListener` does not refuse
a second one with the same settings: "If you attempt to create multiple
listeners with the same settings, each call succeeds." Two resources would then
manage one listener, so load balancer and port are its natural key. The listener
of a Gateway Load Balancer has no port, and so no natural key.
`AddListenerCertificates` is alike: for a certificate that is in the list
already, "the call is successful but the certificate is not added again". So
listener and certificate are a domain.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_lb` |  | `name` |  |
| `aws_lb_target_group` |  | `name` |  |
| `aws_lb_listener` | `aws_lb` c by `load_balancer_arn` | `load_balancer_arn`, `port` |  |
| `aws_lb_listener_rule` | `aws_lb_listener` c by `listener_arn` | `listener_arn`, `priority` |  |
| `aws_lb_listener_certificate` | `aws_lb_listener` c by `listener_arn`; `aws_lb_listener_certificate` w by `listener_arn`, `certificate_arn` |  |  |
| `aws_lb_target_group_attachment` | `aws_lb_target_group` c by `target_group_arn`; `aws_lb_target_group_attachment` w by `target_group_arn`, `target_id` |  |  |
| `aws_alb` | same as `aws_lb` | `name` |  |
| `aws_alb_target_group` | same as `aws_lb_target_group` | `name` |  |
| `aws_alb_listener` | same as `aws_lb_listener`; `aws_lb` c by `load_balancer_arn` | `load_balancer_arn`, `port` |  |
| `aws_alb_listener_rule` | same as `aws_lb_listener_rule`; `aws_lb_listener` c by `listener_arn` | `listener_arn`, `priority` |  |
| `aws_alb_listener_certificate` | `aws_lb_listener` c by `listener_arn`; `aws_lb_listener_certificate` w by `listener_arn`, `certificate_arn` |  |  |
| `aws_alb_target_group_attachment` | `aws_lb_target_group` c by `target_group_arn`; `aws_lb_target_group_attachment` w by `target_group_arn`, `target_id` |  |  |

## DNS

Record sets of one zone run together. Zone, name, and type are a domain,
because a create with `allow_overwrite` replaces what is there. A record can be
written as `www` and as `www.example.com`, and the two meet (`dns_name`,
[DESIGN.md 13.4](DESIGN.md#134-shared-resource-classification)). A VPC is
associated with a zone, or authorized for it, or it is not, so the pair is a
domain. "You can create only one query logging configuration for a hosted zone":
the entry under the name `aws_route53_query_log` is that place.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_route53_zone` | `aws_vpc` c by `vpc.*.vpc_id` |  |  |
| `aws_route53_record` | `aws_route53_zone` c by `zone_id`; `aws_route53_record` w by `zone_id`, `name`, `type` |  |  |
| `aws_route53_records_exclusive` | `aws_route53_zone` w by `zone_id` |  |  |
| `aws_route53_zone_association` | `aws_route53_zone` c by `zone_id`; `aws_vpc` c by `vpc_id`; `aws_route53_zone_association` w by `zone_id`, `vpc_id` |  |  |
| `aws_route53_vpc_association_authorization` | `aws_route53_zone` c by `zone_id`; `aws_route53_vpc_association_authorization` w by `zone_id`, `vpc_id` |  |  |
| `aws_route53_query_log` | `aws_route53_zone` c by `zone_id`; `aws_route53_query_log` w by `zone_id` |  |  |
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

A snapshot of a cluster, a table of a database or a keyspace, and an FSx volume
of a virtual machine or of another volume claim what they are made in or from.
An OpenZFS volume claims its parent in mode `w`: under the type of its own row
an entry is a domain, so two new volumes under one parent wait.

RDS, DocumentDB, and Neptune have one set of names for their clusters. The
Amazon DocumentDB Developer Guide says so on the page [Creating an Amazon
DocumentDB cluster](https://docs.aws.amazon.com/documentdb/latest/devguide/db-cluster-create.html):
"Must be unique for all clusters across Amazon RDS, Neptune, and Amazon
DocumentDB per AWS account, per Region". That text was seen in the result of a
search in December 2026; the page itself was not read. So the three types are
one kind here, and two creations of one identifier wait for each other whatever
the engine.

Their cluster snapshots, subnet groups, and parameter groups are one kind each in
the same way. This is **inferred** from the ARNs: the guides of DocumentDB
([Understanding Amazon DocumentDB
ARNs](https://docs.aws.amazon.com/documentdb/latest/developerguide/documentdb-arns.html))
and of Neptune ([Constructing an ARN for
Neptune](https://docs.aws.amazon.com/neptune/latest/userguide/tagging-arns-constructing.html))
give them the ARNs of RDS, `arn:aws:rds:<region>:<account>:` with
`cluster-snapshot:`, `subgrp:`, `cluster-pg:`, or `pg:` and the name. Two objects
cannot have one ARN. The forms were seen in the result of a search in December
2026, and not on the pages. If it is wrong, two creations of one name wait for no
reason.

For `aws_elasticsearch_domain` and `aws_opensearch_domain` the same is
**inferred**, and AWS does not state it: the APIs of both have one endpoint,
each says that a domain name is unique across the domains of an account in a
Region, and `CreateDomain` makes domains with Elasticsearch as well. If that is
wrong, two creations of one name wait for no reason.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_dynamodb_table` |  | `name` | stores data |
| `aws_db_instance` |  | `identifier` | stores data; one-way: `allocated_storage`, `engine_version` |
| `aws_rds_cluster` |  | `cluster_identifier` | stores data; one-way: `allocated_storage`, `engine_version` |
| `aws_db_snapshot` | `aws_db_instance` c by `db_instance_identifier` | `db_snapshot_identifier` | stores data |
| `aws_db_cluster_snapshot` | `aws_rds_cluster` c by `db_cluster_identifier` | `db_cluster_snapshot_identifier` | stores data |
| `aws_docdb_cluster_snapshot` | same as `aws_db_cluster_snapshot`; `aws_rds_cluster` c by `db_cluster_identifier` | `db_cluster_snapshot_identifier` | stores data |
| `aws_neptune_cluster_snapshot` | same as `aws_db_cluster_snapshot`; `aws_rds_cluster` c by `db_cluster_identifier` | `db_cluster_snapshot_identifier` | stores data |
| `aws_docdb_cluster` | same as `aws_rds_cluster` | `cluster_identifier` | stores data |
| `aws_neptune_cluster` | same as `aws_rds_cluster` | `cluster_identifier` | stores data |
| `aws_redshift_cluster` |  | `cluster_identifier` | stores data |
| `aws_elasticache_replication_group` |  | `replication_group_id` | stores data; one-way: `engine_version` |
| `aws_elasticache_cluster` | `aws_elasticache_replication_group` c by `replication_group_id` | `cluster_id` | stores data; one-way: `engine_version` |
| `aws_elasticache_serverless_cache` |  | `name` | stores data |
| `aws_memorydb_cluster` |  | `name` | stores data |
| `aws_opensearch_domain` |  | `domain_name` | stores data; one-way: `engine_version` |
| `aws_elasticsearch_domain` | same as `aws_opensearch_domain` | `domain_name` | stores data; one-way: `elasticsearch_version` |
| `aws_ebs_volume` |  |  | stores data; one-way: `size` |
| `aws_ebs_snapshot` |  |  | stores data |
| `aws_efs_file_system` |  | `creation_token` | stores data |
| `aws_fsx_lustre_file_system` |  |  | stores data |
| `aws_fsx_windows_file_system` |  |  | stores data |
| `aws_fsx_ontap_file_system` |  |  | stores data |
| `aws_fsx_ontap_volume` | `aws_fsx_ontap_storage_virtual_machine` c by `storage_virtual_machine_id` |  | stores data |
| `aws_fsx_openzfs_file_system` |  |  | stores data |
| `aws_fsx_openzfs_volume` | `aws_fsx_openzfs_volume` w by `parent_volume_id` |  | stores data |
| `aws_backup_vault` |  | `name` | stores data |
| `aws_glacier_vault` |  | `name` | stores data |
| `aws_ecr_repository` |  | `name` | stores data |
| `aws_cloudwatch_log_group` |  | `name` | stores data |
| `aws_secretsmanager_secret` |  | `name` | stores data |
| `aws_kinesis_stream` |  | `name` | stores data |
| `aws_sqs_queue` |  | `name` | stores data |
| `aws_msk_cluster` |  | `cluster_name` | stores data; one-way: `kafka_version` |
| `aws_mq_broker` |  | `broker_name` | stores data |
| `aws_keyspaces_table` | `aws_keyspaces_keyspace` c by `keyspace_name` | `keyspace_name`, `table_name` | stores data |
| `aws_timestreamwrite_table` | `aws_timestreamwrite_database` c by `database_name` | `database_name`, `table_name` | stores data |
| `aws_timestreamwrite_database` |  | `database_name` |  |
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

An instance of an Aurora cluster is a DB instance: `CreateDBInstance` makes "an
RDS DB instance" or "a DB instance in an Aurora DB cluster", and refuses an
identifier that a DB instance of the account has already. So
`aws_rds_cluster_instance` is the same as `aws_db_instance` here. The instances
of DocumentDB and Neptune share these names: their identifier must be unique
for all instances across Amazon RDS, Neptune, and Amazon DocumentDB per AWS
account and Region ([Adding an Amazon DocumentDB instance to a
cluster](https://docs.aws.amazon.com/documentdb/latest/devguide/db-instance-add.html),
seen in the result of a search in December 2026, and not on the page). They
claim their cluster as those of Aurora do.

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
| `aws_rds_cluster_instance` | same as `aws_db_instance`; `aws_rds_cluster` c by `cluster_identifier` | `identifier` |  |
| `aws_docdb_cluster_instance` | same as `aws_db_instance`; `aws_rds_cluster` c by `cluster_identifier` | `identifier` |  |
| `aws_neptune_cluster_instance` | same as `aws_db_instance`; `aws_rds_cluster` c by `cluster_identifier` | `identifier` |  |
| `aws_db_subnet_group` |  | `name` |  |
| `aws_docdb_subnet_group` | same as `aws_db_subnet_group` | `name` |  |
| `aws_neptune_subnet_group` | same as `aws_db_subnet_group` | `name` |  |
| `aws_db_parameter_group` |  | `name` |  |
| `aws_neptune_parameter_group` | same as `aws_db_parameter_group` | `name` |  |
| `aws_db_option_group` |  | `name` |  |
| `aws_rds_cluster_parameter_group` |  | `name` |  |
| `aws_docdb_cluster_parameter_group` | same as `aws_rds_cluster_parameter_group` | `name` |  |
| `aws_neptune_cluster_parameter_group` | same as `aws_rds_cluster_parameter_group` | `name` |  |
| `aws_elasticache_subnet_group` |  | `name` |  |
| `aws_elasticache_parameter_group` |  | `name` |  |

## Queues, topics, and secrets

`aws_sqs_queue`, `aws_sns_topic`, and `aws_secretsmanager_secret` are under
[Types that hold data](#types-that-hold-data) and
[Other unique names](#other-unique-names). What sets a part of one is here.

- `SetQueueAttributes` "sets the value of one or more queue attributes, like a
  policy", and `SetTopicAttributes` does so for a topic. `aws_sqs_queue` and
  `aws_sns_topic` can set the same attributes. A topic has one data protection
  policy: `PutDataProtectionPolicy` "adds or updates" it. So all of these are
  `w`.
- `Subscribe` is a call of its own for each subscription. The endpoint is in no
  key: see [What is left out](#what-is-left-out).
- `PutSecretValue` moves the label `AWSCURRENT` to the new version, away from
  the one that has it. A secret has one resource policy, and one configuration
  of its rotation, which `RotateSecret` sets: `w`.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_sqs_queue_policy` | `aws_sqs_queue` w by `queue_url` |  |  |
| `aws_sqs_queue_redrive_policy` | `aws_sqs_queue` w by `queue_url` |  |  |
| `aws_sqs_queue_redrive_allow_policy` | `aws_sqs_queue` w by `queue_url` |  |  |
| `aws_sns_topic_policy` | `aws_sns_topic` w by `arn` |  |  |
| `aws_sns_topic_data_protection_policy` | `aws_sns_topic` w by `arn` |  |  |
| `aws_sns_topic_subscription` | `aws_sns_topic` c by `topic_arn` |  |  |
| `aws_secretsmanager_secret_version` | `aws_secretsmanager_secret` w by `secret_id` |  |  |
| `aws_secretsmanager_secret_policy` | `aws_secretsmanager_secret` w by `secret_arn` |  |  |
| `aws_secretsmanager_secret_rotation` | `aws_secretsmanager_secret` w by `secret_id` |  |  |

## Parts of a Lambda function

Each part is a call of its own under the function, and leaves the others
alone, so the parts run together and a change of the function waits.
`AddPermission` adds one statement to the policy of the function, by a
`StatementId` that differs from the others. `PutFunctionEventInvokeConfig`:
"If a configuration already exists for a function, version, or alias, this
operation overwrites it". A part can belong to an alias or a version, which
`qualifier` names. It is often empty, and often the version that the function
has just published, which no plan knows. So it is left out of the domains, and
two parts of one function wait although they belong to two aliases.

With `authorization_type = "NONE"` the provider adds two statements with fixed
names for a function URL, to the policy that `aws_lambda_permission` adds
statements to. A rule cannot name a constant, so a permission claims the place of
the URL in mode `c`: a permission and the URL of one function wait for each other,
whatever the statement is called, and two permissions run together. Because of
this claim, the URLs of two functions that have one name in two Regions wait for
each other also where both are named by their ARN.

`aws_lambda_resource_policy` writes the whole policy (`PutResourcePolicy`), with
whatever `AddPermission` added to it, so it is `w`.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_lambda_permission` | `aws_lambda_function` c by `function_name`; `aws_lambda_function_url` c by `function_name` | `function_name`, `statement_id` |  |
| `aws_lambda_alias` | `aws_lambda_function` c by `function_name` | `function_name`, `name` |  |
| `aws_lambda_function_url` | `aws_lambda_function` c by `function_name`; `aws_lambda_function_url` w by `function_name` |  |  |
| `aws_lambda_function_event_invoke_config` | `aws_lambda_function` c by `function_name`; `aws_lambda_function_event_invoke_config` w by `function_name` |  |  |
| `aws_lambda_provisioned_concurrency_config` | `aws_lambda_function` c by `function_name`; `aws_lambda_provisioned_concurrency_config` w by `function_name` |  |  |
| `aws_lambda_resource_policy` | `aws_lambda_function` w by `resource_arn` |  |  |
| `aws_lambda_event_source_mapping` | `aws_lambda_function` c by `function_name` |  |  |

## Parts of a log group

`PutSubscriptionFilter` and `PutMetricFilter` create a filter or update the one
that has the name in the group, so a second one of the same name replaces the
first without an error. "Log stream names must be unique within the log group." A
group has one data protection policy.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_cloudwatch_log_subscription_filter` | `aws_cloudwatch_log_group` c by `log_group_name` | `log_group_name`, `name` |  |
| `aws_cloudwatch_log_metric_filter` | `aws_cloudwatch_log_group` c by `log_group_name` | `log_group_name`, `name` |  |
| `aws_cloudwatch_log_stream` | `aws_cloudwatch_log_group` c by `log_group_name` | `log_group_name`, `name` |  |
| `aws_cloudwatch_log_data_protection_policy` | `aws_cloudwatch_log_group` w by `log_group_name` |  |  |

## ECS clusters

"Service names must be unique within a cluster." A service that leaves out
`cluster` runs in the cluster `default`, which its plan does not name, so its
creation takes the whole state.

| Type | Also claims | Natural key | Undo |
|---|---|---|---|
| `aws_ecs_service` | `aws_ecs_cluster` c by `cluster` | `cluster`, `name` |  |
| `aws_ecs_cluster_capacity_providers` | `aws_ecs_cluster` w by `cluster_name` |  |  |

`PutClusterCapacityProviders` writes the whole list of a cluster, which has one,
so a change of the list and a change of a service in the cluster wait for each
other.

## One object, two forms

Some objects are named by their name in one place and by their ARN in another.
For these types the rule says where the ARN has the name (`arn_name`,
[DESIGN.md 13.4](DESIGN.md#134-shared-resource-classification)), and what
refers to the object claims it by the name as well, whichever form the
configuration has. Which parameters take which form is from the service models
of AWS (botocore 1.45.8).

| Type | Where the ARN has the name |
|---|---|
| `aws_lambda_function` | `arn:*:lambda:*:*:function:{name}[:*]` |
| `aws_kms_key` | `arn:*:kms:*:*:key/{name}` |
| `aws_ecs_cluster` | `arn:*:ecs:*:*:cluster/{name}` |
| `aws_secretsmanager_secret` | `arn:*:secretsmanager:*:*:secret:{name}[-??????]` |
| `aws_db_instance` | `arn:*:rds:*:*:db:{name}` |
| `aws_s3_bucket` | `arn:*:s3:::{name}` |

- The name of a KMS key is its key ID. That of a DB instance is its identifier:
  its `id` is another one that AWS makes.
- Behind the name of a function can be a version or an alias. It belongs to the
  function, and is left out.
- The ARN of a secret ends with six characters that AWS makes, and the API takes
  one without them. A name can end like that, too, so both readings are claimed.
- Where a bucket is named, an access point can stand: its ARN, also one of
  `s3-object-lambda` or `s3express`, or an alias that ends with `-s3alias`,
  `--ol-s3`, or `--xa-s3`. It does not say which bucket it leads to, so the change
  takes the whole state. The ARN of an access point of S3 on Outposts keeps the
  one key that it had: its buckets are of another type.
- A name does not tell the account or the Region. Two objects of one name in two
  Regions therefore wait for each other in some cases:
  [usage/troubleshooting.md](usage/troubleshooting.md#one-name-in-two-regions) says in which.
- A value that is neither a name nor such an ARN makes the change take the whole
  state, and so does the ARN of another kind of the same service, such as a layer
  of Lambda. So does the alias of a KMS key, `alias/app` or its ARN, where a rule
  asks for the key. AWS refuses an alias in the attributes that the rules here
  name; a rule of yours for something like `kms_key_id` can meet one. One with a slash in it, such as a runtime in
  `aws_lambda_resource_policy`, and one of another service claim what they did.

## Upper and lower case

For these types the rule says `lower_case`
([DESIGN.md 13.4](DESIGN.md#134-shared-resource-classification)), so that `MyDB` and
`mydb` are one name, also where another resource refers to the object. The reference
of AWS says of the name that it "is stored as a lowercase string", and for IAM that
"names are not distinguished by case" (service models of botocore 1.45.8). A type
that is the same as one of them is meant as well. Of `aws_iam_instance_profile` the
page [IAM and AWS STS
quotas](https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_iam-quotas.html)
says it, seen in the result of a search. Of `aws_iam_server_certificate` and
`aws_db_option_group` no source was found. They are in the list all the same: if
that is wrong, two names that differ in case alone wait for no reason.

- `aws_iam_role`, `aws_iam_user`, `aws_iam_group`, `aws_iam_policy`,
  `aws_iam_instance_profile`, `aws_iam_server_certificate`
- `aws_db_instance`, `aws_rds_cluster`, `aws_db_cluster_snapshot`,
  `aws_db_subnet_group`, `aws_db_parameter_group`,
  `aws_rds_cluster_parameter_group`, `aws_db_option_group`
- `aws_elasticache_cluster`, `aws_elasticache_replication_group`,
  `aws_elasticache_serverless_cache`, `aws_elasticache_subnet_group`,
  `aws_elasticache_parameter_group`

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

Where AWS has one set of names for objects of several engines, an import by the
name finds whichever has it: the provider asks for the name and does not look at
the engine. For these types the table says which attribute must have the planned
value before recover takes the object (`import_check`). An engine or a version
that the configuration leaves out can be unknown in the plan, and the creation
then stays IN_DOUBT.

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
  does not have the private key. The plan after it replaces what was found. An
  import of `aws_iam_user_login_profile` does not have the password.
- **Hardly tried.** The IDs were compared with the documentation and with the
  schema. Imports were run for two of them, `aws_s3_bucket` and `aws_iam_role`,
  against an emulator (docs/validation), and for none against AWS.

| Type | Import ID | Why none, or what must match |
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
| `aws_iam_user_login_profile` | `{user}` |  |
| `aws_kms_alias` | `{name}@{region}` |  |
| `aws_network_acl_rule` | `{network_acl_id}:{rule_number}:{protocol}:{egress}@{region}` |  |
| `aws_security_group` | none | imported by its ID, which AWS makes |
| `aws_lb` | none | imported by its ARN, a part of which AWS makes |
| `aws_lb_target_group` | none | imported by its ARN, a part of which AWS makes |
| `aws_alb` | none | imported by its ARN, a part of which AWS makes |
| `aws_alb_target_group` | none | imported by its ARN, a part of which AWS makes |
| `aws_lb_listener` | none | imported by its ARN, a part of which AWS makes |
| `aws_alb_listener` | none | imported by its ARN, a part of which AWS makes |
| `aws_lb_listener_rule` | none | imported by its ARN, a part of which AWS makes |
| `aws_alb_listener_rule` | none | imported by its ARN, a part of which AWS makes |
| `aws_s3_bucket` | `{bucket}@{region}` |  |
| `aws_s3_directory_bucket` | `{bucket}@{region}` |  |
| `aws_dynamodb_table` | `{name}@{region}` |  |
| `aws_db_instance` | `{identifier}@{region}` | only with the planned `engine` |
| `aws_rds_cluster` | `{cluster_identifier}@{region}` | only with the planned `engine` |
| `aws_db_snapshot` | `{db_snapshot_identifier}@{region}` |  |
| `aws_db_cluster_snapshot` | `{db_cluster_snapshot_identifier}@{region}` | only with the planned `db_cluster_identifier` |
| `aws_docdb_cluster_snapshot` | `{db_cluster_snapshot_identifier}@{region}` | only with the planned `db_cluster_identifier` |
| `aws_neptune_cluster_snapshot` | `{db_cluster_snapshot_identifier}@{region}` | only with the planned `db_cluster_identifier` |
| `aws_docdb_cluster` | `{cluster_identifier}@{region}` | only with the planned `engine` |
| `aws_neptune_cluster` | `{cluster_identifier}@{region}` | only with the planned `engine` |
| `aws_redshift_cluster` | `{cluster_identifier}@{region}` |  |
| `aws_elasticache_replication_group` | `{replication_group_id}@{region}` |  |
| `aws_elasticache_cluster` | `{cluster_id}@{region}` |  |
| `aws_elasticache_serverless_cache` | `{name}@{region}` |  |
| `aws_memorydb_cluster` | `{name}@{region}` |  |
| `aws_opensearch_domain` | `{domain_name}@{region}` | only with the planned `engine_version` |
| `aws_elasticsearch_domain` | `{domain_name}@{region}` | only with the planned `elasticsearch_version` |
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
| `aws_timestreamwrite_database` | `{database_name}@{region}` |  |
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
| `aws_rds_cluster_instance` | `{identifier}@{region}` | only with the planned `engine` |
| `aws_docdb_cluster_instance` | `{identifier}@{region}` | only with the planned `engine` |
| `aws_neptune_cluster_instance` | `{identifier}@{region}` | only with the planned `engine` |
| `aws_db_subnet_group` | `{name}@{region}` |  |
| `aws_docdb_subnet_group` | `{name}@{region}` |  |
| `aws_neptune_subnet_group` | `{name}@{region}` |  |
| `aws_db_parameter_group` | `{name}@{region}` | only with the planned `family` |
| `aws_neptune_parameter_group` | `{name}@{region}` | only with the planned `family` |
| `aws_db_option_group` | `{name}@{region}` |  |
| `aws_rds_cluster_parameter_group` | `{name}@{region}` | only with the planned `family` |
| `aws_docdb_cluster_parameter_group` | `{name}@{region}` | only with the planned `family` |
| `aws_neptune_cluster_parameter_group` | `{name}@{region}` | only with the planned `family` |
| `aws_elasticache_subnet_group` | `{name}@{region}` |  |
| `aws_elasticache_parameter_group` | `{name}@{region}` |  |
| `aws_lambda_permission` | none | imported by another ID if it has a qualifier, which a template cannot leave out |
| `aws_lambda_alias` | `{function_name}/{name}@{region}` |  |
| `aws_cloudwatch_log_subscription_filter` | `{log_group_name}\|{name}@{region}` |  |
| `aws_cloudwatch_log_metric_filter` | `{log_group_name}:{name}@{region}` |  |
| `aws_cloudwatch_log_stream` | `{log_group_name}:{name}@{region}` |  |
| `aws_ecs_service` | none | imported by the name of the cluster, and `cluster` can hold its ARN |

## What is left out

Nothing here makes a change less safe than it is without a rule. Each point is
a place where tfbraid blocks more than is needed, or keeps the default.

- **Region and account.** A natural key does not say where a name is unique.
  How far two equal names in different regions or accounts are kept apart is
  decided where the keys are made (DESIGN.md 13.5), not by a rule.
- **Parents that the provider fills in.** No entry for the VPC of
  `aws_security_group`: left out, it is the default VPC.
- **What a call says in passing.** An interface endpoint and a load balancer get
  a network interface in each of their subnets, and claim none of them: see "What
  lives in a subnet" below.
- **What only AWS knows.** The three types `aws_iam_*_policy_attachments_exclusive`
  detach policies that no configuration names, without a claim on the policy.
  The end of an `aws_main_route_table_association` gives the VPC its old table
  back, and the end of an `aws_network_acl_association` or `aws_network_acl` gives
  the subnets back to the default ACL, without a claim on that table or ACL. The
  role, user, group, VPC, or place of the subnet is claimed.
- **Two subscriptions of one endpoint.** Topic, protocol, and endpoint say which
  subscription it is, and two resources can manage one. The endpoint can be an
  email address, a phone number, or a URL with a token, so it is in no key.
- **Two rules for one permission.** AWS keeps one rule of a security group for
  one permission, and refuses a second. What makes the permission is a set of
  values that an entry cannot name.
- **What lives in a subnet.** Instances, network interfaces, NAT gateways, and
  load balancers do not claim their subnet or their security groups. They refer
  to them, and references are found in the configuration.
- **Other services.** What is in no table has no rule. The children of an API
  Gateway, the policy of an ECR repository or a backup vault, and the like claim
  the object only.
- **The adoption of a default VPC, subnet, or security group** takes the
  whole state, because its plan does not know which object it adopts.
- **Ranges.** Two subnets with overlapping CIDR blocks do not collide; AWS
  refuses the second.
- **Names written in two ways.** A name and an ARN are one object for
  the types under [One object, two forms](#one-object-two-forms), and for no
  other.
- **Upper case in other names.** Only the types under [Upper and lower
  case](#upper-and-lower-case) are compared without it. `aws_db_snapshot` is not
  among them, because the reference does not say it of its name.
- **Copies of a snapshot.** `aws_rds_cluster_snapshot_copy` and
  `aws_db_snapshot_copy` name the copy that they make by another attribute, and
  have no rule. A copy does not meet a snapshot of its name.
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

Do not name an attribute that can hold a secret or personal data, such as the
`endpoint` of a subscription: what a rule names is in the keys, and those are in
reports and in the coordinator. A value that is marked sensitive makes the change
take the whole state. So does a value that is not known at the plan. Leave out
what usually comes from a value that changes at every deploy, such as the version
of a function.

A rule for a new type needs a case in `e2e/predicted`, or an attempt at one;
[CONTRIBUTING.md](../CONTRIBUTING.md#tests) says how to run it.

To change the built-in policy, edit `internal/verify/builtin.yaml` and run
`go test ./internal/verify`. The tests say what is missing: a type or attribute
that the provider does not have, the row of this page for a new rule, and how
to write the extract of the schema again when a rule names a new type
([internal/verify/testdata/awsschema](../internal/verify/testdata/awsschema/main.go)).
A rule with a natural key needs an `import_id` from the documentation of the
provider, or a comment line `# no import_id:` with the reason; the extract of
the documentation is written by
[internal/verify/testdata/awsimport](../internal/verify/testdata/awsimport/main.go).
