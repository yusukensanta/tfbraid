# ADR 0011: Approve a plan with a comment, where GitHub has no required reviewers

Status: accepted

Built: the approval by a comment in `command: approval`, and the line to copy in
`command: comment`, both tested with a stand-in for `gh`; the example in
docs/usage.md, which is in
[docs/usage/github-actions.md](../usage/github-actions.md#approve-with-a-comment)
since the guide was split into pages (what else this record says docs/usage.md
has is in the pages of [docs/usage/](../usage/)); and the workflow of a trial
([e2e/approval-comment/](../../e2e/approval-comment/README.md)), which ran on GitHub and is
removed since ([docs/validation](../validation/2026-12-assumptions.md#the-example-workflows-on-github)
says at which commit it was last there).
Under "What the trial showed" is what is known from it, and what is not.
The line that also approves a merge, and `command: merge` after a comment, are under
"Decided on 27 December 2026": built, tested with the stand-in, and tried on GitHub on
31 December 2026 with the method squash ("Tried on GitHub" below).

This is the second way that [ADR 0009](0009-approval-on-github.md) names under
"Consequences", for issue 151. What 0009 decided stays: where an environment can
have required reviewers, that is the way to use, and "What it is worth" below
says why. A number in brackets is a source at the end, which was read.
"Reasoned" marks what follows from those and was not tried. "Seen" was read
from the API for this repository on 27 December 2026.

## Context

Required reviewers of a private repository need GitHub Enterprise. The rule that
only the default branch may deploy to an environment, and the protection of a
branch, need Pro or Team there [1, 2]. So with Pro or Team, GitHub can keep the
role of the apply away from the workflow of another branch, and cannot ask
anybody. Asking is what this record adds.

What GitHub does, beyond what 0009 has:

- **`issue_comment`** runs the workflow file of the default branch, at the last
  commit of it, for comments on issues and on pull requests alike;
  `github.event.issue.pull_request` tells them apart. The types are `created`,
  `edited`, and `deleted` [3]. For a pull request from a fork the event goes to
  the base repository [4], and the job then is no job of a fork: it gets the
  token and the secrets that the file gives it (reasoned from [4, 5]).
- **A run is made for every comment.** What the `if` of a job refuses costs no
  runner (reasoned). `startsWith` and `contains` ignore case [6].
- **The event does not say** which commit the pull request has, whether it is from
  a fork, or who pushed. The API has to be asked.
- **Editing.** Anyone with write access can edit the comment of another person on
  a pull request, and delete it [7]. The API gives `created_at` and
  `updated_at`, in whole seconds. Of a comment that was changed they differ
  (seen).
- **Who wrote it.** `user` has the ID and the type. A comment of an app has the
  type `Bot`, and `performed_via_github_app` names the app (seen). Where an app
  acts for a user, GitHub shows the user, with the badge of the app [8], so the
  type is expected to be `User` and the app to stand in that same field
  (reasoned). No page was found that says anything of the kind about a personal
  access token or the token of an OAuth app.
- **A comment written with `GITHUB_TOKEN` starts nothing** (0009, source 18).
- **Running again.** Anyone with write access can run a run again for 30 days,
  as a whole or one job of it; a job that is not run again keeps its outputs
  [9]. A run that is repeated has the same event.
- **The list of runs** of a workflow can be asked by its file name, event, and
  commit [10]. Each run has the actor, the triggering actor, and the pull
  requests; for a pull request that is closed that list is empty (seen).
- **Caches.** A run on `issue_comment` can read the caches of the default branch
  and not write them, unless the file says `cache-mode: write` [11].
- **Policies.** An organization can restrict the events and the actors that may
  start workflows [12]. A policy without `issue_comment`, or one that leaves out
  an approver, means that nothing starts.
- `actions/checkout` refuses the commit of a fork on `pull_request_target` and
  `workflow_run`, and **not on `issue_comment`** [13]. So nothing but our check
  holds a fork back here.

## Decision

A comment on the pull request that is exactly

```
tfbraid apply <all digits of the commit> sha256:<64 digits>
```

written by a person whom a list on the default branch names, starts the apply of
that commit with that digest. `command: approval` of the action checks it: on
`workflow_run` it asks for a review, as before, and on `issue_comment` for this
comment. Which of the two is no input, because the event decides what there is
to check.

### The workflow

The plan and its comment stay as they are, in two files; the comment shows the
line to copy. A third file, on `issue_comment`, applies:

| Job | Starts if | May | Runs of the pull request |
|---|---|---|---|
| `approval` | a comment was `created`, on a pull request, that starts with `tfbraid apply ` and has ` sha256:` in it | `actions`, `contents`, `pull-requests`: `read` | nothing |
| `apply` | `approval` gave a commit | the same three, and `id-token: write`, in the environment `tfbraid-apply`, which admits the default branch alone | nothing before its first step, the same check once more, has passed; then the approved commit |
| `applied` | the apply left a report | `pull-requests: write` | nothing. It reads the report as data |

At the top is `permissions: {}`. No job that runs code of the change can write
with its token, and none that can write runs such code. There are no secrets in
the file, and no `cache-mode`.

**Why the check runs twice.** Any stranger who can comment can write the exact
form. The first job answers them with nothing to lose: no environment, no role.
The second time closes what lies between the jobs. It sees a push, an edit, a
deletion, and a change of the list since the first; and if somebody runs the
job `apply` alone again, weeks later, with the outputs that the first job left,
it refuses the second attempt. The second check is also given what the first one
found, commit, digest, and approver, and refuses if its own answer is another.

**Between check and checkout** there is nothing that can move. What is checked
out is the commit that the comment named, by its full ID, as an output of the
check. A push in that moment changes the branch and not the commit. If the state
changed, the digest does not fit, and tfbraid answers `PLAN_CHANGED`.

### What the check asks, in this order

It refuses unless all of it is certain, and what cannot be read is a refusal, as
in 0009. Whoever is not on the list costs one question to the API.

1. **The event.** `issue_comment`, `created`, on a pull request, the first attempt
   of the run. The body has the exact form: one line, from its first character;
   after it only white space may follow, since a browser or a copy can add a line
   end. The commit has 40 or 64 digits, in small letters.
2. **The person.** The comment is of a user (type `User`), who is also the sender of
   the event, and not of an app that acts for one. The list has an entry with this
   ID and this login.
3. **The comment, read again.** Asked by its ID, the API has the same body, author,
   and pull request, no app, and `created_at` equal to `updated_at`. A comment that
   was edited or deleted by then is an approval that was taken back.
4. **Who started the plan.** All runs of the plan's workflow for that commit on
   `pull_request`, of this repository: one of them names this pull request. Runs of
   a fork are left out, since a fork can have the same commit, and a stranger could
   keep a plan from its approval with one. The approver is the actor or the
   triggering actor of none of them, and none is `github-actions[bot]`. A plan that still runs refuses: its answer can be another
   one. If the approver started one, the check ends here.
5. **The plan.** The report in the artifact `tfbraid-plan` of the one of those runs
   that started last, read as data as `command: comment` does, is of a plan, `ok`
   or `blocked`, and names the commit and the digest of the comment. An artifact that
   is gone, after seven days in the example, refuses: plan again. So does one from
   before the last start of its run, should GitHub still list it: the last attempt then
   ended without a plan.
6. **The pull request,** late, since its head can move: open, of this repository,
   for the branch that `base` names, its last commit is the one of the comment, and
   the approver did not open it.
7. **Who pushed** to its branch: the approver never did. This is check 6 of
   [0009](0009-approval-on-github.md), "Who pushed", in the same text of code: what
   counts, when the list is no answer, and what is left.

`self-approval: "true"` switches off the comparison with the approver, and the one
with `github-actions[bot]`, in 4 and 6, and all of 7, and nothing else. The outputs are
`approver`, `commit`, and `digest`. New is one input, `plan-workflow`, the file
name of the workflow that plans; in a run on `workflow_run` it is refused. `pr` and
`environment` must be empty here: a value that is not used must not look as if it
were compared. `head`, `digest`, and `actor` (`human:` and the approver) are what the
first job found: none of them, or all three.

**A list that lacks a page is a refusal.** The runs and the artifacts come in pages,
each with the number of all. If what came is not that many different ones, nobody can
say that the approver started none, and the check refuses.

**The zip.** Step 5 reads a file that code of the pull request could have made. That
happens only after a person on the list, who did not push it, has named that very
commit. Of the zip, at most 8 MiB are fetched, whatever size the API names. The entry
`tfbraid-plan-report.json` has to be there once, by its whole name, and no link; it is
read as a stream, at most 4 MiB of it, and no file is written but the zip itself, which
is deleted. The other entries are not read. This needs `unzip`, which the runners of
GitHub have.

**What step 5 is worth.** The digest that counts is the one that tfbraid computes in
the apply. The report is as untrusted as the job that made it. The comparison
finds a line that was copied from another plan, or from a comment that somebody
forged or edited, before a role is taken. It is no proof that the plan is true.

### The text of a comment

It is text of a stranger. The script reads it with jq from the file of the event.
No `${{ }}` puts it into a script, into the environment of a step, or into
`run-name`; the `if` of a job compares it, and GitHub evaluates that without a
shell. What leaves jq is a commit and a digest that consist of hexadecimal digits,
and the login after its form was checked. Neither the body nor the answers of
GitHub are printed. This holds for a refusal, too, which says which rule it was in
words of the script.

An ordinary comment ends at the `if`: the run is there with its jobs skipped. A
comment that passes the `if` and has not the exact form ends with exit code 1, and
not silently with 0. The step has one promise, that nothing goes on after it
unless somebody approved, and a workflow that somebody shortened to one job would
otherwise go on to a checkout with an empty `ref`, which is the default branch.
What is left are attempts with a wrong character, and their author is who GitHub
notifies [14].

### The list

`.tfbraid/approvers.json`, read from the default branch through the API as it is at
that moment (no `ref`, which is the default branch [15]), never from a commit that
the pull request or the comment names, nor from its base branch:

```json
{"version": 1, "approvers": [{"login": "octocat", "id": 583231}]}
```

- **Both have to fit.** The ID, since a login can change hands. And the login,
  without regard to case: the people who review a change of the list read names,
  and an entry with the name of one person and the ID of another would pass them.
  The price is that somebody who changes their login is refused until the list
  says so.
- **A key that stands twice** in one object refuses the whole list, in whatever
  spelling: a reader sees one value, and jq takes the last. The script counts the values
  while it reads piece by piece, and again in the whole. This was tried with jq 1.6,
  1.7.1, and 1.8.1.
- **The whole list refuses** if it is missing, empty, larger than the API gives in
  one answer, no JSON, or has another version, a field that is not known, or an
  entry of another form. JSON, because the script has jq and no reader of YAML.
- **No teams and no roles.** To read the members of a team needs the permission
  `members` of an organization, which the token of a job cannot be given.
- **No question for the permission of the approver.** To ask for `write` would be
  the wrong way round: a person who can only read cannot push what they approve,
  and is the better approver. In a private repository who cannot read it cannot
  comment. In a public one a person who left stays an approver until the list
  changes; but there GitHub has required reviewers.
- Who may change the list decides who approves: name owners for the file and for
  `.github/workflows/`, and require their review on the default branch.

A file of its own and not a field of `.tfbraid/config.yaml`: a released tfbraid
refuses a field there that it does not know.

### What the plan comment shows

`command: comment` gets the input `approval-comment: "true"`, for a plan, and not
together with `environment`. The first paragraph then ends with the line to copy, alone
in a code block, so that the button of GitHub copies exactly the line. The output
`approvable` means what it does today. The same text is in the summary of that run, which nobody can edit.

## What it is worth

It is weaker than an environment with required reviewers, and each repository that
has those should use them:

- **It holds only if no other workflow leads around it.** The environment has no
  reviewers, so any other workflow on the default branch that names it and that a
  person can start applies without the list. docs/usage.md says to keep none.
- **GitHub does not ask; a script of ours does.** The role trusts the environment,
  the environment admits the default branch, and what is on the default branch
  runs this check. Whoever can change the default branch can take it out.
- **A token that acts for an approver can approve.** GitHub tells a person from an
  app that acts for them, and the app is refused. It does not tell a person from
  their personal access token, nor, as far as is known, from an OAuth app such as
  the `gh` command. Any of those that may write a comment on the pull request can
  approve, and that is a common right for a token to have. **A machine or an agent
  that has a token of an approver is an approver.** Give agents an account or an
  app of their own.
- **A bot** is refused by its type. A machine account is a user for GitHub: it
  approves if somebody puts it into the list, and that is a decision of whoever
  reviews the list.
- **Who pushed is known for the branch of the pull request only,** as in 0009. An
  approver who may push and wants to get round it can: with a commit that they pushed
  to another branch and that comes from there, or by way of an app or the token of a
  job. An earlier commit under someone else's, one that starts no plan
  (`[skip ci]`), and a run that was deleted do not help them any more, since step 7
  does not depend on the runs. Who must be held back gets no write access.
- **The approver sees no page of GitHub** with the commit and the digest, only a
  comment that anyone with write access can edit. Such a person can put in the
  line of another commit. If that is the last commit of the pull request, with its
  true plan, the check passes. So the approver compares the commit with the one
  that they read.
- A stolen account of an approver approves, as with a review.

### Where GitHub does not have the rule for branches

A private repository on the Free plan has neither that rule nor protected branches
[1, 2]. Then three things are lost, and the check brings back none of them:

- An environment has no rules, so the workflow of any branch can name it and gets
  the subject that the role trusts. It needs no comment.
- Whoever may push can change the default branch: the list, and the workflow that
  asks.
- So everyone with write access can apply, and nobody can see from the outside that
  the check was left out.

This way is not for such a repository, and docs/usage.md says so: start applies
outside of GitHub Actions, with credentials that only those have who may apply.
The same happens on Pro and Team where the environment was never made, or the workflow
writes its name in another way: GitHub makes one without a rule, and the approval by a
comment works and notices nothing. A review cannot be missing in that way, since 0009
asks for its record. So docs/usage.md makes the environment the first step, and has its
rule tried once with a branch.

The check does not look for the rule. What the API answers where a rule is kept
and ignored is not known, and a check that passes there would promise too much.

### What an attacker can do

| Who | Can | Cannot |
|---|---|---|
| Anyone who can comment | write the exact form, which starts the first job and ends there | get into the environment, have their text run, or have a script print it. GitHub's own log of the first job shows the `if` with its values, and so the text of a comment that passes it |
| Anyone with a fork | the same on their own pull request, and have an approver comment there | get it applied: step 4 finds no run of this repository, step 6 refuses the fork |
| Someone who can push a branch | what 0009 says; edit the comment with the plan; delete or edit the comment of an approver, which refuses it | make an approval out of a comment: an edit starts nothing, and the text that counts is that of the event |
| An approver | approve what others pushed, and more by the ways above | approve a plan that they started, a pull request that they opened, or one to whose branch they ever pushed, without `self-approval` |
| Someone who can change the default branch | everything | nothing here; protect it |

## Other ways that were looked at

- *One job.* It works, with the check as its first step. But every stranger's
  comment would then start a job with the role within reach, and an entry in the
  list of deployments.
- *The digest from the comment of the workflow.* That comment can be edited.
- *An artifact that the commenting workflow makes,* in place of that of the plan. It
  would hold the same untrusted report, and one more file would have to be found
  and its origin checked.
- *Who pushed, from the activity of the repository* [16]. This was left out at first,
  since both ways of approving should get it or none. Both have it now (issue 185): it
  is step 7.
- *An answer on the pull request to a refusal.* It would need the right to write, and
  let any stranger have the workflow write comments.

## Consequences

- A repository with Pro or Team gets an approval that starts the apply, and has one
  more file of the default branch to protect.
- After any refusal a new comment is a new try. A failed apply needs a new comment,
  too, and a new plan if the digest changed. Two approvers who comment at once start
  two applies of one pull request, where the second
  waits or is told that the plan changed (DESIGN.md 13.7).
- An approver who runs a failed plan again counts as one who started it, and is
  refused. Someone else runs it, or pushes. The same goes for who marks a draft as
  ready: the example of the plan runs for that, too, since a draft is not offered.
- One root module for each repository, as in the examples of docs/usage.md. With
  several, each would have a workflow, and each of them would answer every comment.
  The name of the artifact is fixed for the same reason.
- **Left out at first: the merge in the same run** ([ADR 0010](0010-merge-in-a-job-of-its-own.md)).
  `command: comment` refused `merge-method` together with `approval-comment`, so no
  comment promised a merge that nothing did. `command: merge` could follow `apply`
  here, too. But the method that the approver read would have to come from the run that
  wrote the comment, and the run that a comment starts does not know it. That is
  designed since: the line itself says it, see "Decided on 27 December 2026" below.
- CodeQL looks at checkouts on `issue_comment` and takes the environment as
  protection for a commit by its ID [17]. Its result for the new workflow has to be
  seen before the merge.

## Decided on 27 December 2026: a comment can approve the merge as well

Issue 223. Until then `command: merge` was for a run after a review of an environment
only. An approval by a comment may lead to the merge and the landing in the same way,
**if the line that is copied says so.** What the run does after the apply is then the
word of the approver, in the comment that GitHub keeps as theirs, and of nothing that
a job hands on.

### The two lines

```
tfbraid apply <all digits of the commit> sha256:<64 digits>
tfbraid apply <all digits of the commit> sha256:<64 digits> and merge with method <method>
```

- **The first is the line of the decision above, and means the apply alone, for
  ever.** No version merges after it, whatever the workflow has. Every comment that
  was written before the second line existed is of this form, so none of them can
  become an approval of a merge.
- **The second approves the apply and the merge,** and names the method: `merge`,
  `squash`, or `rebase`. In words, and after the digest, so that somebody who reads
  the line before they send it sees what it adds, and so that a workflow whose `if`
  asks for `tfbraid apply ` and ` sha256:` starts for both.
- **Both are taken in one way.** The whole body, from its first character, in these
  letters, with single spaces, and only white space after it. A line with a word
  more, in other letters, with a method that is not one of the three, or inside a
  block or a quote is no approval at all, of the apply either. Checks 1 to 7 above are
  the same for both lines: one text of code, with one expression for the form.
- **A step of an older version** takes the second line for no approval (`form`).
  Nothing of an older version reads it as the first.

### What the check adds

`command: approval` on `issue_comment` gets the input `merge-method`: the method that
the workflow merges with after the apply, or nothing where it does not merge. After a
review the input is refused, as `plan-workflow` is.

- The line of the apply alone is an approval with any value of it.
- The line of a merge is an approval only if its method is that value. Otherwise the
  step refuses with `method`, before GitHub is asked anything and so before anything is
  applied: a comment must not be taken for less than it says, and the run would not do
  what it approves. So a workflow that never merges takes no such line.
- The output `merge-method` is the method of the line, and is not written for the line
  of the apply alone. It is for the `if` of a job. It decides nothing (below).

### What the comment of the plan shows

`command: comment` takes `merge-method` together with `approval-comment`. The first
paragraph then has both lines, each alone in a block: first the line of a merge with
that method, after the sentence that says what the run then does, and then the line
of the apply alone. Without `merge-method` the paragraph is as before, so a repository
that does not merge never shows the other line. Where the commit changes files that
decide about later runs, which no run merges (ADR 0010), there is the line of the
apply alone and the reason.

### How the job that merges learns of the approval

By asking, and not by being told. The job `merge` is in the run that the comment
started, after `apply` and the job that posts its report, as in
[ADR 0010](0010-merge-in-a-job-of-its-own.md): no checkout, nothing of the pull
request, `contents: write`. Its event is the event of the run, which has the comment
as it was written. In a run on `issue_comment`, `command: merge`:

1. looks at the pull request, finds a merge that is there, and stops in a second
   attempt, as every merge does;
2. **runs the script of `command: approval`** as a process of its own, with the token,
   `base`, `plan-workflow`, `self-approval`, and its own method as `merge-method`, and
   with none of `head`, `digest`, and `actor`. That is every check of this record, with
   the answers of GitHub at that moment: the form, the person and the list, the
   comment read again, who started the plan, the plan and its digest, the pull request
   and its last commit, who pushed. One implementation, so the two cannot differ;
3. takes the outputs of that process from a file that only this step has, in their
   exact form, and compares by itself: the commit is `head`; the digest is the input
   `digest`, which the workflow takes from the report of the apply as the job that
   posted it read it; the method is there, and is the method of the step; and the
   comment is on the pull request of `pr`;
4. goes on as after a review: no files that decide about later runs, no merge queue, a
   request that names the commit and passes no rule.

The check is a process beside the script, which waits for it. A signal of the runner in
that time (TERM, INT) is taken by the script at once: it tells the check to end, which
ends its call to GitHub as `command: approval` does, ends it after five seconds if it
has not, removes the file of the answer, and ends with the outputs `merged` `false` and
`refusal` `error` and the code of the signal. It asks for no merge and writes no
comment. Without this the script ended at once, the check went on until its call
ended, and the step had no output.

It refuses with a word of its own, and merges nothing: `apply-only` after the line of
the apply alone; `method` after a line with another method; `approval` where the check
refuses (the sentence names its word, and its error stands before in the log), where
its answer has another form, where the file of the answer is gone, is no file, or cannot
be removed, where the job has no directory for it, or where commit, digest, or pull
request are not those of the job. The event of the run decides which way it is: after a review, in a run on
`workflow_run` or `workflow_dispatch`, the three inputs of the check are refused, and
nothing else is different there. On every other event the command refuses with `event`
and asks nothing (ADR 0010).

**What the outputs of the earlier jobs are for.** `needs.approval.outputs.merge-method`
is in the `if` of the job `merge`, so that a comment for the apply alone skips it and
leaves no failed job. `committed` says, as in ADR 0010, that the report of the apply
names a COMMITTED transaction of this commit and pull request. Neither says that a
merge is approved, and a workflow that drops them from the `if` still merges only after
the second line: a test has that name, "a comment that approves the apply alone never
merges", and goes over the methods, `self-approval`, and what a job could hand on.

**The method is written in the workflow,** in the step `merge` and in both steps
`approval`, and in the step that posts the plan. If one of them is changed, the line of
an older comment is refused, which is the safe side.

### Several comments

Each run answers the comment that started it, and reads no other: that was the rule
for the apply, and the merge has the same. A later comment for the apply alone starts
a run of its own, which merges nothing, and does not stop the run of an earlier
comment that approves a merge. A rule by which the last line of an approver decides
was looked at and left out: the job would have to read every comment of the pull
request and decide for each whether it is an approval, by a list that can have
changed since, and a comment of anybody in the right form could then stop a merge or,
with a mistake in that code, allow one. **What takes an approval back is an edit or
the deletion of its comment,** as before: the job `merge` asks once more, before the
merge.

### What it is worth

All of "What it is worth" above, and:

- **The workflow that any comment starts now has a job that may write contents.** It
  runs after the jobs that it needs, and checks by itself; but whoever can change the
  default branch changes that, as before.
- **The event decides the path.** `command: merge` asks about a comment in a run on
  `issue_comment` and nowhere else. It takes two more events, `workflow_run` and
  `workflow_dispatch`, where the approval is the review of an environment, and merges
  there without this check, as ADR 0010 has it. On every other event, such as
  `pull_request_review_comment` or `discussion_comment`, and where the runner names
  none, it refuses with `event` before it asks GitHub anything. So a job that merges in
  a run that some other comment or review starts merges nothing, where at first it
  would have merged without any question. A workflow that merges on
  `workflow_dispatch` or `workflow_run` with no environment that has reviewers is
  asked nothing by this command, as before this record.
- **An approval that is taken back late is not seen.** The comment is read again once,
  in step 3 of the check, which is its second question to GitHub. An edit or a
  deletion after that answer comes too late, and the time from there to the merge is
  not some seconds: it holds the rest of the check, with the runs of the plan, its
  artifact, the pull request, and who pushed, and then the files and the rules of the
  merge, each question with its limit, of 30 seconds, of 120 for a list with all of
  its pages or the download, and of 60 for the files together. Where GitHub answers
  at once that is seconds. Where it is slow it can be minutes. GitHub compares the
  commit at the merge itself, and nothing compares the comment there.
- **The approver has to read the line,** and not only the commit: whoever may edit the
  comment of the plan can swap the two blocks, or the sentences before them. The line
  says in its own words what it approves, and that is why the method is no code or
  flag in it.
- **The approval of the comment is no review.** If the base branch asks for nothing,
  one comment of one person on the list brings the commit into it, as one approval of
  an environment does (ADR 0010).
- The token of the job `merge` can read the runs and artifacts as well
  (`actions: read`), which the job of ADR 0010 cannot.
- **The job that can write contents reads a file that the change could have made.** The
  job `merge` of ADR 0010 reads nothing that code of the change wrote but a word of the
  job before it. This one runs the whole check, step 5 included: it downloads the
  artifact of the plan, a zip that the job that planned made while it ran code of the
  commit, and reads it with `unzip` and the report in it with `jq`, in the process
  that has the token with `contents: write`, the name of the branch, and the runs of
  the plan. The bounds are those of "The zip" above, and they are the whole
  protection: a fault of `unzip` or `jq` that such a file reaches is here a fault next
  to a token that writes, where in the job `approval` it is next to one that reads.
  The check needs the token for every question, so it cannot be run without it. This
  is so only after a person on the list has named the commit, and that person did not
  start a plan of it, unless the step has `self-approval: "true"`; whether they opened
  the pull request or pushed to its branch is asked after the file is read.

### Tried on GitHub

The scripts are tested with the stand-in for `gh`, and the example by tests of its
structure. When this was decided, no run on GitHub had shown four things. A trial on 31
December 2026 answered them, in a public repository, without a cloud, with the method
squash, and with one account that pushed and approved
([docs/validation](../validation/2026-12-assumptions.md#the-merge-after-a-comment-on-github) has the runs):

- **The event of a job late in the run still has the comment.** The last job of the run
  read the line from its event, also in a second attempt 56 minutes after the comment,
  and also after the comment was edited: the event keeps the text as it was written,
  and only the question to GitHub tells of an edit.
- **The token of a job with `contents: write` and `actions: read` gets every answer of
  the check.** The job `merge` passed the check with it and merged.
- **The environment of the landing admits a run on `issue_comment`.** Its only branch
  was the default branch, which is the ref of such a run.
- **How long the check takes before a merge:** about 10 and about 8 seconds from the
  start of the command to the merge, in a repository where every list is one page. An
  edit of the comment after the apply and before the job `merge` stopped the merge
  with `approval`.

**Not tried on GitHub:** the methods merge and rebase after a comment; a base branch
with rules; an approver who did not push, so the check without `self-approval` for the
line of the merge; somebody who is not on the list, a fork, and a comment through an
app; a comment that is deleted, or edited after the check has read it again; two
comments at once; a private repository and GitHub Enterprise Server; a stop by the
runner; and how long the check takes where the lists are long.

## How it can be tested

1. **The script,** with the stand-in for `gh`: one test for each refusal above, each
   seen to fail without its rule; bodies with quotes, `$( )`, workflow commands, line
   breaks, and control characters, which must reach neither the log nor a shell; and
   the tests of the way of 0009, unchanged.
2. **The example** in docs/usage.md: what each job may, that the check is the first
   step, that the checkout takes its output, that no script has the text of an event
   in it. While the workflow of the trial was there, also that it was the same but for
   what it says.
3. **A trial in this repository,** as for 0009.

### The trial

This is the plan of the trial, as it was written before it ran. Its workflow and its list
of approvers are removed since.

`trial-approval-comment.yml` on `issue_comment` uses the plan and the file of the
coordinator of the trial that is there, with no secret and no `id-token`. A job `record`
shows the forms of the fields below, no texts, and asks once more without
`self-approval`. It has to be on `main` first, and pins a commit of the action that has
this command. [Its page](../../e2e/approval-comment/README.md) has the order of things.

The owner makes the environment `approval-comment-trial`: `main` as the only branch, no
reviewers, no secret. `.tfbraid/approvers.json` with their own ID is merged with the
workflow.

| | What is done | Expected | Who |
|---|---|---|---|
| A | the exact line for the last commit | applied, `COMMITTED`; without `self-approval` refused | the owner |
| B | an ordinary comment | a run, all jobs skipped; look whether GitHub's log shows the text of the comment | the owner |
| C | the line with another digit in the digest | refused in the first job, no entry of a deployment | the owner |
| D | the line of the commit before the last | refused: not the last commit | the owner; the pushes are prepared |
| E | the comment of B is edited into the exact line | no run | the owner |
| F | the line is edited or deleted at once | refused, if that came before the check | left out: a race, and the stand-in shows the refusal |
| G | A is run again, all of it, or `apply` alone | refused at the check | the owner, one click; one of the two is enough |
| H | an app that acts for the owner writes the line | refused: an app | a tool writes as the owner: only on the owner's word |
| I | the line with `gh` and a personal access token | expected to be applied, which shows the limit | the same |
| J | a second account, not on the list, writes the line | refused after the list | left out: needs a second account |
| K | the line on a pull request from a fork | refused | left out: needs a second account |
| L | a workflow on a branch names the environment | GitHub does not start the job | a push, no person; a branch of its own |

For the owner that is one visit: four comments, one edit, and one click. Without H and I
docs/usage.md goes on saying "as far as is known".

## What the trial showed

On 27 December 2026, in pull request 190, with one account that pushed, opened the pull
request, and commented in the browser. The check was that of commit 2796fa4, all else
v0.4.1. Read from the logs, the annotations, and the API.

| Case | Run | What happened |
|---|---|---|
| A | 52139063161, first attempt | the commit and the digest of the comment were applied, `COMMITTED` as 01MAW5Z12V7FME36GAW2MVJ63W |
| B | 52138978893 | every job skipped, on no runner; the archive of its log is empty |
| C | not done as written | nobody wrote a line with a changed digit. In its place 52139227818: the plan had been started again and had another digest, and the line that A had used was written once more. Refused in the first job: not the digest of the last plan |
| D | 52139031051 | refused in the first job: not the last commit |
| E | none | comment 8125222467 was edited into the exact line, and no run started |
| G | 52139063161, second attempt | refused in the first job: started again |

- **One deployment** is recorded for the environment, that of A. No refusal made one.
- **Without `self-approval`** the check refused in D and in the run in the place of C,
  because the approver had started a plan of the commit. In A it refused for another
  reason: the plan had been started again seconds before, and had not ended.
- **`performed_via_github_app`** is there and null for what a person wrote in the browser,
  in the event and in the API. The API names the app for a comment of `github-actions[bot]`.
- **GitHub's log shows the text.** The `system.txt` of the first job has the `if` as it was
  evaluated, with the whole comment. So the text of a stranger does reach a log, in a line
  of GitHub and not of a step, if it passes the `if`. A comment that does not leaves no
  log. How GitHub writes a comment with a line break there was not tried.
- The body came as it was typed, without a line end. The API had the runs with the pull
  request, and the artifact was fetched with the token of the job. A plan that had ended 21
  seconds before was found, with its report.
- **"Re-run all jobs" takes the artifacts of the attempt before out of the list:** of the plan
  as of A. So the report of an apply is not to be had there after its run was started again.
  Whether "Re-run failed jobs" leaves them was not tried, and the check on their age stays.

**Not shown:**

- The rule of the environment. The API did not let this session read it, and nothing here
  depended on it: a missing rule would have looked the same. That such a rule stops another
  branch was seen with `approval-trial` (run 52117335047), which is L for another
  environment.
- F, H, I, J, and K: an edit or a deletion before the check, a comment of an app or of a
  token for a person, somebody who is not on the list, and a fork. For all but I the
  refusal was tested with a stand-in only.
- An approval by somebody else than who pushed, so without `self-approval`.
- The line to copy: the comment of the plan was made by v0.4.1, which does not have it.
- Whether anything but an edit changes `updated_at`, and who is notified of a refusal.
- A private repository with Pro or Team, where this is to be used, and a cloud role.

## Sources

Pages of docs.github.com were read as their sources in `github/docs` at commit
4810584 of 23 December 2026, below `content/`; the REST API and the payloads in
`src/rest/data/` and `src/webhooks/data/` of the same.

1. `data/reusables/gated-features/environments.md` (from the top)
2. `data/reusables/gated-features/protected-branches.md` (from the top)
3. `actions/reference/workflows-and-actions/events-that-trigger-workflows.md`, "issue_comment"
4. `data/reusables/developer-site/pull_request_forked_repos_link.md` (from the top)
5. `actions/reference/security/securely-using-pull_request_target.md` and
   `actions/concepts/security/compromised-runners.md`
6. `actions/reference/workflows-and-actions/expressions.md`
7. `communities/moderating-comments-and-conversations/managing-disruptive-comments.md`
8. `apps/using-github-apps/authorizing-github-apps.md`
9. `actions/how-tos/manage-workflow-runs/re-run-workflows-and-jobs.md`
10. REST API, "List workflow runs for a workflow", "List workflow run artifacts"
11. `actions/reference/workflows-and-actions/dependency-caching.md`, "Cache access for
    low-trust workflow triggers"
12. `actions/concepts/about-actions-policies.md`
13. `actions/checkout` at f548e57, `src/unsafe-pr-checkout-helper.ts`
14. `actions/concepts/workflows-and-actions/notifications-for-workflow-runs.md`
15. REST API, "Get repository content"; "Get an issue comment"
16. REST API, "List repository activities"
17. `github/codeql` at 6afd16c, `actions/ql/lib/codeql/actions/security/ControlChecks.qll`
    and `UntrustedCheckoutQuery.qll`
