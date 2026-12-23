# tfbraid

The lightweight, AI-agent-first parallel editing layer for Terraform.
Disjoint changes apply in parallel against one state; consistency is guaranteed
by merge plus reconciliation; every change can be rolled back per transaction.

See [DESIGN.md](DESIGN.md) for the design document.

Status: `tfbraid plan` works; apply does not exist yet. Progress is in
[ROADMAP.md](ROADMAP.md).

## Try it

`plan` changes nothing. It needs git, and Terraform or OpenTofu 1.6 or newer.

```bash
go install github.com/yusukensanta/tfbraid/cmd/tfbraid@latest
```

In an initialized root module, on a branch with committed changes:

```bash
tfbraid plan -base origin/main
```

It prints what the branch would change, and with `-json` also the footprint:
what the change writes and what its plan depended on. Two changes can be
applied in parallel when their footprints do not conflict. With
`-coordinator s3://bucket/prefix`, the report says which transaction is in the
way. See `tfbraid plan -help`.
