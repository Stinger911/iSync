#!/bin/bash
# Build and install isync/isyncd for the current user, plus the systemd
# user unit. No root needed.
set -euo pipefail

PREFIX="${PREFIX:-${HOME}/.local}"
BINDIR="${PREFIX}/bin"
SYSTEMD_USER_DIR="${SYSTEMD_USER_DIR:-${HOME}/.config/systemd/user}"
CONFIG_DIR="${XDG_CONFIG_HOME:-${HOME}/.config}/isync"
DATA_DIR="${XDG_DATA_HOME:-${HOME}/.local/share}/isync"

usage() {
    echo "Usage: $0 [--prefix PREFIX] [--systemd-dir DIR]"
    echo "  default prefix: ~/.local"
    echo "  default systemd user dir: ~/.config/systemd/user"
    exit 1
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --prefix)
            PREFIX="$2"
            BINDIR="${PREFIX}/bin"
            shift 2
            ;;
        --systemd-dir)
            SYSTEMD_USER_DIR="$2"
            shift 2
            ;;
        -h|--help)
            usage
            ;;
        *)
            echo "Unknown option: $1" >&2
            usage
            ;;
    esac
done

cd "$(dirname "$0")/.."

VERSION="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
LDFLAGS="-s -w -X github.com/Stinger911/iSync/internal/cli.Version=${VERSION}"

mkdir -p "${BINDIR}"
CGO_ENABLED=0 go build -trimpath -ldflags="${LDFLAGS}" -o "${BINDIR}/isync" ./cmd/isync
CGO_ENABLED=0 go build -trimpath -ldflags="${LDFLAGS}" -o "${BINDIR}/isyncd" ./cmd/isyncd
echo "Installed isync and isyncd ${VERSION} to ${BINDIR}" >&2

mkdir -p "${SYSTEMD_USER_DIR}"
sed "s|%h/.local/bin/isyncd|${BINDIR}/isyncd|" systemd/isyncd.service > "${SYSTEMD_USER_DIR}/isyncd.service"
echo "Installed ${SYSTEMD_USER_DIR}/isyncd.service" >&2

install -d -m 0700 "${CONFIG_DIR}" "${DATA_DIR}"

if [[ ! -s "${CONFIG_DIR}/master-passphrase" ]]; then
    cat >&2 <<EOF

Next steps:
  isync login                       # Apple ID, password, 2FA, choose a master passphrase
  isync add ID LOCAL-DIR ICLOUD-PATH
  isync sync --dry-run              # preview
  install -m 0600 /dev/null ${CONFIG_DIR}/master-passphrase
  # write the master passphrase into that file (one line), then:
  systemctl --user enable --now isyncd
EOF
fi

if systemctl --user daemon-reload 2>/dev/null; then
    echo "systemd user units reloaded." >&2
else
    echo "systemd --user is not available; run isyncd yourself." >&2
fi
