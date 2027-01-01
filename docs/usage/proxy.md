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
| `observe` | reads join the read set | writes that the plan did not predict are claimed and reported |
| `enforce` | as `observe` | as `observe`, and a write of what another transaction holds is refused |

**Both are experimental.** They were tried with the AWS provider against an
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
entry out of `NO_PROXY`, or do without `proxy: observe`. Entries that are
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

The engine of the apply goes through the proxy as well. A write that the plan
predicted is sent on as it is. Any other write to S3, IAM, EC2, or STS is claimed
in the coordinator before it is sent, and is reported:

- `UNPREDICTED_CALL` does not block and does not change the exit code. A rule is
  missing or incomplete in [`.tfbraid/policy.yaml`](resource-types.md) for the type in
  the key: add what the resource touches, so that the next plan claims it.
- `UNPREDICTED_CALL` with `conflicts_with`, in `observe`: this apply wrote an
  object that another transaction holds. The call was sent. Run
  `tfbraid reconcile` after both have landed.
- `REAL_RESOURCE`, in `enforce`: the call was refused and the object is not
  changed. The transaction is then PARTIAL as a rule. Wait for the transaction
  in `conflicts_with` to land, then run the command in the finding.

`enforce` refuses as well where it cannot ask the coordinator, or where the apply
has already added 1000 claims. An object that is named by a sensitive value is
checked and not claimed.

**`enforce` is not a complete guard.** A call that cannot be decoded is always
sent on, and so is every call that does not go through the proxy: everything in
the list above. The log of the apply counts the write calls that it saw and those
that it could not decode.

## Who can use the proxy

The password of the proxy is in `HTTPS_PROXY` of the engine of that plan, so
every program that the engine starts has it. Whoever holds it can send calls
through the proxy, which adds reads, up to the limit above, and can open a
tunnel from the job to a host that the job can reach, but not to the machine
itself or its link. It cannot take a read away.

The engine of an apply has a password too. Whoever holds it can make the apply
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
