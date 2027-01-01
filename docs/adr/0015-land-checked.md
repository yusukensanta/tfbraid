# ADR 0015: `land -checked` refuses a landing that the clone cannot check

Status: accepted

Decided on 29 December 2026, in pull request 260 for issue 221, on
30 December 2026, after two reviews, in pull requests 260 and 262, and on
31 December 2026 for issue 261 (amended: `land -checked` fetches, which
narrows "tfbraid does not fetch" of DESIGN.md 13.1). Built:
`LandOptions.Checked` in `internal/tx` (`land.go`, `landcheck.go`), the
option `-checked` of `tfbraid land`, and the landing by `tx` of
`action/run.sh`. Tested with git and with engines; "Tests" below names what
holds each statement. **The workflows of the landing by `tx` were not run on
GitHub** when this was decided, as pull request 260 says. This record says what
[DESIGN.md](../DESIGN.md) has in 13.7 ("Landing", "Cannot tell") and 13.11
("The GitHub Action and the landing of a rollback"), and why.

## Context

A landing releases the reservation of a transaction and records the commit of
the base branch that has its change. Before that, `land` asks git whether
that commit has the change. There are three answers. Merged: it lands. Not
merged, and certain: it is refused with `NOT_MERGED`. Cannot tell: it lands,
with `NOT_MERGED` as a note. A commit that the clone lacks is never read as
"not merged".

The note is enough where a person reads it before the next step. A job reads
nothing. And for one landing "cannot tell" is the usual answer: a rollback of
a merged change applies a commit that is made in the checkout of the job that
rolls back, on no branch, and is gone with its runner. The job that lands it
later cannot tell whether the base branch has the revert. The first form of
the landing by `tx` in the action went on with the note there. Landed before
the revert is merged, the reservation is gone while the base branch still has
the change, and a plan from the base branch writes it again.

## Decision

**`-checked` refuses a landing that the clone cannot check** (29 December
2026). The result is `blocked`, exit code 3, with `NOT_MERGED` as a finding
that blocks, and nothing changes in the coordinator. It covers every way in
which the merge cannot be told, for a change and for a rollback alike: `-dir`
is no checkout; the transaction names no head; the clone lacks the head
commit; the clone is shallow; the clone lacks the base commit of the apply;
the bound of 500 commits is reached; git could not compare. The next actions
are `fetch`, `retry`, and `ask_human`. The fetch has a command where one is
known: `git fetch --unshallow origin` in a shallow clone, the head by its ID
where the clone lacks it, and for a rollback the branch
`tfbraid-rollback-<tx>` that the push of its report names.

**It changes nothing else of the three answers.** What is merged lands. What
is certainly not merged is refused as without `-checked`. A head that the
base contains without its change stays a note. A repair of reconcile has no
merge and is asked nothing. A transaction whose apply is not finished is
refused or not as `-unfinished` says.

**`-checked` and `-unmerged` together are an error, and nothing lands.** One
says that nothing lands without the check, the other that it lands whatever
the check says. No order between them is guessed. The error comes before the
registry is read.

**Three rules more, with `-checked` only, and none for a repair** (30 December
2026). The question above is whether a commit has the change. It is not
whether the commit is of the base branch, and git answers it wrongly for some
commits that are not: the commit of a rollback takes a change out, and
merging it into a branch from before that change makes no difference there.

1. *The commit follows the base commit of the apply.* A commit that has the
   change and does not contain the base commit that the transaction recorded
   is refused with `NOT_MERGED`. Where the clone cannot tell (it lacks that
   commit, it is shallow, the transaction records no base, git could not
   compare), the landing is refused with a message of its own. The merge was
   found, so it does not offer `-unmerged`: it names the fetch that can help,
   and else a person who lands without `-checked`.
2. *A rollback that applied the base branch as it was does not land on a
   commit that has the whole change which it undid.* Its base and its head
   are one commit, so it is "merged" on every commit that follows, also after
   someone merged the pull request of that change. Two questions are asked of
   the commit to record: taking the change out gives other files, and putting
   it in gives the same files. The landing is refused where both hold, and
   where taking the change out of the base commit of the rollback changes
   nothing. What this rule cannot tell is not refused: the landing goes on
   with `NOT_MERGED` as a note that says what was missing.
3. *A second landing moves the record only where a first would land.* Without
   `-checked`, a person who names a commit with `-base` for a transaction
   that has landed gets it recorded. With `-checked`, the commit has to pass
   what a first landing with `-checked` asks. Else the record stays, and the
   result is `blocked`. The recorded commit again, and without `-base` a
   checkout that is behind it or lacks the change, change nothing and block
   nothing, as before.

**For rule 2, the landing fetches the commits of the change that the
rollback undid** (31 December 2026, issue 261). Where the clone lacks the
base commit or the head commit of that change, `land -checked` fetches it
from origin by its ID, and then asks the two questions. Where the last
attempt of that transaction added nothing, the change is that of an earlier
one, and its commits are fetched too. GitHub gives a commit
by its ID while a ref has it, and keeps the head of a pull request under
`refs/pull/N/head` after its branch is deleted. So a squash or a rebase whose
branch was deleted is refused like a merge commit. The fetch adds objects and
nothing else: no ref, no tag, no `FETCH_HEAD`. git asks nothing at a
terminal, and all the fetching of one landing ends after two minutes, with
what it started. On Windows git alone is ended then: a program that it
started, such as `git-remote-https` or `ssh`, can live on, and `ssh` can
still ask at the console. An ID of another length than the IDs of the
repository have is not fetched, as git takes it for the name of a ref.
Nothing is fetched into a shallow clone or without a remote that is called
origin. Where the commit does not come, rule 2 still cannot tell, and the
landing goes on with the note, which names the commit and says why.

In a partial clone git fetches by itself what a command needs. git 2.45 and
newer are told not to for the question whether a commit is there
(`GIT_NO_LAZY_FETCH`), so that it goes through this fetch. An older git
fetches it by itself, without these bounds. Later reads of trees and files in
a partial clone are fetches of git as they were before.
Nothing else of rule 2 changed, and nothing of the other rules.

This amends this decision, and it narrows "tfbraid does not fetch"
(DESIGN.md 13.1): until 31 December 2026 the binary fetched no commit.

**What `-checked` does not ask: which branch is the base branch.** The clone
does not say, and no name of a ref is read. The commit that a rollback of a
merged change applied passes every rule before anyone merged it, and it
cannot be refused, because after a fast-forward the base branch is that very
commit. So the caller says what the base branch is.

**The action passes `-checked` for a landing by `tx`, always, and for no
other** (29 December 2026). A landing by `pr` is as it was: the action
fetches the head of the pull request first. Because the binary takes the
base branch at its word, the script takes `base` for a landing by `tx` only
in the form `origin/NAME`, fetched first: not the ID of a commit, and no
branch whose name begins with `tfbraid-rollback-` (30 December 2026). It
refuses a shallow clone before tfbraid is started, runs only on
`workflow_dispatch`, and refuses the inputs `unfinished` and `unmerged`
there.

## Consequences

- From the action, a rollback of a merged change lands only where its commit
  was pushed to a branch of origin that is still there. Otherwise the step
  fails with exit code 3, before the merge and after it, and a person looks
  that the revert is merged and lands at a machine with `-unmerged`. Between
  a landing that a person has to finish and one that is wrong and looks
  right, the first is the smaller harm.
- The push is an option of the example and not a part of it. It is a job of
  its own: the job that applies keeps `contents: read` (DESIGN.md 13.11).
- Rule 1 refuses two landings in which nothing is wrong, and for both a
  person lands at a machine without `-checked`: a base branch whose history
  was written anew since the apply, and a change that was applied on the
  branch of another pull request, once that branch is merged with a squash
  or a rebase.
- Rule 2 is effective only for a merge that the clone can see whole or can
  fetch: a merge commit, a fast-forward, or a squash or rebase whose commits
  a ref of origin still has, as `refs/pull/N/head` on GitHub, and only while
  no later commit changed the same lines. Until 31 December 2026 the commits
  were not fetched, and a landing by the book, after the pull request of the
  change was closed and its branch deleted, had the note every time. It has
  the note now only where origin does not give the commits: it has them on
  no ref, as for a change without a pull request whose branch was deleted,
  it gives no commit by its ID, or the clone has no credentials for it. The
  order that protects there is for people: close the pull request, then
  land.
- `land -checked` reaches origin, for that one rollback and for commits that
  the clone lacks. "tfbraid does not fetch" (DESIGN.md 13.1) stays true of
  every name: what `-base` stands for is what the clone has, and the action
  fetches the base branch.
- Rule 3 can end a landing job that is run again with `-base` as `blocked`
  although the transaction has landed and nothing is wrong: the base branch
  moved, and the clone lost what the first run had, as the branch of a
  rollback that was deleted since. The record stays.
- `base` of a landing by `tx` is text of the workflow and never an input of
  the run. The two refusals of the script stop a mistake. They do not stop
  whoever may edit the workflow.
- Without `-checked` nothing changed. `-unmerged` stays the word of a
  person, in a command that a person types.

## Not taken

- **Going on with the note in the landing by `tx`.** That was its first form,
  in the same pull request. Nobody reads the note before the reservation is
  gone.
- **`-checked` for every landing.** A clone often cannot check and nothing is
  wrong, as after a squash whose branch was deleted. For a landing that a
  person watches, the note is the answer. For a landing by `pr` the action
  fetches the head, so the usual clone can tell.
- **An order between `-checked` and `-unmerged`.** Either reading could be
  the wrong one. An error is safer than both.
- **Refusing a rollback for a part of the change that it undid.** That was
  the first version of rule 2, and a second review found it: another commit
  that makes one of the same edits, as to one of two files, is no merge of
  the change.
- **Refusing where rule 2 cannot tell.** It would refuse every such rollback
  whose pull request was closed and its branch deleted, which is what a
  person is told to do. That was so before the commits were fetched. Since
  then it would refuse where a server does not give them, which a person
  cannot change.
- **The fetch in the script of the action.** The script fetches what it can
  name: the base branch, and the head of a pull request by its number. A
  landing by `tx` names no pull request, and the IDs of the commits are in
  the coordinator, which the script does not read. And `land -checked` at a
  machine would not have it.
- **A next action `fetch` in place of the fetch.** The landing is not
  refused for what is missing here, so the action would come after the
  reservation is gone.
- **The ID of a commit as `base` of a landing by `tx`.** The first form took
  it, as a landing by `pr` does. An ID is what a person who starts the run
  would type, and it names any commit of the repository.

## Not decided

- How a landing tells that a change which was rolled back was merged since,
  where origin gives the commits of the change no more, or a later commit
  changed the same lines.
- A landing of a stacked change, or after a rewritten base branch, without a
  person.

## Tests

- `internal/tx`, `TestLandWithCheckedRefusesWhereItCannotTell`: each of the
  ways, for a change and for a rollback, with the fetch of each; both options
  together; the same landing without `-checked`.
- `internal/tx`, `TestLandWithCheckedLandsWhatItCanTell`: merged, not merged,
  a change that was dropped, a repair.
- `internal/tx`, `TestLandWithCheckedRecordsOnlyWhatFollowsTheBase` and
  `TestLandWithCheckedRefusesAStackedChange`: rule 1 and its price.
- `internal/tx`, `TestLandWithCheckedRefusesARollbackWhoseChangeWasMergedSince`
  and `TestLandWithCheckedOfARollbackOfNoChange`: rule 2, and what it does
  not tell.
- `internal/tx`, `TestLandWithCheckedFetchesTheChangeThatARollbackUndid`: the
  fetch for rule 2 after a squash and a rebase whose branch was deleted, that
  it changes no ref, and each way in which nothing is fetched or given.
- `internal/tx`, `TestLandWithCheckedFetchOfAnUndoneChange`: the command that
  git gets, an ID of another length, the commits of an earlier attempt, and
  what the log leaves out. Its test of a partial clone needs git 2.45.
- `internal/tx`, `TestLandWithCheckedMovesARecordOnlyToWhatItChecked` and
  `TestLandWithCheckedMovesTheRecordOfARepair`: rule 3.
- `internal/tx`, `TestLandWithCheckedTakesTheBaseBranchAtItsWord`: what the
  binary cannot refuse.
- `cmd/tfbraid`, `TestLandOptions`, `TestLandCheckedOfARollbackOfAMergedChange`,
  `TestLandCheckedOfWhatCanBeChecked`, and
  `TestLandCheckedOfARollbackWhoseChangeWasSquashedSince`: the option through
  the binary, the last three with an engine.
- `action`, `TestRunLandByTransaction`, `TestRunLandByTransactionPassesNothingElse`,
  `TestRunLandByTransactionNeedsAPersonToStartIt`,
  `TestRunLandByTransactionTakesTheBaseBranchAsItIsNow`,
  `TestRunLandByTransactionRefusesAShallowClone`, and `TestLandARollbackExample`:
  what the script passes and refuses.
