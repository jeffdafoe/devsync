#!/usr/bin/env bash
# What devsync.exe is built from. One definition, sourced by two users:
#   - auto-release.sh, which releases only a commit that changes the exe
#   - stale-pins.sh, which reports such commits that no release carries
#
# Source it with ROOT set to the repository root.

# The page, the code (not the tests), the release public key (update.go
# embeds it), .gitattributes (it sets the line ends of the embedded files)
# and the icon resource. go.mod is not here: only a part of it reaches the
# exe, see go_mod_build_view.
EXE_PATHSPEC=('*.go' ':(exclude)*_test.go' ui.html release-ed25519.pub .gitattributes rsrc_windows_amd64.syso)

# Direct requirements of a go.mod (read from stdin) as "path version" lines.
direct_requires() {
    awk '
        /^require \(/ { block = 1; next }
        block && /^\)/ { block = 0; next }
        block && NF >= 2 && !/\/\/ indirect/ { print $1, $2 }
        /^require [^(]/ && !/\/\/ indirect/ { print $2, $3 }
    '
}

# go_mod_build_view REV
# The part of go.mod at REV that goes into the exe: the go and toolchain lines
# and the direct requirements. The indirect ones all come from the govulncheck
# tool line, which Dependabot bumps weekly and which is not in the exe.
go_mod_build_view() {
    local rev="$1" text
    if ! text="$(git -C "$ROOT" show "$rev:go.mod")"; then
        return 1
    fi
    printf '%s\n' "$text" | sed -n -E '/^(go|toolchain) /p'
    printf '%s\n' "$text" | direct_requires | sort
}

# exe_changed OLD NEW
# Status 0 when the exe built at NEW differs from the one at OLD, 1 when it is
# the same, 2 when git could not answer.
exe_changed() {
    local old="$1" new="$2" old_view new_view rc=0
    git -C "$ROOT" diff --quiet "$old" "$new" -- "${EXE_PATHSPEC[@]}" || rc=$?
    case "$rc" in
        0) ;;
        1) return 0 ;;
        *) return 2 ;;
    esac
    if ! old_view="$(go_mod_build_view "$old")" || ! new_view="$(go_mod_build_view "$new")"; then
        return 2
    fi
    if [ "$old_view" != "$new_view" ]; then
        return 0
    fi
    return 1
}
