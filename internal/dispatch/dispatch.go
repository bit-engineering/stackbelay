package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/jobs"
	"github.com/bit-engineering/stackbelay/internal/stacks"
	"github.com/bit-engineering/stackbelay/internal/store"
)

// Containers is what the dispatcher needs from Docker (*docker.CLI).
type Containers interface {
	RunContainer(ctx context.Context, spec docker.ContainerSpec) (string, error)
	InspectContainer(ctx context.Context, name string) (docker.ContainerState, error)
	RemoveContainer(ctx context.Context, name string) error
	SignalContainer(ctx context.Context, name, signal string) error
	NetworkConnect(ctx context.Context, network, container string) error
}

// SnapshotRefresher refreshes a stack's snapshot cache after a job.
type SnapshotRefresher interface {
	Refresh(ctx context.Context, stackID int64) ([]store.CachedSnapshot, error)
}

// Dispatcher starts queued jobs in worker containers and tracks them.
// All state lives in the database and the job directories, so a restarted
// manager (e.g. after its own stack was backed up) simply continues.
type Dispatcher struct {
	Store     *store.Store
	Docker    Containers
	Template  Template
	JobsDir   string // the jobs directory as the manager sees it
	Snapshots SnapshotRefresher
	Logger    *slog.Logger
	// MaxRunning limits jobs running at the same time (across stacks).
	MaxRunning int
	// MaxDowntimes limits the jobs that keep a stack stopped at the same
	// time (downtime slots, issue #36); at least 1.
	MaxDowntimes int
	// CleanupImageMinAge is the minimum age rule of host cleanups (see
	// jobs.CleanupOptions); images replaced by updates within it are kept.
	CleanupImageMinAge time.Duration
	// LogRetention: the job directories of jobs that finished longer ago
	// are deleted (issue #16); 0 keeps them forever.
	LogRetention time.Duration
	// AllowNoBackup is STACKBELAY_ALLOW_NO_BACKUP (issue #77): continue-
	// without entries are dropped from method chains without it.
	AllowNoBackup bool
	// ReflinkOK reports whether a stack directory's filesystem supports
	// reflink copies (issue #78); nil means snapshot.ReflinkSupportedFS.
	// Injected so tests do not depend on the host filesystem.
	ReflinkOK func(dir string) bool
	// PollInterval is how often running jobs are checked; default 2s.
	PollInterval time.Duration
	// Now returns the current time; defaults to time.Now.
	Now func() time.Time

	// wake is signalled when a job was queued, so it starts without waiting
	// for the next poll. A buffered channel of size 1 works like an
	// AutoResetEvent in C#: many signals collapse into one wake-up.
	wake     chan struct{}
	wakeOnce sync.Once // creates wake exactly once, even from several goroutines (like Lazy<T>)
}

func (d *Dispatcher) now() time.Time {
	if d.Now == nil {
		return time.Now()
	}
	return d.Now()
}

func (d *Dispatcher) wakeChan() chan struct{} {
	d.wakeOnce.Do(func() { d.wake = make(chan struct{}, 1) })
	return d.wake
}

// ErrNotCancellable is returned by Cancel for jobs that already finished.
var ErrNotCancellable = errors.New("the job has already finished")

// Submit queues a job and wakes the dispatcher. ID, State and QueuedAt are
// set here. The caller has checked permissions.
func (d *Dispatcher) Submit(ctx context.Context, j store.Job) (store.Job, error) {
	j.QueuedAt = d.now()
	id, err := jobs.NewID(j.QueuedAt)
	if err != nil {
		return store.Job{}, err
	}
	j.ID, j.State = id, jobs.StateQueued
	if err := d.Store.CreateJob(ctx, j); err != nil {
		return store.Job{}, err
	}
	d.Wake()
	return j, nil
}

// Wake makes the dispatcher look for work now. It never blocks.
func (d *Dispatcher) Wake() {
	select {
	case d.wakeChan() <- struct{}{}:
	default: // a wake-up is already pending
	}
}

// Cancel cancels a job. A queued job is marked cancelled; a running job's
// worker gets SIGTERM, restarts the stack and reports "cancelled" itself.
func (d *Dispatcher) Cancel(ctx context.Context, id string) error {
	j, err := d.Store.JobByID(ctx, id)
	if err != nil {
		return err
	}
	switch j.State {
	case jobs.StateQueued:
		err := d.Store.FinishJob(ctx, id, jobs.StateCancelled, "", "cancelled before it started", store.JobResult{}, d.now())
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotCancellable // started or finished meanwhile
		}
		return err
	case jobs.StateRunning:
		// SIGTERM only, never SIGKILL: the worker must get the chance to
		// restart the stack it stopped.
		name, _, err := d.workerContainer(ctx, id)
		if err != nil {
			return err
		}
		return d.Docker.SignalContainer(ctx, name, "SIGTERM")
	default:
		return ErrNotCancellable
	}
}

// Run processes jobs until ctx is cancelled.
func (d *Dispatcher) Run(ctx context.Context) {
	interval := d.PollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	d.Reconcile(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var lastCleanup time.Time
	for {
		d.Step(ctx)
		if now := d.now(); now.Sub(lastCleanup) >= jobDirCleanupInterval {
			d.CleanupJobDirs(ctx)
			lastCleanup = now
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-d.wakeChan():
		}
	}
}

// Step checks running jobs and starts queued ones. Run calls it in a loop;
// tests call it directly.
func (d *Dispatcher) Step(ctx context.Context) {
	running, err := d.Store.JobsInState(ctx, jobs.StateRunning)
	if err != nil {
		d.Logger.Error("listing running jobs", "error", err)
		return
	}
	for _, j := range running {
		d.check(ctx, j)
	}
	d.grantDowntimes(ctx)
	maxRunning := max(d.MaxRunning, 1)
	for ctx.Err() == nil {
		j, ok, err := d.Store.ClaimNextJob(ctx, maxRunning, d.now())
		if err != nil {
			d.Logger.Error("claiming job", "error", err)
			return
		}
		if !ok {
			return
		}
		d.start(ctx, j)
	}
}

// grantDowntimes gives waiting jobs their downtime slot (issue #36), in
// queue order (job ids sort by creation), while fewer than MaxDowntimes
// running jobs hold one. A slot is held until its job ends. The state is
// only in the job directories (jobs.DowntimeState), so it survives a
// restart of the manager.
func (d *Dispatcher) grantDowntimes(ctx context.Context) {
	running, err := d.Store.JobsInState(ctx, jobs.StateRunning)
	if err != nil {
		d.Logger.Error("listing running jobs", "error", err)
		return
	}
	slices.SortFunc(running, func(a, b store.Job) int { return strings.Compare(a.ID, b.ID) })
	held := 0
	var waiting []store.Job
	for _, j := range running {
		switch requested, granted := jobs.DowntimeState(d.jobDir(j.ID)); {
		case granted:
			held++
		case requested:
			waiting = append(waiting, j)
		}
	}
	for _, j := range waiting {
		if held >= max(d.MaxDowntimes, 1) {
			return
		}
		if err := jobs.GrantDowntime(d.jobDir(j.ID)); err != nil {
			d.Logger.Error("granting a downtime slot", "job_id", j.ID, "error", err)
			continue
		}
		held++
		d.Logger.Info("downtime slot granted", "job_id", j.ID, "stack", j.StackName, "type", j.Type)
	}
}

// check looks at a running job: a final status.json finishes it; a worker
// container that is gone or stopped without a final status fails it.
//
// The job is finished only once the container has stopped, and the
// container is removed before the result is recorded: if the manager
// stops in between (e.g. it is part of the stack being backed up), the job
// is still "running" and the next check finishes it. The other order could
// leave a container behind for a job that is never checked again.
func (d *Dispatcher) check(ctx context.Context, j store.Job) {
	name, cs, err := d.workerContainer(ctx, j.ID)
	if err != nil {
		d.Logger.Warn("inspecting worker container", "job_id", j.ID, "error", err)
		return // Docker unreachable: try again later
	}
	if cs.Running() {
		// Even with a final status: the worker writes it right before it
		// exits, and a running container cannot be removed. The next round
		// finishes the job.
		return
	}
	// The worker may have written its final status right before exiting.
	st, ok, readErr := d.finalStatus(j)
	d.removeContainer(ctx, name)
	if ok {
		d.finishWithStatus(ctx, j, st)
		return
	}
	msg := "the worker container disappeared without reporting a result"
	if cs.Exists {
		msg = fmt.Sprintf("the worker container stopped (exit code %d) without reporting a result", cs.ExitCode)
	}
	if readErr != nil {
		msg += fmt.Sprintf(" (%v)", readErr)
	}
	d.Logger.Error("job lost", "job_id", j.ID, "stack", j.StackName, "reason", msg)
	d.finish(ctx, j, jobs.StateFailed, "", msg, store.JobResult{})
}

// workerContainer inspects the worker container of job id and returns
// its name (ContainerName) with its state.
func (d *Dispatcher) workerContainer(ctx context.Context, id string) (string, docker.ContainerState, error) {
	name := ContainerName(id)
	cs, err := d.Docker.InspectContainer(ctx, name)
	return name, cs, err
}

// finalStatus returns the worker's final status, if it wrote one. err is
// set if a status file exists but cannot be read.
func (d *Dispatcher) finalStatus(j store.Job) (st jobs.Status, ok bool, err error) {
	st, err = jobs.ReadStatus(d.jobDir(j.ID))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return st, false, nil
	case err != nil:
		d.Logger.Warn("reading job status", "job_id", j.ID, "error", err)
		return st, false, err
	}
	return st, st.ID == j.ID && st.State.Final(), nil
}

func (d *Dispatcher) finishWithStatus(ctx context.Context, j store.Job, st jobs.Status) {
	d.finish(ctx, j, st.State, st.Snapshot, st.Error, resultOf(st))
}

// resultOf returns the job result a worker reported in its final status.
func resultOf(st jobs.Status) store.JobResult {
	return store.JobResult{
		Code:            string(st.Code),
		PreStopSnapshot: st.PreStopSnapshot, SafetySnapshot: st.SafetySnapshot,
		RolledBack: st.RolledBack, Unchanged: st.Unchanged, ImagesChanged: st.ImagesChanged,
		ReplacedImages: st.ReplacedImages, Unpinned: st.Unpinned,
		RemovedContainers: st.RemovedContainers, RemovedImages: st.RemovedImages, FreedBytes: st.FreedBytes,
		ServicesDown: st.ServicesDown, StackStoppedAt: st.StackStoppedAt, StackStartedAt: st.StackStartedAt,
	}
}

// finish records the final state and refreshes the snapshot cache if the
// job created snapshots.
func (d *Dispatcher) finish(ctx context.Context, j store.Job, state jobs.State, snapshot, errMsg string, res store.JobResult) {
	if err := d.Store.FinishJob(ctx, j.ID, state, snapshot, errMsg, res, d.now()); err != nil {
		d.Logger.Error("recording job result", "job_id", j.ID, "error", err)
		return
	}
	d.Logger.Info("job finished", "job_id", j.ID, "stack", j.StackName, "type", j.Type, "state", state, "error", errMsg)
	if err := d.Store.AddAudit(ctx, store.AuditEntry{At: d.now(), Action: "job.finish", StackID: j.StackID,
		Detail: fmt.Sprintf("job %s (%s): %s", j.ID, j.Type, state)}); err != nil {
		d.Logger.Error("writing audit log", "error", err)
	}
	if j.Options.Import {
		d.markImported(ctx, j)
	}
	// Backups and restores (safety snapshot) add snapshots, even failed ones.
	if d.Snapshots != nil && (snapshot != "" || res.PreStopSnapshot != "" || res.SafetySnapshot != "") {
		rctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if _, err := d.Snapshots.Refresh(rctx, j.StackID); err != nil {
			d.Logger.Warn("refreshing snapshots after job", "job_id", j.ID, "error", err)
		}
	}
}

// markImported records that an imported stack's directory exists after its
// first restore (it may also exist after a failed start). Discovery decides,
// as at startup.
func (d *Dispatcher) markImported(ctx context.Context, j store.Job) {
	if d.Template.StacksRoot == "" {
		return
	}
	if _, err := stacks.Lookup(d.Template.StacksRoot, j.StackName); err != nil {
		return
	}
	if err := d.Store.SetStackPresent(ctx, j.StackID, true); err != nil {
		d.Logger.Error("marking imported stack present", "stack", j.StackName, "error", err)
		return
	}
	d.Logger.Info("imported stack is on disk now", "stack", j.StackName)
}

func (d *Dispatcher) removeContainer(ctx context.Context, name string) {
	if err := d.Docker.RemoveContainer(ctx, name); err != nil {
		d.Logger.Warn("removing worker container", "container", name, "error", err)
	}
}
