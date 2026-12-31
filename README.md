<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/logo-dark.svg">
    <img src="docs/images/logo-light.svg" alt="tfbraid" width="341" height="90">
  </picture>
</h1>

English | [日本語](README.ja.md)

**Many pull requests, one Terraform state, applied at the same time.**

tfbraid plans and applies changes to one Terraform or OpenTofu state in
parallel. It is built for teams and AI agents that open many pull requests
against the same infrastructure.

## The problem

One state has one lock. While one `apply` runs, every other pull request waits,
even one that changes something unrelated. The usual ways around it cost
something:

- **Split the state** into many small ones: a lot of work, and dependencies
  across states get hard to see.
- **Queue the applies**: safe, and slow. Ten changes that have nothing to do
  with each other still run one after another.

## What tfbraid does

tfbraid looks at what each change **writes** and what its plan **depended on**.
That is the footprint of the change.

- Two changes whose footprints do not meet are applied **at the same time**.
- Two that do meet are not: one goes first, the other is told to wait or to
  plan again.
- You declare nothing. The footprint comes from the diff of your `.tf` files
  and from the plan.

```mermaid
flowchart LR
    A[PR A: a bucket] --> F{Do the<br>footprints meet?}
    B[PR B: a DNS record] --> F
    C[PR C: the same bucket] --> F
    F -- no --> P[A and B are applied<br>at the same time]
    F -- yes --> W[C waits for A,<br>then plans again]
```

When a change has to wait, the report says why and what to do next (wait,
split the change, or plan again), as JSON that a program or an agent can act
on, and as text for people. Where the coordinator has a time before which
trying again is no use, the report has that, too.

## How it stays safe

Running in parallel is the default, so the safety nets matter:

1. **Reserve before apply.** A change reserves its footprint first. Nobody
   else can write what it writes, or change what it read.
2. **Apply what was approved.** A plan has a digest. An apply runs only if the
   plan is still the one that was approved, for the same commit.
3. **A private workspace.** Each apply works on a copy of the state and writes
   back only the resources that it changed.
4. **Recover and reconcile.** Every step is in a journal. `recover` finds out
   what an apply that died did and brings the state up to date, and
   `reconcile` finds and repairs what differs from the real resources.

tfbraid runs the unmodified `terraform` or `tofu` binary and keeps your backend
and your state as they are. It needs no server: jobs find each other through a
prefix in the object store that you already have.

## Try it

You need git, and Terraform or OpenTofu 1.6 or newer.

```bash
go install github.com/yusukensanta/tfbraid/cmd/tfbraid@latest
```

Binaries and a container image are on the
[release page](https://github.com/yusukensanta/tfbraid/releases).

**1. Plan.** In an initialized root module, on a branch with committed
changes, with the base branch fetched just before:

```bash
git fetch origin main
```

```bash
tfbraid plan -base origin/main
```

This changes nothing. It prints what the branch would change, and with `-json`
the footprint as well.

**2. Apply.** Every process that applies to the same state needs the same
coordinator, which is where the reservations are kept. For a first try, a
local file will do:

```bash
tfbraid apply -base origin/main -coordinator sqlite:/tmp/tfbraid.db -auto-approve
```

For real use it is a prefix in your object store, such as
`-coordinator s3://bucket/prefix`. Without the option, tfbraid takes it from
`.tfbraid/config.yaml` on the base branch, or derives it from the backend
block.

The apply prints the ID of its transaction, which keeps its reservation until
the change has landed.

**3. Land.** After the branch is merged, in a checkout of the base branch,
with that ID:

```bash
tfbraid land <transaction ID> -base origin/main -coordinator sqlite:/tmp/tfbraid.db
```

This checks that the base branch has the change, and releases what the change
reserved.

[docs/usage.md](docs/usage.md) has the whole flow and what to do when
something goes wrong.

## With GitHub Actions

```yaml
- uses: yusukensanta/tfbraid@<full commit SHA of a release>
  with:
    command: plan
```

The action plans each pull request and posts the plan as a comment. An
approval on GitHub then starts the apply of exactly the plan that was
approved, and the run can merge and land the pull request afterwards.

A plan runs code of the pull request, so the job that plans holds no token: it
writes the report and the comment as files, and a second workflow, which runs
no code of the pull request, posts the comment.
[docs/usage/github-actions.md](docs/usage/github-actions.md#github-actions) has the workflows to copy, and
says whom each can trust and what an approval of a plan means.

## What works today

| | |
|---|---|
| **Commands** | `plan`, `apply`, `land`, `status`, `show`, `recover`, `reconcile`, `rollback`, `export`, `mode` |
| **In the GitHub Action** | all but `show` and `mode`; of `recover`, the recovery of one transaction; of `rollback`, one transaction, approved by the digest of its plan; `land` takes the pull request of a change, or the ID of a rollback; a rollback of a merged change lands there only where its revert commit was pushed to a branch, and otherwise at a machine |
| **Engines** | Terraform 1.6 to 1.17, OpenTofu 1.6 to 1.13. The tests run on 1.6 and on the three newest minors of each: Terraform 1.15 to 1.17, OpenTofu 1.11 to 1.13 |
| **Coordinator** | S3; Google Cloud Storage and Azure Blob Storage, tried with emulators only; Postgres, tried with PostgreSQL 16 and 18 on one machine and with no managed service; a local SQLite file for one machine |
| **Tested with** | built-in resources, and the AWS provider against an emulator; the basic flow on a real AWS account with each engine |

Two changes to one real object under different addresses, such as two rules of
one security group, are a conflict too. tfbraid finds it before either
applies, by [rules for AWS types](docs/policy-aws.md) and, written from the
source of the provider and tried against no project,
[rules for Google Cloud types](docs/policy-gcp.md). The
[rules for Azure types](docs/policy-azure.md) are checked against plans of the
released provider, and tried against no subscription.

Where a change writes resources of a type that has no rule, the plan says so
and names the types, in its comment and in the JSON report
(`types_without_rule`). Of such an object tfbraid knows the object itself and
not what it belongs to, so a conflict of that kind can go unfound before the
apply, and `reconcile` is what finds the result. Nothing is blocked for it.
[Rules for resource types](docs/usage/resource-types.md) says how to write a
rule.

tfbraid is young. Try it first on a state that you can afford to repair.

## Read more

- [docs/usage.md](docs/usage.md): how to use it, the GitHub Action, and what to
  do when something goes wrong
- [docs/DESIGN.md](docs/DESIGN.md): the design; its first section says what is
  built
- [ROADMAP.md](ROADMAP.md): what comes next
- [CONTRIBUTING.md](CONTRIBUTING.md) and [SECURITY.md](SECURITY.md)
- [docs/](docs/): everything else

## License

[MIT](LICENSE)
