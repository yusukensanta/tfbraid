# ADR 0009: Approve a plan through an environment with required reviewers

Status: accepted

Built: `command: approval` of the action, and the digest and the link to the run
in the first paragraph of `command: comment`, both tested with a stand-in for
`gh`; the workflows of the trial in this repository
([e2e/approval/](../../e2e/approval/README.md)), which ran on GitHub and are
removed since ([docs/validation](../validation/2026-12-assumptions.md#the-example-workflows-on-github)
says at which commit they were last there); and the
example in docs/usage.md, which is in
[docs/usage/github-actions.md](../usage/github-actions.md#comment-and-apply)
since the guide was split into pages (what else this record says docs/usage.md
has is in the pages of [docs/usage/](../usage/)). Under "What the trial showed" is what is known from
it. A number in brackets is a source at the end, which was
read. "Reasoned" marks what follows from those and was not tried. "Tried" was
run on a machine, not on GitHub.

## Context

`tfbraid apply -digest` applies one plan of one commit or nothing (DESIGN.md
13.2). What is missing is the way from a person's approval to that command:
today a person copies commit and digest from a comment into a form. Issue 36
wants the approval itself to start the apply.

Fixed beforehand: no `pull_request_target`; no write credentials in a job that
plans; the plan job runs code of the pull request and is not trusted; the
digest check of tfbraid has the last word; the head is a full commit ID.

### What GitHub does

| Event | Workflow file and `GITHUB_REF` | Who causes it | Pull request from a fork |
|---|---|---|---|
| `pull_request` | of the merge commit of the pull request; `refs/pull/N/merge` [1, 2] | whoever pushes to it | read-only token, no secrets [2, 3] |
| `pull_request_review` | the same [1, 2] | anyone with read access can review [4] | the same [2, 3] |
| `issue_comment` | of the default branch; the default branch [1] | anyone who can comment | runs in the base repository [3], and is not among the events that GitHub restricts for forks [2] |
| `workflow_run` | of the default branch; the default branch [1] | the end of a run of the named workflow, whoever wrote that run's file | has secrets and a write token even if the first run had not [1]; `actions/checkout` v7 refuses the commit of a fork [5] |
| `workflow_dispatch` | of the branch or tag that it is started on [1] | write access [6] | none |

- **Environments.** A job that names an environment does not start before the
  rules of the environment pass [7]. Required reviewers are up to six users or
  teams with at least read access, and one of them is enough. The API that sets
  them knows the types `User` and `Team` and no app [22]. Self-review can
  be prevented: who initiated the deployment cannot approve it. Administrators
  can bypass the rules unless that is switched off [7]. A job waits up to 30
  days [8]. The rule for branches is compared with `GITHUB_REF` [7], so an
  environment for `main` alone admits `issue_comment` and `workflow_run`, and
  refuses `pull_request` and `pull_request_review` (reasoned).
- **Where they exist.** Public repositories have all of this on every plan.
  In private ones, the rule for branches needs Pro, Team, or Enterprise, and
  **required reviewers need Enterprise** [7, 9]. On the Free plan the rules of
  a public repository are ignored once it becomes private. An environment that
  a workflow names and nobody made is created, without rules [10].
- **What the reviewer sees.** The run page, with a button "Review deployments"
  and a field for a comment [11]. The summaries of jobs that have finished are
  on the same page [12]. So a job that waits shows no plan itself, but a job
  before it can.
- **Who approved** can be read afterwards: `GET .../actions/runs/{run_id}/approvals`
  gives state, user, and environment, with `actions: read` [13]. The state is
  `approved`, `rejected`, or `pending`; the trial found a fourth, `skipped`. An entry has no time, and no order is
  promised, so of two entries nobody can say which is the later one. No paging
  is described.
- **Comments.** Anyone with write access can edit the comment of another person
  on a pull request [14]. A summary cannot be changed after its step [12].
- **Who somebody is.** `author_association` says how an author is associated
  with the repository (`MEMBER`, `COLLABORATOR`, and others) [15] and names no
  permission. `GET .../collaborators/{user}/permission` gives the permission
  and the role; `permission` shows `maintain` as `write`, so a check for
  maintainers has to read `role_name` [16].
- **Cloud roles.** The subject of a job with an environment names the
  environment, whatever the event. Without one it is `pull_request` for the
  events of a pull request, else the ref [17]. So for `issue_comment` and
  `workflow_run` without an environment it is that of the default branch, the
  same as for a push to it (reasoned). Repositories made after 15 July 2026 have
  a subject with IDs in it [17]: print it, do not write it from memory.
- **No chain by the token.** What a workflow does with `GITHUB_TOKEN` starts no
  other workflow, but for `workflow_dispatch`, `repository_dispatch`, and some
  events of a pull request, which then wait for approval [18]. So a comment that
  a workflow of an attacker writes cannot start one on `issue_comment`.
- **The known attack** on approvals: somebody approves, the attacker pushes,
  and the job checks out the branch as it is by then. GitHub's own CodeQL query
  for it covers environments and labels and asks for a commit ID in place of a
  ref [19]. A comment event has the number of the pull request and not its head
  commit, so a comment command that does not name the commit has this gap by
  its nature (reasoned).

### The three candidates

| | Comment `tfbraid apply <commit> sha256:...` | Review "Approve" | Environment with required reviewers |
|---|---|---|---|
| Who approves, enforced by | our script, which asks the permission API | our script again: anyone with read access can approve a review | GitHub, before the job gets a runner or a cloud role; a list of people in the settings |
| Who says the digest | the reviewer, who copies it from the comment | nobody; it is taken from the file of the plan job | the run, which fixed commit and digest before it asked; the reviewer sees both and approves that run |
| Push after the approval | commit and digest are in the comment: the old plan or none | the review has a `commit_id` to compare | the run holds the old commit and digest: that plan or none |
| Stolen or edited comment | a stolen account approves. An edit does nothing if only `created` starts the job | the same; `edited` and `dismissed` are events, too | no comment decides anything. A stolen account of a reviewer approves |
| Forks | can comment, and are refused by the script | can review, and are refused by the script | the run names no pull request, so nothing is offered |
| Own change | the script can compare the author of the pull request, and everyone who pushed to its branch (check 6) | GitHub is known to refuse the approval of the author (not found in what was read), not of others who pushed | "Prevent self-review" compares who initiated the run; our check compares who started the plan, who opened the pull request, and who pushed to its branch |
| Set up | the script and its list of approvers; an environment for `main` alone, for the role | the same, and a second workflow: the first runs the file of the pull request, at a ref that the environment refuses | the environment and its reviewers |
| Private repository | needs Pro or Team | needs Pro or Team | **needs Enterprise** |
| The person | copies a line into a comment | approves; the same click also counts for the merge | opens the link in the plan comment, reads, clicks "Approve and deploy" |

All three share one limit, and none can lift it. The text of the plan is made
in a job that ran code of the pull request. Such code can plan honestly, keep
the true digest, and show another text. The digest check does not see that,
since the digest is right. What a reviewer can trust is the commit, so the
approval is of the commit, and the plan text is a help to read it (13.10,
"What a job reports").

## Decision

**An environment with required reviewers, offered by the workflow that posts
the plan comment.** It is the only candidate in which GitHub, and no script of
ours, decides who may approve; the only one in which nobody copies anything;
and it needs the least new code. The workflow on `workflow_run`, which today
has the job `comment`, gets a second job:

```
plan      on pull_request      untrusted; read only; uploads report and comment
comment   on workflow_run      job 1: checks the report, posts it, shows it in the
          (default branch)     summary; outputs commit (from the event) and digest
                               job 2, apply: environment tfbraid-apply, waits;
                               checks the approval; applies that commit and digest
                               job 3: posts the report of the apply
```

Commit and digest pass from job 1 to job 2 as outputs, which `command: comment`
has already: the digest only from a report that names the commit of the event.
Both are fixed before anyone is asked, so there is no moment between check and
use in which another commit could take their place.

**Job 2 checks the approval itself, before it checks out anything.** Settings
can be missing or ignored (above), and then a job would start that nobody
approved. So a new `command: approval` of the action, which like `comment`
installs nothing and runs no code of the change, refuses unless all of this is
certain:

1. The event is `workflow_run`, and this is the first attempt of the run. A
   retry is a new plan and a new approval.
2. GitHub has a recorded approval of this run for this environment, by a user.
   No record, any rejection, a wait that was `skipped`, a `pending` entry, an
   entry of a bot, or an answer that cannot be read is a refusal. GitHub is not known to let an app be a reviewer, so an entry of
   one is not understood, and what is not understood refuses.
3. The approver is not the actor or the triggering actor of the run of the plan,
   and not the author of the pull request. This does not depend on whom
   "Prevent self-review" takes for the initiator. Accounts are compared by ID,
   since a login can be changed. If GitHub does not name one of the three, it is
   a refusal. It is one, too, if one of the three is `github-actions[bot]`, the
   token of a job: a reviewer can let a workflow of their own branch push for
   them, and nobody can tell who is behind it. It is known by its login, since
   its ID is another one on GitHub Enterprise Server. Other apps are allowed.
   `self-approval: "true"` switches all of this off, for a team of one.
4. The event of the plan lists the pull request. An empty list is a refusal:
   the workflow takes the number from that list, so without one it has nothing
   to apply; and what an empty list can stand for is a fork, or a pull request
   that was closed meanwhile. The pull request is open, is of this repository,
   and goes to the branch that the workflow names as its base. A pull request to
   another branch would bring its own `.tfbraid/` as the base.
5. Its last commit is the approved one.
6. The approver never pushed to the branch of the pull request ("Who pushed",
   below). `self-approval` switches this off, too, and then it is not asked.

It asks for the pull request after all else but check 6, since its head is what can
move; check 6 needs the name of its branch. It fails
closed: whatever ends the script before the last line ends it with exit code 1
and without outputs, and the apply takes its commit from those. Nothing that
GitHub answers is printed, but the login of the approver after its form was
checked. That login becomes the actor of the transaction, which otherwise would
be whoever the run is counted to.

**Who pushed** (issue 185) is said by "List repository activities" for the branch, with
`contents: read` [23]. The first version of this record did not know of it. One text of
code asks it for both ways of approving, this one and that of
[ADR 0011](0011-approval-by-comment.md):

- **Every push counts,** whether or not its commit is still in the branch: a push, a
  push by force, the creation of the branch, and a merge into it, by whatever kind
  GitHub names. That is stricter than "since it left the base branch", and needs no
  order of commits. A merge of the base branch ("Update branch") counts as well. What
  a person does then: someone else approves. Only a deletion of the branch does not
  count, since it brings no commit.
- **The list has to be whole.** It has an entry whose `after` is the approved commit,
  an entry with nothing before it, which is the creation of the branch, and for every
  other `before` an entry with that `after`. So a list that ends early, or has a gap,
  is a refusal. This was so for each of the 48 branches of this repository, with 469
  entries, on 27 December 2026 (seen), and does not depend on the order of the list or on
  how far back GitHub keeps it, which no page says.
- **Also a refusal,** each with its own message: an answer that is an error (the
  permission is named), an empty list, an entry without an actor, and more than 1000
  entries, or 8 MiB. The longest list here had 167 for a branch that was used for
  many pull requests. A list of another form is one, too, or of another branch.
- **A branch that was deleted and made again** has one list for its name (seen for the
  deletion: it is an entry, and what was before it stays). Everyone who pushed to the
  earlier one counts. That is more than is needed, and on the safe side.
- **A branch that is renamed** closes its pull request [24]. A new pull request
  from the new name is needed, and what the list has for that name was not tried. If it lacks what was
  before, the check for a whole list refuses; if GitHub writes the new name as a new branch, it
  passes, and who pushed under the old name is not known. That is the limit below.
- **The name of the branch** is text of who made it. It leaves jq as it stands in a URL, and
  is compared so with the name in each entry.
- **An app** has an actor of its own, and so has the token of a job. Such a push is
  taken as it is: who made the app push is not known. Unlike in check 3, this goes for
  `github-actions[bot]`, too, so that a workflow that formats the files of a branch
  does not keep everyone from approving it. If its push is the last one, check 3 refuses.

**What checks 3 and 6 are worth:** they stop a mistake and the plain case, also a commit
of the approver under one of somebody else. They do not
hold back a reviewer who may also push and wants to get round it. The list is of one
branch: who pushed the same commits to another one, from which this one was made, which
was merged into it, or which had another name then, is not known. Nor is it known who is behind
an app or the token of a job that pushed. Who
must be held back is not made a reviewer, or not given write access. Nor can it
tell a person from a token that acts for that person: GitHub lets such a token
approve and records the person. A token of a reviewer belongs to no agent and no
job.

**After a push** the old run still waits. Approved, it is refused by check 5,
with a text that says to approve the new one; the new plan has a run of its own.
A push after check 5 changes nothing: the job has the commit by its ID. If the
state changed so that the commit plans to something else, tfbraid answers
`PLAN_CHANGED`. In no case is a plan applied that nobody approved. The issue
expects `PLAN_CHANGED` after a push; the refusal of check 5 comes earlier,
before any code of the change has run with the credentials of the apply.

**What the reviewer does**

1. Opens the pull request. The first paragraph of the plan comment, which the
   trusted job writes, names the commit and links to the run.
2. Reads the commit, above all what runs when planning or applying.
3. Follows the link. The run page shows the pull request, the commit, the
   digest that will be applied, and the plan.
4. Clicks "Review deployments", chooses the environment, "Approve and deploy".
5. The result comes as a comment. If it is `PLAN_CHANGED` or a refusal, there is
   nothing to clean up: the next plan asks again.

**What an attacker can do**

| Who | Can | Cannot |
|---|---|---|
| Anyone with a fork | open a pull request, comment, review | get a run to approve: the event names no pull request, and the checkout refuses |
| Someone who can push a branch | rewrite the plan workflow, upload any text and digest, edit or imitate comments, cause waiting runs | start an apply. A workflow of their branch is refused by the environment; a false digest ends in `PLAN_CHANGED`; a true digest under a false text needs a reviewer who does not read the commit |
| A reviewer, or a stolen account of one | approve what others pushed, or commits of their own that came to the branch by way of another branch or an app, if the plan is not counted to them | approve a plan that they started, a pull request that they opened, or one to whose branch they ever pushed, unless the workflow has `self-approval` |
| The approved commit | everything that the role of the apply may do | nothing holds it back: that is what approving means |
| Someone who can change the default branch or the settings | everything | nothing here; protect both |

## What belongs where

- **tfbraid, the binary:** nothing. `-digest` and `-head` are enough.
- **The action:** `command: approval`, with outputs `approver` and `commit`; and
  in `command: comment`, with the input `environment`, the digest and the link to
  the run in the first paragraph, and the output `approvable`. Both are
  shell with a stand-in for `gh` in their Go tests, like `comment.sh`. In the
  action and not in the example, because a script that everyone copies is
  neither tested nor repaired by an update.
- **The example workflow:** the jobs, their permissions, the environment, the
  credentials. The apply job has `contents`, `actions`, and `pull-requests`
  with `read`, and `id-token: write`. The code of the approved commit can take
  that token, and it can only read. No `concurrency` group: a job in it that
  is replaced while pending is cancelled [20], and tfbraid already lets the
  second of two applies of one pull request wait. Drafts are not offered.
- **The settings:** the environment `tfbraid-apply` with reviewers, "Prevent
  self-review", bypass by administrators off, and `main` as the only branch, by
  name; a role that trusts the subject of that environment alone; a protected
  default branch.

## How it can be tested

Without a cloud account, in three layers:

1. **The scripts,** with a stand-in for `gh`: each refusal above, one test.
2. **A trial in this repository,** with `terraform_data`, the local backend, and
   a SQLite coordinator. The two jobs are two machines, and the key of the
   digests is in the coordinator, so the plan job uploads the SQLite file and
   the apply job takes it. Tried with OpenTofu 1.11.0 and two clones: with the
   file the apply ends COMMITTED, with a coordinator of its own `PLAN_CHANGED`.
   In real use that file would be trusted input from an untrusted job, and
   nobody may copy this part.
3. **The example,** compared by a test with the workflow of the trial, so that
   docs/usage.md shows what ran. Since the workflows of the trial are removed,
   the test checks the example itself.

The trial is safe in a public repository, since there is nothing to take: no
secret, no `id-token`, a token that reads what is public, in an environment of
its own (`approval-trial`). Forks can start its plan job, as they can start
`ci.yml`. It runs for changes under its own directory only. One cost: a workflow
on `workflow_run` runs only from the default branch [1], so every change to it
is merged before it can be tried.

The owner makes the environment `approval-trial`: themselves as reviewer, `main`
as the only branch, bypass off. The trial then shows an approval, a rejection, a
push while a run waits, a forged digest, a workflow of another branch that names
the environment, and a repeated run. One person is enough for all of it: with
`self-approval` they see an approval, and without it the refusal of check 3.

## Consequences

- Nobody types a digest, and who may approve is a setting of GitHub.
- **A private repository without Enterprise cannot use it,** and state is mostly
  kept in private repositories. The check of the approval makes this a refusal
  and not an apply without approval. For these, the comment command is the way:
  it names commit and digest, only `created` starts it, the approvers are a
  list on the default branch, and the environment admits `main` alone. It would
  be a second source for the same `command: approval`. It puts the decision who
  may approve into a script of ours, so it is a record of its own,
  [ADR 0011](0011-approval-by-comment.md). Without either, such a repository starts
  its applies by hand, and the refusal names both ways.
- `command: approval` does not serve the workflow that a person starts by hand.
  Check 1 would have to admit an event on which nothing says which plan the run
  answers, so who started that plan could not be compared.
- Every push to a pull request that is no draft makes a run that waits, up to 30
  days. Old ones do no harm and stay in the list.
- A failed or blocked apply needs a new plan and a new approval.
- CodeQL looks at workflows that check out a pull request on `workflow_run`. Its
  model takes an environment for a protection, with a commit ID as the ref
  [19]. It reports nothing about the workflows of the trial. That says little:
  it was as silent about a copy without the environment.

**Issue 34** fits as a job after the apply, in the same run: it runs no code of
the change, has the right to merge, and gives GitHub the approved commit as the
`sha` that the head must have [21]. A merge with `GITHUB_TOKEN` starts no
workflow on `push` [18], so the landing has to be in the same run as well, or
the merge needs the token of a GitHub App.

## What the trial showed

On 27 December 2026, with one account that opened the pull requests, pushed, and
reviewed, and with the action of v0.4.0:

| Case | Run | What happened |
|---|---|---|
| approved, `self-approval` on | 52078939339, 52079172840 | the approved commit was applied with the digest that the comment named: COMMITTED |
| the same, asked without `self-approval` | the same | refused: the approver started the plan or opened the pull request |
| approved after another push | 52078930178 | refused at the first step: the commit is not the last one any more. No later step ran |
| rejected | 52079049668 | no step of the apply ran. The job after it did, and `command: approval` refused there, too: one entry `rejected` |
| skipped by an administrator ("Start all waiting jobs") | 52092399499 | refused at the first step, with and without `self-approval`: one entry, with the state `skipped`, the administrator as its user, and an empty comment |

- The event of the plan listed the pull request with its commit. Asked later, the
  API lists by branch as well: it gave the plan of an older pull request the
  number of a newer one from the same branch. So the number alone proves nothing,
  and check 5 compares the commit.
- Actor and triggering actor were who pushed. An approval leaves one entry, with
  the user, the type `User`, and the environment.
- An administrator who skips the wait is recorded like somebody who approves, but
  for the state. A check that asked only whether there is an entry, or who made
  it, would have passed. That the state is compared with the one word `approved`
  is what refused it. The check now has a message of its own for this.
- "Allow administrators to bypass configured protection rules" was on: the call
  of the API that made the environment left it so, and has no parameter for it.
  Off, GitHub does not start the job at all. The check does not depend on it, and
  a workflow without the check does.
- For a session of an agent that worked with a token of the owner, the API said
  that it could approve. It did not try.

Not tried: a forged digest, a workflow of another branch that names the
environment, a repeated run, and an approval by a second person.

## Not checked

- Check 6 in a run on GitHub. The API was read for this repository with the token of a
  person's app, not with that of a job, and for no private repository. Not known either:
  how soon a push is in the list (if the run is faster, it is refused, and the message
  says to try again), and what the list has after a renaming.
- Whom "Prevent self-review" takes for the initiator of a run on `workflow_run`.
  Check 3 compares by itself, so nothing depends on it.
- Whom GitHub names as the actor of a plan that waited for "Approve workflows to
  run", after a push with the token of a job. Expected: `github-actions[bot]`.
- Whether a reviewer who only comments leaves an entry with the state `pending`.
  Such an entry refuses the run, also beside an approval.
- What the list of approvals has in a repeated run. One observation, from the trial of
  [ADR 0010](0010-merge-in-a-job-of-its-own.md): run 52105836981 was approved in its first
  attempt, and `command: approval` passed there. After "Re-run failed jobs", which did not
  start the approved job again, the list was empty. Whether that is so for every repeated
  run is not known. Nothing depends on it: the checks refuse without a record, and refuse a
  second attempt.
- That GitHub names no pull request in `workflow_run` for a fork. docs/usage.md
  says so; no page that was read does.
- What notice a reviewer gets.
- The articles of GitHub Security Lab on such attacks, and the pages of AWS:
  neither could be opened.

## Sources

The pages of docs.github.com were read as their sources in `github/docs` at
commit 4810584 of 23 December 2026. Paths are below `content/`.

1. `actions/reference/workflows-and-actions/events-that-trigger-workflows.md`
2. `actions/reference/security/securely-using-pull_request_target.md`
3. `data/reusables/developer-site/pull_request_forked_repos_link.md` (from the
   top of the repository), part of source 1
4. `pull-requests/reference/pull-request-reviews.md`
5. `actions/checkout` at f548e57, README.md and `src/unsafe-pr-checkout-helper.ts`
6. `actions/how-tos/manage-workflow-runs/manually-run-a-workflow.md`
7. `actions/reference/workflows-and-actions/deployments-and-environments.md`
8. `actions/reference/limits.md`
9. `data/reusables/gated-features/environments.md` (from the top)
10. `actions/how-tos/deploy/configure-and-manage-deployments/manage-environments.md`
11. `actions/how-tos/deploy/configure-and-manage-deployments/review-deployments.md`
12. `actions/reference/workflows-and-actions/workflow-commands.md`, "Adding a job summary"
13. REST API, "Get the review history for a workflow run"
14. `communities/moderating-comments-and-conversations/managing-disruptive-comments.md`
15. Webhook payload of `issue_comment`
16. REST API, "Get repository permissions for a user"
17. `actions/reference/security/oidc.md`
18. `data/reusables/actions/actions-do-not-trigger-workflows.md` (from the top),
    part of `actions/concepts/security/github_token.md`
19. `github/codeql` at 6afd16c, `actions/ql/src/Security/CWE-367/UntrustedCheckoutTOCTOUHigh.md`
    and `actions/ql/lib/codeql/actions/security/ControlChecks.qll`
20. `data/reusables/actions/actions-group-concurrency.md` (from the top)
21. REST API, "Merge a pull request"
22. REST API, "Create or update an environment", the parameter `reviewers`
23. REST API, "List repository activities", in `github/rest-api-description`,
    `descriptions/api.github.com/api.github.com.json`, read on 27 December 2026. It lets
    `actor` be null. The permission is from the header `X-Accepted-GitHub-Permissions` of an answer.
24. `repositories/configuring-branches-and-merges-in-your-repository/managing-branches-in-your-repository/renaming-a-branch.md`,
    read on `main` on 27 December 2026
