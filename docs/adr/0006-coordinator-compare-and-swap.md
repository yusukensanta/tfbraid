# ADR 0006: Coordinate through any store with compare-and-swap

Status: accepted

Context: The first design paired a SQLite log with GitHub Actions and no
server. Actions jobs run on separate machines and cannot share a SQLite file, so
two PRs would never see each other.

Decision: Define a small coordinator interface that needs only
compare-and-swap. Use SQLite on one machine, conditional writes on object
storage (by default the state bucket) for CI, and Postgres at high concurrency.
Refuse SQLite in CI with separate runners.

Consequences: CI use needs no new service. All conflict logic is pure and shared
by every store. Object storage limits the rate of reservations per state;
Postgres is the way out.

Note, 2026-12-27: the state bucket is the default only for the `s3` backend, with
`coordinator: auto`. For `local`, or no backend, it is a SQLite file, and
for any other backend it is named. Google Cloud
Storage and Azure Blob Storage are built (ADR 0012, ADR 0013), Postgres is not.

Note, 2026-12-31: Postgres is built (ADR 0016). Its swaps wait for a row lock
in place of trying again. Nothing derives it from a backend: it is named.
