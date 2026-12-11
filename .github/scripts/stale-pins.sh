#!/usr/bin/env bash
# Weekly check for things that Dependabot does not watch.
#
# Dependabot plus dependabot-auto-merge.yml keeps Go modules and Actions
# current for patch and minor updates. This script covers the rest:
#   - the Go toolchain line in go.mod, which nothing else bumps
#   - Dependabot PRs that wait for a person (majors are not auto-merged)
#   - Go dependencies with a newer major module path, which Dependabot never
#     offers because a new major is a new import path (sftp -> sftp/v2)
#   - changes on main that no release carries yet. auto-release.yml makes a
#     draft release of each commit that changes the exe, so a finding here
#     means that it failed or was skipped, or that a draft waits to be signed
#     and published (scripts/sign-release.sh). Users get devsync from
#     releases/latest (the download and the in-app update).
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
# Every finding has a stable ID, shown in the report. A finding someone has
# decided to live with goes in .github/stale-pins-accepted with a review date
# (LLM-1093): until that date it is listed as accepted and does not keep the
# issue open.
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
# EXE_PATHSPEC, direct_requires and go_mod_build_view: what the exe is built
# from, shared with auto-release.sh.
# shellcheck source=exe-inputs.sh
. "$ROOT/.github/scripts/exe-inputs.sh"
REPO="${GITHUB_REPOSITORY:-jeffdafoe/devsync}"
LABEL="stale-pins"
ISSUE_TITLE="Stale version pins"
ACCEPTED_FILE=".github/stale-pins-accepted"
DEPENDABOT_MAX_AGE_DAYS=14

TODAY="$(date -u +%F)"

findings=()
finding_ids=()
accepted=()
errors=()

# finding ID TEXT
# ID names the finding the same way every week (it carries no version), so an
# entry in ACCEPTED_FILE keeps matching while the latest release moves on.
# It carries no location either: the copies of one pin, and one module
# required in more than one go.mod, share an ID, so one entry accepts them
# all. They are one decision and are upgraded together.
finding() {
    finding_ids+=("$1")
    findings+=("$2 ID: \`$1\`.")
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

# $1 with leading and trailing whitespace removed.
trim() {
    local s="$1"
    s="${s#"${s%%[![:space:]]*}"}"
    s="${s%"${s##*[![:space:]]}"}"
    printf '%s' "$s"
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
        finding "go-toolchain" "**Go toolchain**: \`go.mod\` pins $pinned. The latest stable release is $latest."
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
        if [ -z "$pr" ]; then
            continue
        fi
        if [[ "$pr" =~ ^\[#([0-9]+)\] ]]; then
            finding "dependabot #${BASH_REMATCH[1]}" "**Dependabot PR waiting more than $DEPENDABOT_MAX_AGE_DAYS days**: $pr"
        else
            error "Dependabot: cannot read the PR number from \`$pr\`."
        fi
    done <<< "$prs"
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
                    finding "go-major $next" "**Go module major**: \`go.mod\` requires \`$path\` $version. \`$next\` is out ($stable). The upgrade changes the import path, so Dependabot does not offer it."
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
    if ! commits="$(git -C "$ROOT" log --format='`%h` %s' "$tag..HEAD" -- "${EXE_PATHSPEC[@]}")"; then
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
        finding "unreleased" "**Unreleased changes**: $count commit(s) since \`$tag\`, the latest release, change what devsync.exe is built from: $list. Sign and publish a draft that carries them (\`scripts/sign-release.sh\`), or look at the last runs of \`auto-release.yml\`, or push a \`v*\` tag."
    elif [ "$old_view" != "$new_view" ]; then
        finding "unreleased" "**Unreleased changes**: the Go toolchain or a direct dependency in \`go.mod\` changed since \`$tag\`, the latest release. Sign and publish a draft that carries it (\`scripts/sign-release.sh\`), or look at the last runs of \`auto-release.yml\`, or push a \`v*\` tag."
    fi
}

# apply_accepted
# Reads ACCEPTED_FILE, one "ID | YYYY-MM-DD | reason" entry per line (blank
# lines and # comments skipped), and moves each finding whose ID has an entry
# dated today or later to the accepted list. After the date, the finding
# stays a finding and says that its acceptance ran out. An entry that no
# finding used becomes a finding of its own, so the list does not outlive
# the upgrade that ended it. That step is skipped when any check failed: a
# check that did not complete reports nothing for its entries to match. An
# unreadable file, a line that does not parse, a bad date and a repeated ID
# are errors.
apply_accepted() {
    local file="$ROOT/$ACCEPTED_FILE" contents
    # Read the whole file first: a failed read inside the loop below would
    # look like the end of the file, and an empty list must not come from that.
    if [ ! -f "$file" ] || ! contents="$(cat -- "$file")"; then
        error "Accepted list: cannot read \`$ACCEPTED_FILE\`."
        return
    fi
    local -A review_by=() reason_of=() used=()
    local order=() line number=0 id date reason
    while IFS= read -r line || [ -n "$line" ]; do
        number=$((number + 1))
        line="${line%$'\r'}"
        if [[ "$line" =~ ^[[:space:]]*(#.*)?$ ]]; then
            continue
        fi
        # The reason may itself contain "|": only the first two split.
        if ! [[ "$line" =~ ^([^|]*)\|([^|]*)\|(.*)$ ]]; then
            error "Accepted list: line $number of \`$ACCEPTED_FILE\` is not \`ID | YYYY-MM-DD | reason\`."
            continue
        fi
        id="$(trim "${BASH_REMATCH[1]}")"
        date="$(trim "${BASH_REMATCH[2]}")"
        reason="$(trim "${BASH_REMATCH[3]}")"
        if [ -z "$id" ] || [ -z "$reason" ]; then
            error "Accepted list: line $number of \`$ACCEPTED_FILE\` needs an ID and a reason."
            continue
        fi
        if ! [[ "$date" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]] || [ "$(date -u -d "$date" +%F 2>/dev/null)" != "$date" ]; then
            error "Accepted list: line $number of \`$ACCEPTED_FILE\` has \`$date\`, which is not a YYYY-MM-DD date."
            continue
        fi
        if [ -n "${review_by[$id]+x}" ]; then
            error "Accepted list: \`$id\` is listed twice in \`$ACCEPTED_FILE\`."
            continue
        fi
        review_by[$id]="$date"
        reason_of[$id]="$reason"
        order+=("$id")
    done <<< "$contents"

    local i kept=() kept_ids=()
    for i in "${!findings[@]}"; do
        id="${finding_ids[$i]}"
        if [ -z "${review_by[$id]+x}" ]; then
            kept+=("${findings[$i]}")
            kept_ids+=("$id")
            continue
        fi
        used[$id]=1
        if [[ "${review_by[$id]}" < "$TODAY" ]]; then
            kept+=("${findings[$i]} It was accepted until ${review_by[$id]} (${reason_of[$id]}). Look at it again, then raise the date or remove the entry from \`$ACCEPTED_FILE\`.")
            kept_ids+=("$id")
        else
            accepted+=("${findings[$i]} Accepted until ${review_by[$id]}: ${reason_of[$id]}")
        fi
    done
    findings=(${kept[@]+"${kept[@]}"})
    finding_ids=(${kept_ids[@]+"${kept_ids[@]}"})

    if [ "${#errors[@]}" -gt 0 ]; then
        return
    fi
    for id in ${order[@]+"${order[@]}"}; do
        if [ -z "${used[$id]+x}" ]; then
            finding "accepted-unused $id" "**Accepted list**: the entry for \`$id\` matches no finding. Remove it from \`$ACCEPTED_FILE\`."
        fi
    done
}

check_go_toolchain
check_dependabot_prs
check_go_majors
check_unreleased
apply_accepted

report="$(mktemp)"
{
    echo "## $ISSUE_TITLE"
    echo
    if [ "${#findings[@]}" -eq 0 ] && [ "${#errors[@]}" -gt 0 ]; then
        echo "No stale pins in the checks that completed."
    elif [ "${#findings[@]}" -eq 0 ] && [ "${#accepted[@]}" -gt 0 ]; then
        echo "Nothing needs a person now. The accepted findings are below."
    elif [ "${#findings[@]}" -eq 0 ]; then
        echo "All pins are current."
    else
        echo "These items are behind and need a person."
        echo
        printf -- '- %s\n' "${findings[@]}"
    fi
    if [ "${#accepted[@]}" -gt 0 ]; then
        echo
        echo "### Accepted"
        echo
        echo "Known, and accepted until the date given in \`$ACCEPTED_FILE\`."
        echo
        printf -- '- %s\n' "${accepted[@]}"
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
        if [ "${#accepted[@]}" -gt 0 ]; then
            gh issue close "$number" -R "$REPO" --comment "Nothing needs a person as of $TODAY. ${#accepted[@]} finding(s) are accepted in \`$ACCEPTED_FILE\` until their review date."
        else
            gh issue close "$number" -R "$REPO" --comment "All pins are current as of $TODAY."
        fi
    fi
fi

rm -f "$report"
