# Using tfbraid

tfbraid lets several pull requests apply to one Terraform or OpenTofu state at
the same time, as long as they do not touch or depend on the same things. It
runs the unmodified `terraform` or `tofu` binary and keeps your backend.

Status: plan, apply, land, status, show, recover, reconcile, rollback, mode, and export work.
Tested with the built-in `terraform_data` resource on Terraform 1.6 to 1.17 and
OpenTofu 1.6 to 1.13, and with the AWS provider against an emulator; the basic
flow also on a real AWS account; rollback with the built-in resource only. Try it
on a state you can afford to repair.

## Install

- The GitHub Action, described below, needs no install.
- With Go: `go install github.com/yusukensanta/tfbraid/cmd/tfbraid@latest`
- A binary from the [release page](https://github.com/yusukensanta/tfbraid/releases),
  or the image `ghcr.io/yusukensanta/tfbraid`.

The image contains tfbraid and git, and no engine. Add yours:

```dockerfile
FROM ghcr.io/yusukensanta/tfbraid:latest
ARG TOFU=1.13.11
RUN wget -q -O /tmp/tofu.zip "https://github.com/opentofu/opentofu/releases/download/v${TOFU}/tofu_${TOFU}_linux_amd64.zip" \
 && unzip -q /tmp/tofu.zip tofu -d /usr/local/bin && rm /tmp/tofu.zip
```

## The life of a change

```
branch ──plan──▶ review ──apply──▶ merge ──land
                 (digest)  │                │
                           └ reservation held ┘
```

1. **Plan.** In the initialized root module, on the branch of the change:

   ```bash
   tfbraid plan -base origin/main -coordinator s3://my-bucket/tfbraid/v1/prod -pr owner/repo#12
   ```

   `-coordinator` can be left out in every command when the repository names it
   or it follows from the backend: see [the coordinator](#the-coordinator).

   It prints what the change would do, a plan digest, and the commit that
   was planned. Exit code 3 means that another transaction is in the way; the
   report says which and what can be done. Nothing is reserved.

   The digest is of that commit: it covers what the plan writes, the content
   of the commit, and what `init` fetched for it (the versions of the
   providers, and the modules that were downloaded), and what the filters of
   git made of its files. A plan cannot show what
   a provisioner, an `external` data source, or an action of a provider runs,
   so the content is what an approval is of. Where a change runs such code,
   the plan says so in the note `OPAQUE_EFFECT`, with the resources: read
   what they run before you approve.

   **What an approval means: read the commit, not only the comment.** A
   plan is made by running code of the pull request: its providers, its
   `external` data sources, its modules. Code that runs in the job that
   reports can change what that job reports, the comment file and the report
   included, and nothing in that job can rule it out.

   What holds, whatever that code does:
   - The apply plans the commit that you name, itself, and applies what that
     plan says or stops with `PLAN_CHANGED`. A digest or a commit that a
     comment made up does not get anything else applied: either the plan of
     the apply does not have that digest, or the commit named is the one
     that is planned and applied.
   - In a workflow of its own for the comment
     ([GitHub Actions](#github-actions)), the first paragraph of the
     comment is written by a job that ran none of that code, and names the
     commit that the workflow ran the plan for. That paragraph is as true as
     the workflow files of the default branch, against the code of a change
     and against a pull request from a fork.

   What does not hold: that the rest of the comment, below the line, says
   what the commit does. It is only as true as the code of that commit lets
   it be, and so is a plan that a provider of the change made up. So before
   you approve, look at the commit that the first paragraph names, and above
   all at whether it adds or changes anything that runs at plan time: an
   `external` data source, a provider or its version, a module. Approving
   the digest approves that commit to run with the credentials of the apply.

   A comment is no gate, either. Someone who may push a branch to the
   repository can run a workflow of their own and post a comment that looks
   like this one, first paragraph included. What decides whether an apply
   runs is who may approve it and what its credentials trust: see
   [whom a workflow can trust](#whom-a-workflow-can-trust).

   `-base` is a commit of your clone, and tfbraid does not fetch. Fetch the
   base branch right before every plan and apply (`git fetch origin main`): on
   a base from before another change landed, tfbraid plans nothing and answers
   `STALE_BASE`. See [a base branch that is behind](#a-base-branch-that-is-behind).

   Every command that has `-base` takes the base branch in two forms.
   `origin/main` is the branch as the last fetch left it. `main`, the bare
   name, is what git takes it for: a local branch `main` if your clone has
   one, which is only as new as you made it. Where the clone has nothing of
   that name, as in the checkout of a CI job, `main` is the branch `main` of
   the remote `origin`, and of no other remote. tfbraid refuses a name that is
   not clear, and plans nothing: a bare name that a tag has on another commit
   than the branch of `origin` or than the local branch, and a bare name of a
   branch of `origin` that git can also take for something else, such as the
   first digits of the ID of an object. A name that git keeps for itself,
   such as `FETCH_HEAD`, and one that begins with the name of a remote, such
   as `upstream/main`, are never taken for a branch of `origin`. A name that
   is no commit is an error, and the log says where tfbraid looked for it.

2. **Apply** what was reviewed, with the commit and the digest of the plan.
   The report of the plan has both, as `head_sha` and
   `transaction.plan_digest`, and as `apply_command`; the comment shows them
   in one line to copy:

   ```bash
   tfbraid apply -base origin/main -coordinator s3://my-bucket/tfbraid/v1/prod -pr owner/repo#12 \
     -head 4f0c...e91a -digest sha256:... -wait 15m -actor agent:my-bot
   ```

   With `-digest`, `-head` is the ID of that commit, whole, as the plan
   printed it. A branch, `HEAD`, `refs/pull/12/head`, or a short ID is
   refused with `PLAN_CHANGED` before anything is planned and before the
   coordinator is opened: such a name can stand for a newer commit than the
   one that was approved, and planning a commit runs its providers and
   external programs with the credentials of the apply. tfbraid asks git, so
   it is the object that decides and not the look of the argument: a tag or
   a branch whose name looks like an ID, and the ID of an annotated tag, are
   refused as well. `-auto-approve`, which approves no plan, takes any name.

   tfbraid plans again and applies only if the digest is the same. If the
   pull request, a provider version, a downloaded module, or what a filter of
   git made of a file changed since the approval, it is not: the answer is
   `PLAN_CHANGED`, nothing is applied, and the report shows the plan, the commit, and the digest to approve now. A
   base branch that moved on does not change the digest, unless it changed a
   file that a filter of git makes, such as an encrypted one: see
   [Rules to keep](#rules-to-keep). It reserves
   what the change writes and reads, applies in a private copy, and merges only
   what it wrote into the shared state, with what its plan read again of data
   sources. `-wait` queues instead of giving up. An apply that is still
   blocked when its wait is over ends with 3 and the result `blocked`; its
   report gives the transaction the status `ABORTED`, because it reserved
   nothing and nothing waits any more, or `PARTIAL` if it was the retry of a
   transaction that had applied a part.

3. **Merge** the pull request. Until then the change is applied but not on the
   base branch, so tfbraid keeps the reservation: any plan from the base branch
   would otherwise undo it.

   Merge after the apply, not before. Once the pull request is merged, the
   base branch has it and there is nothing left to compare it with: see
   [a pull request that was merged before it was applied](#a-pull-request-that-was-merged-before-it-was-applied).

   `tfbraid apply` never merges. With GitHub Actions, a job after the apply can
   do this step and the next one:
   [merge and land in the same run](#merge-and-land-in-the-same-run).

4. **Land**, from the base branch after the merge:

   ```bash
   tfbraid land -coordinator s3://my-bucket/tfbraid/v1/prod -pr owner/repo#12
   ```

   This brings outputs up to date and releases the reservation. The job can
   be run again: landing again releases nothing more, and in the same checkout
   it changes nothing. `-actor kind:name` says who lands, as for an apply: the
   journal of the transaction keeps it as `land_run`, which `tfbraid show`
   prints. A transaction without a journal, as a repair of `reconcile -apply`
   that had nothing to apply, keeps none. `tfbraid status -actor` does not
   list who landed: it would have to read the journal of every transaction
   that landed.

   `land` records the commit that is checked out where it runs as the commit
   of the base branch that has the change. From then on, a plan or an apply
   whose base commit does not contain it is refused with `STALE_BASE`. So the
   checkout has to be the base branch and nothing else. Where it cannot be,
   name the commit with `-base`, after a fetch:
   `tfbraid land -base origin/main -pr owner/repo#12`. If the files that are
   checked out are not those of that commit, or a file of Git LFS is only a
   pointer there, the outputs are not brought up to date: a note `NOT_SETTLED`
   says so, and `tfbraid reconcile` does it, in a checkout that has the files. A
   landing that recorded
   the wrong commit is put right by running `land` for the transaction again:
   see [a base branch that is behind](#a-base-branch-that-is-behind).

   Before it releases anything, `land` checks two things, and ends with exit
   code 3 if one is not so:

   - *The apply is finished.* A PARTIAL transaction is refused
     (`PARTIAL_APPLY`). Apply it again, which works after the merge as well:
     see [after a failed apply](#after-a-failed-apply).
   - *The base branch has the change* that was applied. tfbraid asks git for
     that, and no hosting service: a merge commit, a fast-forward, a squash,
     and a rebase all count, also if the same lines were changed since. If the
     change is certainly not there, the landing is refused (`NOT_MERGED`):
     see [a landing that is refused](#a-landing-that-is-refused). If the clone
     cannot tell, `land` goes on and says so.

   `-skip-outputs` releases without bringing outputs up to date, and does not
   run the engine. It is for the case that this step fails: `land` then ends
   with an error and releases nothing. The outputs stay as they are until
   another landing or `tfbraid reconcile` brings them up to date.

`tfbraid status` shows who holds or waits for what. `tfbraid reconcile` checks,
apart from any change, that state, configuration, and resources still agree:
see [Reconcile](#reconcile). `tfbraid rollback <tx>` undoes a transaction: see
[Rolling back](#rolling-back). `tfbraid export` prints how often changes were in
each other's way: see [Measuring](#measuring).

## The coordinator

Processes find each other through the coordinator.

| Where the jobs run | Coordinator | Needs |
|---|---|---|
| CI with separate runners | `s3://bucket/prefix` | `s3:GetObject`, `s3:PutObject`, `s3:ListBucket`; conditional writes |
| CI with separate runners | `gcs://bucket/prefix` | a role with the permissions [below](#a-coordinator-in-google-cloud-storage). Tried with an emulator only |
| CI with separate runners | `azblob://account/container/prefix` | a role with the rights [below](#a-coordinator-in-azure-blob-storage). Tried with an emulator only |
| One machine | `sqlite:/path/to/log.db` | a local disk |

The state bucket with its own prefix is a good place. With S3, plan needs read
access only: see "Commands that only read" below. Do not expire objects under
the prefix with a rule for the whole prefix:
see [what can be deleted](#what-can-be-deleted).

Without `-coordinator`, `TFBRAID_COORDINATOR`, and `coordinator` in the file
below, tfbraid puts the coordinator beside the state. It reads the backend block
of the root module on the base branch:

| Backend block | Coordinator |
|---|---|
| `s3` with `bucket` and `key` written out | `s3://<bucket>/tfbraid/v1/<key without .tfstate>` |
| `local`, or none | `sqlite:<root module>/.terraform/tfbraid.db` |
| anything else | none: set `coordinator` |

"Anything else" includes a bucket or key that comes from `-backend-config` or a
variable, a `local` backend with a `path`, and a root module that the base
branch does not have yet. Every command but plan then stops and says so; plan goes on without a forecast. The S3 coordinator is opened with the region
and credentials of the environment, not with those of the backend block.

### A coordinator in Google Cloud Storage

```bash
tfbraid plan -base origin/main -coordinator gcs://my-bucket/tfbraid/v1/prod
```

Write `gcs://`, as Terraform calls its backend; `gs://` is refused. tfbraid does
not derive this coordinator from a `gcs` backend: name it, with `-coordinator`,
`TFBRAID_COORDINATOR`, or `coordinator` in the file below. **It was tried with an
emulator (fake-gcs-server) and not on a real bucket.** The roles and settings
here follow the documentation of Google and were not tried on a real bucket
either. Try it with a state that does not matter first.

**The bucket:**

- *No retention policy, no default hold, and no object retention* on the
  objects of the coordinator: they are replaced all the time. A command that
  writes refuses a registry that is under one. If the bucket of the state has
  one, use another bucket.
- *Uniform bucket-level access*, for the conditions in the roles below.
- *Soft delete* can stay on. It is the way back if somebody deletes the log. The
  bucket pays for each replaced copy for as long as it is kept.
- *No public access.* Reading the coordinator includes the key of the digests.
- A default encryption key of the bucket (Cloud KMS) needs nothing from tfbraid.
  Keys that the client has to send are not supported.

**The roles.** Make custom roles with these permissions and bind them on the
bucket:

| Who | Permissions |
|---|---|
| Audit: `status`, `show`, `export`, `mode` | `storage.objects.get`, `storage.objects.list` |
| Plan, and `reconcile -dry-run` | the same; and `storage.objects.create`, with the condition below, if a plan may create the key for digests before anything was applied |
| Apply, land, rollback, recover, reconcile, `mode aggressive` | `storage.objects.get`, `storage.objects.list`, `storage.objects.create`, `storage.objects.delete` |

- `storage.objects.delete` is what Google Cloud Storage asks for to *replace* an
  object. tfbraid deletes nothing. But whoever has that role can delete the log,
  so give it to the job that applies and to no other.
- The condition for the plan, in a binding of its own:
  `resource.name == "projects/_/buckets/my-bucket/objects/tfbraid/v1/prod/digest-key.json"`.
- The other permissions can be limited to the prefix with
  `resource.name.startsWith("projects/_/buckets/my-bucket/objects/tfbraid/v1/prod/")`,
  but not `storage.objects.list`: whoever may list sees the names of all objects of the
  bucket. Bind it without the condition, or use a bucket for the coordinator alone.

**The credentials** are the Application Default Credentials: the file that
`GOOGLE_APPLICATION_CREDENTIALS` names; else, if it is there, the file that
`gcloud auth application-default login` writes,
`$HOME/.config/gcloud/application_default_credentials.json`, and on Windows
`%APPDATA%\gcloud\application_default_credentials.json` (`CLOUDSDK_CONFIG` is not
read); else those of the machine from its metadata server. In GitHub Actions, run
[google-github-actions/auth](https://github.com/google-github-actions/auth) with
workload identity federation after the checkout and before tfbraid. It writes a
file `gha-creds-….json` into the checkout; add `gha-creds-*.json` to `.gitignore`.
tfbraid refuses a file that git tracks, or that is reached through a link that git
tracks. The variables of the backend of Terraform,
such as `GOOGLE_CREDENTIALS` and `GOOGLE_BACKEND_CREDENTIALS`, are not read for the
coordinator.

**Limits.** Google Cloud Storage takes about one write a second of one object, and
every reservation, apply, and landing changes the list of transactions of its
state. tfbraid waits and tries again, for a minute or a little more. So a few applies at the
same moment take some seconds longer; many in a row are too much for it. Give
each state a coordinator of its own.

**`-isolate`.** With `-isolate` the engine is given the variables that begin with
`GOOGLE_`, and with `-isolate-env` and `-isolate-file` whatever you name. So the
code of the change has what those credentials may do, the coordinator included,
if they lead to it from there. Give a plan credentials that may only read.
`-isolate-credentials` is for AWS, and is an error with this coordinator.

**An emulator.** `STORAGE_EMULATOR_HOST`, which the libraries of Google read as well, takes
one on this machine in place of Google, without credentials, and the log says so. Another
address is an error. If a job sets it for something else, unset it for tfbraid.

### A coordinator in Azure Blob Storage

```bash
tfbraid plan -base origin/main -coordinator azblob://myaccount/tfstate/tfbraid/v1/prod
```

The address has the name of the storage account, the container, and a prefix.
`azurerm://` and `https://` are refused. tfbraid does not derive this coordinator
from an `azurerm` backend: name it, with `-coordinator`, `TFBRAID_COORDINATOR`, or
`coordinator` in the file below. **It was tried with an emulator (Azurite) and
not on a real storage account.** The roles and settings here follow the
documentation of Microsoft and were not tried either. Try it with a state that
does not matter first.

**The container** has to exist. tfbraid does not make it.

- *No policy for immutable storage and no legal hold*: the objects of the
  coordinator are replaced all the time. A command that writes refuses a
  container with either. If that of the state has one, use another container.
- *No leases* on the objects of the coordinator, as a backup or another tool can take
  them. A command that writes ends with an error if `registry.json` has one when it
  starts. Later it waits for a lease to end, for about half a minute, and then ends with an error that says
  so. If that is an apply that has begun, it ends with exit code 4: its resources are
  changed, and `tfbraid recover` settles the transaction once the lease is gone.
- *Soft delete and versioning* can stay on. They are the way back if somebody
  deletes the log, and you pay for each replaced copy for as long as it is kept.
- *No public access.* Reading the coordinator includes the key of the digests.
- *The public cloud of Azure only*, by the address `<account>.blob.core.windows.net`.

**The roles.** Make custom roles with these rights and assign them on the
container. All begin with `Microsoft.Storage/storageAccounts/blobServices/containers/`:

| Who | Data actions | Actions |
|---|---|---|
| Audit: `status`, `show`, `export`, `mode` | `blobs/read` | none |
| Plan, and `reconcile -dry-run` | the same; and `blobs/add/action`, with the condition below, if a plan may create the key for digests before anything was applied | none |
| Apply, land, rollback, recover, reconcile, `mode aggressive` | `blobs/read`, `blobs/write`, `blobs/add/action` | `read`, to see whether a policy keeps blobs from being replaced |

- The built-in role *Storage Blob Data Reader* has what the first line needs. *Storage Blob
  Data Contributor* has what the last one needs and can delete as well, which
  tfbraid never does.
- The condition for the plan, on the assignment of a role that has `blobs/add/action`:

  ```
  (
   (
    !(ActionMatches{'Microsoft.Storage/storageAccounts/blobServices/containers/blobs/add/action'})
   )
   OR
   (
    @Resource[Microsoft.Storage/storageAccounts/blobServices/containers/blobs:path] StringEquals 'tfbraid/v1/prod/digest-key.json'
   )
  )
  ```

  The first part is needed: without it the condition holds for reading as well, and the plan could
  read nothing but the key.

**The credentials** come from the environment, by one of these ways. The log says
which one was taken:

| Where | Set |
|---|---|
| GitHub Actions | the permission `id-token: write`, `AZURE_TENANT_ID`, and `AZURE_CLIENT_ID` |
| Kubernetes with workload identity | nothing: `AZURE_FEDERATED_TOKEN_FILE` and the other two are there |
| Another CI | `AZURE_TENANT_ID`, `AZURE_CLIENT_ID`, and `AZURE_CLIENT_SECRET` |
| A virtual machine in Azure with a managed identity | nothing, or `AZURE_CLIENT_ID` for one that you assigned |
| Your own machine, after `az login` | `AZURE_TOKEN_CREDENTIALS=AzureCLICredential` |

```yaml
permissions:
  id-token: write
  contents: read
env:
  TFBRAID_COORDINATOR: azblob://myaccount/tfstate/tfbraid/v1/prod
  AZURE_TENANT_ID: ${{ vars.AZURE_TENANT_ID }}
  AZURE_CLIENT_ID: ${{ vars.AZURE_CLIENT_ID }}
```

- The application needs a federated credential for the repository, as for
  [azure/login](https://github.com/Azure/login). tfbraid does not need that action: it asks
  GitHub for a token itself, and for a new one when the first ends.
- A secret or a token file goes before the token of GitHub. The two together are an error.
- The login of `az` is taken only where the variable asks for it, and never with `plan -isolate`.
- A token file and `az` must not be files of the repository, and nothing in the directory with the
  settings of `az` (`AZURE_CONFIG_DIR`, or `~/.azure`) may be, nor a link on the way to it.
- Shared keys, connection strings, signatures (SAS), and certificates are not supported. The
  variables of the backend and the provider of Terraform (`ARM_*`) are not read for the coordinator.

**`-isolate`.** The engine is given the variables that begin with `ARM_` and `AZURE_`,
`AZURE_CLIENT_SECRET` included, and it can reach the metadata service of the machine. So the
code of the change has what those may do, the coordinator included. Give a plan an identity
that may only read. It is not given the variables by which a job asks GitHub for a token.
`-isolate-credentials` is for AWS, and is an error with this coordinator.

**An emulator.** `TFBRAID_AZBLOB_EMULATOR=https://127.0.0.1:10000` takes one on this machine in
place of Azure, by https and an address of loopback. Azurite needs `--oauth basic`, `--cert`, and
`--key`, and `SSL_CERT_FILE` makes tfbraid trust its certificate on Linux. It protects nothing.

**What only a real account shows,** and nobody has seen yet: the status that Azure gives for a blob
that is already there, for a version that no blob has, and for a version where there is no blob;
whether a token for the one account is given and taken by each of the ways; and the roles above
with their condition. [ADR 0013](adr/0013-azure-blob-over-the-rest-api.md) has what is expected and how that is known.

### Workspaces, and one coordinator for each state

A coordinator is for one state. When tfbraid derives it, every
workspace but `default` gets its own, so that changes to different workspaces
do not wait for each other and `land -pr` finds the transaction of the selected
workspace:

| Backend block | Coordinator of the workspace `<name>` |
|---|---|
| `s3` | `s3://<bucket>/tfbraid/v1/<key without .tfstate>/workspaces/<name>` |
| `local`, or none | `sqlite:<root module>/.terraform/tfbraid-<name>.db` |

The workspace is the one that the engine would use: `TF_WORKSPACE`, else what
`terraform workspace select` chose in the root module, else `default`. A name
with two dots in a row gives no coordinator: set `coordinator`.

A coordinator that you name, with `-coordinator`, `TFBRAID_COORDINATOR`, or
`coordinator` in the file below, is used as it is, whichever workspace is
selected. **If you use workspaces and name the coordinator, give each workspace
its own**, for example `TFBRAID_COORDINATOR=s3://my-bucket/tfbraid/v1/app/$TF_WORKSPACE`.
The same goes for several root modules.

**One coordinator is for one state.** tfbraid compares the lineage of the
state, the ID that the engine gave it when it was created, with that of the
transactions in the coordinator. If they differ, or if there is no state where
there was one, plan, apply, rollback, and reconcile end with "the shared state
that this work tree reads is not the one that the coordinator is for", and
nothing is reserved or written. Then:

- Look first whether the job runs in the right directory and workspace, with
  the right backend and coordinator. An empty state usually means that one of
  them is wrong, or that the state was deleted: restore it.
- **Workspaces or root modules shared one coordinator.** Earlier versions
  allowed that. Before you upgrade, end what is in flight (`tfbraid status`
  must list nothing), then give each state a coordinator of its own, at a new
  place for each. The old one keeps the transactions of all of them and fits
  none: use it with `-coordinator` to look something up. If you have upgraded
  already, `tfbraid land` and `tfbraid recover` still work in the shared one
  and end what is in flight.
- **The state was created anew on purpose**, as with a workspace that was
  deleted and has the same name again. With nothing in flight:
  - Where tfbraid derives the coordinator, delete the old one: see
    [what can be deleted](#what-can-be-deleted). The next command makes a new
    one in its place.
  - Where you name it, name another. `coordinator` in the file is one for all
    workspaces, so with workspaces set `TFBRAID_COORDINATOR` in the job, with
    a place for each.

  That is for a person or a job of yours to do; there is no option that skips
  the check.

### Changing the backend

tfbraid refuses a pull request that changes where the state is kept
(`unsupported`): the state and the coordinator of a root module belong
together, and an apply would write a state that nobody else looks at. The same
holds for a file of the repository that the backend names, such as one of
`shared_config_files`: it can lead to another state, and start a program. You
change the backend by hand, on the base branch, while nothing is in flight:

1. **Stop every job that runs tfbraid** for this root module: plan, apply,
   land, reconcile, and rollback, until step 6. After the merge of step 4, a
   job with a new checkout initializes the new backend, whose state is still
   empty.
2. **End what is in flight**, in every workspace. `tfbraid status` must list
   nothing: land what is merged, roll back or merge and land what is applied
   and not merged, recover what is QUARANTINED.
3. **Keep the old backend initialized.** In a checkout of the base branch from
   before the change, run `terraform init`. If tfbraid derives the
   coordinator, note its place: the tables above give it for the old block.
4. **Merge a pull request that changes the block and nothing else.** It is
   merged without a plan or an apply by tfbraid, whose plan of it is
   `unsupported`; review it like any change.
5. **Move the state.** In the same checkout, pull the base branch and run
   `terraform init -migrate-state`. The engine asks whether to copy the state
   to the new backend, for workspaces as well: read what it asks, since not
   every backend has workspaces. Then `terraform plan` must show what it
   showed before, in every workspace; a plan that creates everything reads an
   empty state. The old state stays where it was: keep it as a backup under
   another name, or make it unwritable, so that no old checkout uses it.
6. **Take care of the coordinator**, before the jobs start again:
   - If you name it (`-coordinator`, `TFBRAID_COORDINATOR`, or `coordinator`
     in the file), it stays the same and nothing is to do.
   - If it is derived, the new block gives another place, or none (a backend
     other than `s3` and `local`, a `path`, a key that is not written out).
     The easy way is to keep the old one: set `coordinator` in
     `.tfbraid/config.yaml` to the old place, in the pull request of step 4.
     With workspaces, the file has one coordinator for all: use
     `TFBRAID_COORDINATOR` in the jobs, with one for each.
   - To move it from one place in a bucket or container to another of the same
     kind, copy every object below the old
     prefix to the new one before anything uses the new one
     (with S3, `aws s3 cp --recursive`); the workspaces are below the prefix of
     `default`. The objects do not name their place. A SQLite file is copied
     as a file while no command runs. There is no way from SQLite to one of the others.
   - A new, empty one works, too, since nothing is in flight. What is lost:
     strict mode, if `reconcile` had switched it on: the new one is aggressive;
     rollback and `land` of transactions from before, the causes that
     reconcile names, the rates, the check that a base is as new as the last
     landing, and every digest that was approved and not applied.
7. **Start the jobs again.** Open pull requests need nothing if the job checks
   out the merge with the base branch. In a job that checks out the branch of
   the pull request, the work tree still has the old block, and tfbraid ends
   with the error that the work tree has another backend configuration: bring
   the branch up to date.

To take a root module away altogether, first apply a pull request that deletes
its resources and keeps the backend block.

Upgrading: earlier versions derived one coordinator for all workspaces of a
root module. Before you upgrade, land or recover the transactions of every
workspace but `default` (`tfbraid status` lists them). One that is left is not
found at the new place: pass the old one, as in the first table, with
`-coordinator` to land or recover it.

On a runner that GitHub hosts, every job is a new machine, so a SQLite
coordinator would be empty in every job. Apply, land, recover, rollback, and
reconcile refuse it there; the [commands that only read](#commands-that-only-read) warn. If one job runs every tfbraid command, set
`TFBRAID_ALLOW_LOCAL_COORDINATOR=1`.

### Commands that only read

Plan, status, export, show, `mode` alone, `reconcile -dry-run`,
and `recover -show` reserve nothing and record nothing, and leave the coordinator
as it is. In a bucket or a container, read access is enough. With SQLite, the file is opened
read-only: they do not bring a file of an older tfbraid to the form of their
own version, so looking at it locks nobody out.

- **The one exception** is the key for digests, which a plan creates if there
  is none and it may: without it a plan has no digest to approve. In a bucket or a container that
  is the object `digest-key.json`. With SQLite, a plan makes the file if it is
  not there, with the key and no transaction, and says so on standard error:
  `there was no log at sqlite:..., and this plan made one`. A plan that may not
  write goes on without a digest.
- **Where nothing was ever recorded**, also where only a plan ever was,
  `status`, `export`, `show`, `mode`, and `recover -show` end with exit code 1 and name the
  place in the log, instead of an empty list or rates of nothing. Plan and
  `reconcile -dry-run` go on and say it on standard error: `nothing was ever
  recorded at the coordinator ...`. If you see that where changes were applied
  before, the path or the prefix is wrong. For a new place, the first apply
  ends it.
- **`registry.json was deleted`** (S3, GCS, Azure Blob): the list of transactions is gone and
  `probe.json` shows that there was one. Every command stops, a plan too,
  because it could not see a conflict. Restore the object, without the field
  `index` if it has one ("Upgrading from v0.2.7 or older" below says why).
- **`the log has schema version ...`** (SQLite): an older tfbraid wrote the file
  and it does not have what the command reads. Any command of this version that
  writes, such as an apply or a land, brings the file to the new form. An older
  tfbraid refuses it from then on, so upgrade every job that uses the file
  first. Status and plan read the older form as it is.
- **`A process stopped while it wrote to the log`** (SQLite): run a command that
  writes, such as `tfbraid recover <tx>` for the transaction that was stopped.
- They do not test, as an apply does, that the bucket refuses a write whose
  condition fails.

### What can be deleted

Every command reads the list of transactions, `registry.json` in a bucket or a container. A
transaction that has ended leaves that list with one of the applies from 24
hours later on, so it stays small. A plan that was made from a state older
than that is made again. Nothing is lost by it: tfbraid keeps every
transaction in its history, and `rollback`, `reconcile`, `land`, `recover`,
`show`, and `export` find it there.

tfbraid never deletes the history. It is small, a few small files for each
transaction, so the safe choice is to keep it. If you want a lifecycle rule for
the bucket or the container, give it one of the prefixes below, never the prefix of the coordinator
itself:

| Under the prefix of the coordinator | May expire | What is lost |
|---|---|---|
| `registry.json`, `probe.json`, `digest-key.json` | **never**, however old | the reservations; the check that they are there; the comparison with every digest in the log |
| `tx/` | only after a time that no transaction holds its reservation for, and that you will not look back beyond: a year, not a month | see below |
| `records/` | not before `tx/`: give both the same rule, or none | the index of the transactions under `tx/`: one without its entry is missing where the history is listed, and nothing says so in `export`, `show -pr`, or a second `land -pr` |
| `verifications/` | after 90 days, if `tfbraid reconcile` runs on a schedule. The latest must stay: without it, reconcile takes every transaction for new | the drift repair rate of that time |
| `attempts/` | after the longest time that you give to `tfbraid export -since` | the block and conflict rates of that time |
| versions that are not current, in a bucket or container with versioning | at any time | nothing: tfbraid reads the current ones |

**`tx/` holds what is in use, too.** A transaction that still holds its
reservation has its journal and the record of its writes there, and a rule
goes by the age of an object, not by what it is for. Without them `recover`
does not find what was created, and a rollback is not possible. Before you
turn such a rule on, look at `tfbraid status` for transactions that are older
than it. Afterwards:
- a transaction whose files are gone cannot be rolled back, and neither can any
  transaction that began before it ended, because it may depend on them;
- `reconcile` says `unknown` where it cannot name a cause, if its last run is
  longer ago than the rule;
- `export` counts what is left;
- `tfbraid show` prints what is left and says what it misses: without
  `record.json` a transaction that the list forgot has no record (`NO_RECORD`),
  and no writes; without events or writes it says `INCOMPLETE`; without its
  attempts and verifications those lists are just shorter, and nothing says
  that they were longer.

With SQLite, all of this is in one file: keep it.

**When you delete a workspace, delete its coordinator.** It is the one case in
which `registry.json` goes, and then all of it goes. A coordinator is for one
state, and a workspace that is created again under the same name, as a preview
environment is, has a new one: with the old coordinator, plan and apply
refuse it. Do it when `tfbraid status` lists nothing for the workspace, after
`terraform workspace delete`, with the place that the tables under
[Workspaces](#workspaces-and-one-coordinator-for-each-state) give:

- S3, Google Cloud Storage, or Azure Blob Storage: every object below the prefix of that workspace,
  `<prefix of default>/workspaces/<name>/`, with the slash at the end:

  ```bash
  aws s3 rm --recursive "s3://my-bucket/tfbraid/v1/prod/terraform/workspaces/preview-12/"
  ```

  With the others that is `gcloud storage rm --recursive` or `az storage blob
  delete-batch --pattern`, which were not tried here. Look first at what they would delete.

  Never do this with the prefix of `default`: the coordinators of all other
  workspaces are below it. Deleting `registry.json` alone does not work:
  tfbraid then says that it was deleted.
- SQLite: the file `.terraform/tfbraid-<name>.db` of the root module, while no
  command runs, and `tfbraid-<name>.db-journal` if it is there.

The history of the workspace is lost with it: rollback, `show`, and the rates.

### Upgrading

**Before every upgrade, land or recover every transaction that `tfbraid status` shows,
and upgrade all jobs that share a coordinator at once.** What follows says why, version
by version.

Upgrading from v0.5.0 or older, if a job uses the action more than once: pin every use
in the job to the same commit. The first one installs tfbraid for all of them, and the
action ends with an error where that tfbraid is older than itself.

Upgrading from v0.5.0 or older: `tfbraid land` now writes who landed to the journal of
the transaction, as an event `land_run` that older versions do not know. It is the last
thing before the release, so a transaction that has landed is the only one that has it
as a rule, and older versions read those as before; their `show` prints the event
without its value. One case is left. If a landing of this version is killed, or the
coordinator refuses its release, right after the event, the transaction still holds, and
`recover -state` of an older version then refuses the kept state as "older than what was
applied last". Run the landing again with this version, or recover with it. A name
`-base main` in a clone without a local branch `main` was an error and is now the branch
of `origin`; with a tag `main` on another commit it is refused.

Upgrading from v0.5.0 or older, if a job lands with the action and sets `base`:
`command: land` with a base that is not `origin/NAME` or the whole ID of a commit now
ends with an error. Before, such a name was passed on unfetched, and the landing could
record an old commit of the base branch. Write `origin/` and the name of the branch.

Upgrading from v0.5.0 or older, if a file of the repository has settings of AWS that
`AWS_CONFIG_FILE` or `AWS_SHARED_CREDENTIALS_FILE` names: a job that checks out a pull
request which changes that file, or a branch from before the base branch changed it, ends
with an error now. So does one whose file, or a file of the repository that its
backend names, names a program (`credential_process`) while a change is checked out.
And in a job for a pull request, status, show, export and mode need the base branch
fetched (`origin/` and its name) once such a file is in the repository. See
[Settings in the repository](#settings-in-the-repository) for the ways on. A job
whose file is the same on the base branch goes on as before.

Upgrading from v0.4.1 or older, if you use the AWS provider: a transaction that an
older version reserved is met by what this version plans, but it lacks the claims
that are new. So a conflict that only this version knows, such as that of the
record `www` with a `www.example.com` that is being applied, is found once the
older transaction has ended. The same goes for a security group without `vpc_id`
beside one of its name in a VPC, and for an `aws_lambda_permission` that names its
function by the name beside a function URL that names it by the ARN.

Upgrading from v0.3.2 or older, if you use the AWS provider: **before you
upgrade, end what is in flight**: land or recover every transaction that
`tfbraid status` shows. Jobs that share a coordinator should all have one
version. What an older version reserved also lacks the claims that are
new in this version, such as that of a queue policy on its queue, and is
protected as it was before. In strict mode it does not meet this version at all
where a type has gained a rule, such as two policies of one queue: this version
no longer claims the type as a whole for it. All of this is over when the last
such transaction has ended.
[policy-aws.md](policy-aws.md) has the keys of every type.

Upgrading from v0.2.8 or older: **before a scope can switch to
[strict mode](#strict-mode), every job that uses its coordinator should have
this version.** Older versions do not know the mode and would not obey it. So
the run of `tfbraid reconcile` that first switches changes the format of the
list of transactions, by itself and at a time that nobody chose, and every
older version then stops with "registry format 4 is not supported" (only its
`export` from a SQLite file goes on). An apply
of an older version that is running at that moment still changes its resources
and the state, can no longer write to the list, and is left QUARANTINED:
`tfbraid recover <tx>` of this version ends it. Until the first switch both
versions work with the coordinator. After it there is no way back to an older
version, also when strict mode is off again. An older version also refuses
`mode: strict` in `.tfbraid/config.yaml`. If one of the first runs of reconcile
after the upgrade switches, look at the causes that `tfbraid mode` names, with
`tfbraid show <tx>`: if the pull request of such a transaction was merged, and
another one was merged on top of it without an apply, that is how older versions
counted and nothing went wrong, so switch back with `tfbraid mode aggressive`.

Upgrading from v0.2.7 or older, with a coordinator in S3: this version keeps an
index of the transactions, so that reading the history no longer lists every
event that was ever written. The first command that reads the history and may
write, such as `land` or `rollback`, makes the index: one read and one small
object for each transaction in the history, which takes about half a minute for
10,000 of them, and jobs that start at the same time each do it. Both versions
can work with the coordinator at the same time, but each apply or landing of
the older one makes the next reader check the index again. If the role of a job
may write or list only some of the prefixes of the coordinator, add `records/`:
without it everything works, the history is read as slowly as before, and the
log says so. If you ever put an older `registry.json` back, take the field
`index` out of it first: it can say that the index is complete when it is not,
and the history then lacks transactions without a word. The next command that
reads the history and may write puts it right. An older `registry.json` also
has the older mode: look at `tfbraid mode` afterwards.

Upgrading from v0.2.8 or older, if the repository uses Git LFS or another
filter of git: files are now planned as a `git checkout` gives them. A
repository with a file in Git LFS needs `git lfs install` and credentials for
the LFS server in every job that plans, applies, rolls back, recovers, or
reconciles, or `lfs: leave` for the files that Terraform never needs. Without,
these commands answer `UNSUPPORTED`, also where an older version did not mind.
Merge `lfs: leave` only when all jobs have this version: an older one refuses
the setting. A digest that an older version made of files that a filter
changes, or with a git configuration that writes CR LF, matches no more: the
apply answers `PLAN_CHANGED` and shows the digest to approve. The jobs that
run `land` or `reconcile` need a checkout with the content (`lfs: true` for
`actions/checkout`), or they leave the outputs as they are and say so. See
[Rules to keep](#rules-to-keep).

Upgrading from v0.2.8 or older, if you use `-keep-state`: `recover` now writes
in the journal who ran it, and `recover -state` of an older version then refuses
the kept file as "older" than what was applied. Use this version for
`recover -state`, on every machine that may run it.

Upgrading from v0.2.1 or older: this version records, with each landing, the
commit of the base branch that has the change, in the list of transactions. An
older tfbraid does not know that record and would write the list without it.
So the first landing by this version that records a commit, with
`tfbraid land` or by a repair of `tfbraid reconcile -apply`, changes the
format of the list, and every older version then stops, in every command, with
"registry format 3 is not supported". An apply of an older version that is
running at that moment still changes its resources and the state, can no
longer write to the list, and is left QUARANTINED for `recover`. So let the
applies that are running finish, and then upgrade every job that uses the same
coordinator at the same time: the action in every workflow, and the binary
wherever a person runs it. Until the first landing of this version, both
versions work with the list, and the landings of the older version record no
commit. There is no way back to an older version after that landing.

Upgrading from v0.1.0, whose list kept everything: a long list gets shorter by
up to 50 transactions with each apply. v0.1.0 cannot work with a list that is
not complete: it stops with "registry format 2 is not supported" from the first
apply of a newer version that takes something out of it. A coordinator that
has a transaction that ended more than a day ago, which is every coordinator
that was in use for longer than that, is changed by the first such apply, at
once. An apply of v0.1.0 that is running at that moment still changes its
resources and the state, can no longer write to the list, and is left
QUARANTINED for `recover`. So let the applies that are running finish, and
then upgrade every job that uses the same coordinator at the same time.

## Settings in the repository

Settings that every job shares go into `.tfbraid/config.yaml` at the top of the
repository. Every field is optional:

```yaml
version: 1
engine: tofu                                  # terraform | tofu | auto
coordinator: s3://my-bucket/tfbraid/v1/prod   # or gcs://…, azblob://…, sqlite:/path/to/log.db, or auto
allow_untested_engine: false
inputs:                                       # what -input names, for every plan
  - terraform.tfvars
keep_state: /mnt/encrypted/tfbraid            # what -keep-state names; not set: nothing is kept
mode: aggressive                              # or strict
lfs:
  leave: [docs/media, assets]                 # files of Git LFS there are not fetched
```

- `engine`: `terraform` or `tofu`, as found in `PATH`. `auto`, the default,
  takes `terraform` if it is installed, else `tofu`. If a file named
  `terraform-bin` or `tofu-bin` is beside the one that `PATH` gives, tfbraid
  runs that: it is the engine behind the wrapper script of
  `hashicorp/setup-terraform` and `opentofu/setup-opentofu`. The same holds for
  a name given with `-engine` or `TFBRAID_ENGINE`; a path is used as given.
- `coordinator`: as `-coordinator` takes it. `auto`, the default, is described
  above.
- `allow_untested_engine`: what `-allow-untested-engine` sets.
- `inputs`: files and directories that every plan needs and git does not
  track, as `-input` takes them: a list of paths relative to the root module.
  See [Name what git ignores](#rules-to-keep).
- `keep_state`: a directory, as `-keep-state` of `apply` and `rollback` takes
  it. If the changes are applied and the backend does not take the state, the
  state of the transaction is written there, for `tfbraid recover -state`. A
  relative path is a place in the root module, and so in the checkout: name
  a whole path outside of it, such as one on an encrypted volume. A place in
  the checkout that a symbolic link leads to is refused before anything is
  planned, since the link could be one of the pull request: the result is
  `unsupported`, exit code 5, the finding names the link as
  `cfg:file:<path>`, and the log says where it points. Without the
  field and the option nothing is kept. See
  [When the backend refuses the state](#when-the-backend-refuses-the-state).
- `lfs`: `leave` is a list of files and directories, relative to the top of the
  repository, without patterns. It says that **neither the configuration nor a
  provider reads them**. Files of Git LFS there are not fetched and
  stay pointers; submodules are part of the paths. If it is wrong, tfbraid
  refuses a pointer that the configuration reads with `file` or the like, but it
  cannot see one that a provider opens: that plan is made from the pointer. A
  tfbraid that does not know the field yet ends every command with
  `unknown field "lfs"`, so update all jobs before you merge it.
- `mode`: `strict` turns [strict mode](#strict-mode) on and keeps it on.
  `aggressive`, the default, leaves it to the coordinator: it does not turn off
  what tfbraid has switched on.
- `apply_on` and `proxy` exist with one value each (`pr`, `off`). Their other
  values are refused as not built yet.

An unknown field or another `version` is an error with the number of the line;
the log of the run names the field.

**The file counts as it is on the base branch.** Plan and apply read it from
the commit `-base`, never from the pull request or the work tree, so a pull
request cannot change the checks that apply to itself. A change to the file
takes effect when it is merged. Rollback, land, recover, and
reconcile read it from their `-base`, which is `HEAD` unless you say otherwise.
Status, show, mode, and export read it from `HEAD`:
run them in a checkout of the base branch. One consequence: a pull request that
changes `coordinator` is applied with the old one, so land it with
`-coordinator` and the old value.

**Settings of AWS in the repository count as the base branch has them, too.** They say
with which account tfbraid reads a coordinator in S3 and the engine a state there, and they
can name a program that gives the credentials (`credential_process`). So every command
stops, before it opens the coordinator or runs an engine, if a file that
`AWS_CONFIG_FILE` or `AWS_SHARED_CREDENTIALS_FILE` leads to is one of the repository
and is not the same in the base. The same goes for `~/.aws/config` and
`~/.aws/credentials` where the home directory is in the repository. The error names the
file and what leads to it.

The base is the commit of `-base`. A command that has none, or was given none or `HEAD`,
takes the base of the pull request where GitHub Actions names one (`GITHUB_BASE_REF`, in
a run for `pull_request` or `pull_request_target`, as `origin/` has it), and otherwise
what is checked out: then only what is not committed differs. So in every other job that
checks out a change (a run for a comment or by hand, another CI), give `-base` to the
commands that take it, and run status, show, export and mode in a checkout of the base
branch.

A file that is the same in the base can still name a program, and the program, or a file
that it reads, can be of the change. So where another commit than the base is checked
out, a file that the repository tracks and that names a program is refused whatever the
base has. In plan, apply and rollback this goes for a file that the backend names, too.
(That such a file is as the base has it is part of the comparison of the backend, which
is older; a root module that a change adds brings its own.)

What to do:

- **A pull request that changes such a file** is not planned or applied from a checkout of
  itself, which is what the examples under [GitHub Actions](#github-actions) check out.
  Change the file in a pull request of its own and merge that without tfbraid. Or run
  tfbraid in a checkout of the base branch and give plan and apply the change with
  `-head`: then the file of the base branch is the one that is used.
- **A branch from before the base branch changed the file** is refused where the job
  checks out the branch itself, as the examples do for an apply. Bring the branch up to
  date.
- Or have a step of the job write the settings to a file that git does not track. Such a
  file is not of the repository, wherever it lies, and nothing is asked of it.

A link of the repository on the way to the file has to be the same link in the base. One
that leads out of the repository, a file of a submodule, and a file of another
repository that lies in the checkout are refused always, since no commit of the
repository has what they say. A file that a repository around the checkout has, as a
`~/.aws/config` that is kept in git with other files of a home directory, is not looked
at: no change of this repository alters it. Nor is anything looked at where git is not
installed, and the commands that need it fail by themselves. With
[`-isolate`](#running-the-engine-apart) the rule is stricter, and covers the settings of
other tools as well.

What wins: an option, then `TFBRAID_ENGINE` and `TFBRAID_COORDINATOR`, then the
file, then the default. `auto` can be given at every level. `-input` does not
replace `inputs` of the file: it adds to it. `-keep-state` wins over
`keep_state`, and no variable names that place. The GitHub Action follows the same
order: its inputs are options.

### Rules for resource types

Two resources at different addresses can stand for one real object: two rules
of one security group, or two pull requests that each create a bucket of the
same name. tfbraid finds these from the planned values. Every write claims its
own object, by the attributes `id` and `arn`. What else a type touches is said
by rules: those that ship with tfbraid, and over them, by resource type, those
of `.tfbraid/policy.yaml` at the top of the repository:

```yaml
version: 1
rules:
  - type: aws_vpc_security_group_ingress_rule
    touches:
      - { attribute: security_group_id, as: aws_security_group, mode: c }
  - type: aws_s3_bucket
    natural_key: [bucket]
```

The first rule says that a rule belongs to the group that `security_group_id`
names, and that several rules of one group may change together (`c`), but not
beside a change of the group itself. The second says that two buckets with one
value of `bucket` are one object, also before either exists. All fields are in
[DESIGN.md](DESIGN.md), section 13.4.

Where a provider has two resource types for one kind of object, a rule says
so, and both types then claim one object by one key:

```yaml
  - type: aws_alb
    same_as: aws_lb                # an aws_alb is an aws_lb
```

Write it only for a type whose create makes a new object. A type that takes
over an object which exists, as the `aws_default_` types do, needs more:
[policy-aws.md](policy-aws.md) says what the built-in rules do for those.

Where an object can be named by its name or by its ARN, the rule of its type says
where the ARN has the name, and both forms then claim one object:

```yaml
  - type: aws_ecs_cluster
    arn_name: "arn:*:ecs:*:*:cluster/{name}"
```

The built-in rules do that for Lambda functions, KMS keys, ECS clusters, secrets,
DB instances, and S3 buckets. If you have a rule of your own for one of these types, it
replaces the built-in one as a whole: add the line, which
[policy-aws.md](policy-aws.md#one-object-two-forms) has.

The same goes for `same_as`. If you have a rule of your own for
`aws_docdb_cluster`, `aws_neptune_cluster`, an instance of one, or
`aws_elasticsearch_domain`, add the `same_as` of the built-in rule: without it
your type has keys of its own. A rule of yours whose `same_as` names one of these
types makes a chain, and every change of its type takes the whole state until it
names the type that the built-in rule names, `aws_rds_cluster`,
`aws_db_instance`, or `aws_opensearch_domain`. From v0.5.0 on the same holds for the
cluster snapshots, subnet groups, and parameter groups of DocumentDB and Neptune,
which are those of RDS.

A rule of your own also has to repeat what else the built-in rule of its type says:
`lower_case` for the types in
[policy-aws.md](policy-aws.md#upper-and-lower-case), `dns_name` for
`aws_route53_record`, `default_parts` for `aws_security_group`, and `unset: none`
for the arguments in
[policy-aws.md](policy-aws.md#arguments-that-are-left-out). Without them the type is
treated as v0.4.1 treated it.

Some fields came after the first version of the format. The file still says
`version: 1`, and a tfbraid that does not know a field ends every plan and apply
with an error that names it and the line. So **update every job before you merge a
file that has one**:

| Needs | What | For |
|---|---|---|
| v0.5.0 | `unset: none` in an entry of `touches` | an argument that names nothing when a new resource leaves it out |
| v0.5.0 | `lower_case: true` | a type whose names are the same in upper and lower case |
| v0.5.0 | `dns_name` | an attribute with a DNS name, which can be written with and without its zone |
| v0.5.0 | `arn_name: "arn:*:s3:::{name}"` | an ARN without region, account, and kind |
| v0.5.0 | `default_parts` | a part of `natural_key` that stands for a default when it is left out |
| v0.5.0 | the step `*` in an `attribute`, as in `vpc.*.vpc_id` | the attribute of each block of a list |

The claims show in the footprint of the JSON report as keys that begin with
`real:`, such as `real:aws/aws_security_group/sg-0abc`: the provider, the type,
and the ID or name. If the rule of the resource has `same_as`, there is one key
with the type that it names, and one with the type itself. Such a key holds an ID or a name as the plan has it. A
value that the plan marks sensitive is never put into one.

For some types the ID is itself a secret value: the ID of a `random_string` is
the string. So a report and its comment have the ID only for a type that a
rule names. For any other type the key reads
`real:random/random_string/hmac:c2a6a799f6c050d6`: a digest that is the same
in every report of one coordinator, so that you can match a conflict.
`tfbraid show -object-ids` prints the ID.

**A rule publishes the IDs of its type**, whatever the rule is for, a rollback
class included. Name no type in `policy.yaml` whose ID is a value that people
who read your pull requests may not see.

Like `config.yaml`, the file counts as it is on the base branch: a pull request
that changes it is still planned and applied with the rules of the base
branch. A file that tfbraid cannot read as a policy stops plan and apply with
an error that names the line, or says that the log has it; it does not fall back to the built-in rules.

A rule also says how well a change to a type can be undone, which the plan
shows for every resource in the column "Rollback" before anything is applied:
`reversible`, `lossy`, or `irreversible`. Without a rule a create and an update
are reversible, and a replace and a delete are lossy.

```yaml
  - type: aws_db_instance
    stores_data: true              # a delete or replace cannot be undone
    one_way: [engine_version]      # nor can an update of this attribute
  - type: aws_sqs_queue
    rollback: { delete: irreversible }
```

A rule can also say by which ID an object of a type is imported, where that is
not the `id` that an apply reports. `tfbraid recover` needs it for what a job
that died had created, and, together with `natural_key`, it lets recover look
for an object whose creation was cut off ("A job that died", below):

```yaml
  - type: aws_iam_role
    natural_key: [name]
    import_id: "{name}"            # {attribute} stands for its planned value
  - type: aws_s3_object
    import_id: "{bucket}/{key}"
```

Write both fields only from what the provider documents for the type: the
natural key must be what the cloud keeps unique, and the import ID must find
an object by exactly that. Recover takes an object that it finds this way for
the one that the job was creating. Where objects of several kinds share their
names, as database clusters of several engines do, name the attribute that tells
them apart with `import_check: [engine]`: an object without the planned value
there is left to you.

When a rule names a value that the plan cannot give, the change takes the
whole state for itself, and the reason is on the key `*` of the footprint. That
happens when the value is sensitive, when the type has no such attribute, and
when the value is not known before the apply, unless it comes only from
resources that the same pull request creates or replaces. It also happens when
the value should name an object of a type with an `arn_name`, and is neither a
name nor a complete ARN. A rule that names
an attribute which is often computed makes many changes exclusive: name the
attributes that the configuration sets.

A rule that names an attribute which the type does not have is another
matter: every change of a resource of that type then takes the whole state.
It happens with a mistyped rule, and with a provider that is older or newer
than the rule was written for. The plan says so in a note with the code
`EXCLUSIVE_CHANGE`, which names the type and the attribute; it shows in the
comment of the pull request as "Note". Correct the rule, or replace a
built-in rule by one of your own for the type, or change the version of the
provider.

## Rules to keep

- **Every apply goes through tfbraid.** A plain `terraform apply` from a branch
  does not see reservations and can undo the changes of others.
- **Land after every merge.** A transaction that is not landed blocks others.
  Land in a checkout of the base branch that has the merge, never in one of
  the pull request.
- **Apply before the merge.** A pull request that is merged is in its base
  branch, and nothing of it is left to apply: where the state then lacks
  what the base branch says, an apply of it is refused with
  `MERGED_NOT_APPLIED`.
- **Fetch the base branch before every plan and apply.** tfbraid plans on the
  commit that `-base` stands for in your clone and does not fetch. The GitHub
  Action does it for a base of the form `origin/main`, and for no other name.
- **Commit what the plan needs.** tfbraid plans commits, not the work tree:
  an uncommitted change of a tracked file is left out, with a warning.
- **Name what git ignores.** A file or directory that the plan needs and git
  does not track, such as `terraform.tfvars` or a built artifact, is given with
  `-input`, relative to the root module and once for each path:

  ```bash
  tfbraid plan -base origin/main -input terraform.tfvars -input build
  ```

  What every plan needs can be listed once, as `inputs` in
  `.tfbraid/config.yaml`; `-input` adds to that list. In a repository with
  several root modules, each of them needs what the list names. The GitHub
  Action takes the paths in its input `inputs`, one on each line.

  Give the same inputs to `plan` and `apply`; `land` needs none. A transaction
  records the paths of its inputs, not their content. `recover`, and an apply
  or a rollback that continues its transaction after `PARTIAL_APPLY`, use the recorded paths
  when you give no `-input`, and say so. If you give others, those are used,
  with a warning.

  tfbraid copies these files beside both the base and the head
  configuration. So a new value in such a file is never the change of a pull
  request: it shows as `pending` in the plan of a change that depends on it, and
  the digest of that plan changes with it. A path that leaves the root module,
  goes through a symbolic link, does not exist, or is tracked by git is refused.
  Single values can also come through the environment (`TF_VAR_...`).
- **Give the engine only these options through the environment:** `-var`,
  `-var-file`, `-parallelism`, `-lock-timeout`, `-input`, `-no-color`, and
  `-compact-warnings`. Terraform and OpenTofu add what `TF_CLI_ARGS` holds to
  every command, and what `TF_CLI_ARGS_plan`, `TF_CLI_ARGS_apply`,
  `TF_CLI_ARGS_state_push`, and the like hold to that command. tfbraid looks at
  all of these variables, also at one for a command that it does not run. If
  one holds another option, tfbraid stops before it runs the engine and names
  the variable and the option: take the option out, or unset the variable for
  the steps that run tfbraid.

  The other options would change what is planned and applied, or switch off a
  check of the shared state: `-target`, `-replace`, `-destroy`, `-refresh`,
  `-state`, and `-backend-config`, `-force` for a `state push`, and `-lock`,
  with which a push or an apply would write the shared state while someone
  else holds its lock.

  An engine takes an option only for the commands that have it, and stops with
  an error of its own at any other. `TF_CLI_ARGS` goes to every command, and
  the first one that tfbraid runs is `version`: of the options above, it has
  `-no-color` in every supported version and no other. So an option such as
  `-var-file` belongs in `TF_CLI_ARGS_plan`, and not in `TF_CLI_ARGS`.

  **Give `-var` and `-var-file` to `plan`, and to nothing else:**

  ```bash
  export TF_CLI_ARGS_plan='-var-file=envs/prod.tfvars'
  ```

  tfbraid passes these two on wherever it reads resources again, as `recover` and
  `reconcile` do and a plan that is made twice, so that it looks in the same region
  and account. An apply has the values in its plan.
  - A path is relative to the root module. The file is that of the commit, so it
    must be in the repository or an `-input`. A file that is only in your work tree
    is not found, unless you name it with an absolute path.
  - Take both out of `TF_CLI_ARGS_apply` and `TF_CLI_ARGS_import`. The same options
    there, in the same order, do no harm to the reading, but Terraform 1.6.6 and
    OpenTofu 1.6.3 refuse them beside a saved plan, so that no apply gets through.
    Others than for `plan` are refused by tfbraid before it reserves anything.
  - Put an option with a space or another special character into single quotes, as
    in `'-var=name=a b'`. tfbraid refuses a value that the versions of the engines
    read in different ways, such as one with a `;` outside of quotes, and one with a
    dash after a space, also in quotes.
  - Run `recover` and `reconcile` with the same `TF_CLI_ARGS_plan` as the apply. A
    secret is better in `TF_VAR_<name>`, which every command of the engine reads by
    itself.
- **Check out submodules, with their history.** A module in a submodule is
  planned at the commits that the base branch and the pull request record.
  tfbraid reads both from the checkout of the submodule, so run
  `git submodule update --init --recursive` and do not clone submodules
  shallowly. In GitHub Actions: `submodules: recursive` beside `fetch-depth: 0`.
- **Set up the filters of git where tfbraid runs.** Files are planned as a
  `git checkout` gives them: line endings are converted where `.gitattributes`
  asks for it, and the filters of your git configuration run. The attributes
  come from the commit, and the command of a filter from the git configuration
  only; give it as a program on the `PATH` or as an absolute path, not relative
  to the repository. A filter that fails stops the command, `required` or not,
  and it cannot ask for a password: set up a credential helper.
  - The approval of a plan covers what your filters made of the files. So plan
    and apply with the same git configuration, or the apply answers
    `PLAN_CHANGED`. It does so as well when a file that a filter makes, such as
    an encrypted one, was changed on the base branch since; the log then names
    the files. A change of a file in Git LFS or of one whose line endings are
    converted does not do that, but the setting does: `core.autocrlf` or
    `core.eol` that writes CR LF has to be the same for plan and apply.
  - A filter must not change the configuration itself (`.tf`, `.tofu`, the lock
    file) in more than its line endings: that is `UNSUPPORTED`. A variable file
    that a filter decrypts is fine, and the log names it.
- **Files in Git LFS.** tfbraid fetches their content for `plan`, `apply`,
  `rollback`, `recover`, and `reconcile`. The job needs `git lfs install` and
  credentials that can read from the LFS server; in GitHub Actions, those that
  `actions/checkout` leaves in the clone, with `contents: read`.
  The image of tfbraid has git and not Git LFS: add it to your own image with
  `apk add git-lfs` and `git lfs install --system`.
  - If a pointer is left, the command answers `UNSUPPORTED` and names the file,
    also for a file that the configuration does not read, because tfbraid cannot
    see what a provider opens. So do not set `GIT_LFS_SKIP_SMUDGE` for tfbraid.
    If the content cannot be fetched, the command ends with an error, and the
    log names the file and has what Git LFS said.
  - If a file or directory is one that Terraform never needs, such as videos, name
    it in `lfs: leave` of [the settings](#settings-in-the-repository) on the base
    branch. Its files in Git LFS are then not fetched, and a job that needs no
    others does not need Git LFS.
  - `.lfsconfig` of the repository is not read, because a pull request can
    change the server in it. If your LFS server is only named there, name it in
    the job: `git config lfs.url https://lfs.example.com/repository`.
  - "The content of a file of Git LFS is not what its pointer in the commit
    says": the copy in the clone was damaged or replaced. `git lfs fsck` finds
    it; a fresh clone has it right.
  - `land` and `reconcile` bring outputs up to date in your work tree, with its
    files as they are there. If a file of Git LFS is only a pointer in it, and
    `lfs: leave` does not name it, they leave the outputs as they are, because
    one could get a value made from the pointer. A note `NOT_SETTLED` says so,
    and the log names the file. Clone with the content for these two:
    `lfs: true` for `actions/checkout`, or `git lfs pull` before the command.
    For a file below `.terraform/modules`, run `git lfs install`, delete that
    directory, and run `init` again.
    What another filter makes is not checked there, so a file that is encrypted
    in git has to be decrypted in the work tree of these jobs, too.
- **Give a job only what the pull request may have.** Planning runs code
  from the pull request, and so does applying. Whatever the job holds, that
  code can take: the cloud credentials, a token, the files of the runner. So
  run plan with read-only cloud credentials and without a token that can
  write, and let a job that runs nothing of the pull request post the
  comment: the workflows under [GitHub Actions](#github-actions) do. A token
  with `pull-requests: write` in the job of a plan lets a thief write
  comments on pull requests, and approve them if the repository setting
  "Allow GitHub Actions to create and approve pull requests" is on: keep it
  off.
- **Pin what `init` fetches.** Commit `.terraform.lock.hcl`, and name modules
  by a commit or by an exact version of a registry, not by a branch or a
  range. The digest covers the versions of the providers and the modules that
  were downloaded, so a newer one after the approval is found: the apply ends
  with `PLAN_CHANGED`. But it is found after the plan of the apply, for which
  the newer provider was started, and an `external` program of the newer
  module ran, with the credentials of the apply. What the commit pins cannot
  move. Of a provider the digest has the version and not the content; the
  hashes of a committed lock file are what the engine checks.
- **Keep the names of a private workspace out of the repository.** tfbraid
  refuses a commit, with the result `unsupported`, whose root module has a
  file, a directory, or a link named `.terraform`, `terraform.tfstate`,
  `terraform.tfstate.backup`, `terraform.tfstate.d`,
  `.terraform.tfstate.lock.info`, `errored.tfstate`, or a name that begins
  with `tfbraid_override.`; a lock file `.terraform.lock.hcl` that is a link;
  and a root module whose directory, or one above it, is a link. It writes
  the state of its private workspace there, and a link would send that
  elsewhere. Most repositories ignore these names already. The finding names
  the file or the link as `cfg:file:<path>`, and the log of the run says what
  was found there: a file, a directory, or a link and where it points.
- **No backend in an override file.** A commit whose root module has
  `override.tf` or a file ending in `_override.tf` (or `.tofu`, `.tf.json`,
  `.tofu.json`) with a `backend`, `cloud`, or `state_store` block is refused
  as `unsupported`: tfbraid gives the private workspace its backend with an
  override file of its own, and yours would take it away. A backend block
  belongs in an ordinary file. The finding has the file as a key.
- **No change of the backend in a pull request.** A change that adds, removes,
  or changes a `backend`, `cloud`, or `state_store` block of the root module is
  refused as `unsupported`, with the file as a key. With OpenTofu that goes
  for the variables, locals, and files that such a block is made of; keep
  these simple, since tfbraid refuses what it cannot follow, such as a
  variable that is defined in a `.tf.json` or an override file, or
  `templatefile`. Moving the
  block to another file or formatting it is fine. How to change it:
  [Changing the backend](#changing-the-backend).
- **Name the directory of the root module itself.** tfbraid stops if a
  symbolic link of the repository is on the way to `-dir`
  (`working-directory` of the action), or if the directory is in a submodule:
  the commit that is checked out decides where these lead. Name the real
  directory, or clone the repository of the submodule by itself. In a work
  directory that is used again, as on a self-hosted runner, git leaves a
  submodule of an earlier checkout where it was; tfbraid says so and stops
  until you remove that directory and check out again. It also stops if git takes
  the directory, or one above it in the checkout, for a repository of its own,
  because it has files such as `HEAD` with `objects` or `refs`: tfbraid uses
  the repository that the checkout belongs to. If you set `GIT_DIR`, set
  `GIT_WORK_TREE` as well, both to absolute paths. The GitHub Action checks the
  same before it fetches. Links outside
  of the repository, as in the path of a home directory, are fine. In a
  workflow step, give the directory with `-dir` and not with the
  `working-directory` of the step, which resolves links before tfbraid starts.
- **Run tfbraid where the backend is that of the base branch.** tfbraid reads
  and writes the state through the backend that you initialized in the work
  tree. If the block there is not that of the commit `-base` (for `land`
  without `-base`: of the commit that is checked out), it ends with an error
  before it reads the state. `land -base` in a checkout with other files than
  those of that commit does not read the state: it lands, and says in a note
  that the outputs were not settled. If your job writes the backend into a file that
  git does not track, name that file with `-input` or in `inputs`; `land`
  takes it from what the transaction recorded. If your job fills a placeholder
  into a file that git does track, that does not work, because the block is
  then never that of a commit: leave the argument out of the block and give it
  with `init -backend-config`, or write the whole block into an untracked file.
- **Keep the arguments of init out of the pull request.** tfbraid does not see
  what `init -backend-config=...` was given, nor a variable of the backend
  that a job gives to OpenTofu, but for the content of a file of the repository that
  such an argument names. A job that gives values from its workflow
  chooses the state itself. A job that takes them from a file of the checkout
  lets the pull request choose: in a job for pull requests, take that file
  from the base branch, or write the values into the workflow or the backend
  block:

  ```bash
  git show origin/main:prod.s3.tfbackend > "$RUNNER_TEMP/prod.s3.tfbackend"
  ```

  ```bash
  terraform init -backend-config="$RUNNER_TEMP/prod.s3.tfbackend"
  ```

  The log has a warning where a pull request changes a file that looks like
  one, such as `*.tfbackend`.
- Set `TF_PLUGIN_CACHE_DIR`. tfbraid initializes two private copies for each
  plan, and without the cache each one downloads the providers. Make the
  cache anew in every job. A cache that jobs share
  on a runner that is kept between them is a place that code of an earlier
  job could have written: commit the lock file, against whose hashes the
  engine checks a cached provider, or do not share it.
  Nor may two jobs use one cache at the same time: Terraform does not promise
  that this works, and a job then fails with "text file busy" or with checksums
  that do not match. Within one command, tfbraid sees to it.

## When something goes wrong

| Exit code | Meaning | What to do |
|---|---|---|
| 3 | blocked: nothing was applied. Another transaction is in the way, or the plan needs an approval or another base | what the next action of the finding says, in the list below this table |
| 3, `WRITE_WRITE` | this change and another one write the same resource instance | wait until the other has landed, or split off the addresses that the finding lists |
| 3, `READ_WRITE` | one of the two writes what the plan of the other depends on | the same |
| 3, `CONFIG_SYMBOL` | one of the two changes a part of the configuration, such as a local, a variable, or a module call, that the other changes or depends on | the same |
| 3, `EXCLUSIVE_CHANGE` | one of the two holds the whole state, because nothing says what it can touch; the plan says why | wait until the other has landed; if it is yours that holds everything, change what the plan names as the reason |
| 3, `STALE_SNAPSHOT` | a change that conflicts with this one landed after the state was read | run the command again |
| 3, `REAL_RESOURCE` | this change and another one touch the same real object, under different addresses | wait until the other has landed, or split off the addresses that the finding lists; it also names the key |
| 3, `REAL_RESOURCE`, and the two objects are in different regions or accounts | the key is made of a name, which does not tell the region | wait until the other has landed: see [One name in two regions](#one-name-in-two-regions) |
| 3, `REAL_RESOURCE` with a key that ends in `/*` | strict mode is on, or was when the other change was reserved, and the two write resources of one type that has no rule | wait until the other has landed, or give the type a rule: see [Strict mode](#strict-mode) |
| 3, `OPAQUE_EFFECT` | this change and another one both run a provisioner or an external program | wait until the other has landed; see below |
| 3, `STALE_BASE`, next action `fetch` | the base commit is older than a change that has landed: the clone was not fetched since | fetch the base branch (`git fetch origin main`) and run the command again; in CI, run the job again. See [below](#a-base-branch-that-is-behind) |
| 3, `STALE_BASE`, next action `ask_human` | the base commit and the commit that a landing recorded have gone apart: a fetch does not help | find out which of the two is not the base branch; land the transaction again with `-base` and the base branch, or as the last way out `tfbraid recover -forget-base`. See [below](#a-base-branch-that-is-behind) |
| 3, `MERGED_NOT_APPLIED`, next action `apply_base` | the pull request is in the base branch already, no transaction of it applied this commit, and the state lacks what the base branch says at the resources that the finding lists | `tfbraid reconcile` compares them with the real resources, and `tfbraid reconcile -apply` applies the base branch. See [below](#a-pull-request-that-was-merged-before-it-was-applied) |
| 3, `MERGED_NOT_APPLIED`, next action `wait` or `recover` | the same, and a transaction of the pull request that has not ended holds those resources | wait until it has committed and run the command again; if it is QUARANTINED, `tfbraid recover <tx>` first |
| 3, `NOT_MERGED` or `PARTIAL_APPLY`, from `land` | the change that was applied is not in the base branch, or its apply did not finish; nothing was landed | merge or fetch, or finish the apply, then land. See [below](#a-landing-that-is-refused) |
| 3, `DRIFT_IN_RANGE` | real resources that the plan depends on kept changing while it was made, three times in a row | find out what changes them outside tfbraid, then run the command again; see below |
| 3, `PLAN_CHANGED` | the plan is not the one that was approved: the pull request, a provider version, a downloaded module, what a filter of git makes of a file, or the addresses of `-accept-loss` changed since, or the digest is of tfbraid v0.2.4 or older. Nothing was applied | review the plan of the report and approve its commit and digest |
| 3, `PLAN_CHANGED`, no transaction in the report | an apply with `-digest` whose `-head` is not the ID of a commit: a branch or another name, a short ID, a tag whose name looks like an ID, or the ID of an annotated tag. Nothing was planned | pass the commit of the approved plan as `-head`: `head_sha` of its report, in the comment beside the digest |
| 4, `PARTIAL_APPLY` | the apply failed part way; what happened is in the state. The finding lists the resources at which the engine reported the failure; why it failed is in the log of the run (standard error), never in the report or the comment | read the log, fix the pull request, and apply again: the same transaction continues |
| 4, `FOREIGN_WRITE` | someone changed a reserved resource in the state | `tfbraid recover <tx>` |
| 4, note `DRIFT_IN_RANGE` from recover | the change gives a resource another provider, or its provider other settings, or a change before it did so and was merged without an apply, and its object is not found; the entry stays in the state | look for the object with the provider and the settings from before the change: see [A job that died](#a-job-that-died) |
| 1, "the registry is damaged" | what the coordinator has does not have the form that tfbraid writes; nothing was read from it or changed | find out what else writes to that place. Then, with no apply running, put back the newest `registry.json` that was right, from the versions of the bucket, or the SQLite file from a copy |
| 1, `FOREIGN_WRITE` from recover or reconcile, beside an error | someone changed these resources in the state while the command ran. It wrote nothing of them there | reconcile: run it again. Recover: `tfbraid recover -show <tx>`, find out who writes the state, then recover again |
| 4, `STATE_NOT_COMMITTED` | the changes are applied, and the backend refused the state; the log of the run says why. The state of the transaction is kept only where `-keep-state` or `keep_state` says, and the command of the finding has the file | once the backend works again and the lease has run out: `tfbraid recover <tx> -state <file>` with the file, `tfbraid recover <tx>` without one; see [When the backend refuses the state](#when-the-backend-refuses-the-state) |
| 4, `IN_DOUBT` from recover, next action `ask_human` | a resource may exist that the state does not know, and recover could not find out. The finding lists the resources and numbers its reasons in their order; the log of the run has the ID of each object that it knows, or for a type that no rule of the policy names the command that prints it, and what the engine said | what the reason of the resource says; where it says nothing, look for the object and import or delete it. Then `tfbraid recover -release <tx>`. See [A job that died](#a-job-that-died) |
| 4, `IN_DOUBT` from apply, rollback, or `reconcile -apply`, next action `recover` | the engine or a provider was killed, the apply was interrupted while something was being created, the engine could not write its state, or its output was not read to its end, while tfbraid itself lived: a change has no known end, or the state may lack something, and the transaction is QUARANTINED. How the engine ended is in the log of the run | `tfbraid recover <tx>`, at once; do not run the job again before that. See [A job that died](#a-job-that-died) |
| 5, `UNSUPPORTED` with a file as key | the commit has a name that a private workspace needs for itself, an override file that sets the backend, or a file of Git LFS whose content is not there, or configuration that a filter of git changes | take it out of the repository, or out of the override file; for Git LFS, set it up in the job; see [Rules to keep](#rules-to-keep) |
| 1, `UNSUPPORTED` from recover, beside an error | recover cannot work with the file of the applied change that the key names: a name of the private workspace, a backend in an override file, a pointer of Git LFS, or what a filter made or could not make. Taking it out of the repository does not help, since recover takes the commit that was applied | what the error says: make Git LFS or the filter work and recover again, or put the state right by hand and end the transaction with `tfbraid recover -release <tx>` |
| 5, `UNSUPPORTED`, "another backend configuration than its base" | the change adds, removes, or changes where the state is kept, or a file of the repository that the backend names. Nothing was read or planned; the log says which block | take it out of the pull request; to change the backend, see [Changing the backend](#changing-the-backend) |
| 1, "the work tree in which tfbraid runs has another backend configuration" | the backend block of the checkout, or a file of the repository that it names, is not that of the base commit, or a file of the job has a block | check out the base branch, or bring the branch of the pull request up to date, and run init again; name an untracked file that the job writes with `-input`. To land without touching the state: `-skip-outputs` |
| 5, `UNSUPPORTED` with addresses | the change destroys or replaces resources with a provider whose settings its configuration does not have any more, or of which nothing says whether it had any | keep the `provider` block until the resources are destroyed; see [Providers that come and go](#providers-that-come-and-go) |
| 4, `STATE_DRIFT` with the next action `ask_human` | reconcile did not find a resource where the base branch says, and it may be where its provider looked before | look there first: see [Reconcile](#reconcile) |
| 3, `STATE_DRIFT` from plan or apply | the change touches a resource that was not found, and it may be where its provider looked before a change that was merged without an apply | look there first: see [A resource that is not found](#a-resource-that-is-not-found) |
| 4, `CONFIG_DRIFT` | reconcile found a resource that is not as the base branch wants it | change the configuration, or apply it with `tfbraid reconcile -apply`: see [Reconcile](#reconcile) |
| 4, `STRICT_MODE` from reconcile | this run switched strict mode on: too many of the changes that landed caused drift | look at the transactions that `tfbraid mode` names, then switch back: see [Strict mode](#strict-mode) |
| 3, `PLAN_CHANGED` from reconcile | `reconcile -apply` planned its repair, and nobody has approved that plan | review the writes, then run it again with `-digest` and the digest of the report |
| 3, `DEPENDENT_TX` | a rollback: later transactions read or changed what the transaction wrote | roll those back first, the newest first: see [Rolling back](#rolling-back) |
| 3 or 5, `NOT_REVERSIBLE` | a rollback: a write cannot be undone (5), or only with a loss (3) | for a loss, `-accept-loss <address>`; else decide by hand what puts things right |
| 3, `MERGE_CONFLICT` from plan or apply | the change does not merge into the base branch | bring the branch up to date and solve the conflict |
| 3, `MERGE_CONFLICT` from rollback | the change cannot be taken out of the base branch | write the revert as a pull request and apply it like any change |
| `NOT_SETTLED`, a note | outputs, or resources that another transaction holds, were left as they are | nothing for now: `tfbraid reconcile`, in a checkout of the base branch, looks at them again |
| `NOT_RESTORED` from rollback, a note | the rollback is done, and these resources are not as they were before | look whether what differs matters: an object that was created again has a new ID. See [Rolling back](#rolling-back) |

A finding in the report has `next_actions`, for a program to act on. Where an action has
a `command`, that is the command to run:

| Next action | What to do |
|---|---|
| `retry` | run the `command` of the action; without one, the same command again |
| `wait` | run it again once the transactions in `after_tx` have landed, or for `MERGED_NOT_APPLIED` have committed |
| `split` | take the addresses in `split_addresses` out into a pull request of their own; the rest can go on |
| `fetch` | fetch the base branch, bring the checkout or the `-base` of the command up to it, then run it again |
| `rebase` | bring the branch up to date with the base branch and solve the conflict |
| `reapprove` | have the plan in the report reviewed, then run it again with its digest, and an apply with its commit as well. If the report has no transaction, nothing was planned: take both from the approved plan |
| `recover` | run the `command` of the action, which has the transaction and, where the state was kept, its file |
| `rollback` | roll back the transactions that the finding names, the newest first |
| `apply_base` | `tfbraid reconcile -apply` in a checkout of the base branch |
| `repair_config` | change the configuration of the base branch: to what is really there, or for a rollback with the `command` of the action, which puts the revert there |
| `ask_human` | the finding says what a person has to decide. A `command` beside it is for that person, not for an agent |

### A base branch that is behind

tfbraid plans a pull request merged into the base branch, and takes the base
branch from your clone: the commit that `-base` stands for there. It does not
fetch. If another change was applied, merged, and landed after your last
fetch, the state has that change and your base commit does not, and a plan
made from the two would take the change out again.

So every landing records the commit of the base branch, and `plan`, `apply`,
`rollback`, and `reconcile` first check that their base commit contains
the commits of the transactions that have landed. If it does not, nothing is
planned, compared, reserved, or applied. The result is `blocked`, exit code 3,
with the finding `STALE_BASE`, which lists the transactions that the base
lacks and their pull requests. It lists every one of them, also those that
have nothing to do with your change: what a change touches is worked out from
the base commit, too.

The finding comes in two forms, and its next action says which. A report can
have one of each.

**`fetch`: the base is behind.** The clone does not have the recorded commit,
or has it ahead of your base commit. Fetch, and run the same command again.
The pull request does not have to change.

```bash
git fetch origin main
tfbraid apply -base origin/main ...
```

In the JSON report the action has the command when `-base` named a branch of a
remote, as `origin/main` or by a bare name that only `origin` has. With a
base that you named as a commit or as a local branch, name a
newer one, or move the branch. If the base branch is up to date and the
finding stays, the record does not fit the base branch: go on as in the
second form.

**`ask_human`: the base and the record have gone apart.** The clone has the
recorded commit, and neither it nor your base commit contains the other. No
fetch changes that, and tfbraid cannot tell which of the two is wrong. A
person looks at the two commits that the message names:

1. *The base that you gave is not the base branch*, or it is a copy with
   commits of its own that lacks some of the base branch: a pull request
   stacked on another, a local `main` with commits that were never pushed.
   Name the base branch, or bring yours up to date with it. Nothing is wrong
   with the record.
2. *The landing recorded the wrong commit*: `land` ran in a checkout that was
   not the base branch, such as the branch of a pull request that was then
   merged by squashing, or the merge commit that CI tests a pull request on.
   Run `land` for that transaction again with `-base`:

   ```bash
   git fetch origin main
   tfbraid land <transaction> -base origin/main
   ```

   Nothing is settled or released a second time. tfbraid records that commit
   in place of the other and says so, and the next plan passes.
3. *The base branch lost the commit*: it was reset to an older commit, or its
   history was rewritten and pushed with force. If the commit should be part
   of the base branch, merge it back; `git merge -s ours <commit>` gives the
   base branch the commit and nothing of its content. Otherwise land the
   transaction again as in 2, now that the base branch is what you want it to
   be. To go back on a change, use a commit that reverts, never a reset.
4. *None of that is possible*: the transaction left the list more than a day
   ago, so `land` has no record of it to correct, or there are too many. Then

   ```bash
   tfbraid recover -forget-base
   ```

   removes every recorded commit from the coordinator, that of the
   transactions that left the list included, and prints which they were. It
   touches no transaction, no state, and no resource. **It is for a person,
   and no workflow or agent should run it by itself.** Until the next landing
   records a commit, nothing checks the base any more: a plan or an apply in
   a clone that was not fetched can undo a change that has landed, with the
   result `ok`. So fetch by hand before every plan and apply until then, and
   land the next change in a checkout of the base branch.

**An apply that waited.** `apply -wait` queues behind a transaction that is in
its way. When that transaction lands, its pull request has merged, and the
clone of the waiting job is from before the merge. tfbraid does not fetch
while it waits: the apply ends with `STALE_BASE` and nothing applied. Run it
again. In GitHub Actions that is a new run of the job, which checks out and
fetches again; the plan is then that of your change on top of the other one.
If it is another plan than the one that was approved, the apply answers
`PLAN_CHANGED` and shows it for approval.

**Where to land.** The commit that `land` records is the one that is checked
out where it runs, or the one that `-base` names. In a checkout of the base
branch after the merge, as under [GitHub Actions](#github-actions), that is
right. Two ways to get it wrong:

- In a checkout from before the merge, or with a `-base` that was not fetched,
  the landing is refused with `NOT_MERGED`, if the clone can tell. If it
  cannot, or with `-unmerged`, the recorded commit is too old, and a plan on a
  base without the change is not refused.
- In a checkout of something that the base branch never gets, no base commit
  will ever contain the recorded commit, and every plan and apply with this
  coordinator answers `STALE_BASE` with that transaction, however often you
  fetch: the second form above, or the first in a clone that does not have
  the commit. The branch of the pull request has the change, so `land` does
  not notice that it is not the base branch.

A job that lands is safe to run again, in the same checkout. In another
checkout, without `-base`, the record only moves forward or away from a commit
that the checkout's history does not lead to: a second run on a base branch
that has moved on records the newer commit, which is fine; a second run in a
checkout from before the landing, or in a clone that does not have the
recorded commit, keeps the record and says so, and so does one in a checkout
that does not have the change; and a second run in a wrong checkout that has
it, such as the branch of the pull request, makes a right record wrong.
With `-base` the commit that is named is recorded, whatever it is. In the
action, a `base` for `land` is fetched first, and the landing fails if that
fetch fails: an old commit must not be recorded as the one that has the
change.

Limits: a landing by tfbraid v0.2.1 or older, and one that ran outside a git
checkout, record no commit, and a base from before them is not noticed. A
transaction leaves the list a day after it ended, and of those that left, one
commit is kept: the one of the last landing. A clone that was not fetched for
more than a day is still refused if its base lacks that one. A shallow clone
has only the commits that were fetched: for a recorded commit beyond them, the
command is refused although the base branch may be up to date, and the
finding says that the history is missing (`git fetch --unshallow`, or
`fetch-depth: 0` for `actions/checkout`). That goes for `reconcile` and
`rollback` as for `plan` and `apply`. `land` works in a shallow clone, and
cannot check there that the change is merged.

### A landing that is refused

`land` ends with exit code 3, has settled and released nothing, and the report
([example](spec/examples/land-refused.json)) has one of these, or both.

**`PARTIAL_APPLY`**: the apply did not finish. The finding lists the resources
that the log has no completed write for. Apply again, as
[after a failed apply](#after-a-failed-apply), then land.

**`NOT_MERGED`**: the commit that the landing would record does not have the
change that was applied, and neither has the history of the base branch since
the apply. What to do depends on why:

- It is merged, and a later commit of the pull request, or whoever merged it,
  touched the same or neighbouring lines: a comment beside them, a block added
  to the same new file, a file renamed or formatted, a conflict resolved. This
  is the most common case and mostly harmless: git cannot tell it from a
  change that is missing. Land with `-unmerged`, and let `tfbraid reconcile`
  show what is left to apply, if anything is.
- The checkout is older than what was applied, which the message then says: a
  landing job that is run again checks out the commit of its first run. Land
  the base branch of now: `git fetch origin main` and
  `tfbraid land -base origin/main <tx>`. The action does this by itself in a
  job for a push, if it can fetch, and fails if the branch no longer has the
  commit of the first run. A landing job at the commit of a squash that was
  merged while its apply still ran is refused for the same reason, and passes
  when it is run again.
- The pull request is merged, and this checkout is older: `git fetch`, check
  out the base branch, and land again. With `-base origin/main`, fetch first.
- It is not merged: merge it, then land.
- The change is given up: `tfbraid rollback -base origin/main <tx>` undoes it in the resources
  and ends the transaction. See [rolling back](#rolling-back).
- It is a rollback, and its commit is not on the base branch yet: the next
  action is the push that makes a branch of it.

`-unmerged` and `-unfinished` are the word of a person about one transaction.
They land it as it is, and the report has the finding as a note. Do not put
them into a workflow that runs by itself: that switches the checks off.

**`NOT_MERGED` as a note**, with the result `ok`: the transaction has landed.
Either the base branch contains the commit that was applied, and never had its
change in that form. Mostly a later commit of the pull request, or the merge,
touched the same or neighbouring lines, and nothing is wrong; or it took the
change out again. `tfbraid reconcile` shows a difference if there is one. Or
the clone could not tell whether the change is merged. The note and the
log say what is missing. Mostly it is the commit that was applied, when the
pull request was squashed and its branch deleted. To have the check made, fetch
that commit before you land (`git fetch origin <commit>`, or on GitHub
`git fetch origin refs/pull/<number>/head`), in a clone with its history
(`fetch-depth: 0`). The action fetches it by itself.

### A pull request that was merged before it was applied

tfbraid applies what a pull request adds to its base branch. A pull request
that is merged adds nothing: the base branch has it. This is what an apply
finds that runs after the merge, on a base branch that was fetched: the job
started late, or was run again. tfbraid notices it, whether the merge was a
merge commit, a fast-forward, a squash, or a rebase. It then goes by what it
knows of the pull request (`-pr`), and where that says nothing, by the state:

- **A transaction of the pull request applied this commit**, and is
  COMMITTED or has landed. Nothing is left to do: the result is `ok`, and a
  line of the log names the transaction. An apply with the digest that this
  transaction applied ends `ok` as well.
- **A transaction of the pull request is PARTIAL.** It is continued and
  applies what is left, as [after a failed apply](#after-a-failed-apply).
- **Otherwise tfbraid plans the base branch** on the state, as it does for
  every change, and looks at what that plan would change.
  - Nothing: the state has what the base branch says. The result is `ok`
    with nothing to apply, and the log says so. This is the pull request
    that changed no resource of this root module, and the one that was
    applied by other means.
  - Something: the change is merged and the state lacks it. `apply` ends
    with exit code 3 and the finding `MERGED_NOT_APPLIED`
    ([example](spec/examples/merged-not-applied.json)), with a digest or
    without, and has reserved and applied nothing. `plan` has the same
    finding as a note and ends with 0. The finding lists the resources.

What to do about `MERGED_NOT_APPLIED` is its next action:

- `apply_base`: the base branch is what has to be applied, in a checkout of
  it:

  ```bash
  tfbraid reconcile                 # compares with the real resources; CONFIG_DRIFT
  tfbraid reconcile -apply          # plans the repair; see "Applying the base branch"
  ```

  If the pull request has a transaction that applied an earlier commit of it
  and is not landed, land it first: it holds what it wrote. Where the later
  commits changed the same lines and the merge was a squash or a rebase, that
  landing needs `-unmerged`, because what was applied is not what was merged.
- `wait`: another apply of the pull request has reserved these resources and
  has not committed. The finding names its transaction. Run the command again
  when it is done.
- `recover`: that transaction is QUARANTINED, because its apply was cut off.
  Run `tfbraid recover <tx>` as [after a job that died](#a-job-that-died),
  then the command again.

Approving another digest or applying the pull request again does not help:
there is nothing of it left to plan.

The resources that the finding lists are those where the state is not as the
base branch says. tfbraid cannot tell whose they are: they are of this pull
request, or of another one that was merged without being applied. What a
pull request holds that is applied and not merged yet is not listed, and
stays with that one.

### Changes that wait on the base branch

A commit on the base branch that nobody applied yet is not the change of a
pull request, and a plan leaves it alone. There are two exceptions, and the
plan lists both:

- What the pull request depends on comes along, with the reason "already on
  the base branch, not applied yet".
- A resource whose new values the plan cannot know yet, and whose definition
  the pull request changed, or the definition of something that it reads, is
  listed with the reason "this change". The base branch would change it, too,
  but the result would be another: it is applied with the values of the pull
  request.

### A pull request that changed after its apply

The apply succeeded, the pull request got another commit that changes the same
resource, and the apply of that commit is blocked by the transaction of the
first, with the next action `ask_human`. Waiting does not help: the
transaction ends when the pull request is merged. There are two ways out:

- *The new commit keeps what was applied* and changes it further, which is the
  usual case. Release the first transaction and apply the new commit right
  after it:

  ```bash
  git fetch origin main
  tfbraid land -unmerged -base origin/main <tx>
  tfbraid apply -base origin/main -head <commit> -pr owner/repo#12 -digest sha256:...
  ```

  No resource is touched by the first command. Between the two nothing holds
  what the first commit wrote, and an apply of anyone else can undo it, so do
  not leave the pull request there. What the first commit created and the new
  one no longer has stays: remove it with `tfbraid reconcile -apply` after the
  merge.
- *The new commit goes another way*: after a fetch,
  `tfbraid rollback -base origin/main <tx>` undoes the first,
  `tfbraid land -base origin/main <rollback>` ends that, and the new commit is
  applied from the start. The plan of the rollback shows what is lost, as with
  a resource that stores data.

Name the base branch in each of them. Without `-base` they take what is
checked out for it, which is the pull request here, and once its commit is
recorded, every plan answers `STALE_BASE`. `land` refuses `-unmerged` without
`-base` in a checkout that contains what was applied, unless that is of the
default branch.

### After a failed apply

`PARTIAL_APPLY` leaves the transaction with what it did. The finding lists the
resources at which the engine reported the failure, and says no more about
it: what the engine printed is in the log of the run, on standard error, and
in no report and no comment. An engine prints the output of a provisioner
that failed, with whatever that was given, and a comment on a pull request is
not masked as the log of a job is. Apply the pull
request again, fixed if it has to be: the same transaction goes on, and it
finishes what the first attempt began. That includes resources that the base
branch would by now change in the same way, such as one whose creation failed
and that every plan replaces, and what reads them. The digest of
`tfbraid plan` with the same `-pr` is the digest of that retry, and that plan
is not blocked by the transaction that it continues. A fix is a new commit,
with a plan and a digest of its own to approve.

This works after the pull request is merged, too, and `land` refuses the
transaction until it is done. Fetch the base branch and name it as the change
as well, since it has the change by then:

```bash
git fetch origin main
tfbraid plan -base origin/main -head origin/main -pr owner/repo#12
tfbraid apply -base origin/main -head <commit> -pr owner/repo#12 -digest sha256:...
```

The commit and the digest are those that the plan shows. If the plan has
nothing left to do, or what is left is to stay undone, end the transaction
with `tfbraid land -unfinished -base origin/main`. A transaction that was finished this way can
be rolled back like any other: tfbraid takes the change from the attempt
before. It refuses where the attempts were of commits that do not follow each
other, as after a force-push.

### Resources that were changed outside tfbraid

tfbraid first plans from the state, without reading the real resources, to find
what a pull request changes. Then it plans those resources again and reads
them. If one that the plan depends on is not what the state says, because
someone changed it by hand or with another tool, tfbraid starts over from the
real values, so that the plan also has the resources that change because of
them. Only its private copy of the state is brought up to date; the shared
state changes when a transaction is applied.

- The plan is `ok` and has the note `DRIFT_IN_RANGE` with the resources that
  were found changed. (Resources that the change gives another provider, or whose provider it gives
  other settings, have a
  note of their own, see [Providers that come and go](#providers-that-come-and-go).) Changes with the reason "the real resource differs from
  the state" bring a resource back to its configuration: review them like the
  rest, since the approval covers them.
- If the resources are changed again and again while tfbraid plans, it gives up
  after three rounds: exit code 3 with `DRIFT_IN_RANGE` as the reason. Nothing
  is reserved or applied. Stop what changes them, then plan again.
- A resource that was changed outside and that no plan depends on is not
  reported.
- A resource that nobody changed can still read back in another form than the
  state has it: with many providers, tags that were never set are null in the
  state after the creation and an empty map when they are read. tfbraid plans
  again from what it read, because a configuration can tell the two apart, and
  does not report it: such a resource is not in the note `DRIFT_IN_RANGE` of a
  plan that is `ok`, and a line of the log says how many were read again. If
  someone does change it while tfbraid plans, between the two times that it is
  read, the note names it. The refusal after three rounds names every resource
  that was still out of date, of either kind. The shared state keeps its form
  until a run of `tfbraid reconcile` without `-dry-run` has brought the
  resource up to date, which it does not do while a transaction holds it, or
  until a change writes the resource; until then each plan that depends on it
  is made twice. Only null against an empty list or map counts as this.

### A resource that is not found

A pull request changes the region or the role of a provider, or gives a resource
another alias, and is merged without an apply. The state still has the resources from
the old place. The next pull request that touches one of them does not find it, and its
plan would create a second one. So where a resource of the state is not found, plan and
apply compare the settings of its provider with those of the last complete run of
`tfbraid reconcile` and of what was applied since, and read it with the old ones, too.

- It is in the old place, or that cannot be told: exit code 3 with `STATE_DRIFT` and the
  resources. Nothing is reserved. **Look first where the resource is**, with the old
  settings and credentials that may read there:
  - It is there and is to stay: put the old settings back, or give the resource a
    provider block that has them.
  - It is there and is to go: delete it, and run the command again.
  - It is there and you want another one in the new place, or it is gone and tfbraid
    cannot tell: accept that, for the plan and for the apply.

    ```bash
    tfbraid plan  -base origin/main -head <commit> -accept-loss aws_sqs_queue.jobs
    tfbraid apply -base origin/main -head <commit> -digest sha256:... -accept-loss aws_sqs_queue.jobs
    ```

    Name each address as the finding has it, in single quotes if it has a key. The
    approval of the plan covers it: the digest is another one than without, and the apply
    command in the report has the option. Who accepted it is in the log, but for
    a pull request that does nothing else than drop such resources: that makes no
    transaction. An old object that is still there is in no state then: delete it yourself.
    If the pull request drops the resource, nothing is destroyed, and the state keeps the
    entry until you settle it with [reconcile](#reconcile).
  - If the finding names another transaction, it has the resource: see first how that
    ends.
- The settings never changed, or it is not in the old place either: it was deleted. The
  plan creates it again, with the note `DRIFT_IN_RANGE`, as for anything that was
  changed outside.
- tfbraid cannot tell also where your clone lacks the commits that were applied or
  reconciled since. Fetch the base branch with its history, and plan again. Nor can it
  where an earlier pull request was applied with another `-input` that a provider block
  can read, or where the settings of a provider come from a resource or a data source
  and the inputs were others: give the same inputs, or look for the resource and accept.
- There is no coordinator, or the log has no run, and no transaction that is known to have
  had the resource: it is then compared with nothing, or only with what the oldest
  transaction started from, which can be from after the change of the settings. The note
  says so. Look for the resource before you approve.

`tfbraid rollback` asks the same. Where it would create the resource again, it stops with
`NOT_REVERSIBLE`; where it was to destroy it, it goes on and names it in `NOT_RESTORED`. The GitHub Action has the
input `accept-loss` for a plan and an apply
([below](#a-loss-that-a-person-accepts)). Or accept it once for all with
`tfbraid reconcile -accept-loss`, after which every job finds the state without the
entry. What reconcile [cannot notice](#reconcile), a plan does not notice either, and it
does not compare a resource that it does find. To need none of this, apply a change of
provider settings before it is merged.

### One name in two regions

Why does a change of the ECS cluster `main` in one region wait for a change of a
service in the cluster `main` of another? Because a configuration can name a
cluster by its name or by its ARN, and the name does not tell the region or the
account. tfbraid claims such an object by the ARN and by the name in it, so that
both ways of writing it meet, and then objects that have only the name in common
meet as well. The reason of the claim in the footprint says "by the name in its
ARN". It holds for Lambda functions, ECS clusters, secrets, DB instances, and
KMS keys, where only a key and its replica in another region have one ID.

These wait for each other, if the names are equal:

- a change of the object itself and a change of something that belongs to the
  other one, such as its service, permission, or snapshot;
- two changes of which each takes the whole object for itself, such as a new
  version of each of two secrets;
- whatever names its object by the name alone, and the same thing of the other
  object, such as two services `web` in clusters named `main`.

Two such things that both name their object by its ARN do not wait: a service
`web` in the cluster `main` of each region, with `cluster = aws_ecs_cluster.x.arn`,
can be changed side by side.

Nothing is wrong when it happens: wait until the other change has landed. If it
happens often, name the parent by its ARN, or give the objects different names
in each region.

### Provisioners and external programs

No plan shows what a provisioner, an `external` data source, or a provider
action does, so tfbraid cannot tell whether two of them get in each other's
way. Changes that run one therefore go one at a time: such a change has the key
`real:opaque` in its footprint, and while one holds it, the next is blocked
with `OPAQUE_EFFECT` until the first has landed. Changes without one are not
held up.

A change counts when it creates, changes, or deletes a resource that has a
`provisioner` block or an `action_trigger`, or one whose values come from an
`external` data source. A resource with a provisioner that the change leaves
alone does not count. To keep other work moving, put such resources into pull
requests of their own, and land them soon.

The plan lists a resource with a provisioner or an action trigger with the
rollback class `irreversible`: what the program did is in no state, and nothing
can take it back.

A plan of such a change has `OPAQUE_EFFECT` as a note as well, with the
resources, and the result stays `ok`: the plan shows what the state will
have, not what the program does. The digest covers the commit, with its
scripts, so what was approved is what runs; whoever approves reads it.

### Resources that move to another address

A change moves a resource when the state has it under another address than
the configuration: with a `moved` block, and also without one, when a resource
without `count` gets `count`, or a resource with `count` loses it. The engine
then takes the resource without a key and the instance `[0]` for the same
object. So `count = 0` on a resource without count is a move to `[0]` and a
delete there. OpenTofu from 1.11 on does the same for a module that gets or
loses `count`, for every resource in it; Terraform and OpenTofu 1.6 destroy
and create those resources unless a `moved` block names the module.

- Such a change takes the whole state: its footprint has the key `*`, with the
  move as the reason, and other applies are blocked with `EXCLUSIVE_CHANGE`
  until it has landed. Land it soon.
- After the apply the state has the object under the new address only. An
  apply by tfbraid v0.2.5 or older left the old address as it was: a resource
  that was destroyed stayed in the state, and one that was changed or only
  moved was there twice or still under the old address. A state with a
  resource twice shows in a plan of the base branch as a resource to destroy,
  under the address that the configuration no longer has, with the warning
  "Unresolved resource instance address changes". Do not apply that plan: for
  a resource that was changed, both entries are the one real object. Take the
  entry of the old address out of the state (`terraform state rm`).
- A change that only moves has no writes. Its plan says that no resource is
  created, changed, or destroyed, and that the change is one of the whole
  state, with the first move and how many more there are. Apply and land it
  like any other: the apply writes the moves to the state, and until then
  every other change takes the whole state, too. The digest that you approve
  covers the moves.
- A `for_each` in place of a `count` is no move. The engine destroys the
  instances of the one and creates those of the other, and the plan lists
  both, unless `moved` blocks say which becomes which.
- A rollback does not write a `moved` block back. For a resource that a
  `moved` block brought to its address and that the change also changed, the
  plan shows the rollback class `lossy`: the rollback would destroy it and
  create another under the old address. Write the move back as a pull request
  instead. A change of `count` on a resource goes back by itself. One on a
  module is `lossy` as well, with every engine: only OpenTofu from 1.11 on
  moves the resources of the module back, and the record does not know which
  engine will run the rollback.
- The class holds however far the apply got. If it moved the resource and
  failed before it changed it, the rollback asks for `-accept-loss` all the
  same, and so does one after the retry: the resource is under the new
  address, and going back destroys it there. The record of such a write says
  `not_started` until the retry: the change was not begun, the move was made.
- If the job of such an apply dies, `tfbraid recover` reads the resource
  again under both addresses and writes it to the state under the new one,
  like the apply would have. Where it cannot tell whether a replacement of
  the moved resource was made, it writes nothing. Its report (`IN_DOUBT`)
  lists the resource under its new address, and has the address under which
  the state still has the old object as a key (`addr:...`); the log of the
  run names both. That entry is the one to take out of the state
  (`terraform state rm`) before you import a new object under the new
  address. A `terraform state mv` of the old object settles nothing, and
  recover lists the resource again.
- `tfbraid land` cannot settle an output that reads a moved resource while
  the state still has that resource under its old address, as after an apply
  by tfbraid v0.2.5 or older: it stops with an error of the engine's plan,
  and the log of the run has the engine's words for it, "Moved resource
  instances excluded by targeting". Land with `-skip-outputs` then. The next
  apply of any change moves the resource, and `tfbraid reconcile` settles the
  output.

### Providers that come and go

A pull request can bring the first resource of a provider and be applied before
it is merged. The state then has an object of a provider that the other
branches do not know. tfbraid installs that provider for their plans, too, and
says so in the log of the run. The same holds for a pull request that removes
the last resource of a provider. What to know:

- **The version** is taken from the lock file of the commit, then from that of
  the other side of the comparison, then from that of the directory that you
  run tfbraid in. If none has the provider, it is the newest. Commit
  `.terraform.lock.hcl` with the change that brings a provider.
- **Approvals.** The digest covers the versions of all providers, so a plan
  that was approved before another change brought a provider ends with
  `PLAN_CHANGED`. Look at the plan again and approve it.
- **A provider with settings**, such as a region in its `provider` block: the
  change that brings the block holds the whole state until it has landed, and
  the others are told to wait for it.
- **Removing a provider with settings** takes two pull requests: the first
  removes the resources and keeps the `provider` block, the second removes the
  block. A change that removes both is refused with `UNSUPPORTED`: without its
  settings, the provider could look for the resources in another region or
  account. It is refused as well if the provider stays in `required_providers`:
  what counts is the block.
- **Rolling back** a change that is not merged and that brought such a block is
  refused for the same reason. First merge a pull request that brings the
  provider and its block, without the resources, in the same file as the
  change has them (the same block in two files is an error of the engine).
  Then run the rollback again on the new base branch.
- **Reconcile** does not believe a provider without a `provider` block with
  settings about a resource that the base branch does not have: it could have
  looked elsewhere. The resource stays in the state, and every run reports it as
  `CONFIG_DRIFT`, also if it is really gone and also after
  `reconcile -apply`, which then finds nothing to destroy. If you know that it
  is gone, take it out with `state rm` while no apply runs, or merge the
  provider block with its settings, and reconcile takes it out.
  Where the resource does exist, `reconcile -apply` destroys it with the
  provider as it is, without settings: approve that only if the provider needs
  none or has them from the environment of the job, as the finding says.
- **Another source for a provider**, such as a fork: the state names the old
  source at each resource until an apply writes that resource. `state
  replace-provider` changes all of them at once. It writes the state outside of
  tfbraid, so run it while no transaction is under way; plan again afterwards.
- **Another alias for a resource**, at the resource or in the `providers` of a
  module call: tfbraid reads the resource through the new provider, which the
  plan of the engine alone does not show. If the object is there, the report has
  no writes and says how many resources can get another provider; apply and land
  it like any change, and the state names the new one. If it is not there, the
  plan creates it, and the note `DRIFT_IN_RANGE` says that the old object stays
  and is in no state any more: to keep it, do not apply. `tfbraid
  rollback` gives the resource its provider back, also if nothing else was
  written: use it if the pull request is closed after its apply. If the old
  provider does not find what the state has by then, the rollback would create
  an object, and asks for `-accept-loss` first.
  - While a change of `providers` at a module call is under way, every other
    change in that module waits.
  - Apply it before the merge. Merged without an apply, the state keeps the old
    name until something writes the resource. If its removal is then refused or
    ends with "Provider configuration not present", put the provider block that
    the state names back, and remove it after the resource.
- **Other settings of a provider**, such as another region or role in its block:
  tfbraid reads every resource with them. Where an object is not found, the plan
  creates another, with the note `DRIFT_IN_RANGE` and the class `lossy`, and the
  old object stays and is in no state any more: to keep it, do not apply. The same
  holds where only a local, a variable, or an argument of a module is changed that
  the block reads.
  - Such a change takes the whole state, so it waits for every other change, and
    they for it. tfbraid does not know which argument is a place: a local that only
    `default_tags` reads counts, too, and so does another key of an object in a local
    that the block reads. To change tags without that, put them at the resources, or
    into a local that no `provider` block reads.
  - A file that the block reads counts as well. Where tfbraid cannot work out which
    file that is, as with the ID of a resource in the path, every file below the part of
    the path that it knows counts: below `env/` for `file("env/${...}.yaml")`. So begin
    such a path with a directory of its own. The name of the workspace, variables,
    locals, and the functions `join`, `format`, `lower`, `trimprefix`, `trimsuffix`,
    `basename`, `dirname`, and `pathexpand` are worked out, and others, such as `abspath`,
    `coalesce`, or `try`, are not: do not begin the path with one. A file outside of the
    repository, such as `credentials = file("~/key.json")`, never counts. Name a file
    of the repository by a relative path, for by an absolute one, such as
    `$GITHUB_WORKSPACE/keys/x.json` in a variable, tfbraid does not notice its change.
  - Where the provider gets a value from a resource, a data source, or `-var`,
    tfbraid cannot compare it. The plan then shows the resources that the change
    alters otherwise and no others: look yourself at what else uses the provider.
  - Apply it before the merge. Merged without an apply, nothing has looked for the
    resources with the new settings. `tfbraid reconcile` then keeps what they do not
    find and asks you ([below](#reconcile)), and so does the next pull request that
    touches one ([above](#a-resource-that-is-not-found)).

  A rollback that
  does not find what the pull request created leaves it and names it in
  `NOT_RESTORED`: destroy it yourself. If it finds something else in the old place
  than the state has, it stops with `NOT_REVERSIBLE`, for that may be another object
  with the same ID: look which object it is before you name the resource with
  `-accept-loss`. The rollback also stops with `NOT_REVERSIBLE`, before it has looked
  at anything, for what the pull request created in the new place in place of an
  old object: that alone does not say that another object was found.
- **`reconcile -apply` is all or nothing here.** While one resource would be
  destroyed with a provider that nothing in the configuration uses any more, it
  is refused for the others, too. Plain `reconcile` goes on.
- If `land` says that a provider is not installed, run `init` again in the
  directory that you run it in.

### Stopping an apply

Press Ctrl-C once, or send tfbraid an interrupt or SIGTERM, and wait. The
engine begins nothing new and waits for what is under way, which can take as
long as the provider needs. tfbraid then writes what was done to the state. The
transaction is PARTIAL, with exit code 4, or 1 if nothing had been applied yet;
applying the pull request again goes on with it.

One interrupt can still leave a creation in doubt. The engine tells its
providers to stop as well, and some of them give up a request that they have
already sent. If a creation fails after the interrupt and its object is not in
the state, nobody knows whether it was made: the apply ends with `IN_DOUBT` for
it, and `tfbraid recover <tx>` comes next, not another apply.

Each further Ctrl-C is passed on to the engine, and tells it not to wait.
Terraform gives up at the second, OpenTofu 1.13 at the third. Then everything
that was being created is in doubt, whatever its provider would have answered,
and the engine may not write its state. So waiting is better: do that only if
the engine hangs.
Once the engine has ended, tfbraid writes the state; a Ctrl-C at that moment
can stop the writing (`STATE_NOT_COMMITTED`), so do not go on pressing.

If tfbraid itself is killed, alone or with its whole job, the engine and its
providers are killed with it, and the transaction is left as
[a job that died](#a-job-that-died) leaves it.

Four things to know at a terminal:
- During an apply, a program that the engine starts, such as one that asks for
  a second factor, cannot ask you at the terminal: its question fails. Sign in
  before you start.
- Ctrl-Z stops tfbraid but not the engine. The lease of the transaction is not
  renewed meanwhile, so do not leave it stopped.
- A wrapper script around the engine gets the interrupt, and so does the engine
  behind it. A wrapper that passes it on by itself gives the engine two; use
  `exec` in it. A wrapper that starts the engine in a session or process group
  of its own keeps every interrupt from it, and keeps it running when tfbraid
  is killed: do not use one. One that sends the output through a pipe, as to
  `tee`, needs `tee -i`: without it the interrupt ends `tee`, and what the
  engine reports after that is lost.
- On Windows, tfbraid cannot interrupt the engine and kills it: the apply is
  left to recover.

### A job that died

A job that is killed during an apply leaves its transaction reserved, and what
it changed is in no state. When its lease has run out (5 minutes without a
sign of life, or the `-lease` of the apply), run in the root module:

```bash
tfbraid recover <tx>
```

`tfbraid status` shows the transaction. Recover changes no real resource. It
reads the resources of the transaction again, which covers updates and deletes,
and imports what was created: by the ID that the apply recorded, or by the
`import_id` of the rule for its type, if there is one. Then the transaction is
COMMITTED, or PARTIAL if the change was not applied completely; applying the
pull request again finishes it without creating anything twice. A recover
that ends PARTIAL has exit code 4 and `PARTIAL_APPLY`, also when it could not
plan the change again to see what is left.

If the change gives a resource another provider configuration, such as an alias
for another region, or changes the settings of its provider, such as the region
or the role in the `provider` block or in a local that the block reads, recover
can look in another place than the one where the object is. Where it finds no
object, or another one with the same ID, and the change had not found one there
before, the entry stays in the state, and the report has the note
`DRIFT_IN_RANGE` with the resource. The entry also stays if tfbraid cannot tell whether the settings changed, as when the
provider gets them from another resource. Look for the object with the provider
and the settings from before the change:
- It is there, and you want to keep it: do not apply the pull request again as it
  is. Take the change of the provider out of it, or end the transaction with
  `tfbraid land -unfinished -base origin/main <tx>`. The entry is right.
- It is there, and the change is to make another one in the new place: apply the
  pull request again, with `-accept-loss <address>` if it stops with `STATE_DRIFT`. The new object takes the entry's place, and the state no
  longer knows the old one: delete that one yourself.
- It is gone: apply the pull request again, which creates it, or take the entry
  out with `state rm` when no transaction holds the resource.

The same note comes from an apply that failed before it had created the new
object: the entry stays there, too.

What is in no file of the repository, tfbraid cannot compare. Run recover with the
credentials, the region, the variables, and the inputs that the apply had: with
those of another account it finds nothing and takes the entries out. Settings that
the base branch had changed before the pull request, as by a merge without an
apply, it does see where it finds no object: it reads with those of the last
complete run of reconcile and of what was applied since, and the entry stays in the
same way.

A recover that could not plan the change again, or whose import failed, says
so without the words of the engine: those are in the log of the run.

Recover works in a checkout of the commit that the transaction applied, and
asks of it what a plan asks (see [Rules to keep](#rules-to-keep)). For a
transaction of an older version whose commit has a name of the private
workspace or an override file with a backend, it ends with an error before
it has done anything: the transaction stays QUARANTINED, nothing was taken
over, read, or written, and a kept state was not used. tfbraid cannot recover
such a transaction. Compare its resources with the state yourself
(`tfbraid recover -show <tx>` lists what the journal has), put the state
right with `terraform import` and `terraform state rm`, and then end it with
`tfbraid recover -release <tx>`, which frees what it reserved and looks at
nothing.

If recover ends with an error because the files of the change cannot be had, a
filter of git failed or a file of Git LFS has only its pointer; the log names
the file. Nothing was taken over, read, or written. There are two ways on:
1. Make Git LFS reach its server from where recover runs, and run recover again.
2. If neither the configuration nor a provider reads the file, name its
   directory, or the file itself, in `lfs: leave` of [the settings](#settings-in-the-repository),
   merge that, fetch, and run `tfbraid recover <tx> -base origin/main`. Recover
   takes this setting from the commit `-base` and from the one that the
   transaction was planned on, and not from what is checked out, so name the
   base branch.

Run recover where the backend is the one that the transaction was applied
with. In another work tree it ends with an error and has done nothing. If the
state was moved to another backend since, run it in an up-to-date checkout of
the base branch with the new block, initialized there, and name that commit:
`tfbraid recover <tx> -base origin/main`. Recover then checks that the work
tree has the backend of that commit and that the state has the lineage of the
one that the transaction was applied to. Without `-base` it cannot tell that
the state was moved, so do not run it in a checkout from before the move. A
transaction of v0.2.6 or older whose own change brought another backend was
applied to the state of that backend: recover it in a checkout of that change,
without `-base`.

The same holds when only the engine dies and tfbraid lives: the kernel kills
the engine for its memory, or something that the engine started keeps its
output open. The apply then cannot say how a change ended that the engine had
begun, and the state that the engine last wrote can lack an object that it
had just created, or what a creation left that failed a moment before. Such
an apply does not end PARTIAL. It writes to the state what the engine's
state has, except where that state does not say what a creation left, and
ends with exit code 4, `IN_DOUBT` for those resources, the transaction
QUARANTINED, and `tfbraid recover <tx>` as the next action. Run recover;
there is no lease to wait for.

The same goes for more ways to fail:
- *A provider is killed* and the engine lives. The engine reports the creation
  as failed, but nobody knows whether the object was made: that resource is
  `IN_DOUBT`. Others that failed with an error of their provider are not.
- *The engine cannot write its state*, as on a full disk. It leaves what it
  knows in a file for errors in the private workspace, and tfbraid takes the
  state from there; the finding then lists no resource, and recover confirms
  what was written. If that file could not be written either, every creation
  that the engine did not finish and store is in doubt. Free some space before
  you run recover.
- *The apply is interrupted* while something is being created: see
  [Stopping an apply](#stopping-an-apply).

An apply that fails because a provider
reports an error is another matter: every change has an end then, the engine
says at its end why it failed, the transaction is PARTIAL, and applying
again goes on.

tfbraid takes an engine for killed if anything shows it: a change that began
and has no end, an output that was cut, a signal that ended the process,
an engine that failed and printed no error of its own, one that was
interrupted more than once, or a state that could not be written. The log of the run
says which it was ("the engine did not end by itself: ..."), and at which
resources nothing was written to the state. The missing error matters if
you run the engine through a wrapper script. A wrapper that ends with a
status of its own when the engine behind it is killed hides the signal, and
a wrapper that swallows the errors of the engine makes every failed creation
look like one of a killed engine: the apply then ends with `IN_DOUBT` where
PARTIAL would do, and recover has to look.

Two things to know about such an apply. The resources that its report lists
are recorded as in doubt, whatever the engine had said about them: where the
log has the ID of an object, recover imports it, and where the log lacks the
events as well, recover lists the resource and you look. And after an output
that was cut, a creation of which nothing was read counts as one that may
have begun, also when the engine had in fact failed before it got there:
recover looks for it by its natural key, and without one lists it. If you
find nothing, `tfbraid recover -release <tx>` ends the transaction, and
applying again creates the resource.

One case is special: a resource that the transaction was to create, and of
which the log does not say that it exists or that it does not. The finding
`IN_DOUBT` lists such resources and gives its reasons by number, in the order
of the list; the log of the run names each resource with its reason, and the
ID of an object where one is known. There are two
kinds:

- Its creation began and has no recorded end.
- The log has no event of it at all, and does not say that it is complete.
  The apply writes its log while the engine works, and the engine does not
  wait for it. A job that is killed in the middle of an apply can have
  created an object whose start it had not written down yet. So after such
  a death, every creation of the change that has no event counts as one
  that may have begun. Only an apply whose engine came to its end, with
  every event stored, marks its log as complete; then a creation without an
  event was not begun, and applying the pull request again creates it.

Such an object may exist, and nothing knows its ID. If the rule for its type
has both a `natural_key` and an `import_id`, recover looks for the object by
the planned values. One that exists is imported. If the engine says that there
is no such object, the creation did not happen, and applying the pull request
again creates it. Run recover with the credentials and the region of the
apply: it believes what the provider tells it.

Everything else is left to a person: a type without such a rule, a value of
the import ID that the plan does not know or marks sensitive, an import that
fails for another reason, an object of that name that is of another kind, such as
a cluster of another database engine, and a creation that was reported as failed.
Recover reports the resource as `IN_DOUBT`, says what stood in the way, and keeps the
reservation, so that nobody creates the object a second time. What you do
depends on the reason:

- *It differs from the plan*, such as in the engine of a database cluster. It is
  probably not yours: do not import or delete it. Give the resource of the pull
  request another name.
- *Its creation was reported as failed.* Its name can be taken, which is an
  ordinary reason for that. Do not import or delete the object that has the name,
  unless you know that this change made it, for example by when it was created.
- *It could not be compared*, because the plan does not know the value. Compare
  it yourself. Import it only if it is the right one, and delete it only if this
  change made it.
- *It is in the state already, at another address.* It is managed there: do not
  import or delete it. Give the resource of the pull request another name, or take
  it out.
- *The state has an object at the address, and it is not the planned one or could
  not be compared.* If it is the old object of a replacement, or the right new
  one, leave the object and its entry as they are. If it is somebody else's that
  has the name now, take the entry of exactly this address out of the state with
  `terraform state rm`, which changes no real object: with the entry, a later
  apply would replace that object. Delete neither.
- *Anything else.* Look for the object. Import or delete only what you know that
  this change made.

Then release the transaction with `tfbraid recover -release <tx>`.

**Something has the name of an object that the change deleted.** Recover takes an
object out of the state if the log has the end of its deletion. If it finds one
there all the same, the report has a note, `DRIFT_IN_RANGE`: somebody made an
object of that name since, or the provider answers for whatever it is asked, as
`random` does. Look whose it is before you apply the pull request again: the
creation meets that object.

What that means after an ordinary crash in the middle of an apply with many
creations: recover recovers what it can, and then lists as `IN_DOUBT` every
resource that was to be created, has no event in the log, and is of a type
without `natural_key` and `import_id`. Most of them were probably not begun,
but tfbraid cannot know which. For each one, look in the cloud whether the
object is there, by its name or its tags:

- It is not there: nothing to do.
- It is there, and this change made it, as you see for example by when it was
  created: import it into the state (`terraform import` in the root
  module, with the configuration of the pull request checked out; the
  transaction still holds the address, so nobody else writes it), or delete
  it.

Then `tfbraid recover -release <tx>`, and apply the pull request again: it
creates what is missing, as a new transaction. Instead of the release you can
run `tfbraid recover <tx>` again after an import: a resource that was to be
created where the state had nothing, whose creation has no recorded end, and
that the state now has, is no longer listed, whether the log has the start
of its creation or no event of it. When none
is left, the transaction ends as after any recover, COMMITTED or PARTIAL, and
a PARTIAL one is finished by applying the pull request again. Rules with
`natural_key` and `import_id` for the types that you create often spare you
the looking: recover then does it.

A resource that was to be replaced had an object in the state before the
apply as well, so an object there says nothing by itself. Recover compares
what the state has with what it had when the apply that died began: the log
keeps a digest of that. As long as the state has the old object, the resource
is listed, and the report says so; recover writes nothing at its address
meanwhile. Look in the cloud for the old object and for a new one:

- Only the old one is there: nothing was replaced. Leave the state as it is.
- A new one is there, which this change made, and the old one is gone: put the
  new one into the state in the place of the old one. With the configuration of the pull request
  checked out, `terraform state rm <address>` and then `terraform import
  <address> <id>`.
- Both are there, as they can be with `create_before_destroy`: delete the new
  one and leave the state as it is, or put the new one into the state as
  above and delete the old one yourself. The state no longer knows the old
  one then, and nothing else will delete it.
- Neither is there: take the old one out of the state, with `terraform state
  rm <address>`.

Then run `tfbraid recover <tx>` again. A replacement is no longer listed once
the state has another object at its address than when the apply that died
began, and the transaction goes on as above. Where the state still has the
old object,
or none, the resource stays listed however often recover runs: tfbraid cannot
know that no new object exists, unless the rule of the type lets it look.
`tfbraid recover -release <tx>` and a new apply are the way on then. Three
things to know:

- Do not refresh or apply around tfbraid while a transaction is QUARANTINED,
  and write the state at such an address in no other way than these. Recover
  takes a change of the state there for your word about what is real: any
  other content than when the apply began is the new object to it, and it
  cannot tell a new object from the old one written again. `terraform
  refresh` and `terraform apply -refresh-only` write the old object again,
  with what they read and in the form of the configuration that is checked
  out. Recover would take it for the new one, and applying the pull request
  again would then create one more.
- If the transaction had been applied before, as a retry of a PARTIAL one
  has, the old object is the one that the state had when that retry began,
  which can be what an earlier apply left there, such as an object whose
  creation failed. The retry writes a digest of it into the log before it
  starts, and recover compares with that. A retry by tfbraid v0.2.5 or
  older wrote none: the state then settles neither a replacement nor a
  creation of that retry, the resource stays listed, and the release is the
  way on.
- Where the log has the ID of the new object, the log of the run says how to
  see it, and the replacement is settled when the state has the object with that ID.

A transaction that was applied more than once, because an apply failed part
way or a job died and was recovered, has the events of every apply in its
log. Only the last apply is the one that died, and recover reads the log
accordingly:

- What is listed as `IN_DOUBT` is what the last apply left open. What an
  earlier run of recover settled, by finding the object, by learning that
  there is none, or by your import, is not listed again when the retry dies
  as well: only what the retry itself began, or may have begun, counts.
- An object that an earlier apply created, that was in the state, and that
  is gone now was deleted outside tfbraid since. If the last apply did not
  plan anything at its address, or planned to create it again and provably
  had not begun, the resource is not listed: the log of recover says that
  reading again found no object, its entry goes out of the state (but see
  [A job that died](#a-job-that-died) for a change of the provider), the report
  has the resource among what is left of the change, and applying the pull
  request again creates it. If the last apply had planned the creation and
  may have begun it, the resource is `IN_DOUBT` as any creation that may
  have begun: look for it.
- An object in the state settles a creation of the last apply only if it is
  not the one that this apply found there. Two cases, and the report names
  each: the last apply read an object of the state, was told that there is
  none, and began to create it, and recover then reads it after all; and the
  last apply failed to create the replacement of an object that an earlier
  apply had left marked, and died before it wrote the state. In both the
  state has what it had when the last apply began, which says nothing about
  what that apply made. Look whether a second object exists.
  - If you keep the second: put it into the state in the place of the first
    (`terraform state rm`, then `terraform import`), delete the first, and
    run recover again. The state then has another object than the last apply
    found, and the resource is off the list.
  - If there is none, or you deleted it: leave the state as it is, and end
    the transaction with `tfbraid recover -release <tx>`. Recover goes on
    listing the resource however often it runs, because an unchanged state
    cannot show that nothing else was made. The release is your word for
    that: it frees what the transaction holds, records that the write stays
    in doubt, and looks at nothing. Applying the pull request again then
    begins a new transaction on the state as it is.
- One thing stays listed although the last apply did not touch it: a
  creation that an earlier apply began and that nobody has looked for since.
  An apply by tfbraid v0.2.5 or older left that when its engine was killed
  while tfbraid itself lived: it ended PARTIAL, like any apply that failed
  part way, and no recover ran. If you have such a PARTIAL transaction,
  `tfbraid recover -show <tx>` lists the creation: look for that object, and
  import it, or delete it if that apply made it, before you apply again.

`tfbraid recover -show <tx>` reads the log and changes nothing. It says how
many resources have a start in the log, whether the log is known to be
complete, and which creations may have left an object.

The mark that a log is complete is written by the apply, and so is the list
of what an apply is about to write, with the digests that a retry is
compared with. Recover marks the log when it ends with nothing in doubt.
Upgrade all jobs that share a coordinator together: an apply by a tfbraid
from before the mark writes none, and recover then takes its log for not
complete. A retry by such an older tfbraid, after an attempt by a newer one,
is recovered as before the mark existed. A transaction that tfbraid v0.2.5
or older applied or recovered, and that a newer one goes on with, is read as
before for the part that the older one wrote: a resource that the older
recover settled can be listed again after a retry that died, and the release
is the way on.

Recover also writes into the log how each write of the transaction went. If
the coordinator cannot store that, recover ends with an error that says so.
The state is correct by then: run recover again.

Recover needs the commits of the transaction. For a pull request whose branch
is gone: `git fetch origin pull/<number>/head`. It also needs the files that
the apply was given as inputs, at the same paths: the transaction recorded the
paths, so no `-input` is needed.

`tfbraid recover -forget-base` has nothing to do with a job that died, and
takes no transaction. It is the last way out of `STALE_BASE`, for a person:
see [a base branch that is behind](#a-base-branch-that-is-behind).

### When the backend refuses the state

An apply that ends with `STATE_NOT_COMMITTED` changed the resources, and the
backend did not take the state. The transaction keeps its reservation, and the
finding says from when on recover can take it. There are two ways back, and
you choose between them before the apply, not after it.

**Without a kept state**, which is the default. The apply keeps no copy of its
state, because that would leave secrets on the disk of the runner. The
transaction is recovered like [a job that died](#a-job-that-died):

```bash
tfbraid recover <tx>
```

The log of such an apply is complete, unless the coordinator refused an event
while the engine ran; the apply warns when it did. A resource that the apply
recorded as created, and that neither the events of the log nor the state
have, is then looked for by its `natural_key`, or is `IN_DOUBT`: recover does
not leave it to be created again.

What cannot be read from the real resources is then not in the state:

- A value that a provider gives only at creation, such as the secret of an
  access key or a generated private key, has to be made again.
- A resource that exists only in the state (`terraform_data`, `random_*`,
  `tls_*`, `null_resource`) and was replaced ends as `IN_DOUBT`: the state has
  the old object, and only the ID of the new one is known. If it was a
  generated password that the apply already gave to a database, the new value
  is gone.

**With a kept state.** Name a directory, with `-keep-state <directory>` of
`apply` and `rollback` or with `keep_state` in `.tfbraid/config.yaml` of the
base branch. A refused state is then written to
`<directory>/tfbraid-<tx>.tfstate`. The finding gives the name of the file,
and its next action the command with the whole path, which the log of the
run has as well:

```bash
tfbraid recover <tx> -state <directory>/tfbraid-<tx>.tfstate
```

One exception: if the engine was killed as well, and its state does not say
what a creation left, no file is kept and the finding says so. Recover then
works without one, and looks for that object.

Recover takes what the transaction wrote from the file and commits it as the
apply would have: nothing is read again or imported, nothing else of the file
is used, and what others wrote to the state meanwhile stays. Then the
transaction is COMMITTED, or PARTIAL if the apply had also failed part way,
and the file is removed.

- The file is the whole state of the root module as the apply left it,
  secrets included. It is not encrypted. Only its owner can read it (mode
  0600, in a directory that tfbraid makes with mode 0700 if it is missing),
  and nothing else protects it: name a directory on an encrypted volume. On a
  runner that is deleted when the job ends, the file is deleted with it: name
  a place that outlives the job, or do without.
- Recover takes only the file that the apply of this transaction wrote, as it
  was written: the log has a keyed digest of it. A file that was changed, the
  file of another transaction, and a file that is older than a later attempt
  of the transaction are refused, with nothing changed.
- If someone else wrote one of the resources of the transaction to the state
  since the apply, recover stops with an error and a finding
  `FOREIGN_WRITE` that lists them, and the file
  stays. Nothing of the file is committed then. Look at what happened; the way
  on is the one without the file, or `tfbraid recover -release <tx>` once the
  state is right.
- Without `-state`, recover works as if there were no file, and says that
  there is one. If it leaves something `IN_DOUBT`, you can still run recover
  with `-state` afterwards. Once the transaction has ended, the file is of no
  use to tfbraid: delete it.
- If the file cannot be written, the finding says so and the log of the run
  says why, and the first way is the one that is left. If the file is written
  and the log cannot take its digest, the finding says so: recover will not
  take that file, and it is yours to read and to delete.

## Rolling back

`tfbraid rollback <tx>` undoes what a transaction wrote. Terraform and OpenTofu
can only move toward a configuration, so a rollback is a transaction of its
own: it applies the configuration that the base branch has without the change,
with the reservation and the approval of any apply. `tfbraid status` and the
report of the apply give the ID of a transaction. In the initialized root
module, in a checkout of the base branch:

```bash
tfbraid rollback <tx>
```

This plans the rollback and shows it, with exit code 3 and the digest of the
plan. Nothing is reserved or applied. Then approve it:

```bash
tfbraid rollback <tx> -digest sha256:... -wait 15m -actor agent:my-bot
```

`-auto-approve` does both at once. `-base` names the base branch if the
checkout is another one, and `-input` is as for an apply. `-json` prints the
report ([example](spec/examples/rollback.json)). The repository needs
the commits of the transaction; for a pull request whose branch is gone:
`git fetch origin pull/<number>/head`.

What it does depends on where the change is:

- **Merged.** tfbraid builds the base branch without the change, as a commit
  on top of it, and applies that. It writes the commit into the repository
  without putting it on any branch, and the report names it: `revert_commit`
  in the JSON report, and a note `CONFIG_DRIFT` whose next action is the push
  that makes a branch of it. Put the commit on the base branch, by a pull
  request or a push, then run `tfbraid land <rollback>`. Until then the
  rollback holds what it wrote, like any apply before its merge. In a CI job,
  push the commit in the same job: it exists only in that checkout.
- **Applied and not merged.** The base branch never had the change, so it is
  applied as it is. The rollback takes over the reservation of the
  transaction, which ends as LANDED. Nothing has to be merged: run
  `tfbraid land <rollback>`, and close the pull request.

A transaction that is merged and not landed yet is handled like a merged one,
and its reservation is taken over as well.

A rollback is refused, and nothing is reserved or applied, when:

- **Later transactions build on it** (`DEPENDENT_TX`, exit code 3): they read
  or changed what the transaction wrote. The report lists them with the newest
  first, and its next action rolls that one back. Roll them back in that
  order, then run the rollback again.
- **A write cannot be undone** (`NOT_REVERSIBLE`). The rollback class of each
  write was shown by the plan and recorded by the apply. With `irreversible`,
  such as a resource with a provisioner, tfbraid does not roll the transaction
  back at all (exit code 5): decide what puts things right, and apply that as
  a change of its own. With `lossy`, such as a resource that the transaction
  deleted and that would come back empty and with a new ID, it needs your word
  for each address (exit code 3):

  ```bash
  tfbraid rollback <tx> -accept-loss aws_sqs_queue.jobs -accept-loss 'aws_s3_bucket.logs["a"]'
  ```

- **The change cannot be taken out of the base branch** (`MERGE_CONFLICT`,
  exit code 3): later commits changed the same lines. The report names the
  files. Write the revert as a pull request; it is then planned and applied
  like any change.
- **The log does not know what the transaction wrote** (exit code 5): it was
  applied by a version of tfbraid that did not record writes.
- **The history has a gap** (exit code 5): the record of a transaction that
  ended after this one began was deleted, so nobody can say whether it builds
  on it. See [what can be deleted](#what-can-be-deleted).

When the rollback is applied, tfbraid compares each resource that the
transaction wrote, or moved to its address, with the digest that the log has
from before the transaction. The report says how many are as they were, and
lists the others in a note `NOT_RESTORED`: a resource that was created again
is another object with another ID, and a provider can compute other values.
The rollback is done all the same.

A rollback that fails part way is PARTIAL, like an apply. Run the same command
again: it goes on with the same transaction. If nothing is left to do by then,
`tfbraid land -unfinished <rollback>` ends it. A rollback is a transaction, so
it can be rolled back, too, which applies the change again.

Limits: the commit that the base branch needs is in the repository where the
rollback ran, and `tfbraid recover` of that rollback needs it there. Running
the rollback again on the same base commit makes the same commit again. The
rollback needs git 2.40 or newer. Side effects outside the state, such as a
message that was sent, are not undone.

## Reconcile

tfbraid applies changes side by side and accepts that it can miss something: a
write that an apply did not record, or a change that someone made in the console
or with a plain `terraform apply`. `tfbraid reconcile` is what finds it. In the
initialized root module, in a checkout of the base branch:

```bash
tfbraid reconcile
```

The checkout has to be up to date. On a commit that is older than a change
that has landed, reconcile would report that change as a difference, so it
compares nothing and answers `STALE_BASE` with exit code 3, like a plan: see
[a base branch that is behind](#a-base-branch-that-is-behind).

It makes one full plan of the base branch, with refresh, in a private copy, and
compares three things:

- **The state is not as a resource really is** (`STATE_DRIFT`). Reconcile reads
  the resource again and writes what it read to the state. It reserves the
  address for that like any transaction, and it changes no resource, so this
  needs no approval.

  Where the state only has a resource in another form than its provider reads
  it, null where the provider reads an empty list or map, nobody changed
  anything. Reconcile brings the state up to date there in the same way and
  does not call it drift: no `STATE_DRIFT`, no cause, and nothing in the counts
  of what drifted. The report has how many there were
  (`reconciliation.representation_only`), and a line of the log says it. A run
  that finds nothing else ends `ok`. Such a resource can be in `CONFIG_DRIFT`
  as well, with a cause, if the configuration wants it otherwise.

  Reconcile reads a resource twice, once to compare and once to write the
  state, and it goes by what it wrote: a resource that someone changed or
  deleted between the two is `STATE_DRIFT` like any other. A dry run reads
  once and goes by that.
- **A resource is not as the configuration wants it** (`CONFIG_DRIFT`).
  Repairing that changes infrastructure, so reconcile reports it, and the exit
  code is 4. There are two ways out, and the report names both as next
  actions:
  - `repair_config`: what is there is right. Open a pull request that changes
    the configuration to match. Its plan is empty, and after the merge the next
    run finds no difference.
  - `apply_base`: the configuration is right. `tfbraid reconcile -apply` makes
    the resources follow it: see [Applying the base branch](#applying-the-base-branch).
- **A resource may be in another place** (`STATE_DRIFT`, blocking, exit code 4). The
  base branch gives a provider another region or role, or a resource another alias,
  and nobody applied that. Reading then finds nothing, or another resource. So
  where something drifted, reconcile compares the settings with those of its last
  complete run and of what was applied since, and reads the resource with the old
  ones, too. If it is there, or the old place cannot be read, the state keeps its
  entry, and every run says so until it is settled. **Look first where the resource
  is**, with the old settings and credentials that may read there:
  - It is there and is to stay: put the old settings back, or give the resource a
    provider block that has them.
  - It is there and is to go: delete it. The next run takes the entry out.
  - It is there and you want another one in the new place, or it is gone and reconcile
    cannot tell: accept what the base branch finds.

    ```bash
    tfbraid reconcile -accept-loss aws_sqs_queue.jobs          # the state follows
    tfbraid reconcile -apply                                   # plans what is missing now
    ```

    Name each address as the finding has it. Who ran it is in the log. An object that
    is still in the old place is in no state then: delete it yourself.

  `-apply` leaves such a resource alone. If the repair of another one would write there
  as well, it is `blocked` until you have settled this.

  For this, reconcile runs `init` and reads with earlier commits of the base branch
  and with changes that were applied. Run it with the credentials, the inputs, and
  the `TF_CLI_ARGS_plan` that applies have. If the log has no run, and no transaction
  that is known to have had the object, there is nothing to compare with but what the
  oldest transaction started from, and the finding says so.
  - If the provider gets its region or role from a resource of the same state, and any
    attribute of that was changed since, tfbraid cannot find the old place. The entry
    stays, also of a resource that is really gone, until you apply something at it or say
    `-accept-loss`. The engines advise against such a provider as well: take the value
    from a variable or a file.
  - Not noticed, so apply such a change before the merge: a data source that finds
    another region with the same arguments, a resource that says the region and was
    applied without tfbraid, and a module from git whose `ref` is a branch.
  - A module with two names for one provider source in `required_providers` keeps every
    drifted entry of that provider: engines find such objects in one plan and not in the
    next. Remove one of the names.
- **What a transaction holds is left alone** (`NOT_SETTLED`). A change that is
  applied and not merged yet always differs from the base branch. Reconcile
  lists such addresses with their transactions and looks again in the next run.

Every difference comes with its likely cause: a transaction that touched the
address since the last run, with its pull request, `outside` for a change that
no transaction made, or `unknown`. How long ago the transaction ended does not
matter. It is the likely cause, not a proof. For a
resource that a transaction wrote, the log has a digest of what the
transaction left in the state, and reconcile compares it with what the state
has:

- The state still has what the transaction left, and the resource is no longer
  as that: someone changed it afterwards. `outside`.
- State and resource are as the transaction left them, and the configuration
  wants something else: the transaction applied a change that the base branch
  does not have. The transaction.
- The state has what no transaction left: something else wrote the state, such
  as a plain `terraform apply`. `unknown`.

For a resource that a transaction only read, or wrote without such a record,
the latest transaction that touched it is named, so a console change there is
put down to that transaction. A difference that stays is put down to its
transaction by the first run that reports it, and to `outside` by the runs
after.

**Outputs** follow what was repaired. When a run has brought the state up to
date, or applied the base branch, or finds an output that is not as the state
has it, it brings the outputs that read the compared resources up to date, the
way `tfbraid land` does, and only if no resource has to change for it. An
output that reads a resource which still differs from the configuration keeps
its value until that is dealt with: by `-apply`, or by the pull request that
changes the configuration, after whose merge the next run settles the output.
This needs the work tree to be at the commit that is compared, as it is in a
checkout of the base branch.

Each run records how far it compared the log, so that the next one knows which
transactions are new, and what it found: how many resources it compared, how
many differed in which way, and which transactions were at fault for a
difference: those that wrote the resource and did something wrong there, which
can be fewer than the report names as a likely cause. `-dry-run` reports and
does nothing else: no reservation, no write to the state or the outputs, no record; any difference then gives exit code 4. A
state that only has resources in another form than they are read is no
difference: a dry run counts them and ends with exit code 0.
`-json` prints the report ([example](spec/examples/reconcile.json)), and
`-markdown file` writes it for people. `-base`, `-dir`, `-engine`,
`-coordinator`, and `-input` are as for a plan; `-base` is `HEAD` by default.

When to run it: on a schedule, daily to begin with ([a workflow](#github-actions)
is below), and by hand after `tfbraid recover` has dealt with a transaction that
was QUARANTINED or PARTIAL. tfbraid starts no run by itself. Two runs at the
same time do no harm: one of them finds the addresses reserved and leaves them.

What it does not do: the results of `check` blocks in the state are not
updated. Outputs are settled together, so one resource that still differs
keeps every output that reads a compared resource waiting.

Without `-apply`, reconcile needs credentials that may read every resource and
write the state and the coordinator, and never the right to change a resource.

### Applying the base branch

```bash
tfbraid reconcile -apply                      # plans the repair, exit code 3
tfbraid reconcile -apply -digest sha256:...   # applies the plan that was approved
```

With `-apply`, reconcile does what it always does, and then applies the base
branch to the resources that are not as it wants them. That is one transaction
of kind `repair`, with all that an apply has: the plan is made again, the
footprint is reserved, each write is recorded, and the result is merged into
the state. Resources that a transaction holds are not part of it; they stay
`NOT_SETTLED`.

It changes infrastructure, so it needs the approval of an apply. The first
command above plans the repair and stops: the report lists its writes, the
finding `PLAN_CHANGED` says that nothing is reserved or applied, and
`transaction.plan_digest` is the digest to approve
([example](spec/examples/reconcile-apply.json)). The second applies if the
plan still has that digest. `-auto-approve` applies whatever the plan is, in
one run. `-actor kind:name` says on whose word, as for an apply.

The repair applies the base branch itself, so nothing waits for a merge: its
transaction ends LANDED in the same run, and the applied addresses are
reported as `CONFIG_DRIFT` that no longer blocks. Afterwards a plain plan of
the base branch is empty for them.

When it does not go through:

- Another transaction is in the way of something that the repair needs, such
  as a resource that a repaired one depends on: the result is blocked, with
  the same findings as for an apply. Run it again when that transaction has
  landed.
- The apply fails part way (`PARTIAL_APPLY`): what was changed is in the
  state, and the transaction has ended. The next run reports what still
  differs, and `-apply` starts a new repair for it.
- The state could not be written, the process was killed, or its engine was
  killed or its output cut (`IN_DOUBT` with the next action `recover`):
  `tfbraid recover <tx>` as for any apply, and then `tfbraid land <tx>` to
  end the transaction.

A repair cannot be rolled back with `tfbraid rollback`: what it applied is the
base branch. To undo it, change the configuration.

With `-apply`, reconcile needs credentials that may change resources.

## Strict mode

tfbraid lets changes run side by side unless it knows that they are in each
other's way, and `tfbraid reconcile` finds out how often that was wrong. If it
was wrong too often, tfbraid gets stricter by itself: when 1% or more of the
changes that landed in the last 28 days were at fault for a
difference, and at least 100 landed, the run of reconcile that finds this
switches strict mode on. It ends with exit code 4 and the finding
`STRICT_MODE`, once. Without reconcile on a schedule nothing switches.

At fault is a change that wrote the resource and left the state other than it,
did not finish the write, or was landed without being merged. A change is not at
fault because it only read a resource that somebody changed in the console, nor
because another pull request was merged on top of it and never applied,
although the report of reconcile still names it as the likely cause: it came
last. Where the clone lacks the commits to tell, as a shallow one does, the
change does not count: run reconcile in a clone with the whole history
(`fetch-depth: 0`). Records that v0.2.8 and older made do not tell the two
apart and count as they are, for 28 days after the upgrade.

In strict mode two things that otherwise run together run one at a time:

- changes that only add to one shared object, such as two rules of one
  security group (mode `c` in the [rules](#rules-for-resource-types));
- changes to resources of one type for which there is no rule. Those of
  `terraform_data` or `random_pet` are among them. A rule ends that, also one
  that has only `type:`, if you know that the objects of the type touch nothing
  else. It also makes reports show the IDs of that type: do not write one for a
  type whose ID is a secret.

Everything else is as before. What was applied before the switch can be
retried, rolled back, recovered, and landed. One case needs you: two changes
that both failed part way before the switch, and that were both amended to
touch what the other one holds, such as one security group each. Each is then
blocked by the other. Roll one of them back, take what is new out of one, or
switch strict mode off. Every plan, apply, and rollback has
a note while strict mode is on.

```bash
tfbraid mode                               # is it on, since when, and why
tfbraid mode aggressive -actor human:alice -reason "both ran one script"   # switch it off
```

`tfbraid mode` lists the last switches, with the transactions that were named as
causes. Look at them first (`tfbraid show <tx>`): they usually have in common a
type that needs a rule, or a script. Switching back is for a person: `-actor`
has to be `human:<name>`. In GitHub Actions it is by default who started the
workflow, and anywhere else it has to be given. `-reason`,
one line, is kept in the coordinator and shown in reports. The role of the
command needs the right to write the coordinator, so it can be run by hand
or in a job like the one that lands.

After a switch back only changes that land from then on count, so strict mode
does not come back for the same causes. It cannot come back at all before 100
more have landed. `tfbraid mode` shows the numbers since then: if they rise
again, or if you want to stay strict whatever the numbers say, put
`mode: strict` into `.tfbraid/config.yaml`. The stricter of the file and the
coordinator counts. The numbers themselves cannot be set.

Records of the history that were deleted, or that cannot be read, are not
counted, and `tfbraid mode` says how many positions of the log are missing. So a
lifecycle rule that deletes the history of the last 28 days can hold the switch
back: see [what can be deleted](#what-can-be-deleted).

In a bucket or a container, a run of reconcile reads one object for each transaction of the last
28 days, if there were enough of them for a switch: about 1,000 requests at
1,000 landings. The GitHub Action has no command for `mode`.

## Measuring

```bash
tfbraid export                                 # JSON, the last 28 days; -json says the same
tfbraid export -since 72h -format prometheus   # text for Prometheus
```

This prints, from the log of the coordinator, how often changes were in each
other's way:

| Rate | Share of |
|---|---|
| block | the applies that waited for another transaction or were refused for one |
| conflict | the applies whose plan was invalidated after it was made: another transaction landed first, or the plan no longer had the approved digest |
| drift repair | the transactions that landed and that `tfbraid reconcile` later found [at fault](#strict-mode) for a difference |

Each comes with its numerator and denominator, and is `null` in JSON and absent
for Prometheus when there was nothing to count. The three are over ordinary
changes; `kinds` has the same for rollbacks and for repairs, with the number of
runs by how they ended and by the kind of who asked, and how long they waited,
planned, and applied, and `mode` (for Prometheus `tfbraid_strict_mode`, 0 or 1)
says whether [strict mode](#strict-mode) is on now ([example](spec/examples/export.json),
[schema](spec/export.schema.json)). It prints no resource name, pull request,
person, or ID.

`reconcile` has the differences that the runs of `tfbraid reconcile` in the
window put down to [`outside`](#reconcile): `runs` has each run with its time
and its number, the oldest first, and `outside` is their sum. For Prometheus
these are `tfbraid_reconcile_runs`, the number of runs, and
`tfbraid_reconcile_differences_outside`, the sum; the single runs are in the
JSON only. The number is in no rate, and the switch to
[strict mode](#strict-mode) does not use it.

What to know when you read the numbers:

- An apply counts when it asks for its reservation or is refused for its
  digest. One whose plan fails or changes nothing does not count. A retried job
  counts each time, and one that was killed is missing.
- An apply whose attempt the coordinator did not take is missing, too, and the
  export cannot know of it. The apply itself is not affected. Its log has a
  line that begins with `tfbraid: warning: this run is missing in the
  measurements` and names the kind and the outcome of the run: look for it in
  the logs of your jobs if the numbers seem too small.
- Applies are counted from the version of tfbraid on that records them.
- The drift repair rate can be lower than with v0.2.8 and older, which also
  counted a transaction whose pull request was merged, when another one was
  merged on top of it and never applied.
- The drift repair rate says nothing without `tfbraid reconcile` on a schedule.
  `not_reconciled` is how many of the landed transactions no run has looked at
  yet. The cause that reconcile names is the likely one. A resource that only
  reads back in another form than the state had it, null against an empty list
  or map, has no cause and does not count against the transaction that wrote
  it. Versions before this one put such a resource down to `outside` or to
  that transaction, and the records of their runs stay as they are.
- A difference from `outside` is a change that no transaction made: by hand in
  a console, or by another tool. Two transactions that no rule relates look
  the same: where both wrote one real object under addresses that tfbraid does
  not know to be one, reconcile finds the object changed after the first one
  and names no transaction. Neither waited for the other, so the block and
  conflict rates do not show it, and no transaction is at fault, so the drift
  repair rate does not either. A number from `outside` that is high, or that
  grows with the number of applies, where nobody changes resources by hand can
  therefore mean a gap in the rules: read the reports of those runs of
  reconcile, which name the addresses.
- The number counts resource instances, for each run. A difference that stays
  counts again in every run that finds it, and one that reconcile first put
  down to a transaction is put down to `outside` by the runs after. So compare
  single runs rather than sums over windows of different lengths.
- A run is in the list if it recorded what it found. The log keeps one record
  for a position, so a run that found the log where an earlier run had left it
  is not there, and neither is a run with `-dry-run`.

`-since` takes hours, minutes, and days (`d`). `-json` is another word for
`-format json`, the default: export takes it because every other command has
it, and refuses it together with `-format prometheus`. `-coordinator` and `-dir` are as
for `tfbraid status`. Export only reads, so in a bucket or a container read access to the
coordinator is enough, and it needs no engine. tfbraid sends the numbers
nowhere: for
Prometheus, write them to a file of the textfile collector or push them
yourself. For a place without a log, export prints nothing on standard output
and ends with 1. With SQLite it needs a file that a command of v0.2.0 or later
has written to: see "Commands that only read" above.

## Finding out what happened

Where to look when you want to know, afterwards, what was applied, why, and
on whose approval. Every refusal and every apply leaves something in each of
these places that can be checked against the commit.

Start with the transaction. Its ID is in the report and in the comment of
the apply, and in the log of the job (`applying as transaction ...`).
`tfbraid show` prints what the coordinator recorded about it:

```bash
tfbraid show 01MAQBVGRQEW8DYRZNT5H5C3KE     # in the root module, or with -coordinator
tfbraid show -pr owner/repo#12              # every transaction of the pull request, the newest first
tfbraid show 01MAQBVGRQEW8DYRZNT5H5C3KE -json
```

It only reads, and needs no engine. What it prints and how to read it is
under "The coordinator" below; the other places have what the coordinator
does not.

If you do not know the transaction, ask for the transactions of an actor or of
a pull request, those that have ended included:

```bash
tfbraid status -actor agent:claude              # started, recovered, or released by it
tfbraid status -pr owner/repo#12 -since 90d     # of the pull request
tfbraid status -actor human:alice -json
```

Each line has the ID for `show`, the status, the pull request, who started it,
the head commit, when it was created and changed last, and with `-actor` the
role: `started`, `ran_recover`, or `ran_release`. The last two say which command
was run, not that it got through: the status says what became of it. Listed is what holds or waits,
however old, and what changed since `-since` (28 days); the first line says the
time.

**A name is no proof of identity.** `-actor` is what the job said, by default
`human:` and `GITHUB_ACTOR` or `USER` (the GitHub Action names a bot
`agent:`), and whoever can write the coordinator
can write any name. Set it in your workflows, for `apply`, `land`, `rollback`,
`reconcile -apply`, and `recover`, and treat it as a label. For who approved
what, take the commit and the plan digest from `approval_checked` in `show`
and hold them against the reviews of the pull request.

Not found by name: an earlier attempt of a transaction that somebody else
retried, a run that waits or was refused before it reserved anything, whoever
ran `land`, a recovery by a version up to v0.2.8, which recorded nobody, and a
`recover` that lost the race against the apply that it meant to take over, where
that apply then committed; `show` still has that one.

**Which rights on the bucket.** tfbraid has no roles of its own; give them to
the jobs with the policy of the bucket or of their IAM roles. This is for S3; the same
for Google Cloud Storage is [above](#a-coordinator-in-google-cloud-storage), and so is
that for [Azure Blob Storage](#a-coordinator-in-azure-blob-storage).

| Who | On the prefix of the coordinator |
|---|---|
| Audit: `status`, `show`, `export`, `mode` | `s3:GetObject`, `s3:ListBucket` |
| Plan, and `reconcile -dry-run` | the same; and `s3:PutObject` on `digest-key.json` alone, if a plan may create the key before anything was applied |
| Apply, land, rollback, recover, reconcile, `mode aggressive` | `s3:GetObject`, `s3:PutObject`, `s3:ListBucket` |

Reading the coordinator includes the key of the digests and the IDs of
objects, so give the audit role to people and jobs that may see those.

**The log of the job** (standard error of tfbraid). It is the only place
that has what the engine itself printed: the output of a plan or an apply,
its error messages, the output of a provisioner. tfbraid keeps that text out
of every report, because it can hold secrets and text of the change. The same
goes for names in the `error` of a report: where a file, a submodule, a module,
or a value of a settings file is what is wrong, the report says what to do and
"(named in the log of this run)", and the log has the name.
In GitHub Actions the log is the output of the step that ran tfbraid: open the
run under Actions, and there the job of the plan or the apply, not one that
only posted the comment. At a terminal it is what tfbraid printed beside the
report: with `-json`, the report is on standard output and the log on standard
error.

The GitHub Action adds a line of its own when the command has ended, with the exit code,
the result, the transaction and its status, and for `reconcile` the counts of the report:

```
tfbraid land: ended with exit code 0, result ok, transaction 01MAQBVGRQEW8DYRZNT5H5C3KE LANDED
tfbraid reconcile: ended with exit code 0, result ok, checked 12, drifted 0, repaired 0, config_differences 0, applied 0, skipped 0
```

Up to v0.4.1 the log of a step that succeeded does not say this: there it is only in the
summary of the job.

How to read it: a line that begins with `tfbraid:` or `tfbraid <command>:`
is tfbraid's own, and is one message. Text that tfbraid passes on, which is
what an engine, a program that the engine started, or git printed, comes
only as the later lines of an error, and each of those lines begins with
two spaces and a bar (`  | `), whatever it says. tfbraid reads all output of
the engine through pipes and prints none of it otherwise. A name that the
change chose (a file, an address, the source of a module) stands on the
line of the message that names it, with every line break and control
character written as an escape such as `\n`; the names of files, modules,
sources, and providers are in quotes as well, but for those in an error of a
library that tfbraid passes on. So a line of the first kind
was not written by a file name or by a provisioner.

That holds for what goes through tfbraid. Code of the change that runs in
the job runs as the same user, and can write to the output of the job by
itself, past tfbraid. Against the commit that is applied the log is
therefore only as good as the coordinator is (below): it serves against
mistakes, and for a job that only plans.

Where a commit is refused for what it contains, the report names the rule
and the file, and the log adds the detail: which block of an override file,
where a link points. Before the engine applies anything, an apply, a
rollback, and a repair of reconcile print what they run with:

```
tfbraid: applying as transaction 01MAQBVGRQEW8DYRZNT5H5C3KE:
tfbraid:   head commit 4195a9985f4bd3e6ed4957acf412edefd1032f59, tree 92f007af6f4b6b8f2b827672b62f9d7c74284520
tfbraid:   base commit 4aa325c8b3938084b65f5661eb260f8a4fad5122
tfbraid:   the digest given is sha256:7587...39aa; the digest of the plan is sha256:7587...39aa
tfbraid:   engine opentofu 1.13.11
tfbraid:   provider "registry.opentofu.org/hashicorp/aws", version "6.1.0"
tfbraid:   module "net" from "git::https://example.com/org/net.git?ref=v1.2.3"
tfbraid:   (a source is printed without its user, without what follows a number sign, and with nothing of what follows a question mark but ref: each of these can hold a credential)
```

The source of a module is printed without the user information of its
address and without its query, except for `ref`, which says what was asked
for and is kept where it has the form of a branch, a tag, or a commit. The
last line is there when something was left out. A secret in the path of a
source is not known as one and is printed.

The providers are those that `init` selected for the commit, with their
versions, and the modules those that it downloaded. GitHub keeps the log of a
run for as long as the repository's setting for logs and artifacts says, 90
days unless it was changed.

**The report and the comment.** The JSON report of a command
([schema](spec/report.schema.json)) has the result, the findings with their
codes and keys, the commits, the digest, and the transaction. A finding
`UNSUPPORTED` for content of a commit has the file as a key,
`cfg:file:<path>`: a changed backend block, an override file that names a backend, a name that a
private workspace needs for itself, a link on the way to the root module or
to the directory for a kept state. In the workflows below both files are
uploaded as an artifact of the run, and `retention-days` says how long that
copy exists: seven days for a plan and thirty for an apply in the examples;
set what you will want to look back over. The comment on the pull request
stays, and GitHub keeps the earlier versions of a comment that was replaced,
under "edited".

**The coordinator** has the record of every transaction, and tfbraid never
deletes it:

- the transaction: kind, status, who ran it (`actor`), the pull request, the
  base and head commits, the plan digest, the engine with its version, the
  keys that it reserved;
- what it wrote: for each address the action, keyed digests of the object
  before and after, the paths of the attributes that changed, and how it went
  (`applied`, `failed`, `not_started`, `in_doubt`);
- its journal, one event after the other: `journal_begun` and
  `journal_complete` around each attempt, `apply_start`, `apply_complete`,
  and `apply_errored` for each resource, with the ID of a created object,
  `approval_checked`, `write_planned` for each address that an attempt was
  about to write, with a keyed digest of what the state had there, and
  `journal_settled` where a run of recover ended with nothing in doubt;
- each run of an apply and how it ended (`attempts`), and each run of
  reconcile (`verifications`).

The record is written by the job that applies, with the credentials of that
job, and the code of the commit that is applied runs in the same job with the
same credentials. So the record is evidence against mistakes, and against a
job that only plans, whose role cannot write there. It is not evidence
against the approved commit itself, nor against whoever holds the role of
the applies: either can write a record.

`approval_checked` is written before the engine applies anything, and
nothing is applied if it cannot be stored. Its value is JSON: `by` is
`digest` or `auto-approve`, `head` and `base` are the commits, `tree` is the
tree of the head commit, `plan_digest` the digest of the plan that was
applied, `fetched` a keyed digest of what `init` fetched (the same value that
the plan digest covers), `inputs` the paths of the files outside git that the
attempt ran with (`-input`), never their content, and `epoch` the attempt. One is
written for each attempt, so a retry adds another.

The list that tfbraid decides on forgets a transaction a day after it ended
(see [what can be deleted](#what-can-be-deleted)). Its record stays: in
SQLite in the tables, in a bucket or a container as `tx/<id>/record.json`.

`tfbraid show <transaction>` prints all of that for one transaction. Here
is one whose apply failed in part:

```
transaction "01MARBCH3XHK8TW6MNSBE7XFE4"
  IDs of objects are withheld, as they can be secrets: -object-ids prints them
  from the registry: kind change, status PARTIAL, epoch 1
    actor agent "claude"
    pull request "acme/infra#12"
    base commit "02b658c7beb7f7d1e053c29e4e04553c7dee8864"
    head commit "91860de1b5746fb5cb2e801f786c131f274a58f5"
    plan digest "sha256:7219...a48e"
    engine "opentofu 1.13.11"
    state lineage "c205bc72-d177-1759-9e8e-8ab14761f8cf", serial 9 when it was read; log position 0 before that
    created 2026-12-26T04:57:45.162569851Z, last changed 2026-12-26T04:57:45.276910566Z
    footprint: 6 keys
      w "addr:terraform_data.a", changed "input", "output", reason "diff: update"
      w "addr:terraform_data.bad[\"x\"]", reason "diff: create"
      r "cfg:attributes[\"\"]", reason "attributes of a changed file"
      w "real:opaque", reason "terraform_data.bad[\"x\"] has a provisioner"
      c "real:terraform/terraform_data/*", reason "the policy has no rule for the type terraform_data"
      w "real:terraform/terraform_data/hmac:5f0c2e9a71d4b386", reason "id of terraform_data.a"
  journal: 9 events
    1  2026-12-26T04:57:45.165793159Z  "journal_begun"  id_key="epoch"  id_value="1"
    2  2026-12-26T04:57:45.166638621Z  "approval_checked"  id_key="approval"  id_value="{\"epoch\":1,\"by\":\"auto-approve\", ...}"
      approved by "auto-approve" for attempt 1: base commit "02b6...8864", head commit "9186...58f5", tree "966b...923b"
      plan digest "sha256:7219...a48e", what init fetched: nothing
    3  2026-12-26T04:57:45.16743296Z  "write_planned"  address="terraform_data.a"  action="update"  id_key="before@1"  id_value="hmac-sha256:0a53...784e"
    4  2026-12-26T04:57:45.168307884Z  "write_planned"  address="terraform_data.bad[\"x\"]"  action="create"  id_key="before@1"
    5  2026-12-26T04:57:45.20279846Z  "apply_start"  address="terraform_data.bad[\"x\"]"  action="create"
    6  2026-12-26T04:57:45.205318297Z  "apply_start"  address="terraform_data.a"  action="update"  id_key="id"  id_value=(withheld)
    7  2026-12-26T04:57:45.206145919Z  "apply_complete"  address="terraform_data.a"  action="update"  id_key="id"  id_value=(withheld)
    8  2026-12-26T04:57:45.207421384Z  "apply_errored"  address="terraform_data.bad[\"x\"]"  action="create"
    9  2026-12-26T04:57:45.210208072Z  "journal_complete"  id_key="epoch"  id_value="1"
  writes: 2 addresses
    "terraform_data.a"  update  applied  rollback reversible
      changed paths: "input", "output"
      keyed digest before "hmac-sha256:0a53...784e", after "hmac-sha256:df4c...2cfe"
    "terraform_data.bad[\"x\"]"  create  failed  rollback irreversible
      keyed digest before none (no object), after "hmac-sha256:ce61...376a"
  attempts: 1 run
    01MARBCHHYA7Z0DPJ313YCX8J0  change by agent  ended partial: began 2026-12-26T04:57:44.829047976Z, ended 2026-12-26T04:57:45.278741827Z
      queued 0s, planned 332.727326ms with 0 plans made again, applied 39.863582ms; footprint of 6, plan of 2
  reconcile put a difference down to it: none
```

(Digests, commits, and IDs of objects are shortened here; the command prints them whole.)

How to read it:

- The parts follow each other as they came to be: what was reserved, the
  journal, what was written and how each write ended, the runs, and what
  `reconcile` found afterwards. The journal is in the order of its numbers,
  which are the numbers of the events in the store. A retry adds another
  `journal_begun` with the next epoch and its events below it.
- The failed write is the one with `apply_errored` in the journal and
  `failed` under the writes. Why it failed is not here: the error of the
  engine is in the log of the job.
- An event is printed as it is stored, whatever its type. For
  `approval_checked` the line below it says the same again, decoded.
- A write without an outcome (`no outcome recorded`) is of an apply that has
  not ended, or whose process was killed: see
  [a job that died](#a-job-that-died).
- The writes are those that were recorded last: a retry or `recover` replaces
  the list.
- A line that begins with `note` says what is not there, or is not as it
  looks:

  | Note | Meaning |
  |---|---|
  | `FORGOTTEN` | The registry forgot the transaction, a day after it ended. Its lines begin with `from the history`, which has no lease, inputs, or landing commit: SQLite does not keep them, the others have them in `tx/<id>/record.json` |
  | `NO_RECORD` | The transaction was reserved or applied, and its record was removed, as by a lifecycle rule. What is left is shown |
  | `NEVER_RESERVED` | Only runs name this ID, and none of those listed applied anything: a blocked or refused run reported it |
  | `WAITING`, `TICKET_EXPIRED` | A run waits in the queue under this ID; or its place there has run out, and nothing waits |
  | `LEASE_OVER` | The process fell silent. The status is the one stored last, and the note says what the next reservation makes of it |
  | `INCOMPLETE` | A journal, a record of writes, or events that should be there are not |
  | `UNREADABLE` | A stored record is damaged and is left out; standard error names it |
  | `INVALID_UTF8` | A text has bytes that are no UTF-8 |

- Names that the change chose, such as an address with its instance key, the
  pull request, or the name of the actor, are in quotes, with a line break or
  a control character written as an escape such as `\n`. So a line of this
  output was not written by a name, as in the log of the job.
- A digest is keyed: it tells whether two objects are the same, and nothing
  about what they are. The paths of the attributes that changed are there.
- **The IDs of objects are withheld.** The coordinator has no attributes, but
  it has the ID of each object that the engine reported, and for some types the
  ID is itself a secret value. So neither the text nor the JSON prints an ID of
  the journal unless you give `-object-ids`. A key on a real object reads as in
  a report: with the ID for a type that the rules of the policy name, and with
  a keyed digest, `hmac:...`, for any other, the same in the report and here.
  You need `-object-ids` to find an object that an apply created, for instance
  to import or delete it. Do not put that output in a public place.
- Addresses are printed with their instance keys. If a change uses a generated
  value as a `for_each` key, it is in the address, as in every report.

`-json` prints the same as one JSON object
([schema](spec/transaction.schema.json),
[example](spec/examples/transaction.json)), with the notes under `notes`
and where the transaction comes from as `source`. The exit code is 0 if the
coordinator has anything under the ID, and 1 with a message if it has
nothing: check the ID, and that the command reads the coordinator that the
apply used, which `-coordinator` names or the root module `-dir` leads to. It
needs read access only: with S3, `s3:GetObject` and `s3:ListBucket` on the
prefix. A SQLite log is opened read-only and stays as it is; one that no
command of v0.2.0 or later has written to is an error that says what to do.

The pull request of `-pr` is compared exactly as `-pr` of the apply had it,
case and all.

With `-pr`, a run that was blocked or refused before it reserved anything is
not listed: the record of such a run has no pull request. Its ID is in the
report of that run.

Who ran `tfbraid recover` or `recover -release` for it is in the journal, as
`recover_run` and `release_run` with the name, who landed it as `land_run`,
and who accepted a loss for `reconcile` or an apply as `accept_loss`. Not in it: what the engine
printed.

`tfbraid status` shows the transactions that hold or wait for something,
`tfbraid recover -show <tx>` what the journal of one says about its
creations, and `tfbraid export` the rates.

**Without tfbraid** the same can be read from the store itself, for
instance on a machine that has no tfbraid of the version that wrote it. With
SQLite, which is `.terraform/tfbraid.db` in the root module unless you named
another file:

```bash
sqlite3 -header .terraform/tfbraid.db "
  SELECT id, kind, status, actor, pr_ref, head_sha, plan_digest, engine
  FROM transactions ORDER BY created_at DESC LIMIT 10"
sqlite3 -header .terraform/tfbraid.db "
  SELECT n, at, type, address, action, id_value
  FROM tx_events WHERE tx_id = '01MAQBVGRQEW8DYRZNT5H5C3KE' ORDER BY n"
sqlite3 .terraform/tfbraid.db "
  SELECT address, action, outcome FROM tx_writes WHERE tx_id = '01MAQBVGRQEW8DYRZNT5H5C3KE'"
```

In a bucket or a container, under the prefix of the coordinator: `registry.json` has the
transactions of the last day and all that hold something, and each
transaction has `tx/<id>/record.json` once the list forgot it,
`tx/<id>/events/<number>.json` for each event of its journal, and
`tx/<id>/writes-<epoch>.json` for what it wrote. The names under `records/`
are the time and the ID of each transaction that the list forgot. With S3:

```bash
aws s3 ls s3://my-bucket/tfbraid/v1/prod/tx/01MAQBVGRQEW8DYRZNT5H5C3KE/ --recursive
aws s3 cp s3://my-bucket/tfbraid/v1/prod/tx/01MAQBVGRQEW8DYRZNT5H5C3KE/events/00000002.json -
aws s3 cp s3://my-bucket/tfbraid/v1/prod/registry.json - | jq '.registry.txs[] | {id, status, head_sha, plan_digest}'
```

Reading needs `s3:GetObject` and `s3:ListBucket` on the prefix. Whoever can
read the coordinator reads the key of the digests with it, so give that to
people and not to the job of a plan beyond what it needs.

**Git.** The commits in a record are IDs: `git show <head>` is what was
applied, and the tree in `approval_checked` and in the log is
`git rev-parse <head>^{tree}`. If they agree, the configuration that ran is
the content of that commit. A branch that was deleted or rewritten since may
no longer have the commit; GitHub keeps the commits of a pull request under
`refs/pull/<number>/head`.

**The release of tfbraid** that ran. The action installs a binary only after
it has checked it against `checksums.txt` of the release and with
`gh attestation verify`, and its log says which it installed: see "Which
commit to pin" under [GitHub Actions](#github-actions), and
[Distribution](DESIGN.md#distribution) for what the two checks prove.

**What is not recorded, on purpose.** No attribute of a resource: the log has
paths and keyed digests. The ID of an object is recorded, and for some types
the ID is itself a secret value: whoever can read the coordinator can read it. Nothing that an
engine printed, outside the log of the job. No state and no saved plan: they
are deleted when the command ends, unless you named a place to keep a state.
The source of a module in the log of an apply is printed without its user
and without its query but for `ref`, and the journal has only a digest of
it.

## Running the engine apart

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
  required reviewers ([Comment and apply](#comment-and-apply));
- let it be a job of its own, on a runner that no plan used
  ([whom a workflow can trust](#whom-a-workflow-can-trust));
- give it credentials that end soon after the job, from a role that trusts that
  environment alone, and no other secret or token
  ([GitHub Actions](#github-actions), "What a job is given").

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
[below](#a-plan-that-is-kept-apart).

Run tfbraid as an ordinary user. As root it works, and the log says that an
ordinary user is safer: what the engine can see of the system it then reads as
root.

### Other credentials for the engine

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
  Google Cloud Storage or Azure Blob Storage the option is an error.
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
  see [A resource that is not found](#a-resource-that-is-not-found).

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

## GitHub Actions

The action in this repository installs tfbraid, runs one command, and gives
the result as outputs and as two files: the report as JSON, and the comment
for the pull request. It holds no token of its own and posts nothing by
itself: a second workflow, which runs no code of the pull request, posts the
comment with `command: comment` (the examples below). Pin a full commit, not a
branch, and best the commit of a release:

```yaml
- uses: yusukensanta/tfbraid@<full commit SHA>
  with:
    command: plan
```

Before it, check out with `fetch-depth: 0`, set up credentials and Terraform or
OpenTofu, and run `terraform init`. The setup actions may keep their wrapper
script: tfbraid runs the binary behind it.

Before `plan` and `apply`, and before `land` with `base`, the action fetches the
base branch when the base is
a branch of `origin`, such as `origin/main`, which it is by default for a pull
request. The checkout of a job can be minutes old by then, and tfbraid refuses
a base commit from before a change that has landed (`STALE_BASE`, see
[a base branch that is behind](#a-base-branch-that-is-behind)). The fetch uses
the credentials that `actions/checkout` left in the clone; with
`persist-credentials: false` on a private repository it fails, the action
prints a warning and goes on, and tfbraid decides. A base that is a commit or
a local branch is not fetched. Before `land`, the action also fetches the head
of the pull request, for the check that it is merged; if that fails, nothing is
said and tfbraid lands with a note. It does not land from the checkout of a
pull request that is not merged, unless `base` names the base branch. An apply with `wait` that waited for another
pull request ends with `STALE_BASE` once that one has merged and landed: start
the job again.

**Which commit to pin.** The first use in a job installs tfbraid; later uses find
it there, so pin every use in a job to the same commit. How it is installed depends
on the commit:

- The commit of a release later than v0.1.0: the action downloads the binary of
  the release, on Linux and macOS runners with amd64 or arm64. This is the fast
  way, about 5 seconds, and it leaves the Go version of the job alone.
- Any other commit, v0.1.0, and other runners: the action builds tfbraid from the
  source at that commit. This takes about 45 seconds and installs Go, which
  replaces a Go version set up earlier in the job.

This lists the releases. The commit to pin is in the line that ends in `^{}`:

```bash
git ls-remote --tags https://github.com/yusukensanta/tfbraid
```

A downloaded binary never runs unverified. The action checks its checksum and,
with `gh attestation verify`, that the release workflow of this repository built
it from exactly the commit you pinned, so neither a moved tag nor a replaced file
can bring in another binary. If a release exists and a step fails, or the runner
has no `gh`, the download is deleted, a warning says which step it was, and the
action builds from source at the pinned commit.

| Input | For | Meaning |
|---|---|---|
| `command` | all | `plan`, `apply`, `land`, `status`, `reconcile`, `export`, `comment`, `approval`, or `merge` |
| `working-directory` | plan, apply, land, status, reconcile, export | the root module, default `.` |
| `coordinator` | plan, apply, land, status, reconcile, export | `s3://bucket/prefix`, `gcs://bucket/prefix`, or `azblob://account/container/prefix`; default `$TFBRAID_COORDINATOR`, then the file, then by the backend |
| `engine` | plan, apply, land, reconcile | the binary; default: `$TFBRAID_ENGINE`, then `engine` of the file, then `terraform` or `tofu`, whichever is installed |
| `inputs` | plan, apply, reconcile | files and directories that the plan needs and git does not track, one path on each line, relative to `working-directory`; they add to `inputs` of the file |
| `base`, `head`, `pr` | plan, apply | default: those of the pull request |
| `base` | plan, apply, land, reconcile | a commit, or the base branch. Written as `origin/main` (or `remotes/origin/main`, `refs/remotes/origin/main`), it is the branch of origin: plan, apply, and land fetch it first, and that fetch changes no other ref and not `FETCH_HEAD` (git 2.29 or newer; with an older one it writes `FETCH_HEAD`, and the log says so). `origin/HEAD` and other symbolic refs are not fetched: name the branch. Land takes only that form or the whole ID of a commit, and ends with an error for anything else, as `main`, `origin/main~1`, `FETCH_HEAD`, or a tag, and where the fetch fails: it records the commit of the base branch as origin has it now. The whole ID of a commit, of the length that the IDs of the repository have, is taken as what the workflow says the base is, and is not checked to be on a branch. For plan, apply, and reconcile every other value is passed to tfbraid as it is, with nothing fetched, and means what it means for `-base` of tfbraid: the bare name `main` is the local branch if the clone has one, else the branch of origin as the clone has it, which may be old; never the branch of origin are a name of capital letters, digits, `_`, and `-` only, such as `FETCH_HEAD`, a name that begins with `refs/`, `heads/`, `tags/`, `remotes/`, or a remote, and what begins the ID of an object. A bare name that a tag or another ref has on another commit is refused, so whoever can push a tag or a branch of the name of the base can make the step fail, and cannot choose the base: write `origin/main`, or the ref in full, as `refs/heads/main` |
| `head` | apply with `digest` | required: the commit that the approved plan was made of, with all 40 or 64 digits of its ID. No default, and no name: a branch, `HEAD`, and the head of the pull request can be another commit by now |
| `base` | reconcile | the commit that is compared; default `HEAD` |
| `base` | land | the commit to record as the one of the base branch that has the change (`-base`); default `HEAD`. Set it where the checkout of the job is not the base branch |
| `apply-base` | reconcile | `true` applies the base branch where a resource is not as it wants it (`-apply`); without `digest` and `auto-approve` the repair is only planned |
| `unfinished` | land | `true` lands a transaction whose apply did not finish (`-unfinished`). For a run that a person starts for one transaction |
| `unmerged` | land | `true` lands although the base branch does not have the change that was applied (`-unmerged`). For a run that a person starts for one transaction |
| `skip-outputs` | land | `true` releases without bringing outputs up to date (`-skip-outputs`) |
| `digest` | apply, reconcile with `apply-base` | the plan digest that was approved; for apply together with `head` |
| `auto-approve` | apply, reconcile with `apply-base` | `true` applies whatever the plan is |
| `wait` | apply | how long to queue, such as `15m` |
| `actor` | apply, land, reconcile with `apply-base` | `kind:name`; default: who started the workflow |
| `isolate` | plan | `true` runs the engine apart from the job (`-isolate`): see [a plan that is kept apart](#a-plan-that-is-kept-apart). Default `false`; anything else than these two is an error |
| `isolate-env` | plan with `isolate` | names of variables that the engine is given as well, one on each line (`-isolate-env`). A name, never a value |
| `isolate-file` | plan with `isolate` | files and directories that the engine can read as well, one absolute path on each line (`-isolate-file`) |
| `isolate-credentials` | plan with `isolate` | `true` gives the engine AWS credentials of its own (`-isolate-credentials`), from the three variables `TFBRAID_ISOLATED_AWS_*` in `env` of the step. Default `false`; anything else than these two is an error |
| `accept-loss` | plan, apply | addresses of resources that were not found and whose loss a person accepts, one on each line (`-accept-loss`): see [a loss that a person accepts](#a-loss-that-a-person-accepts) |
| `github-token` | plan, apply, land | default: none, and no comment is written. With a token the job that ran tfbraid writes the comment itself: see [one job with a token](#one-job-with-a-token) |
| `comment` | plan, apply, land | with a `github-token`: `false` writes no comment, and the step that runs tfbraid is then given no token |
| `about` | comment | the command whose report is posted: `plan` (the default), `apply`, or `land`. The report must say the same |
| `report-file`, `comment-file` | comment | the two files of the job that ran tfbraid, its outputs `report` and `comment-file`, as that job uploaded them: download them into a new directory of the runner. Neither a file nor a directory on the way to it may be a symbolic link |
| `comment-author` | plan, apply, land, comment, merge | the login that the token writes comments as; default `github-actions[bot]`, the token of a job. Only a comment of this author is replaced |
| `approval-comment` | comment about a plan | `true` says that a comment approves the plan: the first paragraph then ends with the line to copy. Not together with `environment` or `merge-method`; default `false` |
| `head` | comment | required: the commit that the report is about, with all 40 or 64 digits, from the event or from what the workflow was given. Never from the report |
| `pr` | comment | default: the pull request of the event |
| `working-directory` | comment | the root module that the report is of, as the job that ran tfbraid had it: each root module has a comment of its own, and this names which one is replaced. Nothing is read there |
| `working-directory` | merge | as for comment: it names which comment on a refusal is replaced. Nothing is read there |
| `github-token` | comment | required: a token with `pull-requests: write` |
| `environment` | comment about a plan | the environment whose reviewers approve the apply, where a later job of the same run applies. The first paragraph then has the digest and the link to the run |
| `environment` | approval after a review | required: the environment that the job names, written as in the settings |
| `head`, `pr` | approval after a review | required: the commit that was planned, by its full ID, and the pull request |
| `environment`, `pr` | approval by a comment | refused: the comment is on the pull request, and no reviewers are asked |
| `plan-workflow` | approval by a comment | required: the file name of the workflow that plans, such as `tfbraid-plan.yml`. Refused after a review |
| `head`, `digest`, `actor` | approval by a comment | what an earlier job of the same run found: the outputs `commit` and `digest`, and `human:` with the output `approver`. All three or none; they have to be the same again |
| `base` | approval | required: the branch that pull requests are applied for, as `main` or `origin/main`, which are the same branch. A branch that is itself called `origin/main` is `origin/origin/main` |
| `merge-method` | comment about a plan | `merge`, `squash`, or `rebase`, where the run also merges the pull request after the apply: see [merge and land in the same run](#merge-and-land-in-the-same-run). The first paragraph then says so, or why the run will not merge. Needs `environment` |
| `self-approval` | approval | `true` also takes the approval of who started the plan, opened the pull request, or pushed to its branch; default `false` |
| `github-token` | approval after a review | required: a token with `actions: read`, `contents: read` for who pushed to the branch, and `pull-requests: read` |
| `github-token` | approval by a comment | required: a token with `actions: read`, `contents: read` for the list of approvers and for who pushed to the branch, and `pull-requests: read` |
| `head`, `pr`, `base` | merge | required: the commit that was applied, by its full ID, the pull request, and the branch, as for approval |
| `merge-method` | merge | required: the output `merge-method` of the comment that asked for the approval |
| `github-token` | merge | required: a token with `contents: write` and `pull-requests: write`, the second for the comment on a refusal. The token of the job, or of a GitHub App that may bypass no rule; never that of an administrator |
| `fail-on-blocked` | plan, apply, land, status, reconcile, export | default: `false` for plan, `true` otherwise |

**An input that the command does not use.** The table says which command
uses which input, and the action has the same as a list, `action/inputs.txt`.
An input that is given to a command that does not use it, such as `digest` to
plan or `wait` to land, does nothing. The action says so with a warning, as an
annotation of the run and as a line of the log:

```
tfbraid: warning: the command plan does not use the input digest
```

It names the input and the command, never what the input has. Given is what
is not empty and differs from the default: `auto-approve: "false"` is no more
than leaving it out, and so is an expression that comes out empty. Take the
input out of the step, because a later version refuses it and the step then
fails. The inputs of `isolate` and `accept-loss` are refused already, with any
command that they are not for.

Outputs: `result`, `exit-code`, `digest` (for an approval by a comment, the one that
was approved), `commit` (for plan and apply, the
commit that was planned: with `digest`, what an approval names; for approval,
the commit that was approved), `transaction`, `report` (path of the JSON),
`comment-file`, `approvable` (for a comment with `environment` or
`approval-comment`: whether there is something to approve), `merge-method` (for a
comment that says that the run merges: how), `committed` (for a comment about an
apply: whether the change is applied), `approver` (for approval: the login of who
approved), and for merge `merged`, `merge-commit`, and, after a refusal, `refusal`.

**What a job is given.** Code of the pull request runs in every job that
plans or applies it: its providers, its `external` programs, its modules, and
with OpenTofu the program of an `encryption` block with an `external` key
provider, which `tofu init` in a checkout already starts (tfbraid refuses such
a block, but the `init` before it is a step of your own). It
runs as the user of the job, so it can read what the processes of the job
were started with, write to `$GITHUB_ENV` and `$GITHUB_PATH`, and leave a
process behind for a later step. Whatever such a job holds, that code can
take, however carefully it is passed on. So the examples give the job that
runs tfbraid as little as they can: read-only cloud credentials for a plan,
no token for the action, and `contents: read`. The comment is written by a
workflow of its own, which is given the token and runs nothing of the pull
request. What a workflow file itself can be trusted with is under
[whom a workflow can trust](#whom-a-workflow-can-trust).

The one use that the action makes of the token of the job (`github.token`)
by itself is to read the attestation of a release, when it installs tfbraid:
that step runs before any code of the pull request does, and leaves nothing
behind. A variable that your job sets itself, such as `GITHUB_TOKEN` for a
provider, stays as you set it, and the code of the pull request can read it.

**`command: comment`** posts the two files of another job on the pull
request, and replaces the comment of the previous run. It needs neither
tfbraid nor an engine and installs nothing. It reads both files as text, up
to a bound, follows no link to them, and runs nothing of them. Before it
posts, it checks that the report is one of
tfbraid for the command you name with `about`, and that the commit in it
(`head_sha`) is exactly the one you pass as `head`; if not, it posts nothing,
fails, and its log names both commits. A report that names no commit, as one
of a command that ended with an error before it had one, is posted with a
note that says so. The outputs `digest` and `commit` are set only from a
report that names the commit of the workflow, and the output `report` is a
copy of the report as the command read it, written by this job: read that
one in later steps, not the file that was downloaded, which can say
something else to another reader. The step succeeds when it has
posted, whatever the result in the report is: a blocked apply fails the job
that ran it, not this one.

It replaces only a comment that its own token wrote (`comment-author`). The
marker that a comment of tfbraid begins with is no secret, and a comment of
someone else that begins with it is left alone: otherwise the paragraph of
the workflow would stand in a comment that its author can edit.

The comment begins with a paragraph that this job writes and the files cannot
change: which commit the workflow ran the command for, that everything below
the line comes from a job that ran the code of that commit, and what to read
before approving. A line follows it, and then the file. So the first
paragraph, up to the line, is what the workflow says; what stands below can
have been written by the code of the pull request, whatever it looks like,
a second such paragraph included.

**`command: approval`** is for a job that names an environment with required
reviewers and applies, in a run on `workflow_run` that answers a plan. It is
the first step of that job, before anything is checked out or a cloud role is
taken, and it asks GitHub what was recorded. It succeeds only if all of this
is certain:

- the run answers a plan of a pull request of this repository, for the commit
  `head`, and is the first attempt: to try again, plan again;
- a user approved this run for `environment`, and GitHub has no other kind of
  entry for that environment. A rejection, an administrator who skipped the
  wait, an entry that is `pending`, or one of an app refuses the run, also beside a valid approval: plan again, which makes
  a new run to approve. What was said about another environment does not
  matter;
- that user neither started the plan, nor started it again, nor opened the
  pull request, and none of these three was `github-actions[bot]`, the token
  of a job, since nobody can tell which person is behind that. Other apps, such
  as Dependabot, may have started the plan. `self-approval: "true"` switches
  this off, for a repository where one person works alone;
- the pull request is among those that GitHub names for the plan, is open, is for the branch `base`, and has `head` as its
  last commit;
- that user never pushed to the branch of the pull request, as far as GitHub's
  list of the activity of that branch goes, and the list is whole. A push, a push
  by force, a merge into the branch, and its creation all count, whether or not
  the commit is still in it, and so does "Update branch", which merges the base
  branch. `self-approval: "true"` switches this off as well, and then the list is
  not asked for.

**If the approver pushed, someone else approves**, who never pushed to that
branch. For a reviewer that means: ask for a change, and do not push it, nor
press "Update branch". The list counts by the name of the branch, so pushes to an
earlier branch of the same name count, too. It is refused, with a message of its own, if
GitHub does not give the list (the token needs `contents: read`), if it is empty or
does not have the approved commit, if an entry has no actor, if a part is missing
between the creation of the branch and that commit, and if it has more than
1000 entries. Where the message says so, a pull request from a new branch helps.

**What the comparison of people is worth.** It stops a mistake, and the plain
case of someone who approves their own change, also with a commit under those of
someone else. It does not hold back a reviewer who may also push and wants to get
round it. Who pushed is known for this branch alone: not who pushed the same
commits to another branch before, from which this one was made or which was merged
into it, or which had another name then (GitHub closes a pull request whose branch is
renamed, and a new one has to be opened). And a push by an app, or by a workflow with
the token of its job, is counted to the app, and nobody can tell who made it push.
Whoever has to be
held back is not made a reviewer, or is not given write access. And **a token
that acts for a reviewer can approve as that reviewer**: GitHub records the
person, and nothing tells the two apart. So give such a token to no agent and to
no job.

Otherwise, and also if GitHub gives no answer, or one that it cannot read, it
fails with exit code 1 and gives no output, and the steps after it do not
run: do not give it `continue-on-error`, and no later step an `if` with
`always()`. It installs nothing.

In a run on `issue_comment` the same command asks something else: whether the
comment that started the run is an approval, which is exactly
`tfbraid apply <commit> <digest>`, by somebody on the list
`.tfbraid/approvers.json` of the default branch. It takes `base`, `plan-workflow`
(the file name of the workflow that plans), `self-approval`, and `github-token`, and
refuses `environment` and `pr`, which it does not use. `head`, `digest`, and `actor`
(`human:` and the approver) are what an earlier job of the run found, all three or
none, and have to be the same again. Its outputs are `approver`, `commit`, and
`digest`. It needs `unzip`, as the runners of GitHub have it. The workflow is under
[Approve with a comment](#approve-with-a-comment).

In a run on another event, such as `workflow_dispatch`, it refuses. The workflow under
[Comment and apply](#comment-and-apply) uses it after a review, and
[ADR 0009](adr/0009-approval-on-github.md) has the reasons.

**`command: merge`** merges the pull request whose change was applied, at that
very commit or not at all, by the rules of the branch. It installs nothing,
checks nothing out, and is for a job of its own, because the job that applies
runs code of the pull request and must not hold a token that may merge. The
workflow is under
[merge and land in the same run](#merge-and-land-in-the-same-run).

`command: export` gives the numbers of [Measuring](#measuring) for the last 28
days: the JSON as `report`, and the three rates as a table in the summary of the
run. It writes no comment. A place for it is after `reconcile` in the scheduled
workflow below, followed by an upload of the file if you want to keep it.

Files that git ignores and the plan needs, for plan and apply alike:

```yaml
- uses: yusukensanta/tfbraid@<full commit SHA>
  with:
    command: plan
    inputs: |
      terraform.tfvars
      build
```

#### A plan that is kept apart

[Running the engine apart](#running-the-engine-apart) says what `-isolate` does, and
what it does not. With the action it is the input `isolate`, for `plan`, on a runner
with Linux:

```yaml
steps:
  - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
    with:            # the base, not the change; with the history of all branches
      ref: ${{ github.event.pull_request.base.ref }}
      fetch-depth: 0
      persist-credentials: false
  # ... read-only credentials, setup-terraform ...
  - run: terraform init
  # Ubuntu 24.04 and ubuntu-latest (26.04) need this line. The action does not run it for you.
  - run: sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
  - id: plan
    uses: yusukensanta/tfbraid@<full commit SHA>
    with:
      command: plan
      isolate: "true"
      # Only if a provider needs them. The code of the change can then read them.
      isolate-env: |
        DATADOG_HOST
      isolate-file: |
        /opt/hostedtoolcache/Python
```

- **It isolates or it fails.** On macOS, and on a machine that does not allow it, the
  step fails with exit code 1 and nothing is planned, whatever `fail-on-blocked` says.
- With another command than `plan`, each of the four inputs is an error before
  anything is installed. So is a value of `isolate` that is neither `true` nor
  `false`, such as an empty one from a variable that is not set.
- The checkout is the base, so that the `init` of the job runs nothing of the change. The
  action takes the change from the pull request of the event, and tfbraid reads it from git.
- A version of the action without these inputs, v0.4.1 and older, plans **without**
  isolation, and GitHub only warns of an unexpected input. Look at the log once: with
  isolation it has a line that begins with `tfbraid: -isolate: the engine is not given`.

Credentials for the engine alone are the input `isolate-credentials`:
[other credentials for the engine](#other-credentials-for-the-engine) has the example.

#### A loss that a person accepts

A plan that stops with `STATE_DRIFT` says that a resource was not found, and that it may
be where its provider looked before. Look there first:
[a resource that is not found](#a-resource-that-is-not-found) says how. To go on all the
same, name the address in `accept-loss`, for the plan and again for the apply. An apply
that lacks one of them stops with `STATE_DRIFT` again. One that names more than the
approved plan did applies nothing either: the digest is another one (`PLAN_CHANGED`), or
there is nothing to accept at that address, which is an error.

It is the word of a person about one change, so let a person type it into a run that is
started by hand. In the workflow under [apply by hand](#apply-by-hand) that is one more
input, passed on as it is:

```yaml
on:
  workflow_dispatch:
    inputs:
      # ... pr, commit, digest ...
      accept-loss: { description: "Address of a resource whose loss you accept, as STATE_DRIFT names it" }
# ... and in the step of the apply:
    with:
      command: apply
      # ...
      accept-loss: ${{ inputs.accept-loss }}
```

Make the plan with the same address: on your machine with `-accept-loss`, or in a workflow
of the default branch that is started by hand as well. **Never fill this input from
a report, a comment, or an output of the plan**: the code of the change can write what
stands there, and would accept the loss itself. The action takes it from nowhere else.
The workflow [comment and apply](#comment-and-apply) has no place for it: apply
such a change by hand, but not with a workflow beside
[an approval by a comment](#approve-with-a-comment): see the warning there.

The action refuses to run on `pull_request_target`: a plan runs code that the
pull request chooses, and that event would give it your secrets.

These workflows are examples to adapt. The plan, and the comment with the
approval and the apply, ran on GitHub in
[the trial of this repository](../e2e/approval/README.md), and with the merge and
the landing after it in [another](../e2e/merge/README.md). A landing on a push and an
[apply by hand](#apply-by-hand) ran in [a third](../e2e/land/README.md), the landing without
its environment. An [approval by a comment](#approve-with-a-comment) ran in
[a fourth](../e2e/approval-comment/README.md). All were without a cloud and with OpenTofu. **These were written and not run on GitHub:**
[land](#land) by hand,
[reconcile](#reconcile),
[one job with a token](#one-job-with-a-token), and the examples for `isolate`,
`isolate-credentials`, and `accept-loss`.
[docs/validation](validation/2026-12-assumptions.md#the-example-workflows-on-github)
has the runs, and what each assumption about GitHub rests on. The action itself is tested before every release with a local
coordinator, for plan, apply, land, status, a reconcile that finds nothing,
export, a comment that is posted to a stand-in, a plan with `isolate` on Linux, and
its refusal on macOS. Every action in them is
pinned to a commit, with its version beside it: do the same in yours, and for
this action too.

### Whom a workflow can trust

Three facts about GitHub decide how the workflows are cut. Check each for
your organization where it depends on a setting.

- **A workflow of a pull request is the file as the pull request has it.**
  On `pull_request`, for a branch of the same repository, GitHub runs the
  workflow file of the pull request (as its documentation has it, that of the
  commit that would merge it into the base), with the permissions that this file
  asks for, within what the settings of the repository and the organization
  allow. So the author of a pull request can rewrite every job that runs
  on `pull_request`. Nothing that such a run does or says is trusted, and
  nothing that it can reach may be worth more than reading.
- **Anyone who may push a branch can run workflows of their own.** With the
  token of the repository they can post comments that look like those of
  tfbraid, and start `workflow_dispatch` workflows from their branch, with
  the file of that branch. What they cannot do, if you set it up so: use an
  environment that only the default branch may use, or change the default
  branch without a review.
- **A cloud role is taken by whatever run presents the subject that the role
  trusts.** The job proves who it is with a token of GitHub (OpenID Connect),
  whose `sub` claim says what kind of run it is: for a run on `pull_request`
  it names the event and not a file or an author, for a job with an
  `environment` it names the environment. A role that trusts the subject of
  pull requests can be taken by any workflow of any pull request, an edited
  one included.

A fourth holds for runners that you keep yourself: **a job that ran code of
a pull request leaves a runner that cannot be trusted afterwards.** The
examples use runners of GitHub, which are new for every job. On runners of
your own that are kept between jobs, the plan must not share a runner, or a
group of runners, with the jobs that comment, apply, or land: a process or a
file that the plan left behind would be in their job.

What follows from them:

| Workflow | Runs the file of | Runs code of the change | May hold |
|---|---|---|---|
| plan, on `pull_request` | the pull request | yes | `contents: read`, and a role that can only read |
| comment, on `workflow_run` of the plan | the default branch | no | `pull-requests: write` |
| apply, in the same run after an approval | the default branch | yes, the approved commit | a role that can write, through the environment |
| merge, in the same run after the apply | the default branch | no | `contents: write` and `pull-requests: write`, and no cloud role |
| apply after a comment, on `issue_comment` | the default branch | yes, in its second job, the approved commit | the first job: `read`; the second: a role that can write, through the environment |
| apply by hand, on `workflow_dispatch` | the default branch, because its environment admits no other | yes, the approved commit | a role that can write, through the environment |
| land and reconcile, on a push to the default branch or a schedule | the default branch | what is merged | a role that can write, through an environment |

The settings that carry this, outside of any file of the repository:

- **The trust policy of each role.** A role that can write the state, the
  coordinator, or resources trusts exactly one subject, that of an
  environment, with an exact match: never the subject of pull requests, and
  never a pattern over branches, which a new branch can satisfy. Only a role
  that can read, and nothing stronger, may trust the subject of pull
  requests. The subject has more than one form, so do not write it from
  memory: [see what yours is](#the-subject-of-your-token) and put exactly that
  into the policy.
- **The environments**, which the examples call `tfbraid-apply` and `tfbraid-base`.
  One for applies, with required reviewers and with
  the default branch as the only branch that may deploy to it: the reviewers
  are who approves an apply, and the branch rule is what keeps a workflow
  file of another branch away from the role. The other for landing and
  reconciling, with the same branch rule and without reviewers. Make both
  before the first run, and look at their rules: see below.
- **The protection of the default branch**: changes only through a reviewed
  pull request, for everyone. The workflow files and the code that the
  rows from the second on run are whatever that branch has.

**Without these settings nobody is asked.** Three things of GitHub to know, as
its documentation has them in December 2026:

- *An environment that nobody made is made by GitHub*, when a workflow first
  names it, and it has no rules. The job starts at once, from any branch, and
  its token has the subject that the role trusts. So a missing environment, or
  a name that is written in another way in the workflow, is no error that you
  would see.
- *An administrator can skip the rules*, and start a job that waits, unless
  "Allow administrators to bypass configured protection rules" is off. It is on
  unless somebody switched it off, and the API that makes an environment has no
  parameter for it: switch it off on the page of the environment, in the
  settings of the repository.
- *Not every plan of GitHub has every rule.* A public repository has them all.
  In a private one, the rule for branches needs GitHub Pro, Team, or
  Enterprise, and required reviewers need Enterprise. On the Free plan a
  private repository has no environments, and one that was public and becomes
  private has its rules ignored.

After a review, that is in a run on `workflow_run`, `command: approval` as the first
step of the job that applies refuses in all three cases, since nobody approved the
run. **An approval by [a comment](#approve-with-a-comment) notices none of the
three.** There the environment asks nobody: it only keeps other branches away from
the role, and if it does not, everything works and nothing says so. A workflow without that step has no
such guard, and [apply by hand](#apply-by-hand) is one: there the job runs, with
the role. Switch the bypass off with either. GitHub then does not start the job
at all, and nothing depends on a step of a workflow. An administrator can switch
it on again.

Without required reviewers, GitHub asks nobody. A workflow can ask for
[a comment](#approve-with-a-comment) of somebody on a list, if the repository has
the rule for branches. Else whoever may write to the repository may apply:
they start the workflow, and it runs. The digest still binds what is applied
to one plan of one commit, but nobody else has said yes to it. If your
repository cannot have reviewers, treat it that way. Give write access only to
people who may apply, let the others work from a fork, keep the rule for
branches where your plan has it, and protect the default branch, so that at
least the workflow is one that was reviewed. Without the rule for branches,
the workflow file of any branch reaches the role: then start applies outside
of GitHub Actions, with credentials that only those people have.

**What decides an apply is the environment and the trust of the role, not a
comment.** The comment and its first paragraph are sound against the code of
a change and against pull requests from forks. They are not sound against
someone who can change workflow files or push branches: such a person can
post a comment of their own under the same account, with any paragraph.
Whoever may write to the repository can also edit the comment of the workflow.
Whoever approves a deployment to the environment looks at the commit and the
digest in the summary of the run, and at the commit itself.

#### The subject of your token

GitHub's documentation, as of December 2026, has two forms of the default subject. For
a job with an environment they are:

| Form | Which repositories |
|---|---|
| `repo:<owner>@<owner ID>/<repository>@<repository ID>:environment:<name>` | those made, renamed, or transferred after 15 July 2026, and older ones that opted in |
| `repo:<owner>/<repository>:environment:<name>` | the others, and GitHub Enterprise Server |

Opting in is a setting for OpenID Connect of the repository or the organization. The
same settings can put other claims into the subject. So one name can give another
subject tomorrow: after a rename, a transfer, or a change of these settings, look
again. One observation: this repository was made in December 2026, and got the first
form, with an environment in [its trial](../e2e/trial/README.md) and on `pull_request`.
There the end is `:pull_request` in the place of `:environment:<name>`.

Before you write a policy, let a job print the subject. It has to be a job like the one
that takes the role: on the same event, and with the same `environment`, or without
one if that job has none. This is for the role of the applies; for the role of the plan,
put the step into a job on `pull_request` without an environment. An environment with
reviewers asks them first, as always:

```yaml
name: subject of the token
on: workflow_dispatch
permissions: {}
jobs:
  subject:
    runs-on: ubuntu-latest
    environment: tfbraid-apply
    permissions:
      id-token: write
    steps:
      # It prints three claims and never the token. No cloud knows this audience.
      - shell: bash # with pipefail
        run: |
          curl -sSf -H "Authorization: bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" \
            "$ACTIONS_ID_TOKEN_REQUEST_URL&audience=nobody.invalid" |
            jq '.value | split(".")[1] | gsub("-"; "+") | gsub("_"; "/") | @base64d | fromjson | {sub, aud, iss}'
```

A policy with a subject that does not match does no harm: the cloud refuses the role, and
the job fails. The remedy is the subject that was printed, whole and compared for
equality. A wildcard, or a condition that compares a part, is none: it also lets in what
you did not mean.

### Plan

On every push to a pull request, and when a draft becomes ready. This file runs as the pull request has it,
and it runs the code of the pull request: everything that it produces is
untrusted, and it is given nothing but the right to read. The examples below look for it as
`.github/workflows/tfbraid-plan.yml` and by its `name`: with another name of the file, change
`plan-workflow` in them.

```yaml
name: tfbraid plan
on:
  pull_request:
    # Those that GitHub takes without this line, and a draft that becomes ready:
    # a draft is not offered for approval, and without a new plan it never is.
    types: [opened, synchronize, reopened, ready_for_review]
permissions: {}
jobs:
  plan:
    runs-on: ubuntu-latest
    permissions:
      contents: read
      id-token: write      # only for a role that can read, and nothing stronger
    env:
      TFBRAID_COORDINATOR: s3://my-bucket/tfbraid/v1/prod
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with: { fetch-depth: 0, persist-credentials: false }
      # ... read-only credentials, setup-terraform ...
      - run: terraform init
      - id: plan
        uses: yusukensanta/tfbraid@<full commit SHA>
        with: { command: plan }
      - if: ${{ !cancelled() }}
        uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9 # v7.0.2
        with:
          name: tfbraid-plan
          retention-days: 7
          path: |
            ${{ steps.plan.outputs.report }}
            ${{ steps.plan.outputs.comment-file }}
```

The action is given no token, so it posts nothing: it writes
`tfbraid-plan-report.json` and `tfbraid-plan-comment.md`, which the job
uploads. They hold names of the change (addresses, files, the pull request,
who ran it, IDs of objects of the types that the rules of the policy name) and
no other attribute, and whoever can
read the runs of the repository can download the artifact. `retention-days`
is how long GitHub keeps it: seven days are enough for the comment, and
longer keeps a copy of what the comment said for that time (see
[finding out what happened](#finding-out-what-happened)).

With `persist-credentials: false` the checkout leaves no token in the clone.
On a private repository the action then cannot fetch the base branch: it
prints a warning and goes on, and tfbraid answers `STALE_BASE` if the base is
behind; run the job again. Files in Git LFS cannot be fetched either, and the
plan of a repository that has some ends with an error: leave the line out, or
name them in `lfs: leave` if Terraform never needs them. (`lfs: true` of the
checkout is not enough: a plan also needs the files as the base branch has
them.) Without that line the token of the checkout stays
in the clone, where the code of the pull request can read it; with
`contents: read` it can read the repository and no more.

For a pull request from a fork, GitHub gives the run a token that can only
read and none of the secrets of the repository. Whether such a run can get
credentials for a cloud role at all depends on GitHub and on your settings:
check it before you count on plans of forks, and on their being harmless.

The role of this job reads the state and the coordinator, and whoever can
open a pull request in the repository can have this workflow, edited or
not, read both: the state with whatever secrets it holds, and the key of
the digests in the coordinator. That is what planning the code of a pull
request with credentials means. Give the role nothing beyond those reads,
and keep the right to push branches to people who may see the state.

### Comment and apply

A second file, which GitHub runs from the default branch when a run of the
plan has ended. Its first job posts what the plan made, under a paragraph of
its own. Its second job waits for the reviewers of an environment, and applies
what they approve: that commit, with that digest. **An apply runs the approved
code with credentials that can change your resources.** Whoever approves,
approves the commit: everything in it that runs when it is planned or applied,
not only the changes that the plan lists.

This needs an environment with required reviewers, which a private repository
has with GitHub Enterprise only. Without them the apply is refused:
[approve with a comment](#approve-with-a-comment) then, which needs GitHub Pro or
Team. Or leave the jobs `apply` and `applied` and the line `environment` of the
step `comment` out, and [apply by hand](#apply-by-hand).

```yaml
name: tfbraid comment and apply
on:
  workflow_run:
    workflows: [tfbraid plan]
    types: [completed]
permissions: {}
jobs:
  comment:
    if: github.event.workflow_run.event == 'pull_request'
    runs-on: ubuntu-latest
    permissions:
      actions: read # to download the artifact of the other run
      pull-requests: write
    outputs:
      number: ${{ steps.pr.outputs.number }}
      commit: ${{ steps.comment.outputs.commit }}
      digest: ${{ steps.comment.outputs.digest }}
      approvable: ${{ steps.comment.outputs.approvable }}
    steps:
      # The pull request, where GitHub names it, and only if its last commit
      # is the one that was planned. A draft is commented and not offered.
      - id: pr
        env:
          GH_TOKEN: ${{ github.token }}
          NUMBER: ${{ github.event.workflow_run.pull_requests[0].number }}
          HEAD: ${{ github.event.workflow_run.head_sha }}
        run: |
          if ! [[ $NUMBER =~ ^[0-9]+$ ]]; then
            echo "the run names no pull request of this repository: nothing is posted"
            exit 0
          fi
          now=$(gh api "repos/$GITHUB_REPOSITORY/pulls/$NUMBER" --jq '"\(.head.sha) \(.draft)"')
          if [ "${now% *}" != "$HEAD" ]; then
            echo "pull request $NUMBER has another last commit than the run: nothing is posted"
            exit 0
          fi
          echo "number=$NUMBER" >> "$GITHUB_OUTPUT"
          if [ "${now##* }" = false ]; then echo "environment=tfbraid-apply" >> "$GITHUB_OUTPUT"; fi
      # Into a new directory of the runner, never into a checkout.
      - if: steps.pr.outputs.number != ''
        uses: actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333 # v8.0.2
        with:
          name: tfbraid-plan
          run-id: ${{ github.event.workflow_run.id }}
          github-token: ${{ github.token }}
          path: ${{ runner.temp }}/tfbraid-plan
      - id: comment
        if: steps.pr.outputs.number != ''
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: comment
          about: plan
          report-file: ${{ runner.temp }}/tfbraid-plan/tfbraid-plan-report.json
          comment-file: ${{ runner.temp }}/tfbraid-plan/tfbraid-plan-comment.md
          head: ${{ github.event.workflow_run.head_sha }}
          pr: ${{ github.repository }}#${{ steps.pr.outputs.number }}
          environment: ${{ steps.pr.outputs.environment }}
          github-token: ${{ github.token }}

  apply:
    needs: comment
    if: needs.comment.outputs.approvable == 'true'
    runs-on: ubuntu-latest
    # Required reviewers, and the default branch as the only one that may
    # deploy. The role of the apply trusts this environment alone.
    environment: tfbraid-apply
    permissions:
      actions: read # for the approvals of this run
      contents: read # for who pushed to the branch, and the checkout
      id-token: write
      pull-requests: read
    outputs:
      reported: ${{ steps.apply.outputs.report != '' }}
    env:
      TFBRAID_COORDINATOR: s3://my-bucket/tfbraid/v1/prod
    steps:
      # First, before anything of the pull request is here. If it refuses, no
      # later step runs.
      - id: approval
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: approval
          environment: tfbraid-apply
          head: ${{ needs.comment.outputs.commit }}
          pr: ${{ github.repository }}#${{ needs.comment.outputs.number }}
          base: main
          github-token: ${{ github.token }}
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with: { fetch-depth: 0, ref: "${{ steps.approval.outputs.commit }}" }
      # ... credentials that may change resources, setup-terraform ...
      - run: terraform init
      - id: apply
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: apply
          base: origin/main
          pr: ${{ github.repository }}#${{ needs.comment.outputs.number }}
          head: ${{ steps.approval.outputs.commit }}
          digest: ${{ needs.comment.outputs.digest }}
          actor: human:${{ steps.approval.outputs.approver }}
          wait: 15m
      - if: ${{ !cancelled() && steps.apply.outputs.report != '' }}
        uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9 # v7.0.2
        with:
          name: tfbraid-apply
          retention-days: 30
          path: |
            ${{ steps.apply.outputs.report }}
            ${{ steps.apply.outputs.comment-file }}

  applied:
    needs: [comment, apply]
    if: ${{ !cancelled() && needs.apply.outputs.reported == 'true' }}
    runs-on: ubuntu-latest
    permissions:
      pull-requests: write
    steps:
      # No checkout: this job runs nothing of the pull request.
      - uses: actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333 # v8.0.2
        with:
          name: tfbraid-apply
          path: ${{ runner.temp }}/tfbraid-apply
      - uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: comment
          about: apply
          report-file: ${{ runner.temp }}/tfbraid-apply/tfbraid-apply-report.json
          comment-file: ${{ runner.temp }}/tfbraid-apply/tfbraid-apply-comment.md
          head: ${{ needs.comment.outputs.commit }}
          pr: ${{ github.repository }}#${{ needs.comment.outputs.number }}
          github-token: ${{ github.token }}
```

**What the reviewer does.** The comment on the pull request names the commit and
links to the run that waits. The page of the run has the same text in its
summary, which nobody can edit, as a comment can be. Read it, and read the
commit. Then, in the browser: "Review deployments", choose the environment,
"Approve and deploy". Nothing is copied or typed. The result comes as a comment.

**What is applied** is the commit and the digest that the run had before anyone
was asked. The commit comes from the event of the run, which GitHub fills in, and
the digest from the report of the plan, if that names the same commit. If the
state has changed so that the commit plans to something else, the apply ends
with `PLAN_CHANGED`.

**What is refused**, before anything is checked out: a run that nobody approved, or
that somebody rejected, or that an administrator started without an approval; the
approval of who started the plan, opened the pull
request, or ever pushed to its branch, "Update branch" included (someone else
approves then); a commit that is not the last one of the pull request any more. The
page of the run says which it was. See `command: approval` under
[GitHub Actions](#github-actions). To try again after any of these, or after an
apply that failed or was blocked, run the plan again: that makes a new run to
approve. Running the old one again is refused.

Every push to a pull request makes a run that waits, for up to 30 days. The
comment links to the newest one. An old one does no harm: approved, it is
refused. A draft is commented and not offered.

Where one person works alone, add `self-approval: "true"` to the step
`approval`.

The run of the plan that is answered can be any run of
a workflow with that name, an edited one included: that changes nothing,
because nothing of it is trusted. If the plan ended before tfbraid wrote its
files, there is no artifact, and the first job fails with nothing to post.

For a pull request from a fork GitHub does not name the pull request in this
event, and the file does nothing. To comment there, the pull request has to
be found through the API by the commit, in this same job; the name of the
branch of a fork is text that its author chose, so it must not become part
of a command. This example leaves forks out: after reading the commit, someone
who may write can push it to a branch of the repository and open a pull request
of that.

GitHub lists in this event the open pull requests whose head is the commit or
the branch of the run, not only the one that started it. The job takes the
first and checks that its head is the commit. Two pull requests on one commit
against different base branches can so get the plan of the other under the
first paragraph: the paragraph names the commit truly, and the plan below it
is of another base. Give such pull requests a commit of their own.

Do not put all applies into one `concurrency` group: that would run them one
after the other again, which is what tfbraid is there to avoid.

Apply before the merge, and do not merge while the apply of the pull request
runs or waits. tfbraid compares the pull request with the base branch, and the
action fetches that branch first. A pull request that is merged already is in
its base, and nothing of it is left to apply. If a transaction of the pull
request applied it, or the state has what the base branch says all the same,
the job ends with success and says so in its log (with a `digest` and no
transaction that applied it, it is told that the plan changed, as for any plan
that is not the approved one). If the state lacks it, the
apply fails with exit code 3 and `MERGED_NOT_APPLIED`, with `auto-approve`
and with a `digest` alike, and a plan carries the same finding as a note: the
change is merged and in no resource. `reconcile` then reports it as a
difference of the configuration, and `reconcile` with `apply-base` applies
it. See
[a pull request that was merged before it was applied](#a-pull-request-that-was-merged-before-it-was-applied).

### Merge and land in the same run

After the apply, a person merges, and the workflow [Land](#land) runs on the
push. If you want the approval to lead all the way, add this to the workflow
above:

1. to the step `comment` of the job `comment`, the line `merge-method: merge`, or
   `squash` or `rebase`, whichever your repository allows. The paragraph that
   the reviewer reads then says that an approval also merges and lands;
2. to the outputs of the job `comment`,
   `merge-method: ${{ steps.comment.outputs.merge-method }}`. This is the only
   place that the merge takes the method from, and it is empty if the comment did
   not say that the run merges;
3. to the job `applied`, an `id: applied` for the step that comments, and
   `outputs: { committed: "${{ steps.applied.outputs.committed }}" }`;
4. these two jobs:

```yaml
# Added to "tfbraid comment and apply"
jobs:
  merge:
    needs: [comment, applied]
    # Only what the report of the apply says is applied, and only if the
    # reviewers were told that the run merges.
    if: needs.applied.outputs.committed == 'true' && needs.comment.outputs.merge-method != ''
    runs-on: ubuntu-latest
    timeout-minutes: 15 # the command ends by itself before that
    permissions:
      contents: write # to merge
      pull-requests: write # to say it on the pull request if it cannot
    outputs:
      merged: ${{ steps.merge.outputs.merged }}
    steps:
      # The only step. This job has the strongest token of the workflow: no
      # checkout, no artifact, and nothing that is installed.
      - id: merge
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: merge
          head: ${{ needs.comment.outputs.commit }}
          pr: ${{ github.repository }}#${{ needs.comment.outputs.number }}
          base: main
          merge-method: ${{ needs.comment.outputs.merge-method }}
          github-token: ${{ github.token }}

  # A merge with the token of a job starts no workflow, so the workflow "Land"
  # does not run for it. This is its job, in the same environment.
  land:
    needs: [comment, merge]
    if: needs.merge.outputs.merged == 'true'
    runs-on: ubuntu-latest
    # No reviewers; the default branch as the only one that may deploy.
    environment: tfbraid-base
    permissions:
      contents: read
      id-token: write
    env:
      TFBRAID_COORDINATOR: s3://my-bucket/tfbraid/v1/prod
    steps:
      # The base branch as it is now, and not the commit of the merge: another
      # change can have landed since, and its outputs must not go back.
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with: { fetch-depth: 0, ref: main } # with files in Git LFS, also lfs: true
      # ... credentials, setup-terraform ...
      - run: terraform init
      - uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: land
          pr: ${{ github.repository }}#${{ needs.comment.outputs.number }}
```

This ran on GitHub in [a trial](../e2e/merge/README.md) with each of the three
methods, without a cloud, and without an environment for the job `land`. Keep the
workflow "Land" beside it, for what a person merges.

**What to know before you add it**

- *An approval of the environment then brings the commit into the base branch.*
  The merge asks for no more than the rules of that branch do: if they ask for a
  review or a check, it is needed; if they ask for nothing, nobody else is
  asked. Protect the branch.
- *Files that decide about later runs are left to a person.* The approval is asked
  about resources, and the plan does not list such files: anything in `.github/`,
  which says what GitHub Actions runs; a `CODEOWNERS` file, which says who has to
  review; and `.tfbraid/`, which says what tfbraid checks by. If the pull request
  adds, changes, removes, or renames one, the run applies it and does not merge it.
  The comment of the plan says so beforehand, in place of the sentence that the
  approval also merges, and names the kind and no file. The jobs `merge` and
  `land` are then skipped. GitHub itself would merge it: in the trial the token of
  the job merged a new file in `.github/workflows`.

  This covers those names and nothing more. A script elsewhere in the repository
  that a workflow runs, or an action in another directory, is merged like any
  file. The better protection is a rule of the branch: a `CODEOWNERS` file, on the
  base branch, that names the owners of `/.github/`, `/.tfbraid/`, and whatever
  else your workflows run, and "Require review from Code Owners". It holds for
  merges by hand as well. In a private repository it needs GitHub Pro, Team, or
  Enterprise.
- *Nothing else starts.* Workflows of yours that run on a push to the base
  branch do not run for a merge with the token of a job. If you need them, give
  `command: merge` the token of a GitHub App that may write contents and pull
  requests and is on no bypass list, in this job alone, and name the app as
  `comment-author: <name of the app>[bot]`, or a refusal is never brought up to
  date after the merge. The workflow "Land" then
  runs as well: leave the job `land` out, or let both run, since a second
  landing changes nothing.
- *"Require branches to be up to date before merging" does not go together with
  this.* As soon as another pull request is merged, the applied commit is behind,
  and bringing it up to date makes a new commit that needs an apply of its own.
  This is so for a merge by hand as well.
- *One pull request, one apply.* If a pull request changes several root modules
  and each has an apply, the first one that succeeds would merge the pull request
  before the others are applied. Leave it out there.
- GitHub Enterprise Server does not have the call that merges by the rules
  only. There the command refuses, and a person merges.

**If it does not merge,** the job fails, and a comment on the pull request says
first how things stand, then why, in one word and in a sentence, and what to do.
The change stays applied, and its transaction COMMITTED and reserved, as after any
apply. When the pull request is merged later and this command sees it, it replaces
that comment. The word is also the output `refusal`:

| Word | Why | What to do |
|---|---|---|
| `rules` | GitHub took the request and did not merge: a rule of the branch is not met, such as a check that is not done or a missing review; or the repository does not allow the method | see what the page of the pull request asks for, and merge by hand |
| `declined` | GitHub did not accept the request, for example for the method, or because there were too many | merge by hand |
| `unavailable` | the token may not merge, or it is an Enterprise Server | merge by hand |
| `behind` | the rules ask for a branch that is up to date | above |
| `conflict` | the text conflicts with the base branch | resolve it, which makes a new commit: [a pull request that changed after its apply](#a-pull-request-that-changed-after-its-apply) |
| `moved` | something was pushed after the approval | the same; do not merge the new commit without its apply |
| `merged-moved` | **it is merged**, with a commit that was pushed after the approval | `tfbraid status`; land the transaction if it is there, and `tfbraid reconcile` shows what is not applied |
| `merged-base` | **it is merged**, into another branch than the one it was applied for | `tfbraid status`; bring the change into the base branch and land, or `tfbraid rollback` |
| `control-files` | the pull request changes files that decide about later runs, in `.github/`, `.tfbraid/`, or a `CODEOWNERS` | let somebody review those files, and merge by hand |
| `queue` | the branch has a merge queue, which this does not use, or the pull request is in it already | add it to the queue by hand, or wait for the queue |
| `draft` | it is a draft | mark it as ready, and merge by hand |
| `closed` | it was closed | open it again and merge, or `tfbraid rollback` |
| `base` | it was pointed at another branch | point it back and merge, or `tfbraid rollback` |
| `stack` | it is one of a stack of pull requests, and the merge could take in others | merge by hand |
| `fork` | it is from another repository | find out what was applied |
| `again` | the run was started again; the change can have been rolled back since | see `tfbraid status`, and merge by hand if the transaction is COMMITTED |
| `unfinished` | GitHub did not say how it ended, or said that it merged and the pull request does not show it | look again in some minutes. If it is merged, run the failed job again |
| `unreadable` | an answer of GitHub is missing or not known; or it did not give the whole list of the files, as with 3000 or more | look at the files, and merge by hand |

**If somebody else asked GitHub to merge a moment before,** the command waits for
that request and makes none of its own. If the pull request is then merged at the
applied commit, the landing follows. Where that request was not as this one would
have been, such as with another method or past a rule, a warning and a comment on
the pull request say in what it differed.

**If the run ends in between.** Merged and not landed, nothing starts a landing by
itself, and the transaction goes on blocking others: `tfbraid status` lists it.
"Re-run failed jobs" on the page of the run is the way. A second attempt never
merges, but it finds the merge that is there, and the landing follows. The
workflow to [land](#land) by hand does it as well. "Re-run all jobs" does not
help: the approval counts for one attempt.

**A job that is skipped says nothing.** If the job `applied` fails, for example
because GitHub did not take its comment, the change can be applied all the same,
and the jobs `merge` and `land` are skipped without a word on the pull request.
That is on purpose: what the workflow could not tell the reviewers, it does not
act on. The page of the run shows `applied` as failed. Look with `tfbraid status`.
If the transaction is COMMITTED, merge by hand, and the workflow [Land](#land)
follows on the push. Running the failed job again posts the comment, and then the
merge refuses with `again`.

### Approve with a comment

**An environment with required reviewers is better, where you can have one**: use
[Comment and apply](#comment-and-apply) in a public repository, and in a private one
with GitHub Enterprise. There GitHub asks, by name, and no script of ours decides.
This way is for a private repository with GitHub Pro or Team.

**Whoever holds a token of an approver is an approver, an agent included.** An
approval is a comment, and any token that may write one on the pull request as that
person can give it: a personal access token, and as far as is known the login of a
command such as `gh`. GitHub does not show the difference. Only what an app writes
for a person is told apart, and refused. So give agents and jobs an account or an
app of their own, never the token of somebody on the list.

**Keep no other workflow that names the environment of the applies and that a person can
start**, such as [Apply by hand](#apply-by-hand) or the one that applies the base branch
in [Reconcile](#reconcile-1). They count on the reviewers of the
environment, which this one does not have: whoever may write to the repository could start
them and apply without anybody on the list. For what cannot go through a comment, such as
`accept-loss`, let somebody run tfbraid with a role of their own.

It needs four things beside the workflows, in this order:

- **The environment, first.** Make `tfbraid-apply` before any workflow names it, with
  the default branch as the only branch that may deploy, by its name, and without
  reviewers. The role of the apply trusts the subject of this environment alone. Look
  at the rule on its page, and compare the name with the one in the workflow, letter by
  letter. **Then try once that a branch is refused**: push a branch with a workflow on
  `push` whose one job names this environment and does nothing but `echo`. GitHub must
  not start the job. If it starts, any branch gets the role, and nothing else tells you
  so: an environment that is missing or has another name is made by GitHub without a
  rule, and everything below works all the same. Delete the branch afterwards.
- **The protection of the default branch.** Whoever can change it can change the
  list, and the workflow that asks.
- **The list**, `.tfbraid/approvers.json` on the default branch. It has people, by
  login and by ID, and no teams:

  ```json
  {"version": 1, "approvers": [{"login": "octocat", "id": 583231}]}
  ```

  `gh api users/octocat --jq .id` prints the ID. Both have to fit: an ID stays with
  a person whose login changes hands, and the login is what those read who review
  the list. After a change of login the person is refused until the list is
  corrected. A list that is missing or empty, or has a field or a form that is not
  this one, refuses everybody. A change of it counts from its merge. An approver
  needs no right to write: one who can only read cannot push what they approve.
- **Owners for both**, in the file `CODEOWNERS`, with their review required: for
  `.tfbraid/` and for `.github/workflows/`.

Not for a private repository on the Free plan. It has neither the rule for the
branches of an environment nor protected branches. Then the workflow of any branch
reaches the role without a comment, and whoever may push can put themselves on the
list. Start applies outside of GitHub Actions there
([whom a workflow can trust](#whom-a-workflow-can-trust)).

The plan stays as it is. In the workflow
[Comment and apply](#comment-and-apply), leave out the jobs `apply` and `applied`,
and put this line in the place of the line `environment` of the step `comment`:

```yaml
          approval-comment: ${{ steps.pr.outputs.environment != '' }}
```

Then the first paragraph ends with the line that approves the plan, if there is
something to approve, and GitHub shows a button that copies it. A third file applies:

```yaml
name: tfbraid apply by comment
on:
  issue_comment:
    types: [created]
permissions: {}
jobs:
  # Anyone who can comment can start this job, so it holds nothing: it reads.
  approval:
    if: >-
      github.event.issue.pull_request &&
      startsWith(github.event.comment.body, 'tfbraid apply ') &&
      contains(github.event.comment.body, ' sha256:')
    runs-on: ubuntu-latest
    permissions:
      actions: read # for the runs of the plan and its artifact
      contents: read # for the list of approvers, and who pushed to the branch
      pull-requests: read
    outputs:
      approver: ${{ steps.approval.outputs.approver }}
      commit: ${{ steps.approval.outputs.commit }}
      digest: ${{ steps.approval.outputs.digest }}
    steps:
      - id: approval
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: approval
          base: main
          plan-workflow: tfbraid-plan.yml
          github-token: ${{ github.token }}

  apply:
    needs: approval
    if: needs.approval.outputs.commit != ''
    runs-on: ubuntu-latest
    # The default branch is the only one that may deploy. The role of the apply
    # trusts this environment alone.
    environment: tfbraid-apply
    permissions:
      actions: read
      contents: read
      id-token: write
      pull-requests: read
    outputs:
      reported: ${{ steps.apply.outputs.report != '' }}
    env:
      TFBRAID_COORDINATOR: s3://my-bucket/tfbraid/v1/prod
    steps:
      # First, before anything of the pull request is here: the same again, and
      # with the same answer. If it refuses, no later step runs.
      - id: approval
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: approval
          base: main
          plan-workflow: tfbraid-plan.yml
          head: ${{ needs.approval.outputs.commit }}
          digest: ${{ needs.approval.outputs.digest }}
          actor: human:${{ needs.approval.outputs.approver }}
          github-token: ${{ github.token }}
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with: { fetch-depth: 0, ref: "${{ steps.approval.outputs.commit }}" }
      # ... credentials that may change resources, setup-terraform ...
      - run: terraform init
      - id: apply
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: apply
          base: origin/main
          pr: ${{ github.repository }}#${{ github.event.issue.number }}
          head: ${{ steps.approval.outputs.commit }}
          digest: ${{ steps.approval.outputs.digest }}
          actor: human:${{ steps.approval.outputs.approver }}
          wait: 15m
      - if: ${{ !cancelled() && steps.apply.outputs.report != '' }}
        uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9 # v7.0.2
        with:
          name: tfbraid-apply
          retention-days: 30
          path: |
            ${{ steps.apply.outputs.report }}
            ${{ steps.apply.outputs.comment-file }}

  applied:
    needs: [approval, apply]
    if: ${{ !cancelled() && needs.apply.outputs.reported == 'true' }}
    runs-on: ubuntu-latest
    permissions:
      pull-requests: write
    steps:
      # No checkout: this job runs nothing of the pull request.
      - uses: actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333 # v8.0.2
        with:
          name: tfbraid-apply
          path: ${{ runner.temp }}/tfbraid-apply
      - uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: comment
          about: apply
          report-file: ${{ runner.temp }}/tfbraid-apply/tfbraid-apply-report.json
          comment-file: ${{ runner.temp }}/tfbraid-apply/tfbraid-apply-comment.md
          head: ${{ needs.approval.outputs.commit }}
          pr: ${{ github.repository }}#${{ github.event.issue.number }}
          github-token: ${{ github.token }}
```

**What the approver does.** Read the plan and the commit. Compare the ID of that
commit with the one in the line: anyone with write access can edit the comment of
the workflow, and the line in it. Copy the line and write it as a new comment, with
nothing else in it. The result comes as a comment.

**What is refused**: a comment of anyone who is not on the list, of a bot, or of an
app; one that was edited or deleted before the check; the approval of who started a
plan of this commit, opened the pull request, or ever pushed to its branch, "Update
branch" included: someone else on the list approves then (`self-approval: "true"` in both
steps `approval` allows it, for one person who works alone); a digest that is not
that of the last plan of the commit; a commit that is not the last one of the pull
request any more; a fork; a run that is started again. A comment that is edited into
the line starts nothing. See `command: approval` under
[GitHub Actions](#github-actions).

A refusal is no answer on the pull request: it is a failed run under "Actions", with
the reason under "Annotations", and GitHub notifies whoever wrote the comment, if
their settings say so. After a refusal write a new comment.

**After an apply that was blocked, waited too long, or failed**, do not run it again:
that is refused. Write the line once more as a new comment. If the answer was
`PLAN_CHANGED`, or a part was applied, the digest is another one: that needs a new
plan, and the line from its comment. **Somebody who is not the approver has to start
that plan**, with a push or by running the workflow of the plan again. Who does either
counts as one who started it and cannot approve it, and so does who marks a draft as
ready.

An ordinary comment makes a run in which every job is skipped. If your organization
restricts which events or people may start workflows, `issue_comment` and every
approver have to be allowed.

**For one root module in each repository.** Every comment starts every such
workflow, and the name of the artifact, `tfbraid-plan`, is fixed.

**This run applies and does not merge.** `merge-method` is refused together with
`approval-comment`, so [merge and land in the same run](#merge-and-land-in-the-same-run)
is for an approval by reviewers only. Merge by hand after the apply, and the workflow
[Land](#land) runs on the push.

What is said above about `concurrency` and about the merge goes for this apply, too.
This workflow ran on GitHub in
[a trial of this repository](../e2e/approval-comment/README.md), without a cloud, in a
public repository, and with one person who approved their own change.
[ADR 0011](adr/0011-approval-by-comment.md) has the reasons, and what is not known.

### Apply by hand

For a repository without required reviewers, and wherever a person is to start
the apply. Started by hand, with the number of the pull
request, and the commit and the digest from the plan comment. If the
environment has reviewers, they approve the run as above, but nothing checks
that somebody did: `command: approval` does not work here, because nothing says
which plan such a run answers.

A workflow that is started by hand can be started from any branch, by anyone
who may write to the repository, and then it is the file of that branch that
runs. So the gate is not this file. It is the environment that the job names:
its reviewers approve each run, and it lets only the default branch deploy,
so that a run from another branch never gets as far as the role. And the
role that can apply trusts the subject of this environment and nothing else.

```yaml
name: tfbraid apply
run-name: apply pull request ${{ inputs.pr }} at ${{ inputs.commit }} with ${{ inputs.digest }}
on:
  workflow_dispatch:
    inputs:
      pr: { description: Number of the pull request, required: true }
      commit: { description: "Commit that was planned and approved, all 40 digits", required: true }
      digest: { description: "Plan digest that was approved, sha256: and 64 digits", required: true }
permissions: {}
# Two applies of one pull request must not overlap. Different pull requests may.
concurrency: tfbraid-apply-${{ inputs.pr }}
jobs:
  # What the reviewer reads before the approval. No environment, no
  # credentials, and no code of the pull request.
  check:
    runs-on: ubuntu-latest
    permissions:
      pull-requests: read
    steps:
      - env:
          GH_TOKEN: ${{ github.token }}
          NUMBER: ${{ inputs.pr }}
          COMMIT: ${{ inputs.commit }}
          DIGEST: ${{ inputs.digest }}
          BASE: main
        run: |
          refuse() { echo "::error::$1"; exit 1; }
          [[ $NUMBER =~ ^[1-9][0-9]*$ ]] || refuse "pr is not the number of a pull request"
          [[ $COMMIT =~ ^([0-9a-f]{40}|[0-9a-f]{64})$ ]] || refuse "commit is not the full ID of a commit"
          [[ $DIGEST =~ ^sha256:[0-9a-f]{64}$ ]] || refuse "digest is not the digest of a plan"
          now=$(gh api "repos/$GITHUB_REPOSITORY/pulls/$NUMBER" \
            --jq '"\(.state) \(.head.repo.id) \(.head.sha) \(.base.ref)"') || refuse "the pull request cannot be read"
          [ "$now" = "open $GITHUB_REPOSITORY_ID $COMMIT $BASE" ] ||
            refuse "the commit is not the last one of an open pull request of this repository for $BASE"
          {
            echo "### To be applied, if you approve"
            echo
            echo "- Pull request: $GITHUB_SERVER_URL/$GITHUB_REPOSITORY/pull/$NUMBER, for \`$BASE\`"
            echo "- Commit: $GITHUB_SERVER_URL/$GITHUB_REPOSITORY/commit/$COMMIT"
            echo "- Plan digest: \`$DIGEST\`"
          } >> "$GITHUB_STEP_SUMMARY"
  apply:
    needs: check
    runs-on: ubuntu-latest
    # Required reviewers, and the default branch as the only one that may
    # deploy. The role of the apply trusts this environment alone.
    environment: tfbraid-apply
    permissions:
      contents: read
      id-token: write
    env:
      TFBRAID_COORDINATOR: s3://my-bucket/tfbraid/v1/prod
    steps:
      # The full ID of a commit, as the first job checked: a name that can move
      # is no approval. tfbraid refuses one as well, later.
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with: { fetch-depth: 0, ref: "${{ inputs.commit }}" }
      # ... credentials that may change resources, setup-terraform ...
      - run: terraform init
      - id: apply
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: apply
          base: origin/main
          pr: ${{ github.repository }}#${{ inputs.pr }}
          head: ${{ inputs.commit }}
          digest: ${{ inputs.digest }}
          wait: 15m
      - if: ${{ !cancelled() }}
        uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9 # v7.0.2
        with:
          name: tfbraid-apply
          retention-days: 30
          path: |
            ${{ steps.apply.outputs.report }}
            ${{ steps.apply.outputs.comment-file }}
  comment:
    needs: apply
    if: ${{ !cancelled() && needs.apply.result != 'skipped' }}
    runs-on: ubuntu-latest
    permissions:
      pull-requests: write
    steps:
      # No checkout: this job runs nothing of the pull request.
      - uses: actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333 # v8.0.2
        with:
          name: tfbraid-apply
          path: ${{ runner.temp }}/tfbraid-apply
      - uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: comment
          about: apply
          report-file: ${{ runner.temp }}/tfbraid-apply/tfbraid-apply-report.json
          comment-file: ${{ runner.temp }}/tfbraid-apply/tfbraid-apply-comment.md
          head: ${{ inputs.commit }}
          pr: ${{ github.repository }}#${{ inputs.pr }}
          github-token: ${{ github.token }}
```

Here the comment is a second job of the same file, which is simpler than a
second workflow and sound in this place: whenever the apply job runs at all,
the environment has admitted the run, so the file is the one of the default
branch, and the second job is that file's too. A run that was started from
another branch stops at the environment; its second job then finds no
artifact. That such a run can post comments of its own is the limit above,
and no property of this file.

The reviewers of the environment are the one check that an apply has, so
they are people who read the commit. **Read the summary of the run, not its
title.** The title (`run-name`) helps to find the run in the list. It is the
three inputs as they were typed, checked by nobody, so any text can stand in
it. The summary is written by the job `check`, and only if the three have the
form of a number, a commit, and a digest, and the commit is the last one of
that pull request. The digest itself is not checked there: only the plan of the
apply shows whether it is right. Follow the link to the commit and read it.

`check` helps the reviewer and is not the gate. A run that was started from
another branch has the file of that branch, with a check of its own or none,
and what stops it is the environment. Nor is the pull request looked at again
after `check`. It runs before the wait for the approval, which can take up to
30 days, and it does not run again when the job `apply` alone is run again. What
was pushed, closed, or merged since is not noticed: the commit that was
approved is applied, and the pull request then can have more than that (see
[a pull request that changed after its apply](#a-pull-request-that-changed-after-its-apply)).
So look at the pull request before you approve an old run, or start a new one.
A merged pull request is refused by `check`, so an unfinished apply that is
continued after the merge is run by hand (see
[after a failed apply](#after-a-failed-apply)).

Turn on "Prevent self-review" for the environment: without it, one person who
may write to the repository and is a reviewer can start an apply and approve it
alone. And see that the environment has reviewers at all: an environment that
was never made, and a private repository without GitHub Enterprise, have none,
and then the job starts and nobody was asked
([whom a workflow can trust](#whom-a-workflow-can-trust)).

The apply job has no token for the action. What it holds is the credentials
of the apply, which the approved code runs with in any case. The log of that
job says, before the engine applies anything, what it runs with: the commits,
the digests, the engine, the providers, and the modules (see
[finding out what happened](#finding-out-what-happened)). The token of the
checkout stays in the clone, for the action to fetch the base branch with;
it can read the repository, which is nothing beside what this job holds
anyway.

With `digest`, the action requires `head` in the form of a full ID of a commit
and fails before it starts tfbraid otherwise; tfbraid refuses the same by
itself, and asks git whether it is the ID of a commit. A
pull request from a fork is refused by the job `check`: after reading its
commit, someone who may write pushes that to a branch of the repository and
opens a pull request of it.

**Start one run for a pull request, and wait for its end.** The runs of one pull request
are a `concurrency` group. By GitHub's documentation, one run of a group goes on, one
more waits, and when a third comes GitHub cancels the one that waits. A run that waits
for its approval has begun and counts as the one that goes on. So of three that were
started, the second is gone, though nobody rejected it. This was read and not tried.

What is said above about `concurrency` and about the merge goes for this apply, too.

### Land

When a pull request is merged: on the push to the default branch that the
merge is. A landing writes the coordinator and can write the state, so it
must not run on an event of the pull request, whose workflow file the pull
request chooses. This file runs from the default branch, the code that it
runs is what was merged, and its role trusts an environment that only the
default branch may use.

```yaml
name: tfbraid land
on:
  push:
    branches: [main]
permissions: {}
jobs:
  land:
    runs-on: ubuntu-latest
    # No reviewers; the default branch as the only one that may deploy.
    environment: tfbraid-base
    permissions:
      contents: read
      pull-requests: read
      id-token: write
    env:
      TFBRAID_COORDINATOR: s3://my-bucket/tfbraid/v1/prod
    steps:
      # The pull request that this commit was merged by, if there is one.
      - id: pr
        env:
          GH_TOKEN: ${{ github.token }}
        run: |
          number=$(gh api "repos/$GITHUB_REPOSITORY/commits/$GITHUB_SHA/pulls" \
            --jq '[.[] | select(.merged_at != null)][0].number // empty')
          if ! [[ $number =~ ^[0-9]+$ ]]; then
            echo "no merged pull request has this commit: nothing lands"
            exit 0
          fi
          echo "number=$number" >> "$GITHUB_OUTPUT"
      - if: steps.pr.outputs.number != ''
        uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        # The history, to check that the change is merged. In a private
        # repository leave out persist-credentials: the action then can fetch
        # the head of the pull request, which a squash leaves out.
        with: { persist-credentials: false, fetch-depth: 0 } # with files in Git LFS, also lfs: true
      # ... credentials, setup-terraform, each with the same condition ...
      - if: steps.pr.outputs.number != ''
        run: terraform init
      - if: steps.pr.outputs.number != ''
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: land
          pr: ${{ github.repository }}#${{ steps.pr.outputs.number }}
```

To land by hand, for one pull request, and to give the word of a person where
a landing is refused, a second workflow in the same environment:

```yaml
name: tfbraid land by hand
on:
  workflow_dispatch:
    inputs:
      pr: { description: "Number of the pull request", required: true }
      unmerged: { description: "The base branch does not have it as it was applied, and I know why", type: boolean, default: false }
      unfinished: { description: "Its apply did not finish, and the rest is to stay undone", type: boolean, default: false }
permissions: {}
jobs:
  land:
    runs-on: ubuntu-latest
    environment: tfbraid-base   # the default branch only, as above
    permissions:
      contents: read
      id-token: write
    env:
      TFBRAID_COORDINATOR: s3://my-bucket/tfbraid/v1/prod
    steps:
      - env:
          NUMBER: ${{ inputs.pr }}
        run: '[[ $NUMBER =~ ^[0-9]+$ ]] || { echo "not the number of a pull request"; exit 1; }'
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        # With its credentials: the action fetches the base branch.
        with: { fetch-depth: 0 } # with files in Git LFS, also lfs: true
      # ... credentials, setup-terraform ...
      - run: terraform init
      - uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: land
          pr: ${{ github.repository }}#${{ inputs.pr }}
          base: origin/main
          unmerged: ${{ inputs.unmerged }}
          unfinished: ${{ inputs.unfinished }}
```

Start it on the default branch: the environment refuses any other.

In the first workflow, the checkout is the commit of the push, which is the base branch with the
merge, and that is the commit that the landing records. A job that is run
again records the branch as it is by then, if it can fetch it. The job looks at the
last commit of a push only: where one push brings several pull requests, as a
merge queue can, land the others by hand (`tfbraid land -pr`), or let the
step loop over the commits of the push. A pull request that was merged
without an apply has no transaction, and its landing fails saying so. One
whose apply did not finish, or that was merged with other content than was
applied, is refused: see [a landing that is refused](#a-landing-that-is-refused).
`tfbraid status` shows what is applied and not landed.

The report is in the summary of the run. To have it on the pull request as
well, add the upload and a comment job as for the apply, with `about: land`
and, as `head`, the commit that the transaction was applied at, which the
report names; take it from the pull request through the API in the trusted
job, not from the report.

### Reconcile

On a schedule. Exit code 4 fails the job, which is the notice that
something differs; the report is the summary of the run, and `report` is the
path of its JSON. It writes the state and the coordinator, so its role is
trusted through the environment as well:

```yaml
name: tfbraid reconcile
on:
  schedule:
    - cron: "17 3 * * *"   # daily
  workflow_dispatch: {}     # by hand, after a recover
permissions: {}
# One run at a time is enough.
concurrency: tfbraid-reconcile
jobs:
  reconcile:
    runs-on: ubuntu-latest
    environment: tfbraid-base
    permissions:
      contents: read
      id-token: write
    env:
      TFBRAID_COORDINATOR: s3://my-bucket/tfbraid/v1/prod
    steps:
      # The default branch: its HEAD is compared. With its history: reconcile
      # checks that it has what landed, and which change is at fault for a
      # difference: in a shallow clone it cannot tell, and strict mode may not
      # come when it should.
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with: { fetch-depth: 0 } # with files in Git LFS, also lfs: true
      # ... credentials that may read the resources and write the state and
      # the coordinator; setup-terraform ...
      - run: terraform init
      - uses: yusukensanta/tfbraid@<full commit SHA>
        with: { command: reconcile }
```

To have the base branch applied where a resource differs from it, a second
workflow, started by hand with the digest that a run with `apply-base` and no
approval gave as its output `digest`. It changes resources, so its job names
the environment of the applies, with its reviewers:

```yaml
    environment: tfbraid-apply
    steps:
      # ... as above ...
      - uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: reconcile
          apply-base: "true"
          digest: ${{ inputs.digest }}
```

### One job with a token

The action still writes the comment from the job that ran tfbraid if you give
it a token: `github-token: ${{ github.token }}` for the plan above, with
`pull-requests: write` among the permissions of its job. It is one file
less, and less safe: the code of the pull request, which is also every
provider and module that the change brings in, runs in a job that holds a
token which can write to pull requests. It can take that token, write
comments with it, and, where the repository lets Actions approve pull
requests, approve one. tfbraid and the engine do not inherit the token: the
script of the action takes it out of its environment and gives it to the
calls of `gh` alone. That stops inheritance and no more, for the reasons
under "What a job is given". The comment of this form has no first paragraph
of the workflow: all of it comes from the job that ran the code. So this
form is for repositories where only people you trust can open a pull
request, with that setting off.

By default the action replaces only comments of `github-actions[bot]`, which
is who the token of a job writes as. With the token of a GitHub App or of a
person, name that login as `comment-author`, or every run writes a new
comment. A comment of anyone else is never changed, whatever it begins with.

**Coming from v0.2.4 or older.** Two things change for a workflow.

The action no longer takes the token of the job by default, so a workflow
that relied on that writes no comment after the upgrade; its log says "no
token, so no comment is written". Move to the workflows above, or pass
`github-token: ${{ github.token }}` to keep one job.

A digest that such a version printed no
longer matches: it covered what the plan writes and not the commit. An apply
with it ends with `PLAN_CHANGED`, applies nothing, and shows the digest of
now. Plan again, and approve the commit and the digest of that plan. Workflows
that apply with `digest` need the input `head`, as above; those with
`auto-approve` need no change.
