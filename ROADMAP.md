# Roadmap

Design: see [docs/DESIGN.md](docs/DESIGN.md); its first section says what is built.
Pass criteria for Phase 0 are in its Section 6.

## Phase 0: Validation spikes
- [x] Terraform/OpenTofu behaviours the design relies on (`spikes/assumptions`)
- [x] Model of the conflict rule (`spikes/footprint-model`)
- [x] Footprint from plan difference, checked against the engine: random pairs
      of changes that are judged conflict-free are both applied and must converge
- [x] Conflict function and registry, property-tested over random change groups
- [ ] Commit protocol under crashes at every state transition
- [ ] Real-ID prediction for AWS against observed calls (moto)

## Phase 1: MVP
One PR each, in this order; every step is usable or testable alone.
- [x] CI workflow, Go module, Dockerfile that fails when the build fails
- [x] `footprint` and `registry` packages
- [x] SQLite coordinator
- [x] Object storage coordinator (S3)
- [x] `tfbraid plan` with JSON report and PR comment text. Not yet:
  - [ ] Plan again when the refresh changes a value that the first plans read
        (13.1 step 5); for now the report says DRIFT_IN_RANGE
  - [ ] Real IDs and the policy file, so no `real:` keys and rollback classes
        from the action alone
  - [ ] `.tfbraid/config.yaml`; options and environment variables only
  - [ ] HCP Terraform `cloud` blocks, git submodules, files marked export-ignore
- [x] `tfbraid apply`, `land`, and `status`. Not yet:
  - [ ] Merging the pull request after the apply; `apply_on: merge`
  - [ ] Encrypting the state that is kept when the backend refuses a push
  - [ ] Copying refreshed data source instances at commit
- [x] `tfbraid recover`: reads the resources again, imports what was created
      with a journalled ID, and commits. Not yet:
  - [ ] Finding an object whose creation has no recorded end by its natural
        key; a person has to look for it
  - [ ] Imports for resource types whose import ID is not their ID
- [ ] `tfbraid reconcile` and metrics
- [ ] `tfbraid rollback`
- [ ] AWS policy file: contention domains, natural keys, rollback classes
- [x] Release workflow: binaries and an image without an engine, built by a
      tag. No release has been made yet
- [x] GitHub Action. It builds tfbraid from source; not yet:
  - [ ] Downloading a release binary instead, once there is a release
  - [ ] A workflow that approves a digest and starts the apply

## Phase 2: Shared use
- [ ] GCS, Azure Blob, and Postgres coordinators
- [ ] Proxy: `observe`, then `enforce`
- [ ] Per-agent audit trail and RBAC
- [ ] OpenTelemetry traces, `tfbraid export`

## Phase 3: Hardening
- [ ] GCP and Azure policy files
- [ ] Commit batching, if trials show commits limit throughput
- [ ] Coordination scope spanning several states
