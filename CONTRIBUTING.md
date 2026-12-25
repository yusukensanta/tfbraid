# Contributing

Read [docs/DESIGN.md](docs/DESIGN.md) first: it says what tfbraid is meant to do
and why, and its first section says what is built. Open an issue before a large
change. A change to the design lands as an update of DESIGN.md or as a new
record in [docs/adr/](docs/adr/).

Planned work is in [ROADMAP.md](ROADMAP.md), by version. Each item there has an
issue, written with the template "Roadmap item", in the milestone of its
version. Work on an item starts from its issue.

- Small pull requests, one concern each, with tests.
- Never weaken a check to make a test pass.
- Commit messages say what changed and why.

## Tests

```bash
go test -race ./...
```

Tests that run Terraform or OpenTofu are skipped unless an engine is named. They
use the built-in `terraform_data` resource and need no network:

```bash
TFBRAID_TEST_ENGINE=tofu go test ./internal/engine ./internal/tx ./cmd/tfbraid
```

The S3 coordinator against a real server, such as RustFS, and the whole flow
with the AWS provider against an emulator, such as moto:

```bash
TFBRAID_S3_TEST_BUCKET=bucket AWS_ENDPOINT_URL=http://127.0.0.1:9000 go test -run TestRealStore ./internal/coord/s3
AWS_ENDPOINT_URL=http://127.0.0.1:5000 e2e/aws.sh
```

The end-to-end test also needs the AWS CLI.

The same flow runs on a real AWS account from the workflow `trial-aws`, which
only a person starts and approves; [e2e/trial/](e2e/trial/README.md) says how
the account is set up.

[docs/validation/](docs/validation/) records what was checked and what was not.

## Continuous integration

Whoever makes a change runs the tests that cover it, engines included, before it
is merged. The workflows are kept small so that merging stays fast:

| Workflow | Runs | What it checks |
|---|---|---|
| `ci.yml` | on every pull request and push to `main` | `go build`, `go vet`, formatting, `go mod tidy`, and `go test -race ./...` without an engine. About a minute |
| `codeql.yml` | on the same, and weekly | the Go code and the workflows; the ruleset of `main` requires its results |
| `verify.yml` | for every release, and when started by hand | everything else, below |

`verify.yml` has these jobs:

| Job | What it checks |
|---|---|
| `contract` | the engine behaviours the design relies on (`spikes/assumptions/check.sh`) and every test that runs an engine, on Terraform 1.6 and its three newest minors and the same for OpenTofu |
| `s3` | the S3 coordinator against RustFS |
| `e2e` | `e2e/aws.sh` against moto |
| `action` | the GitHub Action, called the way a user calls it, and its download of a release |
| `action-release` | the GitHub Action pinned to the latest release, on Linux and macOS; change the commit after a release |
| `docker` | the image builds and starts |

Start it by hand, on the branch of a change that touches what it covers, from
the Actions page or with `gh workflow run verify.yml --ref <branch>`.

The ruleset of `main` forbids deleting it and force-pushing to it. Third-party
actions and container images are pinned to a commit or digest. Dependabot
proposes updates for Go modules, actions, and the Dockerfile.

## Releases

A tag `vX.Y.Z` on `main` starts `.github/workflows/release.yml`. It first runs
all of `verify.yml` on the tagged commit and publishes only if that passes:

```bash
git tag v0.1.0
```

```bash
git push origin v0.1.0
```

It creates a GitHub release with binaries for Linux, macOS, and Windows on amd64
and arm64, their checksums, and notes, and pushes the image
`ghcr.io/yusukensanta/tfbraid` for amd64 and arm64 with the tags `X.Y.Z`, `X.Y`,
and `latest`. Binaries and image carry a signed record of where they were built,
which `gh attestation verify` checks.

On a pull request that changes the release workflow or the Dockerfile, the same
workflow builds everything and publishes nothing.

The image has no engine in it. Which engine and version to use is the user's
choice, and Terraform's licence does not allow everyone to pass it on.

The notes of a release are the file `docs/releases/vX.Y.Z.md` at the tag, if
there is one, and are made from the pull requests otherwise. Write the file
before the tag: what the release does, what it was tried with, and what it does
not do yet.

## Security

See [SECURITY.md](SECURITY.md). Never put credentials, state files, or
transaction logs into issues, pull requests, or test data.
