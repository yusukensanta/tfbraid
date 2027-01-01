# tfbraid Design Doc

## Status of the implementation

This document describes the design, and not all of it is built. As of December
2026, with [ROADMAP.md](../ROADMAP.md) as the list of what comes next:

| Part | Sections | Status |
|---|---|---|
| Footprint from plan difference and HCL symbols | 3.1, 13.1 | Built, with the repeat when a refresh changes what the plans read (13.1 step 5); that repeat is tested with a stand-in for a provider only. A null value that reads back as an empty collection repeats the plan and is not called drift (seen with the AWS provider, on an emulator and on a real account). The base plan is not cached, on purpose. A change that both plans show alike, with values not known yet, stays in the transaction when the pull request can have changed them. A resource that the change gives another provider alias is read through the new provider, which no plan of an engine does. A change of the settings of a provider is told apart from drift and holds the whole state, also where it comes only through a local, a variable, a module argument, or a file of the repository; not seen are what a data source finds, a file by an absolute path into the work tree, and credentials. A resource that is not found, and that may be where its provider looked before a change that was merged without an apply, stops the plan until the loss is accepted. All that is tested with a stand-in for a provider, and the stop with the AWS provider on an emulator as well. Not followed: the `depends_on` of a module call |
| Reservation, fairness, leases, approval by digest | 13.2 | Built. The digest covers what the plan writes, the tree of the head commit, what the filters of git made of its files, what init fetched for it, and the losses that were accepted; an apply with a digest takes the head only as the full ID of a commit. Merging the pull request is a job of the action and not of the binary (13.7, "Merging"); it was tried on GitHub without a cloud, and not with a merge queue, on Enterprise Server, or with the token of an app. An approval comes from the reviewers of an environment or from a comment, checked by the action (13.10, ADR 0009 and 0011); both were tried on GitHub without a cloud and with one account. Not built: `apply_on: merge`. A plan refuses a base commit that is older than a landing (`STALE_BASE`, 13.1): `land` records the commit of the base branch, in format 3 of the registry. `land` asks git whether that commit has the change, and refuses if it certainly has not. Not built: a fetch inside tfbraid. A plan or apply of a head that the base has already asks the log and then the plan of the base, and answers `MERGED_NOT_APPLIED` where the state lacks what the base branch says (13.1). Strict mode needs format 4 of the registry |
| Coordinator | 13.6 | SQLite, S3, GCS, Azure Blob, and Postgres are built. A coordinator is for one state: the lineage is compared. Commands that only read leave it as it is. The three in object storage keep an index of the history. GCS and Azure Blob were tried with emulators only. Postgres was tried with PostgreSQL 16 and 18 on one machine, and with no managed service, no pooler, and no failover; its address has no place for a password, and its connection is always checked TLS, but to a loopback address ([ADR 0016](adr/0016-a-coordinator-in-postgres.md)). `coordinator: auto` does not derive it from a `pg` backend |
| Private workspace, journal, commit, landing | 3.4, 13.7 | Built. An object that a plan moves, by a `moved` block or by `count` or `for_each` put on or taken off, is committed under both addresses, a move alone too; a landing whose outputs read a resource with a pending move stops with an error of the engine (`-skip-outputs`). A checkout is refused before init for a name that a private workspace makes itself, for an override file that sets a backend, for a root module behind a link or in a submodule, for one that git takes for a repository of its own, and for a change of the backend block; the backend is checked after init. `land` asks git whether the base branch has the change, and refuses a transaction that is PARTIAL. Built, with submodules, files marked export-ignore, and `-input` for files outside git. Data source instances that a plan read again are copied at commit, and so is the name of the provider where a change gives a resource another one. Where the plan creates an object in place of one that was not found, and the creation fails, the state keeps the old entry. The paths of the inputs are remembered for a retry and for recover. Providers that only the state needs are installed for a plan, and a change is refused that would destroy with a provider whose settings are gone. The filters of git are applied, Git LFS among them; a pointer whose content is not there is refused, but for what `lfs.leave` of the base branch names, and outputs are not settled in a work tree that has one |
| Recover | 13.7 | Built. It records who ran it. The GitHub Action runs it for one transaction, in a run started by hand or through the API (`command: recover`, 13.11); `-release`, `-state`, `-show`, and `-forget-base` are for a person at a machine. An entry stays, with a note, where the object was not found and the change gives its provider other settings or another alias, or where that cannot be told, and where an earlier change that was merged without an apply may have moved the object: settings are followed through locals, variables, module calls, and files of the repository, and not through credentials or the environment. Another object with the same ID in the new place is not taken for the old one. A created object is imported by the journalled ID or by the `import_id` of its type; a create without a recorded end is looked for if the type has a natural key and an import ID, and is IN_DOUBT otherwise. It records how each write went. A refused push keeps no state on disk unless `-keep-state` or `keep_state` names a place; with one, `recover -state` commits what the apply wrote from the kept file. An object that is found by a name that types share is compared with the change (`import_check`), such as the engine of a cluster. What the attempt deleted, with a recorded end, stays out of the state whatever has its name since, but for the built-in provider. The built-in rules for AWS name import IDs for 64 types, from the provider's documentation; two were tried, against an emulator. A planned creation without an event counts as not begun only if the journal of the attempt is marked complete (`journal_begun`, `journal_complete`); otherwise it is looked for by its natural key, or is IN_DOUBT. Recover never replaces a recorded outcome by a weaker one. A creation or a replacement whose creation has no recorded end is settled when the state has its object, and that object is another one than the attempt itself found there: an attempt records in the journal what it is about to write and what the state had (`write_planned`), so a retry has a "before" of its own. What is open is read from the last attempt and from what no recover has settled (`journal_settled`). An apply whose engine ended with a creation that has no end, could not write its state, or lost a provider, whose output was cut, or in which a creation failed after an interrupt, is left to recover (QUARANTINED) and not ended PARTIAL. An object that the change moves is read and committed under both addresses, and a replacement of a moved object is compared with the digest of that object in the journal. Recover writes nothing at an address that it leaves in doubt while the object there still exists, nor at one that a change gave another provider alias where that provider finds nothing. Not built: a digest of what identifies an object; a way to tell recover that a person looked and found nothing, short of `recover -release`. Not tested: a moved replacement whose old object is gone |
| Reports and exit codes | 13.11 | Built for `plan`, `apply`, `land`, `status`, `recover`, `reconcile`, `rollback`, `mode`; `status -actor` and `-pr` list transactions that have ended, too; `show` prints the whole record of a transaction, with a schema of its own. The comment of a plan without writes that holds the whole state says so; not built: moves in the JSON report. A report holds nothing that an engine printed, and a plan report has the command of its apply. `export` prints numbers and no report |
| Real IDs, shared-resource classes, policy file | 3.3 layer 1, 13.4, 13.5 | Layer 1 is built. A write of a type without a rule also claims the type as a whole, for strict mode, and the report and the comment of a plan name these types. A write claims its object by `id` and `arn`, the parents and domains that the policy names, and its natural key. A name and an ARN give one key where the rule has an `arn_name`, for functions, KMS keys, ECS clusters, secrets, database instances, and S3 buckets. The policy is the built-in one, with rules for 201 AWS types ([policy-aws.md](policy-aws.md)) for 36 types of Google Cloud ([policy-gcp.md](policy-gcp.md)), and for 58 types of Azure ([policy-azure.md](policy-azure.md)). Those for Google Cloud are checked against the schema of the provider and against plans that the provider itself made without an engine, and against no project. Those for Azure are checked against the schema and against plans that an engine made with the released provider, and against no subscription. `e2e/predicted` compares the calls of the AWS provider with the keys, against an emulator, before every release; its `types.txt` has the exceptions. `.tfbraid/policy.yaml` of the base commit goes over the built-in one. Changes that run provisioners or read `external` data sources exclude each other. A rule can say that its type is another name for a type (`same_as`); a value that is unknown because the plan replaces its source needs no key; a conflict on a real object names the addresses behind it; and a plan notes a rule that does not fit the objects of its type. Not built: account and region in the scope of a key, `before_identity`, keys for what a plan reads, a run for Google Cloud or for Azure that compares the calls of the provider with the keys, the names of an object of Google Cloud read as one, the name and the ID of an object of Azure read as one (13.4) |
| Proxy: observe reads, guard writes | 3.3 layers 2 and 3, 13.5 | Observing is built and experimental (`proxy: observe`), for S3, IAM, EC2, and STS of AWS: tried by hand against an emulator, not in CI and not against AWS. Guarding writes is built and experimental (`proxy: observe-writes` reports, `proxy: enforce` also refuses), for the calls of S3, IAM, and EC2 that the proxy knows in full: `enforce` is not a complete guard, any other write call is sent on and counted, and nothing of it was tried against AWS. `tx_api_calls` is not written |
| Rollback | 3.5, 13.8 | Built: `tfbraid rollback` undoes a transaction as a transaction of its own, with a revert commit or the base branch as it is, refuses when later transactions depend on it (DEPENDENT_TX) or a write cannot be undone (NOT_REVERSIBLE; lossy writes need `-accept-loss`), takes over a transaction that still holds, and compares the result with the digests from before. A change of a provider alias is undone, too, also where it wrote nothing. A write that can meet another object than the state has, because the provider has other settings or another alias, is refused until it is accepted by its address. Tested with the built-in resource and a stand-in for a provider only. A repair that applied the base branch counts as a dependent and cannot be rolled back itself. The GitHub Action runs it for one transaction, in a run started by hand or through the API, and applies it by the digest of its plan only (`command: rollback`, 13.11); `-accept-loss` and `-auto-approve` are for a person at a machine, and so is the push of the revert commit, unless the workflow is given a job of its own for it; the action lands a rollback by its ID (`command: land` with `tx`, 13.11), and refuses a landing that the clone cannot check (`land -checked`, 13.7): a rollback of a merged change lands from the action only where the revert commit was pushed to a branch of origin, and otherwise at a machine. The workflow that lands a rollback and the job that pushes have not run on GitHub. Not built: dependents by real object, undoing side effects |
| Reconciliation, metrics, strict mode | 3.6, 13.9 | `reconcile` is built: it brings the state up to date with reality without a cloud write, settles the outputs that follow, reports where the configuration differs, names the likely cause by the digests of the log and else by position, and records a verification with the counts that the rates need. A state that has a null value where the provider reads an empty collection is brought up to date and counted apart, as no drift and with no cause. After a merge without an apply that gave a provider other settings, it reads with the earlier ones as well, and keeps and reports what is still there or cannot be looked for, until a person says `-accept-loss`; a squash of such a change with other commits before it can leave entries kept (13.9). `reconcile -apply` applies the base branch where the configuration differs, as a transaction with approval. The three rates of 13.9 are computed from the log by `tfbraid export`, which also counts the differences that the runs of reconcile put down to `outside`, for each run and in sum; no rate and no switch uses that number. Strict mode is built: `reconcile` switches it on when the drift repair rate passes the threshold, and a person switches it off with `tfbraid mode aggressive`. Not built: opening a repair pull request |
| `.tfbraid/config.yaml`, `export` | 13.11 | The file is built for `engine`, `coordinator` (a URL, or `auto` from the backend block, one for each workspace), `inputs`, `keep_state`, `lfs`, `mode`, and `allow_untested_engine`, read from the base commit. `apply_on: merge` and the proxy are refused in it until they are built. `export` is built, as JSON and for Prometheus, with the differences from outside that reconcile found |
| Log tables `tx_writes`, `tx_api_calls`, `verifications`, `attempts` | 13.3 | Every coordinator stores all but `tx_api_calls`. An apply writes `tx_writes`, with digests before and after, recover completes them, and they are bound to the epoch of the transaction. Reconcile writes `verifications`, with what the drift repair rate is computed from. The journal says with which inputs an attempt ran, by path. Every apply and rollback leaves one row in `attempts` when it ends (SQLite schema version 5). `tx_api_calls` needs the proxy. Transactions leave the registry a day after they end, and the history keeps them |

What that means for the guarantees of 3.8: G1 and G2 hold as built. G3 holds as
far as footprints are complete. Two changes to one real object under different
addresses are found where the policy names the relation, as it does for two
rules of one security group; what the policy does not name, and the limits of
13.5, remain. G4 holds through the list of what a transaction writes, which
is stored before its apply begins; the journal adds how far each write got.
Where a journal is not known to be complete, a creation without a start in it
is looked for or left to a person, and is not taken for one that was not begun
(13.3, and the limits in 13.7). G5 holds for the state against
reality once `reconcile` has run; differences of the configuration are
reported, and repaired by `reconcile -apply` with an approval.

## 1. Background and Problem

Terraform assumes a single state file and serial execution. A state lock prevents
concurrent applies, and a saved plan becomes stale as soon as another change lands.
This was acceptable when humans opened a few pull requests per day. It becomes the
bottleneck when AI agents edit different resources in the same state in parallel:
changes are logically independent, yet delivery is fully serialized, and waiting
time grows with queue length.

Existing TACOS tools (Atlantis, HCP Terraform, Spacelift, env0, Digger) automate
serialization safely. None of them enable parallel plan/apply against one state.
State splitting helps, but granularity is limited by module boundaries and remote
state coupling.

## 2. Goals and Non-Goals

Goals:
- Parallel plan/apply for changes whose impact ranges do not overlap.
- Eventual consistency of state, guaranteed by merge plus reconciliation.
- Rollback per transaction.
- No extra declaration burden: the tf file diff is the declaration.

Non-goals:
- Replacing Terraform or its providers.
- Guaranteeing safety for changes that touch shared resources without blocking.
- Supporting every provider feature from day one.

## 3. Design

Claims marked **[Ax]** are Terraform/OpenTofu behaviours checked by
`spikes/assumptions/check.sh`; see [validation/2026-12-assumptions.md](validation/2026-12-assumptions.md).

### 3.0 Overview

A change is a transaction. tfbraid runs unmodified Terraform or OpenTofu in a
private workspace, so the global state lock is never held while planning or
applying. Correctness comes from deciding who may write what *before* the apply
starts, not from checking afterwards: a cloud API call cannot be aborted.

| Step | What happens | Shared resource touched |
|---|---|---|
| 1. Snapshot | Read log position, base commit, then state | read only |
| 2. Discover | Diff two cached-state plans to find the change's footprint | none |
| 3. Verify | Scoped refresh plan; derive real resource IDs; apply policy | none |
| 4. Reserve | Register the whole footprint atomically, or wait | log (compare-and-swap) |
| 5. Apply | Apply the saved plan in the private workspace, journal each resource | cloud APIs |
| 6. Commit | Merge written instances into the shared state | state lock, for one push |
| 7. Land | Once the PR is merged, settle outputs and release the reservation | log, state |

Steps 1–3 run on every PR push and reserve nothing, so an abandoned PR never
blocks anyone. Steps 4–6 run on apply. The merge between 6 and 7 is a person's, or
that of a job which runs no code of the change (13.7, "Merging").

### 3.1 Impact range from diff
The diff between base and head is the only declaration. Two sources read it:
- **Plan difference (authoritative for resources).** Plan base and head against
  the same state snapshot with `-refresh=false`. Changes in the head plan that
  are not in the base plan belong to this PR **[A3]**. This needs no HCL
  evaluator of our own and sees through modules, `for_each`, and non-tf inputs
  such as `file()` **[A4]**. Where both plans leave a value open until the
  apply, they cannot show whose change it is, and the HCL diff decides (13.1).
- **HCL diff (authoritative for symbols).** Changed variables, locals, module
  calls, files, and resource blocks. A new reader of a local that another PR is changing is
  invisible to the plan difference but conflicts all the same **[A10]**.

Details: 13.1.

### 3.2 Virtual state plan
The virtual state is the latest committed state plus the reservations of
in-flight transactions. A reservation says *that* an instance is changing, not
*to what*: values such as new IDs do not exist until the apply finishes. A
change that reads an in-flight write therefore waits for it and re-plans; it
does not plan against guessed values. Refresh covers only the impact range.

### 3.3 Dry-run verification
Terraform sends no write calls while planning, so writes cannot be observed
before apply. Verification has three layers (13.5):
1. **Predict**, before reserving: derive the real resource IDs, parent objects,
   and natural names each planned change will touch. Required; blocks.
2. **Observe reads**, during plan, through an optional proxy. Only the plan
   with refresh of the head (13.1 step 3) goes through it, also where `apply`,
   `rollback`, and the repair of `reconcile` plan. Not observed: the plans of
   base and head without refresh, which read every data source of the state, so
   that a change would wait for whoever writes any of them; `init`, which
   fetches what no plan depends on; the engine on the shared state, which only
   reads the state; the refresh that brings the private state up to date, which
   reads what the plan with refresh has read; `show`; and the apply.
3. **Guard writes**, during apply, through an optional proxy that sees each call
   before it is forwarded and can refuse one on an ID reserved by someone else.

One setting, `proxy`, chooses the layers that use a proxy (13.11). Each value
includes the one before it: `observe` is layer 2, `observe-writes` adds layer 3,
and `enforce` adds that layer 3 refuses. By a decision of the owner of
2027-01-01, which replaces "`observe` covers plan and apply", an apply behind a
new proxy is a greater risk than a plan behind it, so it is chosen apart.

### 3.4 Partial apply and state merge
Apply runs the saved, targeted plan in a workspace with its own copy of the
state. The result is merged into the shared state per resource instance, and
written with `state push`, whose serial check acts as a compare-and-swap
**[A6]**. There is no attribute-level merge: two transactions never write the
same instance concurrently. What the plan read again of data sources goes along
as a cache, without a check. Details: 13.7.

### 3.5 Rollback
Rollback is a new transaction whose configuration is the base branch with the
PR's diff reverted. Terraform can only move toward a configuration, so state
alone cannot be "put back". It passes through the same footprint, verification,
and reservation steps. The recorded before-digests then prove whether the
previous state was actually restored. tfbraid builds that configuration itself
and names the commit; putting it on the base branch stays a pull request.
Details: 13.8.

### 3.6 Reconciliation
A periodic full plan compares configuration, state, and reality; attributes each
difference to a transaction or to an outside change; repairs state; and reports
anything needing an infrastructure change, which a repair transaction then
applies. Eventual consistency rests on this loop. The repair transaction is
`tfbraid reconcile -apply`, which applies the base branch where it differs and
needs the approval of any apply; the other way out, a pull request that changes
the configuration, is for a person or an agent to open. Details: 13.9.

### 3.7 Blocking policy
Parallel is the default. A transaction waits only when:
- its footprint conflicts with an active reservation (13.2);
- it touches the same contention domain of a shared resource class (13.4); or
- the footprint cannot be computed, which makes the change exclusive (13.1).

In strict mode more changes conflict, and so wait (13.9). Some answers are
`blocked` and no wait ends them: `STALE_BASE`, `STATE_DRIFT`,
`MERGED_NOT_APPLIED` where no other apply of the pull request holds the
resources, and a transaction in the way that is QUARANTINED, which only
recover moves; 13.11 says what each one asks for.

### 3.8 Guarantees and their limits
Within one coordination scope (one state):
- **G1 No concurrent conflict.** Two transactions with conflicting footprints
  are never both between RESERVED and release. The one exception is a rollback,
  which takes over the reservation of the transaction that it undoes (13.8).
- **G2 No lost update.** A state push never discards an instance written since
  the snapshot it was merged from.
- **G3 Serializable outcome.** Landed transactions give the same result as
  running them one by one in reservation order, as far as footprints are
  complete. Model-checked in `spikes/footprint-model`.
- **G4 Traceable.** Intent is durable before the first API call, so every
  resource a transaction may have changed can be found after a crash. How far
  each write got is in the journal, which is written beside the engine and
  can lag behind it or lack an event. So where the journal has no event of a
  planned creation, recover takes the creation for not begun only if the
  journal says of itself that it is complete; otherwise it looks for the
  object or leaves it to a person, and never to a retry that would create it
  a second time (13.7).
- **G5 Eventual consistency.** If reconciliation keeps running and outside
  writers stop, configuration, state, and reality converge or the difference is
  reported.

Not guaranteed: isolation from anyone running plain `terraform apply` or editing
the console (detected, not prevented), contention invisible to both the plan and
the policy file, and undoing side effects. G3's condition is exactly what
layer 1 predicts, layer 3 checks, and reconciliation catches when both miss.

## 4. Hard Problems and Trade-offs

- **Footprint completeness.** A missed read or real ID breaks G3 silently. The
  plan difference removes most static-analysis error; what is left is provider
  behaviour. The drift repair rate, bounded by the threshold in 13.9, measures the
  part of it that reconciliation can trace to a transaction. Two transactions on
  one object that no rule relates look like a write from outside, and are in no rate
  (13.9): that part can be seen in the report and does not lead to strict mode.
- **`-target` is documented for exceptional use.** It omits downstream
  dependents **[A2a]** and pulls in upstream changes **[A2b]**. tfbraid never lets
  a user pick targets: it computes them, compares the resulting plan with the
  footprint, and follows with a full plan in reconciliation.
- **Outputs.** An output that combines two transactions' resources is wrong
  after both commit, and how wrong differs by version **[A8a]**. Outputs are
  settled at landing (13.7), so a `terraform_remote_state` consumer can read a
  stale output between commit and landing.
- **Partial failure.** Reality can be ahead of state. OpenTofu 1.13 had written
  nothing to its local state file 24 seconds into an apply, so tfbraid keeps its
  own event journal and does not rely on the state file for recovery.
- **Terraform internal formats.** The plan JSON is a documented, versioned
  format; the state file is not. Merging treats instance objects as opaque,
  which limits exposure to the outer structure. Guarded by contract tests.
- **Commit is still serial.** Every commit pulls and pushes the whole state.
  This caps throughput for very large states; batching commits is the escape
  hatch if trials show it matters.

## 5. Alternatives Considered

- **State splitting**: correct but limited by module boundaries; complementary.
- **Existing TACOS**: safe serialization; does not shorten delivery time.
- **`-target` alone**: no conflict detection, log, or reconciliation.
- **Validate at commit (classic optimistic concurrency)**: rejected. By then the
  cloud has changed, so "abort and retry" has nothing to abort. Planning stays
  optimistic; applying is reserved. ADR 0004.
- **Own HCL evaluator and graph engine**: precise scoping without `-target`, but
  reimplements Terraform and must track two diverging languages. ADR 0003.
- **State in a database**: Stategraph's approach. Requires migration, which
  breaks the under-one-minute adoption target.
- **GitHub Actions `concurrency` as the coordinator**: groups are fixed strings
  chosen before the footprint is known, so they can only serialize a whole
  state.

## 6. Validation Plan

The Terraform behaviours the design depends on are checked (21 checks, eight
binaries). The spikes, each with a pass criterion, and where they stand; details
are in [validation/2026-12-assumptions.md](validation/2026-12-assumptions.md):

| Spike | Method | Pass | Status |
|---|---|---|---|
| Footprint accuracy | Replay commit pairs from public modules; compare predicted writes with the full-plan result | 0 missed writes; extra writes reported | Not done |
| Conflict detection | Random change pairs over a generated graph; apply in parallel, then full-plan | 0 residual changes for pairs judged disjoint | Passes: 153 of 400 pairs applied in parallel, none with residual changes. Runs on eight engines before every release |
| Commit protocol | Kill the process at every state transition; run `recover` | No lost instance, no duplicate create | Passes with built-in resources: the process and its engine are killed at 16 points of apply, land, and recover. With a real provider, one kill during a create in the end-to-end test |
| Real-ID prediction | AWS provider against moto, comparing predicted with observed calls | Every write call predicted for the shipped types | Passes with listed exceptions: `e2e/predicted` compares the calls with the keys (13.5). `types.txt` there has the types that the emulator cannot run, and the calls that no rule can predict |
| End to end | Two agent PRs on a non-production AWS state: apply, roll one back, reconcile | Clean full plan at the end | Partly: apply, land, recover, and reconcile against moto before every release, and on a real AWS account with each engine (docs/validation). What v0.2.1 to v0.2.3 fixed ran on the real account once, with OpenTofu. Rollback is tested with built-in resources only |

The second row is the design's central claim. A small model of the rule passes
(`spikes/footprint-model`), and the implementation is tested against the engines
themselves. Thresholds for the live trial are in 13.9.

## 7. Open Questions

Resolved here:

| Question | Answer |
|---|---|
| How to observe provider API calls reliably across providers? | Do not depend on it. Prediction is required, observation is optional and improves the policy file (13.5) |
| What is the minimal log schema for rollback? | Git commits, written addresses, before-digests, rollback class; no attributes, but for the IDs of objects (13.3, 13.8) |
| Which shared-resource classes must always block? | None globally. Each class names a contention domain and access mode (13.4) |
| Does the Docker image bundle an engine? | No. The user adds Terraform or OpenTofu in an image of their own, which leaves the choice of version, and the question of Terraform's BUSL licence, with them |
| Should one coordination scope span several states that touch the same real resources? | Not before 1.0. A scope is one state (3.8), and what two states do to one object is not seen ([#28](https://github.com/yusukensanta/tfbraid/issues/28)) |
| Is HCP Terraform supported where it holds the state only? | No, until somebody asks for it: a `cloud` block is refused as unsupported ([#26](https://github.com/yusukensanta/tfbraid/issues/26)) |

Still open:
1. State push cost at 10k+ instances, and whether commits need batching.
2. OpenTofu state encryption: whether merge and push round-trip encrypted state.
   A configuration with an `encryption` block is refused as unsupported until
   this is tested.

## 8. Sequence Diagrams

### 8.1 Transaction states

```mermaid
stateDiagram-v2
    [*] --> PLANNED
    PLANNED --> WAITING: conflict
    PLANNED --> RESERVED: footprint registered
    WAITING --> PLANNED: blocker released, re-plan
    WAITING --> ABORTED: wait time over
    RESERVED --> ABORTED: lease expired or cancelled
    RESERVED --> PARTIAL: same, for a retry
    RESERVED --> APPLYING: apply starts
    APPLYING --> APPLIED: all resources done
    APPLYING --> PARTIAL: some failed, state merged
    APPLYING --> QUARANTINED: process lost, or its engine ended with a change open
    APPLIED --> COMMITTED: state pushed
    APPLIED --> QUARANTINED: foreign write in range
    QUARANTINED --> COMMITTED: recover, all done
    QUARANTINED --> PARTIAL: recover, some missing, or recover -release
    PARTIAL --> RESERVED: retry
    PARTIAL --> LANDED: land -unfinished, recover -release, or superseded by rollback
    COMMITTED --> LANDED: land, or superseded by rollback
    LANDED --> [*]
    ABORTED --> [*]
```

A reservation is held in RESERVED, APPLYING, APPLIED, COMMITTED, PARTIAL, and
QUARANTINED. It is released only by LANDED or ABORTED.

The diagram draws one arrow from APPLYING to QUARANTINED. Where the lease
runs out, that is one step. Where the process of the apply itself gives the
transaction up, because its engine ended with a change open (13.7), it is
two swaps of the registry, APPLYING to APPLIED and APPLIED to QUARANTINED, as
after a foreign write: whoever reads the registry between them sees APPLIED
for a moment, although the apply did not succeed. If the second swap fails,
or the process dies between the two, the transaction stands APPLIED with a
lease and becomes QUARANTINED when the lease runs out; the apply then ends
with an error that says that the log could not be updated.

A transaction that is PLANNED or WAITING has reserved nothing. The registry has
at most a ticket of it in the queue, and when its wait time is over or it is
interrupted while it waits, the ticket goes and nothing is left of it: its report says
`blocked` with the status ABORTED, and `tfbraid status` does not list it. A
retry that gives up waiting is the exception. Its transaction holds what the
earlier attempt wrote, so it stays PARTIAL, and the report names that
transaction and says so. If another run of the same pull request went on with
that transaction in the meantime, the report has the status that it has by
then, and the run is recorded as blocked all the same: it wrote nothing. A
report says WAITING only for a run that asked for a place in the queue and
could not give it up because the registry was not reachable; the place runs
out by itself. A run that fails while it asks the registry ends with an error
and the status PLANNED, and gives up its place in the same way if it can.

A run with `-wait` does not wait where a transaction in its way is
QUARANTINED, alone or beside others that move by themselves: only `recover`
moves that one (13.2, "Leases"). It is ABORTED at once, as a run without
`-wait` is, and has no ticket.

`recover -release` ends a QUARANTINED transaction by way of PARTIAL: it goes
QUARANTINED, PARTIAL, LANDED in one write of the registry, so nothing sees it
as PARTIAL, and a PARTIAL transaction goes to LANDED directly (13.7). `land`
is for after the merge of the pull request. It refuses a PARTIAL transaction
unless `-unfinished` is given, and any transaction whose change is certainly
not in the base branch unless `-unmerged` is given. A repair of reconcile
that recover left PARTIAL lands without either (13.7, "Landing").

### 8.2 Parallel plan/apply (disjoint footprints)

```mermaid
sequenceDiagram
    participant A as tfbraid (PR A)
    participant B as tfbraid (PR B)
    participant L as Coordinator (log)
    participant API as Cloud API
    participant ST as Shared state
    par A
        A->>L: read seq
        A->>ST: state pull (serial N)
        A->>A: discover and verify
        A->>L: reserve footprint A (CAS ok)
        A->>API: apply plan A in private workspace
    and B
        B->>L: read seq
        B->>ST: state pull (serial N)
        B->>B: discover and verify
        B->>L: reserve footprint B (CAS ok, disjoint)
        B->>API: apply plan B in private workspace
    end
    A->>ST: pull, merge A, push
    B->>ST: pull, merge B, push (refused, state moved)
    B->>ST: pull, merge B, push (ok)
    A->>L: COMMITTED, then LANDED after PR merge
    B->>L: COMMITTED, then LANDED after PR merge
```

### 8.3 Blocking (overlapping footprints)

```mermaid
sequenceDiagram
    participant AI as AI agent (PR B)
    participant B as tfbraid (PR B)
    participant L as Coordinator (log)
    Note over L: tx A holds aws_x.a
    AI->>B: apply
    B->>L: reserve footprint B
    L-->>B: refused, READ_WRITE on aws_x.a with tx A
    alt within --wait
        B->>L: queue ticket, poll
        Note over L: tx A lands and releases
        B->>B: re-merge base, re-plan
        alt base commit from before A landed
            B-->>AI: STALE_BASE, fetch (13.1)
        else same plan digest as approved
            B->>L: reserve (ok), apply
        else plan changed
            B-->>AI: PLAN_CHANGED, reapprove
        end
    else wait time over
        B-->>AI: blocked report (split / wait after A)
    end
```

### 8.4 Rollback

```mermaid
sequenceDiagram
    participant OP as Operator/AI
    participant TB as tfbraid
    participant L as Coordinator (log)
    participant API as Cloud API
    participant ST as Shared state
    OP->>TB: rollback tx X
    TB->>L: later txs that touch writes of X?
    alt dependent tx exists
        TB-->>OP: DEPENDENT_TX (list, newest first)
    else none
        TB->>L: rollback classes of the recorded writes of X
        alt an irreversible write
            TB-->>OP: NOT_REVERSIBLE (refused, whatever the options)
        else a lossy write without --accept-loss
            TB-->>OP: NOT_REVERSIBLE (needs explicit consent)
        else reversible, or every loss accepted
            TB->>TB: config = base branch with PR X reverted
            TB->>TB: discover, verify
            TB->>L: reserve as a new tx, with what X still holds
            TB->>API: apply
            TB->>ST: commit
            TB->>TB: compare result with before-digests of X
            TB-->>OP: restored, or list of differences
        end
    end
```

The classes are those that the apply of X recorded (13.3), so they are known
before anything is planned. An irreversible write is refused always; a lossy
one needs consent for its address: 13.8.

### 8.5 Reconciliation

```mermaid
sequenceDiagram
    participant OP as Operator/AI
    participant TB as tfbraid
    participant TF as Terraform
    participant L as Coordinator (log)
    participant ST as Shared state
    loop schedule
        TB->>L: read seq S
        TB->>TF: full plan of the base branch (refresh all)
        TB->>L: read the registry again
        TB->>TB: mask addresses reserved now or released after S
        alt state differs from reality
            TB->>L: reserve drifted addresses (kind repair)
            TB->>TF: read them again (refresh only, no cloud writes)
            TB->>ST: commit refreshed instances
            TB->>L: LANDED
        end
        alt config differs from reality
            alt with -apply and an approval
                TB->>L: reserve the footprint of the repair (kind repair)
                TB->>TF: apply the base branch to what differs
                TB->>ST: commit written instances
                TB->>L: LANDED
            else
                TB-->>OP: CONFIG_DRIFT: repair the configuration or apply the base branch
            end
        end
        TB->>ST: settle outputs whose inputs need no change
        TB->>TB: attribute each difference to a tx or an outside change
        TB->>L: record S as verified, with counts and causes
    end
```

The diagram shows what is built. The repair with `-apply` is an apply like any
other (8.2), with the base branch as its configuration. Opening a pull request
that changes the configuration is not built: 13.9.

## 9. Technology Choices

| Area | Choice | Why |
|---|---|---|
| Language | Go | hashicorp/hcl and terraform-json are Go; single static binary |
| Engine | Unmodified `terraform` / `tofu` CLI | No fork to maintain; users keep their version |
| Footprint | Plan JSON, plus hashicorp/hcl for symbols | Plan JSON is documented and versioned; DOT output is not |
| Coordination and log | Interface with SQLite, object storage, Postgres | 13.6: each fits a deployment; all need only compare-and-swap |
| State access | `state pull` / `state push` | Works on every backend and respects its lock and encryption |
| Observation | HTTPS proxy (optional, experimental) | Provider-agnostic in principle; decodes four services of AWS. Tried by hand with the AWS provider against an emulator, not in CI and not against AWS |
| CI integration | GitHub Actions first | Matches the first users |
| Testing | `terraform_data` for protocol tests, moto for AWS | Protocol tests need no network or credentials |
| Tracing | OpenTelemetry, one trace per transaction (built; below) | Off by default; no phone-home |

**Tracing** (`internal/trace`). How to switch it on, and every variable that is
read, is in [measuring.md](usage/measuring.md#tracing).

- *Without the SDK of OpenTelemetry.* tfbraid writes OTLP as JSON over HTTP with
  the standard library. The SDK's exporter would link gRPC into a program that
  holds the credentials of a cloud, and would decide itself which redirects to
  follow, which files to read, and what to log. Nor is the exchange left to the
  Transport of `net/http`, which writes to the log what a server says unasked,
  and over HTTP/2 sends a refused request again: tfbraid writes the request and
  reads its answer itself, over HTTP/1.1 (`internal/trace/http.go`). It reads
  only after it has written, at most 1 MiB for an answer, and logs nothing of
  it. The proxy of the environment, `http` or `https`, is the one that Go finds.
- *Switched on by the environment of the job alone*, with
  `OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`. There
  is no field in `.tfbraid/config.yaml`: a file of the repository must not name a
  server that a job with credentials sends to. What cannot be done as asked,
  such as another protocol than JSON or a password in the URL, switches tracing
  off with one line of the log, and nothing is sent in another way instead.
- *The files of TLS are the job's.* A CA, a client certificate, and a client key
  that the environment names are refused if a repository tracks them, or they
  are in the checkout of the command or the workspace of the job, by the rule
  that holds for the files of a coordinator (13.6) and one more for the
  checkout. Each is at most 1 MiB. With a CA file, it alone is trusted, for an
  `https` proxy too. One that cannot be read switches tracing off; the roots of the
  system do not stand in for a CA. They are read before anything of the change
  runs.
- *One trace across processes, with nothing new stored.* A SHA-256 of
  `"tfbraid trace v1\n" + kind + "\n" + id`, where kind is `transaction` or
  `plan`, gives the trace ID (the first 16 bytes) and the span ID of a parent
  that nobody sends (the next 8). Each command (`plan`, `apply`, `land`,
  `rollback`, `recover`, `reconcile`) makes its spans as children of it. A
  backend shows the commands side by side under a parent that it never got, and
  some say that the root span is missing. Since both IDs can be computed from
  what comments show, whoever can write to the backend can add spans to a
  trace: it is no evidence, and the journal is (13.3).
- *A plan has no transaction that another command knows* (it reserves nothing,
  and its ID is new in every run), so its trace is derived from the plan digest
  in the same way, and an apply that is given a digest links its command span to
  it. So the trace of a transaction has a `plan` span, the one that the apply
  itself makes, and links to the `tfbraid plan` that was approved. Every run
  that ends with its transaction still `PLANNED`, such as an apply that is
  refused for its digest or that was given no approval, goes by the plan digest
  too.
- *Spans.* `tfbraid <command>`, and below it `plan`, `reserve` (with the time in
  the queue), `apply`, with a `resource` for each resource from the events of
  the engine, and `commit`: for an apply, a rollback, and the repair of
  `reconcile -apply`. `land`, `recover`, and `reconcile` without `-apply` have
  the span of the command only. Attributes are the transaction ID, the command,
  the engine and its version, numbers of writes and findings, the result and the
  exit code, and of a resource its address, type, and action.
- *No data in them* (13.10). No attribute value or ID of a resource, no name of
  a credential, and no text that an engine printed. A key of an instance that is
  a string is replaced by a keyed digest of it, made with the digest key of the
  coordinator, the same for the same key: a backend is often somebody else's,
  and keeps what it gets. `(withheld)` stands for an address that cannot be
  read, for a type that is no plain word, and for a key without the digest key.
  Every text of a change or of a record is at most 1 KiB and without control
  characters, and at most 10,000 resources have a span.
- *The export is bounded and never a result.* The spans are kept in memory and
  sent after the report, when the stores are closed: the command and its steps
  first, then the resources, 512 to a request over one connection, within 5
  seconds in all, without a retry and without following a redirect. An interrupt
  or a signal to terminate that arrives during it ends it. A failure is one line of the log in the words of tfbraid,
  with how many requests were sent; of what the endpoint answered only the
  status and the number of rejected spans are repeated. It changes no exit code
  and no report. A command that panics or is killed sends nothing.
- *The engine* gets the `OTEL_*` variables of the job as before, as every other
  variable; an engine that is run apart (13.10) gets none of them, unless
  `-isolate-env` names one, since the headers can hold a token.

## 10. Prior Art: Stategraph

Stategraph addresses the same core problem: state as a dependency graph in
PostgreSQL, subgraph-scoped plan/apply, resource-level locking so disjoint
changes apply in parallel in one state, overlapping changes rejected at commit,
multi-state atomic transactions, drift detection, and PR orchestration.
It ships as OSS (MPL-2.0, self-hosted orchestration) plus a Cloud/Enterprise
offering where Infrastructure as a Database is the paid tier.

As of December 2026 its README lists directory locks and parallel plans across
directories under the OSS features, and resource-level scoping and parallelism
under Enterprise. The OSS edition needs a server and PostgreSQL, and leaves
state in the existing backend. So the open position is specific: parallel apply
*inside one state*, open source, with no server and no state migration.

This validates the problem and the direction. tfbraid must therefore
differentiate rather than re-implement the same product.

## 11. Differentiation

1. **Lightweight, self-hosted, OSS-first.** No SaaS dependency, no enterprise
   tier for the core parallel-apply capability. A single binary coordinated
   through SQLite or the existing state bucket; Postgres only at high
   concurrency.
2. **Dry-run verification before real API calls.** Predict from the plan which
   real resource IDs will be touched, and block on real-resource contention, not only on state-address overlap. This catches shared-resource
   conflicts that graph closure alone can miss, and enables a more aggressive
   parallelism policy.
3. **Transaction-level rollback.** Rollback is a first-class operation: a
   verified transaction that reverts the change, with dependent-transaction
   reporting, proof of whether the previous state was restored, and explicit marking of non-rollbackable side effects.
4. **AI-agent-first workflow.** Designed for many concurrent AI-generated PRs:
   diff-derived impact ranges with no declaration burden, machine-readable
   block/conflict reports that agents can act on (rebase, split, retry), and
   per-agent audit trails in the transaction log. Built as `status -actor`
   (13.11); the names are what each job said, and prove nothing (13.10).
5. **Eventual consistency with reconciliation as a stated guarantee.**
   Partial applies are accepted optimistically; periodic full-plan
   reconciliation attributes drift to a transaction or external change and
   repairs state. The consistency model is explicit rather than implied.
6. **Aggressive parallelism policy.** Blocking is the exception. Where nothing
   says that a type of resource shares an object with another, the change goes
   on, and dry-run verification and reconciliation carry the risk; only a
   footprint that cannot be computed waits for the whole state (3.7). That is
   trading strict prevention for delivery speed, with the trade-off measured
   (block rate, conflict rate, drift repair rate) rather than assumed.

### Positioning statement
tfbraid is the lightweight, AI-agent-first parallel editing layer for
Terraform: disjoint changes apply in parallel against one state, consistency
is guaranteed by merge plus reconciliation, and a change can be rolled back per
transaction, unless one of its writes cannot be undone (13.8).

## 12. Deployment and Minimal Components
tfbraid is self-hosted by design. Cloud credentials never leave the user's
environment. It must run anywhere: GitHub Actions runners, a self-hosted
server, or a long-running Atlantis-style service.

### Minimal components
- tfbraid binary (single static binary, Go)
- Terraform or OpenTofu CLI on PATH
- Existing remote state backend (S3/GCS/Azure) — unchanged
- A coordinator, chosen by where transactions run:

| Runs on | Coordinator | New infrastructure |
|---|---|---|
| One machine | SQLite file | none |
| GitHub Actions or any CI with separate runners | Object storage: with `auto` and the `s3` backend, the state bucket under a `tfbraid/` prefix | none |
| High concurrency, or no object storage | Postgres | a database |

Separate CI jobs run on separate machines, so they cannot share a SQLite file.
Object storage closes that gap without adding a service. No server and no SaaS
account are required in any of the three.

### Distribution
- GitHub Action: `yusukensanta/tfbraid`, at the root of this repository, for
  one-step CI adoption. It runs tfbraid as of the commit that the workflow pins:
  the binary of a release if the commit has one, else a build from source (below)
- `go install github.com/yusukensanta/tfbraid/cmd/tfbraid@latest`
- Release binaries for Linux/macOS/Windows and the Docker image
  `ghcr.io/yusukensanta/tfbraid`, built by a tag. The image has no engine (7)
- Homebrew tap as a later convenience

**The binary of the action.** What is trusted is the pinned commit, because its
source is what the user reviewed. `action/install.sh` looks for a tag `vX.Y.Z`
that points at this commit (a tag as the pin stands for its commit), downloads
the archive for the runner, and installs the binary only if all of this holds:

1. the archive has the SHA-256 that `checksums.txt` of the release gives;
2. `gh attestation verify` proves that `release.yml` of the action's repository
   built it on a GitHub-hosted runner, from the pinned commit and for this tag;
3. the binary, which is the only file unpacked, says that it is of this version.

The commit in the second check is what makes a moved tag or a replaced release
file harmless. The binary runs for the first time in the third check, and gets
its final place after it, by a rename: whatever is at that place is run.

In every other case nothing is installed and the action builds from source at
the pinned commit. That is as safe, so an outage of the signing service stops no
apply. It is a plain line in the log if there is nothing to download: a commit
or branch without a release, a tag whose release has no `checksums.txt` (HTTP
404: not published yet, or a fork), a local action, another server than
github.com, or a system other than Linux and macOS on amd64 and arm64. It is a
warning that names the step if one failed, `gh` missing on the runner included.
Executables are never put into a cache: one that someone else can fill is a way
into a job with cloud credentials.

Adoption target: from zero to first parallel plan in under 1 minute using
the GitHub Action or Docker image, with no state migration. `tfbraid plan` needs
only read access to the state. In object storage the coordinator is created by
the first command that writes to it, as a rule the first apply; a plan creates
only its digest key, if it may, so that even the first plan has a digest to
approve. A SQLite log is created by the first command that writes to it, or by
the first plan, to hold that key (13.6, "Commands that only read").

### Living with plain Terraform
State stays in its backend in its normal format, so removing tfbraid means
deleting the workflow. A concurrent plain `terraform apply` cannot corrupt
state, because both sides respect the lock and serial. It can write to an
address a transaction has reserved; tfbraid reports that as FOREIGN_WRITE.

## 13. Detailed Design Decisions

Informed by recent research: redundant explicit dependencies are common in
Terraform (17% of repositories) and over-constrain plans (CONFLANG 2026);
cross-file/module dependencies are common (34.7% of repositories) and scanners
can resolve most inter-module flows (2026 preprint); agent coordination is
increasingly framed as transactions with read/write footprints and optimistic
concurrency (PVLDB 2027 vision; transactional source-control model, 2026).

### 13.1 Footprint computation

**Snapshot order.** Read the log position first, then the base branch commit,
then the state. Any transaction released after that position is treated as
concurrent. Reading in the other order could miss a transaction that landed
between the reads and then revert it.

The order alone is not enough. A transaction that released before the position
is taken for part of the base branch, and that holds only if the base commit is
as new as the position. tfbraid takes the commit from the local clone, as what
`-base` stands for there, and does not fetch: in CI the clone is as old as the
checkout of the job. On a base commit from before a landing, the state has what
that transaction wrote and the configuration of base and head alike lacks it.
Both plans would undo it, so it would be a `pending` write (step 4 below) and
be applied where the change depends on it, with the result `ok`. For two
changes to one resource the old base also hides that they do not merge. So:
- **A landing records a commit.** `land` stores the commit of the base branch
  that has the change with the transaction in the registry (13.7, "Landing").
- **A plan checks its base commit** right after it has resolved it, and before
  anything is made of it: the base commit must contain the recorded commit of
  every LANDED transaction that released at or before the log position that
  was read. "Contains" is `git merge-base --is-ancestor <recorded> <base>`. A
  commit that the clone does not have at all is not contained. This holds for
  every such transaction and not only for those whose footprint meets that of
  the change: the footprint itself is computed from the base commit, and an
  old base hides merge conflicts with changes that the footprint does not
  name.
- **A base that fails is refused**: the result is `blocked` (exit code 3) with
  the finding `STALE_BASE`, which lists the transactions whose commits the
  base lacks, with their pull requests. Nothing is planned, so the report has
  no writes, no footprint, and no transaction.
- **Behind, or apart.** What can be done depends on how the base commit stands
  to a recorded commit, and a report has one finding for each of the two
  cases that it meets, both `STALE_BASE`:
  - *The base may only be behind*: the clone does not have the recorded
    commit, or has it and the base commit is one of its ancestors. The next
    action is `fetch`, with the `git fetch` that brings the branch up to date
    if `-base` named a remote-tracking branch such as `origin/main`. It is an
    action of its own: `rebase` asks for a change of the pull request, which
    is not needed here, and `retry` without the fetch gets the same answer
    again. A fetch does not always help: a commit that the clone lacks can
    be one that the base branch never gets. The message says what to do then,
    which is the same as in the other case.
  - *The two have gone apart*: the clone has the recorded commit, and neither
    it nor the base commit contains the other. A fetch moves the base forward
    and cannot bring in what is beside it. Either the base that was given is
    not the base branch, or a copy of it with commits of its own, or the
    record does not fit the base branch: `land` ran in a checkout that was not
    the base branch, or the base branch was rewritten or set back. Which one
    it is nobody but a person can tell, so the next action is `ask_human`. Its
    command is `tfbraid recover -forget-base`, the last of the ways out below.
    There is one code for both cases, because both say the same of the base
    commit, that it lacks what has landed, and the next action tells them
    apart. In a shallow clone nothing counts as apart: it has a part of the
    history only, and what looks apart there may not be.
- **Ways out of a record that does not fit.** Without one, such a record
  would refuse every plan for good: nothing is reserved any more, so nothing
  is forgotten either, and what is forgotten leaves its commit behind (13.2).
  1. The base branch gets the commit: by a merge, also one that takes nothing
     of it (`git merge -s ours`).
  2. `land` is run again for the transaction with `-base` and the base branch
     that was fetched: it records that commit in place of the other, whatever
     it is. Without `-base`, the commit that is checked out is recorded only if
     it does not certainly lack the change (13.7, "Landing again"). This is the way for a transaction that the registry
     still has.
  3. `tfbraid recover -forget-base` removes every recorded commit from the
     registry in one swap, that of the forgotten landings included, and
     changes nothing else. It reports which transactions and commits it was.
     It is for a person, like `recover -release`, and no automation calls it:
     until the next landing records a commit, nothing checks a base commit,
     and a plan on an old base can undo what has landed, as before this check
     existed.
- This is every plan: `plan`, `apply` with each plan that it makes again,
  `rollback`, and the repair of `reconcile -apply`. `reconcile` makes the
  same check of the commit that it compares, with or without `-apply`, right
  after it has resolved it, and compares nothing on a commit that fails: what
  a transaction landed would be reported as a difference between the
  configuration and the real resources (13.9). A transaction that lands
  after the position was read is not checked by that plan. It is concurrent,
  and the reservation refuses the plan as stale if the footprints meet (13.2).
- A rollback is checked by the commit of the base branch that it was given
  (`-base`), which is not always the base of its plan: where the base branch
  does not have the change, the plan compares two commits that were made for
  it, and neither has a history (13.8). On a base branch from before the
  landing of the transaction that it rolls back, a rollback would take the
  change for one that was never merged.
- **tfbraid does not fetch**, and it does not fetch before it plans again
  after a wait. An apply that waited for a transaction whose pull request then
  merged plans again on the base commit of its clone, which is from before the
  merge, and ends with `STALE_BASE`. It is run again in a clone that is up to
  date. The action fetches the base branch before `plan` and `apply`, which
  covers what landed before the job began; a fetch that fails is a warning,
  because the check is what protects.

  *Narrowed on 31 December 2026* (issue 261,
  [ADR 0015](adr/0015-land-checked.md)): tfbraid makes one fetch of commits
  itself. `land -checked` fetches the commits of a change that a rollback
  undid, from origin and by their ID, where the clone lacks them (13.7,
  "Landing"). It adds objects and writes no ref, so no name stands for another
  commit after it. Everything else here stays: no plan fetches, and `-base`
  stands for what the clone has.

  A partial clone is another matter: there git itself fetches an object that a
  command needs and the clone lacks. For the question whether a commit of that
  change is there, tfbraid tells git not to (`GIT_NO_LAZY_FETCH`), which git
  2.45 and newer do, so that the commit goes through the fetch above. An older
  git ignores that and fetches by itself, without the bounds of that fetch.
  The trees and files that git reads later in a partial clone are fetched by
  git as they were before.

Limits:
- A landing without a recorded commit cannot be checked and is passed over:
  one that an older tfbraid made, one outside a git checkout, and the releases
  that are no landing of a change (13.7, "Landing"). A base from before such a
  landing is planned on as it was before this check existed.
- The commit is the one that was checked out where `land` ran. `land` refuses
  one that certainly does not have the change (13.7, "The merge"), such as a
  checkout from before the merge. Where the clone cannot tell, or with
  `-unmerged`, it records it all the same: a commit that is too old, and a
  base without the change passes. Nor does the check know which commits are
  of the base branch: the branch of the pull request has the change, too.
  Landed in a checkout of something that the base branch
  never gets, such as the branch of a pull request that is then squashed, it
  records a commit that no base commit will contain, and every plan is refused
  until one of the ways out above is taken.
- What the registry has forgotten is checked by one commit (13.2,
  "Forgetting").
- A base branch must not lose a commit that a landing recorded. If it is set
  back behind one, or its history is written anew so that the commit has
  another ID, every plan is refused as with a landing in the wrong checkout,
  and the ways out are the same. To go back, the base branch gets a commit on
  top that reverts.
- Whether a refused base is behind or apart is told from the clone alone. A
  recorded commit that the clone lacks, or that follows the base commit on a
  branch of its own, counts as behind, and a fetch is asked for that will not
  help. The message of that finding says what to do then.
- The ways out weaken the check on purpose. `land` again records whatever
  commit it is given, and `recover -forget-base` leaves no record at all.
- A shallow clone has only the commits that were fetched. A recorded commit
  beyond them is not contained, whatever the base branch really has, and the
  plan is refused; the finding then says that the history is what to fetch,
  and its command has `--unshallow`. So every command that checks its base
  needs a clone with its history, `reconcile` and `rollback` included.

**Head configuration** is always the PR merged into the current base branch. A
text merge conflict is reported with `rebase` as the next action. "Current" is
the base commit that passed the check above: on an older one, the merge would
be with a base branch that other changes have left behind.

**A head that the base has already.** The change of a pull request is what
that merge adds to the base branch. If the merge changes no file, there is
nothing to compare: base and head are one configuration, their plans are
equal, and Δ is empty, whether the change is in a resource or not. That is
what a plan or an apply of a pull request finds that runs after the merge,
because the base branch that it fetched has the merge. Taken for a plan
without changes, it would end `ok` with nothing to apply while the change is
merged and in no resource.
- **How it is told.** The files that differ between the base commit and the
  merged tree are listed for every plan, and here the list is empty. No
  further call of git is needed, and it covers both ways into a base branch:
  the base commit contains the head commit, after a merge commit or a
  fast-forward, and the merge of an ancestor is the tree of the base; or the
  base branch has other commits that make the same change, after a squash or
  a rebase. No message of a commit and no name of a branch is read. One call
  (`git merge-base --is-ancestor`) tells the two apart for the wording of a
  finding, and decides nothing.
- **For which plans.** `plan` and `apply` of a change. Not the repair of
  reconcile, which plans the base branch against itself on purpose (13.9),
  and not a rollback, whose commits are made for its plan (13.8).
- **The log is asked first**: the transactions of the pull request (`-pr`)
  and the one that an apply was told to continue (`-tx`), in the registry. A
  transaction of the pull request that has not ended goes before one that
  has: where there is one, cases 2 and 3 below decide, whatever an earlier
  transaction applied.
  If none of those decides and the registry has forgotten transactions, the
  history of the last 30 days is read, as for `land -pr` (13.2,
  "Forgetting"). The registry is read as the next reservation will see it: a
  RESERVED transaction whose lease ran out has given up and counts for
  nothing, and one that had begun and fell silent is QUARANTINED (13.2,
  "Leases"). A line of the log says what was found.
  1. *A transaction is the record that this head was applied.* It is of kind
     `change`; it is COMMITTED, or LANDED after it was COMMITTED, which its
     commit position says (a transaction that landed while PARTIAL, or that
     `recover -release` ended, has none: 13.7, "Landing"); its head commit is
     this one; and no rollback of it is known, other than one that gave up
     before it began. Then nothing is left to do. The plan goes on and finds
     nothing, and the result is `ok`. An apply with `-digest` is not told
     `PLAN_CHANGED` if the digest is the one that this transaction applied:
     the plan that was approved is applied, and nothing is applied on this
     approval. With another digest it is told so as before.
  2. *A transaction is PARTIAL.* The merge changes nothing about it: the plan
     is its retry, of what its earlier attempt wrote or was about to write
     (13.7, "Retry"), now from the base branch.
  3. *Otherwise the log leaves it open*, and the state is asked, below. That
     is the case without a transaction of the pull request, with one that is
     no such record, with one that is RESERVED, APPLYING, APPLIED, or
     QUARANTINED, and where no pull request was named or there is no
     coordinator.
- **Then the state is asked**, by the plan of the base commit on the state,
  without refresh, which step 1 below makes for every change. With such a
  head it is the plan of the head as well, and it changes nothing exactly if
  the state has all that the base branch says. A missing record alone decides
  nothing: a pull request that changes no resource of this root module, such
  as one that edits a text file or another root module, and one whose change
  was applied by other means, have none and nothing left to apply.
  - *It changes nothing.* The result is `ok` with nothing to apply, and a
    line of the log says that the state has what the base branch says. No
    finding. An apply with `-digest` is the exception: with no transaction as
    the record there is no digest that was applied, the plan of nothing has
    another digest than the one that was approved, and the answer is
    `PLAN_CHANGED` as for any plan that changed.
  - *It changes resources*: the finding `MERGED_NOT_APPLIED`, with their
    addresses and no values. They can be of this pull request or of another
    one that was merged without being applied; nothing tells them apart, and
    the message says so. The next action is `apply_base` with
    `tfbraid reconcile -apply` (13.9). The message also says what the
    nearest transaction of the pull request lacks, if there is one: it
    applied another commit, landed without a commit of its own, or was
    rolled back. A resource that such a transaction still holds is listed,
    too; the repair can apply it once that transaction has landed.
  - *A transaction of the pull request that has not ended holds them*
    (RESERVED, APPLYING, APPLIED, QUARANTINED; holding is what a reservation
    of the address would be refused for). `apply_base` would be wrong: the
    repair would meet that reservation. The finding has the same code, lists
    the transaction in `conflicts_with`, and its next action is `wait` with
    the transaction in `after_tx`, or `recover` with its command for a
    QUARANTINED one. The same code was chosen because it is the same fact,
    merged and not in the state, and the next action tells the cases apart,
    as for `STALE_BASE`. The conflict codes do not fit: this plan claims
    nothing that could conflict. Resources that this transaction does not
    hold get the finding with `apply_base` beside it.
  - *The change of another pull request holds, for writing, a resource that
    the base plan changes.* That is the common state of a change that is
    applied and not merged yet: the state is ahead of the base branch there,
    and the base plan would undo it. It is left to that transaction, as
    reconcile leaves it (13.9, `NOT_SETTLED`), counts for nothing here, and
    a line of the log gives the number. Only that: a transaction that reads
    the resource does not have the state ahead there; a rollback or a repair
    is no change that waits for a merge; and a reservation whose lease ran
    out holds nothing. A resource that only those claim gets the finding.
  - `apply` with such a finding is `blocked` (exit code 3). Nothing is
    reserved or applied, and the report has no writes, no footprint, and no
    transaction. With `-digest` as well: the finding comes in place of
    `PLAN_CHANGED`, whose next action, to approve the new digest, would lead
    to an apply of nothing that ends `ok`.
  - `plan` gets the findings as notes, and the result stays `ok`: a plan
    changes nothing, and a job that plans after the merge must not begin to
    fail. Its comment does not say "No changes to apply".
  - The check of the base commit comes before all of this and refuses as
    always (`STALE_BASE`). A base plan that fails is the error of the
    command, as for any plan.
- Limits:
  - The plan of the base branch is made without reading the real resources.
    A change that was made by other means and is not in the state is listed;
    `reconcile` reads the resources and repairs the state first.
  - What the base branch has beyond this pull request and nobody applied is
    listed with it (13.1, step 4 calls it `pending`). In a repository where
    the base branch is ahead of its resources for long, every apply after a
    merge is refused until the base branch is applied.
  - A resource that this pull request changed and that a transaction of
    another pull request holds is left to that one, although the two may
    want different things of it.
  - The retry of a PARTIAL transaction applies what was planned for the head
    of its earlier attempt. What the pull request got since is in the base
    branch and not in the retry, and the result is `ok`. A line of the log
    warns where the heads differ; `reconcile` finds the rest.
  - A transaction of the pull request whose retry reserved and died before
    it began, and whose lease ran out, is PARTIAL for the next reservation
    and RESERVED in the registry until then. The plan does not continue it,
    and the finding says to wait: any reservation, of any change, ends that
    attempt, and the next apply of the pull request goes on with it.
- tfbraid does not fetch for this either. In a clone whose base is from
  before the merge, the pull request is compared with that base and applied
  as before the merge, unless the base is refused for a landing (above).

**Writes.**
1. In a private workspace, plan base and head with `-refresh=false`, side by
   side. The base plan is made anew each time. Below: "No cache of the base
   plan".
2. Δ = head changes that differ from the base plan's change at that address,
   and those that both plans show alike but whose result this change can
   alter. Below: "Alike in both plans".
3. Plan head again with refresh, passing Δ as `-target`. Its non-no-op changes
   are the write set W. Refresh is limited to the targets and their upstream.
4. A write in Δ is labelled `diff`. A write in W but not in Δ is labelled
   `pending` if it is also in the base plan and `drift` otherwise. If a known
   transaction owns a pending write, wait for it. Otherwise it joins W, is
   shown in the plan comment, and is covered by the approval. A change that
   both plans show alike and that step 2 puts into Δ is `diff`: it is applied
   with the values of this change. What a retry keeps (13.7) is a target like
   Δ and has the label that this step gives it outside Δ.
5. If the refresh in step 3 changed a value that step 1 had read from cached
   state, repeat from step 1 on the refreshed private state, because a
   downstream resource may now change too. Below: "The repeat of step 5".
6. A resource whose block changed but whose plan is a no-op also joins W. Its
   definition differs, so another transaction's view of it is out of date.

**No cache of the base plan.** An earlier version of this design had the base
plan cached by commit and log position and shared by all pull requests. It is
not built, for two reasons.
- *It saves little.* Base and head are planned side by side and end at nearly
  the same time, and the plan of step 3, which refreshes, cannot be cached.
  Without the calls for the base a plan took 1 to 2 seconds less of about 20 on
  four processors, and 3 to 8 of 22 to 32 on two
  (docs/validation/2026-12-assumptions.md, "A cache of the base plan").
- *No key is complete.* Beside the commit and the state, a plan depends on what
  is not known before it is made: data sources, external programs, files
  outside git, the account and region of the provider, and version ranges of
  modules. A hit would be a guess, and a wrong base plan changes Δ.

It would also be a store of plans, which have the values of every attribute,
that jobs of pull requests read and must not be able to fill (13.2, 13.10).
What does help is a cache of the providers (docs/usage/rules-to-keep.md), and more
processors.

**Alike in both plans.** Two changes of one address are the same when their
actions, planned values, the marks of what is not known yet, the paths that
force a replacement, and the import are equal. Equal plans are not equal
results: a value that is not known yet compares equal to any other that is not
known. The base branch can have a change that is not applied, say to `a`. Then
`b`, which reads `a`, is planned with a value that is not known, by base and
head alike, also when the pull request rewrote the expression of `b`. Left
out of Δ, `b` would not be applied, the transaction would end COMMITTED, and
the report would say that the change is in. So a change that both plans have,
with equal planned values, is in Δ all the same when
- a part of its planned values is not known before the apply, and
- the pull request can have changed what that part will be: the block of the
  resource differs between base and head, or the resource reads a definition
  or a file that differs, through any chain of locals, variables, module
  calls with their arguments and outputs, data sources, and other resources.

"Differs" is what step 6 and the symbol keys go by: the digest of a block or
definition without comments and layout, the call of a module, the value of a
root variable, and the files that the pull request changed. The chain is found
as under "How references are found", and here it goes on through a resource
into what the block of that resource reads, and from an argument of a module
call into the `for_each` and `count` of the call, where `each.value` comes
from.
- A change whose planned values are all known and equal stays the base
  branch's, whatever the configuration says: applying it gives the same result
  with and without the pull request.
- The rule asks neither which attribute is not known nor whether the part
  that differs reaches it. So it can take in a change that waits on the base
  branch for a reason of its own. That is the safe side: the change is applied
  with the values of the head configuration, the plan lists it as `diff`, and
  the approval covers it. A change that stays out is applied by whoever
  applies the base branch.
- The change of the base branch that such a target depends on, `a` above,
  comes along through the plan of step 3 and keeps the label `pending`.
- Nothing leaves Δ by this rule. A change that the base plan lacks, or has
  with other values, is in Δ as before.
- Not followed: the `depends_on` of a module call. A data source in such a
  module is read late, and its result can depend on a resource that nothing
  refers to otherwise.

**The repeat of step 5.** The plans of step 1 trust the state. The plan of step
3 reads the real objects, and the engine lists those that differ from the state
(`resource_drift`). The plans of step 1 count as out of date when
- an object that differs is named by a key `addr:` of the footprint, for
  writing or for reading, the address itself or a resource or module that
  contains it. The read set holds what the written resources and their readers
  depend on, so this is every object whose values the plans used. The attribute
  is not looked at: any difference at an address that is named counts; or
- the plan of step 3 changes an address that the head plan of step 1 does not
  change. Something that the plans read is then not what it was, although no
  object is listed, such as a data source that returns something new.

An object that differs and that the footprint does not name was reached by the
refresh, because a target depends on it through other resources, but its values
did not enter the plan. It causes no repeat and no finding; a line of the log
counts such objects, and reconciliation deals with them (13.9).

**A difference of representation only.** The engine also lists an object that
nobody changed, when the state writes it in another way than the provider reads
it. A provider on the plugin SDK v2 cannot tell a collection that is null from
one that is empty: tags that were never set are null in the state that the
creation leaves, and an empty map after the next read. The rule for it is
narrow. An entry of `resource_drift` is one of representation only when it is a
plain update of an object, with the object before and after, and the two are
equal once a null value and an empty collection, `[]` or `{}` in the JSON of the
plan, count as the same, at any depth. Nothing else counts as the same: not
null and `""`, `0`, or `false`, not `[]` and `{}`, and not an attribute that one
side lacks. A deletion, a move, an import, a deposed object, an entry with a
value that is not known, and an entry without both objects are differences as
before. The marks of what is sensitive are not compared: the values are in the
plan in full. An address with several entries is one of representation only if
every entry is; an entry beside it that says nothing about the object, such as
a move, makes the address a difference, too. The rule reads the JSON of the
plan and no schema, so it holds for every provider and not only for those that
cannot tell the two apart (the limits are below, and in 13.9).
- The repeat is the same. The two values are different values, and a
  configuration can tell them apart, with `== null` or `length`: what reads such
  an object can change with what was read. So such a difference at an address
  that the footprint names makes the plans of step 1 out of date like any other,
  the private state is refreshed, and the plans are made again.
- What it is called is not the same. Nobody changed the object, so its address
  is not in the finding `DRIFT_IN_RANGE` of a plan that is in line, and if every
  difference in range is of this kind, there is no such finding. No message says
  that it was changed outside tfbraid, and it is not among the objects that the
  log counts as changed outside. A line of the log says how many were read
  again and are as they were.
- What decides is what the refresh of the repeat reads, not only what the plan
  read before it. The refresh reads the objects a second time, and one that
  was changed or deleted between the two reads would go unseen: the next round
  finds the private state in line with it and lists nothing. So the private
  state before and after the refresh is compared at these addresses, by the
  same rule (13.9, step 3, says how a state is compared). An address that
  differs otherwise was changed outside: it is in `DRIFT_IN_RANGE` if the
  footprint of that round named it, and counts as changed.
- An address that one round found changed and another found in another form
  only counts as changed.
- A round whose plan with refresh has a write that the plans of step 1 lack
  says so in the log without calling it changed outside: such a write can
  follow from an object that was changed, from one in another form, or from a
  data source.
- A write at such an address is labelled as step 4 says. One that the base plan
  of step 1 had is `pending`, after a repeat as well: nothing about the object
  brought it. One that appeared with the refresh, as with a provider that plans
  a change for such a difference, is `drift` and stays that after a repeat.
- The refusal after the last round is as before, and names every address that
  was still out of date, of either kind. A difference of this kind does not come
  back once the private state has what was read, so it does not get that far by
  itself.
- The shared state keeps its form until reconciliation writes what was read
  (13.9), or a transaction writes the object. Until then every plan that reads
  the object repeats once.
- Limits. An object that was changed outside between null and an empty
  collection, with a provider that does tell the two apart, is taken for one
  that nobody changed: the plan is made from what was read all the same, and
  nothing says that it was changed. And an object that was changed outside is
  in the note `DRIFT_IN_RANGE` only if the footprint of the round that found it
  named it. One that a later round names, because the plans changed with what
  was read, is not in the note, and the log counts it among those that nothing
  in the plan depends on.

For a repeat, a refresh-only apply with the targets of step 3 writes what the
real objects are to the private state of the head workspace, and the base
workspace gets a copy of that state. The objects are read once and not once for
each side, because the two plans must start from one state (3.1) and the base
configuration may lack a target. The shared state is not touched: only a commit
writes it (13.7), and a commit copies the instances that the transaction wrote,
so an instance that was only refreshed stays in the shared state as it was
until reconciliation. Then steps 1 to 4 run again on the private state.
- A later round keeps the targets of the earlier ones. With the refreshed
  state the base plan can change a resource, too; what reads it is then planned
  with a value that is not known yet in base and head alike, and a change of the
  pull request would look like the base's. The rule of "Alike in both plans"
  finds such a change by the configuration. A round that found it by its
  values is the better witness, so the targets are kept as well, with the
  label `diff`.
- A write that brings a changed object back is in the base plan after the
  refresh. It keeps the label `drift`.
- A whole-state change is not repeated. Its plan of step 3 covers every
  resource and its footprint is everything, so nothing can be missing. What was
  found changed is reported all the same.
- There are three rounds in all. If the third is out of date as well, the real
  objects change faster than a plan is made, and the result is `blocked` with
  the finding `DRIFT_IN_RANGE`, the addresses, and `retry` as the next action.
  Such a report has no writes and no footprint: what the last round found may
  be incomplete, so nobody gets to approve or apply it.
- When a round is in line, the report is `ok`. If a round found objects changed
  that the plan depends on, it carries `DRIFT_IN_RANGE` as a finding that does
  not block, with those addresses. The plan digest is that of the last plan.

**Reads.** A transaction can depend on something without writing it. Two changes
to `a` and `b` can each leave `c = f(a, b)` unchanged, yet change it together
**[A5]**. So:
- Evaluated set E = W plus every resource that references an attribute W
  changes, following locals, variables, and module inputs and outputs in the
  plan JSON `configuration`.
- Read set R = every attribute and symbol referenced by E, including data source
  arguments.
- The walk stops at a resource whose planned values did not change: nothing
  downstream of it can see a difference.

**Edges.** `depends_on` only orders execution. It never adds to W or R, except
on a data source, where it delays the read: what the `depends_on` of a data
source names is followed like its other references. The `depends_on` of a
module call delays the reads of the data sources in the module in the same way,
and it is not followed (see the end of "Alike in both plans" above).

**References that cannot be resolved** to an instance widen to the resource
block, then to the module.

**How references are found.** tfbraid parses the configuration with the HCL
library and takes every reference in a definition, without evaluating anything.
A name that only looks like a reference, such as the variable of a `for`
expression, matches no definition and is dropped. A reference with a computed
index reads the whole resource. `resource.TYPE.NAME`, which the engines take for
`TYPE.NAME`, is read as that. A module output is followed into every instance
of the module that has resources. Paths given to `file`, `templatefile`,
`fileset`, and the like are resolved when they consist of literals and
`path.module`, `path.root`, or `path.cwd`; any other path reads every file
(`cfg:file:`). A change that touches more than 200 files other than
configuration writes every file. A submodule that moves to another commit is
one changed file, its path, and the key of a path contains every file below it;
the definitions in the submodule are compared like all others, because both
checkouts have its files (13.7).
A change of `.gitattributes` also writes each file whose content in the
checkouts of base and head differs by it (13.7, "Filters"). And a change that
claims anything reads the attributes of every directory above each file that it
changes, there or not (`cfg:attributes["docs/img"]`, and `cfg:attributes` for
all of them if they are more than 200): another change can put a new file under
other attributes, and neither would name a file of the other. A change that
writes a `.gitattributes` writes that key for its directory, one by one also if
it changes more than 200 files, besides the key of the file. Reads do not
conflict with each other, so changes that leave the attributes alone go on as
before. While a release without this key runs beside this one, a conflict of a
change of the attributes with a change that the older one plans or applies is
not seen if neither names a file of the other.

**Whole-state changes.** These get the exclusive key `*`:
`moved` blocks (while one is pending, unrelated targeted plans fail **[A9]**),
provider configuration or version changes, a change of what a provider block
reads ("Another provider", below), lock file changes, and
engine version changes. `removed` and `import` blocks are ordinary writes. The
same holds for what is not analysed: a changed `terraform` block, a block type
that tfbraid does not know, such as `action`, and configuration in JSON syntax.
A change also gets `*` when the plan does not tell which real object one of its
writes touches (13.5): a missing key would be a conflict that nobody finds.

**Moves.** A plan moves an object when it has the object under another address
than the state has it: `previous_address` of a resource change in the plan
JSON. A `moved` block does that, and the engine does it by itself between a
resource without `count` and the first instance of the same resource with
`count`, in either direction: `count = 0` on a resource without count moves
the object to `[0]` and deletes it there. Terraform 1.6.6 and 1.17.3 and
OpenTofu 1.13.11 name the previous address for every action, and for a move
that changes nothing else as well. OpenTofu 1.11.14, 1.12.13, and 1.13.11 do
the same by themselves for a module call that gets or loses `count`, for
every resource in it; Terraform 1.6.6, 1.15.9, 1.16.7, and 1.17.3 and
OpenTofu 1.6.3 destroy and create there, and move only with a `moved` block.
tfbraid goes by the plan, so the move is one for it wherever the engine
makes it. A `for_each` in place of a `count` is no
move: the engine destroys the instances of the one and creates those of the
other, unless a `moved` block says which becomes which.
- Every plan with a move holds the whole state, whatever made the move: the
  head plan shows it, and plans limited by `-target` fail while it is pending
  **[A9]**. Should the plan that is applied move an object that the head plan
  did not show as moved, the change holds the whole state all the same.
- So a transaction that reads or writes the old address of a moved object
  conflicts with the one that moves it, as every transaction does. No key is
  claimed for the old address beside `*`, and none for a move that changes
  nothing else: `*` overlaps every key. The addresses that are kept beside
  `*` are those of the writes, as for any change of the whole state, and a
  moved object that is changed is written under its new address. Recover
  does not learn the moves from the footprint: it plans the change again
  (13.7, "Moves").
- The reason on `*` names the first move, by its new address, and says how
  many more objects move. A plan that only moves has no writes, and its
  comment says so in place of "No changes to apply": no resource is changed,
  and the change is one of the whole state, with that reason, which is
  applied and landed like any other. That is the text for every change of
  the whole state without a write. The report itself lists no moves: that
  needs a field of its own in the schema of the report (13.11), which is not
  built.
- The moves are part of what an approval covers (13.2), and of what a commit
  takes from the state of the engine (13.7, "Moves").

**Another provider.** A change can give a resource another provider
configuration and nothing else: another alias at the resource, or another map
of `providers` at a module call above it. The plan of an engine does not show
that (Terraform 1.6.6 and 1.17.3, OpenTofu 1.13.11): it says "No changes", and
its JSON has the new alias in the configuration only. An alias is another
region or account, where the object need not be. So tfbraid looks itself.
- *Which resources.* For each instance of the state, the provider that the
  configuration of the base resolves to is compared with that of the head, by
  source, alias, and module. Where the two differ, and the state does not have
  the one of the head already, the change moves the resource to another
  provider. A resource that the base does not have goes by the state alone.
- *How it is resolved.* From the configuration, as the engines do: the
  `provider` of the resource, or the one of its type; then up the modules,
  under the name that the `providers` of a call pass, or by the source alone
  where nothing is passed, until a module has the block. The plan does not do:
  for a module below one that does not name the provider, its JSON has an entry
  of the module itself and not the block. What this gives is compared with what
  four engines write into the state (`TestProviderIsThatOfTheEngine`).
  Override files are read last, and what they say replaces what stands before,
  as in the engines. For the definitions that a footprint compares, both count:
  another change can take the override file away, and what it replaced has its
  effect again. The check for providers without settings (13.7) asks both
  the configuration and the plan, and either is enough to refuse.
- *Where the configuration does not say it*: a file in JSON syntax is not read,
  and two local names of a module for one source can stand for two providers.
  The plan can miss a change of the alias there. So every resource of which
  that is so counts, whatever the plan says, if the change touches a `provider`
  or `providers` in any place, the alias or `for_each` of a provider block, or
  `required_providers`, in files in JSON syntax, too. It is read once more, and the state gets the name that
  the engine writes, also where only the base branch had chosen another.
- *A difference that the base has already* is not of this change and is left
  alone, as where such a change was merged without an apply. The name follows
  with the next write of the resource. In OpenTofu, with a provider with
  `for_each`, only the instances that are written get theirs. The exception is
  what the transaction did itself: `approval_checked` in the journal has the
  addresses that an attempt gave another provider (`rebound`; a version that
  does not know the field passes it over). So a retry of a change that dropped
  the alias again gives the resource its provider back, and a rollback knows
  them (13.8).
- *The instance of a provider with `for_each`* (OpenTofu) is in no plan, which
  names the alias alone. A block that gets or loses `for_each` under the same
  alias is another provider. Where the state names such an instance, the
  resource counts as well if something that its `provider`, `for_each`, or
  `count` reads differs between base and head, or its block, or a module call
  above it with what that reads. That can take in a resource whose provider
  stays.
- *They are targets* of the plan of step 3, every instance of them, with the
  label `diff`. So the engine reads them through the new provider, and what
  differs there is an ordinary write with all that follows from one. Where the
  new provider does not find the object, the plan creates it, as that of the
  engine alone would, and the old object stays where it is, in no state. The
  note `DRIFT_IN_RANGE` says that, in words of its own: nobody need have changed
  anything. Such a creation is `lossy` (13.8). An instance that the change drops
  as well, as a key of `for_each`, is not destroyed if the new provider does not
  find it: it leaves the state, and a note names it.
- *If nothing is to be written*, the apply runs the engine on that plan all the
  same, and the engine writes the name. tfbraid makes up none. The report has
  no writes. Its comment says how many resources can get another provider, with
  writes and without. As for a move alone, the report has no
  field for them; the footprint has their addresses with the reason
  `provider configuration changed`, and the log names both providers.
- *Reservation.* Each instance is claimed for writing (`addr:`), as a whole and
  not by attribute, since the commit takes the whole object. Another change can
  also bring something new that would be made with the old provider, and that no
  address of this plan names. So beside the instances
  - the module is claimed (`addr:module.m`) where the `providers` of its call
    differ, or where a resource in it gets another provider and its own block
    does not say so;
  - the outermost module with a key is claimed where a module above has
    `count` or `for_each`: another key brings the whole module once more. If the
    plan has nothing in the module yet, it is the outermost module of all;
  - a resource without any instance is claimed by its own address where its
    `provider` differs. One that has instances reads what `for_each` reads, and
    a change of that is met there.

  The claim on the call (`cfg:module.m`) does not do for that: a change that
  adds a resource to the module did not meet it. No kind of key is new, and
  v0.2.8 and v0.3.0 were seen to obey these. The cost is that a change of such a
  map waits for every change in the module, and the other way round.
- *What a commit takes* is in 13.7, "The name of the provider".
- *Other settings of the same provider*, such as another region in its block, are
  not another provider, and the state does not name them. A change of a
  `provider` block holds the whole state and reads every resource with the new
  settings. So does a change of anything that a block reads: a local, a variable
  and its value in a file, the argument of a module call, the output of a module,
  a file. The settings of base and head are compared for the block of every
  provider in every module that both have, whether or not a resource uses it, as
  for the block itself. Where they do not find an object, the plan creates it, as that of the
  engine alone would, and the old object stays where it is, in no state. So the
  settings of base and head are compared (13.7, "The settings of the provider"),
  and where they differ, the note `DRIFT_IN_RANGE` says so in words of its own,
  and such a creation is `lossy` (13.8). If the creation fails, the entry stays
  (13.7, "The name of the provider"). Only a difference that the two
  configurations show counts here. Where they do not say all of the settings, an
  object that is not found is asked about like any other ("An object that is not
  found", below).
  - They can find another object with the same ID. An update, a replacement, or a
    delete of what is not as the state has it is `lossy` then, for another
    provider as well, and the note says that it may be another object. It is not
    refused: whoever approves the plan sees both.
  - An object that the change drops as well, and that the new settings do not
    find, is not destroyed. The state keeps its entry, and the note names it.
  - The cost: which argument says where a provider looks is not known, so a local
    that only `default_tags` reads counts like one that `region` reads, and such a
    change waits for every other one and the other way round. A local counts as a
    whole: another key of the object that it holds is a change of it. Of a variable
    only the default, the type, and `nullable` count, and of an output the value. A
    local that no provider block reads costs nothing.
  - A provider can read a file whose path is made of locals, variables, and arguments. It
    is followed, with the value of a variable from its files, from `TF_VAR_<name>`, or
    from its default, with the name of the workspace, and with a few functions that are
    the same in every engine: `join`, `format` (without a width or an index), `lower`,
    `trimprefix`, `trimsuffix`, `basename`, `dirname`, and `pathexpand`.
    - A path that is null reads nothing, and one outside of the repository (absolute, or
      with `~`) is in no change: both are known, and hold nothing. Limit: an absolute
      path into the work tree of the job counts as outside, too. The plans of base and
      head both read the file that the job has there, so a change of it by the pull
      request is not noticed.
    - Of another path that cannot be told, as with an output of a resource in it, a value
      from `-var`, or another function, only the beginning counts: with
      `"env/${...}.yaml"`, a change of any file below `env/` holds the whole state, for it
      can be that one. For `fileset` that is its directory. Without a constant beginning
      it is any file of the repository, and the same where a link lies on the way to the
      beginning or below it. The unknown part is not expected to have a `..`.
    - A file of the configuration does not count there, for what it says is compared, and
      neither does a `.md`.
    - Known means the same as in the engine. `path.module` is `.` for the engine and an
      absolute path elsewhere, so each path is evaluated with both, and one that does
      not come to the same file, as with `basename(path.module)`, is not known. The value
      of any other function is not known either, for some differ between the engines and
      the libraries that tfbraid has (`coalesce`, `replace`), and `try` and `can` would
      take what tfbraid does not know for an error. So a path that begins with such a
      call, as `file(abspath("env/x"))` or `file(coalesce(var.a, "x"))`, can be any file.
  - What a data source is asked with counts, too, if a provider block reads what it finds.
    Its `depends_on` does not: with `[module.eks]`, every new output of the module would
    hold the whole state. The resources behind it are still among those that the settings
    can depend on (13.9, "Settings from a resource").
  - Limit: what the configurations do not say does not count (13.7, "What cannot be
    told"). A provider can get its endpoint or role from a resource, a data source,
    or `-var`. If each change of such a configuration took the whole state, many
    would wait for nothing. So the change holds what it changes otherwise, and where
    the value turns out to be another one, only that is read with it. What is told
    beside such a value is compared all the same.
  - A change that is merged and was not applied: the plan of its pull request
    is made without reading the objects then, shows nothing, and ends `ok`
    ("A head that the base has already", above). Reconcile keeps the entries that the
    new settings do not find (13.9, "Other settings of a provider"), and a later change
    that touches such a resource is stopped (below).

**An object that is not found.** Base and head can give a provider the same settings
and both look in the wrong place: an earlier change gave it another region, or the
resource another alias, and was merged without an apply. The plan of a later change
then creates a second object, or destroys nothing where it should, and nothing in the
two configurations says why. So after the last round a plan and an apply ask of each
object that was not found where it can be.
- *Which.* An address that the change writes or drops, or that its plan depends on,
  at which the state has a current object and reading found none. An instance that a
  value elsewhere drops, as a local that `count` reads, leaves neither a write nor a
  claim when it is not found, so the targets of the plan are asked about too. Mostly there is
  none, and nothing more is read or run. Not asked about: an object of the built-in
  provider; one of a resource that this change gives another provider, or its provider
  other settings, which has the notes above; and what the plan does not depend on,
  which is left to reconciliation.
- *How.* With the code and the rules of reconcile (13.9, "Other settings of a
  provider"): the settings are compared with those of the last complete run and of what
  was applied since, and the object is read with the earlier ones only where they differ
  or cannot be told. The attempts of the transaction that is continued count as well,
  although it still holds what it wrote, and for a rollback those of the transaction
  that it undoes. Only the runs and transactions up to the log position of the plan
  count; what ends later and is in the way makes the plan stale (13.2). With
  `-isolate`, the engines of the earlier configurations are run apart like the others.
- *If the object is there, or nobody can tell*, nothing is reserved. The result is
  `blocked` with `STATE_DRIFT`, the addresses, and the next action `ask_human`. Where
  another transaction holds one of them, under the address that the change gives it or
  the one that it is moved from, `conflicts_with` names it, and `wait` comes
  first, unless it is of the same pull request. An apply with `-wait` does not queue
  for it.
- *The ways out* are those of reconcile: the settings come back, or the object goes from
  the old place. Or a person who has looked says `-accept-loss <address>`, to
  `reconcile`, after which the state has no entry, or to the plan and the apply. The
  second is needed where reconcile cannot help: it leaves alone what a PARTIAL
  transaction holds, and it finds nothing wrong where a resource that the change itself
  writes says the region. An address that the run would not have stopped at is an
  error, and nothing is done.
- *What an accepted plan says.* The creation is `lossy`, and a note `DRIFT_IN_RANGE`
  names the addresses. The digest covers each of them (13.2): whoever approves it has
  approved that the object is given up. An apply with `-digest` that accepts another
  address than the approved plan ends with PLAN_CHANGED, and one that lacks one is
  stopped as above; a plan that is stopped has no digest. `apply_command` has the
  option for each address. In the comment, a word that a shell would not take as it is
  stands in single quotes, for the key of an instance can hold any text. The event `accept_loss` in the journal has the
  address and the actor before anything is applied; if it cannot be written, nothing is.
  Where the creation fails, the entry stays (13.7, "The name of the provider"), and the
  retry needs the option again. Where the change drops the resource, nothing is
  destroyed, and the state keeps the entry. If the change does nothing else, there is no
  transaction, and so no record of who accepted it.
- *A rollback* asks in the same way, and has its own word for the answer: the creation
  is `lossy`, and NOT_REVERSIBLE stops it until `-accept-loss` names it (13.8). Where it
  has nothing to create, because the transaction brought the resource, it goes on, and
  NOT_RESTORED names what it left.
- *If the settings are known to be the same*, or if the object is gone from the old
  place as well, it was deleted, and the plan goes on as it always did, with the note
  that it was changed outside.
- *Without a coordinator, or with a log that has nothing earlier*, there is nothing to
  compare with. The plan goes on, and its note says that nothing was compared. The same
  note comes where the log has no more than the base of its oldest transaction, which
  can be from after the change of the settings: the object is compared with that, and
  nobody knows what was before it.
- *It only reads the coordinator*, so a role that may not write there can plan.
- Limit: a clone that lacks a commit that the log names, as one that was not fetched
  since, cannot tell. An object that was really deleted then stops the plan, too.
- Limit: an entry that has only a deposed object is not asked about. If that is not
  found, it leaves the state without a word.
- Limit: a `removed` block with `destroy = false` does not take out an entry whose object
  is not found, accepted or not, for the plan has nothing left to forget.
  `tfbraid reconcile -accept-loss` does.
- Limit: only what is not found is asked about. Another object with the same ID in the
  new place is taken for the one of the state, with the note `DRIFT_IN_RANGE`.
  Reconcile compares the two.
- Limit: a change that gives a provider other settings itself is compared with its base
  alone. If the object was in a third place before, the note does not say where.
- The limits of 13.9 hold here as well: credentials of today that find nothing in the
  old place and do not refuse, what a data source finds, and values from `-var`.

### 13.2 Transaction model

A footprint is a set of (key, mode) pairs:

| Key | Names | Example |
|---|---|---|
| `addr:` | instance, optionally `#attribute` for reads | `addr:module.net.aws_subnet.a["x"]#id` |
| `cfg:` | configuration symbol, with module path; a file; the `.gitattributes` of a directory, as an index, so that any path is a key that every release can read | `cfg:local.tags`, `cfg:file:templates/app.tpl`, `cfg:attributes["docs/img"]` |
| `real:` | real object: provider scope, type, ID | `real:aws/aws_security_group/sg-0abc` |
| `real:opaque` | everything that an apply does and no plan shows (13.4); one fixed key | |
| `*` | the whole state | |

A `real:` key is `real:<scope>/<type>/<ID>`, and two such keys match only when
they are equal: an ID has no structure that tfbraid knows of. So two
transactions must write one object the same way, each from its own plan alone,
and a key is made of nothing that only one of them could know. The scope is
the type name of the provider (and for `google-beta` that of `google` as well,
13.5), `aws` for `registry.terraform.io/hashicorp/aws`
and for `registry.opentofu.org/hashicorp/aws` alike. It is not yet the account
and region of 13.5: a plan does not tell those reliably, and a key with them
in one plan and without them in another would be two keys for one object. The
shorter scope only blocks more, where one ID or name is used in two accounts.
The first two slashes end scope and type; the ID comes last and keeps its
slashes, as in an ARN. Control characters in a key are percent-encoded. An ID
of more than 512 bytes is replaced by `sha256:` and its digest, because keys
are stored with every reservation. How the keys of a write are found is in
13.5.

Modes are read `r`, shared change `c`, and exclusive write `w`:

| | r | c | w |
|---|---|---|---|
| **r** | ok | ok | conflict |
| **c** | ok | ok | conflict |
| **w** | conflict | conflict | conflict |

`c` is for operations on a shared parent that commute, such as adding different
rules to one security group. Keys match when they are equal or one contains the
other (`*`, a module, a block, an instance). The exception is attribute reads: an
instance write conflicts with one only if the write changes that attribute or
leaves it unknown until apply. Two writes to one instance always conflict, even on
different attributes, because many provider updates send the whole object.

**Strict mode** (13.9 says when it is on) reserves `c` as `w`. The step that
grants a reservation does it, inside the compare-and-swap: it reads the stored
mode from the registry that it decides on, and is told whether the file of the
base branch asks for strict mode. The claim is stored as `w`.
- One strict side is enough, because `w` conflicts with `c`. So two commands
  that see another mode at one moment, for the file or for a switch in
  between, are safe in either order. Two transactions that both reserved `c`
  before a switch go on together, as they were allowed to.
- What was reserved in strict mode stays `w` until it lands, also after a
  switch back.
- A key that a transaction holds as `c` stays `c` when it reserves that key
  again, for a retry of a PARTIAL transaction, and when a rollback takes the
  reservation over (13.8). Two transactions that hold one key together from
  before the switch, and both failed part way, would otherwise each ask for a
  `w` that the other one's `c` refuses, and neither could finish. A key that is
  new to the transaction becomes `w`. A rollback of a transaction that has
  landed takes nothing over, holds nothing while it waits, and gets `w`.
  Recover reserves nothing, so no mode stands in its way.
- That does not help two PARTIAL transactions from before the switch which were
  both amended since, each to touch what the other holds as `c`. Aggressive mode
  grants both; in strict mode each waits for the other. The rule stays, since
  the key is new to each. A person ends it: roll one of the two back, take
  what is new out of one, or switch back.
- The footprint of a report has the modes that the change needs, so `c`; the
  keys of a conflict and `tfbraid show` have what is reserved.

**Reserve, then apply.** Reservation registers the entire footprint in one
compare-and-swap, checking it against:
1. active reservations, and
2. transactions released since the snapshot. Overlap here means the plan is
   stale: re-snapshot and re-plan.

All keys of a plan are taken at once and never extended for it, because the saved
plan is fixed. One thing adds to a footprint afterwards: a write call of an apply
that the plan did not predict (13.5, layer 3). The invariant is that **a footprint
grows only by claims that passed the conflict check, only while APPLYING, only by
its holder.** The claim goes in with one compare-and-swap before the call is sent,
is held and released like every other claim, and never waits: where another
transaction holds the object, or wrote it and landed since the claimer read the
state, nothing is added. Places in the queue are not looked at: a ticket holds
nothing, and its owner meets the claim when it reserves.

**Layer 3 gives up that no two transactions wait in a cycle**, for writes that
were not predicted. With `enforce`, two applies that each write what the other
holds are both refused and both end PARTIAL, and neither moves by itself. The
finding of a refusal waits only for a holder that can still end by itself. Where
a holder is PARTIAL or QUARANTINED when the report is made, it says `ask_human`
and names the status: one of two ways, that the holder's own pull request brings
it to its end, or that this transaction is rolled back. Whatever the status of
the holder, no command of a refusal acts on it. A report made before
says `wait`. A consumer that then finds the holder PARTIAL stops waiting and runs
the command, which is not queued for it, and the new report says `ask_human`.
So a transaction holds nothing while it waits, and no two of them can wait for
each other. The retry of a PARTIAL transaction and the rollback of one that is
not landed are the exceptions: what they start from is held already. Such a one
can still have to wait for another that holds what is new in its plan. If that
one is PARTIAL as well and wants what the first holds, both wait until one of
them is planned with less, landed, or rolled back. The same can go through a
third one that waits in the queue between them; that ends when it gives up.

**Fairness.** Waiting transactions hold a ticket. A new transaction may overtake
a waiting one only until that ticket reaches the age limit (default 10 minutes);
after that, anything conflicting with it queues behind. A ticket not renewed for
2 minutes is dropped, so that a cancelled job does not hold up the queue. Without this, a stream
of small changes would starve an exclusive one. A retry, and a rollback that
takes over what another transaction holds, do not queue behind a ticket that
waits for what they hold, nor behind one that holds nothing and waits behind
that one: neither can start before they have ended. Up to v0.2.7 they did, and both sides waited
for each other until the ticket gave up.

**Leases.** The holder renews a lease (default 5 minutes). It does so each
third of the lease, and a renewal is given up after another third, whichever
the coordinator: one that gets no answer leaves the time for a second. Expiry in RESERVED
releases the footprint: nothing has happened yet. Expiry in APPLYING or later
never does, because cloud APIs do not check who still holds a lease and the
lost process may still be running. Those become QUARANTINED and need
`recover`. Entering APPLYING is itself a compare-and-swap on the epoch, so a
paused process that wakes up late cannot start. The epoch that a process
compares with is the one that its own reservation stored, taken from the
registry that the reservation wrote. It is never read again: a process that
pauses right after its reservation, while another retries the transaction,
would read the epoch of the other and go on beside it. A retry of a PARTIAL transaction
is the exception to the first rule: its first attempt changed something, so it
keeps the old footprint too and falls back to PARTIAL, never to ABORTED. Leases compare clocks of
different machines, but skew can only release or quarantine early; it cannot let
two conflicting applies run. A report passes the end of a lease on where
waiting for it can end a wait (`not_before` of a next action, 13.11, "When to
try again").

A command that is told to go on with a QUARANTINED transaction does nothing
and says so in one way: an apply that continues it (`-tx`), a rollback of it,
and its landing, by its ID or by its pull request, end `blocked` (exit code
3), with the finding `IN_DOUBT` and the next action `recover` with its
command. None of them plans or changes the registry, and a transaction whose
lease has run out counts as the next reservation will see it. Where the lease
runs out only while an apply with `-tx` plans, because another apply had the
transaction and fell silent, the reservation of that apply finds it
QUARANTINED: the answer is the same, with a plan made and nothing reserved or
applied. A reservation
that such a transaction is in the way of keeps its conflict finding, with
`recover` as the next action for that transaction before `wait`: waiting
does not end it. So an apply or a rollback with `-wait` does not wait for
it. It answers at once, as one without `-wait` does, and takes no ticket,
since a ticket that is old enough is in the way of others (see "Fairness").
That is so as well where other transactions are in the way that move by
themselves: once those had landed, the QUARANTINED one would still be
there, and the answer would only come later. If the transaction that a run
waits for becomes QUARANTINED meanwhile, the run ends with the next
question, and that step gives up its ticket. Up to v0.6.0 such a run waited
for all of its time. The `wait` that follows has it as well. Recover does not
release what the transaction holds: it leaves it COMMITTED or PARTIAL, and it
is in the way until it has landed, so the same command right after recover
is blocked again. Every finding that names the transactions in the way has
its next actions from the same place: the conflict, `EXCLUSIVE_CHANGE` for a
plan that could not be made, `STATE_DRIFT` for resources that a plan does
not find, and `NOT_SETTLED` from reconcile. A QUARANTINED transaction of the
pull request that asks is recovered and not waited for, since it ends with
the merge: the message says to run the command again after recover, and
the next actions have no `wait` for it. For one of another pull request the
landing that is waited for is that pull request's to bring about: its people
or its jobs retry the apply or merge, and land, so the wait can be one for
people, and the message says so. Where a person has to decide as well
(`ask_human`, as for a COMMITTED transaction of the pull request that asks),
`recover` still comes first.

A landing by pull request (`land -pr`) can find a transaction of the pull
request that can land, or has landed, and another one that is QUARANTINED.
Transactions of one pull request block each other like any two, since a
reservation leaves out only the transaction that it continues. So the two
are side by side in two cases. The first has landed before, as with `land
-unmerged` so that a later commit of the pull request could be applied (13.11):
it holds nothing, and the apply of the later commit, which was cut off, can
hold the same resources. Or they hold different resources, where the later
apply wrote nothing that the first holds. After the merge the landing takes
the first, as the newest that can land or has landed: it lands it, or only
moves its record to the commit of the merge. It names the other in a finding
`IN_DOUBT`, with `recover` and its command, and the result is
`needs_attention` (exit code 4): the landing is done, and a job that lands
must not be green while an apply of the pull request is cut off. Refusing the
landing would protect nothing. It releases the footprint of its own
transaction or nothing, the commit that it records says nothing of the other,
and the other keeps all that it holds until recover. A recover that cannot
settle it leaves it QUARANTINED, for a person (13.7); so every landing of the
pull request answers the same until that transaction is recovered and has
landed, or was released. A landing that is refused for a reason of its own
ends `blocked` and names the other as well, and so does the report of one
that fails: then nothing landed, and the finding says that the landing was
not done, not that it is. A landing by ID says nothing of a
transaction that it was not asked for.

**Forgetting.** Every command reads the registry as a whole, and every
reservation, change of status, and landing writes it as a whole. So it must not
keep what has ended. The compare-and-swap that grants a reservation, which every
apply makes anyway, also takes out transactions that are LANDED or ABORTED and
ended more than 24 hours ago. No other step does, and no command that only
reads. The time is not a setting: it is far longer than a plan or an apply in
the queue lives. At most 50 go in one step, those that released first, because
a coordinator may have to store a record of each before the swap (13.6); a
backlog, as an upgrade can find it, goes away over the next applies. What still
holds is never taken out.
- **Snapshots.** `floor` is the highest position at which a transaction that
  was taken out had released. A reservation with an older snapshot is refused
  as stale, because what it could conflict with is not known any more. It is
  planned again, and the new snapshot is never older than `floor`. This is
  sound whichever transactions are taken out: each of them released at or
  before `floor`, so none ran beside a snapshot that is still accepted. An
  ABORTED transaction raises `floor` as well. It would not have to, but this
  way `floor` also says what is missing: every transaction that released after
  it is in the registry.
- **The base commit.** The commit that a landing recorded (13.1, "Snapshot
  order") would go with the transaction, and a clone that was last fetched
  before that landing would pass for a fresh one. So when a LANDED transaction
  with a recorded commit is taken out, the registry keeps that commit, the ID,
  and the pull request in a field of its own, `forgotten_base`: those of the
  landing that released last among all that were ever taken out. The check of
  a base commit includes it. It is one commit and not all of them. It stands
  for the others where the commit of a later landing contains those of the
  landings before it, which holds for a base branch with a linear history
  whose landings run in checkouts that are up to date. Where it does not, as
  with two landings whose checkouts were made in the other order, or with a
  commit that was recorded from a side branch, a base commit can lack the
  commit of a forgotten landing and pass. That is a clone that was not fetched
  for more than a day.
  Landing a transaction again corrects the record of one that the registry
  still has, and not `forgotten_base`; `tfbraid recover -forget-base` removes
  that with all other records (13.1).
- **The history** (13.6) keeps what the registry forgets. It does not have
  the commit of a landing: the check reads the registry alone. A command whose
  answer depends on what has ended goes there when `floor` says that the
  registry is not enough: rollback for the dependents (13.8), reconcile for the
  causes (13.9), and every command that is given a transaction, for that one.
  `land` by pull request looks back 30 days, so that a job that is run again
  finds that it is done.
- **Whether the history is whole** can be told, because every position of the
  log is the commit or the release of one transaction. If a position has none,
  a record was deleted. What cannot be told then is said: a rollback is
  refused, a cause is `unknown`.
- **An ID is used once.** `apply -tx` with an ID that the registry does not
  have is refused, because reserving under it would write over the history of
  the transaction that had it.
- **Older versions.** tfbraid v0.1.0 looks for dependents in the registry
  alone, and would roll a transaction back without seeing those that are gone.
  So the swap that first takes one out raises the version of the format from 1
  to 2, and v0.1.0 refuses to work with that registry from then on. Until then
  both versions can share a scope in S3. A SQLite log is refused by v0.1.0 as
  soon as a newer version has opened it (13.3).
- **Version 3.** The commit of a landing (`landed_sha` of a transaction) and
  `forgotten_base` are fields of the registry value that tfbraid up to v0.2.1
  does not know. Such a version reads a registry without them and writes it
  back whole, so it would drop them, and the check of 13.1 with them, with
  every reservation and landing of its own. So the swap that first records a
  commit raises the version of the format to 3, and v0.2.0 and v0.2.1 refuse
  that registry from then on, in every command ("registry format 3 is not
  supported"). A registry in which no landing has recorded a commit stays at
  version 1 or 2, and older versions go on with it: a landing by an older
  version records nothing, and nothing is lost by it. Version 3 says nothing
  about forgetting; `floor` does. The fields
  are in the registry value only: no table of the SQLite log has them, and its
  schema version is not changed by them.
- **Version 4.** The stored mode (`mode_changes`, 13.9) is a field of the
  registry value that tfbraid up to v0.2.8 does not know. Such a version would
  drop it with its next swap, and would reserve as if there were no strict
  mode. So the swap that first switches to strict mode raises the version to
  4, and those versions refuse the registry from then on ("registry format 4
  is not supported"). A registry that never switched stays at its version. A
  switch back does not lower it: the record of who switched and where the
  count begins must survive. Version 4 and a record of a switch go together,
  in one value and one swap; a registry with one and without the other was not
  written by tfbraid, and nothing is reserved in it. The trick of the field
  `index` (13.6), which an older version takes back by leaving it out, does
  not work here: a missing `index` means the slow and safe way, and a missing
  mode would mean the unsafe one. This version reads 1 to 4.

**Approval.** An approval is of a plan and of the commit that the plan was
made of. It binds to the plan digest, a SHA-256 over these things:
- **The writes:** sorted addresses, actions, changed paths, and keyed digests
  of planned values.
- **The moves:** the two addresses of every object that the plan moves
  (13.1). A move changes the state, and one that changes nothing else is
  among no writes. A plan without a move has the digest that it had before
  moves were part of it.
- **Another provider** (13.1), only where no tree is covered, as for a rollback
  and a repair: the address, the provider that the state names, and that of the
  configuration. For a change the tree says it. A plan without one has the
  digest that it had before.
- **What another provider found:** the address and a keyed digest of each object
  that was read through another provider (13.1), is not what the state has, and
  is not written. No plan shows it, and the commit puts it into the state. If
  the provider finds another object by the time of the apply, the plan is
  another one.
- **The content of the change:** the ID of the tree of the head commit. No
  plan shows what a provisioner, an `external` data source, or an action of a
  provider runs, nor the scripts and files that those read, so two commits can
  have one plan and do different things. It is the tree and not the commit:
  what is approved is the content, whatever its history and its messages. And
  it is the tree of the head as it is, not of its merge into the base: the
  base branch is trusted, and an apply is not stopped because it moved on.
- **The losses that are accepted** (`-accept-loss`), by address. The writes are the
  same with them and without, and whoever approves has to have seen them (13.1).
- **What the filters of git made of the files** (13.7, "Filters"). The tree
  has a pointer where the workspace has a script from Git LFS, and what a
  filter gives can change while the commit stays the same: by another command
  in the git configuration, for example. So the digest has the path and the
  SHA-256 of the content of every file of the checkout, submodules included,
  that is not as the commit has it and whose content the commit does not fix:
  what a driver gives, `ident`, `working-tree-encoding`, and a file of Git LFS
  whose pointer has an extension. This part is keyed, since a filter can
  decrypt. Two kinds are left out, so that an apply is not stopped when the
  base branch changes such a file:
  - a file that differs from its blob in line endings only, LF against CR LF; a
    CR anywhere else is a difference. A line ending can change what a script
    does: after a backslash, CR LF does not continue a line. So the digest has
    the setting in place of the files: which of `core.autocrlf` and `core.eol`
    of the git configuration makes a checkout write CR LF, for the repository
    and for its submodules, by the rule of git, and nothing where none does;
  - a file whose blob is a pointer of Git LFS without extensions, if what was
    written has the hash and the size of the pointer. tfbraid computes both
    itself. Content that does not have them ends every command that makes a
    checkout with an error (13.7, "Filters").

  Where nothing is left there is nothing to add, and the digest is the one
  that it was before.
- **What init fetched** for the private workspace of the head (13.7), and no
  commit pins: the address and the version of each provider, as the lock file
  has them after init, and each module that init downloaded, with what the
  manifest of the engine says of it (the call, the source, the version) and
  every file of the download, by path, by whether it can be run, and by
  content. A provider that is released, or the branch or tag of a module that
  moves, between an approval and its apply makes the plan another one. This
  part is keyed like the values, because the source of a module can hold a
  token. Providers that only the state needs are among them (13.7,
  "Providers of the state"). Without providers in the lock file and without downloaded modules
  there is nothing to add.

Apply re-plans and compares. Same digest: proceed, even if unrelated state
moved or the base branch did. Different: PLAN_CHANGED, with nothing reserved
or applied and no provisioner run; the report has the digest of the plan as
it is, and the commit. Plan files hold secrets, so none is stored between
jobs.
- **The commit is named.** With `-digest`, `apply` takes its head as the ID
  of a commit, whole: the one that the approved plan reports as `head_sha`,
  and its comment beside the digest. A branch, `HEAD`, the ref of a pull
  request, and a short ID are refused with PLAN_CHANGED. Such a name can
  stand for another commit by now, and to plan it is to run its providers and
  external programs, with the credentials of an apply, before the digest
  could say that the plan is another one. The refusal names no commit and its
  next action has no command: the commit that the name stands for now is the
  one that must not be taken for the approved one. With `-auto-approve`
  nobody approved a commit, and a name is taken as it is.
- **No approval yet.** An apply that is given neither `-digest` nor
  `-auto-approve` is a question, in the three commands that apply alike
  (decided 29 December 2026): it plans, and answers `blocked`, exit code 3,
  with `PLAN_CHANGED`, the transaction as `PLANNED`, and the digest. Nothing
  is reserved, no place in a queue is taken, nothing is applied, and no
  attempt is measured. For a change the report has what an approval takes from
  the report of a plan: the writes, the digest, `head_sha`, and `apply_command`, and the next action `reapprove` has the same
  apply as its command, so that an agent has the commit and the digest in one
  answer. It is not the whole report of `plan`: the apply ends before it asks
  what the coordinator would answer to a reservation, so it has no forecast of
  conflicts and no `mode`. The head may be a name there, since no approval binds a commit yet;
  the command names the commit that it stood for. A change with nothing to do
  has nothing to approve, as its plan has no digest: it ends `ok`. Up to
  v0.7.0 an apply without either was an error of usage, exit code 1.
  `-digest` together with `-auto-approve` is an error in all three, and
  nothing is planned: one says which plan, the other says any, and a caller
  that gave a digest must not have it passed over. Up to v0.7.0
  `-auto-approve` won.
  - *The object decides, not the form.* The head must have the form of a
    full ID, 40 or 64 lowercase hexadecimal digits, and git must resolve it
    to that very ID. In a repository of SHA-1, 64 such digits are a name that
    a tag or a branch can have; and the ID of an annotated tag is that of an
    object that names a commit. Both are refused like a name. An ID that the
    clone does not have is an error of git, from the plan.
  - *When.* The command asks before it reads the configuration of the base
    commit and before it opens the coordinator, which for SQLite makes a
    file and for S3 can write the digest key. It reads the repository for
    that, to resolve the head, and nothing else. `Apply` asks again as its
    first step, and the plan asks a third time where it resolves the head
    for use, before any commit is read, anything is staged, or an engine
    starts: that answer is the one that counts, should a tag of the name
    appear in between.
  - *What git reads for an ID.* Every git command of tfbraid runs with
    `GIT_NO_REPLACE_OBJECTS`: a clone can hold `refs/replace`, which make git
    read another object under an ID. And the merge of a head into its base
    takes its attributes, such as `merge=union` for a path, from the base
    commit (`GIT_ATTR_SOURCE`). By itself git reads `.gitattributes` from the
    work tree, which in the job of an apply is the checkout of the change. A
    git older than 2.41 does not know the variable and reads the work tree.
- **A loss that is accepted** (`-accept-loss` of plan and apply, 13.1, "An object
  that is not found") is in the digest by its address. The writes are the same
  with it and without, and only the plan with it says what is given up. A plan
  without one has the digest that it always had. A rollback refuses by the
  addresses of its own option, as before.
- **The retry** of a PARTIAL transaction has the head that it had, and so the
  same tree: the digest of `tfbraid plan` with its pull request is the digest
  of the retry, as before (13.7).
- **Where the base branch alone supplies what runs,** the digest covers no
  tree. The repair of reconcile (13.9) plans the base commit against itself.
  A rollback (13.8) plans the base branch without the change of a
  transaction: a commit that tfbraid makes from the base commit and from the
  two commits that the transaction recorded, which the log has as IDs and
  which were applied on an approval of their own. Neither command takes a
  commit by a name from outside the base branch, so neither has a commit to
  be given in full. What init fetched is covered as for any plan. Recover
  plans the recorded commits of its transaction again, and takes no digest.
- **A note says what an approval is of.** A plan whose apply runs what no plan
  shows carries OPAQUE_EFFECT as a note, with the addresses (13.4): whoever
  approves the plan approves the commit as it is. An apply that ends with
  PLAN_CHANGED carries it too, since its report is the plan to approve now.
- **Digests of older versions.** Up to v0.2.4 a digest covered the writes
  alone. Such a digest of a change matches no plan any more: the apply
  answers PLAN_CHANGED and shows the digest to approve. The digest of a repair
  or a rollback that fetches nothing is the one that those versions made. Up to
  v0.2.8 a digest did not cover what the filters of git made: where a filter
  changes a file, or the git configuration writes CR LF, it matches no plan any
  more.
- **Limits.**
  - The files that a driver made are those of the checkout, which is the head
    merged into the base. So a change of such a file on the base branch makes
    the plan another one, although the base branch is trusted; the log of the
    apply says so and names the files. A change of a file of Git LFS or of line
    endings there does not.
  - A line ending can change what a script does, and two ways to change one are
    not in the digest: a file of attributes outside of the repository
    (`core.attributesFile`, `info/attributes`), and `eol=crlf` in a
    `.gitattributes` that the base branch brings. The log names each file whose
    line endings were converted.
  - Repair and rollback bind no files and no setting, as they bind no tree. A
    file of Git LFS that was replaced in the clone is an error for them as for
    every command; one whose pointer has an extension cannot be checked, and
    they do not notice.
  - What init fetched runs for the plan before the digests are compared. If a
    provider has a newer version, or the branch of a module moved, since the
    approval, that provider is started and an `external` program of that
    module runs, once, with the credentials of the apply; then the answer is
    PLAN_CHANGED, and nothing is applied. A commit that pins what it fetches
    closes this: a lock file in the commit, whose hashes the engine checks
    before it starts a provider, and modules named by a commit or by an exact
    version of a registry.
  - Of a provider the digest has the version and not the content: which
    hashes the lock file records depends on the platform and on where the
    provider came from, so a digest of them would differ between two runners.
  - Of a module that git downloaded, the directory `.git` is left out: it
    differs from one download to the next. A change that reads code out of
    it is not bound.
  - A module at a path outside the repository, the inputs outside git (13.7),
    and whatever the code of a change fetches while it runs are not covered.
  - The ID of a tree is as strong as the hash of the repository: SHA-1, with
    the collision detection of git, unless the repository uses SHA-256.
  - A plugin cache that jobs share on a runner that is kept between them
    (`TF_PLUGIN_CACHE_DIR`) is a place that the code of an earlier job could
    write: a provider binary that was changed there has the version that the
    digest takes for the same. A lock file in the commit closes this as well,
    because the engine checks a cached provider against its hashes; without
    one, do not share the cache between jobs that run code of pull requests.
  - The digest and the commit bind what is applied to what was planned for
    that commit. They do not make the report of a plan true: see 13.10, "What
    a job reports".

**When to apply.** `apply_on: pr` (default) applies before merging, so a failed
apply is fixed in the PR and never reaches the base branch. The reservation is
held until `land` releases it, and `land` is to run when the PR has merged;
otherwise another PR, whose configuration does not have the change yet, could
plan to undo it. After the release, what keeps such a plan out is the commit
that the landing recorded: a base commit without it is refused (13.1,
"Snapshot order"). `land` asks git, and no hosting service, whether the commit
that it records has the change. If it certainly does not, nothing is released,
unless `-unmerged` says that the person knows; if the clone cannot tell, it
lands with a note (13.7, "The merge").

The binary does not merge: `apply` runs the code of the change, and a token
that it has is one that this code has (13.10). In GitHub Actions the merge is a
job of its own after the apply, with `command: merge` of the action, and the
landing is the job after that (13.7, "Merging"). Elsewhere a person merges, or a
program of the user.

`apply_on: merge` is to apply from the base branch instead, with the landing
directly after the commit. It is not built, and is refused. It needs another
notion of a change than the comparison of head and base: a merged change adds
nothing to the newest base branch, and the commit before the merge is refused as
a base once anything else has landed. [ADR 0010](adr/0010-merge-in-a-job-of-its-own.md)
has what it needs. `reconcile -apply` applies what is merged until then (13.9).

So the apply comes before the merge. A pull request that is merged first is
in its base branch, and an apply of it has nothing to compare. Unless a
transaction of the pull request applied that head, the plan of the base
branch decides: where the state lacks what the base branch says, the apply is
`blocked` with `MERGED_NOT_APPLIED`, and `reconcile -apply` is what applies
the base branch (13.1, "A head that the base has already").

### 13.3 Transaction log schema
[internal/coord/sqlite/schema.sql](../internal/coord/sqlite/schema.sql) is the
normative schema.
[internal/coord/postgres/schema.sql](../internal/coord/postgres/schema.sql) has
the same tables for Postgres; it says what differs, and 13.6 why. Its principles:
- One `registry` value decides everything; the other tables are history, written
  in the same database transaction. PLANNED and WAITING hold nothing, so no
  transaction is recorded in them. What a run that waited or was refused leaves
  is its attempt, below.
- Footprint keys, written addresses, digests, and events only. **No attributes**:
  state can contain any secret, and the log is read more widely. One kind of
  value is there all the same: the ID of an object, in the events of the engine
  (recover imports by it) and in the keys on real objects (13.5). For some
  types the ID is itself a secret value.
- `tx_events`, the journal, is append-only. An event is written when the
  engine reports it: the start of an action on a resource, its end, or its
  error. The engine does not wait for the log, so an action can be under way,
  or over, before its start is stored. An event that the log does not take is
  a warning: the apply goes on, and the journal lacks the event. What is
  durable before the first action is not the journal but the list of what the
  transaction writes (`tx_writes`, below), beside its reservation: if that
  list cannot be stored, nothing is applied. So after a crash every address
  that the transaction may have changed is known, and the journal says of each
  how far it got, as far as its events were stored. `recover` goes by what the
  journal has, and does not read its silence as "not begun": a create that
  has no event in it counts as not begun only if the journal is known to be
  complete (13.7).
  Nine kinds of event describe no action.
  - `journal_begun` and `journal_complete` are what the journal says about
    itself. An attempt is one run of the engine under one reservation, and it
    is named by the epoch at which it holds the transaction (13.2). Before
    APPLYING, the apply appends `journal_begun`; if the log does not take it,
    nothing is applied and the reservation is given up, as for the list of
    writes. When the engine has ended, however it ended, and every event that
    it reported was read and stored, the apply appends `journal_complete`. If
    an event was refused, or if the output of the engine was not read to its
    end because something that the engine had started still held it, it does
    not, and warns; if the mark itself is refused, that
    is a warning, too. Both events have no address, `epoch` in the column of
    the ID key, and the epoch in the column of the ID. Neither makes the
    engine wait: one is written before it starts and one after it ended.
  - `approval_checked` says what an attempt was approved for (13.10). It
    follows `journal_begun`, before APPLYING, and like that event it has to
    be stored or nothing is applied and the reservation is given up. It has
    no address, `approval` in the column of the ID key, and a JSON object in
    the column of the ID: `epoch`, `by` (`digest` or `auto-approve`), `base`,
    `head`, `tree` (the tree of the head commit), `merged` (the tree of the head
    merged into the base, which is what runs; absent in an event of a version from
    before the field, and passed over by one), `plan_digest`, and
    `fetched`, the keyed digest of what init fetched, as the plan digest
    covers it, absent if init fetched nothing, and `rebound`, the addresses
    that the attempt gives another provider (13.1), absent without any, and
    `inputs`, the paths of the files outside git that the attempt ran with
    (`-input`), never their content: an empty list without any, and absent in an
    event of a version from before the field, which passes it over. An
    apply, a rollback, and a repair of reconcile write it. Recover passes it over: it reads the
    journal by the types of its events, and this one is no event of the
    engine and no part of what an attempt says that it is about to write. It
    is an event like any other where events are counted (`journal_settled`,
    below).
  - `write_planned` is what an attempt says that it is about to write. After
    `journal_begun` and `approval_checked` and before APPLYING, the apply
    appends one for each
    address of its plan: the address, the planned action, in the column of
    the ID key `before@` and the epoch of the attempt, as `journal_begun` has
    it, and in the column of the ID the keyed digest of what the snapshot of
    the attempt has at the address, or nothing where the snapshot has no
    object. The snapshot is the shared state as the attempt found it, not the
    state of its own in which it read objects again. For an address to which
    the plan moves an object (13.1), where the snapshot has nothing, the
    digest is that of the object as the snapshot has it under the address
    that it comes from, without the key of its instance (below, "A digest"):
    what the attempt is about to change there is that object. The epoch is there so
    that an event which a process that had lost the transaction appends late
    is not taken for one of a later attempt. If the log does not take one of them, nothing is
    applied and the reservation is given up, as for `journal_begun`. For a
    first attempt the digest is the before-digest of the row in `tx_writes`,
    below; for a retry it is not, and only the journal has it. Recover reads
    from these events which addresses the last attempt planned, and what the
    state had there when that attempt began (13.7, "The last attempt").
  - `journal_settled` is what recover says about the journal. When a run
    ends with nothing in doubt, and has stored how each write went, it
    appends the event: no address, `events` in the column of the ID key, and
    in the column of the ID the number of events that the journal had when
    the run read it, which is the journal as it was when the run began. A
    later run reads nothing of those events for what is open (13.7). If the
    log does not take the event, that is a warning.
  - `state_base` and `state_kept` tie a state that was kept after a refused
    push to its transaction (13.7). They are written after the file, and
    their value is a keyed digest, in the column of the ID.
  - `accept_loss` says who ran `tfbraid reconcile -accept-loss` for an address that the
    transaction repairs (13.9), or an apply with `-accept-loss` (13.1, "An object that
    is not found"): the address, and the actor as in the next two.
  - `recover_run` and `release_run` say who ran `tfbraid recover` and
    `tfbraid recover -release` for the transaction: no address, `actor` in the
    column of the ID key, and `kind:name`, as `-actor` said, in the column of
    the ID. The command appends it before it takes the transaction over or
    releases it, and if the log does not take it, it does neither. So the event
    says that somebody ran the command, not that it got through: what came of
    it is the status and the writes. That holds where the swap after it is lost
    and where the process is killed in between. `land_run` says the same of
    `tfbraid land`, for a transaction that the run found committed or partial
    and is about to end: it is appended after the outputs are settled, as the
    last thing before the release, and a landing that cannot append it
    releases nothing. It stays where the release after it does not happen: the
    log refuses it, the process is killed, or another landing of the same
    transaction got there first, which leaves one event of each run and one
    release. So the event names a run that set out to end the transaction,
    and not the run that ended it. A run that only corrects
    the record of a transaction that has landed appends none. It comes that
    late, and not for every transaction, because v0.5.0 and older do not know
    the type and take it for an event of an attempt. Their `recover -state`
    wants the kept state to be the last event, so a landing that fails while
    it settles must leave the journal as it was. And their `show` takes any
    such event for a journal: for a repair that only read resources again,
    which has none, it would report the writes as missing. So a journal
    without an event of an attempt gets no `land_run`, and who landed such a
    transaction is not on record. What is left: a landing that is killed, or
    whose swap is refused, between the event and the release leaves a
    transaction that still holds with `land_run` as its last event, and the
    older `recover -state` then refuses a kept state as older than what was
    applied. `status -actor` does not list who landed: it reads a journal
    only where recover can have been, and would have to read that of every
    transaction that landed. Whatever
    concludes something from the journal reads it without them
    (`attemptEvents`), because some of that goes by where an event is: that
    `state_kept` was stored last, and that the `state_base` events stand right
    before it (13.7). A count in a `journal_settled` mark is translated with
    them; the mark itself counts the events as they are stored, so every
    version reads the same journal. A recovery by an older tfbraid left none of
    these events. Older versions pass over the two types by name: the releases
    v0.2.2 and v0.2.7 were run against a journal that has them, in recover
    without `-state`, land, rollback, reconcile, and export, with the same
    results as without them. **One thing they cannot do:** `recover -state` of
    v0.2.2 to v0.2.8 wants `state_kept` to be the last event, and refuses a
    kept file as "older" once a recover of this version has run for the
    transaction. Use this version, or a newer one, for `recover -state`.

  The type of an event is free text in every coordinator, so these kinds
  needed no new schema version. A journal that an older tfbraid wrote has
  neither `journal_begun` nor `journal_complete`, and is never known to be
  complete; one from before `write_planned` and `journal_settled` is read as
  it was before them (13.7).

  An event has a number in its store: `n` of `tx_events`, and in object
  storage the name of its object, `tx/<id>/events/<number>.json`. tfbraid
  counts them from 1 in the order of the journal; where somebody deleted an
  event, a number is left out. Nothing is decided by a number. The coordinator
  gives the journal with them (`Journal`, 13.6) to `tfbraid show` (13.11), so
  that a person finds in the store what the command printed. An object in the
  directory of the events whose name is no number of tfbraid is read as an
  event all the same, as before, has the number 0, and comes before the
  numbered ones: a mark of recover counts events from the start of a journal
  (13.7), so what is appended later has to come after all that was counted.
- `released_seq` orders transactions; state serials do not. A push can advance
  the serial by more than one, and outside writers advance it too.

**What a transaction wrote.** `tx_writes` has one row for each address that a
transaction writes: action, changed paths, rollback class, a digest of what the
state had there before, a digest of what the apply left, and the outcome. The
holder stores the whole list twice, and each time replaces what is there:
- Before APPLYING, with the before-digests from the snapshot and no outcome. If
  this cannot be stored, nothing is applied and the reservation is given up:
  after a crash only the log knows what was there before, and rollback (13.8)
  and reconciliation (13.9) need it.
- After the commit and before the final status, with the after-digests from the
  private state and an outcome for each address: `applied`; `failed` if the
  engine reported an error for it, or ran only one half of a replacement;
  `not_started` if the engine reported no start of it and its state has at
  the address what it had before the apply; `in_doubt` if it began and no end
  was seen. If this cannot be stored, the apply is done all the same: it
  warns, and the outcome stays empty.
  A write without a start whose address the state of the engine has changed
  is `applied`, or `failed` for a replacement. That is how a write shows of
  which the engine reports no events, such as an object that is taken out of
  the state; and it is what an update gets that was not begun when the
  engine wrote a new list of dependencies to the instance all the same. For
  an address to which the plan moves an object (13.1), what the state had is
  the object under the address that it came from, by its digest without the
  key of the instance ("A digest", below): the engine has the object under
  the new address from the start of its apply, and the move alone is no
  change of the object. Compared by address, every such write looked changed,
  and one that was not begun was recorded as `applied`.
  An apply that records `in_doubt` does not end PARTIAL: its engine ended
  without an end, and the transaction is left to recover (13.7, "An engine
  that ends without an end"). Where such an apply commits nothing at an
  address, the outcome is `in_doubt` whatever was seen, and the after-digest
  is that of what the state had: `applied` with that digest would read as
  settled.

A digest is `hmac-sha256:` and the hex HMAC-SHA-256, with the digest key of the
coordinator (13.10), over the objects that the state has at the address: each
instance object of the state file in one form for one content, followed by a
line break; the current object and deposed ones in the order of the state. The
form is the JSON of the object written again by `encoding/json` of Go: the
keys of every object, nested ones too, sorted; no space between anything;
every number with the digits that the file has; lists in their order; and
strings as that package writes them, with `\u003c`, `\u003e`, and `\u0026`
for `<`, `>`, and `&`. So the digest is of the content and not of the bytes:
an engine that writes an untouched instance again with its keys in another
order, or with other space, leaves the digest as it is. No object gives the
empty digest. So a digest in the log equals the digest of an address in any
later state exactly if the objects have the same content in that form.
The coordinator refuses anything else in a digest column.

The key of an instance (`index_key`) is part of its object in a state file, so
the digest of an address changes when an engine moves the object to an
instance with another key, or to one without. Where an object has to be known
again after a move, the digest is taken without that key: the same form, with
`index_key` left out of each object. An object under `w`, under `w[0]`, and
under `module.m.v["k"]` has one such digest as long as nothing but its place
changes, and for an instance without a key it is the digest of the address.
Only the journal has such digests, in `write_planned` (above), and recover
compares the state with them (13.7, "The state decides first").

The address under which an instance of a state is looked up is built from the
state file, and has to be the address that the engine writes into a plan. For
an instance with a string key that means the quoting of HCL, not that of JSON
or Go: a dollar or percent sign before an opening brace, which would begin a
template, is doubled, and a character that cannot be printed is written as
`\uXXXX`. With any other spelling the instance of the plan is not found in the
state that the apply left, and would be missing from what is committed. A
reference in the configuration to one instance, by a constant key, is written
in the same way: it reads the address that a plan gives the write of that
instance, and with another spelling the read would meet no write.

A write to an object that the plan moves (13.1) has its row under the new
address, where the engine reports it, and the digests are of that address:
before the transaction the state had nothing there. The address that the
object left has no row, and a move that changes nothing else has none at all.
A row says what an engine did to an object, and the actions that it can name
are part of the stored format; a move is none of them. So no row says what
the state had under the old address, and a rollback does not compare it
(13.8). The journal of the attempt says what the moved object was, for a
write to it (`write_planned`, above).

`not_started` says that the change of the last attempt was not begun. It does
not say that the transaction left the address alone. A plan that moves an
object puts it under the new address whether the change of it began or not,
and an earlier attempt can have created an object at an address that the
retry planned again and did not get to. The digests of the row say so: there
was nothing before the transaction, and there is an object now. A rollback
counts such a row like one whose write started (13.8). Where the state had an
object before, another after-digest tells less, and is not read in this way:
reading an object again changes what the state has of it (13.1 step 5, and
recover), and that is no write of the transaction. So one case is passed
over as before: an earlier attempt changed or deleted an object, and the
retry planned the address again and did not begin.

An address has one row, with the action of the current object if a deposed one
is written beside it. A retry of a PARTIAL transaction continues the list: an
address keeps the before-digest of the first attempt, which is what was there
before the transaction, and a row that the new plan no longer changes stays as
it is. What the state had at an address when a later attempt began is not in
the row: the journal of that attempt has it (`write_planned`, above). A row
that the new plan changes again gets the action and the changed paths of that
plan, and the stricter rollback class of the two, unless the earlier attempt
left the address alone (`not_started`, and no object there that was not there
before): the class says what undoing the transaction costs there (13.8), and
that includes what the earlier attempt did. An object that a `moved` block
brought to an address is found there by the retry, whose plan of it is a plain
change; the row stays lossy.

**After a crash.** A process that dies during the apply leaves the rows without
an outcome. `recover` (13.7) stores the list again, after it has committed what
it found and before the transaction can end. The before-digests stay. Each
after-digest is that of the state that recover committed, which at an address
that recover left in doubt and did not write (13.7, "The state decides
first") is what the state had there. Each outcome
comes from the journal and from a plan of the written addresses that recover
makes once it has read the real objects again:
- `applied` if that plan has nothing left to do at the address, or the journal
  has an end without an error for it;
- `failed` if the plan still changes the address and the journal has an error
  for it, one half of a replacement, or a start without an end: reading the
  object again showed that it did not get there, and the state has what
  happened;
- `not_started` if the plan still changes the address and the journal has no
  event for it;
- `in_doubt` for what recover reports as IN_DOUBT, whatever the plan says.
  That includes a planned creation that has no event in a journal which is
  not known to be complete (13.7, "A creation without an event").

Where recover looked for the object of a create without a recorded end, or
without any event, and got a certain answer (13.7), that answer stands in for
what the journal lacks. An object that exists counts as a create that began
and ended, so the outcome is `applied`. One that does not exist counts as a
create that never began: the outcome is `not_started`, or `failed` for a
replacement whose delete ran, which is one half of a replacement. The journal
itself keeps what it has. The state stands in for the journal in the same
way: an object at the address of a create where the state had nothing before
the transaction counts as a create that began and ended, whether the journal
has its events or not. So does the object of a replacement that the state
settles (13.7, "The state decides first"): it stands for the create of the
replacement. Nothing stands for its destroy but the journal. With the end of
the destroy in the journal the outcome is `applied`; without it, it is
`failed`, one half of a replacement, unless the plan has nothing left to do at
the address: nothing says what became of the old object.

Recover never says less than the record already does. The journal can lack
events that the apply itself saw, and the apply may have lived to store its
outcomes, as it does when the backend refuses the push. So an outcome that is
on record as `applied`, `failed`, or `in_doubt` is not replaced by
`not_started` because the journal has no event. Only where recover looked for
the object and the provider said that there is none does `not_started` stand,
whatever was recorded. Nor is a creation that is on record as `in_doubt`
replaced by `failed`, which says that the state has what happened, unless
recover looked or the journal has the end of the creation with its ID. That
matters with the state that the apply kept (`recover -state`, 13.7): the file
has what the engine knew, and of a creation that the engine never ended it
knows nothing. A row has an outcome when recover reads it only if the
last attempt recorded it, an earlier run of recover did, or no attempt planned
the address again since: an apply clears the outcome of every address that it
plans (above).

If the plan cannot be made, the journal decides alone, as it does for an apply:
a start without an end is then `in_doubt`. The journal of a retried transaction
has the events of every attempt, so an error of an earlier attempt counts as
long as the plan has something left to do. That is how the outcome of a row
is told, which is about the whole transaction. Whether something is open, so
that an address is IN_DOUBT, is read from the last attempt and from what no
run of recover has settled (13.7, "The last attempt"). A transaction without
rows gets none: nothing knows what was there before it.

If the list cannot be stored, recover stops with an error and leaves the
transaction QUARANTINED, so that no transaction looks finished while the log is
silent about its writes. The state is safe by then, and recover is run again.
`recover -release` looks at nothing. It gives every row that has no outcome
`in_doubt` and leaves the others as they are, the `in_doubt` of an earlier
recover included: a person has dealt with them, and tfbraid has not seen how.
If that cannot be stored, the transaction is not released. `recover -show`
records nothing.

**Bound to the epoch.** The list is stored at the epoch at which the caller
holds the transaction (13.2), and at any other epoch the coordinator refuses it
and changes nothing. Recover takes the transaction over before it records, and
so does the release of a QUARANTINED transaction. A process that lost its
transaction and wakes up can therefore not replace what was recorded after it:
its second list is refused, it warns, and its final status is refused the same
way. The journal is not bound to the epoch: an event that such a process still
appends is accepted.

The final status of recover is bound like the list. Recover sets it at the
epoch that it took the transaction over with, never at the epoch that the
registry has at that moment: if a second recover took the transaction over
while the first worked, the first is refused as stale, changes nothing, and
ends with an error that says so. What it committed to the state stays, and the
second finds it there. `recover -release` of a PARTIAL transaction is
bound to the epoch at which it found the transaction, so it does not end an
attempt that began after the person looked. The release of a QUARANTINED
transaction is not bound: it is the word of a person about whoever holds the
transaction, and it takes the transaction over in the same compare-and-swap
that ends it.

`verifications` has one row for each log position that reconciliation has
compared up to: the serial of the state and the commit that were compared, and
what the run found, as counts of resource instances. Those are: how many were
compared; how many were not in the state as they really are, and how many of
those were repaired; how many were not as the configuration wants them; how
many differed and were skipped because a transaction was in flight; and of the
instances with a difference of either kind, how many were put down to a
transaction, to a change from outside, and to nothing that can be told (13.9,
step 6). With them are the IDs of the transactions that were at fault for a
difference (13.9), sorted and once each, without the addresses: which instance differed
is in the report of the run, not in the log. The rates of 13.9 are computed
from these rows and the transactions. A row that an older tfbraid wrote has the
counts of drifted and repaired instances only, and reads as zero and as no
transaction in the rest; in SQLite the columns came with schema version 4, and
an older log is migrated when a command opens it to write. The coordinator stores and returns
the rows, and refuses a second, different row for a position. `reconcile`
writes one at the end of every run that is not a dry run (13.9).
`tx_api_calls` is not written. The proxy of 13.5 sees the calls, and this version
leaves them unstored: what it did not predict is in the footprint and the report.

**Attempts.** `attempts` has one record for each run of `apply` that got as far
as asking for its reservation, or that was refused because its plan did not
have the approved digest. `rollback` and `reconcile -apply` leave one the same
way. It is there for the rates of 13.9, because a run that waited, was refused,
or planned again leaves no other trace. It is history only: nothing decides
anything from it, and the registry does not know it.
- **Fields:** an ID, which is a ULID of the time when the run ended; the ID of
  the transaction, which the registry does not know if the run was refused; the
  kind of the transaction; the kind of the actor, not the name; when the run
  began and ended; how long it waited in the queue, from the first refusal until
  the way was free or it gave up, which is zero for a run without `-wait`; how often it planned again because its plan was stale; the
  outcome; how long all its plans and the apply of the engine took; and the
  number of claims and of writes. No address, key, pull request, branch,
  commit, or name (13.10). The coordinator refuses anything else in the fields
  that hold text.
- **Outcomes:** `committed`; `partial`; `needs_attention`, applied but not
  committed, or left to recover because the engine ended without an end
  (13.7); `blocked`, another transaction was in the way; `plan_changed`, the
  digest was not the approved one; `stale`, the run gave up after three plans
  that were all out of date; `nothing_to_do`, the run planned again and what
  had landed left nothing to change; and `error`, the run ended in any other
  way with nothing applied, such as an interrupt in the queue, a lost
  reservation, or a second plan that failed or no longer merges.
- **Not recorded:** a run that ended before that point, because its plan
  failed, is not supported, or changes nothing; and a run without a digest and
  without `-auto-approve`, such as the first run of a rollback or an apply
  that asks for its plan. It asks what
  there is to approve, and had no approval that could have been invalidated.
- **Written once**, when the run ends, whatever the result and also after an
  interrupt. If it cannot be stored, that is a warning and never an error of
  the run: a measurement must not fail an apply that is done. The warning is
  on standard error, in the log of the run, and it is the only trace: no log
  has a row that was refused, so `tfbraid export` cannot say that one is
  missing. So the warning names the kind and the outcome of the attempt and
  says that the export counts one attempt less than there was. It has no
  name of the change. A process that is killed leaves none.

In SQLite the table came with schema version 5; an older log is migrated when
a command opens it to write, and has no attempts from before.

**The lists of words.** Three fields take one of a few words: the kind of a
transaction (`change`, `rollback`, `repair`), the kind of an actor (`human`,
`agent`, `system`), and the outcome of an attempt. Each has one list in Go:
`registry.Kinds` and `registry.ActorKinds`, which `registry.Reserve` checks and
which the attempt uses as they are, and `coord.Outcomes`. Every coordinator
refuses an attempt by these lists before it stores it. The words are repeated
in four places that are not made from the lists, and a test compares each with
them, so that a word in one place and not in another fails the build:
- the `CHECK` constraints of `transactions` and `attempts` in SQLite, read
  from the definition that SQLite itself has of the tables, for a log that is
  made now and for one that was migrated from schema version 2, the oldest;
- `export.schema.json`, where they are the properties that an export must
  have, and `report.schema.json`, where the kind of a transaction is an enum;
- the constants of the outcomes, which must all be in `coord.Outcomes`;
- what an apply can record: `attemptOutcome` in `internal/tx` returns only
  these constants, and every outcome of the list is one that it returns for
  some report.

*The constraints in SQL stay.* They cost a migration for every new word, and
they repeat what the coordinator checks in Go. They are kept because the file
outlives the program: they also hold against a tfbraid of another version and
against a row that somebody writes by hand, and the export counts by these
words. The cost is paid seldom, and the tests above make sure that it is not
forgotten.

*What a new word takes.* All of this in one change, or the tests fail:
1. The word in the list in Go, and for an outcome its constant.
2. A new schema version of SQLite. SQLite cannot change a `CHECK` of a table
   that exists, so the migration makes the table again: create it under
   another name with the new list, copy the rows, drop the old table, rename
   the new one, and make its indexes again; for `transactions`, which other
   tables refer to, with the foreign keys as SQLite's procedure for such a
   change says. `schema.sql` gets the same list and the new number. Without
   the migration every log that exists refuses each row with the new word,
   which for an attempt is only a warning of the run (above), and the rates
   count less than there was.
3. A new schema version means that every tfbraid that uses the file must be
   the new one: an older tfbraid refuses a log of a newer version. In object storage
   there is no constraint in the store, and jobs of two versions can go on
   side by side: the older tfbraid then refuses to record an attempt with the
   new word, with the same warning, and its export reads what the newer one
   stored without a check. It counts an outcome that it does not know under
   its word in JSON and leaves it out of the text for Prometheus, and it
   leaves out every attempt of a kind that it does not know. So the release
   notes must say that all jobs of a scope change version together.
4. The schemas in `docs/spec`, their examples, and the text of this section
   and of 13.9. A new property that an export must have is a change that
   consumers see; a new kind in a report is a new value of an enum, which
   needs a new `schema_version` of the report if consumers validate. A new
   property that a report may have and need not, such as `not_before` of a
   next action (13.11), needs none: the schema closes no object, and a
   consumer ignores a property that it does not know.
5. For an outcome: the case of `attemptOutcome` that gives it, and whether it
   counts for the block rate or the conflict rate (13.9).

### 13.4 Shared-resource classification

"Always block IAM" would serialize most application changes, since nearly every
one touches a role. Instead each class names the *domain* it contends on and
the mode. Two changes to different roles run in parallel; two to one role do not.

| Class | Domain | Mode |
|---|---|---|
| IAM role, policy, KMS key | the object | `w` |
| IAM attachments and inline policies | the role | `c` |
| VPC, subnet, route table, network ACL | the object, and its VPC | `w`, and `c` |
| Security group | the object | `w` |
| Security group rule (separate resource) | the group | `c` |
| Load balancer listener rule | the listener | `c` |
| DNS zone | the zone | `w` |
| DNS record | the zone, and name + type | `c`, and `w` |
| S3 bucket sub-resources (policy, versioning, …) | the bucket | `w` |
| State bucket, lock table, coordinator (not built: no rule names them, [policy-aws.md](policy-aws.md)) | whole state | `*` |
| Provisioners, `local-exec`, `external`, provider actions | one "opaque" domain per state | `w` |
| Anything not listed | the object | `w` |

This table is data: a versioned policy file ships with the binary for AWS, GCP,
and Azure core types, and a repository can override entries. A policy change is
read from the base branch, never from the PR it would affect. The rules for AWS
are written and listed, type by type, in [policy-aws.md](policy-aws.md), and
those for Google Cloud in [policy-gcp.md](policy-gcp.md), and those for Azure
in [policy-azure.md](policy-azure.md). The rules for Google Cloud follow the classes of the table: the
policy of a project or a service account in the place of the role, a network
in the place of the VPC, a bucket and what is in it, a zone and its record
sets. They were written from the source of the provider, and tried against no
project. The rules for Azure follow them too: a virtual network and its
subnets, a security group and its rules, a storage account and its containers,
a vault and what is in it, a zone and its record sets. They are checked
against plans that an engine made with the released provider, and tried
against no subscription.

**A type without a rule.** The last row of the table says what is known of such
a type: nothing but the object itself. So every write of it also claims the
type as a whole, with the key `real:<scope>/<type>/*` in mode `c`: one claim for
the type, however many instances the transaction writes. In aggressive mode it
is in nobody's way. In strict mode it is reserved as `w` like every `c` (13.2),
and changes to resources of the type run one at a time.
- A type has no rule if neither the built-in rules nor those of the repository
  name it with `type`. A type whose `same_as` names one without a rule claims
  that one. A rule with nothing but `type` is a rule: whoever writes it says
  that the objects of the type touch nothing else. It also lets reports show the
  IDs of the type (13.5).
- The claim is made in aggressive mode too, because what is reserved then must
  be met by a transaction that comes after a switch, and a create has no other
  key on a real object.
- The key has the form of the key of an object with the ID `*`. If there were
  such an object, it would block more and not less.
- Not covered: a transaction that tfbraid v0.2.8 or older reserved, and that
  still holds at the switch, lacks the claim. Its addresses and the IDs of its
  objects protect it as before.
- *What is not found for such a type.* Its writes claim the object by `id` and
  `arn` and nothing else. In aggressive mode two changes then run together
  that each create an object of one name, that change an object and what it
  belongs to, or that change one object through two types. Nothing before
  the apply sees these, and reconciliation is the first net for them, not
  the second. There are built-in rules for types of AWS, of Google Cloud,
  and of Azure, and not for every type of any of them. For every other
  provider this holds for all types.
- So a report says it. A plan, an apply, a rollback, and a repair of
  reconcile name the types of their writes that have no rule in the property
  `types_without_rule` of the report: the type under which the keys are made,
  sorted, each once, and all of them. The comment has one line with the first
  20 and the number of the rest, and says what follows; in strict mode it adds
  that such changes run one at a time. The types are those that have the
  claim above, and a change that holds the whole state has neither.
- It is a property and no finding. A finding is about this run: it blocks, or
  it is a note that whoever approves has to read for this plan. This is true of
  every change of the type until somebody writes a rule, it asks for no step,
  and nearly every plan of a provider without built-in rules has it. As a finding it would be in
  the way of the ones that count, and a new code is a new value of an enum
  (13.3). A property that a consumer does not know is ignored. The result
  and the exit code do not depend on it.
- A data source is not named. A read claims no real object, whatever the
  rules say, so a rule for its type would change nothing.

**The opaque domain** does not come from the policy file but from the
configuration. Its key is `real:opaque`, in mode `w`. No real object can have
this key, because the key of a real object has slashes. Nobody can tell from a
plan what a program does, so tfbraid does not try to tell which programs run
either. A transaction claims the key when:
- it writes an instance of a resource whose block has a `provisioner`, for every
  action and for a provisioner of any kind, whether the base or the head
  configuration has it;
- it writes an instance of a resource whose `lifecycle` block has an
  `action_trigger`;
- it deletes an instance while the head configuration has a `removed` block
  with a provisioner. The block is not matched with the address;
- a resource in its evaluated set (13.1) reads a data source of the type
  `external`, through any chain of locals, variables, module outputs, and other
  data sources.

Nothing is claimed for a resource with a provisioner that the transaction does
not write, for a provisioner that is added to a resource whose plan stays a
no-op, and for an `external` data source that nothing in the evaluated set
reads. A changed `action` block makes the change exclusive, like every block
type that tfbraid does not know (13.1), and a change that holds `*` does not
claim the key beside it. Two transactions that claim the key conflict with the
code `OPAQUE_EFFECT`. Like every key it is held until the transaction lands.
Not found: a resource type whose provider itself runs a program. To tfbraid
that is a resource like any other.

```yaml
# .tfbraid/policy.yaml
version: 1
rules:
  - type: aws_vpc_security_group_ingress_rule
    touches:
      - { attribute: security_group_id, as: aws_security_group, mode: c }
  - type: aws_route53_record
    touches:
      - { attribute: zone_id, as: aws_route53_zone, mode: c }
      - { attributes: [zone_id, name, type], as: aws_route53_record, mode: w }
  - type: aws_iam_role
    natural_key: [name]          # two creates with one name collide
    import_id: "{name}"          # and recover finds a role by its name
  - type: aws_iam_role_policy_attachment
    touches:
      - { attribute: role, as: aws_iam_role, mode: c }
    import_id: "{role}/{policy_arn}"   # its id is not what it is imported by
  - type: aws_s3_bucket
    natural_key: [bucket]
    stores_data: true            # a delete loses what the bucket holds
  - type: aws_db_instance
    one_way: [engine_version]    # an update of it cannot be undone
    rollback: { delete: irreversible, replace: irreversible }
  - type: aws_lb
    natural_key: [name]
  - type: aws_alb
    same_as: aws_lb              # another name for the same objects
    natural_key: [name]
  - type: aws_ecs_cluster        # referred to by its name or by its ARN
    arn_name: "arn:*:ecs:*:*:cluster/{name}"
  - type: aws_rds_cluster
    natural_key: [cluster_identifier]
    import_id: "{cluster_identifier}"
    import_check: [engine]       # clusters of other engines share the names
```

Every write claims the object itself in mode `w`, whatever the policy says. A
rule says what else holds for a type. All of its fields but `type` are optional:

| Field | Meaning |
|---|---|
| `type` | The resource type. There is one rule per type |
| `same_as` | Another type whose objects the objects of this type are: `aws_alb` is `aws_lb` under an older name. The keys of such an object are made under the type that the field names (13.5) |
| `arn_name` | Where the ARN of an object of the type has the name that others can refer to it by, as in `"arn:*:ecs:*:*:cluster/{name}"`. A value that names such an object is then claimed under the name as well, whichever form it has ("One object, two forms", below) |
| `lower_case` | `true` for a type whose names are one in upper and lower case, such as the identifier of a database. A value that names such an object is then claimed in lower case as well ("One name in several writings", below) |
| `dns_name` | The attribute that holds a DNS name in a zone, which can be written with and without the name of the zone. It must be one of several attributes in an entry of `touches` or in `natural_key` |
| `touches` | Other objects that an instance contends on, one entry each. `attribute` is the path of the attribute that holds the ID of the object. `attributes` is written instead for a domain that several values name together, such as zone, name, and type of a DNS record. One of them can hold a list: each element then names a domain with the others. `as` is the type of the object, or a name for the domain; every rule that touches it must use the same one. `mode` is `r`, `c`, or `w` (13.2). `unset: none`, beside `attribute` only, says that an argument which the configuration of a new object leaves out names nothing ("An argument that is left out", below) |
| `natural_key` | The attributes that name an object before it exists. Two creates with equal values for all of them collide |
| `default_parts` | The attributes of `natural_key` that stand for an object which exists when the configuration leaves them out, such as the default VPC for `vpc_id` of a security group. At least one attribute of the key must be left. Two creates then collide also where one of them, or both, leave such a part out (13.5) |
| `stores_data` | `true` for a type that holds data. Undoing a create is then lossy, and a delete is irreversible. So is a replace, because it contains a delete |
| `one_way` | Attributes whose update cannot be undone. An update that changes one of them, or may change one, is irreversible |
| `rollback` | A class by action: `create`, `update`, `replace`, or `delete` to `reversible`, `lossy`, or `irreversible`. It stands in place of what 13.8 gives for the action and `stores_data`. It does not lift `one_way`, which is the narrower statement. `forget` and `import` cannot be set: they stay lossy and reversible |
| `import_id` | The ID by which the engine imports an object of the type, as a template: `{path}` stands for the value of the attribute at that path, and everything else is taken as written, as in `"{name}"` or `"{bucket}/{key}"`. `recover` imports by it (13.7). Without the field an object is imported by the ID that the apply reported for it |
| `import_check` | Attributes that an object must have as planned before `recover` takes it for the one that a creation without a recorded end was to make (13.7). It is for a type whose names are shared with objects of another kind, such as the `engine` of a database cluster. Each is a text that the object itself has, not one inside another attribute. The field needs `natural_key` and `import_id` beside it |

**An argument that is left out.** For many arguments the provider reads back
what the cloud made of them. The plan of a creation that leaves such an
argument out shows its value as not known, which is what it shows for a parent
that a default stands for, too, and the change takes the whole state (13.5).
For some of them nothing stands for it: a network ACL without `subnet_ids` is
the ACL of no subnet. That is a statement about the provider and the API, and a
plan cannot make it. So `unset: none` makes it for one attribute of one type.
It counts only for a write that creates an object, a replacement included, and
only where the configuration does not have the argument, or sets it to nothing
(13.5, "An argument that is set to nothing"). A value that is not known
although the argument is there takes the whole state as before, and so does an
update. What a replaced object had is claimed from its values before the
change. The field is wrong where a default takes the place, such as the default
VPC for `vpc_id` of a security group: the claim that it leaves out would be
missed.

An attribute path is names joined by dots, with a number for an element of a
list: `vpc_id`, `vpc_config.0.vpc_id`. In an `attribute` of `touches`, one step can
be `*`, for each element of a list or set of blocks: `vpc.*.vpc_id` names what the
`vpc_id` of every `vpc` block names, as a list of IDs would. A list of blocks that is
not known, one ID in it that is not known, and one that is sensitive decide for the
whole entry as in a list of IDs (13.5). A path must fit the planned object of
the type. If the object has no attribute of that name, or has an object where
the path ends, the write gets no keys and the change takes the whole state
(13.5): a mistyped path must not pass for a parent that is not set. The plan
says so in a note that names the type and the attribute.

**The import ID** is for `recover` alone (13.7), which uses it in two ways.
An object that an apply created is imported by the template of its type
instead of the ID in the journal, because many types are not imported by
their `id`. And for a type that has a `natural_key` too, the template is how
recover looks for an object whose creation was cut off. The two fields
together say more than either: that an object which the import ID finds is
the only one with these values, so it is the one that the create was to make.
Both must therefore come from what the provider documents for the type: the
natural key is what the cloud keeps unique, and the import ID finds an object
by exactly that.

The template is filled in with the values that a plan of the applied
configuration has for the object, and with the ID from the journal for the
attribute that the journal names, which is `id` for nearly every type and
which no plan knows before the object exists. Only a single value that is
there can stand in a template. A value that the plan does not know, that it
marks sensitive, or that is null or empty, an attribute that the planned
object does not have, and a list or an object leave the template unfilled,
and what recover then does is in 13.7. A template has no way to write a
brace as text, and it must name at least one attribute: without one, every
object of the type would have the same ID, which is what a forgotten pair of
braces looks like.

The field does not change the version of the format. It is optional, and an
older tfbraid refuses a file that has it, as it refuses every field that it
does not know.

**Two types for one kind of object.** A provider can have two resource types
for one kind of object: a new name beside the old one, or a second type for
a variant that the same child resources manage. Without `same_as` the two
types give two keys for one object, and a child that touches the one type
does not meet a change under the other. With it the kind has one name:
- Every key that would be made under the type is made under the type that
  `same_as` names. That holds for the object itself by `id` and `arn`, for
  its natural key, and for an entry of `touches` in any rule that names the
  type with `as`. So it does not matter which of the two names a rule uses.
- The same key is made under the name of the type itself as well, in the same
  mode. Nothing waits because of it: whatever has that key has the first one,
  too. It is for transactions that were reserved while the type did not have
  the field (below).
- The natural keys of the two types meet only if both rules list the same
  paths, because the paths are part of the key, and the same `default_parts`. A test holds the built-in
  rules to that.
- The type that the field names has no `same_as` itself, and a type does not
  name itself. One file with such a chain is refused. A rule of the
  repository can still make a chain with a built-in rule, by giving `same_as`
  to a type that a built-in rule names. Each file is right by itself then,
  and nothing says which end counts. A write of the type at the start of the
  chain, or of a type that touches it, gets no keys and takes the whole state
  (13.5), with a reason that names the two types. A rule of the repository
  for the first type ends it.
- The field says nothing about what a create does. It is for a type whose
  create makes a new object. For a type whose create takes over an object
  that exists, see the built-in rules below.

Like `import_id`, the field is optional and leaves the version at 1: an older
tfbraid refuses a file that has it. A file without it means what it meant.

A type that gets the field later has its keys under another name from then on,
and under its own name as before. So a transaction that was reserved before
meets the new keys by the object, by its name, and by what belongs to it, and
two versions of tfbraid can share a coordinator while a type gets the field.
(Versions up to 0.4.1 made the first key alone. What one of them holds is met
by it.) One claim is not met: that on the type as a whole (`/*`), which strict
mode reserves for a type without a rule. It stands for what no rule says of the
type, and a type that gets the field has a rule from then on.

**One object, two forms.** Some APIs take the name of an object or its ARN: a
Lambda function, a KMS key, an ECS cluster, a secret. Two changes that name one
function in two forms would have two keys. So the rule of the type that is
referred to says with `arn_name` how to read its ARN, and nothing is said in the
rules of the types that refer to it.
- *The pattern* has a fixed form: `arn:*:<service>:*:*:<kind>/{name}`, with a
  colon or a slash behind the kind, and at the end, in brackets, one part that a
  value can have behind the name: `[:*]` for the version or alias of a function,
  `[-??????]` for the six characters at the end of the ARN of a secret. A second
  form, `arn:*:<service>:::{name}`, is for an ARN without region, account, and kind,
  such as that of a bucket. Anything else is refused when the policy is read. It is no regular expression, and
  reading a value takes time in proportion to its length.
- *Keys are only added.* Every key that is made without the field is made with
  it, in the same mode. A value of which there is only one form has no further
  key. A test holds this against the keys that v0.3.3 made for the changes of
  `e2e/predicted`, for every type.
- *Which attributes.* Those that the rule of a type touches alone with the type
  that has the field, and the `id` and `arn` of the type itself. An attribute
  has one meaning, so it is read in this way wherever the rule names it, in a
  domain and in the natural key too.
- *The object* that a value names is claimed by the value, by the ARN without
  the part behind the name, and by the name, all in the mode of the entry.
- *A place* that values name together, or that one value names under the type
  of a place, such as the one URL of a function, is claimed in the same forms.
  There the claim by the name is `c` where the value is an ARN with region and
  account, and `w` where it is a name. A name meets both, since it does not
  tell region and account, and two ARNs of two regions do not meet each other.
  It is right only as long as everybody claims the place in mode `w`. If a rule
  touches it in another mode, all claims keep the mode of their entry.
- *Where the value does not tell which of two names it has*, because a name can
  end like the part behind it, both are claimed.
- *A value that is no name and no ARN that the pattern fits*, such as an ARN in
  which fields are missing, does not tell which object it names, and the change
  takes the whole state. So does an ARN of the same service and another kind,
  such as a layer of Lambda: Lambda takes an ARN without the kind as well, and
  then nothing tells the two apart. So does the alias of a KMS key, as
  `alias/...` or as an ARN: it stands for a key and does not say which, and a
  change of the key would not meet it. Of the second form, so does each ARN of the
  service with a region, an account, or a slash, and so does each other form of an
  access point of S3: they lead to a bucket and do not say to which. Only an ARN of another service, and one
  of another kind with a slash, such as a runtime, keeps the one key that it had.
- *One entry joins four such values at most*, counted are those that can have a
  part behind the name. Each has two forms or more, and a key is made of every
  combination. A policy that asks for more is refused when it is read, also
  where only the built-in rules and those of the repository together do.

What this costs: for an object, the name in an ARN is claimed in the mode of the
entry, so a change of an ECS cluster and a change of a service in a cluster of
the same name in another region wait for each other. It cannot be told apart by
the mode: two children that have the name must run together in `c`, and one of
them must meet a `w` by ARN, and then so does the `c` by another ARN. The region
in the key would tell it. It is not there because a name has no region, and a
provider before version 6 has none in its resources, so that some claims would
have it and some not, and miss each other. The reason of such a claim says that
it is made by the name.

A transaction that an older version reserved keeps its keys. A new claim by ARN
meets an old one by the name; an old one by ARN does not meet a new one by the
name, as before, until that transaction has ended. A rule of the repository for
a type with the field replaces it as a whole and has to say it again.

**One name in several writings.** Some values name one object although they
differ. Two fields say so, and both only add keys: the value is claimed as it stands,
as before.
- *`lower_case`* stands in the rule of the type that is referred to, like
  `arn_name`, and not beside `same_as`. Each value that names an object of the
  type is claimed in lower case as well, in the same mode: the `id` and `arn`, a
  parent, a part of a place, a name that is read from an ARN, and the natural key
  of the type. Two objects of such a type cannot differ in case alone, so nothing
  waits for no reason. A value that is in lower case has no further key.
- *`dns_name`* stands in the rule that has the attribute. The name is claimed in
  one form as well: in lower case, and without a dot at the end. And a record
  `www.example.com` can be called `www`, which depends on the name of the zone, and
  a plan has the ID of the zone only. So a name is also claimed by everything that
  it can be called: `www.example`, `www`, and the empty name, which stands for the
  zone itself. These claims are in mode `c` where the entry is `w`. So a whole name
  meets a record that is written short, and two whole names that begin alike do
  not meet. (If a rule claims the same place in another mode than `w`, they
  keep the mode of the entry, as for a name in an ARN.) A name of more than 255
  bytes or with more than 127 dots is not one of DNS, and the change takes the whole state.

  What it costs: two records that are both written short and of which one begins
  with the other, such as `a` and `a.b`, wait for each other, because `b` could be
  the zone. And a record with the empty name waits for every record of its type in
  the zone. A name with n parts has n keys more than before, or n + 1 if it is
  not in the one form already.

A transaction that v0.4.1 reserved has the values as they stood. A new claim
meets it where the value stands in one of the forms that the new claim has: a new
`MyDB` meets an old `mydb`, and a new `www.example.com` an old `www`. The other way
round it does not, as before, until that transaction has ended. The same holds for
`default_parts`: a security group in a named VPC that v0.4.1 reserved has the whole
key alone, and a new group of its name without `vpc_id` does not meet it.

How an entry becomes a key is in 13.5. Two things follow from it for whoever
writes rules. `attributes` with one path means the same as `attribute`. And
with several paths their names are part of the key, so every rule that touches
one domain must list the same paths in the same order under the same `as`; the
natural key of a type has the same form, with the type in the place of `as`.

**How the built-in rules use the format.** These hold for every rule that
ships, and [policy-aws.md](policy-aws.md) gives the reasons by type:
- Mode `c` is written only where each child is a call of its own at the API of
  the cloud, so that two transactions that add or remove different children
  leave the same result in either order. Where the provider reads a list or a
  document of the parent, changes it, and writes it back, the mode is `w`
  (but for IAM of Google Cloud, below). So
  it is for a resource that sets the one value a parent has of something, and
  for one that removes every child that it does not list. In doubt it is `w`,
  or no entry: a wrong `c` lets two changes run together that must not, and a
  missing entry only keeps the last row of the table.
- A domain is named by the type whose instances it tells apart, as in the
  example: `as: aws_route53_record` for zone, name, and type. It is written
  where the `id` of the type does not identify the thing at the cloud and a
  second create succeeds or replaces the first. It may have one attribute:
  `subnet_id` under the name `aws_network_acl_association` is the one network
  ACL that a subnet has.
- A parent is what contains the instance, or one of the two objects that an
  attachment joins. A reference is not a parent and gets no entry, and no rule
  uses mode `r`: references come from the configuration (13.1).
- An attribute that the provider fills in when the configuration leaves it out
  gets no entry, unless nothing stands for it then (`unset: none`). Its value is
  unknown in a plan although no transaction creates
  the parent, so nothing could be claimed for it but everything. The exceptions
  are few and named in policy-aws.md: where a call of the resource changes the
  parent, a change that nobody finds weighs more than a creation that runs
  alone, as long as most configurations set the attribute.
- A type that is another name for a kind of object, such as `aws_alb` for
  `aws_lb`, says so with `same_as`. Its create makes a new object, and is a
  create like any other.
- A type that manages an object which exists already has no `same_as`. What
  a plan shows as its create is an adoption: the provider takes the object
  over and changes it, as `aws_default_security_group` removes the rules of
  the group. Such a create must exclude whoever changes the object, so the
  rule touches the object under the usual type in mode `w`. Where the
  configuration names the object, the touch is on that attribute
  (`default_route_table_id`), and the create claims the object like a later
  change does. Where it does not, the touch is on the type's own `id`, which
  no plan of a create knows, and the create takes the whole state (13.5).
  The format has no field for "a create adopts": the touch says it, and a
  field would only say it again.
- An object of Google Cloud has several names: a short name, an `id` of the
  form `projects/{project}/.../{name}`, and for some a URL in `self_link`. An
  argument that refers to it takes several of them, and the provider stores
  another one than the configuration writes. The format has nothing like
  `arn_name` for these. So a type that others refer to touches its own type by
  its name and by its `self_link`, in mode `w`, beside the claim by `id`, and a
  child meets one of the three whatever it has. The entry for `self_link` says
  `unset: none`: a new object has none that anybody could name. The claim by
  the short name is shared by objects of one name in two projects. Where the
  provider stores a form that no attribute of the parent holds, as `b/{bucket}`
  in the IAM types of a bucket, no rule is written
  ([policy-gcp.md](policy-gcp.md#what-is-left-out)).
- `project`, `region`, `zone`, and `location` of a type of Google Cloud are
  `default_parts` of its natural key and part of no entry of `touches`: the
  provider fills them in, the first at the plan and the others at the apply.
- The IAM types of Google Cloud are the one case of mode `c` for a document
  that is read, changed, and written back. The write carries the etag that
  was read, the API refuses it when the policy changed in between, and the
  provider starts again. So two members leave the same policy in either
  order. The role in a policy is a domain that is not only written: a
  binding, which is all members of its role, claims it in mode `w`, and a
  member of the role in mode `c`.
- An object of Azure has an `id`, its path at the resource manager, which the
  provider makes from the subscription, the resource group, and the name. A
  newer type refers to its parent by that ID, and an older one by the name of
  the parent beside `resource_group_name`. No attribute of the parent holds
  the two names as one value, and a key of several attributes has their names
  in it. So a parent that is referred to by name touches its own type by its
  name alone, in mode `w`, and the child claims that. The claim is shared by
  objects of one name in two resource groups or subscriptions. The
  subscription is an attribute of no resource, and is in no natural key.
- The mode of a child of Azure follows the provider. Where the provider takes
  a lock on the parent for every write of a child, as for a subnet and its
  virtual network, Azure runs one operation on the parent at a time, and no
  lock holds between two jobs: the mode is `w`. Where it writes the children
  at the same time, as security rules and record sets, the mode is `c`.
- A virtual network of Azure touches every subnet that its `subnet` argument
  lists, by `subnet.*.id`, since an update writes them all back. A subnet in
  that list that is new or changed has no ID in the plan, and the change
  takes the whole state ([policy-azure.md](policy-azure.md#networks)).
- The resource manager of Azure does not tell upper case from lower in a name
  or an ID. The types that others refer to, and those whose natural key has
  the resource group, say `lower_case`.

A rule of the repository replaces the built-in rule for the same type as a
whole, not field by field, so that one rule tells everything about its type. A
rule with nothing but `type` gives the type the last row of the table. Types
that the repository does not name keep the built-in rule.

The file is read strictly. An unknown field, a field written twice, a second
rule for one type, an unknown mode, class, or action, a YAML anchor or alias,
and a `version` other than 1 are errors that name the line and the rule, and
the command stops. So is an `unset` with another word than `none`, or beside
`attributes`; a `lower_case` beside `same_as`; and a `dns_name` that is no part of an
entry, or is one by itself; and `default_parts` with an attribute that is not in
`natural_key`, or with all of them. So are a `same_as` that names the type of its own rule or
a type that has `same_as` in the same file, an `arn_name` that has not the form
above or stands beside `same_as`, an `import_check` without `natural_key` and
`import_id`, and an `import_id` that cannot be read as a template:
one that is empty or names no attribute, an empty placeholder, something
other than an attribute path between the braces, a brace that is not closed
or closes nothing, a dollar sign before a brace, as the configuration
language writes an expression, and a control character. Skipping a mistyped line, or falling back to the built-in
policy, would drop a check that the repository relies on without anyone
noticing. A change of the format that an older tfbraid would misread gets a new
version number, so that it refuses the file instead. A new field does not need
one, because every version refuses a field that it does not know. A test reads what
came after v0.4.1 with the reader of that version and expects its error, and
[usage/resource-types.md](usage/resource-types.md#rules-for-resource-types) says which version a field needs.

### 13.5 Dry-run verification

**Keys that people see.** The registry and the history keep a `real:` key as
it is derived: every version and every job must derive the same one. The ID in
it can be a secret value, because every write claims its object by `id` and
`arn`. So wherever a key leaves for people, in the JSON report (footprint and
keys of findings), in the comment made of it, and in `tfbraid show`, the ID is
written as it is only for a type that a rule of the policy names: the type of
a rule, the type of a `same_as`, or the `as` of an entry of `touches`. Such an
ID is that of a cloud object, and a person needs it to act. For every other
type the key reads `real:<scope>/<type>/hmac:<16 hexadecimal digits>`: a
digest of the whole key, keyed with the digest key of the coordinator (13.10),
so that nobody who only reads reports can test a guess, and the same for the same object in every
report of that coordinator, so that a conflict can be matched. Where there is
no key, as without a coordinator or with a role that may not create one, it
reads `real:<scope>/<type>/(withheld)`. Keys of other forms hold no value and
are written as they are: an `addr:` key has an address, with the instance keys
that every report has, a `cfg:` key names a symbol or a file. The key of a type
without a rule, `real:<scope>/<type>/*`, has no ID in it either. A reason of a
claim has addresses and names of attributes. One function does it
(`verify.Shown`), called where the keys get into a report. A repository that
wants the IDs of a further type in reports names the type in
`.tfbraid/policy.yaml` of the base branch; a rule for another purpose, such as
a rollback class, does the same. The log of `recover` follows the same rule:
where it has to tell a person which object it could not settle, it has the ID
of a type that a rule names, and for any other the command that prints it
(`tfbraid show -object-ids`). Left: whoever can have a change planned against
the state can test a guess, with an `import` block for the guessed ID whose key
is compared with that of another report. A short ID can be searched for that
way; code that is planned can mostly read the state in any case.

**Layer 1, predict (required).** For each write, `real:` keys (13.2) are made
from the planned values and the rule of the type (13.4). The policy is the
built-in one with the rules of `.tfbraid/policy.yaml` over it, read from the
base commit (13.10); a file there that cannot be read as a policy stops the
command.

| Key for | Made from | ID part | Mode |
|---|---|---|---|
| the object itself | the attributes `id` and `arn`, one key each | the value, under the type of the resource | `w` |
| a parent: an entry of `touches` with `attribute` | the value at the path; for a list or set, each element; for a path with `*`, that of each block | the value, under the type `as` | of the entry |
| a domain: an entry of `touches` with `attributes` | the values at the paths; if one of them is a list or set, each element of it with the others | `name=value` for each path, joined by commas in the order of the rule, under the type `as` | of the entry |
| the natural key | the values at the paths of `natural_key` | the same form, under the type of the resource | `w` |

Where a value names an object of a type with an `arn_name`, more keys of the
same form are made with the name in it ("One object, two forms", 13.4).

Each is made from the values before the change and from those after it, so a
write that moves from one parent to another claims both. Only writes get keys
here; what a plan reads is layer 2.

Wherever the table says "under the type", the type is first looked up in the
policy: if its rule has `same_as`, the key is made under the type that the
field names (13.4), and once more under the type itself. Both transactions read
the policy of the base branch, so both give one kind of object the same name,
whichever of its types their resources have. A type whose `same_as` leads to a type that has one itself
has no such name, and a write that needs a key under it takes the whole
state.

- The object claims `id` and `arn` both, because a parent is referred to by ID
  in some types and by ARN in others, and either must meet the reference.
  `before_identity`, which newer plans carry, is not read yet. An `id` that the
  plan does not know belongs to an object that the apply creates, and gets no
  key.
- A value that is null or empty names nothing and is no reason to take the
  whole state: a parent that is not set does not exist for this resource. A
  domain or natural key with such a part does not apply to the object, and
  there is no key, whatever its other parts are. An empty list is such a part.
  Null and empty count alike,
  because what one plan has as null another has as an empty string. Numbers
  and booleans are written as text, a number without an exponent.
- In the `name=value` form the characters `%`, `,`, `=`, `/`, and control
  characters of a value are percent-encoded, so that two different sets of
  values never read the same.
- The natural key is claimed for every write and not only for a create: an
  update or a delete of the object that has a name must meet a create of that
  name.
- The natural key has a second use, in `recover` (13.7): because at most one
  object has its values, an object that is found by them is the one that an
  interrupted create was to make.

**What the plan does not tell.** A missing key is a conflict that nobody finds,
so where a key cannot be made, the change takes the whole state (`*`), with a
reason that names the address and the attribute, never a value:

- A value that a rule names is **sensitive** in the plan. Keys are published
  in reports and stored in the log (13.10), so the value never enters one.
  The same holds for a sensitive `id` or `arn`.
- A value that a rule names is **not known before the apply**, unless it comes
  only from resources that this same plan creates or replaces: nobody else
  can refer to such an object yet, so it needs no key. In a list, the known
  elements are claimed all the same.
- The planned object does not fit the path of a rule (13.4), or the plan does
  not name the provider of the resource.
- The value names an object of a type with an `arn_name`, and is neither a name
  nor an ARN that can be read (13.4).
- The rule of the type, or of a type that it touches, has a `same_as` that
  leads to a type with a `same_as` of its own (13.4).

"Comes only from resources that this plan creates or replaces" is decided
from the configuration, without evaluating it. tfbraid takes the references
of the argument or nested block that the path starts with, follows them
through locals, variables, and module outputs to resources (13.1), and looks
each resource up in the plan. The answer is yes if at least one of them is
created or replaced and nothing else could make the value unknown. It is no,
and the change takes the whole state, if one of them is updated or deleted,
or is not in the plan; if the value passes through a data source, which may
look up an object that exists; if the expression reads `each.value`, whose
source the reference does not name; and if the configuration does not set the
argument at all, so that the provider fills it in. A resource that the plan
leaves alone does not count, because all of its values are known. This is the
careful reading: a default that the provider computes makes the change
exclusive.

**A replaced parent.** A replacement destroys an object and makes a new one
in the same plan. A child whose parent is replaced, such as a rule of a
security group that must be created again, is planned with a parent that is
not known. Two objects are in play, and each is taken care of:
- The new parent does not exist while the plan is made, so no other
  transaction can have its ID in a plan, and no key for it could meet
  anything. In this it is the object of a create.
- The old parent exists, and others may refer to it. The replacement is a
  write of the parent, and like every write it claims the object by `id` and
  `arn` from the values before the change, in mode `w`. Whoever touches the
  old parent, with a claim in any mode, conflicts with that, under whatever
  address. A child that exists claims the old parent as well, from its own
  values before the change, in the mode of its rule.

So a replaced resource counts like a created one, on one condition that is
checked for each: the plan knows an `id` or `arn` of the object that goes
away, so that the claim of the second point is really made. A replaced
resource without one, whose `id` is empty or missing in the state, does not
count, and the change takes the whole state as before. If the `id` is
sensitive, the write of the parent has no keys and the change is exclusive
for that reason. A plan that also deletes an older object of the same
address, left over from a replacement that did not finish, is not counted
either.

**A rule that the planned objects do not fit.** The third reason is unlike
the first two. A value that is sensitive or not known is a matter of one
plan. A path that the object does not have is a matter of the rule and the
provider: the rule is mistyped, or it was written for another version of the
provider, as the built-in rules are for one version of `hashicorp/aws`
([policy-aws.md](policy-aws.md)). Then every write of the type goes without
keys, in every plan, and every change that has one takes the whole state.
That stays as it is: a path that does not fit must not pass for a parent
that is not set. But the reason on the key `*` names one address and one
attribute, and reads like an accident of that plan. So the plan report also
carries a note, a finding that does not block, for each rule and attribute
that did not fit: `EXCLUSIVE_CHANGE`, with the key `*`, the addresses of the
writes that it was found for, and a text that names the type and the
attribute and says where to look, the rule or the version of the provider.
There is one note for a rule and attribute, however many resources of the
type the change writes. "Does not fit" is: the object has no attribute of
that name, the path goes on where the object has a value or ends where it
has an object, and a value that is neither one value nor a list of values,
a second list where several attributes name a domain together, and a list in a
natural key, which names one object. A plan
that is exclusive for a reason of its own, such as a moved resource, is not
looked at for this, and gets the note once that reason is gone.

One case is let through, for the natural key only: a part that is unknown
because the configuration does not set it, as `name` is with `name_prefix`.
The provider makes such a name up, so it is new and no other create can ask
for it: the write gets no key for its natural key and stays as narrow as it
was. For a parent this does not hold, because what a provider fills in there
can be an object that exists, such as the default network.

**An argument that is set to nothing.** Shared modules write
`name = var.use_name_prefix ? null : var.name`. The argument is there, and the
provider makes the name up all the same. A plan does not say what the expression
came to. That the name is made up rests on two things instead:
- *An engine plans a value that is known and not null as it is.* So where the
  value of the expression is certain to be known, and the planned value is not,
  the expression came to null, or to something empty that the provider takes for
  it. (An engine lets providers on the older SDK depart from this. One that
  declares an argument unknown although it has a value would be misread here. For
  a name the consequence is bounded as below.)
- *The part is certain to be a name.* The planned object has an attribute of the
  name with `_prefix` behind it, whether or not it is set, and the rule touches no
  object by the part alone. A parent that a default can stand for is not a name
  and is never taken for one in this way.

What is certain to be known is a list of what is allowed, and anything else is
unknown: constants, templates, operators, conditions, and the functions in the
list `known` of the code, over
- locals, `path`, `count.index`, `each.key`, and the name of the workspace;
- `each.value`, if the `for_each` of the resource or of the module call is
  certain;
- variables: those of the root module, and in a module what each call on the way
  gives them, or their default, with the defaults of `optional()`;
- an output of a module that the reference names;
- a loop, if what it goes over, its condition, and its result are certain;
- an attribute of a resource whose instances the plan has and leaves as they are.

So these are unknown: a data source, a resource that the plan changes or does not
show, an ephemeral value, a variable or an output that is declared sensitive or
ephemeral, a splat, an index that is computed, a module as a whole, and
the functions `timestamp`, `uuid`, `bcrypt`, those that read a file or a template,
and those of a provider. An import counts as no creation. In all of these cases the
change takes the whole state. The same answer serves `unset: none` (13.4), for a
creation and for a replacement.

**A part that stands for a default.** In a natural key of several parts, a part that
is not set can be a default and not a made-up name: a security group without
`vpc_id` goes to the default network. A plan does not tell the two kinds apart, so
the rule does, with `default_parts` (13.4). A creation without such a part cannot
say the whole key. So the other parts are a key of their own, `name=web`, which
every write of the type claims: in mode `w` where the part is left out or set to
nothing, and in mode `c` where it is known. So two groups of one name in the default
network meet, and so do one that leaves the network out and one that names it, which
may be the default one. Two that name their networks have the whole key for that,
and do not wait for each other because of the shared one.

Without the field, a part that is left out gives no key at all. What follows is
bounded: a natural key is what the cloud itself keeps unique, so the second
create is refused there, and that transaction ends PARTIAL with nothing
overwritten. The other choice, the whole state for every create that leaves a
part of its natural key to the provider, would block nearly every create that
uses `name_prefix`.

A rule may name the `id` or `arn` of the resource itself in `touches`. The
same holds there: the value is unknown at a create and the configuration does
not set it, so a create of such a type takes the whole state. That is what the
entry is for. A plan cannot tell a create that makes a new object from one
that adopts an object which exists, and an adoption changes an object that
others may be changing, under an ID that the plan does not know. The
built-in rules write the entry for `aws_default_vpc`, `aws_default_subnet`,
and `aws_default_security_group`. A type that is only another name, such as
`aws_alb`, has `same_as` in its place (13.4): its create makes a new object,
which nobody else can refer to yet, and gets no key for an identity that
does not exist, like the create of any other type.

**What a report says of a conflict on a real object.** A claim on a `real:`
key knows which writes of its plan make it: the address whose `id` it is, or
the addresses of the rules that name the group. A `REAL_RESOURCE` finding
lists them in `addresses`, and offers to split them off like any other
finding with addresses (13.11). The addresses are those of the change that is
planned. Those of the other transaction are not in the report, which has no
place for them, and they are not stored with a reservation.

Two changes of one address conflict twice, on the address and on the ID
behind it. The second says nothing new: it is between the same two writes,
and whatever ends the first ends it. So the conflict on a real object is left
out of the report when every write that makes the claim is of an address that
the same other transaction writes as well, which the report shows as
`WRITE_WRITE`. Both transactions hold both keys all the same; only the report
is shorter. The conflict stays in the report when it is between two
addresses, as a rule of a group against a change of the group; when one of
several writes behind the key is of another address; when the address
conflict is with one transaction and the object conflict with another; and
when the claim does not say which writes make it, as a claim that a retry
kept from its first attempt.

One case is let through that should not be: a value taken from an attribute of
a created resource which the provider fills with the ID of an object that
exists, such as the default subnet of a new instance. The plan cannot tell it
from the ID of the new object. The same holds for the new object of a
replacement, whose attributes that the provider fills in are unknown in the
plan although some of them will name what they named before. Layer 3 and
reconciliation are what find it.

**How the prediction is checked.** `e2e/predicted` applies configurations of the
types that have a built-in rule, with the real provider against moto, an
emulator, and compares what the provider sends with the keys of the plan.
- **The calls.** The provider talks to a small HTTP proxy in front of the
  emulator, which keeps every request. The log of the provider has the same ID
  for a call and says for which action and which type of resource it was. A
  request that the log does not explain fails the run, and so does one in the log
  that the proxy did not see.
- **What a call changes** is in a file of its own, `api.txt`: for each action,
  the objects and the names that it changes, and whether it leaves alone what
  others add to the object (`c`) or not (`w`). It is written from the reference
  of the AWS API and not from the policy, which it measures. An action that it
  does not have fails the run.
- **What counts as predicted.** The claims are those of the writes of the type
  that made the call, and of no other type in the same plan. For an object that
  exists, the claim must be on a key that a write of the object itself claims,
  in the mode that the action needs: this is what makes two changes meet. For a
  name, some key must be made of nothing but values that make the name at AWS.
  An object that the same apply created needs no key.
- **The order.** Parents are applied first and children after them, in a plan
  that knows the IDs of the parents. Then all are updated, the children
  destroyed, and the parents. In one plan every parent would be new, and no
  missing claim would show.
- **What each rule is for.** The run takes each part of each rule out in turn,
  and compares the same calls again. A part whose absence makes no difference
  is listed, and so is a mode `w` that could as well be `c`.
- **Claims are compared by type.** The log names the type of the resource that a
  call was made for and not its address. Two resources of one type in one apply
  can therefore cover for each other: a missing claim of the one is not found
  where the other makes it. A case has one resource of a type for one parent
  where it can.
- **What else is not covered** is in `types.txt`, with the reason: types that the
  emulator cannot run, calls that no rule can predict, parts of rules that no
  call shows. The run fails when a line there is no longer true.

The emulator is not AWS. The run shows what the provider asks for, and not
what AWS does with it, and it shows the calls of these configurations only.

**Provider scope.** The design is account, project, or subscription plus
region, and the provider configuration address if those are unknown. Built is
the type name of the provider alone (13.2). One object can be managed through two
providers. So a write through `google-beta` makes each of its keys twice, in one
mode: under its own scope and under `google`, whose types and IDs it shares. A
claim that an older version made under either scope is met as well. The same is
done for `awscc` and `aws`, for a type that is named like one of `aws` only:
its own types have other names and often other IDs, so a rule of the repository
has to say `same_as: aws_...` first. Which providers belong together is a list in
the code. Not found: a conflict between two providers that are not in it, and
one between `awscc` and `aws` without such a rule or where the two IDs differ.

**What the rules do not say.** These stay as they are. The first group only blocks
more than is needed:
- *A part of a domain that can be left out*, such as the port of a target or the
  `set_identifier` of a record. It is in no key, so two records that differ in it
  alone wait for each other.
- *A rule that the objects of its type do not fit* takes the whole state, and the
  plan says which one it is (above). To pass over it would lose a parent.
- *Where a name is unique* (below).

In the second group a conflict is not found:
- *Ranges.* Two subnets whose address blocks overlap have two keys. The cloud
  refuses the second, and that transaction ends PARTIAL.
- *A constant.* A rule cannot name one. Where the provider makes something with a
  fixed name, a rule can claim it from the other side, as `aws_lambda_permission`
  claims the URL of its function (policy-aws.md).
- *A value that leads to an object by a third way.* What is known to do so, such
  as an access point of S3, takes the whole state (13.4, "One object, two forms").
- *What the cloud allows once for several values together*, where a rule would need
  an entry that the format cannot say: two private zones of one name in one VPC (a
  value with each block of a list), two gateway endpoints of one service on one
  route table (a list that can be left out, with another value), and a CNAME beside
  a record of another type with the same name (which depends on the type). The
  cloud refuses the second, that transaction ends PARTIAL, and nothing is
  overwritten.

**What takes the whole state since a rule names it.** An entry that came after
v0.4.1 makes a write wait that ran beside others before, where its value is
unknown and nothing says that this is without meaning, as with a data source
that is read during the apply, or in an update that does not know the value.
Every built-in type was compared with v0.4.1 for that, with each of its
attributes known, null, empty, left out, and unknown. These differ:
`route_table_ids` of `aws_vpc_endpoint`, `replication_group_id` of
`aws_elasticache_cluster`, the `vpc_id` in the blocks of `aws_route53_zone`;
the name, and the cluster of a snapshot, of the types of DocumentDB and Neptune
that had no rule; and the name of a security group whose `vpc_id` is null or
empty in the plan, which no provider was seen to plan. So does a value that is
refused now: the alias of a KMS key, an access point in the place of a bucket,
and a record name that is too long for DNS.

**How many keys there are.** A write has two for its object, one for each value that
its rule names, and more where one value has several forms: twice as many for a type
with `same_as` or for `google-beta`, one more for a name with upper case, and one
for each part of a DNS name. Each list in a rule makes one for each element. So the
number is bounded by what the plan has, and by about 130 for one DNS name on each side of a change, or twice that
where the key has two names. Measured in
December 2026 with 2,000 writes of one kind in one transaction: records with names
of five parts have 7.0 claims each (3.0 with v0.4.1) and 2.2 MB in the registry (0.6
MB); target groups under `aws_alb_target_group` 5.0 (3.0) and 1.3 MB (0.7 MB); zones
with ten VPCs 12.0 (2.0) and 2.2 MB (0.3 MB). To reserve one of them with SQLite took
0.1 to 0.2 seconds (0.05 to 0.07).

**Where a name is unique** is in no key: a natural key is compared as if every
name were unique everywhere. That only blocks more, where one state has the same
name in two regions or accounts. It stays so. The plan does not tell the account.
Some providers have the region in each resource, but for many types the name is
the `id` as well, which is claimed without a region: a key with the region would
keep apart the creations of two such objects and no later change of them. Taking
the region into the `id` too would lose what belongs to the object, whose own
plan names it by the name alone.

**Layer 2, observe reads (optional).** With `proxy: observe`, an HTTPS proxy
with a per-run CA (`internal/proxy`) records calls during plan. It widens R with
objects read by data sources and refresh.
- **Which plan.** Only the plan with refresh (13.1 step 3), in `plan` and in the
  planning of `apply`, `rollback`, and the repair of `reconcile`, so that the
  reservation has what the forecast had. It reads what the change depends on.
  The plans of base and head read every data source of the state, and through
  the proxy a change would conflict with whoever writes any of them.
- **The way there and on.** The engine of that plan gets `HTTPS_PROXY` and
  `AWS_CA_BUNDLE`, and the rest of the job's environment as it is: what the job
  reaches directly, or over plain HTTP through a proxy of its own, such as where
  its credentials come from, it still does. The proxy sends on by the job's
  `HTTPS_PROXY` and `NO_PROXY`. It verifies a server with the certificates of
  the job's `AWS_CA_BUNDLE`, or else with those of the system, and a server that
  fails ends the call.
- **A `NO_PROXY` that covers AWS.** Where an entry is `*`, a domain above
  `amazonaws.com`, `amazonaws.com.cn`, or `api.aws`, or one of them, or a host or
  region of the four services under them, the engine goes there around the
  proxy. What is read is then not known, and the change holds the whole state,
  with a reason that names `NO_PROXY` and not its value. The value is read as Go
  reads it; entries that are addresses cover no name.
- **A proxy that fails.** If it cannot start, or stops while the plan is made,
  the command ends with an error: the base branch asked for observation.
- **Bounds.** A tunnel opens, the answer of a proxy of the job included, within
  30 seconds; a server begins its answer within 5 minutes; a client sends the
  body of a decoded call within 30 seconds; and the observed plan as a whole
  ends within 12 hours, as long as its certificates are good, or is stopped and
  refused.
- **Which hosts.** Those whose calls are decoded: S3, IAM, EC2, and STS of AWS,
  each by the whole form of its names, S3 first, since the name of a bucket can
  be anything. Every other connection is passed on as a tunnel that the proxy
  cannot read. A request whose `Host`, or whose name in the TLS handshake, is
  another than the host of its connection is answered with 421: it would read
  one object and be recorded as another. No tunnel leads to the machine itself,
  to its link, or to where EC2 serves metadata over IPv6, by the address that a
  name resolves to. With a proxy of the job on the way, that proxy resolves the
  names, so there the refusal is hygiene and no boundary. An intercepted host is
  not looked up before the call is sent on.
- **The CA** has critical name constraints for `.amazonaws.com`,
  `.amazonaws.com.cn`, and `.api.aws`, and is good for 12 hours, twice the
  longest job on a runner that GitHub hosts. A longer plan fails.
- **Which keys.** Those of layer 1, made by the same code, in mode `r`: the ID,
  the name that an ARN holds (`arn_name`), the natural key where it is the name,
  the type under `same_as`, and bucket and key of an object. A key that the
  change claims already is not added again.
- **What is not decoded adds nothing.** A call that names no object by its ID
  or name, such as a search by tags, a call of another service, and every
  tunnel are counted in the log. The read set is then what it is without the
  proxy; claiming the whole state for each would block nearly every change.
- **The ID in reports** of an object that was seen being read is always the
  digest of "Keys that people see", also for a type that a rule names: a request
  does not say that the configuration marks the value as sensitive. A
  reservation stores the key as it is, so that it meets that of a write.
- **Sensitive values.** The IDs that were seen are compared, without regard to
  upper and lower case, with every text and number that the plans of base, head,
  and refresh mark as sensitive, those of their prior states among them, and with
  the values of variables that are declared sensitive. An ID, or the bucket or
  key of an object, is named by such a value where
  - it is the value;
  - the value is an ARN or a path, and the ID is its last part; or
  - a part of the ID between `/` and `:` is the value.
  The last two count for parts of 8 characters or more: a shorter one, such as
  `prod`, is a part of too many names. The fixed fields of an ARN (partition,
  service, region, account, type of resource) are no parts. Then no key is made
  of the ID and the change holds the whole state, as for a sensitive value of a
  write (layer 1); the reason names the address and the path that carry the mark,
  and not the value. Stored as it is, as for the keys of writes: an ID that
  nothing marks; one that has a marked value shorter than 8 characters as a part
  only; one that contains a marked value within a part, or a part of a marked
  value other than its last; and one that a provider derives from a marked value
  in another form.
- **A bound.** A run keeps at most 3000 objects, some 12,000 claims, about what
  is measured below for 2,000 writes. Every program that the engine starts has
  the password of the proxy and could else fill the registry. A plan that reads
  more holds the whole state, and the reason says how many objects its calls
  named.
- **Nothing more is stored.** The reads are claims of the footprint, which the
  report has and a reservation stores. A plan writes nothing to the coordinator,
  and `tx_api_calls` is not written. The claims are not in the plan digest.

**Layer 3, guard writes (optional, experimental).** With `proxy: observe-writes`
or `enforce`, the engine of an apply goes through the proxy too, as that of the
observed plan does; with `observe` it does not, and the apply is as with `off`. The proxy decodes write calls to S3, IAM, and EC2 (STS has
none) and asks whether the reservation covers what each writes: a key of that
object held in a mode as strong as the write needs.
- **The world of the proxy is closed.** A table (`internal/proxy`) has, for each
  action of IAM and EC2 that tfbraid knows, every parameter: which name what is
  written, which only refer to an object, as the subnet of a new instance, and
  which are plain values. A request with any other parameter, with one name
  twice, or with an ID that cannot be a key is unknown as a whole. An action is
  in the table only where each object that it writes can be keyed as layer 1
  keys it, natural keys and pairs included: a test compares, for every entry,
  what layer 1 claims for such a change with what the call claims, and lists the
  few exceptions with their reasons. So a change that claims a parent which its
  call does not name, such as the delete of a subnet and its VPC, is not in the
  table. "Writes nothing that is there" is
  said by an entry on purpose. For S3 the same holds of the names in the query.
  A request on these hosts is not a write only where it is positively a read,
  and an ID of EC2 has to have the form that EC2 gives.
  A test has a case for every entry, and another fails where the built-in policy
  has a type of these services that is neither guarded nor listed as not guarded
  (`docs/usage/proxy.md`).
- **What permits a write** is a claim on that object's own key, `w`, or `c` for a
  write that adds to it, and nothing else: holding a table does not permit a
  write of a route that another holds. Where a repository replaces a rule, the
  keys are made by its rule, for the objects that the table names: a `touches`
  of the repository adds no target.
- **What the apply creates** is claimed (`w`), from the ID in the answer, before
  the answer reaches the provider: one swap for each object, not listed as
  unpredicted and not under the bound of writes, with a bound of 20,000 of its
  own. The claim makes it the apply's own. Where another holds the ID, as the
  answer to a call that was sent before can name, it is not, and the report has
  a crossed write; the call is not failed, since it has been made. Where the
  coordinator does not answer, the report says how many were not claimed.
- **What went around.** An apply that ends, whose plan writes resources of a
  service to which no write call came through the proxy, says so in a finding
  that does not block.
- **What is not checked.** A parameter that only refers to an object is not a
  write: `RunInstances` into a subnet that another holds `w` is sent. That
  dependency is layer 1's, from the plan. Keys are text, as in layer 1: `::/0`
  and `0:0::/0` are two, the names of inline policies differ by case, and a
  policy held by its name alone is met by a call that names its ARN only where
  the call writes the policy itself.
- A write that is not permitted, and is known, is claimed first, as 13.2 says,
  unless an object is named by a sensitive value or the bound is reached. In
  strict mode a claim to add is a claim to write, as a reservation makes it. It
  is reported as unpredicted, except a part of something that the reservation
  holds alone or that the apply made, which no plan could name.
- `observe-writes`: every call is sent on. One that was not predicted is reported as
  `UNPREDICTED_CALL`, which does not block. Where a rule of the policy file could
  have told the plan, it is missing or incomplete; a generated name cannot be
  predicted. Where another transaction holds the object, nothing of that call is
  claimed, its other objects included, the finding names that transaction, and it
  says that two transactions wrote one object. **Reconcile, after both have
  landed, is the repair.**
- `enforce`: a call that writes what another transaction holds, or has written
  and landed since the state was read, or of which that cannot be
  checked because the coordinator does not answer or the transaction is no longer
  held, is not sent. The provider gets a refusal with fixed text, which the SDK
  does not send again, and the apply ends as the engine ends it, as a rule
  PARTIAL. The finding is `REAL_RESOURCE` and names the holder. It says to wait
  and retry, or `ask_human` for a PARTIAL or QUARANTINED holder (13.2).
- **A coordinator that fails.** After a failure, `enforce` refuses the writes
  that follow, and `observe-writes` sends them on unchecked, for 10 seconds
  without asking, so that an apply is not held up write after write. The log
  tells no answer from a transaction that was taken over or is no longer
  APPLYING.
- **`NO_PROXY` of the job that covers AWS** keeps every write from the proxy:
  `enforce` refuses before anything is applied, and `observe-writes` reports that
  nothing was seen.
- **Never refused.** A write call that cannot be decoded is sent on and counted
  as unknown, in both modes: among them one with two actions, or with an ID that
  no key can hold. Calls to other services are not looked at: `enforce` is a
  guard for what is decoded and not a proof that nothing else was written.
- **Sensitive values.** An object that is named by one is checked and not
  claimed, since a key would store the value. The finding says how many, and
  where it lists such an object, it is by a keyed digest.
- **Rollback.** What was claimed here is in no record of a write, so the
  dependents of a rollback (13.8) are looked for by these claims too, by those in
  mode `w`. A claim whose call was refused by AWS or never sent can so name a
  dependent that is none, and what was not claimed (sensitive, over the bound,
  unknown) is not looked for.
- **Bounds.** One attempt of an apply adds at most 1000 claims; a retry counts
  anew. After that the coordinator is not asked any more: `enforce` refuses
  further writes that were not predicted, and `observe-writes` sends them on unclaimed
  and says so. A finding lists at most 100 keys and counts the rest.
- **A proxy that fails.** One that cannot start refuses the apply before anything
  is written. No deadline of the proxy cuts a call that was sent on: the answer
  of a write can take long, and cutting it would lose what was made. An answer
  that does not come reaches the provider as a connection that broke. The
  certificate of the run is good for 7 days.
- **Who can add claims.** Every program that the engine of the apply starts has
  the password of the proxy, and can make the apply claim objects up to the
  bound. It cannot take a claim away.
- With `off` or `observe`, nothing listens for the apply and the environment of
  its engine is that of the job.
- **Not stored.** `tx_api_calls` is left out of this version; the log of the run
  has the number of write calls and of unknown ones.

AWS comes first; the plugin protocol is not intercepted in v1 because it is
version-sensitive.

### 13.6 Coordinator and version policy

```go
type Coordinator interface {
    // Load returns the registry and an opaque version for the next Swap.
    Load(ctx context.Context) (registry.Registry, Version, error)
    // Swap writes next only if the registry is still at v; else ErrConflict.
    Swap(ctx context.Context, v Version, next registry.Registry) error
    // The rest touch only this transaction's own records.
    Heartbeat(ctx context.Context, txID string, epoch int64, until time.Time) error
    // The key for digests of values (13.10), created on first use.
    DigestKey(ctx context.Context) ([]byte, error)
    AppendEvent(ctx context.Context, txID string, e Event) error
    Events(ctx context.Context, txID string) ([]Event, error)
    // The same events, each with its number in the store (13.3). Read only
    // by `tfbraid show`.
    Journal(ctx context.Context, txID string) ([]Numbered, error)
    // What the transaction writes (13.3). Each call replaces the whole list,
    // or is refused with ErrStaleEpoch if the transaction is at another epoch.
    RecordWrites(ctx context.Context, txID string, epoch int64, writes []Write) error
    // The list that was stored last.
    Writes(ctx context.Context, txID string) ([]Write, error)
    // Log positions that reconciliation has proven clean (13.9).
    RecordVerification(ctx context.Context, v Verification) error
    Verifications(ctx context.Context) ([]Verification, error)
    // How each run ended (13.3), for the rates of 13.9.
    RecordAttempt(ctx context.Context, a Attempt) error
    Attempts(ctx context.Context, since time.Time) ([]Attempt, error)
    // Transactions that changed last at since or later, with those that the
    // registry has forgotten; with their claims, without inputs.
    Transactions(ctx context.Context, since time.Time) ([]registry.Tx, error)
    // One of them, by its ID.
    Transaction(ctx context.Context, txID string) (registry.Tx, error)
    Close() error
}
```
Every implementation must pass `internal/coord/coordtest`.

The registry holds the sequence number, active reservations, tickets, and
the footprints that were released in the last 24 hours (13.2, "Forgetting").
All decisions are pure functions of a registry value, so conflict logic is
tested without any backend. If a snapshot is older than the last release that
the registry has forgotten, the transaction must re-snapshot. The history is
never deleted by tfbraid; [usage/coordinator.md](usage/coordinator.md#what-can-be-deleted) says what a
lifecycle rule may delete, and what is lost with it.

| Implementation | Compare-and-swap |
|---|---|
| SQLite | `BEGIN IMMEDIATE` |
| S3 | `PutObject` with `If-Match`; `If-None-Match: *` to create |
| GCS | `ifGenerationMatch` |
| Azure Blob | `If-Match` on the ETag; `If-None-Match: *` to create |
| Postgres | `SELECT … FOR UPDATE` on the registry row, then `UPDATE … WHERE version = …`, in one transaction |

**Object storage.** Under the prefix given with `-coordinator`, by convention
`tfbraid/v1/<scope>/`. tfbraid does not add or check the `v1`; whether the
layout gets a version of its own is decided with the format freeze for 1.0:

| Object | Written |
|---|---|
| `registry.json` | only with `If-Match`; also holds the IDs of the last 64 swaps |
| `probe.json` | once, after the registry |
| `digest-key.json` | once, by the first plan or command that writes which asks for it |
| `tx/<id>/lease.json` | by heartbeats |
| `tx/<id>/events/<n>.json` | one per event, with `If-None-Match: *` |
| `tx/<id>/record.json` | before a swap that takes the transaction out of the registry; as the registry had it last, with its claims |
| `records/<time>-<id>.json` | the index of `record.json`: an entry is written before its record, and for a record of an older version when the index is completed; `<time>` is when the transaction changed last, in UTC with a fixed width, or `99991231…` where that is not known; for a damaged record it is a day after the object was written |
| `tx/<id>/writes-<epoch>.json` | by whoever holds the transaction at that epoch, as a whole and without a condition: before the apply, after it, and by recover (13.3); `<epoch>` has 20 digits |
| `verifications/<seq>.json` | once per log position, with `If-None-Match: *`; `<seq>` has 20 digits |
| `attempts/<id>.json` | once per run, when it ends, with `If-None-Match: *`; `<id>` is a ULID |

- **Lost responses.** An SDK repeats a write whose response was lost, and the
  repetition gets 412 because the first attempt succeeded. Taking that for a
  conflict would leave a reservation that nobody knows they hold. So every write
  carries a random ID, and after a 412 the object is read back to look for it.
  The ID also makes every ETag unique, so an old version never matches again.
  A verification and an attempt need no ID of the write: after a 412 the object
  is read back, and the same content counts as stored. The list of writes has no condition, so its
  repetition stores the same list again.
- **Writes and the epoch.** SQLite compares the epoch in the database
  transaction that stores the list. Object storage has no write that depends on
  another object, and the registry is where the epoch is. So the coordinator
  reads the registry, refuses a list of another epoch than the transaction has,
  and stores the list in the object of that epoch. A take-over between the look
  and the write cannot be noticed, but then the late list only replaces the
  object of the epoch that was lost. The list of a transaction is the object of
  the highest epoch that has one, up to the epoch in the registry, or in
  `record.json` once the registry has forgotten the transaction. After a
  take-over or a retry, that is the list of the earlier holder until the new
  one stores its own, which it starts from that list. `tx/<id>/writes.json`,
  the name from before the epoch was part of it, is read as the oldest. All
  processes of a scope must know the new names: an older tfbraid reads and
  writes only the old one.
- **History.** Attempts are listed from the ULID of the time that is asked for
  (`StartAfter`), so a long history costs nothing. Transactions come from the
  registry, and from `record.json` for those that it has forgotten. A position
  `floor` of 0 says that it has forgotten none, and nothing is listed then.
  Otherwise the index, `records/`, is listed from the time that is asked for:
  what it costs depends on the transactions that are asked for, and neither on
  their events nor on what is older. A single transaction is one read. In SQLite, the tables `transactions` and `tx_keys`
  have every transaction with its claims from its first reservation on.
- **Whether the index is complete** is said in `registry.json`, in the field
  `index` beside the registry: `complete`, or the token of a process that is
  completing it, or nothing. A new coordinator says `complete` if nothing is
  below `tx/`: one that was started empty again has records from before. Every
  swap of a tfbraid that knows the index writes an entry for each transaction
  that it forgets, and keeps the word. If an entry cannot be written, as by a
  role that may not, the swap takes the word back and goes on: no reservation
  waits for the index. An older tfbraid writes no entries, and does not know
  the field, so its swap leaves the field out: the word is taken back in the
  same atomic write that may have made it untrue. So both versions can work
  with one coordinator. Without the word, or without the right to list the
  index, the history is read as the older versions read it: `tx/` is listed as
  a whole, because a transaction that ended lately can have begun, and have its
  ID, at any time before, and only records that were written since a day before
  the time that is asked for are read. A command that may write then completes
  the index: it stores a token by a swap, lists the records after that, writes
  the entries that are missing, and replaces the token by `complete` if it is
  still there. If it is not, an older version has swapped meanwhile, or another
  process has completed the index with the same token. If any of this fails,
  the answer is the same, the log says why, and the next reader that may write
  tries again; until one succeeds, each reader pays for the listing. A command
  that only reads changes nothing. The registry format does not change, but
  the word counts: where it is `complete`, a record without an entry is a
  transaction that the history does not have. So whoever puts an old
  `registry.json` back takes the field `index` out of it. A transaction can be
  forgotten a second time after that, with another end. So an entry counts for
  a record only if it was not written more than an hour before it, by the
  times of the store.
- **Forgetting** stores one entry and one `record.json` for each transaction
  that leaves the registry, 16 at a time, before the swap. A swap that loses the race repeats
  that, so its number is bounded (13.2). Two processes that forget the same
  transaction store the same.
- **409.** S3 answers this when writes collide. Nothing was stored and the
  condition may still hold, so the same write is repeated.
- **Stores that ignore conditions** would void G1. Opening the coordinator to
  write sends two writes that must be refused, and stops if either is
  accepted. This cannot show that the store checks and writes atomically; the
  store must promise it. A command that only reads does not send them (below).
- **Deleted registry.** If `probe.json` exists without the registry, opening
  to write fails. Starting empty would forget who holds what. Exclude the
  prefix from lifecycle rules that expire current objects. A command that only
  reads fails, too (below).
- **Permissions:** `s3:GetObject` and `s3:PutObject` on the prefix, and
  `s3:ListBucket`. Without the last, S3 reports missing objects as 403.
- **GCS** ([ADR 0012](adr/0012-gcs-over-the-json-api.md)) has the same objects and
  the same rules; only the requests differ. The version is the generation, and
  creating is `ifGenerationMatch=0`. It takes about one write a second of one
  object and answers 429 to more: that, 409, 5xx, and a failure of the network
  are sent again with the same condition. The last try of a request begins after
  76 seconds at the latest and ends after 106. That is for one request, with the
  wait for a token, and a call of the coordinator can make several. What keeps
  the lease meanwhile is its renewal, which has a deadline of its own (13.2). A
  bucket that does not exist is told from a missing object by a listing. A
  registry under a retention policy or a hold is refused when a
  command that writes opens it: it could take a reservation and then refuse what
  the apply has to record. Replacing an object takes the right to delete it.
  The file with the credentials must not be one that git tracks, nor be reached
  through a link that git tracks. It was tried
  with an emulator, and not with a real bucket.
- **Azure Blob Storage** ([ADR 0013](adr/0013-azure-blob-over-the-rest-api.md)) has the
  same objects and the same rules. The version is the ETag, which is another one after
  every write. The status does not say enough there: a create of what is there gets
  409, and 412 is also the answer while somebody has a lease on the blob. So only the
  codes that speak of the condition count as a condition that is false. 408, 429, 5xx, a
  failure of the network, and a blob with a lease are sent again as with GCS, within
  the same 106 seconds. Any other 412 or 409 is an error at once. An apply that such an error ends
  after the engine has started leaves its transaction to `recover`. Only `BlobNotFound`
  is a missing object. A container with a policy for immutable storage or a legal
  hold is refused when a command that writes opens it, before anything is written,
  and so is a registry that somebody has a lease on. Replacing takes no right to
  delete. The credentials are taken by the one way that the environment asks
  for, and what is read or started for them must not be of the repository. It was tried
  with an emulator, and not with a real account.

**Postgres** ([ADR 0016](adr/0016-a-coordinator-in-postgres.md)). The address is
`postgres://host[:port]/database/schema`: one schema is one coordinator, and its
tables are those of 13.3.
- *No password in the address.* An address is printed and is written into a
  file in git, so its form has no place for a user, a password, or an option,
  and one that has any is refused with a message that repeats nothing of it.
  The role and the password come from where libpq takes them (`PGUSER`,
  `PGPASSFILE` or `~/.pgpass`, `PGPASSWORD`, a service file). tfbraid finds
  each file as the driver would, by a path that is not whole too, compares it
  with the repository, and tells the driver which file it is: what is compared
  is what is read. A service gives the role and its password; one that names
  a file is refused. A file with passwords that others can read is refused.
  The place of the address wins over the environment, and no setting of the
  session is taken from there.
- *TLS.* The connection is encrypted and the certificate is checked with the
  name of the host, always; `PGSSLMODE` is not read. A loopback address
  written as a number is the exception, and has none. There the role proves
  itself with SCRAM only, so that whatever listens at the port gets no
  password and must know it.
- *The swap* locks the one row of `registry` (`SELECT … FOR UPDATE`), compares
  the version, updates the row where the version is still that one, and inserts
  the new version with a random ID into `registry_swaps`, whose primary key
  refuses a second swap to it. The history is written in the same database
  transaction, as in SQLite. Every transaction asks for `READ COMMITTED`, under
  which a statement that waited for the lock sees the row as the swap before
  left it; the default of the server does not matter. The other writes of a
  transaction lock its row in `transactions`.
- *A lost answer.* Where the answer to the commit of a swap does not come,
  the write may be stored. tfbraid connects again and takes the lock of the
  row, which it gets when the transaction of the swap has ended: the version
  that did not change says "not stored", its ID in `registry_swaps` says
  "stored", another ID there says conflict. It waits for that lock for up to
  45 seconds, longer than the server lets the old session stand, after up to
  ten seconds to connect. Where it cannot ask, or the ID
  is gone after 1024 later swaps, the error says that it cannot be told, and
  the command ends: `status` and `recover` are how a person goes on. No
  command takes such a swap for stored or for refused.
- *Timeouts.* The session ends a statement, a wait for a lock, and a
  transaction that stands idle after 30 seconds, so a process that stops with
  the lock holds it for no longer.
- *The tables* are made by the owner of the schema with `schema.sql`, where
  the jobs have roles of their own. Whoever makes a table owns it, so tfbraid
  makes them only for one role that does everything: a command that writes
  makes the schema and the tables if its role may, and a plan makes the tables
  only in a schema that is there and that its role owns, never the schema.
  The table `meta` has the schema version, 1, and a newer one is refused. The
  database has no `CHECK` for the words of a column (13.3): they are checked
  in Go, and a new word needs no change of a table by its owner.
- *Rights.* A role that reads needs `SELECT`; a plan also `INSERT` on
  `secrets`; an apply `INSERT` and `UPDATE`, and `DELETE` on the three tables
  whose rows are replaced. None needs to own or create.
  [usage/coordinator.md](usage/coordinator.md#a-coordinator-in-postgres) has
  the statements, and a test runs the conformance tests with them.
- A report has the SQLSTATE of an error and not the text of the server.
- It was tried with PostgreSQL 16 and 18 on one machine, and not with a
  managed service, a pooler, or a failover; a standby for a plan only.

**Who asked, in the history.** A retry can be asked for by another actor, and
of another pull request. The history of every store has those of the last
reservation, as the registry does.

**Commands that only read.** `plan`, `status`, `export`, `show`, `mode` without
a mode to switch to, `reconcile -dry-run`, and `recover -show` reserve nothing and record nothing. The same rules hold for
all stores:
- *Nothing is written* to the coordinator, with one exception. A SQLite log is
  opened read-only: no file and no directory is made, no journal appears beside
  the file, and its content and the time of its last change stay. It can be
  read while another process holds it for writing. The limit is a log that
  somebody switched to WAL, which tfbraid never does: SQLite then makes the
  files `-shm` and `-wal` beside it for a reader, too. In object storage no
  object is written, and the two writes that test the conditions are not sent,
  so nothing shows whether the store honors them: a command that writes finds
  that out. `recover -show` tells a lease that has run out as QUARANTINED, and
  leaves it to the next command that writes to record that.
- *The exception is the digest key, for `plan` alone.* An approval needs a
  digest before anything was ever applied, and a digest needs the key;
  otherwise the first apply of a new place would have to be one that nobody
  approved. So a plan creates the key if there is none and it may. In object
  storage that is `digest-key.json`. In Postgres it is a row of `secrets`, in a
  transaction that may write within a session that only reads otherwise; where
  the schema has no tables, the plan makes them first if its role owns the
  schema. At a standby the plan writes nothing and goes on. In SQLite it is a row that a log of any
  supported schema can take without a migration; where there is no log, the
  plan makes one, at the schema of its version, with the key and the empty
  registry that every log has, and says so. If the plan may not write, for want
  of a permission or on a read-only file system, it goes on: it has no digest
  to approve and says so. A directory that is not there is an error.
  `reconcile -dry-run` does not create the key: without one it names causes by
  position alone (13.9). A command that opens a SQLite log to write makes sure
  that it has the key, so that plans which may only read find it.
- *The form of what is read.* The ID of a transaction is letters and digits, at
  most 40; tfbraid makes 26. Its status is one of those of 8.1
  but PLANNED and WAITING, which no registry has. All stores
  check the form of what is read from a store. A registry with another ID or
  status is refused, so a new status needs a new format of the registry. A
  record of the history with one (a transaction, a verification, an attempt) counts as one
  that does not decode (13.11): it is left out, and `show` and the lists of
  `status` say so, while what counts such records ends with an error. Nothing is asked of a store,
  or put there, for a text that is no ID.
- *No log.* A place counts as without a log where nothing was ever recorded. In
  object storage that is a prefix with neither `registry.json` nor
  `probe.json`; a digest key alone is no log. In SQLite it is a file that is
  missing or empty, or one in which the registry has version 1 and there is
  neither an attempt nor a verification, as after a plan. A new log has version
  1 and every swap adds one, in every schema; a run that was refused, and a
  reconciliation without a repair, record a row without a swap, so the version
  alone would not tell. None of these ever goes back. A command that writes and
  records nothing, such as `recover -forget-base` at a new place, leaves such
  a file as well.
  Either nothing happened yet, or it is not the place that was meant. `status`,
  `export`, `show`, `mode`, and `recover -show` end with exit code 1 and an error, and
  the log names the place: an empty list, or rates of nothing, would tell a job that watches
  them that nothing happened, for ever. `plan` and `reconcile -dry-run` have an
  answer without a log and go on, with one line on standard error, each time.
  They read the coordinator more than once, and every read looks again: what
  another process reserves meanwhile is seen.
- *A deleted registry.* Where `probe.json` is there and `registry.json` is not,
  the reservations are gone, and every one of these commands ends with an
  error, as a command that writes does. A plan must not say "no conflict" then.
- *An older schema* (SQLite, 13.3) is read as it is and never migrated: that
  would lock out the version that wrote the log, although nothing was applied.
  What the schema does not have is an error that says which version the log
  has, which one this tfbraid writes, and what can go on: a command of this
  version that writes, which migrates the log, or the version that wrote it.
  `status` and `plan` read every supported schema. `export` and `show` need version 5
  (attempts), `reconcile -dry-run`
  and `mode` version 4 (the counts of a verification),
  and `recover -show` version 3 (the action of an event). A log of a newer
  schema is refused by every command.
- *A process that was stopped in the middle of a write* to a SQLite log leaves
  a journal that has to be rolled back, which is a write. These commands, a
  plan included, do not do that. They end with an error that says to run a
  command that writes.

Whether a command only reads is decided in one place (`onlyReads` in
`cmd/tfbraid`), for how the coordinator is opened and for the check of hosted
runners (13.11).

The SQLite implementation came first, S3 second, GCS third, Azure Blob Storage fourth, Postgres fifth.

**Versions.** Terraform >= 1.6 and OpenTofu >= 1.6. CI runs the assumption checks
and contract tests on 1.6 and the three newest minors of each. An untested newer
version warns on `plan` and is refused on `apply` unless
`-allow-untested-engine` is given or the file (13.11) sets `allow_untested_engine`. Merging refuses any state whose `version` is not
4. HCP Terraform remote execution is not supported in v1: the plan must run where
tfbraid runs. A configuration with a `cloud` block is refused as unsupported, and
so is one with an OpenTofu `encryption` block (7), in JSON syntax as well.

**Running the engine.** `TF_DATA_DIR` is ignored, because workspaces run in
parallel. Engines write plan files with mode 0644, so tfbraid creates the file
first, with 0600.

**An interrupt.** A Ctrl-C at a terminal goes to every process of the
foreground group. An engine in the group of tfbraid would get it from there
and once more from tfbraid, which passes on what it gets; and an engine that is
interrupted twice does not wait for what is under way (13.7). So the engine of
an apply or a rollback, which is the only one that changes real objects, runs
in a process group of its own, and gets each interrupt once, from tfbraid.
- *It must not outlive tfbraid.* Whoever kills the group of tfbraid, as a
  runner does with a job, no longer reaches the engine that way, and an engine
  that lives on would change objects while others recover the transaction. So
  the group of the engine is led by a guard: `/bin/sh`, waiting for the end of
  a pipe whose other end only tfbraid has. When tfbraid dies, however it dies,
  the system closes that end and the guard kills the whole group: the engine,
  its providers, its provisioners. It is started before the engine, which
  begins its life in that group, so there is no moment without it. This also
  covers what was open before: a tfbraid that is killed alone took nothing
  with it. If the guard dies first, the log of the run warns of it, and the
  apply goes on. Left: a tfbraid that is killed after its guard, and a process
  that leaves the group, by `setsid` or a group of its own, as a program that
  chooses the version of an engine might start it: neither the guard nor an
  interrupt reaches that one.
- *The first interrupt*, or a SIGTERM to tfbraid, tells the engine to stop. It
  begins nothing new and waits for what is under way. But it also tells its
  providers to stop, and that is up to each: a provider can wait for its
  request, or give up one that it has sent, and report that with an error
  like any other. So one interrupt can leave a creation in doubt (13.7).
  Waiting is still better than forcing: the engine gets every answer that a
  provider does give, and writes its state.
- *The whole group gets it*, once, as from a terminal, and the guard ignores
  it. So an engine behind a wrapper script that waits for it is reached, too.
  The providers get it as well. Those made with go-plugin, which is the
  library of the engines for it, ignore it; the `time` provider 0.12.1 behaved
  alike with the interrupt to the engine alone and to the group, with
  Terraform 1.6.6 and 1.17.3 and OpenTofu 1.6.0 and 1.13.11. One that dies of
  it did not answer, which leaves its creations in doubt. A provisioner gets
  it before the engine stops it. A wrapper that passes on an interrupt by
  itself, as well as being in the group, gives the engine two.
- *Every further interrupt* is passed on, one for one. The engine then gives up
  what is under way: Terraform and OpenTofu 1.6.0 at the second, OpenTofu
  1.13.11 at the third. A further SIGTERM is not passed on: it comes from a
  runner that is about to kill, and not from a person who has seen that the
  engine is still working. Two interrupts that arrive together are one for
  the system; tfbraid leaves a tenth of a second between those that it sends.
- *An engine that did not end by itself* (13.7) did not stop its providers, and
  one of them can still be creating. Its group is killed before tfbraid reads
  the state and tells anyone to recover. After any other end, what the engine
  left running is left alone.
- *The terminal.* The group of the engine is in its background. A process there
  that asks the terminal for input would be stopped by the system, with the
  whole group and for good, so the signals that do that are ignored in it: the
  question fails with an error. Up to v0.2.6 a program that the engine started,
  such as one that asks for a second factor, could ask during an apply. It
  still can for the plan, which runs in the group of tfbraid. Ctrl-Z stops
  tfbraid and no longer the engine, which goes on until nobody has read its
  output for too long; the lease is not renewed meanwhile.
- *Without `/bin/sh`* the engine stays in the group of tfbraid, as before.
- *On Windows* nothing is changed. A process there cannot interrupt another
  one the way that a terminal does, so tfbraid kills an engine that is to
  stop, and the apply is left to recover (13.7).
- The other commands of the engine stay in the group of tfbraid. One of them
  matters: a Ctrl-C while the state is being written, after the engine of the
  apply has ended, reaches the `state pull` or `state push` directly, and can
  end it. That is a push that failed (`STATE_NOT_COMMITTED`, 13.7).

**Options from the environment.** The engines add the content of `TF_CLI_ARGS`
to every command, and that of `TF_CLI_ARGS_<command>` to that command, in front
of the options that tfbraid gives. A command of two words has them joined:
`state push` reads `TF_CLI_ARGS_state_push`. tfbraid runs `version`,
`workspace show`, `init`, `plan`, `show`, `apply` (of a saved plan, and with
`-refresh-only`), `import`, `state pull`, and `state push`. Before each of
them it checks `TF_CLI_ARGS` and every variable whose name starts with
`TF_CLI_ARGS_`, whatever command that one names. They may only hold options
that change neither what a plan covers, nor what an apply changes, nor which
state a command reads and writes, for any of these commands:

`-compact-warnings`, `-input`, `-lock-timeout`, `-no-color`, `-parallelism`,
`-var`, `-var-file`

Any other option, and any that tfbraid does not know, stops the command before
the engine runs, with an error that names the variable and the option.
- The variables are not taken out of the environment instead. Whoever set one
  expects it to count, and must be told that it does not.
- `-target`, `-replace`, `-destroy`, and `-refresh` change what a plan covers,
  without tfbraid knowing.
- `-force` for a `state push` switches off the comparison of serial and
  lineage, which is the compare-and-swap of the commit (13.7).
- `-lock=false` reaches every command that has the option, `state push` and
  the `apply` of a saved plan among them. tfbraid runs both on the shared
  state, for the commit and for the outputs that `land` settles, and they
  would write it while another process holds its lock. So `-lock` is refused
  in every variable. `-lock-timeout` is allowed: where the wait matters,
  tfbraid gives its own after it, and of two the engines take the later.
- `-backend-config` for an `init` and `-state` for an `import` make the engine
  keep the state of a private workspace in another file than the one that
  tfbraid filled with the snapshot and reads afterwards (13.7).
- For this check, the value is split at white space. Quotes and a backslash in
  front of an option do not hide it: the engines split the value as a shell does
  and remove them. A word that is not an option is not checked. It is the value of
  the option before it; if it is not, the engine refuses it, or ignores it for
  a command that only reads. A dash after white space inside quotes counts as an
  option, too, and is refused, on the safe side. The error names an option only
  if it is one of those that the engines have. Any other word can be a part of a
  value.
- On Windows the name of a variable is found in any case, so the names are
  compared without regard to case everywhere.
- The engines take an option only for the commands that have it. `version`,
  which is the first command of every run, has none of the allowed ones but
  `-no-color` and, from Terraform 1.17 and OpenTofu 1.12, `-compact-warnings`.
  So `-var-file` in `TF_CLI_ARGS` fails there, with the message of the engine;
  it belongs in `TF_CLI_ARGS_plan`. tfbraid does not look at which
  command has which option: that differs between versions.

*The values of a plan are the values of every reading.* An engine adds
`TF_CLI_ARGS_plan` to a plan and to nothing else. But tfbraid reads real objects
with two more commands, `apply -refresh-only` and `import`: in a plan that is
repeated, in recover, and in reconcile. If the region of a provider comes from a
variable, and these take its default, they look in another place, find nothing,
and a live object leaves the state. So tfbraid passes `-var` and `-var-file` of
`TF_CLI_ARGS_plan` on to these two, and nothing else of it.
- *Never to the apply of a saved plan*, which has its values in the plan.
  Terraform 1.6.6 and OpenTofu 1.6.3 refuse the options there; Terraform 1.17.3
  and OpenTofu 1.13.11 take them.
- *How.* In `TF_CLI_ARGS_apply` or `TF_CLI_ARGS_import` of that one process, in
  front of what the user has there. Not as arguments: a value can be a secret, and
  every user of a machine can list the arguments of its processes. tfbraid writes no
  value into a log line, an error, a report, or the coordinator.
- *The order is kept*, since the later of two options counts. An option that is
  there twice, word for word, is passed once, in its last place.
- *Paths* are passed as they are written. The engine takes a relative one from the
  directory that it runs in, which is the root module of the private workspace, for
  a plan as for the others. So the file is that of the commit that is planned or
  recovered, or an input (`-input`), and never one that lies in the work tree only.
  An absolute path is the same file for all. Only what settles outputs (13.7) plans in
  the directory of the user, and reads nothing real.
- *Options that contradict each other* are refused, before the first command of the
  engine and so before anything is reserved: where `TF_CLI_ARGS_apply` or
  `TF_CLI_ARGS_import` has `-var` or `-var-file` and not the same as
  `TF_CLI_ARGS_plan`, in the same order. Nothing would say then with which values an
  object is to be read. That holds if the plan has none, too. The options are
  compared as text: `./a.tfvars` is not `a.tfvars`. The same options in all of them
  are fine, and are not passed twice.
- *Quotes.* The value is taken apart as the engines do it, with single and double
  quotes and backslashes, and nothing expanded; what is passed on is written in
  single quotes. The library of the engines for that (`go-shellwords`) is not the
  same in all of them: `\n` outside of single quotes is an `n` for Terraform 1.6.6
  and a line break for OpenTofu 1.13.11, some drop an empty word, and all of them
  leave out, without a word, what follows a semicolon that is not in quotes. Where one
  of the three variables has `-var` or `-var-file`, a value of any of them that they do
  not all read alike is refused, with an error that says how to write it.
- *Limits.* `init` gets none of these values, although OpenTofu can use a variable in
  the source of a module: it then fails with a message of its own. And the values
  are those of the run: a recover in an environment with others than the apply had
  reads with those of its own.

### 13.7 Workspace, commit, and landing

**Private workspace.** A checkout of the head configuration plus a generated
override file replacing the backend with a local one, seeded with the snapshot.
The original workspace name is kept through `TF_WORKSPACE`, so
`terraform.workspace` keeps its value **[A11]**. Because the plan and the apply both use
this private state, unrelated commits cannot make the saved plan stale. When
the plans are repeated because real objects differ from the state (13.1 step
5), the private state is refreshed and the shared state is not.

A commit is content that its author chose. What tfbraid and the engine write
into a private workspace must stay in it, and its backend must be the local
one that tfbraid gave it. Four things see to that, for the checkouts of base
and head, for the one of reconcile, and for the one of recover:
- **Names that are taken.** Before anything but the commit is written, the
  root module of a checkout is refused if it has an entry, be it a file, a
  directory, or a link, under a name that a private workspace makes itself:
  `.terraform`, `terraform.tfstate`, `terraform.tfstate.backup`,
  `terraform.tfstate.d`, `.terraform.tfstate.lock.info`, `errored.tfstate`,
  and every name that begins with `tfbraid_override.`. Letters count whatever
  their case, for file systems that do not tell the cases apart. The lock file
  of the providers, which a commit may have and which init rewrites, must be
  a regular file. And the directory of the root module, and every directory
  above it in the checkout, must be a directory of the commit and no link. A
  link in any of these places would send what is written there, the state
  with its secrets, to where the link points, and that copy would stay when
  the workspace is deleted.
- **Override files.** The engines read `override.tf` and every file whose name
  ends in `_override.tf` after the other files, later names over earlier
  ones, and the `.tf.json`, `.tofu`, and `.tofu.json` forms of both; a
  `backend`, `cloud`, or `state_store` block in one of them replaces that of
  the module. tfbraid's own file is such a file, and another one could take
  its backend away again: one that is read later, or under OpenTofu a `.tofu`
  file, which hides the `.tf` file of the same name. So before init, with the
  inputs in place, the root module is refused if any file with such a name
  has a `terraform` block with one of the three blocks, or a `terraform`
  block whose content cannot be told. Every such file counts, whichever
  engine runs and whether another file hides it. A file that the engines skip
  is not read: a name that starts with a dot, ends with a tilde, or starts
  and ends with a number sign. A backend block in an ordinary file is what
  the file of tfbraid replaces; a change of it is refused for another reason
  ("The backend of a change", below).
- **The backend after init.** When init has run and before a state is put
  into the workspace or anything is planned, tfbraid reads the record of the
  backend that init left (`.terraform/terraform.tfstate`). Unless it says the
  local backend with no argument set, in each of the forms in which the
  supported engines write it, the command stops with an error. This is the
  second line, for whatever makes an engine choose another backend that the
  first does not know of.
- **How tfbraid writes.** The override file, the state, and the directories
  of a workspace are made as new files below the root module, through a
  handle that cannot leave it: nothing that is there is replaced, and a link
  under the name is not followed. The state that a later round of planning
  writes for the base (13.1 step 5), when engines have run there, replaces
  the file by a new one and does not write through what is under the name.

A name that is taken, a link on the way to the root module, and an override
file are reported as the result `unsupported` with the finding UNSUPPORTED,
which has the file or the link as a key and not in its message (13.10). The
log of the run has the detail, which can be text of the change and is in no
report: what is under the name (a file, a directory, or a link and where it
points), where the link to a root module points, which block the override
file has. A backend that is not the local one, and a file
that cannot be made as a new one, end the command with an error.

Recover, which reports no plan, ends with an error. It makes and checks its
checkout before it does anything else: before the transaction is taken over,
before a resource is read, and before a kept state is committed. So a
transaction of a version that did not check, whose commit has such a name or
such a file, stays QUARANTINED as it was, and the error says that nothing was
done. An engine cannot recover it in a checkout of that commit: a person
compares the real resources with the state, puts the state right, and ends
the transaction with `recover -release`, which frees what it reserved and
looks at nothing. The backend after init is checked later, when the
transaction is taken over; nothing is planned or applied by then either. What is not covered: code of a
commit that runs, in a plan job or once its plan was approved, runs as the
user of the job and can write wherever that user can.

**Which root module.** Every command, and the reading of the settings
(13.11), finds the repository and the root module of `-dir` in one place
(`config.Locate`). The directory must be the one that it was named as. Git
resolves links and answers for the innermost repository, so tfbraid ends with
an error if a symbolic link in the work tree of a repository is on the way to
the directory, wherever it leads, or if the directory is in a submodule. A
commit decides where both lead.
- The way is followed part by part, through links to links. A link that is
  outside of every repository, as to a home or a temporary directory, is the
  user's own and works.
- For a relative `-dir`, the way begins at `PWD` where that names the
  directory of the process. A process that was started in the resolved
  directory, as by `working-directory` of a workflow step, cannot see the
  link. The GitHub Action passes its input `working-directory` on as `-dir`
  as it was given.
- tfbraid uses the repository that the checkout belongs to: the nearest
  directory with a `.git` entry, which is a name that no commit can have. Git
  also takes a directory for a repository by the files in it. So a root module
  directory that git takes for a repository of its own, or one that is below
  such a directory, is refused, in two ways that do not need each other:
  - Every git command of tfbraid and of the script of the action runs with
    `safe.bareRepository=explicit`, which git knows from 2.38 on. An older git
    ignores it.
  - Before git is asked for anything, the directories from the root module up
    to the top are looked at, and one that has `HEAD` together with
    `objects`, `refs`, or `commondir` is refused. Then the top of the work
    tree that git names for the root module must be that of the `.git` entry,
    and the git directory must be the same from both. So a clone whose
    `core.worktree` is another directory is refused as well. A linked work
    tree and a clone with a separate git directory work.
  - The same is asked of a submodule before its files are read (below).
  - `GIT_DIR` in the environment names the repository, and git looks for none:
    it is taken as the choice of whoever set it. A relative one is refused,
    because git reads it from the directory that it runs in. So is one
    without an absolute `GIT_WORK_TREE`: git then takes the directory that it
    runs in for the top, the root module would be the top directory of the
    commit, and a base without any of its resources is a plan to delete them.
    `GIT_WORK_TREE` alone has to name the same top.
- Whether the root module is in a submodule is not left to the answer of git
  alone (`--show-superproject-working-tree`). Git runs a command in the
  directory above the submodule for it. If that fails, as where a commit put
  the files of a repository there, it says that there is nothing around. It
  says the same of a submodule that an earlier checkout left: git does not
  remove its work tree, writes the files of the next commit beside its `.git`,
  and `git clean -ffdx` keeps it if files are tracked there. So every
  repository above is looked at, and not only the nearest, which can itself
  be one that was left. The root module is refused if the git directory of
  its repository is in the `modules` of one of them, or if one of them tracks
  anything at the top of that repository or below. A clone in a directory of
  another repository that has nothing there, and a linked work tree, are
  fine. If a repository above cannot be read, that is an error.
- These checks come before any setting, commit, or tracked file is read, in
  every command. The script of the action runs git before it starts the command,
  as to fetch the base branch, so it has tfbraid make them first
  (`tfbraid check-directory`, a command for this alone) and has no copy of them.
  No is an exit code of its own there. An earlier step of the job, with the
  action at an older commit, can have left a tfbraid that does not know the
  command: the step then ends with an error that says so, and runs no git.
- The way on is the directory of the root module itself, or a clone of its own
  for a repository that is a submodule elsewhere. Submodules below the root
  module's repository, for modules, are not concerned.

**Which commit a name stands for.** Every name of a commit goes through one
function (`config.ResolveCommit`). Git takes a short name for a tag before a
branch, and for both before a remote-tracking branch, and only warns: with a
tag `origin/main` in the clone, `origin/main` is the tag, and whoever may push
a tag would choose the base commit and the settings. So a name that fits refs
on different commits is refused, as is one that can only be another ref than it
says: `origin/x` where the clone has the remote `origin`, no such branch of it,
and a tag of that name. The error says how to name the ref in full. The action
passes a branch of `origin` on as `refs/remotes/origin/...`, which it fetched
first for plan, apply, and land.

A name that says where it is has to be that ref: one that begins with `refs/`,
`heads/`, `tags/`, `remotes/`, or the name of a remote of the clone and a
slash stands for the one ref that it spells, and where the clone has no such
ref it is no commit. A name that no ref has is a commit only if git keeps the
name for itself, as `HEAD`, or it is the digits of an ID; no other name is
given to git to resolve. Git is asked about one more kind of name, and only to
refuse it: a bare name that `origin` has a branch of and that git resolves
without a ref ((c) below). Behind a name only steps from its commit can follow,
`~`, `^`, `^{...}`, and `@{...}`, and behind a ref that is named in full or
taken for the branch of `origin`, `@{...}` takes only the number of an entry
of the log of that ref. Behind any other name, and with no name before it, as
in `@{-1}` and `@{u}`, `@{...}` is what git takes it for.

A name of the form of a whole ID, 40 or 64 hexadecimal digits, has to be that
object, with steps behind it as well: a tag or a branch of such a name, the
first digits of a longer ID, and, without steps, the ID of an annotated tag
are refused. Only a name of the length that the IDs of the repository have is
an ID to git before it is a ref; one of the other length goes by the rules of
a name first. An apply on the approval of a digest asks the same rule for its
head (`config.ExactCommit`, 13.2). A ref whose name is four or more
hexadecimal digits, in either case, is refused as not clear where an object
begins with those digits and the ref is on another commit: git would take the
ref and say nothing.

A branch has two names, `origin/main` and the bare `main`, and every command
of tfbraid takes both (13.11); the action is narrower, as said below. The base decides what is trusted, so the bare name has a
narrow meaning, and every doubt is a refusal or the error from before. A bare
name B stands for the branch B of the remote `origin`,
`refs/remotes/origin/B`, only if all of this holds:

- (a) B is no name that git keeps for refs of its own, beside `refs/`: `HEAD`,
  `FETCH_HEAD`, `ORIG_HEAD`, `MERGE_HEAD`, and the like. Git takes a name of
  capital letters, `_`, and `-` for one; here digits count with them. Such a
  name is never a branch, whether git has that ref at the moment or not:
  that changes with what a job did before, and an empty `FETCH_HEAD` must not
  turn the name into a branch that somebody pushed.
- (b) B does not say where it is: it does not begin with `refs/`, `heads/`,
  `tags/`, `remotes/`, or the name of any remote of the clone and a slash, and
  it is not the name of a remote. `origin/main` is never the branch
  `origin/main` of `origin`, and `upstream/main` is never a branch of `origin`
  where the clone has a remote `upstream`.
- (c) Git can take B for nothing else. A ref of that name in one of the places
  where git looks is what the name stands for, as before. But a tag or another
  such ref on another commit than the branch of `origin` is refused as not
  clear, since whoever may push a tag would choose the base. The one exception
  is a local branch B, which wins as git has it: it is the user's own
  checkout. Beside refs, git takes a name for the first digits of the ID of an
  object, and an object comes into the clone with any commit that is fetched.
  So a bare name of four or more hexadecimal digits that begins the ID of any
  object is refused where `origin` has a branch of it, and so is every other
  name that git resolves without a ref. None of them is taken for the branch,
  and none for the object.
- (d) Only `origin` is looked at. A branch that another remote has is not
  found by its bare name: which remote has the base branch is not for a name
  to say.

Where one of (a), (b), and (d) does not hold, the name is what git takes it
for, within the rule above, and the error is the one from before. A name that is no commit is an
error that says where it was looked for, and names no place where it was not:
for a name that says where it is, the one ref that it spells; for any other,
the places of git, the branch of `origin` if the name is bare, and the IDs of
objects if the name is four or more hexadecimal digits. `HEAD`, a whole ID,
and steps without a name were looked for as they are. The names of those refs
are in the log and not in a report (13.10). The error for the settings of that
commit and the one of `land -base` say the same. In a repository the command
ends with the first, since it reads the settings of the commit before it
lands. The one of `land -base` is left for a directory that is in no
repository, where no settings are read.

The script of the action has no copy of this rule (`action/run.sh`): tfbraid
is the only one that says what a name stands for. The script knows one thing
about its input `base`. `origin/NAME`, `remotes/origin/NAME`, and
`refs/remotes/origin/NAME`, with the name of a branch and nothing behind it,
are the branch of `origin`. Only these are fetched, for plan, apply, land,
recover, and rollback, and they are passed on as `refs/remotes/origin/NAME`, the whole name of the
ref, which no other ref has. The fetch changes nothing else: no tag, no ref
that the clone is set up to fetch along, and not `FETCH_HEAD`, where git can
leave it (2.29); a symbolic ref, as `origin/HEAD`, is not fetched, because
that would write the ref that it points to. It is only from a remote that is
configured under the name `origin`. The fetch of the head of the pull
request, which a landing makes, is the same.

A landing records the commit that it is given, so `command: land` takes a base
only in one of those forms, or as the whole ID of a commit, of the length
that the IDs of the repository have. Such an ID is what the workflow says the
base is, and is not checked to be on a branch. Any other value,
as `main`, `origin/main~0`, `FETCH_HEAD`, or a tag, ends the step with an
error, and so does a fetch that fails. `command: recover` takes a base in
the same way, and for the same kind of reason: recover goes by the settings
and the backend of the commit that it is given, and with a base it checks
that the work tree has the backend of that commit ("The backend of a change
and of the work tree"), which says nothing if the commit is from before the
state was moved. `command: rollback` does as well: a rollback applies the
commit that it is given without the change of the transaction, and a commit
from before a later merge would undo that merge with it. For every other command any other
value is passed on as it is, with nothing fetched, and tfbraid decides by the
rule above on what the clone has; plan and apply say in the log that nothing
was fetched.

`command: approval` and `command: merge`
compare the name of a branch with what GitHub says, and take `origin/main` as
`main`: the prefix is taken off once. A branch that is itself called
`origin/main` is `origin/origin/main` in all of them, so each value has one
meaning.

**The backend of a change and of the work tree.** The shared state is read and
written through the backend that was initialized in the work tree, and the
coordinator is that of the base branch (13.11). In a job the work tree is often
a checkout of the change. Up to v0.2.6 a change of the backend block was then
planned against another state and applied to it, with a reservation in a
coordinator that has nothing to do with that state; this was seen with both
engines, with two paths of the local backend. So two comparisons are made
after the checkouts are staged and before a state is read:

1. *The change against its base.* If the root module of the merged head has
   another backend configuration than that of the base commit, plan, apply,
   and rollback end as `unsupported`, with the finding UNSUPPORTED and the
   file as a key; the log says which kind of block, at which line, and which
   side has it, and no value of it.
2. *The work tree against a commit.* If the root module of the work tree has
   another backend configuration than the commit that the command works with,
   the command ends with an error that says what to do: check out the base
   branch, or a commit with the same backend configuration, and run init
   there. It is an error and no finding, because no commit is at fault. The
   log names the file. The error names nothing of either side.

*Backend configuration* is every `backend`, `cloud`, and `state_store` block
in a `terraform` block of the files that the engine in use reads: `.tf` and
`.tf.json`, and under OpenTofu `.tofu` and `.tofu.json`, which hide the files
that they replace. It is read statically, before init.
- Two configurations are the same if they have the same blocks, each as
  often. Of a block, the type, the labels, the arguments, and the nested
  blocks count. The file, the place in it, formatting, comments, and the
  order of arguments do not. So a block can move to another file. A value that
  is written out counts as the value: a block that is rewritten in JSON
  syntax is the same if it has no nested block and no template. With either,
  it counts as another one, which is the safe side.
- OpenTofu evaluates variables, locals, and functions in these blocks, so the
  block can stay as it is and name another state. What an argument refers to
  is therefore part of the content: the definitions of the variables and
  locals behind it, directly or through others; the values of those variables
  in `terraform.tfvars` and `*.auto.tfvars`, with the `.json` forms; the
  content of a file that is read with `file` and the like. An unrelated
  definition or value does not count. Where the block is the same and
  something behind it is not, the finding has the file of that as its key,
  and the log names it.
- What cannot be read or followed is refused: a file that does not parse, a
  block with a wrong number of labels; and behind an argument a variable or
  local that is defined in JSON syntax, twice (as by an override file), or
  not at all, a file whose path cannot be told without evaluating the
  configuration, `templatefile`, `templatestring`, `fileset`, a function of a
  provider, and a template as the name of a nested argument in JSON. A backend
  whose arguments are written out has none of these.
- Only a digest of each block is kept in memory after reading, because a block
  can hold credentials. It is stored and printed nowhere.
- A file of the repository that an argument names is part of the content, with
  both engines: `shared_config_files` and `custom_ca_bundle` of s3,
  `credentials` and `encryption_key` of gcs, `config_path` of kubernetes with the `command`
  and `args` of its `exec`, and every argument whose name
  ends in `_file`, `_files`, `_path`, `_paths`, or `_dir`. It can name another
  server for the same bucket, and a program (13.10). The names are taken from the
  block and from what init recorded in `.terraform`, which also has the arguments of
  `-backend-config` and those that OpenTofu evaluated. A path is followed as in the
  work tree, through links, `..`, and variables of the environment, and the links
  count as well. A file outside of the repository is the job's and does not count. Nor
  does one that git does not track in the work tree and that the commit does not
  have: the job wrote it. The state of the local backend is no such file.
- The inputs outside git are in place on both sides of the first comparison,
  and on the side of the commit in the second. A job that writes the backend
  into a file that git does not track names that file with `-input`; if it
  does not, the work tree differs from the commit.
- A change that adds the root module has no base to compare with, and is
  planned as before. The work tree must have the backend configuration of
  the change then. Which state that is, whoever approves the change reads in it;
  the coordinator does not follow from the base branch in this case (13.11).

What each command compares its work tree with:

| Command | The work tree must have the backend configuration of | If not |
|---|---|---|
| `plan`, `apply` | the base commit | error, nothing is read or reserved |
| `rollback` | the base commit of its plan. That is the base branch, or the base branch with the change if the change was never merged; by the first comparison both sides of the plan have the same | error, the same. A rollback of a change that brought its own backend is `unsupported` |
| `reconcile`, `-dry-run` and `-apply` too | the commit `-base` | error, the same |
| `land` | the commit `-base`, else `HEAD`; looked at only where the files that are checked out are those of that commit | error before the outputs are settled; the transaction keeps its reservation. Where the files are others, it lands with the note NOT_SETTLED and touches no state. `-skip-outputs` lands without the comparison, since it touches no state |
| `recover`, `-state` too | the commits of the transaction, or see below | error; nothing is taken over, no resource is read, and nothing is written |
| `recover -show`, `recover -release`, `status`, `show`, `export` | nothing: they touch no state | |

- *Land* does not ask the commits of the transaction. The clone of a job that
  lands often does not have them, and the state can have been moved to
  another backend since the apply. Without `-base` it compares the work tree
  with its own commit, which finds a file that was changed, or that the job
  wrote; a landing in a checkout of another branch is not found by it. The
  inputs that the transaction recorded are put beside the commit where they
  are there. Submodules that are checked out are read, since the block can be
  behind a link into one. If one is not checked out, the commit is read
  without them, so a job that lands does not need them.
- *Recover* must stay possible for a transaction whose commits have another
  backend than the base branch of today. The state can
  have been moved since with `init -migrate-state`. That keeps the lineage,
  but so does any copy of a state, and a serial that is not lower proves
  nothing. So nothing in a work tree tells a move from a checkout that points
  at a copy, and a person says which commit is the base branch, with `-base`.
  - Without `-base` the work tree must have the configuration of the
    transaction. With it, the work tree must have that of the named commit,
    whatever the transaction has: that finds a checkout from before a move as
    well. Without `-base`, recover cannot know of a move, and in such a
    checkout it works on the state that was left behind.
  - Either way the state must have the lineage that the transaction recorded,
    if it recorded one.
  - Where the named commit has another configuration than the transaction,
    three more things are asked: the transaction recorded a lineage; the
    state has no lower serial than the one it was planned on; and the
    configuration is not that of the base commit of the transaction. The last
    is for a transaction of v0.2.6 or older whose own change brought the
    backend: recover belongs into a checkout of that change then, without
    `-base`.
  - The settings (13.11) are read from the named commit, else from `HEAD`.
- Such an old transaction that is PARTIAL is not continued by an apply, which
  refuses the change. `land -skip-outputs` and `recover -release` end it.

*One state for one coordinator.* The comparisons above go by paths and files.
The state says by itself which one it is: the engine gives it a lineage when
it creates it, and the lineage stays when the state changes or moves. Each
transaction in the registry has the lineage of the state that it was planned
on. So when the state has been read, before anything is planned, `plan`,
`apply`, `rollback`, and `reconcile`, `-dry-run` too, end with an error if any
transaction in the registry has another lineage than the state. Reserving
asks again, in the step that writes the registry.
- All transactions that the registry still has count, whatever their status.
  It is never without one after the first apply: what has ended is forgotten
  only in the step of another reservation (13.2).
- No state at all, where a transaction had one, is refused as well: it is a
  state that was deleted, or a place where there never was one.
- A transaction without a lineage was planned before there was a state, as the
  first apply is. It says nothing, so the check begins with the second
  transaction. A plan without a coordinator has nothing to check with.
- `land` asks the same of its own transaction before it settles outputs, and
  `-skip-outputs` lands without.
- The way out for a state that was created anew on purpose is a new
  coordinator. No option skips the check. The coordinator is named by the job
  or by the file of the base branch, never by the change (13.10).
- Several states that share one coordinator, workspaces and root modules
  alike, therefore stop `plan`, `apply`, `rollback`, and `reconcile` for all
  of them, as soon as two of them have a transaction in it. `land` and
  `recover` ask for the lineage of their own transaction alone and go on, so
  what is in flight can be ended. `status`, `show`, and `export` read no
  state.
- A workspace that is deleted and created again under its name is another
  state, and its derived coordinator has the same place as before. Whoever
  deletes a workspace deletes its coordinator as well
  ([usage/coordinator.md](usage/coordinator.md#what-can-be-deleted)).

*Arguments of init are not compared*, but for the content of a file of the repository
that one names (above). `init -backend-config` gives arguments that are in no block. The
engine records what it was initialized with in `.terraform/terraform.tfstate`: the type,
all arguments with their values, and a hash of the block. The hash is why the comparison
of the blocks is enough without that option: the engines refuse every command that reads
the state when the block of the work tree is not the one that was initialized. For the
option, the record could be read without printing a value, but there is nothing to
compare it with. It does not say which arguments came from the option or from which
file. Where the block leaves an argument out, no commit says what it should be. Where
the block has it, a job may give another value on purpose. A digest of it in the
coordinator could be compared from one job to the next, which would be a new record. So
it is a limit: a job that gives `-backend-config`, or a variable of the backend with
`-var`, `-var-file`, or `TF_VAR_…`, chooses the state itself, and if it takes the values
from a file of the checkout, the change chooses it. A plan or an apply of a change that
touches a file whose name looks like one (`*.tfbackend`, or `backend` in the name with
`.hcl`, `.tfvars`, `.conf`, or `.config`) has a warning in the log, and is not refused:
what the job does with the file is not known. usage/rules-to-keep.md says to take such a file from the
base branch. The check of the lineage, above, does not depend on any of this.

**Providers of the state.** A state can have an object of a provider that the
configuration at hand does not use: a pull request that is applied and not
merged brought the first resource of it, or the change at hand removes the last
one. The engine cannot plan without that provider, and `init` ran before the
state was there. So when the state is in place, tfbraid compares the providers
that it names with the lock file that `init` left, which has every provider of
the configuration. Only if one is missing, `init` runs a second time, with
`-get=false`, and installs it. This holds for every private workspace: of base
and head, of a retry, a rollback, a repair, recover, and reconcile.
- *Why a second init.* Tried on Terraform 1.6.6 and 1.17.3 and OpenTofu 1.6.0
  and 1.13.11, in the default workspace and in another one: with the backend
  recorded by the first `init`, the second migrates nothing, says nothing of a
  migration, and leaves the state as it is. No engine runs anything but `init`
  before the backend is known to be the private one, and the backend is checked
  again afterwards. Two other ways were tried and dropped:
  - `init -backend=false` would not touch the backend at all. OpenTofu 1.13.11
    then does not look at the state and installs nothing.
  - A file of tfbraid that names the provider in `required_providers`. In an
    ordinary file, a second such block is an error. In an override file it
    replaces the entry of the change if that has the same local name, and with
    it the version constraint: 3.7.2 was selected where the change asked for
    3.6.3.
- *Cost.* Nothing where no provider is missing: the state is read, and no
  command runs.
- *The version.* A state does not name one. The first of these that has the
  provider counts, each a lock file: that of the commit of the workspace; that
  of the other side, so that base and head plan with the same version (recover
  has no other side, and takes the base commit of its transaction); that of the
  directory that tfbraid runs in, where the `init` of the user looked at the
  same state. The entry is put back into the lock file of the private
  workspace, because the first `init` takes out what the configuration does not
  use, and the engine checks its hashes. Without any, `init` takes the newest
  version. That is what it does in the directory of the user, and no older
  version could be told to read an object that a newer one wrote. The log of
  the run names the provider and where the version is from. Which version wrote
  the object is not looked up in the journal of its transaction.
- *An approval* covers the version, as that of every provider of the head
  (13.2). So a version that nothing pins and that changes between plan and
  apply ends in PLAN_CHANGED. So does an approval that was given before
  another change brought the provider: what `init` fetches is no longer the
  same, although the change itself is.
- *Settings.* The engine configures such a provider with nothing, since no
  `provider` block is there for it. Many need none, or take them from the
  environment. For the others:
  - *The provider refuses to work.* If a transaction of another change holds
    the whole state, as every change with a new `provider` block does (13.1),
    the answer is `blocked` with EXCLUSIVE_CHANGE and that transaction to wait
    for: whatever this change turned out to be, it would have to wait. A
    transaction of the pull request that asks counts where it is
    QUARANTINED: the next action for it is `recover`, and no `wait` (13.2,
    "Leases"). One of the pull request that moves does not count, and the
    error stands. An
    apply with `-wait` does not queue then, since it has no footprint to queue
    with. A rollback and `reconcile -apply` end with the error in place of
    `blocked`: the transaction that holds the whole state can be the one that
    is rolled back. Otherwise the command ends with an error that says what the matter
    can be. An error of the engine that is all about places in the
    configuration is not put down to the provider.
  - *The provider works, but looks elsewhere.* With the region or the account
    of the environment it can find nothing, and the state would lose an object
    that exists; or find another object of the same name, and destroy it. So a
    plan that destroys or replaces an object is refused as `unsupported`,
    before a real object is read where the change itself does it, in two cases:
    - The provider configuration of the object has settings in the base and
      none in the head. It is the one that the resource uses, by alias and by
      module; for an object that the configuration does not have, the one that
      the state names. A module without a block has that of the nearest module
      above it, by the source of the provider, as in the engine. The base is
      asked for a moved object where it was. It does not matter whether the
      provider is still named in `required_providers`, which keeps it installed.
    - The head does not use the provider at all, and the base does not either,
      or has settings for it somewhere: nobody knows whether the object needs
      them.

    That covers a change that removes the `provider` block with the last
    resource, the rollback of a change that is not merged and that brought
    one, and `reconcile -apply` where the base branch lost the provider
    before. A provider that has a block in neither goes by the environment
    before and after, and is no reason to refuse; nor is an object that the
    change does not destroy. Where a change of the whole state would destroy
    what the state has from others, that is known only after the objects were
    read, and an object that a transaction of another change holds is no reason
    then: the reservation answers `blocked`. The
    way on is to keep the block, or to put it into the base branch, until the
    objects are gone.
  - *Limits.* Whether there are settings is read from the configuration in the
    plans (`provider_config`). A block whose only content is a `dynamic` block
    may not show there, and an empty block in a module, which has nothing from
    the module above, looks like no block. Only that there are settings is compared, not which:
    a base branch that has the provider again, with another region than the
    object was made with, is not noticed, and neither is a change of the
    region itself. An update in place with settings that are gone is not
    refused. And where the block is gone from the base branch already while
    `required_providers` has the provider, `reconcile -apply` destroys what it
    finds without settings, on the approval of its digest. It is not refused,
    because a provider that needs no settings, or has them from the
    environment, looks the same; the finding says it to whoever approves.
- *Reconcile* does not believe what a provider without settings says of an
  object that the configuration does not have, whether or not the provider is
  in the lock file: the state keeps the object, and it is no drift. The
  built-in provider is believed. That the configuration lacks the object is
  certain, so it is reported as CONFIG_DRIFT, or as NOT_SETTLED while a
  transaction holds it. The cost: an object that is really gone stays in the
  state and is reported by every run. `reconcile -apply` finds nothing to
  destroy and changes nothing. A person takes it out of the state
  (`state rm`), or puts the provider block with its settings into the base
  branch, and then reconcile believes the provider.
- *A change of source.* The base branch can take a provider from another
  source while the state still names the old one. The engine reads a resource
  that the configuration has with the provider of the configuration, so what
  it says there is believed, and the old name is no difference.
- *Landing* settles outputs in the directory of the user, where tfbraid never
  runs `init`. If the provider is not installed there, the error says to run
  `init` again.
- *A provider that cannot be installed*, because the registry or the mirror
  does not have it, ends the command with an error that says so. The name is
  in the log only.

**Checkout.** The files come from the objects of git, never from the work tree:
tfbraid reads the tree (`git ls-tree`), has git give the content of its files
(`git cat-file --batch --filters`), and writes them itself, so that the private
workspace has what an ordinary checkout has.
- Every file of the tree is written, also one marked `export-ignore`, which
  `git archive` would leave out. The executable bit is kept, and a symbolic link
  stays a link.
- A submodule is written at the commit that the tree records, and the
  submodules in it likewise. Their objects are read from the checkout of the
  submodule in the work tree, at the same path. A submodule that is not checked
  out there, or whose repository lacks the commit, stops the command with an
  error that names `git submodule update --init --recursive`; the log has the
  path (13.10). Base
  and head can record different commits: the work tree needs both.
- No entry of a tree can be written outside the checkout, whatever its path is
  and whatever links the tree has.
- The filters of git are applied: line endings, `working-tree-encoding`,
  `ident`, and the filter drivers of the git configuration, with Git LFS as one
  of them. So a file that Git LFS keeps has its content ("Filters", below).
- Uncommitted changes of tracked files are not part of a plan. A warning says
  so.

**Filters.** A commit chooses by `.gitattributes` which files are converted and
by which driver, as in a `git checkout`. What a driver runs is in the git
configuration of the user or the machine, and a commit must not be able to say
it. Three ways were compared:

| Way | What it allows |
|---|---|
| `git lfs smudge` for each pointer | Git LFS only: attributes, line endings, and other drivers would have to be done again beside git, and would differ from it |
| A checkout by git into the private directory | Everything, but git then decides where each file lands, by checks for links and for names that differ by version, and it writes while filters run |
| `git cat-file --filters`, written by tfbraid | Everything, and no file is written by git: the handle that cannot leave the checkout stays the only way to it. **Taken** |

- *An own work tree.* For each repository git runs with the git directory of
  that repository (`GIT_DIR`) and with a new directory as its work tree
  (`GIT_WORK_TREE`), which has only the `.gitattributes` files of the tree and
  an empty `.lfsconfig`, and which is deleted afterwards. This gives three
  things:
  - The attributes are those of the tree, whatever is checked out or staged.
    `GIT_ATTR_SOURCE` names the tree as well; a git older than 2.41 does not
    know it and reads the files. `info/attributes` of the clone and the file of
    `core.attributesFile` count as in a checkout.
  - A driver runs at the top of the work tree. A command that the git
    configuration gives as a relative path would be a file of the commit in an
    ordinary checkout. Here it is not found, and the command ends with an error.
  - `.lfsconfig` of a commit is never read. It can name a server
    (`lfs.url`, `remote.<name>.lfsurl`), to which Git LFS would send a request
    from inside the network of the job, with the credentials that the git
    configuration has for that host, and it can leave files out
    (`lfs.fetchexclude`). Git LFS reads it from the work tree, else from the
    index, else from `HEAD`; the empty file stands before all three. No use of
    it is safe for a commit under review, and that of the base branch is not
    used either: a repository whose server is only in `.lfsconfig` needs
    `lfs.url` in the git configuration of the job. Without it, Git LFS asks the
    server that belongs to the URL of the remote; if that does not have the
    content, the command ends with an error that says so.
- *A filter must succeed.* Git goes on with the unconverted file if a driver
  fails that is not `required`. In one of base and head only, an unchanged file
  would then look changed. So tfbraid makes every driver required that has a
  command (`smudge` or `process`). A driver that the commit names and the git
  configuration does not have converts nothing, as in a checkout. A driver whose
  command is empty is one that the user turned off. A driver has to give the
  same content each time: base and head are converted one by one.
- *No pointer is left unsaid.* A file that is still a pointer of Git LFS after
  the filters is refused as `unsupported`, with the file as key, whether the
  configuration reads it or not: tfbraid cannot see what a provider opens. That
  is so where Git LFS is not installed, where a setting of the machine skips
  the content (`GIT_LFS_SKIP_SMUDGE`, `--skip`, `lfs.fetchexclude`), and where
  `.gitattributes` does not name the file.
- *Files that nobody reads.* `lfs.leave` in `.tfbraid/config.yaml` (13.11) lists
  files and directories of which the base branch says that neither the configuration nor
  a provider reads them, such as those with the videos of a large repository.
  - A pointer below one of them is written as git stores it, in base and head
    alike, with Git LFS and without. No filter sees it and nothing is fetched.
    Every other file there is converted as usual. The log has the number. What
    is a pointer is told by the start of the file, as Git LFS does, and not by
    its size.
  - An entry is the path of a file or of a directory, from the top of the
    repository, and is matched by whole names. The paths reach into submodules: a file there counts by its path in the
    whole checkout, which is the path that a report has.
  - The setting is read from the base commit, so a change cannot declare
    anything for itself. What is left to trust: a change can add a resource
    whose provider opens a file of such a directory, and tfbraid does not see
    that.
  - If the configuration reads a pointer by a path that can be told, the change
    is refused as `unsupported` all the same. That holds for an input that was
    copied as a pointer as well.
- *A fetch that fails* ends the command with an error, and nothing is planned.
  The error says how git ended. Which file it was, and what git, a filter, or a
  server printed, is in the log only (13.10): the author of a commit chooses the
  name of a file and can make its fetch fail, by a pointer to an object that
  does not exist.
- *Reading needs read credentials.* A plan fetches from the server of Git LFS
  with what the git configuration has, which is a download and no more.
  Nothing is fetched where no file is a pointer, or where the clone has the
  content already. What is fetched is kept in the clone, as by a checkout.
  Git LFS checks a download against the hash in the pointer, and does not
  check what is in the clone already. So tfbraid hashes what it writes, and
  content that does not have the hash and the size of a pointer without
  extensions is an error: it was damaged or replaced. The log has the path.
- *Configuration is what the commit shows.* A file that the engine reads as
  configuration (`.tf`, `.tofu`, and their `.json` forms) in the root module or
  in a local module that it calls, and the lock file, is refused as
  `unsupported` if a filter changes it in more than its line endings, also
  through a link: whoever reviews the commit would read something else, such as
  a comment that `ident` turns into an argument. The root module is looked at
  before init, the other modules after it, when they are known, and before
  anything is planned. Other files may be converted, such as variable files
  that a filter decrypts. The log names each, and a plan that runs what no plan
  shows says in its note OPAQUE_EFFECT that the commit does not show them.
- *An encoding that fails.* Where git cannot make the encoding that
  `working-tree-encoding` names, it prints an error, gives the file as it is,
  and ends well. So the files with that attribute are converted once by
  themselves, with every driver off, and anything that git prints then is an
  error of the command, in whichever language it is, but for what git prints
  about the attributes alone. One process does it for all; if it prints
  something, halves of the files are tried until the one that fails is found.
- *Ending together.* Git and what it starts run in a process group of their own,
  as the engine of an apply does (13.6). When the command is cancelled, or ends
  because a file was refused, a download of Git LFS ends with it. On Windows git
  alone is killed. A filter cannot ask at the terminal for a password this way:
  credentials come from the git configuration.
- *Names that are refused:* a directory `.lfsconfig` at the top of a repository,
  and a symbolic link `.gitattributes`. Git ignores such a link in a work tree
  and would read the name in it as attributes when it reads them from a tree.
- *Where the end of a file is.* `git cat-file --batch` reports the size from
  before the filters. After each file tfbraid asks for an object with a random
  name, and the answer that it is missing marks the end. The name is made for
  each run, so no commit can have it.
- *Links* are not converted. Submodules are treated in the same way, each with
  its own git directory, attributes, and configuration.
- *A landing, and recover for the backend,* read the backend configuration of a
  commit only (above). There every pointer stays, and nothing is fetched. A backend that is made of the content of such a file differs from that
  of the work tree then, and is refused.
- *Outputs are settled in the work tree* of the user, by a landing and by
  reconcile, with its files as they are there. Git calls a work tree clean that
  has the pointers of Git LFS, because no filter ran when it was made, and an
  output that reads such a file would get a value of the pointer. So nothing is
  settled there while a tracked file is a pointer that `lfs.leave` does not
  name, or the configuration reads one: the outputs are left, with the note
  `NOT_SETTLED`, and the log names the file. As for a plan, it does not matter
  whether the configuration reads the file, since a path can be one that only
  the engine can tell. What another filter would have made is not checked: git
  has no mark on such a file.
- *A change of `.gitattributes`* changes files that the difference of the two
  commits does not name. Where one is among the changed files, the checkouts of
  base and head are compared, and each file whose content differs counts as a
  changed file (13.1).
- *Transactions of older versions* were planned from the files as git stores
  them. Where a filter alters what a plan reads, a retry of such a transaction
  can answer PLAN_CHANGED, and recover works with the converted files.
- *Recover needs the content.* If it cannot have it, or a pointer is left that is
  not declared, it ends with an error before it takes the transaction over: the
  registry, the state, and the journal are as they were. It does not go on with
  the pointers, for three reasons. The plan that says whether the change is done
  can find nothing to do where the state has the hash of the pointer, and a
  write that never happened would count as done. An object whose name comes from
  the content would be looked for under another name, not be found, and be
  created a second time. A data source that reads the file would put a value
  made from the pointer into the shared state.
  - The way out is one of two: Git LFS reaches its server again, or the base
    branch declares the directory. The second has to work for a transaction
    that was planned before. So recover takes `lfs.leave`, and nothing else in
    this way, from two commits together: the base commit that the transaction
    recorded, and the commit that the operator names with `-base`. It never
    takes it from `HEAD`, which can be a checkout of the change. A file of
    either commit that cannot be read counts as one without the setting, and
    the log says so.
  - A rollback reads the setting from its `-base`, which is the base branch as
    it is now, like every setting.
  - A pointer that the configuration reads stops recover, too. The root module
    is looked at before the transaction is taken over. Which other modules
    there are is known after init, so for them it is after that, and after a
    kept state was committed, but before a resource is read; the error says so.
    The transaction stays QUARANTINED, and recover can be run again.

**Inputs outside git.** A plan can need files that git does not track, such as
an ignored `terraform.tfvars` or an artifact that a build made. `plan`, `apply`,
`recover`, and `reconcile` take them with `-input <path>`, once for each: a file
or a directory of the root module, relative to it. `inputs` in
`.tfbraid/config.yaml` lists those that every plan needs, and the option adds
to that list (13.11).
- The inputs are copied once from the work tree, and from that copy into the
  private workspaces of base and head alike, after the checkout and before
  `init`. Files are readable by their owner only, since they may hold secrets,
  and are deleted with the workspace. A symbolic link is copied as a link.
- Because base and head get the same content, a change of an input is never the
  change of a pull request. It is a pending change, as in 13.1 step 4: it does
  not appear in the plan of a change that has nothing to do with it, it appears
  as `pending` where the change depends on what it alters, and the plan digest
  covers it through the planned values. Inputs add no key to the footprint.
- Tracked files always come from the commits. Naming one as an input is an
  error; of a directory, the files that git does not track are copied. An input
  that meets a file of a commit under the same name is an error, too: the work
  tree and the commit disagree about who owns it.
- These are errors before anything runs: a path that is absolute, leaves the
  root module, goes through a symbolic link, or does not exist; anything that is
  neither file, directory, nor link; and the names that the private workspace
  makes itself (see "Private workspace" above).
- A transaction records the paths of its inputs when it reserves, as they were
  given, cleaned and in order: the paths, never the content, which may hold
  secrets (13.10). A plan with other inputs is a plan of something else, so the
  retry of a PARTIAL transaction and `recover` go by the record:
  - If no `-input` is given, the recorded paths are used, and a line of the log
    says so. The list of the file does not count then: it is read from another
    commit than the one the transaction was planned at, and may have changed.
  - If `-input` is given, the paths of the file and of the option are used. If
    they are not the recorded ones, a warning says so. A retry that reserves
    records the paths that it used.
  - A transaction that recorded none, because it had none or was made before
    paths were recorded, is planned with what is given.
  - The record is of paths. Whether the content is the same is not checked:
    the plan digest covers what the plan makes of it, and an apply needs the
    digest that was approved.
  - `recover -show` and `recover -release` plan nothing and read no input.
  - The paths are part of the transaction in the registry value, which is all
    that a retry and `recover` read. The history table `transactions` of the
    SQLite coordinator (13.3) has no column for them.
- `land` runs in the work tree, where the files are, and needs no option.

**Journal.** `apply -json` reports the start and end of each resource, including
its new ID. Both are appended to the log as they happen: one after the other,
in the order of the engine, while the engine goes on. The journal of an
attempt begins with `journal_begun`, with what the attempt was approved for
(`approval_checked`, 13.10), and with what the attempt is about to write, one
`write_planned` for each address, in that order and all written before the
engine starts, and ends with `journal_complete` if the engine has ended and
every event was stored (13.3).

**Commit.**
```
loop:
  theirs = state pull
  for each instance in W:
      if theirs[i] != snapshot[i]:  stop, FOREIGN_WRITE -> QUARANTINED
  merged = theirs with instances of W replaced by ours
  merged = merged with the data source instances this plan read again
  merged.serial = theirs.serial + 1
  state push merged       # refused if state moved: loop
log COMMITTED
```
- **The backend.** The engine compares the serials itself, while it holds the
  lock of the backend. So of several pushes from one snapshot one is accepted
  only where that lock lets one process in at a time: without it
  (`-lock=false`), two were accepted in the checks. This is checked for the
  `local` backend (`spikes/assumptions/check.sh`), for `s3` once by hand
  against an emulator, and for `gcs` and `azurerm`
  (`spikes/assumptions/backends.sh`): the last two with emulators only, and
  not on an account of Google Cloud or Azure
  ([validation](validation/2026-12-assumptions.md)). The backend must have a
  lock, and tfbraid does not check that it has one.
- Instances are keyed by module, mode, type, name, index key, and deposed key,
  and copied whole. The state names the provider once for the whole resource.
  Where an instance is copied, that name is copied as well, as the engine
  writes it with every instance; up to v0.2.7 the old one stayed after a change
  of the alias or the source of a provider. OpenTofu can name the provider at
  the instance.
- **The name of the provider.** The engine destroys an object that the
  configuration lacks with the provider that the state names. Where a change
  gives a resource another provider (13.1, "Another provider"), W has every
  instance of it, written or not. So the state gets the name that the engine
  wrote, at the resource and at each instance, and with it what the engine read
  of the object through that provider: the new name beside the ID of an object
  of the old region would be a state that no engine writes.
  - Whether there is something to push is asked of the name as well.
  - If the engine gave the resource another name than the snapshot has, and
    theirs has neither, someone wrote outside of tfbraid, and the commit stops
    with FOREIGN_WRITE like for an instance.
  - Where the state of the engine does not say what a creation left, nothing is
    committed at that instance, as always, and it keeps its name if it has one of
    its own. A resource whose only instance it is keeps its name, too.
  - Where the plan creates an object in place of one that the state has and that
    was not found, and the engine ends without the new one, because its creation
    failed or the engine did not come to it, nothing is committed there either,
    whatever the reason that the old one was not found: the entry can be all that
    is known of an object that is alive, and an entry too many is read again by
    the retry. The apply is PARTIAL as before. Its report says that the entries
    stay (`DRIFT_IN_RANGE`), in place of the note of the plan that they go. An
    object that a failed creation left, marked, does take the place. A rollback
    ends in the same way; a state that is kept leaves these addresses out, so
    `recover -state` leaves the entries as well.
  - *Recover* needs nothing more in the log: the instances are held for
    writing, so it reads them again with the configuration of the change and
    commits them with the name that the engine wrote. A state that was kept has
    them, also after an apply without writes.
- **Moves.** W is more than the addresses of the writes. For every object
  that the plan moves (13.1) it has both addresses: the one that the object
  leaves, where ours has nothing, and the one that it comes to. The rule: after
  a commit the shared state has, at the old address and at the new address of
  every object that the transaction wrote or moved, what the state of the
  engine has there.
  - With the new address alone, theirs would keep the object under the old
    address as well. An object that was destroyed would still be in the state.
    One that was changed, replaced, or only moved would be there twice, and
    the next plan cannot move what is in its own way: it plans to destroy the
    object under one of the two addresses, which for an object that was
    changed or only moved is the one real object. Up to v0.2.5 a commit took
    the new address alone, and took nothing for a move that changed nothing
    else.
  - A move that changes nothing else is committed like any other. It is the
    one commit without a write: W is then the two addresses of each move.
  - Both addresses go through the check for a foreign write. An old address
    that someone else changed since the snapshot stops the commit like a
    written one. That theirs has nothing there is no foreign write if ours has
    nothing there either: it is what the commit is about to make of it, or a
    push that got through before.
  - Where the apply commits nothing at the new address, because the state of
    its engine does not say what a creation left there ("An engine that ends
    without an end", below), it commits nothing at the old address either.
    The shared state then keeps the object where it had it. Taken out there
    alone, the object would be under neither address, and recover would find
    nothing that says there ever was one.
  - A state that is kept after a refused push is tied to the same addresses,
    so `recover -state` commits both from the file.
  - A rollback commits in the same way, and so does the repair of the state by
    reconcile (13.9).
  - *Recover* without a kept state learns the moves from a plan of its own.
    Its private workspace has the configuration of the change and the shared
    state, so a plan there, without reading a real object, names every
    object that the state still has under the address that it is to leave.
    Recover makes that plan for a transaction that holds the whole state,
    which every plan with a move does (13.1), and for a repair of the state
    by reconcile, which holds both addresses of what it moves (13.9).
    - It reads both addresses of every such object again, with those of the
      writes that the state knows: the engine reads a moved object only if it
      is told both, and nothing else while one is left out. Its own state
      then has each object under the new address, as reading again found it,
      or under neither if the object is gone. An entry that stays because
      another provider, or the same one with other settings, did not find the
      object ("Recover", below) stays under
      the old address.
    - It commits both addresses, with what it read and imported: the object
      under the new address, nothing under the old one. That holds for a
      move that changes nothing else as well. From there on a moved address
      is like any other: an update or a delete was read again, a creation
      that ended is imported by its ID in place of the object that it
      replaced if that one is gone, and a plan of the writes says what is
      left.
    - Where it leaves the write at the new address in doubt, and reading
      again found that the object still exists, it writes nothing at either
      address ("Recover writes nothing where it leaves doubt", below): the
      state keeps the object under the old address. That address is the
      entry that a person takes out when the new object is put into the
      state. It is a name of the change, so the finding has it as a key,
      `addr:` and the address with the mode `w`, and the log of the run
      names it beside the new address; the reason in the message says that
      the keys are those entries, and names none (13.10).
    - The record of the write is by the new address (13.3). What the state
      had there before the transaction is nothing, and the digest of the
      object that was moved there is in the journal of the attempt, without
      the key of its instance. A replacement of a moved object is settled
      by the state only against that digest ("The state decides first").
    - If the plan cannot be made, recover does not know whether anything
      moves. It goes on as for a change that moves nothing, and if reading
      again then fails, the error says so and names `recover -show` and
      `recover -release` as the way on. What the engine printed for the plan
      and for the reading is in the log of the run, as for every error of an
      engine (13.10).
    - Up to v0.2.5, and in this version until recover knew moves, a recover
      of a transaction that had moved an object ended with the error of the
      engine ("Moved resource instances excluded by targeting") where the
      state had anything else that it wrote, and the transaction stayed
      QUARANTINED until a person released it; otherwise it committed no
      move, recorded an update or a delete as `applied` with a state that
      had the object under the old address as before, and imported the new
      object of a replacement beside the entry of the old one.
- `check_results` are taken from theirs. Reconciliation recomputes them in its
  private workspace only: nothing writes them to the shared state yet (13.9).
- Outputs are left as theirs.
- A failed apply commits what did happen, tainted instances included, then
  becomes PARTIAL. State must always follow reality. That is so for an engine
  that ended with an error by itself: every change that it began has an end,
  and its state has what each left. An engine that ended otherwise leaves its
  transaction to recover ("An engine that ends without an end", below).
- A crash between push and log write is harmless: `recover` finds the instances
  already equal to ours and records COMMITTED.
- A process that is quarantined because its lease ran out, but is alive and
  was not taken over, finishes: it commits and records COMMITTED or PARTIAL.

**An engine that ends without an end.** The engine of an apply can end
while the process of the apply lives: the kernel kills it for its memory, a
person does, or something that it started holds its output so that the output
is not read to its end. The process could commit what the state of the engine
has and call the transaction PARTIAL, as after an error of a provider, and up
to v0.2.5 it did. But an error of a provider is an end, and the state of the
engine has what it left. Here a retry would plan again what nobody knows the
end of, and create a second object where a first exists. So such an apply
ends like a crash, and recover does the looking.
- *When.* The engine ended with an error, and one of these holds.
  - The write of a row would be recorded as `in_doubt` (13.3): a change began
    and no end was seen.
  - The state of the engine does not have the object of a creation that the
    engine reported as ended. An engine writes its state to disk now and then
    and when it ends, so one that is killed leaves the file as it last wrote
    it, which can be from before an object that it created. A retry on that
    state would create the object a second time; this was seen with OpenTofu
    1.13.11, where the state of an engine that was killed in a later creation
    lacked an object that it had reported as created a moment earlier.
  - The output of the engine was not read to its end, whatever was read.
  - A creation failed, and the engine did not end by itself. An error is an
    end, and the state of an engine that ended by itself has what the
    creation left: nothing, or an object that is marked. The state of one
    that was stopped can be from before that. For a retry that replaces the
    marked object of an earlier attempt, it then still has that object,
    marked, with the new one in no state. A test makes that sequence with
    the engines: such a retry makes a second object, its creation fails, and
    the engine is killed while only a delete of another resource is under
    way, with its state file as it was before the apply. Recorded as failed,
    the creation would be settled for recover by the first marked object
    ("A creation that was reported as failed", below), and the next retry
    would make a third.

    Nothing shows in every case that an engine did not end by itself, so
    everything that can show it counts:
    - a change of any kind, a creation, an update, or a delete, that began
      and has no end: an engine that ends by itself ends what it began;
    - a creation that ended and whose object the state does not have, as
      above;
    - an output that was not read to its end;
    - a process that a signal ended, which Unix tells and Windows does not;
    - an engine that failed and printed no error of its own. An engine that
      fails by itself says why at its very end, after it has ended what was
      under way and written its state: Terraform 1.6.6 and 1.17.3 and
      OpenTofu 1.13.11 had the object of a failed creation in their state
      whenever the first of those errors had been read. One that was stopped
      says nothing. This is what is left when an engine is killed with
      nothing under way, after the last end that it reported, behind a
      wrapper, whose own end hides how the engine ended, or on a system that
      does not tell how a process ended;
    - an engine that was interrupted until it gave up: tfbraid passed on more
      than one interrupt (13.6), or the engine says `operation canceled`. Its
      errors come before its end then, and its state can lack what was under
      way;
    - a state that the engine could not write, with nothing that has all of
      it ("An engine that could not write its state", below).

    An engine that was killed after it had said why it failed, and so after
    it had written its state, shows none of them unless its own process took
    the signal, and its state is that of an engine that ended.

  - A creation failed because the provider did not answer, however the engine
    ended. The process of the provider was killed, which the kernel does to
    one when memory runs out, or the engine took the request back. The object
    can exist, and the engine knows nothing of it. Nothing in the events tells
    such a failure from one that the provider reported: both are
    `apply_errored`. So this goes by the errors that the engine prints for
    machines, by their `summary`, compared as a whole, and by their `address`:

    | `summary` | When |
    |---|---|
    | `Plugin did not respond` | the process of the provider is gone, or its connection |
    | `Request cancelled` | the engine did not wait for the answer. Also after the process of the provider was killed, in place of the first |
    | `Plugin error` | the provider answered with an error of the protocol and no result |

    All three, and `operation canceled` above, were seen in this form with
    Terraform 1.6.6 and 1.17.3 and with OpenTofu 1.6.0 and 1.13.11. Only the
    creations at those addresses are in doubt; one that failed beside them
    with an error of its provider is not. If such an error names no address,
    every creation that failed is. An update or a delete without an answer is
    not in doubt: the next plan reads the object again. The text decides
    this and goes nowhere: no report and no record has it. The limit: an
    engine that words these errors otherwise is not recognized, and the
    creation counts as failed, with a retry, as up to v0.2.6. The contract
    tests kill a provider with every version that CI runs, so a new wording
    is noticed there.
  - A creation failed after the engine had been told to stop, once is enough,
    and the state does not have its object. The engine passes that on to its
    providers (`Stop`), and terraform-plugin-go cancels the context of the
    request that runs. A provider that gives that context to its HTTP client
    drops a creation that it has sent, and says `context canceled` or
    whatever it likes. The object can exist, and the retry would make a
    second one: up to v0.2.6 it did, seen with OpenTofu 1.13.11 and Terraform
    1.6.6 and 1.17.3.
    - *After* counts from the moment before tfbraid sends its interrupt, for
      whatever reason the apply is cancelled, and by when the event is read.
      An error from just before it that is read later is in doubt as well,
      since nothing tells the two apart. One that was read before stays
      failed.
    - *The state has its object* if there is one at an address that had none,
      or, for a replacement, a marked one where the one before had no mark. A
      provisioner that the engine stopped is that case: failed, with a retry.
    - *An interrupt that tfbraid did not send*, as on Windows, without
      `/bin/sh`, or to the engine alone, shows in the output: the engines log
      `Stopping operation...` before they tell the providers, and from there
      on it counts the same. If only the error `execution halted` at the end
      shows it, every creation that failed counts. Both forms were seen with
      the four versions above. Left: an engine that words both otherwise, and
      a wrapper that swallows them.
  - The engine could not write its state (below), whatever else is known.

  An engine that ended with an error by itself meets none of them: every
  change that it began has an end, it said why it failed, and its state has
  every object and what every failed creation left. A creation that failed
  with an error of the provider is PARTIAL with the retry as the next action,
  as before. One case is left to recover although the engine may have ended
  by itself: the replacement of a resource that the engine names by nothing
  ("Whether the state has the object", below).
- *An engine that could not write its state*, as on a full disk, says so among
  its errors and ends with a status of its own. At its very end it writes the
  state that it has in memory to the file `errored.tfstate`, in the root
  module of the private workspace, and if that fails as well it prints it.
  tfbraid looks for both when an engine has failed.
  - *The file for errors wins* over the state file if it is whole and of the
    lineage of the state that the apply began with (of any, if there was
    none), and if the engine says `Failed to persist state to backend`, which
    the four versions above do. A provisioner can make a file of that name,
    and without that error it is not taken for the state; it counts as one
    that cannot be used (below), which is the safe side. Only a regular file
    is read: a link leads elsewhere, and reading a pipe may never end. It is
    what the engine knew when it ended, marked objects included, while the
    state file has what an earlier write left: nothing of this apply, a part
    of it, or half a file. The serial does not tell them apart: Terraform
    leaves both with the same. It is then the state of the engine for
    everything here: what is committed, recorded, and kept after a refused
    push. So nothing that is known is thrown away, and a creation that failed
    is recorded as `failed` with the marked object in the state, which settles
    it for recover. The transaction is left to recover all the same, with an
    IN_DOUBT that lists no address unless something else is in doubt.
  - *If there is none, or it cannot be used*, what stands for the state of the
    engine is the state file, or, if that cannot be read, the private state
    from before the apply. Either can lack anything that the engine did, so it
    counts as an engine that did not end by itself: every creation that
    failed, and every one that ended and is not in that state, is in doubt.
    Recover imports the latter by the IDs of the journal. A state that the
    engine printed is not used: it is in no log and no report, since it has
    every secret. One that was cut off in the middle is no message that can be
    read. So output that begins like JSON and is no message is left out of
    the log, up to the next message, and the log says that something was.
  - A file under that name cannot come from the commit or an input, whose
    names are checked, and one that something made while planning is removed
    before the engine starts. It goes with the private workspace.
  - An engine that succeeded has written its state, and nothing is looked for.
- *What is committed.* The state of the engine, as after any apply, except at
  the addresses of these kinds of creation: one that began and has no end,
  one that ended and whose object the state of the engine does not have, one
  that failed because the provider did not answer, or after the engine had
  been told to stop with its object not in the state,
  and, where the engine did not end by itself, one that failed: the file can
  be from before what it left. At those addresses the shared state keeps what
  it had. What the
  file has there is not what is real, and for a replacement it can be the old
  object set aside for a new one that the file does not have: another
  content than before the attempt with no new object in it, which recover
  would take for the new object ("The state decides first"). So recover
  finds the address as it finds it after the death of a process: with what
  the state had when the attempt began. For an object that the plan moved to
  such an address, that is the object under the address that it came from:
  nothing is committed there either ("Moves", above).
- *What is recorded.* The write at such an address is recorded as `in_doubt`,
  with the after-digest of what the state had, whatever events the apply
  saw of it. An end that the apply saw is no reason for `applied`: the state
  does not have the object, and the journal can lack the events of that very
  creation. A row `applied` whose after-digest the state has is settled for
  recover ("What the apply recorded stands in for the events"), so `applied`
  there, with the digest of a state that has nothing, would take away a
  doubt that the death of the same process leaves, and the retry would
  create the object again. Recorded as `in_doubt`, the creation is imported
  by the ID in the journal where the journal has its end, and is in doubt
  where it has not. Every address that the report of the apply names is
  recorded so. For a moved object both are the new address, which has the
  row (13.3), and the after-digest says that the state has nothing there;
  the address that the object came from has no row and is not named.
- *Whether the state has the object* of a creation that ended is asked by the
  attribute that the engine named it by, with the value that the engine
  told. Two kinds of type have no such answer: one whose objects have nothing
  that the engine takes for an ID, and one that the engine names by
  something that the state does not have as a string of its own, such as a
  name in its tags. For those, an object at an address that had none before
  the apply is the new one. At an address that had an object before, as for
  a replacement, one object says nothing, the old one set aside or not, and
  the state counts as not having the new one. An address to which the plan
  moved an object had an object before in this sense, although the state had
  it under another address: the engine has the old object under the new
  address from the start of its apply. That is the safe side, and it
  has a price: after any failure of an engine that replaced such a resource,
  the apply is left to recover, although the engine may have ended by
  itself.
- *How it ends.* The transaction becomes QUARANTINED at once, by way of
  APPLIED as after a foreign write, with no lease left to run out. The report
  is `needs_attention`, exit code 4, with IN_DOUBT for the addresses whose
  write is in doubt and of the creations that the state lacks, and `recover`
  as the next action. The journal is marked complete unless the output was
  cut: the engine has ended, and what has no start in it was not begun. The
  log of the run says what showed that the engine did not end by itself, in
  tfbraid's words, and at which addresses nothing was committed; the report
  has the addresses in its list and gives no reason for each (13.10).
- *Recover* then does what it does after the death of a process, with the
  process that held the transaction gone by itself. It imports a creation
  that ended by the ID in the journal, looks for one without an end by its
  natural key, and leaves it to a person otherwise. An update or a delete
  that has no end is read again. After a cut output, the state has what the
  engine did, if the engine ended by itself and could write it. If the engine applied
  everything, recover finds it there and ends the transaction. If the engine
  had also failed part way, the creations that it never got to have no
  event, are recorded as `in_doubt` like every write of which nothing was
  read, and are not in the state: recover looks for each by its natural
  key, and without one leaves it to a person, who finds nothing and
  releases. Up to v0.2.5 that case was PARTIAL with a retry. It is the safe
  side: after a cut, nothing tells a creation that never began from one whose
  events were not read.
- *With a push that is refused as well* the transaction stays as after any
  refused push, and no state is kept on disk where the state of the engine
  does not say what a creation left, whatever place the user named: recover
  with such a file would commit it and look for nothing. Recover without a
  file works from the journal and reality.
- *A rollback* ends the same way, and so does the apply of reconcile, which
  is an apply.
- *What is left.* A file that a tfbraid up to v0.2.5 kept after its engine
  was killed, taken by `recover -state`, is still committed as it is, with
  nothing looked for. The row of the creation then stays `in_doubt` (13.3),
  and nothing else says so. And an engine that is killed after it reported
  the end of an update or a delete, and before it wrote its state, leaves a
  state that is behind; the next plan reads those objects again.

**Merging.** ([ADR 0010](adr/0010-merge-in-a-job-of-its-own.md). Tested with
a stand-in for GitHub, and tried on GitHub without a cloud,
[e2e/merge](../e2e/merge/README.md).) After an apply that ended COMMITTED, `command: merge` of the
action merges the pull request, in a job that checks nothing out and has no
credentials but the token that merges. No command of tfbraid does it.
- *When.* `command: comment`, which checks the report of the apply, says in its
  output `committed` that the report is of the commit and the pull request of the
  workflow and has a transaction of kind `change` that is COMMITTED. The merge
  reads no file of the job that applied.
- *What.* The commit that was applied, by its full ID: GitHub refuses if the
  pull request has another last commit by then. It has to be open, of this
  repository, for the named base branch, no draft, and in no stack.
- *By the rules of the branch.* The call says that no rule is bypassed. Where the
  rules of the branch name a merge queue, or cannot be read as a whole, nothing is
  asked for. What GitHub refuses is not tried in another way.
- *Not what decides about later runs.* A pull request that changes anything in
  `.github/` or `.tfbraid/`, or a `CODEOWNERS` where GitHub reads it, is applied and
  not merged: the approval is asked about resources, and no plan shows such a file.
  Names count in any case of letters, and so does the name before a renaming. The
  list of files has to be whole and of the applied commit, or nothing is merged. The
  comment before the approval says which it will be. GitHub does not hold such a
  merge back, as the trial showed.
- *On the word of a person.* The comment that asks for the approval says that the
  run also merges, and with which method, and the merge takes the method from an
  output of that comment, which is empty if it did not say so.
- *After an approval by a comment* ([ADR 0011](adr/0011-approval-by-comment.md);
  it ran on GitHub in a trial with the method squash, of which
  [docs/validation](validation/2026-12-assumptions.md#the-merge-after-a-comment-on-github) has the
  record) the word is in the
  line that the approver wrote: the line that names a merge and its method. The
  workflow names the method, and the job that merges asks GitHub about the comment
  again, by the script that checked it for the apply, and compares the method, the
  commit, the digest, and the pull request by itself (13.11). A comment that
  approves the apply alone is never merged.
- *A request of somebody else* that GitHub has already is waited for. If it merges
  the applied commit, the landing follows, and a comment says in what that request
  differed from the one above.
- *A refusal* fails the job and is said at the pull request, how things stand
  first and then what to do. The transaction stays COMMITTED and keeps its reservation, and a merge by a person
  is followed by a landing as ever.
- *A second attempt* of the run finds a merge that is there, so that the landing
  can follow, and makes none: the transaction can have been rolled back since.
- *The landing* is the next job of the same run, in a checkout of the base
  branch, because a merge with the token of a job starts no workflow.

**Landing.** (What the work tree must have as its backend is above, "The
backend of a change and of the work tree".) After the PR merges, if any output's dependencies include an
address in W, plan the base branch with `-refresh=false`, targeting that
output's dependencies. If the plan changes no resource, apply it to settle the
output **[A8b, A8c]**. If it would change one, another transaction is still in
flight and will settle the output when it lands. Then release. Reconciliation
settles outputs by the same plan, for the instances that it compared (13.9,
step 5).

What `land` does with the transaction that it is given:
- **Which one.** By ID, the transaction of that ID. With `-pr`, the one of
  the pull request that changed last among those that are COMMITTED, PARTIAL,
  or LANDED.
- **By status.** A COMMITTED transaction is settled and released, and ends
  LANDED, if its change is not missing in the base branch ("The merge",
  below). A PARTIAL one needs a word more (next). For one that is LANDED already nothing is settled
  or released and the result is `ok`, so that a job can be run again; only
  the recorded commit can change, see "Landing again" below. Any other status
  is an error, and nothing changes.
- **PARTIAL.** `land` refuses a PARTIAL transaction: the result is `blocked`,
  exit code 3, with `PARTIAL_APPLY`, the addresses for which the log has no
  write with the outcome `applied` (13.3), and `retry` as the next action.
  Landed, nothing would hold or go on with what is left. The refusal is no
  dead end:
  - *The retry works after the merge as well.* An apply with `-tx`, or with
    the pull request, goes on with the transaction from the base branch
    (13.1, "A head that the base has already", case 2). Its head has to merge
    into the base. The head of the pull request may not any more, once later
    commits changed the same lines, or may be gone; so the finding says to
    name the fetched base branch for both `-base` and `-head`, which has the
    change however it was merged. The transaction then records that commit as
    its base and head, and "The merge" below is asked of that one.
  - *`-unfinished`* lands it as it is, with the same finding as a note. What
    its apply did not finish stays undone, a later apply of the pull request
    begins a new transaction, and reconcile shows what differs from the base
    branch. It is also the way out if a retry finds nothing left to do: a
    plan without writes reserves nothing, so the transaction stays PARTIAL,
    and a line in the log of the retry names the option.
  - *A rollback* that is PARTIAL is gone on with by running the rollback
    again (13.8), which is what its finding names.
  - *A repair* of reconcile lands without the option, as before. It is PARTIAL
    only after recover. No command goes on with it, and reconcile itself lands
    a repair that failed part way: the next run finds what is left (13.9).
- **The commit.** `land` runs in a checkout of the base branch after the
  merge, and records the commit that is checked out there (`HEAD`) with the
  transaction, as the commit of the base branch that has the change. From
  then on a plan is refused on a base commit that does not contain it (13.1,
  "Snapshot order"). The commit is read before the outputs are settled, and it
  is the one whose configuration they are settled with.
  - `-base <ref>` names the commit to record, for a landing whose checkout is
    not the base branch: the commit that the ref stands for in the clone,
    which tfbraid does not fetch. A ref that names no commit is an error, and
    nothing is released or recorded.
  - Where `-dir` is no checkout of a git repository, the landing records no
    commit, with a warning. With `-skip-outputs` it releases all the same;
    without, the outputs are settled first, and that needs the configuration
    of the checkout, so the transaction stays as it is if there is none.
  - A repair of reconcile (13.9) records the base commit that it applied,
    which its transaction has, wherever its landing runs: that commit is what
    the resources follow now. `-base` goes before it.
- **Landing again** corrects the record. For a transaction that is LANDED and
  that the registry still has, `land` works out the commit as for a first
  landing. If that is another one than the recorded one, or none is
  recorded, it records it in one swap, bound to the epoch of the transaction
  as the landing was, and a line of the log names the old and the new commit.
  Nothing else of the transaction changes: it released where it did and
  ended when it did. A run in the same checkout as before changes nothing,
  and neither does a run that can read no commit. This is the way out for a
  landing that ran in the wrong checkout (13.1). Without `-base` the record
  only moves forward, or away from a commit that the history of the checkout
  does not lead to: a job that is run again in a checkout that has moved on
  records the newer commit, which is stricter and still true. A run in a
  checkout from before the landing, or in a clone that does not have the
  recorded commit, keeps the record and says so in the log: an older commit
  in its place would let a plan on a base from before the change pass again.
  A run in a checkout that certainly does not have the change ("The merge")
  keeps the record as well, or leaves the transaction without one, and says so
  in the log: the transaction has ended, so the run is `ok` and refuses
  nothing. A run on the branch of the pull request, which has the change,
  still makes a right record wrong; the next plan is then refused, which is
  the safe side. With `-base` the commit that is named is recorded, whatever it
  is.
  A transaction that the registry has forgotten has no record of its own;
  if its commit is the one that stands for the forgotten landings, a line of
  the log says that only `recover -forget-base` removes it.
  - A transaction that is released without a landing of its change records
    none: by `recover -release`, by a rollback that takes over the
    reservation of the transaction that it undoes, and the repair of the
    state by reconcile, which applies no configuration. The rollback itself
    lands like a change, in a checkout of the base branch.
- **The merge.** Before anything is settled or released, `land` asks whether
  the commit that it would record has the change that the transaction applied.
  Git alone answers. No hosting service is asked, and no message of a commit
  or name of a branch is read. There are three answers:
  1. *Merged.* The commit contains the head commit of the transaction (a merge
     commit or a fast-forward), or merging that head into it changes no file
     (a squash or a rebase; 13.1, "A head that the base has already"). A
     commit from before the base commit of the apply is asked for the first
     only: a change that only removes something changes nothing where the
     thing does not exist yet, and that proves nothing. The
     base branch may have changed the same lines since, and the merge with its
     newest commit then changes a file or conflicts although the change was
     merged. So the second question is also asked of the commits before it:
     the base commit of the apply, which has the change if the apply was a
     retry after the merge, and the first-parent history from there on, the
     oldest first, 500 at most. One commit that has the change is proof. A
     change that was merged and then reverted counts as merged: the base
     branch had it, and what it says now is what counts.

     A commit can contain the head although the base branch never had what it
     changed: a later commit of the pull request took it out again, and a
     merge commit brought in both. So where the head is contained, the change
     itself, from the base commit of the apply to what was applied, is looked
     for in the same commits. If none has it, the transaction lands, because
     its pull request is merged, with `NOT_MERGED` as a note that does not
     block. Mostly a later commit, or the merge, only touched the same or
     neighbouring lines, which git cannot tell from taking the change out. If
     it was taken out, the resources are not as the base branch wants them,
     and reconcile shows it. Nothing is said in a shallow clone, or of a
     commit that does not contain the base commit of the apply.
  2. *Not merged, and certain.* The clone is not shallow, it has the head
     commit and the base commit of the apply, every commit in question was
     compared, and none has the change. The landing is refused: `blocked`, exit
     code 3, with `NOT_MERGED`. The message says what can be the case, the most
     common first. The pull request is merged, and a later commit of it, or
     whoever merged it, touched the same or neighbouring lines: a comment, a
     block added to the same new file, a rename, formatting, a conflict that
     was resolved. Git cannot tell that from a change that is missing. It is
     mostly harmless, and `-unmerged` is the way. The
     checkout is from before the merge: fetch. The pull request is not merged:
     merge it. The change is given up: `tfbraid rollback`, which undoes it in
     the resources and ends the transaction. It is offered only where it can
     find the change (13.8, "The configuration"). (`recover -release` is no way for
     a COMMITTED transaction, and undoes nothing.) *`-unmerged`* lands it,
     with the same finding as a note, and reconcile shows what is left to
     apply.

     A commit that is an ancestor of the base commit of the apply, and does
     not contain the head, gets the same finding with its own message: the
     checkout is older than what the transaction was applied on. That is a
     landing job that is run again, on the commit of its first run, after the
     transaction was finished from the base branch. The next actions are
     `fetch` and `retry`, and the message names `land` with `-base`. The
     action does it by itself: in a job for a push that is run again, without
     `base`, it fetches the branch that was pushed and passes it as `-base`,
     if that contains the checkout. If it does not, the branch was rewritten,
     and the job fails: the landing would record a commit that the base branch
     lacks. A landing job at a squash that was merged while its apply ran is
     refused as older, too, if the apply was made on a newer base; run again,
     it passes.
  3. *Cannot tell.* The head commit is not in the clone, as when a branch is
     deleted after a squash; the clone is shallow; the base commit is missing;
     the bound is reached; git failed to compare; the transaction names no
     head; or `-dir` is no checkout. The landing goes on, with `NOT_MERGED` as
     a note that does not block, and a line of the log that says what is
     missing and which fetch brings it. A commit that is missing is never
     read as "not merged". A shallow clone can still prove a merge.

     *`-checked`* refuses such a landing (decided on 29 December 2026;
     [ADR 0015](adr/0015-land-checked.md) has the decision and its price): the
     result is `blocked`, exit code 3, with `NOT_MERGED` as a finding that
     blocks, and nothing changes in the coordinator. It covers each of the
     seven cases alike, for a change and for a rollback, and nothing else:
     what is merged lands, what is certainly not merged is refused as
     without it, a head that the base contains without its change (1) stays
     a note, and a repair is asked nothing. The note is enough where a
     person reads it before the next step. A job reads nothing, and after a
     landing that was not checked the reservation is gone while the base
     branch may still have the change, so a job that lands a transaction
     which a clone often cannot check passes the option: the action does for
     a landing by `tx` (13.11), and not for one by `pr`, where it fetches the
     head of the pull request first. The next actions are `fetch`, `retry`,
     and `ask_human`. The fetch has a command where one is known:
     `git fetch --unshallow origin` in a shallow clone, the head by its ID
     where the clone lacks it, and for a rollback the branch
     `tfbraid-rollback-<tx>` that the push of its report names (13.8).
     `ask_human` has no command: a person looks whether the base branch has
     the change, and lands at a machine with `-unmerged`. `-checked` and
     `-unmerged` together are an error before the registry is read, and nothing
     lands: one says that nothing lands without the check, the other that it
     lands whatever the check says, and no order between them is guessed. An
     error is the safer answer than either reading, and `-unmerged` stays
     what it was, the word of a person, in a command that a person types
     without `-checked`.

     *What `-checked` asks beside the merge* (decided on 30 December 2026,
     after a review found three landings that it let through;
     [ADR 0015](adr/0015-land-checked.md)). The question
     above is whether a commit has the change. It is not whether the commit
     is of the base branch, and git answers it wrongly for a commit that is
     not: the commit of a rollback takes a change out, and merging it into a
     branch from before that change makes no difference there, so such a
     branch "has" the rollback. Three rules, all of them only with
     `-checked`, and none for a repair:

     - *The commit follows the base commit of the apply.* The transaction
       records the commit that it was applied on, which is what the apply
       was given for `-base`, and where that is a commit of the base branch
       every commit of the base branch since contains it. A commit that does
       not is refused with `NOT_MERGED`, whatever the merge says: a branch
       that left the base branch before that commit. A commit that is older
       than the base commit keeps the message of 2. Two costs, and for both
       a person looks and lands at a machine without `-checked`:
       - a base branch whose history was written anew since the apply is
         refused;
       - so is a change that was applied on the branch of another pull
         request (a stacked change), once that branch is merged with a
         squash or a rebase. Its base commit is the tip of that branch,
         which the base branch never contains, and the clone cannot tell
         this from a branch that left the base branch. A merge commit of the
         parent brings the commit, and then nothing is refused.

       Where this cannot be told, the landing is refused as one that could
       not be checked, with a message of its own: the merge was found, so it
       does not offer `-unmerged`, and the way out that it names is a
       landing without `-checked` at a machine. The next actions say what
       can help. The clone lacks the base commit: `fetch` with
       `git fetch origin <ID>`, `retry`, `ask_human`; a commit that origin
       has on no branch any more is not brought by that. The clone is
       shallow: `fetch` with `git fetch --unshallow origin`, `retry`,
       `ask_human`. The transaction records no base commit, or git could
       not compare: `ask_human` alone, because no fetch brings anything.
     - *A rollback that applied the base branch as it was does not land on a
       commit that has the whole change which it undid.* Its base and its
       head are one commit, so it is "merged" on every commit that follows,
       also after someone merged the pull request of that change: the base
       branch then says what the rollback undid, and a plan from it would
       write it again. The change is what the other transaction applied, as
       one commit on its base (13.8, "The configuration"), and two questions
       are asked of the commit to record. Taking the change out gives other
       files: the commit has some of it. Putting the change in gives the
       same files: the commit lacks none of it. The landing is refused where
       both hold, and where taking the change out of the base commit of the
       rollback changes nothing, so that what the commit has came after the
       rollback. A change that was merged and taken out again lands.

       A part of the change is no merge of it. Another commit that makes one
       of the same edits, as to one of two files, answered the first
       question alone, and the first version of this rule refused for that,
       with a message that called it a merge (found by a second review). It
       is not refused now.

       *The commits of the change are fetched* (decided on 31 December
       2026, issue 261). After a squash or a rebase whose branch was deleted,
       no branch has the commits of the change, and the clone of the landing
       lacks them. The first form of this rule could not tell there, and
       that is the landing by the book: the pull request closed, its branch
       deleted. Now the landing fetches the base commit and the head commit
       of the other transaction from origin, each by its ID, where the clone
       lacks it. Where the last attempt of that transaction added nothing,
       the change is that of an earlier attempt, and the commits that the
       journal has of those are fetched as well. GitHub gives a commit by its
       ID while a ref has it, and it
       keeps the head of a pull request under `refs/pull/N/head` after the
       branch is gone. With the commits in the clone the two questions are
       asked as above, and a squash or a rebase of the change is refused
       like a merge commit. It is the one fetch of commits that tfbraid
       makes itself (13.1, "tfbraid does not fetch"), and it is made here
       because nobody else can make it in time: what is missing refuses
       nothing, so no caller is told to fetch before the reservation is
       gone, and the IDs are in the coordinator, which the script of the
       action does not read. The fetch only adds objects. It writes no ref,
       no tag, and no `FETCH_HEAD`, fetches nothing that the clone is set up
       to fetch along, and git asks nothing at a terminal. It takes the
       options of git 2.29; what it is for needs git 2.40, as a rollback
       does. An ID names one commit, whatever origin answers, but only an ID
       of the length that the IDs of the repository have: one of 64 digits
       is the name of a ref in a repository of SHA-1, and is not fetched. It
       is made only with `-checked`, only for such a rollback, and only for a
       commit that the clone lacks. All that one landing fetches ends after
       two minutes, with what it started. On Windows git alone is ended then:
       a program that it started, such as `git-remote-https` or `ssh`, can
       live on, and `ssh` can still ask at the console. Nothing is fetched
       into a shallow clone, where one commit could bring a long history
       along, or without a remote that is called origin. In a partial clone,
       what 13.1 says holds.

       What the rule cannot tell is not refused, and the report says so:
       `NOT_MERGED` as a note that does not block, with what was missing.
       That is a part of the change only; a clone without the commits of
       that change where origin did not give them, or where they were not
       fetched; a coordinator that does not have the transaction; a base
       commit of the rollback that had a part of the change already; and
       lines of the change that were changed again, for which git gives a
       conflict and no answer. Origin does not give a commit that it has on
       no ref any more, as on a server that keeps no ref of a pull request,
       or for a change that had no pull request and whose branch was
       deleted; nor where it gives no commit by its ID, or wants credentials
       that the clone does not have; and it gives nothing where it is not
       reached, as for a failure of the network or of DNS. The note then
       names the commit and says that origin did not give it, and what git
       said is in the log, without the parts of a URL that can hold a
       credential. Where the fetch did not end in time, or brought no commit
       of that ID, the note says that instead.
       Refusing there would refuse a rollback for what a server keeps, and
       a rollback of a change whose branch was deleted is what a person is
       told to do. So the rule is effective for a merge that the clone can
       see whole or can fetch: a merge commit, a fast-forward, or a squash
       or rebase whose commits a ref of origin still has, and only while no
       later commit changed the same lines. The order that protects where
       it is not is for people: close the pull request, then land. The note
       is in the report, in the summary of the
       step, and its code is in the last line of the log of the action, so a
       job that reads none of them still leaves it where a person finds it.
     - *A second landing moves the record only where a first would land.* A
       second `land` of a transaction that has landed releases nothing and
       only records another commit, and by default a person who names one
       with `-base` gets it recorded, whatever it has: it is the way out of
       a landing in the wrong checkout. With `-checked` the commit has to
       pass what a first landing with `-checked` asks: the change is found
       in it, and the two rules above. Else the record stays, the result is
       `blocked` with `NOT_MERGED`, and the message says that the
       transaction has landed. A record that moved to a commit from before
       the change would let plans on an old base pass again (13.1). The
       recorded commit again, and without `-base` a checkout that is behind
       it or lacks the change, change nothing and block nothing, as before:
       that is a job that is run again. A job that is run again with `-base`
       after the base branch moved names another commit, and is asked: where
       the clone lost what the first run had, as the branch of the revert of
       a rollback that was deleted since, the run ends `blocked` although
       the transaction has landed and nothing is wrong. The record stays,
       and the message says that it has landed. The note of the second rule
       comes with a record that moves, as with a first landing. A repair is
       not asked here either.

     *What `-checked` does not ask: which branch is the base branch.* The
     clone does not say, and no name of a ref is read. The commit that a
     rollback of a merged change applied passes every rule above before
     anyone merged it: it has its own change, and it is one commit on top of
     the base commit. It cannot be refused for being the head of the
     transaction, because after a fast-forward the base branch is that very
     commit. The same goes for the head of a change, and the limit below
     says so for every landing. So with `-checked`, too, the caller says
     what the base branch is. The action, which is the caller that nobody
     watches, takes only `origin/NAME` for a landing by `tx`, and no branch
     whose name begins with `tfbraid-rollback-` (13.11).

  *For a rollback* the change is the commit that takes the change of the other
  transaction out of the base branch (13.8): its transaction has that commit
  as its head, so the same question is asked. While the base branch lacks it,
  the landing is refused, and the next action pushes the commit. The commit is
  on no branch, so a clone that never got it cannot tell, and lands with the
  note, or with `-checked` is refused, and the message then names the branch
  of the rollback and no ref of a pull request. A rollback that
  applied the base branch as it was has the same commit as base and head, and
  is merged by itself; with `-checked` it is asked whether the change that it
  undid was merged since (above). *A repair* of reconcile applied a commit of the base
  branch: there is no merge, and nothing is asked.

  The action fetches `refs/pull/<number>/head` before it lands, because GitHub
  keeps the head there when the branch is gone. That fetch is quiet and never
  fails the job; it is left out in a shallow clone, where the head alone shows
  nothing. `NOT_MERGED` is a code of its own: `STALE_BASE` says that a base
  lacks what has landed, and `MERGED_NOT_APPLIED` the opposite.

  Limits:
  - That the commit is of the base branch is not checked. A checkout of the
    branch of the pull request contains the head, and passes. So does the
    merge commit that CI tests a pull request on: the action refuses to land
    from the checkout of a pull request that is not merged, which it knows by
    the ref of the event, unless `base` is set. Without `-base`, and with a
    checkout that contains the head, `land` looks whether the default branch
    of `origin`, if the clone tracks it (`refs/remotes/origin/HEAD`), contains
    the checkout. If it does not, the log has a warning and no more: the base
    branch can be another one, or the clone old. With `-unmerged` such a
    landing is refused, also if no default branch is tracked: the option says
    that the base branch does not have the change, and the checkout has the
    very commit. Recorded, that commit would have every plan refused. The
    same goes with `-unmerged` for a checkout that lacks the head, as that of
    a pull request which got other commits since: it is refused if the default
    branch is tracked and lacks it, and has a warning if none is tracked.
  - A commit that neither contains the base commit of the apply nor comes
    before it, as on a release branch, is asked by its own content and by the
    first-parent history that it does not share. A change that was
    cherry-picked there is found, unless the same lines were changed in the
    picked commit itself. A change that only removes something passes on a
    branch that never had the thing.
  - The first-parent history is that of the base branch if pull requests are
    merged into it. Where the base branch was merged into another and moved
    there by a fast-forward, a squash before that can be missed if the same
    lines changed since, and the landing is refused until `-unmerged` is given.
    The same goes for a branch such as `develop` that is merged into the
    branch that is landed on: the squash is behind the second parent, only the
    merge commit is looked at, and it has the change unless the same lines
    were changed on `develop` before that merge.
  - With `-unmerged`, or where the clone cannot tell, the reservation of a
    change that is not merged is released, and a plan on the recorded commit
    is not refused. The plan of the outputs is then of a configuration without
    the change. Where it would change a resource, as it does when an output
    reads a resource that the change wrote and the base branch has otherwise,
    the outputs are left as they are, as if another transaction were in
    flight; where it would not, they are written from that configuration.
- **Another checkout.** The outputs are settled with the files that are
  checked out. If these are not the files of the commit that is recorded, as
  with `-base` or in a job that is run again, an output that was changed since
  would go back to its old value. So nothing is settled then: the landing goes
  on with the note `NOT_SETTLED`, and reconcile settles the outputs. The trees
  of the two commits are compared as a whole, because what an output reads can
  be in a local module or a file anywhere in the repository. That is the safe
  side: in a repository with much else in it, a commit that has nothing to do
  with the root module leaves the outputs to reconcile as well.
- **A failure to settle** is an error, and the transaction is not released.
  `land` is run again, or with `-skip-outputs`. One failure is of the state
  and does not pass by itself: the base branch moves an object that the
  state still has under its old address (13.1), as after an apply by tfbraid
  up to v0.2.5, and an output reads that object. The plan of the outputs is
  limited by `-target`, and the engine makes none while a move is left out.
  The error names `-skip-outputs`; the engine's words ("Moved resource
  instances excluded by targeting") are in the log of the run, and in no
  report (13.10). The next apply
  of any change moves the object; the output is settled by the landing of a
  transaction that wrote what it reads, or by reconciliation.
- **`-skip-outputs`**, `skip-outputs` of the action, releases without
  settling. Nothing is planned or applied, and the engine is not run. The
  outputs that depend on what the transaction wrote stay as they are until
  another landing or a run of reconciliation settles them. Reconciliation
  ends its own repairs this way, because it settles the outputs itself.

**Retry.** An apply continues a PARTIAL transaction: the one that it is given
by ID, and else the PARTIAL one of the pull request. It plans again, on a state
that has what the earlier attempt did, and Δ of 13.1 alone no longer tells
what is left to do. A creation that failed left an object that is marked, and
every plan replaces it, the plan of the base branch too if the base
configuration has the resource. With that replacement in both plans, what
reads the object is planned alike in both, with a value that is not known.
None of it would be in Δ, and the retry would end COMMITTED with the readers
at their old values. So a retry keeps, as targets beside Δ:
- every address that an earlier attempt recorded as a write (`tx_writes`,
  13.3) and that the head plan still changes, also when the base plan has the
  same change;
- every address that the head plan changes and that reads such an address,
  through the chains of 13.1, "Alike in both plans". Whether the value that
  it reads changes is not asked.

An address that no plan changes any more is done, and its row stays as it is
(13.3). What is kept has the label of 13.1 step 4: `diff` if it is in Δ, by
its values or by the rule "Alike in both plans", and else `pending`, because
the base plan has the same change, or `drift`. A PARTIAL transaction without
rows is taken by the addresses that it holds for writing. If the rows cannot
be read, nothing is planned.

**A retry is of one attempt.** The plan of a retry must be of a state that
has all that the earlier attempt wrote. Nothing in the registry says so by
itself: a transaction is never in its own way, and a partial apply moves no
log position. So the planner notes which attempt it continues, by the epoch
that the PARTIAL transaction has before the state is read, and a reservation
under the ID of a PARTIAL transaction names that epoch. If the transaction is
at another epoch, or the plan continues nothing, the reservation is answered
as stale and the apply plans again (13.1 step 5). That is the case of two
applies of one pull request at once: the second plans while the first applies,
waits for it, and finds it PARTIAL. Its plan is from before what the first
wrote; applied as it is, it would create again what the first created. It is
also the case of two retries of one transaction of which one is slower. A
rollback that goes on with its own earlier attempt says the epoch in the same
way.

`plan` does the same for a pull request that has a PARTIAL transaction, so
that its digest is the digest of the retry. It cannot for a transaction that
has no pull request and is named to `apply` by ID only: that apply then
answers PLAN_CHANGED with the digest to approve.

The forecast of that plan is the forecast of the retry as well. The PARTIAL
transaction still holds its footprint, and the retry reserves under its ID
(13.2): so the plan asks the registry under that ID, too. The transaction is
then its own and not in its way, and the footprint that it kept is asked for
together with the new one. A transaction that waits for a part of what is kept
does not block the plan, as it will not block the retry (13.2, "Fairness").
Every other transaction is in the way as for any plan, the PARTIAL one of
another pull request included. Only a PARTIAL transaction is continued: any
other transaction of the pull request that still holds its footprint is in
the way of the plan, as it is in the way of an apply.

**Recover.** The private state of a lost process is gone, so `recover` works
from the journal and from reality, and changes no real resource: it reads
objects again and imports them, and an import only reads. In a private
workspace with the configuration that was applied, it reads the written
instances that the state knows again, which covers updates and deletes whether
they finished or not, and with them both addresses of every object that the
change moves and that the state still has under its old address (above,
"Moves"); imports each object whose creation ended; and commits
the result like an apply, except at an address that it leaves in doubt while
the object that the state has there still exists: there it writes nothing
("The state decides first", below). Nor does it write where reading again
finds no object, the journal of the last attempt has no update, delete, or
replacement there, and the change gives the resource another provider than the state names, such as another
alias, or gives that provider other settings ("The settings of the provider",
below), or a change before it did so and was merged without an apply: it can then look
in another region, and the entry is all that is known of an object that may be alive. It
stays, and a note `DRIFT_IN_RANGE` names the address, unless recover finds and imports
the object that the change created: that one is committed in its place, and the log says
so. A creation in the journal is no reason to take the entry out: the provider of the
change had then found no object, and one that failed left none. The same holds where
reading again finds something else than the state has, if the journal has no event there
at all: an object whose ID is its name can be there twice, in two regions, and what was
read can be the other one. The entry stays as it is, a note `DRIFT_IN_RANGE` in other
words names the address, and the transaction is PARTIAL, whatever a plan of what was
read says. A provider that a module takes from above without the plan saying from where
counts as another, and so does every one where the change cannot be planned. A creation
without a recorded end that recover cannot settle, a planned creation without any event
in a journal that is not known to be complete, or an import that the provider refuses,
is IN_DOUBT: the transaction stays QUARANTINED and a person decides. Otherwise it
becomes COMMITTED if a plan of its writes has nothing left to do, and PARTIAL if a retry
has to finish it. It is PARTIAL as well if that plan cannot be made: nothing then says
what is left, and the retry finds out. A recover that ends PARTIAL needs attention
(13.11), whichever it is: its report has PARTIAL_APPLY with the retry as the next
action, and with the addresses that are left if the plan told them. Recover takes the
transaction over first, so that the lost process, should it only be slow, cannot record
an end later. Its own end is bound in the same way: it sets the final status at the
epoch of its take-over, and if another run has taken the transaction over since, it
stops with an error and leaves the status to that one (13.3).

An object whose creation ended is imported by the ID in the journal, or, if
the rule of its type has an `import_id` (13.4), by that template. The policy
is the one that the change was planned with: that of its base commit (13.5).
The planned values come from one plan of the written addresses whose type has
a template, made in the private workspace without a refresh, and only when a
value is needed that the journal does not have. If the template cannot be
filled in, because it needs a value that no plan has, such as a name that the
provider made up (`name_prefix`), the ID in the journal is tried in its place.
That ID is the provider's own name for the object that was created, so it
cannot lead to another object of the type; for a type that is imported by
something else the import fails, and the object is IN_DOUBT.

**The settings of the provider.** A state names the provider of an object, by
source, module, and alias, and none of its settings. So where the provider is
the same and an object is not found, recover asks whether the provider looked
where it looked before. It compares what the configuration that was applied says
about the settings with what every configuration says that the object can have
been made with, as far as the log knows them: the base commit of each attempt of
the transaction, what each attempt applied, and for a rollback the same of the
transaction that it takes back. The last two matter where base and head are
alike: a retry after the merge or after the change of the provider was dropped
again, and the rollback of a change that was not merged, which applies the base
branch as it is.
- *What is compared.* The block that the state names, which for a resource in a
  module is the one that the module gets its provider from. Of the block, every
  argument and nested block but `alias` and `version`, as text without comments
  and layout. Of what it reads, the definitions, through every step: locals;
  variables with their defaults and the arguments of the module calls that set
  them; the outputs of modules with the call, its `source`, `count`, and
  `for_each`; what a call has for `each` and `count`; the directory of a module
  that says `path.module`. Of a file that it reads with a function, the content;
  and of a file of the checkout that a constant text in all this names, relative
  to the root module, since a provider can read that by itself
  (`credentials = "key.json"`). Where a variable of the root module is read, its
  value in the files of values that the engine reads, the last one that has it:
  `terraform.tfvars`, `*.auto.tfvars`, their JSON forms, and those that
  `-var-file` names in `TF_CLI_ARGS_plan`, which every reading gets (13.6,
  "Options from the environment"). A text in the value, in a list or an object as well, can
  name a file like any other. The rest of such a file does not count,
  unless it cannot be parsed.
- *What counts as other settings.* Any difference in that. Which argument says
  where a provider looks is not known for every provider, so `default_tags`
  counts like `region`. A block that is new, or gone, counts; an empty one is
  like none. The version of a provider is not another place: not in
  `required_providers`, not in the lock file, and not in the block.
- *What cannot be told* counts as other settings: a value from a resource, a
  data source, or an ephemeral resource, which is in no configuration; a path
  that constants do not make (what is followed is in 13.1, "Another provider"), one
  outside of the repository, a directory, or a file that is not there; `path.module`
  and its like outside the path of a function that reads a file; the function of a
  provider; a file that is not a regular one, is larger than 4 MiB, or is reached
  by a link out of the checkout, none of which is read; a `-var-file` with an
  absolute path, or with one that leaves the checkout; a variable of the root module
  that gets its value with `-var`, whatever the files say, because that value is of
  this run and the log does not have the one of an earlier run; a file in JSON syntax in a
  module on the way; two local names of a module for one source;
  an earlier configuration of which the log does not have the commits, or that
  cannot be checked out or initialized; a run of recover with other inputs
  than the transaction recorded; an attempt, of the transaction or of the one
  that a rollback takes back, that had other inputs than the last one (`inputs`
  in `approval_checked`, 13.3); and a rollback of a transaction that the registry
  has forgotten and whose attempts do not say their inputs, for the history does
  not have them.
- *What follows.* The entry stays, as for another provider. An entry too many is
  read again by the next plan or by reconcile. One that is taken out while its
  object is alive is missed by nobody. An object that recover finds and imports
  for the change takes the place of the entry here, too.
- *The cost.* The earlier configurations are checked out and initialized in
  workspaces of their own, without a state, and nothing is planned there. That
  is done only if an object was not found, or is not what the state has, and its
  provider is the same.
- *Limits.* What is in no configuration cannot be compared, and nothing says that
  it differs: the credentials and the environment of the job (`AWS_PROFILE`,
  `AWS_REGION`, `TF_VAR_...`), a file outside the repository that a provider
  reads by itself, the content of an input (`-input`), of which the log has the
  path alone, that an earlier run was given another `-var-file`, of which the log
  has nothing, and a file that a template reads in turn. A recover with the
  credentials of another account takes out what that account does not have.
  - A file of the checkout that a provider reads by itself counts only if one
    constant text is its whole path. A path that is put together from a variable
    (`"${var.env}/kubeconfig"`), and a directory, are not seen.
  - An attempt of a version from before `inputs` does not say what it had. As
    long as the registry has the transaction, that alone counts for nothing, or
    every transaction of an older version would keep its entries: the attempt is
    taken to have had the inputs that the registry has. One that had others is not
    told apart.
  - A difference that is not of the transaction is asked about only where nothing was
    found (below). If another object with the same ID is there, it is taken for the
    one of the state.
- *A change from before the transaction.* The base branch can have had the settings
  already at the base commit, as after a merge without an apply. The entry is then from
  before them, and all that the transaction knows looks in the new place. So where
  nothing was found and the above would take the entry out, recover asks the log as a
  plan does (13.1, "An object that is not found"): where the object is alive with
  the settings from before, or nobody can tell, the entry stays, with the same note.
  - The transaction has held the address since its snapshot, so only the runs and the
    transactions up to that position of the log count. A run on a newer commit since
    then does not make the entry stay.
  - The object is read with the earlier configuration, in a workspace of its own with
    the state, only where the settings differ or cannot be told.
  - A loss that somebody accepted for the apply is not taken for accepted here: the
    entry stays, and the retry needs `-accept-loss` again.

**The last attempt.** The journal of a retried transaction has the events of
every attempt, and only the last attempt is the one that died. Recover reads
the journal by attempts: what is open is what the last attempt began and did
not end, and of the attempts before it only what nobody has settled.

- *Which events are its journal.* The last `journal_begun` is of the last
  attempt that can have changed anything, because no attempt starts its
  engine without that event, and what follows it is the journal of that
  attempt. That journal is known to be complete if a `journal_complete` with
  the same epoch follows. The mark of an earlier attempt comes before the
  event and does not count for the retry, whatever the retry got into the
  journal, nothing included. A process that lost the transaction and still
  writes its mark later names its own epoch, which is not the one of the
  last attempt. If such a process opens its journal late, after the retry
  did, the last `journal_begun` names an attempt that applied nothing and has
  no mark: the journal then counts as not complete, which is the safe side.
- *What it planned.* After `journal_begun` the attempt says what it is about
  to write: one `write_planned` for each address of its plan, with the action
  and a digest of what its snapshot of the state has there (13.3). All of
  them are stored before the engine starts, or nothing is applied. Recover
  concludes two things from the list.
  - The engine of the last attempt did nothing at an address that is not on
    it. A list that ends early is of an attempt that died before its engine
    started, so that holds for a list of any length.
  - For an address on it, the digest is what the state had when the attempt
    began. For a retry that is not what the row of `tx_writes` keeps, which
    is from before the first attempt (13.3).

  The list counts only if the `journal_begun` before it names a later epoch
  than every `journal_begun` before that one. If it does not, a process that
  had lost the transaction opened its journal late, the list that follows is
  its own, and the attempt that applied last may have planned more: nothing
  is concluded then. Each event of the list names the epoch of its attempt,
  and only those of the last attempt are read: what such a process writes
  late, into the journal of the retry, puts no address on the list of the
  retry and gives it no digest. So an address that the last attempt did not
  plan has no digest, whatever else the journal has. An attempt of a tfbraid
  from before `write_planned` has no list,
  and recover goes on as it did before the event: every row counts as one
  that the last attempt may have planned, and no retry has a digest of its
  own.
- *The attempts before it.* An attempt begins only on a transaction that is
  PARTIAL (13.2), and a transaction becomes PARTIAL in these ways.
  - The process of an attempt ends it by itself, after its engine has ended
    and the state of that engine is committed (above, "Commit"). What the
    engine created, or failed to create, is in the state as the engine left
    it. A process whose lease ran out, and that nobody took over, does the
    same: the lease that runs out makes the transaction QUARANTINED and
    leaves its epoch, so the process still holds it, and it moves it to
    PARTIAL only after its commit.
  - Recover ends it, and only with nothing in doubt: every object whose
    creation ended is in the state by then, imported where that was needed.
  - No engine ran. A retry that gave up its reservation, or whose lease ran
    out before it began, goes back to PARTIAL with nothing applied. And the
    repair of the state by reconcile (13.9), which reads again and applies
    nothing, goes from APPLYING to PARTIAL and on to LANDED when its commit
    fails.

  So two attempts never die one after the other without a run of recover in
  between that left nothing in doubt: a transaction whose attempt died is
  QUARANTINED, and no apply goes on with it. And what an earlier attempt
  *ended* is not read again. The ID in the end of a creation is not imported
  a second time, and a creation that failed is not a doubt a second time. An
  object of an earlier attempt that the state has no more was deleted since,
  outside tfbraid, or taken out of the state by hand: reading again finds it
  gone and takes it out of the state, and the plan of the change says that
  it is to be created. That is drift, and no doubt about the apply that
  died.

  None of these ways settles a creation that an earlier attempt *began and
  never ended*. That is what an attempt left, before an apply ended like a
  crash in that case ("An engine that ends without an end", above), whose engine was killed
  while its own process lived: the process committed what the engine left,
  recorded the write as `in_doubt`, and the transaction was PARTIAL with no
  run of recover. Nobody has looked for that object. So of the attempts
  before the last one, recover reads this: the start of a creation that no
  end follows in the journal of its own attempt. Such a creation is open
  like one of the last attempt, whatever the last attempt planned at the
  address, until one of two things ends it.
  - A run of recover settles it ("What recover settled", below).
  - A later attempt creates at the address and the journal has the end of
    that creation with its ID. That ID says which object is the new one, as
    it always did.

  A later creation that failed, or that ended without an ID, ends its own
  start and no earlier one: an attempt that failed its creation after an
  earlier attempt had left one open has said nothing about what the earlier
  one left. An update or a delete of a later attempt says nothing about a
  creation either.

  One more thing is read of these attempts: the end of a creation that has
  no start in the journal of the attempt in which it stands. Nothing says
  that this attempt made it. Events name no epoch, and a process that had
  lost the transaction can append the end of what it began at any time. Such
  an end is read as that of a process which never committed its state: with
  its ID the object is imported if the state does not have it, and an error
  is a creation that failed.
- *What recover settled.* When a run of recover ends with nothing in doubt,
  it appends `journal_settled` with the number of events that the journal had
  when the run read it (13.3). The run went through those events, looked for
  what they left open, and stored how each write went. A later run reads
  nothing of them for what is open, of the last attempt either if the run
  that wrote the mark did not get to end the transaction: the rows that it
  stored stand in for them ("What the apply recorded stands in for the
  events", below). So a doubt that was settled stays
  settled: a creation that the first attempt began, that a person imported,
  and that recover settled by the state is not in doubt again when the retry,
  which plans the address as an update, dies in turn.
  - The number says what is settled, not the place of the mark. An event
    that a process which had lost the transaction appended while recover
    worked, or after it, is not among the events that recover read. What
    stands between the settled events and the next `journal_begun` is such
    events and nothing else, because every attempt begins with
    `journal_begun`, and the next run reads all of it: a start, an end with
    its ID, an error. Where the end of a creation comes in after recover had
    settled its start, the start is read with it, so that an ID is taken
    for a creation that ended and an error for one that failed. Once a later
    attempt has begun, an event that such a process still appends stands in
    the journal of that attempt and is read as one of it; if that attempt is
    not the last, it is read as described above for the attempts before the
    last one.
  - There is no mark from a run that leaves something in doubt, from
    `recover -state`, which looks at no event, or from `recover -release`.
  - A mark that the log does not take is a warning. A later run then reads
    the open creations of the earlier attempts once more, as it does after a
    recover by a tfbraid from before the mark: an address that such a run
    settled can be IN_DOUBT again after a retry that died, until the
    transaction is released.
- *A journal without `journal_begun`* is from before that event, and nothing
  tells its attempts apart. All of it is read as the journal of one attempt,
  as before.

**A creation without a recorded end** may have left an object, and nothing
knows its ID: one that the last attempt began, or one that an attempt before
it left open ("The last attempt"). The state decides first, as for a
creation without an event
(below): an object at an address where the state had none before the
transaction is the one that was created, and nothing is looked for. Otherwise
recover looks for it if the rule of the type has both a
`natural_key` and an `import_id`: the first says that at most one object has
these values, the second how to find it. It fills in the template from the
planned values and tries the import in the private workspace.
- The import succeeds: the object exists. If the rule has an `import_check`,
  the object must have the planned value for each attribute there. Then it is
  committed with the other instances, and the address is not in doubt. An
  object that is not taken leaves the private state again. So where the old
  object of a replacement is gone, its entry goes out of the shared state all
  the same, and a person can put the right object there.
- The engine says that there is no such object: the create did not happen.
  The address is not in doubt and stays out of the state, and a retry creates
  the object.
- Anything else is IN_DOUBT, as without the rule, and the report says what
  stood in the way. Recover never guesses.

"No such object" is read narrowly. Terraform and OpenTofu, from 1.6 to the
newest tested, end such an import with status 1 and exactly one error, headed
"Cannot import non-existent remote object": the provider has prepared the
import and then, reading the object, found none. Only that counts, and the
text below the heading, which differs between versions, is not read. A second
error beside it, another status, and a provider that reports a missing object
in words of its own are failures like any other, and say nothing about
whether the object exists.

These stay IN_DOUBT:
- A type whose rule lacks one of the two fields, or that has no rule.
- A template that cannot be filled in (13.4), a plan that cannot be made or
  that does not create the resource, and an import that fails for any other
  reason.
- A creation that was reported as failed, unless the state has its object:
  marked, as the apply pushed it, or put there since. Such an object can be
  incomplete. The engine marks it for replacement in its own state, and an
  import by recover would bring it back without the mark. The marked object
  counts only if it is another one than the attempt found at the address
  ("The digest of the attempt", below). A retry that replaces the marked
  object of an earlier attempt, fails its own creation, and dies before it
  pushes leaves the state with the object that it found. Its mark is of the
  earlier creation; what the creation of the retry left was in the state of
  the process that died. One thing stands in for another object: the record
  of the attempt itself. An attempt records how its writes went when its
  engine has ended and its state is pushed, from the state of the engine;
  what it planned had no outcome before, and a creation that failed in an
  engine that did not end by itself gets `in_doubt` there, by whatever shows
  that it did not ("An engine that ends without an end", above). So a row
  `failed` with the after-digest that the state has says that the state has
  what the creation left, also where that is the object that the attempt
  found: the creation failed and made nothing. Up to v0.2.5 recover took any
  marked object for what the failed creation left, and reported nothing in
  doubt there, while the same death beside an object without a mark, or with
  no event stored, was IN_DOUBT. A transaction without rows in `tx_writes` has
  no digest to compare with, and the mark decides alone, as it did.
- An end in the journal that tells no ID, for an object that is then not
  found. The journal says that it exists, so recover is looking in the wrong
  place, such as another account or region.
- An object that is found and differs from the plan in an attribute of the
  `import_check` of its type, or for which that cannot be told, because the
  plan does not know the value or marks it sensitive. AWS has one set of names
  for the clusters of RDS, DocumentDB, and Neptune, and the provider finds a
  cluster by its name whatever its engine. A creation that AWS refused, because
  a cluster of another engine has the name, would be settled by that cluster,
  and the retry would replace it.
- The same for an object that reading again finds at the address of a
  replacement: where the name is the ID, that is whichever
  object has the name now. The planned value comes from a plan without that
  object, since beside it an attribute that the configuration leaves out has the
  value of the object as its planned one. The object is not compared if it is
  the old one as the attempt found it, which the digest of the attempt says
  ("The digest of the attempt", below): nothing was replaced then. A null that
  reads back as an empty collection is no difference here, since providers
  write the one after a creation and read the other later. An old object that
  was changed since, or that the provider reads back in another form still, such
  as a cluster that has got members, is another one to this comparison. So a
  replacement that itself changes such an attribute, the engine of a cluster for
  one, can be IN_DOUBT although the old object is still there. The state keeps
  its entry meanwhile, and the report says to leave the object and the entry as
  they are if it is the old one.
- An object that somebody put into the state where the change was to create one,
  if it certainly differs in such an attribute. What a person puts there is
  believed otherwise.
- An object that the journal names by its ID and that certainly has another
  value there: somebody deleted what was created, and an object of another kind
  has the name. If the values cannot be compared, the ID counts, because the
  journal says that the change did create an object of that name.
  Where the change had deleted the old object of a replacement, its entry goes
  as well.
- An object that is found and whose `id` the state already has at another
  address of the same type. It existed before the create and belongs there.
  It leaves the private state again.
- An address at which the state had an object before the transaction and
  still has one, as that of a replacement, unless the state settles it ("The
  state decides first", below) or every part of that object's natural key has
  the planned value. Then it is the object of that name, and nothing is in
  doubt: this is how a replacement is settled for a type whose ID is its
  name. An old object that waits for its replacement has another name and
  stays in doubt, until the state has another object in its place.

The report says for each address what a person does, and that depends on the
reason. No advice says to import or delete an object without asking whose it is.
For one that differs from the plan, or that is managed at another address: leave
it alone, and choose another name or take the resource out of the change. For one
that could not be compared: compare it first. For a creation that was reported as
failed: the name can be taken, so what has it is probably somebody else's. For
all others: only what the person knows that this change made, for example by when
it was created. That holds for the way to settle a replacement by hand, too.

**What the change deleted.** Where the journal of the last attempt has the end of
a deletion, the object that the state has is gone, whatever reading again finds
at its address. Where the name is the ID, as for a role, a bucket, or a database
cluster, that is whatever has the name since. Taken for the old object, it would
get into the shared state, and the retry would destroy it. So the entry goes out
of the state, and where nothing is in doubt the report has a note
(`DRIFT_IN_RANGE`, not blocking) that something was found there: another object,
or the answer of a provider that finds whatever it is asked for, such as
`random`. Where a creation at the address is in doubt, recover first asks whether
what it found is the new object, as above, and if that is not certain, looks for
the new one as where the state had none.
- A deposed object is deleted under the address of the current one, and the
  events tell them apart by the ID in the start of the deletion alone. The
  current object counts as deleted only if every deletion that began at the
  address has its end, and more ended than there are deposed objects, or more
  began for its ID than deposed objects have it. Otherwise what was read stays,
  as for an object that was not deleted.
  Only the entry of the current object goes. The deposed ones stay in the state,
  which is all that knows of them, and do not count as an object at the address
  that could settle a creation.
- An entry that the state got since the attempt is not the one of the deleted
  object, and stays.
- The built-in provider is left out. `terraform_data` has no real object, so
  nothing of somebody else can be in its place, and its provider answers for
  every ID. Its entry stays, and a retry deletes it again.

**A creation without an event.** The journal is written beside the engine,
which does not wait for it, and an event that the log refuses is only a
warning (13.3). So a creation can have happened without its start in the
journal: the process was killed between the engine's report and the write of
the event, with a coordinator that works, or the coordinator took no event
while the engine ran. With a slow coordinator the engine has been seen to
create every object of a plan before the first event was stored. A journal
without an event of a planned creation therefore says nothing by itself, and
recover does not take it for "not begun".

- *Which creations.* A creation is planned where a row of `tx_writes` (13.3)
  says `create` or `replace`. It is without an event if the journal of the
  last attempt has neither a start nor an end of a create at the address. The
  error of a create without its start does not count as one: it can leave an
  object, as any create that failed.
- *The last attempt,* and whether its journal is known to be complete: as
  above, "The last attempt".
- *Known to be complete:* a creation without an event was not begun. It is
  left to the retry, as before, and recover does not look for it.
- *Not known to be complete:* the creation may have begun. Recover treats it
  as it treats a creation with a start and no end, below: it looks for the
  object if the rule of the type has a `natural_key` and an `import_id`,
  imports it if it exists, and takes the creation for not begun if the
  provider says that there is no such object. Without such a rule, and
  without a certain answer, it is IN_DOUBT, with the same finding, the same
  next action, and the same way out as every IN_DOUBT: a person looks,
  imports or deletes, and releases with `recover -release`.
- *The state decides first.* If the state had nothing at the address before
  the transaction and has an object there now, that object is the one that
  was created: the apply pushed it before it died, an earlier run of recover
  imported it, or a person did. Nothing is in doubt then. That holds for
  every creation that the journal leaves open: without an event in a journal
  that is not known to be complete, with a start and no end, and with an end
  that tells no ID. It holds for a retried transaction as for a first
  attempt, with one condition that matters for a retry: the object must
  still exist when recover has read the state again. A retry plans on its
  own state, in which it has read everything again. An object that an
  earlier attempt created and that was deleted outside since is gone from
  that state, the retry plans its creation anew, and the shared state keeps
  the old entry until something is committed. That entry settles nothing:
  reading again finds the object gone, takes it out, and the creation that
  the retry began is in doubt. An object that is still there was put there
  by an attempt, by recover, or by a person. A retry that finds the object
  in the state plans the address as an update, and the row says so from then
  on. If that retry dies as well, the start that the first attempt left in
  the journal is not read again: recover has settled it ("The last
  attempt"), and an update is read again like any other.

  A second condition for a retry: the object must not be the entry that the
  retry itself found. A retry plans a creation where its own reading finds
  no object. If the state had an entry there, the retry had read that object
  and was told that there is none, and its journal says both: the digest of
  the entry, and that a creation was planned (`write_planned`). If recover
  then reads the object after all, because the cloud answered late, the
  error was passing, or the credentials differ, the state has an object
  where it had none before the transaction, and that object exists. But it
  is the one from before the retry, and says nothing about the creation that
  the retry began. So a creation of a retry that found an entry is settled
  only by another object than that entry, as a replacement is. One that
  found nothing is settled by any object. One at an address that the retry
  did not plan is settled by any object as well: the doubt is older than
  the retry, which did nothing there. And where the journal of the retry
  does not say what the retry found, because a tfbraid up to v0.2.5 made
  the retry or its list does not count, the state settles no creation of
  the retried transaction: it stays IN_DOUBT, and the release is the way
  on, as the report says for every creation in doubt. Up to v0.2.5 any
  object that still existed settled it.

  What this cannot do, here and for a creation that failed beside a marked
  object ("A creation without a recorded end"): learn that no second object
  exists. A person who looks and finds none, or deletes the one that is
  there, leaves the state as it is, and a state that is as it was shows
  nothing. Recover lists the address again on every run, and
  `recover -release` is the way to say "I looked": the report says so. Not
  built: a way to tell recover that for one address, short of releasing the
  transaction.

  At an address at which the state had an object before, an object in the
  state says nothing by itself. For a replacement, recover compares what the
  state has with the digest of what it had when the attempt that died began.
  For a first attempt that is the digest from before the transaction, which
  the row of `tx_writes` keeps (13.3); for a retry it is the digest that the
  journal of the retry keeps ("The digest of the attempt", below). For the
  replacement of an object that the plan of the attempt moved to the address
  ("Moves", above), neither is of that address: the state had nothing there,
  the row says so, and "nothing before" is what makes it such a replacement.
  What the attempt found is the object from the other address, and the
  journal of the attempt has its digest without the key of its instance
  (13.3), for a first attempt as for a retry. The state is compared with
  that digest, by the address and without the key: the object that was
  moved, under its new address, is "the content from before" whoever put it
  there, the engine of an apply that ended before it replaced anything, or a
  person with `terraform state mv`; and only another object is "another
  content". While the state has the object under the old address there is
  nothing to compare: the new address is empty. Where the journal has no
  such digest, because a tfbraid up to v0.2.5 wrote it, the state settles no
  replacement at such an address, as for a retry without a digest. This
  holds for every replacement whose creation the journal leaves
  open: without an event in a journal that is not known to be complete, with
  a start and no end, and with an end that tells no ID.
  - *Another content than before:* the state has the new object. Nobody
    writes an address that a transaction holds but the apply itself, which
    pushes the state of its engine once the engine has ended; recover; and a
    person who was told to look, and who puts the object that is real now in
    the place of the old one (`terraform state rm`, then `terraform import`).
    Reconciliation leaves such an address alone (13.9). Nothing is in doubt
    then, and the object counts as the create of the replacement (13.3).
  - *The content from before:* the state still has the object that the
    attempt found. Whether
    a new one exists beside it, as it can with `create_before_destroy`, or
    in its place while the state does not know that the old one is gone,
    nobody knows. It stays IN_DOUBT, by the rules above, and the report says
    what to look for.
  - *Nothing:* the old object is gone: reading it again found none, or a
    person took it out of the state. That says nothing about the new one,
    which is in doubt like any creation without an event at an address
    without an object: looked for by its natural key, or IN_DOUBT.

  Two things keep "another content" from meaning less than "another
  object". A digest is of the content of an object and not of its identity
  (13.3), so the old object, written again with other attributes, would
  differ from before as a new one does.
  - *Recover writes nothing where it leaves doubt.* It reads the object at
    such an address again like every other, and what it reads can differ
    from the state: the object was changed outside, or the engine writes it
    in another form under the configuration of the change, as it does for
    `create_before_destroy`. Committed, that would be another content with
    the old object in it, and a run that dies between its commit and its
    record leaves no trace of having written. So at an address that recover
    leaves in doubt, of whatever kind, the state keeps what it has as long as
    reading again finds that the object still exists, and the after-digest in
    the log is the one of what the state has. For an object that the change
    moves, the state has it under the address that it is to leave: nothing
    is written there or at the new address, and the after-digest of the row,
    which is by the new address, is that of nothing. What was read is
    committed by the run that settles the doubt. An object that reading again found gone
    is taken out of the state as before. A row that an earlier tfbraid
    recorded as `in_doubt` after it had committed what it read is not taken
    for news either: the state then has the after-digest of that row.
  - *The digest of the attempt.* The before-digest in the row of a retried
    transaction is from before its first attempt (13.3), and the state has
    what the attempts before the last one left, such as the marked object of
    a creation that failed, which the retry replaces. Another content than
    that digest says nothing about the retry. So a retry is compared with
    its own digest: the one that its journal keeps for the address
    (`write_planned`, "The last attempt"), which is of the state as the
    retry found it. Nobody but the retry itself, recover, and a person
    writes the address from then on, as for a first attempt, so another
    content than that is taken for the new object, and the same content for
    the object that the retry found. Where the journal has no such digest,
    the state settles no replacement of a retried transaction: it stays
    IN_DOUBT whatever the state has, and `recover -release` is the way on.
    That is the case for a retry by a tfbraid from before the event, for an
    address that the last attempt did not plan, and where the list of the
    last attempt does not count. The same digest says of a creation that
    failed whether a marked object in the state is its own ("A creation
    without a recorded end", above), and of a creation of a retry whether an
    object in the state is the entry that the retry found (above). Whether
    an attempt continued an earlier one is in the registry (13.2).

  A journal that is known to be complete and has no event of a replacement
  says that it was not begun, whatever the state has. And where the journal
  has the end of the creation with its ID, that ID says which object is the
  new one: the address is in doubt while the state has an object with
  another ID, and settled when it has the one with that ID.
- *What the apply recorded stands in for the events.* An apply that lived to
  store its outcomes knew more than a journal that lacks events: it saw every
  event of its engine, unless the output of the engine was cut, and then it
  records an address without a start as `in_doubt`. A row that it recorded as
  `not_started` was not begun.
  A row recorded as `applied` or `failed` is settled if the state has at the
  address what the row says was left there (the after-digest). An apply
  records neither for an address at which it committed nothing because its
  engine did not say what was left there; that write is `in_doubt` ("An
  engine that ends without an end"). If it has not,
  as after a push that the backend refused, the object exists, or may exist,
  without the state knowing it: `applied` counts as an end of the create that
  tells no ID, and `failed` as a create that failed, each handled as below.
  So a creation that is on record as `applied` is looked for by its natural
  key, and is IN_DOUBT if it has none or is not found; it is never left to
  the retry. A row recorded as `in_doubt` stays in doubt until its object is
  found or is in the state. What an earlier run of recover recorded is read
  in the same way: it was recorded by these rules.

  One kind of row is read otherwise: `applied` or `failed` at an address that
  the last attempt did not plan, which its journal says ("The last attempt").
  The last attempt recorded nothing there and did nothing there. The row is
  as an earlier attempt or a run of recover left it, and the transaction was
  PARTIAL in between, so the state had what the row says. If the state has
  not what the row says now, the object was deleted outside since, or the
  state was written by hand. Nothing is in doubt because of the attempt that
  died: recover takes an object that is gone out of the state, the plan of
  the change says that it is to be created, and the outcome of the row
  stays, with the digest of what the state has now. A row recorded as
  `in_doubt` is not read this way: nobody has looked. Nor is any row where
  the journal of the last attempt has no list: the attempt may have planned
  the address, recorded the creation, and lost its state.
- *The price.* A process that is killed while its engine runs leaves a
  journal without the mark. Every creation that it planned and that has no
  event by then is looked for, or, for a type without a natural key and an
  import ID, left to a person, although most of them had not begun. That
  holds as well for a process that dies between APPLYING and the start of
  the engine: nothing in the log tells the two apart. A transaction that
  never reached APPLYING is not recovered at all; its lease releases it
  (13.2). Not chosen, for now: making the engine wait for the log, stopping
  the engine when an event is refused, and writing the events without
  waiting for each other.
- `recover -show` reads the log only. It lists the creations with a start and
  no end and, unless the journal is known to be complete or the transaction
  is PARTIAL, the planned creations without an event, and says which of the
  two the journal is. It does not say that what has no start was not begun
  unless the journal says so. It does not read the state, so it can list a
  creation that recover then finds there.
- A transaction without rows in `tx_writes` has no planned creation that
  could be named. It is recovered from the journal alone, as before.
- With the state that the apply kept (`recover -state`, below) none of this
  applies: the file has what the apply wrote.
- A rollback writes its journal like an apply, with both events.

What this relies on, and where it ends:
- The engine and the provider are believed. If recover runs with other
  credentials or another region than the apply, or reads so soon after the
  create that the cloud does not show the object yet, it is told that nothing
  exists. The retry then creates the object again, and the natural key is
  what stops a second one: the cloud refuses the create, and the transaction
  ends PARTIAL with nothing overwritten. That is why the import ID alone is
  not enough to look.
- An object of that name that existed before the apply, in no state, is
  taken for the one that was created. The create would have failed on it; the
  retry now changes it to what the configuration says. A person who looks has
  the same question to answer, and can see who made the object.
- An import ID that is made from a template holds planned values, so it is
  given to the engine and to nothing else (13.10). A sensitive value never
  enters one. What the engine prints when such an import fails names the ID,
  so the report has only the command and its status.
- The answer is not written to the journal. A later run of recover asks
  again.
- Whoever writes the state at an address that a transaction holds in doubt
  is believed to have put there what is real ("The state decides first"): a
  change of the state at such an address while its transaction is
  QUARANTINED is taken for the word of a person. So nobody refreshes or
  applies around tfbraid while a transaction is QUARANTINED.
  Recover does not check it, and cannot: without the state that the apply
  kept, it has no snapshot to compare with, only the digest from before, and
  the import that a person is told to make is itself such a change.
  Someone who reads the old object of a replacement again outside tfbraid
  and writes the result, with `terraform apply -refresh-only` or `terraform
  refresh`, gives the address another content with the old object in it, by
  a changed attribute or only by the form in which the engine writes it.
  Recover then takes the old object for the new one. The plan still replaces
  it, and the retry creates an object: a second one, if the apply that died
  had created one beside the old. The same holds for a recover by a tfbraid
  from before it left such addresses alone, if it was killed between its
  commit and its record: it wrote what it read and recorded nothing. A
  digest of what identifies an object, stored with the digest of its
  content, would tell the two apart; it is not built, and the engines have
  no attribute that identifies the object of every type.
- An apply pushes the state of its engine when the engine has ended, and its
  plan may have read the old object of a replacement again (13.1 step 5). If
  the engine failed before it began the replacement, the process dies between
  that push and its record, and the journal lacks an event, the state has
  another content than before and the old object. Nothing is hidden then:
  the state is the one of the engine. But recover records one half of a
  replacement where nothing was begun, and the retry replaces the object.
- The journal is believed for what it has, and for what it lacks only when
  it says that it is complete ("A creation without an event", above). That
  mark is believed: it is written when the engine has ended, and an engine
  reports the start of an action before it calls the provider. An update or a
  delete without an event is not in doubt in any case: the object is in the
  state and is read again.
- `journal_begun` is one more write that must succeed before an apply
  starts, and so is each `write_planned` after it: as many as the plan has
  addresses, one after the other. A coordinator that takes the reservation
  and the list of writes and then not these events stops the apply, with
  nothing done.
- Every process that applies in a scope must write these events. A tfbraid
  from before them opens no journal for its attempt. If it retries a
  transaction whose earlier attempt, by a newer tfbraid, left a complete
  journal, and dies while its engine runs, the journal still reads as
  complete, and what the retry created without an event is taken for not
  begun, as it was before the events existed. The list of that earlier
  attempt reads as the list of the retry in the same way, and an address
  that only the retry planned as one that the last attempt did not plan.
  Nothing refuses such a process: the events need no new schema version. So
  the jobs of a scope are upgraded together. A tfbraid that writes
  `journal_begun` and no `write_planned`, which is v0.2.2 to v0.2.5, does
  no such harm: its attempt has no list, and nothing is concluded from one.
- A transaction is PARTIAL only after its engine ended and its state was
  committed, or after recover left nothing in doubt ("The last attempt").
  That is believed of every tfbraid that wrote the journal, and it was not
  true of one up to v0.2.5 whose engine was killed while its own process
  lived: that apply committed the state that the engine left, recorded a
  creation that had begun as `in_doubt` (13.3), and called the transaction
  PARTIAL. No run of recover looked for the object, and the retry planned
  the creation again. An apply now ends like a crash there ("An engine that
  ends without an end"). For a journal of the older kind, recover keeps the
  start of such a creation open if a later attempt dies, which is all that
  it can do: the retry did not ask it.
- An object of an earlier attempt that reading again does not find is taken
  for deleted, as every object is that the state has and the provider does
  not find. With other credentials or another region than the apply had,
  recover is told that it is gone, takes it out of the state, and the retry
  creates it again; the natural key is what stops a second one. It is not
  taken out where the change gives the resource another provider, or its
  provider other settings, and had not begun there ("Recover" and "The settings
  of the provider", above). The same
  holds for an object that the transaction was to update, and for a retry
  that plans without any recover.
- The digest of a retry is of the state as the retry found it, and what was
  said above of a refresh from outside holds for it as for a first attempt:
  the object that the retry found, read again outside tfbraid and written
  while the transaction is QUARANTINED, has another content, and recover
  takes it for the new object. A digest of content cannot close that.
- The template is believed, too. For an object whose creation ended, recover
  does not compare what the template finds with the ID in the journal: a
  wrong template that finds another object puts that one into the state.
  Not built, because the built-in resource that the tests use takes any ID
  for its own and could not show it.

**A push that is refused for good.** The private state of an apply has every
attribute of what it wrote, secrets included. Whether a copy of it may outlive
the command is for the user to say, by naming a place for it (13.10). The
default is that none does: nothing is kept unless a place is named. Whether
a place by default would be right outside CI, where the disk is the user's
own, is not decided.

*Without a place*, the apply ends like a crash, on purpose. The journal was
written to the end, and says that it is complete unless the coordinator did
not take an event. Where it did not, a creation lacks its recorded end, or
every event; the apply has recorded how each write went by then (13.3), and
recover does not say less: a creation that is on record as `applied` and is
in neither the journal nor the state is looked for by its natural key or is
IN_DOUBT, and is not left to the retry ("A creation without an event"). What
recover cannot read from reality is lost with the private state, as after a
crash. These are the two limits of recovering from the journal and from
reality:
- A resource that has no object outside the state, such as `terraform_data`,
  reads again as the state has it. Its update or delete is left to the retry
  (PARTIAL). Its replacement is IN_DOUBT: the state has the object that is gone,
  and the journal the ID of the new one.
- An attribute that the provider gives only when it creates the object, and
  cannot read again, is not in the state after the import.

*With a place*, which is the option `-keep-state <directory>` of `apply`,
`rollback`, and `reconcile -apply` or `keep_state` in `.tfbraid/config.yaml` (13.11), the apply writes
its private state to `<directory>/tfbraid-<tx>.tfstate`: the whole file, mode
0600, in a directory that is made with mode 0700 if it is missing. It is what
the engines keep as `errored.tfstate`, and it has neither limit.
STATE_NOT_COMMITTED names the file and the command
`tfbraid recover <tx> -state <file>`.
- The place must not be reached through a link of the work tree. A relative
  path, of the option or of the file, is a place in the work tree, and in the
  job of an apply the work tree is the checkout of the change: a link there
  under the name of the directory would send the state to where it points.
  So before anything is planned, `apply` and `rollback` end with the result
  `unsupported` if a part of the path that lies in the work tree is a
  symbolic link, whether it leaves the work tree or stays in it: the finding
  has the link as its key (`cfg:file:` and its path in the work tree), and
  the log says where the link points and which directory was asked for. When the state is kept, the path
  is checked again, the directory is made and opened from the work tree
  through a handle that cannot leave it, and the file is written beside its
  name and renamed, so that a link under the name is replaced and not
  followed. A directory outside the work tree, named by its whole path, is
  the user's own choice with whatever links it has: that is the place to
  name.
- The file is tied to the transaction in the log. After the file is written,
  the journal gets one event `state_base` for each address that the apply was
  to write, with the keyed digest (13.10) of what the snapshot of the apply
  had there, and then one event `state_kept` with a keyed digest of the bytes
  of the file and the ID of the transaction. The digests are HMACs with the
  key of the coordinator, like those of `tx_writes`: no value and no path of a
  file goes to the log.
- A file that cannot be written is said in the finding, and the apply ends as
  without a place. If the file is written and the journal does not take the
  events, the finding says that, too: the file stays for a person, and recover
  refuses it, because nothing ties it to the transaction.
- `recover -state` refuses, before it changes anything: a file whose digest is
  not the one of the last `state_kept` event, which covers a file that was
  changed and the file of another transaction; a transaction without such an
  event; and a journal that goes on after that event, because a later attempt
  of the transaction applied, and the file is older than what there is.
- With the file, recover reads nothing again and imports nothing. It commits
  the instances at the addresses of the `state_base` events, which are the W
  of the commit that failed, from the file, with the merge and the
  compare-and-swap of a commit. Nothing else of the file is used: no other
  instance, no data source instance, which is older than the one of the shared
  state by now, and no output.
- The snapshot of the apply is gone, so the check for a foreign write is made
  with digests. A written instance of the shared state must be one of: what
  the snapshot had (`state_base`); what the file has, because a push got
  through after all; or what `tx_writes` records as left there by this
  transaction, which is the case after a recover without the file committed
  what it read. Anything else is the write of someone else. Recover then
  stops with an error and a finding `FOREIGN_WRITE` with the addresses, as for a foreign write at any
  commit, nothing of the file is pushed, the transaction stays QUARANTINED,
  and the file stays. From that check on, the merge is against the shared
  state as recover read it, so a write during the merge is found as well.
- Then recover goes on as after its own commit: the plan of the writes says
  what is left, the log gets how each write went, with after-digests of the
  committed state, and the transaction becomes COMMITTED, or PARTIAL if the
  apply had failed as well. When the transaction has ended, recover removes
  the file. If recover fails before that, the file stays, and recover is run
  again with it.
- Without `-state`, recover works as without a place, also when a file
  exists, and says that the journal knows of one. The file is then the
  user's to delete.

Before either end, IN_DOUBT included, recover says in the log how each write
went and what the state has at its address now (13.3). It makes the plan of the
writes for that, so the plan is made for a transaction with something in doubt,
too. A log that cannot take this record stops recover with an error after the
state is committed: the transaction stays QUARANTINED, and recover is run
again. `recover -release` records that the writes without an outcome are in
doubt, and then releases; `recover -show` only reads.

**Failure modes.**

| Failure | Detected by | Result |
|---|---|---|
| Crash before APPLYING | lease expiry | released automatically |
| Crash during apply | lease expiry | QUARANTINED; `recover` reads the written instances again, imports what was created, commits, then records how each write went |
| Create started, no result journalled | `recover` | Settled if the state has an object where it had none before the transaction. Otherwise looked for by the import ID of its type, if the type has a natural key too: imported if it exists, left to a retry if it does not. Without a certain answer IN_DOUBT, and a human decides. Never re-create blindly |
| Create planned, no event journalled | `recover` | Not begun if the journal of the attempt has `journal_complete`. Otherwise, as after a kill while the engine ran or an event that the log refused: handled like a create that started, so looked for or IN_DOUBT. A create that the apply itself recorded as `applied` and that the state lacks: the same |
| Replacement, no end of its creation journalled | `recover` | IN_DOUBT while the state has the object that the attempt found when it began, or none and no natural key to look by; recover writes nothing at the address meanwhile. Settled when the state has another object there than then: for a first attempt than before the transaction, for a retry than the digest in its journal says. A retry whose journal has no such digest: IN_DOUBT until it is released |
| A retry dies, and an earlier attempt left a creation open | `recover` | Not in doubt again if a run of recover settled it since (`journal_settled`), or a later attempt created there and recorded the ID. Open still otherwise, as after an engine that was killed while its process lived |
| A retry dies in a creation, and the state has what the retry found there | `recover` | IN_DOUBT: the entry of an object that the retry had read as gone, or the marked object of an earlier attempt beside a creation of the retry that failed, says nothing about what the retry made. Settled by another object than that |
| A retry dies, and an object of an earlier attempt is gone | `recover` | Not in doubt if the retry did not plan the address, which its journal says, or planned the creation anew and its complete journal has no event of it: the entry goes out of the state, and the plan says what is left. IN_DOUBT if the retry planned the creation and may have begun it, and if its journal does not say what it planned |
| `journal_begun` not stored | the apply | nothing is applied; the reservation is given up |
| `approval_checked` not stored | the apply | nothing is applied; the reservation is given up |
| Provider error | exit status | PARTIAL; retry, which keeps what the first attempt wrote, or roll back |
| Engine killed, or its output cut, its provider killed, or its state not written, and the process of the apply lives | a change without an end, a creation that the state of the engine lacks or that got no answer, the cut, or `errored.tfstate` | QUARANTINED at once, IN_DOUBT with `recover` as the next action; nothing is committed where the state of the engine does not say what a creation left; `recover` as after a crash |
| Outside write in range | commit check | FOREIGN_WRITE, quarantined |
| Coordinator unreachable | any call | before apply: stop. During: finish the apply, retry the log, quarantine if it stays down |
| State backend unreachable at commit | push error | STATE_NOT_COMMITTED: stays APPLIED and reserved, or APPLYING if the apply failed as well. Without a place for it, no copy of the private state is kept (13.10), and when the lease has run out, `recover` brings the state up to date as after a crash. With `-keep-state` or `keep_state`, the private state is kept there, and `recover -state` commits what the apply wrote from it |

### 13.8 Rollback

1. Refuse if a later transaction read or wrote what X wrote (DEPENDENT_TX), and
   list them newest first so that they can be rolled back in order.
2. Refuse if a write of X cannot be undone (NOT_REVERSIBLE): always for an
   irreversible one, and for a lossy one unless its address is accepted.
3. Build the base branch with X's diff reverted. If X has not merged yet, use
   the base branch as is.
4. Run it as an ordinary transaction with `kind: rollback`. If X still holds its
   reservation, the rollback takes it over.
5. Compare resulting instance digests with X's before-digests. Report
   differences such as a new ID after re-creation.

`tfbraid rollback <tx>` does these steps (13.11). What X wrote is what the log
recorded for it (13.3): the addresses, the rollback classes, and the digests
from before it. A transaction without such a record is refused as unsupported,
because nothing says what was there before it: one that an older version
applied, one that wrote no resource and only moved objects, or a repair of the
state by reconciliation. One that only gave resources another provider has no
record of writes either, and can be rolled back: the journal names them
(13.1). A repair that applied the
base branch (`reconcile -apply`, 13.9) has a record, and is refused all the
same, with an error: it applied its base commit as it was, so there is no
change of its own to take out. To undo it, change the configuration. For a
transaction that is ABORTED or still being applied, the command ends with an
error that says what to do first. For one that is QUARANTINED it ends
`blocked`, with `recover` as the next action (13.2, "Leases").

**Dependent transactions.** Later is said by the log, not by a clock. Every
transaction counts unless it released its footprint at or before the log
position that X read before its snapshot; one that held a conflicting footprint
while X did cannot exist (13.2), so what is left came after X. Such a
transaction depends on X if a claim of its footprint conflicts with a write of
a recorded address of X, with the changed paths that X recorded: any write
there, a read of the instance, a read of an attribute that X changed, a claim
on a module or block that holds the address, or the whole state. Writes of X
that never started do not count, unless the row says that an object is at
the address now and none was before X: X moved it there, or created it in an
earlier attempt (13.3). Not counted either:
- a transaction that is ABORTED: it did nothing;
- a repair of the state by reconciliation (13.9): it changes no resource, and
  writes to the state what a real object has become. What an outside change
  did to a write of X shows as a difference in step 5. It is told from other
  repairs by its digest, which is that of reading its addresses again and of
  no plan. A repair that applied the base branch wrote resources, and counts
  like any transaction;
- a dependent transaction that a rollback has undone, a rollback that is
  COMMITTED or LANDED, and that rollback with it. A rollback that is itself
  rolled back undoes nothing, so what it reverted counts again;
- the rollback of a dependent transaction while it is not done. The dependent
  one is listed, and rolling that back goes on with it.

A rollback of X itself that is COMMITTED or LANDED wrote what X wrote: a
second rollback of X is refused with it in the list. The check is made before
anything is planned, and again in the compare-and-swap that reserves, so that
a transaction that reserved in between is seen. If the registry has forgotten a
transaction that ended after the log position that X read before its snapshot
(`floor` in 13.2), the history is read as well, with its claims. If a record is
missing there, the rollback is refused with an explanation, whatever the
missing one did: nobody can say that it is no dependent. X itself is taken from
the history if the registry has forgotten it. Only addresses are compared.
A later transaction that touched the same real object under another address
(13.5) is no dependent by this check: while it holds its reservation, the
rollback waits for it like any transaction, and once it has landed, nothing
stands between the two but the review of the rollback's plan.

**The configuration.** X's diff is what X applied, which is its head merged
into its base commit as for its plan (13.1), compared with its base commit.
Taking it out of the base branch is a three-way merge with what X applied as
the common ancestor, the base commit `-base` on one side, and the base commit
of X on the other: what `git revert` does with one commit, for a pull request
of any number of commits, merged in any way. The history of the branches does
not enter.
- If the result differs from the base branch, the base branch has the change.
  The result becomes a commit on top of `-base`, and the rollback is planned
  as that commit against the base branch. tfbraid writes the commit as an
  object that no branch or tag names, as every plan writes the tree of its
  merge, and changes nothing else in the repository. The report names it
  (`revert_commit`, and the next action of a note `CONFIG_DRIFT`): the base
  branch needs it, by a pull request or a push, and the rollback lands after
  that like any apply (13.7). The commit has a fixed author and the date of
  `-base`, so the same rollback of the same base commit gives the same commit
  wherever it is built. `recover` of such a rollback needs the commit.
- If the result is the base branch itself, the base branch does not have the
  change: X is not merged, or the revert is merged already. The configuration
  is the base branch as it is. The plan of it is compared (13.1) with the plan
  of the configuration that has the change, which plays the base: X's diff on
  `-base`, or if that no longer applies there, what X applied. So the
  difference is what undoes X, and nothing else that is pending on the base
  branch. The commit that plays the base has the `.tfbraid/` directory of
  `-base`: the rules of a plan never come from the change (13.10). These
  commits are made for the plan only; the transaction records `-base` as base
  and as head, which is the configuration that it applied. The configuration
  with the change is planned for this, so it must still plan: if it does not,
  the rollback ends with the error of that plan and nothing is reserved.
- If the merge has conflicts, the change cannot be taken out mechanically. For
  a transaction that still holds its reservation that counts as not merged,
  and the base branch is applied as it is. Otherwise the rollback stops before
  anything is reserved, with `MERGE_CONFLICT` and the files as keys
  (`cfg:file:`): a person or an agent writes the revert as a pull request,
  which is then an ordinary change.
- A transaction whose head adds nothing to its base commit may be one that
  failed part way and was finished from the base branch after its merge (13.7,
  "Landing"). Its change is then that of the last attempt that adds something,
  by the commits in the event `approval_checked` of each attempt (13.3). If
  attempts had different heads, the last one stands for all if it contains
  the others: a retry goes on with every address that was written before it,
  so what only an earlier head had is brought back already. Heads that do not
  follow each other, as after a history that was rewritten, are refused with
  an error: taking each out in turn could take out twice what they share.
  A conflict stops such a rollback also while the transaction holds its
  reservation, because the base branch is known to have had the change.
- Without such an attempt there is no diff to take out, and the rollback is
  refused with an error: X is a rollback that applied the base branch
  as it was, or its attempts are from before the event was written. To undo
  such a rollback, the change that it took away is applied again.

**The transaction.** From there on a rollback is an apply (3.0): plan
difference, verification, plan digest, approval, reservation, private
workspace, record of its writes, commit. It is approved like an apply, by the
digest of its plan or with `-auto-approve`; without either it is planned and
reported, with the digest, and nothing is reserved. Its `reverts` names X.
Because it records its writes, it can be rolled back like any transaction.
The base branch that it was given must be as new as the log, like the base of
any plan (13.1, "Snapshot order"): the commit that is checked is that one,
whichever commits the plan compares.

**Another provider.** Where X gave resources another provider (13.1), with
writes or without, the plan of the rollback compares the same two
configurations the other way round, reads the resources through the old
provider, and commits its name. Its digest covers that (13.2). A later
transaction that read or wrote such a resource depends on X like on a write.
Where the new provider did not find an object and X created one, the class is
`lossy`: the old object is in no state, the rollback does not find it, and it
creates another. The same can come of a change that wrote nothing: the new
provider gave the state another object, which the old one does not find. The
plan of the rollback shows it, and the rollback is refused with NOT_REVERSIBLE
until the address is accepted (`-accept-loss`). Afterwards it is in
NOT_RESTORED. `compared` is false for a transaction without records: there is
nothing to compare with. A change that was merged without an apply can have given a
provider other settings as well: a creation in place of an object that is or may be in
the place from before is `lossy` in the same way (13.1, "An object that is not
found"). Where X gave a provider other settings, a creation at
an object that they did not find is `lossy` as well, and so is one that the
rollback makes where the settings of before do not find what X created. Where
the rollback has nothing to create there, because X brought the resource, what X
created is not found and not destroyed: the state keeps its entry, and the
address is in NOT_RESTORED and not among the restored ones.

The provider of before can also find something else than the state has: an object
whose ID is its name can be there twice, in two regions, and the other one was
never X's. So an update, a replacement, or a delete is `lossy` in a rollback where
the provider or its settings differ, or cannot be told, and what was read is not
what the state has. The rollback stops with NOT_REVERSIBLE until the address is
accepted, and the finding says why. An address of which only the plan says that it
needs accepting can be named with `-accept-loss` like any other; one that needs
none is an error, after the plan. A delete that was accepted is in NOT_RESTORED:
what X created can be alive in the other place. Where what was read is what the
state has, as where only `default_tags` differ, nothing of this applies.

**Taking over.** If X is COMMITTED or PARTIAL, it still holds its reservation.
The rollback then reserves its own footprint together with all claims of X, in
one compare-and-swap in which X's reservation is not in its way. Until the
apply starts, both hold what X held, so nothing of it is free in between. X
becomes LANDED in the same step that makes the rollback APPLYING. A rollback
that gives up before that, because it was not approved, had to wait too long,
or lost its lease, leaves X as it was. This is the one case in which two
transactions hold conflicting footprints at once (G1, 3.8). Only one of them
has a process: X is at rest, and a retry of X would have to reserve against
the rollback, which holds all that X holds. Releasing X first would leave what
it wrote unprotected if the rollback then did not start.

**After the apply.** For each recorded address of X whose write started, or at
which X left an object without it (13.3), the digest of what the state of the
rollback has there is compared with X's before-digest. Where they differ, the
report has the note `NOT_RESTORED` with the addresses; the rollback is done
all the same. That is the case for an object that was created again, which has
a new ID, and for an address that the configuration of the base branch keeps.
Nothing is compared while the rollback is PARTIAL or not committed.

**A rollback that failed part way** is PARTIAL and holds its footprint.
Running the rollback of X again goes on with the same transaction, as an apply
does for its pull request, with the configuration built again from `-base`.
If nothing is left to plan, nothing is reserved, and the transaction ends when
it lands with `-unfinished` (13.7, "Landing").

**A rollback whose state the backend refuses** ends as an apply does (13.7):
STATE_NOT_COMMITTED, with its state kept only where `-keep-state` or
`keep_state` names a place, and nowhere otherwise.

| Forward action | Class | Undo |
|---|---|---|
| create | reversible; `lossy` if the type stores data | delete |
| update | reversible; `irreversible` if it changes an attribute that the policy marks one-way | update |
| replace | lossy: new identity; `irreversible` if the type stores data, because a replace contains a delete | replace |
| delete | lossy; `irreversible` for data stores | create, empty |
| forget | lossy: the object stays, and nothing manages it any more | import |
| import | reversible | forget |
| opaque effect | irreversible | none |

The class of a write is that of its row, read with the rule of its type in the
policy (13.4): `stores_data` marks a type that stores data, `one_way` the
attributes whose update cannot be undone, and `rollback` sets a class for an
action outright. An update counts as changing a one-way attribute when the
attribute, something above it, or something below it is among the changed
paths, or is not known before the apply. A type without a rule gets what the
action alone tells: the first class of each row. The classes of forget and
import are fixed.

An opaque effect is a write of a resource with a provisioner or an action
trigger, or a delete beside a `removed` block with a provisioner (13.4): what
the program did is in no state, so the write is irreversible whatever the rule
of its type says.

A write to an object that a `moved` block brought to its address (13.1) is
lossy where its action alone would make it reversible. The rollback applies
the configuration without the change, and that configuration need not have a
block that moves the object back: the engine then destroys the object under
the new address and creates another under the old one. A move that the engine
makes by itself, between a resource without `count` and its first instance,
goes back by itself when the configuration does, and changes no class; the
rollback of such a change holds the whole state, as the change did, and
commits both addresses (13.7). A module call that gets or loses `count` is
not among them: OpenTofu from 1.11 on moves its resources by itself, and
back, while Terraform and OpenTofu 1.6 destroy and create (13.1). The record
of a write does not know which engine will undo it, so a write to an object
that moved between `module.m` and `module.m[0]` is lossy with every engine,
and with OpenTofu the rollback asks for a loss that it then does not cause.

The class of such a write does not depend on how far the change got. If the
engine moved the object and did not begin to change it, the row is
`not_started`, and the object is under the new address all the same: the
rollback counts the row, because the state has an object there and had none
before the transaction (13.3), and asks for the loss. And a retry that then
changes the object keeps the class, although its own plan finds the object
in place. Without the two, the rollback of a change that was applied in two
attempts, or of one that recover committed the move of, destroyed the object
with no loss accepted. Two limits follow from what the log records
(13.3). The comparison of step 5 is by address, and the old address has no
row: for a write that was moved, it says that the new address is empty again
and nothing about what came back under the old one. And a move that changes
nothing else has no row. A transaction that only moved is refused for want of
a record. One that moved an object by a block, left it as it was, and wrote
something else is rolled back by its other writes, with a plan that destroys
the moved object and creates it again: the plan of the rollback shows both
before anything is applied, and nothing else warns.

The class is shown before the apply, when it can still change the decision: as
`rollback_class` of each write in the report and in the column "Rollback" of
the plan comment. The apply stores it in `tx_writes` (13.3). Like every rule,
it comes from the policy of the base commit, so a pull request cannot make its
own deletes look harmless. The plan digest (13.2) does not cover the class: it
says what the plan does, and a rule that changes on the base branch between
approval and apply changes what is recorded, not what is applied.

A rollback decides by the class that the log recorded for each write of X that
started, and for each address at which X left an object without the write
having started (above). `irreversible` is refused always: no option stands for
consent to something that cannot be given back. `lossy` needs `--accept-loss
<address>` for each address, and a class that this version does not know
counts as lossy. An accepted address that is no lossy write of X is an error,
so that a slip of the pen does not pass for consent.

### 13.9 Reconciliation and measurement

`tfbraid reconcile` compares the configuration of the base branch, the state,
and reality with one full plan. Nothing in tfbraid starts it: run it on a
schedule, daily to begin with, and after a transaction that ended QUARANTINED or
PARTIAL was recovered ([usage/rollback-and-reconcile.md](usage/rollback-and-reconcile.md#reconcile)). A run does this, in this order:

1. **Snapshot.** Read the log position S, then the commit `-base`, then the
   state, in the order of 13.1. Plan that commit with refresh in a private
   workspace (13.7). `resource_drift` of the plan is where the state differs
   from reality, and its changes are where the configuration differs from
   reality. An entry of `resource_drift` that is a difference of representation
   only (13.1, "The repeat of step 5": a null value against an empty
   collection) is told apart here: the state is behind at its address as at any
   other, and nobody had changed the object when the plan read it. Step 3 reads
   it again, and what it reads then decides.
2. **Mask.** Read the registry again, and leave out every address that a
   transaction holds, or released after S. "Holds" is every claim that would
   refuse a reservation of the address: a write, a read, a module or block that
   contains it, the whole state. What differs there is not settled. The base
   branch plans to undo a change that is applied and not merged yet, and a
   transaction that ended while the plan was made may have changed what the plan
   saw. Such differences are reported as `NOT_SETTLED`, with the transactions,
   and the next run looks at them again.
3. **State differs from reality**: commit refreshed instances. No cloud writes,
   so it is automatic. The addresses are reserved as a transaction of its own,
   of kind `repair` and by the actor `system:tfbraid reconcile`, with S as its
   snapshot position, so that a transaction that landed in between refuses it.
   The engine reads them again in the private workspace (`apply -refresh-only`
   with targets), and the instances are merged into the shared state by the
   commit of 13.7, its check for foreign writes included. Then the transaction
   lands. It is RESERVED while it reads and enters APPLYING before the push, so
   a process that lost its lease cannot write what another transaction holds by
   then. The addresses of representation only are among those of this
   transaction: the state is brought up to date there in the same way, so that
   the next plan finds nothing to read again. They are not reported as
   `STATE_DRIFT`, and not counted as drifted or repaired: the report has their
   number apart (`representation_only`), and a line of the log says it. If a
   transaction holds such an address, it is `NOT_SETTLED` like any other, and
   it is in no number but that of what was skipped.

   The engine has then read these objects twice, for the plan of step 1 and
   for this transaction, and what is written to the state is the second
   reading. An object that was changed or deleted in between must not pass for
   one that nobody changed. So for each such address the instance that the
   state had is compared with the instance that was read and written, and what
   that comparison says is what the run reports:
   - The address is still one of representation only if both states have an
     object there, the same number of objects under the same deposed keys, and
     each is the same in both: its attributes are equal by the rule of 13.1,
     and every other field of the instance is equal. Three fields are left
     out, because the configuration decides them and a refresh can write them
     anew: `dependencies`, `sensitive_attributes`, and `create_before_destroy`.
     The values of sensitive attributes are in the state in full and are
     compared like the others.
   - Anything else is drift, and is reported, attributed, and counted exactly
     as drift that the plan found: `STATE_DRIFT` with its cause (step 6), among
     the drifted and repaired, and in the record of step 7. That includes an
     object that is gone after the second reading, which leaves the state like
     any object that a refresh no longer finds, one more or one less deposed
     object, another `private`, `identity`, `status`, or schema version, and an
     attribute that the stored instance does not have.
   - A state writes a value of a fixed type as a plan does, so the rule of
     13.1 is used on it as it is. Two things are not as in a plan, and nothing
     is done about either: both end as drift, on the safe side. A value without
     a fixed type, such as the `input` of `terraform_data`, has two shapes in a
     state: plain null when it is null without a type, and an object of value
     and type otherwise. A null without a type against an empty collection in
     such an attribute is drift for this comparison, although the plan lists it
     like the others; a null that has its type is compared as the rule says.
     And an instance that was stored before its provider gained an attribute
     lacks that attribute in the state, where the plan fills it with null: the
     first reading after such an upgrade is drift here, once for each instance,
     as it was before the two were told apart. A dry run goes by the plan and
     counts both apart.
   - If the reservation is refused for some addresses, because a transaction
     came in between or a waiting one may not be overtaken (13.2), those are
     `NOT_SETTLED`, and the rest is repaired.
   - The base branch can move an object that the state still has under its
     old address (13.1): its change was merged and not applied, or an apply
     by tfbraid up to v0.2.5 left it so. The plan names such an object by
     its new address. The repair then reserves, reads, and commits both
     addresses: the engine reads a moved object only if it is told both, and
     writes it under the new one. Committed there alone, the object would be
     in the state twice. If one of the two addresses is refused, the object is
     left alone. An object that is not moved cannot be read alone while a move
     is pending, whatever its address: the engine refuses, and the run ends
     with its error until an apply has moved the object.
   - If the push fails, the run ends with an error and its transaction is
     released by way of PARTIAL: nothing was changed. A run that is killed while
     it pushes leaves its transaction APPLYING and then QUARANTINED;
     `recover -release` ends it.
   - The transaction records no `tx_writes` and no journal: it writes no
     resource. Its plan digest is the digest of reading its addresses again,
     which no plan has; that tells it from a repair that applied the base
     branch (step 4).
4. **Config differs from reality**: changes infrastructure, so reconcile does
   not apply it by itself. It reports `CONFIG_DRIFT` with result
   `needs_attention` (exit code 4) and two next actions: `repair_config`, a
   pull request that changes the configuration to what is there, and
   `apply_base`, making the resources follow the base branch, with the command
   `tfbraid reconcile -apply`. Opening the repair pull request is not built:
   tfbraid has no code that opens pull requests.

   **`-apply`** is the repair transaction of 3.6. After step 3, the addresses
   of this step that are left, so those that no transaction holds and whose
   state is as the real object, are applied as one transaction of kind
   `repair`, by the actor `-actor`:
   - It is an apply (3.0) of the commit `-base` as both base and head. The
     plans of the two are then the same, and what belongs to the transaction
     is said by the addresses, the way an earlier attempt says it for a retry
     (13.7, "Retry"): each address that the plan still changes, and what reads
     one and changes with it. Everything else is as for a change: the plan with
     refresh limited to those targets, the footprint with real objects by the
     policy (13.5), the plan digest, the reservation, the journal, `tx_writes`
     with digests, and the commit. The writes have the origin `pending`.
   - It needs the approval of an apply (13.2): `-digest` with the digest of
     the plan, or `-auto-approve`. Without either, the run does everything
     else, plans the repair, and reports it with the finding `PLAN_CHANGED`,
     the digest, and result `blocked` (exit code 3); nothing of the repair is
     reserved or applied. `apply_base` then names the command with `-digest`.
   - A plan limited by `-target` takes in what the targets depend on. If that
     has a change of its own which a transaction holds, the reservation is
     refused, and the repair is blocked like any apply. It does not wait.
   - What it applied is the base branch, so there is no merge to wait for: the
     transaction ends LANDED at once, and its landing records the commit that
     was applied (13.7, "Landing"). A later plan on a base commit without it
     is refused (13.1). So is the run itself, before it compares anything, if
     the commit that it was given is older than a landing: the result is
     `blocked` with `STALE_BASE`, with or without `-apply` and in a dry run,
     and no position is recorded as verified. That holds after a partial failure, too:
     what was changed is committed, the transaction lands, the run reports
     `PARTIAL_APPLY`, and the next run finds what still differs. A repair that
     could not write the state, or was killed, is recovered like any apply
     (13.7), and is then ended with `tfbraid land`.
   - The addresses that were applied are reported as `CONFIG_DRIFT` that does
     not block. If that was all, the result is `ok`.
   - It cannot be rolled back (13.8): its configuration is the base branch.
     Later runs count it as a transaction that wrote its addresses (step 6),
     and a rollback counts it as a dependent of what it wrote over.
5. **Outputs.** A run that repaired the state, applied the base branch, or
   whose plan of step 1 showed an output that is not as the state has it,
   settles outputs the way a landing does (13.7): it takes the outputs that
   read an instance that the run compared, plans their inputs without refresh
   in the work tree, and applies that plan if it changes no resource. If it
   would change one, the outputs are left: the input still differs from the
   configuration, or belongs to a transaction that has not landed, and the
   run or landing that deals with that settles them. So does a later run of
   reconcile: when a pull request has changed the configuration to what is
   there, its plan is empty and no transaction lands for it, and the next run
   finds the output behind and brings it up to date. The work tree must be at
   the commit `-base`; if it is not, the outputs are left, with a line in the
   log. They are left with the note `NOT_SETTLED` if a file of Git LFS is only
   a pointer there (13.7, "Filters"). A failure here is a warning, and the
   next run tries again.
6. **Attribution**: for each instance with a difference, the likely cause.
   The candidates are the transactions that landed after the last verified
   position and up to S; those that the registry has forgotten (13.2) come from
   the history. Repairs of the state do not count: they change no
   resource. A repair that applied the base branch counts. A difference of
   representation only has no cause and is given none: nobody made it, neither
   a transaction nor anyone outside. Where the configuration differs at such an
   address as well, that difference has a cause, and for it the real object
   counts as what the state had: by digest that names the transaction whose
   record the state still has, and by position whatever the position says,
   which is `outside` when no candidate touched the address.
   - **By digest**, where a candidate recorded what it left at the address
     (`tx_writes` with an outcome other than `not_started`, 13.3). The digest
     that the latest such candidate recorded is compared with the digest of
     what the state had at the address when the run read it, before step 3:
     - They are equal, and the real object was not as the state had it: the
       transaction ended with state and object in line, and the object was
       changed afterwards. The cause is `outside`. This needs a write that is
       recorded as `applied`; after one that failed or is in doubt, the object
       may never have been as the state had it, and the cause is the
       transaction.
     - They are equal, and the real object was as the state had it: what the
       transaction applied is what differs from the configuration. The cause
       is the transaction.
     - The state had what no candidate recorded: something wrote the state at
       the address after them and recorded nothing, such as a plain apply.
       The cause is `unknown`.
     - The state had what an earlier candidate recorded and not the latest:
       the records do not tell, and the position decides.
   - **By position**, where no candidate recorded what it left there, or the
     digests cannot be read (a dry run with a coordinator that it may only
     read, before a digest key exists): the latest candidate whose recorded
     writes or footprint write the address; if none wrote it, the latest whose
     footprint reads it; else `outside`. If the record of a transaction that ended
     since the last verified position was deleted from the history, a
     difference without a match has the cause `unknown`.

   The finding carries the transaction, its pull request, and how it names
   the address. An instance has one cause, also when both its state and its
   configuration differed. A provider call observed by layer 3 would be a
   further source; it needs the proxy.
7. **Record.** Store S in `verifications` (13.3), with the serial and the
   commit that were compared and what the run found: the instances compared,
   those not in the state as they really are and those repaired, the
   configuration differences as found, before any `-apply`, the instances
   skipped, the differences by cause, and the IDs of the transactions that
   are at fault for one (below, "At fault"). A run that found nothing records, too. The
   report has the counts, and how many configuration differences `-apply`
   repaired. Instances of representation only are among those compared and in
   no other number of the record; the report has how many there were.

**Other settings of a provider.** Between steps 2 and 3, a run asks of each
drifted object whether its provider looked where it looked before. A change can
give a provider another region, in its block or in what the block reads, or a
resource another alias. Merged without an apply, it makes the plan of step 1 look in
the new place. It finds nothing, or another object with the same ID, and the entry
of a live object would leave the state (seen with Terraform 1.6.6 in all three
forms). Only drift of a provider that is not built in is asked about; without drift
this costs nothing, and a difference of representation only is believed.
- *What is compared.* The source of the provider and its settings as in 13.7 ("The
  settings of the provider"), of the provider that each configuration resolves for the
  resource, or that the state names where the configuration does not have it. Another
  source with the same settings is another place.
- *With which configurations.* With those that the object can have been read with
  last:
  - the commit of the newest verification that left nothing open at the address. It
    repaired all that it found (`drifted` = `repaired`), and it skipped nothing, or no
    transaction that ended since touches the address and can have hidden it. A run
    that kept an entry is never one: it had the new settings, and the next run would
    compare them with themselves;
  - for each transaction that ended since and wrote the address or held `*`, the base
    commit of every attempt and what it merged into it (`approval_checked`). The last
    landed commit alone does not do: it can have the new settings already. The field
    `tree` of `approval_checked` does not either: it is that of the head by itself, which
    can be behind its base.
  - If no verification is such a one, all of them and all transactions of the history
    that wrote the address. If none of them is known to have had the object, it can be from before the log, and the
    base commits of the oldest transaction are asked as well, one for each attempt. A claim
    says nothing of that: one on a resource covers every instance, also those that the
    change never read. A transaction had the object if its record says that it applied
    something at the address, or that it was to update, replace, or delete what is there,
    which its plan had then found; or if it is a repair of the state. A creation that
    failed or is in doubt says the opposite. Only if the log has neither a run nor a
    transaction that is known to have had it, the object is believed, and `STATE_DRIFT`
    says that nothing was compared, or no more than what the oldest transaction started
    from, which can be from after the change of the settings.

  The tree that is compared is left out, and one that is there twice counts once.
- *What a squash leaves.* A scheduled job may not have the commit of the pull request.
  The journal has the tree that was applied (`merged`), and a squash of a pull request
  that was up to date has that very tree: it is looked for among the commits of the base
  branch from the base of the attempt to the landed one. If it is not there, or if the
  attempt is from before that field, the landed commit stands for what was applied, on
  three conditions: every commit between the two, also in a branch that was merged, gives
  every provider the settings of the base, for the change can have been taken back before
  the landing was recorded; no more than 20 of them have to be compared; and the attempt
  had the head that landed, for an earlier one can have had another. A commit does not
  have to be compared if its first parent is one of them, or the base, and if it changes
  neither a file of the configuration or of values nor one that the settings read or can
  read (13.1). A landing at the base or before it says nothing, and neither does a clone
  that is cut off in between. A squash that changed the settings of a provider and has
  another commit between it and the base of the attempt is not known, and what is not
  found of any provider then stays in the state (limit). A provider
  block in a module that one side alone has is a difference, and a module in JSON syntax
  or a file that nobody knows makes it unknown. The same holds for a transaction of a
  version from before `approval_checked`, if it had one attempt. Else nothing is known.
- *If the settings are the same*, the object is believed, and step 3 goes on. The files
  of the two commits say so: modules in the repository are followed without `init`, so
  an old commit that asks for another engine is no trouble, and nothing runs. `init`
  runs only where the settings differ, or where a module that it brings has them.
- *If they differ, or if that cannot be told*, reality is asked: the object is read once
  more with the earlier configuration, in a private workspace of its own with the
  snapshot (`apply -refresh-only` with targets), once for each different set of
  settings. Nothing real changes, and nothing of it is committed. With more than 10
  sets for one address, nothing is known.

  | With an earlier configuration | As the base branch says | What follows |
  |---|---|---|
  | there, whatever became of it | gone | alive: the entry stays |
  | there | there, and not the same | two objects: the entry stays |
  | there | there, and the same | one object, which somebody changed: repaired |
  | gone | gone | gone: the entry goes |
  | gone | there | the object is in the new place: repaired |
  | cannot be read | either | not known: the entry stays |

  Of several earlier configurations, one that keeps the entry is enough, and the
  others are then not asked. An object that the base branch moves cannot be compared
  between the two, so it stays if the old place has it.
- *Settings from a resource.* The old configuration is read with the state of today. If
  its region is the output of a resource, and a change of that resource was applied, the
  old configuration looks in the new place, too, and "gone" says nothing. So where
  either side has settings that are not all told, the resources are listed that they
  get values from, through locals, variables, arguments, outputs, and data sources. If
  one of them was written since that run, by a transaction that has landed or not or by
  a repair of the state, or drifted in this run, the entry stays. If none was, the
  object is read as above. In a module that cannot be read (JSON syntax), a resource
  counts if an expression of its own module names it: a text with `${` or `%{` in a JSON
  file that has its type and name, or a reference in another file. Only such an
  expression can bring its value out of the module.

  It is not asked which attribute was written: a tag of that resource counts like its
  region. So a gone object under such a provider can stay in the state until something is
  applied at its address, or until `-accept-loss`. The reason is a provider that gets its
  settings from a resource of the same state, which the engines advise against as well.
- *Cannot be read* is any failure: a commit that is not there or is not of the base
  branch, a configuration that is refused or does not initialize, a pending move, an
  error of the provider. "Not found" is an answer, and an error is none. Objects are
  read by provider, so one that refuses says nothing about the others.
- *Two names for one source.* Where a module on the way from the provider block to the
  resource has two local names for the source of the
  provider in `required_providers`, the engines warn of it and then take either. Seen
  without tfbraid: Terraform 1.17.3 found an object in 21 of 32 plans of one directory,
  and called it deleted in the others. What such a configuration finds is not believed,
  and the entry stays, until one of the names is gone.
- *An earlier configuration that says nothing* has neither the resource nor settings
  for its provider, as the base of the change that brought both, or a run while the
  base branch lacked them; or it has not the module that has the provider block. Such a provider is not believed (13.7), so it is passed
  over, and what was before it is asked. If nothing is left, nothing was compared. A
  module in JSON syntax is never taken for one that says nothing.
- *Whose code runs there.* `init` runs for an earlier configuration, and its
  providers, and the data sources and `external` programs that the targets depend on.
  So only two kinds are used: commits in the history of the commit that is compared,
  among them the base of every attempt, and what an attempt merged into its base after
  its approval was checked, which has run with the credentials of an apply. That it was
  is known from the journal alone, and git cannot check it: a squash leaves the commit
  of a pull request on no branch. Who may write the coordinator can name any commit that
  the clone has, and have its code run in the job of reconcile (13.10). The checkout passes every check that one of a plan does:
  links, reserved names, override files with a backend, submodules, filters, Git LFS,
  modules, and the local backend after `init`. What the engine prints is in the log
  only.
- *A kept entry is reported by every run*, a dry run included: `STATE_DRIFT`, blocking,
  with words of its own, the next action `ask_human`, and the result `needs_attention`
  (exit code 4). Where the configuration differs as well, `CONFIG_DRIFT` says that
  `-apply` leaves it alone. An output that reads it is not settled. It is among `drifted` and
  not among `repaired`, in each run.
- *It never counts against a transaction.* Its cause is `unknown`, for both kinds of
  difference. So however many runs report it, it is in no drift repair rate and
  cannot switch strict mode on. A scheduled job fails each time, which is meant.
- *The ways out.* The object goes from the old place: the next run finds it in neither
  and takes the entry out by itself. The settings come back, or the resource gets a
  provider that has them. Or a person who has looked says `-accept-loss <address>`, once
  for each: the state then follows what the base branch finds, and `-apply`, in the same
  run or later, makes another object in the new place. An address that the run did not
  keep ends it with an error, before anything is written. The repair of the state has an
  event `accept_loss` with the address and `-actor` in its journal, written before the
  objects are read; what cannot be recorded is not done.
- *`-apply` does not touch a kept entry.* Its addresses are not among those of the
  repair. If the plan of the repair writes there all the same, because another resource
  depends on it, nothing is reserved, and `STATE_DRIFT` names the addresses (result
  `blocked`).
- *The cost.* A checkout for each earlier tree, and an `init` and a reading for each set
  of settings that differs, only where something drifted.
- *Limits.*
  - The old place is read with the credentials and the environment of today, `-var` and
    `-input` included. A provider that finds nothing with those of another account,
    and does not refuse, says "gone". The record of a run does not say its inputs, and
    neither does an attempt of a version from before `inputs`: they count as the same.
  - An attempt that had an input which this run lacks, or the other way round, leaves
    open where its provider looked, unless the input cannot count: every setting of every
    provider in its configurations is told, none of them reads it, and it is neither a
    file of the configuration or of values nor a directory that holds a module. A setting
    that is not told can come from a program, and nobody knows what that reads.
  - What a data source finds is in no configuration, and nobody knows what it found
    before. What it is asked with is compared like every setting. If that stays, and it says the region, and says another one since, the old configuration
    looks in the new place, and an object that is not there is taken for gone.
  - While one entry is kept, no run is a reference for any address, for the record of a
    run does not say which it kept: that would take a new column, and a schema version
    that every job must have at once (13.3). Another address is then compared with an
    older run. That costs nothing where its provider kept its settings. It is kept, too,
    if its provider got others since that run and the old place cannot be read, or if a
    resource that says its settings was written since that run (above).
  - A resource that says the region and that somebody applied with the engine itself is in
    no journal and is no drift. The old configuration then looks in the new place, and an
    object that is not there is taken for gone.
  - A module from git with a branch as `ref` is what the branch has now, for the old
    commit as well. If its provider block has another region since, nobody sees that. A tag
    or a commit as `ref` is told apart.
  - Where both places have an object with one ID and the same attributes, the two are
    taken for one.
  - An object that is gone from the old place while another with its ID is in the new
    one is taken for the same.
  - A plan or a recover of another change that comes before reconcile asks in the same
    way, but only about what it does not find (13.1, "An object that is not found";
    13.7). Another object with the same ID in the new place is compared here alone.

`-dry-run` does steps 1, 2, and 6, and reports. It asks for other settings of a
provider as well, since that only reads. It reserves nothing, leaves the
state and the outputs as they are, and records nothing; a difference of either
kind gives exit code 4. A difference of representation only is neither: the
report has how many a run would bring up to date, and the exit code is 0 if
that is all. A dry run reads the objects once, so it goes by what the plan
lists; the run that brings the state up to date reads them again and can find
one of them changed (step 3). It excludes `-apply`.

Limits of what is built:
- **The cause is the likely one, not a proof.** A digest tells an outside
  change from a transaction's own only for an address that the transaction
  recorded as written. For what it touched in another way, the position
  decides, and an outside change there is put down to the transaction. A
  transaction that left state and object out of line although its apply
  succeeded, as when two transactions wrote one real object under two
  addresses that no rule relates (13.5), shows as `outside`: the digests
  cannot tell it from a change that came later. And a difference that stays is
  put down to its transaction only by the first run that reports it: that run
  verifies the position, and later runs call the same difference an outside
  change.
- **A digest is of the instance as the state file has it** (13.3). An engine
  that writes an untouched instance in another form than it found it makes the
  digests differ, and the cause is then `unknown` where it could have been
  told.
- **Only null against an empty collection is a difference of representation.**
  A provider that reads back anything else in another form than it wrote, such
  as `""` for null, is reported as drift, as before. That was not seen with the
  AWS provider against an emulator, where the rule was tried. A provider that
  plans a change for such a difference makes it a difference of the
  configuration as well, which is reported (`CONFIG_DRIFT`) with the cause that
  step 6 gives it: the transaction that left the object where its record tells,
  and what the position says otherwise, `outside` when no candidate touched
  the address.
- **The rule knows no schema.** It is used on the JSON of a plan and of a
  state, for every provider. With a provider that does tell null from an empty
  collection, someone can change an object outside from the one to the other:
  that is taken for a difference that nobody made. The state is brought up to
  date with it, nothing reports it, and if the configuration then differs
  there, the cause of that difference is computed as if the object was as the
  state had it. A provider on the plugin SDK v2, which the rule is for, cannot
  express that change.
- **A value without a fixed type, and an attribute that the stored instance
  lacks.** A null without a type against an empty collection in an attribute
  of no fixed type, and an instance from before its provider gained an
  attribute, are counted as differences of representation by a dry run, which
  goes by the plan, and reported as `STATE_DRIFT`, with the cause that step 6
  gives, by the run that reads them again (step 3): a doubtful case counts as
  a change. A plan that repeats for such an address names it in
  `DRIFT_IN_RANGE` for the same reason (13.1). Providers on the plugin SDK v2
  have no such attributes.
- **The two readings of step 3 are compared, not more.** An object that is
  changed outside after the second reading is in the state as it was read, and
  the next run finds the change, as for any object.
- **A position has one verification.** A second run at the same position, when
  no transaction has ended in between, is not recorded again, and the report
  says so (`recorded: false`). What such a run repairs changed after the
  position was verified, so no transaction is its cause. A run with `-apply`
  that waits for its approval records; the run that then applies is at the
  same position, unless the first one repaired the state, and is not recorded
  again. Its transaction is in the log all the same.
- **Outputs are settled together.** The plan that settles them covers the
  inputs of every output that reads a compared instance. One input that still
  differs from the configuration leaves all of them as they are until it is
  dealt with.
- **`check_results`** are recomputed by the refresh in the private workspace
  and stay there: the merge copies instances only, so the shared state keeps
  the check results it had. Refreshed data source instances are not copied
  either.
- A repair of the state changes what a plan in flight was made from. If that
  plan reads or writes a repaired address, the reservation of its change is
  refused as stale, and it is planned again (13.2).
- **The repair with `-apply` keeps its state like an apply** (decided on 29
  December 2026). Where its changes
  are made and the backend refuses the state, it is STATE_NOT_COMMITTED, not
  landed, and its state is kept where `-keep-state` or `keep_state` names a
  place (13.7): a refused push of a repair loses what that of an apply loses.
  The place is checked before anything is planned. Nothing else that a run
  writes to the state is kept: it changes no resource, and the next run reads
  it again. A run without `-apply` passes the setting over, and refuses the
  option.
- **The repair with `-apply` is planned twice.** The run plans the base branch
  once with refresh, to compare, and the apply plans it again as any apply
  does. What differs between the two plans is not applied without being in
  the digest. A PARTIAL repair is not continued: it lands, and the next run
  starts a new one.

Metrics, all computed from the log:

| Metric | Definition | Starting threshold |
|---|---|---|
| Block rate | applies that waited or were refused / applies | < 20% |
| Conflict rate | plans invalidated after planning / applies | < 10% |
| Drift repair rate | landed txs later found responsible for drift / landed txs | < 1% |

These are starting values to be revised with trial data, not measured results.
This sets the threshold ADR 0002 left open: if the drift repair rate is 1% or
more over the last 28 days with at least 100 landed transactions, tfbraid
switches to strict mode and reports it. Strict mode makes `c` behave as `w`
and unknown types exclusive per type (13.2, 13.4). A person switches it back.
`tfbraid export` prints the rates and judges nothing.

**Strict mode** is on if the coordinator or the file of the base branch
(`mode: strict`, 13.11) says so. `mode: aggressive` in the file does not lift
what is stored: a merge would then undo a switch without a word about it.
- *Where it is stored.* In the registry value, as the list of the last 20
  switches (`mode_changes`): to which mode, when, at which log position, by
  whom, and why, which is the numbers for a switch to strict and the words of a
  person for one back. The newest entry is the mode, and none means aggressive.
  The registry format is 4 from the first switch on (13.2). A value that is no
  mode is an error of every command that reserves or reports the mode, and
  never taken for aggressive.
- *Who switches.* `reconcile`, as the last step of a run that is no dry run,
  after what it repaired is done and its verification is recorded: only a
  verification names a new cause. It also asks when the position was verified
  before, because the window moves on. A run that ends early asks nothing. The
  rate is that of the export, over transactions of kind `change`, and is
  compared in whole numbers. The swap is made only if nobody has switched
  since the registry was read. The run that switches has the finding
  `STRICT_MODE` and the result `needs_attention` (exit code 4), unless it has
  another result already, so that a scheduled job shows it; later runs have a
  note. `-dry-run` says that a run would switch.
- *What it costs.* Nothing where strict mode is stored already, or where the
  log has fewer than 100 positions in the time that counts, since each landing
  takes one: the history is not read then, but for one more reading of the
  registry. Otherwise the transactions of the window are read. In object
  storage that is one request for each that the registry has forgotten, 16 at
  a time, one for each 1,000 names of the index, and two for the registry:
  about 100 requests at 100 landings in 28 days and about 1,000 at 1,000, for
  each run. Rollbacks, repairs, and transactions that were given up count like
  landings here.
- *What the history has lost* is in neither number: a log position without a
  transaction (13.2) and a record that cannot be decoded say nothing about how
  a change ended. The record says how many positions are missing. So history
  that was deleted can hold a switch back. If it counted as landed, a few
  changes after a long pause would pass for 100. If the store cannot be read at
  all, the run ends with an error, with its own work done and recorded, and the
  next one asks again.
- *Switching back.* `tfbraid mode aggressive -actor human:<name> -reason <why>` is for a person who
  has looked at the transactions that the record names. The reason is one line
  of at most 200 printable characters. An actor of another kind than `human`
  is refused, and so is what is no actor: by the command, before it reads a setting
  or opens the coordinator, and by the registry, for whoever calls it, in the same
  words (`registry.ErrNotAPerson`). A switch that the registry has on record for
  another kind is read as it is (decided on 29 December 2026). That is a statement and no proof, and what protects the mode is
  who may write the coordinator (13.10). Where the stored mode is aggressive
  already, nothing is written.
- *The count starts anew* at the position of the switch back: only transactions
  that released after it count, in both numbers. So the old causes, which the
  person has seen, do not switch it on again. The price is that nothing
  switches it on before 100 more changes have landed. `tfbraid mode` shows
  the numbers since then, and `mode: strict` in the file is the way to stay
  strict.
- *Records of older versions.* A verification that tfbraid up to v0.2.8 made
  names every transaction that came last at a difference, also one that was not
  at fault (below), and nothing in it tells the two apart. So in the first 28
  days after an upgrade such records count as they are.
- *Not judged:* whether strict mode helps. What two transactions do to one
  object that no rule relates shows as `outside` (below) and is in no rate.
  The export counts these differences (below), and the switch does not use
  the count: it is decided by the drift repair rate alone, as before the
  export had it.

`tfbraid export` (13.11) computes the rates over a window of time, by default the
last 28 days, from the attempts, the transactions, and the verifications of 13.3.
An apply in the table is an attempt: a run that asked for its reservation or was
refused for its digest. Exactly:

- **Block rate:** attempts that waited in the queue for any time, or ended
  `blocked` / attempts that ended in the window.
- **Conflict rate:** attempts that planned again at least once, or ended
  `stale` or `plan_changed` / attempts that ended in the window. A changed
  digest counts, because the approved plan was invalidated after planning. It
  can have another reason than a transaction, such as a new commit on the pull
  request or a change from outside, so its number is also given on its own,
  among the outcomes.
- **Drift repair rate:** transactions that landed in the window and that a
  verification names as at fault for a difference (below) / transactions that
  landed in the window. The verification may be of any time, and the transaction may have
  begun before the window. Every transaction that ended LANDED counts, also one
  that ended after a partial apply or was taken over by a rollback. A
  difference of representation only has no cause (step 6), so no transaction is
  named for it: a resource that reads back as an empty collection where its
  creation left null does not count against the transaction that created it.

**At fault** is less than the likely cause of step 6. The report names the
transaction that came last at an address. That is no fault of its own where its
pull request was merged, and another one was merged on top of it and never
applied: the object is as the transaction left it, and the configuration has
moved on. For the record of step 7, and so for the rate and for strict mode, a
transaction that a difference is put down to is at fault only where the log has
a write of its own at the address: one that read the address, or whose
footprint merely contains it, as with the whole state, changed nothing there.
With such a write it is at fault if
- the state was not as the real object is (`STATE_DRIFT`), unless the write was
  never started; or
- the configuration differs, and the log has its write at the address as
  failed, not started, or in doubt, as after `land -unfinished`; or
- the configuration differs, and the commit that was compared certainly never
  had the change that was applied, as after `land -unmerged`. Git is asked the
  way a landing asks (13.7, "The merge"), about the history of the base branch
  since the apply. That is asked once for each such transaction, and costs a
  merge in memory for each commit since its apply, up to 500.

Where an address differs in both ways, the first rule decides alone.

Where git cannot tell, as in a shallow clone or where the applied commit is
gone after a squash, the transaction is not at fault: a switch for no reason
costs more than a late one. What that costs: a change that was landed with
`-unmerged` and whose commit the clone lacks is not counted, and neither is a
change that was merged and whose resource never becomes what the configuration
says. A difference whose transaction is not at fault counts in the record among
those with an unknown cause. The report goes on naming the transaction.

The three are over transactions of kind `change`. The export has the same
numbers for `rollback` and `repair` apart; the landed repairs include those that
only brought the state up to date, which cannot cause a difference. A rate
comes with its numerator and denominator, and there is none, neither 0 nor 1,
if the denominator is 0. The export also says which mode there is now. The window begins after its first moment and includes
its last, so windows that follow each other count nothing twice.

**The whole state.** For each kind the export also has the share of the
attempts whose transaction holds, or held, the whole state: its footprint has
a write of the key `*` (13.1). It is no fourth rate and nothing decides by it.
It is read from the transactions of the log and not from the attempts, which
record the size of a footprint and no key: an attempt that was refused before
its first reservation leaves no transaction, and counts as holding nothing.
The footprint is the one that the transaction has now, since the log does
not keep what it held at the time of an attempt: a transaction that took the
whole state in a later attempt counts with all its attempts, and an attempt
on a transaction that has landed counts with what that one held.
Recording the key with the attempt would count those too, and needs a new
schema version of the SQLite log (13.3, "What a new word takes"); that is not
done.

**Differences from outside.** The export also has, for each verification that
was recorded in the window, its time and the number of instances whose
difference it put down to `outside` (the record of step 7), and the sum of
these numbers. It is a count and no rate: there is nothing to divide it by
that would mean something, since a change by hand and a missed conflict look
the same. It is there because of the second: two transactions that no rule
relates look like a write from outside, are named by no verification, and so
are in none of the three rates. A count that is high where nobody writes by
hand can mean a gap in the rules. The switch to strict mode does not read it
(decided on 27 December 2026): a write by hand would then serialize
everybody's changes, which strict mode cannot help against. What the count
does not say: a difference that stays is counted by every verification that
finds it, also one that an earlier run put down to a transaction; a position
of the log has one verification, so a run at a position that has one adds
nothing; and a dry run records none.

Limits of the rates:
- A CI job that is retried counts each time, and so does each run of an agent
  that tries again.
- A run that was killed is missing (13.3), and so is one whose attempt could
  not be stored. Runs from before attempts were recorded are missing, too.
  The export cannot tell how many: a row that was never stored is in no log.
  A run whose attempt was refused says so on standard error (13.3), and that
  warning in the logs of the jobs is the place to look when the numbers seem
  too small. Both rates are then computed without the run, so they can be too
  low or too high, and the counts are too low.
- A run whose first plan fails or does not merge is no attempt and counts for
  no rate.
- A cause is what step 6 says it is. One told by position is likely, not
  proven. Two transactions that wrote one real object under unrelated addresses
  show as `outside`, so the drift repair rate can be too low exactly where a
  conflict was missed: read it together with the differences that reconcile
  put down to `outside`, which the export counts (above) and the reports of
  reconcile name.
- A transaction that landed after the last verified position cannot have been
  named yet. The export says how many of the landed ones these are
  (`not_reconciled`): without runs of reconcile the rate is 0 and means nothing.
- `plan_changed` is measured where a digest is given. With `-auto-approve` no
  plan is approved, and only a new plan after a conflict shows.

### 13.10 Security

| Threat | Measure |
|---|---|
| Planning runs PR-supplied code (providers, `external`) | Plan job uses read-only credentials; fork PRs are not planned without approval. An apply plans as well, with its own credentials: with `-digest` it plans the commit that was approved and no other, because the head is given as the full ID of that commit and a name that can move is refused before an engine starts (13.2). Left: what init fetches for that commit can be newer than at the approval, and runs once for the plan before the digest says so; a lock file in the commit, and modules named by a commit or an exact version, close it. With `-auto-approve` whatever the head stands for is planned and applied. Without `-digest` and `-auto-approve` whatever the head stands for is planned, with the credentials of the apply, and nothing is applied (13.2, "No approval yet"): a job that has those credentials is given the commit and the digest of an approval, or is not started. The GitHub Action refuses such a step before it runs tfbraid (13.11) |
| The state names a provider that no configuration names, and tfbraid installs and starts it (13.7, "Providers of the state") | Whoever can write the state can name any source address there. That is no new way in: `init` in the directory of the user fetches the same provider for the same state, by the same rules (`provider_installation`, signatures, the hashes of a lock file), and who can write the state can already have real objects changed or destroyed. tfbraid fetches it with `init` of the engine and in no other way, names it in the log, and has its version in the digest and in the record of what an apply ran with. Limit: a plan job starts it before anyone approved anything. A mirror or `include` and `exclude` in the CLI configuration of the engine limit which providers can be installed at all |
| Unreviewed apply | Apply needs approval bound to the plan digest; separate role. The digest covers the writes, the tree of the head commit, and what init fetched for it (the versions of the providers, the downloaded modules), and what the filters of git, such as Git LFS, made of its files, so what a provisioner, an external program, or an action runs cannot change after the approval and keep the digest (13.2). Configuration that a filter changes in more than its line endings is refused, and the note of a plan that runs such code says if filters changed other files. A plan that runs such code says so in a note. Left: of a provider the version is bound and not the content, unless the commit has the lock file; `.git` of a downloaded module, a module outside the repository, the inputs outside git, and what code fetches while it runs are not bound; the tree ID is SHA-1 unless the repository uses SHA-256. A digest of v0.2.4 or older matches no plan of a change |
| A change points the private workspace at the real backend, and its apply writes the shared state outside the commit protocol | An override file with a `backend`, `cloud`, or `state_store` block, in any form that an engine reads, is refused before init, and so is any entry under a name that begins with `tfbraid_override.`; after init the recorded backend must be the local one of tfbraid, or nothing is planned (13.7). The options of `TF_CLI_ARGS` that choose a backend are refused (13.6). Left: a way to choose a backend that a later engine adds and that neither check knows |
| A change points the shared state at another backend: in a checkout of the change that is initialized there, tfbraid would plan against and write a state that the coordinator does not belong to | A change whose root module has another `backend`, `cloud`, or `state_store` block than its base is refused before a state is read, by content, with what OpenTofu makes an argument of; and the work tree must have the blocks of the commit that the command works with (13.7, "The backend of a change and of the work tree"). Whatever a path or a block says, the state must have the lineage that the transactions of the coordinator have (13.7, "One state for one coordinator"), and the root module must be the directory that was named (13.7, "Which root module"). Left: `-backend-config` and variables that the job gives to init, which are in no block, above all from a file of the checkout; a change that adds the root module, which has no base; a coordinator without a transaction that has a lineage, as before the second apply, and a copy of the state, which has the same lineage: there the comparison of the blocks stands alone; a landing or a recover without `-base` in a checkout of another branch or of an old commit; code of the change that rewrites the work tree and its `.terraform` while it is planned |
| A change makes tfbraid or the engine write outside the private workspace: a link under the name of the state leaves a copy of the state where it points | The names that a private workspace makes itself are refused in a commit, as file, directory, or link; the root module must not be reached through a link; tfbraid creates its files as new ones through a handle that cannot leave the root module (13.7). Left: code of a commit that runs can write wherever the user of the job can; names that a file system folds otherwise than by case |
| Code of the change that ran leaves something else where tfbraid reads afterwards: a link that makes tfbraid read a file of the job and take it for the state, or a pipe from which reading never ends | What tfbraid reads in a private workspace after an engine ran there (the private state, `errored.tfstate`, the lock file, the record of the backend, the list of modules, and the files of the modules that init downloaded) is read only as a regular file in its own place: neither the file nor a directory on the way may be a link, one that stays inside included, and what was opened is compared with what stood under the name, so that nothing can be exchanged in between (`internal/regular`). A state that cannot be read so is not committed: `STATE_NOT_COMMITTED`, and `recover` reads the real objects. That holds for an apply and for a rollback alike, and where the plan had nothing to write as well: the engine ran all the same, and the transaction keeps its footprint until somebody has looked. The plan is read from the file that tfbraid made and the engine wrote to, not by its name; if something else is under the name, or nothing was written, the plan is refused; and what is shown and applied is a new copy of it. Configuration files may be links in a commit and are followed, but only to regular files. Left: this is about where tfbraid reads and not about what is there. Code that runs beside the engine as the same user can write into the plan file or the state itself, or into the memory of the engine, and a process that it leaves behind can exchange the copy before the engine opens it, or have the engine wait on a pipe |
| A change makes the filters of git run its code, send credentials to a server of its choice, or write elsewhere (13.7, "Filters") | A commit chooses among the drivers of the git configuration by `.gitattributes` and defines none. Git runs with a work tree of tfbraid's own that has only the attributes and an empty `.lfsconfig`: a relative command finds no file of the commit, and the server and the settings of Git LFS come from the git configuration alone. In a submodule that configuration has the URL of the submodule, which `git submodule` took from `.gitmodules` when it was checked out: so a commit that was checked out with its submodules can name a host there, and Git LFS asks it with the credentials that git has for that host, as the checkout of the submodule did before. The URLs in what a filter printed are logged without user, password, and query. tfbraid writes the files, through a handle that cannot leave the checkout. A driver that fails, and a pointer without its content that the base branch has not declared (`lfs.leave`), stop the command; what they printed is in the log and in no report, and neither is the name of a file for which a filter failed, but as a key of a finding of recover. Left: the commit chooses which file goes through which driver, and by the hash in a pointer which object of the configured server is fetched, as in any checkout, so a driver that decrypts, or a server with objects that others may not read, gives the change what the credentials of the job can read; a git configuration that includes a file of the work tree (`include.path`), or a driver that looks for programs there by an absolute path, lets the checked-out commit define what runs, for tfbraid as for git |
| PR weakens its own checks | `.tfbraid/` is read from the base branch: from the commit `-base`, never from the commit of the change or the work tree (13.11). A command without a base reads `HEAD`, and in a job for a pull request, where `HEAD` is the change, the base of the pull request |
| Secrets in log or reports | No attributes stored; paths and keyed digests only. The IDs of objects are stored, and for some types the ID is itself a secret value: whoever reads the coordinator reads it. What leaves for people writes an ID of a `real:` key as it is only for a type that a rule of the policy names, and a keyed digest otherwise (13.5); `tfbraid show` prints the others only with `-object-ids`. The log of `recover` names an object by the same rule. What an engine printed is in no report, neither in a message of a finding nor in `error` nor in the comment: an engine prints the output of a provisioner that failed, with whatever it was given, and a comment on a pull request is masked by nobody. A finding says that the apply, the rollback, or a plan of recover failed and at which addresses the engine reported it, and the text of the engine goes to standard error, where the job log is; of an error that ends a command, the report has the command of the engine and how it ended. The IDs and names in `real:` keys of types that a rule names are the exception, and a value that the plan marks sensitive never becomes part of any key (13.5). An import ID that `recover` makes from planned values (13.7) is passed to the engine as an argument and goes nowhere else, and no sensitive value becomes part of one either. Digest key is held in the coordinator, so that low-entropy values cannot be guessed from a published report. A read of the coordinator gives the key and the digests together, so the digests protect the log only where it is passed on without the key. Attempts (13.3) hold no digest and no name of anything, and an export holds counts and times only: not even an ID |
| Secrets in saved plan, private state, or copied inputs (13.7) | Runner-local, mode 0600, deleted when the command ends, with an error or without; never uploaded as an artifact. A private workspace that cannot be deleted is a warning that names it. A process that is killed leaves them in the temporary directory of the runner. Of an input, the transaction records the path only |
| Secrets in a state that is kept when the shared state cannot be written (13.7) | By default no copy is made. One is made only in a directory that the user names, with `-keep-state` or `keep_state`: the place is the user's choice. The file is the whole private state, not encrypted, mode 0600, in a directory made with mode 0700 if it is missing; an encrypted volume is the way to protect it. tfbraid does not encrypt it and uploads it nowhere. `recover -state` removes it when the transaction has ended; a file that is not used that way stays until the user deletes it. The log has keyed digests of it, never its path or content. A place in the work tree, as a relative path is one, must not be reached through a link of the checkout: `apply` and `rollback` refuse it before they plan, and the file is written through a handle that stays in the work tree (13.7). Left: a directory outside the work tree is taken as the user named it |
| Prompt injection through reports | Agents branch on `code`. Names from the PR (addresses with their instance keys, files, pull requests, actors) and the IDs of objects appear only in data fields, never in a message, and in a `command` only as one argument of an argv; a message is tfbraid's own wording with IDs of transactions and commits. Where recover gives a reason for each address in doubt, the reasons are numbered in the order of the addresses. In the comment every such name is a code span without a backtick in it, and the text of an error is a code block whose fence is longer than any run of backticks in the text: neither can be ended from inside, so nothing of it is markup, a mention, or an image. `error` has no such name either. An error has two texts (`internal/errtext`): the log has the name, quoted where tfbraid writes it and as the library writes it in an error that is passed on, always on the lines of that message, and the report has "(named in the log of this run)" in its place, or says that what git printed or why a file does not parse is there. That holds for every error that ends a command, whatever it is about: a file that cannot be written, a submodule, attributes and filters, the root module and its backend, a module that init fetched, an input, a key or an address, the state, and `.tfbraid/config.yaml` and the policy, of which the report has the line and the known field: `land` and `status` read them from HEAD, which can be the checkout of a change. The errors of the libraries that hold a path, an address of the network, or a piece of a file (of the file system, of URLs and hosts, of HCL) are cut in one place, also where the caller named the path. Of a request to S3, GCS, or Azure Blob that failed, the report has the operation, the HTTP status, and the code of the error if it is letters and digits; of SQLite, the result code. For missing credentials and a missing region it says that and what to set. What the server or SQLite said is in the log. What a program has to act on is in a finding beside the error: recover gives the file of the change that it cannot work with as a key (`UNSUPPORTED`), and the resources that someone else changed as addresses (`FOREIGN_WRITE`). In `error` as they are given stay the names that the caller chose, with an option or in the environment: a commit or branch, a root module, a pull request, a file of `-state`; and the IDs of transactions and commits. The place of a coordinator can follow from a backend block, so it is in the log alone. A test reads the source and fails for an error with an argument that nobody has said a report may show. Left: `reason` of a footprint key is prose for people that can hold such names. A reason is in the JSON, and the comment has one of them: for a plan that writes no resource and holds the whole state, the reason of `*`, which for a plan that moves objects names the first of them with both of its addresses (13.1), as one code span like every name |
| The code of a change takes what its job holds: the token of the GitHub Action, credentials, the files of the runner | The model: a job that runs the code of a change is given as little as it can be, and the job that speaks for the workflow runs none of that code. The action has no token unless the user gives one (the input is empty by default), so a job that plans or applies with it holds no token that can write to a pull request; the one use of the token of the job by the action itself is to read the attestation of a release while it installs, before any code of a change runs. Such a job is given `contents: read`, a role that can only read for a plan, and for an apply the credentials that the approved commit is meant to run with. The comment is written by a job that checks nothing out and runs neither an engine nor tfbraid (`command: comment`, below). A token that the user does give to plan, apply, or land is the less safe convenience, for repositories where only trusted people can open pull requests: the script of the action takes it out of its environment and gives it to the calls of `gh` alone, so tfbraid, the engine, and the code of a change do not inherit it, and the step is given it only when a comment is asked for; that stops inheritance and nothing more, since a process of the same user can read what the script was started with (`/proc/<pid>/environ`), and code of the change can write `$GITHUB_ENV` and `$GITHUB_PATH` or leave a process behind for a later step. A variable that the job itself sets stays, since a provider may need it. Left: whatever the job of a plan or an apply does hold, the code of the change can take, the cloud credentials above all. Code of a change runs in other steps than those of tfbraid, too: with OpenTofu, `tofu init` in a checkout starts the program of an `encryption` block whose key provider is `external`. tfbraid refuses such a block and starts nothing of it, but the `init` that a job runs before is not its own. `tfbraid plan -isolate` runs the engine apart from the processes, files, and variables of the job ("Running the engine apart", below); it is off by default, for Linux and for a plan only, on purpose. `-isolate-credentials` with it gives the engine credentials other than those that read the coordinator ("Other credentials for the engine") |
| The token that merges is taken or misused (13.7, "Merging") | A token with `contents: write` can write to every branch that no rule protects. It is in one job, which runs a script of the pinned action, `gh`, and `jq`, checks nothing out, has no cloud role, and reads nothing that the code of the change wrote but the one word `committed` of the job before. The job of the apply never has it. The merge names the approved commit and says that no rule is bypassed. Left: code of the approved commit can claim an apply that did not happen, and gets the merge of that very commit and nothing else; a transaction that is rolled back in the moments between the apply and the merge is merged all the same; the pull request can be pointed at another branch in the moment of the merge, which the job and the landing find afterwards; with a token of an administrator under a classic branch protection it is not known whether the word against the bypass holds, so none is to be given; files that decide about later runs under other names than `.github/`, `.tfbraid/`, and `CODEOWNERS`, such as a script that a workflow runs, are merged like any other, unless a rule of the branch asks for a review |
| A pull request changes the workflow that handles it; someone who may push a branch runs a workflow of their own | Not closable by tfbraid: these are properties of GitHub Actions, and the measures are settings outside of the repository's files, which docs/usage/github-actions.md names ("Whom a workflow can trust"). On `pull_request`, for a branch of the same repository, the workflow file is the one of the pull request, with the permissions that it asks for. So (1) the workflow of a plan is taken as untrusted as a whole and may hold nothing beyond reading: `contents: read` and a role that can only read. (2) A cloud role that can write the state, the coordinator, or resources never trusts the subject of pull requests, which any workflow of any pull request presents, nor a pattern over branches; it trusts exactly the subject of an environment whose rules admit only the default branch, and for applies require reviewers. Landing and reconciling write as well, and run on a push to the default branch or a schedule, through such an environment; not on an event of the pull request. (3) The comment of a plan is posted by a workflow on `workflow_run`, which runs the file of the default branch, takes the commit from its event and the files of the plan as an artifact, as text. (4) The default branch is protected, since its workflow files and its code are what (2) and (3) run. Left: anyone who may push a branch can run a workflow with the token of the repository and post a comment that looks like tfbraid's, first paragraph included; the comment is sound against the code of a change and against pull requests from forks, not against someone who can change workflow files. What decides an apply is therefore not the comment but the reviewers of the environment and the trust of the role. Of the example workflows, these ran on GitHub, without a cloud: the plan, and the comment with the approval and the apply (`e2e/approval`), the merge and the landing in the same run (`e2e/merge`), a landing on a push, and an apply by hand (`e2e/land`). docs/usage.md names those that were written and not run |
| An apply starts though nobody approved it | Who may approve is a setting of GitHub, an environment with required reviewers, and settings can be missing: GitHub makes an environment that a workflow names and nobody made, without rules, and in private repositories required reviewers need GitHub Enterprise. `command: approval` of the action asks what GitHub recorded, before the job checks out anything, and refuses without the approval of a user for this environment in the first attempt of this run, with any other entry for the environment (a rejection, a wait that an administrator skipped, one that is pending, one of an app), if the approver started the plan, opened the pull request, or ever pushed to its branch (compared by ID), or if the plan was started or the pull request opened by `github-actions[bot]`, the token of a job, behind which nobody can tell the person (`self-approval` allows both), if the event of the plan does not name the pull request, if that is not open, not of this repository, or not for the named base branch, and if its last commit is another one. Who pushed is asked from the activity of the repository for that branch: every push, push by force, merge into it, and creation counts, whether or not the commit is still there, and so does a merge of the base branch. That list has to have the approved commit, a creation of the branch, an actor for each entry, and for each commit that something was pushed onto the entry that brought it, so that one with a gap does not pass; one that is empty, cannot be read, or has more than 1000 entries is a refusal, too. An answer that is missing or has another form is a refusal, and nothing that GitHub answers is printed but the login of the approver, after its form was checked. An ID counts only as it is written, in digits, so that one person cannot pass for two; and `jq` is run without the home directory, whose `.jq` could give the words of its programs another meaning. The comparison of people stops a mistake and the plain case. Left: it does not hold back a reviewer who may also push and wants to get round it: who pushed the same commits to another branch, or to this one under another name, is not known, and a push by an app or with the token of a job is counted to that app, and who made it do so is not known; who must be held back is not made a reviewer, or not given write access; a workflow that ignores the failure of the step, or does not have it: there an administrator can skip the wait, unless the setting of the environment forbids it, which only its page can change; the example that a person starts by hand (`workflow_dispatch`) does not have the check, because nothing there says which plan it answers, and docs/usage/github-actions.md says what happens without the settings; a token that acts for a reviewer can approve as that reviewer, and GitHub records the person, so such a token belongs to no agent and no job. The workflow around it is an example of docs/usage.md and ran on GitHub in a trial without a cloud (`e2e/approval`, ADR 0009) |
| A comment starts an apply that nobody approved | For a repository whose environments have no required reviewers, a comment on the pull request approves, and a script of the action decides (`command: approval` in a run on `issue_comment`, ADR 0011). Anyone who can comment starts that run, so a first job that holds nothing and only reads decides, and the job with the role asks all of it again before it checks out anything. The body is the text of a stranger: it is read as data from the event, has to be exactly the line with a full commit and a full digest, and the script neither prints it nor passes it on; GitHub's own log of the first job shows it, in the condition of the job as it was evaluated. Before the author is known as an approver only the list is asked for. The list is the one of the default branch at that moment, whole and of one form, with ID and login, which both have to fit; a missing or an empty one refuses everybody. A bot and an app that acts for a person are refused, a list with a key twice in one object is as well, and so is a comment that was edited or deleted since, a second attempt, the approver who started any plan of that commit, opened the pull request, or ever pushed to its branch (by the same check as in the row above), `github-actions[bot]` as who started a plan or opened the pull request (`self-approval` allows both), a list of GitHub that lacks a page, a digest that is not that of the last plan of the commit (what an earlier attempt of its run left does not count), and the pull request as in the row above. That plan is read from a zip that code of the change could have made: one entry by its whole name, which must be there once and be a plain file, as a stream, with a bound on both sizes, and nothing is unpacked to the disk; it is asked for only after a person on the list named that commit. Left: a token of an approver that may write a comment approves as that person, and GitHub shows no difference, so whoever holds one, an agent included, is an approver; the check does not notice that the environment was never made, has another name, or lacks its rule, and then any branch reaches the role, so docs/usage/github-actions.md has that tried once; whoever can change the default branch changes the list and the check; the approver sees a line in a comment that others can edit, and has to compare the commit; who pushed is known for the branch of the pull request only, as in the row above; and without the rule for the branches of an environment, as in a private repository on the Free plan, the workflow of any branch reaches the role without a comment. A comment approves a merge after the apply only by a second line, which names the method; the job that merges asks all of this again by itself, and the line of the apply alone is never merged (13.11; tested with a stand-in, and tried on GitHub with the method squash, [docs/validation](validation/2026-12-assumptions.md#the-merge-after-a-comment-on-github)). It is weaker than an environment with required reviewers. The workflow is an example of docs/usage/github-actions.md and ran on GitHub in a trial without a cloud, with one account and in a public repository (`e2e/approval-comment`); a person who is not on the list, a fork, and a comment by an app were tried with a stand-in only |
| What a job reports about a pull request whose code it ran | A plan is made by running code of the change: its providers, its `external` programs, its modules. Such code, or a process that it leaves behind, can rewrite the report and the comment file after tfbraid wrote them. So the job that speaks for the workflow runs none of that code: `command: comment` of the action takes the two files as text, never runs or sources them and passes nothing of them to a shell or to a command of the runner, reads each up to a bound, and refuses a path with a symbolic link in it, as the file or as a directory on the way, so that a link in what was downloaded cannot make it post a file of the runner. It takes the commit from the workflow (the event of the run of the plan, or the input of an apply), never from the files. It posts only a report of tfbraid for the command that the workflow names whose `head_sha` is exactly that commit, and fails, with both commits in its log, otherwise; a report without a commit is posted with a note that it names none. It writes the first paragraph of the comment itself: the commit, that everything below the line comes from a job that ran the code of that commit, and what to read before approving. The paragraph comes first, has no bracket or HTML that later text could give a meaning to, and a rule that the job writes ends it, so the files can neither remove nor alter it. Its outputs `digest` and `commit` come from a report that passed the check, and its output `report` is the report as it read it, written out again: a file that gives a key twice reads differently in another reader, and no later step is to see another commit than the one that was compared. Only a comment that the token of the job wrote is replaced (`comment-author`, by default `github-actions[bot]`): the marker of a comment is predictable, and in a comment of anyone else the paragraph of the workflow would stand where its author can edit it; the script that comments from the job of a plan follows the same rule. What remains is the approver's reading of the commit: the content of the comment below the line, a second paragraph that imitates the first included, and a provider of the change that lies in its plan, are only as true as the code of that commit lets them be. So whoever approves reads the commit that the first paragraph names, and above all whether the change adds or alters anything that runs at plan time: an `external` data source, a provider, a module. What holds without that: the digest and the commit bind what is applied to what tfbraid plans for that commit in the job of the apply, and a forged digest or commit in a comment makes that apply answer PLAN_CHANGED or apply exactly what the named commit plans to. Where one job plans and comments with a token of its own, the whole comment is from the job that ran the code; the action then reads both files once, right after tfbraid ends, which narrows the moment and does not remove it |
| Finding out afterwards what was applied and why | Each place has what can be checked against the commit, and none has the attributes of a resource; the coordinator has the IDs of objects, which for some types are values (13.3). The log of the job has what the engine printed, which is nowhere else, and, before the engine applies anything, what an apply, a rollback, or a repair runs with: the head commit and its tree, the base commit, the digest given and the digest of the plan, the engine and its version, the providers that init selected and the modules that it downloaded; of a module source the user information of its address, its fragment, and its query are left out, but for `ref` where it has the form of a branch, a tag, or a commit. The journal of the transaction has the event `approval_checked` (13.3) for each attempt, stored before anything is applied or nothing is applied: whether a digest was approved or `-auto-approve` was given, the commits, the tree, the plan digest, and the keyed digest of what init fetched. A refusal for content of a commit names the rule and the file in the report (`cfg:file:` key: an override file, a reserved name, a link on the way to the root module or to the directory of a kept state), and the log has the detail (which block, where a link points); a head that is not the ID of a commit is said in the log as it was given, and in the report only as a rule. The comment command logs the commit that it was given and the one that the report names when it refuses. The record of a transaction is never deleted by tfbraid (13.6). `tfbraid show` prints the whole record of one transaction, or of each transaction of a pull request (13.11): what the registry or the history has of it, the journal event by event, the writes, the attempts, and the verifications that name it. It prints what is stored, but for the IDs of objects, which it withholds unless `-object-ids` asks for them, and a name of the change stays on its line as in the log; docs/usage/measuring.md, "Finding out what happened", says how to read it, and how to read the store without tfbraid. `tfbraid status -actor` and `-pr` list the transactions of one actor or pull request, and `recover` records who ran it. Left: an actor is only what a job said; a log of the job lives as long as the CI keeps it. And the limit of all of it: the job that applies writes the journal with its own credentials, and the code of the approved commit runs in that job with the same credentials, as the same user. So the journal and the log are evidence against mistakes and against a job that only plans, whose role cannot write the coordinator; they are not evidence against the approved commit itself, nor against whoever holds the role of the applies |
| Text of a change passes for a line of tfbraid in the log | Every message of the log is written by one function (`internal/logline`). A message of tfbraid is one line that begins with `tfbraid:` or `tfbraid <command>:`. tfbraid reads all output of an engine through pipes and prints none of it as it comes: what an engine, a program that it started, or git printed reaches the log only inside an error, and every line of an error after the first is written behind a mark of its own, two spaces and a bar, which no message begins with. A name that a change chose (a file, an address, a module and its source, a provider) is an argument of a message and stays on its line: every character that is not printable is written as an escape, which covers line breaks, carriage returns, the escape sequences of a terminal, the line and paragraph separators and the next-line character of Unicode, and the controls of the direction of text; the names of files, modules, sources, and providers are quoted as well, so that it shows where they end, but for those in an error of a library that is passed on, which can bring marked lines of its own. Left: this holds for what goes through tfbraid. Code of the change that runs in the job is a process of the same user and can write to the output of the job by itself |
| A pull request brings strict mode about, to slow down everyone else | A plan writes neither a landing nor a verification, so a pull request that is not applied has no part in it. One that is merged and never applied has none either: the transaction before it is not at fault (13.9). One that is approved, applied, and landed can cause drift, and at 100 to 199 landings in 28 days one or two such changes are enough. What it gains is fewer changes side by side, not one check less. The record names the transactions, and a person switches back (13.9) |
| A pull request keeps strict mode from coming, or takes it away | The stored mode is in no file: nothing that is merged lifts it. `mode` and the rules of `.tfbraid/` count from the base branch (13.11), so a change to them counts after its merge: one that is merged can take `mode: strict` out of the file, or give a type a rule and so end that its changes run one at a time. Review `.tfbraid/` like the workflows. Left: many small changes that land make the rate smaller; a pull request whose applied commit is gone from the clone is not at fault for what it left (13.9); drift that shows as `outside`, as through a second address of one object, is in no rate (13.9); and the code of an approved commit runs with the credentials of the apply, which may write the registry |
| A scheduled run of reconcile, or a plan, an apply, or a recover, runs the code of a commit that nobody approved | Each reads an object that it does not find with the configuration that it was made with (13.9; 13.1, "An object that is not found"; 13.7). It takes commits from the history of the base branch, and what the journal says was applied to one of them. Who may write the coordinator can add an event that names another commit, such as one of a fork that the clone has: its providers and programs then run in that job, which may read every resource and write the state. That is no more than an apply gives who may write the coordinator and start one, but it needs no apply: give that right to the role of the applies alone |
| Who switched strict mode off is not who the record says | The name and the kind of an actor are what the command was given. The record is evidence against mistakes. Who may switch is who may write the coordinator: give that right to the role of the applies and to people who may decide this, and to no job that plans |
| Proxy sees credentials in transit | Runs in the job. It listens on loopback only and takes calls only with a password of the run, which the engine has in `HTTPS_PROXY`. The key of its CA is in memory; the private workspace has the certificate alone. It intercepts only the services whose calls it decodes, and stores, logs, and reports nothing of a header or a body but the type and the ID of an object. Whether it runs is read from the base commit. Left: code of the change that runs during the plan has the password, and can add reads; with `https_proxy` or `no_proxy` in a provider block, which holds the whole state like any change of those settings, it can lead around the proxy |
| A name that is not who it says | The actor of a transaction, and of a recovery, is what `-actor` or the environment of the job said. It is a record for people, and nothing is allowed or refused by it. Who may do what is decided by the roles of the store and of the backend; what was approved is in `approval_checked`. Left: tfbraid authenticates nobody |
| Forged reservations | Coordinator prefix writable only by the apply role |
| A landing job asks origin for a commit that somebody chose | `land -checked` of a rollback fetches the commits of the change that was rolled back by the IDs that the coordinator has (13.7, "Landing"). Who may write the coordinator chooses which IDs the job asks origin for, with the credentials of that job. Only a whole ID of a commit is asked for, only from origin, and it adds objects and no ref. No program of a fetched commit runs: nothing of it is checked out. Give the right to write the coordinator to the role of the applies alone |

**Running the engine apart.** `tfbraid plan -isolate` (`internal/isolate`)
starts each engine of a private workspace in namespaces of its own. tfbraid
starts itself again as the first process there, which makes the root directory,
gives up its privileges, and then becomes the engine: no process of tfbraid
stays inside, an interrupt and the exit status are the engine's own, and when it
ends the kernel ends everything that it started. It works or it is an error:
`ErrSystem` where the system is not Linux, `ErrNamespaces` where the machine
does not allow it, both before the coordinator is read or an engine is run.

| | What the engine has |
|---|---|
| Namespaces | user, mount, PID, IPC. The user is the same outside and maps to itself; there are no others |
| Privileges | no capabilities in any set, `no_new_privs`, no further namespaces |
| Files to write | the checkout of its own side, the one plan file, a `/tmp` and a home directory in memory; the plugin cache (`TF_PLUGIN_CACHE_DIR`) during init, which starts nothing of the change |
| Files to read | `/usr` and the libraries, a few names of `/etc` (certificates, names of hosts and users), the engine, the plugin cache, and what `-isolate-file` names. During init also the CLI configuration, because it can say which providers may be installed. Not the other side, the repository, or the directory of the user |
| `/proc`, `/dev`, `/sys` | a `/proc` of its own processes that can only be read, since root can change settings of the machine there without a capability; five devices without state, also only to be read as files, since root owns those of the machine and could change their mode; no `/sys` |
| Open files | its input is that `/dev/null`, its output two pipes. Nothing that was opened outside stays, because a file can be changed through its descriptor whatever the mounts inside say; another output is an error |
| Variables | a list: `PATH`, `HOME`, language, proxies, certificates, `TF_*`, and the prefixes of AWS, Google, and Azure, and what `-isolate-env` names. `TF_TOKEN_*` and `TF_CLI_CONFIG_FILE` for init only. The log names those that are left out, and never a value |
| Network | that of the job |

The engine in the directory of the user stays outside. It reads the shared state
(`version`, `workspace show`, `state pull`), with everything that the job has. None
of the three starts a provider; that was tried with Terraform 1.6.6, 1.15.9, and
1.17.3 and with OpenTofu 1.6.3, 1.11.14, and 1.13.11. But `state pull`, like `init`,
does start a program that the settings of the backend name: with all six, a
`credential_process` in a file of `shared_config_files`. `exec` in a kubeconfig does the
same (`init` with all six; `state pull` was tried with Terraform 1.6.6 and OpenTofu 1.6.3
and 1.13.11), and so does, where a variable of the job allows it, an `executable` in
credentials of Google (`init` with all six). Such a file can be in the repository, and a change can alter it
while the backend block stays the same. So:
- A file of the repository that an argument of the backend names belongs to the
  backend configuration, with and without `-isolate` (13.7). A change that alters it is
  refused before the state is read. v0.4.0, the first version with `-isolate`, did not
  see that.
- A file with settings of AWS that the repository has counts only as the base has it,
  with and without `-isolate`, in every command: one that `AWS_CONFIG_FILE` or
  `AWS_SHARED_CREDENTIALS_FILE` leads to, and `config` and `credentials` of `~/.aws` where
  the home directory is in the checkout. The base is the commit that `.tfbraid/config.yaml` is read from (13.11), and the
  reason is the same: a pull request does not choose its own checks. Where that commit
  would be what is checked out, in a job of GitHub Actions for a pull request, it is the
  base of the pull request: the job has the change checked out, and its HEAD says nothing
  about it. That is one commit for the settings of the command: the file, the backend
  that a coordinator is derived from, and these settings are all read from it, so a
  change chooses neither the coordinator nor the mode of a command that was given no
  base. It is not always the commit that the command works on. Only the name `HEAD` is
  replaced, by default or as `-base HEAD`; `@`, `HEAD~0`, and an ID are what the command
  was told and are read as they are. And only the settings move: a plan or an apply with
  `-base HEAD` plans against `HEAD`, and reconcile and rollback without `-base` compare and
  apply `HEAD`, each with the settings of the base of the pull request. The policy stays
  with the plan and is read from the commit that is planned against, which the
  transaction records as its base commit: recover reads the rules from that record, and
  finds the ones that the apply had. A job gives these commands `-base` and the base
  branch, and then all of it is one commit. A clone without that
  branch is an error that says to fetch it, and no command falls back to what is checked
  out (decided on 29 December 2026; [ADR 0014](adr/0014-settings-from-the-base-of-a-pull-request.md)). The workspace of a coordinator that follows from the
  backend is the one thing that is read from the checkout: `TF_WORKSPACE`, else
  `.terraform/environment`, which the engine writes and git does not track. The directory
  is of the job, and a log beside a local state lies in it, too. So every command that
  takes the coordinator from the backend refuses a root module in which the commit that
  is checked out has an entry `.terraform`, as a file, a directory, or a link, before it
  reads the workspace (`config.CheckDataDir`); a plan and an apply refuse such an entry in
  the commits that they stage as well (13.7). A coordinator that is named is used as it
  is, and nothing is asked (decided on 30 December 2026; ADR 0014). Elsewhere such a command compares with what is checked out, and protects in
  a checkout of the base only. Each link of the repository on the way to the file has to
  be the same link in the base. And where another commit than the base is checked out, a
  file that the repository tracks and that names a program is refused as the base has
  it, too: the program can be of the change. That goes for a file that the backend
  names as well, which is compared with the base where the backends are (13.7). A file
  that git does not track is of the job, and nothing is asked of it. The settings name
  further files, and each of those counts as the base has it in the same way where the
  repository has it: the token of `AWS_WEB_IDENTITY_TOKEN_FILE`,
  `AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE`, or `web_identity_token_file`, the certificates
  of `AWS_CA_BUNDLE` or `ca_bundle`, and what the command of a `credential_process` names
  by a path, as its program or as an argument. For these the files with settings are
  read wherever they are, since one that the job wrote can name a file of the
  repository. A value is read as the SDK reads it that tfbraid is built with
  (`tx.settingsAsTheSDK`, a copy of the reader of aws-sdk-go-v2/config v1.34.5, which a
  test compares with the SDK through the profile that it loads): a pair of quotes around
  the value is not part of it, a comment begins at the first ` #` or ` ;`, and an
  indented line goes on with the value above it. The value of the single line counts
  beside it, with and without what can be a comment, since an engine has an SDK of its
  own and no one reading is taken for the right one. A path that is not whole is followed from the two directories that its
  readers run in, the root module for the engine in the directory of the user and the
  working directory for tfbraid, as a path in `AWS_CONFIG_FILE` is. A path with a drive
  that is not whole is an error, since it is in a directory that nobody here knows. A
  command is read for what is written plainly in it, and not for every way to write
  one. That is enough only in a checkout of the base, where nothing is of a change.
  Where the files of the work tree can be of a change, the command of a
  `credential_process` is not compared at all (`tx.commandOutsideOfCheckout`). That is
  where another commit than the base is checked out, and where the base is checked out
  and git says that a file which it tracks differs from the commit, in the work tree or
  in the index, as while a merge is not committed (`tx.anotherCommit`; a file that git
  does not track is of the job and does not count). There are two reasons. A program of
  the repository that is as the base has it can read a file of the change, which is why
  a tracked file with settings that names a program is refused outright. And a command
  that goes through a shell can name a file in ways that no reading of its words
  finds. So the command has to be a program outside of the checkout with plain
  arguments. Three things are asked, in this order. It is refused as one that cannot be
  read if it has a sign that a shell reads in its own way, also between quotes, or an
  open quote; that is first, since a word beside such a sign is not what the shell
  takes for a word, and one way to write a command gets one answer. It is refused if a
  word of it stands for anything in the checkout, a file or a directory, tracked or
  not, also by a link: as it is written, as what follows a `=`, as a part of a list in
  a variable that is set or added to in front of the program, and as a word without a
  directory in the two directories that its readers run in and in the directories of
  `PATH`. And it is refused as one that cannot be read if a word of it is the name of a
  program that takes what it runs from elsewhere, in three kinds with a rule each. A
  shell or an interpreter counts wherever it is a word, also behind a `=`
  (`python3 -m`, `sh -c`). A tool that builds or runs a project (`make`, `go`,
  `terraform`), and a program that runs the command behind it (`env`, `timeout`), count
  as the program and behind a word `--`, and pass as another argument: profiles, roles,
  and sessions have such names, and one list for every word refused
  `aws-vault exec terraform --json`. A word with a colon that is not the one of a
  drive, as an ARN or a URL, is the name of no program. The lists are in the code, and
  are lists: a program that is on none passes, and so does a tool behind a wrapper
  that is on none. What a program outside of the checkout does is not followed. It can
  read its working directory, which for the engine that reads the shared state is the
  root module, and a bare argument can be a name that only the program understands. An
  argument that is a name alone, with no separator of paths and no `=`, and that is not
  the program, is refused where it names a file and not where it names a directory: a
  bare name of a directory is what profiles and environments are called
  (`aws-vault exec prod --json` beside a directory `prod`), and what a program outside
  of the checkout does with its arguments is not followed in any case. That is a limit
  and not a proof: a tool that is on no list, or one that passes as an argument, can
  run a directory by such a name (`-C prod`, `--dir prod`). The words are tried in the
  root module of the work tree and in the directory of tfbraid; the engines of the
  private workspaces run in a copy of a commit elsewhere, where a word that is not a
  whole path names a file of that commit. Nothing of this is asked without a
  repository, where there is no base. And the files with settings are read for the
  three settings alone: one that names a server (`endpoint_url`, a section `services`,
  `ec2_metadata_service_endpoint`, `sso_start_url`), and the caches below `~/.aws`, are
  covered only by the comparison of a tracked file with the base. The refusal is the finding
  `SETTINGS_IN_REPOSITORY`, as for the other files of this check, with the file or the
  directory as its key where a word names one; the words of the command are not in the
  log but for the one that is refused, since an argument can be a secret (decided on 31
  December 2026). What a file names that the backend names is compared, and its command read,
  before the shared state is read, in a root module that the base has
  (`tx.filesOfSettings`). The file itself can be anywhere: the names of all files that the
  arguments of the block name are taken (`discover.NamesOf`), also of one outside of the
  repository that the job wrote, since its settings can name a file of the repository.
  A plan reads the block as the base has it, as the work tree has it, and as init
  recorded it; the check before every command (`tx.CheckSettingsOfAWS`) reads it as the
  work tree has it and as init recorded it, which is what an engine in the work tree
  takes, and a block that cannot be read names nothing there. A named file that is not
  there names nothing: nobody can read it, and one that is written later is written by
  the job. An `endpoint_url` is
  no path: it is part of the file that has it, or of the block of the backend. The
  arguments of a `provider` block are configuration of the commit that is planned, and
  are not settings of the job. These settings say with which account tfbraid reads a
  coordinator in S3 and the engine a state there, and which program gives them the
  credentials. A plan without `-isolate` runs code of the change in any case, so this
  closes nothing for a plan; it is for the apply, whose approval is of a commit and not
  of what is checked out, and for the commands that read the coordinator alone. It is
  asked where the configuration is read, before the coordinator is opened. Without
  `-isolate` only the repository of the work tree counts, with what lies in it: a file
  that a repository around the checkout has is not one that a change alters. A link that leads out of
  the repository and a file of a submodule are refused whatever the base has, since no
  commit of the repository has their content. The settings of other tools are left as
  they were: tfbraid reads none of them without `-isolate`, but those of Google and Azure
  for a coordinator there, which are refused in a repository already (13.6).
- With `-isolate` it is an error if such a file, or one in the repository that a
  variable of the environment names, names a program itself, since what that starts
  can be of the change: settings of AWS and of Google, a kubeconfig, and the
  `credentials_helper` of a CLI configuration. The same goes for the places at home
  where these are found without being told, and for the directory of `az`
  (`AZURE_CONFIG_DIR`, `~/.azure`), of which no file may be tracked: its extensions
  are code. The variables are looked at before the coordinator is opened, because
  tfbraid reads the settings of AWS as well.
  It is a search for words, so a comment counts, and it does not find every way to
  write one. So a file that a variable, the home directory, or the backend leads to has
  to be, if a repository has it, the same as the base has in its place, whatever it says.
  A `~` in a variable is taken in both ways, as the home directory and as a name, since
  its readers differ. A file that a filter of git changes, such as one of git-crypt or
  Git LFS, never is the same, and one that a newer base altered is not either: both
  are refused.
- With `-isolate`, settings of git from a file of the repository are an error
  whatever they say: a `.gitconfig` where the home directory is in the checkout, a
  file that a variable names, or one that other settings include. git names programs
  in many ways. It is asked itself which files it reads, before any other command
  of git runs. A relative path in `HOME`, `XDG_CONFIG_HOME`, `GIT_CONFIG_GLOBAL`, or
  `GIT_CONFIG_SYSTEM` is an error, too: it is another place in each directory that git
  runs in. The clones of the submodules that are checked out are asked in the same
  way, and that of a submodule which only the change has before its files are read.
  A file counts if any repository tracks it, since nothing tells one that a change
  can alter from one of a home directory: a copy outside of it helps there. With and
  without `-isolate`, hooks and the monitor of files
  (`core.fsmonitor`) are off in every git command of tfbraid and of `action/run.sh`.
- The action starts git, curl, gh, and go before there is a tfbraid that can look. So
  with `isolate`, its first step refuses a `HOME`, or a variable that names the
  settings of one of them, that leads into the workspace, whether or not git tracks
  what is there. The install takes no settings of git, and `run.sh` has tfbraid look
  (`tfbraid check-settings`, a command for this alone, and then `tfbraid check-directory`)
  before its first git command.
- The best way is to have no file of the change on disk: `plan -head <commit>` reads
  the change from git, and the work tree can be the base commit, initialized there.
  That was tried with Terraform 1.6.6 and OpenTofu 1.13.11.

Left: settings outside of the repository that name a program in it by a path; a
program of a version manager, which the name of the engine can lead to, and which
reads files of the directory (name the engine itself with `-engine`); `TF_ENCRYPTION`
of the job with a program of the repository; files that `conn_str` of the backend `pg`
names; a program that the backend block itself starts, as `exec` of kubernetes does, if
it loads files that no argument names; and the `init` of the job, if it runs on files of
the change.

What this does not do. *It does not make a plan true*: code that runs beside the
engine as the same user can write into the plan file, and the report is then of
another plan. That was tried, and it works with `-isolate` as without. What an
approval rests on is therefore the same as before. It does not protect what the
engine is given: the private state, and the credentials of the cloud. Where one
role reads the state, the coordinator, and the resources, the code of the change
has all three. It does not cut the network: services of the machine that listen
on it or on an abstract socket, the metadata service of a cloud, and any place
to send data to are within reach. It is as good as the kernel. And it covers
nothing that a job runs beside tfbraid, its own `init` included.

**Other credentials for the engine.** With `-isolate-credentials` as well, the
engine gets credentials of AWS of its own, and none of the job. Tried with
Terraform 1.6.6 and OpenTofu 1.13.11: the init of the S3 backend, `state pull`,
and the coordinator need the credentials of the job, which are those of tfbraid.
`init`, `plan`, and `show` in a private workspace, whose backend is a local one,
need no right on the bucket. So the two sets part where the isolation does.

What this does not do comes first. *The state of this root module stays
readable*, since the engine is given it. *It does not help against someone who can
change the workflow*, who can take the role of tfbraid itself; for that the trust
of the role has to exclude a workflow that a pull request can change. *It is for
AWS alone*: `GOOGLE_*`, `ARM_*`, and `TF_HTTP_*` are given as before. So with a
coordinator in GCS or Azure Blob Storage the option is an error, before anything runs: the code of the
change could read the coordinator with the credentials of the job. With one in Azure, `-isolate` is also an
error together with the login of `az`, which would run outside. *It does not
cut the network*: a metadata service, or a role of the engine that may take on the
other role, leads back to the first set. *And it is worth nothing without
`-isolate`*: the code read the first set from the environment of the process that
started the engine. That is why it is an error there.

What it keeps from the code of a change is the coordinator, which has the key of the
digests and the transactions of others, and whatever else the bucket has.

- *The interface* is one option and three variables,
  `TFBRAID_ISOLATED_AWS_ACCESS_KEY_ID`, `..._SECRET_ACCESS_KEY`, and
  `..._SESSION_TOKEN`. The plain `AWS_*` stay those of tfbraid, because the
  init of the job needs them before. The option is there so that a variable that is
  misspelled, or empty after a step that failed, is an error and not a plan with
  one set. The variables without the option are an error for the same reason.
  There is no field for it in `.tfbraid/config.yaml`: who can leave out the option
  can leave out tfbraid.
- *The keys of a session, and nothing that leads to keys.* The session token is
  required. A token of web identity is never passed on: whoever has it can ask for
  every role that trusts its subject, which in one job is both.
- *A list of what is allowed.* Of the `AWS_*` of the job the engine gets the
  region, the endpoints, the CA bundle, and switches for retries and the metadata
  service. Everything else is withheld, and so is a variable that AWS invents
  later. `ACTIONS_ID_TOKEN_REQUEST_*` is withheld as before. `-isolate-env` with a
  withheld name is an error, and so is a variable that is given and has the secret
  key or the session token of the job in its value.
- *Files.* What a withheld variable names whose own name says that it leads to
  credentials or settings (`..._FILE`, `AWS_LOGIN_CACHE_DIRECTORY`), and `~/.aws`, may not be in or around
  anything that the engine sees: a path of `-isolate-file`, the plugin cache, the
  CLI configuration, an input, the system. Links are resolved on both sides. A
  copy of such a file, and a file that is named only inside the configuration of
  AWS, are not found.
- *It is tried, before an engine runs.* tfbraid asks with the credentials of the
  engine for `registry.json` and `digest-key.json` of an S3 coordinator, and for
  the object of the state as `init` recorded its place, or without a record as the backend
  block of the base commit has it written out. It goes on only after a 403 with the code
  `AccessDenied`. If the object is there, or the answer is 404, which S3 gives only to
  who may list the bucket, the command ends with an error: so before anything was
  recorded, a role that may list the whole bucket is refused, too. It ends as well where
  the store does not take the credentials themselves, which is a 403 with another code,
  and on every other answer. This finds one role used twice, whose keys differ, and a
  second role with too many rights.
- *A root module that the base does not have* is an error. The change alone says then
  which state tfbraid reads with its own credentials and gives to the code of the
  change, and it can name that of another root module.
- *What is not tried* is in the log, in one line: a coordinator that is a file, which
  the engine does not see, and a state whose place is not known, as with `endpoints` in
  the block, `AWS_S3_ENDPOINT` in the environment, or another backend. A profile that
  names another server for the backend is not noticed. Whether the credentials may write
  is not tried either, because that would take a write.

*Why it stops at a plan.* It was tried for an apply with a prototype, and is
not built. Its gain there is small: an apply runs a commit that was approved,
and where one role may write the state, the coordinator, and the resources, the
code has that role inside the namespaces as well. What would be closed is second
to it: the token requests and later steps of the job, and processes left behind.
Its cost falls at the worst place: a provisioner that needs a file nobody named,
such as the configuration of kubectl, fails after its resource was created, and
the apply that is whole today ends PARTIAL. In a plan the same costs a second
run. And what a provisioner leaves running on purpose, such as a tunnel, which
an apply leaves alone (13.6), would end with the engine. `rollback` is an apply,
with the same answer. `recover` is needed when something is broken already, and
gets no new way to fail. `reconcile` runs what is merged, so there is little to
gain, and with `-apply` it is an apply.

Crash recovery is not what speaks against it. tfbraid was killed at random
moments of 100 applies, half of them isolated, with Terraform 1.6.6 and
OpenTofu 1.13.11, 54 times before the last object was made: after `recover`
every object that had been made was in the
state or named as in doubt, either way. The limits of that: as root, with the
provider of the tests, whose creations take no time, and on one machine. Whoever
takes it up needs another guard than that of 13.6, because a process in a new PID
namespace cannot join the group of the guard, and the apply does not start. In
the prototype the engine leads a group of its own, as PID 1, and tfbraid writes
its process ID to the guard before it sends the engine what to run. If tfbraid
dies before that, the pipe closes and no engine starts; if later, the guard
kills PID 1, and the kernel everything else in the namespace.

*The GitHub Action* has inputs for it, for `plan` alone (13.11). It adds nothing to
what is above and takes nothing away: where the machine does not allow it the step
fails, and the setting that Ubuntu 24.04 and later need stays a step of the workflow, because
it opens something for every program of the machine. The action names that setting
in its error and never changes it.

Another user in place of namespaces needs root, leaves processes behind, cannot
use a cache together with the job, and an engine that belongs to someone else
lives on when tfbraid is killed. A container needs an image and a runtime.

### 13.11 Interface

| Command | Effect |
|---|---|
| `tfbraid plan` | Steps 1–3. Reserves nothing; forecasts conflicts |
| `tfbraid apply [--wait 15m]` | Steps 4–6. It never merges (13.2, "When to apply") |
| `tfbraid land <tx>` | Settle outputs and release, after a merge |
| `tfbraid rollback <tx>` | 13.8 |
| `tfbraid recover <tx>` | Resolve QUARANTINED |
| `tfbraid reconcile [-apply]` | Compare configuration, state, and reality; repair the state; with `-apply`, apply the base branch where it differs (13.9) |
| `tfbraid status` | Active reservations and queue; with `-actor` or `-pr`, the transactions of an actor or a pull request, ended ones included |
| `tfbraid show <tx>` | Everything that the coordinator has about one transaction, or with `-pr` about each one of a pull request |
| `tfbraid export` | The rates of 13.9, as JSON or for Prometheus |
| `tfbraid mode [aggressive -actor human:<name> -reason <why>]` | Whether strict mode is on, its last switches, and the numbers that the next one is decided by; or switch it off, for a person (13.9) |

`tfbraid plan` plans the commit `-head` merged into `-base`, in the root module
`-dir`, which must be initialized because the state is read through its backend.
`-coordinator` is `s3://bucket/prefix`, `gcs://bucket/prefix`, `azblob://account/container/prefix`, `postgres://host:port/database/schema`, or `sqlite:path`. If none is given and
none follows from the backend (see below), the report has no forecast and no
transaction, and a line on standard error says why. A value that has none of these forms is an
error that names the setting and does not repeat the value, not in the log either: it can be a connection
string, or an address with a signature. A plan reserves nothing.
The one thing that it may write to the coordinator is the digest key; it makes
a SQLite log to hold it if there is none, and never migrates one; in
Postgres it makes the tables if the schema has none and its role owns the schema (13.6,
"Commands that only read").
`-json` prints the report, and `-markdown file` writes the pull request comment.
`-base`, in every command that has it, takes the base branch as the clone has
it, `origin/main`, or by its bare name, `main`, which is the branch of
`origin` where the clone has nothing else of that name; a name that is not clear
is refused, with the finding `BASE_NOT_CLEAR` where the command plans or is
`reconcile` ("Refusals before a plan", below), and one that is no commit is an
error that says where it was looked
for (13.7, "Which commit a name stands for"). The action fetches a base of the form
`origin/main`, and its `command: land` takes no bare name (13.7).
Inputs that git does not track, such as an ignored `terraform.tfvars`, are named
with `-input path`, which may be repeated; the path is a file or directory of
the root module (13.7). Values can also come through the environment. `inputs`
in `.tfbraid/config.yaml` lists the paths that every plan needs.
`-isolate` runs the engines of the private workspaces apart from the job
(13.10); `-isolate-env name` and `-isolate-file path`, which may be repeated, add
what such an engine is given. Where it cannot be done the command ends with exit
code 1 before anything is run. `-isolate-credentials` gives them credentials of AWS
of their own, from three variables, and ends with exit code 1 before an engine
runs if the store does not refuse these a coordinator in S3, or the state where its
place is known. What was not tried is in the log (13.10).

`-accept-loss address`, which may be repeated, goes on where an object was not found
and may be where its provider looked before (13.1, "An object that is not found").

`tfbraid apply` takes the same options but for `-isolate` and those that go with it, and
`-digest` with the digest that was
approved or `-auto-approve`, `-wait`, `-actor kind:name`, and `-tx` to continue a
PARTIAL transaction; without `-tx`, the PARTIAL transaction of the same `-pr` is
continued. Without `-digest` and `-auto-approve` it plans and ends `blocked`, with
exit code 3 and `PLAN_CHANGED`, as a rollback and a repair do (13.2, "No approval
yet"). `-digest` and `-auto-approve` together are an error, here, for `rollback`, and
for `reconcile -apply`. With `-digest`, `-head` is the commit that was approved, by its
full ID (13.2): the report of a plan has it as `head_sha`, with the whole
apply as `apply_command`, and the comment shows both. Any other head, also
one that has the form of an ID and that git resolves to another object, is
answered with `PLAN_CHANGED` before the configuration of the base commit is
read, the coordinator is opened, or anything is planned: the result is
`blocked`, exit code 3, and the report has no transaction and no `head_sha`.
It is a finding and no error of usage, so that an agent gets a code and a
next action, `reapprove`: take commit and digest from the plan that was
approved. The GitHub Action has no check of its own for this: with `digest` it
passes its input `head` on as it is, also where that is empty, and never puts
the head of the event or what is checked out in its place. Every `tfbraid` that
answers `check-directory`, which the script asks first, has this refusal, so no
binary that the step can run lacks it. `-keep-state directory` names where the state of the transaction is
kept if the backend refuses it (13.7); without it and without `keep_state` in
the file, nothing is kept. `tfbraid land` takes a transaction or `-pr`, and runs in the root
module at the base branch after the merge. It records the commit that is
checked out as the one that has the change, or the one that `-base` names.
It refuses a PARTIAL transaction without `-unfinished`, and one whose change
is certainly not in the base branch without `-unmerged`; `-skip-outputs` makes
it release without settling the outputs (13.7, "Landing"). `-actor kind:name` says who lands, as for an
apply and for recover, and the journal keeps it where an attempt wrote one (13.3). Run again for a transaction that has landed, it corrects
that record and does nothing else, and writes nothing to the journal. `tfbraid recover <tx>` brings the
state up to date for a QUARANTINED transaction (13.7); without `-input` it uses
the inputs that the transaction recorded, `-base` names the base branch where the
state was moved to another backend since (13.7), `-show` only reports what the journal knows, and
`-release` ends the transaction once a person has made sure that the state
matches reality. `tfbraid recover -forget-base`, without a transaction and
with none of `-show`, `-release`, `-state`, and `-base`, recovers nothing: it removes every commit that a
landing recorded (13.1), for a person, when `STALE_BASE` cannot be mended
otherwise. Its report is `ok` with `STALE_BASE` as a note that lists the
transactions. `-state file` takes what the transaction wrote from the state
that its apply kept (13.7), and goes with neither of the two. `apply -lease` sets how long a process may
be silent before it counts as lost.

Every option that takes a time is read by one parser: `-since` of `status`
and `export`, `-wait` of `apply` and `rollback`, and `-lease` of `apply`. It
takes what a duration of Go has and days before it, as in `15m`, `72h`,
`28d`, or `1d12h`, and nothing below zero. `-wait 0` is not to queue; a
window and a lease have to be more than nothing. With any `-wait`, nothing
is waited for where a transaction in the way is QUARANTINED (13.2,
"Leases").

`tfbraid rollback <tx>` (13.8) runs in the initialized root module, whose
repository must have the commits of the transaction. `-base` is the base
branch as it is now, by default `HEAD`: run it in a checkout of the base
branch. It takes `-dir`, `-engine`, `-coordinator`, `-input`, `-actor`,
`-wait`, `-keep-state`, `-allow-untested-engine`, `-json`, and `-markdown` like an apply, `-digest` or `-auto-approve`
for the plan of the rollback, and `-accept-loss address`, once for each lossy
write that may be undone. It has no `-head` and no `-pr`: the change is the
transaction. So it has no commit that a digest would have to be given with:
what it plans follows from the base branch and from the commits that the
transaction recorded (13.2).

`tfbraid reconcile` (13.9) runs in the initialized root module and compares the
commit `-base`, by default `HEAD`: run it in a checkout of the base branch. It
takes `-dir`, `-engine`, `-coordinator`, `-input` like a plan, `-json`,
`-markdown`, and `-dry-run`, which only reports. It needs the right to write
the state and the coordinator, and read access to the resources; a dry run
only reads the coordinator, and unlike a plan does not even create the digest
key (13.6). `-apply` applies the base branch where a resource is not as it wants it, and takes `-digest` or `-auto-approve`,
`-actor`, `-keep-state`, and `-allow-untested-engine` like an apply, but no `-wait`; it needs the right to
change resources, and excludes `-dry-run`. That it has no `-wait` is decided (29 December 2026): a repair
that another transaction is in the way of ends `blocked`, and the schedule that runs reconcile runs it
again (13.9). A queue would keep a place for a plan that the next run makes anew anyway. `-digest`, `-auto-approve`, and `-keep-state`
without `-apply` are an error.

`tfbraid export` prints the rates of 13.9 with the numbers behind them to
standard output. `-format` is `json`, the default, which follows
[spec/export.schema.json](spec/export.schema.json)
([example](spec/examples/export.json)), or `prometheus`, the text exposition
format 0.0.4. `-since` is the window up to now, such as `28d`, the default, or
`72h`; Go has no unit for days, so `d` is added to what its durations know, for every
option that takes a time. It
finds the coordinator as `status` does, with `-coordinator` and `-dir`, only
reads it, and needs no engine. For a place without a log it prints no numbers
and ends with 1 (13.6, "Commands that only read"). It is no report, so it has no
`-markdown`, and its exit code is 0 or 1. `-json` is taken as another word for
`-format json`, because every command with a report has it: it changes
nothing, and together with `-format prometheus` it is an error.
- The JSON has the window, the three rates, and for each kind of transaction
  its rates, the attempts by outcome and by kind of actor, and how long
  attempts waited, planned, and applied: count, sum, median, and 95th
  percentile (the smallest duration that at least 95% are not above). Waits
  are over the attempts that waited, applies over those that started the
  engine. `reconcile` has the differences from outside of 13.9: `runs`, with
  the time and the number of each verification of the window, the oldest
  first, and `outside`, their sum. Each kind has `whole_state`, the share of
  its attempts whose transaction holds the whole state (13.9).
- For Prometheus every metric is a gauge with the prefix `tfbraid_`, in seconds
  or as a ratio, with the label `kind`: a window moves, so no number only
  grows. A rate or a percentile of nothing has no sample. No server runs in
  tfbraid: a file for the textfile collector or a push is up to the user.
  `tfbraid_reconcile_runs` and `tfbraid_reconcile_differences_outside` have no
  label and are the number of verifications of the window and the sum of their
  differences from outside; the single runs are in the JSON only.
- The sizes of footprints are in the attempts and not in the export. For
  Prometheus the share that holds the whole state is
  `tfbraid_whole_state_ratio`, and its numerator `tfbraid_attempts_whole_state`.

**Where the script of the action refuses** (`action/run.sh`), before the command
of tfbraid ran, the step fails with exit code 1 and leaves what a command that
failed leaves, for a job or an agent that reads them: the outputs `result`
(`error`) and `exit-code`, the step summary, and for every command with a report
of [spec/report.schema.json](spec/report.schema.json) that report and its
Markdown, as the outputs `report` and `comment-file`. The report has
`schema_version`, `command`, `result`, `generated_at`, and `error`, the text of
the script, and nothing that a change, a remote, or an engine chose. It has no
finding: a finding has a code of the schema, and no code stands for a mistake of
the workflow or of the machine, so an agent that has to tell one from another
has only the text. For `export`, whose report has another schema, and for a
`command` that is none, there is no file and the two outputs of files are empty.
The script writes no comment on the pull request for it. The refusals of the
inputs before anything is installed (`action/inputs.sh`) leave the line of the
log only.

The action has `command: export`: the output `report` is the JSON of the last
28 days, and the step summary has the three rates. It writes no comment, since
the numbers are about no pull request.

`tfbraid show <tx>` prints everything that the coordinator has about one
transaction, for whoever wants to know afterwards what happened (13.10). With
`-pr owner/repo#n` in place of the ID it prints every transaction of that
pull request that the coordinator knows, in the registry, in the history
(13.2, "Forgetting"), or waiting in the queue, the newest first by the time it
was created. A run that was blocked or refused before it reserved left no pull
request (13.3, "Attempts") and is not among them. It finds
the coordinator as `status` does, with `-coordinator` and `-dir`, and opens it
with the same call as `status` (13.6, "Commands that only read"). It reads,
changes nothing, and needs neither an engine nor git. It is no report: it has
no result, no findings, and no `-markdown`, and its exit code is 0 or 1.
- **What it prints**, for a transaction:
  - *The transaction*: kind, status, actor, pull request, base and head
    commit, the transaction that it rolls back, plan digest, engine, lineage
    and serial of the state, the positions of the log (snapshot, commit,
    release), epoch, when it was created and when its status changed last, and
    the keys of its footprint with their modes, changed paths, and reasons.
    `source` says where that comes from: `registry`, or `history` if the
    registry has forgotten the transaction. From the registry there are also
    the lease, the paths of the inputs outside git, the commit that the
    landing recorded, and whether an earlier attempt may have changed
    something; the history is not read with these (13.6): SQLite does not keep
    them, and object storage has them in `tx/<id>/record.json`.
  - *The journal* in its order (13.3): every event with its number in the
    store, time, type, address, action, and the key and the value of the ID,
    as they are stored, but for the IDs of objects (below). No type is
    special otherwise: `journal_begun`,
    `journal_complete`, `write_planned`, `journal_settled`, `state_base`,
    `state_kept`, and a type that this version does not know, as a newer one
    may write it, are printed like the events of an action. For `approval_checked` the value is printed as it is
    and once more decoded: digest or `-auto-approve`, attempt, base, head,
    tree, plan digest, and the keyed digest of what init fetched. It is decoded
    only if every one of these is there in its form (`fetched` may be absent);
    any other value is printed as it is and not decoded.
  - *The writes* (13.3), those that were recorded last, by address: action, outcome, rollback class, changed
    paths, and the digests before and after as they are stored. They are
    keyed digests and stand for no value that could be read from them.
  - *The attempts* (13.3) that name the ID, in the order in which they ended,
    and *the verifications* of reconcile (13.9) for which the transaction was at
    fault, by position. Their counts are of the whole run.
  - *The ticket* of a run that waits in the queue under the ID.
- **IDs of objects** are withheld unless `-object-ids` is given, because an ID
  can itself be a secret value.
  - In the journal the value of the ID is printed only for the types whose
    value tfbraid made: `journal_begun`, `journal_complete`, and
    `journal_settled` (an epoch or a count), `approval_checked`, `recover_run`,
    `release_run`, `land_run`, and `accept_loss` (who ran the command), and the keyed
    digests of `write_planned`, `state_base`, and `state_kept`. For every other
    type, those of the engine and any that this version does not know, the
    value is left out: in JSON `id_value` is absent and `id_withheld` is true,
    in text it is the word `(withheld)` without quotes.
  - A key on a real object is written as a report writes it (13.5, "Keys that
    people see"), so that a record can be matched with a report; where it is
    not written as stored, the claim has `id_withheld`. The policy is read
    from the commit that `.tfbraid/config.yaml` is read from: `HEAD`, or the
    base of the pull request in a job for one ("Which commit", below). Where
    it cannot be read, the built-in rules alone are used, and the digest key
    is read and never made.
  - Addresses are printed with their instance keys, also where a change made a
    key from a value: the reports print them too. `recover` puts no import ID
    in the journal.
- **What is missing, or is not as it looks,** is said in `notes`, each with a
  code and a sentence that names nothing of a change:
  - `FORGOTTEN`: the registry no longer has the transaction, which it forgets
    a day after it ended (13.2). The last record of the history is shown with
    what is left of the journal and the writes. A transaction that is in the
    history and was not in the registry at the first read is looked up in the
    registry again, so that one reserved in between does not pass for one that
    was forgotten.
  - `NO_RECORD`: neither the registry nor the history has a record, although
    there was a transaction: events, writes, or verifications are under the ID,
    or a run that names it ended `committed`, `partial`, or `needs_attention`.
    Somebody removed it, as a lifecycle rule on `tx/` does. In object storage
    the writes are not shown then: the record says at which epoch the
    transaction ended, and with that which list of writes counts (13.6).
  - `NEVER_RESERVED`: only runs name the ID, and none of those listed applied
    anything. A run that is blocked or refused reports the ID that its
    transaction would have had, and the registry never knew it (13.3,
    "Attempts"). The note speaks of the records that are there.
  - `WAITING`: a ticket whose time is not over, and no transaction in the
    registry. `TICKET_EXPIRED`: a ticket whose time is over.
  - `LEASE_OVER`: the lease has run out. The status is printed as it is stored,
    and the note says what the next reservation makes of it (13.2, "Leases"):
    a first RESERVED one is ABORTED and free, a retry is PARTIAL again and keeps
    its footprint, one that had begun is QUARANTINED.
  - `INCOMPLETE`: a transaction of a status other than RESERVED and ABORTED
    stores its writes and opens its journal before it is APPLYING, so one of the
    two that is not there is said; for a repair only if it has the other,
    because a repair of reconcile that reads resources again has neither. Also
    numbers that the journal leaves out.
  - `UNREADABLE`: a stored record does not decode, or has a negative count or a
    digest that is not keyed, and is not shown. One torn object of another run
    must not hide everything, so a list is read without it; standard error
    names it. `export` and every command that decides something still fail.
  - `INVALID_UTF8`: a text has bytes that are no UTF-8.
- **Found or not.** The exit code is 0 if there is anything under the ID: a
  transaction in the registry or the history, a ticket, an event, a write, an
  attempt, or a verification. It is 1, with one message on standard error and
  nothing on standard output, if there is nothing, which is also the answer of
  a coordinator that has no log yet; if no transaction of the pull request is
  known; and for any error. An ID is compared as it is given.
- **`-json`** writes every character that is not printable as a `\u` escape,
  and prints one object that follows
  [spec/transaction.schema.json](spec/transaction.schema.json)
  ([example](spec/examples/transaction.json)): `schema_version` and
  `transactions`, which has one record for an ID and one for each transaction
  of a pull request. The schema is its own and has version 1; it is not the
  schema of a report.
- **Without `-json`** it prints text for a person with the same content. The
  parts of a record follow each other as they came to be: the reservation,
  the journal by its numbers, the writes with how they ended, the attempts,
  and the verifications. The events are not sorted by their times among the
  other parts: the times are of the clocks of different machines, and the
  order of a journal is its numbers.
- **Names.** The coordinator holds no attribute as such (13.3). It holds what
  a change chose or made: addresses with their instance keys, keys on real
  objects (13.5), paths of attributes and of inputs, the pull request, and the
  name of the actor. They are printed, as part of the record. In the text every
  line is written by the code that writes the log (`internal/logline`, 13.10):
  a name is in quotes as Go quotes a string, a line break, a control character,
  an escape sequence of a terminal, and a separator or a control of direction
  of Unicode is written as its escape, and so no name ends its line or begins
  one that looks like a line of the command. A record that cannot be written,
  as to a full disk, is exit code 1.
- **Cost.** There is no index by transaction for attempts and verifications,
  so both lists are read whole, in object storage one object each; `-pr` reads
  the history, which in object storage lists every object under `tx/` as long
  as the index of 13.6 is not complete or may not be read. That is
  fine for a command that a person runs now and then, and is not for a
  schedule.
- **Not there.** What the engine printed, which is in the log of the job and
  nowhere else (13.10). The list of the transactions of one actor is
  `status -actor`, below.

`tfbraid status -actor kind:name` and `status -pr owner/repo#n` list the
transactions of one actor or of one pull request, or with both those that are
both, ended ones included. It is an option of `status` and not of the others:
`status` is the list of transactions already, with the report and its comment;
`show` is the whole record of each, which is what to ask for after the list;
and `export` holds counts only and no name, which a list would end.
- **What is listed.** Every transaction of the query that holds its footprint,
  however old, and those that hold nothing whose status changed since `-since`,
  28 days by default, up to now; the runs that wait in the queue, for `-pr`.
  The report says in `query` what was asked, the time included, and the text
  says it in its first line. A time is asked for because the history of object
  storage is read through its index since a time, and reading it all lists
  everything (13.6). Each transaction has its ID, kind, status, pull request,
  actor, head commit, when it was created and when its status changed last, and
  no address. The newest first, by creation.
- **Who is found.** An actor is compared as `kind:name`, exactly. The roles
  say how: `started` for the actor of the transaction, which is that of its
  last reservation; `ran_recover` and `ran_release` from the events of 13.3.
  These two say which command was run, not that it took the transaction over or
  released it: that is in the status and the epoch.
  The journal is read for those only for a transaction that recover can have
  touched: one of an epoch above 1, or one that was never committed. An earlier
  attempt of a retried transaction has no actor on record (13.3, "Attempts",
  holds the kind only), and neither has a run that waits or was refused before
  it reserved. Who ran `land` is in the journal, as `land_run`, where an
  attempt wrote one (13.3), and is not listed: `show` of the transaction has
  the event. A recover that lost its swap to the very
  process it meant to take over, which then committed at epoch 1, is on record
  in the journal and is not listed: nothing but the journal tells such a
  transaction from any other that was committed, and reading every journal is
  what the rule above avoids. `show` of the transaction has the event. A rollback is a transaction of its own
  and is found under who asked for it.
- **No proof of identity.** An actor is what the job said with `-actor`, or
  what its environment names (`GITHUB_ACTOR`, `USER`): a person, `human:` and the
  name, but for a login of GitHub that ends in `[bot]`, which is `agent:` and the
  login. The binary and the action make this default alike, and `mode aggressive`,
  which only a person runs, has none for a bot. On a runner of GitHub Actions
  without a login the name is `unknown`, and not who is logged in there (decided on
  29 December 2026). The script of the action keeps the rule and passes `-actor`
  always: the tfbraid of a job can be older than the default of the binary, and
  would record a bot as a person. So the rule is written twice, and a test holds
  the two against each other (decided on 30 December 2026). Whoever can write the
  coordinator can write any name. What says more is the approval: the event
  `approval_checked` names the commit and the digest that were approved, which
  can be held against the reviews of the pull request (13.10).
- **A journal that does not decode** leaves the rest of the list: the roles that
  can be told are given, `query.incomplete` is true, and standard error names
  it. A store that cannot be reached is an error. `-actor` or `-pr` given with
  an empty value is refused, and not answered with everybody's list.
- **A SQLite log of schema 2** has no action of an event, which came with
  schema 3, so `status -actor` ends with an error there where a transaction
  that it has to list was never committed: its journal is read for the roles.
- **It only reads**, as `status` does, so the role that plans is enough. A
  record of the history that cannot be read is left out, `query.incomplete` is
  true, and standard error names it.
- **Names** are data fields. No finding and no message of tfbraid has them,
  and in the text every character that is not printable is written as its
  escape.

Exit codes: 0 ok, 1 error, 3 blocked (nothing was applied; the next actions of the
report say whether to run it again, to wait, or to do something else), 4 needs attention
(PARTIAL, QUARANTINED, or a difference that `reconcile` found and does not
repair, or a run of `reconcile` that switched strict mode on), 5 unsupported.
`reconcile -apply` is blocked while its repair waits
for an approval or for another transaction. 2 is unused because Terraform gives it another meaning.
A report that cannot be written as JSON is an error: `-json` then prints an
error report that says so, with the transaction and nothing else of the
report, the log has the reason, and the exit code is 1, whatever the result
was. The same exit code answers a report that standard output does not take.
A rollback that is refused is blocked where something can be done first
(DEPENDENT_TX, a lossy write that is not accepted, MERGE_CONFLICT, a plan that
is not approved), and unsupported where nothing can (an irreversible write, a
transaction without a record of its writes).

`STALE_BASE` is the answer of every command that plans (`plan`, `apply`,
`rollback`), and of `reconcile`, to a base commit that lacks what a
transaction recorded when it landed (13.1, "Snapshot order"). It is `blocked`,
exit code 3. The finding lists those transactions in `conflicts_with`, and its
next action says which case it is. `fetch`: the base may only be behind, and
the command is safe to run again once the base branch of the clone is up to
date, with the command that the action carries if `-base` named a
remote-tracking branch. `ask_human`: the base commit and the recorded commit
have gone apart, and a person has to find out why; the command that the
action carries, `tfbraid recover -forget-base`, is the last way out and not
for an agent to run by itself. The same code with `blocking` false is the
note of that command.

`MERGED_NOT_APPLIED` is the answer of `plan` and `apply` to a head commit
that the base branch has already, as after the merge of its pull request,
when no transaction of the pull request is a record that this head was
applied and the plan of the base branch changes resources: the state does
not have them as the base branch says (13.1, "A head that the base has
already"). The finding lists their addresses. From `apply` it is `blocked`,
exit code 3, with or without `-digest`, and nothing was reserved or applied.
From `plan` it is a note and the result is `ok`. The next action says which
case it is. `apply_base`, with the command `tfbraid reconcile -apply`, which
runs in a checkout of the base branch: nothing that the change must wait for
holds the resources. `wait`, with a transaction in `after_tx` and in
`conflicts_with`: a transaction of the pull request holds them and has not
committed; run the command again when it has. `recover`, with its command:
that transaction is QUARANTINED. Approving a new digest or applying the pull
request again does not help in any of them, so the code is not
`PLAN_CHANGED`.

`NOT_MERGED` is the answer of `land` to a transaction whose change the base
branch does not have (13.7, "The merge"). It is `blocked`, exit code 3, and
nothing was landed. The next actions are `fetch`, if the merge is only not in
this checkout, and `ask_human`, or `retry` where the checkout is certainly
older than what was applied; for a rollback, `repair_config` with the push
of the commit that the base branch needs stands in place of the second. With
`blocking` false it is the note of a landing that went on without proof of
the merge: the clone could not tell, `-unmerged` was given, or the base branch
contains the commit and never had its change in that form. With `-checked`
it is also the note of the landing of a rollback that applied the base
branch as it was, where nothing says whether the base branch got the change
that it undid since (13.7). `NOT_SETTLED` from
`land` is a note, too: the outputs were left, because another commit than the
recorded one is checked out, or because a file of Git LFS is only a pointer in
the work tree; `reconcile` has that second note, too. `land` also has
`PARTIAL_APPLY`, blocking for a PARTIAL transaction, and as a note with
`-unfinished`. A report can have both, so that one run says all that is in the
way. A landing by pull request that is done beside a QUARANTINED transaction
of the pull request has `IN_DOUBT` for that one and the result
`needs_attention` (13.2, "Leases").

A conflict with a COMMITTED transaction of the same pull request has the next
action `ask_human` in place of `wait`. An earlier commit of the pull request
was applied, and its transaction ends with the merge that this apply is to
come before. Only a PARTIAL transaction is continued. The message has the two
ways out: `land -unmerged` for the earlier transaction and this apply right
after it, which leaves the resources unprotected in between, and what only the
earlier commit had unmanaged by any transaction; or a rollback of it first,
with the loss that its plan shows. tfbraid takes neither by itself.

Every finding that blocks has a next action. `UNSUPPORTED` has `ask_human`,
whatever is not supported: a file or a name in the commit, a backend that the
change touches, a pointer of Git LFS, an engine that tfbraid was not tested
with, a state of another format. A person changes the repository, the job,
or a setting, and the message says which; no program goes on by itself. A
test reads the code for a finding that blocks and is made without one. What
that test cannot see is caught where a report leaves a command: a finding
that blocks and has no next action there gets `ask_human`, and the log says
that this is an error of tfbraid. The tests fail if that ever happens in
them.

**Refusals before a plan.** Two refusals that end a command before it plans
are findings in `plan`, `apply`, `rollback`, and `reconcile`: the result is
`blocked`, exit code 3, and the next action is `ask_human`
(examples: [settings](spec/examples/settings-in-repository.json),
[a base](spec/examples/base-not-clear.json)). Until v0.6.0 each was an error
with exit code 1, with no code and no next action, so a program could not tell
what to do (decided on 29 December 2026).

- `SETTINGS_IN_REPOSITORY`: a file with settings of AWS or of the backend, or
  a file that such settings name, is of the repository, and a change can say
  what is in it (13.10). Either the base does not have it as it is in the
  checkout, or it names a program and another commit than the base is checked
  out. The same code answers for the command of a `credential_process`, in a
  file with settings of AWS anywhere, that names something in the checkout or
  cannot be read for the files that it runs while another commit than the
  base is checked out; a command that cannot be read has no key. The key is the file, where the repository of the work tree has it, and
  the log names what leads to it. A person runs the command in a checkout of
  the base, or has the job write such settings outside of the repository.
- `SETTINGS_IN_REPOSITORY` also answers for the credentials of the
  coordinators in Google Cloud Storage, Azure Blob Storage, and Postgres: the
  file of `GOOGLE_APPLICATION_CREDENTIALS` or of the login of `gcloud`, the
  token file of `AZURE_FEDERATED_TOKEN_FILE`, `az` and the directory with its
  settings, and the files for Postgres (13.6). One code serves every store, so
  that a program has one thing to look for; the message says which kind of file
  it is, and what is refused is what was refused before. The key is the file,
  the directory, or the link that the repository of the work tree has; for one
  of another repository there is no key, and the log names it. The other
  refusals of these files, as a passfile that others can read or a service that
  names a file, are of what the file is and not of who can change it, and stay
  errors. Until v0.7.0 each of these was an error with exit code 1.
- `BASE_NOT_CLEAR`: the name that was given for the base can stand for more
  than one commit, or only a ref has it that is not the one that the name is
  for (13.7, "Which commit a name stands for"). Which commit is meant decides
  what is trusted, so no program chooses one: a person names the base in full.
  The log says what the name can be.

Nothing was planned or applied in either case, and nothing was reserved: the
coordinator has no transaction of the run. It can have been opened by then,
where the file is one that the backend names, so a coordinator in a file that
was not there can have been made. The other commands end with the error as before: `status`,
`show`, `export`, and `mode` have no base of a change, and `land` and
`recover` were not part of the decision. What `plan -isolate` refuses of
settings is a refusal of the isolation, and an error. So are a path with a
drive that is not whole, settings that cannot be read, and a name that is no
commit.

**When to try again.** A next action can have `not_before`: the time before
which it is not worth trying, in RFC 3339, in UTC, to the second. The reader
of a `wait` otherwise has nothing to go by and runs the command again at
once, which costs a run and tells nothing new.
- *Only a time that the coordinator has on record.* tfbraid does not estimate
  how long an apply or a review takes, and makes no backoff of its own. Where
  the registry has no time that ends the wait, the action has no
  `not_before`, and that is the rule: most waits are for a landing, which
  follows a merge, and nobody knows when people merge.
- *On `wait`*: every transaction in `after_tx` is RESERVED and has changed
  nothing yet, or stands in the queue (WAITING in `conflicts_with`). One that
  has stopped gives up what it holds when its lease ends, or loses its place
  when its ticket does (13.2, "Leases" and "Fairness"), and the time is the
  end of the last of them. So it is the time from which a holder that has
  stopped is out of the way. It is not the time at which the way is free: a
  holder that goes on renews its lease, applies, and is then in the way until
  it has landed. The report of the next run says so, and has no time. Before
  the time, the command is refused again unless a transaction gave up by
  itself.
- *No time on a `wait`* that has a transaction which is APPLYING, APPLIED,
  COMMITTED, PARTIAL, or QUARANTINED, or the retry of a PARTIAL one, even
  beside others that have one. When the lease of an apply runs out, the
  transaction is QUARANTINED, and only recover ends that; a retry falls back
  to PARTIAL and keeps what it holds; the others wait for a landing. A time
  there would be the time of something that does not let the command go on.
  With a QUARANTINED one the `wait` still follows `recover`, for the landing
  after it, and a run with `-wait` ends at once and keeps no place in the
  queue (13.2, "Leases"). So a place in the queue that has a time is never
  one that waits for recover.
- *On `recover`, in `STATE_NOT_COMMITTED`*: the end of the lease of the
  transaction (13.7). The apply has ended and nobody renews the lease, so
  from that time on recover takes the transaction, and before it recover
  answers that there is nothing to recover yet. The apply reads the time from
  the coordinator after its last renewal, and waits 30 seconds for it at
  most, also after an interrupt. If the coordinator does not answer
  then, the action has no time, the log says so, and the message of the finding names the
  latest one, which the apply makes from its own clock and says so ("at the
  latest"). A `recover` for a QUARANTINED transaction has no time: it can run
  at once.
- *Whose clock.* The time is the stored end of the lease, which the machine
  of the holder set from its own clock, and not the clock of the run that
  reports it plus a lease. The registry compares it with the clock of
  whichever machine asks next (13.2). Clocks of machines differ, so a reader
  takes the time with a margin of its own, and a run a little early gets the
  same answer with the same time. The report rounds up to the next whole
  second, because the lease holds up to and including its end.
- *A time that cannot be written.* `not_before` is absent wherever tfbraid
  knows no such time, and also where the time cannot be written in a report:
  the second after a lease or a ticket that a store has with an end in the
  last second of the year 9999 has no form in RFC 3339, and the action then
  has no time.
- *What it is not.* It is no promise, and no deadline: nothing happens to a
  reader that comes later, and a reader that comes at the time can find a
  lease renewed and a new time. `retry`, `fetch`, `rebase` and the other
  actions have none: they are worth doing at once. The error of `recover`
  that there is nothing to recover yet is an error and no finding, so it has
  no next action; its text has the time.
- The comment has the time beside the action: "wait (not before 2026-12-23
  03:04:11Z)".
- The property is optional, and a consumer that does not know it loses the
  time and nothing else (13.3), so the report keeps `schema_version` 1.

A finding blocks or does not (`blocking`). `OPAQUE_EFFECT` is both: the
conflict of two changes that run what no plan shows (13.4), and a note on a
plan, and on an apply that ends with `PLAN_CHANGED`, that the change runs
such code at the addresses listed, so that whoever approves the plan reads
the commit (13.2). `DRIFT_IN_RANGE` is both: a note on
a plan that is `ok`, when real objects that the plan depends on had been
changed and the plan was made from what they are, or when the loss of an object was
accepted (`STATE_DRIFT` is the reason of the `blocked` plan or apply before that, 13.1);
the note of recover for an entry that it keeps; and the reason of a `blocked`
plan, when they kept changing while it was made (13.1 step 5). An object that
only reads back in another form than the state has it is not in the note.
`EXCLUSIVE_CHANGE` is both as well: the conflict with a transaction that
holds the whole state, or of a change that holds it with any other; and a
note on a plan whose change holds the whole state because a rule of the
policy names an attribute that the planned objects of its type do not have
(13.5). No new code was added for the note: it says why the change is
exclusive, which is what the code is about, and `blocking` tells the two
apart. `STRICT_MODE` is a note on every plan, apply, rollback, and status in strict
mode, and blocks nothing itself: the conflicts that come of it have findings of
their own. A conflict on a type as a whole (13.4) is a `REAL_RESOURCE` with a
finding and a message of its own, because a rule for the type ends it.
`STRICT_MODE` with `blocking` is the run of reconcile that switched. The
property `mode` of the report says who or what made it strict (13.9); the
reason that a person gave is in it as data, and in no message. `CONFIG_DRIFT`
is a difference that `reconcile` found, and a note on a rollback that is
applied while the base branch still has the change (13.8).

Every command but `export` and `show`, whose output is no report, takes
`--json` and prints one report following
[spec/report.schema.json](spec/report.schema.json)
(examples: [a plan to approve](spec/examples/plan.json),
[an apply without an approval](spec/examples/apply-not-approved.json),
[blocked](spec/examples/blocked.json),
[blocked, with the time to try again](spec/examples/blocked-reserved.json),
[a stale base](spec/examples/stale-base.json),
[a merged pull request](spec/examples/merged-not-applied.json),
[a refused landing](spec/examples/land-refused.json),
[a landing that could not be checked](spec/examples/land-not-checked.json),
[reconcile](spec/examples/reconcile.json),
[reconcile -apply](spec/examples/reconcile-apply.json),
[rollback](spec/examples/rollback.json),
[status by actor](spec/examples/status-by-actor.json)). A blocked report names the
conflicting keys, the transaction holding them, and ordered next actions. For
`split` it lists the addresses to move out, so that an agent can ship the rest
now. A message is tfbraid's own wording: what an engine printed, and the
names of a change, are not in it (13.10). A conflict on a real object names the addresses whose writes claim the
object, and is reported only where it is not the conflict on one of those
addresses over again (13.5). The property `types_without_rule` names the
resource types of the writes for which the policy has no rule (13.4): for
these, conflicts on real objects are not forecast, and it is no finding. A
next action has `not_before` where the coordinator has a time before which
it is not worth trying ("When to try again", above).

```yaml
# .tfbraid/config.yaml — every field is optional
version: 1
engine: auto                 # terraform | tofu | auto
coordinator: auto            # s3://bucket/prefix | gcs://bucket/prefix | azblob://account/container/prefix | postgres://host:port/database/schema | sqlite:path | auto
apply_on: pr                 # pr | merge
mode: aggressive             # aggressive | strict
proxy: off                   # off | observe | observe-writes | enforce
allow_untested_engine: false
inputs: []                   # paths relative to the root module, as -input
keep_state: /mnt/encrypted   # a directory, as -keep-state; not set: nothing is kept
lfs:
  leave: []                  # files and directories: what is in Git LFS there stays a pointer (13.7)
```

**The file.** `.tfbraid/config.yaml` is at the top of the repository. A field
that tfbraid does not know is an error with its line, and the log names it (13.10), and so is a `version`
other than 1: whoever wrote the field expects something of it. `apply_on:
merge` is refused as not built yet, for the same reason. `proxy: observe` is
layer 2 of 13.5, `observe-writes` is layers 2 and 3, and `enforce` is
`observe-writes` with writes refused; there is no option and no variable for
them, and a tfbraid that does not know a value refuses it.
`mode: strict` turns strict mode on for every
command that plans or reserves on this base commit, whatever the coordinator has stored
(13.9); there is no option and no variable for it. tfbraid up to v0.2.8
refuses the value. A link in place of the file is refused.

**Which commit.** The file is read from a commit with git, never from the work
tree (13.10). For `plan`, `apply`, `rollback`, and `reconcile` the commit is
`-base`. A change to the file therefore applies from its merge on, and not to
the pull request that makes it. `land` and `recover` read it from `-base` too
where that is given, else from `HEAD` of the repository that `-dir` is in.
Of `lfs.leave`, recover takes nothing from `HEAD` (13.7, "Filters").
`status`, `export`, `mode`, and `show` have no base and read `HEAD`: run them in a
checkout of the base branch, as `land` and `recover` without `-base`. In a
checkout of a pull request they read the file of that pull request.
One case is taken from them: in a job of GitHub Actions for a pull request
(`GITHUB_BASE_REF`), a command whose base is `HEAD`, given or not, reads the file
from the base of the pull request, `refs/remotes/origin/` and that name, which is
the commit that the settings of AWS are compared with (13.10). Without that ref in
the clone the command ends with an error that says to fetch it. A `-base` that
names another commit is the base, there as anywhere (decided on 29 December
2026; [ADR 0014](adr/0014-settings-from-the-base-of-a-pull-request.md)). `show` reads the policy by which it writes keys (13.5) from the commit
that it reads the file from, so there from the base of the pull request, too
(decided on 30 December 2026; ADR 0014). The action fetches that
branch before every command that it passes no other base to, since the checkout
of a pull request has no branch of origin by default; the rule stays that of
tfbraid, and the script only knows that a command without a base in such a job
needs the branch (`settings_base` of `action/run.sh`).
A pull request that changes `coordinator` is still applied with the old one, and
lands with the new one after its merge, where its transaction is not: land it
with `-coordinator` and the old value. Outside a git repository there is no
file, and `status`, `export`, `mode`, and `show` also work without git.

**Precedence.** An option, then the environment variable (`TFBRAID_ENGINE`,
`TFBRAID_COORDINATOR`), then the file, then the default. `auto` is a value at
every level, so `-engine auto` wins over a file that names an engine. An empty
value counts as not given. `-allow-untested-engine` and
`-allow-untested-engine=false` both win over the file. `-engine` and the
variable take any binary; the file takes only the names `terraform` and `tofu`,
which are looked up in `PATH`. With `auto` the engine is `terraform` if it is
installed, else `tofu`.

**The binary behind a name.** An engine that is named without a directory, at
any level, is looked up in `PATH`. If the directory of the file that `PATH`
gives also has a file of that name with `-bin` added, which can be run, that
one is the engine: `terraform-bin` beside `terraform`, `tofu-bin` beside `tofu`.
`hashicorp/setup-terraform` and `opentofu/setup-opentofu` install the engine
like that by default, behind a wrapper script that copies what the engine
prints into outputs of the workflow step, the state included, and changes exit
codes. tfbraid must not read an engine through it, and says on standard error
when it goes around one. An engine that is given with a directory is used as
it is given. Because tfbraid knows this itself, the GitHub Action passes
`-engine` only when its input `engine` is set, and otherwise the order above
holds there, too.

**`inputs`** is the exception to that order: the paths of `-input` are added to
those of the file, because what every plan of a repository needs is still
needed by a plan that needs one file more. There is no variable for inputs.
Each path of the file is checked when the file is read, like one of the option
as far as its form goes: relative, inside the root module, and none of the
names of the private workspace (13.7). What is at the path is checked by the
command. The paths are relative to the root module, so in a repository with
several root modules each of them needs what the file lists. The file is read
from the base commit like the rest of it; for `recover` see 13.7. The GitHub
Action has the input `inputs`, one path on each line, which it passes on as
`-input` options to `plan` and `apply`.

**The GitHub Action and an apply without an approval.** With `command: apply`,
an empty `digest`, or one of white space alone, and `auto-approve` not `true`,
the script of the action refuses, and tfbraid is not started for the apply.
tfbraid would plan the head of the pull request and answer with the digest
(13.2, "No approval yet"), in the job of the apply and with its credentials,
which is what the approval is there to prevent. The refusal leaves what every
refusal of the script leaves. `rollback`, and `reconcile` with `apply-base`,
are not refused without a digest: that run is how the action plans them for
their approval, and what they plan is made from the base branch, not from the
head of a pull request.

**The GitHub Action and an approval.** For `apply` with `digest`, the action
passes the input `head` on as it is, and `tfbraid` takes only the full ID of a
commit (13.2); the action puts nothing in its place, neither what is checked out nor the head of the
pull request as the event has it, which are the commit of now. `plan` gives
the commit that it planned as the output `commit`, beside `digest`. The
action has no token unless the input `github-token` gives it one: `plan`,
`apply`, and `land` then post nothing, and the report and the comment are
the files of the outputs `report` and `comment-file`. `command: comment`
posts them from a job that runs no code of the change, with the inputs
`about`, `report-file`, `comment-file`, `head`, `pr`, `comment-author`, and
`github-token`; it needs `jq` and `gh` and neither tfbraid nor an engine. Its
outputs are those of the report, and its output `report` is a copy of the
report as it read it. `comment-author` is the login that the token writes
as, by default `github-actions[bot]`: with or without a job of its own for
the comment, only a comment of that author is replaced. With `environment`,
`command: comment` about a plan names the digest and the run in its first
paragraph, for the reviewers of that environment, and its output `approvable`
says whether the plan can be approved. `command: approval` is the first step of
the job that then applies: it takes `environment`, `head`, `pr`, `base`,
`self-approval`, and `github-token`, gives `approver` and `commit`, and fails
with exit code 1 unless GitHub has recorded that a person other than who
started the plan, opened the pull request, or pushed to its branch approved this
run (ADR 0009). In a
run on `issue_comment` it fails unless the comment is the line
`tfbraid apply <commit> <digest>`, by a person on `.tfbraid/approvers.json` of the
default branch (ADR 0011). It then takes `base`, `plan-workflow`, `self-approval`,
and `github-token`, and gives `approver`, `commit`, and `digest`; given `head`,
`digest`, and `actor`, it fails if they are not the same. That line approves the
apply alone. The line `tfbraid apply <commit> <digest> and merge with method
<method>`, with `merge`, `squash`, or `rebase`, approves the apply and the merge
(decided on 27 December 2026, issue 223): the step takes it only where its input
`merge-method` is that method, fails with the refusal `method` otherwise, and gives
the method as the output `merge-method`, which the line of the apply alone never
has. `command: merge` in a run on `issue_comment` merges only after it has asked
all of this again by itself, with the script of `command: approval` and its
answers of that moment, and has found the line of a merge with its own method,
the commit of `head`, the plan digest of its input `digest`, and the pull request
of `pr`; it takes `plan-workflow` and `self-approval` for it. It refuses with
`apply-only` after the line of the apply alone, with `method` after another
method, and with `approval` where the check refuses or its answer is another one.
That check reads the report of the plan from its artifact, a file that the change
could have made, in the job whose token can write the repository (ADR 0010, ADR 0011).
The event of the run decides which approval `command: merge` goes by: the review of
an environment on `workflow_run` and `workflow_dispatch`, the comment on
`issue_comment`. On every other event it refuses with `event` before it asks GitHub
anything.
Each run answers the comment that started it and reads no other. A refusal of
`command: approval`, in either form, gives the output `refusal` and neither
`approver` nor `commit`: one word of the script for why, for a workflow or an
agent that decides what to do next. A call to GitHub of the scripts that
comment, approve, and merge is ended where it gets no answer: after 30 seconds,
after 120 for a list with all of its pages or a download, and the pages of the
files of a pull request, which are asked for one by one, after 60 together.
A step of the action that runs a script is that script itself (`exec`), so a
signal of the runner to the step reaches it. An approval that the runner stops
(TERM, INT) ends its call to GitHub, gives the output `refusal` with `error`,
and ends with 143 or 130. A step of an approval has `approver` and `commit` and
ends with 0, or it has `refusal` alone and ends with another code, and never
both or a part: from the moment it writes what it found, and while it ends, the
script ignores the signals. `refusal` is written wherever the script can write
it: not where a signal ends the process before the first lines of the script
have set up how it ends, nor where the signal is KILL, nor where the process
that is stopped cannot tell whether it is the script or a copy of it that the
script has just started (a bash before version 4, with an `sh` that does not
name its parent): a copy that wrote `refusal` would put it beside the outputs
of an approval. Such a step fails by the signal and has no output, of an
approval or of a refusal. `command: merge` in a run on `issue_comment` runs
that script as a process of its own and waits for it; stopped in that time, it
ends the check by its ID, removes the file of its answer, gives `merged` `false`
and `refusal` `error`, ends with 143 or 130, and has asked for no merge. It
tells itself from a copy as the script of the approval does, and where it cannot,
it ends by the code of the signal and does nothing else. A report that is cut for a comment keeps its end
only where every line down to it, and the end itself, is of a kind that the
script follows wholly, the end is outside of every block there, and the line
above it is empty, since a list item, a block quote, or a table goes on into
the line below it. In the end no line outside of a block of code is indented
by four. What the script follows: a block
of code whose marks begin a line, text in backticks that its line closes, and
`<details>`, `<summary>…</summary>`, `</details>`, and the marker of a comment,
each alone on its line in exactly that form. Otherwise the end is left out,
with a note: below any other `<` before a letter, `/`, `!`, or `?`, backticks
that their line does not close, a backslash, a `$`, a `[` or `]` without its
other half, a link with a title or
with an address that is not plain, a bar inside backticks, a tab at the
beginning of a line, or a control character
(docs/usage/github-actions.md has the list). The script does not name what such a line begins. The rule is
turned this way because Markdown and HTML have more that hides lines, or shows
them as code, than a list can hold: an end that was hidden in the whole report
must not be shown as the end of the report once the middle is cut. The reports
of the tests keep their end, among them reports with such marks in addresses
and names, which tfbraid writes in backticks. The stops are
tested on Linux with signals that the tests send: nothing of this ran on macOS,
whose bash is 3.2, or in a run that a runner of GitHub cancelled.
`command: comment` with
`approval-comment` shows that line, and with `merge-method` beside it the line of
a merge with that method as well, before the other, unless the commit changes
files that a run does not merge. With a token for `plan`, `apply`, or `land` the job
that ran tfbraid posts the comment itself, as before; tfbraid does not
inherit the token, and with `comment: "false"` the step is given none. What
each form does and does not protect is in 13.10.

**The GitHub Action, isolation, and a loss.** `isolate`, `isolate-env`,
`isolate-file`, and `isolate-credentials` are the options of the same names, for
`plan`, and `accept-loss` is `-accept-loss`, for `plan` and `apply`; the lists have
one value on each line. The first step of the action (`action/inputs.sh`) looks at
them for every command, before anything is installed:
- With a command that an input is not for, the run ends with an error. An input that is
  ignored would leave someone who asked for isolation without it.
- `isolate` and `isolate-credentials` are `true` or `false`. Anything else is an error,
  an empty text included, which is what a variable that is not set gives. The older
  inputs of this kind take whatever is not `true` for `false`; there that is the safe
  side, and here it is not.
- `isolate-env` takes names. tfbraid refuses `NAME=value` itself, but repeats it in its
  message, and the value is likely to be a secret; so the action refuses it first and
  prints nothing of it. The credentials of the engine have no input: they are the
  variables of 13.10, in the environment of the step.
- `accept-loss` comes from the input and from nothing else. The report and the comment of
  a plan name the option in the apply command, and code of the change can write both
  (13.10); a loss that was taken from there would be accepted by the change. The
  digest covers the addresses, so an apply that names others than the approved plan
  applies nothing.
  The workflow that applies after an approval on GitHub (ADR 0009) passes none, and
  such a change is applied by hand.

Every other input that a command does not use gives a warning from the same step, with
the name of the input and of the command and never with what was given. One table,
`action/inputs.txt`, says which command uses which input and what the default is: the
script reads it, and a test compares it with `action.yml` and with the examples. Given
is what is not empty and differs from the default. A later version refuses such an
input (decided on 27 December 2026); the step has every input but the token, which
every command uses. The table has no condition, and one input has one: `actor` counts
for `reconcile` only with `apply-base`, and without it nothing records who asked. The
table stays as it is, and the step has one check of its own for this case, which warns
as well and promises no refusal (decided on 29 December 2026).

`tfbraid reconcile -accept-loss` has no input, and the input `accept-loss` stays
refused with `command: reconcile` (decided on 29 December 2026): the option lets the
state follow what the base branch finds for a resource whose object may still be where
the provider looked before, somebody has to have looked there, and a run on a schedule
has nobody. The refusal says that it is by hand only, and where: at a machine, in a
checkout of the base branch.

Where a step does not fail for a blocked result, but for `land`, its log names the codes of the
findings that block, and nothing else of the report.

A step of `command: plan` does not fail for a blocked result by default: the
result is a forecast of what an apply would meet. It does fail where the report
has `SETTINGS_IN_REPOSITORY` or `BASE_NOT_CLEAR`, whatever `fail-on-blocked`
says, because nothing was planned and a green step would say otherwise to whoever
reads only the checks (decided on 31 December 2026). The outputs, the report, and
the comment stay as tfbraid gave them.

The criterion for a step that fails whatever `fail-on-blocked` says is a mistake
of the job or of its settings that no waiting mends: the two findings of a plan,
and the head of an apply with a digest that tfbraid does not take, which the
report shows as `PLAN_CHANGED` with no `head_sha` and no transaction. A state
that passes stays with the input: `STALE_BASE`, a conflict, an approval that is
awaited. `MERGE_CONFLICT` stays with it too: it is of the change and the base,
which a rebase mends, and not of the job or its settings.

**The GitHub Action and recover.** `command: recover` runs `tfbraid recover <tx>`
for the transaction that the input `tx` names (issue 221, decided on 27 December
2026: recover first, then rollback, which the next paragraph has). The
script takes the ID only in the form that tfbraid asks of one, letters and
digits and 40 at most, before it starts tfbraid, so the ID is one argument
that is no option, and the script prints it nowhere; what the log line of the
step has is the ID of the report, in the form of the IDs that tfbraid makes.
It runs recover only where the event of the run is `workflow_dispatch`, a
run started by hand or through the API, for one transaction. The event is not
the gate: anyone who may write to the repository starts such a run, and so
does a program with a token. The gate that counts is the environment of the
job, whose reviewers approve each run. Decided with it (29 December 2026): a
recover as a step behind an apply, in the run of any other event, is refused,
and tfbraid is not started. Such a step would recover with nobody between the
apply that failed and the state; so "at once" for `IN_DOUBT` from an apply
means, from GitHub, to start the workflow of the recover. The example has one
`concurrency` group for each transaction, so that a recover that waits for
its approval is not cancelled by the recover of another transaction; GitHub
reads the group as a name and does not run it. The script does not honour
`fail-on-blocked` for recover, which has no blocked result. The job is the one of an
apply: recover changes no real resource, but it runs the providers of the
commit that was applied and writes the state and the coordinator, so the
example names the environment of the applies and uses their role (13.10).
The script passes `-dir`, `-coordinator` and `-engine` where they are given,
`-actor` as for an apply, and `-base` where the input `base` is given, after
the fetch above. It passes nothing else, and no input can make it: not
`-release`, which ends a transaction without looking and is the word of a
person at a machine, not `-forget-base`, not `-show`, not `-input`, since
recover takes the inputs that the transaction recorded, and not `-state`,
whose file is on the machine of the apply and gone with a hosted runner. It
refuses a shallow clone, and it writes no comment: the report is the summary
of the run and the file of the output `report`. The last line of the step in
the log has the exit code, the result, the transaction with its status, and
the codes of the findings, each only in its known form.

**The GitHub Action and rollback.** `command: rollback` runs
`tfbraid rollback <tx>`, with the approval by digest that an apply has
(13.2). It is the second command of issue 221. The landing of a rollback
from the action is the paragraph after the next ones; the push of the revert
commit and the acceptance of a loss stay with a person at a machine. It takes the transaction, the event, the
clone, and the base as recover does: the ID in the form of one, a run on
`workflow_dispatch` and no other, no shallow clone, and a base that is
`origin/NAME`, fetched first, or the whole ID of a commit. There are two runs
of it. Without the input `digest` the script passes none, tfbraid plans the
rollback and answers blocked with exit code 3 and the digest of the plan
(13.8), nothing is reserved or applied, and the outputs `digest`, `result`,
and `report` and the summary of the run say what would be undone. That answer
is what the run was asked for, so it does not fail the step unless
`fail-on-blocked` is `true`. The script takes for it only the whole answer:
exit code 3, the result blocked, a transaction that is PLANNED and has a
digest, and PLAN_CHANGED as the one finding that blocks, where a finding that
blocks counts whatever its code is. A blocked answer without a digest is a rollback
that tfbraid refuses, and fails the step as it does for an apply, and so does
every blocked answer of a run with a digest; `fail-on-blocked` set to `false`
takes the failure away for all of them. With `digest` the script passes
`-digest`, and tfbraid applies the plan only if it is that one. The script
takes a digest only as `sha256:` and 64 digits and prints nothing of another
value. Decided (29 December 2026): nothing that the action is given applies a
rollback without a digest. The script has no `-auto-approve` for it, and the
input `auto-approve` set to `true` ends the step before tfbraid is started,
since whoever set it expects an apply and would get a plan. Nor does it pass
`-accept-loss`: the input of that name is for plan and apply, where it means
an object that was not found, and the first step refuses it with any other
command; what an undo loses is accepted by a person at a machine. It passes
`-dir`, `-coordinator` and `-engine` where they are given, `-input` for the
input `inputs`, since a rollback plans, `-actor` as for an apply, `-base`,
`-digest`, and `-wait`, and nothing else: no `-keep-state`, for which the
action has no input, and no `-allow-untested-engine`. It writes no comment:
a rollback has no pull request of its own. The log line of the step is that
of a recover, with the transaction of the rollback.

What the job that plans a rollback reports is no proof against the code that
the plan ran. The engine is given the environment of the job (only
`TF_DATA_DIR` is taken out), so the providers and the external programs of
the planned configuration run as the user of the job: the configuration of
the base branch and, for a transaction that was applied and not merged, that
of its change, which already ran with the role of an apply. Such code can
write the summary, the outputs, and the report: a line above the report, a
summary that a process left behind rewrites, a later `digest=` line that the
runner takes. What holds all the same is in the binary: the job that applies
plans again and applies only a plan that has the digest it was given, so
nothing is applied that was not planned there. What does not hold: that this
plan is the one the reviewer read. The artifact of the report has the same
limit. `-isolate` is not for a rollback, which is an apply (13.10). For a
change that is not trusted, a person rolls back at a machine. Decided with it
(29 December 2026), as hardening and no boundary: for `recover` and
`rollback` the script starts tfbraid without `GITHUB_OUTPUT`,
`GITHUB_STEP_SUMMARY`, `GITHUB_ENV`, `GITHUB_PATH`, and `GITHUB_STATE`, and
writes the outputs and the summary itself. The code, and a process that it
leaves behind, is not told where the files are; it still reaches the file
system of the runner and what the processes of the job were started with.
`plan` and `apply` are started as before.

The example has two jobs. The first plans and gives the digest as an output
of the job; the second needs it and passes that digest, so what is applied is
the plan of the first job and not a value that a person typed. Decided (29
December 2026): both jobs name the environment of the applies, and neither
that of the landing and of reconcile. The plan of a rollback of a change that
was applied and not merged runs the configuration of that change with a role
of the cloud, and `rollback` opens the coordinator as a command that writes,
also where it only plans (13.6, "Commands that only read"), so the plan gets
the gate of an apply. The price is two approvals, one before the plan runs
and one when it is there to read. A run that only plans leaves nothing in
the coordinator, no reservation, no transaction, no event, and no attempt
(13.3), and writes no state, so a plan that nobody approves has nothing to
expire or to recover. Not in the example: the push of the revert commit,
which is in the checkout of the job alone and which a job that may only read
the repository cannot push. The page has it as an option, with its price
(below, with the landing).

**The GitHub Action and the landing of a rollback.** `command: land` takes
the input `tx` in place of `pr`, and runs `tfbraid land <tx>` (issue 221,
decided on 29 December 2026). It is for a transaction that has no pull
request, which is a rollback: it holds its reservation until it lands (13.8).
The script takes exactly one of the two. With `tx` it takes the ID in the form
that recover takes it in, runs only where the event of the run is
`workflow_dispatch`, and refuses a shallow clone, in which tfbraid cannot tell
whether the base branch has the commit of the rollback (13.7, "Cannot tell").
`base` is required, in the form `origin/NAME`,
fetched first: the run is of no push, so what is checked out says nothing
about the base branch of now. The whole ID of a commit, which a landing with
`pr` takes, is refused with `tx`, and so is a branch whose name begins with
`tfbraid-rollback-`, the branch that the commit of a rollback is pushed to
(decided on 30 December 2026). `-checked` cannot tell that commit from the
base branch (13.7, "What `-checked` does not ask"): given as `base` before
the revert is merged, by its ID or by that branch, it lands, and the
reservation is gone while the base branch has the change. So `base` is text
of the workflow and never an input of the run: an ID is what a person who
starts the run would type, and it names any commit of the repository. The
two refusals stop a mistake. They do not stop whoever may edit the workflow,
who can name any branch, and that person can also take the step out. The script passes `-dir`, `-coordinator` and `-engine`
where they are given, `-actor`, `-base`, and `-skip-outputs` where that input
is `true`, as a landing with `pr` does; outputs are settled with the
configuration of the base branch, and no check depends on them. It passes
`-checked` as well, always and with `tx` only (decided on 29 December 2026,
after the first form of this landing went on with a note;
[ADR 0015](adr/0015-land-checked.md)): a landing that
tfbraid cannot check is refused (13.7, "Cannot tell"). The usual clone of
such a job cannot check a rollback of a merged change, because the revert
commit was made in the checkout of the job that rolled back and is gone with
its runner, and a landing before the revert is merged would release the
reservation while the base branch still has the change. Between a landing
that a person has to finish at a machine and one that is wrong and looks
right, the first is the smaller harm. A landing with `pr` is as it was, to
the byte of its arguments. It passes
nothing else. Decided with it: `unfinished` and `unmerged` set to `true` end
the step before tfbraid is started. They are the word of a person that a
landing may go on although a check refuses it. For a rollback that is PARTIAL
the way on is the rollback again (13.7), and one whose commit the base branch
lacks waits for it: landed all the same, nothing would hold what it wrote
while the base branch still has the change. Where the revert was merged with
other content, a person lands with `-unmerged` at a machine. With `pr` the
landing is as it was, with both inputs. No pull request is named, no head of
one is fetched, and no comment is written; the report, the summary, and the
outputs are those of every landing, and the last line of the step in the log
has the codes of the findings, as for a recover.

There are two cases (13.8, "The configuration"). A rollback of a change that
was applied and not merged applied the base branch as it was: its base and
its head are the same commit, so it is merged by itself (13.7), the landing
needs no merge, and it records the commit that `base` names. Whether the
pull request of that change was merged since is refused only where the
clone sees the whole change in the base branch, and is a note of the report
where it cannot tell (13.7): with `fetch-depth: 0` the clone has the
branches of origin and not `refs/pull/*`, so after a squash or a rebase
whose branch was deleted it lacks the commits of the change. tfbraid then
fetches them from origin by their ID, with the credentials that the checkout
left in the clone, and GitHub gives them while `refs/pull/N/head` has them.
The script fetches nothing for this, and has no input for it. Where origin
does not give them, and where a later commit changed the same lines, closing
the pull request before the landing is what protects. A rollback of a
change that was merged applied the revert commit, and lands when the base
branch has that commit or one since that makes the same change. That the
revert gets to the base branch by a pull request that people merge is the
design and nothing that is left to build: it is a change of the base branch
like any other, and tfbraid merges none. So the order is: roll back, merge
the revert, land. Before the merge the landing is refused with `NOT_MERGED`.
The clone of the landing can tell where it has the revert commit, which is so
where the commit was pushed to a branch of origin that is still there; the
example checks out with the history and the branches. A clone that never got
the commit cannot tell, and the action then lands nothing, before the merge
or after it: the step fails with exit code 3 and `NOT_MERGED`, and the
message says that nothing could be checked. So from the action, a rollback of
a merged change is landed only where the revert commit was pushed; otherwise
a person looks that the revert is merged and lands at a machine, with
`-unmerged`. The push is an option of the example of the rollback and not a
part of it. Its first form was one step in the job `apply`, with
`contents: write` for that job. That was given up on 30 December 2026: the
permissions of a job are fixed before its first step, so the token that may
write was in the job that holds the role of the applies and runs
configuration in every run, on disk with the credentials of the checkout,
also where nothing is pushed, and that includes the rollback of a change
that was not merged, the one run with configuration that no review let into
the base branch. Now the job `apply` keeps `contents: read`. After a
rollback whose result is `ok` and whose output `revert-commit` is not empty
it writes the commit into a bundle of git and uploads it. A job `push`
follows, with `contents: write` and nothing else: no environment, no role,
no engine, no tfbraid, and no checkout. It fetches the base branch into a
repository of its own, and pushes only where the bundle has one ref at the
commit that the job `apply` named, that commit is one commit on top of the
base branch with one parent, and git finds its objects well formed
(`git index-pack --strict`; `fetch.fsckObjects` does not look into a bundle
and is not set); then to the branch `tfbraid-rollback-<tx>`, by the ID of
the commit, without force. The helper that gives git the token is set for
the server of the repository alone. A push that origin does not take ends
with an error of the run that says what to do: a branch of that name with
another commit, or, by the documentation of GitHub and not tried here, a
commit that changes a file under `.github/workflows`, which GitHub takes
from no token of a job. The rollback has applied by then, and is landed at
a machine or after a person pushed the commit.
The script writes the output `revert-commit` from `rollback.revert_commit`
of the report, for `rollback` only, and only where the value is the whole
ID of a commit. It writes it for a run that only plans and for one that was
refused as well, so every use of it asks for the result `ok`. What is left:
the token of the job `push` can push to and delete every branch that no rule
protects, make tags and releases, and start workflows by
`repository_dispatch`; and the content of the commit is still chosen by the
job `apply`, whose outputs the code that it ran can write, so the pull
request of the revert is reviewed as every change. Whether that is worth a
landing from GitHub is for whoever owns the repository to decide. Neither
the option nor the workflow that lands has run on GitHub.
The example of the landing
names the environment of the landings and their role, and not that of the
applies: a landing runs the configuration of the base branch only.

**`keep_state`** is a directory, and has no default and no variable: a state
on disk is not encrypted, so one is kept only where someone said so (13.10).
`-keep-state` wins over the file. A relative path of the option is relative to
where the command runs, like any path of an option; a relative path of the
file is relative to the root module, like `inputs`. Both are then places in
the work tree, which no link of the checkout may lead to (13.7): a whole
path outside the work tree is the better place. An empty value, a value
that is not text, and a path that begins with `~`, which nothing would
replace by a home directory, are errors of the file. Like the rest of the
file it is read from the base commit, by `apply` and `rollback`: a pull
request cannot send the state of its own apply to a place of its choosing.
`recover` gets the file with `-state` and does not read the field. The GitHub
Action has no input for it yet.

**`coordinator: auto`** puts the coordinator beside the state. tfbraid reads the
backend block of the root module at the same commit as the file:

| Backend block | Coordinator |
|---|---|
| `s3` with `bucket` and `key` written out | `s3://<bucket>/tfbraid/v1/<key without .tfstate>` |
| `local` without `path` and `workspace_dir`, or no backend block | `sqlite:<root module>/.terraform/tfbraid.db` |
| anything else | none |

Whatever is in doubt gives none, because a wrong guess is a coordinator that
other jobs do not use, and then no change sees another: a `bucket` or `key` that
is missing or not a literal string (partial configuration with
`-backend-config`, or a variable in OpenTofu), another backend type, a `cloud`
block, a `state_store` block (the state is with a provider, and a root module
with one is not one without a backend), more than one backend block (an override file, or a `.tf` and a `.tofu`
file), a configuration file that does not parse or is a link, a root module
that the commit does not have, and a local backend whose state is not in the
directory of the root module. With none, every
command but `plan` stops and says to set `coordinator`;
`plan` goes on without a forecast.

A derived coordinator follows the backend block of the base branch, so it is
another one from the commit on that changes the block, with an empty registry
and a new digest key. Nothing is moved. A pull request cannot make that change
through tfbraid (13.7, "The backend of a change and of the work tree"); usage/coordinator.md,
"Changing the backend", says how a person does, with nothing in flight.

**Workspaces.** A workspace has a state of its own, and a coordinator is for
one state (3.8). So with `auto`, every workspace but `default` gets its own
coordinator, and `default` keeps the place of the table:

| Derived for `default` | For the workspace `<name>` |
|---|---|
| `s3://<bucket>/tfbraid/v1/<key without .tfstate>` | `s3://<bucket>/tfbraid/v1/<key without .tfstate>/workspaces/<name>` |
| `sqlite:<root module>/.terraform/tfbraid.db` | `sqlite:<root module>/.terraform/tfbraid-<name>.db` |

Changes to different workspaces then do not block each other, and a pull
request that is applied to two workspaces has one transaction in each registry,
so `land -pr` and the retry of a PARTIAL transaction find the one of the
selected workspace.
- The coordinator is chosen before an engine runs, so tfbraid finds the
  selected workspace itself, by the rule of the engines: the environment
  variable `TF_WORKSPACE`, else the file `.terraform/environment` of the root
  module in the work tree, else `default`. The private workspaces (13.7) get
  the name from the engine, with `workspace show`. Both read the same variable
  and the same file, because tfbraid runs the engine in the root module without
  `TF_DATA_DIR`; a test compares them. A file that cannot be read gives no
  coordinator, where the engines would go on with `default`. A root module
  whose checked-out commit has an entry `.terraform` is refused before the
  file is read (13.10): what is read is what an engine wrote there.
- The name becomes part of a file name or of an object key. The engines allow
  what needs no escaping as one segment of a URL path. tfbraid takes that and
  refuses two dots in a row; a name it refuses gives no coordinator.
- A coordinator that is given, by option, variable, or a URL in the file, is
  used as it is for every workspace. Whoever sets it gives each workspace its
  own: a state with another lineage than the transactions of the registry
  is refused (13.7, "One state for one coordinator").
- Earlier versions derived one coordinator for all workspaces. Transactions of
  another workspace than `default` that are still in it are not found at the
  new place: they are landed or recovered first, or afterwards with
  `-coordinator` and the old place. Nothing is moved.

Limit of `auto`: the S3 coordinator is opened with the region and credentials
of the environment, not with those that the backend block names.

**SQLite on hosted runners.** tfbraid cannot see how a workflow is laid out. It
can see a runner that GitHub hosts (`GITHUB_ACTIONS=true` and
`RUNNER_ENVIRONMENT=github-hosted`), which is a new machine for every job: a
SQLite file there is empty in every job, and every check would pass without
meaning anything. So with a SQLite coordinator, given or derived, `apply`,
`land`, `recover`, `rollback`, and `reconcile` stop there with an error, and the
commands that only read (13.6), which reserve nothing, warn.
A workflow that runs every tfbraid command in one job says so with
`TFBRAID_ALLOW_LOCAL_COORDINATOR=1`. Self-hosted runners and other CI systems
are not recognized: there the table of section 12 is for the user to follow.

### 13.12 Code layout

| Package | Responsibility | Depends on |
|---|---|---|
| `cmd/tfbraid` | CLI | all |
| `internal/config` | `.tfbraid/config.yaml` read from a commit, precedence of settings, coordinator from the backend block and the selected workspace; pure but for the git calls and the file that names the workspace | nothing |
| `internal/footprint` | keys, modes, conflict function | nothing |
| `internal/registry` | reservation, fairness, state transitions; pure | footprint |
| `internal/coord` | Coordinator interface, retry loop, conformance tests | registry |
| `internal/coord/{sqlite,object}` | Coordinator implementations; `object` is the one for object storage, without the requests: the layout, the write IDs, the probe, and the index of 13.6, for every store | coord |
| `internal/coord/s3` | the requests of `object` for S3, and what is asked with the credentials of an engine (13.10) | object |
| `internal/coord/gcs` | the requests of `object` for GCS over its JSON API, with the credentials of the environment | object, tokens, resend |
| `internal/coord/azblob` | the requests of `object` for Azure Blob Storage over its REST API, with the credentials of the environment | object, tokens, resend |
| `internal/coord/postgres` | the Coordinator in Postgres: the address, the files that a connection reads, the tables (`schema.sql`), the swap under a row lock, and what became of a commit that was not answered (ADR 0016) | coord, registry, errtext |
| `internal/coord/tokens` | keeps the token of a client and renews it beside the requests | nothing |
| `internal/coord/resend` | sends a request of such a client again where that can help: the waits, and when it gives up | nothing |
| `internal/engine` | run terraform/tofu, parse plan JSON and events | — |
| `internal/isolate` | runs an engine in namespaces of its own, and with credentials of its own (13.10); Linux, and refuses elsewhere | errtext |
| `internal/proxy` | the HTTPS proxy of a plan and an apply, its CA, and the decoding of calls to the objects read and written (13.5, layers 2 and 3) | nothing |
| `internal/regular` | reads files where code of a change may have put a link or a pipe in their place (13.10) | nothing |
| `internal/discover` | plan difference, HCL symbols, read set, real keys of the writes | engine, footprint, verify |
| `internal/state` | merge of written instances, digests of instances; pure | nothing |
| `internal/tx` | orchestration of 3.0: git, private workspaces, plan digest, record of writes, commit loop, recover, reconcile, rollback | the above |
| `internal/report` | JSON report, PR comment | — |
| `internal/errtext` | errors with one text for the log and one for a report (13.10); pure; every package can use it, also those of which this table says "nothing" | nothing |
| `internal/logline` | the lines of the log on standard error: one line for a message, a mark before what is passed on, escapes for what a name could break a line with (13.10); pure | nothing |
| `internal/trace` | the spans of a command and their export as OTLP JSON, with the standard library, where the environment asks for it (9, "Tracing"); `collector` is the endpoint of the tests | config, footprint, logline, regular, report |
| `internal/metrics` | the rates of 13.9 from the log, as JSON and for Prometheus; pure | coord, registry |
| `internal/txrecord` | everything that a coordinator has about one transaction, as JSON and as text, for `tfbraid show` (13.11); reads only | coord, registry, footprint, logline |
| `internal/verify` | policy file; the real keys of one planned write (13.5, layer 1); the import ID of a type (13.4); pure | footprint |
| `action.yml`, `action/` | the GitHub Action | the binary |
| `e2e/` | end-to-end test against an AWS emulator | the binary |

`footprint` and `registry` hold the safety argument and do no I/O, so property
tests can explore interleavings quickly.
