# ADR 0007: Predict real-resource contention; treat observation as optional

Status: accepted

Context: The first design observed provider calls through a proxy before
apply. Providers send only reads while planning. Write calls first appear during
apply, so there is nothing to observe earlier.

Decision: Layer 1 predicts real IDs from the plan and a policy file, and is
required. Layer 2 observes reads during plan. Layer 3 observes writes during
apply and can refuse one before forwarding it. Layers 2 and 3 are optional.
Shared classes name a contention domain and mode instead of blocking globally.

Consequences: Verification quality depends on the policy file. Layer 3 and
reconciliation show where it is wrong. Changes to different IAM roles or
security groups run in parallel.
