#!/usr/bin/env bash
# Decides whether commit SHA on main gets a release, and under which tag.
#
# Usage: auto-release.sh SHA
# Prints one line, also to $GITHUB_OUTPUT when set:
#   tag=vX.Y.Z   release SHA under this tag
#   tag=         no release
#
# The rule: the newest stable v* tag is the last release. SHA gets the next
# patch version when it comes after that tag and changes what devsync.exe is
# built from (exe-inputs.sh). A commit that changes only tests, docs or
# workflows gets no release, so users see no update banner for it. With no
# tag at all, SHA becomes v1.0.0.
#
# A minor or major version is a tag that a person pushes; release.yml
# makes its draft, and the next automatic patch counts up from it. A tag
# whose draft is not signed and published yet still counts.
#
# Needs the full history and the tags (fetch-depth: 0).

set -euo pipefail

SHA="${1:?usage: auto-release.sh SHA}"
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
# shellcheck source=exe-inputs.sh
. "$ROOT/.github/scripts/exe-inputs.sh"

decide() {
    local tag="$1" why="$2"
    echo "$why" >&2
    echo "tag=$tag"
    if [ -n "${GITHUB_OUTPUT:-}" ]; then
        echo "tag=$tag" >> "$GITHUB_OUTPUT"
    fi
    exit 0
}

# Stable tags only: exactly vMAJOR.MINOR.PATCH. sed, not grep, because grep
# exits 1 on no match and that would end the script under pipefail.
last="$(git -C "$ROOT" tag -l 'v*' | sed -n -E '/^v[0-9]+\.[0-9]+\.[0-9]+$/p' | sort -V | tail -n 1)"

if [ -z "$last" ]; then
    decide "v1.0.0" "No release tag yet: $SHA becomes the first release."
fi

if [ "$(git -C "$ROOT" rev-parse "$last^{commit}")" = "$(git -C "$ROOT" rev-parse "$SHA^{commit}")" ]; then
    decide "" "$SHA is $last already."
fi

# Runs can finish out of order. A commit from before the last release must
# never get a higher version than a commit after it.
if ! git -C "$ROOT" merge-base --is-ancestor "$last" "$SHA"; then
    decide "" "$SHA does not come after $last: no release."
fi

rc=0
exe_changed "$last" "$SHA" || rc=$?
case "$rc" in
    0) ;;
    1) decide "" "Nothing that devsync.exe is built from changed since $last: no release." ;;
    *) echo "auto-release.sh: could not compare $last with $SHA" >&2; exit 1 ;;
esac

IFS=. read -r major minor patch <<< "${last#v}"
decide "v$major.$minor.$((patch + 1))" "The exe changed since $last."
