# tfbraid — Agent Instructions

Read docs/DESIGN.md first. It is the source of truth for goals, design, hard
problems, prior art (Stategraph), and differentiation.

## Principles
- Aggressive parallelism: blocking is the exception, not the default.
- Safety nets are dry-run verification and reconciliation, in that order.
- No declaration burden: the tf file diff is the declaration.
- Machine-readable reports: block/conflict output must be actionable by AI
  agents (rebase, split, retry), not only readable by humans.

## Stack (starting point)
Go + hashicorp/hcl + plan JSON + SQLite transaction log + GitHub Actions.
Add Postgres and provider-call proxy observation only when needed.

## Workflow
- Small PRs, one concern each. Tests with every change.
- Never weaken dry-run verification or reconciliation to make tests pass.
- Measure block rate, conflict rate, and drift repair rate in trials.
