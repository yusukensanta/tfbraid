# ADR 0010: Merge the pull request in a job that runs none of its code

Status: accepted

Built: `command: merge` of the action, the outputs `committed` and `merge-method`
and the input `merge-method` of `command: comment`, tested with a stand-in for
`gh`; the example in docs/usage.md, which is in
[docs/usage/github-actions.md](../usage/github-actions.md#merge-and-land-in-the-same-run)
since the guide was split into pages (what else this record says docs/usage.md
has is in the pages of [docs/usage/](../usage/)); and the workflows of a trial
([e2e/merge/](../../e2e/merge/README.md)), which ran on GitHub and are removed
since ([docs/validation](../validation/2026-12-assumptions.md#the-example-workflows-on-github)
says at which commit they were last there). Under "What the
trial showed" is what is known from it, and what is still open. `apply_on: merge`
is not built. The merge after an approval by a comment is under "Decided on 27 December
2026": built, tested with the stand-in, and tried on GitHub on 31 December 2026
with the method squash ([docs/validation](../validation/2026-12-assumptions.md#the-merge-after-a-comment-on-github)
has the record). A number in brackets is a source at the end, which was read.
"Reasoned" marks what follows from those and was not tried.

## Context

An apply ends COMMITTED. Until the pull request is merged and `tfbraid land`
has run, the transaction holds what it wrote and blocks others. Today a person
merges, and the push that this makes starts the landing. Issue 34 wants both to
follow the apply by themselves, and a second mode, `apply_on: merge`, that
applies from the base branch.

Fixed beforehand: the job that applies runs code of the change with the
credentials of the cloud, so it gets no token that may merge or write contents.
The merge is of the commit that was applied. No rule of the branch is bypassed.
A refusal leaves the transaction COMMITTED and reserved, as today.

### What GitHub does

- **Two ways to merge over REST.** `PUT .../pulls/{n}/merge` answers when it is
  done, takes `sha`, "SHA that pull request head must match to allow merge",
  and answers 409 if it does not match. It does not work with a merge queue,
  its description recommends the other way, and it says nothing about who
  bypasses rules [1]. `PUT .../pulls/{n}/merge-async` takes the
  same `sha`, and has
  `bypass_rules`, false by default: "Whether to bypass repository rules that the
  authenticated actor is permitted to bypass"; and `merge_action`, where
  `direct_merge` leaves a merge queue aside. It answers 202 with a UUID, and
  `GET .../merge-async/{uuid}` says `pending`, `merged` with the commit,
  `enqueued`, or `failed`. A push before it is carried out cancels it. It says
  409 if a request is pending already, and 200 if the pull request is merged or
  in a queue [1]. GitHub Enterprise Server up to 3.23 does not have it [2].
- **Rights.** Both need `contents: write`, and so does the question for the
  result [3]. A token of the job cannot be given the right to write workflow
  files. That does not keep it from merging a pull request that adds one: the
  trial did that.
- **Who is held by the rules.** By default the restrictions of a branch
  protection do not apply to administrators [4], and a ruleset can let an app
  bypass it [5]. The token of the job is no administrator.
- **Stacked pull requests.** `merge-async` merges all open pull requests below
  the named one with it [1]. The pull request says in `stack` whether it is in
  one.
- **No chain by the token.** A merge with `GITHUB_TOKEN` starts no workflow on
  `push` and none on `pull_request` `closed` [6].
- **Running again.** "Re-run failed jobs" runs the failed jobs and those that
  need them; the others keep their outputs [7].

## Decision

**The merge is a job of the workflow, with a new `command: merge` of the
action. The landing is the job after it. The binary does not merge.**

```
comment   posts the plan                            has: the comment
apply     environment tfbraid-apply; approval,      runs code of the commit
          then apply of commit and digest           contents: read
applied   checks the report of the apply, posts     pull-requests: write
          it; new output committed
merge     only if committed; command: merge         contents: write
          asks for the pull request, merges         pull-requests: write
land      only if merged; environment               contents: read, and the role
          tfbraid-base; checkout of the base        that lands today
          branch; command: land
```

Why not the binary: `tfbraid apply` is the process that runs the code of the
change, so a token given to it is a token given to that code (13.10). And
`land` asks git and no hosting service, which stays true. What is left for a
command to do is two calls of an API, and the action has the pattern for those.
**So the first line under "Done when" of the issue is met by one approval, and
not by one `tfbraid apply`:** the run ends with the pull request merged and the
transaction LANDED. On a machine outside of CI, a person merges as today.

### What says that the merge may be

`command: comment` with `about: apply` already reads the report as text, and
checks that it is a report of an apply that names the commit of the workflow.
It gets the output `committed`: `true` if, beyond that, the result is `ok` and
the transaction is of kind `change`, has the status COMMITTED, and is of the
pull request that the workflow names. So `command: merge` takes no file at all.
All that it is given comes from the workflow: commit, pull request, base branch,
method. The job with the strongest token reads nothing that the code of the
change wrote, but this one word.

That word can be a lie, since the job that applied ran the code. The most that a
lie gets is the merge of the very commit that the reviewers approved, by the
rules of the branch, without its apply. The landing then finds what the
coordinator has, and reconcile reports the rest. The same code had the role
that writes the coordinator, so no other check in this run would know better.

An apply that found nothing to write has no transaction. Nothing is merged
then: a person merges, as for any pull request.

### What `command: merge` does

Inputs: `head`, the full ID; `pr`; `base`, the bare name of the branch;
`merge-method`, `merge`, `squash`, or `rebase`, without a default, because the
repository decides which ones it allows; `github-token`. It installs nothing,
checks nothing out, and prints nothing that GitHub answers.

1. It asks for the pull request. It has to be of this repository, not from a
   fork, for `base`, with `head` as its last commit, open, no draft, and in no
   stack. Anything else, and an answer of another form, is a refusal.
2. If it is merged already, with that last commit and into that branch, the
   command succeeds: somebody was faster, or this is a second run.
3. In a second attempt of the run it goes no further (below).
4. It asks which files the pull request changes, and refuses with `control-files` if
   one of them decides about later runs ("Files that decide about later runs").
5. It asks for the rules of the branch (`GET .../rules/branches/{branch}` [8]) and
   refuses if one is `merge_queue`, so that nothing depends on what GitHub makes of
   `direct_merge` there. An answer that cannot be read is a refusal, and so is a
   list of 100 rules, which is a full page and may not be all.
6. It calls `merge-async` with `sha`, the method, `merge_action: direct_merge`,
   and `bypass_rules: false`, and asks for the result, for up to five minutes by
   the clock. A single call is ended after 30 seconds.
7. If a request was pending already, GitHub answers with that one and what it was
   made with (409) [1]. The command waits for it and makes none of its own. It
   compares the four values with its own.
8. Whatever the answer was, it asks for the pull request again, and only that
   decides: merged, with this last commit, into this branch.

The outputs are `merged` (`true` or `false`), `merge-commit`, and `refusal`, one
word of a list, which docs/usage.md has with what to do for each. After a refusal
by GitHub the word follows from `mergeable_state` of the pull request, whose
values are not described for REST; one that is not known gives `rules`, or
`declined` if GitHub did not even take the request. The word decides nothing.

**The request of somebody else.** It can have had another method, or have been
allowed to pass a rule. If it merges the applied commit into the right branch,
`merged` is `true` and the landing follows: the change is applied and in the base
branch, and holding its reservation would help nobody. But that merge was not made
as this ADR promises, so it is no plain success: a warning in the log and a comment
say in which of the four it differed. If it merges something else, that is
`merged-moved` or `merged-base`.

**A refusal** fails the job, so that it shows. It is an error of the step, and,
because a run on `workflow_run` is not shown at the pull request, a comment
there, written by the script in its own words. The comment says first how things
stand, and only what this job can know:

- in the first attempt, that the change is applied and still reserved, which the
  report of the apply said a moment ago;
- in a later one, that it was applied by the first attempt, and that this job
  cannot tell whether it still is;
- for `merged-moved` and `merged-base`, that the pull request *is* merged, and
  what does not fit. "Merge it by hand" would be wrong there: the way is to land,
  to roll back, or to reconcile;
- where GitHub reported the merge and the pull request does not show it, just that.

It is no finding of a report: `merge` is no command of tfbraid, and a report of one
would change the schema. After a merge the command replaces such a comment, so
that it does not outlive its reason. It makes none for a plain merge, and a comment
that cannot be written never fails a job that has merged, because the landing has
to follow.

A merge by a person starts the workflow "Land" as today.

### Why this way of merging

The asynchronous call, and not the one that ADR 0009 named, for one reason: it
is the only one where "do not bypass" can be said. With the other, a token of an
administrator or of an app that may bypass could merge past a rule, and nobody
would see it. The price is that Enterprise Server refuses. A fallback to the
other call would be the silent weakening that this avoids. `bypass_rules` speaks
of "repository rules"; whether it also holds back an administrator under a
classic branch protection is not said, so the documentation asks for the token
of the job, or of an app that may bypass nothing, and never for that of an
administrator.

GitHub also looks at `sha`. The first question of the command is for a clear
answer, and what counts is that comparison, at the moment of the merge.

The base branch has no such parameter. Whoever may write could point the pull
request at another branch between the question and the merge. The last question
finds it, and the landing refuses. The merge into the wrong branch has happened
then; it is of an approved commit, by the rules of that branch.

### Cases

- **Required checks and reviews.** GitHub asks for them. A check that is not
  finished is a refusal, not a wait: auto-merge would merge at a time when
  nobody knows whether the transaction still stands.
- **"Require branches to be up to date".** After any other merge, the applied
  commit cannot be merged without a new one, and a new one needs a plan, an
  approval, and an apply, which the transaction of the first blocks. That rule
  does not go together with several changes at once. The documentation says so.
- **Merge queue.** Not used by the command, which refuses if the rules of the
  branch name one. They are those of rulesets; a queue from a classic branch
  protection may not be listed there. `direct_merge` is then all that stands
  against passing it by, and its description does not say what it does. What a queue merges is decided
  later, and it can throw the pull request out, so the run could not land. By
  hand it works as today, with the limit that docs/usage.md names: the landing
  looks at the last commit of a push only.
- **Merge, squash, rebase.** `land` knows all three (13.7, "The merge"): the
  commit contains the head, or merging the head into it changes nothing. For the
  latter two it needs the head, which the action fetches as `refs/pull/N/head`.
- **The base branch moved** while the change was applied. That is the common
  case with tfbraid. GitHub merges if the texts merge; the footprints did not
  meet, or the apply had been refused. `land` looks in the commits since the
  apply.
- **Who lands.** The job after the merge, in the same run. It checks out the
  base branch by name, not the commit of the merge: if another change has
  landed since, settling the outputs with the older files would put back an old
  value. Should the checkout not have the merge yet, `land` refuses, and running
  the job again helps. Its environment is that of the workflow "Land", whose
  rule admits the default branch. The trial of ADR 0009 showed that such a rule
  admits a run on `workflow_run`.
- **No other workflow starts.** With the token of the job, nothing that runs on
  a push to the base branch runs for this merge, the user's own CI included. Who
  needs that gives `command: merge` the token of a GitHub App, in the job
  `merge` alone. The workflow "Land" then starts as well. Both may
  land: the second finds LANDED and is `ok`; if both settle outputs at one
  moment, one can fail at the lock of the state, and passes when it is run again.
- **Killed before the merge.** COMMITTED, reserved, not merged. A second attempt
  merges nothing (next), so a person merges.
- **Killed after the merge,** or after the request, which GitHub carries out
  without the job. Merged, COMMITTED, and no push workflow: nobody lands by
  itself. "Re-run failed jobs" does: the command finds the merge, and the
  landing follows. Or the workflow to land by hand. Until then others wait, and
  `tfbraid status` shows it.
- **A second attempt merges nothing.** Its word `committed` is of the first
  attempt, and a run can be started again for 30 days. The transaction can have
  been rolled back since, and a merge would then bring back what was undone. The
  job cannot ask the coordinator, since it has no credentials. It still finds a
  merge that is there. "Re-run all jobs" stops earlier, at the approval.
- **The report of the apply cannot be posted.** Then the job before the merge
  fails, and merge and landing are skipped, without a word on the pull request.
  The change may be applied. It stays that way on purpose: `committed` counts only
  from a job that did all of its work. docs/usage.md says what to do.
- **An apply that did not finish** (PARTIAL, QUARANTINED), or is blocked:
  `committed` is `false`, and neither job runs.

### An approval now also merges

The first paragraph of the plan comment says today that an approval applies the
commit "and nothing else". With the input `merge-method` given to `command:
comment` as well, it says that the run then merges the pull request with that
method, by the rules of the branch, and lands. Without the input nothing changes.
The method goes to the merge as an output of that comment and from nowhere else,
and the output is empty if the paragraph does not say it. So a comment cannot
promise less than the run does. The approval of the environment is no review: if the branch
asks for reviews, they are still needed. If it asks for nothing, the approval
alone brings the commit into the base branch.

### Files that decide about later runs

The trial showed that GitHub lets the token of a job merge a new file in
`.github/workflows`. From then on that file runs with the rights of the base
branch, and an environment that admits this branch alone admits it. Whoever
approved was asked about resources, and the plan shows no such file. So the
command leaves these pull requests to a person (decided after the trial). A merge
by hand costs little, the transaction stays reserved, and the landing follows on
the push.

- **Which.** Anything in `.github/`: what GitHub Actions runs, and more than that,
  because a list of the harmless files there would have to be kept. `CODEOWNERS` at
  the top, in `.github/`, and in `docs/`, where GitHub reads it [10]: who has to
  review. Anything in `.tfbraid/`, which is at the top of the repository only: what
  tfbraid checks by, and with which coordinator. The name of the directory itself
  counts too, since it can be a link or a submodule. Added, changed, removed, and
  renamed from or to; in any case of letters, which is the side of refusing.
- **From where.** `GET .../pulls/{n}/files` [11], in pages. It gives 3000 files at
  most, and the pull request says how many it has. A list that is empty, shorter or
  longer than that, has a file twice, or cannot be read refuses, and so do 3000 files
  and more.
- **Of which commit.** The list is of the last commit of the moment, and the merge
  names the applied one. Somebody who pushes another commit and the applied one again
  could show the list of the other. So the pull request is asked before and after
  the list, and each entry has to name the applied commit: GitHub puts it at the end
  of `contents_url`. That is not described. It was so for all 598 entries of 45
  pull requests of this repository; none of them was of a removed file, so of those it
  is not asked. If GitHub changes the form, the command refuses.
- **Said before the approval.** `command: comment` with `merge-method` asks the same,
  with the same code. If the run will not merge, the paragraph says that and why, in
  place of the promise, and the output `merge-method` is empty, so that the job
  `merge` is skipped. That needs no further right: `pull-requests: write` can read
  the list. The command asks again and by itself.
- **What it does not cover.** Files under other names that a workflow runs: a script,
  a composite action in another directory. A review by a code owner is the better
  protection, because the repository says what counts, and it holds for merges by
  hand; many repositories do not have it. A rule that restricts file paths is
  another thing: it is one of the push rulesets, which are for private and internal
  repositories, and it keeps the files out of every push [5].
- **No switch.** An input that turns this off, for a repository whose rules ask for
  a review by code owners, is possible later. Until somebody needs it, there is one
  behaviour to explain.

## Decided on 27 December 2026: the merge after an approval by a comment

Issue 223. All of the above is about a run on `workflow_run`, in which the reviewers of
an environment approved. Where a comment approves
([ADR 0011](0011-approval-by-comment.md)), the same two jobs follow the apply, in the
run that the comment started:

```
approval  reads; is the comment an approval?        actions, contents,
                                                    pull-requests: read
apply     environment tfbraid-apply; the same       runs code of the commit
          check, then apply of commit and digest    the same, and the role
applied   checks the report of the apply, posts     pull-requests: write
          it; outputs committed and digest
merge     only if committed; command: merge asks    actions: read, contents: write,
          about the comment again, then merges      pull-requests: write
land      only if merged; as above                  contents: read, and the role
```

**What says that the merge may be** is another thing here. After a review it is the
paragraph that the reviewers read, and its output `merge-method`. A run that a comment
starts has no such output: the comment of the plan is of another run, and anyone with
write access can edit it. So the approver says it, in the line that they write:
`... and merge with method <method>` after the digest. The line without those words
approves the apply alone, and is never merged.

**The job asks by itself.** In a run on `issue_comment`, `command: merge` goes through
steps 1 to 3 above, and then runs the script of `command: approval` on the event of the
run, with its own method. It merges only if that check passes now, the line is the one
of a merge with the method of the step, and the commit, the plan digest (a new input
of the merge, `digest`, from the report of the apply), and the pull request are those
of the comment. Then steps 4 to 8 follow, unchanged. ADR 0011 has the checks, the
three new words of a refusal (`apply-only`, `method`, `approval`), and what stays
unsafe.

**The job with the strongest token reads more here than after a review.** After a
review it reads nothing that the code of the change wrote but one word of the job
before it. Here it takes two such words, `committed` and the digest, and neither can
make a merge out of a comment that does not approve one. But it also runs all of the
script of `command: approval`, and that script downloads the artifact of the plan and
reads it: a zip that the code of the change could have made, since the job that
planned ran that code. The zip is read by `unzip`, and the report in it by `jq`, in a
process that holds the token of this job, with `contents: write`, and that has the name
of the branch and the runs of the plan from GitHub. So a fault in `unzip` or `jq` that
such a file could use is, in this job, a fault beside a token that can write the
repository; in the job `approval` it is one beside a token that can read. The script
bounds what it reads, as ADR 0011 says under "The zip": 8 MiB of the download, one
entry by its whole name that is no link, 4 MiB of it as a stream, no file but the zip
itself, and the tools get neither the token nor a name from the file as an argument.
The file is read only after a person on the list has named the commit, who did not
start a plan of it unless the step has `self-approval: "true"`; who opened the pull
request and who pushed is asked after it. The check cannot run without the
token, since every question of it is one to GitHub, so this is said here and not
taken away. A check in a job of its own, with a token that reads, whose answer the
job `merge` takes, would be the word of a job before it again, which is what this
decision is against.

**The event decides the path, and the command takes three.** At first every event but
`issue_comment` was merged on as after a review, so a merge step in a run on
`pull_request_review_comment`, or with no event at all, asked nobody whether anything
was approved. Now the event is a decision of its own, the first one after the inputs:

- `workflow_run`, the run that answers a plan, and `workflow_dispatch`, a run that a
  person starts and whose job names an environment (the apply by hand of the usage
  page): the approval was the review of an environment, and the command is as above.
  It refuses the inputs of the check there (`digest`, `plan-workflow`,
  `self-approval`), which would otherwise look as if they were compared.
- `issue_comment`: the comment of the run has to approve the merge, as said here.
- Every other event, and none: the refusal `event`, before GitHub is asked anything,
  so without a comment on the pull request, and no merge. `pull_request`,
  `pull_request_target`, `pull_request_review`, `pull_request_review_comment`,
  `discussion_comment`, `push`, and `schedule` are such events. A reusable workflow has
  the event of its caller, so `workflow_call` is never the name.

`workflow_dispatch` is taken because it merged before, and a repository can have built
the merge behind its apply by hand; the file of such a run can be that of any branch,
so the command protects nothing there that the token of the job does not already give
away, and the gate is the environment. No example merges in such a run, and it was not
tried.

**Tried on GitHub** on 31 December 2026, after this was decided: a comment approved the
apply and the merge with the method squash, and the run applied, merged, and landed; a
comment that was edited after the apply stopped the merge with `approval`; and a second
attempt found the merge that was there, or refused with `again` where there was none.
[docs/validation](../validation/2026-12-assumptions.md#the-merge-after-a-comment-on-github) has the runs.

**Still open,** beside what is under "What the trial showed": the methods merge and
rebase after a comment, a base branch with rules, the refusals `apply-only` and `method`
of the job that merges, which the job `approval` or the condition of the job came before
in the trial, the refusal with `event`, a merge on `workflow_dispatch`, and a stop by the
runner. They are tested
with the stand-in only.

## `apply_on: merge`: an issue of its own

This half is larger than the other, and shares nothing with it but the title. It
is not a switch of a workflow, but another way to say what a change is. It is split
off as issue 184, and `apply_on: merge` stays refused in `.tfbraid/config.yaml` as "not built
yet". What makes it large:

- **Base and head.** A change that is merged adds nothing to its base, and
  tfbraid compares with the newest base branch on purpose (13.1). The commit
  before the merge is no base: once any later merge has landed, it lacks that
  landing and is refused as `STALE_BASE`, and rightly, since its plan would undo
  it. So one of two merges in a row would always be refused. What would work is
  a base that tfbraid makes: the newest base branch *without* this change, as a
  rollback does (13.8), with the base branch as head. That brings along
  the limits of a rollback: changes that no longer revert, merges with several
  parents, what a squash hides.
- **MERGED_NOT_APPLIED** is today the refusal of just this situation. In the new
  mode it is the normal state between merge and apply, for every change that
  waits. The check would have to tell "waits for its apply" from "was
  forgotten", which needs a record of the merge that does not exist.
- **Several merges in a row.** The state lacks all that waits. Each plan has the
  others' changes as `pending` writes, and would take them along under its own
  approval, or has to wait for a transaction that is not there yet.
- **Approval.** The digest covers the tree of the head commit. The tree after the
  merge is another one as soon as the base branch moved, so an approval from the
  pull request fits no longer. It has to be asked after the merge, for a plan
  that is made then; `command: approval` works for an open pull request only.
- **A failed apply** leaves the base branch saying what the resources are not,
  for everyone, until it is retried, fixed forward, or reverted. That is the
  reason for the default (13.2).
- **Landing** is the small part: the commit is known, as for a repair.

Until then there is a way that is built: `tfbraid reconcile -apply` applies the
base branch where it differs, with an approval, and lands directly (13.9). It
takes all differences as one transaction, without saying whose they are.

## What stays unsafe

- The report of an apply can lie about COMMITTED (above).
- Between the end of the apply and the merge, a person can roll the transaction
  back, and the merge comes all the same. It is a matter of the time that two
  jobs take to start. Reconcile then reports the difference.
- The pull request can be pointed at another branch at the moment of the merge.
- A job with `contents: write` exists in the workflow. It runs `gh` and `jq` of
  the runner and the script of the pinned action. With runners that are kept, a
  job before it can have changed those: use runners of GitHub (docs/usage.md,
  "Whom a workflow can trust").
- A merge without a landing (killed in between) waits for a person.
- A pull request over several root modules has an apply for each. The merge knows
  of one, so the workflow is not for such a pull request.

## How it can be tested

1. **The scripts,** with a stand-in for `gh`: a merge; each refusal; an answer
   that is lost, with the pull request merged or not; a request that was
   pending; killed before the merge and after it, and then run again; a second
   attempt with the pull request open. That `bypass_rules: false`, the `sha`, and
   `direct_merge` are sent.
2. **`land`, with an engine,** after a merge, a squash, and a rebase of the applied
   commit into a base branch that moved, and a second landing: most of it is
   tested already, and the missing cases are added.
3. **The example** in docs/usage.md, by a test of its structure: the job that
   merges has no checkout and no cloud, the job that applies has no right to
   write, and each `if` is as above.
4. **A trial on GitHub,** in [e2e/merge](../../e2e/merge/README.md), with branches
   of its own as the base, so that nothing is merged into `main`. It has the cases,
   what came of them, and what only the owner can do.

Not planned: an administrator's token with `bypass_rules: false`. It would need a
secret in the trial.

## What the trial showed

On 27 December 2026, in this repository, with one account that opened the pull
requests and approved, OpenTofu, no cloud, and the action at e005e7b:

| Case | Run | What happened |
|---|---|---|
| merge commit | 52105861791 | merged by `github-actions[bot]` at the applied commit, and landed |
| squash of two commits | 52105844146 | the same |
| rebase of two commits | 52105844804 | the same; `land` found the change in the new commits |
| a commit that adds a file in `.github/workflows` | 52105857722 | the same: merged with the token of the job, and landed. Since then `command: merge` refuses it |
| a required check that is missing | 52105836981, first attempt | refused with `rules`, `mergeable_state` was `blocked`; the comment came, and no landing |
| the same, merged by a person after the rule was switched off, then "Re-run failed jobs" | 52105836981, second attempt | found the merge, replaced the comment, landed |
| a push while the apply ran | 52111353428 | the approved commit was applied; refused with `moved`; no landing |
| an approval that an administrator skipped, which was not planned | 52105835396 | `command: approval` refused, as in the trial of ADR 0009; nothing was applied or merged |

- The four merges by the token came within 75 seconds, into one branch, so three of
  them met a base that had moved since their plans. The approved digests still
  matched.
- A run that is started again shows every job with the number of the new attempt,
  also those that did not run again. The times of the jobs tell them apart.
- The workflow file was merged into a branch of the trial, not into the default
  branch, in a repository of a user. Nothing more is known about when GitHub lets
  the token of a job do that. It was reason enough to refuse in the command itself.

**Still open:**

- What GitHub does with `direct_merge` where a merge queue is asked for by a classic
  branch protection, and whether the rules of the branch then name it. GitHub has no
  merge queues for a repository of a user [9], so this repository cannot show it.
- GitHub Enterprise Server, the token of an app, and that of an administrator.
- What the list of files looks like for a file that was removed, and for a submodule.
- What `mergeable_state` is where the branch is behind or in conflict, and what
  GitHub answers to a method that the repository does not allow. Only the wording
  depends on it.
- A job that is killed between the request and its answer, and a request of
  somebody else that is pending: both only with the stand-in.
- That no workflow starts on the push of such a merge is from the documentation
  [6]. The trial could not show it: no workflow here runs on a push to its branches.
- The landing in an environment of its own, and with a coordinator that several
  runs share.

The two workflows are removed since: the trial had ended, and one of them had a job
that may write contents. They did nothing by themselves: they ran for pull requests to
`trial-base` and `trial-base-rules`, which exist only during a trial, and applied and
merged only after an approval of the environment `approval-trial`. The example in
docs/usage.md was compared with them by a test, which now checks the example itself.

## Consequences

- One approval ends with a change that is applied, merged, and landed. The time
  in which others are blocked no longer depends on when a person merges.
- A workflow of today goes on unchanged: the jobs are new, and so are the
  inputs, and nothing merges by default.
- Who uses the token of the job loses the push workflows for these merges.
- GitHub Enterprise Server merges by hand.
- ADR 0009 said that the job gives GitHub the approved commit as `sha`. That
  stands; the call is another one.

## Sources

Read on 27 December 2026: `github/rest-api-description` at 969698b, and
`github/docs` at 4810584, whose paths are below `content/` unless said otherwise.

1. `descriptions/api.github.com/api.github.com.json`: "Merge a pull request",
   "Merge a pull request asynchronously", "Get the result of an asynchronous
   merge", "Get a pull request", and the schema `pull-request-stack`
2. `descriptions/ghes-3.19` to `ghes-3.23`: no path `merge-async`
3. `src/github-apps/data/fpt-2026-03-10/server-to-server-permissions.json` (from
   the top of `github/docs`)
4. `repositories/configuring-branches-and-merges-in-your-repository/managing-protected-branches/about-protected-branches.md`
5. `repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/available-rules-for-rulesets.md`
6. `data/reusables/actions/actions-do-not-trigger-workflows.md` (from the top)
7. `actions/how-tos/manage-workflow-runs/re-run-workflows-and-jobs.md`
8. Source 1, "Get rules for a branch"
9. `data/reusables/gated-features/merge-queue.md` (from the top)
10. `repositories/managing-your-repositorys-settings-and-features/customizing-your-repository/about-code-owners.md`
11. Source 1, "List pull requests files"
