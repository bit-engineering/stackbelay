#!/usr/bin/env bash
# Takes the documentation screenshots from a running demo instance
# (scripts/demo-up.sh) with the official playwright container on the demo
# network, so the shots reach the manager and ntfy by service name.
#
# Usage: scripts/shots/run-shots.sh [WORK dir]
#        (without argument: the newest /tmp/stackbelay-demo.* directory)
# Env:   ONLY=overview,logs,...   take only these shots
#        IMAGE=mcr.microsoft.com/playwright:v1.49.1
set -euo pipefail
cd "$(dirname "$0")/../.."

IMAGE="${IMAGE:-mcr.microsoft.com/playwright:v1.49.1}"

if [[ $# -ge 1 ]]; then
	WORK="$1"
else
	WORK="$(ls -dt "${TMPDIR:-/tmp}"/stackbelay-demo.* 2>/dev/null | head -1)"
fi
[[ -n "$WORK" && -f "$WORK/shots.json" ]] || {
	echo "no demo instance found (pass the WORK dir; run scripts/demo-up.sh first)"
	exit 1
}

# shots.json -> uppercased env vars (BASE, NTFY, NETWORK, OUT, WEBSITEJOB, ...)
eval "$(python3 - "$WORK/shots.json" <<'PY'
import json, shlex, sys
d = json.load(open(sys.argv[1]))
for k, v in d.items():
    print(f"{k.upper()}={shlex.quote(str(v))}")
PY
)"

mkdir -p "$WORK/shots"

# npm package version matching the image tag (v1.49.1 -> 1.49.1); the image
# bundles the browsers, entry.sh installs the package into a cached volume.
PW_VERSION="${IMAGE##*:}"
PW_VERSION="${PW_VERSION#v}"
docker volume create stackbelay-shots-pw >/dev/null

docker run --rm --ipc=host \
	--network "$NETWORK" \
	-v stackbelay-shots-pw:/pw \
	-v "$WORK/shots:/shots" \
	-v "$PWD/scripts/shots:/scripts:ro" \
	-e MANAGER_URL="http://manager:8080" \
	-e NTFY_URL="http://ntfy" \
	-e OUT_DIR=/shots \
	-e JOB_PATH="$WEBSITEJOB" \
	-e SNAPSHOT="$SNAPSHOT" \
	-e NAS_REPO="$NASREPO" \
	-e PW_VERSION="$PW_VERSION" \
	-e ONLY="${ONLY:-}" \
	"$IMAGE" \
	sh /scripts/entry.sh

echo "shots in $WORK/shots"
