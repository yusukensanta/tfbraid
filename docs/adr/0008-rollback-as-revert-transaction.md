# ADR 0008: Roll back by applying a reverted configuration

Status: accepted

Context: The first design stored before/after values and applied an inverse
diff. Terraform cannot apply a state, only move toward a configuration, and the
stored values would put every secret in the log.

Decision: A rollback is an ordinary transaction on the base branch with the
PR reverted. Store keyed digests, not values, and use them to check whether the
previous state was restored. Classify each write as reversible, lossy, or
irreversible before apply.

Consequences: Rollback gets the same conflict checks as any change. The log holds
no attribute values. Rollback needs the Git history of the change.
