#!/usr/bin/env bash
# Makes the tag of a release and starts the release workflow at it, for the
# workflow "tag" (.github/workflows/tag.yml). All input comes from the
# environment. A tag is public at once, and the Go module proxy keeps what it
# has seen of one, so everything that can be known before is checked before:
#
#   VERSION            the version, as vX.Y.Z
#   PUBLISH            "true" to make the tag; anything else only checks
#   GITHUB_REPOSITORY  owner/name
#   GITHUB_REF         the ref that the workflow runs at: refs/heads/main
#   GITHUB_SHA         the commit that gets the tag
#   GH_TOKEN           for gh
#
# It runs in a checkout of that commit. Needs gh, as GitHub's runners have.
set -euo pipefail

fail() {
  echo "::error title=tag::$1"
  exit 1
}
say() {
  echo "$1"
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then echo "$1" >>"$GITHUB_STEP_SUMMARY"; fi
}

version=${VERSION:-}
repository=$GITHUB_REPOSITORY
commit=$GITHUB_SHA

# No leading zeros: v0.02.1 would be another tag for the version v0.2.1.
number='(0|[1-9][0-9]*)'
[[ $version =~ ^v$number\.$number\.$number$ ]] || fail "the version must look like v1.2.3, and \"$version\" does not"
[[ $commit =~ ^[0-9a-f]{40}$ ]] || fail "\"$commit\" is not a commit"

[ "$GITHUB_REF" = refs/heads/main ] || fail "a release is made from main: start this workflow there, not at $GITHUB_REF"

# The notes are what the release says about itself. Without the file the
# release workflow would make some up from the titles of pull requests.
[ -s "docs/releases/$version.md" ] || fail "docs/releases/$version.md is missing or empty: write the notes of the release first"

tags=$(gh api --paginate "repos/$repository/git/matching-refs/tags/v" --jq '.[].ref') ||
  fail "could not list the tags of $repository"
versions=$(sed -n 's#^refs/tags/\(v[0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)$#\1#p' <<<"$tags")
if grep -qxF "$version" <<<"$versions"; then fail "the tag $version exists already"; fi
# Not behind another release either: the image tag "latest" would move back.
newest=$(printf '%s\n' "$versions" "$version" | sed '/^$/d' | sort -V | tail -n 1)
[ "$newest" = "$version" ] || fail "$version is not newer than $newest, which is released"

# The release workflow runs every test again and publishes only if they pass.
# But the tag itself is public before that, so it goes on a commit that is
# known to pass.
passed=$(gh api "repos/$repository/actions/workflows/verify.yml/runs?head_sha=$commit&status=success&per_page=1" --jq '.total_count') ||
  fail "could not ask whether verify.yml has passed on $commit"
[[ $passed =~ ^[0-9]+$ ]] && [ "$passed" -ge 1 ] ||
  fail "verify.yml has not passed on $commit: start it on main, and start this again when it has passed"

if [ "${PUBLISH:-false}" != true ]; then
  say "Everything is ready for $version on $commit. Nothing was changed: start this again with \"publish\" to make the tag and the release."
  exit 0
fi

gh api --silent -X POST "repos/$repository/git/refs" -f "ref=refs/tags/$version" -f "sha=$commit" ||
  fail "could not make the tag $version"
say "Made the tag $version on $commit."
# A tag that a workflow makes starts no workflow by itself.
gh api --silent -X POST "repos/$repository/actions/workflows/release.yml/dispatches" -f "ref=refs/tags/$version" ||
  fail "the tag $version exists now, but the release workflow could not be started. Start release.yml at the tag by hand; do not start this workflow again"
say "Started the release workflow at $version. It tests the commit again and publishes if that passes."
