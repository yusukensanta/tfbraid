# The trials of a landing on a push and of an apply by hand, on GitHub

Two examples of [docs/usage.md](../../docs/usage.md#github-actions) that no other
trial covers. **They have not run yet.** Nothing of them reaches a cloud, holds a
secret, or merges into `main`.

| File | What it is |
|---|---|
| `main.tf` | the root module of the landing: a value and an output |
| `.github/workflows/trial-land.yml` | the example [Land](../../docs/usage.md#land), and after it the command of [Reconcile](../../docs/usage.md#reconcile), on a push to `trial-land` |
| `.github/workflows/trial-apply.yml` | the example [Apply by hand](../../docs/usage.md#apply-by-hand), for a pull request that `trial-approval-plan` planned |

The comment at the top of each workflow says what differs from the example and why,
and a test compares the two.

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

## Moving the pin

Both workflows pin tfbraid to v0.4.1. To try another release, put the commit of its tag
and its version into every line `uses: yusukensanta/tfbraid@...` of the two files. For
`trial-apply`, move `trial-approval-plan.yml` to the same release in the same commit: the
digest of a plan is compared with one that the apply makes, and another version can make
another. Leave both alone while a trial is going on.

## What they do not try

The environment of the landing, which admits the default branch alone; a schedule; a
cloud role; a coordinator that runs share; a private repository; and an approval by a
second person.
