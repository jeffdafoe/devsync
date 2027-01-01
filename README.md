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

Each release has a built `devsync.exe`, `checksums.txt` and two signatures of
it, `checksums.txt.sig` and `checksums.txt.mldsa.sig`:
https://github.com/jeffdafoe/devsync/releases/latest

GitHub Actions builds a draft release for each change on `main` that alters
the exe. The maintainer signs it and publishes it (see
[Releases](#releases)).

To check that the maintainer signed the release, and that the exe is the
signed one (OpenSSL 3.5 or later, with the `.pub` files from this repo, or the
`-backup.pub` file if the release was signed with that backup key; see
[Release keys](#release-keys)). Releases up to v1.0.18 have only the first
signature:

```
openssl pkeyutl -verify -pubin -inkey release-ed25519.pub -rawin -in checksums.txt -sigfile checksums.txt.sig &&
openssl pkeyutl -verify -pubin -inkey release-mldsa87.pub -rawin -in checksums.txt -sigfile checksums.txt.mldsa.sig &&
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

- devsync checks two signatures over the exact bytes of `checksums.txt`, with
  the public keys built into the exe: `checksums.txt.sig` (Ed25519) and
  `checksums.txt.mldsa.sig` (ML-DSA-87). It needs both (see
  [Release keys](#release-keys)). The first line of `checksums.txt` names the
  release (`# devsync release v1.2.3`), and devsync refuses a
  `checksums.txt` that names another one.
- A release without one of the signatures shows in the banner with the reason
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
   RELEASE_SIGNING_KEY=<Ed25519 key file> RELEASE_SIGNING_KEY_MLDSA=<ML-DSA-87 key file> \
       scripts/sign-release.sh vX.Y.Z <commit SHA>
   ```

   The script runs in Git Bash or on Linux, with `gh`, `git`, Go and OpenSSL
   3.5 or later. It finds the one draft for the tag and checks that
   `checksums.txt` names the tag and lists the draft's exe. It checks that
   the tag points to the approved commit and that the commit is on `main`'s
   first-parent history. Each key must be one of the release keys built into
   that commit, and the latest published release must trust it too; the
   script says which keys they are and gives their fingerprints. It builds that
   commit itself and goes on only when
   the exe is byte for byte the release's exe. Then it signs `checksums.txt`
   with both private keys, verifies each signature with its public half,
   uploads the two signatures, checks the draft and the tag again and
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

The private keys stay with the maintainer. GitHub never has them. So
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

Releases from before signing do not check signatures: they install the
first signed release without checking its signature. To be sure of that
release, download it and check it by hand (see [Download](#download))
instead of using **Update and restart** in an older version.

## Release keys

Each release has two signatures, and devsync requires both: one by Ed25519 and
one by [ML-DSA-87](https://csrc.nist.gov/pubs/fips/204/final), which is
designed to resist quantum attacks too. Somebody who breaks one of the two
algorithms still cannot sign an update. The release builds trust two keys of
each, built in from the root of this repository:

| Key | File | Fingerprint |
|---|---|---|
| Ed25519 signing key: signs every release | `release-ed25519.pub` | `K3Q1/t0kGMcae7fDJEBNnjmaOVmqSilEiXLpb559dDc=` |
| Ed25519 backup key: signs only when the signing key is lost or stolen | `release-ed25519-backup.pub` | `ewkcNYKazqLkemunSTVSHL5ESd857a2zEesBQeS+nRM=` |
| ML-DSA-87 signing key: signs every release | `release-mldsa87.pub` | `m70D0e8fR/2N/cqMffOv+RSdjXxGHfbZjivWhiQd/wA=` |
| ML-DSA-87 backup key: signs only when the signing key is lost or stolen | `release-mldsa87-backup.pub` | `PXdBzjZn5l7U/BEb8jM9Mk2o2AAkSKPC3eysvcLCtII=` |

For each algorithm, the signing key and the backup key are equally good.
[llm-memory-api](https://github.com/jeffdafoe/llm-memory-api) has the same four
keys. The maintainer keeps the private halves of the backup keys apart from the
machine that holds the signing keys. GitHub has none of them.

The fingerprint of an Ed25519 key is the raw public key in base64. To check a
key file, open it: the line between BEGIN and END must be `MCowBQYDK2VwAyEA`
followed by the fingerprint. An ML-DSA-87 key is too long for that, so its
fingerprint is a SHA-256. This prints it (OpenSSL 3.5 or later):

```
openssl pkey -pubin -in release-mldsa87.pub -outform DER | openssl dgst -sha256 -binary | base64
```

The fingerprints are also at
[llm-memory.net/release-keys](https://llm-memory.net/release-keys), outside
GitHub.

### Change or replace a release key

Three facts decide the steps:

- devsync trusts only the keys built into its own version.
- The update check looks only at the latest release. So each release must be
  signed with a key that the installed versions already have.
  `sign-release.sh` refuses a key that the latest release does not have. It
  cannot see installs older than that.
- This repository and
  [llm-memory-api](https://github.com/jeffdafoe/llm-memory-api) have the same
  keys. Make each change in both.

The steps below are for one key, of either algorithm. Their file names are for
Ed25519; for ML-DSA-87 read `release-mldsa87` in each. The other algorithm's
key goes on signing as before. If one machine held both signing keys and was
lost or broken into, do the steps for both keys in the same release.

The updater and `sign-release.sh` trust every file with a name like
`release-ed25519*.pub` or `release-mldsa87*.pub`. A key change touches the key file, the fingerprints in
this README, and the test (`update_test.go`). The tests fail until they all
agree. The page at llm-memory.net changes only when that server is deployed.
Take the fingerprint from the person who made the key, not from the file.

**Planned change of the signing key**

1. Add the new public key as a third file, `release-ed25519-next.pub`. Sign
   this release with the old signing key.
2. Sign the next releases with the old key too, until the installed versions
   have updated.
3. In a later release, move the new key to `release-ed25519.pub` and remove
   the third file. Sign with the new key from then on, and delete the old
   private key.

**The signing key is lost**

1. Make a new signing key and put its public half in `release-ed25519.pub`.
   The backup key stays.
2. Sign this release with the backup key.
3. Sign the next releases with the backup key too, until the installed
   versions have updated. An install that has not seen a release with the new
   key refuses what only the new key signed.
4. Then sign with the new signing key. After each use, delete the copy of the
   backup key that you signed with.

**The signing key is stolen**

1. Do the steps for a lost key at once. Use a clean machine: do not bring the
   backup key to a machine that the thief may control.
2. A thief also needs write access to this repository to publish a release.
   Revoke the tokens and sessions that were on that machine, and look for
   releases and tags that you did not make.
3. Publish a security advisory that tells users to update, and how to check
   the release by hand.

**The backup key is lost or stolen**

1. Make a new backup key and put its public half in
   `release-ed25519-backup.pub`.
2. Sign this release with the signing key. If the backup key was stolen, do
   this at once, with step 2 and 3 for a stolen signing key.

**Both keys are lost**

1. Make two new keys and put their public halves in the two files.
2. No installed version that checks signatures accepts the next release, and
   `sign-release.sh` refuses to publish it. Set `HAND_INSTALL_RELEASE=vX.Y.Z`
   to that release's tag to publish it anyway.
3. Wait until the page at llm-memory.net shows the new fingerprints.
4. Publish a security advisory: every user downloads the new exe by hand, and
   checks it with the new fingerprints from
   [llm-memory.net/release-keys](https://llm-memory.net/release-keys).

**What this does not solve**

- A stolen key is not revoked. Until an install has the release that drops the
  key, it still accepts that key's signature.
- Versions from before the ML-DSA-87 signature (up to v1.0.18) check only the
  Ed25519 one. Each release keeps it, so they can still update.
- Versions from before the backup key was added trust only the signing key
  `K3Q1…`. If that key is lost, they need an install by hand. If it is stolen,
  they accept what the thief signs until someone installs a newer version by
  hand.
- An install that skips the release with the new key refuses later releases
  that only the new key signed. It needs one more release signed with the
  backup key, or an install by hand.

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

The window opens where you last closed it, on the same monitor. If that monitor
is gone, it opens on one that is there. The place is in
`%LOCALAPPDATA%\devsync\window-*.json`, one file for each `devsync.json`;
delete it to open in the middle of the primary monitor again.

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
  and an ML-DSA-87 key that GitHub never has (see [Releases](#releases)).
- **Self-update:** devsync installs a release only when both signatures of
  `checksums.txt` verify with release keys built into the exe, `checksums.txt` names
  that release, and the downloaded exe matches `checksums.txt`. It replaces
  nothing otherwise (see [Updates](#updates)).
