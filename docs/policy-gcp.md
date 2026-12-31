# The built-in policy for Google Cloud

tfbraid ships with rules for core resource types of the provider
`hashicorp/google`. A rule says what a change of a resource contends on beyond
the resource itself, what names an object before it exists, and how far a
change can be undone. [DESIGN.md 13.4](DESIGN.md#134-shared-resource-classification)
defines the format and the modes; this page lists the rules that ship. The
rules for AWS are in [policy-aws.md](policy-aws.md), and what is said there
about the format holds here.

The rules are in
[internal/verify/builtin.yaml](../internal/verify/builtin.yaml), with the reason
for each choice in a comment. A resource of the provider `google-beta` has the
same rules: its types and IDs are those of `google` (DESIGN.md 13.5).

## How far the rules were checked

Read this before you rely on them. The rules were written from the source of
hashicorp/google 8.12.0 and checked against that provider itself, without an
engine and without Google Cloud:

- Every type and attribute is checked against the schema that the code of the
  provider gives.
- The keys of every rule are checked against plans that the provider made of
  new objects, and of three updates. They were asked of the provider over the
  plugin protocol, as an engine asks. So it is known what such a plan has for
  `project`, `region`, and `zone`, and in which form it has the name of a
  parent.
- What the provider stores after an apply was read in its source, and no state
  of a real object was seen.

No rule was tried against a project of Google Cloud, and no plan of an engine with the provider was seen.
There is no run like [e2e/predicted](../e2e/predicted) for these rules, which
compares the calls of the provider with the keys. A mistake here shows as a
conflict that is not found, which reconciliation catches after the fact
(DESIGN.md 13.9), or as a change that waits without need.
[internal/verify/testdata/googleplan](../internal/verify/testdata/googleplan/main.go)
says how the schema and the plans were written.

With another version of the provider a type can lack an attribute that its
rule names. A change of a resource of that type then takes the whole state
for itself, and the plan carries a note, `EXCLUSIVE_CHANGE`, that names the
type and the attribute. A rule for the type in `.tfbraid/policy.yaml` that
fits the provider in use ends it ([Changing a rule](#changing-a-rule)).

## How to read the tables

Every write claims the object itself, by its `id`, exclusively. The tables do
not repeat that. A type that is in no table claims the object and nothing
else.

| Column | Meaning |
|---|---|
| Also claims | `` `google_x` c by `attr` ``: the object of type `google_x` that the attribute `attr` names, in mode `c`. Two changes that claim one object in mode `c` run together. A claim in mode `w` runs together with no other claim on that object. An entry by several attributes is a place that they name together, such as a role in the policy of a project |
| Natural key | The attributes that name the object at Google Cloud. Two transactions that both create an object with the same values wait for each other |
| Left out, it is a default | The parts of the natural key that the provider fills in when the configuration leaves them out. See [Project, region, and zone](#project-region-and-zone) |
| Undo | `stores data`: a create is lossy to undo, a delete and a replace are irreversible. `create: irreversible`: the class of that action. Empty: the classes of DESIGN.md 13.8 for the action alone |

The modes are chosen as for AWS: `c` only where every child is a call of its
own at the API, so that two transactions leave the same result in either
order, and `w` in doubt.

## One object, several names

An object of Google Cloud has a short name, an `id` of the form
`projects/{project}/.../{name}`, and, in Compute Engine, a URL in `self_link`.
An argument that refers to the object takes several of these. The plan of a
new resource has the value as the configuration writes it. The state has it
as the provider stores it, which for many types is another form: a firewall
rule that was written with `network = "main"` has the `self_link` of the
network in the state, and so in the plan of its next update.

The format has no field that reads these forms as one name, as `arn_name`
does for an ARN. So a type that others refer to claims itself under each of
them: by `id` like every type, and with an entry under its own type by its
name and by its `self_link`. Whatever form a child has, its claim meets one of
these. What it costs: the claim by the short name is the same for two objects
of one name in two projects or regions, so a change of a network `main` waits
for a new subnetwork in a network `main` of another project.

`self_link`, and the `name` of a secret, are not known before the object
exists, and nothing can refer to them then. Their entries say `unset: none`,
so a create does not take the whole state for them.

This is done only where every form that the documentation of the provider
gives for the argument is one that the parent holds in an attribute. Other
writings are not met: a URL of another version of the API, a path without
`projects/`, a project by its number.

## Project, region, and zone

`project` is the project of the provider when the configuration leaves it out,
and the plan of 8.12.0 has that value for nearly every type. `region`, `zone`,
and `location` are filled in at the apply: the plan of a new subnetwork without
`region` does not know its region, also where the provider has one.

So these are parts of a natural key that a default stands for
(`default_parts`, DESIGN.md 13.5). A create that leaves one out cannot say the
whole key. It claims the rest, the name, in mode `w`, and every other write of
the type shares that claim in mode `c`. Two new disks of one name wait for
each other when one of them, or both, leave the zone out, and two that name
their zones wait only if the zones are the same.

None of them is part of an entry under "Also claims", but `project` of the
IAM types of a project, where it is required. A value there that the plan
does not know takes the whole state.

## IAM

A `_member` and a `_binding` read the policy of the resource, change it, and
write it back with the etag that they read, and the provider starts again when
the etag is stale. So two of them leave the same policy in either order, and
claim the policy in mode `c`. A `_policy` writes the whole policy, and waits
for all of them. A binding is all members of its role: the role in the policy
is a place, which a binding claims in mode `w` and a member of that role in
mode `c`. So two members of one role run together, and a member waits for the
binding of its role and for no other binding.

`google_project_iam_audit_config` writes the audit configuration of one
service into the same policy document.

| Type | Also claims | Natural key | Left out, it is a default | Undo |
|---|---|---|---|---|
| `google_project_iam_policy` | `google_project_iam_policy` w by `project` |  |  |  |
| `google_project_iam_binding` | `google_project_iam_policy` c by `project`; `google_project_iam_binding` w by `project`, `role` |  |  |  |
| `google_project_iam_member` | `google_project_iam_policy` c by `project`; `google_project_iam_binding` c by `project`, `role` |  |  |  |
| `google_project_iam_audit_config` | `google_project_iam_policy` c by `project`; `google_project_iam_audit_config` w by `project`, `service` |  |  |  |

The IAM types of a service account take the full name of the account,
`projects/{project}/serviceAccounts/{email}`, and the provider refuses
another form.

| Type | Also claims | Natural key | Left out, it is a default | Undo |
|---|---|---|---|---|
| `google_service_account` |  | `project`, `account_id` | `project` |  |
| `google_service_account_iam_policy` | `google_service_account_iam_policy` w by `service_account_id` |  |  |  |
| `google_service_account_iam_binding` | `google_service_account_iam_policy` c by `service_account_id`; `google_service_account_iam_binding` w by `service_account_id`, `role` |  |  |  |
| `google_service_account_iam_member` | `google_service_account_iam_policy` c by `service_account_id`; `google_service_account_iam_binding` c by `service_account_id`, `role` |  |  |  |

`member` and `members` are in no key: they can be the email address of a
person. The `id` of a member has its principal all the same, and a report
shows the IDs of a type that has a rule
([Rules for resource types](usage/resource-types.md#rules-for-resource-types)).

Enabling a service twice succeeds, and the end of either resource disables it
for both. So the service of a project is a natural key.

| Type | Also claims | Natural key | Left out, it is a default | Undo |
|---|---|---|---|---|
| `google_project_service` |  | `project`, `service` | `project` |  |

## Networks

A subnetwork, a firewall rule, and a route are objects of their own, each made
by one call. They claim their network in mode `c`: they run together, and wait
for a change of the network itself.

| Type | Also claims | Natural key | Left out, it is a default | Undo |
|---|---|---|---|---|
| `google_compute_network` | `google_compute_network` w by `name`; `google_compute_network` w by `self_link` | `project`, `name` | `project` |  |
| `google_compute_subnetwork` | `google_compute_network` c by `network` | `project`, `region`, `name` | `project`, `region` |  |
| `google_compute_firewall` | `google_compute_network` c by `network` | `project`, `name` | `project` |  |
| `google_compute_route` | `google_compute_network` c by `network` | `project`, `name` | `project` |  |
| `google_compute_address` |  | `project`, `region`, `name` | `project`, `region` |  |
| `google_compute_global_address` |  | `project`, `name` | `project` |  |
| `google_compute_disk` |  | `project`, `zone`, `name` | `project`, `zone` | stores data |

## Cloud Storage

The name of a bucket is unique in all of Cloud Storage. A second object of one
name replaces the first, so bucket and name are a place. `google_storage_bucket_acl`
removes every entry of the ACL that it does not list, and an entry of its own
type is a call of its own.

| Type | Also claims | Natural key | Left out, it is a default | Undo |
|---|---|---|---|---|
| `google_storage_bucket` | `google_storage_bucket` w by `self_link` | `name` |  | stores data |
| `google_storage_bucket_object` | `google_storage_bucket` c by `bucket`; `google_storage_bucket_object` w by `bucket`, `name` |  |  |  |
| `google_storage_bucket_acl` | `google_storage_bucket` c by `bucket`; `google_storage_bucket_acl` w by `bucket` |  |  |  |
| `google_storage_bucket_access_control` | `google_storage_bucket` c by `bucket`; `google_storage_bucket_acl` c by `bucket`; `google_storage_bucket_access_control` w by `bucket`, `entity` |  |  |  |

## DNS

A record set is zone, name, and type. Its name is written whole, with the dot
at the end; it is claimed in lower case as well (`dns_name`), since DNS does
not tell upper case from lower.

| Type | Also claims | Natural key | Left out, it is a default | Undo |
|---|---|---|---|---|
| `google_dns_managed_zone` | `google_dns_managed_zone` w by `name` | `project`, `name` | `project` |  |
| `google_dns_record_set` | `google_dns_managed_zone` c by `managed_zone` | `project`, `managed_zone`, `name`, `type` | `project` |  |

## Cloud SQL

The name of an instance is unique in its project, whatever the region. Cloud
SQL runs one operation on an instance at a time and refuses a second. The
provider tries again for a user and not for a database. So a database claims
its instance in mode `w`, and two new databases of one instance wait for each
other. A user of MySQL is name and host. The host is in no key, so two users
of one name wait for each other.

| Type | Also claims | Natural key | Left out, it is a default | Undo |
|---|---|---|---|---|
| `google_sql_database_instance` | `google_sql_database_instance` w by `name` | `project`, `name` | `project` | stores data |
| `google_sql_database` | `google_sql_database_instance` w by `instance` | `project`, `instance`, `name` | `project` | stores data |
| `google_sql_user` | `google_sql_database_instance` c by `instance` | `project`, `instance`, `name` | `project` |  |

## Kubernetes Engine

| Type | Also claims | Natural key | Left out, it is a default | Undo |
|---|---|---|---|---|
| `google_container_cluster` | `google_container_cluster` w by `name` | `project`, `location`, `name` | `project`, `location` |  |
| `google_container_node_pool` | `google_container_cluster` c by `cluster` | `project`, `location`, `cluster`, `name` | `project`, `location` |  |

## Other types

A subscription refers to its topic and is no part of it. Neither a key ring
nor a key of Cloud KMS can be deleted: the end of the resource leaves the key
ring as it is, and destroys the versions of the key.

| Type | Also claims | Natural key | Left out, it is a default | Undo |
|---|---|---|---|---|
| `google_pubsub_topic` |  | `project`, `name` | `project` |  |
| `google_pubsub_subscription` |  | `project`, `name` | `project` |  |
| `google_kms_key_ring` |  | `project`, `location`, `name` | `project` | create: irreversible |
| `google_kms_crypto_key` | `google_kms_key_ring` c by `key_ring` | `key_ring`, `name` |  | stores data; create: irreversible |
| `google_secret_manager_secret` | `google_secret_manager_secret` w by `secret_id`; `google_secret_manager_secret` w by `name` | `project`, `secret_id` | `project` | stores data |
| `google_secret_manager_secret_version` | `google_secret_manager_secret` c by `secret` |  |  | stores data |
| `google_cloud_run_v2_service` |  | `project`, `location`, `name` | `project` |  |
| `google_bigquery_dataset` | `google_bigquery_dataset` w by `dataset_id` | `project`, `dataset_id` | `project` | stores data |
| `google_bigquery_table` | `google_bigquery_dataset` c by `dataset_id` | `project`, `dataset_id`, `table_id` | `project` | stores data |

## Import IDs

No rule here has an `import_id`. `tfbraid recover` imports an object of these
types by the `id` that the apply reported, and does not look for an object
whose creation was cut off ([A job that died](usage/troubleshooting.md#a-job-that-died)).
The provider documents the formats; none was tried with an import, and recover
takes an object that an import ID finds for the one that the job was creating.

## What is left out

A type that is not in a table above has no rule: its changes claim the object
by its `id` and nothing else. These are left out on purpose:

- **The IAM types of a bucket, a topic, a subscription, a secret, and a Cloud
  Run service**, such as `google_storage_bucket_iam_member` and
  `google_pubsub_topic_iam_binding`. The provider stores the resource in
  another form than the configuration writes it: `b/{bucket}` for a bucket
  that is written by its name, `projects/{project}/topics/{name}` for a
  topic. The plan of a new member has the one form and the plan of a policy
  that exists has the other, and no attribute holds both. A rule would let a
  new member run beside a change of the policy of the same bucket, and look
  as if it did not. Two changes of IAM on one such resource are not found.
- **The IAM types of a key ring and a key.** `key_ring_id` and
  `crypto_key_id` are documented in three forms, with and without the
  project.
- **The IAM types of a dataset, and `google_bigquery_dataset_access`.** The
  `access` blocks of the dataset write the same list, and `project` is not
  known in their plans.
- **`google_compute_instance` and `google_compute_attached_disk`.** An
  instance makes a boot disk of its own name, which no rule can claim, and its
  `attached_disk` blocks write the list that the other type adds to. Its
  disks and its network are named in forms that the plan does not make one.
- **`google_service_account_key`.** `service_account_id` takes the name of the
  account in three forms.
- **`google_project_iam_member_remove`, and the IAM types of folders and
  organizations.** Not read.
- **`google_project`.** Not read.

What the rules that are there do not say:

- **Two resources for one member.** Project, role, and member say which grant
  it is, and two resources can manage one. The member is in no key.
- **A condition.** Two bindings of one role with different conditions are two
  bindings at Google Cloud, and wait for each other here.
- **Project and region in a claim on a parent.** See
  [One object, several names](#one-object-several-names).
- **A parent in the natural key.** The natural key of a record set, a node
  pool, and a key has the zone, the cluster, or the key ring as the
  configuration writes it. The same record set written once with the name of
  its zone and once with the `id` has two keys. Google Cloud refuses the
  second create.
- **A project that is written in two ways.** `project` of the IAM types of a
  project also takes `projects/{id}`, and the number of the project.
- **What refers to an object.** An address does not claim its subnetwork, a
  cluster not its network, a subscription not its topic. References are found
  in the configuration (DESIGN.md 13.1).
- **The inline node pools of a cluster**, and other lists that a parent and a
  child type both write. The child claims the parent in mode `c` and the
  parent itself in mode `w`, so the two wait for each other, and nothing more
  is known.
- **Ranges.** Two subnetworks with overlapping ranges do not collide; Google
  Cloud refuses the second.
- **Updates that cannot be undone**, such as a larger disk or a newer version
  of a database. No type has `one-way`.
- **A transaction that an older tfbraid reserved in strict mode.** Before
  these rules, a write of one of these types claimed the type as a whole
  (DESIGN.md 13.4). A write that is planned with the rules does not, and does
  not wait for that claim; it meets the claim on the object by its `id` as
  before.

## Changing a rule

A repository replaces the rule of a type as a whole in `.tfbraid/policy.yaml`:

```yaml
version: 1
rules:
  # Here a new firewall rule does not wait for a change of its network.
  - type: google_compute_firewall
    natural_key: [project, name]
    default_parts: [project]
  # Give this type the default again: the object and nothing else.
  - type: google_storage_bucket_object
```

A rule of your own for a type that others refer to has to repeat the entries
under the type's own name, or the children no longer meet it. Do not name an
attribute that can hold a secret or personal data, such as `member`: what a
rule names is in the keys, and those are in reports and in the coordinator.

To change the built-in policy, edit `internal/verify/builtin.yaml` and run
`go test ./internal/verify`. The tests say what is missing: the row of this
page, the entry of the table in `google_test.go`, and a plan of the provider
for a new type, which
[internal/verify/testdata/googleplan](../internal/verify/testdata/googleplan/main.go)
writes.
