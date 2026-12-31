package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/jobs"
	"github.com/bit-engineering/stackbelay/internal/restic"
	"github.com/bit-engineering/stackbelay/internal/rollback"
	"github.com/bit-engineering/stackbelay/internal/snapshot"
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

// methodPlan is the dispatcher's configuration-level evaluation of a
// stack's rollback-method list (issue #76): the chain of entries available
// by configuration (what the worker walks) and the entries unavailable by
// configuration (what the worker skips, info-logged with their reason).
type methodPlan struct {
	chain []rollback.Method
	drops []rollback.Drop
}

// reflinkOK reports whether the stack's filesystem supports reflink
// copies (issue #78): the injected check, or the magic-number probe.
// Stacks that cannot be looked up count as unsupported (grayed).
func (d *Dispatcher) reflinkOK(stackName string) bool {
	f := d.ReflinkOK
	if f == nil {
		f = snapshot.ReflinkSupportedFS
	}
	st, err := stacks.Lookup(d.Template.StacksRoot, stackName)
	if err != nil {
		return false
	}
	return f(st.Dir)
}

// selectMethods evaluates the stack's rollback-method list for a change
// job (issue #76): the entries available by configuration, in canonical
// order — see store.Stack.SelectMethods. The worker walks the chain at
// job start and re-checks availability itself (repository reachability
// for restic); "no repository configured" drops restic here,
// "unreachable" drops it there — the same case. An empty chain fails the
// job at start, naming the dropped entries with their reasons.
func (d *Dispatcher) selectMethods(ctx context.Context, j store.Job, hasRepo bool) (methodPlan, error) {
	st, err := d.Store.StackByID(ctx, j.StackID)
	if err != nil {
		return methodPlan{}, fmt.Errorf("loading stack: %w", err)
	}
	sel := rollback.Select(rollback.FromStrings(st.Methods()), hasRepo, d.AllowNoBackup, d.reflinkOK(j.StackName))
	plan := methodPlan{chain: sel.Chain, drops: sel.Dropped}
	if len(plan.chain) == 0 {
		reasons := make([]string, 0, len(plan.drops))
		for _, drop := range plan.drops {
			reasons = append(reasons, string(drop.Method)+": "+drop.Reason)
		}
		err := store.ErrNoRollbackMethod
		if len(reasons) > 0 {
			err = fmt.Errorf("%w: %s", err, strings.Join(reasons, "; "))
		}
		return methodPlan{}, err
	}
	return plan, nil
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

// specOptions copies the option fields a store job and a spec share into
// the spec. The compose SHA fields stay with the caller: start sets them
// only for compose-apply jobs (Spec.Validate rejects them on other types).
// JobOptions.ComposeFile has no spec counterpart — the editor sets it but
// nothing reads it.
func specOptions(spec *jobs.Spec, o store.JobOptions) {
	spec.SnapshotID = o.SnapshotID
	spec.NoStart = o.NoStart
	spec.PinImages = o.PinImages
	spec.TagFallback = o.TagFallback
	spec.Import = o.Import
	spec.LimitDownloadKiB = o.LimitDownloadKiB
}

// optionsFromSpec is the inverse of specOptions plus the compose SHA
// fields: the options a job reconciled from its job directory rebuilds.
// For specs of other types than compose-apply the SHA fields are empty
// (Spec.Validate guarantees that).
func optionsFromSpec(spec jobs.Spec) store.JobOptions {
	return store.JobOptions{
		SnapshotID: spec.SnapshotID, NoStart: spec.NoStart, PinImages: spec.PinImages,
		TagFallback: spec.TagFallback, Import: spec.Import, LimitDownloadKiB: spec.LimitDownloadKiB,
		ComposeSHA256: spec.ComposeSHA256, ComposeBaseSHA256: spec.ComposeBaseSHA256,
		EnvSHA256: spec.EnvSHA256, EnvBaseSHA256: spec.EnvBaseSHA256,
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

func (d *Dispatcher) jobDir(id string) string { return filepath.Join(d.JobsDir, id) }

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

// start writes the job spec and starts the worker container. Failures
// finish the job as failed.
func (d *Dispatcher) start(ctx context.Context, j store.Job) {
	log := d.Logger.With("job_id", j.ID, "stack", j.StackName, "type", j.Type)
	fail := func(msg string, err error) {
		log.Error(msg, "error", err)
		d.finish(ctx, j, jobs.StateFailed, "", fmt.Sprintf("%s: %v", msg, err), store.JobResult{})
	}
	if !jobs.ValidJobID(j.ID) {
		fail("starting job", fmt.Errorf("invalid job id %q", j.ID))
		return
	}
	// Every job needs the repository, except stop/start/restart (they get
	// no credentials at all) and change jobs whose method chain (issue #76)
	// can run without one. The chain is selected below from the stack's
	// rollback-method list; the worker re-checks availability at job start.
	changes := j.Type == jobs.TypeUpdate || j.Type == jobs.TypeComposeApply
	var resticRepo restic.Repo
	hasRepo := false
	if !j.Type.Control() && !j.Type.Host() {
		repo, err := d.Store.RepositoryForStack(ctx, j.StackID)
		switch {
		case err == nil:
			resticRepo = repo.Restic()
			hasRepo = true
		case errors.Is(err, store.ErrNotFound) && !changes:
			fail("starting job", errors.New("the stack has no repository"))
			return
		case errors.Is(err, store.ErrNotFound):
			// Change job without repository: the method list decides
			// (issue #76).
		default:
			fail("loading repository", err)
			return
		}
	}
	var methods []rollback.Method
	var methodDrops []rollback.Drop
	if changes {
		plan, err := d.selectMethods(ctx, j, hasRepo)
		if err != nil {
			fail("starting job", err)
			return
		}
		methods, methodDrops = plan.chain, plan.drops
	}
	dir := d.jobDir(j.ID)
	if err := os.Mkdir(dir, 0o700); err != nil {
		fail("creating job directory", err)
		return
	}
	spec := jobs.Spec{
		ID: j.ID, Type: j.Type, Stack: j.StackName,
		Trigger: j.Trigger, Requester: j.Requester, Methods: rollback.ToStrings(methods), MethodDrops: methodDrops,
	}
	specOptions(&spec, j.Options)
	if j.Type == jobs.TypeComposeApply {
		spec.ComposeSHA256, spec.ComposeBaseSHA256 = j.Options.ComposeSHA256, j.Options.ComposeBaseSHA256
		spec.EnvSHA256, spec.EnvBaseSHA256 = j.Options.EnvSHA256, j.Options.EnvBaseSHA256
		for _, f := range []struct {
			name     string // the file's name in job_files
			file     string // its name in the job directory
			checksum string
			what     string
		}{
			{store.JobFileCompose, jobs.ComposeNewFile, spec.ComposeSHA256, "compose file"},
			{store.JobFileEnv, jobs.EnvNewFile, spec.EnvSHA256, ".env"},
		} {
			if f.checksum == "" {
				continue // the editor left this file unchanged
			}
			content, err := d.Store.JobFileContent(ctx, j.ID, f.name)
			if err != nil {
				fail("loading the new "+f.what, err)
				return
			}
			if err := os.WriteFile(filepath.Join(dir, f.file), content, 0o600); err != nil {
				fail("writing the new "+f.what, err)
				return
			}
		}
	}
	if j.Type == jobs.TypeCleanup {
		if err := d.cleanupSpec(ctx, &spec, log); err != nil {
			fail("preparing cleanup", err)
			return
		}
	}
	// Restoring the manager's own stack (also as a change job's
	// rollback): keep the job files. Change jobs only need the carry-over
	// when their chain can take a snapshot (restic, reflink or tar) — a
	// rollback would else overwrite the job files; continue-without never
	// rolls back.
	snapshotMethod := slices.Contains(methods, rollback.MethodRestic) ||
		slices.Contains(methods, rollback.MethodReflink) || slices.Contains(methods, rollback.MethodTar)
	if (j.Type == jobs.TypeRestore && !j.Options.Import) || (changes && snapshotMethod) {
		spec.CarryOverJobs = d.Template.JobsDirInStack(j.StackName)
	}
	if err := jobs.WriteSpec(dir, spec); err != nil {
		fail("writing job spec", err)
		return
	}
	cs, err := d.Template.Spec(j.ID, resticRepo)
	if err != nil {
		fail("building worker container", err)
		return
	}
	if _, err := d.Docker.RunContainer(ctx, cs); err != nil {
		fail("starting worker container", err)
		return
	}
	// docker run takes one --network; connect the further networks of the
	// manager (issue #72). A worker that cannot reach its repository would
	// fail the job anyway, so a connect failure ends the job here.
	for _, network := range cs.Networks[min(1, len(cs.Networks)):] {
		if err := d.Docker.NetworkConnect(ctx, network, cs.Name); err != nil {
			d.removeContainer(ctx, cs.Name)
			fail("joining worker network "+network, err)
			return
		}
	}
	log.Info("worker started", "container", cs.Name)
}

// cleanupSpec sets the rules of a host cleanup: the minimum age and the
// images updates and compose applies replaced within it, which the
// cleanup keeps (Docker records no "dangling since" time).
func (d *Dispatcher) cleanupSpec(ctx context.Context, spec *jobs.Spec, log *slog.Logger) error {
	spec.ImageMinAgeHours = int(d.CleanupImageMinAge / time.Hour)
	replaced, err := d.Store.ReplacedImagesSince(ctx, d.now().Add(-d.CleanupImageMinAge))
	if err != nil {
		return err
	}
	for _, id := range replaced {
		if !docker.ValidImageID(id) {
			continue
		}
		if len(spec.KeepImages) == jobs.MaxKeepImages {
			// More than a spec can carry: the rest is protected only by
			// its pull/tag time.
			log.Warn("too many recently replaced images to keep by id", "kept", jobs.MaxKeepImages, "total", len(replaced))
			break
		}
		spec.KeepImages = append(spec.KeepImages, id)
	}
	return nil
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
