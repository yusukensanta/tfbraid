# ADR 0003: Take footprints from plan differences, not our own evaluator

Status: accepted

Context: The impact range was to be computed by closing a dependency graph
over the HCL diff. Static closure must over-approximate `for_each`, dynamic
blocks, and file inputs, and every error costs either parallelism or safety.
Writing an exact evaluator means reimplementing Terraform and OpenTofu.

Decision: Plan base and head against the same cached state and subtract. Use
the HCL diff only for configuration symbols, which plans do not expose. Scope
the final plan with computed `-target` addresses.

Consequences: The engine itself decides what changes. Costs two cached-state
plans, of which the base plan is shared between PRs. We depend on `-target`,
which is documented for exceptional use; its gaps are covered by the read set
and by full plans in reconciliation (DESIGN.md 4, 13.1).

Note, 2026-12-27: the base plan is not shared between pull requests. It was
measured, would save little, and could be wrong without a sign (DESIGN.md 13.1).
