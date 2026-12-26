# ADR 0002: Aggressive parallelism with dry-run and reconciliation safety nets

Status: accepted

Context: AI agents will edit disjoint resources in one state in parallel.
Strict prevention (conservative closure, frequent blocking) destroys the
delivery-time benefit that is the product's reason to exist.

Decision: Default to parallel execution. Block only on proven overlap,
shared resources, or uncomputable closure. Carry residual risk with dry-run
verification before real API calls and periodic reconciliation.

Consequences: Block rate, conflict rate, and drift repair rate must be
measured in every trial; if drift repairs exceed an agreed threshold, the
policy is revisited.

Note, 2026-12-26: the threshold is a drift repair rate of 1% or more over 28
days, with at least 100 landed transactions (DESIGN.md 13.9). It is acted on
since then: `tfbraid reconcile` switches to strict mode, in which shared changes
exclude each other, and a person switches back. The decision above stands.
