# Rolling back, reconcile, and strict mode

Part of [Using tfbraid](../usage.md). How to undo a transaction, how to compare state, configuration, and resources, and what strict mode is.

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

`-auto-approve` does both at once, and is not given together with `-digest`. `-base` names the base branch if the
checkout is another one, and `-input` is as for an apply. `-json` prints the
report ([example](../spec/examples/rollback.json)). The repository needs
the commits of the transaction; for a pull request whose branch is gone:
`git fetch origin pull/<number>/head`.

From GitHub, the workflow [roll back by hand](github-actions.md#roll-back-by-hand)
runs the same two steps: one job plans the rollback, and a second applies the
digest of that plan. The reviewers of the applies say yes to each of the two
jobs. It has no
`-auto-approve` and no `-accept-loss`: those stay with a person at a machine.
It does not push the commit that the base branch needs, unless you add the
job for that, which is the only one that gets the right to write to the
repository. A second workflow lands the rollback, by its ID. Close the pull
request of a change that was not merged before you land its rollback. For a change that was merged it lands
only where that commit was pushed to a branch of origin, because it refuses a
landing that it cannot check; otherwise a person lands at a machine:
[land a rollback by hand](github-actions.md#land-a-rollback-by-hand).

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
  on it. See [what can be deleted](coordinator.md#what-can-be-deleted).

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
[a base branch that is behind](troubleshooting.md#a-base-branch-that-is-behind).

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
`-json` prints the report ([example](../spec/examples/reconcile.json)), and
`-markdown file` writes it for people. `-base`, `-dir`, `-engine`,
`-coordinator`, and `-input` are as for a plan; `-base` is `HEAD` by default.

When to run it: on a schedule, daily to begin with ([a workflow](github-actions.md#reconcile)
is under GitHub Actions), and by hand after `tfbraid recover` has dealt with a transaction that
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
([example](../spec/examples/reconcile-apply.json)). The second applies if the
plan still has that digest. `-auto-approve` applies whatever the plan is, in
one run; together with `-digest` it is an error. `-actor kind:name` says on whose word, as for an apply.

The repair applies the base branch itself, so nothing waits for a merge: its
transaction ends LANDED in the same run, and the applied addresses are
reported as `CONFIG_DRIFT` that no longer blocks. Afterwards a plain plan of
the base branch is empty for them.

When it does not go through:

- Another transaction is in the way of something that the repair needs, such
  as a resource that a repaired one depends on: the result is blocked, with
  the same findings as for an apply. Run it again when that transaction has
  landed. `reconcile -apply` has no `-wait`, as an apply and a rollback have,
  and will not get one: it does not queue, and the schedule that runs
  reconcile runs it again.
- The apply fails part way (`PARTIAL_APPLY`): what was changed is in the
  state, and the transaction has ended. The next run reports what still
  differs, and `-apply` starts a new repair for it.
- The changes are applied and the backend refuses the state
  (`STATE_NOT_COMMITTED`): the repair is not landed and holds what it wrote. Its
  state is kept where `-keep-state <directory>` or `keep_state` of
  `.tfbraid/config.yaml` says, as for an apply, and nowhere otherwise. Then,
  once the lease of the repair has run out, at the time that the finding names,
  `tfbraid recover <tx> -state <file>` with the file that the finding names, or
  `tfbraid recover <tx>` without one, and `tfbraid land <tx>`: see
  [when the backend refuses the state](troubleshooting.md#when-the-backend-refuses-the-state).
  `-keep-state` without `-apply` is an error, and the setting of the file is
  passed over there: a run that applies nothing has nothing to keep.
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
  security group (mode `c` in the [rules](resource-types.md#rules-for-resource-types));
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
has to be `human:<name>`. Anything else, `agent:` and `system:` included, is refused
before the coordinator is opened. In GitHub Actions it is by default who started the
workflow, if that is a person. Anywhere else, and where a bot started the workflow
(a login that ends in `[bot]`), it has to be given. `-reason`,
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
back: see [what can be deleted](coordinator.md#what-can-be-deleted).

In a bucket or a container, a run of reconcile reads one object for each transaction of the last
28 days, if there were enough of them for a switch: about 1,000 requests at
1,000 landings. The GitHub Action has no command for `mode`.
