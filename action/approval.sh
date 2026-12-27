#!/usr/bin/env bash
# Asks GitHub whether a person approved this run, for the GitHub Action
# (action.yml, command: approval). It is the first step of a job that names an
# environment with required reviewers and then applies what was planned. All
# input comes from the environment. Needs jq and gh, as GitHub's runners have.
#
# GitHub starts such a job only after an approval, if the environment has
# reviewers. An environment that nobody made is made by GitHub without any,
# and a plan of GitHub that has no required reviewers ignores them: then the
# job starts, and nobody was asked. So the job asks what was recorded, before
# it checks out anything or takes a cloud role.
#
# It fails closed. Every answer that is missing, has another form, or cannot
# be had is a refusal, with exit code 1. The outputs, which the next steps
# need, are written as the last thing, and whatever else ends the script ends
# it with 1 as well. What GitHub answers is compared as data, and none of it
# is printed but the login of the approver, after its form was checked.
set -euo pipefail

approved=no
answer=""
ended() {
  [ -z "$answer" ] || rm -f "$answer"
  if [ "$approved" != yes ]; then
    [ "$approved" = refused ] || echo "::error title=tfbraid::the approval could not be checked: the script ended before it had an answer. Nothing may be applied"
    exit 1
  fi
}
trap ended EXIT

fail() {
  echo "::error title=tfbraid::$1"
  approved=refused
  exit 1
}

token=${INPUT_GITHUB_TOKEN:-}
unset INPUT_GITHUB_TOKEN

# jq reads a file .jq of the home directory before each program, and what is
# defined there replaces what the program means by a name. A job before this
# one can have left such a file where a runner is kept. Below /dev/null there
# is none.
jq() { HOME=/dev/null command jq "$@"; }

environment=${INPUT_ENVIRONMENT:-}
[[ $environment =~ ^[A-Za-z0-9][A-Za-z0-9\ ._/-]{0,200}$ ]] ||
  fail "set environment to the name of the environment that this job names, whose reviewers approve"
head=${INPUT_HEAD:-}
[[ $head =~ ^([0-9a-f]{40}|[0-9a-f]{64})$ ]] ||
  fail "set head to the commit that was planned, with all 40 or 64 digits of its ID, from the job that posted the plan"
base=${INPUT_BASE:-}
[ -n "$base" ] || fail "set base to the name of the branch that pull requests are applied for, such as main"
[[ ${INPUT_PR:-} =~ ^"${GITHUB_REPOSITORY:?}"#([1-9][0-9]{0,17})$ ]] || fail "set pr to a pull request of this repository, as owner/repo#number"
number=${BASH_REMATCH[1]}
case ${INPUT_SELF_APPROVAL:-false} in
  true | false) self=${INPUT_SELF_APPROVAL:-false} ;;
  *) fail "self-approval must be \"true\" or \"false\"" ;;
esac
[ -n "$token" ] || fail "command approval needs github-token: a token that may read (permissions actions: read and pull-requests: read)"

# 1. This run was started by GitHub at the end of a plan, on workflow_run, so
# its file is the one of the default branch and the commit is from its event.
# A second attempt could find the approval of the first one.
[ "${GITHUB_EVENT_NAME:-}" = workflow_run ] ||
  fail "command approval works in a run on workflow_run only: there the workflow file is the one of the default branch, and GitHub names the plan that the run answers"
[ "${GITHUB_RUN_ATTEMPT:-}" = 1 ] ||
  fail "this run is started again, and an approval counts for one attempt: run the plan again, which makes a new run to approve"
[[ ${GITHUB_RUN_ID:-} =~ ^[1-9][0-9]*$ ]] || fail "GITHUB_RUN_ID is not the ID of a run"
[[ ${GITHUB_REPOSITORY_ID:-} =~ ^[1-9][0-9]*$ ]] || fail "GITHUB_REPOSITORY_ID is not the ID of a repository"

# The programs below answer with one line, whose first word is theirs.
# An ID is a number, and written as one is: digits, without a fraction or an
# exponent. In another form, one ID could pass for two. IDs are compared as
# that text.
common='
  def id: type == "number" and (tostring | test("\\A[1-9][0-9]{0,15}\\z"));
  def is($other): id and tostring == $other;
  def person: type == "object" and (.id | id) and (.login | type) == "string";
  def of_the_job: (.login | ascii_downcase) == "github-actions[bot]";
'

# The plan that this run answers: who pushed or opened, and who started that
# run again if someone did. The event has both as they were when it ended. It
# also lists the open pull requests with that commit or branch, and the one to
# apply has to be among them: the author of another one is another person. An
# empty list is a refusal. GitHub names no pull request of a fork, and none
# that was closed by then; and a workflow that takes the number from this list,
# as it should, never comes here without one.
plan=$(jq -r --arg head "$head" --arg number "$number" --arg repo "$GITHUB_REPOSITORY_ID" --arg self "$self" "$common"'
  .workflow_run as $run | .repository.id as $own |
  if ($run | type) != "object" or ($own | is($repo) | not) then "unreadable"
  elif $run.event != "pull_request" then "event"
  elif ($run.head_repository | type) != "object" or ($run.head_repository.id | is($repo) | not) then "fork"
  elif $run.head_sha != $head then "head"
  elif ($run.pull_requests | type) != "array" or any($run.pull_requests[]; type != "object" or (.number | id | not)) then "unreadable"
  elif any($run.pull_requests[]; .number | is($number)) | not then "number"
  elif ($run.actor | person | not) or ($run.triggering_actor | person | not) then "who"
  elif $self != "true" and any($run.actor, $run.triggering_actor; of_the_job) then "job"
  else "ok \($run.actor.id) \($run.triggering_actor.id)" end
' "${GITHUB_EVENT_PATH:?}" 2>/dev/null) || plan=unreadable
nobody="is counted to github-actions[bot], the token of a job, and nobody can tell which person is behind it: who approves could be the same one. Where one person works alone, the input self-approval: \"true\" allows it"
case $plan in
  "ok "*) read -r _ actor triggering <<<"$plan" ;;
  event) fail "the run that this one answers was not started by a pull request" ;;
  fork) fail "the plan is of a pull request from another repository, or GitHub does not say from which: a fork is not applied" ;;
  head) fail "the plan that this run answers is of another commit than head names" ;;
  number) fail "the plan that this run answers is not of the pull request that pr names, or GitHub names none for it" ;;
  job) fail "the start of the plan $nobody. Otherwise push to the pull request as a person, which makes a new plan" ;;
  who) fail "GitHub does not say who started the plan, so nobody can tell whether the approver is someone else" ;;
  *) fail "the event of this run cannot be read as the end of a plan of this repository" ;;
esac

# ask PATH...: what GitHub answers, in the file $answer, byte for byte. What it
# says instead of an answer is not shown: it is text from outside.
answer=$(mktemp "${RUNNER_TEMP:?}/tfbraid-approval.XXXXXX")
ask() { GH_TOKEN=$token gh api "$@" >"$answer" 2>/dev/null; }

# 2. The approvals of this run. The list has no times, so nobody can say which
# of two entries is the later one: one rejection for the environment refuses.
# Every page counts, and an entry of another form refuses, whatever it is of.
ask --paginate "repos/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID/approvals" ||
  fail "GitHub did not say who approved this run (permission actions: read?)"
said=$(jq -rs --arg environment "$environment" "$common"'
  if length == 0 or any(.[]; type != "array") then "unreadable" else
    add |
    if any(.[]; type != "object" or (.state | type) != "string" or (.environments | type) != "array"
      or any(.environments[]; type != "object" or (.name | type) != "string")) then "unreadable" else
      map(select(any(.environments[]; .name == $environment))) |
      if length == 0 then "none"
      elif any(.[]; .state == "rejected") then "rejected"
      elif any(.[]; .state == "skipped") then "skipped"
      elif any(.[]; .state != "approved") then "undecided"
      elif any(.[]; (.user | person | not) or .user.type != "User" 
        or (.user.login | test("\\A[A-Za-z0-9][A-Za-z0-9_-]{0,99}\\z") | not)) then "who"
      else "ok " + (map("\(.user.id):\(.user.login)") | join(" ")) end
    end
  end
' "$answer" 2>/dev/null) || said=unreadable
case $said in
  "ok "*) ;;
  none) fail "nobody approved this run: GitHub started the job, and has no approval of it for the environment \"$environment\". Either the environment has no required reviewers, or it was never made and GitHub made it without any rule, or its name is written in another way here. In a private repository, required reviewers need GitHub Enterprise. Set the reviewers and plan again. Where there can be none, start the apply by hand, as docs/usage.md of tfbraid says under Apply by hand: whoever may write to the repository can do that" ;;
  rejected) fail "this run was rejected for the environment \"$environment\"" ;;
  # GitHub records this where an administrator starts a waiting job. Its
  # documentation of the answer does not name the state; the trial showed it.
  skipped) fail "nobody approved this run: an administrator started the job and skipped the rules of the environment \"$environment\". That is no approval, and it counts against the run, whatever else was said: plan again, and let a reviewer approve the new run with Review deployments" ;;
  undecided) fail "GitHub has an answer for the environment \"$environment\" that is neither an approval nor a rejection. It counts against the run, whatever else was said: plan again, which makes a new run to approve" ;;
  who) fail "GitHub names no person as the approver: an app, or nobody. Only the approval of a user counts, and another entry counts against the run, whatever else was said: plan again, which makes a new run to approve" ;;
  *) fail "what GitHub says about the approvals of this run cannot be read" ;;
esac

# 3. and 4. The pull request, asked last, since its head can move: it is open,
# of this repository, for the branch that the workflow names, and its last
# commit is the approved one. Another base branch would bring a .tfbraid/ of
# its own. The branch is compared whole: "origin/main" is another name.
ask "repos/$GITHUB_REPOSITORY/pulls/$number" || fail "GitHub did not say what the pull request is now (permission pull-requests: read?)"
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
    else "ok \(.user.id)" end
  end
' "$answer" 2>/dev/null) || now=unreadable
case $now in
  "ok "*) author=${now#ok } ;;
  closed) fail "the pull request is not open any more: there is nothing to apply before a merge" ;;
  fork) fail "the pull request is from another repository, or GitHub does not say from which: a fork is not applied" ;;
  base) fail "the pull request is not for the branch that base names. Give base the bare name of the branch, such as main" ;;
  moved) fail "the approved commit $head is not the last one of the pull request any more: approve the plan of the last commit" ;;
  job) fail "the pull request $nobody. Otherwise close it, and let a person open one of the same branch" ;;
  who) fail "GitHub does not say who opened the pull request, so nobody can tell whether the approver is someone else" ;;
  *) fail "what GitHub says about the pull request cannot be read" ;;
esac

# Who approved is someone else than who started the plan and who opened the
# pull request, by their IDs: a login can be changed. One such approval is
# enough. This stops a mistake and the plain case. It does not hold back a
# reviewer who may push and wants to get round it: whoever else pushed a commit
# is not known here, nor who is behind another app.
approver=""
for entry in ${said#ok }; do
  who=${entry%%:*}
  if [ "$who" != "$actor" ] && [ "$who" != "$triggering" ] && [ "$who" != "$author" ]; then
    approver=${entry#*:}
    break
  fi
  if [ "$self" = true ] && [ -z "$approver" ]; then approver=${entry#*:}; fi
done
[ -n "$approver" ] ||
  fail "the approver started the plan or opened the pull request: someone else has to approve. Where one person works alone, the input self-approval: \"true\" allows it"

echo "tfbraid: $approver approved commit $head for pull request $number"
{
  echo "approver=$approver"
  echo "commit=$head"
} >>"${GITHUB_OUTPUT:?}"
approved=yes
