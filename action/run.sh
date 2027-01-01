#!/usr/bin/env bash
# Runs tfbraid for the GitHub Action (action.yml). All input comes from the
# environment. Needs git, jq, and for comments gh, as GitHub's runners have.
set -euo pipefail

# jq reads a file .jq of the home directory before each program, and what is
# defined there replaces what the program means by a name. A job before this
# one can have left such a file where a runner is kept. Below /dev/null there
# is none.
jq() { HOME=/dev/null command jq "$@"; }

cmd=${INPUT_COMMAND:-}

# fail MESSAGE: a refusal of this script, before the command of tfbraid ran.
# Beside the line of the log it leaves what a step leaves that ran the command
# and failed: the outputs, and where the command has a report of the schema,
# that report and its Markdown, for a job or an agent that reads them
# (DESIGN.md 13.11). MESSAGE is this script's own text, with no name and
# nothing else that a change, a remote, or an engine chose: it goes into the
# report. The step fails whatever can be written.
fail() {
  echo "::error title=tfbraid::$1"
  refused "$1" || echo "tfbraid: warning: not all of the report and the outputs of this refusal could be written"
  exit 1
}

# refused MESSAGE: writes them. Called with "||", so set -e does not hold in
# it: every step that matters is looked at.
#
# There is no report for export, whose output report follows another schema
# with numbers that a refusal does not have, and none for a word that is no
# command, which the schema has no place for: these give the outputs result
# and exit-code, and no file.
refused() {
  local report="" markdown="" heading="tfbraid" code=0
  case $cmd in
    plan | apply | land | status | reconcile | recover | rollback)
      heading="tfbraid $cmd"
      if [ -n "${RUNNER_TEMP:-}" ]; then
        report="$RUNNER_TEMP/tfbraid-$cmd-report.json"
        markdown="$RUNNER_TEMP/tfbraid-$cmd-comment.md"
      fi
      ;;
  esac
  local text
  # Of shared.sh, which an action that is not complete lacks.
  text=$(refusal_markdown "$heading" "$1") || text="" code=1
  if [ -n "$report" ]; then
    if [ -z "$text" ] || ! jq -n --arg command "$cmd" --arg error "$1" \
      '{schema_version: "1", command: $command, result: "error", generated_at: (now | todate), error: $error}' >"$report" ||
      ! printf '%s\n' "$text" >"$markdown"; then
      # Nothing half written stays, and nothing of an earlier step: a later
      # step could take either for this one's.
      rm -f -- "$report" "$markdown"
      report="" markdown="" code=1
    fi
  fi
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then printf '%s\n' "$text" >>"$GITHUB_STEP_SUMMARY" || code=1; fi
  if [ -n "${GITHUB_OUTPUT:-}" ]; then
    {
      echo "result=error"
      echo "exit-code=1"
      echo "digest="
      echo "commit="
      [ "$cmd" != rollback ] || echo "revert-commit="
      echo "transaction="
      echo "report=$report"
      echo "comment-file=$markdown"
    } >>"$GITHUB_OUTPUT" || code=1
  fi
  return "$code"
}

# The token of the action is for the comment, and only the calls of gh below
# get it in their environment. tfbraid passes its environment on to the
# engine, and so to the providers, the provisioners, and the external programs
# of a pull request: none of them needs a token of the workflow, so tfbraid is
# started without. A variable that the job itself sets, such as GITHUB_TOKEN
# for a provider, is the job's own and stays.
#
# This keeps the token from being inherited, and no more. This shell was
# started with it, and a process of the same user can read that (on Linux,
# /proc/<pid>/environ), as it can read whatever else the job holds: its cloud
# credentials, its files. What a job that plans or applies a pull request is
# given, the code of that pull request can take. So the action has no token
# unless the user gives one, and the comment is then posted by another job,
# which runs no code of the pull request (comment.sh): see docs/usage/github-actions.md.
comment_token=${INPUT_GITHUB_TOKEN:-}
unset INPUT_GITHUB_TOKEN

# matches VALUE EXPRESSION tests in the locale C, whatever the job has set:
# every test of a range of characters in this script is made with it.
shared=$(dirname "${BASH_SOURCE[0]}")/shared.sh
[ -r "$shared" ] || fail "the action is not complete: action/shared.sh is missing"
# shellcheck source=action/shared.sh
. "$shared"
# The login that the token writes comments as: only its comments are replaced.
comment_author=${INPUT_COMMENT_AUTHOR:-github-actions[bot]}
matches "$comment_author" '^[A-Za-z0-9][A-Za-z0-9_-]*(\[bot\])?$' ||
  fail "comment-author must be the login that the token writes comments as: github-actions[bot] for the token of the job, the name of a GitHub App with [bot], or a user"

case $cmd in
  plan | apply | land | status | reconcile | export | recover | rollback) ;;
  *) fail "command must be plan, apply, land, status, reconcile, export, recover, rollback, comment, approval, or merge" ;;
esac

# pull_request_target runs with the secrets of the base repository. A plan runs
# code that the pull request chooses: providers, modules, external programs.
if [ "${GITHUB_EVENT_NAME:-}" = pull_request_target ]; then
  fail "tfbraid does not run on pull_request_target: a plan runs code from the pull request, which must not see secrets. Use pull_request."
fi

dir=$INPUT_WORKING_DIRECTORY
[ -d "$dir" ] || fail "working-directory does not exist"

# Every git command of this script that is about the repository. Only a .git
# entry makes one, not the files of a directory (git 2.38 and newer). No hook
# and no monitor of files is started: the clone can name some in the checkout.
# No object stands for another one: the history is as it was fetched.
git_in_dir() { git --no-replace-objects -c safe.bareRepository=explicit -c core.fsmonitor=false -c core.hooksPath=/dev/null -C "$dir" "$@"; }

# quoted TEXT: prints a text that is not this script's own. Until the token
# is printed, the runner takes none of it for a workflow command.
quoted() {
  local token
  token=$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')
  printf '%s\n' "::stop-commands::$token" "$1" "::$token::"
}

# Asks tfbraid whether the directory is one to run git in, with the command $1,
# before this script does. No is exit code 10, and $2 says what that means. Any
# other code is no answer: an older tfbraid ends with 1, as at every command
# that it does not know. Its message is printed as the output of the command is,
# further down.
ask_tfbraid() {
  local said code=0
  said=$("$TFBRAID_BIN" "$1" "$dir" 2>&1) || code=$?
  [ "$code" != 0 ] || return 0
  quoted "$said"
  case $code in
    10) fail "$2; see the message above" ;;
    1) fail "the tfbraid of this job is older than this action, which cannot use its answer to $1; see the message above. An earlier step installed it, with the action at another commit: pin every use of the action in a job to the same commit" ;;
    *) fail "tfbraid ended with exit code $code when it was asked about working-directory ($1); see the message above" ;;
  esac
}

# With isolate, settings of git from the repository could start a program of
# the change in any command of git here, outside of the isolation. tfbraid
# refuses them, so it is asked before the first one.
if [ "${INPUT_ISOLATE:-false}" = true ]; then
  ask_tfbraid check-settings "nothing was planned: isolate is on, and tfbraid refuses working-directory, or settings that could run a program outside of the isolation"
fi
# The directory belongs to the repository that the checkout is of, git takes it
# for no other, and no link of a repository leads to it. Every command of
# tfbraid checks this as well, but the script runs git before.
ask_tfbraid check-directory "working-directory cannot be used"

# Without the input, tfbraid chooses the engine: TFBRAID_ENGINE, then "engine"
# in .tfbraid/config.yaml of the base branch, then whichever is installed. It
# also goes around the wrapper script that hashicorp/setup-terraform and
# opentofu/setup-opentofu put in front of the binary by default.
engine=$INPUT_ENGINE
if [ "$cmd" != status ] && [ "$cmd" != export ] && [ -z "$engine" ] && [ -z "${TFBRAID_ENGINE:-}" ] &&
  ! command -v terraform >/dev/null && ! command -v tofu >/dev/null; then
  fail "neither terraform nor tofu is installed: add hashicorp/setup-terraform or opentofu/setup-opentofu before this action"
fi

coordinator=${INPUT_COORDINATOR:-${TFBRAID_COORDINATOR:-}}
case $coordinator in
  sqlite:*)
    if [ "${RUNNER_ENVIRONMENT:-}" = github-hosted ]; then
      echo "tfbraid: warning: a sqlite coordinator exists on this runner only. Jobs on other runners cannot see it; use s3://bucket/prefix, gcs://bucket/prefix, azblob://account/container/prefix, or postgres://host:port/database/schema."
    fi
    ;;
esac

pr=$INPUT_PR
if [ -z "$pr" ] && [ -n "${PR_NUMBER:-}" ]; then pr="$GITHUB_REPOSITORY#$PR_NUMBER"; fi

# The comment goes to the pull request that the transaction belongs to, which
# need not be the one of the event: a person may start a run and name one.
if [[ $pr == "$GITHUB_REPOSITORY#"* ]] && matches "${pr#"$GITHUB_REPOSITORY#"}" "$pull_number"; then PR_NUMBER=${pr#"$GITHUB_REPOSITORY#"}; else PR_NUMBER=""; fi

args=()
[ -z "$coordinator" ] || args+=(-coordinator "$coordinator")

# An input that is a list, for an option that can be repeated: one value on
# each line, without the space around it. Each is one argument, whatever is in
# it, also if it looks like an option.
add_lines() {
  local line
  while IFS= read -r line; do
    line=${line#"${line%%[![:space:]]*}"}
    line=${line%"${line##*[![:space:]]}"}
    [ -z "$line" ] || args+=("$1" "$line")
  done <<<"$2"
}
# The files that the plan needs and git does not track.
add_inputs() { add_lines -input "${INPUT_INPUTS:-}"; }
# Who asks, for the record of a transaction: the input, or who started the
# workflow, with the login of a bot as an agent. tfbraid has the same default
# by itself (defaultActor), and the script says it all the same: the tfbraid
# of a job can be older than that default (the input version, a binary that an
# earlier step installed), and would record a bot as a person. The rule is
# written twice for that, and a test holds the two against each other
# (TestTheActionNamesTheActorAlike in cmd/tfbraid).
add_actor() {
  local actor=$INPUT_ACTOR
  if [ -z "$actor" ]; then
    case ${GITHUB_ACTOR:-unknown} in
      *"[bot]") actor="agent:$GITHUB_ACTOR" ;;
      *) actor="human:${GITHUB_ACTOR:-unknown}" ;;
    esac
  fi
  args+=(-actor "$actor")
}
# The approval of what is applied: the digest of a plan, or of whatever it is.
add_approval() {
  [ -z "$INPUT_DIGEST" ] || args+=(-digest "$INPUT_DIGEST")
  [ "$INPUT_AUTO_APPROVE" != true ] || args+=(-auto-approve)
}

# tfbraid takes a base commit from this clone and does not fetch, and the
# clone is as old as the checkout of the job. On a base commit from before a
# transaction landed, tfbraid plans nothing (STALE_BASE), and a landing that
# is given such a commit records one that is too old. So a base that is a
# branch of origin is fetched first.
#
# What a name stands for is the rule of tfbraid alone (DESIGN.md 13.7, "Which
# commit a name stands for"), and this script has no copy of it. It knows one
# thing: origin/NAME, remotes/origin/NAME, and refs/remotes/origin/NAME, with
# nothing behind the name of the branch, are the branch NAME of origin. Only
# these are fetched, and they are passed on by the whole name of the ref,
# which no other ref has. Every other base is passed on as it is.
#
# base_for BASE [fetch|must]: sets base_arg to what tfbraid is given for BASE.
# With "fetch" the branch is fetched first, and the job goes on if that fails:
# the check of tfbraid is what protects, and the fetch only saves a run that
# would be refused. With "must" the job fails where the base is not known to
# be as origin has it now: a landing records the commit that it is given, and
# one from before the merge would be recorded as the commit that has the
# change; a recover goes by the settings and the backend of the commit that
# it is given, and checks the work tree against it, which says nothing if the
# commit is from before the state was moved; a rollback applies the commit
# that it is given without the change, and one from before a later merge
# would undo that merge with it. Without, the branch is as the clone has it.
#
# With "settings" the branch is the base of the pull request of the job, which
# tfbraid reads the settings from (settings_base, below): the job goes on with
# the branch as the clone has it if the fetch fails, and fails if the clone
# has none, where tfbraid would read nothing.
must_form="A landing records the commit of the base branch as origin has it now"
must_fetch="a landing must not record a commit of it that may be old"
if [ "$cmd" = recover ]; then
  must_form="A recover goes by the settings and the backend of the base branch as origin has it now"
  must_fetch="a recover must not go by a commit of it that may be old"
fi
if [ "$cmd" = rollback ]; then
  must_form="A rollback applies the base branch as origin has it now, without the change of the transaction"
  must_fetch="a rollback must not apply a commit of it that may be old"
fi
base_for() {
  local mode=${2:-} branch="" said=""
  base_arg=$1
  case $1 in
    refs/remotes/origin/?*) branch=${1#refs/remotes/origin/} ;;
    remotes/origin/?*) branch=${1#remotes/origin/} ;;
    origin/?*) branch=${1#origin/} ;;
  esac
  if [ -z "$branch" ] || ! git check-ref-format "refs/heads/$branch" 2>/dev/null; then
    # The whole ID of a commit is the same commit at any time. It has the
    # length of the IDs of this repository: with another one it is a name
    # that a ref can have.
    if [ -z "$mode" ] || whole_id "$1"; then return 0; fi
    [ "$mode" != must ] ||
      fail "base is not a branch of origin in the form origin/NAME, and not the whole ID of a commit. $must_form, and only a base of that form is fetched: write origin/NAME, as origin/main"
    echo "tfbraid: base is not of the form origin/NAME, so nothing was fetched for it, and tfbraid takes it as this clone has it"
    return 0
  fi
  base_arg=refs/remotes/origin/$branch
  [ -n "$mode" ] || return 0
  if said=$(fetch_branch "$branch" 2>&1); then
    keeps_fetch_head || echo "tfbraid: this git is older than 2.29, and the fetch of the base branch wrote FETCH_HEAD"
    return 0
  fi
  # What git says can have text of the remote in it: no control characters.
  [ -z "$said" ] || quoted "$(printf '%s\n' "$said" | LC_ALL=C tr -d '\000-\010\013-\037\177' | sed 's/^/  git: /')"
  [ "$mode" != must ] || fail "could not fetch the base branch from origin, and $must_fetch"
  if [ "$mode" = settings ]; then
    git_in_dir rev-parse -q --verify "$base_arg^{commit}" >/dev/null 2>&1 ||
      fail "could not fetch the base branch from origin, and this clone does not have it: in a job for a pull request, tfbraid reads .tfbraid/config.yaml and the settings of AWS from the base of the pull request, and not from what is checked out. Check out with the credentials that a fetch needs, or with fetch-depth: 0, which brings the branch"
    echo "tfbraid: warning: could not fetch the base branch from origin. tfbraid reads .tfbraid/config.yaml and the settings of AWS from it as this clone has it."
    return 0
  fi
  echo "tfbraid: warning: could not fetch the base branch from origin. If a transaction has landed since the checkout, tfbraid answers STALE_BASE: run the job again."
}

# given_base is what tfbraid takes for its base: what follows -base where this
# script passes one, and HEAD where tfbraid is given none.
given_base=HEAD

# In a job for a pull request (GITHUB_BASE_REF) the change is checked out, and
# a command of tfbraid whose base is HEAD reads .tfbraid/config.yaml and the
# settings of AWS from the base of the pull request, refs/remotes/origin/NAME,
# and ends with an error in a clone that lacks it: status and export, which
# have no other base, and land, reconcile, recover and rollback where they are
# given none. That is the rule of tfbraid (baseOfSettings), and this is all
# that the script knows of it. The checkout of a pull request has no branch of
# origin unless it was told to fetch them, so the branch is fetched here, as
# for a plan. A command that is given another base reads that, and nothing is
# fetched for its settings.
settings_base() {
  local ref=${GITHUB_BASE_REF:-}
  [ "$given_base" = HEAD ] && [ -n "$ref" ] || return 0
  # GitHub names a branch. What is none is left to tfbraid, which says so.
  git check-ref-format "refs/heads/$ref" 2>/dev/null || return 0
  base_for "refs/remotes/origin/$ref" settings
}

whole_id() {
  local digits=40
  [ "$(git_in_dir rev-parse --show-object-format 2>/dev/null)" != sha256 ] || digits=64
  matches "$1" "^[0-9a-f]{$digits}\$"
}

# from_origin REFSPEC: fetches that, and nothing else changes: no tag, no ref
# that the clone is set up to fetch along (--refmap=), not origin/HEAD, which
# git makes by itself from 2.48, and not FETCH_HEAD, which can be the base of
# a later step, where git can leave it (2.29). It fetches only from a remote
# that is configured.
from_origin() {
  local keep=()
  if [ -z "$(git_in_dir config --get remote.origin.url 2>/dev/null)" ]; then
    echo "this clone has no remote that is called origin" >&2
    return 1
  fi
  ! keeps_fetch_head || keep=(--no-write-fetch-head)
  git_in_dir -c remote.origin.followRemoteHEAD=never fetch --quiet --no-tags --no-recurse-submodules --refmap= ${keep[@]+"${keep[@]}"} origin "$1"
}
keeps_fetch_head() { [[ $(git_in_dir fetch -h 2>&1 || true) == *write-fetch-head* ]]; }

# fetch_branch BRANCH: fetches the branch of origin into its ref of the clone.
# A fetch into a symbolic ref would write the ref that it points to, as
# origin/HEAD points to origin/main, so such a ref is not fetched, and no
# branch that is called HEAD.
fetch_branch() {
  if [ "$1" = HEAD ] || git_in_dir symbolic-ref -q "refs/remotes/origin/$1" >/dev/null 2>&1; then
    echo "the ref is symbolic, as origin/HEAD is, and is not fetched: name the branch that it stands for" >&2
    return 1
  fi
  from_origin "+refs/heads/$1:refs/remotes/origin/$1"
}

# A landing looks whether the base branch has the commit that was applied, and
# for that the commit has to be in the clone. After a squash whose branch was
# deleted, no branch brings it: GitHub keeps it under a ref of the pull
# request. Without it, as after a fetch that fails, tfbraid lands and says that
# it could not check. So nothing is said here, and nothing fails. In a shallow
# clone the commit alone shows nothing, and could bring a long history along.
fetch_head() {
  [ -n "$PR_NUMBER" ] || return 0
  [ "$(git_in_dir rev-parse --is-shallow-repository 2>/dev/null)" = false ] || return 0
  from_origin "refs/pull/$PR_NUMBER/head" >/dev/null 2>&1 || true
}

# A job that is run again checks out the commit of its first run. If the
# transaction was finished from the base branch since, that commit is older
# than what was applied, and tfbraid refuses to record it. The branch that was
# pushed is the base branch: as it is now, it is the commit to record, if it
# has the one that is checked out in its history. Where the fetch fails, as
# without the credentials of the checkout, nothing is passed and tfbraid says
# what to do.
newer_base() {
  local branch=${GITHUB_REF:-}
  [ "${GITHUB_EVENT_NAME:-}" = push ] && [ "${GITHUB_RUN_ATTEMPT:-1}" != 1 ] && [[ $branch == refs/heads/?* ]] || return 0
  branch=${branch#refs/heads/}
  git check-ref-format "refs/heads/$branch" || return 0
  [ "$(git_in_dir rev-parse --is-shallow-repository 2>/dev/null)" = false ] || return 0
  fetch_branch "$branch" >/dev/null 2>&1 || return 0
  git_in_dir merge-base --is-ancestor HEAD "refs/remotes/origin/$branch" 2>/dev/null ||
    fail "the job is run again, and the branch that was pushed no longer has the commit that is checked out: its history was rewritten since. A landing would record a commit that the base branch lacks. Land by hand, with base set to the base branch"
  echo "tfbraid: the job is run again: the landing records the base branch as it is now"
  args+=(-base "refs/remotes/origin/$branch")
  given_base=refs/remotes/origin/$branch
}

# The landing of the transaction of a pull request, after its merge.
land_by_pr() {
  # The checkout of a pull request that is not merged: the ref of the event
  # says so, which is that of the base branch once it is merged. It contains
  # the head of the pull request, so tfbraid would take it for merged.
  if [ -z "$INPUT_BASE" ] && [[ ${GITHUB_REF:-} == refs/pull/* ]]; then
    checked_out=$(git_in_dir rev-parse HEAD 2>/dev/null) || checked_out=""
    if [ -n "$checked_out" ] && { [ "$checked_out" = "${GITHUB_SHA:-}" ] || [ "$checked_out" = "${PR_HEAD_SHA:-}" ]; }; then
      fail "this is the checkout of a pull request, not of the base branch: land after the merge, on the push to the base branch, or name the base branch with base"
    fi
  fi
  [ -z "$engine" ] || args+=(-engine "$engine")
  [ -n "$pr" ] || fail "set pr: the pull request whose transaction lands, as owner/repo#number"
  args+=(-pr "$pr")
  [ "$INPUT_SKIP_OUTPUTS" != true ] || args+=(-skip-outputs)
  [ "${INPUT_UNFINISHED:-false}" != true ] || args+=(-unfinished)
  [ "${INPUT_UNMERGED:-false}" != true ] || args+=(-unmerged)
  add_actor
  # The commit that is recorded as the one of the base branch that has the
  # change is what is checked out, unless base names it: for a job whose
  # checkout is not the base branch.
  if [ -n "$INPUT_BASE" ]; then
    base_for "$INPUT_BASE" must
    args+=(-base "$base_arg")
    given_base=$base_arg
  fi
  if [ -z "$INPUT_BASE" ]; then newer_base; fi
  fetch_head
}

# The ID of the transaction that a landing was started for, where it was
# started for one and not for a pull request.
land_tx=""
case $cmd in
  plan | apply)
    # An apply without an approval is not started. tfbraid would plan the head
    # of the pull request, to answer with the digest to approve, and it would
    # do so in this job, with the credentials of an apply: what an approval is
    # there to prevent. A digest of white space only is none. rollback and
    # reconcile are not refused: a run without a digest is how the action
    # plans them for their approval, and they run what the base branch has.
    approval=${INPUT_DIGEST:-}
    if [ "$cmd" = apply ] && [ -z "${approval//[[:space:]]/}" ] && [ "${INPUT_AUTO_APPROVE:-}" != true ]; then
      fail "command apply needs an approval, and nothing was planned or applied: give as digest the digest of the approved plan, with head; or run command plan in a job that does not have the credentials of an apply; or, for a job that needs no approval, set auto-approve to true"
    fi
    base=$INPUT_BASE
    if [ -z "$base" ] && [ -n "${GITHUB_BASE_REF:-}" ]; then base="origin/$GITHUB_BASE_REF"; fi
    [ -n "$base" ] || fail "set base: the commit of the base branch, such as origin/main"
    if [ "$(git_in_dir rev-parse --is-shallow-repository)" = true ]; then
      fail "the checkout is shallow, so the base branch is missing: set fetch-depth: 0 on actions/checkout"
    fi
    base_for "$base" fetch
    if [ "$cmd" = apply ] && [ -n "$INPUT_DIGEST" ] && [ "$INPUT_AUTO_APPROVE" != true ]; then
      # A digest is the approval of one commit, and whoever approved says
      # which. Nothing stands in for it here, also where head is empty: what
      # is checked out, and the head of the pull request as the event has it,
      # are the commit of now, which can be another one than was approved.
      # What head has goes to tfbraid as it is. It refuses all but the whole
      # ID of a commit, with PLAN_CHANGED, before it reads anything of a
      # commit or runs anything. Every tfbraid that answers check-directory,
      # which this script asked above, refuses that: none is older.
      head=${INPUT_HEAD:-}
    else
      head=${INPUT_HEAD:-${PR_HEAD_SHA:-HEAD}}
    fi
    args+=(-dir "$dir" -base "$base_arg" -head "$head")
    given_base=$base_arg
    [ -z "$engine" ] || args+=(-engine "$engine")
    [ -z "$pr" ] || args+=(-pr "$pr")
    add_inputs
    # What a person named in the workflow or in the run, and nothing else: no
    # report, comment, or file of the change is asked what to accept.
    add_lines -accept-loss "${INPUT_ACCEPT_LOSS:-}"
    # inputs.sh has refused these for every other command. Whether the machine
    # can isolate, tfbraid says before it runs anything, and it never goes on
    # without.
    if [ "$cmd" = plan ]; then
      [ "${INPUT_ISOLATE:-false}" != true ] || args+=(-isolate)
      add_lines -isolate-env "${INPUT_ISOLATE_ENV:-}"
      add_lines -isolate-file "${INPUT_ISOLATE_FILE:-}"
      [ "${INPUT_ISOLATE_CREDENTIALS:-false}" != true ] || args+=(-isolate-credentials)
    fi
    # Not with ";;&" and a second pattern: macOS runners have bash 3.2.
    if [ "$cmd" = apply ]; then
      add_actor
      add_approval
      [ -z "$INPUT_WAIT" ] || args+=(-wait "$INPUT_WAIT")
    fi
    ;;
  land)
    args+=(-dir "$dir")
    if [ -n "${INPUT_TX:-}" ]; then
      # By the ID of the transaction, for one that has no pull request: a
      # rollback, which holds its reservation until it lands. It is the
      # landing of one transaction that a person asks for, so it runs where a
      # recover and a rollback run, on workflow_dispatch and no other event,
      # and takes the ID in the form that they take it in.
      [ "${GITHUB_EVENT_NAME:-}" = workflow_dispatch ] ||
        fail "land with tx is for a run started by hand or through the API: the workflow runs on workflow_dispatch and takes the ID of the transaction as its input. On any other event a landing takes pr"
      matches "$INPUT_TX" '^[0-9A-Za-z]{1,40}$' ||
        fail "tx is not the ID of a transaction, as tfbraid status shows it, and nothing was landed. It has letters and digits only, 40 at most"
      [ -z "$INPUT_PR" ] ||
        fail "land takes pr or tx, and not both, and nothing was landed: tx is the ID of one transaction, and pr names the transaction of a pull request"
      # The two words of a person that land a transaction although a check
      # refuses it are not for this landing. A rollback that did not finish
      # is gone on with, by the rollback again, and one whose commit the base
      # branch lacks waits for that commit: landed all the same, nothing
      # would hold what it wrote, and a plan from the base branch would write
      # the change again. So they are refused and not passed over: whoever
      # set one expects a landing.
      [ "${INPUT_UNFINISHED:-false}" != true ] ||
        fail "unfinished is not for a landing with tx, and nothing was landed: take it out of the step. A rollback that did not finish is gone on with by command rollback, and tfbraid land -unfinished is for a person at a machine"
      [ "${INPUT_UNMERGED:-false}" != true ] ||
        fail "unmerged is not for a landing with tx, and nothing was landed: take it out of the step. A rollback lands when the base branch has its commit, and tfbraid land -unmerged is for a person at a machine"
      # The run is of no push, so what is checked out says nothing about the
      # base branch of now: the commit to record is named, and fetched.
      [ -n "$INPUT_BASE" ] ||
        fail "set base: a landing with tx records the base branch as origin has it now, as origin/main"
      # And it is named as a branch of origin. tfbraid checks that the commit
      # has the change of the rollback and follows the commit that the
      # rollback ran on, and the commit of the rollback itself does both
      # before the base branch has it: which branch is the base branch, only
      # the workflow says. So no ID of a commit, which names any commit of the
      # repository, and not the branch that the commit of a rollback is
      # pushed to for its pull request.
      case $INPUT_BASE in
        origin/?*) land_branch=${INPUT_BASE#origin/} ;;
        remotes/origin/?*) land_branch=${INPUT_BASE#remotes/origin/} ;;
        refs/remotes/origin/?*) land_branch=${INPUT_BASE#refs/remotes/origin/} ;;
        *) fail "with tx, base is the base branch in the form origin/NAME, as origin/main, and nothing was landed: the ID of a commit, or another name, can be a commit that is not of the base branch, as the commit of the rollback before it is merged. Write the branch into the workflow, and take it from no input of the run" ;;
      esac
      git check-ref-format "refs/heads/$land_branch" 2>/dev/null ||
        fail "with tx, base is the base branch in the form origin/NAME, as origin/main, and nothing was landed: the name is none that a branch can have"
      [[ $land_branch != tfbraid-rollback-* ]] ||
        fail "with tx, base is the base branch, and nothing was landed: a branch that is called tfbraid-rollback-... has the commit of a rollback for its pull request, and that commit is not on the base branch before the pull request is merged. Write the base branch into the workflow, as origin/main, and take it from no input of the run"
      # In a shallow clone tfbraid cannot tell whether the base branch has
      # the commit of the rollback, and would refuse the landing: this says
      # what to change before anything is started.
      if [ "$(git_in_dir rev-parse --is-shallow-repository)" = true ]; then
        fail "the checkout is shallow, so the commits of the transaction are missing: set fetch-depth: 0 on actions/checkout"
      fi
      # No pull request: none is named to tfbraid, no head is fetched, and
      # no comment is written.
      land_tx=$INPUT_TX
      PR_NUMBER=""
      [ -z "$engine" ] || args+=(-engine "$engine")
      [ "$INPUT_SKIP_OUTPUTS" != true ] || args+=(-skip-outputs)
      add_actor
      # base_for fetches the branch, or nothing is landed. It is given the
      # branch as it was read here, by the whole name of its ref: it takes
      # the name of the branch out of that again, finds it well formed as
      # this part did, and passes the same ref on. So what was checked above
      # is what is fetched and what tfbraid records.
      base_for "refs/remotes/origin/$land_branch" must
      # A landing that tfbraid cannot check is refused, and not done with a
      # note: nobody reads the note before the reservation is gone. What the
      # clone can lack for a rollback of a merged change is the commit that
      # the rollback applied, which is on a branch only where it was pushed.
      # Nothing else of land: not -unfinished, not -unmerged, and not -pr.
      args+=(-checked -base "$base_arg" "$land_tx")
      given_base=$base_arg
    else
      land_by_pr
    fi
    ;;
  status | export)
    # Without a coordinator, tfbraid takes it from the backend of the root module.
    args+=(-dir "$dir")
    ;;
  reconcile)
    # The commit that is compared is HEAD, unless base names another: run it
    # in a checkout of the base branch.
    args+=(-dir "$dir")
    if [ -n "$INPUT_BASE" ]; then
      base_for "$INPUT_BASE"
      args+=(-base "$base_arg")
      given_base=$base_arg
    fi
    [ -z "$engine" ] || args+=(-engine "$engine")
    add_inputs
    if [ "${INPUT_APPLY_BASE:-false}" = true ]; then
      # Applying the base branch changes resources. It needs the approval of
      # an apply; without one, tfbraid plans the repair and gives its digest.
      args+=(-apply)
      add_actor
      add_approval
    elif [ -n "$INPUT_DIGEST" ] || [ "$INPUT_AUTO_APPROVE" = true ]; then
      fail "for reconcile, digest and auto-approve approve what apply-base does: set apply-base to \"true\" with them"
    fi
    ;;
  recover | rollback)
    # For one transaction, in a run that was started by hand or through the
    # API (workflow_dispatch) and no other: a run that an event or a schedule
    # starts has nobody who looked at what the transaction left, or who asked
    # for it to be undone. Who may start such a run is not the gate: the
    # reviewers of the environment of the job are. A recover as a step behind
    # an apply, in the run of another event, is refused with it, which was
    # decided: docs/DESIGN.md, 13.11. The command is one of the two words here.
    [ "${GITHUB_EVENT_NAME:-}" = workflow_dispatch ] ||
      fail "$cmd is for a run started by hand or through the API: the workflow runs on workflow_dispatch and takes the ID of the transaction as its input. A $cmd as a step in the run of another event is refused"
    # The form that tfbraid asks of an ID (registry.ValidID): letters and
    # digits, 40 at most. So it is one argument that is no option, and it is
    # printed nowhere by this script.
    tx=${INPUT_TX:-}
    to="to recover"
    [ "$cmd" != rollback ] || to="to roll back"
    matches "$tx" '^[0-9A-Za-z]{1,40}$' ||
      fail "set tx: the ID of the transaction $to, as tfbraid status shows it. It has letters and digits only, 40 at most"
    if [ "$cmd" = rollback ]; then
      # The approval of a rollback from the action is the digest of its plan,
      # and nothing else: without one, tfbraid plans the rollback, applies
      # nothing, and gives the digest. So there is no word here that applies
      # whatever the plan is, and what looks like one is refused and not
      # passed over: whoever set it expects an apply. A digest has the form
      # of one, and what it was given is printed nowhere.
      [ "${INPUT_AUTO_APPROVE:-false}" != true ] ||
        fail "a rollback from the action is approved by the digest of its plan only, and nothing was run: take auto-approve out of the step. A run without digest plans the rollback and gives the digest as its output"
      [ -z "${INPUT_DIGEST:-}" ] || matches "$INPUT_DIGEST" '^sha256:[0-9a-f]{64}$' ||
        fail "digest is not the digest of a plan, which is sha256: and 64 digits, and nothing was run: give the output digest of the run that planned the rollback"
    fi
    # Recover makes a checkout of the commit that was applied, merged into
    # the commit that it was planned on, and a rollback takes the difference
    # of the two out of the base branch.
    if [ "$(git_in_dir rev-parse --is-shallow-repository)" = true ]; then
      fail "the checkout is shallow, so the commits of the transaction are missing: set fetch-depth: 0 on actions/checkout"
    fi
    args+=(-dir "$dir")
    [ -z "$engine" ] || args+=(-engine "$engine")
    # A rollback plans, so it takes the files that git does not track, as an
    # apply does. Recover takes those that the transaction recorded.
    [ "$cmd" != rollback ] || add_inputs
    add_actor
    # The settings and the backend are those of HEAD, unless base names the
    # base branch. Recover then also checks that the work tree has the
    # backend of that commit, which finds a checkout from before the state
    # was moved, so the commit has to be the branch as it is now. For a
    # rollback it is the commit that is applied without the change.
    if [ -n "$INPUT_BASE" ]; then
      base_for "$INPUT_BASE" must
      args+=(-base "$base_arg")
      given_base=$base_arg
    fi
    if [ "$cmd" = rollback ]; then
      [ -z "${INPUT_DIGEST:-}" ] || args+=(-digest "$INPUT_DIGEST")
      [ -z "${INPUT_WAIT:-}" ] || args+=(-wait "$INPUT_WAIT")
    fi
    # Nothing else of recover has an input: not -release, which ends a
    # transaction without looking, not -forget-base, and not -state, whose
    # file is on the machine of the apply. Nor of rollback: not what applies
    # without an approval, not -accept-loss, which is the word of a person at
    # a machine about what an undo loses, and no place for a state on a runner
    # that is gone with its job. The commits of the transaction have to be in
    # the clone, and tfbraid says so where they are not.
    args+=("$tx")
    ;;
esac
# Before tfbraid is started, and after everything that this script refuses.
settings_base
# An export is no report: it has options and a format of its own.
if [ "$cmd" = export ]; then args+=(-format json); fi

report="$RUNNER_TEMP/tfbraid-$cmd-report.json"
markdown="$RUNNER_TEMP/tfbraid-$cmd-comment.md"

# What tfbraid and the engine print can contain text from the pull request.
# Until the token is printed, the runner takes none of it for a workflow command.
token=$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')
echo "::stop-commands::$token"
code=0
if [ "$cmd" = export ]; then
  rm -f "$markdown" # of an earlier use in this job
  "$TFBRAID_BIN" "$cmd" "${args[@]}" >"$report" || code=$?
elif [ "$cmd" = recover ] || [ "$cmd" = rollback ]; then
  # A recover and a rollback run configuration that nobody approved by a
  # digest before it ran: that of the base branch, and for a transaction that
  # was applied and not merged that of its change. What it starts has no use
  # for the files that the runner reads back from a step, so tfbraid, and with
  # it the engine, the providers, and the external programs, is started
  # without their names. The outputs and the summary are written below, by
  # this script. It is no boundary: such code runs as the user of the job,
  # can read what this shell was started with (on Linux, /proc/<pid>/environ),
  # and reaches the files of the runner by their paths.
  (
    unset GITHUB_OUTPUT GITHUB_STEP_SUMMARY GITHUB_ENV GITHUB_PATH GITHUB_STATE
    exec "$TFBRAID_BIN" "$cmd" "${args[@]}" -json -markdown "$markdown"
  ) >"$report" || code=$?
else
  "$TFBRAID_BIN" "$cmd" "${args[@]}" -json -markdown "$markdown" >"$report" || code=$?
fi
echo "::$token::"

# What tfbraid wrote is read once, here, and the outputs, the summary, and the
# comment are made of this one reading. A plan runs code of the pull request,
# and a process that such code left behind can rewrite the two files: read
# again and again, they could give a digest of one content and a commit of
# another. This narrows the time in which a rewrite counts to the moment
# between tfbraid's end and these lines. It does not close it: what a job
# reports about a pull request whose code it ran is no proof (docs/usage/github-actions.md).
report_json=$(cat "$report" 2>/dev/null) || report_json=""
comment_text=""
if [ "$cmd" != export ] && [ -s "$markdown" ]; then comment_text=$(cat "$markdown"); fi

if [ "$cmd" != export ]; then
  result=$(jq -r '.result // "error"' <<<"$report_json" 2>/dev/null || echo error)
elif [ "$code" = 0 ] && comment_text=$(jq -r '
  def percent: if . == null then "none" else "\(. * 1000 | round / 10)%" end;
  def row($name): "| \($name) | \(.rate | percent) | \(.numerator)/\(.denominator) |";
  "### tfbraid: the last \(.window.seconds / 8640 | round / 10) days\n",
  "| Metric | Rate | Count |", "|---|---|---|",
  (.rates.block | row("Block rate: applies that waited or were refused for another transaction")),
  (.rates.conflict | row("Conflict rate: applies whose plan was invalidated after it was made")),
  (.rates.drift_repair | row("Drift repair rate: landed transactions that a difference was put down to")),
  (.kinds.change.not_reconciled | select(. > 0) | "\nReconcile has not looked at \(.) of the landed transactions yet.")
' <<<"$report_json"); then
  # The numbers are not judged, so an export that worked is ok.
  result=ok
  printf '%s\n' "$comment_text" >"$markdown"
else
  result=error
  comment_text=""
  [ "$code" != 0 ] || code=1
fi
digest=$(jq -r '.transaction.plan_digest // ""' <<<"$report_json" 2>/dev/null || true)
transaction=$(jq -r '.transaction.id // ""' <<<"$report_json" 2>/dev/null || true)
# The commit that a plan or an apply was made of: with the digest, it is what
# an approval names.
commit=""
if [ "$cmd" = plan ] || [ "$cmd" = apply ]; then
  commit=$(jq -r '.head_sha // ""' <<<"$report_json" 2>/dev/null || true)
fi
# The commit that a rollback applied where the base branch has the change:
# the base branch without it, which is in the clone of this job and on no
# branch. A later step can push it by this output.
revert_commit=""
if [ "$cmd" = rollback ]; then
  revert_commit=$(jq -r '.rollback.revert_commit // ""' <<<"$report_json" 2>/dev/null || true)
fi
# Only values of the expected form become outputs.
matches "$result" '^[a-z_]+$' || result=error
matches "$digest" '^sha256:[0-9a-f]{64}$' || digest=""
matches "$transaction" '^[0-9A-Za-z]+$' || transaction=""
matches "$commit" '^([0-9a-f]{40}|[0-9a-f]{64})$' || commit=""
matches "$revert_commit" '^([0-9a-f]{40}|[0-9a-f]{64})$' || revert_commit=""
{
  echo "result=$result"
  echo "exit-code=$code"
  echo "digest=$digest"
  echo "commit=$commit"
  [ "$cmd" != rollback ] || echo "revert-commit=$revert_commit"
  echo "transaction=$transaction"
  echo "report=$report"
  echo "comment-file=$markdown"
} >>"$GITHUB_OUTPUT"

# How it ended, in one line of the log: the rest of what is said goes to the
# summary, which nobody can read through the API. Here the runner takes a line
# for a command again, and the code of a change can have written the report. So
# only words of these lists, an ID of the form of one, and numbers are printed.
said="tfbraid $cmd: ended with exit code $code, result"
case $result in
  ok | blocked | needs_attention | unsupported | error) said="$said $result" ;;
  *) said="$said not known" ;;
esac
status=$(jq -r '.transaction.status // ""' <<<"$report_json" 2>/dev/null) || status=""
if matches "$transaction" '^[0-9A-HJKMNP-TV-Z]{26}$'; then
  case $status in
    PLANNED | WAITING | RESERVED | APPLYING | APPLIED | COMMITTED | PARTIAL | QUARANTINED | LANDED | ABORTED)
      said="$said, transaction $transaction $status" ;;
    *) said="$said, transaction $transaction" ;;
  esac
fi
# What a recover found, and what a rollback says of its plan or of what it
# did: the codes of the findings, which are words of tfbraid. The landing of
# one transaction has them, too. NOT_MERGED beside a landing that was refused
# (exit code 3, result blocked) is for a base branch that lacks the commit,
# for a clone that cannot tell, and for a rollback whose change was merged
# since. Beside a landing that went through (exit code 0, result ok,
# transaction LANDED) it is the note of a rollback of a change that was not
# merged, for which the clone could not tell whether the base branch got that
# change since. The report says which.
if [ "$cmd" = recover ] || [ "$cmd" = rollback ] || [ -n "$land_tx" ]; then
  codes=$(jq -r '[.findings[]? | .code | strings] | unique | join(", ")' <<<"$report_json" 2>/dev/null) || codes=""
  if matches "$codes" '^[A-Z_]+(, [A-Z_]+)*$'; then said="$said, findings $codes"; fi
fi
if [ "$cmd" = reconcile ]; then
  for count in checked drifted repaired config_differences applied skipped; do
    number=$(jq -r --arg count "$count" '.reconciliation[$count] // "" | tostring' <<<"$report_json" 2>/dev/null) || number=""
    if matches "$number" '^[0-9]{1,12}$'; then said="$said, $count $number"; fi
  done
fi
echo "$said"

if [ -n "$comment_text" ]; then
  printf '%s\n' "$comment_text" >>"$GITHUB_STEP_SUMMARY"
  # These are about no pull request, or write no comment: their report is
  # the summary.
  if [ "$INPUT_COMMENT" = true ] && [ -n "${PR_NUMBER:-}" ] && [[ ! $cmd =~ ^(status|reconcile|export|recover|rollback)$ ]]; then
    if [ -z "$comment_token" ]; then
      # A job that is given no token posts nothing, which is the default.
      # Its comment is the file of the output comment-file, for a job that
      # may write to the pull request and runs no code of it: command comment.
      echo "tfbraid: no token, so no comment is written: the comment is in $markdown (output comment-file), for a job with command comment to post"
    else
      # One comment for each command and directory, replaced by every run,
      # as command comment writes it (post_comment of github.sh, which ends a
      # call that hangs and gives the token to gh alone). Its text goes to gh
      # as it was read above, not through a file. The comment decides nothing:
      # without it the step ends as tfbraid did, and the log says why there
      # is none.
      token=$comment_token
      # shellcheck source=action/github.sh
      . "$(dirname "${BASH_SOURCE[0]}")/github.sh"
      post_comment "$PR_NUMBER" "$cmd" "$dir" "$comment_author" new <<<"$comment_text" ||
        echo "tfbraid: warning: $not_posted. The report is in the summary of the job"
    fi
  fi
fi

# The action changes no setting of the machine, so it says which one is missing.
if [ "$code" = 1 ] && [ "${INPUT_ISOLATE:-false}" = true ] &&
  [[ $(jq -r '.error // ""' <<<"$report_json" 2>/dev/null) == *"this machine does not let tfbraid make the namespaces"* ]]; then
  echo "::error title=tfbraid::isolate: this machine does not allow what it needs, and nothing was planned. On Ubuntu 24.04 and later a step of the workflow before this one can allow it: sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0. The action does not do so by itself, because every program of the machine can then make user namespaces: docs/usage/isolation.md, \"Running the engine apart\""
fi

fail_on_blocked=$INPUT_FAIL_ON_BLOCKED
# A recover has no blocked result, and does not use the input
# (action/inputs.txt): whatever it ends with is the end of the step.
if [ "$cmd" = recover ]; then fail_on_blocked=true; fi
# A rollback that is given no digest was asked for a plan and its digest, and
# tfbraid answers with them as blocked: that is what the run was for, and no
# failure. Blocked without a digest is a rollback that tfbraid refuses, as
# for a later transaction that builds on this one, and with a digest the run
# is an apply. The plan that waits is told by all of what tfbraid says of it,
# and by nothing less: the exit code 3, which is asked below, the result
# blocked, a transaction that is PLANNED and has the digest, and one finding
# that blocks, which asks for the approval.
waits_for_approval=false
if [ "$cmd" = rollback ] && [ -z "${INPUT_DIGEST:-}" ] && [ -n "$digest" ] && [ "$result" = blocked ] && [ "$status" = PLANNED ]; then
  # Every finding that blocks counts, also one whose code is no text: the
  # codes are compared as the report has them.
  blocking=$(jq -c '[.findings[]? | select(.blocking == true) | .code] | unique' <<<"$report_json" 2>/dev/null) || blocking=""
  [ "$blocking" != '["PLAN_CHANGED"]' ] || waits_for_approval=true
fi
if [ -z "$fail_on_blocked" ]; then
  if [ "$cmd" = plan ] || [ "$waits_for_approval" = true ]; then fail_on_blocked=false; else fail_on_blocked=true; fi
fi
# Some blocked results are a mistake of the job or of its settings, which no
# waiting mends, and the step fails for them whatever the input says
# (DESIGN.md 13.11). A plan that was refused for settings of the repository, or
# for a base name that can stand for more than one commit, was not made. An
# apply with a digest whose head tfbraid does not take has neither a commit nor
# a transaction in its report, which every PLAN_CHANGED after planning has.
mistake=""
if [ "$code" = 3 ] && [ "$cmd" = plan ]; then
  codes=$(jq -rs '[.[] | .findings[]? | .code | select(. == "SETTINGS_IN_REPOSITORY" or . == "BASE_NOT_CLEAR")] | unique | join(", ")' <<<"$report_json" 2>/dev/null) || codes=""
  [ -z "$codes" ] || mistake="nothing was planned, blocked by $codes"
elif [ "$code" = 3 ] && [ "$cmd" = apply ]; then
  unnamed=$(jq -r '.transaction == null and (.head_sha // "") == "" and any(.findings[]?; .code == "PLAN_CHANGED")' <<<"$report_json" 2>/dev/null) || unnamed=""
  [ "$unnamed" != true ] || mistake="head is not the whole ID of the approved commit, so nothing was planned or applied (PLAN_CHANGED)"
fi
if [ -n "$mistake" ]; then
  echo "::error title=tfbraid::$mistake: the step fails whatever fail-on-blocked says. See the report, and docs/usage/troubleshooting.md"
elif [ "$code" = 3 ] && [ "$fail_on_blocked" != true ]; then
  if [ -n "$land_tx" ]; then
    echo "tfbraid: blocked: the base branch does not have the commit of the transaction, the clone of this job cannot tell whether it has, or its apply is not finished; see the report"
  elif [ "$cmd" = land ]; then
    echo "tfbraid: blocked: the change is not merged, or its apply is not finished; see the report"
  elif [ "$waits_for_approval" = true ]; then
    echo "tfbraid: the rollback is planned, and nothing is reserved or applied: it waits for its approval. The summary shows what it would write, and the output digest is what a run with the input digest applies"
  else
    # What blocks has a code, and only something of that form is printed: here
    # the runner takes a line for a command again.
    codes=$(jq -r '[.findings[]? | select(.blocking == true) | .code | strings] | unique | join(", ")' <<<"$report_json" 2>/dev/null) || codes=""
    if matches "$codes" '^[A-Z_]+(, [A-Z_]+)*$'; then
      echo "tfbraid: blocked by $codes; see the report, and docs/usage/troubleshooting.md, \"When something goes wrong\""
    else
      echo "tfbraid: blocked: another transaction is in the way, or the base branch is behind; see the report"
    fi
  fi
  exit 0
fi
exit "$code"
