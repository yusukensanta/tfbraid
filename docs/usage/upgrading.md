# Upgrading

Part of [Using tfbraid](../usage.md). What to do before an upgrade, version by version.

**Before every upgrade, land or recover every transaction that `tfbraid status` shows,
and upgrade all jobs that share a coordinator at once.** What follows says why, version
by version.

`proxy` has two new values, `observe-writes` and `enforce`, both experimental: the
engine of an apply then goes through the proxy too. `observe` does what it did.
Update every job before you merge one of the new values into the base branch: a
tfbraid that does not know it ends every command with an error. See
[Observing reads and guarding writes](proxy.md).

Upgrading from v0.7.0 or older, if the coordinator is in Google Cloud Storage,
Azure Blob Storage, or Postgres: where a file with its credentials is of the
repository (see [the coordinator](coordinator.md#credentials-in-the-repository)),
`plan`, `apply`, `rollback`, and `reconcile` now end `blocked`, exit code 3, with
the finding `SETTINGS_IN_REPOSITORY`, the next action `ask_human`, and the file as
its key. Before, they ended with an error, exit code 1. What is refused has not
changed, and the other commands end with the error as before. A job that tells the
two exit codes apart has to take 3. A step of `command: plan` of the action still
fails for it.

Upgrading from v0.7.0 or older, if a job plans with the action: a step with
`command: plan` whose report has `SETTINGS_IN_REPOSITORY` or `BASE_NOT_CLEAR` now
fails, with exit code 3, whatever `fail-on-blocked` says. Nothing was planned in
either case, and before, the step was green unless `fail-on-blocked` was `true`.
The outputs, the report, and the comment are as they were: give a later step that
reads them `if: ${{ !cancelled() }}`. See
[When something goes wrong](troubleshooting.md).

Upgrading from v0.7.0 or older, if a job or an agent reads the outputs of the
action: where the action refuses before it runs the command, as for a shallow
clone, the step now leaves the outputs `result` (`error`) and `exit-code`, and for
every command but `export` a report and a comment file. A step with
`command: apply` and `digest` whose `head` is missing or is not the whole ID of a
commit is now answered by `tfbraid`: `blocked` with `PLAN_CHANGED` and exit code 3,
where it ended with exit code 1. The step still fails, whatever `fail-on-blocked`
says, and nothing is planned or applied. In a job with `github-token` and a pull
request, that refusal now also replaces the comment of the apply on the pull
request with its own text, where the step wrote nothing there before. See
[the GitHub Action](github-actions.md).

Upgrading from v0.7.0 or older, if a job lands a rollback with `land -checked`, as the
action does for a landing by `tx`: for a rollback of a change that was not merged,
tfbraid now fetches the commits of that change from origin by their ID where the clone
lacks them, as after the branch of its pull request was deleted. The fetch adds the
commits and changes no branch and no tag. It uses the credentials of the clone, asks
nothing at a terminal, and ends after two minutes, with the programs that git started
for it. On Windows git alone is ended: such a program, as `git-remote-https` or `ssh`, can
live on, and `ssh` can still ask at the console. Such a landing went through before,
with `NOT_MERGED` as a note that said "this clone does not have the commits of that
change". Now it is refused, `blocked` with exit code 3 and `NOT_MERGED`, where the
pull request was merged after the rollback and the base branch has the whole change:
take the change out of the base branch with a pull request that reverts it, and land
then. Where the pull request was closed and not merged, the landing goes through as
before, and without the note. Where origin does not give the commits, the note is still
there, and names the commit. A landing without `-checked` fetches nothing, as before.
See [Land a rollback by hand](github-actions.md#land-a-rollback-by-hand).

Upgrading from v0.7.0 or older: `tfbraid apply` without `-digest` and without
`-auto-approve` now plans the change and ends `blocked`, with exit code 3, a report, and
the finding `PLAN_CHANGED`, as `rollback` and `reconcile -apply` do. **A job that ran
`apply` with neither option and expected an error with exit code 1 now gets exit code 3
and a report.** Before, it ended with "give the approved plan with -digest, or
-auto-approve", and planned nothing. The report has the plan, its commit, and its
digest, and the next action `reapprove` has the apply to run as its `command`, which is
also `apply_command`. Nothing is reserved or applied. The report is not all that
`tfbraid plan` gives: it has no forecast of what other transactions hold, and no `mode`.
So such a run now plans whatever
`-head` stands for: it runs the providers and the external programs of that commit, with
the credentials that the run has, and opens the coordinator. A job with the credentials
of an apply that could be started without an approval, and relied on that error, has to
be kept from starting. **The action does not do this: it refuses.** A step with
`command: apply` and neither `digest` nor `auto-approve: "true"` fails with exit code 1,
as before, and `tfbraid` is not started for the apply, so nothing is planned with the
credentials of the job. The step now leaves a report that says so.

Upgrading from v0.7.0 or older: `-digest` together with `-auto-approve` is an error,
with exit code 1, for `apply`, `rollback`, and `reconcile -apply`, and nothing is
planned. Before, `-auto-approve` won and the digest was not compared. Give one of them.
In the action that is `digest` together with `auto-approve: "true"` for apply and for
reconcile.

Upgrading from v0.6.0 or older, if a file with settings of AWS that a job uses has a
`credential_process`, wherever that file is: while another commit than the base is
checked out, as in a job for a pull request, the command is no longer compared with the
base. It is refused if a word of it names a file or a directory of the repository or
anything else in the checkout (`./ci/creds.sh`, `sh creds.sh`, `go run ./ci/creds`,
`--config=ci/helper.json`), if it has a sign that a shell reads in its own way (`$VAR`,
`|`, `;`, `>`, `~`, backticks, and others), or if a word of it is taken for a program
that takes what it runs from elsewhere: a shell or an interpreter anywhere in the
command (`sh -c`, `python3 -m`), and a tool that builds or runs a project or a program
that runs another command as the program or behind a word `--` (`make`, `go run`,
`env`, `aws-vault exec prod -- terraform output`). A profile, a role, or a session with
the name of such a tool passes (`aws-vault exec terraform --json`). The same holds
while the base is checked out and a file that git tracks is changed, staged, or merged
without a commit. It holds for a file with settings that the backend names
(`shared_config_files`, `shared_credentials_files`) as well, wherever that file is.
Before, such a command passed where the files that it named plainly were the
same in the base. plan, apply, rollback and reconcile answer `blocked` with
`SETTINGS_IN_REPOSITORY`, the others with an error, and the log names the setting and
says what was found. What to do: name a program outside of the checkout by its whole
path, or one that `PATH` has, with plain arguments, and put the rest into that program;
or get the credentials in a step before tfbraid; or run tfbraid in a checkout of the
base branch and give plan and apply the change with `-head`. A command such as
`aws-vault exec prod --json` or `/usr/local/bin/creds --profile x` goes on as before,
also beside a directory `prod`: an argument that is a name alone is refused only where
a file of that name is in the root module or in the directory that tfbraid runs in. In a checkout of the
base whose tracked files are as the base has them, nothing changes. tfbraid also reads a value of these files as the AWS SDK does now:
a path between quotes, a comment behind ` #` or ` ;`, and a value that goes on in
indented lines count as the SDK takes them. See
[Settings in the repository](settings.md#settings-in-the-repository).

Upgrading from v0.6.0 or older, if the settings of AWS of a job name a file of the
repository: the token of `AWS_WEB_IDENTITY_TOKEN_FILE`,
`AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE`, or `web_identity_token_file`, the certificates
of `AWS_CA_BUNDLE` or `ca_bundle`, or a file that the command of a `credential_process`
names by a path. Such a file now counts as the base has it, as the files with the
settings themselves do since v0.6.0, whether the path is whole or not and wherever the
file with the settings is. A job that checks out a pull request which changes or adds
such a file, or a branch from before the base branch changed it, is refused, and the
log names the file and what leads to it (plan, apply, rollback and reconcile answer
`blocked`, the others with an error: see below). Run tfbraid in a checkout of the base branch
and give plan and apply the change with `-head`, change the file in a pull request of
its own, or have a step of the job write the file where git does not track it. See
[Settings in the repository](settings.md#settings-in-the-repository). A job whose files
are the same on the base branch, are not tracked, or lie outside of the checkout goes
on as before.

Upgrading from v0.6.0 or older: two refusals of `plan`, `apply`, `rollback`, and
`reconcile` now end `blocked`, with exit code 3, a finding, and the next action
`ask_human`. Before, each ended with an error and exit code 1, and the report had no
finding. One is `SETTINGS_IN_REPOSITORY`: the repository has a file with settings of AWS
or of the backend, or a file that such settings name, and the base does not have it as
it is in the checkout, or it names a program and another commit than the base is
checked out. The other is `BASE_NOT_CLEAR`: the name of `-base` can stand for more than
one commit. What is refused is the same as before, and nothing is planned or applied. The
log names the file, or what the name can be, as before; the words around it are not all
the same. A job that tells a failure by exit code 1 has to take 3 for
one as well. A step of the action with `command: plan` does not fail for a result
`blocked` unless `fail-on-blocked` is `true`, so it no longer fails here: it has no
digest, and nothing can be approved or applied from it. That held up to v0.7.0:
from the next version such a plan step fails again (see "Upgrading from v0.7.0 or
older" above). The steps with `apply`,
`rollback`, and `reconcile` fail as before. `status`, `show`, `export`, `mode`, `land`,
and `recover` end with the error and exit code 1 as they did. The schema of the report
has the two codes, and the report keeps `schema_version` 1: a program that refuses a
code that it does not know has to learn them. See
[When something goes wrong](troubleshooting.md).

Upgrading from v0.6.0 or older: `apply -wait` and `rollback -wait` no longer wait where
a transaction in the way is QUARANTINED. They end at once, `blocked` with exit code 3,
as without `-wait`, and take no place in the queue. Before, they waited for all of the
time and then gave the same answer. The report is as it was: the conflict, with
`recover` for that transaction as the first next action and a `wait` after it. That is
so as well where another transaction is in the way that moves by itself, and where the
transaction that a run waits for becomes QUARANTINED while it waits. A job that is run
again after such an answer gets it again at once, until `tfbraid recover <tx>`, the
command of the finding, was run and the transaction has landed.

Upgrading from v0.6.0 or older, if you use the Google provider: this version has
rules for 36 of its resource types ([policy-gcp.md](../policy-gcp.md)). A change of a
resource of one of them claims more than before, and can wait for another change where
it did not: a new firewall rule for a change of its network, a member for the policy of
its project. What an older version reserved lacks these claims, and is protected as it
was before. In strict mode it does not meet this version where both write resources of
one such type and of different objects: this version no longer claims the type as a
whole for it. And where a creation leaves `region`, `zone`, or `location` to the provider,
it waits for every other new object of its type and name. All of this is over when the
last transaction of the older version has ended.

Upgrading from v0.6.0 or older, if you use the Azure provider: this version has rules
for 58 of its resource types ([policy-azure.md](../policy-azure.md)). A change of a
resource of one of them claims more than before, and can wait for another change where
it did not: a new subnet for every other change of its virtual network, a record set
for a change of its zone, a secret for a change of its vault. A parent that is named by
its name is claimed by the name alone, so such a change also waits for one in a parent
of the same name in another resource group. A virtual network with a `subnet` argument
takes the whole state for itself whenever a subnet in that argument is new or changed,
with the note `EXCLUSIVE_CHANGE`; subnets that are resources of their own do not. With
a version of the provider that has no `storage_account_id` for
`azurerm_storage_container`, as 4.0.1 and 3.117.1, every change of a container takes
the whole state, until `.tfbraid/policy.yaml` has a rule for the type that fits
([Changing a rule](../policy-azure.md#changing-a-rule)). What an older version reserved
lacks the new claims, and is protected as it was before. In strict mode it does not
meet this version where both write resources of one such type and of different objects:
this version no longer claims the type as a whole for it. All of this is over when the
last transaction of the older version has ended.

Upgrading from v0.6.0 or older: a next action of a report can have a new property,
`not_before`, the time before which the action is not worth trying
([the next actions](troubleshooting.md)). Nothing has to be done for it. No command
answers otherwise, the property is optional, and the report keeps `schema_version` 1.
Only a program that refuses a report for a property that it does not know has to
learn this one.

Upgrading from v0.6.0 or older: a report can have a new property, `types_without_rule`,
the resource types of the writes for which the policy has no rule
([A type without a rule](resource-types.md#a-type-without-a-rule)). The reports of
`plan`, `apply`, `rollback`, and `reconcile -apply` have it, and the comment of a plan
has a new paragraph for it, which begins with "No rule of the policy for". Nothing has
to be done for it. It is no finding, no command answers otherwise, the property is
optional, and the report keeps `schema_version` 1. Only a program that refuses a report
for a property that it does not know has to learn this one, and a program that reads
the text of the comment meets the new paragraph.

Upgrading from v0.6.0 or older, on Windows, if the settings of AWS name a file by a
path that has a drive and is not whole, such as `C:keys\token`: in a variable of AWS
that names a file, or in `web_identity_token_file`, `ca_bundle`, or `credential_process`
of a file with settings of AWS. Every command now ends with an error and exit code 1, and
the log names the path: such a path is in the directory that its reader has on
that drive, and tfbraid cannot tell which file that is. Write the whole path.

Upgrading from v0.5.0 or older: `apply -tx`, `rollback`, and `land` of a transaction
that is QUARANTINED now end `blocked`, with exit code 3, the finding `IN_DOUBT`, and the
next action `recover` with its command. Before, each ended with an error and exit code
1, and `land -pr` said that the pull request had no transaction. An `apply -tx` answers
so as well where the transaction becomes QUARANTINED only while it plans. Where `land
-pr` lands one transaction of the pull request, or finds that it has landed, and another
one is
QUARANTINED, the landing is done and ends `needs_attention`, with exit code 4 and the
finding `IN_DOUBT` for that one, with `recover`; before, it ended with exit code 0 and
nothing named it. That is so after `land -unmerged` let a later commit be applied and
that apply was cut off. A job that lands on the merge fails then, until the transaction
is recovered and has landed, or was released. And where
a QUARANTINED transaction is in the way of a plan or an apply, the next action of the
conflict is `recover` for it, where it was `wait`, and a `wait` for it follows: recover
leaves the transaction COMMITTED or PARTIAL, and it holds its resources until it has
landed. For a QUARANTINED transaction of the pull request that asks there is `recover`
and no `wait`. That holds for every finding that names the transactions in the way: a conflict,
`EXCLUSIVE_CHANGE` for a plan that could not be made, `STATE_DRIFT` for resources that
were not found, and `NOT_SETTLED` from reconcile.

Upgrading from v0.5.0 or older, if a root module has a `state_store` block and no
coordinator is named: no coordinator follows from it any more, and every command but
plan ends with an error that says to name one. Before, tfbraid took such a module for
one without a backend and used a log in its `.terraform` directory. No engine that
tfbraid was tested with takes the block.

Upgrading from v0.5.0 or older: `-wait` and `-lease` take days, as `-since` does
(`-wait 1d`, `-lease 1d12h`), and refuse a time below zero, such as `-wait -5m`, which
was taken as no wait before. `-lease 0` is refused as well, with "must be more than
nothing"; `-wait 0` still is not to queue. Their help names the value `time`, not
`duration`. For `-since`, which took days before, one form is refused that was taken: a
sign after the days, as in `-since 1d+1h`, which was 25 hours. The parts of a time
stand one after the other without a sign, as in `1d1h`. A sign at the very front of a
time without days is still taken: `-wait +5m` is five minutes. As before, the days of a
time are 65535 at most, about 179 years, and the whole time is at most what a duration
holds, about 292 years.

Upgrading from v0.5.0 or older: `tfbraid export` has a new property for each kind,
`whole_state`, and two new metrics for Prometheus, `tfbraid_attempts_whole_state` and
`tfbraid_whole_state_ratio`. It also has a new property `reconcile`, with `outside` and
`runs`: the differences that the runs of reconcile put down to a change from outside,
and the metrics `tfbraid_reconcile_runs` and `tfbraid_reconcile_differences_outside`.
Nothing that was there changed. A reader that refuses a property or a metric that it
does not know has to follow.

Upgrading from v0.5.0 or older: every finding `UNSUPPORTED` now has the next action
`ask_human`. Before, those of a configuration, an engine, or a state that tfbraid does
not support had no next action. A program that took a finding without one for something
to try again has nothing to change; one that counted the actions has to follow.

Upgrading from v0.5.0 or older, if a commit of the repository has an entry `.terraform`
in a root module: every command that derives the coordinator from the backend now ends
with an error in a checkout of that commit, as plan and apply refuse such a commit.
`plan` and `apply` end there with that error and exit code 1, before a report is made:
before, they gave the `UNSUPPORTED` report with exit code 5. With a coordinator that is
named, they give that report as before. Take the entry out, or name the coordinator. See
[Workspaces](coordinator.md#workspaces-and-one-coordinator-for-each-state).

Upgrading from v0.5.0 or older, if a job uses the action more than once: pin every use
in the job to the same commit. The first one installs tfbraid for all of them, and the
action ends with an error where that tfbraid is older than itself.

Upgrading from v0.5.0 or older: an apply whose plan writes nothing, and whose engine
leaves a state that cannot be read, now ends with `STATE_NOT_COMMITTED` and exit code 4,
as a rollback did, and its transaction stays APPLIED and keeps its footprint until
`tfbraid recover`. Before, such an apply ended well with a warning in its log. An apply
that writes nothing and whose state can be read ends as before. As after every
`STATE_NOT_COMMITTED`, recover takes the transaction once its lease has run out, at the
time that the finding names (5 minutes after the apply, or its `-lease`). Before that,
`tfbraid recover <tx>` ends with an error that says that there is nothing to recover
yet: wait, and run it again. The words of that error and of the finding now say so.

Upgrading from v0.5.0 or older, if a job for a pull request (`pull_request` or
`pull_request_target`) runs status, show, export, or mode, or runs land, recover,
rollback, or reconcile without `-base`: these commands now read `.tfbraid/config.yaml`
from the base of the pull request, as `origin/` has it, and no longer from the commit
that is checked out. So the coordinator, the mode, and the other settings are those of
the base branch there, and a change to the file counts in these jobs once it is on the
base branch. The clone has to have the base branch. The action
fetches it before these commands, as it does before a plan, and the step fails where
that fetch fails and the clone has no such branch. A job that runs `tfbraid` itself
has to fetch the branch first (`fetch-depth: 0` on `actions/checkout`, or a fetch of
that branch): without it each of these commands ends with an error, where before only
a repository with settings of AWS in it did. See [Settings in the repository](settings.md#settings-in-the-repository).
The same goes for `plan -base HEAD` and `apply -base HEAD` in such a job: they plan
against `HEAD` as before, and now take `.tfbraid/config.yaml` from the base of the pull
request. Only the name `HEAD` is read so: `-base @`, `-base HEAD~0`, and the ID of a
commit are read as that commit.
If the root module of such a job is in a checkout of another repository, the base is
looked for in that clone under the same name, `origin/` and the base branch of the pull
request: a clone without that branch ends these commands with the error. Give them
`-base` and a branch of that clone; for the commands that take none, see
[Settings in the repository](settings.md#settings-in-the-repository).
`tfbraid show` reads `.tfbraid/policy.yaml` from that commit as well: in such a job, the
types whose IDs it writes in keys are those that the policy of the base branch names.

Upgrading from v0.5.0 or older: `tfbraid mode aggressive` refuses an `-actor` that is
not `human:name` before it opens the coordinator, and in one wording: "only a person
switches strict mode off: the actor has to be human:name". Before, an actor of the
kind `agent` or `system` was refused after the coordinator was opened, and what was no
actor in other words. A script that reads the text of the error has to follow.

Upgrading from v0.5.0 or older, if a job runs `tfbraid` itself, without the action and
without `-actor`, in a workflow that a bot starts: apply, land, recover, rollback, and
`reconcile -apply` now record `agent:NAME` for a `GITHUB_ACTOR` that ends in `[bot]`,
as the action does, where they recorded `human:NAME`. `tfbraid status -actor` finds what
such a job ran from now on under `agent:NAME`, and what it ran before under
`human:NAME`. `tfbraid mode aggressive` has no default actor in such a workflow any
more: give `-actor human:name`. And on a runner of GitHub Actions without
`GITHUB_ACTOR` the default is `human:unknown`, no longer `human:` and the user of the
runner.

Upgrading from v0.5.0 or older, if `.tfbraid/config.yaml` of the base branch has
`keep_state`: `tfbraid reconcile -apply`, and the action with `apply-base`, now keep the
state of the repair in that directory where its changes are applied and the backend
refuses the state, as an apply does. Before, nothing was kept there, whatever the
setting said. The file has every attribute, secrets included, and is not encrypted: see
that the job of reconcile has the protected place that the job of the apply has, or the
place is made on its runner. `reconcile -apply` also takes `-keep-state` now. Without
`-apply` the option is an error, and the setting of the file is passed over: such a run
applies nothing.

Upgrading from v0.5.0 or older, if a step gives the action `actor` with
`command: reconcile` and without `apply-base`: the step now warns that the input is not
used, since nothing records who asked for such a run. It goes on as before. Take the
input out, or leave it where `apply-base` is set by an expression.

Upgrading from v0.5.0 or older, if a step gives the action `accept-loss` with
`command: reconcile`: it is refused as before, and the message now says that
`tfbraid reconcile -accept-loss` is by hand only, at a machine.

Upgrading from v0.5.0 or older, if you copied the workflow of
[comment and apply](github-actions.md#comment-and-apply): the step `pr` of its job
`comment` has one variable and one check more. It posts nothing unless the run that it
answers is of a branch of this repository. Copy the step again.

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
And in a job for a pull request, every command whose base is `HEAD` needs the base
branch fetched (`origin/` and its name) once such a file is in the repository: status,
show, export and mode, which have no `-base`, and land, recover, rollback and reconcile
where they are given none. See
[Settings in the repository](settings.md#settings-in-the-repository) for the ways on. A job
whose file is the same on the base branch goes on as before.

Upgrading from v0.5.0 or older, with an approval by a comment: nothing changes for the
comments that are there, and for a workflow that is there. The line `tfbraid apply
<commit> sha256:<digest>` approves the apply alone, as before, and no version merges
after it. New is a second line, which ends with ` and merge with method <method>` and
approves the apply and the merge; the comment of a plan shows it only where its step
is given `merge-method` beside `approval-comment`, which was refused before. A step
`approval` of an older version refuses that line as no approval, and so does a step of
this version that is given no `merge-method`, with the refusal `method`. `command:
merge` in a run on `issue_comment` now asks GitHub whether the comment of the run
approves the merge, and needs `digest` and `plan-workflow` for it: a workflow that
merged there on its own design, which no example had, fails until it is set up as
[approve the merge with the comment](github-actions.md#approve-the-merge-with-the-comment)
has it. A merge after a review of an environment, in a run on `workflow_run` or
`workflow_dispatch`, is as it was, with one difference: given `digest`,
`plan-workflow`, or `self-approval` with any value but `false`, which were ignored
there, the step now ends with an error and merges nothing, since nothing is compared
with them. Take them out of that step. A step `approval` after a
review that is given `merge-method`, which was ignored, is refused: the method there
comes from the comment of the plan.

Upgrading from v0.5.0 or older, if a step with `command: merge` runs on another event
than `workflow_run`, `workflow_dispatch`, or `issue_comment`: the step now fails with the
refusal `event`, before it asks GitHub anything, and merges nothing. Before, it merged
on every event, as after the review of an environment. That is so on `pull_request`,
`pull_request_target`, `pull_request_review`, `pull_request_review_comment`,
`discussion_comment`, `push`, `schedule`, and every other one, in a reusable workflow as
well, which has the event of the workflow that calls it. No example had such a
workflow. Move the job that merges into the run that applies after an approval, as
[merge and land in the same run](github-actions.md#merge-and-land-in-the-same-run) and
[approve the merge with the comment](github-actions.md#approve-the-merge-with-the-comment)
have it; until then a person merges, and the workflow to land follows on the push.
`command: merge` needs `RUNNER_TEMP` to name a directory that the job can write to, on
every event, as it did before: it keeps what GitHub answers there, and a runner of
GitHub always sets it. Without one the step merges nothing, and its refusal now names
`RUNNER_TEMP`.

Upgrading from v0.5.0 or older, with the commands comment and approval of the action, or a
`github-token` for a job that runs tfbraid: a call to GitHub that gets no answer is now
ended, after 30 seconds, or 120 for a list of several pages or the download of a plan.
The questions about the files of a pull request, one for each hundred, have 60 seconds
together; without that list the comment says that the run will not merge, and a merge
refuses.
Before, the step waited until GitHub ended the job. An approval refuses then, command
comment fails, and a job that ran tfbraid warns and ends as tfbraid did. What `gh` says
when a call fails is no longer in the log of command comment or of a job that ran
tfbraid: the line of the action says what could not be done.

Upgrading from v0.5.0 or older, if a report can be longer than a comment, as one that
names thousands of addresses: the comment now has the beginning of the report, a line
that says where it is cut and where the whole report is, and its end with the plan
digest. Before, a job that wrote its comment itself sent all of it, GitHub refused it,
and the comment of the run before stayed; command comment cut the end off, with the
digest that tfbraid wrote there. The end is kept only where the action follows every
line of the report down to it; otherwise it is left out, and the line says so
(docs/usage/github-actions.md has what it follows). The reports of tfbraid that the
tests cut keep their end. The log line of a comment that could not be written
now ends with where the report is, and a merge says "could not update the comment"
where it could not replace one. The count is on the safe side: the action counts bytes,
and two more for each line, and cuts at 64000, where GitHub takes 65536 characters. So a
comment of many short lines, or in letters of several bytes, that GitHub took before
can be cut now, though it is shorter than GitHub allows.

Upgrading from v0.5.0 or older, with any command of the action: a step of the action is
now its script and not a shell that waits for it, so the signal of a run that is
cancelled (INT) reaches `inputs.sh`, `install.sh`, `run.sh`, `comment.sh`, and `merge.sh`
themselves, where before the shell took it and the script ran on to its end. A script
that waits for a program at that moment, as the step does that runs tfbraid, still goes
on when the program has ended, and one that is between two programs ends at once and
fails the step, with what it had not yet written, a comment or an output, not written;
what tfbraid itself gets from a cancel has not changed. `merge.sh` in a run on
`issue_comment`, while it asks about the approval of the comment, ends that check
then, and the step has the outputs `merged` `false` and `refusal` `error`.

Upgrading from v0.5.0 or older, if a step gives the action an input that its command
does not use, such as `digest` with `command: plan`: the step now warns, with the names of
the input and the command, and goes on as before. A later version refuses such an input,
so take it out now. An input counts as given where it is neither empty nor its default;
[the table of inputs](github-actions.md) says which command uses which.

Upgrading from v0.5.0 or older, if a job gives `-actor`, or the input `actor`, with a
kind that is none, as in `bot:name`: apply, rollback, and `reconcile -apply` now end with
an error before anything is read or planned, in the wording of the other commands: "want
kind:name with kind human, agent, or system". Before, they planned first, and the
reservation refused the actor.

Upgrading from v0.5.0 or older, if a job names a commit for `-base` or `-head` in another
way than by a branch, `HEAD`, or a whole ID: some names that were taken are errors now.

- A name that says where it is, `refs/…`, `heads/B`, `tags/B`, `remotes/…`, or the name
  of a remote and a branch, is only the ref that it spells. Where the clone does not have
  that very ref, it is no commit, whatever else git would take it for.
- A name of the form of a whole ID, 40 or 64 hexadecimal digits, has to be that commit: a
  tag or a branch of such a name, and the ID of an annotated tag, are refused.
- What `git describe` prints, such as `v1.2-3-gabc1234`, a path behind a colon, as in
  `main:dir`, and a date or `@{upstream}` behind a ref that is named in full, as in
  `refs/heads/main@{yesterday}`, are no names here.

Name the commit by its ID, or the branch as `origin/NAME`. The error says where the name
was looked for. See [the life of a change](../usage.md).

Upgrading from v0.5.0 or older: where a plan, an apply, a rollback, reconcile, or recover
looks back at a commit that landed, and the backend block of that commit cannot be read,
the earlier configuration now counts as not known. So the state keeps an entry that
would have been compared before, or the command asks for `-accept-loss` for its
address. That is so for a block that does not parse, one that names a local or a
variable that is not there, a value of a tfvars file that is an expression, and a file
that leads nowhere. No command fails for it that worked. And the message of
`PLAN_CHANGED` from a rollback, and from `reconcile -apply`, now says "Nothing was
reserved or applied" and "Nothing of it was reserved or applied", as that of an apply
does; a program reads the code and not the message.

Upgrading from v0.5.0 or older, if a step after the action reads `FETCH_HEAD` or a ref
that a fetch of the action left: the action now fetches the base branch into
`refs/remotes/origin/NAME` and writes nothing else. No tag, no other ref, and, with git
2.29 or newer, no `FETCH_HEAD`. Fetch in a step of your own what a later step needs.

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
[policy-aws.md](../policy-aws.md) has the keys of every type.

Upgrading from v0.2.8 or older: **before a scope can switch to
[strict mode](rollback-and-reconcile.md#strict-mode), every job that uses its coordinator should have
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
[Rules to keep](rules-to-keep.md#rules-to-keep).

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
