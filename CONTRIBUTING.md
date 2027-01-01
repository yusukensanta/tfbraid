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

With an engine, the tests of `internal/tx` run in as many processes as the
machine has processors, each test with its environment and working directory to
itself, as in one process (`internal/tx/processes_test.go`). On four processors
the package took 1595 seconds in one process with OpenTofu 1.13.11, and 785
seconds in four, each time alone on the machine (1 January 2027). The peak of
the anonymous memory of all its processes, engines included, was 163 MiB and
227 MiB. What a process prints shows when it ends. `-failfast` and `-shuffle`
act within a part of the tests and not across the run.

`TFBRAID_TEST_PROCESSES` says how many processes run them; without it there are
as many as processors, and at most 8. A value that is no number of 1 or more is
an error. One process runs them with `TFBRAID_TEST_PROCESSES=1`, with
`TFBRAID_TEST_MOTO`, and with `-run`, `-list`, `-bench`, `-fuzz`,
`-cpuprofile`, `-memprofile`, `-blockprofile`, `-mutexprofile`, `-trace`,
`-coverprofile`, `-outputdir`, or a directory for coverage (`test.gocoverdir`).

The tests of `plan -isolate` need Linux and user namespaces. Where a machine
does not allow them, `go test ./...` skips these tests, and a run with an engine
fails. [docs/usage/isolation.md](docs/usage/isolation.md#running-the-engine-apart) says what to set.

The S3 coordinator against a real server, such as RustFS, and the whole flow
with the AWS provider against an emulator, such as moto:

```bash
TFBRAID_S3_TEST_BUCKET=bucket AWS_ENDPOINT_URL=http://127.0.0.1:9000 go test -run TestRealStore ./internal/coord/s3
AWS_ENDPOINT_URL=http://127.0.0.1:5000 e2e/aws.sh
```

The GCS coordinator against an emulator, which must have the bucket:

```bash
go install github.com/fsouza/fake-gcs-server@v1.56.1
fake-gcs-server -scheme http -host 127.0.0.1 -port 4443 -backend memory
curl -H 'Content-Type: application/json' -d '{"name": "bucket"}' http://127.0.0.1:4443/storage/v1/b
TFBRAID_GCS_TEST_BUCKET=bucket STORAGE_EMULATOR_HOST=127.0.0.1:4443 go test -run TestRealStore ./internal/coord/gcs
```

Without `STORAGE_EMULATOR_HOST`, that test writes to a real bucket, with the
credentials of the environment.

The coordinator in Azure Blob Storage against Azurite, which takes its tokens
only over https. So it needs a certificate, and its account needs a key, which
nobody uses. The test makes the container:

```bash
T=$(mktemp -d)
npm install --prefix "$T" azurite@3.38.0
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=azurite -addext subjectAltName=IP:127.0.0.1 -keyout "$T/key.pem" -out "$T/cert.pem"
AZURITE_ACCOUNTS="account1:$(openssl rand -base64 32)" "$T/node_modules/.bin/azurite-blob" --inMemoryPersistence --oauth basic --cert "$T/cert.pem" --key "$T/key.pem" &
go test -c -o "$T/azblob.test" ./internal/coord/azblob
SSL_CERT_FILE="$T/cert.pem" TFBRAID_AZBLOB_EMULATOR=https://127.0.0.1:10000 TFBRAID_AZBLOB_TEST_CONTAINER=account1/container "$T/azblob.test" -test.run TestRealStore
```

Without `TFBRAID_AZBLOB_EMULATOR`, that test writes to a real container, with the
credentials of the environment.

The coordinator in Postgres against a server, in a database where the role of
`PGUSER` may create schemas and roles. Each test makes a schema `t_...` and
roles `tfbraid_..._...` and drops them when it ends. The password comes as for any use of tfbraid: from
`PGPASSFILE`, `~/.pgpass`, or `PGPASSWORD`.

```bash
T=$(mktemp -d)
docker run -d -p 127.0.0.1:5432:5432 -e POSTGRES_PASSWORD="$(openssl rand -hex 16 | tee "$T/password")" postgres:16.16
printf '127.0.0.1:*:*:postgres:%s\n' "$(cat "$T/password")" > "$T/pgpass" && chmod 600 "$T/pgpass"
export PGUSER=postgres PGPASSFILE="$T/pgpass" TFBRAID_POSTGRES_TEST=127.0.0.1:5432/postgres
go test ./internal/coord/postgres
TFBRAID_TEST_ENGINE=tofu go test -run Postgres ./cmd/tfbraid
```

A server at a loopback address is reached without TLS. `TestTLS` needs one
that is reached by a name, with a certificate for that name:
`TFBRAID_POSTGRES_TEST_TLS=name:port/database`, and `PGSSLROOTCERT` if the
roots of the system do not vouch for the certificate.
`TFBRAID_POSTGRES_TEST_TLS_OTHER_NAME` is the same server under a name that the
certificate does not have, and `TFBRAID_POSTGRES_TEST_NO_TLS`, for
`TestNoTLSNoConnection`, a server by its name that has `ssl = off`.
`TestAPlanAtAStandby` needs a standby of the server of `TFBRAID_POSTGRES_TEST`,
`TFBRAID_POSTGRES_TEST_STANDBY=127.0.0.1:port/database`. These three tests are
not part of `verify.yml`. The role of the tests needs a password with SCRAM
for the address of loopback, as the image has it: a server that lets it in
without one is refused.

`TestRefusedRealStore` checks how a store says that somebody may not read. It
needs an object, `TFBRAID_S3_TEST_OBJECT=bucket/key`, and two profiles of the AWS
configuration: `TFBRAID_S3_TEST_MAY`, which may read it, and
`TFBRAID_S3_TEST_MAY_NOT`.

The proxy of the setting `proxy` with the AWS provider against moto, for
the reads of a plan and the writes of an apply. The test runs
in a network namespace with loopback alone and refuses to run anywhere else,
because a configuration can lead the provider around every proxy to AWS.
`mirror.tfrc` is a CLI configuration with a filesystem mirror that has the
provider; the script has the rest of what it needs at its top:

```bash
TFBRAID_TEST_ENGINE=tofu TF_CLI_CONFIG_FILE=mirror.tfrc e2e/observe.sh
```

The end-to-end test also needs the AWS CLI. As it is, it covers two pull
requests at once, a change that is blocked, landing, a job that is killed and
recovered, reconcile, and, against an emulator, two changes to one security
group. With `E2E_FULL=1` it goes on with what v0.2.1 to v0.2.3 fixed, which the
other tests show with `terraform_data` only. That adds about two thirds to the
time of a run:

```bash
E2E_FULL=1 AWS_ENDPOINT_URL=http://127.0.0.1:5000 e2e/aws.sh
```

- instance keys with `${` and `%{` in them;
- two applies of one pull request at once;
- a job that is killed while it creates: recover finds a bucket by its name,
  learns that another was never made, and leaves a topic and a VPC to a
  person, who imports the one and deletes the other;
- a pull request that was merged before it was applied, and `reconcile -apply`;
- a second clone that was not fetched: `STALE_BASE`, and the apply after the
  fetch.

With the emulator, a queue or a topic reads back with `tags = {}` where its
creation left null in the state. Nobody changed it, and the run fails if
tfbraid reports it as drift: as `STATE_DRIFT` from reconcile, or as
`DRIFT_IN_RANGE` from an apply. A line of the run that begins with `NOTE:` says
how many such resources there were.

A change of the built-in rules for Google Cloud has no such run yet.
`go test ./internal/verify` compares them with the schema of the provider and
with plans that the provider made without an engine;
`internal/verify/testdata/googleplan/main.go` says how to write both again.

A change of the built-in rules for Azure has no such run either.
`go test ./internal/verify` compares them with the schema of the provider and
with plans that an engine made with the released provider, without Azure;
`internal/verify/testdata/azureplan/main.go` says how to write both again.

A change of the built-in policy for AWS needs a third program. It applies
resources of every type that has a rule, with the AWS provider against moto,
and fails when the provider changes something that the keys of the plan do not
claim (DESIGN.md 13.5):

```bash
AWS_ENDPOINT_URL=http://127.0.0.1:5000 go run ./e2e/predicted
```

It takes only an address of loopback, so that nothing can reach AWS, and it
empties the emulator first. `-case iam,kms` runs a part of it, `-without
aws_route` shows that it fails without a rule, and `-keep <directory>` leaves
the files and the provider's log. In `e2e/predicted`, `cases/` has the
configurations, `api.txt` what each action of AWS changes, from the reference
of AWS and never from the policy, and `types.txt` what is not covered, with the
reasons.

The same flow runs on a real AWS account from the workflow `trial-aws`, which
only a person starts and approves; [e2e/trial/](e2e/trial/README.md) says how
the account is set up. It sets `E2E_FULL`, as the job `e2e` of `verify.yml`
does.

The examples of docs/usage/github-actions.md for GitHub were tried in this repository, without
a cloud, by workflows that are removed since: an approval on GitHub
([e2e/approval/](e2e/approval/README.md)), an approval by a comment
([e2e/approval-comment/](e2e/approval-comment/README.md)), a merge after the
apply ([e2e/merge/](e2e/merge/README.md)), and a landing on a push and an apply
by hand ([e2e/land/](e2e/land/README.md)). Each page has the cases and how they
ended. The tests of `action/` read the examples from the pages of docs/usage.md themselves, and
compare each with its copy in `action/testdata/examples`, which has the same
YAML without the comments. So a change of an example fails
`TestExamplesAreTheRecordedOnes` until the copy has it too, and a change of what
a job may or of what a step is given fails the test that says why it is so.

[docs/validation/](docs/validation/) records what was checked and what was not,
and at which commit the workflows of those trials were last there.

## Continuous integration

Whoever makes a change runs the tests that cover it, engines included, before it
is merged. The workflows are kept small so that merging stays fast:

| Workflow | Runs | What it checks |
|---|---|---|
| `ci.yml` | on every pull request and push to `main` | `go build`, `go vet`, formatting, `go mod tidy`, and `go test -race ./...` without an engine, on Linux; `go vet` for Windows and macOS as well, which type-checks the code and the tests for them and runs no test there; and `govulncheck`, which compares the Go version and the modules that the code calls with the list of known vulnerabilities. About a minute |
| `codeql.yml` | on the same, and weekly | the Go code and the workflows; the ruleset of `main` requires its results |
| `verify.yml` | for every release, and when started by hand | everything else, below |

`verify.yml` has these jobs:

| Job | What it checks |
|---|---|
| `contract` | the engine behaviours the design relies on (`spikes/assumptions/check.sh`) and every test that runs an engine, on Terraform 1.6 and its three newest minors and the same for OpenTofu |
| `s3` | the S3 coordinator against RustFS |
| `gcs` | the GCS coordinator against fake-gcs-server |
| `azblob` | the coordinator in Azure Blob Storage against Azurite |
| `backends` | the commit with the state in a `gcs` and an `azurerm` backend, against fake-gcs-server and Azurite, on the engines of `contract`: of several pushes from one snapshot, one is accepted (`spikes/assumptions/backends.sh`) |
| `postgres` | the coordinator in Postgres against PostgreSQL 16 and 18, with a password in a passfile and without TLS; and a change from plan to land with Terraform 1.17 |
| `e2e` | `e2e/aws.sh` against moto, with `E2E_FULL=1` |
| `predicted` | `e2e/predicted` against moto, with OpenTofu 1.13: the calls of the AWS provider against the built-in policy |
| `action` | the GitHub Action, called the way a user calls it, and its download of a release, on Linux and macOS; a plan with `isolate` on Linux, where a program of the change looks for a variable of the job, and its refusal on macOS; and on macOS tests of the scripts with its `/bin/bash`, which is 3.2 (`action/bash32_test.go`) |
| `action-release` | the GitHub Action pinned to the latest release, on Linux and macOS; change the commit after a release |
| `docker` | the image builds and starts |
| `pins` | every action that `docs/usage.md`, the pages of `docs/usage/`, and `action.yml` pin is at the commit that the tag of its version names (`e2e/pins.sh`) |
| `pushes` | GitHub says who pushed to the branch of a pull request, asked with the token of a job and the code of an approval; it changes nothing (`e2e/pushes.sh`) |

Start it by hand, on the branch of a change that touches what it covers, from
the Actions page or with `gh workflow run verify.yml --ref <branch>`.

The ruleset of `main` forbids deleting it and force-pushing to it.

## What is downloaded

What the build, the image, and the tests download is named by a version and by
a commit, a digest, or a checksum, so that two builds of one commit fetch the
same. The tests in [release/pins_test.go](release/pins_test.go) read the
Dockerfile, the workflows, `action.yml`, and the scripts, and fail for a
download without one. A pin is moved in a pull request of its own:

| What | How it is named | How it is moved |
|---|---|---|
| A Go module of the code | `go.mod`, with its checksum in `go.sum` | Dependabot proposes it; by hand, `go get module@version` and `go mod tidy`. For `aws-sdk-go-v2/config`, read its `internal/ini` again: `internal/tx/awsini.go` reads a file with settings of AWS as that package does, names the version that it was read from in the constant `sdkOfSettings`, which a test compares with `go.mod`, and `TestSettingsAreReadAsTheSDKReadsThem` and `TestSettingsMadeAtRandomAreReadAsTheSDKReadsThem` compare the two readers |
| An action | `owner/repository@<commit> # vX.Y.Z` | Dependabot proposes it; by hand, the commit is the one that `git ls-remote --tags https://github.com/owner/repository` prints for the tag, in the line that ends in `^{}` if there is one |
| An image: the two of the Dockerfile, the servers that `verify.yml` tests against, and the emulator, the builder, and the registry of the job `image` of the release | `name:tag@sha256:<digest>`, the digest of the index, which has every platform | Dependabot proposes the two of the Dockerfile, and the others are moved by hand: `docker buildx imagetools inspect name:tag` prints the digest. For the image of Go, see [The version of Go](#the-version-of-go) |
| A package of Alpine in the Dockerfile | `name=version-rN` | by hand: `docker run --rm alpine:3.25 sh -c 'apk update -q && apk policy git ca-certificates'` prints the versions that the branch has now |
| A program of Go that the tests install or run: the emulator of GCS, govulncheck | `path@vX.Y.Z` in the command, and `MODULE` and `SUM` of the step, which the step compares before | by hand, the version in both places, and as `SUM` what `go mod download -json module@version \| jq -r .Sum` prints |
| The archive of OpenTofu that the release adds to the image to try it, as `docs/usage.md` shows it | its version and its SHA-256 | by hand, in both files: the line of the archive in `tofu_X.Y.Z_SHA256SUMS` of that release of OpenTofu |

Alpine keeps one version of a package in a branch. When it replaces one, for a
vulnerability mostly, the build of the image fails with a package that is not
there, in the job `docker` of `verify.yml`: move the version then. The packages
that these two need are not named, and are the ones that the branch has on the
day of the build.

Not named so, and the tests do not look at them: the engines that
`setup-terraform` and `setup-opentofu` install, which are the newest patch of a
minor version on purpose, or the newest release; the providers that the engines
download; the Go that `setup-go` installs, which is the version of `go.mod`;
and the machines of GitHub that the jobs run on.

## The version of Go

One place names the version of Go: the line `toolchain` of `go.mod`. It is an
exact release, such as `go1.27.5`. The binaries of a release, its image, the
tests, and a build in a checkout all use it:

- Every workflow, and the action when it builds from source, sets up Go with
  `go-version-file` and `go.mod`. One job does not, on purpose: `action-release`
  of `verify.yml` sets up Go 1.25, to see that the action leaves the Go of a job
  alone when it downloads a release.
- The Dockerfile cannot read `go.mod` before the build starts, so it names the
  same version in the tag of its image, `golang:1.27.5-alpine`, with the digest
  of that image behind it.
- In a checkout, `go build`, `go test`, and `go install` with an older Go
  download the one of `go.mod`, unless `GOTOOLCHAIN` forbids it, as `local`
  does. A newer Go builds with itself.
- `go install github.com/yusukensanta/tfbraid/cmd/tfbraid@version` does not read
  the line `toolchain`: the go command reads it only in the module that it runs
  in. An installed Go that is at least the line `go` of `go.mod` builds with
  itself, and an older one downloads a newer Go that the go command chooses. So
  a binary that is installed so can be built with another Go than the release.
- The release workflow and the Dockerfile compare the Go they have with
  `go.mod` before they build, and stop at a difference.

The tests in [release/goversion_test.go](release/goversion_test.go) fail where
a workflow, the Dockerfile, and `go.mod` do not agree. The line `go` of `go.mod`
is something else: the oldest Go that compiles the code.

Raise the version:

- **For security, at once.** When a release of Go corrects a vulnerability that
  tfbraid can reach. The job `vulnerabilities` of `ci.yml` fails from then on,
  on every pull request and push, since govulncheck runs with the Go of
  `go.mod`. The announcements of Go and the check before a release say so too. Released binaries hold the code of Go that
  they were built with, so a new release of tfbraid follows where the
  vulnerability matters to its users ([SECURITY.md](SECURITY.md)).
- **For the newest patch, before a release.** A release is built with the newest
  patch of its minor version.
- **For a new minor version**, when it is released and all of `verify.yml`
  passes with it. Never a release candidate.

How, in one pull request with nothing else in it:

```bash
go mod edit -toolchain=go1.27.6
```

Then set the same version in the `FROM` line of the Dockerfile, with the digest
of the image of that tag for every platform, which `docker buildx imagetools
inspect golang:1.27.6-alpine` prints, and run
`go mod tidy` and `go test ./release`. Start `verify.yml` on the branch. The
pull request changes the Dockerfile, so the release workflow builds the binaries
and the image with the new version and publishes nothing.

Dependabot proposes a newer image of Go for the Dockerfile. That pull request
fails the test until `go.mod` is raised in it too.

## Releases

A tag `vX.Y.Z` on `main` starts `.github/workflows/release.yml`. It first runs
all of `verify.yml` on the tagged commit and publishes only if that passes. A
tag that has a release is not released again.

The tag is made in one of two ways. By hand:

```bash
git tag v0.1.0
```

```bash
git push origin v0.1.0
```

Or by the workflow `tag`, started on `main` with the version, from the Actions
page or with `gh workflow run tag.yml -f version=v0.1.0 -f publish=true`. It
makes the tag on the commit it was started at and starts the release workflow
there. Before that it checks what can be known in advance
([release/tag.sh](release/tag.sh)): the version is newer than every release,
its notes are in `docs/releases/`, and `verify.yml` has passed on that very
commit. Without `publish` it checks and changes nothing.

The release workflow creates a GitHub release with binaries for Linux, macOS, and Windows on amd64
and arm64, their checksums, and notes, and pushes the image
`ghcr.io/yusukensanta/tfbraid` for amd64 and arm64 with the tag `X.Y.Z`, and
with `X.Y` and `latest` if no newer version is released
([release/image-tags.sh](release/image-tags.sh)). Binaries and image carry a signed record of where they were built,
which `gh attestation verify` checks: [docs/usage.md](docs/usage.md#install) shows how.

The workflow has these jobs:

| Job | What it does | What it may |
|---|---|---|
| `fresh` | stops if the tag has a release already | read |
| `verify` | all of `verify.yml` on the tagged commit | read |
| `binaries` | builds the archives and `checksums.txt`, tries the binary, and hands them on as the artifact `binaries` | read |
| `image` | builds the image for both platforms into an archive, tries it, also with an engine and with a push to a registry of the job, and hands it on as the artifact `image` | read |
| `publish` | for a tag only: compares the archives with `checksums.txt` and the image with its digest, as the two jobs named them, then signs the records, pushes the image ([release/push-image.sh](release/push-image.sh)), and creates the release last | write the release, the image, and the records |

The jobs that build and test only read. `publish` builds nothing: it publishes
what the others handed over. The tests in
[release/publish_test.go](release/publish_test.go) hold this.

`binaries` builds without a cache: its `setup-go` has `cache: false`, because
the action restores a build cache by default, and another run of the repository
could have written it. `image` sets up no Go and builds in the Dockerfile, with
a builder that is new in every run. The test in
[release/goversion_test.go](release/goversion_test.go) holds this for every
`setup-go` of the release workflow.

On a pull request that changes the release workflow or the Dockerfile, the same
workflow builds everything and publishes nothing: `publish` does not run. Its
push of the image is tried in `image`, to a registry of that job. Its login, the
signing, and the release itself run for a tag only.

The image has no engine in it. Which engine and version to use is the user's
choice, and Terraform's licence does not allow everyone to pass it on.

The notes of a release are the file `docs/releases/vX.Y.Z.md` at the tag, if
there is one, and are made from the pull requests otherwise. Write the file
before the tag: what the release does, what it was tried with, and what it does
not do yet.

Where the file changes on `main` after the release, the workflow `notes`,
started on `main` with the version, shows how the page of the release differs
from it, and with `publish` replaces the text of the page
([release/notes.sh](release/notes.sh)). It also makes the title the version, which
it is on every page, and changes nothing else.

### Before a release

Tests show that the code does what its author meant. Two more checks, each by a
reader who did not write the code, show the rest. Both look at everything since
the last release, and both are done on what will be tagged:

1. **The code.** Bugs, errors that are swallowed, races between transactions,
   what runs before it is verified, and tests that would still pass with the
   change removed.
2. **The design.** Every checkable statement of [docs/DESIGN.md](docs/DESIGN.md),
   the records in [docs/adr/](docs/adr/), [docs/usage.md](docs/usage.md) with its pages, and
   the schemas in [docs/spec/](docs/spec/), against what the code does. A
   difference is settled one way or the other: the code changes, or the
   document does.

Before a minor release (v0.5.0, v0.6.0, ...), a third check looks at the whole
repository, and not only at what is new, since many small changes that are each
right can still not fit together. Its readers ask three things: do the principles
of [CLAUDE.md](CLAUDE.md) and [docs/DESIGN.md](docs/DESIGN.md) still hold in the
sum of what was built; are names, defaults, and refusals alike in every command
and in the action; and is a rule written once in the code. A question of design
that either answer fits is not settled on the way: all of them go to the
maintainer in one list, with the options and a recommendation.

Before every release, of any size, a check for vulnerabilities, on what will be
tagged. tfbraid runs with the credentials of a job and is given text that a pull
request chooses, so it is looked at as an attacker would:

- **What is known.** The job `vulnerabilities` (govulncheck) passes on the commit,
  and so do CodeQL and the scan for secrets. The Go release that `go.mod` names
  ([The version of Go](#the-version-of-go)), each module of `go.mod`, the base of the image, and each action
  that a workflow pins have no advisory that applies; one that does is updated
  first.
- **What is new.** A reader who did not write the code goes through everything
  since the last release and asks only this: what can a change, a state, an
  answer of a store, or a variable of the environment make tfbraid run, read,
  write, or print that the base branch and the maintainer did not choose.
  Commands and their arguments, paths and links, credentials in logs and reports,
  and what runs before it is verified.

A vulnerability of a released version is not described in public before the
version that fixes it is out ([SECURITY.md](SECURITY.md)).

What a check finds is fixed before the tag, or has an issue and a line
under "does not do yet" in the notes. A finding that touches the order
reserve, verify, apply, reconcile is always fixed first. Then:

3. All of `verify.yml` passes on that commit: start it on `main` after the
   last merge. The workflow `tag` refuses a commit without it.
4. [docs/validation/](docs/validation/) says what these checks, the one for vulnerabilities included, covered, what
   they found, and what they did not look at.

### After a release

Download an archive and check it against `checksums.txt`, run it, install with
`go install`, and look at the tags and platforms of the image. Then set the
commit of the job `action-release` to the new tag and run `verify.yml`.

## The README in Japanese

[README.ja.md](README.ja.md) is a translation of [README.md](README.md), which
is the one that counts. A change of one changes the other in the same pull
request. A test in [release/readme_test.go](release/readme_test.go) fails where
the two have other headings in number, other commands, or other links.

## Links between the documents

[docs/usage.md](docs/usage.md) is the first page of the guide, and its other
pages are in `docs/usage/`. A test in [release/links_test.go](release/links_test.go)
fails where a relative link of a markdown file leads to no file, or with `#`
to no heading and no anchor of it. A heading of the guide that moves or gets
another name keeps its old anchor in "Where things moved" of docs/usage.md,
because released notes and issues link to it. The anchors that docs/usage.md
had as one page are in `release/testdata/usage-anchors.txt`, and a test fails
where one of them leads nowhere.

## Security

See [SECURITY.md](SECURITY.md). Never put credentials, state files, or
transaction logs into issues, pull requests, or test data.
