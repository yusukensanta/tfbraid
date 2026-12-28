# The trial of an approval by a comment

[ADR 0011](../../docs/adr/0011-approval-by-comment.md) has the design: a comment by
somebody on a list approves exactly the commit and the plan that it names. This trial
ran on 27 December 2026 ([how it ended](#how-it-ended)).

**The trial ended, and its workflows and its list of approvers are removed** (issue 230). They were last in the repository at commit
`f583977ebbfd397c519005ff6bbf7ce0c949ad8e`:
`git show f583977ebbfd397c519005ff6bbf7ce0c949ad8e:<path>` prints one. What follows is the record of the trial, written
while they were there.

| File | What it was |
|---|---|
| `.github/workflows/trial-approval-comment.yml` | answered the comment: checked, applied, and recorded what GitHub said |
| `.github/workflows/trial-approval-plan.yml` | planned a pull request that changed `e2e/approval`; that of [the other trial](../approval/README.md) |
| `.tfbraid/approvers.json` | who may approve: the owner of this repository. It was for this trial alone, since nothing else here read it |

It has no secret, no cloud role, and nothing to lose. A plan of `e2e/approval` also
starts the other trial, whose run then waits for a reviewer. Leave it waiting, or reject
it: it has nothing to do with this one.

## Set up, once

The environment `approval-comment-trial`: `main` as the only branch, by its name; no
reviewers, no secret, no variable. Make it before the first comment: one that nobody
made is made by GitHub without a rule, and the trial would still seem to work.

## One visit

Prepared beforehand: a pull request with two commits that each change `input` in
`e2e/approval/main.tf`, pushed one after the other, each after the plan of the one before
has ended. The lines below are written out for the owner, from the comments with the
plans: `tfbraid apply`, the commit, and the digest.

| | What the owner does on the pull request | Expected |
|---|---|---|
| B | comments with a few words | a run, every job skipped |
| E | edits that comment into the line of the last commit | no run |
| D | comments with the line of the first commit | `approval` fails: not the last commit |
| C | comments with the line of the last commit, one digit of the digest changed | `approval` fails: not the digest of the last plan |
| A | comments with the line of the last commit | `apply` ends with `ok`, a comment with `COMMITTED`; in `record`, the check without `self-approval` is refused |
| G | on the page of the run of A: "Re-run all jobs" | `approval` fails: started again |

The first refusal of D is that the pull request has another last commit, and it comes
after everything else was found in order. In C and D the job `apply` is skipped, and the
environment has no entry of them.

Left out: an edit or a deletion in the moment between the comment and the check, which is
a race; a second account that is not on the list, and a pull request from a fork, which
both need a second account. The tests of `action/gate_comment_test.go` have all of these
with a stand-in for GitHub.

Only on the owner's word, because a tool would comment as the owner: the line from an app
that acts for them (expected: refused), and from `gh` with a token of theirs (expected:
applied, which is the limit that docs/usage.md names).

## How it ended

Pull request 190. A, B, D, E, and G ended as the table says, but for one thing in A.

| Case | Run |
|---|---|
| A | [52139063161](https://github.com/yusukensanta/tfbraid/actions/runs/52139063161/attempts/1), first attempt: `COMMITTED` |
| B | [52138978893](https://github.com/yusukensanta/tfbraid/actions/runs/52138978893) |
| D | [52139031051](https://github.com/yusukensanta/tfbraid/actions/runs/52139031051) |
| E | no run |
| G | [52139063161](https://github.com/yusukensanta/tfbraid/actions/runs/52139063161/attempts/2), second attempt |

- **C was not done as written.** Nobody wrote a line with a changed digit. In its place the
  plan was started again, which gave it another digest, since each plan of this trial makes a
  coordinator with a key of its own. The line of A, written once more, was then refused as not
  that of the last plan:
  [52139227818](https://github.com/yusukensanta/tfbraid/actions/runs/52139227818).
- In A, the check without `self-approval` was refused because that plan was running again, and
  not because the approver had started it. That refusal is in D and in 52139227818.
- The rule of the environment was not verified: the API did not let the session that read the
  results see it.

What follows from it, and what was not shown, is in the
[ADR](../../docs/adr/0011-approval-by-comment.md#what-the-trial-showed).

The workflow pinned the commit 2796fa4 for the approval, which has the check that was tried.

## Reading a run

The summary of the job `record` has the forms of what GitHub said, without the text of
the comment, and what was made of it. A refusal has its reason under "Annotations".
