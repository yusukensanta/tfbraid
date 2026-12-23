# tfbraid

The lightweight, AI-agent-first parallel editing layer for Terraform.
Disjoint changes apply in parallel against one state; consistency is guaranteed
by merge plus reconciliation; every change can be rolled back per transaction.

See [DESIGN.md](DESIGN.md) for the design document.

Status: design complete, implementation started; not usable yet. Progress is in
[ROADMAP.md](ROADMAP.md).
