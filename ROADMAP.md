# Roadmap

Design: complete, see DESIGN.md. Pass criteria for Phase 0 are in Section 6.

## Phase 0: Validation spikes
- [x] Terraform/OpenTofu behaviours the design relies on (`spikes/assumptions`)
- [x] Model of the conflict rule (`spikes/footprint-model`)
- [ ] Footprint from plan difference; accuracy against full plans
- [x] Conflict function and registry, property-tested over random change groups
- [ ] Commit protocol under crashes at every state transition
- [ ] Real-ID prediction for AWS against observed calls (moto)

## Phase 1: MVP
One PR each, in this order; every step is usable or testable alone.
- [x] CI workflow, Go module, Dockerfile that fails when the build fails
- [x] `footprint` and `registry` packages
- [x] SQLite coordinator
- [x] Object storage coordinator (S3)
- [ ] `tfbraid plan` with JSON report and PR comment
  - [x] Run the engine and read its plans
  - [ ] Footprint from plan difference in private workspaces
  - [ ] Report and PR comment
- [ ] `tfbraid apply` and `land`: private workspace, journal, commit loop
- [ ] `tfbraid recover`
- [ ] `tfbraid reconcile` and metrics
- [ ] `tfbraid rollback`
- [ ] AWS policy file: contention domains, natural keys, rollback classes
- [ ] GitHub Action

## Phase 2: Shared use
- [ ] GCS, Azure Blob, and Postgres coordinators
- [ ] Proxy: `observe`, then `enforce`
- [ ] Per-agent audit trail and RBAC
- [ ] OpenTelemetry traces, `tfbraid export`

## Phase 3: Hardening
- [ ] GCP and Azure policy files
- [ ] Commit batching, if trials show commits limit throughput
- [ ] Coordination scope spanning several states
