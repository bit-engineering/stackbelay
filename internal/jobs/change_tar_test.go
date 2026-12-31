package jobs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/rollback"
	"github.com/bit-engineering/stackbelay/internal/snapshot"
)

// tarChange builds a change job with the tar rollback method (issue #76)
// whose apply runs modify (simulating a compose apply that rewrites stack
// files) and then starts and verifies app.
func tarChange(modify func() error) change {
	return change{
		name:    "compose-apply",
		methods: []rollback.Method{rollback.MethodTar},
		apply: func(ctx context.Context, before []docker.ServiceState, running []string) (start, verify []string, changed bool, err error) {
			if modify != nil {
				if err := modify(); err != nil {
					return nil, nil, false, err
				}
			}
			return []string{"app"}, []string{"app"}, true, nil
		},
	}
}

func writeStackFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// assertNoResticCalls fails if the tar flow called the repository at all.
func assertNoResticCalls(t *testing.T, e *env) {
	t.Helper()
	for _, call := range e.calls.list() {
		if strings.HasPrefix(call, "restic.") {
			t.Errorf("unexpected restic call in the tar flow: %s", call)
		}
	}
}

func TestTarChangeSuccess(t *testing.T) {
	e := newEnv(t)
	c := tarChange(func() error {
		writeStackFile(t, e.stack.Dir, "data.txt", "changed")
		return nil
	})
	res, err := e.p.runChange(context.Background(), e.stack, c)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Snapshot != snapshot.TarFile || res.RolledBack || res.PreStopSnapshot != "" {
		t.Errorf("result %+v", res)
	}
	if got := readData(t, e.stack.Dir); got != "changed" {
		t.Errorf("data.txt = %q, want the changed content to survive", got)
	}
	// The ephemeral snapshot is deleted after success.
	if _, err := os.Stat(snapshot.Dir(e.stack.Dir)); !os.IsNotExist(err) {
		t.Errorf("snapshot directory still exists after success: %v", err)
	}
	assertNoResticCalls(t, e)
}

func TestTarChangeRollback(t *testing.T) {
	e := newEnv(t)
	writeStackFile(t, e.stack.Dir, "old.txt", "old")
	e.docker.failOn["WaitHealthy"] = errBoom

	// Issue #70: a new problem after the up (app unhealthy, fine
	// before) — the state delta rolls the change back.
	e.docker.afterUp = append([]docker.ServiceState(nil), e.docker.services...)
	e.docker.afterUp[0].Health = "unhealthy"
	c := tarChange(func() error {
		dir := e.stack.Dir
		writeStackFile(t, dir, "data.txt", "changed")
		writeStackFile(t, dir, "new.txt", "new")
		return os.Remove(filepath.Join(dir, "old.txt"))
	})
	res, err := e.p.runChange(context.Background(), e.stack, c)
	if err == nil || !strings.Contains(err.Error(), "rolled back to snapshot "+snapshot.TarFile) {
		t.Fatalf("err = %v", err)
	}
	if !res.RolledBack || res.Snapshot != snapshot.TarFile {
		t.Errorf("result %+v", res)
	}
	// The rollback restored the pre-change files and removed extras.
	if got := readData(t, e.stack.Dir); got != "original" {
		t.Errorf("data.txt = %q, want the pre-change content", got)
	}
	if got, err := os.ReadFile(filepath.Join(e.stack.Dir, "old.txt")); err != nil || string(got) != "old" {
		t.Errorf("old.txt not restored: %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(e.stack.Dir, "new.txt")); !os.IsNotExist(err) {
		t.Errorf("new.txt should have been removed by the rollback: %v", err)
	}
	// The rollback completed: no incomplete marker, snapshot deleted.
	assertMarker(t, e.stack.Dir, false)
	if _, err := os.Stat(snapshot.Dir(e.stack.Dir)); !os.IsNotExist(err) {
		t.Errorf("snapshot directory still exists after the rollback: %v", err)
	}
	// The restored stack was started with the pinned pre-change images.
	joined := strings.Join(e.calls.list(), "\n")
	if !strings.Contains(joined, "docker.EnsureImage "+testDigest) {
		t.Errorf("image pinning did not run:\n%s", joined)
	}
	assertNoResticCalls(t, e)
}

func TestTarChangeRetainedSnapshotRefuses(t *testing.T) {
	e := newEnv(t)
	dir := snapshot.Dir(e.stack.Dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeStackFile(t, dir, snapshot.TarFile, "retained recovery point")
	_, err := e.p.runChange(context.Background(), e.stack, tarChange(nil))
	if err == nil || !strings.Contains(err.Error(), "retained snapshot") {
		t.Fatalf("err = %v", err)
	}
	if len(e.calls.list()) != 0 {
		t.Errorf("docker called despite the preflight failure: %v", e.calls.list())
	}
	// The retained snapshot is untouched.
	if _, err := os.Stat(filepath.Join(dir, snapshot.TarFile)); err != nil {
		t.Errorf("retained snapshot removed: %v", err)
	}
}

func TestTarChangeFailedRollbackRetainsSnapshot(t *testing.T) {
	e := newEnv(t)
	e.docker.failOn["WaitHealthy"] = errBoom

	// Issue #70: a new problem after the up (app unhealthy, fine
	// before) — the state delta rolls the change back.
	e.docker.afterUp = append([]docker.ServiceState(nil), e.docker.services...)
	e.docker.afterUp[0].Health = "unhealthy"
	c := tarChange(func() error {
		writeStackFile(t, e.stack.Dir, "data.txt", "changed")
		// Corrupt the snapshot so the restore fails.
		return os.WriteFile(filepath.Join(snapshot.Dir(e.stack.Dir), snapshot.TarFile), []byte("corrupt"), 0o600)
	})
	res, err := e.p.runChange(context.Background(), e.stack, c)
	if err == nil || !strings.Contains(err.Error(), "rollback to snapshot "+snapshot.TarFile+" failed") {
		t.Fatalf("err = %v", err)
	}
	if res.RolledBack {
		t.Fatal("reported as rolled back")
	}
	// The snapshot is retained as the manual recovery point and the stack
	// is marked incomplete: nothing starts or changes it until a restore
	// completes.
	if _, err := os.Stat(filepath.Join(snapshot.Dir(e.stack.Dir), snapshot.TarFile)); err != nil {
		t.Errorf("snapshot not retained: %v", err)
	}
	assertMarker(t, e.stack.Dir, true)
	if got := readData(t, e.stack.Dir); got != "changed" {
		t.Errorf("data.txt = %q, want the unrestored content", got)
	}
}

func TestTarChangeCancelledAfterSnapshotRetains(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := change{
		name:    "compose-apply",
		methods: []rollback.Method{rollback.MethodTar},
		apply: func(ctx context.Context, before []docker.ServiceState, running []string) (start, verify []string, changed bool, err error) {
			cancel()
			return nil, nil, false, context.Canceled
		},
	}
	_, err := e.p.runChange(ctx, e.stack, c)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	// Nothing was changed: the old containers are started again...
	joined := strings.Join(e.calls.list(), "\n")
	if !strings.Contains(joined, "docker.Start app,db") {
		t.Errorf("old containers not restarted:\n%s", joined)
	}
	// ...and the snapshot is retained for manual recovery.
	if _, err := os.Stat(filepath.Join(snapshot.Dir(e.stack.Dir), snapshot.TarFile)); err != nil {
		t.Errorf("snapshot not retained: %v", err)
	}
	assertNoResticCalls(t, e)
}
