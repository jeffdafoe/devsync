#!/usr/bin/env bash
# Weekly check for things that Dependabot does not watch.
#
# Dependabot plus dependabot-auto-merge.yml keeps Go modules and Actions
# current for patch and minor updates. This script covers the rest:
#   - the Go toolchain line in go.mod, which nothing else bumps
#   - Dependabot PRs that wait for a person (majors are not auto-merged)
#   - Go dependencies with a newer major module path, which Dependabot never
#     offers because a new major is a new import path (sftp -> sftp/v2)
#   - changes on main that no release carries yet. Users get devsync from
#     releases/latest (the download and the in-app update), so a change
#     reaches nobody until someone pushes a v* tag.
#
# Usage: stale-pins.sh [report|issue]
#   report  print the report (and write it to the step summary in CI). Default.
#   issue   also open, update or close the one open issue labelled stale-pins.
#
# A stale pin is a finding, not a failure: the run stays green and the issue
# carries the list. The run fails only when a check cannot complete (a source
# is down, a pin cannot be read), and then it leaves the issue alone, so an
# outage can never close an issue whose pins are still stale.
#
# Needs bash, curl, jq, git, GNU date/sed/sort and an authenticated gh
# (GH_TOKEN). The release check needs the full history and the tags
# (fetch-depth: 0).

set -euo pipefail
# An unexpected exit under set -e would end the run with no report and no
# reason. Say so on the way out. REPORT_PRINTED is set once the report is out.
REPORT_PRINTED=""
trap 'rc=$?; if [ "$rc" -ne 0 ] && [ -z "$REPORT_PRINTED" ]; then echo "stale-pins.sh: stopped with exit $rc before the report was printed" >&2; fi' EXIT

MODE="${1:-report}"
case "$MODE" in
    report|issue) ;;
    *) echo "usage: $0 [report|issue]" >&2; exit 2 ;;
esac

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
REPO="${GITHUB_REPOSITORY:-jeffdafoe/devsync}"
LABEL="stale-pins"
ISSUE_TITLE="Stale version pins"
DEPENDABOT_MAX_AGE_DAYS=14

TODAY="$(date -u +%F)"

findings=()
errors=()

finding() {
    findings+=("$1")
}

error() {
    errors+=("$1")
}

fetch() {
    curl -fsSL --retry 2 --max-time 30 "$1"
}

# True when version $1 sorts before version $2.
version_lt() {
    [ "$1" != "$2" ] && [ "$(printf '%s\n%s\n' "$1" "$2" | sort -V | head -n 1)" = "$1" ]
}

check_go_toolchain() {
    local latest pinned
    if ! latest="$(fetch 'https://go.dev/dl/?mode=json' | jq -r '[.[] | select(.stable)][0].version // empty | ltrimstr("go")')" || [ -z "$latest" ]; then
        error "Go: could not read the latest stable release from go.dev."
        return
    fi
    pinned="$(sed -n 's/^toolchain go//p' "$ROOT/go.mod")"
    if [ -z "$pinned" ]; then
        error "Go toolchain: could not read the toolchain line from \`go.mod\`."
        return
    fi
    if version_lt "$pinned" "$latest"; then
        finding "**Go toolchain**: \`go.mod\` pins $pinned. The latest stable release is $latest."
    fi
}

check_dependabot_prs() {
    local cutoff prs limit=200
    cutoff="$(date -u -d "-${DEPENDABOT_MAX_AGE_DAYS} days" +%FT%TZ)"
    # The age filter runs on the server, so the limit applies only to old PRs.
    # dependabot.yml caps open PRs far below it; a full page still means the
    # list may be cut short, and that is an error rather than a clean result.
    if ! prs="$(gh pr list -R "$REPO" --author app/dependabot --state open --limit "$limit" \
        --search "created:<$cutoff" --json number,title,createdAt,url \
        --jq ".[] | \"[#\(.number)](\(.url)) \(.title) (open since \(.createdAt[0:10]))\"")"; then
        error "Dependabot: could not list open pull requests."
        return
    fi
    if [ "$(printf '%s\n' "$prs" | grep -c .)" -ge "$limit" ]; then
        error "Dependabot: $limit or more old PRs are open, so the list may be incomplete."
        return
    fi
    local pr
    while IFS= read -r pr; do
        if [ -n "$pr" ]; then
            finding "**Dependabot PR waiting more than $DEPENDABOT_MAX_AGE_DAYS days**: $pr"
        fi
    done <<< "$prs"
}

# Direct requirements of a go.mod (read from stdin) as "path version" lines.
direct_requires() {
    awk '
        /^require \(/ { block = 1; next }
        block && /^\)/ { block = 0; next }
        block && NF >= 2 && !/\/\/ indirect/ { print $1, $2 }
        /^require [^(]/ && !/\/\/ indirect/ { print $2, $3 }
    '
}

# Module path of the next major version, or nothing when there is none to look
# for. A v0 module goes to v1 at the same path, and Dependabot offers that one.
next_major_path() {
    local path="$1" version="$2"
    case "$version" in
        v0.*|*+incompatible) return ;;
    esac
    if [[ "$path" =~ ^(gopkg\.in/.+)\.v([0-9]+)$ ]]; then
        echo "${BASH_REMATCH[1]}.v$((BASH_REMATCH[2] + 1))"
    elif [[ "$path" =~ ^(.+)/v([0-9]+)$ ]] && [ "${BASH_REMATCH[2]}" -ge 2 ]; then
        echo "${BASH_REMATCH[1]}/v$((BASH_REMATCH[2] + 1))"
    else
        echo "$path/v2"
    fi
}

# Asks the module proxy whether the next major path has a tagged stable release.
# Only N+1 is probed. A module that skips a major (v5 straight to v7) is missed.
check_go_majors() {
    local path version next escaped code stable
    local body
    body="$(mktemp)"
    while read -r path version; do
        next="$(next_major_path "$path" "$version")"
        if [ -z "$next" ]; then
            continue
        fi
        # The proxy wants upper-case letters escaped as "!" plus lower case.
        escaped="$(printf '%s' "$next" | sed -E 's/([A-Z])/!\L\1/g')"
        # Without -f, curl exits non-zero only when the transfer itself fails.
        # That can happen after a 200 header, and a cut-off list must not pass.
        if ! code="$(curl -sS -o "$body" -w '%{http_code}' --retry 2 --max-time 30 "https://proxy.golang.org/$escaped/@v/list")"; then
            error "Go modules: could not download the version list for \`$next\`."
            continue
        fi
        case "$code" in
            200)
                stable="$(grep -v -- '-' "$body" | sort -V | tail -n 1 || true)"
                if [ -n "$stable" ]; then
                    finding "**Go module major**: \`go.mod\` requires \`$path\` $version. \`$next\` is out ($stable). The upgrade changes the import path, so Dependabot does not offer it."
                fi
                ;;
            404|410)
                ;;
            *)
                error "Go modules: the module proxy answered HTTP ${code:-none} for \`$next\`."
                ;;
        esac
    done < <(direct_requires < "$ROOT/go.mod")
    rm -f "$body"
}

# What of go.mod goes into the exe: the go and toolchain lines and the direct
# requirements. The indirect ones all come from the govulncheck tool line,
# which Dependabot bumps weekly and which is not in the exe.
go_mod_build_view() {
    local rev="$1" text
    if ! text="$(git -C "$ROOT" show "$rev:go.mod")"; then
        return 1
    fi
    printf '%s\n' "$text" | sed -n -E '/^(go|toolchain) /p'
    printf '%s\n' "$text" | direct_requires | sort
}

# Flags commits after the latest release that change what the exe is built
# from. Before the first release there is nothing to compare, so it is silent.
check_unreleased() {
    local tag view_err count commits old_view new_view
    view_err="$(mktemp)"
    if ! tag="$(gh api "repos/$REPO/releases/latest" --jq .tag_name 2>"$view_err")"; then
        if grep -q "Not Found" "$view_err"; then
            rm -f "$view_err"
            return
        fi
        rm -f "$view_err"
        error "Release: could not read the latest release."
        return
    fi
    rm -f "$view_err"
    if ! git -C "$ROOT" rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
        error "Release: tag \`$tag\` of the latest release is not in this checkout."
        return
    fi
    # The page, the code (not the tests) and the icon resource.
    if ! commits="$(git -C "$ROOT" log --format='`%h` %s' "$tag..HEAD" -- \
        '*.go' ':(exclude)*_test.go' ui.html rsrc_windows_amd64.syso)"; then
        error "Release: could not list the commits since \`$tag\`."
        return
    fi
    if ! old_view="$(go_mod_build_view "$tag")" || ! new_view="$(go_mod_build_view HEAD)"; then
        error "Release: could not read \`go.mod\` at \`$tag\` or at HEAD."
        return
    fi
    count="$(printf '%s\n' "$commits" | grep -c . || true)"
    if [ "$count" -gt 0 ]; then
        # sed, not head: head exits early and the writer's SIGPIPE would end
        # the script under pipefail.
        local list
        list="$(printf '%s\n' "$commits" | sed -n '1,10p' | paste -sd';' - | sed 's/;/; /g')"
        if [ "$count" -gt 10 ]; then
            list+="; and $((count - 10)) more"
        fi
        finding "**Unreleased changes**: $count commit(s) since \`$tag\`, the latest release, change what devsync.exe is built from: $list. Push a new \`v*\` tag to ship them."
    elif [ "$old_view" != "$new_view" ]; then
        finding "**Unreleased changes**: the Go toolchain or a direct dependency in \`go.mod\` changed since \`$tag\`, the latest release. Push a new \`v*\` tag to ship it."
    fi
}

check_go_toolchain
check_dependabot_prs
check_go_majors
check_unreleased

report="$(mktemp)"
{
    echo "## $ISSUE_TITLE"
    echo
    if [ "${#findings[@]}" -eq 0 ] && [ "${#errors[@]}" -gt 0 ]; then
        echo "No stale pins in the checks that completed."
    elif [ "${#findings[@]}" -eq 0 ]; then
        echo "All pins are current."
    else
        echo "These items are behind and need a person."
        echo
        printf -- '- %s\n' "${findings[@]}"
    fi
    if [ "${#errors[@]}" -gt 0 ]; then
        echo
        echo "### The check could not complete"
        echo
        printf -- '- %s\n' "${errors[@]}"
    fi
    echo
    echo "---"
    run=""
    if [ -n "${GITHUB_RUN_ID:-}" ]; then
        run=" ([run](${GITHUB_SERVER_URL}/${GITHUB_REPOSITORY}/actions/runs/${GITHUB_RUN_ID}))"
    fi
    echo "Checked on $TODAY by \`.github/workflows/stale-pins.yml\`$run."
} > "$report"

cat "$report"
REPORT_PRINTED=1
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    cat "$report" >> "$GITHUB_STEP_SUMMARY"
fi

if [ "${#errors[@]}" -gt 0 ]; then
    rm -f "$report"
    exit 1
fi

if [ "$MODE" = "issue" ]; then
    number="$(gh issue list -R "$REPO" --label "$LABEL" --state open --limit 1 --json number --jq '.[0].number // empty')"
    if [ "${#findings[@]}" -gt 0 ]; then
        if [ -n "$number" ]; then
            gh issue edit "$number" -R "$REPO" --body-file "$report"
        else
            gh label create "$LABEL" -R "$REPO" --color FBCA04 \
                --description "Version pins behind the latest release" --force
            gh issue create -R "$REPO" --title "$ISSUE_TITLE" --label "$LABEL" --body-file "$report"
        fi
    elif [ -n "$number" ]; then
        gh issue close "$number" -R "$REPO" --comment "All pins are current as of $TODAY."
    fi
fi

rm -f "$report"
