package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/rollback"
)

// Issue #70: the problem-set helpers.
func TestProblemSet(t *testing.T) {
	services := []docker.ServiceState{
		{Name: "ok", Defined: true, State: "running"},
		{Name: "checked", Defined: true, State: "running", Health: "healthy"},
		{Name: "starting", Defined: true, State: "running", Health: "starting"}, // wait, not a problem
		{Name: "unhealthy", Defined: true, State: "running", Health: "unhealthy"},
		{Name: "exited", Defined: true, State: "exited"},
		{Name: "dead", Defined: true, State: "dead"},
		{Name: "restarting", Defined: true, State: "restarting"},
		{Name: "created", Defined: true, State: "created"},
		{Name: "nocontainer", Defined: true},
		{Name: "orphan", State: "exited"}, // not defined: not part of the set
	}
	got := problemSet(services)
	want := map[problem]bool{
		{"unhealthy", kindUnhealthy}:    true,
		{"exited", kindExited}:          true,
		{"dead", kindExited}:            true,
		{"restarting", kindRestarting}:  true,
		{"created", kindNotRunning}:     true,
		{"nocontainer", kindNotRunning}: true,
	}
	if len(got) != len(want) {
		t.Fatalf("problemSet = %v, want %v", got, want)
	}
	for p := range want {
		if !got[p] {
			t.Errorf("problemSet misses %v", p)
		}
	}
}

func TestAfterProblemSetTimeout(t *testing.T) {
	services := []docker.ServiceState{
		{Name: "app", Defined: true, State: "running", Health: "starting"},
		{Name: "db", Defined: true, State: "running", Health: "healthy"},
	}
	// Without a timeout, "starting" is a wait, not a problem.
	if got := afterProblemSet(services, []string{"app"}, false); len(got) != 0 {
		t.Fatalf("afterProblemSet without timeout = %v", got)
	}
	// On a settle timeout the still-starting verify service counts as
	// unhealthy; a service outside the verify list keeps its natural kind.
	got := afterProblemSet(services, []string{"app"}, true)
	if !got[problem{"app", kindUnhealthy}] || len(got) != 1 {
		t.Fatalf("afterProblemSet with timeout = %v", got)
	}
	// A verify service gone from the list counts as not running.
	got = afterProblemSet(services[:1], []string{"app", "gone"}, true)
	if !got[problem{"gone", kindNotRunning}] {
		t.Fatalf("gone verify service: %v", got)
	}
}

func TestNewProblems(t *testing.T) {
	before := map[problem]bool{{"db", kindUnhealthy}: true, {"tool", kindExited}: true}
	after := map[problem]bool{{"db", kindExited}: true, {"tool", kindExited}: true, {"app", kindUnhealthy}: true}
	got := newProblems(before, after)
	// "db unhealthy" -> "db exited" is a new (service, kind) pair: worse,
	// not the same problem. "tool exited" is unchanged.
	want := []problem{{"app", kindUnhealthy}, {"db", kindExited}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("newProblems = %v, want %v", got, want)
	}
	if s := formatProblems(got); s != "app (unhealthy), db (exited)" {
		t.Fatalf("formatProblems = %q", s)
	}
}

// TestChangeStateDelta covers the decision table of issue #70 at the
// pipeline level: roll back iff a problem appears that was not there at
// job start — over the whole stack, not only the verified services.
func TestChangeStateDelta(t *testing.T) {
	// afterUp returns a copy of the default services with db changed.
	withDB := func(e *env, mutate func(*docker.ServiceState)) {
		e.docker.afterUp = append([]docker.ServiceState(nil), e.docker.services...)
		mutate(&e.docker.afterUp[1]) // db
	}
	tests := []struct {
		name       string
		setup      func(e *env)
		wantRolled bool
		wantErr    string // substring; "" = accepted
	}{
		{
			// The health wait passes (it only verifies app), but db —
			// an unchanged service — is unhealthy after: the whole-stack
			// delta rolls back.
			name: "wait passes, unchanged service broke",
			setup: func(e *env) {
				withDB(e, func(s *docker.ServiceState) { s.Health = "unhealthy" })
			},
			wantRolled: true, wantErr: "rolled back to snapshot",
		},
		{
			// A fixed, B broken: any new problem triggers the rollback,
			// no count comparison.
			name: "swap: one fixed, another broken",
			setup: func(e *env) {
				e.docker.services[0].Health = "unhealthy" // app unhealthy before
				withDB(e, func(s *docker.ServiceState) { s.Health = "unhealthy" })
				e.docker.afterUp[0].Health = "" // app healthy after
			},
			wantRolled: true, wantErr: "rolled back to snapshot",
		},
		{
			// "db unhealthy" -> "db not running" counts as worse, not as
			// the same problem (the (service, kind) comparison).
			name: "unhealthy becomes exited: worse kind",
			setup: func(e *env) {
				e.docker.services[1].Health = "unhealthy" // db unhealthy before
				withDB(e, func(s *docker.ServiceState) { s.State = "exited"; s.Health = "" })
			},
			wantRolled: true, wantErr: "rolled back to snapshot",
		},
		{
			// Timeout on a service that was fine before: a new problem.
			// The wait ends by its real deadline; the timeout is
			// decided by the wait's context, not by the error.
			name: "settle timeout on a fine service",
			setup: func(e *env) {
				e.p.UpdateHealthTimeout = 50 * time.Millisecond
				e.docker.waitHealthyKill = fmt.Errorf("services not healthy: app: %w", context.DeadlineExceeded)
				withDB(e, func(s *docker.ServiceState) {}) // db unchanged
				e.docker.afterUp[0].Health = "starting"    // app still starting
			},
			wantRolled: true, wantErr: "rolled back to snapshot",
		},
		{
			// A pre-existing problem that is gone after: improved, accepted.
			name: "pre-existing problem fixed: accepted",
			setup: func(e *env) {
				e.docker.services[0].Health = "unhealthy"  // app unhealthy before
				withDB(e, func(s *docker.ServiceState) {}) // after: app healthy again
				e.docker.afterUp[0].Health = ""
			},
			wantErr: "",
		},
		{
			// Degraded before and degraded the same way after: accepted
			// with a note (covered in detail in TestUpdate).
			name: "degraded same: accepted",
			setup: func(e *env) {
				e.docker.services[0].Health = "unhealthy"
				e.docker.failOn["WaitHealthy"] = errBoom
			},
			wantErr: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := rollbackEnv(t)
			tt.setup(e)
			c := change{name: "update", methods: []rollback.Method{rollback.MethodRestic}, apply: okApply}
			res, err := e.p.runChange(context.Background(), e.stack, c)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				if res.RolledBack {
					t.Fatalf("rolled back: %+v", res)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if !res.RolledBack {
				t.Fatalf("not rolled back: %+v", res)
			}
			if tt.name == "settle timeout on a fine service" && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("timeout error not preserved: %v", err)
			}
		})
	}
}

// judgeChange: the pure state-delta decision of runChange (issue #70,
// extracted for #100).
func TestJudgeChange(t *testing.T) {
	clean := map[problem]bool{}
	degraded := map[problem]bool{{"db", kindUnhealthy}: true}
	newProblem := map[problem]bool{{"db", kindUnhealthy}: true, {"web", kindExited}: true}
	healthWait := &healthWaitError{err: errors.New("stack is not healthy"), timedOut: true}

	t.Run("no new problem accepts", func(t *testing.T) {
		v := judgeChange(clean, clean, nil)
		if !v.accepted {
			t.Fatalf("not accepted: %+v", v)
		}
	})
	t.Run("pre-existing problem kept accepts", func(t *testing.T) {
		v := judgeChange(degraded, degraded, nil)
		if !v.accepted {
			t.Fatalf("not accepted: %+v", v)
		}
	})
	t.Run("failed health wait without new problem accepts", func(t *testing.T) {
		v := judgeChange(clean, clean, healthWait)
		if !v.accepted {
			t.Fatalf("not accepted: %+v", v)
		}
	})
	t.Run("new problem without failure fails with CodeNewProblems", func(t *testing.T) {
		v := judgeChange(clean, newProblem, nil)
		if v.accepted {
			t.Fatalf("accepted: %+v", v)
		}
		if CodeOf(v.failure) != CodeNewProblems {
			t.Errorf("code = %q, want %q", CodeOf(v.failure), CodeNewProblems)
		}
		want := "new problems after the change: db (unhealthy), web (exited)"
		if v.failure.Error() != want {
			t.Errorf("failure = %q, want %q", v.failure.Error(), want)
		}
	})
	t.Run("new problem wraps the existing failure", func(t *testing.T) {
		v := judgeChange(degraded, newProblem, healthWait)
		if v.accepted {
			t.Fatalf("accepted: %+v", v)
		}
		if !errors.Is(v.failure, healthWait) {
			t.Errorf("original failure not preserved: %v", v.failure)
		}
		want := "stack is not healthy (new problems: web (exited))"
		if v.failure.Error() != want {
			t.Errorf("failure = %q, want %q", v.failure.Error(), want)
		}
	})
}

// healthTimedOut reads the timeout from the typed health-wait error,
// not from the error text.
func TestHealthTimedOut(t *testing.T) {
	if healthTimedOut(nil) {
		t.Error("nil failure reported as timed out")
	}
	if healthTimedOut(errors.New("signal: killed")) {
		t.Error("plain error reported as timed out")
	}
	if !healthTimedOut(&healthWaitError{err: errors.New("stack is not healthy"), timedOut: true}) {
		t.Error("timed-out health wait not detected")
	}
	if healthTimedOut(&healthWaitError{err: errors.New("stack is not healthy")}) {
		t.Error("health wait without timeout reported as timed out")
	}
}
