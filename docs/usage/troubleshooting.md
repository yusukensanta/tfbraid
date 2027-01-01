# When something goes wrong

Part of [Using tfbraid](../usage.md). Exit codes, findings, and what to do for each.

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
| 3, `REAL_RESOURCE` with a key that ends in `/*` | strict mode is on, or was when the other change was reserved, and the two write resources of one type that has no rule | wait until the other has landed, or give the type a rule: see [Strict mode](rollback-and-reconcile.md#strict-mode) |
| 3, `OPAQUE_EFFECT` | this change and another one both run a provisioner or an external program | wait until the other has landed; see below |
| 3, `STALE_BASE`, next action `fetch` | the base commit is older than a change that has landed: the clone was not fetched since | fetch the base branch (`git fetch origin main`) and run the command again; in CI, run the job again. See [below](#a-base-branch-that-is-behind) |
| 3, `STALE_BASE`, next action `ask_human` | the base commit and the commit that a landing recorded have gone apart: a fetch does not help | find out which of the two is not the base branch; land the transaction again with `-base` and the base branch, or as the last way out `tfbraid recover -forget-base`. See [below](#a-base-branch-that-is-behind) |
| 3, `MERGED_NOT_APPLIED`, next action `apply_base` | the pull request is in the base branch already, no transaction of it applied this commit, and the state lacks what the base branch says at the resources that the finding lists | `tfbraid reconcile` compares them with the real resources, and `tfbraid reconcile -apply` applies the base branch. See [below](#a-pull-request-that-was-merged-before-it-was-applied) |
| 3, `MERGED_NOT_APPLIED`, next action `wait` or `recover` | the same, and a transaction of the pull request that has not ended holds those resources | wait until it has committed and run the command again; if it is QUARANTINED, `tfbraid recover <tx>` first |
| 3, `IN_DOUBT`, next action `recover` | the transaction that the command was told to go on with is QUARANTINED: `apply -tx`, `rollback`, or `land`, by its ID or by its pull request. Its apply was cut off, and nothing was reserved, applied, rolled back, or landed | `tfbraid recover <tx>`, the command of the finding, then the command again. See [A job that died](#a-job-that-died) |
| 4, `IN_DOUBT` from `land -pr`, next action `recover` | the landing is done: the transaction in the report landed in this run, or had landed and its record is where it belongs. Another transaction of the pull request is QUARANTINED: the apply of a later commit was cut off, mostly after the first was landed with `-unmerged`. The landing did not touch that one. It keeps what it holds, and is in the way of every change of those resources | `tfbraid recover <tx>`, the command of the finding, then `land` for the pull request again, which lands it. Where recover leaves it QUARANTINED, its report says what a person looks at before `tfbraid recover -release <tx>`. Until then every landing of the pull request ends with exit code 4 and this finding, also in a job that is run again |
| 3, a conflict such as `WRITE_WRITE`, next actions `recover` and then `wait` | the transaction in the way is QUARANTINED: waiting does not end it, so with `-wait` the answer comes at once all the same, also where another transaction is in the way that would have moved. `EXCLUSIVE_CHANGE` and `STATE_DRIFT` with a transaction in the way have the same two actions, and so has the note `NOT_SETTLED` of reconcile | `tfbraid recover <tx>` first, the command of the action. That does not release what the transaction holds: it is COMMITTED or PARTIAL then, and in the way until it has landed, or was rolled back and the rollback has landed. So wait for that, as `wait` says with the transaction in `after_tx`, and only then run the command again. That landing is for the pull request of the transaction: its people or its jobs retry or merge, and land. Recover ends the transaction at once only where it finds that nothing was applied. There is no `wait` for a QUARANTINED transaction of the pull request that asks: it ends with the merge, so after recover run the command again |
| 3, `NOT_MERGED` or `PARTIAL_APPLY`, from `land` | the change that was applied is not in the base branch, or its apply did not finish; nothing was landed | merge or fetch, or finish the apply, then land. See [below](#a-landing-that-is-refused) |
| 3, `DRIFT_IN_RANGE` | real resources that the plan depends on kept changing while it was made, three times in a row | find out what changes them outside tfbraid, then run the command again; see below |
| 3, `PLAN_CHANGED` | the plan is not the one that was approved: the pull request, a provider version, a downloaded module, what a filter of git makes of a file, or the addresses of `-accept-loss` changed since, or the digest is of tfbraid v0.2.4 or older. Nothing was applied | review the plan of the report and approve its commit and digest |
| 3, `PLAN_CHANGED`, next action `reapprove` with a `command` | an apply without `-digest` and without `-auto-approve`: the change is planned, and nobody has approved that plan. Nothing was reserved or applied | review the writes, then run the `command` of the action with the other options of the apply: it has the commit and the digest of the plan, as `apply_command` has |
| 3, `PLAN_CHANGED`, no transaction in the report | an apply with `-digest` whose `-head` is not the ID of a commit: a branch or another name, a short ID, a tag whose name looks like an ID, or the ID of an annotated tag. Nothing was planned | pass the commit of the approved plan as `-head`: `head_sha` of its report, in the comment beside the digest |
| 3, `SETTINGS_IN_REPOSITORY` with a message about the credentials of the coordinator | a file with credentials for Google Cloud, Azure, or Postgres, a directory with settings of `az`, or a link on the way to one, is of the repository. Nothing was planned or applied. The key names it, and the log of the run too | have a step of the job write the file outside of the repository, or stop tracking it in git. See [Credentials in the repository](coordinator.md#credentials-in-the-repository). The other commands end with exit code 1 and the same words in the log |
| 3, `SETTINGS_IN_REPOSITORY`, from plan, apply, rollback, or reconcile | a file with settings of AWS or of the backend, or a file that such settings name, is of the repository, and the base does not have it as it is in the checkout; or it names a program, and another commit than the base is checked out; or the command of a `credential_process`, in a file with settings of AWS anywhere, names something in the checkout or cannot be read for the files that it runs, and another commit than the base is checked out. Nothing was planned or applied. The key names the file, and the log of the run what leads to it | for a command: name a program outside of the checkout with plain arguments, or get the credentials in a step before. Otherwise run tfbraid in a checkout of the base branch and give plan and apply the change with `-head`, change the file in a pull request of its own, or have a step of the job write it where git does not track it. See [Settings in the repository](settings.md#settings-in-the-repository). The other commands end with exit code 1 and the same words in the log |
| 3, `BASE_NOT_CLEAR`, from plan, apply, rollback, or reconcile | the name of `-base` can stand for more than one commit of the clone: a tag and a branch have it on different commits, or git can take it for something else than the branch. Nothing was planned or applied; the log says what the name can be | name the base in full, such as `refs/remotes/origin/main`, or by the whole ID of the commit, and fetch the branch first where the clone lacks it. The other commands end with exit code 1 |
| 4, `PARTIAL_APPLY` | the apply failed part way; what happened is in the state. The finding lists the resources at which the engine reported the failure; why it failed is in the log of the run (standard error), never in the report or the comment | read the log, fix the pull request, and apply again: the same transaction continues |
| 4, `REAL_RESOURCE` from an apply with `proxy: enforce` | the apply tried to write an object that another transaction holds, and its plan had not predicted it | see [Writes during the apply](proxy.md#writes-during-the-apply) |
| 4, `FOREIGN_WRITE` | someone changed a reserved resource in the state | `tfbraid recover <tx>` |
| 4, note `DRIFT_IN_RANGE` from recover | the change gives a resource another provider, or its provider other settings, or a change before it did so and was merged without an apply, and its object is not found; the entry stays in the state | look for the object with the provider and the settings from before the change: see [A job that died](#a-job-that-died) |
| 1, "the registry is damaged" | what the coordinator has does not have the form that tfbraid writes; nothing was read from it or changed | find out what else writes to that place. Then, with no apply running, put back the newest `registry.json` that was right, from the versions of the bucket, or the SQLite file from a copy |
| 1, `FOREIGN_WRITE` from recover or reconcile, beside an error | someone changed these resources in the state while the command ran. It wrote nothing of them there | reconcile: run it again. Recover: `tfbraid recover -show <tx>`, find out who writes the state, then recover again |
| 4, `STATE_NOT_COMMITTED` | the changes are applied, and the backend refused the state; the log of the run says why. The state of the transaction is kept only where `-keep-state` or `keep_state` says, and the command of the finding has the file | once the backend works again and the lease has run out: `tfbraid recover <tx> -state <file>` with the file, `tfbraid recover <tx>` without one; see [When the backend refuses the state](#when-the-backend-refuses-the-state) |
| 4, `IN_DOUBT` from recover, next action `ask_human` | a resource may exist that the state does not know, and recover could not find out. The finding lists the resources and numbers its reasons in their order; the log of the run has the ID of each object that it knows, or for a type that no rule of the policy names the command that prints it, and what the engine said | what the reason of the resource says; where it says nothing, look for the object and import or delete it. Then `tfbraid recover -release <tx>`. See [A job that died](#a-job-that-died) |
| 4, `IN_DOUBT` from apply, rollback, or `reconcile -apply`, next action `recover` | the engine or a provider was killed, the apply was interrupted while something was being created, the engine could not write its state, or its output was not read to its end, while tfbraid itself lived: a change has no known end, or the state may lack something, and the transaction is QUARANTINED. How the engine ended is in the log of the run | `tfbraid recover <tx>`, at once; do not run the job again before that. From GitHub that is: start the workflow [recover by hand](github-actions.md#recover-by-hand), since the action does not run recover in the run of the apply. See [A job that died](#a-job-that-died) |
| 5, `UNSUPPORTED` with a file as key | the commit has a name that a private workspace needs for itself, an override file that sets the backend, or a file of Git LFS whose content is not there, or configuration that a filter of git changes | take it out of the repository, or out of the override file; for Git LFS, set it up in the job; see [Rules to keep](rules-to-keep.md#rules-to-keep) |
| 1, `UNSUPPORTED` from recover, beside an error | recover cannot work with the file of the applied change that the key names: a name of the private workspace, a backend in an override file, a pointer of Git LFS, or what a filter made or could not make. Taking it out of the repository does not help, since recover takes the commit that was applied | what the error says: make Git LFS or the filter work and recover again, or put the state right by hand and end the transaction with `tfbraid recover -release <tx>` |
| 5, `UNSUPPORTED`, "another backend configuration than its base" | the change adds, removes, or changes where the state is kept, or a file of the repository that the backend names. Nothing was read or planned; the log says which block | take it out of the pull request; to change the backend, see [Changing the backend](coordinator.md#changing-the-backend) |
| 1, "the work tree in which tfbraid runs has another backend configuration" | the backend block of the checkout, or a file of the repository that it names, is not that of the base commit, or a file of the job has a block | check out the base branch, or bring the branch of the pull request up to date, and run init again; name an untracked file that the job writes with `-input`. To land without touching the state: `-skip-outputs` |
| 5, `UNSUPPORTED` with addresses | the change destroys or replaces resources with a provider whose settings its configuration does not have any more, or of which nothing says whether it had any | keep the `provider` block until the resources are destroyed; see [Providers that come and go](#providers-that-come-and-go) |
| 4, `STATE_DRIFT` with the next action `ask_human` | reconcile did not find a resource where the base branch says, and it may be where its provider looked before | look there first: see [Reconcile](rollback-and-reconcile.md#reconcile) |
| 3, `STATE_DRIFT` from plan or apply | the change touches a resource that was not found, and it may be where its provider looked before a change that was merged without an apply | look there first: see [A resource that is not found](#a-resource-that-is-not-found) |
| 4, `CONFIG_DRIFT` | reconcile found a resource that is not as the base branch wants it | change the configuration, or apply it with `tfbraid reconcile -apply`: see [Reconcile](rollback-and-reconcile.md#reconcile) |
| 4, `STRICT_MODE` from reconcile | this run switched strict mode on: too many of the changes that landed caused drift | look at the transactions that `tfbraid mode` names, then switch back: see [Strict mode](rollback-and-reconcile.md#strict-mode) |
| 3, `PLAN_CHANGED` from reconcile | `reconcile -apply` planned its repair, and nobody has approved that plan | review the writes, then run it again with `-digest` and the digest of the report |
| 3, `PLAN_CHANGED` from rollback | the rollback is planned, and nobody has approved that plan, or the plan is not the one whose digest was given | review the writes, then run it again with `-digest` and the digest of the report. From GitHub the workflow [roll back by hand](github-actions.md#roll-back-by-hand) does both: its first job ends with this finding and does not fail for it |
| 3, `DEPENDENT_TX` | a rollback: later transactions read or changed what the transaction wrote | roll those back first, the newest first: see [Rolling back](rollback-and-reconcile.md#rolling-back) |
| 3 or 5, `NOT_REVERSIBLE` | a rollback: a write cannot be undone (5), or only with a loss (3) | for a loss, `-accept-loss <address>`, at a machine: the action does not accept a loss for a rollback; else decide by hand what puts things right |
| 3, `MERGE_CONFLICT` from plan or apply | the change does not merge into the base branch | bring the branch up to date and solve the conflict |
| 3, `MERGE_CONFLICT` from rollback | the change cannot be taken out of the base branch | write the revert as a pull request and apply it like any change |
| `NOT_SETTLED`, a note | outputs, or resources that another transaction holds, were left as they are | nothing for now: `tfbraid reconcile`, in a checkout of the base branch, looks at them again |
| `NOT_RESTORED` from rollback, a note | the rollback is done, and these resources are not as they were before | look whether what differs matters: an object that was created again has a new ID. See [Rolling back](rollback-and-reconcile.md#rolling-back) |

A finding in the report has `next_actions`, for a program to act on. Where an action has
a `command`, that is the command to run:

| Next action | What to do |
|---|---|
| `retry` | run the `command` of the action; without one, the same command again |
| `wait` | run it again once the transactions in `after_tx` have landed, or for `MERGED_NOT_APPLIED` have committed. With `not_before`: not before that time, see below |
| `split` | take the addresses in `split_addresses` out into a pull request of their own; the rest can go on |
| `fetch` | fetch the base branch, bring the checkout or the `-base` of the command up to it, then run it again |
| `rebase` | bring the branch up to date with the base branch and solve the conflict |
| `reapprove` | have the plan in the report reviewed, then run it again with its digest, and an apply with its commit as well. An apply that was given no approval has that apply as the `command`. If the report has no transaction, nothing was planned: take both from the approved plan |
| `recover` | run the `command` of the action, which has the transaction and, where the state was kept, its file. Where a `wait` follows it with the transaction in `after_tx`, the transaction is in the way of the command and holds its resources after recover as well: wait for it to land before running the command again. Where none does, run the command again after recover |
| `rollback` | roll back the transactions that the finding names, the newest first |
| `apply_base` | `tfbraid reconcile -apply` in a checkout of the base branch |
| `repair_config` | change the configuration of the base branch: to what is really there, or for a rollback with the `command` of the action, which puts the revert there |
| `ask_human` | the finding says what a person has to decide. A `command` beside it is for that person, not for an agent. Every `UNSUPPORTED` has it: a person changes the repository, the job, or a setting |

An action can have `not_before`: the time before which it is not worth trying,
such as `"2026-12-23T03:04:11Z"`, always in UTC. The comment has it beside the
action, as "wait (not before 2026-12-23 03:04:11Z)". Most actions have none, and
then tfbraid knows no time: it does not guess how long an apply or a review takes.

| Where | What the time is | What to do |
|---|---|---|
| `wait`, where every transaction in `after_tx` is RESERVED or WAITING | the end of the last of their leases, or of their places in the queue, as the coordinator has it. A transaction that has stopped is out of the way from then on. One that goes on is not: it applies, and is in the way until it has landed | run the command again at that time, not before. If it is blocked again, the new report has a new time, or none: then the transaction applies or has applied, and the wait is for its landing |
| `recover` in `STATE_NOT_COMMITTED` | the end of the lease of the transaction, from which recover takes it | run the `command` at that time, once the backend works again. Before it, recover answers that there is nothing to recover yet |

A `wait` for a transaction that is APPLYING, APPLIED, COMMITTED, PARTIAL, or
QUARANTINED has no time: it ends with a landing, or after `recover`, and no lease
that runs out brings either. For a QUARANTINED one, `recover` stands before the
`wait` and can be run at once; `-wait` does not wait there either ("An apply
that did not wait", below). The time is one that the machine of the holder stored,
by its own clock. Clocks of machines differ by seconds or more, so wait a little
longer than the time says; a run that is early gets the same answer again. A
program that does not know `not_before` can ignore it.

## A base branch that is behind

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

**An apply that did not wait.** Where a transaction in the way is
QUARANTINED, `apply -wait` and `rollback -wait` end at once, with exit code
3, the conflict, and `recover` as the first next action. Only `tfbraid
recover <tx>` moves such a transaction, so the run keeps no place in the
queue, which would be in the way of others. That is so as well where another
transaction that moves by itself is in the way, and where the transaction
that the run waits for is cut off while it waits. The log says "not
waiting", with the transaction. Recover first, as [after a job that
died](#a-job-that-died), and run the command again once the transaction has
landed, as `wait` says.

**Where to land.** The commit that `land` records is the one that is checked
out where it runs, or the one that `-base` names. In a checkout of the base
branch after the merge, as under [GitHub Actions](github-actions.md#github-actions), that is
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
cannot check there that the change is merged, unless the few commits that
are there show it; with `-checked` it then refuses.

## A landing that is refused

`land` ends with exit code 3, has settled and released nothing, and the report
([example](../spec/examples/land-refused.json)) has one of these, or both.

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
  and ends the transaction. See [rolling back](rollback-and-reconcile.md#rolling-back), and
  for GitHub [roll back by hand](github-actions.md#roll-back-by-hand).
- It is a rollback, and its commit is not on the base branch yet: the next
  action is the push that makes a branch of it.
- The message begins "Whether the base branch has the change ... could not
  be checked": the landing ran with `-checked`, as the action runs it for a
  rollback by its ID, and the clone lacks what an answer needs. The message
  names it: the commit that was applied, the history of a shallow clone, the
  base commit of the apply. Fetch it, with the command of the next action
  where there is one, and land again. The commit of a rollback is on a
  branch of origin only if it was pushed there
  ([land a rollback by hand](github-actions.md#land-a-rollback-by-hand)). If
  nothing can bring it, look whether the base branch has the change, and
  land at a machine with `-unmerged` and without `-checked`
  ([example](../spec/examples/land-not-checked.json)).
- The message begins "Commit ..., which this landing would record, has the
  change" and says that whether it is a commit of the base branch since the
  apply "could not be checked": the landing ran with `-checked`, found the
  change, and the clone cannot tell whether the commit follows the commit
  that the transaction was applied on. `-unmerged` is not the way here: the
  merge was found. Where the clone lacks that commit or is shallow, the next
  action has the fetch; a commit that origin has on no branch any more
  cannot be fetched. Where the transaction records no base commit, no fetch
  helps. Then a person looks whether the commit is the base branch, and
  lands at a machine without `-checked`: `tfbraid land -base origin/main <tx>`.
- The message says that the commit "does not contain commit ..., the commit
  that transaction ... was applied on": the landing ran with `-checked`, and
  `-base` names a commit that is not of the base branch since the apply,
  such as a branch that left it earlier. Name the base branch, after a
  fetch. If it is the base branch, the commit that the change was applied
  on never got there: the change was stacked on the branch of another pull
  request, and that branch was merged with a squash or a rebase; or the
  history of the base branch was written anew. tfbraid cannot tell these
  from a wrong branch. Look whether the base branch has the change, and
  land at a machine without `-checked`.
- The message says that the commit has all of the change of the other
  transaction, and that it "was merged since": it is a rollback of a change
  that was not merged, landed with `-checked`, and the base branch got the
  whole change after the rollback. Revert it on the base branch and land
  then; or, if the change is wanted after all, land at a machine without
  `-checked` and run `tfbraid reconcile`.
- The message begins "Transaction ... has landed" and says that the record
  stays as it is: a second landing with `-checked` named another commit
  than the one that is recorded, and that commit is none that a first
  landing with `-checked` would record. Nothing changed. A person who knows
  the commit records it with `-base` and without `-checked`. A landing job
  of a rollback that is run again after the base branch moved ends like
  this where the branch of the revert was deleted in between: the rollback
  has landed, and nothing is left to do.

A landing with `-checked` that goes through can have `NOT_MERGED` as a note
that does not block: "Whether commit ... has that change by now could not be
checked". It is the landing of a rollback of a change that was not merged,
and the clone could not tell whether the base branch got that change since.
The note says which of these it was:

- the coordinator does not have the transaction that was rolled back, so
  nothing says which commits its change is of;
- that transaction does not say which commits its change is of;
- the clone does not have the commits of that change, as after the branch of
  its pull request was deleted, and origin did not give them by their ID.
  `land -checked` fetches them by itself, and GitHub gives them while
  `refs/pull/N/head` has them. Origin has them on no ref any more, as for a
  change without a pull request, or gives no commit by its ID, or the clone
  has no credentials, or origin was not reached, as for a failure of the
  network or of DNS; the log has what git said. Or nothing was fetched: the
  clone is shallow, or it has no remote that is called origin. Or the fetch
  did not end in two minutes, or it brought no commit of that ID;
- the transaction that was rolled back names a commit by an ID of another
  length than the IDs of the repository have, which is not fetched;
- git could not read the change from its commits in the clone;
- that transaction was applied in attempts of commits that do not follow each
  other, so nothing says which change it stands for;
- the commit that the rollback ran on had a part of that change itself, or
  git gives no plain answer for it;
- the commit that the landing records has a part of that change and not all
  of it, as when another commit made one of the same edits;
- that commit changed the same lines as the change, in another way or again,
  and git gives no plain answer.

A rollback of a transaction that changed no file has no such note: there is
nothing that could have been merged. If the pull request of the change was
closed before the landing, nothing is wrong. If it was merged, the base
branch says what the rollback undid: `tfbraid reconcile` shows it.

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

## A pull request that was merged before it was applied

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
    ([example](../spec/examples/merged-not-applied.json)), with a digest or
    without, and has reserved and applied nothing. `plan` has the same
    finding as a note and ends with 0. The finding lists the resources.

What to do about `MERGED_NOT_APPLIED` is its next action:

- `apply_base`: the base branch is what has to be applied, in a checkout of
  it:

  ```bash
  tfbraid reconcile                 # compares with the real resources; CONFIG_DRIFT
  tfbraid reconcile -apply          # plans the repair; see "Applying the base branch" in rollback-and-reconcile.md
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

## Changes that wait on the base branch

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

## A pull request that changed after its apply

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

## After a failed apply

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

## Resources that were changed outside tfbraid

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

## A resource that is not found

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
    entry until you settle it with [reconcile](rollback-and-reconcile.md#reconcile).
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
([A loss that a person accepts](github-actions.md#a-loss-that-a-person-accepts)). Or accept it once for all with
`tfbraid reconcile -accept-loss`, after which every job finds the state without the
entry. What reconcile [cannot notice](rollback-and-reconcile.md#reconcile), a plan does not notice either, and it
does not compare a resource that it does find. To need none of this, apply a change of
provider settings before it is merged.

## One name in two regions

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

## Provisioners and external programs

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

## Resources that move to another address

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

## Providers that come and go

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
    find and asks you ([Reconcile](rollback-and-reconcile.md#reconcile)), and so does the next pull request that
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

## Stopping an apply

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

## A job that died

A job that is killed during an apply leaves its transaction reserved, and what
it changed is in no state. When its lease has run out (5 minutes without a
sign of life, or the `-lease` of the apply), run in the root module:

```bash
tfbraid recover <tx>
```

From GitHub, the workflow [recover by hand](github-actions.md#recover-by-hand)
runs the same, in a job with the role of an apply. Start it: the action runs
recover only in a run started by hand or through the API, and not as a step
behind the apply.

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
asks of it what a plan asks (see [Rules to keep](rules-to-keep.md#rules-to-keep)). For a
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
   directory, or the file itself, in `lfs: leave` of [the settings](settings.md#settings-in-the-repository),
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

## When the backend refuses the state

An apply that ends with `STATE_NOT_COMMITTED` changed the resources, and the
backend did not take the state. The transaction keeps its reservation, and the
finding says from when on recover can take it: when its lease has run out, which
is 5 minutes after the apply ended, or the `-lease` of the apply. In the report as
JSON, the next action `recover` has that time as `not_before`, as the coordinator
has it; the comment shows it beside the action. Until then
`tfbraid recover <tx>` changes nothing and ends with an error that says that the
transaction is APPLIED, that there is nothing to recover yet, and at what time
its lease runs out. Wait until that time, and run recover again. This goes for every
apply that ends so: of a change, of a rollback, of a repair by reconcile, and one
whose plan wrote nothing. There are two ways back, and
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
`apply`, `rollback`, and `reconcile -apply` or with `keep_state` in `.tfbraid/config.yaml` of the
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
