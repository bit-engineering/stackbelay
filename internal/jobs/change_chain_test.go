package jobs

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/snapshot"
)

// okApply is a change apply that starts and verifies app without touching
// files.
func okApply(context.Context, []docker.ServiceState, []string) ([]string, []string, bool, error) {
	return []string{"app"}, []string{"app"}, true, nil
}

// Issue #76: the worker walks the method chain at job start; an entry that
// fails at runtime (repository unreachable) is unavailable and the next
// entry wins.
func TestChangeChainResticUnreachableFallsToTar(t *testing.T) {
	e := newEnv(t)
	e.restic.failOn["CheckRepo"] = errBoom
	c := change{name: "update", methods: []string{snapshot.MethodRestic, snapshot.MethodTar}, apply: okApply}
	res, err := e.p.runChange(context.Background(), e.stack, c)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Snapshot != snapshot.TarFile {
		t.Errorf("result %+v, want the tar snapshot", res)
	}
	joined := strings.Join(e.calls.list(), "\n")
	if !strings.Contains(joined, "restic.CheckRepo") {
		t.Errorf("restic was not tried first:\n%s", joined)
	}
	if strings.Contains(joined, "restic.Backup") {
		t.Errorf("restic backup ran despite the unreachable repository:\n%s", joined)
	}
	if _, err := os.Stat(snapshot.Dir(e.stack.Dir)); !os.IsNotExist(err) {
		t.Errorf("snapshot directory still exists after success: %v", err)
	}
}

// Reached after an earlier entry failed at runtime, continue-without runs
// loudly — the manager put it in the chain behind the issue #77 gate.
func TestChangeChainResticUnreachableContinuesNone(t *testing.T) {
	e := newEnv(t)
	e.restic.failOn["CheckRepo"] = errBoom
	c := change{name: "update", methods: []string{snapshot.MethodRestic, snapshot.MethodNone}, apply: okApply}
	res, err := e.p.runChange(context.Background(), e.stack, c)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Snapshot != "" || res.RolledBack {
		t.Errorf("result %+v, want no snapshot", res)
	}
	if _, err := os.Stat(snapshot.Dir(e.stack.Dir)); !os.IsNotExist(err) {
		t.Errorf("snapshot directory exists: %v", err)
	}
}

// Continue-without as the chain's winner without the explicit confirmation
// fails loudly before anything is touched (issue #77).
func TestChangeChainNoneWinnerUnconfirmedFails(t *testing.T) {
	e := newEnv(t)
	c := change{name: "update", methods: []string{snapshot.MethodNone}, apply: okApply}
	_, err := e.p.runChange(context.Background(), e.stack, c)
	if !errors.Is(err, ErrNoRollbackMethod) || !strings.Contains(err.Error(), "without the explicit no-backup confirmation") {
		t.Fatalf("err = %v", err)
	}
	if len(e.calls.list()) != 0 {
		t.Errorf("docker called despite the gate: %v", e.calls.list())
	}
}

// An exhausted chain fails the job with the per-entry reasons.
func TestChangeChainExhausted(t *testing.T) {
	e := newEnv(t)
	e.restic.failOn["CheckRepo"] = errBoom
	c := change{name: "update", methods: []string{snapshot.MethodRestic}, apply: okApply}
	_, err := e.p.runChange(context.Background(), e.stack, c)
	if !errors.Is(err, ErrNoAvailableMethod) || !strings.Contains(err.Error(), "repository not reachable") {
		t.Fatalf("err = %v", err)
	}
	if len(e.calls.list()) != 1 || e.calls.list()[0] != "restic.CheckRepo" {
		t.Errorf("calls = %v, want only the repository check", e.calls.list())
	}
}
