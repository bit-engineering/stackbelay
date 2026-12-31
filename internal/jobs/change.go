package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/restic"
	"github.com/bit-engineering/stackbelay/internal/rollback"
	"github.com/bit-engineering/stackbelay/internal/snapshot"
	"github.com/bit-engineering/stackbelay/internal/stacks"
)

// Default timeouts of jobs that change a stack (update, compose apply).
const (
	// DefaultUpdateHealthTimeout bounds waiting for the changed services
	// to run (and be healthy, if they have a healthcheck). Exceeding it
	// counts as a failed change.
	DefaultUpdateHealthTimeout = 5 * time.Minute
	// DefaultRollbackTimeout bounds the rollback (a restore of the final
	// snapshot). It runs even if the job was cancelled.
	DefaultRollbackTimeout = 2 * time.Hour
)

// ChangeResult reports what an update or compose apply did.
type ChangeResult struct {
	PreStopSnapshot string // "" if not taken or failed
	Snapshot        string // final snapshot: the state before the change (restic id; for the ephemeral methods the tar file or reflink directory name)
	RolledBack      bool   // the change failed and the final snapshot was restored
	// Unchanged: there was nothing to change (update "only if new" found
	// no new image); the stack was not touched.
	Unchanged bool
	// ImagesChanged lists the services that ran before the change and run
	// another image (image id) after it. Only set when the change
	// succeeded.
	ImagesChanged []string
	// ReplacedImages are the image ids those services ran before. A host
	// cleanup keeps them for a while (issue #19), so the old version is
	// still there for a manual rollback.
	ReplacedImages []string
}

// errUnchanged is returned by change.prepare when there is nothing to
// change: the job ends successfully before any snapshot or stop.
var errUnchanged = errors.New("nothing to change")

// ErrNoAvailableMethod is returned when a change job's rollback-method
// chain (issue #76) has no entry available at job start: every entry
// failed the worker's availability check (the job log holds the per-entry
// reasons). The config-level gate — an empty chain at dispatch — is
// store.ErrNoRollbackMethod.
var ErrNoAvailableMethod = errors.New("no available rollback method: every entry of the rollback-method chain failed at job start; see the job log")

// change describes a job that changes a stack the same way: back up, change,
// start, verify, and roll back to the backup if it does not come up.
type change struct {
	name string // job name for the log: "update", "compose-apply"
	// methods is the rollback-method chain (issue #76): the manager's
	// configuration-level selection from the stack's list, walked by
	// runChange at job start (see Pipeline.resolveMethod).
	methods []rollback.Method
	// drops lists the entries unavailable by configuration (issue #76):
	// skipped in the walk, info-logged with their reason, not tried and
	// not counted as positions; named in the error when no entry wins.
	// See Spec.MethodDrops.
	drops []rollback.Drop
	// rest is the chain remaining after the resolved method (issue #78):
	// the snapshot-time fallback walks it when the reflink copy fails.
	rest []rollback.Method
	// method is the resolved rollback method, set by runChange after
	// walking the chain: rollback.MethodRestic, MethodTar or MethodNone.
	method    rollback.Method
	carryOver string // see RestoreOptions.CarryOver (for the rollback)
	// requireRunning refuses a stack without running services.
	requireRunning bool
	// prepare (optional) runs while the stack still runs, before any
	// snapshot. A failure ends the job with nothing changed; errUnchanged
	// ends it successfully, also with nothing changed.
	prepare func(ctx context.Context, services []docker.ServiceState, running []string) error
	// apply runs with the stack stopped, after the final snapshot. It
	// returns the services to start and those to wait for. changed
	// reports whether the stack was modified: a failure with changed=false
	// starts the old containers again, one with changed=true is handled
	// like a failed start (rollback).
	apply func(ctx context.Context, before []docker.ServiceState, running []string) (start, verify []string, changed bool, err error)
}

// restic reports whether the change uses the repository snapshots.
func (c change) restic() bool { return c.method == rollback.MethodRestic }

// none reports whether the change runs without any snapshot or rollback.
func (c change) none() bool { return c.method == rollback.MethodNone }

// tar reports whether the change uses the ephemeral tar.zst snapshot
// inside the stack directory (issue #76).
func (c change) tar() bool { return c.method == rollback.MethodTar }

// reflink reports whether the change uses the ephemeral reflink copy
// inside the stack directory (issue #78).
func (c change) reflink() bool { return c.method == rollback.MethodReflink }

// snapshotRef renders the snapshot reference of a result for messages:
// restic snapshot ids are shortened, the ephemeral methods' names (the
// tar file, the reflink directory) are used as is.
func (c change) snapshotRef(id string) string {
	if c.tar() || c.reflink() {
		return id
	}
	return shortID(id)
}

// resolveMethod walks the rollback-method chain of a change job (issue
// #76) and returns the first tried entry available at job start plus the
// chain remaining after it (the snapshot-time fallback of issue #78 walks
// that rest when the reflink copy fails). Availability is re-checked
// here, in the worker, because only the worker can test it: restic needs
// a reachable repository and reflink a FICLONE-capable filesystem (the
// walk-time probe) — "not configured" and "unreachable/unsupported" are
// the same case: the entry is unavailable and the next one wins. tar
// always works (a retained snapshot from a previous failed change was
// already refused by the caller's preflight). none runs without a
// rollback point: the manager put it in the chain only behind the issue
// #77 env gate and the guarded settings-UI edit, so reaching it runs.
//
// Entries the manager marked unavailable by configuration (drops) are
// not tried: they are info-logged with their reason, do not count as
// positions, and are named in the error when no entry wins.
//
// Logging policy (issue #76): of the tried entries, the first one
// winning is the standing configuration — info, no alarm. A later tried
// entry winning means an earlier tried entry failed at runtime — exactly
// one warning with the reasons. No entry winning fails the job; the
// failed-job path logs the error and notifies.
func (p *Pipeline) resolveMethod(ctx context.Context, log *slog.Logger, stack stacks.Stack, methods []rollback.Method, drops []rollback.Drop) (method rollback.Method, rest []rollback.Method, err error) {
	var reasons []string
	for _, d := range drops {
		log.Info("rollback method unavailable by configuration; skipping",
			"method", d.Method, "reason", d.Reason, "stack", stack.Name)
		reasons = append(reasons, string(d.Method)+": "+d.Reason)
	}
	tried := 0
	for i, m := range methods {
		tried++
		switch m {
		case rollback.MethodRestic:
			if err := p.Restic.CheckRepo(ctx, p.Repo); err != nil {
				log.Info("rollback method restic unavailable: repository not reachable; trying the next entry",
					"stack", stack.Name, "error", err)
				reasons = append(reasons, "restic: repository not reachable")
				continue
			}
			logWonMethod(log, stack, tried, m, reasons)
			return m, methods[i+1:], nil
		case rollback.MethodReflink:
			if p.Reflink == nil {
				log.Info("rollback method reflink unavailable: no engine; trying the next entry", "stack", stack.Name)
				reasons = append(reasons, "reflink: no engine")
				continue
			}
			if err := p.Reflink.Probe(stack.Dir); err != nil {
				log.Info("rollback method reflink unavailable; trying the next entry",
					"stack", stack.Name, "error", err)
				reasons = append(reasons, "reflink: "+err.Error())
				continue
			}
			logWonMethod(log, stack, tried, m, reasons)
			return m, methods[i+1:], nil
		case rollback.MethodTar:
			logWonMethod(log, stack, tried, m, reasons)
			return m, methods[i+1:], nil
		case rollback.MethodNone:
			logWonMethod(log, stack, tried, m, reasons)
			return m, methods[i+1:], nil
		default:
			log.Info("unknown rollback method in chain, skipping", "method", m, "stack", stack.Name)
			reasons = append(reasons, string(m)+": unknown method")
		}
	}
	if len(reasons) > 0 {
		return "", nil, coded(CodeNoMethod, fmt.Errorf("%w: %s", ErrNoAvailableMethod, strings.Join(reasons, "; ")))
	}
	return "", nil, coded(CodeNoMethod, ErrNoAvailableMethod)
}

// logWonMethod logs the outcome of the chain walk by tried position
// (issue #76): the first tried entry winning is the standing
// configuration (info); a later tried entry winning means earlier tried
// entries failed at runtime — one warning with the reasons.
// continue-without always names the consequence.
func logWonMethod(log *slog.Logger, stack stacks.Stack, tried int, method rollback.Method, reasons []string) {
	if tried == 1 {
		if method == rollback.MethodNone {
			log.Info("continuing without a rollback point (continue-without is the first tried entry)",
				"stack", stack.Name)
		} else {
			log.Info("rollback method "+string(method)+" (first tried entry)", "stack", stack.Name)
		}
		return
	}
	if method == rollback.MethodNone {
		log.Warn("continuing WITHOUT a rollback point: continue-without won after earlier tried entries failed",
			"stack", stack.Name, "tried", tried, "failed", reasons)
	} else {
		log.Warn("rollback method "+string(method)+" won after earlier tried entries failed",
			"stack", stack.Name, "tried", tried, "failed", reasons)
	}
}

// changeVerdict is the outcome of judgeChange.
type changeVerdict struct {
	accepted bool  // no new problem: the change stays
	failure  error // the failure to roll back with, wrapped with the new problems
}

// judgeChange decides by state delta (issue #70) whether a settled
// change is accepted or must be rolled back: the change rolls back iff
// a problem appears that was not there at job start. It is pure — the
// caller reads the stack state and passes the problem sets. A failed
// health wait whose stack shows no new problem is accepted (the wait's
// verdict alone no longer decides); a change without a failure but
// with new problems fails with CodeNewProblems.
func judgeChange(before, after map[problem]bool, failure error) changeVerdict {
	fresh := newProblems(before, after)
	if len(fresh) == 0 {
		return changeVerdict{accepted: true}
	}
	if failure == nil {
		failure = coded(CodeNewProblems, fmt.Errorf("new problems after the change: %s", formatProblems(fresh)))
	} else {
		failure = fmt.Errorf("%w (new problems: %s)", failure, formatProblems(fresh))
	}
	return changeVerdict{failure: failure}
}

// healthTimedOut reports whether failure is a health wait that ended by
// its deadline. The timeout is decided by the wait's context, not by
// the error: a "compose ps" killed at the deadline reports only
// "signal: killed", which wraps no context error.
func healthTimedOut(failure error) bool {
	var hwe *healthWaitError
	return errors.As(failure, &hwe) && hwe.timedOut
}

// runChange runs c on stack: resolve the method chain -> metadata.txt ->
// prepare -> pre-stop snapshot -> stop -> final snapshot -> apply -> up ->
// wait until running/healthy. Snapshots are only taken with the restic or
// tar method: restic takes a pre-stop and a final snapshot in the
// repository, tar takes one tar.zst snapshot inside the stack directory
// after the stop (issue #76). A stack whose services are all stopped
// (allowed without c.requireRunning) is not stopped and not started; its
// single snapshot is the final one.
//
// Before apply has changed the stack, any failure starts the old containers
// again. If the changed stack does not come up, the final snapshot is
// restored with the image versions recorded before the change (rollback);
// without backup it is left as it is. The tar snapshot is deleted after a
// success or a completed rollback and retained otherwise (see the
// preflight).
//
// Issue #70: whether a failed start rolls back is decided by state delta,
// not by the health wait alone — the stack's problem set (per service and
// kind) is captured at job start and after the change settled, and the
// change rolls back iff a problem appears that was not there before. A
// stack degraded before and degraded the same way after is accepted, with
// a note in the job log.
func (p *Pipeline) runChange(ctx context.Context, stack stacks.Stack, c change) (res ChangeResult, err error) {
	log := p.logger().With("stack", stack.Name, "job", c.name)

	// 1. Preflight: recovery points, completeness, method chain, state.
	// A retained snapshot is the recovery point of a previous failed
	// change; any new change would overwrite it. Manual recovery first.
	// This check comes before requireComplete so its message can name the
	// recovery point even when a failed rollback left the incomplete-
	// restore marker behind, and before resolveMethod so a refused job
	// touches nothing (not even the repository).
	if retained := snapshot.Retained(stack.Dir); retained != "" {
		return res, coded(CodeRetainedSnapshot, fmt.Errorf("a retained snapshot from a previous failed change exists at %s; "+
			"recover the stack from it and remove the snapshot directory (and any %s marker) "+
			"before changing the stack again", retained, stacks.IncompleteMarker))
	}
	if err := requireComplete(stack); err != nil {
		return res, err
	}
	method, rest, err := p.resolveMethod(ctx, log, stack, c.methods, c.drops)
	if err != nil {
		return res, err
	}
	c.method, c.rest = method, rest
	// Ephemeral snapshot lifecycle (issue #76/#78): the tar or reflink
	// snapshot is deleted after a success or a completed rollback; after
	// a failure without rollback, a cancellation or a timeout it is
	// retained as the manual recovery point (and refuses the next change,
	// see the preflight above).
	if c.tar() || c.reflink() {
		defer func() {
			if err == nil || res.RolledBack {
				if cerr := snapshot.Cleanup(stack.Dir); cerr != nil {
					log.Warn("removing the ephemeral snapshot failed", "error", cerr)
				}
				return
			}
			if retained := snapshot.Retained(stack.Dir); retained != "" {
				log.Warn("ephemeral snapshot retained for manual recovery", "path", retained)
			}
		}()
	}
	services, err := p.services(ctx, log, stack.Dir)
	if err != nil {
		return res, fmt.Errorf("reading stack state: %w", err)
	}
	var running []string
	for _, s := range services {
		if s.Running() {
			running = append(running, s.Name)
		}
	}
	if c.requireRunning && len(running) == 0 {
		return res, fmt.Errorf("no service of the stack is running; start the stack before the %s "+
			"(it recreates the running services)", c.name)
	}
	log.Info("recorded stack state", "services", len(services), "running", running)
	// Issue #70: the problem set at job start — the baseline of the
	// state-delta decision after the change (rollback iff a problem
	// appears that was not there before).
	beforeProblems := problemSet(services)
	if len(beforeProblems) > 0 {
		log.Info("stack has pre-existing problems", "problems", formatProblems(sortedProblems(beforeProblems)))
	}
	// The image digests recorded here are those of the running containers,
	// i.e. the versions before the change; the rollback pins them.
	if err := p.writeMetadata(log, stack, services); err != nil {
		return res, fmt.Errorf("writing %s: %w", MetadataFile, err)
	}

	// 2. Preparation while the stack still runs.
	if c.prepare != nil {
		err := c.prepare(ctx, services, running)
		if errors.Is(err, errUnchanged) {
			res.Unchanged = true
			log.Info("nothing to change; the stack was not touched")
			return res, nil
		}
		if err != nil {
			return res, err
		}
	}

	// 3. Pre-stop snapshot (parent of the final one). Failure is not fatal.
	if c.restic() && len(running) > 0 {
		if res.PreStopSnapshot, err = p.preStopSnapshot(ctx, log, stack); err != nil {
			return res, err
		}
	}
	if err := ctx.Err(); err != nil {
		return res, err // cancelled before anything was stopped
	}
	// Only stopping a running stack needs a downtime slot.
	if len(running) > 0 {
		if err := p.acquireDowntime(ctx, log); err != nil {
			return res, err
		}
	}
	// Stop and final snapshot are bounded by the downtime timeout; the
	// change, start and rollback have their own limits.
	dctx, cancel := p.downtimeContext(ctx)
	defer cancel()

	// Until the stack has been changed, every failure starts the old
	// containers again (they still use the old images and configuration).
	changed := false
	defer func() {
		if changed {
			return
		}
		if startErr := p.bringUp(ctx, log, stack.Dir, nil, running, false); startErr != nil {
			err = errors.Join(err, fmt.Errorf("restarting stack: %w", startErr))
		}
	}()

	// 4. Stop.
	if len(running) > 0 {
		p.startLogPipe(ctx, stack.Dir)
		log.Info("stopping stack")
		p.phase("stopping stack")
		if err := p.Docker.Stop(dctx, stack.Dir); err != nil {
			return res, p.downtimeErr(ctx, dctx, fmt.Errorf("stopping stack: %w", err))
		}
		p.markStopped()
	}

	// 5. Final snapshot: the state the rollback returns to.
	if c.restic() {
		log.Info("taking final snapshot", "parent", res.PreStopSnapshot)
		p.phase("final snapshot")
		id, err := p.Restic.Backup(dctx, p.Repo, stack.Dir, restic.BackupOptions{
			Host: p.Host, Tags: []string{TagFinal}, Parent: res.PreStopSnapshot,
		})
		res.Snapshot = id
		if err != nil {
			return res, p.downtimeErr(ctx, dctx, fmt.Errorf("final snapshot (the stack was not changed): %w", err))
		}
		log.Info("final snapshot done", "snapshot", id)
	}
	if c.tar() {
		log.Info("taking tar snapshot")
		p.phase("tar snapshot")
		if err := snapshot.Tar(dctx, stack.Dir); err != nil {
			return res, p.downtimeErr(ctx, dctx, fmt.Errorf("tar snapshot (the stack was not changed): %w", err))
		}
		res.Snapshot = snapshot.TarFile
		log.Info("tar snapshot done", "file", filepath.Join(snapshot.Dir(stack.Dir), snapshot.TarFile))
	}
	if c.reflink() {
		log.Info("taking reflink snapshot")
		p.phase("reflink snapshot")
		if err := p.Reflink.Copy(dctx, stack.Dir); err != nil {
			// Entry failure at snapshot time (a filesystem boundary during
			// the copy walk, a copy error): the list continues — fall back
			// through the remaining chain, loud (issue #78, #76 logging
			// policy). The stack was not changed yet.
			log.Warn("reflink snapshot failed; trying the next entry", "stack", stack.Name, "error", err)
			method, snap, ferr := p.snapshotFallback(dctx, log, stack, c.rest, err)
			if ferr != nil {
				return res, p.downtimeErr(ctx, dctx, ferr)
			}
			c.method, res.Snapshot = method, snap
		} else {
			res.Snapshot = snapshot.ReflinkDirName
			log.Info("reflink snapshot done", "dir", filepath.Join(snapshot.Dir(stack.Dir), snapshot.ReflinkDirName))
		}
	}
	if err := ctx.Err(); err != nil {
		return res, err // cancelled: the old containers start again
	}

	// 6. Change, start and verify.
	start, verify, applied, failure := c.apply(ctx, services, running)
	if failure != nil && !applied {
		return res, failure // nothing changed: the old containers start again
	}
	changed = true
	healthWait := false
	if failure == nil {
		if len(start) == 0 {
			log.Info("no services to start; the stack stays stopped")
			return res, nil
		}
		healthWait, failure = p.upAndVerify(ctx, log, stack.Dir, start, verify)
	}
	accept := func() (ChangeResult, error) {
		res.ImagesChanged, res.ReplacedImages = p.imagesChanged(ctx, log, stack.Dir, services)
		log.Info(c.name+" done", "images_changed", res.ImagesChanged, "replaced_images", res.ReplacedImages)
		return res, nil
	}
	if failure == nil || healthWait {
		// Issue #70: rollback by state delta — the health wait's verdict
		// alone no longer decides. Capture the stack's problem set after
		// the change settled and roll back iff a problem appears that was
		// not there at job start (beforeProblems), over the whole stack,
		// not only the changed services. A degraded stack that is
		// degraded the same way after is accepted — with a note in the
		// job log (accept ≠ hide). A failed "compose up" (healthWait ==
		// false) and a failed apply keep today's direct rollback.
		after, aerr := p.services(context.WithoutCancel(ctx), log, stack.Dir)
		if aerr != nil {
			// The state cannot be read: fall back to the health wait's
			// verdict (today's behavior).
			log.Warn("reading the stack state after the change; the state delta is not checked", "error", aerr)
			if failure == nil {
				return accept()
			}
		} else {
			afterProblems := afterProblemSet(after, verify, healthTimedOut(failure))
			v := judgeChange(beforeProblems, afterProblems, failure)
			if v.accepted {
				// No new problem: accept the change. With pre-existing
				// problems kept, the job log says so (accept ≠ hide) — at
				// info level: a pre-existing condition is not a new alarm
				// (the #76 warning policy reserves warnings for runtime
				// degradation during the job; the Overview keeps flagging
				// the stack).
				if len(afterProblems) > 0 {
					log.Info(c.name+" accepted; pre-existing problems kept",
						"problems", formatProblems(sortedProblems(afterProblems)))
				}
				if failure != nil {
					log.Warn("the health wait reported: "+failure.Error(), "stack", stack.Name)
				}
				return accept()
			}
			failure = v.failure
		}
	}
	log.Error(c.name+" failed", "error", failure)

	// 7. Rollback.
	if c.none() {
		// The change failed and continue-without was the method: there is
		// no rollback point to return to. A failure is loud.
		log.Error("NOT ROLLED BACK: the change ran with continue-without (no rollback point). " +
			"The stack is left as it is; check it manually.")
		return res, coded(CodeContinueWithout, fmt.Errorf("%s failed and was not rolled back (continue-without): %w", c.name, failure))
	}
	log.Warn("rolling back: restoring the final snapshot with the previous image versions", "snapshot", res.Snapshot)
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orDefault(p.RollbackTimeout, DefaultRollbackTimeout))
	defer cancel()
	// The restore's phases show as "rollback: ...".
	p.phase("rollback")
	p.phasePrefix = "rollback: "
	var rerr error
	switch {
	case c.tar():
		rerr = p.ephemeralRollback(rctx, log, stack, c.carryOver, "tar", snapshot.TarRestore)
	case c.reflink():
		rerr = p.ephemeralRollback(rctx, log, stack, c.carryOver, "reflink", p.Reflink.Restore)
	default:
		_, rerr = p.Restore(rctx, stack, RestoreOptions{
			SnapshotID: res.Snapshot, skipSafetySnapshot: true, PinImages: true, CarryOver: c.carryOver,
		})
	}
	p.phasePrefix = ""
	if rerr != nil {
		log.Error("ROLLBACK FAILED; manual intervention required", "snapshot", res.Snapshot, "error", rerr)
		return res, coded(CodeRollbackFailed, errors.Join(fmt.Errorf("%s failed: %w", c.name, failure),
			fmt.Errorf("rollback to snapshot %s failed: %w", c.snapshotRef(res.Snapshot), rerr)))
	}
	res.RolledBack = true
	log.Info("rolled back to the state before the "+c.name, "snapshot", res.Snapshot)
	return res, fmt.Errorf("%s failed and was rolled back to snapshot %s: %w", c.name, c.snapshotRef(res.Snapshot), failure)
}

// snapshotFallback continues the method chain at snapshot time after the
// reflink copy failed (issue #78): the remaining entries are tried for a
// rollback point — tar takes a snapshot, continue-without runs loud,
// anything else is skipped with a reason. It returns the method and
// snapshot reference that actually ran, so cleanup and rollback follow
// them. An exhausted chain fails the job (the stack was not changed; the
// old containers start again).
func (p *Pipeline) snapshotFallback(dctx context.Context, log *slog.Logger, stack stacks.Stack, rest []rollback.Method, reflinkErr error) (method rollback.Method, snap string, err error) {
	reasons := []string{"reflink: " + reflinkErr.Error()}
	for _, m := range rest {
		// The downtime timeout decides, not the error: an entry that
		// failed because the deadline expired (a copy killed mid-run
		// reports only "signal: killed", which wraps no context error)
		// must not degrade the chain to the next entry — above all not
		// to continue-without. The job fails like any other
		// downtime-timeout failure.
		if err := dctx.Err(); err != nil {
			return "", "", fmt.Errorf("the snapshot fallback stopped at the downtime timeout (%s): %w", reasons[0], err)
		}
		switch m {
		case rollback.MethodTar:
			log.Info("taking tar snapshot (fallback after the reflink failure)")
			p.phase("tar snapshot")
			if err := snapshot.Tar(dctx, stack.Dir); err != nil {
				reasons = append(reasons, "tar: "+err.Error())
				continue
			}
			log.Warn("continuing with the tar snapshot after the reflink failure", "stack", stack.Name)
			return rollback.MethodTar, snapshot.TarFile, nil
		case rollback.MethodNone:
			log.Warn("continuing WITHOUT a rollback point: continue-without won after the reflink snapshot failed",
				"stack", stack.Name, "failed", reasons)
			return rollback.MethodNone, "", nil
		default:
			reasons = append(reasons, string(m)+": not a snapshot fallback")
		}
	}
	return "", "", coded(CodeNoMethod, fmt.Errorf("reflink snapshot failed and no fallback entry available: %s", strings.Join(reasons, "; ")))
}

// ephemeralRollback restores an ephemeral snapshot (tar or reflink, issue
// #76/#78) over the stack directory and starts the stack with the image
// versions recorded in the restored metadata.txt — the ephemeral methods'
// equivalent of the restic rollback (Restore with skipSafetySnapshot and
// PinImages). The stack is marked incomplete while the restore runs; a
// failure of the restore itself leaves the marker, so nothing starts,
// backs up or changes the partly restored stack. Unlike the restic
// restore, the stack directory's own metadata (owner, mode, mtime) is not
// restored: the snapshots do not record the root directory, and nothing
// in the change flow modifies them. what names the method in log lines.
func (p *Pipeline) ephemeralRollback(ctx context.Context, log *slog.Logger, stack stacks.Stack, carryOver, what string,
	restore func(ctx context.Context, stackDir string, exclude []string) error) error {
	marker := filepath.Join(stack.Dir, stacks.IncompleteMarker)
	if err := os.WriteFile(marker, []byte(what+" rollback started\n"), 0o600); err != nil {
		return fmt.Errorf("marking the rollback as started: %w", err)
	}
	// The marker and the carry-over directory are left alone by the
	// restore, like the restic rollback leaves them.
	exclude := []string{stacks.IncompleteMarker}
	if carryOver != "" {
		exclude = append(exclude, carryOver)
	}
	log.Info("restoring the "+what+" snapshot (entries not in the snapshot are deleted)", "dir", stack.Dir, "kept", exclude)
	if err := restore(ctx, stack.Dir, exclude); err != nil {
		return fmt.Errorf("restoring the %s snapshot: %w", what, err)
	}
	if err := os.Remove(marker); err != nil {
		return fmt.Errorf("marking the rollback as complete: %w", err)
	}
	files, _, cleanup, err := p.preparePinning(ctx, log, stack.Name, stack.Dir, stack.Dir, false)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := p.startRestored(ctx, log, stack, files, false); err != nil {
		return fmt.Errorf("starting the restored stack: %w", err)
	}
	return nil
}

// healthWaitError is the failure of the health wait in upAndVerify.
// timedOut reports whether the wait ended by its deadline, decided by
// the wait's context (hctx.Err()), not by the error text: a command
// killed at the deadline (a running "compose ps") reports only
// "signal: killed", which wraps neither context.DeadlineExceeded nor
// context.Canceled. runChange upgrades the services the wait was still
// waiting for to problems only on a timeout (afterProblemSet).
type healthWaitError struct {
	err      error
	timedOut bool
}

func (e *healthWaitError) Error() string { return e.err.Error() }
func (e *healthWaitError) Unwrap() error { return e.err }

// upAndVerify recreates the services in start with "compose up" and waits
// until those in verify run (and are healthy, if they have a
// healthcheck). It reports whether a failure came from the health
// wait (false: "compose up" itself failed) — runChange needs the
// distinction for the state-delta decision (issue #70). Unlike bringUp,
// a health problem is an error: it decides whether the change is rolled
// back. Like bringUp it ignores the job's cancellation: the stack is
// stopped and must come up.
func (p *Pipeline) upAndVerify(ctx context.Context, log *slog.Logger, dir string, start, verify []string) (healthWait bool, err error) {
	base := context.WithoutCancel(ctx)
	uctx, cancel := context.WithTimeout(base, orDefault(p.StartTimeout, DefaultStartTimeout))
	defer cancel()
	log.Info("starting stack (compose up)", "services", start)
	p.phase("recreating services")
	if err := p.Docker.Up(uctx, dir, nil, start); err != nil {
		return false, fmt.Errorf("starting stack: %w", err)
	}
	p.markStarted()
	if len(verify) == 0 {
		return false, nil
	}
	hctx, hcancel := context.WithTimeout(base, orDefault(p.UpdateHealthTimeout, DefaultUpdateHealthTimeout))
	defer hcancel()
	log.Info("waiting until the services run and are healthy", "services", verify)
	p.phase("waiting until healthy")
	if err := p.Docker.WaitHealthy(hctx, dir, verify); err != nil {
		return true, &healthWaitError{
			err:      fmt.Errorf("stack is not healthy: %w", err),
			timedOut: errors.Is(hctx.Err(), context.DeadlineExceeded),
		}
	}
	return false, nil
}

// imagesChanged returns the services of before that were running and now
// run another image (compared by image id, i.e. content digest, so an
// image pulled earlier by another stack counts as well), and the image ids
// they ran before (each once). A failure to read the state only warns: the
// change itself succeeded.
func (p *Pipeline) imagesChanged(ctx context.Context, log *slog.Logger, dir string, before []docker.ServiceState) (services, replaced []string) {
	after, err := p.services(context.WithoutCancel(ctx), log, dir)
	if err != nil {
		log.Warn("reading the stack state after the change; image changes are not recorded", "error", err)
		return nil, nil
	}
	now := make(map[string]string, len(after))
	for _, s := range after {
		if s.Running() {
			now[s.Name] = s.ImageID
		}
	}
	for _, s := range before {
		if id, ok := now[s.Name]; ok && s.Running() && s.ImageID != "" && id != "" && id != s.ImageID {
			services = append(services, s.Name)
			if docker.ValidImageID(s.ImageID) && !slices.Contains(replaced, s.ImageID) {
				replaced = append(replaced, s.ImageID)
			}
		}
	}
	return services, replaced
}

// shortID shortens a snapshot id for messages.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
