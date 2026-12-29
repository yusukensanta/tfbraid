# The trials of a landing on a push and of an apply by hand, on GitHub

Two examples of [docs/usage/github-actions.md](../../docs/usage/github-actions.md#github-actions) that no other
trial covers. They ran on 27 December 2026: see [how it ended](#how-it-ended).
Nothing of them reached a cloud, held a secret, or merged into `main`.

**The trial ended, and their workflows are removed** (issue 230). They were last in the repository at commit
`f583977ebbfd397c519005ff6bbf7ce0c949ad8e`:
`git show f583977ebbfd397c519005ff6bbf7ce0c949ad8e:<path>` prints one. What follows is the record of the trial, written
while they were there.

| File | What it is, or was |
|---|---|
| `main.tf` | the root module of the landing: a value and an output |
| `.github/workflows/trial-land.yml` | the example [Land](../../docs/usage/github-actions.md#land), and after it the command of [Reconcile](../../docs/usage/github-actions.md#reconcile), on a push to `trial-land`. Removed |
| `.github/workflows/trial-apply.yml` | the example [Apply by hand](../../docs/usage/github-actions.md#apply-by-hand), for a pull request that `trial-approval-plan` planned. Removed |

The comment at the top of each workflow said what differed from the example and why,
and a test compared the two while they were there.

## The landing

The branch `trial-land`, made from `main`, is the base. Three pull requests to it each
add one file here, and are merged one after the other: with a merge commit, squashed,
and rebased, the last two with two commits each. A person or a token of a person has
to merge: a merge with the token of a job starts no workflow.

Expected of each run: the first step finds the pull request, seconds after the push;
`land` is `ok`; and `reconcile` finds no difference. The push that makes the branch
starts a run, too. No pull request was merged into `trial-land` for it. If the commit
came to `main` with a pull request, the lookup finds that one, and the landing of a
change that is not in this directory then ends in an error or as blocked: make the
branch with one commit of its own on top, for which nothing lands.

## The apply by hand

It needs a pull request to `main` that changes `e2e/approval`, which
`trial-approval-plan` plans, and which is never merged. `trial-approval` offers it as well:
leave that run alone. Take the commit and the digest from the first paragraph of the
comment, start `trial-apply` on `main` with them, and approve `approval-trial` with
"Review deployments". Expected: `COMMITTED`, in a comment.

These need no approval. In each, the job `check` fails with this error, the other jobs
are skipped, and nothing waits. Start them before the one to approve, and each when the
one before has ended: the runs of one pull request share a `concurrency` group, in which
GitHub cancels a run that is pending when another comes:

| Started with | Error |
|---|---|
| `pr`: `7 x` | `pr is not the number of a pull request` |
| `commit`: `main` | `commit is not the full ID of a commit` |
| `digest`: 64 digits without `sha256:` | `digest is not the digest of a plan` |
| `pr`: a number that no pull request has | `the pull request cannot be read` |
| a pull request that is closed, with its last commit | `the commit is not the last one of an open pull request of this repository for main` |
| the open one, with a commit that is not its last | the same |

## How it ended

| Case | Pull request, run | What came |
|---|---|---|
| the push that made `trial-land` | [52117944836](https://github.com/yusukensanta/tfbraid/actions/runs/52117944836) | no pull request found, all later steps skipped |
| merge commit | 205, [52117995154](https://github.com/yusukensanta/tfbraid/actions/runs/52117995154) | found, and every step green |
| squash | 206, [52118012214](https://github.com/yusukensanta/tfbraid/actions/runs/52118012214) | the same |
| rebase | 207, [52118030535](https://github.com/yusukensanta/tfbraid/actions/runs/52118030535) | the same |
| the six refusals, in the order above | [52118057139](https://github.com/yusukensanta/tfbraid/actions/runs/52118057139), [52118083190](https://github.com/yusukensanta/tfbraid/actions/runs/52118083190), [52118117450](https://github.com/yusukensanta/tfbraid/actions/runs/52118117450), [52118263166](https://github.com/yusukensanta/tfbraid/actions/runs/52118263166), [52118290760](https://github.com/yusukensanta/tfbraid/actions/runs/52118290760), [52118326048](https://github.com/yusukensanta/tfbraid/actions/runs/52118326048) | as expected |
| the apply | 208, [52118423483](https://github.com/yusukensanta/tfbraid/actions/runs/52118423483) | approved, applied, and `COMMITTED` in the comment. The pull request was closed and not merged |
| a branch that names `approval-trial` | [52117335047](https://github.com/yusukensanta/tfbraid/actions/runs/52117335047) | GitHub refused the job, and no step ran |

The log of v0.4.1 does not say what a green `land` or `reconcile` ended with: that is in the
summary on the page of each run.
[docs/validation](../../docs/validation/2026-12-assumptions.md#the-example-workflows-on-github)
has what follows from the runs.

Both workflows pinned tfbraid to v0.4.1, as `trial-approval-plan.yml` did: the digest of a
plan is compared with one that the apply makes, and another version can make another.

## What they do not try

The environment of the landing, which admits the default branch alone; a schedule; a
cloud role; a coordinator that runs share; a private repository; and an approval by a
second person.
