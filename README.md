# devsync

Keeps a local folder (a git checkout, called "main" below) uploaded to a
folder on a development server over SFTP, like a WinSCP workspace with "Keep
remote directory up to date". Windows only.

## Build

```
go build -ldflags "-H windowsgui" -o devsync.exe
```

`-H windowsgui` stops a console window from opening with the app.

The icon and version info come from `rsrc_windows_amd64.syso`, which the Go
linker picks up by itself. It is checked in. To change the icon, edit
`winres/draw-icon.ps1`, then run:

```
powershell -NoProfile -ExecutionPolicy Bypass -File winres\draw-icon.ps1
windres --target=pe-x86-64 -I winres -i winres/devsync.rc -O coff -o rsrc_windows_amd64.syso
```

`windres` comes with MinGW (WinLibs).

## Pin to the taskbar

Windows does not let a program pin itself. Start `devsync.exe`, right-click
its taskbar button, and click **Pin to taskbar**. Keep the exe at the same path;
a rebuild to the same path keeps the pin.

## Run

Start `devsync.exe`. On the first run it writes `devsync.json` next to the exe
and stops with a config error, because the file has no server yet. Fill in
`host`, `user`, `localDir` and `remoteDir`, then start devsync again:

```json
{
    "host": "dev.example.com",
    "port": 22,
    "user": "me",
    "localDir": "C:\\work\\main",
    "remoteDir": "/srv/www/main"
}
```

After that, change settings with the **Settings** button; **Save and
restart** checks the values, writes `devsync.json` and restarts devsync.

Needs:

- Pageant running with your key loaded (the same login WinSCP uses).
- The server's host key in `%USERPROFILE%\.ssh\known_hosts`.
- The WebView2 runtime (part of Windows 11).

## Behavior (same as the WinSCP workspace)

- Excludes `composer.lock`, `.git/`, `vendor/`, `node_modules/`.
- Files that match the text mask upload with CRLF changed to LF. Other files
  upload as binary.
- Keeps modification times. Does not set permissions. Writes files in place,
  so owner, group and mode on the server do not change.
- On start: full sync. Uploads local files that are missing on the server or
  newer than the server copy. Then watches all subfolders and uploads each
  change after 500 ms with no new change.

## Git symlinks

With `core.symlinks=false`, git checks out a symlink (mode 120000) as a small
text file that holds the target, for example `lib/Client_latest.pm`
containing `Client_v2.pm`. On the server the path is a real symlink, and an
upload writes the text through it into the target file. WinSCP does the same.

With "Do not upload git symlinks" (`skipGitSymlinks`), devsync reads the
symlink paths from the git index and never uploads them; a full sync does not
compare their times. With "Create missing git symlinks" (`createSymlinks`), a
symlink that the server does not have is created with the target from the
local file. An existing server symlink is left as it is. Both are on by
default.

## Deletes on the server

WinSCP's "delete files" option would remove server-only files that must stay
(locally installed modules, config written by a deploy tool, keys). Deletes are
off unless `devsync.json` turns them on; the delete settings have no defaults.
When on, devsync deletes a server file only when all of these are true:

1. Its top-level folder is on the delete list (Settings), or it is a file in
   the top folder and "Also delete files in the top folder" is on.
2. Main does not have it. The check ignores case, as Windows does.
3. It is not under a "Never delete" path (for example `lib/local/`, or
   `deploy/certs/` and `deploy/keys/` when they hold server-only private
   files next to tracked public ones).
4. Main's `.gitignore` does not match it (`git check-ignore --no-index`).
   This protects config files written on the server, `bootstrap/cache`,
   build output and `.idea`.
5. It is not excluded (`vendor/` and so on).

When it deletes:

- **Watch:** a file or folder deleted or renamed in main is deleted on the
  server after the change delay. Folders that become empty and that main does
  not have are removed. A batch of more than "Ask before deleting more than"
  files is held for review instead (0 holds every batch).
- **Full sync:** server files that main does not have are never deleted
  without a click. They are held for review: a banner shows the count, and
  **Review** lists them with **Delete** and **Discard**.

Each path is checked again right before the delete, so a file restored in main
after the review is not deleted.

## Manual transfer

**Transfer** opens a two-pane view: any local folder on the left, any folder
on the configured server on the right. It uses the sync connection; there is
no host picker.

- Select with click, Ctrl+click, Shift+click or Ctrl+A. Double-click or
  Backspace moves between folders; type a path and press Enter to jump.
- **Upload →** copies the left selection into the right folder, **← Download**
  the other way. Folders are copied with everything under them, empty folders
  too. Symlinks and junctions are skipped.
- The sync excludes do not apply: what is selected is copied.
- Uploads use the text mask (CRLF → LF), as sync does. Downloads are copied
  byte for byte.
- Both directions keep the source modification time when "Keep modification
  times" is on. Uploads do not set +x.
- Before copying, devsync walks the selection and counts files that already
  exist at the destination. If there are any, one dialog asks **Overwrite
  all**, **Skip existing** or **Cancel**. A folder that exists is merged.
- A download goes to `name.devsync-part` and is renamed into place, so the
  watcher never uploads half a file. Sync always ignores `*.devsync-part`.
- Errors go to the error list. A lost connection stops the transfer; files
  not sent are counted in the summary line, and nothing retries.
- Folders are blue and bold, dotfiles purple, symlinks grey italic.

**Delete** (button in each pane, or the Delete key) asks first: the dialog
shows the item count, how many files and folders that is, and the names.

- Local deletes go to the Recycle Bin in one shell call. If an item cannot
  go to the bin (too big, or a drive without one), Windows asks before it
  deletes it for good.
- Server deletes cannot be undone. They are refused for any path under a
  "Never delete" path, any folder that holds one, and the remote folder and
  the folders above it. The refusal goes to the log; use PuTTY for those.
- The local folder (main), a drive root and the folders above main cannot be
  deleted from here either.

**New folder** (button in each pane header) and **Rename** (F2) open a name
dialog. A right-click on a row gives Open (folders), Rename, Delete and New
folder; a right-click on empty space gives New folder only.

- Rename works on one item and stays in its folder. It never replaces an
  existing file or folder: the new name must be free. A change of case only
  is allowed locally.
- Server renames follow the delete rules: no rename out of or into a "Never
  delete" path, and not the remote folder or the folders above it.
- After a server folder is deleted or renamed, sync forgets that it exists,
  so a later upload into that path creates it again.

Two things follow from the sync rules:

- A download into main is a change in main: sync uploads it to the same path
  under the remote folder. A delete in main is a delete in main: with deletes
  on, sync deletes the server copy too (or holds a large batch for review).
  Restoring from the Recycle Bin uploads it again. A rename in main is a
  delete of the old name and a new file under the new name.
- An upload into the remote folder that differs from main is replaced on the
  next full sync (newer mtime in main), and an extra file there shows in
  Review as stale.

## Differences from WinSCP

- One connection stays open. Uploads run 4 at a time. Folder listings are not
  read again after each upload.
- A keepalive every 5 s detects a dead server within 15 s. Changes made while
  the server is down are kept and upload after the reconnect.
- One warning dialog per outage, not one per file, and never two on screen.
  A short drop that reconnects on the first try shows no dialog. The outage
  ends only after the connection holds for 60 s, so a network that goes up
  and down gives one dialog. Then the dialog closes by itself if it is still
  open.
- If too many changes come at once for the folder watch (for example a large
  branch switch), it runs a full sync.
- Execute bit: Windows files have no +x, so devsync reads the modes from the
  git index of the local folder (`git ls-files -s`). For a file git has as
  100755, it adds x wherever r is set (644 -> 755, 664 -> 775) after the
  upload. A full sync also adds +x to files that are up to date but lost it.
  It never removes x. The index is read again when `.git/index` changes, and
  files that became executable are uploaded again. Needs `git` on PATH.
