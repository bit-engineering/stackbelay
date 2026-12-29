#!/usr/bin/env bash
# Tears down a demo instance started by demo-up.sh: the compose project
# (manager, restserver, ntfy and their network), the demo stack containers,
# the worker containers of the demo jobs and the temp directory.
# Usage: scripts/demo-down.sh [WORK dir]
# (without argument: the newest /tmp/stackbelay-demo.* directory).
#
# Demo stack containers are removed by their compose working_dir label
# under the demo's stacks root, never by project name: project names like
# "website" may also be used by other projects on the same host.
set -euo pipefail

if [[ $# -ge 1 ]]; then
	WORK="$1"
else
	WORK="$(ls -dt "${TMPDIR:-/tmp}"/stackbelay-demo.* 2>/dev/null | head -1)"
fi
[[ -n "$WORK" && -d "$WORK" ]] || { echo "no demo instance found (pass the WORK dir)"; exit 1; }
if [[ -f "$WORK/demo-env.sh" ]]; then
	# shellcheck disable=SC1090
	source "$WORK/demo-env.sh"
else
	# demo-up.sh did not finish (no demo-env.sh yet): derive what we can
	PROJECT="${PROJECT:-stackbelay-demo}"
	ROOT="$WORK/stacks"
	STACKS="$(ls "$ROOT" 2>/dev/null | tr '\n' ' ')"
fi

docker compose -f "$WORK/compose.yml" -p "$PROJECT" down --remove-orphans >/dev/null 2>&1 || true
for s in $STACKS; do
	ids="$(docker ps -aq --filter "label=com.docker.compose.project.working_dir=$ROOT/$s")"
	[[ -n "$ids" ]] && docker rm -f $ids >/dev/null 2>&1 || true
done
# Only the workers of this demo's jobs, never other jobs on this host.
for job in "$WORK"/data/jobs/*/; do
	[[ -d "$job" ]] && docker rm -f "stackbelay-job-$(basename "$job" | tr 'A-Z' 'a-z')" >/dev/null 2>&1
done
# The worker runs as root: remove its files through a container.
docker run --rm -v "$(dirname "$WORK"):/p" busybox:1.36 rm -rf "/p/$(basename "$WORK")" >/dev/null 2>&1 || rm -rf "$WORK"
# The dangling demo image and the pulled demo images stay in the local
# docker image store on purpose (they are small and shared with other runs).
echo "demo instance $WORK removed"
