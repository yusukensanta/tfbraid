#!/usr/bin/env bash
# Installs tfbraid for the GitHub Action (action.yml) from a release, if the
# commit that the workflow pins is the commit of one. That commit is what the
# user reviewed, so a downloaded binary is installed only when its attestation
# proves that .github/workflows/release.yml built it from exactly that commit.
# In every other case nothing is installed and the action builds from source,
# which is why nothing here fails the step.
#
# In:  BIN_DIR            the binary goes to $BIN_DIR/tfbraid
#      ACTION_REPOSITORY  owner/repo of the action
#      ACTION_REF         what the workflow pins; empty for a local action
#      GH_TOKEN           for gh
#      INPUT_ISOLATE      true: without the settings of git that the user has
# Out: installed=true in $GITHUB_OUTPUT, when it was installed
#
# Needs git, curl, tar, and gh, as GitHub's runners have. It runs on macOS too:
# bash 3.2, the BSD tools, and no timeout.
set -euo pipefail

work=""
trap '[ -z "$work" ] || rm -rf "$work"' EXIT

# No release fits: this is as it should be.
build_from_source() {
  echo "tfbraid: $1: building from source"
  exit 0
}

# Something failed. The text is always one from this file, never one that a
# server sent.
refuse() {
  echo "::warning title=tfbraid::The release of the pinned commit was not used: $1. Building from source at the pinned commit instead."
  exit 0
}

# Runs a command whose output can contain text from a server. Until the token
# is printed, the runner takes none of it for a workflow command. Everything
# goes to one stream, as the runner does not keep the order of two.
guarded() {
  local token code=0
  token=$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')
  echo "::stop-commands::$token"
  "$@" 2>&1 || code=$?
  echo "::$token::"
  return "$code"
}

# A service that does not answer must not hold up the job.
limited() {
  if command -v timeout >/dev/null; then timeout 120 "$@"; else "$@"; fi
}

# What the scripts share is beside this one. Its directory is found without
# another program.
here=${BASH_SOURCE[0]%/*}
[ "$here" != "${BASH_SOURCE[0]}" ] || here=.
[ -r "$here/shared.sh" ] || refuse "the action is not complete, action/shared.sh is missing"
# shellcheck source=action/shared.sh
. "$here/shared.sh"

# Only gh needs the token.
gh_token=${GH_TOKEN:-}
unset GH_TOKEN

repository=${ACTION_REPOSITORY:-}
ref=${ACTION_REF:-}
if [ -z "$repository" ] || [ -z "$ref" ]; then
  build_from_source "the action is not used from a repository at a commit"
fi
[ "${GITHUB_SERVER_URL:-}" = https://github.com ] || build_from_source "releases are on github.com only"
matches "$repository" '^[0-9A-Za-z_.-]+/[0-9A-Za-z_.-]+$' || build_from_source "the name of the repository has an unexpected form"
case ${RUNNER_OS:-} in
  Linux) os=linux ;;
  macOS) os=darwin ;;
  *) build_from_source "there is no download for this operating system" ;;
esac
case ${RUNNER_ARCH:-} in
  X64) arch=amd64 ;;
  ARM64) arch=arm64 ;;
  *) build_from_source "there is no download for this architecture" ;;
esac

# On the same file system as BIN_DIR, so that the last step is a rename.
work=$(mktemp -d "$RUNNER_TEMP/tfbraid-install.XXXXXX")

# action/inputs.sh has seen that no settings are in the checkout, but settings
# can include others that are, and tfbraid, which looks at those, is not here
# yet. Where they are needed, as for a proxy, the action builds from source.
if [ "${INPUT_ISOLATE:-false}" = true ]; then
  export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
fi

# In the new directory, where git finds no repository: the settings and the
# credentials of the user's checkout have no part in this.
list_tags() {
  GIT_TERMINAL_PROMPT=0 limited git -C "$work" ls-remote --tags "https://github.com/$repository" >"$work/tags"
}
guarded list_tags || refuse "its tags could not be read"

# Prints the commit that a tag points at. An annotated tag has two lines: the
# tag itself, and with ^{} the commit.
commit_of() {
  local hash name commit=""
  while IFS=$'\t' read -r hash name; do
    case $name in
      "refs/tags/$1") commit=${commit:-$hash} ;;
      "refs/tags/$1^{}") commit=$hash ;;
    esac
  done <"$work/tags"
  printf '%s' "$commit"
}

is_commit='^[0-9a-f]{40}$'
is_release='^v[0-9]+\.[0-9]+\.[0-9]+$'
if matches "$ref" "$is_commit"; then commit=$ref; else commit=$(commit_of "$ref"); fi
matches "$commit" "$is_commit" || build_from_source "the action is pinned to neither a commit nor a tag"

tag=""
if matches "$ref" "$is_release"; then
  tag=$ref
else
  while IFS=$'\t' read -r _ name; do
    name=${name#refs/tags/}
    if matches "$name" "$is_release" && [ "$(commit_of "$name")" = "$commit" ]; then
      tag=$name
      break
    fi
  done <"$work/tags"
fi
[ -n "$tag" ] || build_from_source "the pinned commit has no release"

# The names are those that .github/workflows/release.yml gives.
name="tfbraid_${tag#v}_${os}_${arch}"
archive="$name.tar.gz"

command -v gh >/dev/null || refuse "gh is not installed, which verifies the attestation"

# Leaves the HTTP status in $work/status.
download() {
  curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
    --connect-timeout 15 --max-time 60 --retry 2 --write-out '%{http_code}' \
    --output "$work/$1" "https://github.com/$repository/releases/download/$tag/$1" >"$work/status"
}
echo "tfbraid: the pinned commit $commit is the release $tag: downloading $archive"
if ! guarded download checksums.txt; then
  # A tag whose release is not published yet, or a copy of the repository.
  [ "$(cat "$work/status")" != 404 ] || build_from_source "the tag $tag has no release"
  refuse "checksums.txt could not be downloaded"
fi
guarded download "$archive" || refuse "the archive could not be downloaded"

sha256() {
  if command -v sha256sum >/dev/null; then sha256sum <"$1"; else shasum -a 256 <"$1"; fi | cut -d ' ' -f 1
}
want=$(awk -v name="$archive" '$2 == name { print $1 }' "$work/checksums.txt") || want=""
got=$(sha256 "$work/$archive") || got=""
matches "$want" '^[0-9a-f]{64}$' || refuse "checksums.txt does not name the archive"
[ "$got" = "$want" ] || refuse "the checksum of the archive is wrong"

# The checksums come from where the archive does, so they show only that the
# download is whole. This shows who built it, and from what: with the commit
# in it, neither a moved tag nor a replaced file gets through.
attested() {
  GH_TOKEN=$gh_token limited gh attestation verify "$work/$archive" \
    --hostname github.com \
    --repo "$repository" \
    --signer-workflow "$repository/.github/workflows/release.yml" \
    --source-digest "$commit" \
    --source-ref "refs/tags/$tag" \
    --deny-self-hosted-runners
}
guarded attested || refuse "the attestation of the archive could not be verified"

# One file, by way of standard output: no path in the archive is followed.
mkdir "$work/bin"
unpack() {
  tar -C "$work/bin" -xzOf - "$name/tfbraid" <"$work/$archive" >"$work/bin/tfbraid"
}
if ! guarded unpack || ! [ -s "$work/bin/tfbraid" ]; then refuse "the archive has no binary"; fi
chmod 755 "$work/bin/tfbraid"

version=$(limited "$work/bin/tfbraid" version 2>/dev/null) || version=""
[ "$version" = "tfbraid $tag" ] || refuse "the binary does not say that it is of this release"

# Last, and as a rename: action.yml runs whatever is at this path.
mkdir -p "$BIN_DIR"
mv -f "$work/bin/tfbraid" "$BIN_DIR/tfbraid"
echo "installed=true" >>"$GITHUB_OUTPUT"
echo "tfbraid: installed the verified binary of $tag"
