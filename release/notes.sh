#!/usr/bin/env bash
# Puts the notes of a release from the repository on its page, and the version as
# its title, for the workflow
# "notes" (.github/workflows/notes.yml). All input comes from the environment:
#
#   VERSION            the version, as vX.Y.Z
#   PUBLISH            "true" to replace both; anything else only shows it
#   GITHUB_REPOSITORY  owner/name
#   GITHUB_REF         the ref that the workflow runs at: refs/heads/main
#   GH_TOKEN           for gh
#
# It runs in a checkout of main. Needs gh, as GitHub's runners have.
set -euo pipefail

fail() {
  echo "::error title=notes::$1"
  exit 1
}
say() {
  echo "$1"
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then echo "$1" >>"$GITHUB_STEP_SUMMARY"; fi
}

version=${VERSION:-}
repository=$GITHUB_REPOSITORY

number='(0|[1-9][0-9]*)'
[[ $version =~ ^v$number\.$number\.$number$ ]] || fail "the version must look like v1.2.3, and \"$version\" does not"
# What is on main was reviewed. What another branch has was not.
[ "$GITHUB_REF" = refs/heads/main ] || fail "the notes are taken from main: start this workflow there, not at $GITHUB_REF"
notes=docs/releases/$version.md
[ -s "$notes" ] || fail "$notes is missing or empty"

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

# The text of a release, with the line ends of the file: a page that was edited
# in the browser has others, and one at the end or none.
text() { printf '%s\n' "$(jq -r '.body // ""' "$1" | tr -d '\r')"; }

# Everything about the release but its text and its title, to see afterwards that it is as
# it was.
rest='[.id, .tag_name, .target_commitish, .draft, .prerelease, .published_at, ([.assets[] | [.id, .name, .size]] | sort)] | tojson'
gh api "repos/$repository/releases/tags/$version" >"$work/before.json" ||
  fail "could not read the release $version: is there one?"
id=$(jq -r .id "$work/before.json")
[[ $id =~ ^[0-9]+$ ]] || fail "the answer about the release $version has no ID"
text "$work/before.json" >"$work/old.md"

titled() { [ "$(jq -r '.name // ""' "$1")" = "$version" ]; }

if diff -q "$work/old.md" "$notes" >/dev/null && titled "$work/before.json"; then
  say "The page of $version has the text of $notes and its title already. Nothing was changed."
  exit 0
fi
# The log keeps the old text this way. The text may have lines that the runner
# would take for commands, so it is told not to look for any.
pause=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
echo "::stop-commands::$pause"
diff -u --label "the page of $version" --label "$notes" "$work/old.md" "$notes" || true
titled "$work/before.json" || jq -r '"The title is \(.name // "" | tojson)."' "$work/before.json"
echo "::$pause::"

if [ "${PUBLISH:-false}" != true ]; then
  say "The page of $version differs from $notes, or its title is not the version. Nothing was changed: start this again with \"publish\" to replace them."
  exit 0
fi

gh api -X PATCH "repos/$repository/releases/$id" -F "body=@$notes" -f "name=$version" >"$work/after.json" ||
  fail "could not replace the text of the release $version"
text "$work/after.json" >"$work/new.md"
diff -q "$work/new.md" "$notes" >/dev/null ||
  fail "the page of $version does not have the text of $notes after the change: look at it"
titled "$work/after.json" || fail "the title of the release $version is not the version after the change: look at it"
[ "$(jq -r "$rest" "$work/before.json")" = "$(jq -r "$rest" "$work/after.json")" ] ||
  fail "something besides the text and the title of the release $version changed: look at it"
say "The page of $version has the text of $notes and its title now. The old ones are in the log of this run."
