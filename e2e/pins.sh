#!/usr/bin/env bash
# Checks that each action that the given files pin is at the commit that the tag
# of the version beside it names:
#
#   uses: owner/repository@<commit> # v1.2.3
#
# It asks GitHub for the tag and fetches nothing else. An example that leaves
# the commit to the reader, "@<full commit SHA>", is passed over.
set -euo pipefail

export GIT_TERMINAL_PROMPT=0
failed=0 checked=0
fail() {
  echo "::error::$1"
  failed=1
}

[ $# -gt 0 ] || { echo "usage: e2e/pins.sh <file>..." >&2; exit 2; }
for file; do [ -r "$file" ] || { echo "cannot read $file" >&2; exit 2; }; done

pin='^([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)(/[A-Za-z0-9_./-]+)?@([0-9a-f]{40}) # (v[0-9]+\.[0-9]+\.[0-9]+)$'
while IFS= read -r use; do
  case $use in *"@<full commit SHA>") continue ;; esac
  if ! [[ $use =~ $pin ]]; then
    fail "not pinned to a commit with its version beside it: $use"
    continue
  fi
  repository=${BASH_REMATCH[1]} commit=${BASH_REMATCH[3]} version=${BASH_REMATCH[4]}
  if ! refs=$(git ls-remote "https://github.com/$repository" "refs/tags/$version" "refs/tags/$version^{}"); then
    fail "$repository could not be asked for its tag $version"
    continue
  fi
  # An annotated tag is an object of its own, and the line with ^{} has its commit.
  tagged=$(awk -v tag="refs/tags/$version" '$2 == tag "^{}" { peeled = $1 } $2 == tag { plain = $1 } END { print peeled ? peeled : plain }' <<<"$refs")
  if [ -z "$tagged" ]; then
    fail "$repository has no tag $version, and $commit is pinned as that version"
  elif [ "$tagged" != "$commit" ]; then
    fail "$repository: the tag $version names the commit $tagged, and $commit is pinned as that version"
  else
    echo "$repository $version is $commit"
    checked=$((checked + 1))
  fi
done < <(sed -nE 's/^[[:space:]]*(- )?uses:[[:space:]]+//p' "$@" | sed -E 's/[[:space:]]+$//' | sort -u)

[ "$checked" -gt 0 ] || fail "no pinned action was found and checked"
exit "$failed"
