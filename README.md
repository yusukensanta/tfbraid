# tfbraid

The lightweight, AI-agent-first parallel editing layer for Terraform.
Disjoint changes apply in parallel against one state; consistency is guaranteed
by merge plus reconciliation; every change can be rolled back per transaction.

See [DESIGN.md](DESIGN.md) for the design document.

Status: plan, apply, and land work. They are tested with built-in resources and
an AWS emulator, not yet with a real cloud account. Rollback and automatic repair do not exist
yet. Progress is in [ROADMAP.md](ROADMAP.md); how to use it is in
[docs/usage.md](docs/usage.md).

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
applied in parallel when their footprints do not conflict.

`plan` changes nothing. To apply changes in parallel, every process needs the
same coordinator, such as `-coordinator s3://bucket/prefix`:

```bash
tfbraid apply -base origin/main -coordinator sqlite:/tmp/tfbraid.db -auto-approve
```

After the branch is merged, `tfbraid land` releases what the change reserved.
[docs/usage.md](docs/usage.md) has the whole flow, and the GitHub Action:

```yaml
- uses: yusukensanta/tfbraid@<full commit SHA>
  with:
    command: plan
```
