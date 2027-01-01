# Using tfbraid

tfbraid lets several pull requests apply to one Terraform or OpenTofu state at
the same time, as long as they do not touch or depend on the same things. It
runs the unmodified `terraform` or `tofu` binary and keeps your backend.

Status: plan, apply, land, status, show, recover, reconcile, rollback, mode, and export work.
Tested with the built-in `terraform_data` resource on Terraform 1.6 and its
three newest minors, 1.15 to 1.17, and on OpenTofu 1.6 and 1.11 to 1.13, and with the AWS provider against an emulator; the basic
flow also on a real AWS account; rollback with the built-in resource only. Try it
on a state you can afford to repair.

The state stays in your backend, and tfbraid writes it with `state push`. That
of several pushes at the same time the backend accepts one is tested with these
backends: `local`; `s3`, against an emulator, and the end-to-end runs on a real
AWS account had the state there; `gcs` and `azurerm`, against emulators only
(fake-gcs-server and Azurite), and not on an account of Google Cloud or Azure.
With any other backend it is not tested. The backend must have a lock, and
tfbraid does not check that it has one.

## Install

- The GitHub Action, described in [GitHub Actions](usage/github-actions.md), needs no install.
- With Go: `go install github.com/yusukensanta/tfbraid/cmd/tfbraid@latest`
- A binary from the [release page](https://github.com/yusukensanta/tfbraid/releases),
  or the image `ghcr.io/yusukensanta/tfbraid`.

The archives of a release and the image carry a signed record of where they
were built. This checks that the release workflow of this repository built a
file at the tag of that version, and the same for the image:

```bash
gh attestation verify tfbraid_X.Y.Z_linux_amd64.tar.gz --repo yusukensanta/tfbraid \
  --signer-workflow yusukensanta/tfbraid/.github/workflows/release.yml \
  --source-ref refs/tags/vX.Y.Z
```

```bash
gh attestation verify oci://ghcr.io/yusukensanta/tfbraid:X.Y.Z --repo yusukensanta/tfbraid \
  --signer-workflow yusukensanta/tfbraid/.github/workflows/release.yml \
  --source-ref refs/tags/vX.Y.Z
```

`checksums.txt` of the release has the SHA-256 of each archive, and a record of
its own. The GitHub Action does this check by itself, with the commit that you
pinned: see [GitHub Actions](usage/github-actions.md).

The image contains tfbraid and git, and no engine. Add yours:

```dockerfile
FROM ghcr.io/yusukensanta/tfbraid:latest
ARG TOFU=1.13.11
# Of tofu_1.13.11_linux_amd64.zip, from tofu_1.13.11_SHA256SUMS of that release.
ARG TOFU_SHA256=3bbd03884e96daa05e11c94ae3d785ba4506d945993c636868eb9b847e3298ba
RUN wget -q -O /tmp/tofu.zip "https://github.com/opentofu/opentofu/releases/download/v${TOFU}/tofu_${TOFU}_linux_amd64.zip" \
 && echo "${TOFU_SHA256}  /tmp/tofu.zip" | sha256sum -c - \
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
   or it follows from the backend: see [the coordinator](usage/coordinator.md#the-coordinator).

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
     ([GitHub Actions](usage/github-actions.md#github-actions)), the first paragraph of the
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
   [whom a workflow can trust](usage/github-actions.md#whom-a-workflow-can-trust).

   `-base` is a commit of your clone, and tfbraid does not fetch. Fetch the
   base branch right before every plan and apply (`git fetch origin main`): on
   a base from before another change landed, tfbraid plans nothing and answers
   `STALE_BASE`. See [a base branch that is behind](usage/troubleshooting.md#a-base-branch-that-is-behind).

   Every command that has `-base` takes the base branch in two forms.
   `origin/main` is the branch as the last fetch left it. `main`, the bare
   name, is what git takes it for: a local branch `main` if your clone has
   one, which is only as new as you made it. Where the clone has nothing of
   that name, as in the checkout of a CI job, `main` is the branch `main` of
   the remote `origin`, and of no other remote. tfbraid refuses a name that is
   not clear, and plans nothing; from plan, apply, rollback and reconcile that
   is the finding `BASE_NOT_CLEAR`, with exit code 3. Such a name is a bare
   name that a tag has on another commit
   than the branch of `origin` or than the local branch, and a bare name of a
   branch of `origin` that git can also take for something else, such as the
   first digits of the ID of an object. A name that git keeps for itself,
   such as `FETCH_HEAD`, and one that begins with the name of a remote, such
   as `upstream/main`, are never taken for a branch of `origin`. A name that
   is no commit is an error, and the log says where tfbraid looked for it.

   `-base` and `-head` take a ref, a name that git keeps for itself, or the
   ID of a commit, and behind it only steps from that commit, as in `main~1`.
   So some of what git takes is no name here, and ends with that error: what
   `git describe` prints, such as `v1.2-3-gabc1234`, a path behind a colon,
   as in `main:dir`, and, behind a ref that is named in full, a date or
   `@{upstream}`, as in `refs/heads/main@{yesterday}`. Name the commit by its
   ID instead.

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

   Without `-digest` and without `-auto-approve`, apply plans the change and
   stops, as `rollback` and `reconcile -apply` do: the result is `blocked`,
   the exit code 3, and the finding `PLAN_CHANGED` says that the apply was
   given no approval. The report has the writes of the plan, `head_sha`,
   `transaction.plan_digest`, and `apply_command`, and the next action
   `reapprove` has that apply as its `command`
   ([example](spec/examples/apply-not-approved.json)). Nothing is reserved or
   applied. It is no forecast, as the report of `tfbraid plan` is: what other
   transactions hold is not looked at, so an approved apply can still wait or be
   refused. `-head` can be a name for this run, since no approval binds a
   commit yet: the run plans whatever the name stands for, and so runs the
   providers and the external programs of that commit with its credentials.
   Where those are the credentials of an apply, plan with `tfbraid plan` and
   read-only credentials instead. The GitHub Action refuses an apply without either
   before it runs tfbraid. A change with nothing to do has nothing to approve, and ends
   with 0. `-digest` and `-auto-approve` together are an error, for apply,
   rollback, and reconcile alike: a digest approves one plan, and
   `-auto-approve` whatever the plan is.

   tfbraid plans again and applies only if the digest is the same. If the
   pull request, a provider version, a downloaded module, or what a filter of
   git made of a file changed since the approval, it is not: the answer is
   `PLAN_CHANGED`, nothing is applied, and the report shows the plan, the commit, and the digest to approve now. A
   base branch that moved on does not change the digest, unless it changed a
   file that a filter of git makes, such as an encrypted one: see
   [Rules to keep](usage/rules-to-keep.md#rules-to-keep). It reserves
   what the change writes and reads, applies in a private copy, and merges only
   what it wrote into the shared state, with what its plan read again of data
   sources. `-wait` queues instead of giving up, for a time such as `15m`, `2h`,
   or `1d`; `rollback` takes it too, and
   `reconcile -apply` does not, because its schedule runs it again. Where a transaction
   in the way is QUARANTINED, nothing is waited for: the answer comes at once, with
   `recover` as the next action. An apply that is still
   blocked when its wait is over ends with 3 and the result `blocked`; its
   report gives the transaction the status `ABORTED`, because it reserved
   nothing and nothing waits any more, or `PARTIAL` if it was the retry of a
   transaction that had applied a part.

3. **Merge** the pull request. Until then the change is applied but not on the
   base branch, so tfbraid keeps the reservation: any plan from the base branch
   would otherwise undo it.

   Merge after the apply, not before. Once the pull request is merged, the
   base branch has it and there is nothing left to compare it with: see
   [a pull request that was merged before it was applied](usage/troubleshooting.md#a-pull-request-that-was-merged-before-it-was-applied).

   `tfbraid apply` never merges. With GitHub Actions, a job after the apply can
   do this step and the next one:
   [merge and land in the same run](usage/github-actions.md#merge-and-land-in-the-same-run).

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
   see [a base branch that is behind](usage/troubleshooting.md#a-base-branch-that-is-behind).

   Before it releases anything, `land` checks two things, and ends with exit
   code 3 if one is not so:

   - *The apply is finished.* A PARTIAL transaction is refused
     (`PARTIAL_APPLY`). Apply it again, which works after the merge as well:
     see [after a failed apply](usage/troubleshooting.md#after-a-failed-apply).
   - *The base branch has the change* that was applied. tfbraid asks git for
     that, and no hosting service: a merge commit, a fast-forward, a squash,
     and a rebase all count, also if the same lines were changed since. If the
     change is certainly not there, the landing is refused (`NOT_MERGED`):
     see [a landing that is refused](usage/troubleshooting.md#a-landing-that-is-refused). If the clone
     cannot tell, `land` goes on and says so. With `-checked` it refuses that
     landing as well, with the same code: that is for a job that nobody
     watches, and the action passes it where it lands a rollback by its ID.
     `-checked` also records only a commit that follows the base commit of
     the apply, so not a branch from before the change; it does not land a
     rollback of a change that was not merged on a commit that has all of
     that change by now. For that it fetches the commits of that change from
     origin by their ID where the clone lacks them, as after a squash whose
     branch was deleted; the fetch changes no branch. Where it cannot tell
     all the same, as where origin does not give them, it lands with
     `NOT_MERGED` as a note; and it moves the record of a transaction that
     has landed only to a commit that it would land on. A change that was
     applied on the branch of another pull request is refused once that
     branch is squashed: land it at a machine without `-checked`.
     Which branch is the base branch it takes at your word, as `land` always
     does. `-checked` and `-unmerged` together are an error.

   `-skip-outputs` releases without bringing outputs up to date, and does not
   run the engine. It is for the case that this step fails: `land` then ends
   with an error and releases nothing. The outputs stay as they are until
   another landing or `tfbraid reconcile` brings them up to date.

`tfbraid status` shows who holds or waits for what. `tfbraid reconcile` checks,
apart from any change, that state, configuration, and resources still agree:
see [Reconcile](usage/rollback-and-reconcile.md#reconcile). `tfbraid rollback <tx>` undoes a transaction: see
[Rolling back](usage/rollback-and-reconcile.md#rolling-back). `tfbraid export` prints how often changes were in
each other's way: see [Measuring](usage/measuring.md#measuring).

## The pages

| Page | What is found there |
|---|---|
| [The coordinator](usage/coordinator.md) | where processes find each other: S3, Google Cloud Storage, Azure Blob Storage, Postgres, or SQLite; workspaces; changing the backend; commands that only read; what can be deleted |
| [Settings in the repository](usage/settings.md) | `.tfbraid/config.yaml`, and what wins over it |
| [Observing reads and guarding writes](usage/proxy.md) | `proxy: observe` and `enforce`: what a plan reads joins the read set, and writes that it did not predict are claimed, reported, or refused |
| [Rules for resource types](usage/resource-types.md) | `.tfbraid/policy.yaml`: which real object a resource type stands for |
| [Rules to keep](usage/rules-to-keep.md) | what every job and every person has to keep to |
| [GitHub Actions](usage/github-actions.md) | the action and its inputs, whom a workflow can trust, and the workflows to copy: plan, comment and apply, merge, approve with a comment, apply by hand, land, reconcile, recover by hand, roll back by hand |
| [Running the engine apart](usage/isolation.md) | `-isolate`: what it keeps from the code of a pull request, what it needs, and other credentials for the engine |
| [Measuring, and finding out what happened](usage/measuring.md) | the rates of `tfbraid export`; the log, the report, the comment, and the records of the coordinator; OpenTelemetry traces |
| [Rolling back, reconcile, and strict mode](usage/rollback-and-reconcile.md) | `tfbraid rollback`, `tfbraid reconcile` and its `-apply`, `tfbraid mode` |
| [Upgrading](usage/upgrading.md) | what to do before an upgrade, version by version |
| [When something goes wrong](usage/troubleshooting.md) | every exit code and finding with what to do, the next actions, and the cases one by one: a base branch that is behind, a failed apply, a job that died, a backend that refuses the state |

## Where things moved

Up to v0.5.0 this page had everything. A link to a section that was here leads to
this table, and from it to the section:

| Section | Page |
|---|---|
| <a id="the-coordinator"></a>[The coordinator](usage/coordinator.md#the-coordinator) | The coordinator |
| <a id="a-coordinator-in-google-cloud-storage"></a>[A coordinator in Google Cloud Storage](usage/coordinator.md#a-coordinator-in-google-cloud-storage) | The coordinator |
| <a id="a-coordinator-in-azure-blob-storage"></a>[A coordinator in Azure Blob Storage](usage/coordinator.md#a-coordinator-in-azure-blob-storage) | The coordinator |
| <a id="a-coordinator-in-postgres"></a>[A coordinator in Postgres](usage/coordinator.md#a-coordinator-in-postgres) | The coordinator |
| <a id="workspaces-and-one-coordinator-for-each-state"></a>[Workspaces, and one coordinator for each state](usage/coordinator.md#workspaces-and-one-coordinator-for-each-state) | The coordinator |
| <a id="changing-the-backend"></a>[Changing the backend](usage/coordinator.md#changing-the-backend) | The coordinator |
| <a id="commands-that-only-read"></a>[Commands that only read](usage/coordinator.md#commands-that-only-read) | The coordinator |
| <a id="what-can-be-deleted"></a>[What can be deleted](usage/coordinator.md#what-can-be-deleted) | The coordinator |
| <a id="upgrading"></a>[Upgrading](usage/upgrading.md#upgrading) | Upgrading |
| <a id="settings-in-the-repository"></a>[Settings in the repository](usage/settings.md#settings-in-the-repository) | Settings in the repository |
| <a id="rules-for-resource-types"></a>[Rules for resource types](usage/resource-types.md#rules-for-resource-types) | Rules for resource types |
| <a id="rules-to-keep"></a>[Rules to keep](usage/rules-to-keep.md#rules-to-keep) | Rules to keep |
| <a id="when-something-goes-wrong"></a>[When something goes wrong](usage/troubleshooting.md#when-something-goes-wrong) | When something goes wrong |
| <a id="a-base-branch-that-is-behind"></a>[A base branch that is behind](usage/troubleshooting.md#a-base-branch-that-is-behind) | When something goes wrong |
| <a id="a-landing-that-is-refused"></a>[A landing that is refused](usage/troubleshooting.md#a-landing-that-is-refused) | When something goes wrong |
| <a id="a-pull-request-that-was-merged-before-it-was-applied"></a>[A pull request that was merged before it was applied](usage/troubleshooting.md#a-pull-request-that-was-merged-before-it-was-applied) | When something goes wrong |
| <a id="changes-that-wait-on-the-base-branch"></a>[Changes that wait on the base branch](usage/troubleshooting.md#changes-that-wait-on-the-base-branch) | When something goes wrong |
| <a id="a-pull-request-that-changed-after-its-apply"></a>[A pull request that changed after its apply](usage/troubleshooting.md#a-pull-request-that-changed-after-its-apply) | When something goes wrong |
| <a id="after-a-failed-apply"></a>[After a failed apply](usage/troubleshooting.md#after-a-failed-apply) | When something goes wrong |
| <a id="resources-that-were-changed-outside-tfbraid"></a>[Resources that were changed outside tfbraid](usage/troubleshooting.md#resources-that-were-changed-outside-tfbraid) | When something goes wrong |
| <a id="a-resource-that-is-not-found"></a>[A resource that is not found](usage/troubleshooting.md#a-resource-that-is-not-found) | When something goes wrong |
| <a id="one-name-in-two-regions"></a>[One name in two regions](usage/troubleshooting.md#one-name-in-two-regions) | When something goes wrong |
| <a id="provisioners-and-external-programs"></a>[Provisioners and external programs](usage/troubleshooting.md#provisioners-and-external-programs) | When something goes wrong |
| <a id="resources-that-move-to-another-address"></a>[Resources that move to another address](usage/troubleshooting.md#resources-that-move-to-another-address) | When something goes wrong |
| <a id="providers-that-come-and-go"></a>[Providers that come and go](usage/troubleshooting.md#providers-that-come-and-go) | When something goes wrong |
| <a id="stopping-an-apply"></a>[Stopping an apply](usage/troubleshooting.md#stopping-an-apply) | When something goes wrong |
| <a id="a-job-that-died"></a>[A job that died](usage/troubleshooting.md#a-job-that-died) | When something goes wrong |
| <a id="when-the-backend-refuses-the-state"></a>[When the backend refuses the state](usage/troubleshooting.md#when-the-backend-refuses-the-state) | When something goes wrong |
| <a id="rolling-back"></a>[Rolling back](usage/rollback-and-reconcile.md#rolling-back) | Rolling back, reconcile, and strict mode |
| <a id="reconcile"></a>[Reconcile](usage/rollback-and-reconcile.md#reconcile) | Rolling back, reconcile, and strict mode |
| <a id="applying-the-base-branch"></a>[Applying the base branch](usage/rollback-and-reconcile.md#applying-the-base-branch) | Rolling back, reconcile, and strict mode |
| <a id="strict-mode"></a>[Strict mode](usage/rollback-and-reconcile.md#strict-mode) | Rolling back, reconcile, and strict mode |
| <a id="measuring"></a>[Measuring](usage/measuring.md#measuring) | Measuring, and finding out what happened |
| <a id="finding-out-what-happened"></a>[Finding out what happened](usage/measuring.md#finding-out-what-happened) | Measuring, and finding out what happened |
| <a id="running-the-engine-apart"></a>[Running the engine apart](usage/isolation.md#running-the-engine-apart) | Running the engine apart |
| <a id="other-credentials-for-the-engine"></a>[Other credentials for the engine](usage/isolation.md#other-credentials-for-the-engine) | Running the engine apart |
| <a id="github-actions"></a>[GitHub Actions](usage/github-actions.md#github-actions) | GitHub Actions |
| <a id="a-plan-that-is-kept-apart"></a>[A plan that is kept apart](usage/github-actions.md#a-plan-that-is-kept-apart) | GitHub Actions |
| <a id="a-loss-that-a-person-accepts"></a>[A loss that a person accepts](usage/github-actions.md#a-loss-that-a-person-accepts) | GitHub Actions |
| <a id="whom-a-workflow-can-trust"></a>[Whom a workflow can trust](usage/github-actions.md#whom-a-workflow-can-trust) | GitHub Actions |
| <a id="the-subject-of-your-token"></a>[The subject of your token](usage/github-actions.md#the-subject-of-your-token) | GitHub Actions |
| <a id="plan"></a>[Plan](usage/github-actions.md#plan) | GitHub Actions |
| <a id="comment-and-apply"></a>[Comment and apply](usage/github-actions.md#comment-and-apply) | GitHub Actions |
| <a id="merge-and-land-in-the-same-run"></a>[Merge and land in the same run](usage/github-actions.md#merge-and-land-in-the-same-run) | GitHub Actions |
| <a id="approve-with-a-comment"></a>[Approve with a comment](usage/github-actions.md#approve-with-a-comment) | GitHub Actions |
| <a id="apply-by-hand"></a>[Apply by hand](usage/github-actions.md#apply-by-hand) | GitHub Actions |
| <a id="land"></a>[Land](usage/github-actions.md#land) | GitHub Actions |
| <a id="reconcile-1"></a>[Reconcile](usage/github-actions.md#reconcile) | GitHub Actions |
| <a id="one-job-with-a-token"></a>[One job with a token](usage/github-actions.md#one-job-with-a-token) | GitHub Actions |
