package jobs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/rollback"
	"github.com/bit-engineering/stackbelay/internal/snapshot"
)

// okApply is a change apply that starts and verifies app without touching
// files.
func okApply(context.Context, []docker.ServiceState, []string) ([]string, []string, bool, error) {
	return []string{"app"}, []string{"app"}, true, nil
}

// Issue #76: the worker walks the method chain at job start; an entry that
// fails at runtime (repository unreachable) is unavailable and the next
// entry wins — with exactly one warning (the tried-position logging
// policy), the per-entry skip info-logged.
func TestChangeChainResticUnreachableFallsToTar(t *testing.T) {
	var buf bytes.Buffer
	e := newEnv(t)
	e.p.Logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	e.restic.failOn["CheckRepo"] = errBoom
	c := change{name: "update", methods: []rollback.Method{rollback.MethodRestic, rollback.MethodTar}, apply: okApply}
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
	log := buf.String()
	if strings.Count(log, "level=WARN") != 1 || !strings.Contains(log, "tar won after earlier tried entries failed") {
		t.Errorf("want exactly one warning for the later winner:\n%s", log)
	}
	if !strings.Contains(log, "level=INFO msg=\"rollback method restic unavailable") {
		t.Errorf("the restic skip not info-logged:\n%s", log)
	}
}

// Reached after an earlier entry failed at runtime, continue-without runs
// loudly — the manager put it in the chain behind the issue #77 gate.
func TestChangeChainResticUnreachableContinuesNone(t *testing.T) {
	e := newEnv(t)
	e.restic.failOn["CheckRepo"] = errBoom
	c := change{name: "update", methods: []rollback.Method{rollback.MethodRestic, rollback.MethodNone}, apply: okApply}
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

// Continue-without as the chain's winner runs — the manager put it in the
// chain only behind the issue #77 env gate and the guarded settings-UI
// edit, so the worker does not re-check a per-job confirmation.
func TestChangeChainNoneWinnerRuns(t *testing.T) {
	e := newEnv(t)
	c := change{name: "update", methods: []rollback.Method{rollback.MethodNone}, apply: okApply}
	res, err := e.p.runChange(context.Background(), e.stack, c)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Snapshot != "" || res.RolledBack {
		t.Errorf("result %+v, want no snapshot", res)
	}
}

// An exhausted chain fails the job with the per-entry reasons.
func TestChangeChainExhausted(t *testing.T) {
	e := newEnv(t)
	e.restic.failOn["CheckRepo"] = errBoom
	c := change{name: "update", methods: []rollback.Method{rollback.MethodRestic}, apply: okApply}
	_, err := e.p.runChange(context.Background(), e.stack, c)
	if !errors.Is(err, ErrNoAvailableMethod) || !strings.Contains(err.Error(), "repository not reachable") {
		t.Fatalf("err = %v", err)
	}
	if len(e.calls.list()) != 1 || e.calls.list()[0] != "restic.CheckRepo" {
		t.Errorf("calls = %v, want only the repository check", e.calls.list())
	}
}

// Issue #76 logging policy: the first tried entry winning is the standing
// configuration — a single-entry none list is quiet (info), no per-job
// alarm.
func TestChangeChainNoneWinnerLogsQuietly(t *testing.T) {
	var buf bytes.Buffer
	e := newEnv(t)
	e.p.Logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	c := change{name: "update", methods: []rollback.Method{rollback.MethodNone}, apply: okApply}
	if _, err := e.p.runChange(context.Background(), e.stack, c); err != nil {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(buf.String(), "level=WARN") {
		t.Errorf("none as standing winner logged loudly:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "continue-without is the first tried entry") {
		t.Errorf("none winner not recorded in the job log:\n%s", buf.String())
	}
}

// A later tried entry winning (continue-without after a failed restic) is
// exactly one warning, with the consequence and the reasons in one line.
func TestChangeChainNoneAfterFailureLogsLoudly(t *testing.T) {
	var buf bytes.Buffer
	e := newEnv(t)
	e.p.Logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	e.restic.failOn["CheckRepo"] = errBoom
	c := change{name: "update", methods: []rollback.Method{rollback.MethodRestic, rollback.MethodNone}, apply: okApply}
	if _, err := e.p.runChange(context.Background(), e.stack, c); err != nil {
		t.Fatalf("err = %v", err)
	}
	if strings.Count(buf.String(), "level=WARN") != 1 ||
		!strings.Contains(buf.String(), "WITHOUT a rollback point") ||
		!strings.Contains(buf.String(), "won after earlier tried entries failed") {
		t.Errorf("none after failure not logged as one warning:\n%s", buf.String())
	}
}

// An entry unavailable by configuration (drop) is not tried: skipped with
// an info reason and not counted as a position — the first tried entry
// winning stays quiet (issue #76 logging policy).
func TestChangeChainDroppedEntrySkippedQuietly(t *testing.T) {
	var buf bytes.Buffer
	e := newEnv(t)
	e.p.Logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	c := change{name: "update", methods: []rollback.Method{rollback.MethodTar},
		drops: []rollback.Drop{{Method: rollback.MethodRestic, Reason: "the stack has no repository configured"}},
		apply: okApply}
	res, err := e.p.runChange(context.Background(), e.stack, c)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Snapshot != snapshot.TarFile {
		t.Errorf("result %+v, want the tar snapshot", res)
	}
	if strings.Contains(buf.String(), "level=WARN") {
		t.Errorf("a dropped entry alarmed:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "the stack has no repository configured") {
		t.Errorf("drop reason not recorded in the job log:\n%s", buf.String())
	}
}

// An exhausted chain fails the job naming every reason, including the
// dropped entries.
func TestChangeChainExhaustedNamesDrops(t *testing.T) {
	e := newEnv(t)
	e.restic.failOn["CheckRepo"] = errBoom
	c := change{name: "update", methods: []rollback.Method{rollback.MethodRestic},
		drops: []rollback.Drop{{Method: rollback.MethodNone, Reason: "STACKBELAY_ALLOW_NO_BACKUP is not set"}},
		apply: okApply}
	_, err := e.p.runChange(context.Background(), e.stack, c)
	if !errors.Is(err, ErrNoAvailableMethod) ||
		!strings.Contains(err.Error(), "repository not reachable") ||
		!strings.Contains(err.Error(), "STACKBELAY_ALLOW_NO_BACKUP is not set") {
		t.Fatalf("err = %v", err)
	}
}
