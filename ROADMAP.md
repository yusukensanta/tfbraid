# Roadmap

## Phase 0: Validation spikes
- [ ] Impact-range extraction from tf diff; measure closure accuracy vs full plan
- [ ] State three-way merge prototype with synthetic parallel diffs
- [ ] Provider call observation prototype (AWS, HTTP proxy)
- [ ] Dry-run inference from plan JSON + provider schema

## Phase 1: MVP
- [ ] CLI: plan / apply / rollback / reconcile
- [ ] SQLite transaction log with inverse diffs
- [ ] Blocking policy: overlap, shared resources, uncertain closure
- [ ] GitHub Actions integration with PR comments
- [ ] Machine-readable block/conflict reports (JSON)

## Phase 2: Shared use
- [ ] Postgres coordination (atomic range registration)
- [ ] Per-agent audit trail and RBAC
- [ ] Metrics: block rate, conflict rate, drift repair rate

## Phase 3: Hardening
- [ ] Terraform version compatibility matrix and tests
- [ ] Multi-provider dry-run coverage
- [ ] Rollback safety classification per resource type
