#!/bin/bash
# End-to-end test of the real binaries against a local fake of Apple's
# iCloud web API (internal/apiclient/real/appletest). When a systemd user
# manager is available the daemon runs as a transient copy of
# systemd/isyncd.service, so the unit's sandboxing is exercised too.
#
# Usage: scripts/e2e.sh        (KEEP=1 keeps the work directory)
set -euo pipefail
cd "$(dirname "$0")/.."

CACHE="${XDG_CACHE_HOME:-$HOME/.cache}"
mkdir -p "$CACHE"
W="$(mktemp -d "$CACHE/isync-e2e.XXXXXX")"
UNIT="isyncd-e2e-$$"
UNIT_FILE="$HOME/.config/systemd/user/$UNIT.service"
FAKE_PID=""
DAEMON_PID=""
USE_SYSTEMD=0

log() { printf '\033[1m== %s\033[0m\n' "$*"; }
fail() { printf '\033[31mFAIL: %s\033[0m\n' "$*" >&2; dump; exit 1; }
dump() {
    echo "--- isync status"; "$W/bin/isync" status || true
    if [[ $USE_SYSTEMD == 1 ]]; then
        echo "--- journal"; journalctl --user -u "$UNIT" --no-pager -n 40 || true
    elif [[ -f "$W/daemon.log" ]]; then
        echo "--- daemon log"; tail -n 40 "$W/daemon.log"
    fi
}
cleanup() {
    if [[ $USE_SYSTEMD == 1 ]]; then
        systemctl --user stop "$UNIT" 2>/dev/null || true
        rm -f "$UNIT_FILE"
        systemctl --user daemon-reload 2>/dev/null || true
    fi
    [[ -n "$DAEMON_PID" ]] && kill "$DAEMON_PID" 2>/dev/null || true
    [[ -n "$FAKE_PID" ]] && kill "$FAKE_PID" 2>/dev/null || true
    if [[ -z "${KEEP:-}" ]]; then rm -rf "$W"; else echo "kept $W"; fi
}
trap cleanup EXIT

wait_for() { # description, command...
    local what="$1"; shift
    for _ in $(seq 1 150); do
        if "$@" >/dev/null 2>&1; then return 0; fi
        sleep 0.2
    done
    fail "timed out waiting for: $what"
}

log "build"
mkdir -p "$W/bin"
go build -o "$W/bin/isync" ./cmd/isync
go build -o "$W/bin/isyncd" ./cmd/isyncd
go build -o "$W/bin/fakeapple" ./scripts/e2e/fakeapple

"$W/bin/fakeapple" -apple-id e2e@example.com -password 'e2e pass' -2fa 777777 >"$W/fake.url" &
FAKE_PID=$!
wait_for "fake Apple server" test -s "$W/fake.url"
BASE="$(head -1 "$W/fake.url")"

export XDG_CONFIG_HOME="$W/config" XDG_DATA_HOME="$W/data" ISYNC_STATUS_PATH="$W/status.json"
export ISYNC_DEV_APPLE_AUTH="$BASE/appleauth/auth" ISYNC_DEV_APPLE_SETUP="$BASE/setup/ws/1" ISYNC_DEV_APPLE_HOME="$BASE"
unset ISYNC_MASTER_PASSPHRASE ISYNC_MASTER_PASSPHRASE_FILE
ISYNC="$W/bin/isync"
VAULT="$W/home/Obsidian"

remote_put() { curl -fsS -X POST --data-binary "$2" "$BASE/_test/put?path=$1&mtime=${3:-$(date +%s)}"; }
remote_get() { curl -fsS "$BASE/_test/file?path=$1"; }
remote_is() { [[ "$(remote_get "$1")" == "$2" ]]; }
remote_gone() { ! curl -fsS "$BASE/_test/file?path=$1" >/dev/null 2>&1; }
local_is() { [[ -f "$1" && "$(cat "$1")" == "$2" ]]; }

log "seed iCloud with an Obsidian vault"
remote_put /Obsidian/Obsidian/Welcome.md '# Welcome' 1764576000
remote_put /Obsidian/Obsidian/Daily/2026-12-01.md 'day one' 1764576000
remote_put /Obsidian/Obsidian/.obsidian/app.json '{}' 1764576000

log "isync login (password, new passphrase, 2FA code)"
printf 'e2e pass\nmaster pw\nmaster pw\n777777\n' | "$ISYNC" login --apple-id e2e@example.com
install -m 0600 /dev/null "$XDG_CONFIG_HOME/isync/master-passphrase"
printf 'master pw\n' >"$XDG_CONFIG_HOME/isync/master-passphrase" # trailing newline on purpose

log "isync ls"
grep -q 'Obsidian/' <<<"$("$ISYNC" ls /)" || fail "ls / does not show the Obsidian library"
grep -q 'Welcome.md' <<<"$("$ISYNC" ls /iCloud~md~obsidian/Obsidian)" || fail "ls of the vault"

log "isync add + dry run"
remote_put /Obsidian/Obsidian/Private/secret.md 'not for this machine' 1764576000
"$ISYNC" add vault "$VAULT" /iCloud~md~obsidian/Obsidian --include-hidden -e Private
"$ISYNC" sync --dry-run | tee "$W/dry.txt"
grep -q 'would download' "$W/dry.txt" || fail "dry run planned no downloads"
[[ ! -e "$VAULT/Welcome.md" ]] || fail "dry run wrote files"

log "start the daemon"
if systemctl --user show-environment >/dev/null 2>&1; then
    USE_SYSTEMD=1
    mkdir -p "$(dirname "$UNIT_FILE")"
    sed -e "s|^ExecStart=.*|ExecStart=$W/bin/isyncd|" \
        -e "s|^\[Service\]|[Service]\nEnvironment=XDG_CONFIG_HOME=$XDG_CONFIG_HOME XDG_DATA_HOME=$XDG_DATA_HOME ISYNC_STATUS_PATH=$ISYNC_STATUS_PATH\nEnvironment=ISYNC_DEV_APPLE_AUTH=$ISYNC_DEV_APPLE_AUTH ISYNC_DEV_APPLE_SETUP=$ISYNC_DEV_APPLE_SETUP ISYNC_DEV_APPLE_HOME=$ISYNC_DEV_APPLE_HOME|" \
        -e "s|^Restart=.*|Restart=no|" \
        systemd/isyncd.service >"$UNIT_FILE"
    sed -i '/^\[Install\]/,$d' "$UNIT_FILE"
    systemctl --user daemon-reload
    systemctl --user start "$UNIT"
    echo "running as systemd user unit $UNIT"
else
    "$W/bin/isyncd" >"$W/daemon.log" 2>&1 &
    DAEMON_PID=$!
    echo "no systemd user manager; running isyncd directly (pid $DAEMON_PID)"
fi

log "first sync downloads the vault"
wait_for "Welcome.md downloaded" local_is "$VAULT/Welcome.md" '# Welcome'
wait_for "daily note downloaded" local_is "$VAULT/Daily/2026-12-01.md" 'day one'
wait_for ".obsidian downloaded" local_is "$VAULT/.obsidian/app.json" '{}'
[[ "$(stat -c %Y "$VAULT/Welcome.md")" == 1764576000 ]] || fail "mtime not preserved on download"
[[ ! -e "$VAULT/Private" ]] || fail "excluded folder was downloaded"

log "local edit and new file go up"
echo 'edited on Linux' >"$VAULT/Welcome.md"
echo 'new note' >"$VAULT/Linux.md"
wait_for "edit uploaded" remote_is /Obsidian/Obsidian/Welcome.md 'edited on Linux'
wait_for "new file uploaded" remote_is /Obsidian/Obsidian/Linux.md 'new note'
names="$(curl -fsS "$BASE/_test/names?path=/Obsidian/Obsidian" | tr '\n' ' ')"
[[ "$names" == ".obsidian Daily Linux.md Private Welcome.md" ]] || fail "unexpected remote listing (duplicate?): $names"

log "iCloud edit comes down (polling)"
remote_put /Obsidian/Obsidian/Daily/2026-12-01.md 'edited on iPhone'
wait_for "remote edit downloaded" local_is "$VAULT/Daily/2026-12-01.md" 'edited on iPhone'

log "local delete propagates"
rm "$VAULT/Linux.md"
wait_for "remote delete" remote_gone /Obsidian/Obsidian/Linux.md

log "iCloud delete propagates to the local trash"
curl -fsS -X POST "$BASE/_test/delete?path=/Obsidian/Obsidian/Daily/2026-12-01.md"
wait_for "local delete" test ! -e "$VAULT/Daily/2026-12-01.md"
[[ -n "$(find "$XDG_DATA_HOME/isync/trash" -name '2026-12-01.md')" ]] || fail "deleted file not in local trash"

log "expired web cookies are refreshed transparently"
curl -fsS -X POST "$BASE/_test/expire"
remote_put /Obsidian/Obsidian/AfterExpiry.md 'still syncing'
wait_for "sync after cookie expiry" local_is "$VAULT/AfterExpiry.md" 'still syncing'

log "isync status"
"$ISYNC" status | tee "$W/status.txt"
grep -q 'running (pid' "$W/status.txt" || fail "status does not show a running daemon"
grep -q 'pair vault: ok' "$W/status.txt" || fail "status does not show the pair ok"

log "revoked login is reported, and a new isync login resumes syncing"
curl -fsS -X POST "$BASE/_test/revoke"
remote_put /Obsidian/Obsidian/AfterRelogin.md 'welcome back'
wait_for "status asks for login" grep -q 'login required' "$ISYNC_STATUS_PATH"
printf 'e2e pass\n777777\n' | "$ISYNC" login --apple-id e2e@example.com
wait_for "sync after re-login" local_is "$VAULT/AfterRelogin.md" 'welcome back'

if [[ $USE_SYSTEMD == 1 ]]; then
    log "stop the unit"
    systemctl --user stop "$UNIT"
    if journalctl --user -u "$UNIT" --no-pager | grep -E 'panic|DATA RACE'; then fail "panic in daemon log"; fi
fi

printf '\033[32mE2E PASS\033[0m\n'
