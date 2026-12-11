#!/usr/bin/env bash
# Signs a draft devsync release and publishes it.
#
# Usage: RELEASE_SIGNING_KEY=<private key file> scripts/sign-release.sh vX.Y.Z
#
# release.yml leaves each release as a draft with devsync.exe and
# checksums.txt (a "# devsync release vX.Y.Z" line and the exe's SHA-256).
# This script:
#   1. finds the one draft release for the tag and keeps its ID, so every
#      later step works on that release even if another draft appears;
#   2. downloads checksums.txt and devsync.exe, and checks that checksums.txt
#      is exactly the header for this tag and one devsync.exe entry;
#   3. builds the tagged commit here, with the same command as release.yml,
#      and goes on only when this exe, the draft's exe and the entry in
#      checksums.txt are the same. So the signature is for what the source
#      of the tag builds to, not for whatever the release workflow uploaded;
#   4. signs the exact bytes of checksums.txt with the Ed25519 private key
#      in the file RELEASE_SIGNING_KEY names (pure Ed25519, 64 raw bytes),
#      and verifies the signature with release-ed25519.pub, the public key
#      that the updater has built in;
#   5. uploads checksums.txt.sig to the draft;
#   6. reads the draft again right before publishing: still a draft, the
#      same tag, exactly the three files, each the one checked above;
#   7. publishes the draft, as latest or, for a tag with a suffix such as
#      v1.2.0-rc1, as a pre-release (never latest), and checks the published
#      files once more.
# Any error before step 7 stops the script, and the release stays a draft.
# Someone with write access could still change the draft between steps 6
# and 7. Such a release would be published, but devsync does not install it:
# the updater checks the signature and the tag itself.
#
# Immutable releases are on: a published release takes no new file, so the
# signature has to go on while the release is a draft.
#
# Needs gh (logged in, with write access to the repository), git, go 1.21 or
# later (GOTOOLCHAIN gets the version that go.mod names), OpenSSL 3 or later,
# sha256sum and cmp. Runs in Git Bash on Windows and on Linux. GH_REPO
# selects another repository (for a test); the default is jeffdafoe/devsync.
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

for tool in gh git go openssl sha256sum cmp; do
    command -v "$tool" > /dev/null || die "$tool is not on PATH"
done

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# The three files of a signed release. The checked copies stay in $WORK.
FILES=(checksums.txt checksums.txt.sig devsync.exe)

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

sha256() {
    local line
    line="$(sha256sum "$1")" || die "cannot hash $1"
    echo "${line:0:64}"
}

# compare_with_release DIR checks that release ID is still a draft for TAG
# with exactly the three files, downloads them into DIR and compares each
# with the copy checked in $WORK.
compare_with_release() {
    local want_draft="$1" dir="$2" state f
    state="$(gh api "repos/$REPO/releases/$ID" \
        --jq '"\(.draft) \(.tag_name) \([.assets[].name] | sort | join(","))"')" ||
        die "cannot read release $ID"
    [ "$state" = "$want_draft $TAG checksums.txt,checksums.txt.sig,devsync.exe" ] ||
        die "release $ID changed: draft, tag and files are now \"$state\""
    mkdir "$dir"
    for f in "${FILES[@]}"; do
        download "$f" "$dir/$f"
        cmp -s "$WORK/$f" "$dir/$f" || die "$f on release $ID is not the one checked"
    done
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

# 2. The files, and the exact shape of checksums.txt: the header line, one
# entry, LF line ends, nothing else.
download checksums.txt "$WORK/checksums.txt"
download devsync.exe "$WORK/devsync.exe"
echo "checksums.txt:"
cat "$WORK/checksums.txt"
mapfile -t lines < "$WORK/checksums.txt"
[ "${#lines[@]}" -eq 2 ] || die "checksums.txt has ${#lines[@]} lines, not 2"
[ "${lines[0]}" = "# devsync release $TAG" ] ||
    die "the first line of checksums.txt is not \"# devsync release $TAG\""
[[ "${lines[1]}" =~ ^([0-9a-f]{64})\ [\ *]devsync\.exe$ ]] ||
    die "the second line of checksums.txt is not one devsync.exe entry"
listed="${BASH_REMATCH[1]}"
printf '%s\n' "${lines[@]}" > "$WORK/checksums.expected"
cmp -s "$WORK/checksums.txt" "$WORK/checksums.expected" ||
    die "checksums.txt has other bytes than its two lines (CR or a missing last line end)"
[ "$(sha256 "$WORK/devsync.exe")" = "$listed" ] ||
    die "the draft's devsync.exe is not the one checksums.txt lists"

# 3. Build the tag here. Keep this the same as the Build step of release.yml.
# The environment is set so that nothing from the signer's own Go settings
# changes the exe. core.autocrlf=false keeps the checkout LF, as release.yml
# does: CRLF would change the embedded ui.html and the build ID.
echo "Building $TAG here to compare"
git -c advice.detachedHead=false clone --quiet --depth 1 --branch "$TAG" \
    -c core.autocrlf=false "https://github.com/$REPO.git" "$WORK/src" ||
    die "cannot clone $TAG"
toolchain="$(sed -n -E 's/^toolchain (go[0-9]+\.[0-9]+(\.[0-9]+)?)$/\1/p' "$WORK/src/go.mod")"
if [ -z "$toolchain" ]; then
    toolchain="$(sed -n -E 's/^go ([0-9]+\.[0-9]+(\.[0-9]+)?)$/go\1/p' "$WORK/src/go.mod")"
fi
[ -n "$toolchain" ] || die "cannot read the Go version from go.mod"
(cd "$WORK/src" &&
    GOTOOLCHAIN="$toolchain" GOFLAGS= GOEXPERIMENT= CGO_ENABLED=0 GOOS=windows GOARCH=amd64 GOAMD64=v1 \
        go build -trimpath -ldflags "-H windowsgui -X main.Version=${TAG#v}" -o "$WORK/built.exe") ||
    die "cannot build $TAG"
built="$(sha256 "$WORK/built.exe")"
[ "$built" = "$listed" ] ||
    die "the exe built here from $TAG ($built, $toolchain) is not the release's ($listed)"
echo "The exe built here from $TAG is the release's exe ($toolchain)."

# 4. Sign, and check the signature before it goes anywhere: a key that does
# not match the updater's public key would make a release nobody can install.
openssl pkeyutl -sign -inkey "$KEY" -rawin -in "$WORK/checksums.txt" -out "$WORK/checksums.txt.sig" ||
    die "signing failed"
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

# 6. The draft as it is now, right before publishing.
compare_with_release true "$WORK/before"
echo "The draft has the three checked files."

# 7. Publish. -F sends true and false as JSON booleans.
case "$TAG" in
    *-*) gh api -X PATCH "repos/$REPO/releases/$ID" -F draft=false -F prerelease=true \
        -f make_latest=false > /dev/null || die "cannot publish release $ID" ;;
    *) gh api -X PATCH "repos/$REPO/releases/$ID" -F draft=false -F prerelease=false \
        -f make_latest=true > /dev/null || die "cannot publish release $ID" ;;
esac

# The release is public from here on, and immutable. A difference now cannot
# be fixed in this release; devsync refuses it if the signature or tag does
# not match, and the next release replaces it.
die() {
    echo "sign-release: $*" >&2
    echo "sign-release: $TAG IS PUBLISHED, but this check failed. Look at the release." >&2
    exit 1
}
compare_with_release false "$WORK/after"
echo "Published $TAG: https://github.com/$REPO/releases/tag/$TAG"
