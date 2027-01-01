# Observing reads and guarding writes

tfbraid knows what a change depends on from the configuration: a reference from
one resource to another. A data source that looks an object up by its name has
no such reference. With the proxy, tfbraid sees the calls of the plan and adds
the objects that they read to the read set, so that the change waits for a
transaction that writes one of them.

Set `proxy` in `.tfbraid/config.yaml` of the base branch:

| Value | While tfbraid plans | While the engine applies |
|---|---|---|
| `off` (the default) | no proxy | no proxy |
| `observe` | reads join the read set | no proxy |
| `observe-writes` | as `observe` | writes that the plan did not predict are claimed and reported |
| `enforce` | as `observe` | as `observe-writes`, and a write of what another transaction holds is refused |

**All three are experimental.** They were tried with the AWS provider against an
emulator and not against AWS.

It takes effect after the merge of that file: a pull request cannot switch it
on or off for its own plan. There is no option and no variable for it.

## What it does

While tfbraid plans with refresh, in `plan`, `apply`, `rollback`, and
`reconcile -apply`, the engine gets `HTTPS_PROXY` and `AWS_CA_BUNDLE` for a
proxy that tfbraid runs itself, in the job, on loopback. Nothing else of the
job's environment changes. The certificate authority is made for that one run,
and its key is never on disk. The bundle has that certificate, which is good for
the names of AWS only and for 12 hours, and what the job trusted before: the file
of `AWS_CA_BUNDLE`, or else the certificates of the system. An `HTTPS_PROXY` and
`NO_PROXY` of the job are used for the way out, and the proxy verifies the
servers with the same certificates that the job trusted. If the proxy cannot
start, or stops during the plan, the command ends with an error.

Where `NO_PROXY` covers AWS (`*`, `amazonaws.com`, a region or a host of S3,
IAM, EC2, or STS under it), the engine goes there around the proxy. Then what the
plan reads is not known, and **the change holds the whole state**: take such an
entry out of `NO_PROXY`, or set `proxy: off`. Entries that are
addresses, such as those of the metadata services, cover nothing of this.

The proxy reads the calls to S3, IAM, EC2, and STS of AWS, and keeps the type
and the ID or name of each object asked about. It keeps nothing else of a
header or a body. Every other connection goes through unread.

A conflict on such a read is a `REAL_RESOURCE` finding, with a key in mode `r`:

```
r real:aws/aws_iam_role/hmac:3f2a91c07d5b8e14
```

The ID of an object that was read is always written as a digest, because a
request does not say whether the configuration marks the value as sensitive.
The coordinator stores the key with the ID as it is, so that it meets the key of
a write. Where the plan or the state marks a value as sensitive and an ID is
named by it, no key is made of it: the change holds the whole state, as when a
write would need a sensitive value, and the reason says at which address and
attribute the mark is. An ID is named by a marked value that it is; and, for
values of 8 characters or more, by one that is a part of it between `/` and `:`,
or that is an ARN or a path whose last part it is. Any other ID is stored as it
is, among them one that has a shorter marked value as a part only.

One run keeps at most 3000 objects. A plan that reads more holds the whole
state, and the reason of its key `*` says how many objects its calls named.

The log has one line for each run:

```
tfbraid: proxy: observe: 12 calls of the plan were seen, of which 3 could not be decoded, and 1 connections to other hosts were passed on unread. ...
```

It warns, for S3, IAM, and EC2 each, where the plan has resources or data
sources of that service and no call to it came through. Where calls could not be sent on, it says how many
and why, and a plan that fails then says that the proxy could not reach AWS. The
provider sends a call again after a network error, as it does without the proxy,
so such a plan can take minutes to fail.

## What it does not see

What is not seen adds nothing to the read set; nothing else gets weaker.

- **Code of the change.** What runs during the plan, such as the program of an
  `external` data source, can call AWS without the proxy. Such reads are not
  seen.
- **Lookups by name or tag in EC2.** A `data "aws_security_group"` by its name,
  or a `data "aws_subnet"` by its tags, is one filtered call with no later call
  by ID, and the read set gets nothing for it. Where the provider goes on to ask
  for the object by its ID, as `data "aws_vpc"` does, that call is seen.
- **A child that is created beside a listing.** A call that lists what an object
  has, such as `ListAttachedRolePolicies`, `DescribeSecurityGroupRules`, or the
  listing of a bucket, reads the object. A change that only adds a child shares
  the object with readers, so the two do not wait for each other.
- Providers other than AWS, and services of AWS other than the four.
- These, which are passed on unread: S3 access points, Object Lambda,
  multi-region access points, S3 Control, S3 on Outposts, and S3 Express
  (directory buckets); and hosts outside `amazonaws.com`, `amazonaws.com.cn`,
  and `api.aws`, as in other partitions of AWS.
- A call whose form body is larger than 1 MB.
- Endpoints over plain HTTP or on the machine itself, such as an emulator at
  `http://127.0.0.1:5000`; VPC endpoints; a provider block with `https_proxy`
  or `no_proxy`.

## Writes during the apply

With `observe-writes` or `enforce`, the engine of the apply goes through the
proxy as well. A write to S3, IAM, or
EC2 that the plan predicted is sent on as it is. One that it did not predict is
claimed in the coordinator before it is sent, where the proxy can tell what the
call writes, and is reported, except a part of something that the plan holds as a
whole or that the apply made. An ID that a call only refers to, such as the
subnet of a new instance, is not a write.

- `UNPREDICTED_CALL` does not block and does not change the exit code. Where a
  rule of [`.tfbraid/policy.yaml`](resource-types.md) for the type in the key
  could have told the plan, it is missing or incomplete: add what the resource
  touches. A generated name, such as one from `name_prefix`, cannot be
  predicted, and there is nothing to add.
- `UNPREDICTED_CALL` with `conflicts_with`, in `observe-writes`: this apply wrote an
  object that another transaction holds, or has written since the state was
  read. The call was sent, and none of its objects is claimed. Run
  `tfbraid reconcile` after both have landed.
- `REAL_RESOURCE`, in `enforce`: the call was refused and the object is not
  changed. The transaction is then PARTIAL as a rule. Do what the next actions of
  the finding say.
- Where the plan writes resources of S3, IAM, or EC2 and no write call to that
  service came through the proxy, as with endpoints or a proxy of the provider's
  own, the report says so (`UNPREDICTED_CALL`, which does not block, `enforce`
  included). The log counts the connections that were passed on unread.
- With `NO_PROXY` of the job covering AWS no write is seen: `enforce` refuses to
  apply, and `observe-writes` says so in the report.
- After the coordinator fails to answer, `enforce` refuses the writes that
  follow for 10 seconds without asking again, and `observe-writes` sends them on
  unchecked. The log says whether the coordinator did not answer, or the
  transaction is no longer held.

`enforce` refuses as well where it cannot ask the coordinator, or where this
attempt of the apply has already added 1000 claims. An object that is named by a
sensitive value is checked and not claimed; a finding that lists it does so by a
keyed digest.

### When two applies refuse each other

With `enforce`, two applies can each need what the other holds. Both are refused
and both end PARTIAL, and waiting ends neither. Where a holder is PARTIAL or
QUARANTINED the finding says `ask_human` and names the status, and there are two
ways, one of them: the holder's own pull request brings it to its end, or this
transaction is rolled back, with the command of the finding. No command of the
finding acts on another transaction.

A report that was made while the holder still applied says `wait`. If a
transaction in `after_tx` is PARTIAL or QUARANTINED (`tfbraid status` says), stop
waiting and run the command: the new report says `ask_human`. The run does not queue for it,
also with `-wait`.

### What is not guarded

**`enforce` is not a complete guard.** The proxy knows a list of actions of IAM
and EC2, and of each every parameter. A write call is sent on, never refused, and
counted in the log as one that could not be decoded where:

- its action is not on the list, or it has a parameter that the list does not
  name for it, such as a new one of the provider;
- a value it would claim has no key: an unknown prefix of an ID in `CreateTags`,
  an ID that is `*` or has control characters;
- it names two actions, or one parameter twice, has a form over 1 MB, or has a
  query in its URL that cannot be parsed;
- an ID of EC2 in it is not of the form that EC2 gives, such as one in capitals;
- the path of an object of S3 has a `+` written as it is, which means a space to
  some of S3 and a plus to others (the SDK writes `%2B`);
- it is none that is positively a read: on IAM and EC2 a read names one `Get`,
  `List`, or `Describe` action, and a `GET` of it has no body; on S3 a read is a
  `GET`, `HEAD`, or `OPTIONS`;
- on S3, its query has a name that is not a setting of a bucket or of an object,
  or it is a `POST` on a bucket, such as the deletion of many objects.

Among the actions that are not on the list are these: `CreateSecurityGroup`,
`ModifySecurityGroupRules` and the updates of rule descriptions, revoking a rule
by what it permits instead of by its ID, the entries of a network ACL, the
membership of users in groups, login profiles and access keys, renaming a user or
a group, `ModifyVpcEndpoint`, and everything by an association ID. Among them are
also the changes whose call does not name all that they touch: deleting or
changing a subnet, a route table, a network ACL, an internet gateway, or a VPC
endpoint; tagging a subnet, a route table, an ACL, or an internet gateway; and
deleting or tagging an instance profile.

So the resources of these types are not guarded, or only where a call of theirs
writes something else that is: `aws_iam_openid_connect_provider`,
`aws_iam_saml_provider`, `aws_iam_server_certificate`,
`aws_iam_group_membership`, `aws_iam_user_group_membership`,
`aws_iam_access_key`, `aws_iam_user_login_profile`, `aws_iam_user_ssh_key`,
`aws_iam_service_specific_credential`, `aws_iam_signing_certificate`,
`aws_s3_directory_bucket`, `aws_s3_bucket_metadata_configuration`,
`aws_egress_only_internet_gateway`, `aws_vpc_endpoint_policy`,
`aws_vpc_ipv4_cidr_block_association`, `aws_vpc_ipv6_cidr_block_association`,
`aws_vpc_peering_connection`, `aws_vpn_gateway`, `aws_vpn_gateway_attachment`,
`aws_vpc_dhcp_options_association`, `aws_main_route_table_association`,
`aws_vpn_gateway_route_propagation`,
`aws_vpc_endpoint_route_table_association`, `aws_network_acl_rule`,
`aws_network_acl_association`, `aws_default_network_acl`,
`aws_network_interface_sg_attachment`, `aws_ebs_snapshot`,
`aws_launch_template`, `aws_key_pair`, `aws_default_subnet`, and
`aws_security_group_rule`, whose rules are not known by the ID that a call names
them by.

**References are not checked.** An ID that a call only refers to is not a write:
`RunInstances` into a subnet, or `CreateNatGateway` with an address, is sent while
another transaction holds that subnet or address. What a change depends on is for
the plan to claim. Keys are compared as text, as everywhere in tfbraid: `::/0`
and `0:0::/0` are two destinations, and inline policy names differ by case. A
rule of your `.tfbraid/policy.yaml` changes the keys of what the proxy claims; it
does not make a call claim objects that the list above does not name for it.

A call that does not go through the proxy is not seen at all: everything in the
list above. Services other than S3, IAM, and EC2 are not looked at.

What the apply creates is claimed from the ID in the answer, before the provider
sees the answer. That is one write to the coordinator for each created object, so
an apply that creates many objects takes longer.

What is guarded is guarded by its own key. A write of a part of something, such
as a route of a table or an attachment of a role, claims the part, also where the
transaction holds the whole. Where your `.tfbraid/policy.yaml` replaces a
built-in rule, the proxy claims by your rule.

## Who can use the proxy

The password of the proxy is in `HTTPS_PROXY` of the engine of that plan, so
every program that the engine starts has it. Whoever holds it can send calls
through the proxy, which adds reads, up to the limit above, and can open a
tunnel from the job to a host that the job can reach, but not to the machine
itself or its link. It cannot take a read away.

With `observe-writes` or `enforce`, the engine of an apply has a password too. Whoever holds it can make the apply
claim objects, up to the limit of 1000, which the transaction then holds until it
lands. It cannot take a claim away. The certificate of that proxy is good for 7
days.

## What can fail with it

The certificate is trusted through `AWS_CA_BUNDLE`, which the AWS SDK and the
AWS CLI read. A plan fails with a certificate error where something else calls
S3, IAM, EC2, or STS:

- a program of an `external` data source, such as `curl`, or a `data "http"`
  that fetches an object of S3 by its URL;
- a provider block with `custom_ca_bundle`.

If the job trusts its own certificates only through `ca_bundle` of an AWS
configuration file, set `AWS_CA_BUNDLE` to the same file: the variable that the
engine gets wins over the file. On Windows, where tfbraid finds no file with the
certificates of the system, set it too if a provider uses endpoints that are not
AWS's own.
