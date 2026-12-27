#!/usr/bin/env bash
# The steps of the trials of e2e/land/README.md, one for each call. NOT FOR MAIN:
# it is handed over for one sitting.
#
#   DRY=1 e2e/land/trial.sh <step> [argument]   prints what the step would do
#   e2e/land/trial.sh <step> [argument]         does it
#
# Landing:        land-branches, land-pulls, land-merge merge|squash|rebase
# Apply by hand:  apply-pull, apply-refusals <pull request> <1 to 6>, apply-start <pull request>
# Another branch: branch-refused
#
# It needs a clone with origin/main fetched, trial-land.yml and trial-apply.yml on
# main, and gh with a token of a person. It never writes to main, approves nothing,
# and deletes nothing.
set -euo pipefail

R=yusukensanta/tfbraid
DRY=${DRY:-}
die() { echo "$1" >&2; exit 1; }
run() {
  if [ -n "$DRY" ]; then printf 'would run:'; printf ' %q' "$@"; echo; else "$@"; fi
}
work=$(mktemp -d)
# git removes the work tree, and rmdir the directory only if it is empty.
clean_up() {
  if [ -e "$work/tree" ]; then git worktree remove --force "$work/tree" || true; fi
  rmdir "$work" 2>/dev/null || echo "left over, look at it and remove it by hand: $work" >&2
}
trap clean_up EXIT

# branch NAME FROM: a new branch in a work tree of its own, which must not exist
# on GitHub. commit MESSAGE commits what is there; push NAME makes it on GitHub.
branch() {
  if [ -e "$work/tree" ]; then git worktree remove --force "$work/tree"; fi
  local there
  there=$(git ls-remote --heads origin "refs/heads/$1") || die "origin does not answer"
  [ -z "$there" ] || die "the branch $1 is on GitHub already"
  git worktree add --quiet --detach "$work/tree" "$2"
}
commit() {
  git -C "$work/tree" add -A
  git -C "$work/tree" commit --quiet -m "$1" -m "Of the trial for issue 114 (e2e/land/README.md)." \
    -m "Co-Authored-By: Claude Opus 5.6 <noreply@anthropic.com>
Claude-Session: https://claude.ai/code/session_013WUFMBj2RfCJx6H3wdGyqU"
}
push() {
  case $1 in trial-land | trial-land-* | trial-apply | trial-environment) ;; *) die "not a branch of the trial: $1" ;; esac
  git -C "$work/tree" log --oneline --stat -3 | cat
  run git -C "$work/tree" push origin "HEAD:refs/heads/$1"
}
value() { printf '# Of the trial (README.md).\nresource "terraform_data" "%s" {\n  input = "%s"\n}\n' "$1" "$2" >"$work/tree/e2e/land/$1.tf"; }
pull() { # HEAD BASE TITLE
  run gh api "repos/$R/pulls" -f head="$1" -f base="$2" -f title="$3" \
    -f body="Of the trial in e2e/land/README.md, issue 114. Do not merge it by hand." --jq '"pull request \(.number)"'
}
number_of() { # HEAD BASE: the open pull request of that branch
  local n
  n=$(gh api "repos/$R/pulls?state=open&base=$2&head=${R%/*}:$1" --jq 'if length == 1 then .[0].number else empty end')
  [ -n "$n" ] || die "there is not exactly one open pull request of $1 to $2"
  echo "$n"
}
start() { # PR COMMIT DIGEST
  run gh api -X POST "repos/$R/actions/workflows/trial-apply.yml/dispatches" -f ref=main -f "inputs[pr]=$1" -f "inputs[commit]=$2" -f "inputs[digest]=$3"
}

case ${1:-} in
  land-branches)
    git cat-file -e origin/main:.github/workflows/trial-land.yml 2>/dev/null || die "trial-land.yml is not on origin/main"
    # With a commit of its own, for which the run of this push finds nothing to land.
    branch trial-land origin/main
    echo "The base of the trial of e2e/land/README.md." >"$work/tree/e2e/land/BASE"
    commit "Trial of a landing: the base"
    base=$(git -C "$work/tree" rev-parse HEAD)
    push trial-land
    for m in merge squash rebase; do
      branch "trial-land-$m" "$base"
      value "$m" 1; commit "Trial of a landing, $m: one value"
      if [ "$m" != merge ]; then value "$m" 2; commit "Trial of a landing, $m: another value"; fi
      push "trial-land-$m"
    done
    ;;
  land-pulls)
    for m in merge squash rebase; do pull "trial-land-$m" trial-land "Trial of a landing, $m"; done
    ;;
  land-merge)
    m=${2:-}
    case $m in merge | squash | rebase) ;; *) die "land-merge merge|squash|rebase" ;; esac
    n=$(number_of "trial-land-$m" trial-land)
    sha=$(gh api "repos/$R/pulls/$n" --jq .head.sha)
    run gh api -X PUT "repos/$R/pulls/$n/merge" -f sha="$sha" -f merge_method="$m" --jq '"merged: \(.merged), \(.sha)"'
    ;;
  apply-pull)
    branch trial-apply origin/main
    sed -i.bak 's/input = "0"/input = "by hand"/' "$work/tree/e2e/approval/main.tf" && rm "$work/tree/e2e/approval/main.tf.bak"
    commit "Trial of an apply by hand (not to be merged)"
    push trial-apply
    pull trial-apply main "Trial of an apply by hand (not to be merged)"
    ;;
  apply-refusals)
    # A run that fails in the job check. It does not wait and needs no approval.
    # One for each call: the next only when this one has ended. The runs of one
    # pull request share a concurrency group, where GitHub cancels one that is
    # pending when another comes.
    n=${2:-}
    [[ $n =~ ^[1-9][0-9]*$ ]] || die "apply-refusals <number of the pull request> <1 to 6>"
    sha=$(gh api "repos/$R/pulls/$n" --jq .head.sha)
    zero=sha256:0000000000000000000000000000000000000000000000000000000000000000
    case ${3:-} in
      1) start "$n x" "$sha" "$zero" ;;
      2) start "$n" main "$zero" ;;
      3) start "$n" "$sha" "${zero#sha256:}" ;;
      4) start 999999 "$sha" "$zero" ;;
      5) start 180 "$(gh api "repos/$R/pulls/180" --jq .head.sha)" "$zero" ;; # closed
      6) start "$n" "$(git rev-parse origin/main)" "$zero" ;;
      *) die "apply-refusals <number of the pull request> <1 to 6>" ;;
    esac
    ;;
  apply-start)
    n=${2:-}
    [[ $n =~ ^[1-9][0-9]*$ ]] || die "apply-start <number of the pull request>"
    sha=$(gh api "repos/$R/pulls/$n" --jq .head.sha)
    # The first paragraph of the comment that the workflow wrote about this commit.
    digest=$(gh api "repos/$R/issues/$n/comments?per_page=100" --jq '.[] | select(.user.login == "github-actions[bot]") | .body' |
      grep -F "**tfbraid plan for commit \`$sha\`.**" | grep -oE 'with the plan digest `sha256:[0-9a-f]{64}`' | grep -oE 'sha256:[0-9a-f]{64}') || digest=""
    [[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || die "no comment offers a plan of $sha"
    start "$n" "$sha" "$digest"
    echo "Then the owner approves approval-trial on the page of the run: Review deployments."
    ;;
  branch-refused)
    # A workflow on a branch that names an environment for main alone. Expected:
    # GitHub does not start the job. If the rule is missing, it waits for the
    # reviewer: do not approve it, reject it.
    branch trial-environment origin/main
    cat >"$work/tree/.github/workflows/trial-environment.yml" <<'END'
name: trial-environment

# Of the trial in e2e/land/README.md, for the branch trial-environment and never
# for main: GitHub is to refuse this job, whose environment admits main alone.
on:
  push:
    branches: [trial-environment]

permissions: {}

jobs:
  refused:
    runs-on: ubuntu-latest
    timeout-minutes: 5
    environment: approval-trial
    steps:
      - run: echo "this job was to be refused"
END
    commit "Trial of an environment: a branch that it does not admit"
    push trial-environment
    ;;
  *) sed -n '2,16p' "$0"; exit 2 ;;
esac
