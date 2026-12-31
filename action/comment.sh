#!/usr/bin/env bash
# Posts the report of a plan or an apply as a comment on its pull request, for
# the GitHub Action (action.yml, command: comment). All input comes from the
# environment. Needs jq and gh, as GitHub's runners have, and neither tfbraid
# nor an engine.
#
# It is for a job that runs no code of the pull request: no checkout of it, no
# engine, no plan. Such a job can be given the token that writes the comment,
# because nothing in it can take the token. The job that planned or applied
# ran code of the pull request, so the two files that it made are text that
# anyone could have written: they are read as data, never run, and nothing of
# them reaches a shell or a workflow command. What this script says by itself
# is the first paragraph of the comment, with the commit that the workflow
# names (head), and the files cannot change that paragraph: it comes first,
# it has nothing that later text could redefine, and a line that this script
# writes ends it.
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

about=${INPUT_ABOUT:-plan}
case $about in
  plan | apply | land) ;;
  *) fail "about must be plan, apply, or land: the command whose report is posted" ;;
esac

# The commit, from a place that the code of the pull request cannot write:
# for a plan the event (github.event.pull_request.head.sha), for an apply the
# commit that was approved and given to the workflow.
head=${INPUT_HEAD:-}
matches "$head" '^([0-9a-f]{40}|[0-9a-f]{64})$' ||
  fail "set head to the commit that the report is about, with all 40 or 64 digits of its ID, from the event or from what the workflow was given: never from the report"

[ -n "$token" ] || fail "command comment needs github-token: a token that may write to the pull request (permission pull-requests: write)"

pr=${INPUT_PR:-}
if [ -z "$pr" ] && [ -n "${PR_NUMBER:-}" ]; then pr="$GITHUB_REPOSITORY#$PR_NUMBER"; fi
number=$pr
[[ $number == "$GITHUB_REPOSITORY#"* ]] && number=${number#"$GITHUB_REPOSITORY#"} && matches "$number" "$pull_number" ||
  fail "set pr to a pull request of this repository, as owner/repo#number"

# Whose comment is replaced: only one that the token of this job wrote. The
# marker of a comment is no secret, and anyone who can comment on the pull
# request can begin a comment with it; such a comment is never touched, or
# the paragraph of the workflow would stand in a comment that its author can
# change afterwards.
author=${INPUT_COMMENT_AUTHOR:-github-actions[bot]}
matches "$author" '^[A-Za-z0-9][A-Za-z0-9_-]*(\[bot\])?$' ||
  fail "comment-author must be the login that the token writes comments as: github-actions[bot] for the token of the job, the name of a GitHub App with [bot], or a user"

# plain_file PATH: PATH is a file, and neither it nor a directory on the way
# to it is a symbolic link. What was downloaded is content that the code of a
# pull request chose, and a link there would have this job post a file of
# the runner. The directories that the runner itself provides, above
# RUNNER_TEMP and GITHUB_WORKSPACE, are not looked at.
plain_file() {
  local path=$1 at=. rest part root
  local -a parts
  [ -n "$path" ] || return 1
  case "/$path/" in */../* | *$'\n'*) return 1 ;; esac
  rest=$path
  if [[ $path == /* ]]; then
    at=/
    rest=${path#/}
    for root in "${RUNNER_TEMP:-}" "${GITHUB_WORKSPACE:-}"; do
      root=${root%/}
      if [ -n "$root" ] && [[ $path == "$root"/* ]]; then
        at=$root
        rest=${path#"$root"/}
        break
      fi
    done
  fi
  IFS=/ read -r -a parts <<<"$rest"
  for part in "${parts[@]}"; do
    if [ -z "$part" ] || [ "$part" = . ]; then continue; fi
    at="${at%/}/$part"
    [ ! -L "$at" ] || return 1
  done
  [ -f "$at" ]
}

# An environment whose reviewers approve the apply of this plan, in a later
# job of this same run. It is the word of the workflow, and the link that
# follows from it is made of what the runner says about itself.
environment=${INPUT_ENVIRONMENT:-}
if [ -n "$environment" ]; then
  [ "$about" = plan ] || fail "environment is for a comment about a plan: what was applied or landed needs no approval any more"
  matches "$environment" '^[A-Za-z0-9][A-Za-z0-9 ._/-]{0,200}$' || fail "environment must be the name of the environment whose reviewers approve the apply"
  matches "${GITHUB_SERVER_URL:-}" '^https://[A-Za-z0-9.-]+(:[0-9]+)?$' && matches "${GITHUB_RUN_ID:-}" '^[1-9][0-9]*$' ||
    fail "with environment, the comment links to this run, and GITHUB_SERVER_URL or GITHUB_RUN_ID does not name it"
fi

# Whether the run also merges, after the apply. The paragraph says it, and the
# job that merges takes the method from the output of this one: so the comment
# never promises less than the run does.
method=${INPUT_MERGE_METHOD:-}
if [ -n "$method" ]; then
  [ "$about" = plan ] || fail "merge-method is for a comment about a plan: it says what an approval leads to"
  matches "$method" '^(merge|squash|rebase)$' || fail "merge-method must be merge, squash, or rebase"
fi

# Where no environment has reviewers, a comment approves, which another
# workflow answers (approval-comment.sh). The first paragraph then ends with
# the line to copy. With merge-method as well, that workflow also merges, and
# the line that approves the merge names the method: only a workflow that asks
# for it shows that line.
by_comment=${INPUT_APPROVAL_COMMENT:-false}
case $by_comment in
  false) ;;
  true)
    [ "$about" = plan ] || fail "approval-comment is for a comment about a plan: what was applied or landed needs no approval any more"
    [ -z "$environment" ] || fail "give environment or approval-comment, not both: a plan is approved in one way"
    ;;
  *) fail "approval-comment must be \"true\" or \"false\"" ;;
esac

report=${INPUT_REPORT_FILE:-}
markdown=${INPUT_COMMENT_FILE:-}
plain_file "$report" ||
  fail "set report-file to the report of the job that ran tfbraid (its output report): a file, with no symbolic link and no .. on the way to it"
plain_file "$markdown" ||
  fail "set comment-file to the comment of the job that ran tfbraid (its output comment-file): a file, with no symbolic link and no .. on the way to it"
: "${RUNNER_TEMP:?}"

# Both files are read once, as text, and only so much of them: a report of
# tfbraid is a few kilobytes, and a comment has a limit.
report_json=$(head -c 4194304 <"$report" | jq -cs 'if length == 1 then .[0] else error("not one value") end' 2>/dev/null) || report_json=""
# What does not fit into a comment is cut where the comment is written
# (post_comment of github.sh), not here: the summary has all that was read.
comment_text=$(head -c 262144 <"$markdown")

# The report has to be one: an object of the schema that tfbraid writes, about
# the command that the workflow says. jq reads it as data.
# report_json is what jq read, written out again: one value, and where the
# file gave a key twice, the one that jq took.
[ -n "$report_json" ] || fail "the report is not a report of tfbraid $about: it is not one JSON value, or it is larger than a report is. Nothing was posted"
shape=$(jq -r --arg about "$about" '
  if type != "object" then "it is no JSON object"
  elif .schema_version != "1" then "its schema_version is not 1"
  elif .command != $about then "it is the report of another command"
  elif (.result | type) != "string" then "it has no result"
  elif has("head_sha") and (.head_sha | type) != "string" then "its head_sha is no text"
  else "ok" end' <<<"$report_json" 2>/dev/null) || shape="it cannot be read"
# The words are this script's own, whatever the file holds.
[ "$shape" = ok ] || fail "the report is not a report of tfbraid $about: $shape. Nothing was posted"

# The commit that the report names has to be the one that the workflow names:
# a report of another commit is stale or made up. What the report says is
# printed only where it has the form of an ID.
reported=$(jq -r '.head_sha // ""' <<<"$report_json")
if [ -n "$reported" ] && [ "$reported" != "$head" ]; then
  if matches "$reported" '^([0-9a-f]{40}|[0-9a-f]{64})$'; then named="commit $reported"; else named="something that is no commit ID"; fi
  echo "tfbraid: the workflow names commit $head, and the report names $named"
  fail "the report is about another commit than the workflow names (head): it is of another run, or it was changed. Nothing was posted"
fi

result=$(jq -r '.result' <<<"$report_json")
digest=$(jq -r '.transaction.plan_digest // ""' <<<"$report_json" 2>/dev/null || true)
transaction=$(jq -r '.transaction.id // ""' <<<"$report_json" 2>/dev/null || true)
# Only values of the expected form become outputs, and a digest and a commit
# only of a report that names the commit of the workflow.
matches "$result" '^[a-z_]+$' || result=error
matches "$digest" '^sha256:[0-9a-f]{64}$' || digest=""
matches "$transaction" '^[0-9A-Za-z]+$' || transaction=""
commit=$head
if [ -z "$reported" ]; then
  digest=""
  commit=""
fi
# What the reviewers of the environment, or a comment, can say yes to: a digest
# of the commit of the workflow, of a plan that an apply can carry out, now or
# after a wait.
approvable=false
if { [ -n "$environment" ] || [ "$by_comment" = true ]; } && [ -n "$digest" ] && matches "$result" '^(ok|blocked)$'; then approvable=true; fi
[ "$approvable" = true ] || method=""
# command merge does not merge files that decide about later runs, so the
# comment does not promise it. merge.sh asks again and by itself.
not_merged=""
# ask and control_files, which end a call that hangs.
# shellcheck source=action/github.sh
source "$(dirname "${BASH_SOURCE[0]}")/github.sh"
if [ -n "$method" ]; then
  control=$(control_files "repos/$GITHUB_REPOSITORY/pulls/$number" "$head")
  case $control in
    none) ;;
    unreadable) not_merged="GitHub did not give the whole list of the files that this commit changes, and one of them could decide about later runs" ;;
    *) not_merged="it changes files that decide about later runs: $control" ;;
  esac
  [ -z "$not_merged" ] || method=""
fi
# Whether a job may merge what was applied: the report is of an apply of this
# commit that ended well, and its transaction is a change, of this pull
# request, and COMMITTED. Whatever is missing or otherwise is a no.
committed=false
if [ "$about" = apply ] && [ -n "$commit" ] && [ "$result" = ok ] && [ -n "$transaction" ] &&
  [ "$(jq -r --arg pr "$GITHUB_REPOSITORY#$number" '
    .transaction | .kind == "change" and .status == "COMMITTED" and .pr_ref == $pr' <<<"$report_json" 2>/dev/null)" = true ]; then
  committed=true
fi
# The report that later steps get is the one that was checked: what jq read,
# written out again by this job. A file with a key twice reads differently in
# a reader that takes the first, and that reader must not see another commit
# than the one that was compared here.
checked="$RUNNER_TEMP/tfbraid-comment-$about-report.json"
rm -f "$checked"
(set -o noclobber && printf '%s\n' "$report_json" >"$checked") || fail "could not write the report that was checked to $checked"
{
  echo "result=$result"
  echo "exit-code=0"
  echo "digest=$digest"
  echo "commit=$commit"
  echo "transaction=$transaction"
  echo "report=$checked"
  echo "comment-file=$markdown"
  echo "approvable=$approvable"
  echo "committed=$committed"
  echo "merge-method=$method"
} >>"$GITHUB_OUTPUT"

# The first paragraph, which is this script's own. It has no square bracket,
# which text further down could make a link of, and the rule below it is
# written here, so nothing of the file belongs to it.
# A refusal of run.sh, by the Markdown that it writes for one: the command of
# tfbraid did not run. It is the word of the file, as all below the line is, so
# the paragraph says who says it, and claims nothing for the rest.
refused=false
if [ -z "$reported" ] && [ "$result" = error ] &&
  [ "$comment_text" = "$(refusal_markdown "tfbraid $about" "$(jq -r '.error // ""' <<<"$report_json")")" ]; then
  refused=true
fi
ran="a job that ran the code of that commit, and is only as true as that code lets it be"
if [ -n "$reported" ]; then
  banner="**tfbraid $about for commit \`$head\`.**"
elif [ "$refused" = true ]; then
  banner="**tfbraid $about, run for commit \`$head\`.** The report below says that the action refused before it ran the command, so it names no commit."
  ran="a job for that commit, and is only as true as what ran in that job lets it be"
else
  banner="**tfbraid $about, run for commit \`$head\`.** The report below names no commit: tfbraid ended before it had one."
fi
banner="$banner The workflow wrote this paragraph and took the commit from its own event or input. Everything below the line comes from $ran."
# After an apply or a landing there is nothing left to approve.
if [ "$about" = plan ] && [ "$refused" = false ]; then
  banner="$banner Before you approve, read the commit itself, above all anything that runs when planning: an \`external\` data source, a provider, a module."
fi
# The digest is the one that the apply of this run is given. A digest further
# down is text of the file, and can be another one.
if [ "$approvable" = true ] && [ "$by_comment" = true ]; then
  # Alone in its block, so that the button of GitHub copies exactly the line.
  # The words before it must not follow it: a comment with more is none.
  if [ -n "$method" ]; then
    # The line that also approves the merge first, since it is what the workflow
    # is set up for. Each line is a whole comment, and says all that it approves.
    banner="$banner **To approve the apply and the merge,** compare the commit with the one that you read, and write this line, and nothing else, as a new comment. That applies this commit with this plan digest, whatever digest stands below, and no other. When the apply has succeeded, the run merges this pull request at this commit into its base branch, with the method \`$method\` and by the rules of the branch, and lands the change.

\`\`\`text
tfbraid apply $head $digest and merge with method $method
\`\`\`

**To approve the apply alone,** write this line instead. Nothing is merged then: after the apply, a person merges.

\`\`\`text
tfbraid apply $head $digest
\`\`\`"
  else
    banner="$banner **To approve,** compare the commit with the one that you read, and write this line, and nothing else, as a new comment. That applies this commit with this plan digest, whatever digest stands below, and nothing else."
    [ -z "$not_merged" ] || banner="$banner **The run will not merge this pull request,** because $not_merged. After the apply, a person merges it."
    banner="$banner

\`\`\`text
tfbraid apply $head $digest
\`\`\`"
  fi
elif [ "$approvable" = true ]; then
  banner="$banner **To approve,** open $GITHUB_SERVER_URL/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID and approve the environment \`$environment\`. That applies this commit with the plan digest \`$digest\`, whatever digest stands below,"
  if [ -n "$not_merged" ]; then
    banner="$banner and nothing else. **The run will not merge this pull request,** because $not_merged. After the apply, a person merges it."
  elif [ -z "$method" ]; then
    banner="$banner and nothing else."
  else
    banner="$banner and no other. **It also merges:** when the apply has succeeded, the run merges this pull request at this commit into its base branch, with the method \`$method\` and by the rules of the branch, and lands the change."
  fi
elif [ -n "$environment" ]; then
  banner="$banner There is nothing to approve in this run."
elif [ "$by_comment" = true ]; then
  banner="$banner There is nothing to approve in this plan."
fi

# One comment for each command and directory, replaced by every run: the
# marker of run.sh, so that either way of commenting finds the other's, if
# the same identity wrote it (post_comment of github.sh). A comment of anyone
# else is never touched.
body() { printf '%s\n\n---\n\n%s\n' "$banner" "$comment_text"; }

echo "tfbraid: comment on $pr about the $about of commit $head"
body >>"$GITHUB_STEP_SUMMARY"
# This command is there to post: a comment that is not written fails the step,
# and so does a call that GitHub does not answer. Whether GitHub took the
# comment is then not known.
post_comment "$number" "$about" "${INPUT_WORKING_DIRECTORY:-.}" "$author" new < <(body) || fail "$not_posted"
