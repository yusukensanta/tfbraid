# Running the engine apart

Part of [Using tfbraid](../usage.md). How `-isolate` keeps the code of a pull request away from the credentials of the job.

A plan runs code of the change: its providers and its `external` programs. By
default that code runs as you do, and can read and change what you can: the
other processes of the job, its files, and its variables. On Linux,
`tfbraid plan -isolate` keeps it away from them:

```bash
tfbraid plan -base origin/main -isolate
```

It is off by default, new, and for `plan` only. That is a decision: a provisioner
that misses a file in a plan costs a second run, but in an apply it leaves the
change half done, and the code of an apply has credentials that can write in any
case.

For an apply, what protects you is what its job holds and whose code it runs:

- apply only commits that someone read and approved, through an environment with
  required reviewers ([Comment and apply](github-actions.md#comment-and-apply));
- let it be a job of its own, on a runner that no plan used
  ([whom a workflow can trust](github-actions.md#whom-a-workflow-can-trust));
- give it credentials that end soon after the job, from a role that trusts that
  environment alone, and no other secret or token
  ([GitHub Actions](github-actions.md#github-actions), "What a job is given").

**What it does.** The code of the change cannot see the processes of the job or
their variables, its files, the checkout, the coordinator's file, or the report;
it cannot write to `$GITHUB_ENV`, to a directory on `PATH`, or, while it plans,
to the plugin cache; it cannot gain privileges; and nothing of it is left running
when the engine has ended. If tfbraid itself is killed, the engine goes on until it
ends, as without the option.

**What it does not do.**

- **It does not make the plan true.** Code of the change can still falsify what
  the report says about it. Read the commit before you approve it, as without
  the option.
- **It does not protect what the engine needs**: the state of the root module and
  the credentials of the cloud. Give a plan a role that can only read. If that
  role reads the coordinator too, so can the code, unless the engine has
  [credentials of its own](#other-credentials-for-the-engine).
- **It does not cut the network.** The code can reach whatever the job can,
  a metadata service with credentials of the machine included, and can send
  away what it reads.
- **It is about tfbraid's own engines.** What the job runs beside tfbraid is as
  it was, `terraform init` included. An `init` on the files of the change can start a
  program of the change, with everything that the job has: the backend can name
  settings with a `credential_process`, for example. So **run `init` on the base
  commit, and do not check out the change**: tfbraid reads it from git, by `-head`. The
  example [below](#other-credentials-for-the-engine) does so.

With `-isolate`, tfbraid stops if a file of settings in the repository names a program:
one that the backend names, or that `AWS_CONFIG_FILE`, `AWS_SHARED_CREDENTIALS_FILE`,
`TF_CLI_CONFIG_FILE`, or a variable of Google or kubectl leads to, or one in its usual
place where the home directory is in the repository. It also stops if the backend, such a variable, or
the home directory leads to a file of the repository that is not the same in the base
commit, whatever it says; a file of git-crypt or Git LFS never is. And it stops if any
settings of `az` are in the repository. Get credentials
in a step of their own, and keep such settings out of the repository. If the engine is
installed by a version manager, name the engine itself with `-engine`: a version manager
can read files of the directory that it is started in.

It also stops if git reads settings from a file of the repository, whatever they say:
a `.gitconfig`, for example, where `HOME` is the checkout, or a file that the settings
of the clone, or of that of a submodule, include. Set `HOME` to a directory outside of the
checkout for the job. A `~/.gitconfig` that a repository of your own tracks, as with
dotfiles, is refused as well: tfbraid cannot tell that no change alters it. Copy it, and
name the copy with `GIT_CONFIG_GLOBAL`.
With `isolate`, the action refuses every `HOME`, `XDG_CONFIG_HOME`, `GIT_CONFIG_GLOBAL`,
`GIT_CONFIG_SYSTEM`, `GH_CONFIG_DIR`, `CURL_HOME`, and `GOENV` in the workspace. It also
installs without the settings of git of the machine: where those name a proxy that git
needs, it builds from source and says so, which `HTTPS_PROXY` in the job avoids.

**What the engine is given.** Of the variables: `PATH`, `HOME`, those for
language, proxies, and certificates, and all that begin with `TF_`, `AWS_`,
`GOOGLE_`, `GCLOUD_`, `CLOUDSDK_`, `ARM_`, or `AZURE_`. The log names the ones
that are left out. If a provider needs one, name it: `-isolate-env GITHUB_TOKEN`.
Then the code of the change has it as well.

Of the files: `/usr`, certificates, the engine, and the plugin cache if
`TF_PLUGIN_CACHE_DIR` names it. The home directory is empty. Name what a provider
needs beside that, by its absolute path, and the engine can read it:

```bash
tfbraid plan -base origin/main -isolate \
  -isolate-file "$AWS_WEB_IDENTITY_TOKEN_FILE" -isolate-file /opt/hostedtoolcache/Python
```

A variable whose file the engine cannot see is a warning in the log. These need
to be named most often: a file of credentials; `~/.netrc` or `~/.gitconfig` for
private modules, which init fetches; a local mirror of providers; and a program
outside of `/usr` that an `external` data source runs. If the engine is
installed by a version manager, name the engine itself with `-engine`.

**What it needs.** Linux 5.12 or newer that lets you make user namespaces. If
it does not, tfbraid ends with an error (exit code 1) before it runs anything:
it never goes on without isolation. Many containers do not allow it. Ubuntu 24.04
does not by default, and neither does `ubuntu-latest` of GitHub, which was Ubuntu 26.04
when it was looked at in December 2026. This line of a workflow allows it, and with it
the tests of `-isolate` pass there:

```yaml
- run: sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
```

It opens something: from then on every program on that machine can make user
namespaces, and with them reach parts of the kernel that are otherwise for root,
where there have been bugs. On a runner of GitHub, which is new for every job
and where the job can become root anyway, that changes little. On a machine that you
keep, weigh it, or give tfbraid alone a profile of AppArmor. The action never
runs this line by itself. Without it, a plan with the input `isolate` fails, and the
error of the step has this line. How to ask the action for all of this is
under [A plan that is kept apart](github-actions.md#a-plan-that-is-kept-apart).

Run tfbraid as an ordinary user. As root it works, and the log says that an
ordinary user is safer: what the engine can see of the system it then reads as
root.

## Other credentials for the engine

tfbraid reads the state and the coordinator, and a provider reads the resources.
With one role, the code of a change can do both. `-isolate-credentials` gives the
engine a second set of AWS credentials and keeps the first from it.

**What it does not protect against:**

- **Reading the state of this root module.** The engine is given a copy of it, and
  so the code has it. What is kept from the code is the coordinator, with
  the key of the digests and the transactions of others, and the rest of the bucket.
- **Someone who can change the workflow.** On `pull_request` the workflow file is
  that of the pull request, and an edited one can take tfbraid's role itself. What can
  prevent that is the trust of the role: GitHub can put the workflow of a job
  that uses a reusable workflow into the subject of its token (`job_workflow_ref`),
  and the role can then trust a reusable workflow at a fixed ref alone. This was not
  tried.
- **A second role with a way to the first**: one that may take it on
  (`sts:AssumeRole`), or a metadata service of the machine. The network is not cut.
- **Other clouds.** It is for AWS. `GOOGLE_*`, `ARM_*`, and all of `TF_*`, such as
  `TF_HTTP_PASSWORD`, are given to the engine as before. With a coordinator in
  Google Cloud Storage or Azure Blob Storage the option is an error. With one in
  Postgres or in a file (`sqlite:`) it is none: tfbraid does not try whether the engine
  reaches that coordinator, and the log says "Not tried". With one in S3 it is an
  error unless the credentials of the engine are refused there.
- **An apply.** Like `-isolate`, it is for `plan` only.
- **A job that runs `init` on the change.** That runs with tfbraid's credentials,
  outside of any isolation, and can start a program of the change, which then has
  them. The order in the example matters.

**How to use it.** Leave tfbraid's credentials in the plain `AWS_*` variables or
wherever they are, since `terraform init` needs them as well. Put those of
the engine into three variables, all of them required. Check out the base commit and
nothing of the change; `-head` names the change, and git has it:

```yaml
# Not run on GitHub: an example.
- uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
  with:            # the base, not the change; with the history of all branches
    ref: ${{ github.event.pull_request.base.ref }}
    fetch-depth: 0
    persist-credentials: false
- id: engine       # may read the resources, and nothing of the state's bucket
  uses: aws-actions/configure-aws-credentials@<full commit SHA>
  with:
    role-to-assume: <role of the engine>
    aws-region: <region>
    output-credentials: true
    output-env-credentials: false
- uses: aws-actions/configure-aws-credentials@<full commit SHA>
  with:            # may read the state and the coordinator
    role-to-assume: <role of tfbraid>
    aws-region: <region>
- run: terraform init
- run: sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0 # see above
- uses: yusukensanta/tfbraid@<full commit SHA>
  with:
    command: plan
    base: HEAD
    head: ${{ github.event.pull_request.head.sha }}
    isolate: "true"
    isolate-credentials: "true"
  env:
    TFBRAID_ISOLATED_AWS_ACCESS_KEY_ID: ${{ steps.engine.outputs.aws-access-key-id }}
    TFBRAID_ISOLATED_AWS_SECRET_ACCESS_KEY: ${{ steps.engine.outputs.aws-secret-access-key }}
    TFBRAID_ISOLATED_AWS_SESSION_TOKEN: ${{ steps.engine.outputs.aws-session-token }}
```

The credentials reach tfbraid through `env` of the step. The action has no input for
them and never will: an input is no place for a secret.

The commit of a pull request from a fork is in no branch of the repository: fetch
`refs/pull/<number>/head` first, which checks out nothing.

A pull request that adds the root module cannot be planned this way, because its own
backend block would say which state tfbraid reads and gives to its code. Merge the root
module with its backend block and without resources first, or plan it without
`-isolate-credentials` and with a role that can read nothing else.

**What the role of the engine needs:** to read the resources, as the provider
does in a plan, and nothing on the coordinator or the state of this root module. Three
things can need more:

- *A module that comes from S3*: init fetches it with the credentials of the engine.
- *`terraform_remote_state` from S3*: the engine reads it with its own credentials.
  Allow `s3:GetObject` on exactly those state objects. Terraform (tried with 1.6.6)
  also lists the bucket below `env:/` first, which takes `s3:ListBucket`; OpenTofu
  (tried with 1.13.11) goes on without that. Limit it with the condition `s3:prefix`.
  The code of the change can read every state that you allow here.
- *A resource that is not found*: the engine then also reads it with the settings that its
  provider had before, such as another region or role, and with these same credentials. If
  the role may not read there, the plan stops with `STATE_DRIFT`, as for a lost object:
  see [A resource that is not found](troubleshooting.md#a-resource-that-is-not-found).

**What is checked.** Before an engine runs, tfbraid tries to read the registry and
the digest key of an S3 coordinator with the credentials of the engine, and the
state, at the place that `init` recorded. It goes on only
if the store refuses. If it does not, the command ends with exit code 1 and says
what to change:

| The error says | Do this |
|---|---|
| a variable is not set, or empty | look at the step that gets the credentials |
| the two access keys are the same | give the engine another role |
| the credentials of the engine can read an object | take that right from its role: it may be the same role twice |
| the store told them that an object does not exist | the role may list the bucket: limit `s3:ListBucket`. This comes up before the first apply |
| the credentials do not work | they have expired, or are not whole |
| nothing shows that they cannot read it | the store failed, or answered something else; the error has its code |
| a variable or a file has the credentials of tfbraid | leave out that `-isolate-env`, or name less with `-isolate-file` |

This rests on the store answering a refused read with the status 403 and the code
`AccessDenied`, as S3 does. MinIO and moto do so, too. RustFS was not tried. With a
store that uses another code the command always ends with an error.

The state that is tried is the one that `init` recorded, also where `-backend-config` gave
its key. The log says what was not tried, such as a coordinator in a file. That the role
cannot write is never tried: see to it in its policy.

Of the job's `AWS_*` variables the engine then gets only the region, the endpoints, the
CA bundle, and a few switches. The log names those that are withheld.
