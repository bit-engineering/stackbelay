package jobs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/rollback"
	"github.com/bit-engineering/stackbelay/internal/snapshot"
	"github.com/bit-engineering/stackbelay/internal/stacks"
)

// Issue #78: the reflink method in the change pipeline. The engine is a
// fake, so these tests run on any host filesystem; the engine itself is
// tested in internal/snapshot (skip-guarded on supporting filesystems).

// TestChangeChainReflinkProbeFailsFallsToTar: the walk-time probe fails
// (unsupported filesystem), the entry is unavailable and the next one
// wins — one warning per the tried-position logging policy.
func TestChangeChainReflinkProbeFailsFallsToTar(t *testing.T) {
	var buf bytes.Buffer
	e := newEnv(t)
	e.p.Logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	e.reflink.probeErr = errors.New("reflink copy not supported on this filesystem")
	c := change{name: "update", methods: []rollback.Method{rollback.MethodReflink, rollback.MethodTar}, apply: okApply}
	res, err := e.p.runChange(context.Background(), e.stack, c)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Snapshot != snapshot.TarFile {
		t.Errorf("result %+v, want the tar snapshot", res)
	}
	joined := strings.Join(e.calls.list(), "\n")
	if !strings.Contains(joined, "reflink.Probe") {
		t.Errorf("reflink was not probed:\n%s", joined)
	}
	if strings.Contains(joined, "reflink.Copy") {
		t.Errorf("reflink copy ran despite the failed probe:\n%s", joined)
	}
	log := buf.String()
	if strings.Count(log, "level=WARN") != 1 || !strings.Contains(log, "tar won after earlier tried entries failed") {
		t.Errorf("want exactly one warning for the later winner:\n%s", log)
	}
}

// TestChangeChainReflinkWins: probe and copy succeed — the reflink copy is
// the rollback point, no repository is touched.
func TestChangeChainReflinkWins(t *testing.T) {
	e := newEnv(t)
	c := change{name: "update", methods: []rollback.Method{rollback.MethodReflink}, apply: okApply}
	res, err := e.p.runChange(context.Background(), e.stack, c)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Snapshot != snapshot.ReflinkDirName || res.RolledBack {
		t.Errorf("result %+v, want the reflink snapshot", res)
	}
	joined := strings.Join(e.calls.list(), "\n")
	if !strings.Contains(joined, "reflink.Probe") || !strings.Contains(joined, "reflink.Copy") {
		t.Errorf("reflink probe/copy did not run:\n%s", joined)
	}
	assertNoResticCalls(t, e)
}

// TestChangeReflinkSnapshotFallbackToTar: the copy fails at snapshot time
// (a filesystem boundary during the walk) — the list continues with tar,
// loud, and the job succeeds with the tar snapshot.
func TestChangeReflinkSnapshotFallbackToTar(t *testing.T) {
	var buf bytes.Buffer
	e := newEnv(t)
	e.p.Logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	e.reflink.copyErr = errors.New("filesystem boundary at data/nested (nested mount)")
	c := change{name: "update", methods: []rollback.Method{rollback.MethodReflink, rollback.MethodTar}, apply: okApply}
	res, err := e.p.runChange(context.Background(), e.stack, c)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Snapshot != snapshot.TarFile {
		t.Errorf("result %+v, want the tar fallback snapshot", res)
	}
	log := buf.String()
	if !strings.Contains(log, "reflink snapshot failed; trying the next entry") ||
		!strings.Contains(log, "continuing with the tar snapshot after the reflink failure") {
		t.Errorf("fallback not logged loudly:\n%s", log)
	}
	// The tar snapshot really exists and is cleaned up after success.
	if _, err := os.Stat(snapshot.Dir(e.stack.Dir)); !os.IsNotExist(err) {
		t.Errorf("snapshot directory still exists after success: %v", err)
	}
}

// TestChangeReflinkSnapshotFallbackToNone: the copy fails and the next
// entry is continue-without — the change runs without a rollback point,
// loud.
func TestChangeReflinkSnapshotFallbackToNone(t *testing.T) {
	var buf bytes.Buffer
	e := newEnv(t)
	e.p.Logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	e.reflink.copyErr = errors.New("filesystem boundary at data/nested (nested mount)")
	c := change{name: "update", methods: []rollback.Method{rollback.MethodReflink, rollback.MethodNone}, apply: okApply}
	res, err := e.p.runChange(context.Background(), e.stack, c)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Snapshot != "" {
		t.Errorf("result %+v, want no snapshot", res)
	}
	if !strings.Contains(buf.String(), "WITHOUT a rollback point") {
		t.Errorf("continue-without fallback not logged loudly:\n%s", buf.String())
	}
}

// TestChangeReflinkSnapshotFallbackExhausted: the copy fails and no entry
// remains — the job fails before anything changed (the old containers
// start again).
func TestChangeReflinkSnapshotFallbackExhausted(t *testing.T) {
	e := newEnv(t)
	e.reflink.copyErr = errors.New("filesystem boundary at data/nested (nested mount)")
	c := change{name: "update", methods: []rollback.Method{rollback.MethodReflink}, apply: okApply}
	_, err := e.p.runChange(context.Background(), e.stack, c)
	if err == nil || !strings.Contains(err.Error(), "no fallback entry available") {
		t.Fatalf("err = %v", err)
	}
	joined := strings.Join(e.calls.list(), "\n")
	if !strings.Contains(joined, "docker.Stop") || !strings.Contains(joined, "docker.Start") {
		t.Errorf("the stopped stack was not started again:\n%s", joined)
	}
}

// TestChangeReflinkSnapshotFallbackDowntimeTimeout: the reflink copy is
// killed by the downtime deadline ("signal: killed", no context error in
// the message) — the fallback chain must not degrade to the next entry,
// above all not to continue-without: the job fails like any other
// downtime-timeout failure and the old containers start again.
func TestChangeReflinkSnapshotFallbackDowntimeTimeout(t *testing.T) {
	e := newEnv(t)
	e.p.DowntimeTimeout = 50 * time.Millisecond
	e.reflink.copyKill = errors.New("signal: killed")
	c := change{name: "update", methods: []rollback.Method{rollback.MethodReflink, rollback.MethodTar, rollback.MethodNone}, apply: okApply}
	_, err := e.p.runChange(context.Background(), e.stack, c)
	if err == nil || !strings.Contains(err.Error(), "downtime timeout") {
		t.Fatalf("err = %v, want the downtime timeout", err)
	}
	joined := strings.Join(e.calls.list(), "\n")
	if !strings.Contains(joined, "docker.Stop") || !strings.Contains(joined, "docker.Start") {
		t.Errorf("the stopped stack was not started again:\n%s", joined)
	}
	if strings.Contains(joined, "docker.Up") {
		t.Errorf("the change ran although no rollback point was taken:\n%s", joined)
	}
}

// TestChangeReflinkRollback: a failed change rolls back through the
// reflink restore (marker, exclude list, pinned start), like the tar
// rollback.
func TestChangeReflinkRollback(t *testing.T) {
	e := newEnv(t)
	e.docker.failOn["WaitHealthy"] = errBoom

	// Issue #70: a new problem after the up (app unhealthy, fine
	// before) — the state delta rolls the change back.
	e.docker.afterUp = append([]docker.ServiceState(nil), e.docker.services...)
	e.docker.afterUp[0].Health = "unhealthy"
	c := change{name: "compose-apply", methods: []rollback.Method{rollback.MethodReflink},
		apply: func(ctx context.Context, before []docker.ServiceState, running []string) ([]string, []string, bool, error) {
			writeStackFile(t, e.stack.Dir, "data.txt", "changed")
			return []string{"app"}, []string{"app"}, true, nil
		}}
	res, err := e.p.runChange(context.Background(), e.stack, c)
	if err == nil || !strings.Contains(err.Error(), "rolled back to snapshot "+snapshot.ReflinkDirName) {
		t.Fatalf("err = %v", err)
	}
	if !res.RolledBack || res.Snapshot != snapshot.ReflinkDirName {
		t.Errorf("result %+v", res)
	}
	if !e.reflink.restored {
		t.Error("the reflink restore did not run")
	}
	if !slices.Contains(e.reflink.restoreExclude, stacks.IncompleteMarker) {
		t.Errorf("restore exclude = %v, want the incomplete marker", e.reflink.restoreExclude)
	}
	assertMarker(t, e.stack.Dir, false)
	joined := strings.Join(e.calls.list(), "\n")
	if !strings.Contains(joined, "docker.EnsureImage "+testDigest) {
		t.Errorf("image pinning did not run:\n%s", joined)
	}
	assertNoResticCalls(t, e)
}

// TestChangePreflightRetainedReflink: a retained reflink snapshot from a
// previous failed change refuses the next one before anything runs.
func TestChangePreflightRetainedReflink(t *testing.T) {
	e := newEnv(t)
	if err := os.MkdirAll(filepath.Join(snapshot.Dir(e.stack.Dir), snapshot.ReflinkDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	c := change{name: "update", methods: []rollback.Method{rollback.MethodReflink}, apply: okApply}
	_, err := e.p.runChange(context.Background(), e.stack, c)
	if err == nil || !strings.Contains(err.Error(), "retained snapshot") {
		t.Fatalf("err = %v", err)
	}
	if len(e.calls.list()) != 0 {
		t.Errorf("calls despite the refused job: %v", e.calls.list())
	}
}
