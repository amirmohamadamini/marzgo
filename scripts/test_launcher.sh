#!/usr/bin/env bash
# Run the actual process-substitution entry point without sudo, Docker or network.
set -euo pipefail
tmpdir=$(mktemp -d)
trap 'rm -rf -- "$tmpdir"' EXIT
export FIXTURE=$tmpdir
mkdir -p "$FIXTURE/repo/scripts"
cat > "$FIXTURE/repo/scripts/migrate" <<'PY'
import os, pathlib, sys
assert sys.argv[1:] == ["python-node"]
assert input() == "SWITCH"
pathlib.Path(os.environ["FIXTURE"], "ran").write_text(sys.argv[0])
PY
tar -czf "$FIXTURE/archive.tar.gz" -C "$FIXTURE" repo
cat > "$FIXTURE/sudo" <<'SH'
#!/bin/sh
exec "$@"
SH
cat > "$FIXTURE/curl" <<'SH'
#!/bin/sh
cp "$FIXTURE/archive.tar.gz" "$4"
SH
cat > "$FIXTURE/docker" <<'SH'
#!/bin/sh
exit 0
SH
chmod +x "$FIXTURE"/{sudo,curl,docker}
export PATH="$FIXTURE:$PATH"
bash <(cat migrate.sh) <<< ""
[[ ! -e "$FIXTURE/ran" ]]
if bash <(cat migrate.sh) <<< "--rollback"; then exit 1; fi
bash <(cat migrate.sh) <<< $'python-node\nSWITCH'
[[ -s "$FIXTURE/ran" && ! -e "$(cat "$FIXTURE/ran")" ]]
