#!/usr/bin/env bash
# Merges a pull request whose change was applied, for the GitHub Action
# (action.yml, command: merge). It is for a job of its own, after the one that
# applied: a job that checks nothing out, runs no code of the pull request, and
# has no credentials but the token that merges. All input comes from the
# environment. Needs jq and gh, as GitHub's runners have.
# docs/adr/0010-merge-in-a-job-of-its-own.md has the reasons.
#
# The event of the run says which approval the apply had, and the script takes
# three: workflow_run and workflow_dispatch, where it was the review of an
# environment, and issue_comment. On any other it refuses, and asks nothing.
#
# In a run on issue_comment the apply was approved by the comment that started
# the run (ADR 0011), and the job asks whether that comment approves a merge
# as well, with the method of this job. It asks GitHub itself, by the script
# that checks the approval of the apply (approval.sh), and takes the word of
# no job before it.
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
# Which approval the apply had is said by the event, as for command approval,
# and the command takes the events that it is made for and no other. After a
# comment (issue_comment), the job is given the digest that was applied as
# well, and what the check of the comment needs. After the review of an
# environment, in a run that answers a plan (workflow_run) or that a person
# started (workflow_dispatch), those would be compared with nothing, so they
# are refused there. In a run on any other event nothing says which approval
# there was: it is refused below, before GitHub is asked anything.
digest=${INPUT_DIGEST:-}
case ${GITHUB_EVENT_NAME:-} in
  issue_comment)
    path=comment
    matches "$digest" '^sha256:[0-9a-f]{64}$' ||
      fail "set digest to the plan digest that was applied, sha256: and its 64 digits, from the job that posted the report of the apply: after an approval by a comment, only what that comment names is merged"
    ;;
  workflow_run | workflow_dispatch)
    path=review
    [ -z "$digest" ] && [ -z "${INPUT_PLAN_WORKFLOW:-}" ] && [ "${INPUT_SELF_APPROVAL:-false}" = false ] ||
      fail "digest, plan-workflow, and self-approval are for a merge after an approval by a comment, in a run on issue_comment: leave them out here, where nothing is compared with them"
    ;;
  *) path=none ;;
esac
matches "${GITHUB_REPOSITORY_ID:-}" '^[1-9][0-9]*$' || fail "GITHUB_REPOSITORY_ID is not the ID of a repository"
matches "${GITHUB_RUN_ATTEMPT:-}" '^[1-9][0-9]*$' || fail "GITHUB_RUN_ATTEMPT is not the number of an attempt"

pull="repos/$GITHUB_REPOSITORY/pulls/$number"
# In seconds: how long GitHub has to merge.
whole_merge=300
# ask, control_files, and post_comment.
# shellcheck source=action/github.sh
source "$(dirname "${BASH_SOURCE[0]}")/github.sh"

# post new|old: standard input as the comment of this command, one for each
# directory, as the other comments of the action (post_comment of github.sh).
# With old, nothing is written if there is none. A comment that is not written
# changes nothing about how the job ends.
post() {
  post_comment "$number" merge "${INPUT_WORKING_DIRECTORY:-.}" "$author" "$1" || echo "tfbraid: warning: $not_posted"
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
# With unasked, GitHub is asked nothing, so there is no comment: the log and
# the summary of the run say it.
unasked=false
refuse() {
  echo "::error title=tfbraid::$lead ($1): $2. $holds $3"
  {
    echo "merged=false"
    echo "refusal=$1"
  } >>"${GITHUB_OUTPUT:?}"
  local text
  text=$(printf '%s\n' "**tfbraid: $lead.** $holds" "" "Why (\`$1\`): $2." "" "What to do: $3")
  printf '%s\n' "$text" >>"${GITHUB_STEP_SUMMARY:?}"
  [ "$unasked" = true ] || post new <<<"$text"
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

# 0. The event of the run. It is none that the command takes: nothing is asked,
# and nothing is merged, whatever the pull request is.
if [ "$path" = none ]; then
  unasked=true
  refuse event "this run is on an event that command merge does not take. It merges in a run on \`workflow_run\` or \`workflow_dispatch\`, after the review of an environment, and in a run on \`issue_comment\`, after an approval by a comment: the event says which approval the apply had, and on another one nothing says it" "Let the workflow merge in one of these runs, as the examples in docs/usage/github-actions.md of tfbraid do. $by_hand."
fi

# stopped CODE: the runner told the script to end while the check of the
# approval runs (below). The check is a process of its own and would go on, so
# it is told to end, by its ID: it ends its call to GitHub and removes its
# files, as command approval does when it is stopped. It gets five seconds,
# and is ended then. The file for its answer is removed, the step has the
# outputs of a refusal, and the code is that of the signal. Nothing is merged:
# the script ends here. There is no comment, since that is a call to GitHub
# that the runner would not wait for. A process that the script had just
# started, before its ID was noted, is ended as well.
checking=""
found=""
# own: whether this is the process of the script itself, as in approval.sh,
# which has the reasons. bash says which process it is from version 4 on. An
# older one (macOS has 3.2) does not, and there a program that this process
# starts is asked for its parent. Where that cannot be had, the code is 2.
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
stopped() {
  trap '' TERM INT
  # A process that the script has just started is a copy of it for a moment.
  # Told to end in that moment, it ends, and says and removes nothing: the
  # script goes on, and a refusal of the copy would be beside what the script
  # writes. So does a process that cannot tell whether it is the script.
  own || exit "$1"
  local job until=$((SECONDS + 5))
  for job in $checking $(jobs -p); do
    kill "$job" 2>/dev/null || true
  done
  for job in $checking $(jobs -p); do
    while kill -0 "$job" 2>/dev/null && [ "$SECONDS" -lt "$until" ]; do pause; done
    kill -9 "$job" 2>/dev/null || true
    wait "$job" 2>/dev/null || true
  done
  [ -z "$found" ] || rm -f "$found" 2>/dev/null || true
  # The outputs first: where the log of the step is closed, the line for it
  # cannot be written, and the write can end the script. It is a refusal all
  # the same, and what the shell says about the log is not shown.
  { printf 'merged=false\nrefusal=error\n' >>"${GITHUB_OUTPUT:-/nonexistent/output}"; } 2>/dev/null || true
  { echo "::error title=tfbraid::$lead (error): this job was told to end while it asked GitHub whether the comment approves the merge, and it asked for no merge. $holds Look at the pull request: if it is to be merged, a person merges it."; } 2>/dev/null || true
  exit "$1"
}

# Every question of this script needs a place for its answer (ask of
# github.sh), and after a comment the check needs one as well. Without a
# directory that can be written to, the refusal is said here, and not as an
# answer of GitHub that is missing: none was asked for. The word is the one
# that each kind of run had for it.
if [ ! -d "${RUNNER_TEMP:-}" ] || [ ! -w "${RUNNER_TEMP:-}" ]; then
  [ "$path" != comment ] ||
    refuse approval "this job has no place for the answer of the check of the approval (RUNNER_TEMP)" "See that RUNNER_TEMP names a directory that the job can write to. If the pull request is to be merged all the same, a person merges it."
  refuse unreadable "this job has no place for what GitHub answers (RUNNER_TEMP), so it did not ask what the pull request is now" "See that RUNNER_TEMP names a directory that the job can write to. $by_hand."
fi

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

# 3. After an approval by a comment: that comment has to approve the merge as
# well, with the method of this job, and for the commit and the digest that
# were applied. The line that approves the apply alone never merges. This job
# asks by itself, with every question of command approval and its answers as
# they are now: what an earlier job found is not taken for it. The script of
# that command is run, and not read into this one: it ends in its own way, and
# its outputs go to a file of this step that nothing else writes. It is given
# the token as a step is, and no commit, digest, or approver to compare with:
# what it found is compared here.
if [ "$path" = comment ]; then
  # The comment is on one pull request, and the check asks about that one.
  [ "$(jq -r --arg number "$number" '.issue.number | type == "number" and tostring == $number' "${GITHUB_EVENT_PATH:-/nonexistent}" 2>/dev/null)" = true ] ||
    refuse approval "the comment that started this run is not on the pull request that pr names, or the event of this run cannot be read" "Give pr the pull request of the comment, as the example of the workflow does. If the pull request is to be merged all the same, a person merges it."
  # The check runs beside this script, which waits for it: so a signal of the
  # runner, where the run is cancelled or its time is over, is taken here at
  # once (stopped). Without it the script would end, the check would go on
  # until its call to GitHub ends, and the step would have no output. The
  # signal is taken before the file for the answer is made: one that comes when
  # there is a file and no check yet leaves no file either.
  code=0
  trap 'stopped 143' TERM
  trap 'stopped 130' INT
  # A refusal is not stopped as the check is: it has its own outputs.
  found=$(mktemp "${RUNNER_TEMP:-/nonexistent}/tfbraid-merge-approval.XXXXXX" 2>/dev/null) || {
    trap - TERM INT
    refuse approval "this job has no place for the answer of the check of the approval (RUNNER_TEMP)" "See that RUNNER_TEMP names a directory that the job can write to. If the pull request is to be merged all the same, a person merges it."
  }
  # check: the process that calls this becomes the check. It is for a process
  # of its own, as below, and never for the script itself.
  check() {
    unset INPUT_HEAD INPUT_DIGEST INPUT_ACTOR INPUT_PR INPUT_ENVIRONMENT
    export INPUT_GITHUB_TOKEN="$token" INPUT_MERGE_METHOD="$method" GITHUB_OUTPUT="$found"
    exec "${BASH:-bash}" "$(dirname "${BASH_SOURCE[0]}")/approval.sh"
  }
  # Started with nowhere to say anything, as every process that a script goes
  # on beside (call of github.sh has why), and the check itself then has the
  # errors of the step again, under the number 8.
  if { : >&2; } 2>/dev/null; then exec 8>&2; else exec 8>/dev/null; fi
  { check 2>&8 8>&- & } 2>/dev/null
  checking=$!
  exec 8>&-
  wait "$checking" 2>/dev/null || code=$?
  checking=""
  # A file that is gone or is no file has no answer, and what the shell says
  # about it is not shown. One that cannot be removed is no reason to end
  # without the outputs of a refusal: it is one, said below.
  said=()
  { while IFS= read -r line; do said+=("$line"); done <"$found"; } 2>/dev/null || true
  kept=false
  rm -f "$found" 2>/dev/null || kept=true
  found=""
  trap - TERM INT
  [ "$kept" = false ] ||
    refuse approval "this job could not remove the file that the check of the approval wrote its answer to (RUNNER_TEMP), and does not go on with what it cannot clear away" "See that RUNNER_TEMP names a directory that the job can write to. If the pull request is to be merged all the same, a person merges it."
  see="The error before this one in the log of the job says what the check found, and the table of command approval in docs/usage/github-actions.md of tfbraid has the word. If the pull request is to be merged all the same, a person merges it. The landing follows on the push to the base branch, if the repository has the workflow for it; otherwise start one"
  if [ "$code" != 0 ]; then
    word=""
    if [ "${#said[@]}" = 1 ] && matches "${said[0]}" '^refusal=([a-z][a-z-]{0,30})$'; then word=${BASH_REMATCH[1]}; fi
    [ "$word" != method ] ||
      refuse method "the comment that started this run approves a merge with another method than \`$method\`, which this job is set to use" "Merge it by hand, with the method that was approved. The landing follows on the push to the base branch, if the repository has the workflow for it; otherwise start one"
    refuse approval "the approval by the comment that started this run does not stand when this job asks GitHub about it again${word:+ (\`$word\` of command approval)}" "$see."
  fi
  # An approval has the approver, the commit, and the digest, in that order,
  # and after them the method, if the comment approves a merge. Anything else
  # is no answer.
  { [ "${#said[@]}" = 3 ] || [ "${#said[@]}" = 4 ]; } && matches "${said[0]}" '^approver=[A-Za-z0-9][A-Za-z0-9_-]{0,99}$' &&
    matches "${said[1]}" '^commit=([0-9a-f]{40}|[0-9a-f]{64})$' && matches "${said[2]}" '^digest=sha256:[0-9a-f]{64}$' &&
    { [ "${#said[@]}" = 3 ] || matches "${said[3]}" '^merge-method=(merge|squash|rebase)$'; } ||
    refuse approval "the check of the approval left no answer that can be read" "$see."
  [ "${said[1]}" = "commit=$head" ] ||
    refuse approval "the comment that started this run approves another commit than \`$head\`, which head names as the one that was applied" "$see."
  [ "${said[2]}" = "digest=$digest" ] ||
    refuse approval "the comment that started this run approves another plan digest than the one that digest names as applied" "$see."
  [ "${#said[@]}" = 4 ] ||
    refuse apply-only "the comment that started this run approves the apply alone, and no merge" "$by_hand."
  [ "${said[3]}" = "merge-method=$method" ] ||
    refuse method "the comment that started this run approves a merge with another method than \`$method\`, which this job is set to use" "Merge it by hand, with the method that was approved. The landing follows on the push to the base branch, if the repository has the workflow for it; otherwise start one"
fi

# 4. Who approves an environment is asked about resources, and a plan shows no
# file that decides about later runs. A merge would put such a file into the
# base branch, with the rights of that branch, on an approval that did not name
# it. So a person merges it, who sees the files.
control=$(control_files "$pull" "$head")
case $control in
  none) ;;
  unreadable) refuse unreadable "GitHub did not give the whole list of the files that the applied commit changes, so this job cannot tell whether one of them decides about later runs" "Look at the files of the pull request, above all in \`.github/\` and \`.tfbraid/\`. $by_hand." ;;
  *) refuse control-files "it changes files that decide about later runs, which the approval of an apply is not asked about: $control" "Let somebody review those files. $by_hand." ;;
esac

# 5. A merge queue decides later and by itself, so it is left to a person. The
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

# 6. The merge: of this commit, without the queue, and past no rule, also if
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

# 7. Only the pull request itself decides whether it is merged. Where GitHub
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
