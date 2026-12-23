# ADR 0005: Apply in a private workspace and commit with state push

Status: accepted

Context: The state lock covers the whole apply, and any other commit makes a
saved plan stale. Both have to go to get parallel applies without a custom
state backend.

Decision: Give each transaction a local backend seeded with a state
snapshot. After apply, copy the written instances into the current shared
state and `state push` with the serial advanced by one, retrying when refused.
Merge per instance, never per attribute.

Consequences: The shared lock is held only for a push. No migration, and plain
Terraform keeps working beside tfbraid. Outputs need a settling step at landing.
Crash recovery cannot rely on the state file, so events are journalled.
