package notify

import (
	"testing"

	"github.com/bit-engineering/stackbelay/internal/jobs"
)

func TestReason(t *testing.T) {
	// Error texts as the pipelines, the worker and the dispatcher write them.
	tests := []struct{ err, want string }{
		{"repository not reachable: Fatal: unable to open config file: Stat: Get \"https://user@nas:8000/repo/config\"", "repository unreachable"},
		{"update failed and was rolled back to snapshot 1a2b3c4d: stack is not healthy: services failed: gitea (unhealthy)", "service gitea (unhealthy)"},
		{"compose change failed and was rolled back to snapshot 1a2b3c4d: stack is not healthy: services failed: app (exited), db (unhealthy)", "services app (exited), db (unhealthy)"},
		{"update failed: stack is not healthy: services failed: gitea (unhealthy)\nrollback to snapshot 1a2b3c4d failed: restoring snapshot: exit status 1", "rollback failed"},
		{"update failed and was not rolled back (no repository): starting stack: exit status 1", "failed without rollback (no repository)"},
		{"downtime timeout (1h0m0s, STACKBELAY_DOWNTIME_TIMEOUT) exceeded: the final snapshot was aborted", "downtime timeout"},
		{"job timeout (6h0m0s) exceeded: restoring snapshot: signal: killed", "job timeout"},
		{"pulling images (the stack was not changed): exit status 18", "pull failed"},
		{"pre-stop snapshot (the stack was not stopped): restic backup: the repository is locked by another process (maintenance such as prune running?): x",
			"repository locked (maintenance running?)"},
		{"repository not reachable: restic cat: the repository is locked by another process (maintenance such as prune running?): x",
			"repository locked (maintenance running?)"},
		{"final snapshot: exit status 3\nrestarting stack: exit status 1", "restart failed"},
		{"final snapshot: exit status 3", "snapshot failed"},
		{"stopping stack: exit status 1", "stop failed"},
		{"stack is not healthy: context deadline exceeded", "services did not become healthy"},
		{"starting job: the stack has no repository", "no repository"},
		{"the worker container disappeared without reporting a result", "worker lost"},
		{"the worker container stopped (exit code 137) without reporting a result", "worker lost"},
		{"snapshot 1a2b3c4d not found (or ambiguous)", "snapshot not found"},
		{"compose.yaml was changed after it was opened in the editor; nothing was applied", "compose file changed meanwhile"},
		{"something nobody expected", "see job log"},
		// A service list with something that is not a service name is not
		// echoed.
		{"stack is not healthy: services failed: $(evil) (unhealthy)", "services did not become healthy"},
	}
	for _, tt := range tests {
		if got := Reason("", tt.err); got != tt.want {
			t.Errorf("Reason(%q) = %q, want %q", tt.err, got, tt.want)
		}
	}
}

func TestReasonCode(t *testing.T) {
	// A failure code wins over the error text, which changes; an unknown
	// or empty code falls back to the text matching.
	tests := []struct {
		code jobs.FailureCode
		err  string
		want string
	}{
		{jobs.CodeContinueWithout, "update failed and was not rolled back (continue-without): boom", "failed without rollback (continue-without)"},
		{jobs.CodeContinueWithout, "any text at all", "failed without rollback (continue-without)"},
		{jobs.CodeRollbackFailed, "update failed: x\nrollback to snapshot abc failed: y", "rollback failed"},
		{jobs.CodeNewProblems, "new problems after the change: app (unhealthy)", "new problems after the change"},
		{jobs.CodeNoMethod, "no available rollback method: every entry failed", "no rollback method available"},
		{jobs.CodeRetainedSnapshot, "a retained snapshot from a previous failed change exists at ...", "previous change left a retained snapshot"},
		{"", "repository not reachable: x", "repository unreachable"}, // no code: text fallback
		{"unknown-code", "repository not reachable: x", "repository unreachable"},
		{jobs.CodeNewProblems, "", "new problems after the change"},
	}
	for _, tt := range tests {
		if got := Reason(tt.code, tt.err); got != tt.want {
			t.Errorf("Reason(%q, %q) = %q, want %q", tt.code, tt.err, got, tt.want)
		}
	}
}
