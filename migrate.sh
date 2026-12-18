#!/usr/bin/env bash
# Keep stdin attached to the terminal for confirmation.
main() {
    set -euo pipefail
    umask 077
    for cmd in curl tar python3 docker; do
        command -v "$cmd" >/dev/null || { echo "Install $cmd first." >&2; exit 1; }
    done
    python3 -c 'import sys; sys.exit(0 if sys.version_info >= (3, 8) else "Python 3.8+ required")'
    docker compose version
    echo "Back up the panel database and pause config edits and automation before continuing."
    tmp=$(mktemp -d /tmp/marzgo-migrate.XXXXXXXX)
    trap 'rm -rf -- "$tmp"' EXIT
    curl -fsSL https://codeload.github.com/amirmohamadamini/marzgo/tar.gz/refs/heads/marzgo -o "$tmp/source.tar.gz"
    tar -xzf "$tmp/source.tar.gz" -C "$tmp" --strip-components=1
    python3 "$tmp/scripts/migrate"
}

if (( EUID == 0 )); then
    main
else
    sudo bash -c "$(declare -f main); main"
fi
