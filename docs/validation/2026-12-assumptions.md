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
workflow `trial-aws` ([e2e/trial/](../../e2e/trial/README.md)). Three runs so
far, in region ap-northeast-1, with the AWS provider 6.75.0 and Go 1.27.5 on a
GitHub-hosted runner. The jobs took their credentials through OpenID Connect,
with no stored key.

| Date | Engine | Commit | Result |
|---|---|---|---|
| 23 December 2026 | OpenTofu 1.13.13 | 1508009 | every step passed, in eight and a half minutes; the job ended with an error of the cleanup (below) |
| 24 December 2026 | Terraform 1.17.3 | dfb7df8 | every step passed, in nine minutes; the job ended without an error |
| 25 December 2026 | OpenTofu 1.13.13 | 0d65890 | with `E2E_FULL`: every step passed, in 21 minutes (run 51795553416); what it added is under "The fixes of v0.2.1 to v0.2.3 with the AWS provider" |

In the first two runs (the third has these steps as well, and more):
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

## The release v0.2.0

The tag `v0.2.0` on commit 7643d46, 25 December 2026 (run 51711372092), checked
as v0.1.0 was: the six archives pass `sha256sum -c checksums.txt`; the binary
for Linux on amd64 and the one from `go install …@v0.2.0` print
`tfbraid v0.2.0`; the tags `0.2.0`, `0.2`, and `latest` name one image, for
linux/amd64 and linux/arm64; GitHub has an attestation for the archive for
macOS on arm64 and for the image; the notes are `docs/releases/v0.2.0.md`.

**The action pinned to the release** (`verify.yml`, job `action-release`, run
51713239700), called as `yusukensanta/tfbraid@7643d46…` with a Go of its own
set up before it:

- On a Linux runner the action installed the verified binary of v0.2.0, made
  the plan, and left the Go version of the job as it was.
- On a macOS runner, arm64, it installed the verified binary, so
  `gh attestation verify` passed for that archive there, and then stopped:
  `run.sh: line 95: syntax error near unexpected token '&'`. The script ended a
  case branch with `;;&`, which the bash 3.2 of macOS does not have. **The
  action of v0.1.0 and v0.2.0 does not run on macOS.** No job had run the
  action there.

With that fixed, the job `action`, which goes through plan, a refused apply,
apply, land, status, reconcile, and export with the action of the commit under
test, passes on macOS as on Linux (run 51713529464).

## The checks before v0.2.1

25 December 2026, on the code of v0.2.0. Two readers that had not written the
code, as CONTRIBUTING.md asks before a release from now on. What they found
was read again in the code before anything was changed.

**The code, everything from v0.1.0 to v0.2.0.** Looked at: forgetting in the
registry and its two formats, the history, attempts and the export, the
install script of the action, and the IDs of the S3 coordinator; with a run of
six workers and 150 transactions on the stand-in for S3, with and without
faults. No bug that the shipped settings reach. Found:

- The notes on upgrading promised v0.1.0 a day that a coordinator in use for
  longer does not get. Corrected in docs/usage.md and in the notes of v0.2.1.
- A reservation step read the clock twice, for expiry and for forgetting. With
  a time to keep of zero, as tests set it, a lease that ran out in the step was
  forgotten in it and its history said RESERVED. Fixed; a day cannot do it.
- `export` and `status` create a SQLite log that is missing and migrate an
  older one. Both seen with the binaries. Issue 86.
- The lists of attempt outcomes exist four times (issue 87), and the history
  on S3 is listed with every event (issue 88).

Not looked at by this reader: the 82 tests of `internal/tx` that need an
engine were read and not run by it; `e2e/`; a real S3 store.

**The design, docs/DESIGN.md and the ADRs against the code.** Found:

- A retry that paused for longer than its lease was let into APPLYING beside a
  second retry of the same transaction: the step took a status that was already
  there for reached, at any epoch. Shown by a test, fixed. A recover that had
  been overtaken could set the final status in the same way. Fixed.
- `plan` of a pull request with a PARTIAL transaction was blocked by that
  transaction; `recover` ended with 0 for a transaction that it left PARTIAL.
  Fixed, each with a test that failed before.
- Only `TF_CLI_ARGS` and `TF_CLI_ARGS_plan` were checked. Seen with Terraform
  1.6.6, 1.15.9, 1.16.7, 1.17.3 and OpenTofu 1.6.3, 1.11.14, 1.12.13, 1.13.11,
  all alike: `state push` reads `TF_CLI_ARGS_state_push`; `-force` from there
  or from `TF_CLI_ARGS` makes it accept a state with the same serial and
  other content, and one of another lineage; `-lock=false` makes `state push`
  and the apply of a saved plan write under a lock that another process holds;
  `TF_CLI_ARGS_init=-backend-config=path=…` makes a directory without a state
  plan everything as new; `TF_CLI_ARGS_import=-state=…` sends an import to
  another file. The apply of a saved plan ignores `-target`, `-replace`, and
  `-destroy` from the environment. Every such variable is checked now, before
  every command, and `-lock` is refused.
- Ten places where the text no longer said what the code does, among them the
  journal, which is written when the engine reports and not before the action;
  what `land` accepts; and what commands that only read do to a coordinator.
  The text was corrected, and what it now admits has issues: 85 (a base commit
  older than a landed transaction; reasoned from the code, not reproduced), 89
  (a creation whose start is missing from the journal; not reproduced), 90
  (`land` checks neither the merge nor that the apply finished), 86.

Found to hold, by reading, with the tests that cover each named in the report
of the reader: the conflict rule, the one compare-and-swap of a reservation,
forgetting, the order of an apply (reserve, record the writes, APPLYING,
engine, commit), the checks of a commit, writes bound to the epoch in both
stores, the steps of planning again, the keys of layer 1, recover, rollback,
reconcile, and the codes and exit codes of the report against its schema.

Not looked at by this reader: `action/run.sh` and `action.yml` beyond a skim,
docs/usage.md line by line, docs/policy-aws.md rule by rule against the
built-in policy, how the backend and the workspace are derived, the inputs and
Git LFS, the output for Prometheus and the Markdown of reports, `e2e/`, and
`spikes/`. One thing it suspected and did not check: instance keys are
written with Go's `%q` when states are merged, which may differ from the
engines for keys with `${` or `%{` (issue 91). It does: see below.

**A third reader, on `main` after those fixes and before the tag.** Another
session reviewed the merged code and reported three things. Each was read
again in the code here and shown with a test before it was changed:

- Two applies of one pull request at once. The second plans while the first
  applies, waits, and goes on under the transaction of the first when that
  ends PARTIAL, with a plan from before what the first wrote. With OpenTofu
  1.13.11 the second created the resource of the first again and was then
  stopped at the commit with FOREIGN_WRITE, its resources made and not in the
  state. A reservation under the ID of a PARTIAL transaction now names the
  attempt that its plan was made after, and is stale otherwise. The same test
  passes: the second plans again and leaves what the first created.
- The epoch that a process held was read from the registry after its
  reservation, not taken from it. A process that paused in between for longer
  than its lease could take the epoch of a later retry for its own. It is
  taken from the registry that the reservation stored. Shown without an
  engine; the pause itself was not produced.
- The suspicion above. With Terraform 1.6.6 and 1.17.3 and OpenTofu 1.13.11,
  of twenty `for_each` keys, the seven with `${`, `%{`, or a character that
  cannot be printed were created, reported as applied, and missing from the
  shared state. The engines write such keys as HCL quotes them; tfbraid does
  now, and all twenty are in the state.

That reader's comparison with the design was still going on when v0.2.1 was
made.

## The release v0.2.1

25 December 2026, the tag `v0.2.1` on commit a454c18. The first release whose
tag was made by the workflow `tag` and not pushed by hand.

Before the tag: `verify.yml` passed in every job on that commit (run
51733469891), with eight engines, S3, the end-to-end test, the image, and the
action on Linux and macOS.

**The workflow `tag`.**

- Started before `verify.yml` had run on the commit, it refused: "verify.yml
  has not passed on a6c6ef8…" (run 51727474335, on the commit before).
- Started without `publish` when it had passed, it said that everything was
  ready and changed nothing: no tag was there afterwards (run 51734933663).
- Started with `publish`, it made the tag on the commit and started
  `release.yml` at the tag (run 51735013518). There was one release run, of
  the event `workflow_dispatch` at `v0.2.1`: the tag that the workflow made
  started none by itself. In that run the job `fresh` passed, all of
  `verify.yml` ran again, and both publishing jobs ran (run 51735040024).

**What was published**, checked from outside as for the releases before: the
six archives pass `sha256sum -c checksums.txt`; the binary for Linux on amd64
and the one from `go install …@v0.2.1` print `tfbraid v0.2.1`; the image tags
`0.2.1`, `0.2`, and `latest` name one image for linux/amd64 and linux/arm64,
and `0.2.0` still names the image of v0.2.0; GitHub has an attestation for the
archive for Linux on amd64 and for the image; the notes are
`docs/releases/v0.2.1.md`.

**The action pinned to the release**, `yusukensanta/tfbraid@a454c18…` (job
`action-release`, run 51737101317): on a Linux and on a macOS runner it
installed the verified binary of v0.2.1 and made the plan. So an attestation of
a release that was started by the workflow `tag` passes the checks of
`action/install.sh`, which ask for `release.yml` as the signer, the commit,
and `refs/tags/v0.2.1` as the source.

Not checked: the signatures of the attestations other than through the action
on those two runners; the image started from the registry; what
`release/image-tags.sh` does for a release that is not the newest, outside its
test; a second start of `release.yml` at a released tag, which the job `fresh`
is there to refuse.

## The checks before v0.2.2

25 December 2026. After v0.2.1, the two things that its notes named as
reasoned from the code and not reproduced were tried with an engine first, and
both were real.

**A base commit older than a landing** (issue 85). With OpenTofu 1.13.11 and
Terraform 1.6.6, alike: a bare remote, a clone that merges and lands, and a job
checkout that plans with `origin/main` and is not fetched.

- Before the fix: a landed change was undone with result `ok`, COMMITTED, no
  finding, in four of six shapes of change when the second change was applied
  after the landing, and in four of five when its apply had waited. A digest
  approved while the first change was applied and not merged did not help: the
  plan after the wait had the approved digest. Changes without anything in
  common were safe.
- After it: plan, apply, rollback, and reconcile are refused with STALE_BASE in
  every one of those cases, and the state keeps the landed change; with a
  fetch all of them go on as before. A landing in a checkout of the pull
  request, squash-merged, blocks every plan with the next action `ask_human`,
  and each of three ways puts it right: landing again in a checkout of the
  base branch, landing again with `-base`, `recover -forget-base`.
- A coordinator shared with a binary of the registry code of v0.2.1: both work
  until this version lands something; from then on the older one stops with
  "registry format 3 is not supported".

**A creation that the journal lacks** (issue 89). With the same two engines:

- Before the fix: with the events of one address refused and the process dead
  before the commit, recover recorded `not_started`, and the retry created the
  resource a second time. The same after a real kill between the engine's
  report and the write of the event, with a healthy coordinator. The same
  without any crash, when the events were refused and the push was refused:
  recover replaced the `applied` that the apply had recorded. With a natural
  key and an import ID in the policy, recover still did not look.
- Storing one event in SQLite took about 1 ms at the median here; the engine
  had created six objects when the journal had none of twelve events.
- After it: IN_DOUBT in the first three cases, and no retry until a person has
  looked; found by import, and updated and not created by the retry, with a
  natural key.

**Readers.** A review in another session found that the first version of "do
not mark a journal complete when the output was cut" worked only for an engine
that succeeded, because os/exec reports output that was left behind only then;
the output is now read by tfbraid, and the test has an engine that fails. A
reader of the whole difference from v0.2.1 found nothing that had to be fixed
before a release, and five things that were fixed all the same: a landing run
again in an older checkout put an older commit in the record (seen with
OpenTofu: the plan on the old base then passed and set a resource back); a
waited apply that ended refused left its place in the queue (the test fails
eleven times without the change); `not_started` recorded after a cut output; an
import with a cut output taken for "no such object"; a failed fetch before a
landing with a base in the action. About 45 changes to the new code were tried
by that reader against the tests, and all but one were noticed: a refused
`journal_begun` in a rollback has no test.

Not checked: either fix with a real cloud provider, where a second object by
the same natural key is refused; real S3; the fetch in `action/run.sh` on a
runner, which no job reaches, and on bash 3.2; Windows; engines other than the
eight of `verify.yml` for the whole suite and the two above for the
reproductions; what GitHub checks out for a merged pull request when a workflow
names no `ref`.

## The release v0.2.2

25 December 2026, the tag `v0.2.2` on commit 6d39706, made by the workflow
`tag`. Before it: `verify.yml` passed in every job on that commit (run
51753952022), and the workflow without `publish` said that everything was
ready and changed nothing (run 51755286847). With `publish` it made the tag
and started one release run, which passed (runs 51755350226 and 51755376298).

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.2.2` print `tfbraid v0.2.2`; the image tags `0.2.2`, `0.2`,
and `latest` name one image for linux/amd64 and linux/arm64, and `0.2.1` still
names the image of v0.2.1; GitHub has an attestation for the archive for Linux
on amd64 and for the image; the notes are `docs/releases/v0.2.2.md`.

The action pinned to the release (job `action-release`, run 51757584481)
installed the verified binary of v0.2.2 and made the plan, on a Linux and on a
macOS runner. That job gives the action a local branch as its base, so the
fetch of the base branch, which is new in this release, did not run in it.

Not checked: what the lines above leave out, as for v0.2.1; and the list under
"The checks before v0.2.2".

## The checks before v0.2.3

25 December 2026. Again each thing was shown with an engine before it was
changed, with OpenTofu 1.13.11 and Terraform 1.6.6 alike.

**An apply of a pull request that is merged already** (issue 97). Twelve
cases: merged with a merge commit, fast-forwarded, squashed, and rebased, each
never applied, applied and not landed, and applied and landed.

- Before: plan and apply with `-auto-approve` ended `ok` with no finding in
  all twelve, whatever had been applied; with a digest approved before the
  merge, PLAN_CHANGED in all twelve.
- After: `ok` where a transaction of the pull request applied the head; for a
  pull request that was never applied, MERGED_NOT_APPLIED naming the resource,
  the apply blocked and the plan `ok` with a note, with and without a digest;
  `reconcile` then reports the difference and `reconcile -apply` applies it,
  after which the same apply ends `ok`. A pull request that changes nothing of
  the root module, never applied, is `ok` after its merge as before it. Beside
  a transaction of the same pull request that is RESERVED, APPLYING or APPLIED
  the finding says to wait, beside a QUARANTINED one to recover. Beside
  another pull request that is applied and not merged, only the own resource is
  named.
- The first rule tried, "no transaction of the pull request means not
  applied", gave false alarms for a pull request without a resource of the
  root module. The second, "the plan of the base is empty exactly if nothing
  is unapplied", is false while another pull request is applied and not
  merged. What is built sorts what the plan of the base changes by who holds
  it.

**A replacement that stays in doubt** (issue 98). Ten cases: the replacement in
both orders, the process killed before the engine touched the address, after
the old object was destroyed, while the new one was being created, and after
it existed, with and without the events of the address in the journal.

- Before: after `state rm` and `import` of the new object, recover still
  reported IN_DOUBT in six of the ten, and only a release got on.
- After: not in doubt in all ten after the import, and the retry ends
  COMMITTED; without the import, IN_DOUBT as before, with what to look for.
- The rule first proposed, "another digest than before the transaction means
  the new object", was not sound: under `create_before_destroy` the first
  recover itself changed the digest of the old object, by reading it again.
  Recover now writes nothing at an address that it leaves in doubt, and the
  rule holds for a first attempt only.
- A creation with a start and no end is settled by an import in the same way.
  If the retry after that dies too, the address is in doubt again (issue 100).

**The reader of the whole difference from v0.2.2** found one thing that had
to be fixed, and it was: a retried transaction that creates again an object
which was deleted outside since its first attempt, and dies in that creation.
The shared state still had the old entry, recover took it for the object of
the creation, and the next retry created the object once more (seen with
OpenTofu 1.13.11; v0.2.2 reported IN_DOUBT where the start was stored, and had
the same fault for a creation without any event). Recover now lets only an
object that reading again still finds settle anything; the reader's case is a
test and fails without the change. Three smaller things in the check of a
merged head were fixed as well: holders that are no change of another pull
request, or only read, hid an unapplied resource; an apply was told for ever
to wait for a retry that had reserved and died; and the documents said `ok`
for a case with a digest that answers PLAN_CHANGED. Of 26 changes to the two
decisions that the reader tried, the tests without an engine noticed every
one in the decisions themselves and none in how they are wired into plan and
recover; the tests with an engine cover the wiring, except "a record spares
the check of the state", which no test has with a base that is ahead.

Not checked: either with a real provider; a refresh of the state from outside
tfbraid while a transaction is QUARANTINED, which recover takes for the word
of a person; engines other than the two above for these cases; the tests of
`cmd/tfbraid` and `action/run.sh` by that reader. That the history keeps what
the check of a merged head reads from it, the commit position and what a
rollback reverts, was read in the code for both stores and not run on S3.

## The release v0.2.3

25 December 2026, the tag `v0.2.3` on commit 0ca28d4, made by the workflow
`tag`. Before it: `verify.yml` passed in every job on that commit (run
51772384916), and the workflow without `publish` changed nothing (run
51773982594). With `publish` it made the tag and started one release run,
which passed (runs 51774050256 and 51774074785).

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.2.3` print `tfbraid v0.2.3`; the image tags `0.2.3`, `0.2`,
and `latest` name one image for linux/amd64 and linux/arm64, and `0.2.2` still
names the image of v0.2.2; GitHub has an attestation for the archive for Linux
on amd64 and for the image; the notes are `docs/releases/v0.2.3.md`.

The action pinned to the release (job `action-release`, run 51775880252)
installed the verified binary of v0.2.3 and made the plan, on a Linux and on a
macOS runner.

Not checked: what the lines above leave out, as for the releases before; and
the list under "The checks before v0.2.3".

## The fixes of v0.2.1 to v0.2.3 with the AWS provider

25 December 2026, after v0.2.3. Those fixes had been tested with the built-in
`terraform_data` resource only. `e2e/aws.sh` with `E2E_FULL=1` now runs them
with the AWS provider 6.75.0 against moto, and passed with OpenTofu 1.13.11 and
Terraform 1.17.3, on tfbraid at commit c353b97 (v0.2.3 and a change to tests
and documents):

- **Instance keys with `${` and `%{`.** Three topics from `for_each`: every
  instance is in the state, and the report names each as the engine does. With
  v0.2.0 the state has only the plain key.
- **Two applies of one pull request at once.** The second waits, goes on under
  the transaction of the first, plans again, and creates nothing a second
  time. With v0.2.0 it ran its old plan; SNS did not refuse the second create.
- **A job killed while the provider creates.** A provisioner holds the apply
  between the answer of the provider and the record of the engine. Recover
  finds a bucket by its name and imports it, learns that a bucket that was
  never begun does not exist, and leaves a topic (no import ID) and a VPC (no
  natural key) `IN_DOUBT`. After a person has imported the topic, recover takes
  it off the list; with v0.2.2 it stays. After the VPC is deleted and the
  transaction released, a new apply creates what is missing and nothing twice.
- **A pull request merged before it was applied.** `MERGED_NOT_APPLIED` for
  the queue, `reconcile -apply`, and then the same apply has nothing to do.
  With v0.2.2 the first apply ends with 0.
- **A clone that was not fetched.** `STALE_BASE` for plan and apply, nothing
  written or reserved, and the apply after the fetch that the report names.
  With v0.2.1 the plan from the old base would undo the change that had landed.

Each comparison with an older release was run once by hand, with the binaries
of those releases.

Found by these runs: tfbraid reported drift that nobody caused. A queue or a
topic reads back with `tags = {}` where its creation left `null` in the state;
the engine lists that as drift, reconcile reported `STATE_DRIFT` from outside,
and an apply that reads such a resource reported `DRIFT_IN_RANGE` and planned
a second time ([#103](https://github.com/yusukensanta/tfbraid/issues/103)).
The script of that day printed a line `OBSERVED:` there and went on.

**On the real account**, the same day: the workflow `trial-aws` ran the script
of commit 0d65890 with `E2E_FULL` and OpenTofu (run 51795553416, 21 minutes),
with tfbraid as of v0.2.3. Every step passed, the new ones included, without
a change to tfbraid or to the script:
- the three topics with unusual keys, and the two applies of one pull request;
- the job killed while the provider creates: recover found the bucket by its
  name with the role of the trial and imported it, learned that the other
  bucket did not exist, and left the topic `IN_DOUBT`; after the import by
  hand, recover ended PARTIAL for the bucket that was never begun, and the
  apply created it. The VPC is not part of a run there;
- `MERGED_NOT_APPLIED` and `reconcile -apply`; `STALE_BASE` and the apply
  after the fetch.

Real AWS reads the tags back as moto does: the run printed both `OBSERVED:`
lines, `STATE_DRIFT` for `aws_sqs_queue.dead` at the first reconcile and
`DRIFT_IN_RANGE` for `aws_sns_topic.once` in the second of the two applies. So
issue 103 is what a user of the AWS provider sees, not a habit of the emulator.
What the run made was removed at its end: five queues, six topics, four
buckets.

Not checked: the new steps on the real account with Terraform; a reference to
an instance with an unusual key from another change; a creation that began and
whose start is not in the journal, which a shell script cannot force.

## The checks before v0.2.4

25 December 2026. Two changes of behaviour.

**A null that reads back as an empty collection is no drift** (issue 103).
Seen first, as above, with the AWS provider on moto and on the real account.
The entry of the engine for such a queue (`before` with `tags: null`, `after`
with `tags: {}`, action `update`, the full plan a no-op) is kept as a test
file. The rule is tested on it and on made-up values (nested, a real change
beside it, the marks of sensitive and unknown values, what must be refused);
plan, apply, and reconcile are tested with an engine and a stand-in for a
provider that reads an attribute back as an empty object where the state has
null: the plan repeats without a finding; with both kinds at once only the
real change is in `DRIFT_IN_RANGE` and in `STATE_DRIFT`, with the cause
`outside`; reconcile writes all of them to the state; the drift repair rate
counts the real one alone. With the rule switched off, six of these tests
fail. No assertion of an older test changed.

A reader of the change found a fault before the release, and ran it: reconcile
took such an address from its plan, then read the objects a second time for
the repair and wrote what it read. An object that was really changed between
the two reads went into the state as a difference that nobody made, with the
result `ok` and nothing counted, where the code before gave `STATE_DRIFT`.
Reconcile now compares, at each such address, the instance that the state had
with the one that it read and wrote, by the same rule, and what differs
otherwise is drift: reported, attributed, repaired, counted, also when the
object is gone. A plan does the same with its private state around the
refresh of a repeat. Tests run the change and the deletion between the reads,
with a stand-in for a provider; with the comparison switched off they give
`ok` and no finding. Two state files of the AWS provider from before and after
a refresh are test files: they differ in `tags` alone.

The reader's mutations that no test had noticed now each fail a test: the
cause of a difference of the configuration at such an address, an address that
a transaction holds or that is refused at the reservation, a write that stays
`pending` after a repeat, and an address that a later round finds changed.

The reader then took a second look at the fixes and found nothing that stops
the release. The race, run again by the clock, gives `STATE_DRIFT` from
outside in reconcile and names the address in `DRIFT_IN_RANGE` in a plan. A
state with `count`, `for_each` (keys with a quote, `${`, a tab, a letter
outside ASCII), and a module in `for_each`: with one instance changed at a
time, the comparison names exactly that address, in 14 cases. Another
`private`, a mark, and another schema version at the second read are drift;
`dependencies` alone is not. What is committed is what was compared. Left
without a test, by the reader's mutations: that a write at an address found
changed at the second read keeps the label `drift`, and that a run whose
reservation fails while it waits gives up its place. Found and written into
the design as a limit: an instance from before its provider gained an
attribute is drift at its first reading, once.

Skipping the repeat of planning was looked at and not built: with the AWS
provider, an output `aws_sqs_queue.q.tags == null` planned `true -> false`
after the read, so a plan from the state as it was would be another plan.

`E2E_FULL=1 e2e/aws.sh`, which now fails where it printed `OBSERVED:`, passed
against moto with OpenTofu 1.13.11 and Terraform 1.17.3: the first reconcile
finds one resource in another form and no drift, a dry run after it finds
neither, and the second of two applies names no drift. With the fix that the
reader's finding led to, it passed again with OpenTofu 1.13.11.

**The status of an apply that gave up waiting** (issue 104). A test with an
engine for the first apply (ABORTED), for the rollback, and for a retry that
gives up behind another transaction (PARTIAL, under the ID of the transaction
that it continues, the registry unchanged, the attempt recorded as blocked).
From the reader: a run that cannot give up its place in the queue says
WAITING and logs why (a test with a coordinator that refuses it), and a
blocked run is recorded as blocked whatever status another run has given the
transaction meanwhile (a case of the table of outcomes).

Engine suites of `internal/tx` and `cmd/tfbraid` on the final code of each
change: OpenTofu 1.13.11 and Terraform 1.6.6. `verify.yml` on the branch with
both: run 51800632970.

Not checked: the fix of issue 103 on the real account (the run above was
before it); the change between the two reads with a real provider; a retried
rollback that gives up waiting; a run with no place in the queue whose
registry fails as it gives up; a provider that plans a change for null against an empty
collection, which the rule's handling of a difference of the configuration at
such an address is written for and which was not seen; any other difference
of form, such as null against `""`.

## The release v0.2.4

25 December 2026, the tag `v0.2.4` on commit 3c0db60, made by the workflow
`tag`. Before it: `verify.yml` passed in every job on that commit (run
51811601251), and the workflow without `publish` changed nothing (run
51814221143). With `publish` it made the tag and started one release run,
which passed (runs 51814279676 and 51814305587).

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.2.4` print `tfbraid v0.2.4`; the image tags `0.2.4`, `0.2`,
and `latest` name one image for linux/amd64 and linux/arm64, and `0.2.3` still
names the image of v0.2.3; GitHub has an attestation for the archive for Linux
on amd64 and for the image; the notes are `docs/releases/v0.2.4.md`.

Not checked: what the lines above leave out, as for the releases before; and
the list under "The checks before v0.2.4".

## The checks before v0.2.5

25 and 26 December 2026. A security release: an audit of v0.2.4 by a reader
who did not write the code named five things, each with a way to show it. The
notes of the release say what they are.

**Shown first, then fixed.** Each of the five was run on the code of v0.2.4
with OpenTofu 1.13.11 before it was changed: a later commit that changes only
a script, or only the command of a provisioner, applied under the approved
digest, and the changed code ran; an override file with a backend block ended
with the shared state written directly (every form but `override.tf` with
OpenTofu; with Terraform 1.6.6 the forms that it reads); a link named like the
state file left a copy of the state outside; the token of the action was in
the environment of tfbraid for every command; the report and the comment
carried what a failing provisioner printed, and a command's mention and image
as markup.

**Attacked three times after the fixes**, by another reader who was given the
tree and the diff and told to break them, with an engine. What that found, and
what was done:
- the token could still be read by code of the pull request from the
  environment of the parent process: nothing inside one job closes that, so
  the action takes no token by default, and a command of its own posts the
  comment from a workflow that runs no code of the pull request;
- the rule for a commit ID looked at the form alone (a tag named with 64
  digits passed in a repository of SHA-1): what git resolves must now equal
  what was given. A tag of that name, the ID of an annotated tag, a trailing
  space or line break, a replaced commit or tree, and a branch named like the
  ID were then tried: each is refused, or the approved commit runs;
- the directory of a kept state was reached through a link: refused before
  the plan and written through a handle. A link made by a provisioner during
  the apply, and a directory swapped for a link, wrote nothing outside;
- the comment command edited the newest comment of anyone that began with its
  marker: it now takes only a comment of its own author;
- a file name with a line break, a module source with a line separator, and
  a provisioner that prints a line of its own could write lines into the log
  that looked like tfbraid's: names are kept on their line and escaped, and
  what an engine printed stands behind a bar;
- a password with an `@` in it left its tail in the log;
- nine forms of an override file were tried through the static check and the
  check after init, with OpenTofu 1.13.11, Terraform 1.6.6 and 1.17.3: none
  reached another backend;
- no way was found for what an engine printed to reach a report.

Rules that the reader broke in a copy without a test noticing in the first
two rounds, 16 in all, each have a test now that fails with the rule broken.
Three small ones of the last round have none: a comment whose body is null,
the error line of `export`, and the quotes around a file name in the log,
which stays on one line without them.

The last round ended with nothing that stops the release: every attack that
had worked was tried again and failed, and the new parts held.

**The whole flow.** `E2E_FULL=1 e2e/aws.sh` against moto on the final code,
with OpenTofu 1.13.11 and Terraform 1.17.3: every step passed, the apply by
digest and commit among them. Engine suites of `internal/tx`, `cmd/tfbraid`,
and `internal/engine`: OpenTofu 1.13.11 and Terraform 1.6.6. `verify.yml` on
the branch and on the commit of the release, as for every release.

Not checked:
- **The example workflows of docs/usage.md were not run on GitHub.** They were
  written from what is known of GitHub Actions and pass a linter. What they
  rest on is listed there: that a `pull_request` run takes its workflow file
  from the pull request, that `workflow_run` runs the file of the default
  branch and gives the head commit of the pull request, what an environment's
  rules stop, the forms of the subject of a token, that the token of a job
  writes as `github-actions[bot]`, and the inputs of the artifact actions.
- The comment command against GitHub itself: it was run against a stand-in
  for `gh`.
- That part of the digest that covers what init fetched, with a module from a
  registry or an archive: it was tried with a module from a git repository on
  the same machine, and with the providers of the end-to-end test.
- A repository of SHA-256, beyond the rule for the commit ID; git older than
  2.41; macOS and Windows at run time.
- Anything of this on a real cloud account.

## The release v0.2.5

25 December 2026 (22:48 UTC), the tag `v0.2.5` on commit 067a81a, made by the
workflow `tag`. Before it: `verify.yml` passed in every job on the branch (run
51852571960) and on that commit (run 51854691983), and the workflow without
`publish` changed nothing (run 51857122748). With `publish` it made the tag
and started one release run, which passed (runs 51857182194 and 51857208838).

The change was public for about an hour before the release: from the push of
the branch (21:45 UTC), through `verify.yml` on the branch and on the commit,
to the end of the release run.

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.2.5` print `tfbraid v0.2.5`; the image tags `0.2.5`, `0.2`,
and `latest` name one image for linux/amd64 and linux/arm64, and `0.2.4` still
names the image of v0.2.4; GitHub has an attestation for the archive for Linux
on amd64 and for the image; the notes are `docs/releases/v0.2.5.md`.

Not checked: what the lines above leave out, as for the releases before; and
the list under "The checks before v0.2.5".

## The checks before v0.2.6

25 and 26 December 2026. Three changes that were in review when v0.2.5 went
out; each fault was shown with an engine before it was changed.

**A resource that a plan moves** (issue 108). The plan of the engine names
the address from before (`previous_address`) for every action, a no-op
included, alike with OpenTofu 1.13.11, Terraform 1.6.6 and 1.17.3: for a
`moved` block, and for `count` or `for_each` put on a resource or taken off.
On the code of v0.2.5, 11 of 14 kinds of such a change left the shared state
other than the engine's own: `count = 0` left the destroyed object, a move
with an update or a replacement left the object under both addresses, a move
alone left the old address. After the change all 14 agree with the engine.
A reader then compared apply, and recover after a death of the apply, with
the engine alone, on the three engines: into a module and out of one, a
module renamed, `count` on a module, count 2 to none, three instances from
`count` to `for_each`, a chain of moves, a move with a replacement that
creates first, keys that need quoting: no object twice or lost. A swap and a
name used again are refused by the engines themselves.

**An apply whose engine dies** (issue 106). Shown with an engine that is
killed while its process lives: the apply ended PARTIAL, and the journal of
the retry planned the creation again. Now it ends QUARANTINED; three ways
through recover (a person imports, a natural key finds it, the provider says
there is none) end with a retry that creates nothing twice. A cut output, and
a rollback with one, the same. A failed creation and a failed destroy stay
PARTIAL. With OpenTofu 1.13.11 the state of a killed engine lacked an object
that it had reported as created; Terraform 1.6.6 and 1.17.3 had it.

**Recover after a retry that died** (issue 100). The first case of the issue
failed on the code before: `IN_DOUBT` for an address that recover had settled.
Seventeen ways of breaking the new reading of the journal were each noticed
by a test.

**Readers.** Two readers who did not write the changes, two rounds each.
What they found and ran, and what was done:
- a retry's failed creation beside a marked object of an earlier apply, and a
  creation beside an entry that the retry itself had found, passed as settled
  (older than these changes): an object settles a creation only if it is
  another than the attempt found;
- the apply itself recorded as applied an object that its engine's state
  lacked, when the events were lost as well: such a row is in doubt;
- a failed creation in a killed engine was recorded as failed when only a
  delete was under way, shown with a real kill: an engine counts as stopped
  for a change of any kind without an end, a cut output, a signal, or a
  failure without an error of its own;
- a write to a moved object that never began was recorded as applied, and,
  found by the author on the way, a rollback then destroyed and created an
  object that a `moved` block had brought without asking: such a row is
  `not_started`, and a rollback counts the object.
Rules that a reader broke in a copy without a test noticing each have a test
now, with three exceptions: two that differ only if the engine's state is
readable for the commit and unreadable a moment later, and the comparison of
a rollback for a moved row that was not begun.

The last round tried to get around the four witnesses of an engine that was
stopped, on OpenTofu 1.13.11, Terraform 1.6.6 and 1.17.3. Each engine was
frozen at about 310 moments after a failed creation: the errors were never
printed with the state not written. A kill before any start, after the
failure and before the errors, and a kill of the engine itself were told
rightly. Plain failures stayed PARTIAL: a failed creation, a failed destroy,
an update whose postcondition fails, a stale saved plan, a failure beside a
warning. Three ways were found that none of the witnesses shows, each older
than this release and shown with an engine: the engine cannot write its
state (the file made immutable), the process of the provider is killed, and
an interrupt that reaches Terraform twice
([#117](https://github.com/yusukensanta/tfbraid/issues/117)).

**After the rebase onto v0.2.5**: the plan digest of a plan without a move is
the one of v0.2.5; the journal has `journal_begun`, `approval_checked`,
`write_planned` in that order, and every reader of the journal passes over
what it does not know; the new messages name no address.

Engine suites of `internal/tx`, `cmd/tfbraid`, and `internal/engine` on the
final code: OpenTofu 1.13.11 and Terraform 1.6.6. `E2E_FULL=1 e2e/aws.sh`
against moto: OpenTofu 1.13.11 and Terraform 1.17.3.

Not checked: any of this with a real cloud provider, whose objects, unlike
those of the built-in resource, can be gone; a moved resource that was to be
replaced and whose old object is gone; a rollback or a repair of reconcile
whose engine is killed in a creation; the order in which an engine prints its
errors and writes its state, beyond the three versions above; the signal that
ends an engine, through the whole of an apply with a real engine; the S3
coordinator with the new events beyond its unit tests.

## The release v0.2.6

26 December 2026, the tag `v0.2.6` on commit 70d362c, made by the workflow
`tag`. Before it: `verify.yml` passed in every job on the branch (run
51878497495) and on that commit (run 51896564447), and the workflow without
`publish` changed nothing (run 51898124632). With `publish` it made the tag
and started one release run, which passed (runs 51898190603 and 51898215538).

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.2.6` print `tfbraid v0.2.6`; the image tags `0.2.6`, `0.2`,
and `latest` name one image for linux/amd64 and linux/arm64, and `0.2.5` still
names the image of v0.2.5; GitHub has an attestation for the archive for Linux
on amd64 and for the image; the notes are `docs/releases/v0.2.6.md`.

Not checked: what the lines above leave out, as for the releases before; and
the list under "The checks before v0.2.6".

## The checks before v0.2.7

26 December 2026. Each fault was shown before it was changed: those of issues
42, 90, 116, and 117 with the released v0.2.6 or v0.2.5.

**Which state and which repository** (issue 116). With the released binary of
v0.2.6 and OpenTofu 1.13.11, on local states, a commit was applied to a state
of its own choice, or to the right state beside an empty coordinator, in five
ways: the root module as a link to a new directory, as a link to another root
module, as a submodule, and as a directory with the files of a git repository,
with two settings of its work tree. Each apply ended COMMITTED. Two readings of
the finished code found three more that v0.2.6 has as well: a submodule with
the files of a repository beside it, a submodule that an earlier checkout left
in a work directory, and a tag with the name of the base branch. With this
version each is refused before a state is read, and the shared state has the
same bytes as before. git 2.43; no version before 2.38 was run, for which a
test without the option of git stands.

**IDs of objects** (issue 42). A real `random_string`, applied with two pull
requests in conflict: its value was in the JSON report of v0.2.5. With this
version it is in no report, comment, log, or output of `tfbraid show` without
`-object-ids`, and the report and `show` have the same digest. A replacement
whose state could not be written, and then `recover`: the log has no value.

**A failed creation without an object in the state** (issue 117). With a small
provider that the test binary serves, killed, stopped, and told to stop in the
middle of a creation, on OpenTofu 1.13.11 and Terraform 1.6.6 and 1.17.3: one
interrupt reaches the engine once, the engine and its providers end when
tfbraid is killed, and no retry creates a second object. Not run: a real full
disk, macOS beyond the compiler.

**Landing** (issue 90). Merge commit, fast-forward, squash, rebase, a squash
that touches neighbouring lines, a revert, a shallow clone, a deleted branch:
on git repositories made for the tests, not on GitHub.

## The release v0.2.7

26 December 2026, the tag `v0.2.7` on commit 2d019f8, made by the workflow
`tag`. Before it: `verify.yml` passed on that commit in every job (run
51921417913). On the branch one job, OpenTofu 1.13, ran into the ten minutes
that `go test` gives a package (run 51919403786); no test had failed, and the
limit is now 25 minutes. The workflow without `publish` changed nothing (run
51923216672). With `publish` it made the tag and started one release run,
which passed (runs 51923343610 and 51923367754).

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.2.7` print `tfbraid v0.2.7`; the image tags `0.2.7`, `0.2`,
and `latest` name one image for linux/amd64 and linux/arm64, and `0.2.6` still
names the image of v0.2.6; GitHub has an attestation for the archive for Linux
on amd64 and for the image. The release was made with short notes that name no
detail of the security fixes; `docs/releases/v0.2.7.md` has the whole ones
since, and so does the page of the release, by the workflow `notes` (run
51940452117).

Not checked: what the lines above leave out, as for the releases before; and
in the checks before v0.2.7, the steps of `actions/checkout` were done with
git and not on a self-hosted runner, and the last three changes ran with
Terraform only in `verify.yml`.

## The checks before v0.2.8

26 December 2026.

**The history in S3** (issue 88). Requests that list, counted by a stand-in
for the store that answers 1000 keys at a time, for applies of five resources:

| Transactions | Command | Before | With the index |
|---|---|---|---|
| 1000 | `export -since 28d` | 24 LIST, 21,976 keys | 3 LIST, 648 keys |
| 5000 | `export -since 28d` | 112 LIST, 109,976 keys | 3 LIST, 648 keys |
| 5000 | all transactions | 110 LIST, 109,976 keys | 5 LIST, 4,976 keys |

The first command that may write reads and writes one object more for each
transaction. Not measured on a real store.

**Providers that only the state needs** (issue 121). With a small provider that
the test binary serves, on OpenTofu 1.13.11 and Terraform 1.6.6, the provider
tests also on Terraform 1.17.3 and OpenTofu 1.6.3. A change that was applied and
not merged brings a new provider: the plan of another change ended with an error
of the engine before, and goes on now. A provider block that is removed together
with the last resource: the engine destroyed with a provider without settings,
also where `required_providers` kept it installed; now each of these is
refused. Where the settings of a provider come from was compared for 15 layouts
of modules, aliases, and local names on eight versions of the engines, by the
plan that each prints. The provider of the tests ignores its region: that a
destroy hit another region was not shown, only that it ran. No real provider
was tried.

**The name of a provider in the state.** After a change of the alias the plain
engine writes the new name, and tfbraid kept the old one. The two states were
compared; they agree now where the change writes an instance, and not where it
writes none (issue 126).

**The queue.** Random sequences of reservations, steps, and waiting, 3,000 with
120 steps each, against the rule of v0.2.7: never two holders in conflict, no
change for a transaction that holds nothing, and no blocker that the old rule
did not have. After that the rule was made a little stricter, for a retry that
waits behind another one; that part has tests of its own only.

**Readers.** Issue 88 had one reader and issue 121 two, one after the other,
who did not write the code. A last one compared the design, the guide, and the
schemas with everything since v0.2.7. What they found is fixed, or is issue
126 or under "Not done yet" in the notes.

Not checked: a real S3 for the index, `recover` beside a provider without
settings beyond the choice of its version, and the race between base and head
in a plan, which was found by reading and never seen.

## The release v0.2.8

26 December 2026, the tag `v0.2.8` on commit bbd855b, made by the workflow
`tag`. Before it: `verify.yml` passed on that commit in every job (run
51936812872), and `e2e/aws.sh` passed against a local moto with OpenTofu
1.13.11 on the same code. The workflow without `publish` changed nothing (run
51939071050). With `publish` it made the tag and started one release run, which
passed (runs 51939161554 and 51939185406).

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.2.8` print `tfbraid v0.2.8`; the image tags `0.2.8`, `0.2`,
and `latest` name one image for linux/amd64 and linux/arm64, and `0.2.7` still
names the image of v0.2.7; GitHub has an attestation for the archive for Linux
on amd64 and for the image; the notes are `docs/releases/v0.2.8.md`.

Not checked: what the lines above leave out, as for the releases before, and
the list under "The checks before v0.2.8". The last change of the queue ran
with its own tests and those of retries on two engines, and with the others
only in `verify.yml`.

## The checks before v0.3.0

26 December 2026, on the merge of strict mode (issue 23) with everything since
v0.2.8. Two readers who did not write the code.

**The code.** Everything since v0.2.8, the merges of the three features with
their conflicts first. Found:

- *A landing wrote an output made of a pointer of Git LFS into the shared
  state* and said ok, where its clone had no content, and reconcile did not
  repair it. Both readers found it, each by running it. It came with the
  filters of git and was in no release. Now the outputs are left, with a note.
- *A test that failed on both engines* since the rule of "at fault" was made
  narrower. The rule was as the design has it, and the setup of the test was
  not. A filter of test names had missed it; the whole suites had it.

Random sequences of reservations in which strict mode comes and goes, 3,000 with
43,086 grants: never two holders in conflict, and no new shared claim in strict
mode but one that was held. v0.2.8, built from its tag, worked in one log with
this version until the first switch, and stopped at every command after it.

**The design.** The status table, the sections, the guide, and the schemas, by
running the commands of the three features on OpenTofu 1.13.11 with the
built-in resource. Found: the same landing; three passages of the guide that
were wrong or missing for whoever uses Git LFS or upgrades; a statement about
the digest that filters had made false; and lines of the status table that
lagged behind. A second look at the corrections tried to bring the value of a
pointer into the state in other ways: a submodule, odd names, a sparse checkout,
a file that git does not track, a downloaded module, a rollback that is landed,
and `reconcile -apply`. None did, but for a path that the engine computes and
that `lfs.leave` names, which the plan reads as a pointer as well.

**Strict mode with 100 landings** was switched on by real landings in one
repository with the built-in resource: 1 of 101 at fault did not switch, 2 of
102 did. No repository with real traffic has used it.

**What ran.** The readers and `e2e/aws.sh` in full, on OpenTofu 1.13.11 against
a local AWS emulator, had the commit before the corrections (`5e85431`). The
design reader looked at the corrections again. `verify.yml` runs on the commit
that is tagged.

Not checked: a real server of Git LFS, the filters on Windows and macOS, the
workflows of the guide on GitHub, a real S3 or AWS account for what is new, and
another filter than that of Git LFS that did not run in the work tree of a
landing.

## The release v0.3.0

26 December 2026, the tag `v0.3.0` on commit 35c159f, made by the workflow
`tag`. Before it: `verify.yml` passed on that commit in every job (run
51952873952), and the engine tests passed in full with OpenTofu 1.13.11 and
Terraform 1.6.6 on the last change of code. The workflow `tag` refused the
commit while that run was still going (run 51952909717), and without `publish`
changed nothing after it (run 51954740488). With `publish` it made the tag and
started one release run, which passed (runs 51954789847 and 51954847800).

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.3.0` print `tfbraid v0.3.0`; the image tags `0.3.0`, `0.3`,
and `latest` name one image for linux/amd64 and linux/arm64, and `0.2.8` and
`0.2` still name the image of v0.2.8; GitHub has an attestation for the archive
for Linux on amd64 and for the image; the notes are `docs/releases/v0.3.0.md`.

Not checked: what the lines above leave out, as for the releases before, and
the list under "The checks before v0.3.0".

## A cache of the base plan

26 December 2026, for issue 40. `tfbraid plan` with Terraform 1.6.6 and the AWS
provider 6.75.0 against a local AWS emulator, N `aws_ssm_parameter` of which
one changed, the state settled before. "Without" is a prototype that left out
the init, the plan, and the reading of the plan for the base and took them from
a file: the most that any cache could save. Median of three, in seconds. The
reports and the digests of the plans were equal in each pair.

| N | 4 processors | without | 2 processors | without |
|---|---|---|---|---|
| 10 | 18.1 | 16.8 | 21.8 | 18.5 |
| 200 | 18.8 | 17.2 | 24.3 | 20.1 |
| 1000 | 23.8 | 21.8 | 32.2 | 24.5 |

With the built-in resource alone it saved up to 0.4 seconds. The two plans of
the first round run side by side, so leaving one out only gives its processor
time to the other. The base plan does not refresh resources, so with a real
account, where refreshing takes longer, its share should be smaller; that is
reasoned and not measured.

`TF_PLUGIN_CACHE_DIR` saved more, 4 to 6 seconds with N = 200 (23.0 to 18.8 and
29.8 to 24.3), with the provider coming from a local directory.

Not measured: OpenTofu, modules, many data sources, a real account, and a
hosted runner.

## The checks before v0.3.1

26 December 2026, on everything since v0.3.0. Two readers who did not write the
code; a third read the work on issue 126, from which one fix comes.

**The code.** The errors without names of a commit (issue 127), the check of the
form of what is read from a store, and `recover` with another provider. The
reader went through it three times: about 30 commits with hostile names through
the real commands, some 28,000 generated failures of the parsers, errors of S3
from a local server, and a store in which each field in turn had another form.
What was found is fixed, and a test now goes through every text of the registry
and every column of the log by itself. Logs that all eleven released versions
wrote, made with their own binaries, are read as before.

**The design.** The statements that these changes touch, by running the commands
on OpenTofu 1.13.11 with the built-in resource. Found:

- *An object that `recover` imported was in no state*, and the transaction ended
  COMMITTED, where the change gave the resource another provider. It came with
  the fix of the entry that `recover` dropped, and was in no release.
- *The guide did not say* what to do with an entry that stays, nor where the log
  is in GitHub Actions, although a name is now only there.
- *Left*: other settings under the same alias (issue 143).

**What ran.** The suites with an engine in full on OpenTofu 1.13.11 and Terraform
1.6.6, and `e2e/aws.sh` in full on OpenTofu 1.13.11 against a local AWS emulator,
on the commit before the last fix of `recover` (`f54ade0`); after it the tests of
`recover`, rollback, and moves on OpenTofu, and those of the fix on both.
`verify.yml` runs on the commit that is tagged.

Not checked: a real S3 or AWS account, Windows and macOS beyond the unit tests,
and the list under "The checks before v0.3.0".

## The release v0.3.1

26 December 2026, the tag `v0.3.1` on commit 3eeb821, made by the workflow
`tag`. Before it: `verify.yml` passed on that commit in every job (run
51968150570), and the workflow `tag` without `publish` changed nothing (run
51970673976). The release run (51970773507) tested the commit again and stopped
before it published anything: `TestApplyKeepsItsLease` failed with Terraform
1.16. The test gave a lease of 0.3 seconds, and each renewal is a synchronous
write; with renewals 0.33 seconds slower on purpose the test failed with the
same message each time, so it was the time in the test and not the renewal. The
failed job alone was run again on the same commit and passed, and the run
published. The test now waits for renewals and not for a time.

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.3.1` print `tfbraid v0.3.1`; the image tags `0.3.1`, `0.3`,
and `latest` name one image; GitHub has an attestation for the archive for Linux
on amd64 and for the image; the notes are `docs/releases/v0.3.1.md`. What the
check of the form of a store fixes was put into them after the release.

Not checked: what the lines above leave out, and the list under "The checks
before v0.3.1".

## The checks before v0.3.2

26 December 2026, on everything since v0.3.1, which is the work on issue 126.

**The code.** A reader who did not write it went through it three times, with
tests of their own on two to four engines. What was found is fixed:

- *The first time*, 14 points. The largest: which provider a resource has was
  asked of the plan, which does not say it for a provider that a module takes
  from above. It is now resolved from the configuration, and compared in 30
  set-ups with what four engines write into the state.
- *The second time*, override files were not read as the engines read them, so
  that a destroy was let through that has to be refused.
- *The third time*, an edit of an argument that an override file also sets was
  no longer seen as a change. Two changes that belong together went through side
  by side. For an override file that sorts after the ordinary one, all versions
  up to v0.3.1 have this.

The tests of the reader pass on the commit that was merged (`4e3023d`), with
Terraform 1.17.3 and OpenTofu 1.13.11.

**The AWS provider** 6.75.0, against a local AWS emulator, with OpenTofu 1.13.11
and Terraform 1.17.3. An `aws_ssm_parameter` gets another alias and nothing else:

- *An alias for another account* (`assume_role`). v0.3.1 with OpenTofu reports
  `ok` without writes, ends COMMITTED, and the engine wants to create the
  parameter afterwards. The new version shows the creation as `lossy` with a
  note, makes the parameter in the other account, and leaves nothing to do for
  the engine.
- *An alias for another region.* The engine says "No changes" before and after,
  because this version of the provider keeps `region` in the state. tfbraid
  writes nothing, and the state gets the new name.

**What ran.** The suites with an engine in full on OpenTofu 1.13.11 and Terraform
1.6.6, and `e2e/aws.sh` in full on OpenTofu 1.13.11 against the emulator, on
`4e3023d`. `verify.yml` runs on the commit that is tagged.

Not checked: a real AWS account, a change of source with another schema version,
Windows and macOS beyond the unit tests, and the list under "The checks before
v0.3.0".

## The release v0.3.2

26 December 2026, the tag `v0.3.2` on commit 04a7655, made by the workflow
`tag`. Before it: `verify.yml` passed on that commit in every job (run
51978648303), and the workflow `tag` without `publish` changed nothing (run
51980965797). The release run (51981140274) tested the commit again and
published.

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.3.2` print `tfbraid v0.3.2`; the image tags `0.3.2`, `0.3`,
and `latest` name one image; GitHub has an attestation for the archive for Linux
on amd64 and for the image; the notes are `docs/releases/v0.3.2.md`.

Found after the tag, while the work on issue 143 was read, with tests on
OpenTofu 1.13.11 and Terraform 1.6.6: a creation that fails, where the provider
of a resource changed and does not find the old object, takes the entry of that
object out of the state. The notes were given this limit, and the one of issue
152, after the release.

Not checked: what the lines above leave out, and the list under "The checks
before v0.3.2".

## The checks before v0.3.3

26 December 2026, on everything since v0.3.2: provider settings (issue 143),
the AWS policy against the calls of the provider (issue 55), the values of a
plan (issue 155), and the check of an approval on GitHub (part of issue 36).
Each was read by somebody who did not write it, before it was merged.

**Provider settings.** A reader attacked the change twice, with tests of their
own on OpenTofu 1.13.11 and Terraform 1.6.6 and a stand-in for a provider whose
region comes from a file, a local, a variable, a module, or an alias:

- *The first time*, 11 points. The largest: an apply that fails before it has
  created the object in the new place took the entry of the old one out of the
  state, as the engine does by itself. It keeps the entry now.
- *The second time*, 10 of the 11 were closed. New: a file that is named in a list
  or an object of a `.tfvars` file was not followed, and the entry was lost in
  silence. Closed as well.
- The tests of the reader ran again on the commit that was merged (`2ee83fd`):
  all pass but one, which shows the limit of issue 152.

**The AWS policy.** `go run ./e2e/predicted`, AWS provider 6.75.0, moto 5.2.7,
OpenTofu 1.13.11: 826 write calls in 194 applies. Of 191 types with a rule, 155
were created and destroyed, 122 of them updated; 36 could only be attempted, and
four of those sent no write. Every write was predicted but for the 19 lines of
`types.txt`. An earlier state of the change passed with Terraform 1.6.6, too. A
reader took out six parts of rules, and the run failed each time. The reader
also found that the rule for a subscription would have put its endpoint, which
can hold a token, into the report; it was in no release.

Not checked there: real AWS, attributes that the cases do not set, and two
resources of one type in one plan, which can cover for each other.

**The values of a plan.** With `-var-file` for the plan alone, a repeated plan,
recover, and reconcile read with the values of the file, on Terraform 1.6.6 and
OpenTofu 1.13.11; the engine package also on Terraform 1.17.3 and OpenTofu 1.6.3.
How the options are taken apart was compared with the library of the engines in
the versions that they use (go-shellwords 1.0.4, 1.0.12, and 1.0.14), on four
million random texts for each. One difference was found and closed.

**The check of an approval** ran against a stand-in for GitHub only. A reader
found seven points, which are closed.

**What ran.** The suites with an engine in full on OpenTofu 1.13.11 and Terraform
1.6.6, for each change on its own branch, and the tests of the first reader once
more with all changes together. `verify.yml` runs on the commit that is tagged,
with the suites on eight engines, `e2e/aws.sh` in full, and `e2e/predicted`.

Not checked: a real AWS account, Windows and macOS beyond the unit tests, and
the list under "The checks before v0.3.0".

## The release v0.3.3

26 December 2026, the tag `v0.3.3` on commit e3632d8, made by the workflow
`tag`. Before it: `verify.yml` passed on that commit in every job (run
52002479576), and the workflow `tag` without `publish` changed nothing (run
52004880951). The release run (52005052601) tested the commit again and
published.

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.3.3` print `tfbraid v0.3.3`; the image tags `0.3.3`, `0.3`,
and `latest` name one image; GitHub has an attestation for the archive for Linux
on amd64 and for the image; the notes are `docs/releases/v0.3.3.md`. What the
error about an option showed before was put into them after the release.

Not checked: what the lines above leave out, and the list under "The checks
before v0.3.3".

## The checks before v0.4.0

27 December 2026, on everything since v0.3.3: `plan -isolate` (issue 115),
provider settings that change without an apply (issue 152), one object under two
names and what recover takes for the object of a change (issues 157 and 158),
the plugin cache, and references with `resource.` in front. Each was read by
somebody who did not write it, before it was merged.

**`plan -isolate`.** Tests of a reader tried to reach the processes, files, and
variables of the job from a provider and an `external` program. One point was
found and closed before the merge: as root, the code could change the mode of
device files such as `/dev/null` for the whole machine, through the mount and
through the descriptor of stdin. The tests of `-isolate` pass on GitHub's runners
(`ubuntu-latest`) with the setting that usage.md names (run 52020476673), with
eight engines. Without the setting it was not tried there. An isolated apply was tried as a
prototype and left out (13.10).

**Provider settings.** Read three times, with 63 tests of the reader and a
stand-in for a provider, on OpenTofu 1.13.11 and Terraform 1.6.6:

- *Losses*: after the third time, none is left but for what 13.9 names as limits.
- *False alarms*: the third time, a change of a README held the whole state where
  a provider block reads a file by a variable, a workspace, or `pathexpand`, and
  reconcile repaired nothing there. Closed; a week of merges, applies, and drift
  runs through with seven ordinary forms of a provider.
- On the code that was merged, eight cases of those tests fail, and are meant to: seven
  for the limits, and one for a comment inside of a reference in JSON.

**One object, two names.** Of 231,384 pairs of claims that have to meet, none is
missed. `go run ./e2e/predicted`, AWS provider 6.75.0, moto 5.2.7, OpenTofu 1.13.11:
842 write calls, 194 types, nothing unpredicted but for the lines of `types.txt`.

**Recover.** Interrupted creations and replacements of `aws_rds_cluster` and
`aws_docdb_cluster` with the AWS provider against the emulator, with a cluster of
another engine, the right one, the old one, or none under the name, 15 cases. The
reader found two ways, both also in the versions before, by which a retry could destroy an
object of somebody else: what had the name of a deleted object went into the
state, and the advice led there. A third was found while they were closed. A
fourth, in the fix itself, would have dropped a deposed object from the state. All are closed,
and have tests.

**References.** `resource.TYPE.NAME` was not seen as a reference in any version.
Found while issue 152 was read; closed for the footprint and for settings.

**What ran.** The suites with an engine in full on OpenTofu 1.13.11 and Terraform
1.6.6, for each change on its own branch. `verify.yml` runs on the commit that is
tagged, with the suites on eight engines, `e2e/aws.sh` in full, and
`e2e/predicted`.

Not checked: a real AWS account for anything above, provider settings with a real
provider, a repository with a long history, and Windows and macOS beyond the unit
tests.

## The release v0.4.0

27 December 2026, the tag `v0.4.0` on commit 1bb01ee, made by the workflow
`tag`. Before it, `verify.yml` passed on that commit in every job (run
52040494774), but not at once:

- The run on the commit before (52037390500) failed in `predicted`: two attempts
  were ended before the provider had sent a write. Their time began with the
  command, and the runner was slow. It begins with the first request now. That
  the time was the cause is read from the log: the old code passed here, also
  with twice the number of cases at a time.
- In the run on 1bb01ee the job for OpenTofu 1.13 was stopped after its 50 minutes, with
  no log of any step, and without the end that `go test` makes after 45. It
  looks like a runner that was lost, which cannot be shown. The job alone ran
  again on the same commit, and passed in 16 minutes. Here the tests that isolate,
  interrupt, and kill processes ran 5 to 15 times with OpenTofu 1.13.11, as root,
  with none that hung and no growth of memory or processes.

The release run (52048434544) tested the commit once more, in every job, and
published.

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.4.0` print `tfbraid v0.4.0`; the image tags `0.4.0`, `0.4`,
and `latest` name one image; GitHub has an attestation for the archive for Linux
on amd64 and for the image; the notes are `docs/releases/v0.4.0.md`.

Not checked: what the lines above leave out, and the list under "The checks
before v0.4.0".

## The checks before v0.4.1

27 December 2026, on everything since v0.4.0: a later change of a resource whose
provider moved without an apply (issue 162), and credentials of its own for the
engine of an isolated plan (issue 166). Each was read twice by somebody who did
not write it, before it was merged, and once more after what they found was fixed.

**A provider that moved without an apply.** The first reading found two ways to lose
an object without a word, and one false alarm:

- A value outside of the resource block, such as a local that `count` reads, dropped
  an instance, and nobody asked about it.
- A landed change that had added another instance of a resource counted as a reading
  of all of them. So the later change created the object again. The same rule let
  `reconcile` take the entry of a live object out of the state in v0.4.0.
- An empty value that reads back as null counted as drift of the resource that a
  provider gets its settings from.

All are closed, with tests. Of the tests of the reader, four cases still fail, and are
meant to: an entry that is only deposed (two), a `removed` block with `destroy = false`,
and a rollback that has nothing to create (13.1, 13.8).

By hand, with the AWS provider 6.75.0, the state and the coordinator in S3 on moto, on
OpenTofu 1.13.11 and Terraform 1.17.3: a role of another account is merged without an
apply. The next change of the resources stops, and so does one that drops an instance
by a value. A new instance goes on. An apply without the accepted losses stops, and with
them it goes on; the old objects are still there then.

**Credentials of its own.** Tested with a stand-in for S3 that knows who asks, and with
MinIO and moto with real policies: both answer a read that is denied with 403 and
`AccessDenied`. A provider that the plan starts looked for keys in its environment, in
`/proc`, and in files. With `-isolate` alone it read the state, the registry, and the key
of the digests; with credentials of its own it got 403 for all three. The place of a
derived coordinator is the same as before over 400,000 made-up configurations.
Closed after the reading: a secret key that begins with a slash was not looked for in
other variables, and `AWS_PAGER` refused a plan.

**The order in usage.md** (`init` on the base, `plan -base HEAD -head <commit> -isolate`),
with S3 on moto, on the same two engines: a change of a module and a change that adds the
AWS provider are planned, and a change of a file that the backend names is refused. After
that file was changed on the base branch by hand, `land`, `reconcile`, and `apply` go on,
and a `rollback` is planned.

**Design against code.** About 80 statements that the two changes touch, by somebody who
did not write them, mostly by reading. One was wrong in the code: with `init
-backend-config` the credentials of the engine were tried at the state that the backend
block names, and the log called the state refused where the engine could read the real
one. The place that `init` recorded is tried now. A reader of that fix found the same
with an empty `workspace_key_prefix` and with `AWS_S3_ENDPOINT`: the first is tried at
the right place, the second is said not to be tried. Nine others were corrected in the
documents. The two changes work together: where an earlier configuration is asked for a
resource, its engine runs apart and has the credentials of the engine too.

**What ran.** The suites with an engine in full on OpenTofu 1.13.11 and Terraform
1.6.6, with both changes together. The last commit, on which state is tried, came after
that: the packages it touches ran again. `verify.yml` runs on the commit that is tagged.

Not checked: a real AWS account or IAM, the example of usage.md on GitHub, RustFS with
credentials that are refused, `exec` of a kubeconfig against a cluster, and Windows and
macOS beyond the unit tests.

## The release v0.4.1

27 December 2026, the tag `v0.4.1` on commit 8c1d826, made by the workflow
`tag`. Before it, `verify.yml` passed on that commit in all 16 jobs (run
52075710348). A run on the commit before (52074250629) was stopped, because a reader had
found a mistake in the last change by then. The release run (52078681860) tested the
commit once more, in every job, and published.

**What the notes did not say at first.** With `plan -isolate` in v0.4.0, a change could
have a program of its own started by `state pull`, outside of the isolation, through a
file of the repository that the backend names. It was found while issue 166 was built,
and was tried with six engines: Terraform 1.6.6, 1.15.9, and 1.17.3, OpenTofu 1.6.3,
1.11.14, and 1.13.11. A reader who did not write the fix looked for ways past it, twice,
and found none but the limits that 13.10 names. The details went onto the
page of the release once it was out.

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.4.1` print `tfbraid v0.4.1`; the image tags `0.4.1`, `0.4`,
and `latest` name one image; GitHub has an attestation for the archive for Linux
on amd64 and for the image.

Not checked: what the lines above leave out, and the list under "The checks
before v0.4.1".

## The checks before v0.5.0

27 December 2026, on everything since v0.4.1. Each change was read by somebody who did
not write it before it was merged. Then one reader took all of the code since v0.4.1 and
another the documents, and the code was read once more after what they found was fixed.

**Settings of git and an isolated plan.** `plan -isolate` of v0.4.0 and v0.4.1 did not
look at settings of git. Where these come from a file of the checkout, a change could name
a program there that ran outside of the isolation. The first correction was not enough,
and both readers found that independently, by doing it:

- With the root module below the top of the repository, the file was looked for in the
  wrong place, and one that is not there counted as harmless.
- The action ran git itself before tfbraid could refuse.
- The clone of a submodule has settings of its own, and nobody asked for them.

Two more readings found that a search for the names of programs in the other settings (of
AWS, Google, kubectl, and the engine) does not end: there are always more ways to write
one, such as a character by its number, and the engine started what they named. So such a
file of the repository is now taken only if the base has the same. They also found the
variable `GIT_CONFIG`, one more place in which the engine looks for settings, and two
ordinary forms of a clone that were refused without need. A last reading of the comparison
with the base found three more ways past it: a `~` that one reader takes for the home
directory and another for a name, a path with a colon in it, and the backend of a root module
that the base does not have. All are closed, with tests, and the attacks of the first reading
were repeated and stop. What stays: a `~/.gitconfig` that
a repository of one's own tracks, as with dotfiles, is refused as well.

**Who approved.** Seventeen conditions were taken out of the check of an approval, one at
a time, most of them about who pushed. The tests failed each time. What it does on GitHub
is in the next section. Whether a job may ask GitHub who pushed was tried on GitHub: with a
token that has `contents: read` and nothing else, it said so for five pull requests of this
repository (run 52142832054, job `pushes`). A private repository was not tried.

**Design against code.** One reader compared the documents with the code. Every link leads
to a heading that exists, and the numbers of types and rules are right. Some changes that
now hold the whole state were missing from the notes, and the reason to upgrade every job
at once was wrong there. Both are corrected.

**The whole, and not only the difference.** For the first time three readers took the whole
repository: what a user meets, the design with its decisions, and the structure of the code.
They found no contradiction that puts the state or a real object at risk, and three faults,
each shown by doing it:

- A rollback that was continued was planned without the inputs that it had recorded.
- The plan of a rollback did not say that it runs a provisioner.
- A plan did not end where the files behind a backend block were a link to a pipe.

The first two come from steps that are written twice, once for apply and once for rollback.
All three are corrected, with tests that fail without the correction. In the documents, most
faults were sentences that a later change had made wrong. One was more: the example "Apply by
hand" beside "Approve with a comment" leads around the list of those who may approve.
docs/usage.md now says to keep only one of the two. What can wait is
[#217](https://github.com/yusukensanta/tfbraid/issues/217).

**What ran before the tag.** All tests without an engine, on the last state of the code. With
OpenTofu 1.13.11: the packages of the command, the engine, and the discovery as a whole, and
of the transactions all of it once and what was touched last again. The same for the
transactions with Terraform 1.6.6. `verify.yml` runs all of it with eight engines, and a
release is not tagged without it.

**Known, and left as it is:** `status` without git installed fails with a coordinator in
Google Cloud Storage if the file with the credentials lies untracked in a checkout. It
says so and answers nothing wrong.

**Not looked at** by the two readers: the clients of the stores as a whole, which had
readers of their own, races, macOS, and a real cloud. The coordinators in Google Cloud
Storage and Azure Blob Storage were tried with emulators alone. The readers of the whole did
not read the SQLite coordinator, the registry, and most of the packages for the engine and
for the keys of objects, which had readers when they were written.

## The release v0.5.0

27 December 2026, the tag `v0.5.0` on commit 185f220, made by the workflow
`tag`. Before it, `verify.yml` passed on that commit in all 20 jobs (run
52146258142). The release run (52149619077) tested the commit once more, in every
job, and published. It is the first release that was made with its version as the
title; the workflow `notes` gave the ones before it theirs on the same day.

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.5.0` print `tfbraid v0.5.0`; the image tags `0.5.0`, `0.5`,
and `latest` name one image, and `0.4.1` names the one it did; GitHub has an
attestation for the archive for Linux on amd64 and for the image; the page has the
text of docs/releases/v0.5.0.md.

Not checked: what the lines above leave out, and what "The checks before v0.5.0"
names as not checked.

## The example workflows on GitHub

27 December 2026. The examples of docs/usage.md were written before v0.2.5 and not run
("The checks before v0.2.5"). Since then trials ran in this repository. This is what their
runs show, read from the logs and the API, and what they do not. "Documentation" is what
GitHub writes and no run here showed. All runs were without a cloud, but for `trial-aws`.

| Example | Ran as |
|---|---|
| Plan | `trial-approval-plan` 52078895173, `trial-merge-plan` 52105708168 |
| Comment and apply | `trial-approval` 52078939339, with `self-approval` |
| Merge and land in the same run | `trial-merge` 52105844146 (squash), 52105844804 (rebase), 52105857722 and 52105861791 (merge commit); the landing without an environment |
| Approve with a comment | `trial-approval-comment` 52139063161, for pull request 190, with `self-approval`: applied with the digest of the comment, `COMMITTED`. Refused: a commit that is not the last (52139031051), a digest that is not that of the last plan (52139227818), and the approved run started again (its second attempt). [ADR 0011](../adr/0011-approval-by-comment.md#what-the-trial-showed) has what else it showed |
| Apply by hand | `trial-apply` 52118423483, for pull request 208: started by hand and approved with the same account, applied with the digest that was given, and `COMMITTED` in its comment |
| Land, on a push | `trial-land` 52117995154 (merge commit), 52118012214 (squash), 52118030535 (rebase), and 52117944836, a push without a pull request; without an environment |
| Land, by hand | not run |
| Reconcile, on a schedule and with `apply-base` | not run; `command: reconcile` ran after each landing of `trial-land`, and runs in `verify.yml` (52109640510) |
| One job with a token, `isolate-credentials`, `accept-loss` | not run. `isolate` runs in `verify.yml`, in another workflow than the example |

| What the examples rest on | Shown by |
|---|---|
| `pull_request` runs the workflow file of the pull request | 52078262100: it ran a file that the default branch got five minutes later. 52114827077 ran one that `main` never had. That the file can also raise its permissions: documentation |
| `workflow_run` runs the file of the default branch | every run of `trial-approval` is counted to the commit of `main`. The plan above ended while that file was in the pull request only, and started nothing |
| `workflow_run.head_sha` is the head of the pull request, and `head_sha` of the report | the job `record` of 52078939339; its apply got a digest, which `command: comment` gives only if the two are equal |
| `workflow_run.pull_requests` | one entry for a pull request of this repository, in five runs. For a fork, and for one commit in two pull requests: not shown |
| the inputs of the two artifact actions, with `actions: read` | the job `comment` of 52105844146 took the artifact of 52105708168. That it fails without the permission: not shown |
| the pinned commits are the versions beside them | the job `pins` of `verify.yml`, new with this record: 52114823929, job 161145896955, asked for the tags of the four that docs/usage.md and `action.yml` pin (the other jobs of that run were cancelled) |
| outputs of a failed step | `verify.yml` 52109640510: `blocked 3 failure`, and the report of a failed step read by a later one. 52114827077: a plan failed, the upload after it had both files, and the next job read them. The report has the result `error` and no `head_sha`. How `command: comment` posts such a report on GitHub: not shown |
| the subject of a token | with an environment: 51433355729 printed the form with IDs, and 51795553416 took both roles with it. For `pull_request`: 52114827077 printed `repo:<owner>@<owner ID>/<repo>@<repo ID>:pull_request`. On `workflow_run`, and the form without IDs: documentation |
| an environment for the default branch alone stops another branch | 52117335047: a push to another branch, whose job names `approval-trial`. GitHub ended the job without a step: "Branch "trial-environment" is not allowed to deploy to approval-trial due to environment protection rules." |
| "Prevent self-review" | documentation; off in the trial |
| `commits/{sha}/pulls` after a merge | asked afterwards, with the token of a person: a merge commit (f21a9bd), a squash (4036548), and a rebase (2b62b67) each give their pull request with `merged_at`. With the token of a job that has `pull-requests: read`, 11 to 22 seconds after the merge: the first step of the three runs of `trial-land` found 205, 206, and 207. For a push that no pull request made it found none, and every later step was skipped. That it fails without the permission, or is as quick in a large repository: not shown |
| the token of a job writes as `github-actions[bot]` | all comments of the trials; one was replaced in place (pull request 191) |
| `workflow_dispatch` runs the file of the branch it is started on | 52109640510 had a job that `main` did not have yet |
| a comment by the token of a job starts no workflow | 15 such comments while `trial-approval-comment` was on `main`, and no run of it. Later four comments of a person made one run each |
| an edited comment starts nothing with `types: [created]` | comment 8125222467, edited 19 seconds after it was written: no second run |

Corrected from this: the form of the subject, which docs/usage.md gave without the IDs;
which examples ran; and that `ubuntu-latest`, Ubuntu 26.04 by then, does not let programs
make user namespaces either (`kernel.apparmor_restrict_unprivileged_userns = 1` in
52114827077).

Run 52114827077 was of a temporary workflow in pull request 201, which was closed and not
merged. Its plan was meant to fail, so the run is red. It printed the claims of a token for
an audience that does not exist, and had no secret and no right to write.

**What the runs of `trial-land` say, and what they do not.** Every step was green. For
`land` and `reconcile` that means exit code 0, since the action fails the step on every other
one of these two commands. The log also has the transaction that the apply before made. That
the transaction became LANDED, and what reconcile counted, stands in the summary of each job
alone, which the API does not give and which was not read for this record. The same steps, run
on a machine with OpenTofu 1.13.11 and a local repository, ended LANDED, with three instances
checked and none that differs, for all three ways to merge. Because of this gap the action now
says in its log how each command ended; the runs were with v0.4.1, which does not.

The job `check` of `trial-apply` refused, each time with its own message, and all other jobs
were skipped: a number with a text (52118057139), a branch for the commit (52118083190), a
digest without `sha256:` (52118117450), a pull request that does not exist (52118263166), one
that is closed (52118290760), and a commit that is not the last (52118326048).

The approved apply (52118423483) began 84 minutes after its plan, and `main` had moved in
between. The change planned to the same digest, and was applied.

**What stays open of issue 114, and why.**

| Open | Why |
|---|---|
| Reconcile as a workflow, on a schedule and with `apply-base`; land by hand | no trial of them was made. Their commands ran, but not these files |
| the environment of the landing | `trial-land` ran on another branch than `main`, which such an environment refuses |
| approve with a comment: somebody who is not on the list, a fork, an app, a comment that is edited before the check, the line to copy, and the rule of its environment | a second account, or a comment by a tool as the owner; the rest was not done or could not be read |
| one job with a token; the examples for `isolate`, `isolate-credentials`, and `accept-loss` | no trial was made |
| any of the examples with a cloud role | every trial of an example was without one. `trial-aws` took roles, in a workflow that is no example |
| one commit in two pull requests; a draft, and one that becomes ready; the comment on a plan that failed | they can be tried here, and were left out |
| "Prevent self-review"; an approval by a second person; `pull_requests` for a fork | they need a second account |
| that a file on `pull_request` can raise its permissions, that a step fails without a permission it needs, the subject without IDs and on `workflow_run` | documentation only |
| a private repository, where the action cannot fetch without the token of the checkout, and where the plan of GitHub decides which rules an environment has | this repository is public |

**The workflows of these trials are removed.** 28 December 2026, issue 230. The trials
ended, and the files went on running: `trial-approval-comment` started for every comment
in the repository, and `trial-merge` had a job that may write contents. They were last
in the repository at commit `f583977ebbfd397c519005ff6bbf7ce0c949ad8e`, and
`git show f583977ebbfd397c519005ff6bbf7ce0c949ad8e:<path>` prints each as it was.

| Removed | What it was |
|---|---|
| `.github/workflows/trial-approval-plan.yml` | the plan of a pull request that changes `e2e/approval` |
| `.github/workflows/trial-approval.yml` | the comment, the approval of an environment, and the apply |
| `.github/workflows/trial-approval-comment.yml` | the apply after a comment that approves |
| `.github/workflows/trial-merge-plan.yml` | the plan of a pull request to a branch of the trial |
| `.github/workflows/trial-merge.yml` | the same as `trial-approval`, with the merge and the landing after it |
| `.github/workflows/trial-land.yml` | the landing on a push to the branch `trial-land` |
| `.github/workflows/trial-apply.yml` | the apply by hand |
| `.tfbraid/approvers.json` | the list of approvers that `trial-approval-comment` asked for: the owner of the repository |

The list went with them because nothing else read it. `command: approval` reads the list
of the repository that it runs in, through the API, and the tests of it make their own.

With the files went the tests that were of them alone: of their permissions and
triggers, of the jobs `record`, of the branches that `trial-merge` took, and that the list
was one that the command takes. A test also compared each workflow with its example in
docs/usage.md, and the checks of what a job may and of what is applied were made on the
workflow. Those checks are now made on the examples themselves, as the page has them:
`action/workflow_test.go`, `action/comment_workflow_test.go`, `action/hand_test.go`, and
`TestMergeIsAJobOfItsOwn`. In place of the comparison with a workflow that ran, each
example is compared with a copy of it in `action/testdata/examples`, so that no step, input,
or condition of an example changes without a change of the tests. So nothing in the repository runs an example any more, and the
runs above are what shows that they work, for the versions that they ran with.

What stays: `trial-aws`, which only a person starts and approves; and the directories `e2e/approval`, `e2e/approval-comment`, `e2e/land`, and
`e2e/merge`, with the record of each trial and the root module that it planned. The
environments and the branches of the trials on GitHub are not in the repository, and the
maintainer removes them.

## The merge after a comment on GitHub

31 December 2026, the trial of [issue 223](https://github.com/yusukensanta/tfbraid/issues/223):
a comment that approves the apply and the merge, and the landing in the same run. Until
then this was tested with a stand-in for GitHub only. This is what its runs show, read from
the logs of the jobs and the API, and what they do not. It was without a cloud and without a
secret, with OpenTofu, and in this repository, which is public.

**What was set up.** Three workflows on `main` at commit 21cf550
([pull request 274](https://github.com/yusukensanta/tfbraid/pull/274)), and
`.tfbraid/approvers.json` with the owner of the repository as the only approver:

| Workflow | What it was |
|---|---|
| `trial-comment-plan` | the example "Plan", for pull requests to the branch `trial-comment-base` that change `e2e/merge` |
| `trial-comment-post` | the comment with the plan, with `approval-comment: "true"` and `merge-method: squash` |
| `trial-comment-merge` | the example "Approve the merge with the comment", on `issue_comment`: the jobs `approval`, `apply`, `applied`, `merge`, and `land`, and two of the trial alone: `pause`, which waited three minutes before the merge for one pull request, and `record`, which printed what GitHub said and changed nothing |

The action was pinned to commit 01bed5b, whose `action/` and `action.yml` are those of
21cf550. What differed from the example: the base was `trial-comment-base` and never `main`;
the coordinator and the state were files that each job handed to the next; and
`self-approval: "true"` stood in the three steps that check, since one account pushed, opened
the pull requests, and commented, in the browser. The job `record` asked once more without
it. The owner made the environments `trial-comment-apply` and `trial-comment-land` before the
first comment. The job `record` of every run printed their rules, each time the same: `main`
is the only branch that may deploy, the only protection rule is `branch_policy`, and there
are no required reviewers.

The pull requests, all to `trial-comment-base`:
[275](https://github.com/yusukensanta/tfbraid/pull/275) (case A, one commit),
[276](https://github.com/yusukensanta/tfbraid/pull/276) (case B, two commits),
[277](https://github.com/yusukensanta/tfbraid/pull/277) (case C, first try), and
[279](https://github.com/yusukensanta/tfbraid/pull/279) (case C, second try).

**The comment with the plan.** Runs
[52876532926](https://github.com/yusukensanta/tfbraid/actions/runs/52876532926),
[52876553840](https://github.com/yusukensanta/tfbraid/actions/runs/52876553840),
[52876580503](https://github.com/yusukensanta/tfbraid/actions/runs/52876580503), and
[52908017431](https://github.com/yusukensanta/tfbraid/actions/runs/52908017431) of
`trial-comment-post`. Each comment has both lines in its first part, each in a block of its
own: first the line that approves the apply and the merge, which ends in `and merge with
method squash`, and then the line for the apply alone. Every line below was copied from
there.

| Case | Run of `trial-comment-merge` | What was written | What happened |
|---|---|---|---|
| A | none | the line of the merge, as a comment of `github-actions[bot]`, which `trial-comment-post` wrote on pull request 275 | no run started. The workflow has seven runs in all, one for each of the seven comments that a person wrote |
| A | [52903560525](https://github.com/yusukensanta/tfbraid/actions/runs/52903560525) | an ordinary comment | every job skipped |
| A | [52904157724](https://github.com/yusukensanta/tfbraid/actions/runs/52904157724) | the line of the merge with `rebase` in place of `squash` | the job `approval` failed with `method`: "the comment approves a merge with the method rebase, and this workflow merges with squash: nothing is applied or merged on an approval of another method". No other job ran but `record` |
| A | [52904197846](https://github.com/yusukensanta/tfbraid/actions/runs/52904197846) | the line of the merge with ` please` after it | `approval` failed with `form`: "the comment is not an approval". No other job ran but `record` |
| A | [52904220513](https://github.com/yusukensanta/tfbraid/actions/runs/52904220513) | the line of the apply alone | `approval`, `apply`, and `applied` succeeded, and the comment on the pull request says `tfbraid apply: ok`. `pause`, `merge`, and `land` were skipped. The pull request stayed open, and `trial-comment-base` stayed at 21cf550 |
| B | [52904403090](https://github.com/yusukensanta/tfbraid/actions/runs/52904403090), first attempt | the line of the merge | every job succeeded. The pull request was merged by `github-actions[bot]` as commit 0434cb9, and the landing ended `ok`, with the transaction `LANDED` |
| B | the same run, second attempt: "Re-run this job" on `merge` | nothing | `merge` succeeded in 9 seconds: it found the merge, said "pull request 276 is merged at the applied commit …, as commit 0434cb9…", and asked for none. `land` ran again and ended `ok` with the same transaction, `LANDED`. `trial-comment-base` got no commit from it |
| C | [52910171304](https://github.com/yusukensanta/tfbraid/actions/runs/52910171304), first attempt | the line of the merge on pull request 279, and ` x` added to it by an edit while `pause` waited | `approval`, `apply`, and `applied` succeeded. `merge` failed with `approval`: "the approval by the comment that started this run does not stand when this job asks GitHub about it again (`edited` of command approval)", after the error of the check, "the comment was edited since it was written, and only a comment as it was written is an approval: write a new one". `land` was skipped, the pull request stayed open, and a comment of `github-actions[bot]` said that the change is applied and the pull request is not merged yet |
| C | the same run, second attempt: "Re-run failed jobs" | nothing | `merge` failed with `again`: "this run was started again, and a second attempt only finds a merge that is there". `land` was skipped. The comment of the first attempt was replaced in place by one with this reason |

**What the squash was.** Pull request 276 had two commits. The commit of the merge has one
parent, and the base branch got one commit: `commits: 2`,
`the_commit_of_the_merge.parents: 1`, `commits_that_the_base_branch_got: 1` in the job
`record`. `main` was at 21cf550 before and after every run.

**The times of case B,** in UTC. The comment was written at 04:52:26. `approval` ran from
04:52:47 to 04:52:55, `apply` from 04:53:13 to 04:54:12, `applied` from 04:54:20 to
04:54:28, `merge` from 04:54:44 to 04:55:02, and `land` from 04:55:10 to 04:56:03. So the
pull request was merged two and a half minutes after the comment, and landed a minute
later. The build of the action from source is in the time of `apply` and `land`, since the
pinned commit has no release.

**Deployments.** GitHub has four for `trial-comment-apply`, one for each run whose job
`apply` started, and three for `trial-comment-land`, one for each start of `land`. All
name `main`. No refusal in the job `approval` made one.

**Without `self-approval`.** The step of `record` that asks as `command: approval` does by
default was refused in every run, and only once for the reason that the input is there for:

| Run | Refused with |
|---|---|
| A, the apply alone | `self`: "the approver started a plan of this commit: someone else has to approve" |
| A, `rebase`, and A, ` please` | `method` and `form`, as the job `approval` |
| B, first attempt, and the first try of C | `no-plan`: "GitHub has no plan of commit … for this pull request". The pull request was merged by then. The check takes the runs of the plan that name the pull request, and after the merge GitHub lists the run of that plan with no pull request (asked afterwards for the plan of 276) |
| C, first attempt | `edited` |
| the two second attempts | `again` |

So a refusal with `self` is shown for the line of the apply alone. For the line of the
merge, the check without `self-approval` was only asked after the merge or the edit, and
refused for those reasons first.

**The four points that [ADR 0011](../adr/0011-approval-by-comment.md#tried-on-github)
named as not tried.**

| Open | What the runs show |
|---|---|
| that the event of a job late in the run still has the comment | it has. `record`, the last job of the run, read the comment from its event as the line of the apply and the merge with `squash`, four minutes after the comment in the first attempt of B and 56 minutes after it in the second. In case C the event still had the line as it was written, after the edit: the event is not what tells that a comment changed, and the question to GitHub is. The job `merge` takes the comment from its event as well, and merged |
| that the token of a job with `contents: write` and `actions: read` gets every answer of the check | it did. The log of the job `merge` names its permissions as `Actions: read`, `Contents: write`, `Metadata: read`, and `PullRequests: write`. With that token the check passed ("… approved commit … for pull request 276"), the pull request was merged, and in case C the refusal and the comment about it were written |
| that the environment of the landing admits a run on `issue_comment` | it did. `land` names `trial-comment-land`, whose only branch is `main`, and ran in a run on `issue_comment`, whose ref is `refs/heads/main`. So did `apply` with `trial-comment-apply`. A pull request for another branch than the default one changes nothing in that: the ref of the run is the default branch |
| how long the check takes before a merge | in B, the command started at 04:54:46, said that the approval stands at 04:54:52, and GitHub has the merge at 04:54:56: about 10 seconds. The step took 14 seconds, with what the command asks after the merge. In the first try of C: 05:19:17, 05:19:21, and 05:19:25, so about 8 seconds, and 11 for the step. The refusal of C came 2 seconds after the start of the command, and the second attempt of B found the merge in 3. These are a repository with few runs and a branch with one push, where every list is one page |

**The first try of case C came too late, and is no result for the case.** In run
[52907007002](https://github.com/yusukensanta/tfbraid/actions/runs/52907007002), for pull
request 277, `pause` waited from 05:16:04 to 05:19:08 and the job `merge` began at
05:19:15. GitHub has the comment as it was written: its times of creation and of the last
change are the same, in the job `record` and when asked afterwards. So no edit came before
the merge, the approval stood, and the pull request was merged into `trial-comment-base` as
commit 45195a3 and landed. That is what the example does with a comment that nobody
changed, and it harmed nothing. The case was done again with pull request 279.

**Not shown:**

- A private repository, where the plan of GitHub decides which rules an environment has,
  and GitHub Enterprise Server.
- A merge by a comment with the methods `merge` and `rebase`. The methods ran in the trial
  of ADR 0010, after the approval of an environment.
- A base branch with rules, or with a required review. `trial-comment-base` had none.
- Required reviewers on the two environments, which this way of approving does not use.
- An approval by somebody else than who pushed, so without `self-approval`; somebody who is
  not on the list; a fork; a comment through an app. They need a second account or a tool
  that writes as the owner.
- `job` as the refusal without `self-approval`, and `self` for the line of the merge: see
  the table above.
- Two comments that approve at the same time, and a comment for the apply alone while a
  run for the merge is on its way.
- A comment that is deleted before the merge, and an edit after the check has read the
  comment for the second time.
- A stop of a job by the runner: no job was cancelled, and none ran out of time.
- A merge that GitHub refuses or holds back after the check passed, and a second attempt
  after a first that failed for another reason than the approval.
- The bash 3.2 of macOS: every job ran on `ubuntu-latest`.
- A cloud role, Terraform, and a coordinator in a store: the coordinator was a file, which
  only a trial with nothing to lose may hand from job to job.
- How long the check takes where the lists are long.

One more thing was seen, beside the questions. "Re-run this job" on `merge` left the
artifacts of the first attempt in place: `land` of the second attempt downloaded
`trial-applied` of the first. "Re-run all jobs" had taken them out of the list in the
trial of ADR 0011.

**The workflows of this trial are removed,** as those of the earlier trials were, and for
the same reason: `trial-comment-merge` started for every comment in the repository, and
had a job that may write contents. They were last in the repository at commit
`21cf550eeb9e7e96f694a352cc8d1e64cf61bce9`, and
`git show 21cf550eeb9e7e96f694a352cc8d1e64cf61bce9:<path>` prints each as it was.

| Removed | What it was |
|---|---|
| `.github/workflows/trial-comment-plan.yml` | the plan of a pull request to the branch `trial-comment-base` |
| `.github/workflows/trial-comment-post.yml` | the comment with the plan and the two lines; for pull request 275 also the line of the merge as a comment of the job |
| `.github/workflows/trial-comment-merge.yml` | the approval by a comment, the apply, the merge, and the landing, with the jobs `pause` and `record` |
| `.tfbraid/approvers.json` | the list of approvers that the trial asked for: the owner of the repository |

Nothing else in the repository read them. The example that they ran is checked as before,
on the page and against its copy in `action/testdata/examples`. The branches
`trial-comment-base`, `trial-comment-a`, `trial-comment-b`, `trial-comment-c`, and
`trial-comment-c2`, the two environments, and the open pull requests 275 and 279 are not
in the repository, and the maintainer removes them.

## The checks before v0.6.0

31 December 2026, on `main` at commit 21cf550, and for the code on the difference between
commit 6b1620b and that commit. A round before it read commit 6b1620b: it found 16 places where documents contradicted
each other or the code, of which five were corrected before the release, in pull request
268, and no vulnerability above low. This round had three readers, each alone: one for the
code, one for the design, and one for vulnerabilities. What the merge after a comment does
on GitHub is in the section above.

**Verification.** `verify.yml` with all engines ran on the last commit of the pull
request that brought this section (the pull request names the run), and runs again on
the commit that is tagged: that run is named in the section of the release, as for
v0.5.0. No release is tagged without it.

**The code.** Nothing to correct before the tag.

- The merge after a comment was stopped 400 times, at moments chosen at random. After a
  stop that the script handled, nothing was merged, and no file and no process was left.
- 34 conditions were changed or taken out, one at a time. The tests failed for 30, and one change
  was not a clean test of its line. Three that survived are held by tests now: every step of the action has to have the inputs
  that the table of the inputs gives to its command, and an approver that no login can be
  is not taken.
- A merge that was stopped while the log of its step was closed wrote no outputs. It
  writes the outputs first now.
- Not run: the scripts on bash 3.2, other than by the job of CI on macOS. The tests of
  `internal/tx` took 1666 seconds beside other suites on the same machine.

**Design against code.** The reader found no place where the code of the merge after a
comment differs from docs/DESIGN.md, ADR 0010 and 0011, `action.yml`, and the page on
GitHub Actions. Six corrections of documents came from it:

- In the notes of the release: the order of its points, two links, an input that "was
  ignored", and the correction for a runner without `sha256sum`, which was not named.
- The page on upgrading.
- DESIGN 3.7, on `MERGED_NOT_APPLIED`.
- The descriptions in `action.yml`.

Two questions went to the owner, and both are left for v0.7.0: a wrong input of
`command: merge` ends the step without a word for the refusal
([#256](https://github.com/yusukensanta/tfbraid/issues/256)); and `command: merge` takes a
run on `workflow_dispatch`, where `command: approval` refuses one (with
[#271](https://github.com/yusukensanta/tfbraid/issues/271)).

**Vulnerabilities.** None that is critical, high, or medium.

- Low, and in code that no release had: where the pull request is merged already, the
  merge after a comment asks nothing about the comment. The page and the notes say so, and
  [#278](https://github.com/yusukensanta/tfbraid/issues/278) is to change it.
- 30 comments were made to get past the reading of the line. Only the exact line passes.
- No `run:` of the new example has `${{ }}` in it.
- On 21cf550 the job `vulnerabilities` of CI, which runs govulncheck, succeeded (run
  52876306958), and so did the workflow `codeql` (run 52876306975). Dependabot has no open
  alert.
- Not readable from where the check ran: the alerts of code scanning and of secret
  scanning, and the settings of the environments. govulncheck could not reach its database
  from there, so its answer is that of the job of CI alone.

**Not looked at:** what the lines above leave out; all that "The merge after a comment on
GitHub" names as not shown; and a real cloud.

## The release v0.6.0

31 December 2026, the tag `v0.6.0` on commit 8c36165, made by the workflow
`tag` (run 52919586994), after its run without publishing said that everything was
ready (run 52919525915). Before it, `verify.yml` passed on that commit in all 20
jobs (run 52915951543). The release run (52919613346) tested the commit once more,
in every job, and published.

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.6.0` print `tfbraid v0.6.0`; the image tags `0.6.0`, `0.6`,
and `latest` name one image, and `0.5.0` names another; GitHub has an
attestation for the archive for Linux on amd64 and for the image; the page has the
version as its title and the text of docs/releases/v0.6.0.md, and it is the latest
release.

Not checked: what the lines above leave out, and what "The checks before v0.6.0"
names as not checked. Whether the tag `0.5.0` of the image names the image that it
named before was not compared: the digest of that day was not kept.

## The checks before v0.7.0

31 December 2026, on `main` at commit c06bac8, and for the code on the difference between
commit 8c36165 (v0.6.0) and that commit. Three readers, each alone and none of whom wrote
the code: one for the code, one for the design and for the repository as a whole, as
before every minor release, and one for vulnerabilities. Before that, the coordinator in
Postgres had a reader of its own, on its branch: the swap was found sound, and seven other
points were closed before its merge, among them files that a service names, who owns the
tables that a plan makes, and the proof of the server on a loopback address.

**Verification.** `verify.yml` with all engines ran on the last commit of every pull
request that changed code (each names its run), and runs again on the commit that is
tagged: that run is named in the section of the release. No release is tagged without it.

**The code.** No finding touches the order reserve, verify, apply, reconcile. Corrected
before the tag:

- Settings of AWS were read in another way than the SDK reads them, in quotes, in lines
  that continue a value, and in comments. tfbraid reads them as the SDK does now, and a
  test compares the two readings on 21,840 files.
- The tests of `internal/tx` did not compile for Windows, so the tests of paths with a
  drive were built nowhere. They compile, and `ci.yml` type-checks code and tests for
  Windows and macOS. No test runs there.
- Three lines that no test noticed have one: the time of a wait in a report of reconcile,
  `types_without_rule` in the reports of reconcile and rollback, and no time for a
  transaction that moved on since the finding.
- The read of the lease at the end of an apply had no bound. It has 30 seconds.
- The reader changed or took out conditions in the new code, one at a time: the tests
  failed for the two refusals as findings, for no wait behind a QUARANTINED transaction,
  for the conditions of `not_before` but the one above, and for the comparison of the
  files of Postgres with the repository.
- Not run by this reader: any test with an engine, and the coordinator in Postgres
  against a server.

**Design against code, and the repository as a whole.** The order verify, then
reconcile, is as it was, and nothing weakens either. Eight places where a document or a
help text differed from the code were corrected in pull request 297: two pages that
still said there are no built-in rules for Google Cloud and Azure, three entries of the
page on upgrading, a sentence of README.ja.md, what `SETTINGS_IN_REPOSITORY` says about
the coordinator, and the help of `-isolate-credentials`. Left as it is: the message for
a time that cannot be read names other examples than the help of `-wait`.

What is not alike in every command, and stays so in v0.7.0:

- A file with credentials that is of the repository is a finding for AWS and a plain
  error for GCS, Azure, and Postgres.
- A `-head` whose name is not clear is a plain error, where a `-base` is a finding.
- `land` and `recover` end with a plain error for the two refusals that are findings in
  plan, apply, rollback, and reconcile.
- `apply`, `rollback`, and `reconcile -apply` answer a missing approval in three ways
  ([#257](https://github.com/yusukensanta/tfbraid/issues/257)).
- `-lease` is an option of `apply` alone.
- The forms of a coordinator are listed in five places, and a wait gets its time at
  five.

Ten questions of design went to the owner in one list, with the options and a
recommendation. Among them: whether the rules for Google Cloud and Azure are on from the
start, with no block rate measured; and whether a plan step of the action fails for the
two refusals whatever `fail-on-blocked` says.

**Vulnerabilities.** None that is critical or high.

- Corrected before the tag: a command of `credential_process` is refused, while another
  commit than the base is checked out, where it names something of the checkout or
  cannot be read; and the reading of settings named above under the code.
- That correction had a reader of its own, who tried to get past it with an engine,
  300,000 files of settings made at random, and 4,000 commands. Found and corrected
  before the tag: settings that the backend block names outside of the repository were
  not read; `NAME+=value` was not taken for an assignment; only the program was looked
  for in `PATH`; and a profile or a role with the name of a tool, such as `terraform`,
  was refused. Found sound: the reading as the SDK has it, the split into words against
  `sh` and `bash`, and links, `/proc`, and `PATH` on the way into the checkout. What the
  check does not follow is in docs/usage/settings.md: the names of programs are lists,
  and a program outside of the checkout does with its arguments what it will. Not run
  by this reader: Windows, macOS, and a whole command of tfbraid.
- Corrected before the tag, low: a time of a store in the last second of the year 9999
  left a command without its JSON report; the released binaries were built from a cache;
  and the read without a bound named above.
- Looked at and found sound: the address and the files of Postgres, TLS, and what an
  isolated engine is given; the jobs of the release, their permissions, and how the
  archives and the image are handed from the jobs that build to the job that publishes;
  the new jobs of `verify.yml`; `types_without_rule` in a comment; and that no answer of
  a store makes a command wait without end.
- On c06bac8 the job `vulnerabilities` of CI, which runs govulncheck, succeeded, and so
  did both analyses of CodeQL. Dependabot has no open alert. The Go release of `go.mod`
  is the newest of its line, and pgx is at the version that has the corrections of its
  advisories.
- Not readable from where the check ran: the databases of advisories, so the actions that
  the workflows pin, the packages of the image, and the images of the tests were compared
  with no list; the alerts of code scanning; and a scan for secrets on the merge commit
  itself, which ran on the last commit of the pull request with the same tree.

**Not looked at:** what the lines above leave out; the rules for Google Cloud and Azure
one by one, beyond a sample; the coordinator in Postgres on a managed service, behind a
pooler, or through a failover; Windows other than by the compiler; and a real cloud.

## The commit with the state in a gcs or an azurerm backend

```bash
STORAGE_EMULATOR_HOST=127.0.0.1:4443 spikes/assumptions/backends.sh tofu gcs
AZURITE_BLOB=https://127.0.0.1:10000 AZURITE_CERT=cert.pem AZURITE_ACCOUNTS=account1:<key> \
  spikes/assumptions/backends.sh tofu azurerm
```

31 December 2026, for issue 46. The commit pulls the state, merges, and pushes
with the serial one higher, and is right only if of several pushes from one
snapshot the backend accepts one (A6). `check.sh` asks that of the `local`
backend. This script asks it of `gcs` and `azurerm`, **with emulators and on no
account of Google Cloud or Azure**: fake-gcs-server 1.56.1 and Azurite 3.38.0,
each one process on the machine of the test, with everything in memory. The
head of the script says how they are started.

Nine checks for each backend, under seven names, with `terraform_data` only and with
`-lock-timeout=5m`, as tfbraid pushes:

| Id | Check |
|---|---|
| pull | `state pull` gives what an apply wrote |
| A6a | the first push from a snapshot is accepted |
| A6b | the second push from the same snapshot is refused, and the state is that of the first |
| A6c | a push with the serial that the state has, and other content, is refused |
| A6d | a push after a new merge is accepted, and the state has both writes |
| A6e | of six pushes at the same time from one snapshot, one is accepted; five rounds |
| A6f | after each round, the state is that of the push that was accepted |

All 18 pass on all eight engines: Terraform 1.6.6, 1.15.9, 1.16.7, 1.17.3 and
OpenTofu 1.6.3, 1.11.14, 1.12.13, 1.13.11, linux/amd64, on one machine. No
check failed, so no backend is refused or handled in another way.

- **What decides.** The engine compares the serials itself, while it holds the
  lock of the backend: an object `default.tflock` in `gcs`, created on the
  condition that there is none, and a lease on the blob in `azurerm`. With the
  script changed to push with `-lock=false`, A6e and A6f failed: two of six
  pushes were accepted in `gcs` with OpenTofu 1.13.11 and Terraform 1.17.3,
  and up to three in `azurerm` with Terraform 1.17.3, so that one push that
  was accepted was written over by another. (`azurerm` with OpenTofu 1.13.11
  passed three rounds without the lock; that is chance.) So the checks see a
  backend whose lock does not hold, and what they show of these two is that
  the lock of the emulator holds.
- **How the engine reaches the emulators.** `gcs`: the engine reads
  `STORAGE_EMULATOR_HOST`, and wants a token before it asks, so it gets a
  made-up one, which the emulator does not read. fake-gcs-server must be
  started with `-public-host` set to its own address: without it, it answers
  a read of an object by its path with 404, and the engine takes that for a
  state that is not there. `azurerm`: we know no setting of the backend for
  the address of the blob service; the engine asks
  `https://<account>.blob.core.windows.net`. The script gives the engine a
  proxy (`spikes/assumptions/tunnel`) that leads from that name to Azurite and
  refuses every other, and the certificate of Azurite, which is made for that
  name, as the only one that the engine trusts. The engine signs with the key
  of the account (`ARM_ACCESS_KEY`), which is made for the run. So the engine
  runs as it does against Azure, with the address and the trust changed
  outside of it.
- **Nothing left the machine.** The script takes addresses of loopback only,
  takes the credentials of Google Cloud and Azure out of the environment, and
  sends what is not for the emulator to a proxy that refuses it: for `gcs`
  one that does not exist, for `azurerm` the one above, which refused nothing
  in these runs.
- **tfbraid itself, by hand.** With OpenTofu 1.13.11 and Terraform 1.17.3, the
  state in each of the two backends on the same emulators, and the coordinator
  in SQLite: two changes of two `terraform_data` resources were planned and
  applied at the same time with `tfbraid apply -digest`. Both ended COMMITTED,
  and the state had both writes. Not scripted.

Not checked, and an emulator cannot show it:

- **The services.** Whether Google Cloud Storage and Azure Blob Storage keep
  the condition and the lease under load, between regions or replicas, with
  requests that are throttled, or with an answer that is lost: an emulator can
  accept what the service refuses, and refuse what it accepts. This is the
  doubt that the notes on moto have, and it holds here in the same way.
  fake-gcs-server checks the condition for an upload, which is how the lock is
  taken, and not for the delete that gives it back.
- **Credentials and settings of a real account.** A service account or
  Workload Identity for `gcs`; Entra ID, a managed identity, OIDC, or a SAS
  token for `azurerm` (only a key of the account was used); `encryption_key`
  and `kms_encryption_key` of `gcs`; `snapshot` and `use_azuread_auth` of
  `azurerm`; another cloud than the public one; a workspace other than
  `default`.
- **Failures.** A push whose engine is killed while it holds the lock, a lock
  that someone removes with `force-unlock`, and a lease that is broken.
- **In CI.** The job `backends` of `verify.yml` runs the script on the eight
  engines, with Azurite from its image. It has not run on GitHub yet: the runs
  above were on one machine, with Azurite 3.38.0 from npm and no container.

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

Azure and GCP providers and accounts: the `gcs` and `azurerm` backends of the
state were tried with emulators only ("The commit with the state in a gcs or an
azurerm backend" above says what that leaves open), and any other backend than
`local`, `s3`, and these two was not tried at all. Conditional writes on object
stores other than S3, encrypted OpenTofu state, and states with thousands of
instances. On
real AWS: security groups, rollback, and anything beyond the two runs above.

## The release v0.7.0

31 December 2026, the tag `v0.7.0` on commit d9a6cd0, made by the workflow
`tag` (run 53054523877), after its run without publishing said that everything was
ready (run 53054448218). Before it, `verify.yml` passed on that commit in all 29
jobs (run 53051102198). The release run (53054539435) tested the commit once more,
in every job, and published. It was the first release by the jobs as they are
since this version: `binaries` and `image` build with permission to read only, and
the job `publish`, which runs for a tag alone, writes the release. All four ended
with success.

Checked from outside, as for the releases before: the six archives pass
`sha256sum -c checksums.txt`; the binary for Linux on amd64 and the one from
`go install …@v0.7.0` print `tfbraid v0.7.0`; the image tags `0.7.0`, `0.7`,
and `latest` name one image (`sha256:e321140f…`), and `0.6.0` names another
(`sha256:8906a1e7…`); GitHub has an attestation for the archive for Linux on
amd64 and for the image; the page has the version as its title and the text of
docs/releases/v0.7.0.md, and it is the latest release.

Not checked: what the lines above leave out, and what "The checks before v0.7.0"
names as not checked.

## The advisories

Two advisories are published. GHSA-whwm-f6c7-578g (low, 2026-12-31) is about v0.5.0 and older and is
corrected in v0.6.0. GHSA-34x5-546x-m66x (moderate, 2027-01-01) is about v0.6.0 and older and is corrected
in v0.7.0: a `credential_process` of AWS, and files that the settings of AWS name, could be taken from a
pull request. Its conditions were tried with the released binaries of v0.5.0, v0.6.0, and v0.7.0 before it
was published; a first draft named a condition that v0.6.0 refused already, and was corrected. What it
names as remaining in v0.7.0 — a job that checks out a pull request for another event than `pull_request`
has `HEAD` as its base — is in docs/usage/settings.md and is not corrected. The notes of v0.6.0 and v0.7.0
link the advisories.
