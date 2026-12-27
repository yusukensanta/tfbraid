<h1>
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/logo-dark.svg">
    <img src="docs/images/logo-light.svg" alt="tfbraid" width="341" height="90">
  </picture>
</h1>

Parallel plan and apply for Terraform and OpenTofu against one state, built for
many pull requests from AI agents. Changes that neither touch nor depend on the
same things are applied at the same time. The others wait, and a report that a
program can act on says why and what to do: wait, split, or plan again.

tfbraid runs the unmodified `terraform` or `tofu` binary and keeps your backend
and your state as they are. It needs no server: jobs find each other through a
prefix in S3, Google Cloud Storage, or Azure Blob Storage. The last two were tried
with emulators only.

**Status.** `plan`, `apply`, `land`, `status`, `show`, `recover`,
`reconcile`, `rollback`, `export`, and `mode` work. The GitHub Action runs all
but `show`, `recover`, `rollback`, and `mode`. In it, an approval on GitHub starts the
apply of exactly the plan that was approved, and the run can merge and land the pull
request afterwards. The commands are tested on Terraform 1.6 to 1.17 and OpenTofu 1.6 to 1.13,
with built-in resources and with the AWS provider against an emulator, and the
basic flow has run on a real AWS account with each engine. Two changes to one
real object under different addresses, such as two rules of one security group,
are told apart from two changes that collide, with
[rules for AWS types](docs/policy-aws.md). Not built yet: rules for other
clouds.

- [docs/usage.md](docs/usage.md): how to use it, and the GitHub Action
- [docs/DESIGN.md](docs/DESIGN.md): the design; its first section says what is built
- [ROADMAP.md](ROADMAP.md): what comes next
- [docs/](docs/): everything else

## Try it

`plan` changes nothing. It needs git, and Terraform or OpenTofu 1.6 or newer.

```bash
go install github.com/yusukensanta/tfbraid/cmd/tfbraid@latest
```

In an initialized root module, on a branch with committed changes, with the
base branch fetched just before:

```bash
git fetch origin main
```

```bash
tfbraid plan -base origin/main
```

It prints what the branch would change, and with `-json` also the footprint:
what the change writes and what its plan depended on. Two changes can be
applied in parallel when their footprints do not conflict.

`plan` changes nothing. To apply changes in parallel, every process needs the
same coordinator, such as `-coordinator s3://bucket/prefix`. Without the
option, tfbraid takes it from `.tfbraid/config.yaml` on the base branch, or
derives it from the backend block:

```bash
tfbraid apply -base origin/main -coordinator sqlite:/tmp/tfbraid.db -auto-approve
```

After the branch is merged, `tfbraid land`, run in a checkout of the base
branch with its history, checks that the branch has the change and releases
what it reserved. A plan on a base that does not have
a change that has landed is refused: fetch and run it again.
[docs/usage.md](docs/usage.md) has the whole flow, and the GitHub Action:

```yaml
- uses: yusukensanta/tfbraid@<full commit SHA of a release>
  with:
    command: plan
```

The job that plans writes the report and the comment as files and holds no
token; a second workflow, which runs no code of the pull request, posts the
comment. [docs/usage.md](docs/usage.md) has the workflows, and says whom each
can trust and what an approval of a plan means.
