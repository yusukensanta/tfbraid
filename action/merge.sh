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
# shellcheck source=action/shared.sh
. "$(dirname "${BASH_SOURCE[0]}")/shared.sh"

head=${INPUT_HEAD:-}
matches "$head" '^([0-9a-f]{40}|[0-9a-f]{64})$' ||
  fail "set head to the commit that was applied, with all 40 or 64 digits of its ID, from the job that posted the plan"
base=${INPUT_BASE:-}
[ -n "$base" ] || fail "set base to the name of the branch that pull requests are applied for, such as main"
# The branch by its bare name, such as main, or as plan, apply, and land name
# it, origin/main with or without remotes/ or refs/remotes/ before it.
base=$(branch_of_origin "$base")
[ -n "$base" ] || fail "set base to the name of the branch that pull requests are applied for, such as main"
number=${INPUT_PR:-}
[[ $number == "${GITHUB_REPOSITORY:?}#"* ]] && number=${number#"$GITHUB_REPOSITORY#"} && matches "$number" "$pull_number" ||
  fail "set pr to a pull request of this repository, as owner/repo#number"
method=${INPUT_MERGE_METHOD:-}
matches "$method" '^(merge|squash|rebase)$' ||
  fail "set merge-method to merge, squash, or rebase: the output merge-method of the comment that asked for the approval, so that the run does what the comment said"
[ -n "$token" ] || fail "command merge needs github-token: a token that may merge (permissions contents: write and pull-requests: write)"
author=${INPUT_COMMENT_AUTHOR:-github-actions[bot]}
matches "$author" '^[A-Za-z0-9][A-Za-z0-9_-]*(\[bot\])?$' ||
  fail "comment-author must be the login that the token writes comments as: github-actions[bot] for the token of the job, the name of a GitHub App with [bot], or a user"
matches "${GITHUB_REPOSITORY_ID:-}" '^[1-9][0-9]*$' || fail "GITHUB_REPOSITORY_ID is not the ID of a repository"
matches "${GITHUB_RUN_ATTEMPT:-}" '^[1-9][0-9]*$' || fail "GITHUB_RUN_ATTEMPT is not the number of an attempt"

pull="repos/$GITHUB_REPOSITORY/pulls/$number"
# In seconds: how long GitHub has to merge.
whole_merge=300
# ask and control_files.
# shellcheck source=action/github.sh
source "$(dirname "${BASH_SOURCE[0]}")/github.sh"

# post new|old: standard input as the comment of this command, one for each
# directory, as the other comments of the action. Only a comment that this
# token wrote is replaced (comment.sh). With old, nothing is written if there
# is none.
post() {
  local text key marker comments id
  text=$(cat)
  key=$(printf '%s' "${INPUT_WORKING_DIRECTORY:-.}" | sha256 | cut -c1-12) || key=""
  if [ -z "$key" ]; then
    echo "tfbraid: warning: could not write the comment: this machine has neither sha256sum nor shasum"
    return 0
  fi
  marker="<!-- tfbraid:merge:$key -->"
  comments="repos/$GITHUB_REPOSITORY/issues/$number/comments"
  id=$(ask "$comments?per_page=100" --paginate |
    jq -r --arg author "$author" --arg marker "$marker" '
      .[] | select(.user.login == $author and (.body | type == "string" and startswith($marker))) | .id' 2>/dev/null |
    tail -n 1) || id=""
  if matches "$id" '^[0-9]+$'; then
    printf '%s\n%s\n' "$marker" "$text" | ask -X PATCH "repos/$GITHUB_REPOSITORY/issues/comments/$id" -F "body=@-" --silent || id=failed
  elif [ "$1" = new ]; then
    printf '%s\n%s\n' "$marker" "$text" | ask -X POST "$comments" -F "body=@-" --silent || id=failed
  fi
  [ "$id" != failed ] || echo "tfbraid: warning: could not write the comment (permission pull-requests: write?)"
}

# What a refusal says first. That the change is applied is what the first
# attempt was told; a later one cannot know it.
if [ "$GITHUB_RUN_ATTEMPT" = 1 ]; then
  lead="the change of commit \`$head\` is applied, and this pull request is not merged yet"
  holds="Its transaction is COMMITTED and keeps its reservation: other changes that touch the same resources wait for it."
else
  lead="this pull request is not merged"
  holds="The change of commit \`$head\` was applied by the first attempt of this run. Whether it still is, this job cannot tell: \`tfbraid status\` lists its transaction if it is."
fi

# refuse WORD WHAT DO: the job fails, and the pull request says why. A run on
# workflow_run is not shown there otherwise. The words are this script's own.
refuse() {
  echo "::error title=tfbraid::$lead ($1): $2. $holds $3"
  {
    echo "merged=false"
    echo "refusal=$1"
  } >>"${GITHUB_OUTPUT:?}"
  local text
  text=$(printf '%s\n' "**tfbraid: $lead.** $holds" "" "Why (\`$1\`): $2." "" "What to do: $3")
  printf '%s\n' "$text" >>"${GITHUB_STEP_SUMMARY:?}"
  post new <<<"$text"
  exit 1
}

amended='See "A pull request that changed after its apply" in docs/usage/troubleshooting.md of tfbraid.'
by_hand="Merge it by hand. The landing follows on the push to the base branch, if the repository has the workflow for it; otherwise start one"

# look: the pull request as it is now, in one line whose first word is this
# script's: merged with the commit, open with the state that GitHub gives, or
# why it cannot be merged by this job, or was merged otherwise.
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
      elif (.base.repo.id | is($repo) | not) or .base.ref != $base then if .merged then "merged-base" else "base" end
      elif .head.sha != $head then if .merged then "merged-moved" else "moved" end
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
    merged-moved)
      lead="this pull request is merged, but not at the commit that was applied"
      refuse merged-moved "its last commit is not \`$head\`: something was pushed before the merge, and the base branch now has it without an apply" "Look with \`tfbraid status\` whether the transaction of this pull request is there. If it is, land it (\`tfbraid land\`, from the base branch; it says what to do if it does not find the change there). Then \`tfbraid reconcile\` shows what else the base branch has that is not applied, and \`tfbraid reconcile -apply\` applies it."
      ;;
    merged-base)
      lead="this pull request is merged, but not into the branch for which it was applied"
      refuse merged-base "it was pointed at another branch than \`$base\` before the merge, so \`$base\` does not have the change" "Look with \`tfbraid status\` whether the transaction of this pull request is there. If it is, bring the change into \`$base\` with another pull request and then land the transaction, or undo the change with \`tfbraid rollback\`."
      ;;
    fork) refuse fork "it is from another repository, or GitHub does not say from which" "A fork is not applied, so find out what was: \`tfbraid status\` lists it." ;;
    base) refuse base "it is not for the branch \`$base\` any more, for which it was applied" "Point it at that branch again and merge it by hand, or undo the change with \`tfbraid rollback\`." ;;
    moved) refuse moved "its last commit is not the one that was applied: something was pushed since" "The newer commit was not applied, so do not merge it as it is. $amended" ;;
    closed) refuse closed "it is closed" "Open it again and merge it by hand, or undo the change with \`tfbraid rollback\`." ;;
    draft) refuse draft "it is a draft" "Mark it as ready. $by_hand." ;;
    stack) refuse stack "it is part of a stack of pull requests, and a merge can take in others that were not applied" "$by_hand." ;;
  esac
}

# finish COMMIT: it is merged at the applied commit. A comment of an earlier
# refusal is brought up to date; otherwise the merge speaks for itself. If the
# merge was the request of somebody else and not as this job would have asked
# ($unlike), that is said in any case. Neither can fail the job: the landing
# has to follow.
unlike=""
finish() {
  local text="**tfbraid: this pull request is merged at the applied commit \`$head\`,** as commit \`$1\`."
  echo "tfbraid: pull request $number is merged at the applied commit $head, as commit $1"
  {
    echo "merged=true"
    echo "merge-commit=$1"
  } >>"${GITHUB_OUTPUT:?}"
  if [ -n "$unlike" ]; then
    text="$text It was merged by a request that somebody else had made before this job asked, and that request differed from the one of this job in: $unlike."
    echo "::warning title=tfbraid::the merge was the request of somebody else, which differed from the one of this job in: $unlike"
    printf '%s\n' "$text" >>"${GITHUB_STEP_SUMMARY:?}"
    post new <<<"$text" || true
  else
    post old <<<"$text" || true
  fi
  exit 0
}

# 1. The pull request as it is. Merged already is what this job is for: a
# person was faster, or an earlier attempt merged and ended before it said so.
now=$(look)
case $now in
  "merged "*) finish "${now#merged }" ;;
  "open "*) ;;
  unreadable) refuse unreadable "GitHub did not say what it is now, or said it in a form that is not known" "$by_hand." ;;
esac
stop "$now"

# 2. That the change is applied is the word of the first attempt. A run can be
# started again weeks later, when the transaction has been rolled back, and a
# merge would bring back what was undone. This job cannot ask the coordinator.
[ "$GITHUB_RUN_ATTEMPT" = 1 ] ||
  refuse again "this run was started again, and a second attempt only finds a merge that is there: the change can have been rolled back since the first" "Look with \`tfbraid status\` whether the transaction is COMMITTED. If it is, merge by hand, and the landing follows on the push."

# 3. Who approves an environment is asked about resources, and a plan shows no
# file that decides about later runs. A merge would put such a file into the
# base branch, with the rights of that branch, on an approval that did not name
# it. So a person merges it, who sees the files.
control=$(control_files "$pull" "$head")
case $control in
  none) ;;
  unreadable) refuse unreadable "GitHub did not give the whole list of the files that the applied commit changes, so this job cannot tell whether one of them decides about later runs" "Look at the files of the pull request, above all in \`.github/\` and \`.tfbraid/\`. $by_hand." ;;
  *) refuse control-files "it changes files that decide about later runs, which the approval of an apply is not asked about: $control" "Let somebody review those files. $by_hand." ;;
esac

# 4. A merge queue decides later and by itself, so it is left to a person. The
# rules of rulesets are listed here; that of an older branch protection may
# not be. A list that is full can be cut off, and is not taken for whole.
branch=$(jq -rn --arg base "$base" '$base | @uri')
rules=$(ask "repos/$GITHUB_REPOSITORY/rules/branches/$branch?per_page=100") || rules=""
queue=$(jq -rs '
  if length != 1 or (.[0] | type) != "array" or (.[0] | length) >= 100
    or any(.[0][]; type != "object" or (.type | type) != "string") then "unreadable"
  elif any(.[0][]; .type == "merge_queue") then "queue" else "none" end' <<<"$rules" 2>/dev/null) || queue=unreadable
by_queue="The landing follows on the push of the queue. If it merges several pull requests at once, land each: \`tfbraid land -pr\`."
case $queue in
  none) ;;
  queue) refuse queue "\`$base\` has a merge queue, which this job does not use" "Add it to the queue by hand. $by_queue" ;;
  *) refuse unreadable "GitHub did not say which rules \`$base\` has, or not all of them" "$by_hand." ;;
esac

# 5. The merge: of this commit, without the queue, and past no rule, also if
# the token is one that may pass them. GitHub carries it out by itself and
# compares the commit when it does. A request that was there already is waited
# for and not made again.
request=$(jq -cn --arg sha "$head" --arg method "$method" '{sha: $sha, merge_method: $method, merge_action: "direct_merge", bypass_rules: false}')
until=$((SECONDS + whole_merge))
answer=$(ask -X PUT "$pull/merge-async" --input - <<<"$request") || true
# In one word, how it stands: pending with the ID to ask with, merged,
# enqueued, failed, denied, declined, or lost, where nobody knows whether GitHub
# took it. An error has its HTTP status in the body, as text.
stands() {
  jq -rs '
    if length != 1 or (.[0] | type) != "object" then "lost" else
      .[0] |
      if .status == "pending" then
        if (.details.uuid | type) == "string" and (.details.uuid | test("\\A[0-9A-Fa-f-]{8,64}\\z")) then "pending " + .details.uuid else "lost" end
      elif .status == "merged" or .status == "enqueued" or .status == "failed" then .status
      elif (.status | tostring | startswith("5")) then "lost"
      elif (.status | tostring | IN("401", "403", "404")) then "denied"
      else "declined" end
    end' <<<"$1" 2>/dev/null || echo lost
}
how=$(stands "$answer")
if [[ $how == "pending "* ]]; then
  uuid=${how#pending }
  how=lost
  # The answer describes the request that is pending. It is another one than
  # this job made if somebody else was faster, and then it may go past a rule or
  # use another method. The names are this script's; what differs is not shown.
  unlike=$(jq -r --argjson ours "$request" '
    .details | [
      (select(.expected_head_sha != $ours.sha) | "the commit"),
      (select(.merge_method != $ours.merge_method) | "the method of merging"),
      (select(.merge_action != $ours.merge_action) | "the direct merge, without a queue"),
      (select(has("bypass_rules") and .bypass_rules != false) | "that no rule is bypassed")
    ] | join(", ")' <<<"$answer" 2>/dev/null) || unlike="something that cannot be read"
  for ((i = 0; i < whole_merge / 5 && SECONDS < until; i++)); do
    sleep 5
    answer=$(ask "$pull/merge-async/$uuid") || continue
    case $(stands "$answer") in
      merged) how=merged; break ;;
      enqueued) how=enqueued; break ;;
      failed) how=failed; break ;;
    esac
  done
fi

# 6. Only the pull request itself decides whether it is merged. Where GitHub
# says that it did it, or does not say how it ended, that can take a moment.
until=$((SECONDS + 30))
for ((i = 0; i < 6 && (i == 0 || SECONDS < until); i++)); do
  now=$(look)
  case $now in
    "merged "*) finish "${now#merged }" ;;
    "open "*) [[ $how == merged || $how == lost ]] || break ;;
    unreadable) ;;
    *) break ;;
  esac
  sleep 5
done
stop "$now"
if [ "$now" = unreadable ] && [ "$how" != merged ]; then how=lost; fi
case $how in
  merged)
    lead="GitHub reported that it merged this pull request, and the pull request itself does not show it yet"
    refuse unfinished "it could not be seen as merged for half a minute after that" "Look at the pull request again in some minutes. If it is merged, run the failed job again: it finds the merge, and the landing follows. If it is not, merge by hand."
    ;;
  enqueued) refuse queue "it is in the merge queue of \`$base\` already, and the queue decides when it is merged" "Wait for the queue; there is nothing to add. $by_queue" ;;
  denied) refuse unavailable "GitHub does not let this token merge here (permission contents: write), or this server does not have the call that merges without passing a rule, as GitHub Enterprise Server" "$by_hand." ;;
  failed | declined) ;;
  *) refuse unfinished "GitHub has not said how the merge ended, and it can still happen" "Look at the pull request again in some minutes. If it is merged then, run the failed job again: it finds the merge, and the landing follows. If not, merge by hand." ;;
esac
# The word for why comes from the state of the pull request. It decides nothing.
renew="or bring the branch up to date, which makes a new commit that needs its own apply. $amended"
case ${now#open } in
  behind) refuse behind "the rules of \`$base\` ask for a branch that is up to date, and the base branch has moved on" "Let someone who may do so merge the applied commit, $renew" ;;
  dirty) refuse conflict "its text conflicts with what \`$base\` has by now" "Resolve the conflict, which makes a new commit that needs its own apply. $amended" ;;
  *)
    if [ "$how" = declined ]; then
      refuse declined "GitHub did not accept the request, for example because the repository does not allow the method \`$method\`, or because there were too many requests" "$by_hand."
    fi
    refuse rules "GitHub refused the merge. A rule of \`$base\` is not met, such as a check that is not done or a review that is missing, or the repository does not allow the method \`$method\`" "See what the page of the pull request asks for. $by_hand."
    ;;
esac
