#!/usr/bin/env bash
# Prints the tags that the image of a release gets, one on a line, for the
# release workflow (.github/workflows/release.yml).
#
#   image-tags.sh vX.Y.Z < the tags of the repository, one on a line
#
# The lines may be refs as "git ls-remote --tags --refs" prints them, or bare
# names. X.Y.Z is always printed. X.Y is printed if no vX.Y.* among the tags is
# newer, and "latest" if no version at all is. So a run for an older release,
# such as a second run of its workflow after a newer one came out, pushes that
# version again and moves neither "latest" nor "X.Y" back to it.
set -euo pipefail

version=${1:-}
number='(0|[1-9][0-9]*)'
[[ $version =~ ^v$number\.$number\.$number$ ]] || {
  echo "image-tags: \"$version\" is not a version like v1.2.3" >&2
  exit 1
}

versions=$(sed -n 's#^\(.*refs/tags/\)\{0,1\}\(v[0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)$#\2#p')
# The release is of a tag, so the tag is among them. If it is not, the list is
# not what it should be, and nothing is tagged from a list like that.
grep -qxF "$version" <<<"$versions" || {
  echo "image-tags: $version is not among the tags that were given" >&2
  exit 1
}

newest() { sort -V | tail -n 1; }
minor=${version%.*}

echo "${version#v}"
if [ "$(awk -v prefix="$minor." 'index($0, prefix) == 1' <<<"$versions" | newest)" = "$version" ]; then
  echo "${minor#v}"
fi
if [ "$(newest <<<"$versions")" = "$version" ]; then
  echo latest
fi
