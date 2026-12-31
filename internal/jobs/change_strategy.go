package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/bit-engineering/stackbelay/internal/restic"
	"github.com/bit-engineering/stackbelay/internal/rollback"
	"github.com/bit-engineering/stackbelay/internal/snapshot"
	"github.com/bit-engineering/stackbelay/internal/stacks"
)

// snapshotStrategy is the per-method engine of runChange: how the
// resolved rollback method's snapshot is taken, restored and
// discarded, and whether it is available at job start. The chain
// walk that resolves the method stays in resolveMethod; the
// snapshot-time fallback after a failed reflink copy stays in
// runChange — it can switch the method mid-job, and runChange then
// swaps the strategy, too.
type snapshotStrategy interface {
	// available checks at job start whether the method can run. It
	// logs the refusal itself (the wording is per method) and returns
	// the reason for the no-method error; an available method returns
	// (true, "").
	available(ctx context.Context, log *slog.Logger, stack stacks.Stack) (bool, string)
	// preStop snapshots the running stack before the stop and returns
	// the parent id of the final snapshot. Methods without a pre-stop
	// snapshot (tar, reflink, none) return "".
	preStop(ctx context.Context, log *slog.Logger, stack stacks.Stack) (string, error)
	// take snapshots the stopped stack and returns the snapshot
	// reference for ChangeResult.Snapshot. The reference is returned
	// even on error when the snapshot partially exists (a restic
	// incomplete snapshot keeps its id); the error carries the
	// method's message, runChange adds the downtime-timeout
	// explanation.
	take(ctx context.Context, log *slog.Logger, stack stacks.Stack, parent string) (string, error)
	// restore returns the stack to the snapshot ref and starts it
	// with the image versions recorded before the change. Not called
	// for continue-without: runChange returns before the rollback.
	restore(ctx context.Context, log *slog.Logger, stack stacks.Stack, ref, carryOver string) error
	// ephemeral reports whether the snapshot lives inside the stack
	// directory and is deleted after a success or a completed
	// rollback (tar, reflink); repository snapshots are kept.
	ephemeral() bool
	// discard removes the ephemeral snapshot.
	discard(log *slog.Logger, stack stacks.Stack)
}

// strategyFor returns the engine of the resolved rollback method.
func (p *Pipeline) strategyFor(method rollback.Method) snapshotStrategy {
	switch method {
	case rollback.MethodRestic:
		return resticStrategy{p}
	case rollback.MethodTar:
		return tarStrategy{p}
	case rollback.MethodReflink:
		return reflinkStrategy{p}
	default:
		return noneStrategy{}
	}
}

// resticStrategy snapshots into the configured repository; the
// snapshots stay there (no ephemeral cleanup).
type resticStrategy struct{ p *Pipeline }

func (s resticStrategy) available(ctx context.Context, log *slog.Logger, stack stacks.Stack) (bool, string) {
	if err := s.p.Restic.CheckRepo(ctx, s.p.Repo); err != nil {
		log.Info("rollback method restic unavailable: repository not reachable; trying the next entry",
			"stack", stack.Name, "error", err)
		return false, "repository not reachable"
	}
	return true, ""
}

func (s resticStrategy) preStop(ctx context.Context, log *slog.Logger, stack stacks.Stack) (string, error) {
	return s.p.preStopSnapshot(ctx, log, stack)
}

func (s resticStrategy) take(ctx context.Context, log *slog.Logger, stack stacks.Stack, parent string) (string, error) {
	log.Info("taking final snapshot", "parent", parent)
	s.p.phase("final snapshot")
	id, err := s.p.Restic.Backup(ctx, s.p.Repo, stack.Dir, restic.BackupOptions{
		Host: s.p.Host, Tags: []string{TagFinal}, Parent: parent,
	})
	if err != nil {
		return id, fmt.Errorf("final snapshot (the stack was not changed): %w", err)
	}
	log.Info("final snapshot done", "snapshot", id)
	return id, nil
}

func (s resticStrategy) restore(ctx context.Context, log *slog.Logger, stack stacks.Stack, ref, carryOver string) error {
	_, err := s.p.Restore(ctx, stack, RestoreOptions{
		SnapshotID: ref, skipSafetySnapshot: true, PinImages: true, CarryOver: carryOver,
	})
	return err
}

func (s resticStrategy) ephemeral() bool                              { return false }
func (s resticStrategy) discard(log *slog.Logger, stack stacks.Stack) {}

// tarStrategy takes one tar.zst snapshot inside the stack directory
// after the stop.
type tarStrategy struct{ p *Pipeline }

func (s tarStrategy) available(ctx context.Context, log *slog.Logger, stack stacks.Stack) (bool, string) {
	return true, ""
}

func (s tarStrategy) preStop(ctx context.Context, log *slog.Logger, stack stacks.Stack) (string, error) {
	return "", nil
}

func (s tarStrategy) take(ctx context.Context, log *slog.Logger, stack stacks.Stack, parent string) (string, error) {
	log.Info("taking tar snapshot")
	s.p.phase("tar snapshot")
	if err := snapshot.Tar(ctx, stack.Dir); err != nil {
		return "", fmt.Errorf("tar snapshot (the stack was not changed): %w", err)
	}
	log.Info("tar snapshot done", "file", filepath.Join(snapshot.Dir(stack.Dir), snapshot.TarFile))
	return snapshot.TarFile, nil
}

func (s tarStrategy) restore(ctx context.Context, log *slog.Logger, stack stacks.Stack, ref, carryOver string) error {
	return s.p.ephemeralRollback(ctx, log, stack, carryOver, "tar", snapshot.TarRestore)
}

func (s tarStrategy) ephemeral() bool { return true }

func (s tarStrategy) discard(log *slog.Logger, stack stacks.Stack) {
	discardEphemeral(log, stack)
}

// reflinkStrategy takes one reflink copy inside the stack directory
// after the stop. A copy failure is not fatal here:
// runChange walks the remaining chain (snapshotFallback).
type reflinkStrategy struct{ p *Pipeline }

func (s reflinkStrategy) available(ctx context.Context, log *slog.Logger, stack stacks.Stack) (bool, string) {
	if s.p.Reflink == nil {
		log.Info("rollback method reflink unavailable: no engine; trying the next entry", "stack", stack.Name)
		return false, "no engine"
	}
	if err := s.p.Reflink.Probe(stack.Dir); err != nil {
		log.Info("rollback method reflink unavailable; trying the next entry",
			"stack", stack.Name, "error", err)
		return false, err.Error()
	}
	return true, ""
}

func (s reflinkStrategy) preStop(ctx context.Context, log *slog.Logger, stack stacks.Stack) (string, error) {
	return "", nil
}

func (s reflinkStrategy) take(ctx context.Context, log *slog.Logger, stack stacks.Stack, parent string) (string, error) {
	log.Info("taking reflink snapshot")
	s.p.phase("reflink snapshot")
	if err := s.p.Reflink.Copy(ctx, stack.Dir); err != nil {
		return "", err
	}
	log.Info("reflink snapshot done", "dir", filepath.Join(snapshot.Dir(stack.Dir), snapshot.ReflinkDirName))
	return snapshot.ReflinkDirName, nil
}

func (s reflinkStrategy) restore(ctx context.Context, log *slog.Logger, stack stacks.Stack, ref, carryOver string) error {
	return s.p.ephemeralRollback(ctx, log, stack, carryOver, "reflink", s.p.Reflink.Restore)
}

func (s reflinkStrategy) ephemeral() bool { return true }

func (s reflinkStrategy) discard(log *slog.Logger, stack stacks.Stack) {
	discardEphemeral(log, stack)
}

// discardEphemeral removes the tar or reflink snapshot inside the
// stack directory; a failure only warns (the job's outcome stands).
func discardEphemeral(log *slog.Logger, stack stacks.Stack) {
	if err := snapshot.Cleanup(stack.Dir); err != nil {
		log.Warn("removing the ephemeral snapshot failed", "error", err)
	}
}

// noneStrategy runs without any snapshot or rollback point
// (continue-without).
type noneStrategy struct{}

func (s noneStrategy) available(ctx context.Context, log *slog.Logger, stack stacks.Stack) (bool, string) {
	return true, ""
}

func (s noneStrategy) preStop(ctx context.Context, log *slog.Logger, stack stacks.Stack) (string, error) {
	return "", nil
}

func (s noneStrategy) take(ctx context.Context, log *slog.Logger, stack stacks.Stack, parent string) (string, error) {
	return "", nil
}

func (s noneStrategy) restore(ctx context.Context, log *slog.Logger, stack stacks.Stack, ref, carryOver string) error {
	return errors.New("continue-without has no snapshot to restore")
}

func (s noneStrategy) ephemeral() bool                              { return false }
func (s noneStrategy) discard(log *slog.Logger, stack stacks.Stack) {}
