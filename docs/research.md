# Research and market notes

Background for the design in [DESIGN.md](DESIGN.md): what exists, what the
market looks like, and what could be studied. None of this is needed to use or
change tfbraid.


## Prior art and tools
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

## Research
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

## Terraform internals
- Terraform JSON output format (plan/state): `terraform show -json`,
  `terraform providers schema -json`.
- State locking, saved-plan staleness, and `-target` risks: see Sections 1, 4, 5.


## Market research (last 12 months, as of Dec 2026)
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

## Homegrown workarounds and in-house ingenuity (domestic and international)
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


## Research potential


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
- block rate, conflict rate, drift repair rate (docs/DESIGN.md 13.9)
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
