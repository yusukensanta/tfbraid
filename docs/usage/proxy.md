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
call writes, and is reported. An ID that a call only refers to, such as the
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

`enforce` refuses as well where it cannot ask the coordinator, or where this
attempt of the apply has already added 1000 claims. An object that is named by a
sensitive value is checked and not claimed; a finding that lists it does so by a
keyed digest.

### When two applies refuse each other

With `enforce`, two applies can each need what the other holds. Both are refused
and both end PARTIAL, and waiting ends neither. A finding whose holder is PARTIAL
says `ask_human` and gives the command that rolls back either transaction: roll
one back, land that, and retry the other. A report that was made while the holder
still applied says `wait`. If the holder then ends PARTIAL, stop waiting and
retry once: the next report says what to do.

### What is not guarded

**`enforce` is not a complete guard.** These are sent on, and the log counts
those of S3, IAM, and EC2 that it could not decode:

- Everything that does not go through the proxy: the list above.
- Actions that are not in the table of the proxy, among them: releasing or
  changing an association by its association ID (`DisassociateRouteTable`,
  `DisassociateAddress`), `AssociateAddress`, attaching volumes and network
  interfaces, deleting flow logs, service-linked roles, and OpenID Connect and
  SAML providers.
- Objects that a call names in nested parameters, such as the network interfaces
  and tags of `RunInstances`.
- A call that names its object by a name where the table has the ID, such as
  `DeleteSecurityGroup` with `GroupName`, and the deletion of many S3 objects in
  one call.
- Forms larger than 1 MB, calls whose parameters are only in the URL of a `POST`,
  calls that name two actions, and IDs that no key can hold, such as `*`.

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
