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

### 3.1 Impact range from diff
Parse the PR diff of tf files to find changed resources, modules, and variables.
Close the impact range over the dependency graph (upstream and downstream) using
`terraform graph` and plan JSON (`terraform show -json`).

### 3.2 Virtual state plan
Plan against a virtual state that already includes in-flight parallel changes,
not only the base state. Range-external resources use cached state; refresh is
limited to the impact range.

### 3.3 Dry-run verification
Before any real API call, extract the set of planned API operations and the real
resource IDs they touch. If two in-flight transactions touch the same real
resource, block one of them. Provider calls are observed via proxy where possible;
otherwise inferred from plan JSON.

### 3.4 Partial apply and state merge
Apply only the impact range. Record the result as a per-resource diff in a
transaction log, then three-way merge (base / A / B) into the state at resource
address granularity. Same-address conflicts are surfaced to a human.

### 3.5 Rollback
Each transaction stores its inverse diff. Rollback generates a partial apply that
returns the range to its previous state. Resources whose side effects cannot be
undone are explicitly marked non-rollbackable.

### 3.6 Reconciliation
A periodic full plan detects drift and missed dependencies from partial applies,
and repairs state. Eventual consistency rests on this loop.

### 3.7 Blocking policy
Block (serialize) when impact ranges overlap, shared resources (IAM, VPC, DNS)
are touched, or the dependency closure cannot be computed confidently. Blocking
is the exception; parallel execution is the default. The design leans aggressive,
with dry-run verification as the safety net.

## 4. Hard Problems and Trade-offs

- Dependency closure accuracy: module outputs, data sources, and implicit
  references. Conservative closure reduces parallelism; aggressive closure risks
  incidents. Dry-run verification mitigates but does not eliminate this.
- Provider side effects: real API calls may contend even when state ranges are
  disjoint. Shared real resources must be detected.
- Partial failure: real environment advances while state does not. The
  transaction log enables retry and rollback decisions.
- Terraform internal formats: state and plan JSON are internal specifications;
  version upgrades may break tfbraid. Pin and test per version.

## 5. Alternatives Considered

- State splitting: correct but granularity-limited; complementary, not a substitute.
- Existing TACOS: safe serialization; does not shorten delivery time.
- `-target` partial apply alone: bypasses dependency checks; unsafe without the
  merge, log, and reconciliation layers above.

## 6. Validation Plan

1. Prototype impact-range extraction on a sample repository; measure closure
   accuracy against full plan results.
2. Prototype state three-way merge with synthetic parallel diffs, including
   same-address conflicts.
3. Dry-run observation prototype against one provider (AWS) via proxy.
4. End-to-end trial on a non-production state with two AI-generated PRs touching
   disjoint resources; verify merge, rollback, and reconciliation.

## 7. Open Questions

- How to observe provider API calls reliably across providers?
- What is the minimal transaction log schema for rollback?
- Which shared-resource classes must always block?

## 8. Sequence Diagrams

### 8.1 Parallel plan/apply (disjoint ranges)

```mermaid
sequenceDiagram
    participant AI1 as AI/PR A
    participant AI2 as AI/PR B
    participant TB as tfbraid
    participant TF as Terraform
    participant API as Cloud API
    participant ST as State + Tx Log
    AI1->>TB: PR diff (tf files)
    AI2->>TB: PR diff (tf files)
    TB->>TB: impact range closure (graph + plan JSON)
    TB->>TB: ranges disjoint -> parallel OK
    par Plan A
        TB->>TF: plan vs virtual state (range A)
        TF-->>TB: plan JSON A
    and Plan B
        TB->>TF: plan vs virtual state (range B)
        TF-->>TB: plan JSON B
    end
    TB->>TB: dry-run check: planned API calls touch disjoint real IDs
    par Apply A
        TB->>API: apply range A
        API-->>TB: result A
    and Apply B
        TB->>API: apply range B
        API-->>TB: result B
    end
    TB->>ST: record tx A, tx B (per-resource diffs)
    TB->>ST: three-way merge into state
    ST-->>TB: merged state (serial+1)
```

### 8.2 Blocking (overlapping ranges)

```mermaid
sequenceDiagram
    participant AI1 as AI/PR A
    participant AI2 as AI/PR B
    participant TB as tfbraid
    AI1->>TB: PR diff
    TB->>TB: range A in-flight
    AI2->>TB: PR diff
    TB->>TB: range B overlaps A or shared resource
    TB-->>AI2: blocked (queued until A completes)
    TB->>TB: A completes, merge done
    TB->>TB: re-plan B vs new virtual state
    TB-->>AI2: unblocked, plan result
```

### 8.3 Rollback

```mermaid
sequenceDiagram
    participant OP as Operator/AI
    participant TB as tfbraid
    participant API as Cloud API
    participant ST as State + Tx Log
    OP->>TB: rollback tx X
    TB->>ST: load tx X inverse diff
    TB->>TB: check later txs touching same addresses
    alt no dependent tx
        TB->>API: partial apply inverse range
        API-->>TB: result
        TB->>ST: record rollback tx, merge state
    else dependent tx exists
        TB-->>OP: conflict report (dependent tx list)
    end
```

### 8.4 Reconciliation

```mermaid
sequenceDiagram
    participant TB as tfbraid
    participant TF as Terraform
    participant ST as State + Tx Log
    loop periodic
        TB->>TF: full plan (refresh all)
        TF-->>TB: drift diff
        alt drift found
            TB->>ST: repair state / open repair tx
            TB->>TB: attribute drift to tx or external change
        else clean
            TB->>TB: mark state verified at serial N
        end
    end
```

## 9. Technology Candidates

| Area | Candidates | Notes |
|---|---|---|
| Implementation language | Go, Rust | Go matches Terraform ecosystem and plugin protocol; Rust for safety in merge logic |
| HCL parsing | hashicorp/hcl (Go), hcl-rs | Diff-to-resource mapping needs HCL AST |
| Dependency graph | `terraform graph` DOT output, plan JSON `configuration` section | Plan JSON is more stable than DOT |
| State merge | Custom JSON three-way merge keyed by resource address | Must handle `serial`, `lineage`, instance keys (`count`/`for_each`) |
| Transaction log store | SQLite (local), Postgres (shared), append-only files in object storage | Start SQLite; shared deployment needs Postgres |
| Provider call observation | HTTP proxy (mitmproxy-style, custom Go proxy), Terraform plugin protocol interception | Proxy is provider-agnostic; plugin protocol is precise but version-sensitive |
| Dry-run inference | Plan JSON `resource_changes` + provider schema (`terraform providers schema -json`) | Fallback when proxy observation is unavailable |
| Queue / coordination | Postgres advisory locks, Redis, etcd | Range-overlap check needs atomic compare-and-register |
| CI integration | GitHub Actions, Atlantis-style PR comments, Digger-style orchestrator | Start with GitHub Actions |
| Testing | LocalStack, moto, `terraform-plugin-testing` acceptance framework | Synthetic parallel PRs against emulated AWS |
| Observability | OpenTelemetry traces per transaction | Essential for attributing drift and failures |

### Recommended starting stack
Go + hashicorp/hcl + plan JSON + SQLite transaction log + GitHub Actions.
Add Postgres and proxy observation when moving from prototype to shared use.

## 10. Prior Art: Stategraph

Stategraph addresses the same core problem: state as a dependency graph in
PostgreSQL, subgraph-scoped plan/apply, resource-level locking so disjoint
changes apply in parallel in one state, overlapping changes rejected at commit,
multi-state atomic transactions, drift detection, and PR orchestration.
It ships as OSS (MPL-2.0, self-hosted orchestration) plus a Cloud/Enterprise
offering where Infrastructure as a Database is the paid tier.

This validates the problem and the direction. tfbraid must therefore
differentiate rather than re-implement the same product.

## 11. Differentiation

1. **Lightweight, self-hosted, OSS-first.** No SaaS dependency, no enterprise
   tier for the core parallel-apply capability. A single binary plus SQLite for
   small teams; Postgres only when shared coordination is needed.
2. **Dry-run verification before real API calls.** Extract planned API
   operations and touched real resource IDs, and block on real-resource
   contention, not only on state-address overlap. This catches shared-resource
   conflicts that graph closure alone can miss, and enables a more aggressive
   parallelism policy.
3. **Transaction-level rollback.** Every transaction stores its inverse diff;
   rollback is a first-class operation with dependent-transaction conflict
   reporting, and explicit marking of non-rollbackable side effects.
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

### Minimal components (single team / prototype)
- tfbraid binary (single static binary, Go)
- Terraform or OpenTofu CLI on PATH
- Existing remote state backend (S3/GCS/Azure) — unchanged
- SQLite transaction log file
- GitHub Actions workflow (or any CI) invoking the CLI

No server, no database service, no SaaS account required.

### Shared components (multi-team / high concurrency)
- Postgres for transaction log and atomic range registration
- Optional long-running coordinator service for queueing and audit
- Object storage for plan artifacts and dry-run records

### Distribution
- Docker image: `ghcr.io/yusukensanta/tfbraid` with Terraform/OpenTofu included
- GitHub Action: `yusukensanta/tfbraid-action` for one-step CI adoption
- Release binaries for Linux/macOS/Windows via GitHub Releases
- Homebrew tap as a later convenience

Adoption target: from zero to first parallel plan in under 1 minute using
the GitHub Action or Docker image, with no state migration.

## 13. Detailed Design Decisions

Informed by recent research: redundant explicit dependencies are common in
Terraform (17% of repositories) and over-constrain plans (CONFLANG 2026);
cross-file/module dependencies are common (34.7% of repositories) and scanners
can resolve most inter-module flows (2026 preprint); agent coordination is
increasingly framed as transactions with read/write footprints and optimistic
concurrency (PVLDB 2027 vision; transactional source-control model, 2026).

### 13.1 Impact-range closure algorithm
- Build the dependency graph from plan JSON `configuration` expressions plus
  HCL AST references; do not rely on DOT graph output alone.
- Seed set: resources/modules/variables changed in the tf diff.
- Closure: downstream dependents (values flow) plus upstream providers of
  changed attributes; traverse module boundaries via input/output bindings.
- Treat redundant explicit `depends_on` edges as soft: they order execution
  but do not by themselves expand the write set. Record them as ordering-only
  edges to avoid over-blocking.
- Data sources: read-set only, unless the data source reads a resource in
  another transaction's write set, in which case it joins the read set for
  conflict detection.
- Unknown/dynamic references (dynamic blocks, `for_each` over computed values):
  widen to the enclosing module; if still uncertain, block.

### 13.2 Transaction model and internal representation
Each change is a transaction with a declared footprint:
- `read_set`: resource addresses + attribute paths read (incl. data sources)
- `write_set`: resource addresses created/updated/deleted
- `ordering_edges`: soft dependencies that do not conflict
- `base_serial`: state serial the plan was computed against
- `inverse_diff`: per-resource before/after for rollback
- `actor`: human or AI agent identity, PR reference, timestamps

Concurrency control is optimistic: transactions execute in parallel and
validate at commit. Validation fails (block/retry) iff write sets intersect,
or one transaction's read set intersects another's committed write set since
its base serial. This mirrors optimistic concurrency in transactional
source-control models and agent-footprint research.

State representation: resource-address-keyed records derived from tfstate,
stored alongside the transaction log. The tfstate file remains the exchange
format with Terraform; tfbraid's log is the source of truth for history,
rollback, and audit. Merge is three-way at resource-instance granularity
(address + instance key), then attribute granularity for same-instance
non-overlapping attribute changes.

### 13.3 Transaction log schema (minimal)
Tables: `transactions(id, actor, pr_ref, base_serial, status, created_at,
committed_at)`, `tx_writes(tx_id, address, instance_key, action, before_json,
after_json)`, `tx_reads(tx_id, address, attribute_path)`,
`tx_api_calls(tx_id, provider, operation, real_resource_id, observed_at)`.
SQLite first; identical schema on Postgres for shared coordination, with
advisory locks for atomic range registration.

### 13.4 Shared-resource classification
- Always block: IAM policies/roles, VPC/subnet/route tables, DNS zones,
  KMS keys, state backend resources themselves.
- Conditional: security groups, load balancer listeners, autoscaling groups —
  parallel only if dry-run shows disjoint real IDs / rule sets.
- Parallel by default: leaf resources (instances, buckets, queues, records)
  with disjoint addresses and disjoint real IDs.
Classification is data-driven: a versioned policy file, overridable per repo,
with defaults shipped for AWS/GCP/Azure core resource types.

### 13.5 Provider call observation
Primary: HTTP proxy observation of provider API calls during apply, recording
operation + real resource ID per transaction. Fallback: inference from plan
JSON `resource_changes` plus provider schema. Plugin-protocol interception is
rejected for v1: precise but version-sensitive. Dry-run validation compares
planned/observed call sets across in-flight transactions before commit.

### 13.6 Version policy
Support Terraform >= 1.6 and OpenTofu >= 1.6 initially. State/plan JSON format
changes are guarded by contract tests per minor version in CI; unsupported
versions fail loudly rather than merging incorrectly.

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
- CI workflow file must be added by a maintainer with workflow scope.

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

### CI workflow specification (to be added by maintainer)
File: `.github/workflows/ci.yml`, triggers: push to main, pull requests.
Jobs:
- `build`: checkout, setup-go (stable), `go build ./...`, `go vet ./...`
- `test`: `go test ./...` with race detector
- `contract`: matrix over Terraform/OpenTofu minor versions (>= 1.6);
  state/plan JSON format contract tests
- `docker`: build Docker image, smoke-test `tfbraid --help`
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
