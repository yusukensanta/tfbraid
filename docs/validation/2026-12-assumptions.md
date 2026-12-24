# Assumption checks, December 2026

What was run to test the Terraform behaviours DESIGN.md depends on. Engines:
Terraform 1.6.6, 1.15.9, 1.16.7, 1.17.3 and OpenTofu 1.6.3, 1.11.14, 1.12.13,
1.13.11, linux/amd64.

## Reproducible checks

```bash
spikes/assumptions/check.sh terraform
```

No network, cloud account, or provider download needed. All 21 checks pass on
all eight engines.

| Id | Behaviour | Used for |
|---|---|---|
| A1 | A full plan from a branch without another PR's resource deletes it; `-target` does not | Why apply must be scoped |
| A2 | `-target` skips downstream dependents and includes changed upstream ones | Computing targets, checking the plan against them |
| A3 | Head plan minus base plan isolates the PR's own change | Discovery |
| A4 | A changed file read by `file()` appears in the plan | Non-tf inputs |
| A5 | Two applies with disjoint writes can leave a shared reader unconverged | Read sets |
| A6 | `state push` refuses a second push from one snapshot, and equal serial with other content | Commit compare-and-swap |
| A7 | Two targeted applies merged per instance give a clean full plan | Parallel apply |
| A8 | An output combining both is stale after the merge; a targeted `-refresh=false` apply fixes it | Settling outputs |
| A9 | A pending `moved` block fails unrelated targeted plans | Exclusive changes |
| A10 | A changed local and a new reader of it write different resources but conflict | `cfg:` keys |
| A11 | `TF_WORKSPACE` and a seeded local backend preserve `terraform.workspace` | Private workspace |

## Model of the conflict rule

```bash
python3 spikes/footprint-model/model.py
```

Random dependency graphs, 2 to 4 concurrent changes each, 200,000 trials, fixed
seed. For groups the rule judges conflict-free, merged writes are compared with
evaluating the merged configuration.

| Rule | Conflict-free groups | Wrong result |
|---|---|---|
| Write and read sets (DESIGN.md 13.2) | 22,292 | 0 |
| Write sets only | 60,645 | 7,387 |

The model has one value per resource and assumes complete footprints. It tests
the rule, not footprint extraction, and its graphs are far denser than real
configurations, so its conflict rate says nothing about real use.

## Footprints against the engine

```bash
TFBRAID_TEST_ENGINE=tofu TFBRAID_TEST_RANDOM_CASES=400 go test -run TestRandomChangesConverge ./internal/tx
```

Random configurations of `terraform_data` resources, locals, and conditionals,
with two random changes each. When `tfbraid plan` finds no conflict between the
two footprints, both changes are applied from the same state, each limited to its
writes, and their writes are merged. A plan of the merged configuration must then
have nothing to do.

| Engine | Cases | Applied in parallel | Did not converge | Conflicts | Skipped |
|---|---|---|---|---|---|
| OpenTofu 1.13.11 | 400 | 153 | 0 | 111 | 135 |

Skipped cases had an empty change. One case failed because the generator made a
change that was invalid by itself, which is fixed. Before every release, 12
cases run on each of the eight engines.

Does the test notice a wrong footprint? Removed on purpose, each in turn:
writes of changed definitions, every read, and the write of a resource whose
definition changed without a planned change. Random cases failed for all three.
Without the reads of unchanged readers (A5), 110 random cases still passed; the
fixed scenario for A5 in `TestPlan` failed.

Terraform 1.6.6 and OpenTofu 1.6.3 do not decide `unknown && false`; the newer engines tested do. A resource whose condition
reads a changing attribute is then planned as an update, so the footprint is
wider there, and equally correct.

## End to end with a provider

Run by hand with the built binary: Terraform 1.17.3, AWS provider 6.75.0, and
moto 5.2.7 as the cloud. The state was in an S3 backend with `use_lockfile`, and
the coordinator in another bucket of the same emulator.

Two pull requests, one changing a queue, the other changing a second queue and
creating a third, were applied at the same time. Both ended with exit code 0,
the three queues had the new values, `land` brought an output that reads both
queues up to date, and a full plan then had no changes. A plan of one resource
took about 15 seconds, most of it starting the provider five times.

An earlier run that was cut off had left two transactions COMMITTED. Until they
were landed, applies of the same changes were blocked, as they must be.

Moto accepts what AWS might refuse, and answers faster. The same flow has run on real AWS: see "On a real AWS account".

## Crashes

```bash
TFBRAID_TEST_ENGINE=tofu go test -run Crash ./internal/tx
```

A real process is killed with SIGKILL at a named point, together with the
engine it runs, as when a runner is lost. Then the lease runs out, `recover`
runs, and what its report says is done. Every case must end with all of the
change in the state, no object created twice, nothing held, and a full plan with
nothing to do.

| Killed | Points | Afterwards |
|---|---|---|
| before anything was done | reserved | the lease frees the footprint; a new apply does the work |
| during the apply | applying; start of an update, a delete, a create; end of a create; engine ended | recover, then PARTIAL and a retry. A create without a recorded end is IN_DOUBT |
| after the state was pushed | pushed; log says APPLIED | recover finds everything in place: COMMITTED |
| after the log says COMMITTED | | nothing to recover |
| after a failed apply was pushed | pushed | recover: PARTIAL. The failed object is in the state, so it is not in doubt |
| during land | outputs settled | land again |
| during recover | taken over, refreshed, imported, committed | recover again |

What it showed: a creation that failed and whose state was pushed was reported as
IN_DOUBT although the state had the object. Fixed.

With built-in resources there is no reality apart from the state, so an update
that the dead process made is simply not there afterwards. The end-to-end test
below covers one crash with real objects.

## End-to-end test

```bash
AWS_ENDPOINT_URL=http://127.0.0.1:5000 e2e/aws.sh
```

Runs before every release against moto, with the AWS provider 6.75.0, the state in an S3
backend, and the coordinator in S3. It applies two pull requests at the same
time, checks that a third is blocked, lands, kills the process group of an apply
while a resource is being created, recovers, and applies again.

What it showed while it was written, all fixed:
- The first plan against a new S3 coordinator had no digest to approve, because
  only an apply created the digest key.
- A change that needs the whole state recorded no written addresses, so
  recovery and the outputs at landing had nothing to work on.
- Progress messages of the engine filled the journal.
- Options after the transaction, as in `recover <tx> -json`, were not read.

What it showed about the engines and the emulator:
- An engine does not wait for the update of a resource before it destroys
  something that the resource used to read. Order a test by `depends_on` on a
  create.
- The provider refuses to import an SQS queue from the emulator, whose queue
  URLs do not have the form of AWS. tfbraid then reports the queue as IN_DOUBT
  with its ID, as it should. The test imports an SNS topic.

## On a real AWS account

```bash
gh workflow run trial-aws -f do=run -f engine=tofu
```

The same script, `e2e/aws.sh`, on a real account, started by hand from the
workflow `trial-aws` ([e2e/trial/](../../e2e/trial/README.md)). Two runs so
far, in region ap-northeast-1, with the AWS provider 6.75.0 and Go 1.27.5 on a
GitHub-hosted runner. The jobs took their credentials through OpenID Connect,
with no stored key.

| Date | Engine | Commit | Result |
|---|---|---|---|
| 23 December 2026 | OpenTofu 1.13.13 | 1508009 | every step passed, in eight and a half minutes; the job ended with an error of the cleanup (below) |
| 24 December 2026 | Terraform 1.17.3 | dfb7df8 | every step passed, in nine minutes; the job ended without an error |

In both runs:
- The state in a real S3 backend with `use_lockfile`, and the coordinator in S3:
  the compare-and-swap of the registry with `If-Match` and `If-None-Match`
  works on real S3 as it does on the stand-ins.
- Two pull requests applied at the same time; a third that writes what one of
  them wrote was refused as WRITE_WRITE; both landed.
- A plan with the credentials of a role that can only read forecast that
  conflict, with a digest. A plan job needs no more than reading.
- The process group of an apply was killed while a resource was being created.
  Recover read the queue's update back from SQS, imported the SNS topic that the
  dead apply had created, by the ARN in the journal, and left the resource
  without a recorded end IN_DOUBT. After the release, the retry created only
  that one.
- Reconcile found nothing; then a queue attribute was changed with the AWS CLI,
  and reconcile brought the state up to date without a call that changes the
  queue, and reported the difference to the configuration.
- Everything the run made was removed: four queues, a topic, two buckets.

Differences from the emulator:
- None in what tfbraid does. The run needed no change to tfbraid.
- The job of the first run ended with an error, wrongly: the cleanup took the
  word `None`, which the AWS CLI prints for an empty list, for a queue that was
  left. Fixed in `e2e/aws-clean.sh`; the second run shows it.
- Real SQS takes up to a minute to show a changed attribute. The script waits
  where it changes one from outside.
- Before the first run, two runs failed before anything was created, on the setup
  and not on tfbraid: the account had no identity provider for GitHub yet
  ("The web identity token provided could not be validated"), and the account
  ID was not set ("Request ARN is invalid"). The workflow now checks the second
  itself.
- The subject of the token has the form with immutable IDs for this
  repository: `repo:<owner>@<owner ID>/<repo>@<repo ID>:environment:<name>`.

Not part of these runs: the steps with security groups (the roles of the trial
cannot make them), rollback, and more than one run at a time.

## The release v0.1.0

The tag `v0.1.0` on commit 4ffdc1a, 24 December 2026. The release workflow ran
all of `verify.yml` on that commit first, and published when it had passed.
Checked afterwards, from outside the workflow:

- The release has the six archives and `checksums.txt`, and
  `sha256sum -c checksums.txt` passes for all six.
- The binary for Linux on amd64 runs and prints `tfbraid v0.1.0`.
- `go install github.com/yusukensanta/tfbraid/cmd/tfbraid@v0.1.0` gives a
  binary that prints `tfbraid v0.1.0`.
- The image `ghcr.io/yusukensanta/tfbraid` can be read without signing in. The
  tags `0.1.0`, `0.1`, and `latest` name one image, for linux/amd64 and
  linux/arm64.
- `gh attestation verify` passes for the archive for Linux on amd64, run by the
  maintainer on their own machine: it was built and signed by
  `.github/workflows/release.yml` of this repository at `refs/tags/v0.1.0`.
- GitHub has an attestation for the image, too.
- The notes of the release are the file `docs/releases/v0.1.0.md` at the tag.

Not checked: the signatures of the attestations of the image and of the other
five archives; the image started from the registry (the `docker` job builds and starts the same
Dockerfile); and the action called from another repository at the tag (the
`action` job calls it from this one, at the tagged commit).

## The action with a release binary

24 December 2026, `verify.yml` on a GitHub-hosted Linux runner (run
51616374530): `action/install.sh`, given the commit of v0.1.0, downloaded the
archive, verified its checksum and attestation, and installed the binary in 4.3
seconds. The first use of the action in the same job built from source and took
46 seconds, with a plan of about a second in it.

`gh attestation verify` with another commit as `--source-digest` refused the
same archive: `expected SourceRepositoryDigest to be fd04b18…, got 4ffdc1a…`.
A token that can only read contents is enough for the attestation.

Not checked: the whole action pinned to a release. v0.1.0 has the earlier
`action.yml`, so the next release is the first that can show it. macOS runners.

## One-off checks

Not scripted, because they need provider downloads and an AWS emulator. Terraform
1.17.3, AWS provider 6.75.0, moto; not run against real AWS.

- **S3 backend push.** Three concurrent `state push` runs from one snapshot: one
  succeeded, two were refused.
- **Parallel apply.** Two transactions changed two rules of one security group
  from the same snapshot. After both merges, a full refresh plan had no resource
  changes. Their plans had different addresses and IDs but the same
  `security_group_id`: real contention that addresses alone do not show.
- **Requests per plan** for 14 resources with one queue changed, backend
  requests included: full 36, targeted 8, `-refresh=false` 6.
- **Proxy.** With `HTTPS_PROXY` and `AWS_CA_BUNDLE`, a TLS-intercepting proxy saw
  every call. While planning two creates: only `GetCallerIdentity`. `CreateRole`
  and `CreateQueue` appeared only during apply.
- **Crash.** During a running apply, OpenTofu 1.13.11 had a 0-byte local state file
  at 8 and 24 seconds, though one resource was complete. Terraform 1.17.3 had
  recorded it. `apply -json` reported the completed ID on OpenTofu.
- **Provisioners of `removed` blocks.** Terraform 1.15.9 and OpenTofu 1.13.11 run
  a destroy provisioner written in a `removed` block when the object is deleted.
  Terraform 1.6.6 rejects the block. So a delete claims the opaque domain while
  such a block exists.
- **Digests of instances.** The digest of an instance in the private state after
  an apply equals the digest of the same instance in the shared state after
  `state push` and `state pull`, on Terraform 1.6.6 and 1.17.3 and OpenTofu 1.6.3
  and 1.13.11, with `terraform_data` only.
- **Refresh-only applies.** A refresh-only apply does not carry out `import`
  blocks or deletions (Terraform 1.6.6 and 1.17.3, OpenTofu 1.6.3 and 1.13.11).
  It does write `moved` blocks into the state (Terraform 1.6.6 and 1.17.3,
  OpenTofu 1.13.11), which is why a change that needs the whole state is not
  planned again.
- **Data sources.** A plan and apply limited by `-target` writes the data
  sources that the targets depend on, as read at plan time, and leaves the
  others. A dropped data source leaves the state only without `-target`. A data
  source whose read waits for an apply that fails is gone from the state
  afterwards (Terraform 1.6.6 and 1.17.3, OpenTofu 1.6.3 and 1.13.11).
- **The local backend's serial.** OpenTofu raises the serial by more than one on
  a `state push`. Nothing may rely on "one higher".
- **Reconcile against the emulator.** With the AWS provider 6.75.0 on Terraform
  1.17.3 and OpenTofu 1.13.11, `resource_drift` showed a queue attribute that
  was changed with the AWS CLI, and reconcile brought the state up to date
  without a call that changes the queue.
- **The rules for AWS.** Every type and attribute that the built-in policy
  names exists in the schema of hashicorp/aws 6.75.0. Whether two changes that
  the rules let run together really commute was not observed at the API: it
  rests on how the provider is known to call it.
- **Import IDs with a Region.** With the AWS provider 6.75.0 against moto, on
  OpenTofu 1.13.11: the plan of a create knows `region` of an `aws_s3_bucket`
  (the provider's Region, not "known after apply"); an import by
  `<bucket>@<region>` finds the bucket; an `aws_iam_role`, which has no
  Region, is imported by its name; and an import of a bucket that does not
  exist ends with `Error: Cannot import non-existent remote object`, the text
  that recover takes for "no such object". The other 46 import IDs of the
  built-in rules were compared with the provider's documentation and schema
  only.
- **Reconcile with `-apply` against the emulator.** With the AWS provider
  6.75.0 on Terraform 1.17.3 and OpenTofu 1.13.11: three queues were changed
  with the AWS CLI. One was repaired in the state and the configuration was
  changed to match, and the output that reads it followed; one was put back by
  `reconcile -apply -auto-approve`; one was refused without an approval and
  applied with the digest. Not on real AWS yet.
- **A reader of a changed resource.** Terraform 1.6.6 plans a resource that
  reads a changed one as an update where newer engines plan nothing. Tests must
  not rely on either.

## Not checked

The repeat of planning after a refresh (13.1 step 5) ran with a stand-in for a
provider only. The S3 coordinator's objects per epoch were not tried against a
real store.

Submodules, `-input`, the config file, and the derived coordinator are tested
with `terraform_data` and local git repositories, and S3 for them with an
in-process stand-in only. No engine test uses an `external` data source or a
provider action: their handling is tested on parsed configurations.

Azure and GCP providers and accounts, conditional writes on object stores other
than S3, encrypted OpenTofu state, and states with thousands of instances. On
real AWS: security groups, rollback, and anything beyond the two runs above.
