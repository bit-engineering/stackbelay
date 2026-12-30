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
	Snapshot        string // final snapshot: the state before the change (restic id; for the tar method the snapshot file name)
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

// ErrNoRollbackMethod gates change jobs that would run without a rollback
// point (issue #77): they fail unless STACKBELAY_ALLOW_NO_BACKUP is set
// and — when continue-without wins the method chain — the explicit
// no-backup confirmation was given.
var ErrNoRollbackMethod = errors.New("no rollback method available: configure one in the stack's rollback method list, or set STACKBELAY_ALLOW_NO_BACKUP to allow changes without backup and rollback")

// ErrNoAvailableMethod is returned when a change job's rollback-method
// chain (issue #76) has no entry available at job start.
var ErrNoAvailableMethod = errors.New("no available rollback method: every entry of the stack's rollback method list failed at job start; see the job log")

// change describes a job that changes a stack the same way: back up, change,
// start, verify, and roll back to the backup if it does not come up.
type change struct {
	name string // job name for the log: "update", "compose-apply"
	// methods is the rollback-method chain (issue #76): the manager's
	// configuration-level selection from the stack's list, walked by
	// runChange at job start (see Pipeline.resolveMethod).
	methods []string
	// noBackup is the explicit confirmation that the job may run without
	// a rollback point when continue-without wins the chain (issue #77).
	noBackup bool
	// method is the resolved rollback method, set by runChange after
	// walking the chain: snapshot.MethodRestic, MethodTar or MethodNone.
	method    string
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
func (c change) restic() bool { return c.method == snapshot.MethodRestic }

// none reports whether the change runs without any snapshot or rollback.
func (c change) none() bool { return c.method == snapshot.MethodNone }

// tar reports whether the change uses the ephemeral tar.zst snapshot
// inside the stack directory (issue #76).
func (c change) tar() bool { return c.method == snapshot.MethodTar }

// snapshotRef renders the snapshot reference of a result for messages:
// restic snapshot ids are shortened, the tar method's file name is used
// as is.
func (c change) snapshotRef(id string) string {
	if c.tar() {
		return id
	}
	return shortID(id)
}

// resolveMethod walks the rollback-method chain of a change job (issue
// #76) and returns the first entry available at job start. Availability is
// re-checked here, in the worker, because only the worker can test it:
// restic needs a reachable repository — "no repository configured" and
// "unreachable" are the same case: the entry is unavailable and the next
// one wins. tar always works (a retained snapshot from a previous failed
// change was already refused by the caller's preflight). none runs without
// a snapshot: reached after an earlier entry failed at runtime it
// continues loudly (the manager put it in the chain behind the issue #77
// gate); reached as the chain's winner it needs the explicit no-backup
// confirmation, without which the job fails loudly — changing a stack
// without any rollback point must never happen silently.
func (p *Pipeline) resolveMethod(ctx context.Context, log *slog.Logger, stack stacks.Stack, methods []string, noBackup bool) (string, error) {
	failed := false
	var reasons []string
	for _, m := range methods {
		switch m {
		case snapshot.MethodRestic:
			if err := p.Restic.CheckRepo(ctx, p.Repo); err != nil {
				log.Warn("rollback method restic unavailable: repository not reachable; trying the next entry",
					"stack", stack.Name, "error", err)
				reasons = append(reasons, "restic: repository not reachable")
				failed = true
				continue
			}
			return snapshot.MethodRestic, nil
		case snapshot.MethodTar:
			return snapshot.MethodTar, nil
		case snapshot.MethodNone:
			if !failed && !noBackup {
				// Continue-without as the chain's winner without the
				// explicit confirmation must never run silently.
				return "", fmt.Errorf("%w: the method chain reached continue-without without the explicit no-backup confirmation", ErrNoRollbackMethod)
			}
			if failed {
				log.Warn("an earlier rollback method failed at job start; continuing WITHOUT a rollback point",
					"stack", stack.Name)
			} else {
				log.Warn("continuing WITHOUT a rollback point (continue-without, confirmed)", "stack", stack.Name)
			}
			return snapshot.MethodNone, nil
		default:
			log.Warn("unknown rollback method in chain, skipping", "method", m, "stack", stack.Name)
			reasons = append(reasons, m+": unknown method")
		}
	}
	if len(reasons) > 0 {
		return "", fmt.Errorf("%w: %s", ErrNoAvailableMethod, strings.Join(reasons, "; "))
	}
	return "", ErrNoAvailableMethod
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
func (p *Pipeline) runChange(ctx context.Context, stack stacks.Stack, c change) (res ChangeResult, err error) {
	log := p.logger().With("stack", stack.Name, "job", c.name)

	// 1. Preflight: recovery points, completeness, method chain, state.
	// A retained tar snapshot is the recovery point of a previous failed
	// change; any new change would overwrite it. Manual recovery first.
	// This check comes before requireComplete so its message can name the
	// recovery point even when a failed rollback left the incomplete-
	// restore marker behind, and before resolveMethod so a refused job
	// touches nothing (not even the repository).
	retained := filepath.Join(snapshot.Dir(stack.Dir), snapshot.TarFile)
	if _, err := os.Stat(retained); err == nil {
		return res, fmt.Errorf("a retained snapshot from a previous failed change exists at %s; "+
			"recover the stack from it and remove the snapshot directory (and any %s marker) "+
			"before changing the stack again", retained, stacks.IncompleteMarker)
	} else if !errors.Is(err, os.ErrNotExist) {
		return res, fmt.Errorf("checking for a retained snapshot: %w", err)
	}
	if err := requireComplete(stack); err != nil {
		return res, err
	}
	method, err := p.resolveMethod(ctx, log, stack, c.methods, c.noBackup)
	if err != nil {
		return res, err
	}
	c.method = method
	// Ephemeral snapshot lifecycle (issue #76): the tar snapshot is deleted
	// after a success or a completed rollback; after a failure without
	// rollback, a cancellation or a timeout it is retained as the manual
	// recovery point (and refuses the next change, see the preflight above).
	if c.tar() {
		defer func() {
			if err == nil || res.RolledBack {
				if cerr := snapshot.Cleanup(stack.Dir); cerr != nil {
					log.Warn("removing the ephemeral snapshot failed", "error", cerr)
				}
				return
			}
			if _, serr := os.Stat(filepath.Join(snapshot.Dir(stack.Dir), snapshot.TarFile)); serr == nil {
				log.Warn("ephemeral snapshot retained for manual recovery",
					"file", filepath.Join(snapshot.Dir(stack.Dir), snapshot.TarFile))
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
	if err := ctx.Err(); err != nil {
		return res, err // cancelled: the old containers start again
	}

	// 6. Change, start and verify.
	start, verify, applied, failure := c.apply(ctx, services, running)
	if failure != nil && !applied {
		return res, failure // nothing changed: the old containers start again
	}
	changed = true
	if failure == nil {
		if len(start) == 0 {
			log.Info("no services to start; the stack stays stopped")
			return res, nil
		}
		if failure = p.upAndVerify(ctx, log, stack.Dir, start, verify); failure == nil {
			res.ImagesChanged, res.ReplacedImages = p.imagesChanged(ctx, log, stack.Dir, services)
			log.Info(c.name+" done", "images_changed", res.ImagesChanged, "replaced_images", res.ReplacedImages)
			return res, nil
		}
	}
	log.Error(c.name+" failed", "error", failure)

	// 7. Rollback.
	if c.none() {
		log.Error("NOT ROLLED BACK: the stack has no repository, so there is no backup to return to. " +
			"The stack is left as it is; check it manually.")
		return res, fmt.Errorf("%s failed and was not rolled back (no repository): %w", c.name, failure)
	}
	log.Warn("rolling back: restoring the final snapshot with the previous image versions", "snapshot", res.Snapshot)
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orDefault(p.RollbackTimeout, DefaultRollbackTimeout))
	defer cancel()
	// The restore's phases show as "rollback: ...".
	p.phase("rollback")
	p.phasePrefix = "rollback: "
	var rerr error
	if c.tar() {
		rerr = p.tarRollback(rctx, log, stack, c.carryOver)
	} else {
		_, rerr = p.Restore(rctx, stack, RestoreOptions{
			SnapshotID: res.Snapshot, skipSafetySnapshot: true, PinImages: true, CarryOver: c.carryOver,
		})
	}
	p.phasePrefix = ""
	if rerr != nil {
		log.Error("ROLLBACK FAILED; manual intervention required", "snapshot", res.Snapshot, "error", rerr)
		return res, errors.Join(fmt.Errorf("%s failed: %w", c.name, failure),
			fmt.Errorf("rollback to snapshot %s failed: %w", c.snapshotRef(res.Snapshot), rerr))
	}
	res.RolledBack = true
	log.Info("rolled back to the state before the "+c.name, "snapshot", res.Snapshot)
	return res, fmt.Errorf("%s failed and was rolled back to snapshot %s: %w", c.name, c.snapshotRef(res.Snapshot), failure)
}

// tarRollback restores the ephemeral tar snapshot over the stack directory
// and starts the stack with the image versions recorded in the restored
// metadata.txt — the tar method's equivalent of the restic rollback
// (Restore with skipSafetySnapshot and PinImages, issue #76). The stack is
// marked incomplete while the restore runs; a failure of the restore itself
// leaves the marker, so nothing starts, backs up or changes the partly
// restored stack. Unlike the restic restore, the stack directory's own
// metadata (owner, mode, mtime) is not restored: the tar archive does not
// record the root directory, and nothing in the change flow modifies them.
func (p *Pipeline) tarRollback(ctx context.Context, log *slog.Logger, stack stacks.Stack, carryOver string) error {
	marker := filepath.Join(stack.Dir, stacks.IncompleteMarker)
	if err := os.WriteFile(marker, []byte("tar rollback started\n"), 0o600); err != nil {
		return fmt.Errorf("marking the rollback as started: %w", err)
	}
	// The marker and the carry-over directory are left alone by the
	// restore, like the restic rollback leaves them.
	exclude := []string{stacks.IncompleteMarker}
	if carryOver != "" {
		exclude = append(exclude, carryOver)
	}
	log.Info("restoring the tar snapshot (entries not in the snapshot are deleted)", "dir", stack.Dir, "kept", exclude)
	if err := snapshot.TarRestore(ctx, stack.Dir, exclude); err != nil {
		return fmt.Errorf("restoring the tar snapshot: %w", err)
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

// upAndVerify recreates the services in start with "compose up" and waits
// until those in verify run (and are healthy, if they have a
// healthcheck). Unlike bringUp, a health problem is an error: it decides
// whether the change is rolled back. Like bringUp it ignores the job's
// cancellation: the stack is stopped and must come up.
func (p *Pipeline) upAndVerify(ctx context.Context, log *slog.Logger, dir string, start, verify []string) error {
	base := context.WithoutCancel(ctx)
	uctx, cancel := context.WithTimeout(base, orDefault(p.StartTimeout, DefaultStartTimeout))
	defer cancel()
	log.Info("starting stack (compose up)", "services", start)
	p.phase("recreating services")
	if err := p.Docker.Up(uctx, dir, nil, start); err != nil {
		return fmt.Errorf("starting stack: %w", err)
	}
	p.markStarted()
	if len(verify) == 0 {
		return nil
	}
	hctx, hcancel := context.WithTimeout(base, orDefault(p.UpdateHealthTimeout, DefaultUpdateHealthTimeout))
	defer hcancel()
	log.Info("waiting until the services run and are healthy", "services", verify)
	p.phase("waiting until healthy")
	if err := p.Docker.WaitHealthy(hctx, dir, verify); err != nil {
		return fmt.Errorf("stack is not healthy: %w", err)
	}
	return nil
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
