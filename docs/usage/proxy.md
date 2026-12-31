# Observing what a plan reads

tfbraid knows what a change depends on from the configuration: a reference from
one resource to another. A data source that looks an object up by its name has
no such reference. With the proxy, tfbraid sees the calls of the plan and adds
the objects that they read to the read set, so that the change waits for a
transaction that writes one of them.

Set `proxy: observe` in `.tfbraid/config.yaml` of the base branch; the default
is `off`. It takes effect after the merge of that file: a pull request cannot switch it
on or off for its own plan. There is no option and no variable for it.

## What it does

While tfbraid plans with refresh, in `plan`, `apply`, `rollback`, and
`reconcile -apply`, the engine gets `HTTPS_PROXY` and `AWS_CA_BUNDLE` for a
proxy that tfbraid runs itself, in the job, on loopback. The certificate
authority is made for that one run, and its key is never on disk. The bundle has
that certificate and what the job trusted before: the file of `AWS_CA_BUNDLE`,
or else the certificates of the system. An `HTTPS_PROXY` of the job is used for
the way out, and its `NO_PROXY` as well: the engine of that plan is given none,
so that it cannot lead around the proxy. The proxy verifies the servers with the
same certificates that the job trusted. If the proxy cannot start, or stops
during the plan, the command ends with an error.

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
a write. So where a data source looks something up by a sensitive value, such as
a role name that the configuration marks sensitive, the coordinator holds it.

The log has one line for each run:

```
tfbraid: proxy: observe: 12 calls of the plan were seen, of which 3 could not be decoded, and 1 connections to other hosts were passed on unread. ...
```

## What it does not see

What is not seen adds nothing to the read set; nothing else gets weaker.

- Providers other than AWS, and services of AWS other than the four.
- A call that names no object by its ID or name, such as a search by tags. A
  provider often reads the object by its ID afterwards, and that call is seen.
- Endpoints over plain HTTP or on the machine itself, such as an emulator at
  `http://127.0.0.1:5000`; VPC endpoints and directory buckets of S3; a
  provider block with `https_proxy` or `no_proxy`.
- Writes during the apply: the proxy does not run then, and it refuses no call.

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
