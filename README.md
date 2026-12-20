# iSync

iSync is an Apache-2.0-licensed iCloud Drive sync client for Linux. It performs
reliable, two-way syncing between selected iCloud Drive folders and local
folders, runs as a systemd user service, and keeps your credentials encrypted
on disk.

> **⚠️ Reverse-engineered API disclaimer:** iSync talks to Apple's private,
> undocumented iCloud web API. Apple can change or break this API without
> notice. The iCloud API client is isolated behind a narrow internal interface
> (`internal/apiclient`) so it can be patched independently of the sync engine,
> but real-API behavior can only be validated manually. Use a throwaway Apple ID
> for the first real sync and keep backups of anything you cannot afford to
> lose.

## What it does

- `isync login` — sign in with an Apple ID (trusted-device push or SMS 2FA).
- `isync ls [icloud-path]` — browse iCloud Drive to find the folder you want.
- `isync add <id> <local-dir> <icloud-path> [--include-hidden] [-e PATTERN]...` — register a folder pair.
- `isync edit <id> [-e PATTERN]... [--remove-except PATTERN]... [--clear-except] [--include-hidden=true|false]` — change one.
- `isync list` / `isync remove <id>` — manage pairs.
- `isync sync [id] [--dry-run] [-e PATTERN]...` — run one pass now; `--dry-run` only shows the plan.
- `isync status` — read the daemon's live status snapshot.
- `isyncd` (or `isync daemon`) — background daemon (systemd `ExecStart` target)
  that watches local folders and polls iCloud adaptively.

Sync decisions:

- New/changed files are uploaded or downloaded; modification times are kept.
- Files identical on both sides (e.g. on the first sync of an existing copy)
  are recorded without transferring anything.
- Deletes are propagated after confirming the missing side was previously synced;
  the deleted copy is moved to a local trash/quarantine directory, not unlinked.
- A pass that would delete most of a pair's synced files is refused
  (`--allow-mass-delete` overrides it for a one-off `isync sync`).
- Conflicts (both sides changed) keep both versions: the newer one (by
  modification time) keeps the name, the other is saved next to it on both
  sides as `Name (conflict, <device or iCloud>, YYYY-MM-DD HH-MM).ext`, where
  the device and time are those of the losing edit. Identical edits on both
  sides are not a conflict.
- Files above the configured max size (default 10 GiB) are skipped and flagged.
- Dot-files and dot-folders are skipped unless the pair has `--include-hidden`
  (needed for an Obsidian vault's `.obsidian/` settings).

## Quick start

### 1. Install

From a clone of this repository on a Linux amd64 or arm64 machine with Go
1.23+:

```bash
make install
```

This builds static `isync` and `isyncd` binaries into `~/.local/bin`, installs
`systemd/isyncd.service` as a user unit, and creates the iSync config/state
directories.

### 2. Log in

```bash
isync login
```

You will be prompted for:

- Apple ID and password
- a new iSync master passphrase (twice; it encrypts the stored login)
- the 2FA code shown on your Apple devices — or type `sms` to get it by text

Your Apple ID and session are encrypted with `age`+scrypt and stored at
`~/.config/isync/credentials.age`. The password itself is not stored; the
session lasts as long as Apple's trust token (typically weeks to months).

### 3. Add a folder pair

```bash
isync ls /                                   # find the iCloud folder
isync add documents ~/iCloudDocuments /Documents
isync sync documents --dry-run               # preview the first sync
isync sync documents                         # run it once in the foreground
```

App folders are listed under their container name. For example, the Obsidian
vault "Obsidian" is:

```bash
isync add obsidian ~/Obsidian /iCloud~md~obsidian/Obsidian --include-hidden
```

### 4. Start the daemon

The daemon reads the master passphrase from
`~/.config/isync/master-passphrase` (one line, mode 0600):

```bash
install -m 0600 /dev/null ~/.config/isync/master-passphrase
$EDITOR ~/.config/isync/master-passphrase
systemctl --user enable --now isyncd
isync status
```

To keep the daemon running while you are logged out:
`loginctl enable-linger $USER`.

Without systemd, set the environment variable and run it in the foreground:

```bash
export ISYNC_MASTER_PASSPHRASE="your-passphrase"
isyncd
```

Local changes sync after a 3-second quiet period; iCloud changes are picked up
by polling (60 s baseline, 15 s after recent activity, 5 min when idle).

### Excluding subfolders

`-e PATTERN` / `--except PATTERN` (repeatable) leaves matching files and
folders alone on **both** sides: they are not listed, uploaded, downloaded or
deleted. Excluding a folder that was already synced deletes nothing; you can
then remove your local copy without touching iCloud.

- `Archive` — any file or folder named `Archive`, at any depth.
- `Projects/old` or `/Archive` — only that path from the pair's root.
- `*.tmp`, `Media/*.mov` — globs work within one path component.
- A full local or iCloud path inside the pair is accepted and made relative.

```bash
isync add obsidian ~/Obsidian /iCloud~md~obsidian/Obsidian -e Attachments -e .trash
isync edit obsidian -e "Archive/20*"           # add more later
isync edit obsidian --remove-except Attachments
isync sync obsidian -e Media --dry-run         # one-off, not saved
```

Restart the daemon after `isync edit` (`systemctl --user restart isyncd`).

## Configuration

TOML file at `~/.config/isync/config.toml`:

```toml
[daemon]
poll_interval_idle = "5m"
poll_interval_active = "15s"
poll_interval_baseline = "60s"
max_concurrent_transfers = 3
max_file_size = "10GiB"
trash_retention_days = 30

[[pairs]]
id = "documents"
icloud_path = "/Documents"
local_path = "/home/user/iCloudDocuments"
enabled = true
include_hidden = false   # sync dot-files/dot-folders too
exclude = ["Archive", "*.tmp"]   # see "Excluding subfolders"
```

Settings not present in the file use built-in defaults.

## File locations

| Purpose | Default path |
|---|---|
| Config | `~/.config/isync/config.toml` |
| Encrypted credentials | `~/.config/isync/credentials.age` |
| State database (BoltDB) | `~/.local/share/isync/state.db` |
| Trash/quarantine | `~/.local/share/isync/trash/<YYYY-MM-DDTHH-MM>/...` |
| Daemon status file | `$XDG_RUNTIME_DIR/isync/status.json` or `~/.local/share/isync/status.json` |

All directories are created with mode `0700`; credential files with `0600`.

## Troubleshooting

### Daemon status

```bash
isync status
```

Shows health, per-pair last-sync time, errors, and recent pacer state.

### Re-authentication required

If the session or trust token expires, `isync status` shows "iCloud login
required" and syncing pauses. Run:

```bash
isync login
```

The running daemon notices the new login and resumes; no restart is needed.
It never retries a rejected login on its own.

### Debugging Apple API problems

`ISYNC_DEBUG_HTTP=1 isync ls /` prints each request's method, URL and status
(no bodies, cookies or tokens). Use it when Apple changes something.

### "in use by another iSync process"

`isync sync` and the daemon share the state database; stop the daemon
(`systemctl --user stop isyncd`) before a manual sync.

### Oversized files

Files larger than `max_file_size` are skipped. They remain flagged in the
daemon status until you move/remove them or raise the limit.

### Rate limiting

If iCloud throttles requests, the adaptive pacer increases inter-request delay
(up to a cap) and the status output reflects the current backoff. Avoid
manually hammering `isync sync` in a tight loop.

### Data recovery

Deleted synced files land in `~/.local/share/isync/trash/` with a timestamped
bucket. Trash older than `trash_retention_days` is cleaned up automatically by
the daemon. iCloud's own "Recently Deleted" is an additional safety layer for
remote deletes.

## Security notes

- Credentials and session tokens are encrypted with `age` using a scrypt-derived
  key from your master passphrase. No passwords or tokens are written to logs.
- The daemon obtains the passphrase from `$ISYNC_MASTER_PASSPHRASE`,
  the file named by `$ISYNC_MASTER_PASSPHRASE_FILE`, systemd
  `LoadCredential=master-passphrase:...`, or `~/.config/isync/master-passphrase`
  (refused if readable by other users); it does not need a TTY.
- No telemetry is collected. The only network traffic is to Apple's own API
  endpoints required to perform sync.

## Building and testing

```bash
make build    # builds bin/isync and bin/isyncd
make test     # go test ./... -race -cover
make vet      # go vet ./...
make e2e      # real binaries + daemon as a systemd user unit, against a fake Apple API
make install  # install to ~/.local and register systemd unit
```

Automated tests never talk to Apple. `internal/apiclient/real/appletest` is an
HTTP fake of Apple's auth, setup and Drive web endpoints (SRP, 2FA, cookie
rotation, session expiry); the real client is tested against it, and
`scripts/e2e.sh` points the built binaries at it with the
`ISYNC_DEV_APPLE_AUTH/_SETUP/_HOME` variables. Manual real-API smoke testing
with a real Apple ID is still required before any release.

## Architecture

- `cmd/isync`, `cmd/isyncd` — entrypoints; both call `internal/cli`.
- `cmd/isync-import` — imports a pyicloud session JSON into the credential file.
- `internal/cli` — command implementations.
- `internal/auth` — passphrase sources and session persistence.
- `internal/daemon` — wires watcher, poller, runner and status together.
- `internal/apiclient` — shared client interface; `real` talks to Apple, `fake`
  is used in tests.
- `internal/syncengine` — diff/conflict/transfer decision logic.
- `internal/stateindex` — BoltDB-backed per-pair state.
- `internal/watcher` — `fsnotify` local watcher with debounce.
- `internal/poller` — adaptive remote polling.
- `internal/pacer` — rate-limit pacer + concurrency limiter.
- `internal/trash` — quarantine-on-delete + retention cleanup.
- `internal/credstore` — `age`-encrypted credential file.
- `internal/ipc` — atomic status snapshot file.
- `systemd/isyncd.service` — user unit template.
- `scripts/install.sh` — install script; `scripts/e2e.sh` — end-to-end test.

## License

Apache License 2.0. See `LICENSE` and `NOTICE`.

## Non-goals for v1

- iCloud Photos, Mail, Contacts, Find My, Hide My Email.
- Multi-account or multi-user support.
- Windows/macOS builds or any GUI.
- Distro-native packages (.deb/.rpm/AUR/Nix).
- Syncing the entire iCloud Drive (opt-in per folder pair).
- Client-side file chunking.
