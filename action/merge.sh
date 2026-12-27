#!/usr/bin/env bash
# Merges a pull request whose change was applied, for the GitHub Action
# (action.yml, command: merge). It is for a job of its own, after the one that
# applied: a job that checks nothing out, runs no code of the pull request, and
# has no credentials but the token that merges. All input comes from the
# environment. Needs jq and gh, as GitHub's runners have.
# docs/adr/0010-merge-in-a-job-of-its-own.md has the reasons.
#
# It merges the commit that it is given, by the rules of the branch, or not at
# all. Whatever is missing, has another form, or cannot be had is a refusal,
# with exit code 1. A refusal changes nothing about what was applied: the
# transaction is COMMITTED and keeps its reservation. What GitHub answers is
# compared as data, and none of it is printed or posted.
set -euo pipefail

fail() {
  echo "::error title=tfbraid::$1"
  exit 1
}

token=${INPUT_GITHUB_TOKEN:-}
unset INPUT_GITHUB_TOKEN

# jq reads a file .jq of the home directory before each program, and what is
# defined there replaces what the program means by a name. A job before this
# one can have left such a file where a runner is kept. Below /dev/null there
# is none.
jq() { HOME=/dev/null command jq "$@"; }

head=${INPUT_HEAD:-}
[[ $head =~ ^([0-9a-f]{40}|[0-9a-f]{64})$ ]] ||
  fail "set head to the commit that was applied, with all 40 or 64 digits of its ID, from the job that posted the plan"
base=${INPUT_BASE:-}
[ -n "$base" ] || fail "set base to the name of the branch that pull requests are applied for, such as main"
[[ ${INPUT_PR:-} =~ ^"${GITHUB_REPOSITORY:?}"#([1-9][0-9]{0,17})$ ]] || fail "set pr to a pull request of this repository, as owner/repo#number"
number=${BASH_REMATCH[1]}
method=${INPUT_MERGE_METHOD:-}
[[ $method =~ ^(merge|squash|rebase)$ ]] ||
  fail "set merge-method to merge, squash, or rebase: the output merge-method of the comment that asked for the approval, so that the run does what the comment said"
[ -n "$token" ] || fail "command merge needs github-token: a token that may merge (permissions contents: write and pull-requests: write)"
author=${INPUT_COMMENT_AUTHOR:-github-actions[bot]}
[[ $author =~ ^[A-Za-z0-9][A-Za-z0-9_-]*(\[bot\])?$ ]] ||
  fail "comment-author must be the login that the token writes comments as: github-actions[bot] for the token of the job, the name of a GitHub App with [bot], or a user"
[[ ${GITHUB_REPOSITORY_ID:-} =~ ^[1-9][0-9]*$ ]] || fail "GITHUB_REPOSITORY_ID is not the ID of a repository"
[[ ${GITHUB_RUN_ATTEMPT:-} =~ ^[1-9][0-9]*$ ]] || fail "GITHUB_RUN_ATTEMPT is not the number of an attempt"

pull="repos/$GITHUB_REPOSITORY/pulls/$number"
# What GitHub says instead of an answer is not shown: it is text from outside.
ask() { GH_TOKEN=$token gh api "$@" 2>/dev/null; }

# refuse WORD WHAT DO: the job fails, and the pull request says why. A run on
# workflow_run is not shown there otherwise. The words are this script's own.
refuse() {
  local word=$1 what=$2 todo=$3 key marker comments id
  echo "::error title=tfbraid::the pull request was not merged ($word): $what. The change is applied, and its transaction keeps its reservation. $todo"
  {
    echo "merged=false"
    echo "refusal=$word"
  } >>"${GITHUB_OUTPUT:?}"
  # One comment for each directory, as the other comments of the action.
  key=$(printf '%s' "${INPUT_WORKING_DIRECTORY:-.}" | sha256sum | cut -c1-12)
  marker="<!-- tfbraid:merge:$key -->"
  body() {
    printf '%s\n' "$marker" \
      "**tfbraid: the change of commit \`$head\` is applied, and this pull request is not merged yet.** Its transaction is COMMITTED and keeps its reservation: other changes that touch the same resources wait for it." \
      "" "Why it was not merged (\`$word\`): $what." "" "What to do: $todo"
  }
  body | tail -n +2 >>"${GITHUB_STEP_SUMMARY:?}"
  comments="repos/$GITHUB_REPOSITORY/issues/$number/comments"
  # Only a comment that this token wrote is replaced (comment.sh).
  id=$(ask "$comments?per_page=100" --paginate |
    jq -r --arg author "$author" --arg marker "$marker" '
      .[] | select(.user.login == $author and (.body | type == "string" and startswith($marker))) | .id' 2>/dev/null |
    tail -n 1) || id=""
  if [[ $id =~ ^[0-9]+$ ]]; then
    body | ask -X PATCH "repos/$GITHUB_REPOSITORY/issues/comments/$id" -F "body=@-" --silent || id=failed
  else
    body | ask -X POST "$comments" -F "body=@-" --silent || id=failed
  fi
  [ "$id" != failed ] || echo "tfbraid: warning: could not write the comment (permission pull-requests: write?)"
  exit 1
}

amended='See "A pull request that changed after its apply" in docs/usage.md of tfbraid.'
by_hand="Merge it by hand. The landing follows on the push to the base branch, if the repository has the workflow for it; otherwise start one"

# look: the pull request as it is now, in one line whose first word is this
# script's: merged with the commit, open with the state that GitHub gives, or
# why it cannot be merged by this job.
look() {
  local answer said
  answer=$(ask "$pull") || { echo unreadable; return 0; }
  said=$(jq -rs --arg number "$number" --arg head "$head" --arg base "$base" --arg repo "$GITHUB_REPOSITORY_ID" '
    # An ID counts as it is written, in digits: no fraction, no exponent.
    def is($other): type == "number" and (tostring | test("\\A[1-9][0-9]{0,15}\\z")) and tostring == $other;
    if length != 1 or (.[0] | type) != "object" then "unreadable" else
      .[0] |
      if (.number | is($number) | not) or (.merged | type) != "boolean" or (.draft | type) != "boolean"
        or (.head.sha | type) != "string" or (.base.ref | type) != "string" then "unreadable"
      elif (.head.repo.id | is($repo) | not) then "fork"
      elif (.base.repo.id | is($repo) | not) or .base.ref != $base then "base"
      elif .head.sha != $head then "moved"
      elif .merged then
        if (.merge_commit_sha | type) == "string" and (.merge_commit_sha | test("\\A([0-9a-f]{40}|[0-9a-f]{64})\\z")) then "merged " + .merge_commit_sha
        else "unreadable" end
      elif .state != "open" then "closed"
      elif .draft then "draft"
      elif .stack != null then "stack"
      elif (.mergeable_state | type) == "string" then "open " + .mergeable_state
      else "open unknown" end
    end' <<<"$answer" 2>/dev/null) || said=unreadable
  echo "$said"
}

# stop WORD: the refusal for what look found, if it is one.
stop() {
  case $1 in
    fork) refuse fork "it is from another repository, or GitHub does not say from which" "A fork is not applied, so find out what was: \`tfbraid status\` lists it." ;;
    base) refuse base "it is not for the branch \`$base\` any more, for which it was applied" "Point it at that branch again and merge it by hand, or undo the change with \`tfbraid rollback\`." ;;
    moved) refuse moved "its last commit is not the one that was applied: something was pushed since" "The newer commit was not applied, so do not merge it as it is. $amended" ;;
    closed) refuse closed "it is closed" "Open it again and merge it by hand, or undo the change with \`tfbraid rollback\`." ;;
    draft) refuse draft "it is a draft" "Mark it as ready. $by_hand." ;;
    stack) refuse stack "it is part of a stack of pull requests, and a merge can take in others that were not applied" "$by_hand." ;;
  esac
}

landed_on() {
  echo "tfbraid: pull request $number is merged at the applied commit $head, as commit $1"
  {
    echo "merged=true"
    echo "merge-commit=$1"
  } >>"${GITHUB_OUTPUT:?}"
  exit 0
}

# 1. The pull request as it is. Merged already is what this job is for: a
# person was faster, or an earlier attempt merged and ended before it said so.
now=$(look)
case $now in
  "merged "*) landed_on "${now#merged }" ;;
  "open "*) ;;
  unreadable) refuse unreadable "GitHub did not say what it is now, or said it in a form that is not known" "$by_hand." ;;
esac
stop "$now"

# 2. That the change is applied is the word of the first attempt. A run can be
# started again weeks later, when the transaction has been rolled back, and a
# merge would bring back what was undone. This job cannot ask the coordinator.
[ "$GITHUB_RUN_ATTEMPT" = 1 ] ||
  refuse again "this run was started again, and a second attempt only finds a merge that is there. The change can have been rolled back since the first" "Look with \`tfbraid status\` whether the transaction is still COMMITTED. If it is, merge by hand, and the landing follows on the push."

# 3. A merge queue decides later and by itself, so it is left to a person. The
# rules of rulesets are listed here; that of an older branch protection may
# not be. A list that is full can be cut off, and is not taken for whole.
branch=$(jq -rn --arg base "$base" '$base | @uri')
rules=$(ask "repos/$GITHUB_REPOSITORY/rules/branches/$branch?per_page=100") || rules=""
queue=$(jq -rs '
  if length != 1 or (.[0] | type) != "array" or (.[0] | length) >= 100
    or any(.[0][]; type != "object" or (.type | type) != "string") then "unreadable"
  elif any(.[0][]; .type == "merge_queue") then "queue" else "none" end' <<<"$rules" 2>/dev/null) || queue=unreadable
in_queue() { refuse queue "\`$base\` has a merge queue, which this job does not use" "Add it to the queue by hand. The landing follows when the queue has merged it. If the queue merges several at once, land each: \`tfbraid land -pr\`."; }
case $queue in
  none) ;;
  queue) in_queue ;;
  *) refuse unreadable "GitHub did not say which rules \`$base\` has, or not all of them" "$by_hand." ;;
esac

# 4. The merge: of this commit, without the queue, and past no rule, also if
# the token is one that may pass them. GitHub carries it out by itself and
# compares the commit when it does. A request that was there already is waited
# for and not made again.
answer=$(jq -cn --arg sha "$head" --arg method "$method" '{sha: $sha, merge_method: $method, merge_action: "direct_merge", bypass_rules: false}' |
  ask -X PUT "$pull/merge-async" --input -) || true
# In one word, how it stands: pending with the ID to ask with, merged,
# enqueued, failed, refused, or lost, where nobody knows whether GitHub took it.
stands() {
  jq -rs '
    if length != 1 or (.[0] | type) != "object" then "lost" else
      .[0] |
      if .status == "pending" then
        if (.details.uuid | type) == "string" and (.details.uuid | test("\\A[0-9A-Fa-f-]{8,64}\\z")) then "pending " + .details.uuid else "lost" end
      elif .status == "merged" or .status == "enqueued" or .status == "failed" then .status
      elif (.status | tostring | startswith("5")) then "lost"
      else "refused" end
    end' <<<"$1" 2>/dev/null || echo lost
}
how=$(stands "$answer")
if [[ $how == "pending "* ]]; then
  uuid=${how#pending }
  how=lost
  for ((i = 0; i < 60; i++)); do
    sleep 5
    answer=$(ask "$pull/merge-async/$uuid") || continue
    case $(stands "$answer") in
      merged) how=merged; break ;;
      enqueued) how=enqueued; break ;;
      failed) how=failed; break ;;
    esac
  done
fi

# 5. Only the pull request itself decides whether it is merged. Where GitHub
# says that it did it, or does not say how it ended, that can take a moment.
for ((i = 0; i < 6; i++)); do
  now=$(look)
  case $now in
    "merged "*) landed_on "${now#merged }" ;;
    "open "*) [[ $how == merged || $how == lost ]] || break ;;
    unreadable) ;;
    *) break ;;
  esac
  sleep 5
done
stop "$now"
if [ "$now" = unreadable ]; then how=lost; fi
case $how in
  enqueued) in_queue ;;
  refused) refuse unavailable "GitHub did not take the request. Either the token may not merge (permission contents: write), or this server does not have the call that merges without passing a rule, as GitHub Enterprise Server" "$by_hand." ;;
  failed) ;;
  *) refuse unfinished "GitHub has not said how the merge ended, and it can still happen" "Look at the pull request again in some minutes. If it is merged then, run the failed job again: it finds the merge, and the landing follows. If not, merge by hand." ;;
esac
# The word for why comes from the state of the pull request. It decides nothing.
renew="or bring the branch up to date, which makes a new commit that needs its own apply. $amended"
case ${now#open } in
  behind) refuse behind "the rules of \`$base\` ask for a branch that is up to date, and the base branch has moved on" "Let someone who may do so merge the applied commit, $renew" ;;
  dirty) refuse conflict "its text conflicts with what \`$base\` has by now" "Resolve the conflict, which makes a new commit that needs its own apply. $amended" ;;
  *) refuse rules "GitHub refused the merge. A rule of \`$base\` is not met, such as a check that is not done or a review that is missing, or the repository does not allow the method \`$method\`, or the token may not change what the commit changes, such as a workflow file" "See what the page of the pull request asks for. $by_hand." ;;
esac
