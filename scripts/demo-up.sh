#!/usr/bin/env bash
# Demo instance of StackBelay for the documentation screenshots.
#
# Everything runs in one docker compose project ("stackbelay-demo"): the
# manager as a container (like every real deployment — releases publish the
# image only), a restic rest-server and ntfy as services on the same
# network. Workers join the manager's network automatically (issue #72),
# so repository URLs use service names: rest:http://restserver:8000/...
#
# The demo stacks themselves run on the host's default bridge (workers
# reach them through the Docker socket, not the network). Everything is
# seeded through the web UI (curl) so the data is real: repositories,
# backups, schedules, users, a failed job with its ntfy notification, an
# orphan container, a dangling image and an available update. Writes
# $WORK/shots.json for shoot.mjs and $WORK/demo-env.sh for demo-down.sh.
#
# Requirements: docker (with compose plugin and buildx) usable without
# sudo, restic >= 0.17, curl, python3. Pulls nginx:alpine, redis:alpine,
# busybox:1.36, restic/rest-server:0.13.0, binwiederhier/ntfy:v2.11.0 and
# golang (for the image build). Linux only (bind mounts of /tmp paths).
# Usage: scripts/demo-up.sh   (PORT=18090, NTFY_PORT=18092, REST_PORT=18000)
#        scripts/demo-down.sh (tears everything down)
set -euo pipefail

cd "$(dirname "$0")/.."
WORK="$(mktemp -d "${TMPDIR:-/tmp}/stackbelay-demo.XXXXXX")"
ROOT="$WORK/stacks"
PORT="${PORT:-18090}"
NTFY_PORT="${NTFY_PORT:-18092}"
REST_PORT="${REST_PORT:-18000}"
PROJECT=stackbelay-demo
B="http://127.0.0.1:$PORT"
NTFY_B="http://127.0.0.1:$NTFY_PORT"
# Host-side restic CLI only (nas seeding); StackBelay itself stores the
# service-name URLs rest:http://restserver:8000/...
REST_LOCAL="rest:http://127.0.0.1:$REST_PORT"
JAR="$WORK/cookies"
IMAGE=stackbelay-demo:latest
REPO_PW="demo-repo-secret"
DEMO_PW="demo-admin-password"
STACKS="website api mqtt legacy broken standby"

pass() { printf '  \033[32mok\033[0m %s\n' "$*"; }
fail() {
	printf '\033[31mFAIL\033[0m %s\n' "$*"
	echo "manager log: docker compose -f $WORK/compose.yml -p $PROJECT logs manager"
	echo "kept for inspection; clean up with: scripts/demo-down.sh $WORK"
	exit 1
}
step() { printf '\n== %s\n' "$*"; }

c() { curl -sS -c "$JAR" -b "$JAR" "$@"; }
compose() { docker compose -f "$WORK/compose.yml" -p "$PROJECT" "$@"; }
# job_state <job path>: state badge of the job page.
job_state() { c "$B$1" | grep -o 'badge [a-z]*">[a-z]*' | head -1 | sed 's/.*>//'; }
wait_job() { # <job path> -> final state
	local s
	for _ in $(seq 1 150); do
		s="$(job_state "$1")"
		case "$s" in succeeded | failed | cancelled) echo "$s"; return ;; esac
		sleep 2
	done
	echo timeout
}
# submit <path> [fields...]: POST with CSRF, prints "CODE JOBPATH".
submit() {
	local path="$1"; shift
	c -o /dev/null -w '%{http_code} %{redirect_url}' --data-urlencode "csrf_token=$T" "$@" "$B$path"
}
backup() { # <stack>: queue a backup, wait, return job path
	local out code job
	out="$(submit "/stacks/$1/backup")"
	read -r code job <<<"$out"
	job="${job#"$B"}"
	[[ "$code" == 303 && "$job" == /jobs/* ]] || fail "backup of $1: HTTP $code"
	echo "$job"
}
# http_up <url>: any HTTP answer counts as up (rest-server answers 405 on /).
http_up() { [[ "$(curl -s -o /dev/null -w '%{http_code}' "$1")" != 000 ]]; }

step "build the image (manager + worker)"
docker build --quiet -f deploy/Dockerfile --build-arg VERSION=demo -t "$IMAGE" . >/dev/null
pass "$IMAGE"

step "demo stacks in $WORK"
mkdir -p "$ROOT" "$WORK/rest-data" "$WORK/data"

# Refuse early when a name is already taken by another project on this
# host (an older manual demo, another session's test).
if [[ -n "$(docker ps -aq --filter label=com.docker.compose.project=$PROJECT)" ]]; then
	fail "compose project '$PROJECT' already exists (run scripts/demo-down.sh first)"
fi
for s in $STACKS; do
	if [[ -n "$(docker ps -aq --filter "label=com.docker.compose.project=$s")" ]]; then
		fail "project name '$s' is used by containers from another directory"
	fi
done

# website: the main demo stack (status, backups, compose, logs, restore,
# update, schedules, job log screenshots). nginx plus a logger that
# produces log lines for the Logs tab.
mkdir -p "$ROOT/website/html"
cat >"$ROOT/website/html/index.html" <<'HTML'
<!doctype html><title>website</title><h1>It works — demo stack of StackBelay</h1>
HTML
cat >"$ROOT/website/compose.yml" <<'YML'
services:
  web:
    image: nginx:alpine
    ports: ["127.0.0.1:18080:80"]
    volumes: ["./html:/usr/share/nginx/html:ro"]
    environment:
      DEMO_MODE: ${DEMO_MODE:-off}
    healthcheck:
      test: ["CMD", "wget", "-q", "-O", "/dev/null", "http://localhost"]
      interval: 10s
  logger:
    image: busybox:1.36
    command: ["sh", "-c", "i=0; while true; do i=$((i+1)); echo \"$(date -u +%H:%M:%S) demo log line $i from the website stack\"; sleep 5; done"]
YML
cat >"$ROOT/website/.env" <<'ENV'
# Demo values of the website stack (edited in the Compose tab)
DEMO_MODE=on
ENV

# api: redis, later loses its "temp" service (orphan container for the
# host cleanup screenshot).
mkdir -p "$ROOT/api"
cat >"$ROOT/api/compose.yml" <<'YML'
services:
  cache:
    image: redis:alpine
    command: ["redis-server", "--save", "", "--appendonly", "no"]
  temp:
    image: busybox:1.36
    command: ["sleep", "3600"]
YML

# mqtt: running at first, stopped later (stopped stack in the overview).
mkdir -p "$ROOT/mqtt"
cat >"$ROOT/mqtt/compose.yml" <<'YML'
services:
  broker:
    image: busybox:1.36
    command: ["sh", "-c", "echo mqtt demo broker; exec sleep 3600"]
YML

# legacy: no repository (attention item in the overview).
mkdir -p "$ROOT/legacy"
cat >"$ROOT/legacy/compose.yml" <<'YML'
services:
  app:
    image: busybox:1.36
    command: ["sleep", "3600"]
YML

# broken: one service stopped by hand (degraded) and a repository that
# vanishes before its backup (failed job, ntfy notification).
mkdir -p "$ROOT/broken"
cat >"$ROOT/broken/compose.yml" <<'YML'
services:
  app:
    image: busybox:1.36
    command: ["sh", "-c", "echo broken demo app; exec sleep 3600"]
  worker:
    image: busybox:1.36
    command: ["sleep", "3600"]
YML

# standby: expected to be off (standby intent with a note).
mkdir -p "$ROOT/standby"
cat >"$ROOT/standby/compose.yml" <<'YML'
services:
  app:
    image: busybox:1.36
    command: ["sleep", "3600"]
YML

for s in $STACKS; do
	(cd "$ROOT/$s" && docker compose up --detach --quiet-pull >/dev/null 2>&1)
done
sleep 3
for s in $STACKS; do
	docker compose --project-directory "$ROOT/$s" ps --format '{{.Service}} {{.State}}' | grep -q running \
		|| fail "stack $s not running"
done
pass "6 demo stacks running"

step "compose project: manager, restserver, ntfy on one network"
cat >"$WORK/compose.yml" <<YML
name: $PROJECT
services:
  manager:
    image: $IMAGE
    environment:
      STACKS_ROOT: $ROOT
      STACKBELAY_DATA_DIR: /data
      STACKBELAY_HOSTNAME: homelab
      STACKBELAY_ALLOW_INSECURE_HTTP: "true"
      STACKBELAY_NTFY_URL: http://ntfy/homelab-backups
      TZ: Europe/Berlin
    ports: ["127.0.0.1:$PORT:8080"]
    volumes:
      # Same path inside and outside: workers and compose must see the
      # stacks where the Docker daemon sees them.
      - $ROOT:$ROOT
      - /var/run/docker.sock:/var/run/docker.sock
      - $WORK/data:/data
  restserver:
    image: restic/rest-server:0.13.0
    environment:
      DISABLE_AUTHENTICATION: "1"
    volumes:
      - $WORK/rest-data:/data
    ports: ["127.0.0.1:$REST_PORT:8000"] # host-side restic CLI only
  ntfy:
    image: binwiederhier/ntfy:v2.11.0
    command: serve
    ports: ["127.0.0.1:$NTFY_PORT:80"] # host probing; the UI uses http://ntfy
YML
compose up --detach --quiet-pull >/dev/null
for _ in $(seq 1 75); do curl -sf "$B/healthz" >/dev/null && break; sleep 0.4; done
curl -sf "$B/healthz" >/dev/null || fail "manager not healthy"
for _ in $(seq 1 50); do http_up "http://127.0.0.1:$REST_PORT/" && break; sleep 0.2; done
http_up "http://127.0.0.1:$REST_PORT/" || fail "rest-server not reachable"
for _ in $(seq 1 50); do curl -sf "$NTFY_B/v1/health" >/dev/null && break; sleep 0.2; done
curl -sf "$NTFY_B/v1/health" >/dev/null || fail "ntfy not healthy"
# The service names must resolve from the manager's network (issue #72):
# workers join it automatically, the manager itself is on it.
compose exec -T manager getent hosts restserver >/dev/null || fail "restserver does not resolve in the manager network"
pass "manager on $B, restserver + ntfy as services (rest:http://restserver:8000/...)"

step "login"
PW="$(compose logs manager 2>/dev/null | grep -o 'INITIAL ADMIN PASSWORD (user "admin"): [^ ]*' | awk '{print $NF}' | head -1)"
[[ -n "$PW" ]] || fail "no initial admin password in the manager log"
c -o /dev/null -d "username=admin" --data-urlencode "password=$PW" "$B/login"
T="$(c "$B/account/password" | grep -o 'csrf_token" value="[^"]*' | head -1 | cut -d'"' -f3)"
[[ -n "$T" ]] || fail "no CSRF token"
c -o /dev/null --data-urlencode "csrf_token=$T" --data-urlencode "current=$PW" \
	-d "new=$DEMO_PW&confirm=$DEMO_PW" "$B/account/password"
c "$B/" | grep -q 'href="/stacks/website"' || fail "stacks not listed"
pass "logged in, 6 stacks discovered"

step "foreign snapshots for the import screenshot (host nas)"
for s in immich nextcloud paperless; do
	mkdir -p "$WORK/nas/$s/data"
	echo "demo data of $s" >"$WORK/nas/$s/data/value.txt"
done
export RESTIC_PASSWORD="$REPO_PW"
restic -r "$REST_LOCAL/nas-2026" init >/dev/null
for s in immich nextcloud paperless; do
	restic -r "$REST_LOCAL/nas-2026" --host nas backup "$WORK/nas/$s" >/dev/null
	echo "more demo data of $s" >>"$WORK/nas/$s/data/value.txt"
	restic -r "$REST_LOCAL/nas-2026" --host nas backup "$WORK/nas/$s" >/dev/null
done
restic -r "$REST_LOCAL/old-nas" init >/dev/null
unset RESTIC_PASSWORD
pass "nas-2026: 3 foreign stacks, 2 snapshots each; old-nas initialized (removed later)"

step "repositories (service-name URLs)"
add_repo() { # <name> <path on the rest-server>: adds a repository, prints its id
	local page id
	page="$(c --data-urlencode "csrf_token=$T" -d "name=$1" -d "type=rest" \
		--data-urlencode "rest_url=http://restserver:8000/$2" --data-urlencode "password=$REPO_PW" \
		"$B/admin/repositories")"
	id="$(grep -o "action=\"/admin/repositories/[0-9]*/init\"" <<<"$page" | grep -o '[0-9]*' | head -1)"
	[[ -n "$id" ]] || id="$(grep -o "/admin/repositories/[0-9]*" <<<"$page" | grep -o '[0-9]*' | head -1)"
	[[ -n "$id" ]] || fail "repository $1 not added"
	echo "$id"
}
HOME_REPO="$(add_repo homelab-2026 homelab-2026)"
c --data-urlencode "csrf_token=$T" "$B/admin/repositories/$HOME_REPO/init" |
	grep -q 'Repository initialized' || fail "homelab-2026 init failed"
NAS_REPO="$(add_repo nas-2026 nas-2026)"
BROKEN_REPO="$(add_repo old-nas old-nas)"
pass "homelab-2026 (id $HOME_REPO, initialized), nas-2026 (id $NAS_REPO), old-nas (id $BROKEN_REPO)"

use_repo() { # <stack> <repo id>
	c -o /dev/null --data-urlencode "csrf_token=$T" -d "repository=$2" "$B/stacks/$1/repository"
}
use_repo website "$HOME_REPO"
use_repo api "$HOME_REPO"
use_repo mqtt "$HOME_REPO"
use_repo broken "$BROKEN_REPO"
pass "repositories chosen for website, api, mqtt, broken"

step "backups (real jobs through the workers, service-name repo URLs)"
JOB_WEBSITE_1="$(backup website)"
[[ "$(wait_job "$JOB_WEBSITE_1")" == succeeded ]] || fail "website backup 1 failed"
JOB_WEBSITE_2="$(backup website)"
[[ "$(wait_job "$JOB_WEBSITE_2")" == succeeded ]] || fail "website backup 2 failed"
JOB_WEBSITE_3="$(backup website)"
[[ "$(wait_job "$JOB_WEBSITE_3")" == succeeded ]] || fail "website backup 3 failed"
JOB_API="$(backup api)"
[[ "$(wait_job "$JOB_API")" == succeeded ]] || fail "api backup failed"
JOB_MQTT="$(backup mqtt)"
[[ "$(wait_job "$JOB_MQTT")" == succeeded ]] || fail "mqtt backup failed"
pass "5 backups succeeded through rest:http://restserver:8000/... (website x3: $JOB_WEBSITE_1 .. $JOB_WEBSITE_3)"

step "schedules of website"
c -o /dev/null --data-urlencode "csrf_token=$T" --data-urlencode "cron_expr=0 3 * * *" \
	-d "job_type=backup" "$B/stacks/website/schedules"
c -o /dev/null --data-urlencode "csrf_token=$T" --data-urlencode "cron_expr=0 4 * * 0" \
	-d "job_type=update" "$B/stacks/website/schedules"
c "$B/stacks/website/settings" | grep -q '0 3 \* \* \*' || fail "backup schedule missing"
c "$B/stacks/website/settings" | grep -q '0 4 \* \* 0' || fail "update schedule missing"
pass "daily backup and weekly update schedule"

step "users"
for u in anna ben chris dave; do
	c -o /dev/null --data-urlencode "csrf_token=$T" -d "username=$u" "$B/admin/users"
done
USERS_PAGE="$(c "$B/admin/users")"
CHRIS_ID="$(grep -o 'action="/admin/users/[0-9]*"' <<<"$USERS_PAGE" | grep -o '[0-9]*' | sed -n '3p')"
DAVE_ID="$(grep -o 'action="/admin/users/[0-9]*"' <<<"$USERS_PAGE" | grep -o '[0-9]*' | sed -n '4p')"
[[ -n "$CHRIS_ID" && -n "$DAVE_ID" ]] || fail "user ids not found"
c -o /dev/null --data-urlencode "csrf_token=$T" -d "is_admin=on" "$B/admin/users/$CHRIS_ID"
c -o /dev/null --data-urlencode "csrf_token=$T" -d "disabled=on" "$B/admin/users/$DAVE_ID"
pass "anna, ben, chris (admin), dave (disabled)"

step "standby intent"
c -o /dev/null --data-urlencode "csrf_token=$T" -d "backup=required" -d "run=standby" \
	--data-urlencode "standby_note=Moving from the old NAS" "$B/stacks/standby/intent"
c "$B/stacks/standby/settings" | grep -q 'Moving from the old NAS' || fail "standby note not saved"
pass "standby stack with note"

step "degraded and stopped stacks, failed backup with notification"
docker stop "$(docker compose --project-directory "$ROOT/broken" ps -q worker)" >/dev/null
(cd "$ROOT/mqtt" && docker compose stop >/dev/null 2>&1)
# The old-nas repository vanishes from the rest-server before the backup.
mv "$WORK/rest-data/old-nas" "$WORK/rest-data/old-nas-gone"
JOB_BROKEN="$(backup broken)"
[[ "$(wait_job "$JOB_BROKEN")" == failed ]] || fail "broken backup did not fail"
mv "$WORK/rest-data/old-nas-gone" "$WORK/rest-data/old-nas"
pass "broken degraded, mqtt stopped, backup $JOB_BROKEN failed (notification sent)"

step "orphan container and dangling image (host cleanup)"
cat >"$ROOT/api/compose.yml" <<'YML'
services:
  cache:
    image: redis:alpine
    command: ["redis-server", "--save", "", "--appendonly", "no"]
YML
(cd "$ROOT/api" && docker compose up --detach >/dev/null 2>&1)
ORPHAN="$(docker ps -aq --filter name=api-temp)"
[[ -n "$ORPHAN" ]] || fail "no orphan container"
docker stop $ORPHAN >/dev/null
mkdir -p "$WORK/dangling"
printf 'FROM busybox:1.36\nLABEL demo=dangling\n' >"$WORK/dangling/Dockerfile"
docker build --quiet "$WORK/dangling" >/dev/null
pass "orphan container stopped, dangling image built"

step "available update for website (compose names a newer tag than the container runs)"
sed -i 's|image: nginx:alpine|image: nginx:1.27-alpine|' "$ROOT/website/compose.yml"
docker pull --quiet nginx:1.27-alpine >/dev/null
c -o /dev/null --data-urlencode "csrf_token=$T" "$B/stacks/website/update/check"
sleep 2
c "$B/stacks/website" | grep -q -i 'update available\|can be updated' || fail "no update available shown"
pass "update check: website can be updated"

step "snapshot list refreshed"
sleep 10 # refresh cooldown
c -o /dev/null --data-urlencode "csrf_token=$T" "$B/stacks/website/snapshots/refresh"
SNAP="$(c "$B/stacks/website/backups" | grep -o 'restore?snapshot=[0-9a-f]*' | head -1 | cut -d= -f2)"
[[ -n "$SNAP" ]] || fail "no snapshot listed for website"
pass "newest website snapshot ${SNAP:0:8}"

step "wait for the ntfy notification"
NOTIFIED=0
for _ in $(seq 1 30); do
	if curl -sf "$NTFY_B/homelab-backups/json?poll=1" | grep -q '"event":"message"'; then NOTIFIED=1; break; fi
	sleep 2
done
[[ "$NOTIFIED" == 1 ]] || fail "no ntfy notification arrived"
pass "notification arrived on homelab-backups"

cat >"$WORK/shots.json" <<JSON
{
  "base": "$B",
  "ntfy": "$NTFY_B",
  "network": "${PROJECT}_default",
  "out": "$WORK/shots",
  "websiteJob": "$JOB_WEBSITE_1",
  "snapshot": "$SNAP",
  "nasRepo": "$NAS_REPO"
}
JSON
cat >"$WORK/demo-env.sh" <<ENV
WORK="$WORK"
ROOT="$ROOT"
PORT="$PORT"
NTFY_PORT="$NTFY_PORT"
REST_PORT="$REST_PORT"
PROJECT="$PROJECT"
STACKS="$STACKS"
ENV
mkdir -p "$WORK/shots"

step "demo instance ready"
echo "  manager:  $B  (admin / $DEMO_PW)"
echo "  ntfy:     $NTFY_B  (UI: http://ntfy on the $PROJECT network)"
echo "  repos:    rest:http://restserver:8000/..."
echo "  shots:    scripts/shots/shoot.mjs reads $WORK/shots.json"
echo "  stop:     scripts/demo-down.sh $WORK"
