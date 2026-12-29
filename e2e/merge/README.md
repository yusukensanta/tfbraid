# The trial of a merge after an apply, on GitHub

[ADR 0010](../../docs/adr/0010-merge-in-a-job-of-its-own.md) has the design: after
an approval, one run applies a change, merges its pull request, and lands it. This
directory and two workflows tried that on GitHub itself.

| File | What it was |
|---|---|
| `main.tf` | the root module: a value and an output, and no resource of any cloud |
| `.github/workflows/trial-merge-plan.yml` | planned a pull request to a branch of the trial that changed this directory |
| `.github/workflows/trial-merge.yml` | posted the plan, waited for the reviewer, applied, merged, landed, and recorded what GitHub said |

**Nothing was merged into `main`.** The base of every pull request was `trial-base`
or `trial-base-rules`, and the second workflow took no other. The state was empty
in every run and was thrown away; the coordinator and the state were files that one
job handed to the next. There was no secret and no cloud role. **Do not copy that
part into a real workflow.** The comment at the top of `trial-merge.yml` said what
else differed from the examples of [docs/usage/github-actions.md](../../docs/usage/github-actions.md#merge-and-land-in-the-same-run).

It ran on 27 December 2026: see [how it ended](#how-it-ended).

**The trial ended, and its two workflows are removed** (issue 230). They were last in the repository at commit
`f583977ebbfd397c519005ff6bbf7ce0c949ad8e`:
`git show f583977ebbfd397c519005ff6bbf7ce0c949ad8e:<path>` prints one. What follows is the record of the trial, written
while they were there.

## What only the owner can do

In one sitting, in this order:

1. **Before:** a ruleset for the branch `trial-base-rules` alone. Settings, Rules,
   Rulesets, New branch ruleset: active, an empty bypass list, "Require status
   checks to pass" with the check `trial-gate`, which nothing ever reports, and
   without "Require branches to be up to date". The environment
   `approval-trial` stays as it is
   ([its setup](../approval/README.md#set-up-once)).
2. **Approve six runs,** the cases A to F below: "Review deployments",
   `approval-trial`, "Approve and deploy". Not "Start all waiting jobs", which
   skips the approval and is refused. The pull requests are independent. F comes
   last, and only once somebody watches its run, because a push has to come while
   its apply runs.
3. **Case E, when its run has failed:** set the ruleset to "Disabled", merge that
   pull request by hand, and click "Re-run failed jobs" on the page of the run.
4. **After:** delete the ruleset.

## What is prepared for it

Anyone who may push does this, once the workflows are on `main`: the branches
`trial-base` and `trial-base-rules`, both at `main`, and a pull request for each
case. Each adds one file with a `terraform_data` of its own to this directory, so
that they do not conflict. The end of the name of the branch chooses the method:
`-squash`, `-rebase`, and otherwise a merge commit.

| Case | Base | Pull request | Expected |
|---|---|---|---|
| A | `trial-base` | one commit | merged by `github-actions[bot]` with a merge commit, and `land` is `ok` |
| B | `trial-base` | two commits, branch `...-squash` | the same, squashed |
| C | `trial-base` | two commits, branch `...-rebase` | the same, rebased |
| D | `trial-base` | also adds a file in `.github/workflows` that runs on `workflow_dispatch` only | with the action at e005e7b: not known before the trial. With a newer one: the comment says that the run will not merge, and the jobs `merge` and `land` are skipped |
| E | `trial-base-rules` | one commit | refused with `rules`; the comment on the pull request says that the change is applied. After the merge by hand and the second attempt: `merged` is `true`, that comment is replaced by one that says so, and `land` is `ok` |
| F | `trial-base` | one commit; another is pushed while the job `apply` runs | refused with `moved` |

The branches of the cases come before the ruleset: a required check can keep a branch
from being created. For F, the apply has checked the approval when the second step
of its job has ended; a commit with `[skip ci]` in its message asks for no run of
its own.

A, B, and C approved right after each other also show merges into a base branch that
moves.

The summary of each run has a table of what the jobs made of it, and under "What
GitHub says" the state of the pull request afterwards: for E and D,
`mergeable_state` is what the word of a refusal is chosen by.

## How it ended

| Case | Pull request, run | What came |
|---|---|---|
| A | 191, [52105835396](https://github.com/yusukensanta/tfbraid/actions/runs/52105835396) | not applied: an administrator had skipped the approval, and `command: approval` refused. D and F show what A was for |
| B | 192, [52105844146](https://github.com/yusukensanta/tfbraid/actions/runs/52105844146) | as expected |
| C | 193, [52105844804](https://github.com/yusukensanta/tfbraid/actions/runs/52105844804) | as expected |
| D | 194, [52105857722](https://github.com/yusukensanta/tfbraid/actions/runs/52105857722) | **merged** by `github-actions[bot]`, workflow file included, and landed. `command: merge` refuses such a commit since then |
| E | 195, [52105836981](https://github.com/yusukensanta/tfbraid/actions/runs/52105836981) | as expected, in both attempts; `mergeable_state` was `blocked` in the first |
| F | 196, [52105861791](https://github.com/yusukensanta/tfbraid/actions/runs/52105861791) | approved before anybody watched, so nothing was pushed in time: merged with a merge commit and landed |
| F again | 191, [52111353428](https://github.com/yusukensanta/tfbraid/actions/runs/52111353428) | as expected: applied, refused with `moved`, not landed |

What follows from them, and what is still open, is in the
[ADR](../../docs/adr/0010-merge-in-a-job-of-its-own.md#what-the-trial-showed). The
comments are at the pull requests, and the page of each run has its table in the
summary.

## What it does not try

- A merge queue: GitHub has them for repositories of organizations only, and this
  one belongs to a user. `command: merge` refuses where the rules of the branch
  name one; whether a queue of a classic branch protection is listed there stays
  open, and what GitHub answers then.
- A coordinator that two runs share, and a cloud role.
- An environment for the job `land`. That an environment for `main` alone admits a
  run on `workflow_run` is known from the [trial of the approval](../approval/README.md).
- A token of an administrator or of an app.
- A job that is killed in the seconds between the request and its answer. E tries
  what comes after it: a second attempt that finds the merge.
