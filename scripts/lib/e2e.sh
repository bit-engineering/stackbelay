# Shared helpers of the e2e-*.sh scripts. Source from the script:
#     . "$(dirname "$0")/lib/e2e.sh"
# Sets the strict mode and moves to the repository root, then provides
# the output helpers, state, log_field and the manager-UI helpers
# (c, job_state, wait_job). Each script keeps its own WORK setup,
# cleanup trap and test-specific helpers.
#
# The manager-UI helpers read the globals their scripts set: JAR
# (cookie jar), B (base URL) and DIR (stack directory, for state).

set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

pass() { printf '  \033[32mok\033[0m   %s\n' "$*"; }
fail() {
	printf '  \033[31mFAIL\033[0m %s\n' "$*"
	if [[ -n "${FAIL_HINT:-}" ]]; then
		echo "$FAIL_HINT"
	fi
	exit 1
}
step() { printf '\n== %s\n' "$*"; }

# state <service>: container state in the stack directory $DIR ("" if none).
state() {
	docker compose --project-directory "$DIR" ps --all --format '{{.Service}} {{.State}}' |
		awk -v s="$1" '$1 == s { print $2 }'
}

# log_field <file> <msg> <field>: value of a JSON field from the worker
# log line with the given msg.
log_field() {
	python3 -I -c '
import json, sys
for line in open(sys.argv[1]):
    try: rec = json.loads(line)
    except ValueError: continue
    if rec.get("msg") == sys.argv[2]: print(rec.get(sys.argv[3], ""))
' "$1" "$2" "$3"
}

# c: curl with the cookie jar $JAR against the manager UI.
c() { curl -sS -c "$JAR" -b "$JAR" "$@"; }

# job_state <job path>: state badge of the job page ("" while the manager
# is down).
job_state() { c "$B$1" 2>/dev/null | grep -o 'badge [a-z]*">[a-z]*' | head -1 | sed 's/.*>//' || true; }

# wait_job <job path> [tries]: final state of a job, polling job_state
# every 2 s (120 tries by default).
wait_job() {
	local s tries="${2:-120}"
	for _ in $(seq 1 "$tries"); do
		s="$(job_state "$1")"
		case "$s" in succeeded | failed | cancelled) echo "$s"; return ;; esac
		sleep 2
	done
	echo timeout
}
