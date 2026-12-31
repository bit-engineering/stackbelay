package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/bit-engineering/stackbelay/internal/jobs"
	"github.com/bit-engineering/stackbelay/internal/store"
)

// jobDirCleanupInterval is how often old job directories are deleted.
const jobDirCleanupInterval = 6 * time.Hour

// CleanupJobDirs deletes the job directories (log, status, spec, progress)
// of jobs that finished more than LogRetention ago (issue #16). The job
// rows stay, so job lists and the stack list keep their history; the job
// page says that the log was deleted. Queued and running jobs are never
// touched.
func (d *Dispatcher) CleanupJobDirs(ctx context.Context) {
	if d.LogRetention <= 0 {
		return
	}
	ids, err := d.Store.JobsFinishedBefore(ctx, d.now().Add(-d.LogRetention))
	if err != nil {
		d.Logger.Error("cleaning up job directories", "error", err)
		return
	}
	removed := 0
	for _, id := range ids {
		if !jobs.ValidJobID(id) {
			continue
		}
		dir := d.jobDir(id)
		if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
			continue // deleted before
		}
		if err := os.RemoveAll(dir); err != nil {
			d.Logger.Warn("deleting old job directory", "job_id", id, "error", err)
			continue
		}
		removed++
	}
	if removed > 0 {
		d.Logger.Info("deleted old job directories", "count", removed, "older_than", d.LogRetention.String())
	}
}

// Reconcile brings the database in line with the job directories. Run
// calls it once at start. The job files are the more recent record after
// the manager restored its own stack (the database comes from the
// snapshot, the job files were carried over from the previous version):
//
//   - a job the database still has as queued or running, whose directory
//     has a final status, is finished from that status;
//   - a job directory the database does not know is imported (e.g. the
//     restore itself, or jobs that ran after the restored snapshot).
func (d *Dispatcher) Reconcile(ctx context.Context) {
	entries, err := os.ReadDir(d.JobsDir)
	if err != nil {
		d.Logger.Error("reconciling jobs: reading jobs directory", "error", err)
		return
	}
	// Two passes: finishing known jobs first releases their stacks' locks,
	// so an imported running job does not collide with a stale one.
	for _, importing := range []bool{false, true} {
		for _, e := range entries {
			if e.IsDir() && jobs.ValidJobID(e.Name()) {
				d.reconcileDir(ctx, e.Name(), importing)
			}
		}
	}
}

// reconcileDir finishes a known job from its files, or (importing) imports
// an unknown one.
func (d *Dispatcher) reconcileDir(ctx context.Context, id string, importing bool) {
	log := d.Logger.With("job_id", id)
	dir := d.jobDir(id)
	status, statusErr := jobs.ReadStatus(dir)
	final := statusErr == nil && status.ID == id && status.State.Final()
	// A worker that is still running (it may have just written its final
	// status) is left to the regular check, which finishes the job once the
	// container has exited and then removes it.
	name, cs, err := d.workerContainer(ctx, id)
	if err != nil {
		log.Warn("reconciling jobs: inspecting worker container", "error", err)
		return
	}
	if cs.Running() {
		final = false
	}

	known, err := d.Store.JobByID(ctx, id)
	switch {
	case err == nil:
		if !importing && !known.State.Final() && final {
			log.Info("reconciling jobs: finishing job from its job files", "state", status.State)
			d.removeContainer(ctx, name)
			d.finishWithStatus(ctx, known, status)
		}
		return
	case !errors.Is(err, store.ErrNotFound):
		log.Error("reconciling jobs: loading job", "error", err)
		return
	case !importing:
		return
	}

	spec, err := jobs.ReadSpec(dir)
	if err != nil {
		log.Warn("reconciling jobs: skipping job directory", "error", err)
		return
	}
	var st store.Stack // zero for a host job
	if !spec.Type.Host() {
		if st, err = d.Store.StackByName(ctx, spec.Stack); err != nil {
			log.Warn("reconciling jobs: skipping job of unknown stack", "stack", spec.Stack, "error", err)
			return
		}
	}
	queued, _ := jobs.IDTime(id)
	j := store.Job{
		ID: id, StackID: st.ID, StackName: st.Name, Type: spec.Type, Trigger: spec.Trigger, QueuedAt: queued,
		Options: optionsFromSpec(spec),
	}
	if j.Trigger == "" {
		j.Trigger = store.TriggerManual
	}
	switch {
	case statusErr == nil && status.ID == id:
		j.State, j.Snapshot, j.Error = status.State, status.Snapshot, status.Error
		j.Result = resultOf(status)
		if status.StartedAt != nil {
			j.StartedAt = *status.StartedAt
		}
		if status.FinishedAt != nil {
			j.FinishedAt = *status.FinishedAt
		}
	default: // the worker never wrote a status
		j.State, j.FinishedAt = jobs.StateFailed, d.now()
		j.Error = "found in the job files without a result (the worker did not start)"
	}
	if j.State == jobs.StateQueued { // workers never write "queued"
		j.State = jobs.StateFailed
	}
	switch {
	case cs.Running():
		j.State, j.FinishedAt, j.Snapshot, j.Error, j.Result = jobs.StateRunning, time.Time{}, "", "", store.JobResult{}
	case cs.Exists:
		d.removeContainer(ctx, name)
	}
	if err := d.Store.ImportJob(ctx, j, spec.Requester); err != nil {
		log.Warn("reconciling jobs: importing job", "error", err)
		return
	}
	log.Info("reconciling jobs: imported job from its job files", "stack", st.Name, "type", j.Type, "state", j.State)
	if err := d.Store.AddAudit(ctx, store.AuditEntry{At: d.now(), Action: "job.import", StackID: st.ID,
		Detail: fmt.Sprintf("job %s (%s, %s) rebuilt from its job files", id, j.Type, j.State)}); err != nil {
		d.Logger.Error("writing audit log", "error", err)
	}
}

func (d *Dispatcher) jobDir(id string) string { return filepath.Join(d.JobsDir, id) }
