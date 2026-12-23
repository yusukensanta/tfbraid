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
