#!/usr/bin/env bash
# Asks GitHub whether a person approved this run, for the GitHub Action
# (action.yml, command: approval). It is the first step of a job that names an
# environment with required reviewers and then applies what was planned. All
# input comes from the environment. Needs jq and gh, as GitHub's runners have.
#
# In a run on issue_comment it asks for something else: whether the comment
# that started the run approves a plan (approval-comment.sh, ADR 0011). What it
# is asked about the pull request, and how it ends, is the same.
#
# GitHub starts such a job only after an approval, if the environment has
# reviewers. An environment that nobody made is made by GitHub without any,
# and a plan of GitHub that has no required reviewers ignores them: then the
# job starts, and nobody was asked. So the job asks what was recorded, before
# it checks out anything or takes a cloud role.
#
# It fails closed. Every answer that is missing, has another form, or cannot
# be had is a refusal, with exit code 1. The outputs of an approval, which the
# next steps need, are written as the last thing, and whatever else ends the
# script ends it with 1 as well, or with 143 or 130 where the runner ended it
# (TERM, INT): then, too, the output refusal is written and nothing is left,
# but where the process cannot tell whether it is the script (own, below).
# A step has the outputs of an approval and ends with 0, or it has the output
# refusal alone and ends with another code: once the script comes to write
# what it found, and while it ends, it is not stopped any more. Only a
# process that a signal ends before the lines below have set this up, or that
# KILL ends, leaves no output at all, and fails by the signal. What GitHub
# answers is compared as data, and none of it is printed but the login of the
# approver, after its form was checked.
#
# A refusal has one output, refusal: why, in one word of this script, for a
# workflow or an agent that decides what to do next. action.yml and
# docs/usage/github-actions.md list the words, and a test holds the three
# lists together. The word decides nothing here.
set -euo pipefail

approved=no
refusal=error
answer=""
ends_with=1
# Where the log of the step is: the standard output, until the script has it
# under a number of its own (below).
log=1
# own: whether this is the process of the script itself. A process that the
# script has just started, for gh, is for a moment a copy of the script, with
# what the script does when it is told to end; told to end in that moment, it
# must write nothing, and end no call of the script. bash says which process
# it is from version 4 on. An older one (macOS has 3.2) does not, and there a
# program that this process starts is asked for its parent. Where that cannot
# be had, it says so with the code 2, and who asks decides. Told to end by a
# signal, such a process writes nothing and ends by the code of the signal: a
# copy that wrote a refusal would put it beside the outputs of an approval
# that the script goes on to write, and a step that fails with no output is
# no approval. Where the script ends in any other way, it is taken for the
# script, and writes its refusal: a copy does not come there.
own() {
  local parent
  if [ -z "${BASHPID:-}" ]; then
    parent=$(exec sh -c 'echo "$PPID"' 2>/dev/null) || return 2
    case $parent in
      "" | *[![:digit:]]*) return 2 ;;
    esac
  fi
  # With the code said: a return without one, in what a trap runs, gives the
  # code from before the trap.
  if [ "${BASHPID:-$parent}" = "$$" ]; then return 0; else return 1; fi
}
# ended: how the script ends, whatever ends it. It is not stopped while it
# does this, and does it once.
ended() {
  trap '' TERM INT
  trap - EXIT
  own || [ "$?" = 2 ] || return 0
  [ -z "$answer" ] || rm -f "$answer" "$answer.pipe"
  if [ "$approved" != yes ]; then
    # Where the log cannot be written to, or the output, it is a refusal all
    # the same, and what the shell says about either is not shown.
    [ "$approved" = refused ] || { echo "::error title=tfbraid::the approval could not be checked: the script ended before it had an answer. Nothing may be applied" >&"$log"; } 2>/dev/null || true
    [ -z "${GITHUB_OUTPUT:-}" ] || { echo "refusal=$refusal" >>"$GITHUB_OUTPUT"; } 2>/dev/null || true
    exit "$ends_with"
  fi
}
trap ended EXIT

# stopped CODE: the runner told the script to end, as it does where a run is
# cancelled or its time is over. The call that the script waits for is ended
# as well, since gh is a process of its own and would go on. Then the script
# ends as every refusal does, with the output and without its files, and with
# the code of the signal, so that the runner sees what ended it. It calls
# ended itself: a signal can come when the script has just begun to end, and
# an exit from there would end it without the output.
stopped() {
  trap '' TERM INT
  # Without the end of the script: a process that cannot tell whether it is
  # the script would write the refusal there.
  own || { trap - EXIT; exit "$1"; }
  if declare -F end_call >/dev/null; then end_call; fi
  ends_with=$1
  ended
  exit "$1"
}
trap 'stopped 143' TERM
trap 'stopped 130' INT
# From here on the script ends with the output refusal whatever ends it but a
# signal that cannot be caught (KILL). Before this line it is a process that
# has only begun: a signal ends it as it ends any process, with no output, and
# the step fails by the signal.

# The log of the step, under a number of its own: the line of a script that
# is ended goes there, wherever the output of the command went that it was
# ended in. gh is started without it (call, github.sh). A script without a
# standard output ends here, as a refusal.
exec 9>&1
log=9

# refuse WORD WHY: the step fails with the error WHY, and the output refusal is
# WORD. The words are this script's own: input, event, again, runner, timeout,
# unavailable, unreadable, closed, fork, base, moved, who, job, self,
# pushes-long, pushes-incomplete, not-approved, rejected, skipped, undecided,
# form, app, approvers, not-listed, edited, no-plan, running, plan-report,
# plan-result, digest, method, and error, which is also what a script that ended
# without an answer leaves. Once it has begun, it is not stopped: the error
# and the word are of one refusal.
refuse() {
  trap '' TERM INT
  echo "::error title=tfbraid::$2"
  approved=refused
  refusal=$1
  exit 1
}

token=${INPUT_GITHUB_TOKEN:-}
unset INPUT_GITHUB_TOKEN

# jq reads a file .jq of the home directory before each program, and what is
# defined there replaces what the program means by a name. A job before this
# one can have left such a file where a runner is kept. Below /dev/null there
# is none.
jq() { HOME=/dev/null command jq "$@"; }
# shellcheck source=action/shared.sh
. "$(dirname "${BASH_SOURCE[0]}")/shared.sh"

base=${INPUT_BASE:-}
[ -n "$base" ] || refuse input "set base to the name of the branch that pull requests are applied for, such as main"
# The branch by its bare name, such as main, or as plan, apply, and land name
# it, origin/main with or without remotes/ or refs/remotes/ before it.
base=$(branch_of_origin "$base")
[ -n "$base" ] || refuse input "set base to the name of the branch that pull requests are applied for, such as main"
case ${INPUT_SELF_APPROVAL:-false} in
  true | false) self=${INPUT_SELF_APPROVAL:-false} ;;
  *) refuse input "self-approval must be \"true\" or \"false\"" ;;
esac
[ -n "$token" ] || refuse input "command approval needs github-token: a token that may read (permissions actions: read, contents: read, and pull-requests: read)"

# 1. Which approval this can be is said by the event. A second attempt could
# find the approval of the first one.
case ${GITHUB_EVENT_NAME:-} in
  workflow_run) again="run the plan again, which makes a new run to approve" ;;
  issue_comment) again="write a new comment" ;;
  *) refuse event "command approval works in a run on workflow_run only, or on issue_comment for an approval by a comment: there the workflow file is the one of the default branch, and GitHub names what the run answers" ;;
esac
[ "${GITHUB_RUN_ATTEMPT:-}" = 1 ] ||
  refuse again "this run is started again, and an approval counts for one attempt: $again"
matches "${GITHUB_RUN_ID:-}" '^[1-9][0-9]*$' || refuse runner "GITHUB_RUN_ID is not the ID of a run"
matches "${GITHUB_REPOSITORY_ID:-}" '^[1-9][0-9]*$' || refuse runner "GITHUB_REPOSITORY_ID is not the ID of a repository"

# What the programs below share, who pushed, and call, which asks GitHub and
# ends a call that hangs (github.sh).
# shellcheck source=action/approval-pushes.sh
. "$(dirname "${BASH_SOURCE[0]}")/approval-pushes.sh"

nobody="is counted to github-actions[bot], the token of a job, and nobody can tell which person is behind it: who approves could be the same one. Where one person works alone, the input self-approval: \"true\" allows it"

# late: GitHub did not answer in time, and the call was ended. Every question
# of this script is one that the approval depends on, so each such end is a
# refusal.
late() {
  refuse timeout "GitHub did not answer in time, and the question was ended. Nothing is approved without the answer: $again"
}

# fetch PATH...: what GitHub answers, in the file $answer, byte for byte. What
# it says instead of an answer is not shown: it is text from outside. A list
# that is asked for with all of its pages gets the time of one (limit).
answer=$(mktemp "${RUNNER_TEMP:?}/tfbraid-approval.XXXXXX")
fetch() {
  local code=0
  into=$answer call "$@" || code=$?
  [ "$code" != 124 ] || late
  return "$code"
}

# What follows sets head, the commit; number, the pull request; starters, the
# IDs of who started its plan; and said, "ok" with who approved, as ID:login.
# A comment has a digest as well, and can approve a merge with a method.
digest=""
approved_method=""
if [ "$GITHUB_EVENT_NAME" = issue_comment ]; then
  # shellcheck source=action/approval-comment.sh
  . "$(dirname "${BASH_SOURCE[0]}")/approval-comment.sh"
else
  . "$(dirname "${BASH_SOURCE[0]}")/approval-review.sh"
fi

# 3. and 4. The pull request, asked late, since its head can move: it is open,
# of this repository, for the branch that the workflow names, and its last
# commit is the approved one. Another base branch would bring a .tfbraid/ of
# its own. The branch is compared whole, by its bare name: a branch that is
# itself called "origin/main" is another one than main.
fetch "repos/$GITHUB_REPOSITORY/pulls/$number" || refuse unavailable "GitHub did not say what the pull request is now (permission pull-requests: read?)"
now=$(jq -rs --arg number "$number" --arg head "$head" --arg base "$base" --arg repo "$GITHUB_REPOSITORY_ID" --arg self "$self" "$common"'
  if length != 1 or (.[0] | type) != "object" then "unreadable" else
    .[0] |
    if (.number | is($number) | not) then "unreadable"
    elif .state != "open" then "closed"
    elif (.head.repo.id | is($repo) | not) then "fork"
    elif (.base.repo.id | is($repo) | not) or .base.ref != $base then "base"
    elif .head.sha != $head then "moved"
    elif (.user | person | not) then "who"
    elif $self != "true" and (.user | of_the_job) then "job"
    else "ok \(.user.id) \(.head.ref | if type == "string" then @uri else "" end)" end
  end
' "$answer" 2>/dev/null) || now=unreadable
case $now in
  # The name of the branch is text from outside. It comes as it stands in a URL,
  # and is compared in that form.
  "ok "*) read -r _ author branch <<<"$now" ;;
  closed) refuse closed "the pull request is not open any more: there is nothing to apply before a merge" ;;
  fork) refuse fork "the pull request is from another repository, or GitHub does not say from which: a fork is not applied" ;;
  base) refuse base "the pull request is not for the branch that base names. Give base the name of the branch, such as main, or origin/main, which is the same branch" ;;
  moved) refuse moved "the approved commit $head is not the last one of the pull request any more: approve the plan of the last commit" ;;
  job) refuse job "the pull request $nobody. Otherwise close it, and let a person open one of the same branch" ;;
  who) refuse who "GitHub does not say who opened the pull request, so nobody can tell whether the approver is someone else" ;;
  *) refuse unreadable "what GitHub says about the pull request cannot be read" ;;
esac

# Who approved is someone else than who started the plan, who opened the pull
# request, and who pushed to its branch, by their IDs: a login can be changed.
# One such approval is enough. This stops a mistake and the plain case. Who is
# behind an app that pushed is not known here, nor who pushed the same commits
# to another branch before.
#
# someone_else IDS: the first who approved and is none of them, or nothing.
someone_else() {
  local entry
  for entry in ${said#ok }; do
    if [[ " $1 " != *" ${entry%%:*} "* ]]; then
      echo "${entry#*:}"
      return 0
    fi
  done
}
alone="someone else has to approve. Where one person works alone, the input self-approval: \"true\" allows it"
approver=$(someone_else "$starters $author")
if [ "$self" = true ]; then
  [ -n "$approver" ] || approver=$(someone_else "")
else
  [ -n "$approver" ] || refuse self "the approver started the plan or opened the pull request: $alone"

  # 5. Everyone who pushed to that branch, whether or not the commit is still in
  # it. An entry is a push, a push by force, a merge into the branch, or its
  # creation or deletion, and has the commit before and after it, zeros for none.
  # A list that lacks a part must not pass for one in which the approver is not:
  # it has the approved commit, a creation of the branch, and for each commit
  # that something was pushed onto the entry that brought it. This does not need
  # the order of the list. Who only deleted the branch pushed nothing.
  [ -n "$branch" ] || refuse unreadable "what GitHub says about the pull request cannot be read: it names no branch"
  who_pushed "$branch" "$head"
  unsure="so nobody can tell whether the approver is one of them"
  case $pushed in
    "ok "*) approver=$(someone_else "$starters $author ${pushed#ok }") ;;
    late) late ;;
    fault) refuse runner "this machine does not say how long the answer of GitHub is, and an answer without an end is not read" ;;
    unknown) refuse unavailable "GitHub did not say who pushed to the branch of the pull request (permission contents: read?), $unsure" ;;
    long) refuse pushes-long "the branch of the pull request has more than $most_pushes pushes, also counting earlier branches of that name, and no more are read, $unsure. Open a pull request from a new branch" ;;
    none) refuse pushes-incomplete "GitHub has no list of who pushed to the branch of the pull request, $unsure. If the push was just now, $again" ;;
    who) refuse who "GitHub does not say of every push to the branch of the pull request who made it, $unsure. Open a pull request from a new branch" ;;
    head) refuse pushes-incomplete "the list of who pushed to the branch of the pull request does not have the approved commit $head, $unsure. If the push was just now, $again" ;;
    part) refuse pushes-incomplete "the list of who pushed to the branch of the pull request lacks a part, $unsure. If this stays so, open a pull request from a new branch" ;;
    *) refuse unreadable "what GitHub says about who pushed to the branch of the pull request cannot be read" ;;
  esac
  [ -n "$approver" ] || refuse self "the approver pushed to the branch of the pull request, and this counts also if the commit is not in it any more: $alone"
fi
# Nothing above leaves this empty. If something did, it would be no approval.
[ -n "$approver" ] || refuse error "nobody is left who approved"

# From here on the script is not stopped any more: a signal that came between
# the outputs of an approval and the end would leave them beside the output
# refusal, and a code that says no. The outputs are written at once, as one
# text, so that a step has all of them or none.
trap '' TERM INT
echo "tfbraid: $approver approved commit $head for pull request $number"
outputs="approver=$approver"$'\n'"commit=$head"$'\n'
[ -z "$digest" ] || outputs+="digest=$digest"$'\n'
# Only where a comment approved a merge as well: without this output, nothing
# says that anything but the apply is approved.
[ -z "$approved_method" ] || outputs+="merge-method=$approved_method"$'\n'
: "${GITHUB_OUTPUT:?}"
printf '%s' "$outputs" >>"$GITHUB_OUTPUT" || exit 1
approved=yes
