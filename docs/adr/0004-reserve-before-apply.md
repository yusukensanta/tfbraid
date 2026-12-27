# ADR 0004: Reserve footprints before apply instead of validating at commit

Status: accepted

Context: The first design ran transactions optimistically and validated
read/write sets at commit. That works when aborting discards private work. A
Terraform apply has already changed the cloud by commit time, so a failed
validation has nothing to abort.

Decision: Plan optimistically without reserving. Before apply, register the
whole footprint in one compare-and-swap, checked against active reservations and
transactions released since the snapshot. Hold it until the PR lands. A lease
that expires during apply quarantines the footprint; it is never freed on time
alone.

Consequences: Conflicts surface before any API call. Deadlock is impossible.
Refines ADR 0002, does not reverse it: disjoint changes still never wait. A
lost runner blocks its own footprint until `recover` runs.

Note, 2026-12-27: no two first attempts can wait for each other in a circle. Two
transactions that both stopped halfway can: each keeps what it holds, and its
retry needs what the other has. It ends when one of them
is planned with less, landed, or rolled back (DESIGN.md 13.2).
