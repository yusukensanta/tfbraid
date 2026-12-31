#!/usr/bin/env bash
# Pushes the image of a release, which a job before built into an archive, for
# the release workflow (.github/workflows/release.yml).
#
#   push-image.sh <archive> <digest> <repository> <tag>...
#
# The archive is what "docker buildx build --output type=oci" wrote, and the
# digest is the one that the build named for it: of the index, which has every
# platform. Each tag gets all of the archive, unchanged. Nothing is pushed from
# an archive that is not under that digest, and it stops where the registry
# names another digest for a tag after the push of it. A tag that the registry
# had before is moved, as "latest" and the short tags of a release are.
#
# With PUSH_PLAIN=1 the registry is asked without TLS: for a registry of the
# job itself, where the workflow tries this before a release needs it.
#
# Needs skopeo, as GitHub's runners have, and a login where the registry wants
# one: skopeo reads the one of "docker login".
set -euo pipefail

fail() {
  echo "::error::push-image: $1" >&2
  exit 1
}

[ $# -ge 4 ] || fail "usage: push-image.sh <archive> <digest> <repository> <tag>..."
archive=$1 digest=$2 repository=$3
shift 3
[[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || fail "\"$digest\" is not a digest, as sha256: and 64 digits"
[ -r "$archive" ] || fail "cannot read the archive $archive"
for tag; do
  [[ $tag =~ ^[A-Za-z0-9_][A-Za-z0-9_.-]*$ ]] || fail "\"$tag\" is not a tag"
done

plain=()
if [ "${PUSH_PLAIN:-}" = 1 ]; then plain=(--dest-tls-verify=false); fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

held="sha256:$(skopeo inspect --raw "oci-archive:$archive" | sha256sum | cut -d' ' -f1)"
[ "$held" = "$digest" ] || fail "the archive holds $held, and $digest was built: nothing is pushed"

for tag; do
  skopeo copy --all --preserve-digests --digestfile "$work/pushed" "${plain[@]}" \
    "oci-archive:$archive" "docker://$repository:$tag"
  pushed=$(cat "$work/pushed")
  [ "$pushed" = "$digest" ] || fail "$repository:$tag is $pushed now, and $digest was built"
  echo "$repository:$tag is $digest"
done
