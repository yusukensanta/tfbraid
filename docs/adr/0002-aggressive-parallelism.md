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
