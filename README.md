# devsync

[![release](https://img.shields.io/github/v/release/jeffdafoe/devsync?display_name=tag&label=release)](https://github.com/jeffdafoe/devsync/releases/latest)
[![CI](https://github.com/jeffdafoe/devsync/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/jeffdafoe/devsync/actions/workflows/ci.yml)
[![CodeQL](https://github.com/jeffdafoe/devsync/actions/workflows/codeql.yml/badge.svg?branch=main)](https://github.com/jeffdafoe/devsync/actions/workflows/codeql.yml)
[![license](https://img.shields.io/github/license/jeffdafoe/devsync)](LICENSE)

For developers who edit code on Windows and run it on a remote Linux dev
server. devsync watches a local git checkout and keeps a folder on the server
up to date over SFTP.

It does the job of WinSCP's "Keep remote directory up to date", with two
differences:

- **More than 10x faster.** One connection stays open, uploads run in
  parallel, and folder listings are not read again after each file. A large
  branch switch takes seconds.
- **Finer control over deletes.** You choose which folders devsync may clean
  up and which paths it must never touch. A branch switch removes the stale
  files and leaves the server's own configuration in place.

## Requirements

- Windows with the WebView2 runtime (part of Windows 11).
- Pageant running with your SSH key loaded.
- The server's host key in `%USERPROFILE%\.ssh\known_hosts`.
- `git` on PATH.

## Download

Each release has a built `devsync.exe`, `checksums.txt` and
`checksums.txt.sig`:
https://github.com/jeffdafoe/devsync/releases/latest

GitHub Actions builds a draft release for each change on `main` that alters
the exe. The maintainer signs it and publishes it (see
[Releases](#releases)).

To check that the maintainer signed the release, and that the exe is the
signed one (OpenSSL 3 or later, with `release-ed25519.pub` from this repo):

```
openssl pkeyutl -verify -pubin -inkey release-ed25519.pub -rawin -in checksums.txt -sigfile checksums.txt.sig
sha256sum -c checksums.txt
```

To check that GitHub Actions built the file from this repo:

```
gh attestation verify devsync.exe --repo jeffdafoe/devsync
```

## Updates

A release build checks GitHub for a newer release at start and once per day.
When there is one, a banner shows **Update and restart**. Nothing installs
without that click.

- devsync checks `checksums.txt.sig`, an Ed25519 signature over the exact
  bytes of `checksums.txt`, with the public key built into the exe
  (`release-ed25519.pub`). The first line of `checksums.txt` names the
  release (`# devsync release v1.2.3`), and devsync refuses a
  `checksums.txt` that names another one.
- A release without `checksums.txt.sig` shows in the banner with the reason
  and no button. A signature or release name that does not check out stops
  the update after the click, with the reason, before the exe downloads.
- devsync then downloads the new exe and compares its SHA-256 with
  `checksums.txt` before it replaces anything.
- The old exe stays as `devsync.old.exe` until the next start.
- "Check for updates" in Settings turns the check off.
- An exe that you build yourself never checks and never replaces itself.

## Releases

1. A change on `main` that alters the exe gets the next patch version:
   `auto-release.yml` creates the `v*` tag. For a minor or major version, a
   person pushes the tag.
2. `release.yml` runs vet, govulncheck and the tests in a job with a
   read-only token. Then it checks that the tagged commit is on `main`'s
   first-parent history, builds `devsync.exe`, writes `checksums.txt` (the
   `# devsync release vX.Y.Z` line and the exe's SHA-256), attests
   the exe and makes a **draft** release. A draft is not public, and the
   updater does not see it.
3. The maintainer signs and publishes the draft, giving the full SHA of the
   commit on `main` that they approved for the release. It comes from
   somewhere other than the draft or the tag, for example the merge commit
   of the approved pull request
   (`gh pr view <number> --json mergeCommit --jq .mergeCommit.oid`):

   ```
   RELEASE_SIGNING_KEY=<private key file> scripts/sign-release.sh vX.Y.Z <commit SHA>
   ```

   The script runs in Git Bash or on Linux, with `gh`, `git`, Go and OpenSSL
   3 or later. It finds the one draft for the tag and checks that
   `checksums.txt` names the tag and lists the draft's exe. It checks that
   the tag points to the approved commit and that the commit is on `main`'s
   first-parent history. It builds that commit itself and goes on only when
   the exe is byte for byte the release's exe. Then it signs `checksums.txt`
   with the private key, verifies the signature with `release-ed25519.pub`,
   uploads `checksums.txt.sig`, checks the draft and the tag again and
   publishes the release as latest. A tag with a suffix (`v1.2.0-rc1`)
   becomes a pre-release. On any error before the publish it stops, and the
   release stays a draft.

The build is reproducible: the same commit and Go version give the same exe
on the maintainer's machine as in GitHub Actions. Both builds use an LF
checkout, `CGO_ENABLED=0`, `-trimpath`, the same `-ldflags` (with the
version) and the committed `rsrc_windows_amd64.syso`.

The rebuild shows that the release is what the approved commit builds to. It
does not check the commit's dependencies: both builds download the same
modules, which `go.sum` pins, so a malicious module version already in
`go.sum` goes into both exes and the rebuild matches. Minor and patch updates
of dependencies merge without a person (see [Security](#security)), so look at
the `go.mod` changes since the last release before you sign.

The private key stays on the maintainer's machine. GitHub never has it. So
the release workflow, or anyone with write access to the repository, can
make a release, but devsync installs it only if the maintainer signed its
`checksums.txt`. That file names the release and the exe that the approved
commit builds to.

Someone with write access can still change a draft between the script's
last check and the publish. The release is then published as it is. devsync
refuses it if the exe, `checksums.txt` or the signature changed, but not for
other changes, such as the notes or an extra file. The script checks the
files once more after the publish and reports a difference, but it cannot
undo the publish.

Releases are immutable: a published release takes no new file. That is why
the signature goes on while the release is a draft. A new run of
`release.yml` for the same tag replaces the draft, and the new draft needs a
new signature.

A new key pair is a new `release-ed25519.pub` in a release signed with the
old key. Without the old key, users download the next exe by hand.

Releases from before signing do not check signatures: they install the
first signed release without checking its signature. To be sure of that
release, download it and check it by hand (see [Download](#download))
instead of using **Update and restart** in an older version.

## Build

```
go build -ldflags "-H windowsgui" -o devsync.exe
```

The icon and version info come from the checked-in
`rsrc_windows_amd64.syso`. To change the icon, edit `winres/draw-icon.ps1`,
then run:

```
powershell -NoProfile -ExecutionPolicy Bypass -File winres\draw-icon.ps1
windres --target=pe-x86-64 -I winres -i winres/devsync.rc -O coff -o rsrc_windows_amd64.syso
```

## Setup

Start `devsync.exe`. The first run opens **Settings**. Enter the host, the
user, the local folder and the remote folder, then click **Save and start**.
devsync checks the values, writes `devsync.json` next to the exe and starts
the sync.

Later, the **Settings** button opens the same screen. If `devsync.json` has a
value that no longer works (for example a local folder that is gone), devsync
opens Settings at start and shows the problem.

## How the sync works

- **On start:** a full sync uploads each local file that is missing on the
  server or newer than the server copy.
- **After that:** devsync watches all subfolders and uploads each change 500 ms
  after the last change. If too many changes come at once, it runs a full
  sync.
- **Excluded by default:** `composer.lock`, `.git/`, `vendor/`,
  `node_modules/`.
- **Line ends:** files that match the text mask upload with CRLF changed to
  LF. Other files upload as binary.
- **File attributes:** modification times are kept. Files are written in
  place, so owner, group and mode on the server do not change.
- **Execute bit:** Windows has no +x, so devsync reads file modes from the git
  index. A file that git has as 100755 gets x added on the server. devsync
  never removes x.
- **Git symlinks:** on Windows, git checks out a symlink as a small text file
  that holds the target. devsync does not upload these files, because the
  upload would overwrite the target on the server. It creates a symlink on the
  server only when the server does not have it. Each behavior has a setting.
  When devsync creates a symlink, the target path must be inside the remote
  folder. To allow a server folder outside it, add its full path under
  "Allowed symlink targets"; a refused symlink shows a warning with the path
  it would point at. The check is made only when devsync creates a link. It
  trusts symlinks that are already on the server, also those an older devsync
  created: devsync does not check or repair them, and uploads still write
  through them.
- **Lost connection:** a keepalive detects a dead server within 15 s. Changes
  made while the server is down upload after the reconnect. One outage shows
  one warning dialog.

## Deletes on the server

Deletes are off until you turn them on in Settings. When on, devsync deletes a
server file only when all of these are true:

1. Its top-level folder is on the delete list.
2. The local folder does not have it. The check ignores case, as Windows does.
3. It is not under a "Never delete" path.
4. The local `.gitignore` does not match it. This protects config files
   written on the server, caches and build output.
5. It is not excluded from sync.

When it deletes:

- **Watch:** a file deleted or renamed locally is deleted on the server. A
  batch larger than "Ask before deleting more than" is held for review.
- **Full sync:** stale server files are never deleted without a click. A
  banner shows the count, and **Review** lists them with **Delete** and
  **Discard**.

Each path is checked again right before the delete.

## Manual transfer

**Transfer** opens a two-pane file view: any local folder on the left, any
folder on the server on the right. It uses the sync connection.

- Upload, download, delete, rename and make folders, with the buttons, the
  right-click menu, or the Delete and F2 keys.
- The sync excludes do not apply here: what you select is copied.
- If files exist at the destination, one dialog asks **Overwrite all**,
  **Skip existing** or **Cancel**.
- Local deletes go to the Recycle Bin. Server deletes cannot be undone.
- The "Never delete" paths are protected here too. So are the synced folders
  themselves and the folders above them.
- A change you make in the local synced folder is a normal change: sync
  sends it to the server.

## Security

These checks watch the code and its dependencies:

- **[Aikido Security](https://www.aikido.dev)** scans the repository
  through its GitHub connection.
- **[CodeQL](https://codeql.github.com)** analyzes the Go code and the GitHub
  Actions workflows, on pull requests to `main`, each push to `main` and
  once a week (`.github/workflows/codeql.yml`).
- **[govulncheck](https://go.dev/doc/security/vuln/)** checks the Go standard
  library and the module dependencies for known vulnerabilities, and fails
  when devsync reaches one. It runs in CI, and the release workflow runs it
  again and makes no release if it fails.
- **[Socket](https://socket.dev)**'s GitHub app flags malicious and risky
  packages in the dependency changes of a pull request.
- **[Dependabot](https://docs.github.com/en/code-security/dependabot)** opens
  updates for the Go modules and the GitHub Actions, which are pinned to
  commit SHAs. An update is proposed at least 7 days after its release, so a
  bad release can be found first; security updates do not wait. Minor and patch
  updates merge by themselves when the required checks pass, one after the
  other (`.github/workflows/dependabot-queue.yml` updates the next one after
  each merge), and major ones wait for a person. A weekly workflow
  (`.github/workflows/stale-pins.yml`) also checks the Go toolchain version, Go
  modules whose next major version exists, Dependabot pull requests that wait
  for a person, and changes on `main` that no release carries yet.
- **Release attestation:** each release's exe has a signed build provenance
  attestation (see [Download](#download)).
- **Release signature:** the maintainer builds each release again, checks
  that the exe is the same, and signs its `checksums.txt` with an Ed25519 key
  that GitHub never has (see [Releases](#releases)).
- **Self-update:** devsync installs a release only when `checksums.txt.sig`
  verifies with the public key built into the exe, `checksums.txt` names
  that release, and the downloaded exe matches `checksums.txt`. It replaces
  nothing otherwise (see [Updates](#updates)).
