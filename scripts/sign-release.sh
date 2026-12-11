#!/usr/bin/env bash
# Signs a draft devsync release and publishes it.
#
# Usage: RELEASE_SIGNING_KEY=<private key file> scripts/sign-release.sh vX.Y.Z
#
# release.yml leaves each release as a draft with devsync.exe and
# checksums.txt. This script:
#   1. finds the one draft release for the tag and keeps its ID, so every
#      later step works on that release even if another draft appears;
#   2. downloads checksums.txt and devsync.exe and checks the exe against
#      checksums.txt;
#   3. signs the exact bytes of checksums.txt with the Ed25519 private key
#      in the file RELEASE_SIGNING_KEY names (pure Ed25519, 64 raw bytes);
#   4. verifies that signature with release-ed25519.pub, the public key that
#      the updater has built in;
#   5. uploads checksums.txt.sig to the draft, downloads both files again and
#      verifies what GitHub now serves;
#   6. publishes the draft: as latest, or as a pre-release (never latest) for
#      a tag with a suffix such as v1.2.0-rc1.
# Any error before step 6 stops the script, and the release stays a draft.
# Immutable releases are on: a published release takes no new file, so the
# signature has to go on while the release is a draft.
#
# Needs gh (logged in, with write access to the repository), OpenSSL 3 or
# later, sha256sum and cmp. Runs in Git Bash on Windows and on Linux.
# GH_REPO selects another repository (for a test); the default is
# jeffdafoe/devsync.
#
# Only openssl reads the private key. The script never prints, copies or
# uploads it.

set -euo pipefail

die() {
    echo "sign-release: $*" >&2
    echo "sign-release: stopped. This run published nothing." >&2
    exit 1
}

[ $# -eq 1 ] || die "usage: RELEASE_SIGNING_KEY=<private key file> $0 vX.Y.Z"
TAG="$1"
# The tag goes into jq filters below, so only this format is accepted.
[[ "$TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] ||
    die "$TAG is not a release tag (vX.Y.Z or vX.Y.Z-suffix)"

KEY="${RELEASE_SIGNING_KEY:-}"
[ -n "$KEY" ] || die "RELEASE_SIGNING_KEY is not set: set it to the path of the private key file"
[ -f "$KEY" ] && [ -r "$KEY" ] || die "RELEASE_SIGNING_KEY: no readable file at $KEY"

REPO="${GH_REPO:-jeffdafoe/devsync}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PUB="$ROOT/release-ed25519.pub"
[ -f "$PUB" ] || die "no public key at $PUB"

for tool in gh openssl sha256sum cmp; do
    command -v "$tool" > /dev/null || die "$tool is not on PATH"
done

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# asset_id NAME prints the ID of the asset NAME of release ID, or nothing.
asset_id() {
    gh api "repos/$REPO/releases/$ID" --jq ".assets[] | select(.name == \"$1\") | .id"
}

# download NAME FILE writes the asset NAME of release ID to FILE.
download() {
    local id
    id="$(asset_id "$1")" || die "cannot read the assets of release $ID"
    [ -n "$id" ] || die "release $TAG has no $1"
    gh api -H "Accept: application/octet-stream" "repos/$REPO/releases/assets/$id" > "$2" ||
        die "cannot download $1"
}

# verify CHECKSUMS SIG checks SIG against the exact bytes of CHECKSUMS with
# the committed public key.
verify() {
    local size
    size="$(wc -c < "$2")"
    [ "$((size))" -eq 64 ] || die "$2 is $((size)) bytes, not 64"
    openssl pkeyutl -verify -pubin -inkey "$PUB" -rawin -in "$1" -sigfile "$2" > /dev/null ||
        die "the signature does not verify with $PUB"
}

# 1. The draft. GET /releases/tags/TAG never returns a draft, so the list is
# searched. Each line is "<id> <draft>".
echo "Looking for the draft release $TAG in $REPO"
releases="$(gh api --paginate "repos/$REPO/releases?per_page=100" \
    --jq ".[] | select(.tag_name == \"$TAG\") | \"\(.id) \(.draft)\"")" ||
    die "cannot list the releases of $REPO"
# sed, not grep -q: grep -q can exit before printf is done, and pipefail
# would turn that into a failure.
published="$(printf '%s\n' "$releases" | sed -n 's/ false$//p')"
[ -z "$published" ] || die "$TAG is already published. A published release takes no new file."
drafts="$(printf '%s\n' "$releases" | sed -n 's/ true$//p')"
count="$(printf '%s' "$drafts" | grep -c . || true)"
[ "$count" -ne 0 ] || die "no draft release for $TAG. release.yml makes it."
[ "$count" -eq 1 ] || die "$count draft releases for $TAG. Delete all but one."
ID="$drafts"
echo "Draft release ID $ID"

# 2. The files, and the exe against checksums.txt.
download checksums.txt "$WORK/checksums.txt"
download devsync.exe "$WORK/devsync.exe"
echo "checksums.txt:"
cat "$WORK/checksums.txt"
(cd "$WORK" && sha256sum --strict -c checksums.txt) ||
    die "devsync.exe does not match checksums.txt"

# 3. Sign.
openssl pkeyutl -sign -inkey "$KEY" -rawin -in "$WORK/checksums.txt" -out "$WORK/checksums.txt.sig" ||
    die "signing failed"

# 4. Check the signature before it goes anywhere: a key that does not match
# the updater's public key would make a release that nobody can install.
verify "$WORK/checksums.txt" "$WORK/checksums.txt.sig"
echo "The signature verifies with $(basename "$PUB")."

# 5. Upload. A signature from an earlier run that stopped is replaced. The
# upload goes to the URL of release ID, not to "the release for TAG".
old="$(asset_id checksums.txt.sig)" || die "cannot read the assets of release $ID"
if [ -n "$old" ]; then
    gh api -X DELETE "repos/$REPO/releases/assets/$old" > /dev/null ||
        die "cannot delete the old checksums.txt.sig"
fi
upload_url="$(gh api "repos/$REPO/releases/$ID" --jq .upload_url)" ||
    die "cannot read the upload URL of release $ID"
# upload_url ends in a URI template, "{?name,label}".
gh api -X POST "${upload_url%%\{*}?name=checksums.txt.sig" \
    -H "Content-Type: application/octet-stream" \
    --input "$WORK/checksums.txt.sig" --jq .name > /dev/null ||
    die "cannot upload checksums.txt.sig"

# What GitHub serves now must be the bytes that were signed and checked.
mkdir "$WORK/served"
download checksums.txt "$WORK/served/checksums.txt"
download checksums.txt.sig "$WORK/served/checksums.txt.sig"
cmp -s "$WORK/checksums.txt" "$WORK/served/checksums.txt" ||
    die "checksums.txt on the draft changed during signing"
cmp -s "$WORK/checksums.txt.sig" "$WORK/served/checksums.txt.sig" ||
    die "the uploaded checksums.txt.sig differs from the signed one"
verify "$WORK/served/checksums.txt" "$WORK/served/checksums.txt.sig"
echo "The draft has checksums.txt.sig, and it verifies."

# 6. Publish. -F sends true and false as JSON booleans.
case "$TAG" in
    *-*) gh api -X PATCH "repos/$REPO/releases/$ID" -F draft=false -F prerelease=true \
        -f make_latest=false > /dev/null || die "cannot publish release $ID" ;;
    *) gh api -X PATCH "repos/$REPO/releases/$ID" -F draft=false -F prerelease=false \
        -f make_latest=true > /dev/null || die "cannot publish release $ID" ;;
esac
state="$(gh api "repos/$REPO/releases/$ID" --jq '"\(.draft) \(.html_url)"')"
[ "${state%% *}" = false ] || die "release $ID is still a draft after the publish call"
echo "Published $TAG: ${state#* }"
