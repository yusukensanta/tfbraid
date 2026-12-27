#!/usr/bin/env bash
# Runs tfbraid for the GitHub Action (action.yml). All input comes from the
# environment. Needs git, jq, and for comments gh, as GitHub's runners have.
set -euo pipefail

fail() {
  echo "::error title=tfbraid::$1"
  exit 1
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
# which runs no code of the pull request (comment.sh): see docs/usage.md.
comment_token=${INPUT_GITHUB_TOKEN:-}
unset INPUT_GITHUB_TOKEN

# jq reads a file .jq of the home directory before each program, and what is
# defined there replaces what the program means by a name. A job before this
# one can have left such a file where a runner is kept. Below /dev/null there
# is none.
jq() { HOME=/dev/null command jq "$@"; }
# The login that the token writes comments as: only its comments are replaced.
comment_author=${INPUT_COMMENT_AUTHOR:-github-actions[bot]}
[[ $comment_author =~ ^[A-Za-z0-9][A-Za-z0-9_-]*(\[bot\])?$ ]] ||
  fail "comment-author must be the login that the token writes comments as: github-actions[bot] for the token of the job, the name of a GitHub App with [bot], or a user"

cmd=$INPUT_COMMAND
case $cmd in
  plan | apply | land | status | reconcile | export) ;;
  *) fail "command must be plan, apply, land, status, reconcile, export, comment, approval, or merge" ;;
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
git_in_dir() { git -c safe.bareRepository=explicit -c core.fsmonitor=false -c core.hooksPath=/dev/null -C "$dir" "$@"; }

# The nearest directory with a .git entry, from $1 up, or nothing.
repository_around() {
  local at=$1
  while [ ! -e "$at/.git" ] && [ ! -L "$at/.git" ]; do
    [ "$at" != "$(dirname "$at")" ] || return 0
    at=$(dirname "$at")
  done
  printf '%s\n' "$at"
}

# tfbraid checks that the directory belongs to the repository that the
# checkout is of, and is not reached through a link of it. This script asks
# git before tfbraid does, so it checks the same first.
own_repository() {
  local part at rest top real here there around
  # Where the path as it was given goes through a link.
  case $dir in
    /*) at="" rest=$dir ;;
    *) at=$PWD rest=$dir ;;
  esac
  while [ -n "$rest" ]; do
    part=${rest%%/*}
    if [ "$part" = "$rest" ]; then rest=""; else rest=${rest#*/}; fi
    [ -n "$part" ] || continue
    if [ -L "$at/$part" ] && [ -n "$(repository_around "$(cd "$at/" && pwd -P)")" ]; then
      fail "the way to working-directory goes through a symbolic link in the work tree of a repository: name the directory of the root module itself, without the link"
    fi
    at=$at/$part
  done
  if [ -n "${GIT_DIR:-}" ]; then
    case $GIT_DIR in
      /* | [A-Za-z]:*) ;; # the user names the repository
      *) fail "GIT_DIR is set to a relative path, which is another place for every directory that git runs in: set it to an absolute path, or unset it" ;;
    esac
    case ${GIT_WORK_TREE:-} in
      /* | [A-Za-z]:*) return 0 ;;
    esac
    fail "GIT_DIR is set, and GIT_WORK_TREE is not set to an absolute path, so nothing says where in the repository the root module is: set both, or unset GIT_DIR"
  fi
  real=$(cd "$dir" && pwd -P)
  top=$(repository_around "$real")
  # Without a repository or git, tfbraid says what it needs them for.
  if [ -z "$top" ] || ! command -v git >/dev/null; then return 0; fi
  local own="git takes working-directory, or a directory above it in the checkout, for a repository of its own: take the files that a repository consists of (HEAD with config, objects, or refs) out of it"
  at=$real
  while [ "$at" != "$top" ]; do
    if [ -e "$at/HEAD" ] || [ -L "$at/HEAD" ]; then
      for part in objects refs commondir; do
        if [ -e "$at/$part" ] || [ -L "$at/$part" ]; then fail "$own"; fi
      done
    fi
    at=$(dirname "$at")
  done
  here=$(git_in_dir rev-parse --show-toplevel) || fail "git cannot read the repository of working-directory: see its message above"
  [ "$(cd "$here" && pwd -P)" = "$top" ] || fail "$own"
  here=$(git_in_dir rev-parse --absolute-git-dir) || fail "git cannot read the repository of working-directory: see its message above"
  there=$(git -c safe.bareRepository=explicit -c core.fsmonitor=false -c core.hooksPath=/dev/null -C "$top" rev-parse --absolute-git-dir) || fail "git cannot read the repository of working-directory: see its message above"
  [ "$(cd "$here" && pwd -P)" = "$(cd "$there" && pwd -P)" ] || fail "$own"
  local tab=$'\t' common inside="working-directory is in a submodule of another repository: run tfbraid in a clone of the repository of the root module itself. If it is in no submodule now, the repository around it has files at the same place: a submodule of an earlier checkout was left there, so remove that directory and check out again; or a clone was made there, which has to be elsewhere"
  around=$(git_in_dir rev-parse --show-superproject-working-tree) || fail "git cannot read the repository of working-directory: see its message above"
  [ -z "$around" ] || fail "$inside"
  # The answer is empty also where git could not tell, and where the submodule
  # is of a commit that was checked out before: git leaves its work tree there.
  # Every repository above is asked: the nearest can be a left one, too.
  around=$top
  while [ "$around" != "$(dirname "$around")" ]; do
    around=$(repository_around "$(dirname "$around")")
    [ -n "$around" ] || return 0
    # Git keeps the repository of a submodule in that of the one around it.
    for part in --absolute-git-dir --git-common-dir; do
      common=$(git -c safe.bareRepository=explicit -c core.fsmonitor=false -c core.hooksPath=/dev/null -C "$around" rev-parse "$part") || fail "git cannot read the repository around the one of working-directory: see its message above"
      case $common in
        /* | [A-Za-z]:*) ;;
        *) common=$around/$common ;;
      esac
      [ -d "$common/modules" ] || continue
      there=$(cd "$here" && pwd -P)
      while [ "$there" != "$(dirname "$there")" ]; do
        if [ "$there" -ef "$common/modules" ]; then fail "$inside"; fi
        there=$(dirname "$there")
      done
    done
    # Whatever is tracked at the place of the top or below it. Asked twice: the
    # exit code of the second one is lost.
    git -c safe.bareRepository=explicit -c core.fsmonitor=false -c core.hooksPath=/dev/null -C "$around" ls-files --stage >/dev/null || fail "git cannot read the repository around the one of working-directory: see its message above"
    while IFS= read -r -d '' part; do
      if [[ $part == 160000\ * ]] && [ "$around/${part#*"$tab"}" -ef "$top" ]; then fail "$inside"; fi
    done < <(git -c safe.bareRepository=explicit -c core.fsmonitor=false -c core.hooksPath=/dev/null -C "$around" ls-files --stage -z)
    # tfbraid looks at this again, also where the case of a letter is another.
    part=${top#"$around"}
    part=$(git -c safe.bareRepository=explicit -c core.fsmonitor=false -c core.hooksPath=/dev/null -C "$around" --literal-pathspecs ls-files -- "${part#/}" | head -c 1) || true
    [ -z "$part" ] || fail "$inside"
  done
}

# With isolate, settings of git from the repository could start a program of
# the change in any command of git here, outside of the isolation. tfbraid
# refuses them, so it is asked before the first one.
if [ "${INPUT_ISOLATE:-false}" = true ]; then
  "$TFBRAID_BIN" check-settings "$dir" || fail "nothing was planned: isolate is on, and settings of the repository could run a program outside of the isolation; see the message above"
fi
own_repository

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
      echo "tfbraid: warning: a sqlite coordinator exists on this runner only. Jobs on other runners cannot see it; use s3://bucket/prefix, gcs://bucket/prefix, or azblob://account/container/prefix."
    fi
    ;;
esac

pr=$INPUT_PR
if [ -z "$pr" ] && [ -n "${PR_NUMBER:-}" ]; then pr="$GITHUB_REPOSITORY#$PR_NUMBER"; fi

# The comment goes to the pull request that the transaction belongs to, which
# need not be the one of the event: a person may start a run and name one.
if [[ $pr =~ ^"$GITHUB_REPOSITORY"#([0-9]+)$ ]]; then PR_NUMBER=${BASH_REMATCH[1]}; else PR_NUMBER=""; fi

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
# Who asks, for the record of a transaction.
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
# branch of origin is fetched first. With the refspec written out,
# origin/<branch> moves whatever the clone is set up to fetch, and no name of
# a branch is taken for an option. If the fetch fails, as without the
# credentials of the checkout, the job goes on: the check of tfbraid is what
# protects, and the fetch only saves a run that would be refused.
fetch_base() {
  local branch fetched
  case $1 in
    origin/?*)
      branch=${1#origin/}
      if git check-ref-format "refs/heads/$branch" &&
        ! fetched=$(git_in_dir fetch --quiet --no-tags --no-recurse-submodules origin "+refs/heads/$branch:refs/remotes/origin/$branch" 2>&1); then
        printf '%s\n' "$fetched" | sed 's/^/  git: /'
        # A landing records the commit that it is given. One from before the
        # merge would be recorded as the commit that has the change.
        [ "${2:-}" != must ] || fail "could not fetch the base branch from origin, and a landing must not record a commit of it that may be old"
        echo "tfbraid: warning: could not fetch the base branch from origin. If a transaction has landed since the checkout, tfbraid answers STALE_BASE: run the job again."
      fi
      ;;
  esac
}

# The ref that fetch_base fetches, by its whole name, which no other ref has.
in_full() {
  case $1 in
    origin/?*) if git check-ref-format "refs/heads/${1#origin/}"; then printf 'refs/remotes/%s\n' "$1"; else printf '%s\n' "$1"; fi ;;
    *) printf '%s\n' "$1" ;;
  esac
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
  git_in_dir fetch --quiet --no-tags --no-recurse-submodules origin "refs/pull/$PR_NUMBER/head" >/dev/null 2>&1 || true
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
  git_in_dir fetch --quiet --no-tags --no-recurse-submodules origin "+refs/heads/$branch:refs/remotes/origin/$branch" >/dev/null 2>&1 || return 0
  git_in_dir merge-base --is-ancestor HEAD "refs/remotes/origin/$branch" 2>/dev/null ||
    fail "the job is run again, and the branch that was pushed no longer has the commit that is checked out: its history was rewritten since. A landing would record a commit that the base branch lacks. Land by hand, with base set to the base branch"
  echo "tfbraid: the job is run again: the landing records the base branch as it is now"
  args+=(-base "refs/remotes/origin/$branch")
}

case $cmd in
  plan | apply)
    base=$INPUT_BASE
    if [ -z "$base" ] && [ -n "${GITHUB_BASE_REF:-}" ]; then base="origin/$GITHUB_BASE_REF"; fi
    [ -n "$base" ] || fail "set base: the commit of the base branch, such as origin/main"
    if [ "$(git_in_dir rev-parse --is-shallow-repository)" = true ]; then
      fail "the checkout is shallow, so the base branch is missing: set fetch-depth: 0 on actions/checkout"
    fi
    fetch_base "$base"
    if [ "$cmd" = apply ] && [ -n "$INPUT_DIGEST" ] && [ "$INPUT_AUTO_APPROVE" != true ]; then
      # A digest is the approval of one commit, and whoever approved says
      # which: the plan shows it beside the digest. Nothing stands in for it
      # here. What is checked out, and the head of the pull request as the
      # event has it, are the commit of now, which can be another one than
      # was approved, and tfbraid would plan it, with the credentials of this
      # job, before the digest could tell.
      [[ $INPUT_HEAD =~ ^([0-9a-f]{40}|[0-9a-f]{64})$ ]] ||
        fail "with digest, set head to the commit that the approved plan was made of, with all 40 or 64 digits of its ID: the comment of the plan shows it beside the digest, and its report has it as head_sha. A branch, HEAD, or the head of the pull request can be another commit by now."
      head=$INPUT_HEAD
    else
      head=${INPUT_HEAD:-${PR_HEAD_SHA:-HEAD}}
    fi
    args+=(-dir "$dir" -base "$(in_full "$base")" -head "$head")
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
    # The commit that is recorded as the one of the base branch that has the
    # change is what is checked out, unless base names it: for a job whose
    # checkout is not the base branch.
    if [ -n "$INPUT_BASE" ]; then
      fetch_base "$INPUT_BASE" must
      args+=(-base "$(in_full "$INPUT_BASE")")
    fi
    if [ -z "$INPUT_BASE" ]; then newer_base; fi
    fetch_head
    ;;
  status | export)
    # Without a coordinator, tfbraid takes it from the backend of the root module.
    args+=(-dir "$dir")
    ;;
  reconcile)
    # The commit that is compared is HEAD, unless base names another: run it
    # in a checkout of the base branch.
    args+=(-dir "$dir")
    [ -z "$INPUT_BASE" ] || args+=(-base "$(in_full "$INPUT_BASE")")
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
esac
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
# reports about a pull request whose code it ran is no proof (docs/usage.md).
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
# Only values of the expected form become outputs.
[[ $result =~ ^[a-z_]+$ ]] || result=error
[[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || digest=""
[[ $transaction =~ ^[0-9A-Za-z]+$ ]] || transaction=""
[[ $commit =~ ^([0-9a-f]{40}|[0-9a-f]{64})$ ]] || commit=""
{
  echo "result=$result"
  echo "exit-code=$code"
  echo "digest=$digest"
  echo "commit=$commit"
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
if [[ $transaction =~ ^[0-9A-HJKMNP-TV-Z]{26}$ ]]; then
  case $status in
    PLANNED | WAITING | RESERVED | APPLYING | APPLIED | COMMITTED | PARTIAL | QUARANTINED | LANDED | ABORTED)
      said="$said, transaction $transaction $status" ;;
    *) said="$said, transaction $transaction" ;;
  esac
fi
if [ "$cmd" = reconcile ]; then
  for count in checked drifted repaired config_differences applied skipped; do
    number=$(jq -r --arg count "$count" '.reconciliation[$count] // "" | tostring' <<<"$report_json" 2>/dev/null) || number=""
    if [[ $number =~ ^[0-9]{1,12}$ ]]; then said="$said, $count $number"; fi
  done
fi
echo "$said"

if [ -n "$comment_text" ]; then
  printf '%s\n' "$comment_text" >>"$GITHUB_STEP_SUMMARY"
  # These are about no pull request: their report is the summary.
  if [ "$INPUT_COMMENT" = true ] && [ -n "${PR_NUMBER:-}" ] && [[ ! $cmd =~ ^(status|reconcile|export)$ ]]; then
    if [ -z "$comment_token" ]; then
      # A job that is given no token posts nothing, which is the default.
      # Its comment is the file of the output comment-file, for a job that
      # may write to the pull request and runs no code of it: command comment.
      echo "tfbraid: no token, so no comment is written: the comment is in $markdown (output comment-file), for a job with command comment to post"
    else
      # One comment for each command and directory, replaced by every run.
      # Its text goes to gh as it was read above, not through a file.
      key=$(printf '%s' "$dir" | sha256sum | cut -c1-12)
      marker="<!-- tfbraid:$cmd:$key -->"
      comments="repos/$GITHUB_REPOSITORY/issues/$PR_NUMBER/comments"
      # Only a comment that this token wrote is replaced, the last such one.
      # The marker is no secret: anyone who can comment on the pull request
      # can begin a comment with it, and that comment is never touched.
      id=$(GH_TOKEN=$comment_token gh api "$comments?per_page=100" --paginate |
        jq -r --arg author "$comment_author" --arg marker "$marker" '
          .[] | select(.user.login == $author and (.body | type == "string" and startswith($marker))) | .id' |
        tail -n 1) || id=""
      # An ID is a number, and becomes a part of a path below.
      [[ $id =~ ^[0-9]+$ ]] || id=""
      if [ -n "$id" ]; then
        printf '%s\n%s\n' "$marker" "$comment_text" |
          GH_TOKEN=$comment_token gh api -X PATCH "repos/$GITHUB_REPOSITORY/issues/comments/$id" -F "body=@-" --silent ||
          echo "tfbraid: warning: could not update the comment (permission pull-requests: write?)"
      else
        printf '%s\n%s\n' "$marker" "$comment_text" |
          GH_TOKEN=$comment_token gh api -X POST "$comments" -F "body=@-" --silent ||
          echo "tfbraid: warning: could not write the comment (permission pull-requests: write?)"
      fi
    fi
  fi
fi

# The action changes no setting of the machine, so it says which one is missing.
if [ "$code" = 1 ] && [ "${INPUT_ISOLATE:-false}" = true ] &&
  [[ $(jq -r '.error // ""' <<<"$report_json" 2>/dev/null) == *"this machine does not let tfbraid make the namespaces"* ]]; then
  echo "::error title=tfbraid::isolate: this machine does not allow what it needs, and nothing was planned. On Ubuntu 24.04 and later a step of the workflow before this one can allow it: sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0. The action does not do so by itself, because every program of the machine can then make user namespaces: docs/usage.md, \"Running the engine apart\""
fi

fail_on_blocked=$INPUT_FAIL_ON_BLOCKED
if [ -z "$fail_on_blocked" ]; then
  if [ "$cmd" = plan ]; then fail_on_blocked=false; else fail_on_blocked=true; fi
fi
if [ "$code" = 3 ] && [ "$fail_on_blocked" != true ]; then
  if [ "$cmd" = land ]; then
    echo "tfbraid: blocked: the change is not merged, or its apply is not finished; see the report"
  else
    # What blocks has a code, and only something of that form is printed: here
    # the runner takes a line for a command again.
    codes=$(jq -r '[.findings[]? | select(.blocking == true) | .code | strings] | unique | join(", ")' <<<"$report_json" 2>/dev/null) || codes=""
    if [[ $codes =~ ^[A-Z_]+(,\ [A-Z_]+)*$ ]]; then
      echo "tfbraid: blocked by $codes; see the report, and docs/usage.md, \"When something goes wrong\""
    else
      echo "tfbraid: blocked: another transaction is in the way, or the base branch is behind; see the report"
    fi
  fi
  exit 0
fi
exit "$code"
