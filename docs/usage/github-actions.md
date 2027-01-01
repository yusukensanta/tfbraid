# GitHub Actions

Part of [Using tfbraid](../usage.md). The action, and the workflows to copy.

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

Before `plan` and `apply`, and before `land`, `recover`, and `rollback` with `base`, the action fetches the
base branch when the base is
a branch of `origin`, such as `origin/main`, which it is by default for a pull
request. The checkout of a job can be minutes old by then, and tfbraid refuses
a base commit from before a change that has landed (`STALE_BASE`, see
[a base branch that is behind](troubleshooting.md#a-base-branch-that-is-behind)). The fetch uses
the credentials that `actions/checkout` left in the clone; with
`persist-credentials: false` on a private repository it fails, the action
prints a warning and goes on, and tfbraid decides. A base that is a commit or
a local branch is not fetched.

In a job for a pull request, tfbraid reads `.tfbraid/config.yaml` and the settings
of AWS from the base of the pull request, also for the commands that have no
`base` or are given none: status and export, and land and reconcile without
`base` ([Settings in the repository](settings.md#settings-in-the-repository)). The checkout of
such a job has that branch only with `fetch-depth: 0`, so the action fetches it
before these commands, too. A fetch that fails is a warning where the clone has
the branch, and the settings are read from it as the clone has it. Where the clone
has none, the step fails before tfbraid is started. In a clone with
`fetch-depth: 1` the fetch brings the history of the base branch along.

That is for a run on `pull_request`, the only event that the action runs on for which
GitHub sets `GITHUB_BASE_REF`. In a run for another event that checks the change out,
tfbraid reads these settings from what is checked out, as before: a run for
`merge_group`, a run for `issue_comment` that checks out the head of the pull request,
and a run by hand (`workflow_dispatch`) on the branch of a pull request. Pass `base`
with the base branch, as `origin/main`, to land, reconcile, recover, and rollback there,
and run status and export in a job that checks out the base branch. This is from
GitHub's documentation, and was not tried with these events.

Before `land`, the action also fetches the head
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
| `command` | all | `plan`, `apply`, `land`, `status`, `reconcile`, `export`, `recover`, `rollback`, `comment`, `approval`, or `merge` |
| `working-directory` | plan, apply, land, status, reconcile, export, recover, rollback | the root module, default `.` |
| `coordinator` | plan, apply, land, status, reconcile, export, recover, rollback | `s3://bucket/prefix`, `gcs://bucket/prefix`, `azblob://account/container/prefix`, or `postgres://host:port/database/schema`; default `$TFBRAID_COORDINATOR`, then the file, then by the backend |
| `engine` | plan, apply, land, reconcile, recover, rollback | the binary; default: `$TFBRAID_ENGINE`, then `engine` of the file, then `terraform` or `tofu`, whichever is installed |
| `inputs` | plan, apply, reconcile, rollback | files and directories that the plan needs and git does not track, one path on each line, relative to `working-directory`; they add to `inputs` of the file |
| `base`, `head`, `pr` | plan, apply | default: those of the pull request |
| `base` | plan, apply, land, reconcile | a commit, or the base branch. Written as `origin/main` (or `remotes/origin/main`, `refs/remotes/origin/main`), it is the branch of origin: plan, apply, and land fetch it first, and that fetch changes no other ref and not `FETCH_HEAD` (git 2.29 or newer; with an older one it writes `FETCH_HEAD`, and the log says so). `origin/HEAD` and other symbolic refs are not fetched: name the branch. Land takes only that form or the whole ID of a commit, with `tx` only that form, and ends with an error for anything else, as `main`, `origin/main~1`, `FETCH_HEAD`, or a tag, and where the fetch fails: it records the commit of the base branch as origin has it now. The whole ID of a commit, of the length that the IDs of the repository have, is taken as what the workflow says the base is, and is not checked to be on a branch. For plan, apply, and reconcile every other value is passed to tfbraid as it is, with nothing fetched, and means what it means for `-base` of tfbraid: the bare name `main` is the local branch if the clone has one, else the branch of origin as the clone has it, which may be old; never the branch of origin are a name of capital letters, digits, `_`, and `-` only, such as `FETCH_HEAD`, a name that begins with `refs/`, `heads/`, `tags/`, `remotes/`, or a remote, and what begins the ID of an object. A bare name that a tag or another ref has on another commit is refused, so whoever can push a tag or a branch of the name of the base can make the step fail, and cannot choose the base: write `origin/main`, or the ref in full, as `refs/heads/main` |
| `head` | apply with `digest` | required: the commit that the approved plan was made of, with all 40 or 64 digits of its ID. No default, and no name: a branch, `HEAD`, and the head of the pull request can be another commit by now |
| `base` | reconcile | the commit that is compared; default `HEAD` |
| `base` | land | the commit to record as the one of the base branch that has the change (`-base`); default `HEAD`. Set it where the checkout of the job is not the base branch. With `tx` it is required, only in the form `origin/NAME`, and not a branch whose name begins with `tfbraid-rollback-`: write it into the workflow, and take it from no input of the run |
| `base` | recover | the base branch, whose settings and backend recover goes by (`-base`); default: what is checked out. Like land, it takes only `origin/NAME`, which is fetched first, or the whole ID of a commit |
| `base` | rollback | the base branch as it is now, which the rollback applies without the change of the transaction (`-base`); default: what is checked out. Like land, it takes only `origin/NAME`, which is fetched first, or the whole ID of a commit |
| `tx` | recover, rollback | required: the ID of the transaction, letters and digits. See [recover by hand](#recover-by-hand) and [roll back by hand](#roll-back-by-hand) |
| `tx` | land | in place of `pr`: the ID of the transaction to land, for one that has no pull request, which is a rollback. Only in a run started by hand or through the API, with `base`, and without `unfinished` and `unmerged`. The action passes `-checked` with it: a landing that the clone cannot check is refused. See [land a rollback by hand](#land-a-rollback-by-hand) |
| `apply-base` | reconcile | `true` applies the base branch where a resource is not as it wants it (`-apply`); without `digest` and `auto-approve` the repair is only planned |
| `unfinished` | land | `true` lands a transaction whose apply did not finish (`-unfinished`). For a run that a person starts for one transaction. Refused with `tx` |
| `unmerged` | land | `true` lands although the base branch does not have the change that was applied (`-unmerged`). For a run that a person starts for one transaction. Refused with `tx` |
| `skip-outputs` | land | `true` releases without bringing outputs up to date (`-skip-outputs`) |
| `digest` | apply, reconcile with `apply-base` | the plan digest that was approved; for apply together with `head`. Apply needs it or `auto-approve`: without either, a digest of white space alone included, the action refuses with exit code 1 before it runs the command, and nothing is planned. Give the digest of the approved plan, which `command: plan` made in a job without the credentials of an apply. `tfbraid apply` at a command line [answers such a run with the digest](../usage.md); the action does not, since that plans the head of the pull request in the job of the apply |
| `digest` | rollback | the digest of the plan of the rollback, `sha256:` and 64 digits, as a run without it gave it as its output. Without it the rollback is planned and nothing is applied; with it that plan is applied, and no other |
| `auto-approve` | apply, reconcile with `apply-base` | `true` applies whatever the plan is. Together with `digest` tfbraid ends with an error, and nothing is planned. A rollback is refused with it: the action applies one by its digest only |
| `wait` | apply, rollback | how long to queue, such as `15m`. Nothing is waited for where a transaction in the way is QUARANTINED: the step ends at once, with `recover` as the next action |
| `actor` | apply, land, reconcile with `apply-base`, recover, rollback | `kind:name`; default: the login that started the workflow, as `human:NAME`, or as `agent:NAME` where the login ends in `[bot]` |
| `isolate` | plan | `true` runs the engine apart from the job (`-isolate`): see [a plan that is kept apart](#a-plan-that-is-kept-apart). Default `false`; anything else than these two is an error |
| `isolate-env` | plan with `isolate` | names of variables that the engine is given as well, one on each line (`-isolate-env`). A name, never a value |
| `isolate-file` | plan with `isolate` | files and directories that the engine can read as well, one absolute path on each line (`-isolate-file`) |
| `isolate-credentials` | plan with `isolate` | `true` gives the engine AWS credentials of its own (`-isolate-credentials`), from the three variables `TFBRAID_ISOLATED_AWS_*` in `env` of the step. Default `false`; anything else than these two is an error |
| `accept-loss` | plan, apply | addresses of resources that were not found and whose loss a person accepts, one on each line (`-accept-loss`): see [a loss that a person accepts](#a-loss-that-a-person-accepts). For reconcile and rollback it is by hand only: the action refuses the input, and a person runs `tfbraid reconcile -accept-loss` or `tfbraid rollback -accept-loss` at a machine |
| `github-token` | plan, apply, land | default: none, and no comment is written. With a token the job that ran tfbraid writes the comment itself: see [one job with a token](#one-job-with-a-token) |
| `github-token` | status, reconcile, export, recover, rollback | writes nothing. As for every command that installs tfbraid, the step that downloads a release reads its attestation with it; default: the token of the job |
| `comment` | plan, apply, land | with a `github-token`: `false` writes no comment, and the step that runs tfbraid is then given no token |
| `about` | comment | the command whose report is posted: `plan` (the default), `apply`, or `land`. The report must say the same |
| `report-file`, `comment-file` | comment | the two files of the job that ran tfbraid, its outputs `report` and `comment-file`, as that job uploaded them: download them into a new directory of the runner. Neither a file nor a directory on the way to it may be a symbolic link |
| `comment-author` | plan, apply, land, comment, merge | the login that the token writes comments as; default `github-actions[bot]`, the token of a job. Only a comment of this author is replaced |
| `approval-comment` | comment about a plan | `true` says that a comment approves the plan: the first paragraph then ends with the line to copy. Not together with `environment`; default `false` |
| `head` | comment | required: the commit that the report is about, with all 40 or 64 digits, from the event or from what the workflow was given. Never from the report |
| `pr` | comment | default: the pull request of the event |
| `pr` | land | the pull request whose transaction lands, as `owner/repo#number`; default: the pull request of the event. A run on a push or one that a person starts has none: without `pr` the step then ends with an error and lands nothing. Land takes `pr` or `tx`, and not both |
| `working-directory` | comment | the root module that the report is of, as the job that ran tfbraid had it: each root module has a comment of its own, and this names which one is replaced. Nothing is read there |
| `working-directory` | merge | as for comment: it names which comment on a refusal is replaced. Nothing is read there |
| `github-token` | comment | required: a token with `pull-requests: write` |
| `environment` | comment about a plan | the environment whose reviewers approve the apply, where a later job of the same run applies. The first paragraph then has the digest and the link to the run |
| `environment` | approval after a review | required: the environment that the job names, written as in the settings |
| `head`, `pr` | approval after a review | required: the commit that was planned, by its full ID, and the pull request |
| `environment`, `pr` | approval by a comment | refused: the comment is on the pull request, and no reviewers are asked |
| `plan-workflow` | approval by a comment | required: the file name of the workflow that plans, such as `tfbraid-plan.yml`. Refused after a review |
| `merge-method` | approval by a comment | the method that the workflow merges with after the apply, `merge`, `squash`, or `rebase`; nothing where it does not merge. A comment that approves a merge is an approval only with this method. The line of the apply alone is one in any case. Refused after a review |
| `head`, `digest`, `actor` | approval by a comment | what an earlier job of the same run found: the outputs `commit` and `digest`, and `human:` with the output `approver`. All three or none; they have to be the same again |
| `base` | approval | required: the branch that pull requests are applied for, as `main` or `origin/main` (or `remotes/origin/main`, `refs/remotes/origin/main`), which are the same branch. A branch that is itself called `origin/main` is `origin/origin/main` |
| `merge-method` | comment about a plan | `merge`, `squash`, or `rebase`, where the run also merges the pull request after the apply: see [merge and land in the same run](#merge-and-land-in-the-same-run). The first paragraph then says so, or why the run will not merge. Needs `environment`, or `approval-comment`: then the paragraph has a second line to copy, which approves the apply and the merge with this method, see [approve the merge with the comment](#approve-the-merge-with-the-comment) |
| `self-approval` | approval | `true` also takes the approval of who started the plan, opened the pull request, or pushed to its branch; default `false` |
| `github-token` | approval after a review | required: a token with `actions: read`, `contents: read` for who pushed to the branch, and `pull-requests: read` |
| `github-token` | approval by a comment | required: a token with `actions: read`, `contents: read` for the list of approvers and for who pushed to the branch, and `pull-requests: read` |
| `head`, `pr`, `base` | merge | required: the commit that was applied, by its full ID, the pull request, and the branch, as for approval |
| `merge-method` | merge | required: the output `merge-method` of the comment that asked for the approval. After an approval by a comment, the method that the workflow names, which the comment has to name as well |
| `digest`, `plan-workflow`, `self-approval` | merge after an approval by a comment | `digest` is required: the plan digest that was applied, the output `digest` of the comment about the apply. The other two are as for the approval, which the command asks about again. After a review, in a run on `workflow_run` or `workflow_dispatch`, the first two are refused, and so is every value of `self-approval` but `false` |
| `github-token` | merge | required: a token with `contents: write` and `pull-requests: write`, the second for the comment on a refusal. The token of the job, or of a GitHub App that may bypass no rule; never that of an administrator |
| `fail-on-blocked` | plan, apply, land, status, reconcile, export, rollback | default: `false` for plan, `true` otherwise. A plan with `SETTINGS_IN_REPOSITORY` or `BASE_NOT_CLEAR` fails whatever it says. A rollback without `digest` whose plan waits for its approval does not fail the step by default: see [roll back by hand](#roll-back-by-hand) |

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
command that they are not for. For reconcile the refusal of `accept-loss` says
where it is done instead: by hand, at a machine.

One input is used by a command only with another one: `actor` with reconcile
counts for what `apply-base` applies. Without `apply-base` nothing records who
asked, and the action warns in the same two places:

```
tfbraid: warning: the command reconcile does not use the input actor without apply-base
```

**What the command line has and the action does not.** The action passes what
its inputs say, and nothing else. This is all that `tfbraid` takes at a
machine, or in a step that runs the binary itself, and that no input reaches:

| Command | Not in the action | Instead |
|---|---|---|
| plan | nothing | |
| apply | `-tx`, `-lease`, `-keep-state`, `-allow-untested-engine` | without `-tx` an apply continues the PARTIAL transaction of the pull request by itself. `keep_state` and `allow_untested_engine` of [the settings](settings.md) of the base branch count in the action too |
| land | `-checked` | the action gives it with `tx`, and no input sets it for a landing by pull request |
| status | `-actor`, `-pr`, `-since` | the action lists what holds or waits. For the transactions of an actor or a pull request, run `tfbraid status` yourself |
| reconcile | `-dry-run`, `-accept-loss`, `-keep-state`, `-allow-untested-engine` | the two settings count as for apply. A loss is accepted by a person at a machine |
| export | `-since`, `-format` | the action exports the last 28 days as JSON. For another window or for Prometheus, run `tfbraid export` yourself |
| recover | `-release`, `-state`, `-show`, `-forget-base`, `-input` | at a machine: see [recover by hand](#recover-by-hand). Recover takes the inputs that the transaction recorded |
| rollback | `-auto-approve`, `-accept-loss`, `-keep-state`, `-allow-untested-engine` | the action applies a rollback by its digest only. A loss is accepted at a machine: see [roll back by hand](#roll-back-by-hand). The two settings count as for apply |
| mode, show, version | the whole command | at a machine, or in a job that installs `tfbraid` itself: the action leaves no binary in `PATH` |

Every command that the action runs has `-json`, and every one but export has
`-markdown`, which the action sets itself: its outputs `report` and
`comment-file` are those files. The other way round,
`comment`, `approval`, and `merge` are commands of the action alone, with no
command of `tfbraid` behind them. A test holds this table against the options
of the binary and against `action/inputs.txt`.

Outputs: `result`, `exit-code`, `digest` (for an approval by a comment, the one that
was approved), `commit` (for plan and apply, the
commit that was planned: with `digest`, what an approval names; for approval,
the commit that was approved), `revert-commit` (for rollback, the commit that
it applies where the base branch has the change. A run that only plans and
a run that was refused have it, too: use it only where `result` is `ok`,
see [roll back by hand](#roll-back-by-hand)), `transaction`, `report` (path of the JSON),
`comment-file`, `approvable` (for a comment with `environment` or
`approval-comment`: whether there is something to approve), `merge-method` (for a
comment that says that the run merges: how; for an approval by a comment that also
approves a merge: its method, and empty where the comment approves the apply alone), `committed` (for a comment about an
apply: whether the change is applied), `approver` (for approval: the login of who
approved), for merge `merged` and `merge-commit`, and, after a refusal of a merge or
of an approval, `refusal`: why, in one word. The words of a merge are under
[merge and land in the same run](#merge-and-land-in-the-same-run), and those of an
approval are with `command: approval` below.

**A plan that was not made fails the step.** Where `tfbraid plan` answers
`blocked` with `SETTINGS_IN_REPOSITORY` or `BASE_NOT_CLEAR`, nothing was
planned, and the step fails with exit code 3, also with `fail-on-blocked` set to
`false`. The outputs, the report, and the comment are as for any blocked plan, so
a later step or job that is to read them needs `if: ${{ !cancelled() }}`. Every
other `blocked` of a plan follows `fail-on-blocked`, which is `false` by default
for plan: there the result says what stands in the way of an apply.

**Where the action refuses before it runs the command**, as for a shallow clone,
a `base` of another form, an apply without `digest` and without `auto-approve`,
or a `tfbraid` that an earlier step installed and that is too old, the step fails with exit code 1. The outputs `result` is `error` and
`exit-code` is `1`, and for plan, apply, land, status, reconcile, recover, and
rollback the outputs `report` and `comment-file` are files as after any error,
with what was wrong in the field `error` of the report. The log of the step has
the same and, where there is more, the rest. For export, and for a `command`
that is none, there are no files. An input that no step takes, such as `isolate`
with `apply`, is refused earlier and gives no outputs, and neither does a step
that ends in another way: a failed install or build of `tfbraid`, a variable that
is not set, a signal, or a timeout.

**A head that is not the approved commit fails the step.** A head of an apply
with `digest` that is empty or no whole ID of a commit is not refused by the
action but by `tfbraid`: the report is `blocked` with `PLAN_CHANGED` and the next
action `reapprove`, without `head_sha` and without a transaction, and the step
fails with exit code 3, also with `fail-on-blocked` set to `false`. A
`PLAN_CHANGED` for a plan that is not the approved one follows `fail-on-blocked`.
In a job with `github-token` and a pull request, the refusal of a head replaces
the comment of the apply on the pull request with its own text.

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
that ran it, not this one. A call to GitHub that gets no answer is ended, after
30 seconds, or 120 for the list of the comments, and the step fails where the
comment was not written for that: whether GitHub took it is then not known.
The files of the pull request, which this command and a merge ask for page by
page, get 60 seconds together: without the list, the comment says that the run
will not merge, and a merge refuses.
In [one job with a token](#one-job-with-a-token), where the job that ran tfbraid
writes the comment itself, the same end is a warning in the log, and the step
ends as tfbraid did.

**A report that is longer than a comment can be** is cut, by this command and
by a job that writes its comment itself alike. GitHub takes 65536 characters,
and refuses a longer comment, so that the one of the run before would stay. The
action sends 64000 bytes at most, counting two more for each line, which is no
more than that however GitHub counts. It keeps whole lines from the beginning,
which have the marker, the result, and with this command the paragraph of the
workflow with the line to copy. Then one line says that the report is cut there,
and that all of it is in the summary of the run, with the link to it where the
runner names the run, and in the file of the output `comment-file`. Then comes the
end of the report as tfbraid writes it, from the line with the transaction and the
plan digest, which has the commit and the command of the apply. A block of code,
a `<details>`, or a comment of HTML that the cut leaves open is closed first, as
far as the action can tell, and what closes it counts as the lines do.

The end is kept only where the action follows every line of the report down to
it, and the end itself, finds the line with the transaction outside of every
block, and has an empty line right above it. Otherwise the end is left out, and
the line says so. The rule names what the action follows, and everything else
loses the end. It follows a block of code whose marks begin a line; text in
backticks that the same line closes, whatever is in it but a bar; four tags,
each alone on its line and written exactly so: `<details>`,
`<summary>…</summary>`, and `</details>`, with an empty line or another of them
below, and the marker of a comment of tfbraid; a link of the form
`[text](address)`, with an address that has no space, quote, bracket, `<`, `>`,
backslash, or backtick; and plain text. Text is plain if it has none of the
marks that can begin something else: a `<` before a letter, `/`, `!`, or `?`,
a backtick that the line does not close, a backslash, a `$`, a `[` or a `]`
without its other half, `]:`, a tab at the beginning of the line, a carriage
return or another control character. A block of code that is indented below a
list item or a block quote, or on the line of one, is not followed, and in the
end no line outside of a block of code may be indented by four spaces. Any of
the other things can be the beginning of something that goes on over several
lines and hides the lines in it, or shows them as code, and the action names
none of them. So a comment of HTML that is not the marker, a `<pre>`, a
`<details open>`, and a link with its title on the next line all leave the end
out, and so do text right below `<details>`, a `</details>` where none is
open, and an end right below a list item, a table, or any other line that is
not empty. A list item, empty or not, does not by itself.
The reports that the tests cut keep their end: the examples of the
specification, a plan with many addresses, and reports whose addresses and
names have tags, backticks, bars, quotes, brackets, and backslashes in them,
which tfbraid writes in backticks. A report with a message that has one of the
marks above outside of backticks would lose its end, with the note. The summary
of the job is not cut.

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
So somebody for whom a workflow pushes is not counted as one who pushed, and
may approve what is their own change in effect: where a workflow pushes to
branches of pull requests, see who can make it do so. A later version is to
refuse an approval where the token of a job pushed
([#271](https://github.com/yusukensanta/tfbraid/issues/271)).
Whoever has to be
held back is not made a reviewer, or is not given write access. And **a token
that acts for a reviewer can approve as that reviewer**: GitHub records the
person, and nothing tells the two apart. So give such a token to no agent and to
no job.

Otherwise, and also if GitHub gives no answer, or one that it cannot read, it
fails with exit code 1 and gives no output but `refusal`, and the steps after it do not
run: do not give it `continue-on-error`, and no later step an `if` with
`always()`. A question that GitHub does not answer within 30 seconds, or within
120 where it is a list of several pages or the plan of an approval by a comment,
is ended and counts as no answer. It installs nothing.

A step that the runner stops, where the run is cancelled or its time is over,
ends its question to GitHub, gives the output `refusal` with `error`, and ends
with exit code 143 or 130. Whatever ends the step, it has the outputs of an
approval and exit code 0, or `refusal` alone and another code, and never both
or a part of them: once it writes the outputs of an approval, it is not stopped
any more. Three cases have no output at all: a signal that ends the process
before the script has said how it ends, which its first lines do; a signal that
no script can catch (KILL); and a stop under a bash before version 4 whose `sh`
does not say which process started it, where the script cannot tell itself
from a copy that it has just started. The step then fails by the signal, so a workflow
takes a failed step without `refusal` for a refusal as well. A step without a
standard output approves nothing and gives `refusal` with `error`. The tests
of this send the signals themselves, on Linux. It has not run on macOS, whose
bash is 3.2, or in a run that a runner of GitHub cancelled.

The other steps of the action are their scripts as well, and do nothing of
their own when the runner stops them. The signal of a cancelled run (INT)
reaches the script: one that waits for a program at that moment, as the step
does that runs tfbraid, goes on when the program has ended, and one that is
between two programs ends at once and fails the step, without the comment or
the outputs that it had not yet written. What tfbraid itself gets from a
cancel is what it got before the steps were their scripts: the signal is for
the process of the step. One step does more: `command: merge` in a run on
`issue_comment`, while it asks about the approval again, see
[approve the merge with the comment](#approve-the-merge-with-the-comment).
Outside of that check, and on every other event, `command: merge` is stopped as the
other steps are: a signal that ends the script at once (TERM) while it waits for GitHub
to answer the request to merge can leave the step without outputs and the pull request
merged. An attempt of the job after it finds the merge and says so.

In a run on `issue_comment` the same command asks something else: whether the
comment that started the run is an approval, which is exactly
`tfbraid apply <commit> <digest>`, by somebody on the list
`.tfbraid/approvers.json` of the default branch. That line approves the apply alone.
With ` and merge with method <method>` after the digest, and nothing else, the line
approves the apply and the merge with that method: it is an approval only where
`merge-method` gives the step the same method, and the output `merge-method` then has
it. It takes `base`, `plan-workflow`
(the file name of the workflow that plans), `self-approval`, `merge-method`, and `github-token`, and
refuses `environment` and `pr`, which it does not use. `head`, `digest`, and `actor`
(`human:` and the approver) are what an earlier job of the run found, all three or
none, and have to be the same again. Its outputs are `approver`, `commit`, and
`digest`. It needs `unzip`, as the runners of GitHub have it. The workflow is under
[Approve with a comment](#approve-with-a-comment).

In a run on another event, such as `workflow_dispatch`, it refuses. The workflow under
[Comment and apply](#comment-and-apply) uses it after a review, and
[ADR 0009](../adr/0009-approval-on-github.md) has the reasons.

**If it does not approve,** the step fails with one error, which says why in a
sentence, and the output `refusal` has the same in one word, for both ways of
approving. The word is for a workflow or an agent that decides what to do next;
it changes nothing about the refusal. To read it, give the step an `id` and a
later step `if: failure()`: that step must not apply anything. "Approve again"
is, after a review, to run the plan again, which makes a new run to approve, and
with a comment, to write the line as a new comment.

| Word | Why | What to do |
|---|---|---|
| `not-approved` | after a review: GitHub started the job and has no approval of the run for the environment. It has no required reviewers, was never made, or is named in another way | set the reviewers and plan again; where there can be none, [apply by hand](#apply-by-hand) or [approve with a comment](#approve-with-a-comment) |
| `rejected` | after a review: a reviewer rejected the run | plan again when the change is ready |
| `skipped` | after a review: an administrator started the job past the rules of the environment | plan again, and let a reviewer approve |
| `undecided` | after a review: GitHub has an entry for the environment that is neither an approval nor a rejection | plan again |
| `self` | the approver started the plan, opened the pull request, or pushed to its branch | someone else approves; `self-approval: "true"` where one person works alone |
| `job` | the plan was started, or the pull request opened, by `github-actions[bot]`, and nobody can tell who is behind it | let a person push or open the pull request; or `self-approval: "true"` |
| `who` | GitHub names no person where one is needed: as the approver, the author of the comment, who started the plan, who opened the pull request, or who made a push | for a push, open a pull request from a new branch; otherwise a person approves, as a user and not through an app |
| `moved` | the approved commit is not the last one of the pull request any more | approve the plan of the last commit |
| `closed` | the pull request is not open | nothing is applied before a merge of a closed pull request |
| `fork` | the pull request or its plan is from another repository | a fork is not applied |
| `base` | the pull request is not for the branch that `base` names | give `base` the branch, or point the pull request at it |
| `pushes-long` | the branch has more than 1000 pushes, with earlier branches of its name | open a pull request from a new branch |
| `pushes-incomplete` | the list of who pushed to the branch is empty, lacks the approved commit, or lacks a part | approve again if the push was just now; if it stays so, open a pull request from a new branch |
| `form` | by a comment: the comment is not exactly the line that the comment of the plan shows | copy the line, and write it alone as a new comment |
| `app` | by a comment: the comment was written through an app that acts for its author | write it in the browser |
| `not-listed` | by a comment: the author is not on `.tfbraid/approvers.json` of the default branch, or is there under another login | someone on the list approves, or the list is corrected by a pull request |
| `approvers` | by a comment: the list is empty, has a key twice, or cannot be read | correct the list on the default branch |
| `edited` | by a comment: the comment was edited after it was written | write a new comment |
| `no-plan` | by a comment: GitHub has no plan of this commit for the pull request by the workflow of `plan-workflow`, or the plan left no report that GitHub still keeps | plan again, and approve that plan |
| `running` | by a comment: a plan of the commit has not ended | wait for it, read it, and write a new comment |
| `digest` | by a comment: the digest is not that of the last plan of the commit | read that plan, and write the line of its comment |
| `method` | by a comment: the comment approves a merge, and the workflow does not merge, or merges with another method | write the line as the comment of the last plan shows it; for the apply alone, the line without the words about the merge |
| `plan-result` | by a comment: the last plan of the commit ended with nothing that can be applied | see the comment of the plan |
| `plan-report` | by a comment: the artifact of the plan is not the report of tfbraid for this commit, or is larger than one | plan again; see that the workflow uploads the report as the example does |
| `again` | the run was started again, and an approval counts for one attempt | approve again |
| `timeout` | GitHub did not answer a question in time, and it was ended | approve again |
| `unavailable` | GitHub gave no answer, or not all of a list: the token may lack a permission, or the list of approvers is not there | see the permissions of the job (`actions: read`, `contents: read`, `pull-requests: read`), then approve again |
| `unreadable` | an answer of GitHub, or the event of the run, has a form that is not known | approve again; if it stays so, it is a fault to report |
| `event` | the run is on an event that the command does not work on, or the comment is on an issue, or it was not new | correct the workflow: `workflow_run`, or `issue_comment` with `types: [created]` |
| `input` | an input is missing, has another form, is not for this way of approving, or does not fit the event of the run | correct the workflow, as the error says |
| `runner` | the runner lacks what the command needs: `unzip`, the ID of the run or of the repository, or a `wc` that says how long an answer of GitHub is | use a runner of GitHub, or install what the error names |
| `error` | the script ended without an answer, or the runner stopped the step | where the run was cancelled or took too long, approve again; otherwise it is a fault to report. Nothing was approved |

**`command: merge`** merges the pull request whose change was applied, at that
very commit or not at all, by the rules of the branch. It installs nothing,
checks nothing out, and is for a job of its own, because the job that applies
runs code of the pull request and must not hold a token that may merge. The
workflow is under
[merge and land in the same run](#merge-and-land-in-the-same-run).

In a run on `issue_comment` the apply was approved by the comment that started the
run, and the command merges only if that comment approves the merge as well, with
the method of the step. It asks GitHub about the comment itself, with every question
of `command: approval` and the answers as they are at that moment, and takes
`digest`, `plan-workflow`, and `self-approval` for it. A comment that approves the
apply alone is never merged. The workflow is under
[approve the merge with the comment](#approve-the-merge-with-the-comment).

`command: export` gives the numbers of [Measuring](measuring.md#measuring) for the last 28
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

### A plan that is kept apart

[Running the engine apart](isolation.md#running-the-engine-apart) says what `-isolate` does, and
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
[other credentials for the engine](isolation.md#other-credentials-for-the-engine) has the example.

### A loss that a person accepts

A plan that stops with `STATE_DRIFT` says that a resource was not found, and that it may
be where its provider looked before. Look there first:
[a resource that is not found](troubleshooting.md#a-resource-that-is-not-found) says how. To go on all the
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
[the trial of this repository](../../e2e/approval/README.md), and with the merge and
the landing after it in [another](../../e2e/merge/README.md). A landing on a push and an
[apply by hand](#apply-by-hand) ran in [a third](../../e2e/land/README.md), the landing without
its environment. An [approval by a comment](#approve-with-a-comment) ran in
[a fourth](../../e2e/approval-comment/README.md), and
[the merge after an approval by a comment](#approve-the-merge-with-the-comment) in
[a fifth](../validation/2026-12-assumptions.md#the-merge-after-a-comment-on-github), with the method `squash`. All were without a cloud and with OpenTofu. **These were written and not run on GitHub:**
[land](#land) by hand, [recover by hand](#recover-by-hand),
[roll back by hand](#roll-back-by-hand),
[reconcile](rollback-and-reconcile.md#reconcile),
[one job with a token](#one-job-with-a-token), and the examples for `isolate`,
`isolate-credentials`, and `accept-loss`.
[docs/validation](../validation/2026-12-assumptions.md#the-example-workflows-on-github)
has the runs, and what each assumption about GitHub rests on. The action itself is tested before every release with a local
coordinator, for plan, apply, land, status, a reconcile that finds nothing,
export, a comment that is posted to a stand-in, a plan with `isolate` on Linux, and
its refusal on macOS. Every action in them is
pinned to a commit, with its version beside it: do the same in yours, and for
this action too.

## Whom a workflow can trust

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

### The subject of your token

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
form, with an environment in [its trial](../../e2e/trial/README.md) and on `pull_request`.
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

## Plan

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
[finding out what happened](measuring.md#finding-out-what-happened)).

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

## Comment and apply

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
      # The pull request, where GitHub names it, for a run of a branch of
      # this repository, and only if its last commit is the one that was
      # planned. A draft is commented and not offered.
      - id: pr
        env:
          GH_TOKEN: ${{ github.token }}
          NUMBER: ${{ github.event.workflow_run.pull_requests[0].number }}
          HEAD: ${{ github.event.workflow_run.head_sha }}
          HEAD_REPOSITORY: ${{ github.event.workflow_run.head_repository.full_name }}
        run: |
          if [ "$HEAD_REPOSITORY" != "$GITHUB_REPOSITORY" ]; then
            echo "the run is not of a branch of this repository: nothing is posted"
            exit 0
          fi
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

**The checkout of a job that applies, recovers, or rolls back** leaves the token
of the job in the clone, as `actions/checkout` does by default, where the code
of the configuration can read it; with `contents: read` it can read the
repository and no more. The action needs it to fetch the base branch of a
private repository, and git needs it for files in Git LFS. Set
`persist-credentials: false` on the checkout where the repository is public,
or where neither is needed: in a private repository an apply then warns and
goes on with the base branch as the clone has it, and a recover or a rollback
whose `base` is `origin/NAME` fails.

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
[a pull request that was merged before it was applied](troubleshooting.md#a-pull-request-that-was-merged-before-it-was-applied).

## Merge and land in the same run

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

This ran on GitHub in [a trial](../../e2e/merge/README.md) with each of the three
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
| `conflict` | the text conflicts with the base branch | resolve it, which makes a new commit: [a pull request that changed after its apply](troubleshooting.md#a-pull-request-that-changed-after-its-apply) |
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
| `unreadable` | an answer of GitHub is missing or not known; or it did not give the whole list of the files, as with 3000 or more; or, after the review of an environment, the job has no directory that it can write the answers to (`RUNNER_TEMP`), and asked nothing about the pull request | look at the files, and merge by hand; for the directory, see that `RUNNER_TEMP` names one that the job can write to |
| `event` | the run is on an event that the command does not take (below). GitHub is asked nothing, so there is no comment on the pull request: the log and the summary of the run say it | let the workflow merge in a run that the command takes, and merge this pull request by hand |
| `error` | after an approval by a comment: the runner stopped the step while it asked about the approval again. Nothing was asked to be merged, and there is no comment | look at the pull request, and merge by hand if it is to be merged |
| `apply-only` | after an approval by a comment: the comment approves the apply alone | merge by hand |
| `method` | after an approval by a comment: the comment approves a merge with another method than the job has | merge by hand, with the method that was approved; and give the workflow of the plan and this one the same `merge-method` |
| `approval` | after an approval by a comment: asked again by this job, the approval does not stand. The comment was edited or deleted, its author is not on the list any more, a plan of the commit was started again, or another check of `command: approval` refuses: the error before it in the log says which, and the sentence names its word. Or the commit, the digest, or the pull request that the job was given is not that of the comment. Or the job has no directory that it can write the answer of the check to (`RUNNER_TEMP`), or cannot remove the file of that answer | see the table of `command: approval` for the word. If the pull request is to be merged all the same, a person merges it |

**The event of the run says which approval the apply had,** and `command: merge` takes
three events. On `workflow_run`, as in the workflow above, and on `workflow_dispatch`,
as in a workflow to [apply by hand](#apply-by-hand) that names an environment, the
approval was the review of the environment, and the command merges as this section
says. There it checks no comment and no approval itself: the review of the environment
is the approval, so a job that merges on these events must come after a job that an
environment with required reviewers holds back, as `merge` comes after `apply` in the
workflow above. On `issue_comment` it merges only where the comment of the run
[approves the merge](#approve-the-merge-with-the-comment). On every other event, such as
`pull_request`, `pull_request_target`, `pull_request_review`,
`pull_request_review_comment`, `discussion_comment`, or `push`, and where the runner
names none, it refuses with `event` before it asks GitHub anything, and merges nothing:
there, nothing says which approval there was. A reusable workflow has the event of the
workflow that calls it.

**If somebody else asked GitHub to merge a moment before,** the command waits for
that request and makes none of its own. If the pull request is then merged at the
applied commit, the landing follows. Where that request was not as this one would
have been, such as with another method or past a rule, a warning and a comment on
the pull request say in what it differed.

**If the run ends in between.** Merged and not landed, nothing starts a landing by
itself, and the transaction goes on blocking others: `tfbraid status` lists it.
"Re-run failed jobs" on the page of the run is the way. A second attempt never
merges, but it finds the merge that is there, and the landing follows. The
workflow to [land](#land) by hand does it as well. Where the pull request is merged
already, at the commit that was applied, the command says so and asks nothing about
the comment, in a first attempt as well: so the job that merges needs the jobs of the
approval and of the apply, as the example has it, and is never started by a comment
alone ([#278](https://github.com/yusukensanta/tfbraid/issues/278)). "Re-run all jobs" does not
help: the approval counts for one attempt.

**A job that is skipped says nothing.** If the job `applied` fails, for example
because GitHub did not take its comment, the change can be applied all the same,
and the jobs `merge` and `land` are skipped without a word on the pull request.
That is on purpose: what the workflow could not tell the reviewers, it does not
act on. The page of the run shows `applied` as failed. Look with `tfbraid status`.
If the transaction is COMMITTED, merge by hand, and the workflow [Land](#land)
follows on the push. Running the failed job again posts the comment, and then the
merge refuses with `again`.

## Approve with a comment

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
in [Reconcile](#reconcile). They count on the reviewers of the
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
their settings say so. The output `refusal` of the step has the reason in one word:
the table is with `command: approval` under [GitHub Actions](#github-actions). After a
refusal write a new comment.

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

**This run applies and does not merge.** After the apply, a person merges, and the
workflow [Land](#land) runs on the push. For a run that also merges and lands, see
[approve the merge with the comment](#approve-the-merge-with-the-comment) below.

What is said above about `concurrency` and about the merge goes for this apply, too.
This workflow ran on GitHub in
[a trial of this repository](../../e2e/approval-comment/README.md), without a cloud, in a
public repository, and with one person who approved their own change.
[ADR 0011](../adr/0011-approval-by-comment.md) has the reasons, and what is not known.

### Approve the merge with the comment

Decided on 27 December 2026: an approval by a comment can lead all the way, as
[an approval of an environment does](#merge-and-land-in-the-same-run), if the line that
is copied says so. There are two lines, and each is a whole comment:

```text
tfbraid apply <commit> sha256:<digest>
tfbraid apply <commit> sha256:<digest> and merge with method <method>
```

The first approves the apply alone, and never merges, in any workflow and with any
version of the action. Every comment that was written before the second line existed
is of that form. The second approves the apply and the merge of that commit with the
method that it names, `merge`, `squash`, or `rebase`, and nothing else is read from a
comment: no other words, letters, or spaces, and no method that is not one of the
three.

A repository shows the second line only if its workflows ask for it. To the step
`comment` of the plan's comment, beside `approval-comment`, add the method that your
repository allows:

```yaml
          merge-method: squash
```

The first paragraph of the comment then has both lines, each in a block of its own:
the one that also merges first, with what it leads to, and the one for the apply alone.
Where the commit changes [files that decide about later runs](#merge-and-land-in-the-same-run),
it has the line of the apply alone, and says that the run will not merge. Then use
this workflow in place of "tfbraid apply by comment", with the same method in it:

```yaml
name: tfbraid apply, merge, and land by comment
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
      # The method, if the comment approves the merge as well, and else nothing.
      merge-method: ${{ steps.approval.outputs.merge-method }}
    steps:
      - id: approval
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: approval
          base: main
          plan-workflow: tfbraid-plan.yml
          # What the job merge below merges with. A comment that approves a
          # merge with another method is refused here, before anything is applied.
          merge-method: squash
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
          merge-method: squash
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
    outputs:
      committed: ${{ steps.applied.outputs.committed }}
      digest: ${{ steps.applied.outputs.digest }}
    steps:
      # No checkout: this job runs nothing of the pull request.
      - uses: actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333 # v8.0.2
        with:
          name: tfbraid-apply
          path: ${{ runner.temp }}/tfbraid-apply
      - id: applied
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: comment
          about: apply
          report-file: ${{ runner.temp }}/tfbraid-apply/tfbraid-apply-report.json
          comment-file: ${{ runner.temp }}/tfbraid-apply/tfbraid-apply-comment.md
          head: ${{ needs.approval.outputs.commit }}
          pr: ${{ github.repository }}#${{ github.event.issue.number }}
          github-token: ${{ github.token }}

  merge:
    needs: [approval, applied]
    # Only what the report of the apply says is applied. The second half only
    # skips the job after a comment that approves the apply alone: it decides
    # nothing, since the step asks GitHub about the comment itself.
    if: needs.applied.outputs.committed == 'true' && needs.approval.outputs.merge-method != ''
    runs-on: ubuntu-latest
    timeout-minutes: 25 # the command ends by itself before that
    permissions:
      actions: read # for the check of the approval, as in the job approval
      contents: write # to merge; it reads the list of approvers with it, too
      pull-requests: write # to say it on the pull request if it cannot
    outputs:
      merged: ${{ steps.merge.outputs.merged }}
    steps:
      # The only step. This job has the strongest token of the workflow: no
      # checkout, and nothing that is installed. Unlike the job that merges
      # after a review, the step fetches one thing that the change could have
      # made: the report of the plan, from its artifact, which the check of
      # the approval reads.
      - id: merge
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: merge
          head: ${{ needs.approval.outputs.commit }}
          digest: ${{ needs.applied.outputs.digest }}
          pr: ${{ github.repository }}#${{ github.event.issue.number }}
          base: main
          # Written here, and taken from no job: the comment has to name it.
          merge-method: squash
          plan-workflow: tfbraid-plan.yml
          github-token: ${{ github.token }}

  # A merge with the token of a job starts no workflow, so the workflow "Land"
  # does not run for it. This is its job, in the same environment.
  land:
    needs: merge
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
          pr: ${{ github.repository }}#${{ github.event.issue.number }}
```

This ran on GitHub in [a trial](../validation/2026-12-assumptions.md#the-merge-after-a-comment-on-github), with the
method `squash`, without a cloud, in a public repository, and with `self-approval: "true"`
in the three steps that check, since one account pushed and approved. The comment
approved, the run applied, merged, and landed; a line with another method and a line with
a word more were refused before anything was applied; and a comment that was edited after
the apply stopped the merge. **Not tried on GitHub:** the methods `merge` and `rebase`
after a comment, a base branch with rules, an approver who did not push, and a private
repository. The scripts are tested for these with a stand-in for `gh`.

**What the job `merge` checks.** It does not take the word of the jobs before it. It
asks GitHub everything that `command: approval` asks, as the answers are at that
moment: the comment of the event is one of the two lines, by a person on the list of
the default branch, not edited or deleted since, not written through an app; its
author did not start a plan of the commit, open the pull request, or push to its
branch, unless `self-approval: "true"` is in this step as in the two others; the digest
is that of the last plan of the commit; the pull request is open, for `base`, and the
commit is its last one. Then, by itself: the line is the one that approves a merge;
its method is the `merge-method` of the step; its commit is `head`; its digest is
`digest`, which the report of the apply named as applied; and the comment is on the
pull request of `pr`. After that it does what every merge does: the first attempt of
the run only, no files that decide about later runs, no merge queue, and a request to
GitHub that names the commit and passes no rule.

**If the runner stops the job `merge`** while it asks about the approval, where the
run is cancelled or its time is over (TERM, INT), the step ends that check and its
question to GitHub, removes its file, and has `merged` `false` and `refusal` `error`,
with exit code 143 or 130. It has asked for no merge then, and writes no comment.
Outside of that check the step is stopped as the other steps are: it ends at once,
without the outputs that it had not yet written. Under a bash before version 4 whose
`sh` does not say which process started it, the step cannot tell itself from a copy
that it has just started: stopped during the check, it then ends with the code of the
signal and does nothing else: it has no outputs, the check ends by itself, and the
file of its answer stays in `RUNNER_TEMP`. The
tests of this send the signals themselves, on Linux.

**The method is in four places**, and they have to agree: the step `comment` of the
plan's comment, both steps `approval`, and the step `merge`. If you change it, a line
that was copied from an older comment is refused with `method`, before anything is
applied. Plan again, or write the line with the new method.

**A comment that approves the apply alone** applies, and the jobs `merge` and `land`
are skipped. If the job `merge` runs all the same, as in a workflow without that
condition, it refuses with `apply-only`.

**Each run answers the comment that started it**, and reads no other comment. A later
comment that approves the apply alone does not stop the run of an earlier one that
approves a merge. To take an approval back, edit or delete its comment: the next
check refuses it, and the job `merge` checks once more, before it asks GitHub to
merge.

What is said under [merge and land in the same run](#merge-and-land-in-the-same-run)
goes for this workflow as well: what to know before you add it, the words of a
refusal, and what to do if the run ends in between. The token of the job `merge`
needs `actions: read` here, which the other workflow does not.

## Apply by hand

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
[a pull request that changed after its apply](troubleshooting.md#a-pull-request-that-changed-after-its-apply)).
So look at the pull request before you approve an old run, or start a new one.
A merged pull request is refused by `check`, so an unfinished apply that is
continued after the merge is run by hand (see
[after a failed apply](troubleshooting.md#after-a-failed-apply)).

**What is left out.** [`command: approval`](#github-actions) asks GitHub what
was recorded, after the approval and before anything is checked out. This
apply has the job `check` and the environment in its place, and they do
less:

| The approval makes sure that | Apply by hand |
|---|---|
| the run answers a plan of the pull request, for that commit, and takes the digest from the report of that plan | nothing ties the run to a plan. The commit and the digest are typed; `check` looks at their form, and only the plan of the apply shows whether the digest is right |
| a user approved the run for the environment, and GitHub has no rejection, no administrator who skipped the wait, and no entry of an app for it | nobody asks GitHub. An environment without reviewers, and an administrator who skips the wait, let the run through |
| the approver neither started the plan, nor started it again, nor opened the pull request, unless the step has `self-approval: "true"` | not looked at. "Prevent self-review" keeps who started the run from approving it, and says nothing of who opened the pull request |
| the approver never pushed to the branch of the pull request, unless the step has `self-approval: "true"` | not looked at: a reviewer who pushed a commit can approve the apply of it |
| the pull request is open, for the base branch, and has the commit as its last, at the time of the approval | `check` looks once, before the wait for the approval, and not again |
| the run is the first attempt | the job `apply` can be run again, and `check` does not run again with it |

So the people who may approve this environment are trusted with all of it.
Where that is too much, use the approval on GitHub of
[Comment and apply](#comment-and-apply).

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
[finding out what happened](measuring.md#finding-out-what-happened)). The token of the
checkout stays in the clone, for the action to fetch the base branch with;
it can read the repository, which is nothing beside what this job holds
anyway.

With `digest`, `head` has to be the full ID of a commit. The action passes it
on as it is, also where it is empty, and `tfbraid` refuses anything else before
it reads or runs anything of a commit: `PLAN_CHANGED`, and the step fails. A
pull request from a fork is refused by the job `check`: after reading its
commit, someone who may write pushes that to a branch of the repository and
opens a pull request of it.

**Start one run for a pull request, and wait for its end.** The runs of one pull request
are a `concurrency` group. By GitHub's documentation, one run of a group goes on, one
more waits, and when a third comes GitHub cancels the one that waits. A run that waits
for its approval has begun and counts as the one that goes on. So of three that were
started, the second is gone, though nobody rejected it. This was read and not tried.

What is said above about `concurrency` and about the merge goes for this apply, too.

## Land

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
applied, is refused: see [a landing that is refused](troubleshooting.md#a-landing-that-is-refused).
A landing that is done while another transaction of the pull request is
QUARANTINED ends with exit code 4 and `IN_DOUBT`, and the step fails, whatever
`fail-on-blocked` says: the apply of a later commit was cut off, and the
summary names the transaction to recover. Run the job again after that.
`tfbraid status` shows what is applied and not landed.

The report is in the summary of the run. To have it on the pull request as
well, add the upload and a comment job as for the apply, with `about: land`
and, as `head`, the commit that the transaction was applied at, which the
report names; take it from the pull request through the API in the trusted
job, not from the report.

## Reconcile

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

One thing of reconcile is by hand only: `tfbraid reconcile -accept-loss <address>`,
which lets the state follow what the base branch finds for a resource whose object
may still be where the provider looked before
([what reconcile reports](rollback-and-reconcile.md#reconcile)). Somebody has to have looked there
first, and a run on a schedule has nobody. The action refuses the input
`accept-loss` with `command: reconcile`, and the message says so: a person runs it
at a machine, in a checkout of the base branch.

## Recover by hand

When the job of an apply died, its transaction keeps what it reserved, and the
report of a later plan or apply names `tfbraid recover <tx>` as the next
action ([a job that died](troubleshooting.md#a-job-that-died)). This workflow
runs it from GitHub, for one transaction, so that nobody needs a machine with
rights on the cloud for it.

After an apply that ended with `STATE_NOT_COMMITTED`, start it when the lease of the
transaction has run out, at the time that the finding names. Before that, recover
changes nothing and the step fails with the error that there is nothing to recover yet
([when the backend refuses the state](troubleshooting.md#when-the-backend-refuses-the-state)).

**Who may start it.** The action runs recover only in a run started by hand
or through the API (`workflow_dispatch`). Anyone who may write to the
repository can start such a run, and so can a program with a token, from any
branch, and then the file of that branch runs. So the event says little, and
the gate that counts is the environment, as for
[apply by hand](#apply-by-hand): the job names the environment of the applies,
whose reviewers approve each run and which lets only the default branch
deploy. Start it on the default branch.

A recover as a step behind the apply, in the run of a pull request, a comment,
a push, or a schedule, is refused: the step fails and tfbraid is not started.
This was decided. Such a step would recover with nobody between the apply
that failed and the state. So where a report says to run recover at once, as
for `IN_DOUBT` from an apply, that means from GitHub: start this workflow now,
and do not run the job of the apply again before it has ended.

**One group for each transaction.** The `concurrency` group has the ID in it,
so that a recover that waits for its approval is not cancelled by the recover
of another transaction, as it would be in one group for all
([apply by hand](#apply-by-hand) says how a group cancels). GitHub reads the
group as a name and runs it nowhere, so the input in it is not run as code.

**What the role needs.** The same role as an apply, and no other. Recover
changes no real resource, but it reads the resources of the transaction with
the providers of the commit that was applied, writes the state, and writes the
coordinator. It runs code of that commit, its providers and its modules, with
what the job holds, which is what the apply ran with. A role that could only
read would not do, and a role of its own would be one more that can write the
state. Give it the credentials, the region, the variables, and the inputs that
the apply had: with those of another account recover finds nothing.

```yaml
name: tfbraid recover
run-name: recover transaction ${{ inputs.tx }}
on:
  workflow_dispatch:
    inputs:
      tx: { description: "ID of the transaction, as tfbraid status and the report of the apply show it", required: true }
permissions: {}
# Two recovers of one transaction must not overlap. Those of different
# transactions may.
concurrency: tfbraid-recover-${{ inputs.tx }}
jobs:
  recover:
    runs-on: ubuntu-latest
    # Required reviewers, and the default branch as the only one that may
    # deploy: the environment of the applies, and their role.
    environment: tfbraid-apply
    permissions:
      contents: read
      id-token: write
    env:
      TFBRAID_COORDINATOR: s3://my-bucket/tfbraid/v1/prod
    steps:
      # The default branch, with the history and the branches: recover needs
      # the commits of the transaction. With its credentials: the action
      # fetches the base branch.
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with: { fetch-depth: 0 } # with files in Git LFS, also lfs: true
      # ... the credentials of the apply, setup-terraform ...
      - run: terraform init
      - id: recover
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: recover
          tx: ${{ inputs.tx }}
          base: origin/main
      - if: ${{ !cancelled() && steps.recover.outputs.report != '' }}
        uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9 # v7.0.2
        with:
          name: tfbraid-recover
          retention-days: 30
          path: |
            ${{ steps.recover.outputs.report }}
            ${{ steps.recover.outputs.comment-file }}
```

The action runs `tfbraid recover <tx>` with `-dir`, with `-coordinator` and
`-engine` where they are given, with `-actor` as for an apply, and with
`-base` for the input `base`, here `-base refs/remotes/origin/main`. `-json`
and `-markdown` write the report. It passes nothing else, and no input can
make it. It starts tfbraid without the variables that name the files of the
runner, such as `GITHUB_OUTPUT` and `GITHUB_STEP_SUMMARY`, and writes the
outputs and the summary itself: [roll back by hand](#roll-back-by-hand) says
what that is worth. `fail-on-blocked` does nothing for recover, which has no blocked
result. It takes the ID only in the form that tfbraid gives one, letters and
digits, and ends with an error before it starts tfbraid otherwise. It
fetches the base branch first and ends with an error where it cannot, or where
`base` is neither `origin/NAME` nor the whole ID of a commit: recover goes by
the settings and the backend of that commit, and checks that the work tree has
its backend. Without `base` it goes by what is checked out.

**What it did** is in three places. The last line of the step in the log has
the exit code, the result, the transaction with its status, and the codes of
the findings:

```
tfbraid recover: ended with exit code 0, result ok, transaction 01KD4M2Y1F5G8H0J3K6M9P2R4S COMMITTED
```

The summary of the run has the report as a person reads it, and the output
`report` is the path of its JSON, which the last step keeps as an artifact.
What the engine printed is in the log of the step and in neither of them.
Exit code 4 fails the step: the transaction is PARTIAL, and applying the pull
request again finishes it, or a resource is `IN_DOUBT`, and a person looks
([a job that died](troubleshooting.md#a-job-that-died)). After a recover,
start [reconcile](#reconcile) by hand.

`run-name` helps to find the run in the list, and is the input as it was
typed. The reviewers of the environment look the transaction up with
`tfbraid status`, or in the report of the apply that died, before they
approve.

Three things the action does not do, and a person at a machine does them:

- `tfbraid recover -release <tx>`, which ends a transaction and looks at
  nothing. No input of the action turns it on.
- `tfbraid recover <tx> -state <file>`, for the state that an apply kept with
  `-keep-state`: the file is on the machine of the apply, and a runner of
  GitHub is gone with its job
  ([when the backend refuses the state](troubleshooting.md#when-the-backend-refuses-the-state)).
- `tfbraid recover -show` and `-forget-base`.

The commits of the transaction have to be in the clone. `fetch-depth: 0`
brings every branch, so the commit of an open pull request of this repository
is there. Where it is not, as after the branch was deleted, recover ends with
an error that says so and has done nothing: add a step before the action that
fetches the head of the pull request, `git fetch origin pull/N/head`. This
workflow was written and not run on GitHub.

## Roll back by hand

`tfbraid rollback <tx>` undoes what a transaction wrote, as a transaction of
its own ([rolling back](rollback-and-reconcile.md#rolling-back)). This
workflow runs it from GitHub, for one transaction, with the approval by
digest that an apply has: the first job plans the rollback and applies
nothing, a reviewer reads what it reported, and the second job plans again
and applies only a plan that has the digest of the first.

**Two runs of the command.** `command: rollback` without `digest` plans the
rollback. tfbraid answers `blocked` with exit code 3 and the digest of the
plan, and nothing is reserved or applied. The step does not fail for that
answer: it is what the run was asked for. Its outputs are `result`, which is
`blocked`, `digest`, and `report`, and the summary of the run shows what the
rollback would write. With `digest` the command applies the rollback if its
plan still has that digest. If the plan is another one by then, nothing is
applied, the step fails with exit code 3 and `PLAN_CHANGED`, and the output
`digest` is that of the plan of now: start the workflow again. Nothing that
the action is given applies a rollback without a digest. `auto-approve` is
refused for it, and the step fails before tfbraid is started.

**Who may start it.** As for [recover by hand](#recover-by-hand): the action
runs rollback only in a run started by hand or through the API
(`workflow_dispatch`), and the gate that counts is the environment. Start it
on the default branch.

**What the two roles need.** Both jobs name the environment of the applies,
whose reviewers approve each run, and take their role. The job `apply`
changes resources. The job `plan` changes none, and it has the same gate all
the same: the plan of a rollback runs code of the base branch, its providers
and modules, and for a change that was applied and not merged it also runs
the configuration of that change, with a role of the cloud, and a rollback
opens the coordinator as a command that writes, also where it only plans, so
a role that can only read does not do for it. So the reviewers are asked
twice, once before anything of the rollback runs and once when the plan is
there to read: that is the price of planning the rollback behind the gate of
an apply.

**What the job `plan` writes.** It changes no resource, and it does not write
the state or take its lock: tfbraid reads the state once and plans in a copy
of the checkout with a state file of its own. In the coordinator it leaves no
reservation, no transaction, no event in a journal, and no attempt in the
measurements, so nothing waits for an approval that never comes: a plan that
nobody approves needs no `recover` and nothing that runs out, and the run
that waits for its reviewers holds nothing but the place in `concurrency`.
What it sends is what every command that writes sends when it opens the
coordinator. To S3, Google Cloud Storage, and Azure Blob Storage these are
conditional writes of `probe.json` that the store refuses, which is the check
that it honors conditions; Postgres needs no such check. A place that has no coordinator yet gets an empty
one, with its key for digests, and the rollback then ends with the error that
the transaction is not there: look at `TFBRAID_COORDINATOR` first. A SQLite
log of an older version is brought to the schema of this one. The checkout of
the job gets the commits that the plan was made from, and the runner is gone
with them.

**Read the summary of the job `plan`, not the title.** `run-name` is the
input as it was typed. The summary of `plan` shows what tfbraid reported: the
transaction that is undone and its pull request, the resources that the
rollback writes, and the digest. The job `apply` is given the digest by the
output of the job `plan`, and not by anything that a person typed.

**What the summary proves, and what it does not.** It is no proof against the
code that the plan ran. That code is the configuration of the base branch,
with its providers, its modules, and its `external` programs, and, for a
transaction that was applied and not merged, the configuration of that change,
which already ran once with the role of an apply. tfbraid passes the
environment of the job on to the engine, and the code runs as the user of the
job. So it can read what the processes of the job were started with and leave
a process behind, and it can write what the reviewer reads: a line above the
report in the summary, a summary that is rewritten after tfbraid has ended, a
second `digest=` line among the outputs, which the runner takes in place of
the first. The summary, the output `digest`, and the report can each have been
written by that code, whatever they look like.

The action makes this harder, and does not close it. For a recover and a
rollback it starts tfbraid without the variables that name the files of the
runner, `GITHUB_OUTPUT`, `GITHUB_STEP_SUMMARY`, `GITHUB_ENV`, `GITHUB_PATH`,
and `GITHUB_STATE`, and writes the outputs and the summary itself, after
tfbraid has ended. The code of the plan, and a process that it leaves behind,
is not told where those files are. That is hardening and no boundary: the code
still reaches the file system of the runner and the processes of the job, and
can find the files there. `isolate`, which keeps such code apart from the job,
is for the plan of a pull request and not for a rollback: the action refuses
the input with any other command than `plan`, since a rollback is an apply
([running the engine apart](isolation.md#running-the-engine-apart)).

What to rely on:

- **The plan that is applied is the one that the job `apply` makes.** tfbraid
  plans the rollback again there, compares the digest of that plan with the
  one it was given, and applies only where they are the same. So nothing is
  applied that was not planned in the job `apply`, from the base branch as
  that job fetched it and the transaction that the input names. A digest that
  the code of the plan made up fits no plan, and applies nothing.
- **Not that the plan is the one you read.** A summary that was rewritten can
  show other resources than the digest stands for. The artifact
  `tfbraid-rollback-plan` has the same limit: its two files were written in
  the job that ran the code.
- **The base branch is what a review let in**, if it is protected
  ([whom a workflow can trust](#whom-a-workflow-can-trust)). The case to think
  about is a transaction that was applied and not merged: its change was
  approved for an apply, and nobody merged it.
- **For a change that you do not trust, roll back at a machine.** There
  tfbraid prints the plan to your terminal, and no summary, output, or
  artifact of a job stands between it and you. Read the commit of the change
  first, as before any apply: its code runs there too, with what the machine
  holds.

```yaml
name: tfbraid rollback
run-name: roll back transaction ${{ inputs.tx }}
on:
  workflow_dispatch:
    inputs:
      tx: { description: "ID of the transaction to undo, as tfbraid status and the report of its apply show it", required: true }
permissions: {}
# Two rollbacks of one transaction must not overlap. Those of different
# transactions may.
concurrency: tfbraid-rollback-${{ inputs.tx }}
jobs:
  # What the reviewer reads before the second approval: the plan of the
  # rollback. Nothing is reserved or applied here.
  plan:
    runs-on: ubuntu-latest
    # The environment of the applies here, too: the plan runs configuration
    # with a role of the cloud and opens the coordinator as a writer.
    environment: tfbraid-apply
    permissions:
      contents: read
      id-token: write
    env:
      TFBRAID_COORDINATOR: s3://my-bucket/tfbraid/v1/prod
    outputs:
      digest: ${{ steps.plan.outputs.digest }}
    steps:
      # The default branch, with the history and the branches: a rollback
      # needs the commits of the transaction. With its credentials: the
      # action fetches the base branch.
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with: { fetch-depth: 0 } # with files in Git LFS, also lfs: true
      # ... the credentials of the apply, setup-terraform ...
      - run: terraform init
      - id: plan
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: rollback
          tx: ${{ inputs.tx }}
          base: origin/main
      - if: ${{ !cancelled() && steps.plan.outputs.report != '' }}
        uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9 # v7.0.2
        with:
          name: tfbraid-rollback-plan
          retention-days: 30
          path: |
            ${{ steps.plan.outputs.report }}
            ${{ steps.plan.outputs.comment-file }}
  apply:
    needs: plan
    # Only where there is a plan to approve.
    if: ${{ needs.plan.outputs.digest != '' }}
    runs-on: ubuntu-latest
    # Required reviewers, and the default branch as the only one that may
    # deploy: the environment of the applies, and their role. This approval
    # is the one of the plan.
    environment: tfbraid-apply
    permissions:
      contents: read
      id-token: write
    env:
      TFBRAID_COORDINATOR: s3://my-bucket/tfbraid/v1/prod
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with: { fetch-depth: 0 } # with files in Git LFS, also lfs: true
      # ... the credentials of the apply, setup-terraform ...
      - run: terraform init
      - id: rollback
        uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: rollback
          tx: ${{ inputs.tx }}
          base: origin/main
          digest: ${{ needs.plan.outputs.digest }}
          wait: 15m
      - if: ${{ !cancelled() && steps.rollback.outputs.report != '' }}
        uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9 # v7.0.2
        with:
          name: tfbraid-rollback
          retention-days: 30
          path: |
            ${{ steps.rollback.outputs.report }}
            ${{ steps.rollback.outputs.comment-file }}
```

The action runs `tfbraid rollback <tx>` with `-dir`, with `-coordinator` and
`-engine` where they are given, with `-input` for each line of `inputs`, with
`-actor` as for an apply, with `-base` for the input `base`, here
`-base refs/remotes/origin/main`, and with `-digest` and `-wait` where those
inputs are given. `-json` and `-markdown` write the report. It passes nothing
else, and no input can make it. It takes the ID as recover does, and a digest
only in the form of one, `sha256:` and 64 digits, and ends with an error
before it starts tfbraid otherwise. It fetches the base branch first and ends
with an error where it cannot, or where `base` is neither `origin/NAME` nor
the whole ID of a commit: a rollback applies that commit without the change,
and an old one would undo what was merged since. Both jobs name the branch,
and each fetches it. If the base branch got a commit between the two, the
plan of the second job can be another one, and then nothing is applied.

**When the step fails.** By default, a rollback without `digest` fails the
step for every answer but two: the plan that waits for its approval, and a
rollback that has nothing left to do, which ends `ok`. The plan that waits is
the whole answer of tfbraid for one: exit code 3, the result `blocked`, a
transaction that is `PLANNED` and has a digest, and `PLAN_CHANGED` as the one
finding that blocks. A report that lacks one of these fails the step. The job `apply` is
skipped where the job `plan` gave no digest. Where tfbraid refuses the rollback, as for later
transactions that build on this one (`DEPENDENT_TX`), a write that can only
be undone with a loss (`NOT_REVERSIBLE`), or a change that cannot be taken
out of the base branch (`MERGE_CONFLICT`), the exit code is 3 as well, but
there is no digest: the step fails, and the report says what to do first.
With `digest`, every blocked answer fails the step, as for an apply.
`fail-on-blocked` set to `true` or `false` decides for all of these alike.

**What it did** is in three places, as for a recover. The last line of the
step in the log has the exit code, the result, the transaction of the
rollback with its status, and the codes of the findings:

```
tfbraid rollback: ended with exit code 0, result ok, transaction 01KD4N7C3W5X8Y0Z2A4B6D8F9G COMMITTED, findings CONFIG_DRIFT, NOT_RESTORED
```

The transaction of that line, and of the output `transaction`, is the
rollback itself, and not the one that it undoes. The ID of a run that only
plans is of no use later: the run that applies has another. The summary of the run has the report as a
person reads it, and the output `report` is the path of its JSON. No comment
is written on a pull request.

Three things the action does not do. A person at a machine does them, or,
for the third, a step of your own:

- **Accept a loss.** `tfbraid rollback <tx> -accept-loss <address>` undoes a
  write although that loses something, such as the data of an object that is
  created again. The input `accept-loss` is for plan and apply, means
  something else there, and is refused with rollback.
- **Apply without a digest**, with `-auto-approve`.
- **Put the revert on the base branch.** Where the base branch has the
  change, the rollback applies a commit that is the base branch without it.
  The report names that commit (`rollback.revert_commit`, and the next
  action of the note `CONFIG_DRIFT`), and so does the output `revert-commit`
  of the step, which the step of the job `plan` has as well, for a commit
  that nothing applied yet. The commit is in the checkout of the job `apply` and nowhere
  else, the job may only read the repository, and its runner is gone with
  it. The example leaves it so. Then the revert is written again by hand, as
  a pull request whose content is the base branch without the change, and
  the rollback is landed at a machine: the workflow that lands refuses a
  rollback whose commit its clone does not have
  ([land a rollback by hand](#land-a-rollback-by-hand)).
  `tfbraid recover` of such a rollback needs the commit in its clone, too.

**Option: push the commit of the rollback, from a job of its own.** To land
a rollback of a merged change from GitHub, its commit has to be on a branch
of origin. The job `apply` does not push it, and keeps `contents: read`. The
permissions of a job are fixed before its first step, so a token that may
write would be in that job in every run, on disk where `actions/checkout`
leaves its credentials, also in a run that pushes nothing: the rollback of a
change that was not merged, which is the one run with configuration that no
review let into the base branch. So the job `apply` only writes the commit
into a file, a bundle of git, and uploads it. A third job, `push`, has the
token that may write. It takes no role of the cloud and names no
environment, and it runs no engine, no tfbraid, and no file of the
repository: it checks the bundle against origin and pushes the one commit.

```yaml
  # The job apply of the example, as it is, with one output and two steps
  # more. Its permissions stay { contents: read, id-token: write }.
  apply:
    outputs:
      revert-commit: ${{ steps.bundle.outputs.commit }}
    steps:
      # ... the four steps of the example, and after them:
      - id: bundle
        if: ${{ steps.rollback.outputs.result == 'ok' && steps.rollback.outputs.revert-commit != '' }}
        env:
          COMMIT: ${{ steps.rollback.outputs.revert-commit }}
        run: |
          set -euo pipefail
          [[ $COMMIT =~ ^([0-9a-f]{40}|[0-9a-f]{64})$ ]]
          # The base is the one of the step rollback: base: origin/main.
          git update-ref refs/tfbraid/revert "$COMMIT"
          git bundle create "$RUNNER_TEMP/revert.bundle" refs/remotes/origin/main..refs/tfbraid/revert
          echo "commit=$COMMIT" >>"$GITHUB_OUTPUT"
      - if: ${{ steps.bundle.outputs.commit != '' }}
        uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9 # v7.0.2
        with:
          name: tfbraid-revert
          retention-days: 1
          if-no-files-found: error
          path: ${{ runner.temp }}/revert.bundle
  # A job of its own: the only one that may write to the repository.
  push:
    needs: apply
    if: ${{ needs.apply.outputs.revert-commit != '' }}
    runs-on: ubuntu-latest
    permissions:
      contents: write
    steps:
      - uses: actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333 # v8.0.2
        with:
          name: tfbraid-revert
          path: ${{ runner.temp }}/tfbraid-revert
      - env:
          GH_TOKEN: ${{ github.token }}
          COMMIT: ${{ needs.apply.outputs.revert-commit }}
          TX: ${{ inputs.tx }}
          BASE: main
          BUNDLE: ${{ runner.temp }}/tfbraid-revert/revert.bundle
          GIT_TERMINAL_PROMPT: "0"
        run: |
          set -euo pipefail
          refuse() {
            echo "::error title=tfbraid::$1, and nothing was pushed"
            exit 1
          }
          [[ $COMMIT =~ ^([0-9a-f]{40}|[0-9a-f]{64})$ ]] || refuse "the job apply gave no whole ID of a commit"
          [[ $TX =~ ^[0-9A-Za-z]{1,40}$ ]] || refuse "tx is not the ID of a transaction"
          [ -f "$BUNDLE" ] && [ ! -L "$BUNDLE" ] || refuse "the artifact has no bundle"
          # The token is given to git for this address alone, below. With no
          # address git would give it to every host, so only the address of a
          # server is taken, as GitHub sets it: a host by its name, an optional
          # port, and no path. A server behind a path and one that is named by
          # an IPv6 address are not taken: push by hand then.
          [[ ${GITHUB_SERVER_URL:-} =~ ^https://[A-Za-z0-9.-]+(:[0-9]+)?$ ]] || refuse "GITHUB_SERVER_URL is not https:// with the name of a host, an optional port, and no path, as https://github.com"
          format=sha1
          [ "${#COMMIT}" = 40 ] || format=sha256
          # A repository of this job, with nothing checked out, and the base
          # branch as origin has it now.
          repo=$(mktemp -d)
          git init -q --bare --object-format="$format" "$repo"
          cd "$repo"
          # The token goes to the server of this repository, and to no other.
          git config "credential.$GITHUB_SERVER_URL.helper" '!f() { test "$1" = get && printf "username=x-access-token\npassword=%s\n" "$GH_TOKEN"; }; f'
          git remote add origin "$GITHUB_SERVER_URL/$GITHUB_REPOSITORY"
          git fetch -q --no-tags origin "+refs/heads/$BASE:refs/remotes/origin/$BASE" || refuse "the base branch could not be fetched"
          base=$(git rev-parse --verify -q "refs/remotes/origin/$BASE^{commit}") || refuse "the base branch could not be fetched"
          # The bundle has one ref, at the commit that the job apply named,
          # and needs nothing that the base branch lacks.
          git bundle verify -q "$BUNDLE" || refuse "the bundle is none of this repository"
          [ "$(git bundle list-heads "$BUNDLE")" = "$COMMIT refs/tfbraid/revert" ] || refuse "the bundle does not have the commit of the rollback, and that alone"
          git fetch -q --no-tags "$BUNDLE" refs/tfbraid/revert:refs/tfbraid/revert || refuse "the bundle could not be read"
          [ "$(git rev-parse --verify -q 'refs/tfbraid/revert^{commit}')" = "$COMMIT" ] || refuse "the bundle has another commit"
          # One commit on top of the base branch, with one parent.
          [ "$(git rev-list --count "$COMMIT" "^$base")" = 1 ] || refuse "the commit is not one commit on top of the base branch"
          [ "$(git rev-list --parents -n 1 "$COMMIT" | wc -w)" -eq 2 ] || refuse "the commit does not have one parent"
          git merge-base --is-ancestor "$COMMIT^1" "$base" || refuse "the parent of the commit is not on the base branch"
          # Every object that is pushed, as git checks what it receives. This
          # is the check: fetch.fsckObjects does not look into a bundle.
          printf '%s\n^%s\n' "$COMMIT" "$base" | git pack-objects --revs --stdout -q | git index-pack --strict --stdin >/dev/null ||
            refuse "git finds an object of the commit malformed"
          git push -q origin "$COMMIT:refs/heads/tfbraid-rollback-$TX" ||
            refuse "origin did not take the push to the branch tfbraid-rollback-$TX. The rollback has applied all the same, and its commit is in the artifact tfbraid-revert for a day. If the branch is there with another commit, as after an earlier rollback of the same transaction, delete the branch and run this job again. If the commit changes a file of .github/workflows, GitHub takes it from no token of a job: a person pushes it. Or land the rollback at a machine. The branch is as it was"
```

**When the two steps and the job run.** The output `revert-commit` of the
action is written for every run of a rollback whose report names the commit:
also for the run that only plans, whose result is `blocked`, and for a run
that was refused. A commit that nothing applied is not one to push. So
every use of the output asks for `result == 'ok'` beside it, as the step
`bundle` does, and the job `push` reads the output of that step and not the
one of the action. A rollback that applied the base branch as it is has no
such commit, and needs none: no bundle is made, and the job `push` is
skipped.

**What the job `push` checks**, in a repository that it makes for itself,
with the base branch fetched from origin and nothing checked out:

- `COMMIT` is the whole ID of a commit, 40 or 64 digits, and `tx` has the
  form of the ID of a transaction, letters and digits. Both reach the script
  as variables, and not as text of the script.
- The bundle has one ref, at that very commit, and what it builds on is in
  the base branch as origin has it.
- The commit is one commit on top of the base branch: it has one parent,
  which is on the base branch, and nothing else comes with it.
- Git finds no object of it malformed, with the checks that it makes of what
  it receives.

Then it pushes that commit, by its ID, to `tfbraid-rollback-<tx>`: the branch
that the push of the report names, by the transaction that was undone. The
push is without force, and the form of the ID lets no `+` in. If the branch
is there already with another commit, as after an earlier rollback of the
same transaction on an older base branch, the push is refused and the job
fails, with an error of the run that says what to do. The rollback is
applied all the same: delete a branch of that name that an earlier run left
before you start the workflow, or delete it then and run the job `push`
again, which has the bundle for a day, or the rollback is landed at a
machine. Open the pull request of the revert from the branch, and keep the
branch until the rollback has landed, also where the pull request is
squashed: the landing looks for the commit in its clone, and the branch is
what brings it there. The token is given to git by a helper that reads it
from the environment of the step, and is in no file. The helper is set for
the server of the repository alone (`GITHUB_SERVER_URL`, which on GitHub
Enterprise Server is that server), so git gives the token to no other
address. The job takes that address only as `https://`, the name of a host,
and an optional port, with no path, and fails before it starts git with
anything else, with an error that says this form. So a server that is
reached behind a path, as `https://example.com/github`, and one that is named
by an IPv6 address, as `https://[2001:db8::1]`, are not taken: push the commit
by hand there, from the bundle of the artifact, as described below. `git index-pack --strict` is what checks the objects:
`fetch.fsckObjects` does not look into a bundle (git 2.43), and the script
does not set it.

**A revert that changes a workflow.** If the change that is undone touched a
file under `.github/workflows`, the commit of the rollback changes that file
back, and the job `push` cannot push it: GitHub rejects a push that creates
or changes a workflow file where the token is the `GITHUB_TOKEN` of a job,
whatever `permissions` say. This is from the documentation of GitHub and was
not tried here. By then the rollback has applied, and nothing was pushed:
the job `apply` is green, the job `push` fails at its last line with the
same error as for a branch that is taken, and the rollback holds its
reservation. The ways out are those of a commit that is on no branch: a
person who has the commit pushes it, with a credential that may change
workflows, or writes the revert again as a pull request, and the rollback
is landed at a machine ([land a rollback by hand](#land-a-rollback-by-hand)).
The bundle is in the artifact `tfbraid-revert` of the run for a day:
`git fetch <file> refs/tfbraid/revert` in a clone brings the commit.

The price, and what the job does not prove:

- **What the token of the job `push` can do.** `contents: write` is more
  than this push. With it a job can push to every branch that no rule
  protects and delete such a branch, the branches `tfbraid-rollback-*`
  among them, make tags and releases, and start workflows of the repository
  that run on `repository_dispatch`. The job runs the script above and two
  programs, git and the action that downloads, and no code that a change
  can write. Protect the base branch and the tags that count, as
  [whom a workflow can trust](#whom-a-workflow-can-trust) says, before you
  add the job. A job cannot push to a branch whose rules ask for a pull
  request, and this one does not try.
- **The content of the commit is still chosen by the job `apply`.** The job
  `push` checks the form of what it is given: one commit, on the base
  branch, well formed. It does not check that the commit is the base branch
  without the change. The bundle and the output `revert-commit` come from
  the job that ran the configuration, and have the limit of every output of
  that job, which is said above: code that the plan ran can have written
  another commit. So people review the pull request of the revert before
  they merge it, as every change. The landing does not take the branch at
  its word either: it compares the commit that the rollback recorded in the
  coordinator with the base branch.
- **Neither was run on GitHub.** The two steps and the job were written and
  tested with a repository on disk in place of GitHub. They have not run in
  a workflow of GitHub, and neither has the workflow that
  [lands a rollback](#land-a-rollback-by-hand).

A rollback keeps its reservation until it lands. That is a workflow of its
own: [land a rollback by hand](#land-a-rollback-by-hand).

A rollback that failed part way is PARTIAL, like an apply. Start the workflow
again, with the ID of the transaction that is undone: it goes on with the
same rollback. If it ended `IN_DOUBT`, recover the rollback first, by its own
ID ([a job that died](troubleshooting.md#a-job-that-died)). This workflow
was written and not run on GitHub.

## Land a rollback by hand

A rollback holds what it wrote until it lands, like an apply before its
merge. It has no pull request, so `command: land` takes it by its ID: the
input `tx`, in place of `pr`. The ID is that of the rollback, which is the
output `transaction` of the job `apply` of [roll back by hand](#roll-back-by-hand)
and in the last line of its log, and not the ID of the transaction that was
undone. `tfbraid status` shows it as well.

When to land depends on where the change was:

- **The change was applied and not merged.** The base branch never had it,
  and the rollback applied the base branch as it is. Nothing has to be
  merged. Close the pull request of the change first, and then land the
  rollback: in that order, so that nobody merges the change between the
  two. The landing records the commit of the base branch that `base` names.
  If the pull request was merged after the rollback all the same, the base
  branch has the change again, and a plan from it would write what the
  rollback undid. This workflow then lands nothing where its clone can see
  the whole change in the base branch: tfbraid answers `NOT_MERGED` with
  exit code 3, and the message says that the change was merged since.

  The clone of the job has the base branch and, once the pull request is
  closed and its branch deleted, no commit of the change. tfbraid then
  fetches the commits of the change from origin by their ID, with the
  credentials that `actions/checkout` left in the clone. GitHub gives them
  while `refs/pull/N/head` has them, which is so for a pull request that was
  merged with a squash or a rebase, and for one that was closed. So a squash
  with the branch deleted is refused like a merge commit. The fetch adds the
  commits to the clone and changes no branch, no tag, and nothing that a
  later step reads. The step needs nothing for it: no input, and no other
  `fetch-depth` than `0`, which it has.

  What is left, so do not count on the rule alone:
  - **Origin does not give the commits.** That is a change that had no pull
    request and whose branch was deleted; a server that keeps no ref of a
    pull request or gives no commit by its ID; and a checkout with
    `persist-credentials: false` of a private repository, where the clone
    has no credentials; and a failure of the network or of DNS, or a fetch
    that does not end in two minutes. On GitHub Enterprise Server, look once whether a
    landing of this kind has the note below.
  - **A later commit changed the same lines again.** Git then gives no plain
    answer for the commit.
  - **A part of the change**, as one of its edits that another commit made
    as well, is no merge and refuses nothing.

  In each of these the rollback lands, and the report has `NOT_MERGED` as a
  note that does not block, which says what was missing: it is in the
  summary of the step, and the last line of the log of the step names the
  code:

  ```
  tfbraid land: ended with exit code 0, result ok, transaction 01KD4N7C3W5X8Y0Z2A4B6D8F9G LANDED, findings NOT_MERGED
  ```

  Where origin did not give a commit, the note says "this clone does not
  have the commits of that change" and "origin did not give commit ... by
  its ID", and the log of the step has what git said. The note does not say
  that the change was merged, or that anything is wrong. It says that this
  one check was not made, and that the order was what protected: close the
  pull request, then land. If the pull request was closed before the
  landing, nothing is left to do. [`tfbraid reconcile`](#reconcile) finds
  what got through. A landing by the book, of a rollback whose pull request
  was closed and its branch deleted, has no note on GitHub: the commits are
  fetched, and the base branch has nothing of the change.
- **The change was merged.** The rollback applied a commit that is the base
  branch without the change, and the base branch does not have that commit
  yet. Three steps, in this order:
  1. Roll back. The report names the commit (`rollback.revert_commit`, and
     the next action of the note `CONFIG_DRIFT`). With the
     [job that pushes it](#roll-back-by-hand), the commit is on the branch
     `tfbraid-rollback-<tx>` of origin, named by the transaction that was
     undone.
  2. Bring the revert to the base branch, by a pull request that people
     review and merge, as every change gets there: from that branch, where
     the commit was pushed. tfbraid does not merge it, and neither does the
     action.
  3. Land the rollback, with this workflow where the commit was pushed, and
     at a machine where it was not.

  A landing before step 2 is refused: tfbraid answers `NOT_MERGED` with exit
  code 3, lands nothing, and the rollback keeps its reservation. Without it,
  a plan from the base branch, which still has the change, could write the
  change again.

**What the landing has to check, and what it needs for that.** tfbraid asks
git whether the base branch has the commit of the rollback, or a commit since
the rollback that makes the same change, as a squash of the revert does. For
that the clone of the job needs the commit itself. It was written in the
checkout of the job `apply`, on no branch, and that runner is gone. The
action lands by `tx` only what tfbraid could check (`-checked`), so:

- **The commit was pushed to a branch of origin**, by the
  [job that pushes it](#roll-back-by-hand) or by hand with the command that
  the report of the rollback has, and that branch is still there. Then
  `fetch-depth: 0` brings it, and the landing is checked: refused before the
  merge, done after it. The branch need not be merged itself, and a squash
  is enough. Keep the branch until the rollback has landed. A landing job
  that is run again later, after the branch was deleted and the base branch
  got other commits, ends `blocked` with exit code 3 although nothing is
  wrong: the message begins "Transaction ... has landed", says that whether
  the commit has the change could not be checked, and that the record stays
  as it is. The rollback has landed, and nothing is left to do. A run again
  while the base branch is where the first run recorded it ends `ok`.
- **The commit is on no branch of origin**: the revert was written again by
  hand, or the branch was deleted. The clone does not have the commit,
  tfbraid cannot tell, and this workflow does not land the rollback, before
  the merge or after it. The step fails with exit code 3, nothing is landed,
  and the rollback keeps its reservation. The report in the summary has
  `NOT_MERGED` as a finding that blocks, with a message that begins "Whether
  the base branch has the change of transaction ... could not be checked" and
  names what the clone lacks, and the last line of the step in the log is:

  ```
  tfbraid land: ended with exit code 3, result blocked, transaction 01KD4N7C3W5X8Y0Z2A4B6D8F9G COMMITTED, findings NOT_MERGED
  ```

  A base branch that certainly lacks the revert gives the same line; the
  message tells the two apart. The ways out: push the commit to a branch, if
  a clone still has it, and start the workflow again. Or look that the revert
  is merged, and land at a machine, in a clone of the repository with the
  base branch fetched: `tfbraid land -unmerged -base origin/main <rollback>`.
  That is the word of a person, and tfbraid lands without the check;
  [`tfbraid reconcile`](#reconcile) shows a difference if the base branch
  still has the change.

A rollback of a change that was not merged needs no commit but the base
branch: this workflow lands it in every clone that has the history.

**`base` is written in the workflow, and is no input of the run.** It says
which branch is the base branch, and nothing else in the run says that.
tfbraid checks two things of the commit that `base` names: that it has the
change of the rollback, and that it follows the commit of the base branch
that the rollback ran on. A branch that left the base branch before the
change does not pass. But the commit of the rollback itself passes both,
before anyone merged it: it contains itself, and it is one commit on top of
the base branch. After a fast-forward the base branch is that very commit,
so tfbraid cannot refuse it. So whoever can choose `base` can land a
rollback whose revert is not merged, and the reservation is gone while the
base branch still has the change. The action takes two precautions with
`tx`: `base` has the form `origin/NAME`, and not the ID of a commit, which
names any commit of the repository; and a branch whose name begins with
`tfbraid-rollback-` is refused. They stop a mistake and not a person who
may edit the workflow: keep `base: origin/main` as text of the workflow, as
below, and give the run no input for it.

```yaml
name: tfbraid land a rollback
run-name: land rollback ${{ inputs.tx }}
on:
  workflow_dispatch:
    inputs:
      tx: { description: "ID of the rollback, as the output transaction of its run and tfbraid status show it", required: true }
permissions: {}
jobs:
  land:
    runs-on: ubuntu-latest
    environment: tfbraid-base   # the default branch only, as for every landing
    permissions:
      contents: read
      id-token: write
    env:
      TFBRAID_COORDINATOR: s3://my-bucket/tfbraid/v1/prod
    steps:
      # With the history and the branches, for the check that the base branch
      # has the commit of the rollback. For a change that was merged, a
      # branch of origin has to have that commit still, or nothing is landed.
      # With its credentials: the action fetches the base branch.
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with: { fetch-depth: 0 } # with files in Git LFS, also lfs: true
      # ... credentials, setup-terraform ...
      - run: terraform init
      - uses: yusukensanta/tfbraid@<full commit SHA>
        with:
          command: land
          tx: ${{ inputs.tx }}
          base: origin/main
```

**Who may start it, and what the role needs.** The action lands by `tx` only
in a run started by hand or through the API (`workflow_dispatch`), as it
recovers and rolls back, and ends with an error on any other event. Anyone
who may write to the repository starts such a run, so the gate is the
environment. It is the one of every landing, `tfbraid-base`, with the role of
the landing: no reviewers, and the default branch as the only one that may
deploy, so start it on the default branch. A landing writes the coordinator,
and the state where it brings outputs up to date. It runs the configuration
of the base branch, which a review let in, and nothing of a change that is
not merged.

The action runs `tfbraid land <tx>` with `-dir`, with `-coordinator` and
`-engine` where they are given, with `-actor` as for every landing, with
`-base` for the input `base`, here `-base refs/remotes/origin/main`, with
`-checked` always, and with `-skip-outputs` where that input is `true`.
`-json` and `-markdown` write the report. It passes nothing else, and no
input can make it. `-checked` refuses a landing for which the clone cannot
tell whether the base branch has the change, which `tfbraid land` without it
lands with a note, and which records only a commit that follows the base
commit of the rollback. What it cannot tell of a rollback of a change that
was not merged, whether that change got to the base branch since, it does
not refuse: the report has a note for it (above). `base` is required:
the run is of no push, so the commit to record is named, in the form
`origin/NAME`, which is fetched first. The whole ID of a commit, which a
landing with `pr` takes, is refused with `tx`, and so is a branch whose
name begins with `tfbraid-rollback-`. `pr`
together with `tx` is refused, and so is a shallow clone. `unfinished` and
`unmerged` are refused with `tx`, and the step fails before tfbraid is
started: a rollback that did not finish is gone on with by
[rolling back again](#roll-back-by-hand), and one whose commit the base
branch lacks waits for the merge. Where the revert was merged with other
content than the rollback applied, or no branch of origin has the commit of
the rollback, a person lands at a machine, with
`tfbraid land -unmerged -base origin/main <rollback>`, and `tfbraid reconcile`
then shows what is left to apply.

The report is in the summary of the run, and the outputs are those of every
landing. No comment is written on a pull request. The last line of the step
in the log has the exit code, the result, the transaction with its status,
and the codes of the findings:

```
tfbraid land: ended with exit code 0, result ok, transaction 01KD4N7C3W5X8Y0Z2A4B6D8F9G LANDED
```

A landing that is refused fails the step with exit code 3, unless
`fail-on-blocked` is `false`. This workflow was written and not run on
GitHub.

## One job with a token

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
