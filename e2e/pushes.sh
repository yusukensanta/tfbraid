#!/usr/bin/env bash
# Asks the real GitHub who pushed to the branch of a pull request, with the
# token and the code of an approval (action/approval-pushes.sh), and changes
# nothing. The tests of the action have a stand-in for GitHub: this says
# whether a job may ask, and whether the answer has the form that they expect.
#
# Use: e2e/pushes.sh, with GH_TOKEN, GITHUB_REPOSITORY, and GITHUB_REPOSITORY_ID.
set -euo pipefail

token=${GH_TOKEN:?}
answer=$(mktemp)
trap 'rm -f "$answer"' EXIT
# shellcheck source=action/approval-pushes.sh
. "$(dirname "${BASH_SOURCE[0]}")/../action/approval-pushes.sh"

# The latest pull requests from a branch of this repository.
gh api "repos/$GITHUB_REPOSITORY/pulls?state=all&per_page=30" |
  jq -r --arg repo "${GITHUB_REPOSITORY_ID:?}" '[.[] | select((.head.repo.id | tostring) == $repo)][:5][] |
    "\(.number) \(.head.sha) \(.head.ref | @uri) \(.user.id)"' >"$answer.pulls"
trap 'rm -f "$answer" "$answer.pulls"' EXIT
asked=0 said=0
while read -r number head branch author; do
  asked=$((asked + 1))
  pushed=$(who_pushed "$branch" "$head")
  echo "pull request $number, opened by $author, commit $head: $pushed"
  case $pushed in "ok "[1-9]*) said=$((said + 1)) ;; esac
done <"$answer.pulls"
[ "$asked" -gt 0 ] || { echo "::error::no pull request to ask about"; exit 1; }
# Every one has to be told. Else nobody could be approved there.
[ "$said" = "$asked" ] || { echo "::error::GitHub did not say who pushed for $((asked - said)) of $asked pull requests"; exit 1; }
