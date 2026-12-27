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

base=${INPUT_BASE:-}
[ -n "$base" ] || fail "set base to the name of the branch that pull requests are applied for, such as main"
case ${INPUT_SELF_APPROVAL:-false} in
  true | false) self=${INPUT_SELF_APPROVAL:-false} ;;
  *) fail "self-approval must be \"true\" or \"false\"" ;;
esac
[ -n "$token" ] || fail "command approval needs github-token: a token that may read (permissions actions: read, contents: read, and pull-requests: read)"

# 1. Which approval this can be is said by the event. A second attempt could
# find the approval of the first one.
case ${GITHUB_EVENT_NAME:-} in
  workflow_run) again="run the plan again, which makes a new run to approve" ;;
  issue_comment) again="write a new comment" ;;
  *) fail "command approval works in a run on workflow_run only, or on issue_comment for an approval by a comment: there the workflow file is the one of the default branch, and GitHub names what the run answers" ;;
esac
[ "${GITHUB_RUN_ATTEMPT:-}" = 1 ] ||
  fail "this run is started again, and an approval counts for one attempt: $again"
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

nobody="is counted to github-actions[bot], the token of a job, and nobody can tell which person is behind it: who approves could be the same one. Where one person works alone, the input self-approval: \"true\" allows it"

# ask PATH...: what GitHub answers, in the file $answer, byte for byte. What it
# says instead of an answer is not shown: it is text from outside.
answer=$(mktemp "${RUNNER_TEMP:?}/tfbraid-approval.XXXXXX")
ask() { GH_TOKEN=$token gh api "$@" >"$answer" 2>/dev/null; }

# What follows sets head, the commit; number, the pull request; starters, the
# IDs of who started its plan; and said, "ok" with who approved, as ID:login.
# A comment has a digest as well.
digest=""
if [ "$GITHUB_EVENT_NAME" = issue_comment ]; then
  # shellcheck source=action/approval-comment.sh
  . "$(dirname "${BASH_SOURCE[0]}")/approval-comment.sh"
else
  . "$(dirname "${BASH_SOURCE[0]}")/approval-review.sh"
fi

# 3. and 4. The pull request, asked late, since its head can move: it is open,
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
    else "ok \(.user.id) \(.head.ref | if type == "string" then @uri else "" end)" end
  end
' "$answer" 2>/dev/null) || now=unreadable
case $now in
  # The name of the branch is text from outside. It comes as it stands in a URL,
  # and is compared in that form.
  "ok "*) read -r _ author branch <<<"$now" ;;
  closed) fail "the pull request is not open any more: there is nothing to apply before a merge" ;;
  fork) fail "the pull request is from another repository, or GitHub does not say from which: a fork is not applied" ;;
  base) fail "the pull request is not for the branch that base names. Give base the bare name of the branch, such as main" ;;
  moved) fail "the approved commit $head is not the last one of the pull request any more: approve the plan of the last commit" ;;
  job) fail "the pull request $nobody. Otherwise close it, and let a person open one of the same branch" ;;
  who) fail "GitHub does not say who opened the pull request, so nobody can tell whether the approver is someone else" ;;
  *) fail "what GitHub says about the pull request cannot be read" ;;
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
  [ -n "$approver" ] || fail "the approver started the plan or opened the pull request: $alone"

  # 5. Everyone who pushed to that branch, whether or not the commit is still in
  # it. An entry is a push, a push by force, a merge into the branch, or its
  # creation or deletion, and has the commit before and after it, zeros for none.
  # A list that lacks a part must not pass for one in which the approver is not:
  # it has the approved commit, a creation of the branch, and for each commit
  # that something was pushed onto the entry that brought it. This does not need
  # the order of the list. Who only deleted the branch pushed nothing.
  [ -n "$branch" ] || fail "what GitHub says about the pull request cannot be read: it names no branch"
  most_pushes=1000
  most_answer=8388608 # bytes, several times what so many entries have
  pushed=""
  GH_TOKEN=$token gh api --paginate "repos/$GITHUB_REPOSITORY/activity?ref=refs%2Fheads%2F$branch&per_page=100" 2>/dev/null |
    head -c $((most_answer + 1)) >"$answer" || pushed=unknown
  [ "$(wc -c <"$answer")" -le "$most_answer" ] || pushed=long
  if [ -z "$pushed" ]; then
    pushed=$(jq -rs --arg head "$head" --arg ref "refs%2Fheads%2F$branch" --argjson most "$most_pushes" "$common"'
      def commit: type == "string" and test("\\A(?:[0-9a-f]{40}|[0-9a-f]{64})\\z");
      def nothing: test("\\A0+\\z");
      if length == 0 or any(.[]; type != "array") then "unreadable" else
        add |
        if length > $most then "long"
        elif length == 0 then "none"
        elif any(.[]; type != "object" or (.ref | @uri) != $ref or (.activity_type | type) != "string"
          or (.before | commit | not) or (.after | commit | not) or (.activity_type == "branch_deletion") != (.after | nothing)) then "unreadable"
        elif any(.[]; .actor | person | not) then "who"
        elif any(.[]; .after == $head) | not then "head"
        elif (any(.[]; .before | nothing) | not) or (map(.before | select(nothing | not)) - map(.after)) != [] then "part"
        else "ok " + (map(select(.activity_type != "branch_deletion") | .actor.id | tostring) | unique | join(" ")) end
      end
    ' "$answer" 2>/dev/null) || pushed=unreadable
  fi
  unsure="so nobody can tell whether the approver is one of them"
  case $pushed in
    "ok "*) approver=$(someone_else "$starters $author ${pushed#ok }") ;;
    unknown) fail "GitHub did not say who pushed to the branch of the pull request (permission contents: read?), $unsure" ;;
    long) fail "the branch of the pull request has more than $most_pushes pushes, also counting earlier branches of that name, and no more are read, $unsure. Open a pull request from a new branch" ;;
    none) fail "GitHub has no list of who pushed to the branch of the pull request, $unsure. If the push was just now, $again" ;;
    who) fail "GitHub does not say of every push to the branch of the pull request who made it, $unsure. Open a pull request from a new branch" ;;
    head) fail "the list of who pushed to the branch of the pull request does not have the approved commit $head, $unsure. If the push was just now, $again" ;;
    part) fail "the list of who pushed to the branch of the pull request lacks a part, $unsure. If this stays so, open a pull request from a new branch" ;;
    *) fail "what GitHub says about who pushed to the branch of the pull request cannot be read" ;;
  esac
  [ -n "$approver" ] || fail "the approver pushed to the branch of the pull request, and this counts also if the commit is not in it any more: $alone"
fi
# Nothing above leaves this empty. If something did, it would be no approval.
[ -n "$approver" ] || fail "nobody is left who approved"

echo "tfbraid: $approver approved commit $head for pull request $number"
{
  echo "approver=$approver"
  echo "commit=$head"
  [ -z "$digest" ] || echo "digest=$digest"
} >>"${GITHUB_OUTPUT:?}"
approved=yes
