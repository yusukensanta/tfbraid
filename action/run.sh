#!/usr/bin/env bash
# Runs tfbraid for the GitHub Action (action.yml). All input comes from the
# environment. Needs git, jq, and for comments gh, as GitHub's runners have.
set -euo pipefail

fail() {
  echo "::error title=tfbraid::$1"
  exit 1
}

cmd=$INPUT_COMMAND
case $cmd in
  plan | apply | land | status) ;;
  *) fail "command must be plan, apply, land, or status" ;;
esac

# pull_request_target runs with the secrets of the base repository. A plan runs
# code that the pull request chooses: providers, modules, external programs.
if [ "${GITHUB_EVENT_NAME:-}" = pull_request_target ]; then
  fail "tfbraid does not run on pull_request_target: a plan runs code from the pull request, which must not see secrets. Use pull_request."
fi

dir=$INPUT_WORKING_DIRECTORY
[ -d "$dir" ] || fail "working-directory does not exist"

# hashicorp/setup-terraform and opentofu/setup-opentofu put a wrapper script in
# front of the binary by default. It rewrites output and exit codes, so go
# around it: the real binary is beside it, with -bin added to its name.
engine=$INPUT_ENGINE
if [ -z "$engine" ]; then
  for name in terraform tofu; do
    if found=$(command -v "$name"); then
      engine=$found
      if [ -x "$(dirname "$found")/$name-bin" ]; then engine="$(dirname "$found")/$name-bin"; fi
      break
    fi
  done
fi
[ -n "$engine" ] || fail "neither terraform nor tofu is installed: add hashicorp/setup-terraform or opentofu/setup-opentofu before this action"

coordinator=${INPUT_COORDINATOR:-${TFBRAID_COORDINATOR:-}}
case $coordinator in
  sqlite:*)
    if [ "${RUNNER_ENVIRONMENT:-}" = github-hosted ]; then
      echo "tfbraid: warning: a sqlite coordinator exists on this runner only. Jobs on other runners cannot see it; use s3://bucket/prefix."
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
case $cmd in
  plan | apply)
    base=$INPUT_BASE
    if [ -z "$base" ] && [ -n "${GITHUB_BASE_REF:-}" ]; then base="origin/$GITHUB_BASE_REF"; fi
    [ -n "$base" ] || fail "set base: the commit of the base branch, such as origin/main"
    if [ "$(git -C "$dir" rev-parse --is-shallow-repository)" = true ]; then
      fail "the checkout is shallow, so the base branch is missing: set fetch-depth: 0 on actions/checkout"
    fi
    head=${INPUT_HEAD:-${PR_HEAD_SHA:-HEAD}}
    args+=(-dir "$dir" -engine "$engine" -base "$base" -head "$head")
    [ -z "$pr" ] || args+=(-pr "$pr")
    # One path on each line, without the space around it. Each is one
    # argument, whatever is in it.
    while IFS= read -r path; do
      path=${path#"${path%%[![:space:]]*}"}
      path=${path%"${path##*[![:space:]]}"}
      [ -z "$path" ] || args+=(-input "$path")
    done <<<"${INPUT_INPUTS:-}"
    ;;&
  apply)
    actor=$INPUT_ACTOR
    if [ -z "$actor" ]; then
      case ${GITHUB_ACTOR:-unknown} in
        *"[bot]") actor="agent:$GITHUB_ACTOR" ;;
        *) actor="human:${GITHUB_ACTOR:-unknown}" ;;
      esac
    fi
    args+=(-actor "$actor")
    [ -z "$INPUT_DIGEST" ] || args+=(-digest "$INPUT_DIGEST")
    [ "$INPUT_AUTO_APPROVE" != true ] || args+=(-auto-approve)
    [ -z "$INPUT_WAIT" ] || args+=(-wait "$INPUT_WAIT")
    ;;
  land)
    args+=(-dir "$dir" -engine "$engine")
    [ -n "$pr" ] || fail "set pr: the pull request whose transaction lands, as owner/repo#number"
    args+=(-pr "$pr")
    [ "$INPUT_SKIP_OUTPUTS" != true ] || args+=(-skip-outputs)
    ;;
  status)
    # Without a coordinator, tfbraid takes it from the backend of the root module.
    args+=(-dir "$dir")
    ;;
esac

echo "tfbraid: engine $engine"
echo "$engine" >"$RUNNER_TEMP/tfbraid-engine"
report="$RUNNER_TEMP/tfbraid-$cmd-report.json"
markdown="$RUNNER_TEMP/tfbraid-$cmd-comment.md"

# What tfbraid and the engine print can contain text from the pull request.
# Until the token is printed, the runner takes none of it for a workflow command.
token=$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')
echo "::stop-commands::$token"
code=0
"$TFBRAID_BIN" "$cmd" "${args[@]}" -json -markdown "$markdown" >"$report" || code=$?
echo "::$token::"

result=$(jq -r '.result // "error"' "$report" 2>/dev/null || echo error)
digest=$(jq -r '.transaction.plan_digest // ""' "$report" 2>/dev/null || true)
transaction=$(jq -r '.transaction.id // ""' "$report" 2>/dev/null || true)
# Only values of the expected form become outputs.
[[ $result =~ ^[a-z_]+$ ]] || result=error
[[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || digest=""
[[ $transaction =~ ^[0-9A-Za-z]+$ ]] || transaction=""
{
  echo "result=$result"
  echo "exit-code=$code"
  echo "digest=$digest"
  echo "transaction=$transaction"
  echo "report=$report"
  echo "comment-file=$markdown"
} >>"$GITHUB_OUTPUT"

if [ -s "$markdown" ]; then
  cat "$markdown" >>"$GITHUB_STEP_SUMMARY"
  if [ "$INPUT_COMMENT" = true ] && [ -n "${PR_NUMBER:-}" ] && [ "$cmd" != status ]; then
    # One comment for each command and directory, replaced by every run.
    key=$(printf '%s' "$dir" | sha256sum | cut -c1-12)
    marker="<!-- tfbraid:$cmd:$key -->"
    body="$RUNNER_TEMP/tfbraid-$cmd-comment-body.md"
    {
      echo "$marker"
      cat "$markdown"
    } >"$body"
    comments="repos/$GITHUB_REPOSITORY/issues/$PR_NUMBER/comments"
    id=$(gh api "$comments?per_page=100" --paginate --jq ".[] | select(.body | startswith(\"$marker\")) | .id" | tail -n 1) || id=""
    if [ -n "$id" ]; then
      gh api -X PATCH "repos/$GITHUB_REPOSITORY/issues/comments/$id" -F "body=@$body" --silent ||
        echo "tfbraid: warning: could not update the comment (permission pull-requests: write?)"
    else
      gh api -X POST "$comments" -F "body=@$body" --silent ||
        echo "tfbraid: warning: could not write the comment (permission pull-requests: write?)"
    fi
  fi
fi

fail_on_blocked=$INPUT_FAIL_ON_BLOCKED
if [ -z "$fail_on_blocked" ]; then
  if [ "$cmd" = plan ]; then fail_on_blocked=false; else fail_on_blocked=true; fi
fi
if [ "$code" = 3 ] && [ "$fail_on_blocked" != true ]; then
  echo "tfbraid: another transaction is in the way; see the report"
  exit 0
fi
exit "$code"
