# ADR 0014: The settings of a job of a pull request come from the base

Status: accepted

Decided on 29 December 2026, in pull request 262, with two additions of
30 December 2026 in the same pull request: the policy of `show`, and the rule
for the workspace. Built: `configure` and `baseOfSettings` in `cmd/tfbraid`,
`config.CheckDataDir`, and `settings_base` of `action/run.sh`. Tested with
git and stand-ins for the engines; "Tests" below names what holds each
statement. This record says what [DESIGN.md](../DESIGN.md) has in 13.10
("Security", with the isolation of a plan) and 13.11 ("Which commit"), and
why.

## Context

`.tfbraid/config.yaml` is read from a commit with git, never from the work
tree: a pull request does not choose its own checks. For `plan` and `apply`
the commit is `-base`, and in a job of GitHub Actions for a pull request that
is the base of the pull request by default.

The other commands had `HEAD`. `status`, `export`, `mode`, and `show` have no
base at all, `land` and `recover` have `HEAD` where no `-base` is given, and
`rollback` and `reconcile` have `HEAD` as the default of `-base`. That is
right in a checkout of the base branch. In a job for a pull request
(`GITHUB_BASE_REF`) the change is what is checked out, so `HEAD` is the
change. Such a command read the file of the change there, and with it the
coordinator, the engine, and the mode that the change names. The settings of
AWS were compared with the base of the pull request already, so one command
had two commits for what the repository says about how it works.

## Decision

**A command has one commit for its settings.** `configure` settles it before
the coordinator is opened and before an engine runs. From that commit come:

- `.tfbraid/config.yaml` (`config.Load`);
- the backend block that a coordinator follows from where nothing names one
  (`Commit.Coordinator`);
- the files with settings of AWS that the checkout is compared with
  (`tx.CheckSettingsOfAWS`);
- for `show`, `.tfbraid/policy.yaml`, by which it writes keys
  (`tx.RepositoryPolicy`, added on 30 December 2026). Where that cannot be
  read, `show` goes by the rules that are built in.

**It is the base of the command, but for one case.** Where the base is the
name `HEAD`, by default or as `-base HEAD`, and `GITHUB_BASE_REF` is set, the
commit is `refs/remotes/origin/` and that name: the base of the pull request
as the clone has it. This goes for every command: `status`, `show`, `export`,
`mode`, `land`, `recover`, `rollback`, `reconcile`, and a `plan` or an `apply`
that is given `-base HEAD`.

**Only the literal name is replaced.** `@`, `HEAD~0`, the ID of the commit
that is checked out, and any other `-base` are what the command was told, and
are read as they are.

**Only the settings move.** A plan or an apply with `-base HEAD` still plans
against `HEAD`, and `reconcile` and `rollback` without `-base` still compare
and apply `HEAD`. The policy of a plan stays with the plan: it is read from
the commit that is planned against (`policyAt` with the base commit of the
report), and `recover` reads it from the base commit that the transaction
recorded.

**A clone without that branch is an error.** The message says that the file
and the settings of AWS are read from the base of the pull request, and to
fetch the base branch. No command goes on with what is checked out. Outside a
repository, without git, or where `HEAD` is no commit, nothing is replaced:
there is no change that could have chosen anything.

**What names a coordinator outside the file counts as before.** An option,
then `TFBRAID_COORDINATOR`, then the file, then what follows from the backend.

**The workspace is the one thing that is read from the checkout** (30 December
2026). A coordinator that follows from the backend has the selected workspace
in its place: `TF_WORKSPACE`, else `.terraform/environment` of the root
module, which an engine writes and git does not track. No commit has it, so
no base can give it. So before the workspace is read, every command that
takes the coordinator from the backend refuses a root module in which the
commit that is checked out has an entry `.terraform`: a file, a directory, or
a link, in whatever case its letters are (`config.CheckDataDir`). It asks
this with `TF_WORKSPACE` set as well, because a log beside a local state lies
in the same directory. What an engine wrote there and git does not track is
read, as after `workspace select`. A coordinator that is named is used as it
is, and nothing is asked.

**The action fetches the branch.** The checkout of a pull request has no
branch of origin by default. `settings_base` of `action/run.sh` fetches
`refs/remotes/origin/` and the name before every command whose base is
`HEAD` in such a job. The rule stays that of tfbraid: the script knows only
that such a command needs the branch. Where the fetch fails and the clone has
the branch, the job goes on with it and says so. Where the clone has none,
the step fails before tfbraid is started.

## Consequences

- A change chooses neither the coordinator nor the engine nor the mode of any
  command of its own job. `mode: strict` of the base branch holds for a
  pull request that takes it out.
- A change to the file applies from its merge on. A pull request that changes
  `coordinator` is applied with the old one, and lands with the new one after
  its merge, where its transaction is not: it is landed with `-coordinator`
  and the old value.
- A job for a pull request that runs tfbraid without the action has to fetch
  the base branch first. A clone of depth 1 of the pull request does not have
  it, and every command ends with the error.
- The commit of the settings is not always the commit that the command works
  on. `reconcile` without `-base` in such a job compares `HEAD` with the
  settings of the base. A job gives these commands `-base` and the base
  branch, and then all of it is one commit.
- A repository that tracks anything named `.terraform` in a root module has
  to name its coordinator, or take the entry out.
- Outside a job for a pull request nothing changed. In a checkout of a pull
  request at a machine, a command whose base is `HEAD` reads the file of that
  pull request, as before.

## Not taken

- **`HEAD` in a job for a pull request, as it was.** The change would choose
  where `status` and `export` read, and where `land`, `recover`, `rollback`,
  and `reconcile` write.
- **Going on with what is checked out where the clone lacks the branch.** The
  commands that only read would still work in a clone of depth 1. But a job
  that forgot the fetch would run with the settings of the change and nobody
  would see it. The error says what to fetch.
- **Replacing every name of the commit that is checked out.** `@` and an ID
  are typed by somebody who means that commit. Only the default, and the name
  that is the default, are taken for "no base was given".
- **Moving the base of the work with the settings.** `reconcile` and
  `rollback` would then compare and apply another commit than the one that
  the command names. The settings say how tfbraid works, the base says on
  what.
- **A second place for the rule in the action.** The script does not decide
  which commit the settings are of. It fetches, and tfbraid decides.
- **The workspace from a commit.** No commit says which workspace a command
  works on. The file of the engine is taken from the directory of the job,
  and a commit may not put one there.

## Not decided

- A job for a pull request of another service than GitHub Actions. Only
  `GITHUB_BASE_REF` is read. Elsewhere the caller passes `-base`, and
  `status`, `export`, `mode`, and `show`, which have none, read `HEAD`.

## Tests

- `cmd/tfbraid`, `TestConfigFile`, "in a job for a pull request, HEAD is no
  base": every command, reading and writing, opens the coordinator of the
  base; another `-base` is read as it is; `@`, `HEAD~0`, and an ID are not
  replaced; `-base HEAD` of a plan and an apply is; an option and the
  variable win over the file; a clone without the branch ends every command
  with the same error; outside a repository nothing is asked.
- `cmd/tfbraid`, `TestSettingsOfAWSAreOfTheBase`: the settings of AWS are
  compared with the same commit, in every command.
- `cmd/tfbraid`, `TestShowGoesByThePolicy`: the rules of `show` are those of
  the base of the pull request in such a job, and those of `HEAD` outside.
- `cmd/tfbraid`, `TestCoordinatorFromBackend`, "the directory of the engine in
  the commit that is checked out", and `internal/config`, `TestCheckDataDir`
  and `TestWorkspace`: the refusal in every command, in a job for a pull
  request and with `TF_WORKSPACE`; a named coordinator; a directory that git
  does not track.
- `action`, `TestRunFetchesTheBaseOfThePullRequestForItsSettings`,
  `TestRunFetchesTheBaseOfThePullRequestWhereTfbraidNeedsIt`,
  `TestRunSaysThatTheBaseOfThePullRequestCouldNotBeFetched`, and
  `TestRunNotesEveryBaseThatItPasses`: what the script fetches, and when.
