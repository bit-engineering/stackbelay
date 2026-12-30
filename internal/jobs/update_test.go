package jobs

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/snapshot"
)

func TestUpdateOptionsMethods(t *testing.T) {
	// Issue #76: Methods wins; empty Methods derives a single-entry chain
	// from Backup (the manual worker commands).
	for _, tc := range []struct {
		opts      UpdateOptions
		wantChain []string
	}{
		{UpdateOptions{}, []string{snapshot.MethodNone}},
		{UpdateOptions{Backup: true}, []string{snapshot.MethodRestic}},
		{UpdateOptions{Backup: false}, []string{snapshot.MethodNone}},
		{UpdateOptions{Methods: []string{snapshot.MethodTar}}, []string{snapshot.MethodTar}},
		{UpdateOptions{Backup: true, Methods: []string{snapshot.MethodTar}}, []string{snapshot.MethodTar}},
		{UpdateOptions{Methods: []string{snapshot.MethodRestic, snapshot.MethodNone}},
			[]string{snapshot.MethodRestic, snapshot.MethodNone}},
		{UpdateOptions{Methods: []string{snapshot.MethodNone}}, []string{snapshot.MethodNone}},
	} {
		chain := tc.opts.methods()
		if !reflect.DeepEqual(chain, tc.wantChain) {
			t.Errorf("UpdateOptions%+v.methods() = %v; want %v", tc.opts, chain, tc.wantChain)
		}
	}
}

func TestUpdate(t *testing.T) {
	const (
		check   = "restic.CheckRepo"
		svcs    = "docker.Services"
		pull    = "docker.Pull app,db"
		cmp     = "docker.ConfiguredImages app,db"
		prestop = "restic.Backup tag=pre-stop parent= host=host-a"
		final   = "restic.Backup tag=final parent=snap-pre-stop host=host-a"
		stop    = "docker.Stop"
		up      = "docker.Up app,db"
		healthy = "docker.WaitHealthy"
		start   = "docker.Start app,db" // old containers again
		delta   = "docker.Services"     // state-delta capture (issue #70)
		after   = "docker.Services"     // images after the change
	)
	tests := []struct {
		name      string
		opts      UpdateOptions
		setup     func(e *env)
		wantCalls []string
		wantRes   ChangeResult
		wantErr   string // substring; "" = success
	}{
		{
			name:      "with backup",
			opts:      UpdateOptions{Backup: true},
			wantCalls: []string{check, svcs, pull, cmp, prestop, stop, final, up, healthy, delta, after},
			wantRes:   ChangeResult{PreStopSnapshot: "snap-pre-stop", Snapshot: "snap-final"},
		},
		{
			name:      "without repository: no snapshots",
			wantCalls: []string{svcs, pull, cmp, stop, up, healthy, delta, after},
		},
		{
			name:      "pull fails: nothing is stopped",
			opts:      UpdateOptions{Backup: true},
			setup:     func(e *env) { e.docker.failOn["Pull"] = errBoom },
			wantCalls: []string{check, svcs, pull},
			wantErr:   "pulling images (the stack was not changed)",
		},
		{
			name:      "repository unreachable: nothing happens",
			opts:      UpdateOptions{Backup: true},
			setup:     func(e *env) { e.restic.failOn["CheckRepo"] = errBoom },
			wantCalls: []string{check},
			wantErr:   "repository not reachable",
		},
		{
			name:      "pre-stop snapshot fails: continue without parent",
			opts:      UpdateOptions{Backup: true},
			setup:     func(e *env) { e.restic.failOn["Backup:pre-stop"] = errBoom },
			wantCalls: []string{check, svcs, pull, cmp, prestop, stop, "restic.Backup tag=final parent= host=host-a", up, healthy, delta, after},
			wantRes:   ChangeResult{Snapshot: "snap-final"},
		},
		{
			name:      "final snapshot fails after stop: old containers restart, no up",
			opts:      UpdateOptions{Backup: true},
			setup:     func(e *env) { e.restic.failOn["Backup:final"] = errBoom },
			wantCalls: []string{check, svcs, pull, cmp, prestop, stop, final, start, healthy},
			wantRes:   ChangeResult{PreStopSnapshot: "snap-pre-stop"},
			wantErr:   "final snapshot (the stack was not changed)",
		},
		{
			name:      "stop fails: old containers restart",
			setup:     func(e *env) { e.docker.failOn["Stop"] = errBoom },
			wantCalls: []string{svcs, pull, cmp, stop, start, healthy},
			wantErr:   "stopping stack",
		},
		{
			name:      "up fails with continue-without: no rollback, old version not started",
			setup:     func(e *env) { e.docker.upFailures = 1 },
			wantCalls: []string{svcs, pull, cmp, stop, up},
			wantErr:   "not rolled back (continue-without)",
		},
		{
			// Issue #70: the health wait fails AND a new problem appears
			// (app unhealthy after, fine before) — rollback is due, but
			// continue-without has no rollback point: loud failure.
			name: "unhealthy with continue-without: no rollback",
			setup: func(e *env) {
				e.docker.failOn["WaitHealthy"] = errBoom
				e.docker.afterUp = append([]docker.ServiceState(nil), e.docker.services...)
				e.docker.afterUp[0].Health = "unhealthy"
			},
			wantCalls: []string{svcs, pull, cmp, stop, up, healthy, delta},
			wantErr:   "not rolled back (continue-without)",
		},
		{
			// Issue #70: the health wait fails, but the only problem after
			// (app unhealthy) was already there before the change — the
			// change is accepted with a note, not rolled back.
			name: "pre-existing unhealthy with continue-without: accepted with note",
			setup: func(e *env) {
				e.docker.failOn["WaitHealthy"] = errBoom
				e.docker.services[0].Health = "unhealthy" // before AND after
			},
			wantCalls: []string{svcs, pull, cmp, stop, up, healthy, delta, after},
		},
		{
			// The health-wait deadline kills a running "compose ps";
			// the error is "signal: killed" and wraps no context error.
			// The timeout must be decided by the wait's context, not
			// the error: app still "starting" when the deadline hits
			// counts as a new problem, and the change is not accepted.
			name: "health wait killed at the deadline: starting counts as a new problem",
			setup: func(e *env) {
				e.p.UpdateHealthTimeout = 50 * time.Millisecond
				e.docker.waitHealthyKill = errors.New("signal: killed")
				e.docker.afterUp = append([]docker.ServiceState(nil), e.docker.services...)
				e.docker.afterUp[0].Health = "starting"
			},
			wantCalls: []string{svcs, pull, cmp, stop, up, healthy, delta},
			wantErr:   "not rolled back (continue-without)",
		},
		{
			// The running image changed (pulled now or by another stack's
			// update before): recorded for "last real update".
			name: "new image is recorded",
			opts: UpdateOptions{Backup: true},
			setup: func(e *env) {
				e.docker.servicesAfter = append([]docker.ServiceState(nil), e.docker.services...)
				e.docker.servicesAfter[0].ImageID = "sha256:new"
			},
			wantCalls: []string{check, svcs, pull, cmp, prestop, stop, final, up, healthy, delta, after},
			wantRes: ChangeResult{PreStopSnapshot: "snap-pre-stop", Snapshot: "snap-final", ImagesChanged: []string{"app"},
				ReplacedImages: []string{"sha256:cd34cd34cd34cd34cd34cd34cd34cd34cd34cd34cd34cd34cd34cd34cd34cd34"}},
		},
		{
			name:      "reading the state after the update fails: success, nothing recorded",
			opts:      UpdateOptions{Backup: true},
			setup:     func(e *env) { e.docker.failOn["ServicesAfter"] = errBoom },
			wantCalls: []string{check, svcs, pull, cmp, prestop, stop, final, up, healthy, delta, after},
			wantRes:   ChangeResult{PreStopSnapshot: "snap-pre-stop", Snapshot: "snap-final"},
		},
		{
			name: "no new image: nothing touched",
			opts: UpdateOptions{Backup: true},
			setup: func(e *env) {
				e.docker.images = map[string]docker.ConfiguredImage{
					"app": {Ref: "nextcloud:29", ID: testImageID},
					"db":  {Ref: "postgres:16"}, // image not present: nothing to compare
				}
			},
			wantCalls: []string{check, svcs, pull, cmp},
			wantRes:   ChangeResult{Unchanged: true},
		},
		{
			// Issue #40: the compose file leaves out ":latest"; Docker
			// reports the container with it. Same image: nothing to do.
			name: "other spelling of the same image: nothing touched",
			opts: UpdateOptions{Backup: true},
			setup: func(e *env) {
				e.docker.services[0].ImageRef = "docker.io/library/nextcloud:latest"
				e.docker.images = map[string]docker.ConfiguredImage{"app": {Ref: "nextcloud", ID: testImageID}, "db": {Ref: "postgres:16"}}
			},
			wantCalls: []string{check, svcs, pull, cmp},
			wantRes:   ChangeResult{Unchanged: true},
		},
		{
			name: "a new image: full update",
			opts: UpdateOptions{Backup: true},
			setup: func(e *env) {
				e.docker.images = map[string]docker.ConfiguredImage{"app": {Ref: "nextcloud:29", ID: "sha256:new"}, "db": {Ref: "postgres:16"}}
			},
			wantCalls: []string{check, svcs, pull, cmp, prestop, stop, final, up, healthy, delta, after},
			wantRes:   ChangeResult{PreStopSnapshot: "snap-pre-stop", Snapshot: "snap-final"},
		},
		{
			// Same image, but the container runs it by digest (pinned by a
			// restore): the update recreates it with the tag ("unpin").
			name: "pinned container: full update",
			opts: UpdateOptions{Backup: true},
			setup: func(e *env) {
				e.docker.services[0].ImageRef = "nextcloud@" + strings.TrimPrefix(testDigest, "nextcloud@")
				e.docker.images = map[string]docker.ConfiguredImage{"app": {Ref: "nextcloud:29", ID: testImageID}, "db": {Ref: "postgres:16"}}
			},
			wantCalls: []string{check, svcs, pull, cmp, prestop, stop, final, up, healthy, delta, after},
			wantRes:   ChangeResult{PreStopSnapshot: "snap-pre-stop", Snapshot: "snap-final"},
		},
		{
			name: "built locally does not count",
			opts: UpdateOptions{Backup: true},
			setup: func(e *env) {
				e.docker.images = map[string]docker.ConfiguredImage{"app": {}, "db": {}}
			},
			wantCalls: []string{check, svcs, pull, cmp},
			wantRes:   ChangeResult{Unchanged: true},
		},
		{
			name:      "comparing fails: nothing touched",
			opts:      UpdateOptions{Backup: true},
			setup:     func(e *env) { e.docker.failOn["ConfiguredImages"] = errBoom },
			wantCalls: []string{check, svcs, pull, cmp},
			wantErr:   "comparing images (the stack was not changed)",
		},
		{
			name: "nothing running: refused before pulling",
			opts: UpdateOptions{Backup: true},
			setup: func(e *env) {
				e.docker.services = []docker.ServiceState{{Name: "app", State: "exited"}}
			},
			wantCalls: []string{check, svcs},
			wantErr:   "no service of the stack is running",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			if tt.setup != nil {
				tt.setup(e)
			}
			res, err := e.p.Update(context.Background(), e.stack, tt.opts)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if !reflect.DeepEqual(res, tt.wantRes) {
				t.Errorf("result = %+v, want %+v", res, tt.wantRes)
			}
			assertCalls(t, e.calls.list(), tt.wantCalls)
		})
	}
}

// rollbackEnv is an update environment whose final snapshot can be
// restored (its id is a valid snapshot id known to the fake repository).
func rollbackEnv(t *testing.T) *env {
	e := restoreEnv(t)
	e.restic.ids = map[string]string{TagFinal: snapID}
	return e
}

func TestUpdateRollback(t *testing.T) {
	head := []string{
		"restic.CheckRepo", "docker.Services", "docker.Pull app,db", "docker.ConfiguredImages app,db",
		"restic.Backup tag=pre-stop parent= host=host-a", "docker.Stop",
		"restic.Backup tag=final parent=snap-pre-stop host=host-a",
		"docker.Up app,db",
	}
	restore := []string{
		"restic.CheckRepo", "restic.Snapshots " + snapID, "docker.Services", "docker.Stop",
		// no safety snapshot: the final snapshot is the state before the update
		restoreCall(),
		"restic.Node " + snapID + ":/home/docker/web",
		"docker.Services",
		"docker.Up app", // services running at snapshot time, per its metadata.txt
		"docker.WaitHealthy",
	}
	tests := []struct {
		name      string
		setup     func(e *env)
		wantCalls []string
	}{
		{"up fails", func(e *env) { e.docker.upFailures = 1 }, append(append([]string{}, head...), restore...)},
		// Issue #70: the health wait fails and a NEW problem appears
		// (app unhealthy after, fine before) — rollback.
		{"unhealthy", func(e *env) {
			e.docker.failOn["WaitHealthy"] = errBoom
			e.docker.afterUp = append([]docker.ServiceState(nil), e.docker.services...)
			e.docker.afterUp[0].Health = "unhealthy"
		},
			append(append(append(append([]string{}, head...), "docker.WaitHealthy"), "docker.Services"), restore...)},
		// Issue #70: the health wait fails, but the problem after (app
		// unhealthy) existed before too — accepted with a note, no rollback.
		{"pre-existing unhealthy: accepted", func(e *env) {
			e.docker.failOn["WaitHealthy"] = errBoom
			e.docker.services[0].Health = "unhealthy" // before AND after
		},
			append(append(append([]string{}, head...), "docker.WaitHealthy", "docker.Services", "docker.Services"), nil...)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := rollbackEnv(t)
			tt.setup(e)
			res, err := e.p.Update(context.Background(), e.stack, UpdateOptions{Backup: true})
			if tt.name == "pre-existing unhealthy: accepted" {
				// Issue #70: accepted with a note, nothing rolled back.
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				if res.RolledBack {
					t.Fatalf("result %+v", res)
				}
				assertCalls(t, e.calls.list(), tt.wantCalls)
				if got := readData(t, e.stack.Dir); got != "original" {
					t.Errorf("stack dir has %q after the accepted change", got)
				}
				return
			}
			if err == nil || !errors.Is(err, errBoom) || !strings.Contains(err.Error(), "rolled back to snapshot "+snapID[:8]) {
				t.Fatalf("err = %v", err)
			}
			if !res.RolledBack || res.Snapshot != snapID {
				t.Fatalf("result %+v", res)
			}
			assertCalls(t, e.calls.list(), tt.wantCalls)
			if got := readData(t, e.stack.Dir); got != "restored" {
				t.Errorf("stack dir has %q after rollback", got)
			}
			assertNoSideDirs(t, e)
		})
	}
}

func TestUpdateRollbackFails(t *testing.T) {
	e := rollbackEnv(t)
	e.docker.upFailures = 1
	e.restic.failOn["Restore"] = errBoom
	res, err := e.p.Update(context.Background(), e.stack, UpdateOptions{Backup: true})
	if err == nil || !strings.Contains(err.Error(), "rollback to snapshot "+snapID[:8]+" failed") {
		t.Fatalf("err = %v", err)
	}
	if res.RolledBack {
		t.Fatal("reported as rolled back")
	}
	// The rollback stopped half-way: the stack stays stopped and marked as
	// incomplete until a restore completes.
	if !strings.Contains(err.Error(), "partly restored") {
		t.Errorf("err = %v", err)
	}
	assertMarker(t, e.stack.Dir, true)
}

func TestUpdateCancelledBeforeUpRestartsOldContainers(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.restic.cancelOnFinal = cancel
	_, err := e.p.Update(ctx, e.stack, UpdateOptions{Backup: true})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	calls := e.calls.list()
	if calls[len(calls)-2] != "docker.Start app,db" || e.docker.startCtxErr != nil {
		t.Fatalf("old containers not restarted with a live context: %v", calls)
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "docker.Up") {
			t.Fatal("cancelled update still ran up")
		}
	}
}

func TestUpdateCancelledDuringUpStillRollsBack(t *testing.T) {
	e := rollbackEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	e.docker.upFailures = 1
	e.docker.onUp = cancel // the job is cancelled while "up" runs
	res, err := e.p.Update(ctx, e.stack, UpdateOptions{Backup: true})
	if err == nil || !res.RolledBack {
		t.Fatalf("rollback did not run after cancellation: %+v, %v", res, err)
	}
}
