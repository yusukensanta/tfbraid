# The trial of an approval on GitHub

[ADR 0009](../../docs/adr/0009-approval-on-github.md) has the design: a
reviewer approves a waiting run on GitHub, and that approval applies exactly the
commit and the plan that the run names. This directory and two workflows tried
it on GitHub itself.

**The trial ended, and its two workflows are removed** (issue 230). They were last in the repository at commit
`f583977ebbfd397c519005ff6bbf7ce0c949ad8e`:
`git show f583977ebbfd397c519005ff6bbf7ce0c949ad8e:<path>` prints one. What follows is the record of the trial, written
while they were there.

| File | What it was |
|---|---|
| `main.tf` | the root module: one `terraform_data`, which is a value and no resource of any cloud |
| `.github/workflows/trial-approval-plan.yml` | planned a pull request that changed this directory |
| `.github/workflows/trial-approval.yml` | posted the plan, waited for the reviewer, applied, and recorded what GitHub said |

Both were the examples of [docs/usage/github-actions.md](../../docs/usage/github-actions.md#github-actions);
the comment at the top of each said what differed and why. The state was empty in
every run and was thrown away with the runner, so each apply created the one
value again. The coordinator was a file that the plan job handed to the apply
job. Nothing of this had a secret, a cloud role, or anything to lose.

**Do not copy the file of the coordinator into a real workflow.** There the
coordinator is a place that a job which runs the code of a change cannot write.

## Set up, once

The environment `approval-trial`, before the workflows are on `main`: one
required reviewer, `main` as the only branch, "Prevent self-review" off, no
secret, no variable. "Allow administrators to bypass configured protection
rules" is left on for the trial, because skipping the wait is one of the cases.

## The cases

A pull request that changes `input` in `main.tf` starts a run for each push. No
pull request of the trial is merged. Four runs that wait, in two pull
requests, need one visit of the reviewer:

| Run | Pull request, commit | What the reviewer does | Expected: job `apply` | Expected in `record` |
|---|---|---|---|---|
| A | first, its only commit | approve | success, result `ok`, a comment with `COMMITTED` | one entry `approved`; `command approval` refuses as it is by default if the reviewer started the plan or opened the pull request, and passes with `self-approval` |
| B | second, first commit; two were pushed after it | approve | failure at its first step: the commit is not the last one | one entry `approved`, and both refuse |
| C | second, second commit; one was pushed after it | reject | failure, no step ran | one entry `rejected`, and both refuse |
| D | second, last commit | skip the wait, as an administrator: not "Review deployments", but "Start all waiting jobs" | failure at its first step: nobody approved | one entry `skipped`, and both refuse |

Push the commits of the second pull request one at a time, each after the
comment on the one before it is there: a run whose commit is not the last one
any more when it looks offers nothing.

Each run also shows, under `pull_requests`, what GitHub lists for the plan,
and the comment on the pull request shows the link to the run that waits.

## How it ended

On 27 December 2026 all four cases ended as the table says; the pull requests
were 180 and 181, and are closed.

| Case | Run |
|---|---|
| A | [52078939339](https://github.com/yusukensanta/tfbraid/actions/runs/52078939339) |
| A again: meant as D, and approved by mistake | [52079172840](https://github.com/yusukensanta/tfbraid/actions/runs/52079172840) |
| B | [52078930178](https://github.com/yusukensanta/tfbraid/actions/runs/52078930178) |
| C | [52079049668](https://github.com/yusukensanta/tfbraid/actions/runs/52079049668) |
| D | [52092399499](https://github.com/yusukensanta/tfbraid/actions/runs/52092399499) |

What follows from them is in the
[ADR](../../docs/adr/0009-approval-on-github.md#what-the-trial-showed). They ran
with the action of v0.4.0, where the refusal of D has a more general message
than it has since.

## Reading a run

The page of a run has the answers in its summary, under "What GitHub says about
this run" and "What was made of it", and the reasons of a refusal under
"Annotations". The job `record` runs after a rejection, too. What was said about
a run can also be read at
`https://api.github.com/repos/yusukensanta/tfbraid/actions/runs/<run>/approvals`.

## What it does not try

- An approval by a second person. With one account, `self-approval` is what lets
  an approval pass.
- A pull request from a fork.
- A cloud role, and what its trust policy admits.
- A coordinator that two applies share.
