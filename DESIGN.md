# tfbraid Design Doc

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
`spikes/assumptions/check.sh`; see docs/validation/2026-12-assumptions.md.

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
| 7. Land | Merge the PR, settle outputs, release the reservation | log, state |

Steps 1–3 run on every PR push and reserve nothing, so an abandoned PR never
blocks anyone. Steps 4–7 run on apply.

### 3.1 Impact range from diff
The diff between base and head is the only declaration. Two sources read it:
- **Plan difference (authoritative for resources).** Plan base and head against
  the same state snapshot with `-refresh=false`. Changes in the head plan that
  are not in the base plan belong to this PR **[A3]**. This needs no HCL
  evaluator of our own and sees through modules, `for_each`, and non-tf inputs
  such as `file()` **[A4]**.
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
2. **Observe reads**, during plan, through an optional proxy.
3. **Guard writes**, during apply, through an optional proxy that sees each call
   before it is forwarded and can refuse one on an ID reserved by someone else.

### 3.4 Partial apply and state merge
Apply runs the saved, targeted plan in a workspace with its own copy of the
state. The result is merged into the shared state per resource instance, and
written with `state push`, whose serial check acts as a compare-and-swap
**[A6]**. There is no attribute-level merge: two transactions never write the
same instance concurrently. Details: 13.7.

### 3.5 Rollback
Rollback is a new transaction whose configuration is the base branch with the
PR's diff reverted. Terraform can only move toward a configuration, so state
alone cannot be "put back". It passes through the same footprint, verification,
and reservation steps. The recorded before-digests then prove whether the
previous state was actually restored. Details: 13.8.

### 3.6 Reconciliation
A periodic full plan compares configuration, state, and reality; attributes each
difference to a transaction or to an outside change; repairs state; and opens a
repair transaction for anything needing an infrastructure change. Eventual
consistency rests on this loop. Details: 13.9.

### 3.7 Blocking policy
Parallel is the default. A transaction waits only when:
- its footprint conflicts with an active reservation (13.2);
- it touches the same contention domain of a shared resource class (13.4); or
- the footprint cannot be computed, which makes the change exclusive (13.1).

### 3.8 Guarantees and their limits
Within one coordination scope (one state):
- **G1 No concurrent conflict.** Two transactions with conflicting footprints
  are never both between RESERVED and release.
- **G2 No lost update.** A state push never discards an instance written since
  the snapshot it was merged from.
- **G3 Serializable outcome.** Landed transactions give the same result as
  running them one by one in reservation order, as far as footprints are
  complete. Model-checked in `spikes/footprint-model`.
- **G4 Traceable.** Intent is durable before the first API call, so every
  resource a transaction may have changed can be found after a crash.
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
  behaviour. Measured as drift repair rate, bounded by the threshold in 13.9.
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

The Terraform behaviours the design depends on are already checked (21 checks,
eight binaries). Remaining spikes, each with a pass criterion:

| Spike | Method | Pass |
|---|---|---|
| Footprint accuracy | Replay commit pairs from public modules; compare predicted writes with the full-plan result | 0 missed writes; extra writes reported |
| Conflict detection | Random change pairs over a generated graph; apply in parallel, then full-plan | 0 residual changes for pairs judged disjoint |
| Commit protocol | Kill the process at every state transition; run `recover` | No lost instance, no duplicate create |
| Real-ID prediction | AWS provider against moto, comparing predicted with observed calls | Every write call predicted for the shipped types |
| End to end | Two agent PRs on a non-production AWS state: apply, roll one back, reconcile | Clean full plan at the end |

The second row is the design's central claim. A small model of the rule already
passes (`spikes/footprint-model`); the real implementation is property-tested
in CI from Phase 1 on. Thresholds for the live trial are in 13.9.

## 7. Open Questions

Resolved here:

| Question | Answer |
|---|---|
| How to observe provider API calls reliably across providers? | Do not depend on it. Prediction is required, observation is optional and improves the policy file (13.5) |
| What is the minimal log schema for rollback? | Git commits, written addresses, before-digests, rollback class; no attribute values (13.3, 13.8) |
| Which shared-resource classes must always block? | None globally. Each class names a contention domain and access mode (13.4) |

Still open, none blocking Phase 0 or 1:
1. State push cost at 10k+ instances, and whether commits need batching.
2. Whether one coordination scope should span several states that touch the
   same real resources.
3. OpenTofu state encryption: whether merge and push round-trip encrypted state.
   Refused as unsupported until tested.
4. Whether the Docker image may bundle Terraform under its BUSL licence, or
   should ship OpenTofu only. Needs a licence review before publishing.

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
    APPLYING --> QUARANTINED: process lost
    APPLIED --> COMMITTED: state pushed
    APPLIED --> QUARANTINED: foreign write in range
    QUARANTINED --> COMMITTED: recover, all done
    QUARANTINED --> PARTIAL: recover, some missing
    PARTIAL --> RESERVED: retry
    PARTIAL --> LANDED: superseded by rollback
    COMMITTED --> LANDED: PR merged
    LANDED --> [*]
    ABORTED --> [*]
```

A reservation is held in RESERVED, APPLYING, APPLIED, COMMITTED, PARTIAL, and
QUARANTINED. It is released only by LANDED or ABORTED.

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
        alt same plan digest as approved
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
        TB->>TB: config = base branch with PR X reverted
        TB->>TB: discover, verify, classify
        alt lossy or irreversible writes
            TB-->>OP: NOT_REVERSIBLE (needs explicit consent)
        else reversible
            TB->>L: reserve as a new tx
            TB->>API: apply
            TB->>ST: commit
            TB->>TB: compare result with before-digests of X
            TB-->>OP: restored, or list of differences
        end
    end
```

### 8.5 Reconciliation

```mermaid
sequenceDiagram
    participant TB as tfbraid
    participant TF as Terraform
    participant L as Coordinator (log)
    participant ST as Shared state
    loop schedule
        TB->>L: read seq S
        TB->>TF: full plan of the base branch (refresh all)
        TB->>TB: mask addresses reserved now or released after S
        alt state differs from reality
            TB->>L: reserve drifted addresses
            TB->>ST: commit refreshed instances (no cloud writes)
        end
        alt config differs from reality
            TB->>TB: attribute to tx or outside change
            TB->>L: open repair tx (PR), do not apply
        end
        TB->>L: record S as verified, with counts
    end
```

## 9. Technology Choices

| Area | Choice | Why |
|---|---|---|
| Language | Go | hashicorp/hcl and terraform-json are Go; single static binary |
| Engine | Unmodified `terraform` / `tofu` CLI | No fork to maintain; users keep their version |
| Footprint | Plan JSON, plus hashicorp/hcl for symbols | Plan JSON is documented and versioned; DOT output is not |
| Coordination and log | Interface with SQLite, object storage, Postgres | 13.6: each fits a deployment; all need only compare-and-swap |
| State access | `state pull` / `state push` | Works on every backend and respects its lock and encryption |
| Observation | HTTPS proxy (optional) | Provider-agnostic; checked with the AWS provider |
| CI integration | GitHub Actions first | Matches the first users |
| Testing | `terraform_data` for protocol tests, moto for AWS | Protocol tests need no network or credentials |
| Tracing | OpenTelemetry, one trace per transaction (Phase 2) | Off by default; no phone-home |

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
   per-agent audit trails in the transaction log.
5. **Eventual consistency with reconciliation as a stated guarantee.**
   Partial applies are accepted optimistically; periodic full-plan
   reconciliation attributes drift to a transaction or external change and
   repairs state. The consistency model is explicit rather than implied.
6. **Aggressive parallelism policy.** Blocking is the exception. Where closure
   is uncertain, dry-run verification and reconciliation carry the risk,
   trading strict prevention for delivery speed, with the trade-off measured
   (block rate, conflict rate, drift repair rate) rather than assumed.

### Positioning statement
tfbraid is the lightweight, AI-agent-first parallel editing layer for
Terraform: disjoint changes apply in parallel against one state, consistency
is guaranteed by merge plus reconciliation, and every change can be rolled
back per transaction.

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
| GitHub Actions or any CI with separate runners | Object storage, by default the state bucket under a `tfbraid/` prefix | none |
| High concurrency, or no object storage | Postgres | a database |

Separate CI jobs run on separate machines, so they cannot share a SQLite file.
Object storage closes that gap without adding a service. No server and no SaaS
account are required in any of the three.

### Distribution
- Docker image: `ghcr.io/yusukensanta/tfbraid` (engine bundling: see 7)
- GitHub Action: `yusukensanta/tfbraid-action` for one-step CI adoption
- Release binaries for Linux/macOS/Windows via GitHub Releases
- Homebrew tap as a later convenience

Adoption target: from zero to first parallel plan in under 1 minute using
the GitHub Action or Docker image, with no state migration. `tfbraid plan` needs
only read access to the state; the coordinator is created on first apply.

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

**Head configuration** is always the PR merged into the current base branch. A
text merge conflict is reported with `rebase` as the next action.

**Writes.**
1. In a private workspace, plan base and head with `-refresh=false`. The base
   plan is cached by commit and log position and shared by all PRs.
2. Δ = head changes that differ from the base plan's change at that address.
3. Plan head again with refresh, passing Δ as `-target`. Its non-no-op changes
   are the write set W. Refresh is limited to the targets and their upstream.
4. A write in W but not in Δ is labelled `pending` if it is also in the base
   plan and `drift` otherwise. If a known transaction owns a pending write, wait
   for it. Otherwise it joins W, is shown in the plan comment, and is covered by
   the approval.
5. If the refresh in step 3 changed a value that step 1 had read from cached
   state, repeat from step 1 on the refreshed private state, because a
   downstream resource may now change too.
6. A resource whose block changed but whose plan is a no-op also joins W. Its
   definition differs, so another transaction's view of it is out of date.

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
on a data source or a module containing one, where it delays the read.

**References that cannot be resolved** to an instance widen to the resource
block, then to the module.

**How references are found.** tfbraid parses the configuration with the HCL
library and takes every reference in a definition, without evaluating anything.
A name that only looks like a reference, such as the variable of a `for`
expression, matches no definition and is dropped. A reference with a computed
index reads the whole resource. A module output is followed into every instance
of the module that has resources. Paths given to `file`, `templatefile`,
`fileset`, and the like are resolved when they consist of literals and
`path.module`, `path.root`, or `path.cwd`; any other path reads every file
(`cfg:file:`). A change that touches more than 200 files other than
configuration writes every file.

**Whole-state changes.** These get the exclusive key `*`:
`moved` blocks (while one is pending, unrelated targeted plans fail **[A9]**),
provider configuration or version changes, lock file changes, and
engine version changes. `removed` and `import` blocks are ordinary writes. The
same holds for what is not analysed: a changed `terraform` block, a block type
that tfbraid does not know, and configuration in JSON syntax.

### 13.2 Transaction model

A footprint is a set of (key, mode) pairs:

| Key | Names | Example |
|---|---|---|
| `addr:` | instance, optionally `#attribute` for reads | `addr:module.net.aws_subnet.a["x"]#id` |
| `cfg:` | configuration symbol, with module path | `cfg:local.tags`, `cfg:file:templates/app.tpl` |
| `real:` | real object: provider scope, type, ID | `real:aws/1234/us-east-1/aws_security_group/sg-0abc` |
| `*` | the whole state | |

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

**Reserve, then apply.** Reservation registers the entire footprint in one
compare-and-swap, checking it against:
1. active reservations, and
2. transactions released since the snapshot. Overlap here means the plan is
   stale: re-snapshot and re-plan.

All keys are taken at once and never extended, because the saved plan is fixed.
No transaction waits while holding, so deadlock cannot occur.

**Fairness.** Waiting transactions hold a ticket. A new transaction may overtake
a waiting one only until that ticket reaches the age limit (default 10 minutes);
after that, anything conflicting with it queues behind. A ticket not renewed for
2 minutes is dropped, so that a cancelled job does not hold up the queue. Without this, a stream
of small changes would starve an exclusive one.

**Leases.** The holder renews a lease (default 5 minutes). Expiry in RESERVED
releases the footprint: nothing has happened yet. Expiry in APPLYING or later
never does, because cloud APIs do not check who still holds a lease and the
lost process may still be running. Those become QUARANTINED and need
`recover`. Entering APPLYING is itself a compare-and-swap on the epoch, so a
paused process that wakes up late cannot start. A retry of a PARTIAL transaction
is the exception to the first rule: its first attempt changed something, so it
keeps the old footprint too and falls back to PARTIAL, never to ABORTED. Leases compare clocks of
different machines, but skew can only release or quarantine early; it cannot let
two conflicting applies run.

**Approval.** Approval binds to the plan digest: a SHA-256 over sorted
addresses, actions, changed paths, and keyed digests of planned values. Apply
re-plans and compares. Same digest: proceed, even if unrelated state moved.
Different: PLAN_CHANGED. Plan files hold secrets, so none is stored between
jobs.

**When to apply.** `apply_on: pr` (default) applies before merging, so a failed
apply is fixed in the PR and never reaches the base branch. The reservation is
held until the PR merges; otherwise another PR, whose configuration does not
have the change yet, could plan to undo it. tfbraid merges the PR right after
commit if permitted. `apply_on: merge` applies from the base branch instead, and
landing directly follows commit.

### 13.3 Transaction log schema
[internal/coord/sqlite/schema.sql](internal/coord/sqlite/schema.sql) is the
normative schema. Its principles:
- One `registry` value decides everything; the other tables are history, written
  in the same database transaction. PLANNED and WAITING hold nothing and are not
  recorded.
- Footprint keys, written addresses, digests, and events only. **No attribute
  values**: state can contain any secret, and the log is read more widely.
- `tx_events` is append-only and written before the action it describes.
- `released_seq` orders transactions; state serials do not. A push can advance
  the serial by more than one, and outside writers advance it too.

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
| State bucket, lock table, coordinator | whole state | `*` |
| Provisioners, `local-exec`, `external`, provider actions | one "opaque" domain per state | `w` |
| Anything not listed | the object | `w` |

This table is data: a versioned policy file ships with the binary for AWS, GCP,
and Azure core types, and a repository can override entries. A policy change is
read from the base branch, never from the PR it would affect.

```yaml
# .tfbraid/policy.yaml
version: 1
rules:
  - type: aws_vpc_security_group_ingress_rule
    touches:
      - { attribute: security_group_id, as: aws_security_group, mode: c }
  - type: aws_iam_role
    natural_key: [name]          # two creates with one name collide
  - type: aws_db_instance
    rollback: { delete: irreversible, replace: irreversible }
```

### 13.5 Dry-run verification

**Layer 1, predict (required).** For each write, emit `real:` keys from:
- its own identity: `before_identity` where the plan has it, else ARN, else ID;
- parents named by the policy file, resolved from planned attribute values;
- for creates, the natural key, so two creates of one bucket name collide.

A parent ID that is unknown because this same transaction creates it needs no
key; nobody else can refer to it yet. Provider scope is account, project, or
subscription plus region; if unknown, the provider configuration address.

**Layer 2, observe reads (optional).** An HTTPS proxy with a per-run CA records
calls during plan. It widens R with objects read by data sources and refresh.

**Layer 3, guard writes (optional).** During apply the same proxy maps each
write call to a real ID and compares it with the reservation:
- `observe` (default when the proxy is on): record, and report calls that were
  not predicted as UNPREDICTED_CALL. These become policy-file fixes.
- `enforce`: also refuse a call to an ID reserved by another transaction, before
  it is forwarded. The apply then ends PARTIAL.

Calls the proxy cannot decode are recorded as unknown and never refused. AWS
comes first; the plugin protocol is not intercepted in v1 because it is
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
    AppendEvent(ctx context.Context, txID string, e Event) error
    Events(ctx context.Context, txID string) ([]Event, error)
    Close() error
}
```
Every implementation must pass `internal/coord/coordtest`.

The registry holds the sequence number, active reservations, tickets, and
recently released footprints. All decisions are pure functions of a registry
value, so conflict logic is tested without any backend. If a snapshot is older
than the oldest retained release, the transaction must re-snapshot.

| Implementation | Compare-and-swap |
|---|---|
| SQLite | `BEGIN IMMEDIATE` |
| S3 | `PutObject` with `If-Match`; `If-None-Match: *` to create |
| GCS | `ifGenerationMatch` |
| Azure Blob | `If-Match` on the ETag |
| Postgres | `SELECT … FOR UPDATE` on the registry row |

**Object storage.** Under `tfbraid/v1/<scope>/`:

| Object | Written |
|---|---|
| `registry.json` | only with `If-Match`; also holds the IDs of the last 64 swaps |
| `probe.json` | once, after the registry |
| `tx/<id>/lease.json` | by heartbeats |
| `tx/<id>/events/<n>.json` | one per event, with `If-None-Match: *` |
| `tx/<id>/record.json` | before a swap that prunes the transaction |

- **Lost responses.** An SDK repeats a write whose response was lost, and the
  repetition gets 412 because the first attempt succeeded. Taking that for a
  conflict would leave a reservation that nobody knows they hold. So every write
  carries a random ID, and after a 412 the object is read back to look for it.
  The ID also makes every ETag unique, so an old version never matches again.
- **409.** S3 answers this when writes collide. Nothing was stored and the
  condition may still hold, so the same write is repeated.
- **Stores that ignore conditions** would void G1. Opening the coordinator sends
  two writes that must be refused, and stops if either is accepted. This cannot
  show that the store checks and writes atomically; the store must promise it.
- **Deleted registry.** If `probe.json` exists without the registry, opening
  fails. Starting empty would forget who holds what. Exclude the prefix from
  lifecycle rules that expire current objects.
- **Permissions:** `s3:GetObject` and `s3:PutObject` on the prefix, and
  `s3:ListBucket`. Without the last, S3 reports missing objects as 403.

The SQLite implementation came first, S3 second; Postgres follows in Phase 2.

**Versions.** Terraform >= 1.6 and OpenTofu >= 1.6. CI runs the assumption checks
and contract tests on 1.6 and the three newest minors of each. An untested newer
version warns on `plan` and is refused on `apply` unless
`allow_untested_engine: true`. Merging refuses any state whose `version` is not
4. HCP Terraform remote execution is not supported in v1: the plan must run where
tfbraid runs.

**Running the engine.** `TF_CLI_ARGS` and `TF_CLI_ARGS_plan` may only hold options
that do not change what a plan covers, such as `-var-file`; anything else,
`-target` above all, is refused. `TF_DATA_DIR` is ignored, because workspaces run
in parallel. Engines write plan files with mode 0644, so tfbraid creates the file
first, with 0600.

### 13.7 Workspace, commit, and landing

**Private workspace.** A checkout of the head configuration plus a generated
override file replacing the backend with a local one, seeded with the snapshot.
The original workspace name is kept through `TF_WORKSPACE`, so
`terraform.workspace` keeps its value **[A11]**. Because the plan and the apply both use
this private state, unrelated commits cannot make the saved plan stale.

**Journal.** `apply -json` reports the start and end of each resource, including
its new ID. Both are appended to the log as they happen.

**Commit.**
```
loop:
  theirs = state pull
  for each instance in W:
      if theirs[i] != snapshot[i]:  stop, FOREIGN_WRITE -> QUARANTINED
  merged = theirs with instances of W replaced by ours
  merged.serial = theirs.serial + 1
  state push merged       # refused if state moved: loop
log COMMITTED
```
- Instances are keyed by module, mode, type, name, index key, and deposed key,
  and copied whole.
- Data source instances refreshed by this plan are copied; they are caches.
- `check_results` are taken from theirs and recomputed by reconciliation.
- Outputs are left as theirs.
- A failed apply commits what did happen, tainted instances included, then
  becomes PARTIAL. State must always follow reality.
- A crash between push and log write is harmless: `recover` finds the instances
  already equal to ours and records COMMITTED.
- A process that is quarantined because its lease ran out, but is alive and
  was not taken over, finishes: it commits and records COMMITTED or PARTIAL.

**Landing.** After the PR merges, if any output's dependencies include an
address in W, plan the base branch with `-refresh=false`, targeting that
output's dependencies. If the plan changes no resource, apply it to settle the
output **[A8b, A8c]**. If it would change one, another transaction is still in
flight and will settle the output when it lands. Then release.

**Recover.** The private state of a lost process is gone, so `recover` works
from the journal and from reality, and changes no real resource. In a private
workspace with the configuration that was applied, it reads the written
instances that the state knows again, which covers updates and deletes whether
they finished or not; imports each object whose creation ended, by the ID in the
journal; and commits the result like an apply. A creation without a recorded
end, or an import that the provider refuses, is IN_DOUBT: the transaction stays
QUARANTINED and a person decides. Otherwise it becomes COMMITTED if a plan of
its writes has nothing left to do, and PARTIAL if a retry has to finish it.
Recover takes the transaction over first, so that the lost process, should it
only be slow, cannot record an end later.

**Failure modes.**

| Failure | Detected by | Result |
|---|---|---|
| Crash before APPLYING | lease expiry | released automatically |
| Crash during apply | lease expiry | QUARANTINED; `recover` refreshes journalled IDs, then commits |
| Create started, no result journalled | `recover` | IN_DOUBT: look up by natural key, else ask a human. Never re-create blindly |
| Provider error | exit status | PARTIAL; retry or roll back |
| Outside write in range | commit check | FOREIGN_WRITE, quarantined |
| Coordinator unreachable | any call | before apply: stop. During: finish the apply, retry the log, quarantine if it stays down |
| State backend unreachable at commit | push error | stays APPLIED and reserved; ours is saved for `recover` (for now unencrypted, beside the root module) |

### 13.8 Rollback

1. Refuse if a later transaction read or wrote what X wrote (DEPENDENT_TX), and
   list them newest first so that they can be rolled back in order.
2. Build the base branch with X's diff reverted. If X has not merged yet, use
   the base branch as is.
3. Run it as an ordinary transaction with `kind: rollback`. If X still holds its
   reservation, the rollback takes it over.
4. Compare resulting instance digests with X's before-digests. Report
   differences such as a new ID after re-creation.

| Forward action | Class | Undo |
|---|---|---|
| create | reversible; `lossy` if the type stores data | delete |
| update | reversible, unless the policy marks the attribute one-way | update |
| replace | lossy: new identity | replace |
| delete | lossy; `irreversible` for data stores | create, empty |
| opaque effect | irreversible | none |

The class is shown in the plan comment, before apply, when it can still change
the decision. Lossy rollback needs `--accept-loss=<address>` per address.

### 13.9 Reconciliation and measurement

Runs on a schedule (default daily) and after any QUARANTINED or PARTIAL.
- **State differs from reality**: commit refreshed instances. No cloud writes,
  so it is automatic.
- **Config differs from reality**: changes infrastructure, so it opens a repair
  PR and never applies by itself.
- **Attribution**: latest transaction since the last verified position that
  wrote or read the address, else a provider call observed by layer 3, else
  "outside change".

Metrics, all computed from the log:

| Metric | Definition | Starting threshold |
|---|---|---|
| Block rate | applies that waited or were refused / applies | < 20% |
| Conflict rate | plans invalidated after planning / applies | < 10% |
| Drift repair rate | landed txs later found responsible for drift / landed txs | < 1% |

These are starting values to be revised with trial data, not measured results.
This sets the threshold ADR 0002 left open: if the drift repair rate is 1% or
more over the last 28 days with at least 100 landed transactions, tfbraid
switches to `mode: strict` and reports it. Strict mode makes `c` behave as `w`
and unknown types exclusive per type. A person switches it back.

### 13.10 Security

| Threat | Measure |
|---|---|
| Planning runs PR-supplied code (providers, `external`) | Plan job uses read-only credentials; fork PRs are not planned without approval |
| Unreviewed apply | Apply needs approval bound to the plan digest; separate role |
| PR weakens its own checks | `.tfbraid/` is read from the base branch |
| Secrets in log or reports | No attribute values stored; paths and keyed digests only. Digest key is held in the coordinator, so that low-entropy values cannot be guessed from a published report |
| Secrets in saved plan or private state | Runner-local, mode 0600, deleted at exit; never uploaded as an artifact |
| Prompt injection through reports | Agents branch on `code`; names from the PR appear only in data fields, never in `command` unescaped |
| Proxy sees credentials in transit | Runs in the job, per-run CA, loopback only; stores operation and ID, not headers or bodies |
| Forged reservations | Coordinator prefix writable only by the apply role |

### 13.11 Interface

| Command | Effect |
|---|---|
| `tfbraid plan` | Steps 1–3. Reserves nothing; forecasts conflicts |
| `tfbraid apply [--wait 15m]` | Steps 4–6, and 7 if the PR can be merged |
| `tfbraid land <tx>` | Settle outputs and release, after a merge |
| `tfbraid rollback <tx>` | 13.8 |
| `tfbraid recover <tx>` | Resolve QUARANTINED |
| `tfbraid reconcile` | 13.9 |
| `tfbraid status [<tx>]` | Active reservations and queue |
| `tfbraid export` | Metrics (Section 15) |

`tfbraid plan` plans the commit `-head` merged into `-base`, in the root module
`-dir`, which must be initialized because the state is read through its backend.
`-coordinator` is `s3://bucket/prefix` or `sqlite:path`; without it, the report
has no forecast and no transaction. A plan job opens the coordinator read-only.
`-json` prints the report, and `-markdown file` writes the pull request comment.
Inputs that git does not track, such as an ignored `terraform.tfvars`, are not in
the private workspace: pass them through the environment.

`tfbraid apply` takes the same options, and `-digest` with the digest that was
approved or `-auto-approve`, `-wait`, `-actor kind:name`, and `-tx` to continue a
PARTIAL transaction; without `-tx`, the PARTIAL transaction of the same `-pr` is
continued. `tfbraid land` takes a transaction or `-pr`, and runs in the root
module at the base branch after the merge. `tfbraid recover <tx>` brings the
state up to date for a QUARANTINED transaction (13.7); `-show` only reports what
the journal knows, and `-release` ends the transaction once a person has made
sure that the state matches reality. `apply -lease` sets how long a process may
be silent before it counts as lost.

Exit codes: 0 ok, 1 error, 3 blocked (safe to retry), 4 needs attention
(PARTIAL, QUARANTINED), 5 unsupported. 2 is unused because Terraform gives it
another meaning.

Every command takes `--json` and prints one report following
[docs/spec/report.schema.json](docs/spec/report.schema.json)
([example](docs/spec/examples/blocked.json)). A blocked report names the
conflicting keys, the transaction holding them, and ordered next actions. For
`split` it lists the addresses to move out, so that an agent can ship the rest
now.

```yaml
# .tfbraid/config.yaml — every field is optional
version: 1
engine: auto                 # terraform | tofu | auto
coordinator: auto            # sqlite | s3 | gcs | azblob | postgres | auto
apply_on: pr                 # pr | merge
mode: aggressive             # aggressive | strict
proxy: off                   # off | observe | enforce
allow_untested_engine: false
```

`auto` picks object storage matching the state backend, and SQLite only for a
local backend. In CI with separate runners, SQLite is refused.

### 13.12 Code layout

| Package | Responsibility | Depends on |
|---|---|---|
| `cmd/tfbraid` | CLI | all |
| `internal/footprint` | keys, modes, conflict function | nothing |
| `internal/registry` | reservation, fairness, state transitions; pure | footprint |
| `internal/coord` | Coordinator interface, retry loop, conformance tests | registry |
| `internal/coord/{sqlite,s3,…}` | Coordinator implementations | coord |
| `internal/engine` | run terraform/tofu, parse plan JSON and events | — |
| `internal/discover` | plan difference, HCL symbols, read set | engine, footprint |
| `internal/verify` | real IDs, policy file | footprint |
| `internal/state` | merge, digests, push loop | engine |
| `internal/tx` | orchestration of 3.0 | the above |
| `internal/report` | JSON report, PR comment | — |

`footprint` and `registry` hold the safety argument and do no I/O, so property
tests can explore interleavings quickly.

## Appendix: References

### Prior art and tools
- Stategraph — state as PostgreSQL dependency graph, resource-level locking,
  parallel applies, multi-state transactions. https://stategraph.com/terraform-saas
  Docs: https://stategraph.com/docs/get-started/how-it-works
  OSS: https://github.com/stategraph/stategraph
  Velocity launch log: https://stategraph.com/blog/engineering-log-velocity-launch-day
- Atlantis, HCP Terraform, Spacelift, env0, Scalr, Digger, Terrateam — TACOS
  (Terraform Automation and Collaboration Software): safe serialization of
  plan/apply. Comparison: https://www.harness.io/blog/best-terraform-cloud-alternatives-and-terraform-automation-tools
- tfmerge — existing state-file merge tool (name conflict avoided).
- TerraWeave (PyPI) — existing Terraform Python wrapper (name conflict avoided).
  https://pypi.org/project/terraweave/

### Research
- Déjà vu? Redundant Dependencies in Terraform (CONFLANG 2026, ASE 2026).
  Redundant explicit dependencies in 17% of repositories over-constrain plans.
  https://conf.researchr.org/details/ase-2026/conflang-2026-papers/2/D-j-vu-Redundant-Dependencies-in-Terraform
- Prevalence of Cross-File Dependencies in Terraform and Their Resolution by
  Security Scanners (preprint, Sep 2026). Cross-file/module dependencies in
  34.7% of repositories; inter-module flow resolution is feasible.
  https://europepmc.org/article/PPR/PPR1323788
- TerraDS: A Dataset for Terraform HCL Programs (MSR 2025).
  https://dl.acm.org/doi/10.1109/MSR66628.2025.00101
- TerraRepair: A Tool-Grounded LLM Agent for Infrastructure-as-Code Repair
  (ESEM 2026). Dependency-graph retrieval + provider schema grounding.
  https://drops.dagstuhl.de/entities/document/10.4230/LIPIcs.ESEM.2026.68
- Tracking State Footprints: How Agents Can Transact (PVLDB 2027 vision).
  Agent read/write footprints and transactional guarantees for multi-agent
  systems. https://arxiv.org/pdf/2610.03140
- A Transaction Log for Source Control; Machine-Checked Batch Landing
  (2026). Transactions with read/write sets, optimistic concurrency,
  three-way merge, serializability.
  https://yonedarepo-research.vercel.app/papers/transaction-log-source-control.pdf
  https://yonedarepo-research.vercel.app/papers/machine-checked-batch-landing.pdf
- Trustworthy AI in the Agentic Lakehouse (2025). MVCC mental model for
  agent-first systems. https://arxiv.org/html/2511.16402

### Terraform internals
- Terraform JSON output format (plan/state): `terraform show -json`,
  `terraform providers schema -json`.
- State locking, saved-plan staleness, and `-target` risks: see Sections 1, 4, 5.

## 14. Repository Operations

### Visibility and access
- Repository is public, MIT licensed.
- Branch protection on main: PR required, CI green, no force push.
- CODEOWNERS review for DESIGN.md, policy files, and merge logic.

### CI
- GitHub Actions: build, vet, test, contract tests per Terraform/OpenTofu
  minor version, Docker image build.
- Third-party actions are pinned to a commit; Dependabot updates them.

### Release
- Semantic versioning; tag `vX.Y.Z` triggers release.
- Release artifacts: Linux/macOS/Windows binaries, Docker image to GHCR,
  GitHub Action version tag (`v1` moving tag plus pinned `vX.Y.Z`).
- Changelog generated from conventional commits; breaking changes called out.

### Security
- SECURITY.md with private vulnerability reporting.
- No credentials in repo, issues, or logs; transaction logs redact secrets.
- Dependency updates via Dependabot; supply-chain checks in CI.

### Community and governance
- Issue/PR templates; design changes start as issues referencing DESIGN.md.
- ADRs in docs/adr/ for significant decisions.
- Name/trademark/domain availability checked before public launch campaigns.

### CI workflow specification
File: `.github/workflows/ci.yml`, triggers: push to main, pull requests.
Jobs:
- `build`: checkout, setup-go (stable), `go build ./...`, `go vet ./...`
- `test`: `go test ./...` with race detector
- `contract`: `spikes/assumptions/check.sh` on 1.6 and the three newest minors
  of Terraform and OpenTofu; format contract tests join it with their packages
- `docker`: build Docker image, smoke-test `tfbraid --help`
CodeQL (separate file): Go and workflow files, on the same triggers and weekly.
The ruleset of main requires its results.
Release workflow (separate file): on tag `vX.Y.Z`, build release binaries,
push Docker image to GHCR, update Action tags.

### Market research (last 12 months, as of Dec 2026)
- IaC market: about USD 1.2–1.5B in 2025–2026, CAGR about 22% to 2033–2035
  (Grand View Research; Emergen Research). Terraform holds an estimated
  60–70% share of multi-cloud provisioning (UK CMA, 2024) and is used by
  85% of Fortune 500 companies; IBM acquired HashiCorp for USD 6.4B (Feb 2025).
- Pain evidence, 2026: team state-management guides list lock contention,
  concurrent pipelines on one state, and stuck locks among the standard
  production failure modes (SquareOps, May 2026, 50+ production environments);
  multiple 2026 guides exist solely for "Error acquiring the state lock"
  recovery (Medium, Nov 2026; Oxid, 2026). Oxid itself implements per-resource
  locking, and Stategraph sells parallel applies as an enterprise tier
  (USD 25,000/year) — independent products converging on the same pain.
- AI multiplier: agent-footprint and transactional source-control research
  (2026–2027) frames parallel AI writers as a transaction-coordination
  problem; IaC is explicitly named as a domain where lost updates are costly.
- Value hypothesis: delivery-time reduction for teams/agents sharing one
  state, without state splitting or enterprise SaaS. Willingness-to-pay
  signal: Stategraph enterprise pricing and TACOS market (Spacelift, env0,
  Scalr) show budgets exist; tfbraid targets the self-hosted OSS segment
  those products leave open.
Sources: https://www.grandviewresearch.com/industry-analysis/infrastructure-as-code-market-report
https://www.emergenresearch.com/industry-report/infrastructure-as-code-market
https://gitnux.org/infrastructure-as-code-industry-statistics/
https://squareops.com/blog/terraform-state-management-best-practices-team-cicd/
https://oxid.sh/guides/terraform-state-lock-stuck

### Homegrown workarounds and in-house ingenuity (domestic and international)
- PKSHA (Japan, Zenn 2026): shared dev environment where parallel branch
  applies destroyed each other's resources; `-target` could not scope impact
  tightly enough. Workaround: a verification branch (`develop-preview`) that
  merges all features into one desired state, plus GitHub Actions
  `concurrency` groups to serialize applies. Serialization remains.
  https://zenn.dev/pksha/articles/terraform-multi-user-apply-conflict
- Terragrunt / Atmos (Gruntwork, since 2016): split into many small states
  with independent locks and orchestrate them; widely adopted precisely
  because one state cannot parallelize. Cross-state wiring becomes manual.
- State splitting by blast radius (common 2026 guidance): stacks per
  platform/data/app, `terraform_remote_state` or SSM parameters between them;
  reported ~10x plan-time reduction, at the cost of manual dependency wiring.
  https://axiointelligence.com/blog/iac_that_survives_the_team
- One tfstate per stack with parameterized pipelines (2026): pipeline chooses
  stacks to run; unselected stacks are untouched. More moving parts.
  https://www.rezendesfelipe.com/en/blog/en-us/2026-11-21/pipeline-parameters-choose-what-to-provision/
- Oxid: per-resource locking with lock renewal/expiry, built independently.
  https://oxid.sh/guides/terraform-state-lock-stuck
- Stategraph engineering logs (2025–2026): argument that state splitting,
  Terragrunt, CI queues, and full replans are all workarounds for one defect —
  flat state behind a global lock.
  https://stategraph.com/blog/terraform-best-practices-are-bullshit
  https://stategraph.com/blog/stategraph-vs-terragrunt

## 15. Research Potential

### Novelty hypothesis
Formalizing parallel IaC editing as transactions with read/write footprints,
validated by optimistic concurrency control, dry-run verification against
real provider API calls, and reconciliation-guaranteed eventual consistency.
Prior work proposes agent footprints conceptually (PVLDB 2027) and
transactional source control (2026); applying and evaluating this on a real
Terraform state/provider system appears unoccupied.

### Research questions
1. Footprint extraction accuracy: over/under-approximation rate of impact
   closure vs full-plan ground truth.
2. Conflict-detection completeness: how much real-resource contention dry-run
   verification catches beyond address-level overlap.
3. Parallelism gain from treating redundant explicit dependencies as soft
   (ordering-only) edges, building on CONFLANG 2026 findings.
4. Operational metrics: block rate, conflict rate, drift repair rate under
   synthetic parallel AI-generated PR workloads.

### Evaluation plan
Phase 0 spikes produce the first numbers; TerraDS and public Terraform
corpora provide realistic configurations. Candidate venues: IaC workshops
(e.g. CONFLANG) and empirical software engineering tracks.

### Measurement metadata
The transaction log retains metadata sufficient to compute and publish:
- block rate, conflict rate, drift repair rate (per Section 15)
- plan/apply latency per transaction and queue wait avoided
- footprint sizes (read/write set cardinality), closure widening events
- actor type (human vs AI agent), PR reference, Terraform/OpenTofu version
- dry-run findings: planned vs observed API calls, real-ID contention caught
Metadata stays local by default; any aggregate sharing is opt-in, anonymized,
and excludes resource names, account IDs, and state contents.

### Metadata export (bounded scope)
Export is a thin, optional layer; tfbraid does not become an analytics
platform.
- GitHub Actions: emit a JSON summary as a workflow artifact and a PR comment
  table (block/conflict/drift counts, latency). No external service required.
- Self-hosted: optional `tfbraid export --format json|prometheus` CLI and a
  read-only `/metrics` endpoint on the coordinator when it runs; otherwise
  file export only.
- No built-in dashboards, no hosted aggregation, no telemetry phone-home.
  Aggregation and visualization belong to the user's existing stack
  (e.g. Prometheus/Grafana, BigQuery, spreadsheets).
