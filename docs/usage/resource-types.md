# Rules for resource types

Part of [Using tfbraid](../usage.md). The file `.tfbraid/policy.yaml`: what a resource type touches besides itself.

Two resources at different addresses can stand for one real object: two rules
of one security group, or two pull requests that each create a bucket of the
same name. tfbraid finds these from the planned values. Every write claims its
own object, by the attributes `id` and `arn`. What else a type touches is said
by rules: those that ship with tfbraid, and over them, by resource type, those
of `.tfbraid/policy.yaml` at the top of the repository:

```yaml
version: 1
rules:
  - type: aws_vpc_security_group_ingress_rule
    touches:
      - { attribute: security_group_id, as: aws_security_group, mode: c }
  - type: aws_s3_bucket
    natural_key: [bucket]
```

The first rule says that a rule belongs to the group that `security_group_id`
names, and that several rules of one group may change together (`c`), but not
beside a change of the group itself. The second says that two buckets with one
value of `bucket` are one object, also before either exists. All fields are in
[DESIGN.md](../DESIGN.md), section 13.4. What follows for a type that no rule
names is in [A type without a rule](#a-type-without-a-rule).

Built-in rules ship for three providers:

| Provider | Rules | How far they were checked |
|---|---|---|
| `hashicorp/aws` | 201 types: [policy-aws.md](../policy-aws.md) | against the schema of the provider, and by applying resources of each type with the provider against an emulator, where its calls are compared with the keys |
| `hashicorp/google`, `google-beta` | 36 types: [policy-gcp.md](../policy-gcp.md) | against the schema of the provider and against plans that the provider itself made of new objects, without an engine. They were written from the source of the provider. No rule was tried against a real project, and none against a plan that an engine made with the real provider |
| `hashicorp/azurerm` | 58 types: [policy-azure.md](../policy-azure.md) | against the schema of the provider and against plans that Terraform and OpenTofu made with the released provider, of new objects and of objects whose state was written by hand. Nothing was asked of Azure for them. What the provider stores after an apply was read in its source. No rule was tried against a real subscription, and nothing was applied |

A type of any other provider, and a type of these that is in none of the
pages, has no rule: a change claims the object and nothing else. The IAM types
of a bucket, a topic, or a secret of Google Cloud are among them:
[policy-gcp.md](../policy-gcp.md#what-is-left-out) says why. So are the blobs,
queues, and shares of a storage account of Azure, and its virtual machines:
[policy-azure.md](../policy-azure.md#what-is-left-out).

Where a provider has two resource types for one kind of object, a rule says
so, and both types then claim one object by one key:

```yaml
  - type: aws_alb
    same_as: aws_lb                # an aws_alb is an aws_lb
```

Write it only for a type whose create makes a new object. A type that takes
over an object which exists, as the `aws_default_` types do, needs more:
[policy-aws.md](../policy-aws.md) says what the built-in rules do for those.

Where an object can be named by its name or by its ARN, the rule of its type says
where the ARN has the name, and both forms then claim one object:

```yaml
  - type: aws_ecs_cluster
    arn_name: "arn:*:ecs:*:*:cluster/{name}"
```

The built-in rules do that for Lambda functions, KMS keys, ECS clusters, secrets,
DB instances, and S3 buckets. If you have a rule of your own for one of these types, it
replaces the built-in one as a whole: add the line, which
[policy-aws.md](../policy-aws.md#one-object-two-forms) has.

The same goes for `same_as`. If you have a rule of your own for
`aws_docdb_cluster`, `aws_neptune_cluster`, an instance of one, or
`aws_elasticsearch_domain`, add the `same_as` of the built-in rule: without it
your type has keys of its own. A rule of yours whose `same_as` names one of these
types makes a chain, and every change of its type takes the whole state until it
names the type that the built-in rule names, `aws_rds_cluster`,
`aws_db_instance`, or `aws_opensearch_domain`. From v0.5.0 on the same holds for the
cluster snapshots, subnet groups, and parameter groups of DocumentDB and Neptune,
which are those of RDS.

A rule of your own also has to repeat what else the built-in rule of its type says:
`lower_case` for the types in
[policy-aws.md](../policy-aws.md#upper-and-lower-case), `dns_name` for
`aws_route53_record`, `default_parts` for `aws_security_group`, and `unset: none`
for the arguments in
[policy-aws.md](../policy-aws.md#arguments-that-are-left-out). Without them the type is
treated as v0.4.1 treated it.

Some fields came after the first version of the format. The file still says
`version: 1`, and a tfbraid that does not know a field ends every plan and apply
with an error that names it and the line. So **update every job before you merge a
file that has one**:

| Needs | What | For |
|---|---|---|
| v0.5.0 | `unset: none` in an entry of `touches` | an argument that names nothing when a new resource leaves it out |
| v0.5.0 | `lower_case: true` | a type whose names are the same in upper and lower case |
| v0.5.0 | `dns_name` | an attribute with a DNS name, which can be written with and without its zone |
| v0.5.0 | `arn_name: "arn:*:s3:::{name}"` | an ARN without region, account, and kind |
| v0.5.0 | `default_parts` | a part of `natural_key` that stands for a default when it is left out |
| v0.5.0 | the step `*` in an `attribute`, as in `vpc.*.vpc_id` | the attribute of each block of a list |

The claims show in the footprint of the JSON report as keys that begin with
`real:`, such as `real:aws/aws_security_group/sg-0abc`: the provider, the type,
and the ID or name. If the rule of the resource has `same_as`, there is one key
with the type that it names, and one with the type itself. Such a key holds an ID or a name as the plan has it. A
value that the plan marks sensitive is never put into one.

For some types the ID is itself a secret value: the ID of a `random_string` is
the string. So a report and its comment have the ID only for a type that a
rule names. For any other type the key reads
`real:random/random_string/hmac:c2a6a799f6c050d6`: a digest that is the same
in every report of one coordinator, so that you can match a conflict.
`tfbraid show -object-ids` prints the ID.

**A rule publishes the IDs of its type**, whatever the rule is for, a rollback
class included. Name no type in `policy.yaml` whose ID is a value that people
who read your pull requests may not see.

Like `config.yaml`, the file counts as it is on the base branch: a pull request
that changes it is still planned and applied with the rules of the base
branch. A file that tfbraid cannot read as a policy stops plan and apply with
an error that names the line, or says that the log has it; it does not fall back to the built-in rules.

A rule also says how well a change to a type can be undone, which the plan
shows for every resource in the column "Rollback" before anything is applied:
`reversible`, `lossy`, or `irreversible`. Without a rule a create and an update
are reversible, and a replace and a delete are lossy.

```yaml
  - type: aws_db_instance
    stores_data: true              # a delete or replace cannot be undone
    one_way: [engine_version]      # nor can an update of this attribute
  - type: aws_sqs_queue
    rollback: { delete: irreversible }
```

A rule can also say by which ID an object of a type is imported, where that is
not the `id` that an apply reports. `tfbraid recover` needs it for what a job
that died had created, and, together with `natural_key`, it lets recover look
for an object whose creation was cut off ([A job that died](troubleshooting.md#a-job-that-died)):

```yaml
  - type: aws_iam_role
    natural_key: [name]
    import_id: "{name}"            # {attribute} stands for its planned value
  - type: aws_s3_object
    import_id: "{bucket}/{key}"
```

Write both fields only from what the provider documents for the type: the
natural key must be what the cloud keeps unique, and the import ID must find
an object by exactly that. Recover takes an object that it finds this way for
the one that the job was creating. Where objects of several kinds share their
names, as database clusters of several engines do, name the attribute that tells
them apart with `import_check: [engine]`: an object without the planned value
there is left to you.

When a rule names a value that the plan cannot give, the change takes the
whole state for itself, and the reason is on the key `*` of the footprint. That
happens when the value is sensitive, when the type has no such attribute, and
when the value is not known before the apply, unless it comes only from
resources that the same pull request creates or replaces. It also happens when
the value should name an object of a type with an `arn_name`, and is neither a
name nor a complete ARN. A rule that names
an attribute which is often computed makes many changes exclusive: name the
attributes that the configuration sets.

A rule that names an attribute which the type does not have is another
matter: every change of a resource of that type then takes the whole state.
It happens with a mistyped rule, and with a provider that is older or newer
than the rule was written for. The plan says so in a note with the code
`EXCLUSIVE_CHANGE`, which names the type and the attribute; it shows in the
comment of the pull request as "Note". Correct the rule, or replace a
built-in rule by one of your own for the type, or change the version of the
provider.

## A type without a rule

The built-in rules are for AWS ([policy-aws.md](../policy-aws.md)), for Google
Cloud ([policy-gcp.md](../policy-gcp.md)), and for Azure
([policy-azure.md](../policy-azure.md)), and not for every type of any of them.
There are none for any other provider. Of an object whose type has no rule, tfbraid knows the object itself,
by `id` and `arn`, and nothing else. So these conflicts on real objects are
not found before the apply:

- two changes that each create an object of one name: a new object has no ID
  yet, and nothing says which attribute is its name;
- a change of an object beside a change of what it belongs to, or of a part of
  it, such as a rule beside its group;
- two changes of one object through two resource types.

Two changes to one address, or to one object that the state has with one ID,
are found as before. What is not found shows afterwards:
[reconcile](rollback-and-reconcile.md) finds an object that is not as the
configuration and the state have it, and for such a type it is the first net
and not the second.

A plan says which types these are. The JSON report has them in
`types_without_rule`, sorted and each once, and the comment has a line that
begins with "No rule of the policy for" and names the first 20:

```json
"types_without_rule": ["google_dataflow_job", "random_pet"]
```

- It is a property of the report and no finding. It blocks nothing, the
  result and the exit code are the same with it, and nothing has to be done. The reports of
  `apply`, `rollback`, and `reconcile -apply` have it too.
- A type counts if a resource of it is created, changed, replaced, deleted,
  forgotten, or imported. A data source never counts: reading claims no real
  object, with a rule or without.
- A type whose rule says `same_as` is listed under the type that it names, if
  that one has no rule.
- A change that holds the whole state (the key `*` of the footprint) has no
  such list: it runs beside no other change.
- In [strict mode](rollback-and-reconcile.md#strict-mode) changes to resources of one such
  type run one at a time, and the line says so.

To end it for a type, write a rule. One that has only `type:` says that the
objects of the type touch nothing else, and is enough if that is true. Mind
what is said above: a rule publishes the IDs of its type.
