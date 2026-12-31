package dispatch

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/jobs"
	"github.com/bit-engineering/stackbelay/internal/secrets"
	"github.com/bit-engineering/stackbelay/internal/snapshot"
	"github.com/bit-engineering/stackbelay/internal/store"
)

// fakeDocker plays the worker containers.
type fakeDocker struct {
	mu         sync.Mutex
	started    []docker.ContainerSpec
	containers map[string]docker.ContainerState
	removed    []string
	signals    []string
	connected  []string
	runErr     error
	connectErr error
}

func (f *fakeDocker) RunContainer(_ context.Context, spec docker.ContainerSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.runErr != nil {
		return "", f.runErr
	}
	f.started = append(f.started, spec)
	f.containers[spec.Name] = docker.ContainerState{Exists: true, Status: "running"}
	return "cid-" + spec.Name, nil
}

func (f *fakeDocker) InspectContainer(_ context.Context, name string) (docker.ContainerState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.containers[name], nil
}

func (f *fakeDocker) RemoveContainer(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.containers, name)
	f.removed = append(f.removed, name)
	return nil
}

func (f *fakeDocker) SignalContainer(_ context.Context, name, signal string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signals = append(f.signals, name+" "+signal)
	return nil
}

func (f *fakeDocker) NetworkConnect(_ context.Context, network, container string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.connectErr != nil {
		return f.connectErr
	}
	f.connected = append(f.connected, network+" "+container)
	return nil
}

func (f *fakeDocker) set(name string, st docker.ContainerState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !st.Exists {
		delete(f.containers, name)
		return
	}
	f.containers[name] = st
}

type fakeRefresher struct {
	mu     sync.Mutex
	stacks []int64
}

func (f *fakeRefresher) Refresh(_ context.Context, stackID int64) ([]store.CachedSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stacks = append(f.stacks, stackID)
	return nil, nil
}

type env struct {
	t       *testing.T
	st      *store.Store
	d       *Dispatcher
	docker  *fakeDocker
	refresh *fakeRefresher
	web, db int64
	jobsDir string
	clock   time.Time
	clockMu sync.Mutex
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	box, _ := secrets.New([]byte("0123456789abcdef0123456789abcdef"))
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "db"), box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SyncStacks(ctx, []string{"web", "db", "norepo"}); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, st: st, docker: &fakeDocker{containers: map[string]docker.ContainerState{}},
		refresh: &fakeRefresher{}, jobsDir: t.TempDir(), clock: time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)}
	for _, name := range []string{"web", "db"} {
		s, _ := st.StackByName(ctx, name)
		giveRepo(t, st, s.ID, "rest:https://backup.example/"+name, "repo-pw-"+name,
			map[string]string{"RESTIC_REST_USERNAME": "u", "RESTIC_REST_PASSWORD": "rest-pw-" + name})
		if name == "web" {
			e.web = s.ID
		} else {
			e.db = s.ID
		}
	}
	e.d = e.newDispatcher()
	return e
}

func (e *env) now() time.Time {
	e.clockMu.Lock()
	defer e.clockMu.Unlock()
	e.clock = e.clock.Add(time.Second) // every call moves on, so ids differ
	return e.clock
}

// newDispatcher returns a dispatcher on the same store and Docker, like a
// restarted manager.
func (e *env) newDispatcher() *Dispatcher {
	return &Dispatcher{
		Store: e.st, Docker: e.docker, JobsDir: e.jobsDir, Snapshots: e.refresh, MaxRunning: 2, Now: e.now,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		AllowNoBackup: true, // issue #77: test instances allow the no-repo flow; the gate test opts out
		// issue #78: no reflink support unless a test opts in (host-fs independent).
		ReflinkOK: func(string) bool { return false },
		Template: Template{Image: "stackbelay:test", StacksRoot: "/home/docker", Socket: "/var/run/docker.sock",
			Hostname: "host-a", Jobs: docker.Mount{Type: "bind", Source: "/srv/stackbelay/data/jobs"}},
	}
}

func (e *env) submit(stackName string, typ jobs.Type, opts store.JobOptions) store.Job {
	e.t.Helper()
	s, err := e.st.StackByName(context.Background(), stackName)
	if err != nil {
		e.t.Fatal(err)
	}
	j, err := e.d.Submit(context.Background(), store.Job{StackID: s.ID, Type: typ, Trigger: store.TriggerManual, Options: opts})
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

func (e *env) job(id string) store.Job {
	e.t.Helper()
	j, err := e.st.JobByID(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

// workerDone simulates a worker that wrote its final status and exited.
func (e *env) workerDone(id string, st jobs.Status) {
	e.t.Helper()
	st.ID = id
	if err := jobs.WriteStatus(filepath.Join(e.jobsDir, id), st); err != nil {
		e.t.Fatal(err)
	}
	e.docker.set(ContainerName(id), docker.ContainerState{Exists: true, Status: "exited"})
}

func TestDispatchLifecycle(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	b1 := e.submit("web", jobs.TypeBackup, store.JobOptions{})
	r1 := e.submit("web", jobs.TypeRestore, store.JobOptions{SnapshotID: "aaaaaaaa11111111"})
	b2 := e.submit("db", jobs.TypeBackup, store.JobOptions{})
	e.d.Step(ctx)

	// web's backup and db's backup run; web's restore waits for the stack.
	if got := e.job(b1.ID).State; got != jobs.StateRunning {
		t.Fatalf("b1: %s", got)
	}
	if got := e.job(r1.ID).State; got != jobs.StateQueued {
		t.Fatalf("r1 must wait for the per-stack lock: %s", got)
	}
	if got := e.job(b2.ID).State; got != jobs.StateRunning {
		t.Fatalf("b2: %s", got)
	}
	if len(e.docker.started) != 2 {
		t.Fatalf("started %d containers", len(e.docker.started))
	}

	// The worker container follows the template; credentials only as env.
	cs := e.docker.started[0]
	if cs.Name != ContainerName(b1.ID) || cs.Image != "stackbelay:test" || cs.Labels[LabelJob] != b1.ID ||
		cs.Env["RESTIC_REPOSITORY"] != "rest:https://backup.example/web" || cs.Env["RESTIC_PASSWORD"] != "repo-pw-web" ||
		cs.Env["RESTIC_REST_PASSWORD"] != "rest-pw-web" || cs.Env["STACKS_ROOT"] != "/home/docker" ||
		cs.Env["STACKBELAY_HOSTNAME"] != "host-a" || strings.Join(cs.Cmd, " ") != "/app/worker run /job" {
		t.Fatalf("container spec: %+v", cs)
	}
	if cs.Mounts[2] != (docker.Mount{Type: "bind", Source: "/srv/stackbelay/data/jobs/" + b1.ID, Target: "/job"}) {
		t.Fatalf("job mount: %+v", cs.Mounts[2])
	}
	spec, err := jobs.ReadSpec(filepath.Join(e.jobsDir, b1.ID))
	if err != nil || spec.Stack != "web" || spec.Type != jobs.TypeBackup {
		t.Fatalf("spec.json: %+v %v", spec, err)
	}
	raw, _ := os.ReadFile(filepath.Join(e.jobsDir, b1.ID, jobs.SpecFile))
	if strings.Contains(string(raw), "repo-pw") || strings.Contains(string(raw), "rest-pw") {
		t.Fatal("spec.json contains credentials")
	}

	// Still running: nothing changes.
	e.d.Step(ctx)
	if got := e.job(b1.ID).State; got != jobs.StateRunning {
		t.Fatalf("b1 while running: %s", got)
	}

	// Final status written, but the container has not exited yet: wait,
	// so the container can be removed when the job is finished.
	if err := jobs.WriteStatus(filepath.Join(e.jobsDir, b1.ID), jobs.Status{ID: b1.ID, State: jobs.StateSucceeded}); err != nil {
		t.Fatal(err)
	}
	e.d.Step(ctx)
	if got := e.job(b1.ID).State; got != jobs.StateRunning || len(e.docker.removed) != 0 {
		t.Fatalf("b1 with final status but running container: %s, removed %v", got, e.docker.removed)
	}

	// The backup worker finishes: result recorded, container removed,
	// snapshots refreshed, and the restore on web starts.
	e.workerDone(b1.ID, jobs.Status{State: jobs.StateSucceeded, Snapshot: "bbbbbbbb22222222", PreStopSnapshot: "cccccccc33333333"})
	e.d.Step(ctx)
	j := e.job(b1.ID)
	if j.State != jobs.StateSucceeded || j.Snapshot != "bbbbbbbb22222222" || j.Result.PreStopSnapshot != "cccccccc33333333" || j.FinishedAt.IsZero() {
		t.Fatalf("b1 after finish: %+v", j)
	}
	if len(e.docker.removed) != 1 || e.docker.removed[0] != ContainerName(b1.ID) {
		t.Fatalf("removed: %v", e.docker.removed)
	}
	if len(e.refresh.stacks) != 1 || e.refresh.stacks[0] != e.web {
		t.Fatalf("refreshed: %v", e.refresh.stacks)
	}
	if got := e.job(r1.ID).State; got != jobs.StateRunning {
		t.Fatalf("r1 after the lock was released: %s", got)
	}

	// The db worker crashes without a final status.
	e.docker.set(ContainerName(b2.ID), docker.ContainerState{Exists: true, Status: "exited", ExitCode: 137})
	e.d.Step(ctx)
	if j := e.job(b2.ID); j.State != jobs.StateFailed || !strings.Contains(j.Error, "exit code 137") {
		t.Fatalf("crashed worker: %+v", j)
	}

	// The restore worker's container vanishes.
	e.docker.set(ContainerName(r1.ID), docker.ContainerState{})
	e.d.Step(ctx)
	if j := e.job(r1.ID); j.State != jobs.StateFailed || !strings.Contains(j.Error, "disappeared") {
		t.Fatalf("vanished worker: %+v", j)
	}

	actions := 0
	entries, _ := e.st.ListAudit(ctx, 100)
	for _, a := range entries {
		if a.Action == "job.finish" {
			actions++
		}
	}
	if actions != 3 {
		t.Fatalf("job.finish audit entries: %d", actions)
	}
}

func TestDispatchStartFailures(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	j := e.submit("norepo", jobs.TypeBackup, store.JobOptions{})
	e.d.Step(ctx)
	if got := e.job(j.ID); got.State != jobs.StateFailed || !strings.Contains(got.Error, "no repository") {
		t.Fatalf("no repository: %+v", got)
	}

	e.docker.runErr = errors.New("image not found")
	j = e.submit("web", jobs.TypeBackup, store.JobOptions{})
	e.d.Step(ctx)
	if got := e.job(j.ID); got.State != jobs.StateFailed || !strings.Contains(got.Error, "image not found") {
		t.Fatalf("docker run failure: %+v", got)
	}
	// The lock is free again: the next job starts.
	e.docker.runErr = nil
	j = e.submit("web", jobs.TypeBackup, store.JobOptions{})
	e.d.Step(ctx)
	if got := e.job(j.ID).State; got != jobs.StateRunning {
		t.Fatalf("next job: %s", got)
	}
}

func TestDispatchSurvivesManagerRestart(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	j := e.submit("web", jobs.TypeBackup, store.JobOptions{})
	e.d.Step(ctx)

	// Self-backup: the manager is stopped while the worker runs, then a
	// new manager process continues with the same database and files.
	restarted := e.newDispatcher()
	restarted.Step(ctx)
	if got := e.job(j.ID).State; got != jobs.StateRunning {
		t.Fatalf("after restart, still running: %s", got)
	}
	e.workerDone(j.ID, jobs.Status{State: jobs.StateSucceeded, Snapshot: "bbbbbbbb22222222"})
	restarted.Step(ctx)
	if got := e.job(j.ID); got.State != jobs.StateSucceeded || got.Snapshot != "bbbbbbbb22222222" {
		t.Fatalf("after restart, finished: %+v", got)
	}
	if len(e.docker.started) != 1 {
		t.Fatal("the job was started twice")
	}
}

// A manager that stopped after removing the container but before recording
// the result finishes the job on the next check.
func TestFinishAfterContainerAlreadyRemoved(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	j := e.submit("web", jobs.TypeBackup, store.JobOptions{})
	e.d.Step(ctx)
	e.workerDone(j.ID, jobs.Status{State: jobs.StateSucceeded, Snapshot: "bbbbbbbb22222222"})
	e.docker.set(ContainerName(j.ID), docker.ContainerState{}) // already removed
	e.newDispatcher().Step(ctx)
	if got := e.job(j.ID); got.State != jobs.StateSucceeded || got.Snapshot != "bbbbbbbb22222222" {
		t.Fatalf("job: %+v", got)
	}
}

func TestCancel(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	running := e.submit("web", jobs.TypeBackup, store.JobOptions{})
	e.d.Step(ctx)
	queued := e.submit("web", jobs.TypeRestore, store.JobOptions{SnapshotID: "aaaaaaaa11111111"})

	if err := e.d.Cancel(ctx, queued.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.job(queued.ID).State; got != jobs.StateCancelled {
		t.Fatalf("queued cancel: %s", got)
	}
	if err := e.d.Cancel(ctx, running.ID); err != nil {
		t.Fatal(err)
	}
	if len(e.docker.signals) != 1 || e.docker.signals[0] != ContainerName(running.ID)+" SIGTERM" {
		t.Fatalf("signals: %v", e.docker.signals)
	}
	// The worker reports "cancelled" itself.
	e.workerDone(running.ID, jobs.Status{State: jobs.StateCancelled, Error: "context canceled"})
	e.d.Step(ctx)
	if got := e.job(running.ID).State; got != jobs.StateCancelled {
		t.Fatalf("running cancel: %s", got)
	}
	if err := e.d.Cancel(ctx, running.ID); !errors.Is(err, ErrNotCancellable) {
		t.Fatalf("cancel finished job: %v", err)
	}
	if err := e.d.Cancel(ctx, "01AAAAAAAAAAAAAAAAAAAAAAAA"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cancel unknown job: %v", err)
	}
}

func TestRunWakesOnSubmit(t *testing.T) {
	e := newEnv(t)
	e.d.PollInterval = time.Hour // only a wake-up can start the job quickly
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.d.Run(ctx); close(done) }()
	j := e.submit("web", jobs.TypeBackup, store.JobOptions{})
	deadline := time.Now().Add(5 * time.Second)
	for e.job(j.ID).State != jobs.StateRunning {
		if time.Now().After(deadline) {
			t.Fatal("job not started after Submit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

// writeJobDir writes job files as the dispatcher and a worker would.
func (e *env) writeJobDir(spec jobs.Spec, status *jobs.Status) {
	e.t.Helper()
	dir := filepath.Join(e.jobsDir, spec.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := jobs.WriteSpec(dir, spec); err != nil {
		e.t.Fatal(err)
	}
	if status != nil {
		status.ID = spec.ID
		if err := jobs.WriteStatus(dir, *status); err != nil {
			e.t.Fatal(err)
		}
	}
}

// After the manager restored its own stack, the database comes from the
// snapshot, but the job files were carried over and are newer.
func TestReconcileAfterSelfRestore(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.st.CreateUser(ctx, store.User{Username: "alice", PasswordHash: "h"}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC)
	newID := func(i int) string {
		id, err := jobs.NewID(t0.Add(time.Duration(i) * time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	// The self-backup was running when its snapshot was taken ...
	backup := e.submit("web", jobs.TypeBackup, store.JobOptions{})
	e.d.Step(ctx)
	e.docker.set(ContainerName(backup.ID), docker.ContainerState{}) // long gone
	// ... and actually succeeded (its files were carried over).
	e.workerDone(backup.ID, jobs.Status{State: jobs.StateSucceeded, Snapshot: "bbbbbbbb22222222"})

	// The restore itself: unknown to the restored database, still running.
	restoreID := newID(1)
	started := t0.Add(90 * time.Second)
	e.writeJobDir(jobs.Spec{ID: restoreID, Type: jobs.TypeRestore, Stack: "web", SnapshotID: "bbbbbbbb22222222",
		CarryOverJobs: "data/jobs", Trigger: "manual", Requester: "alice"},
		&jobs.Status{State: jobs.StateRunning, StartedAt: &started})
	e.docker.set(ContainerName(restoreID), docker.ContainerState{Exists: true, Status: "running"})
	// A job whose worker never started, a job of a vanished stack, junk.
	neverID := newID(2)
	e.writeJobDir(jobs.Spec{ID: neverID, Type: jobs.TypeBackup, Stack: "db"}, nil)
	e.writeJobDir(jobs.Spec{ID: newID(3), Type: jobs.TypeBackup, Stack: "gone"}, &jobs.Status{State: jobs.StateSucceeded})
	if err := os.Mkdir(filepath.Join(e.jobsDir, "not-a-job"), 0o700); err != nil {
		t.Fatal(err)
	}

	restarted := e.newDispatcher()
	restarted.Reconcile(ctx)

	if j := e.job(backup.ID); j.State != jobs.StateSucceeded || j.Snapshot != "bbbbbbbb22222222" {
		t.Fatalf("self-backup: %+v", j)
	}
	r := e.job(restoreID)
	if r.State != jobs.StateRunning || r.Type != jobs.TypeRestore || r.Requester != "alice" || r.StackName != "web" ||
		r.Options.SnapshotID != "bbbbbbbb22222222" || !r.QueuedAt.Equal(t0.Add(time.Minute)) || !r.StartedAt.Equal(started) {
		t.Fatalf("imported restore: %+v", r)
	}
	if j := e.job(neverID); j.State != jobs.StateFailed || !strings.Contains(j.Error, "without a result") {
		t.Fatalf("job without status: %+v", j)
	}
	if all, _ := e.st.ListJobs(ctx, 0, 100); len(all) != 3 {
		t.Fatalf("jobs: %d, want 3 (the unknown stack is skipped)", len(all))
	}

	// The imported restore is followed like any running job.
	restarted.Step(ctx)
	if got := e.job(restoreID).State; got != jobs.StateRunning {
		t.Fatalf("restore while its worker runs: %s", got)
	}
	e.workerDone(restoreID, jobs.Status{State: jobs.StateSucceeded, Snapshot: "bbbbbbbb22222222", StartedAt: &started})
	restarted.Step(ctx)
	if got := e.job(restoreID).State; got != jobs.StateSucceeded {
		t.Fatalf("restore after its worker finished: %s", got)
	}

	// Reconciling again changes nothing.
	restarted.Reconcile(ctx)
	if all, _ := e.st.ListJobs(ctx, 0, 100); len(all) != 3 {
		t.Fatalf("second reconcile: %d jobs", len(all))
	}
}

func TestRestoreOfManagerStackCarriesJobsOver(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.d.Template.Jobs = docker.Mount{Type: "bind", Source: "/home/docker/web/data/jobs"} // the manager lives in "web"
	own := e.submit("web", jobs.TypeRestore, store.JobOptions{SnapshotID: "aaaaaaaa11111111"})
	other := e.submit("db", jobs.TypeRestore, store.JobOptions{SnapshotID: "aaaaaaaa11111111"})
	e.d.Step(ctx)
	for id, want := range map[string]string{own.ID: "data/jobs", other.ID: ""} {
		spec, err := jobs.ReadSpec(filepath.Join(e.jobsDir, id))
		if err != nil {
			t.Fatal(err)
		}
		if spec.CarryOverJobs != want || spec.Trigger != store.TriggerManual {
			t.Errorf("spec of %s: carry-over %q, trigger %q", spec.Stack, spec.CarryOverJobs, spec.Trigger)
		}
	}
}

// The restarted manager may find a job that already finished: imported as
// final, and its exited container is removed. One whose container still
// runs is imported as running and finished by the regular check.
func TestReconcileImportRemovesExitedContainer(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	done, _ := jobs.NewID(time.Date(2026, 11, 14, 9, 0, 0, 0, time.UTC))
	busy, _ := jobs.NewID(time.Date(2026, 11, 14, 9, 1, 0, 0, time.UTC))
	e.writeJobDir(jobs.Spec{ID: done, Type: jobs.TypeBackup, Stack: "web"}, &jobs.Status{State: jobs.StateSucceeded, Snapshot: "aaaaaaaa11111111"})
	e.docker.set(ContainerName(done), docker.ContainerState{Exists: true, Status: "exited"})
	e.writeJobDir(jobs.Spec{ID: busy, Type: jobs.TypeBackup, Stack: "db"}, &jobs.Status{State: jobs.StateSucceeded, Snapshot: "bbbbbbbb22222222"})
	e.docker.set(ContainerName(busy), docker.ContainerState{Exists: true, Status: "running"}) // about to exit

	e.d.Reconcile(ctx)
	if j := e.job(done); j.State != jobs.StateSucceeded || j.Snapshot != "aaaaaaaa11111111" {
		t.Fatalf("finished job: %+v", j)
	}
	if j := e.job(busy); j.State != jobs.StateRunning {
		t.Fatalf("job with running container: %+v", j)
	}
	if len(e.docker.removed) != 1 || e.docker.removed[0] != ContainerName(done) {
		t.Fatalf("removed: %v", e.docker.removed)
	}
	e.docker.set(ContainerName(busy), docker.ContainerState{Exists: true, Status: "exited"})
	e.d.Step(ctx)
	if j := e.job(busy); j.State != jobs.StateSucceeded || j.Snapshot != "bbbbbbbb22222222" {
		t.Fatalf("after exit: %+v", j)
	}
	if len(e.docker.removed) != 2 {
		t.Fatalf("removed: %v", e.docker.removed)
	}
}

// A change job needs the repository only when its method chain is all
// restic (issue #76); the carry-over for the manager's own stack applies
// when the chain can take a snapshot (restic or tar).
func TestUpdateRepositoryHandling(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.d.Template.Jobs = docker.Mount{Type: "bind", Source: "/home/docker/web/data/jobs"} // the manager lives in "web"
	readSpec := func(id string) jobs.Spec {
		t.Helper()
		spec, err := jobs.ReadSpec(filepath.Join(e.jobsDir, id))
		if err != nil {
			t.Fatal(err)
		}
		return spec
	}
	repoEnvSet := func(id string) bool {
		t.Helper()
		for _, cs := range e.docker.started {
			if cs.Name == ContainerName(id) {
				_, ok := cs.Env["RESTIC_REPOSITORY"]
				return ok
			}
		}
		return false
	}

	// No repository and the default list ('restic,tar'): restic is dropped
	// (grayed), tar runs — the job starts without repository settings, and
	// the spec names the drop.
	withDefault := e.submit("norepo", jobs.TypeUpdate, store.JobOptions{})
	e.d.Step(ctx)
	if got := e.job(withDefault.ID); got.State != jobs.StateRunning {
		t.Fatalf("update without repository and default list: %+v", got)
	}
	if spec := readSpec(withDefault.ID); !reflect.DeepEqual(spec.Methods, []string{"tar"}) ||
		!reflect.DeepEqual(spec.MethodDrops, []jobs.MethodDrop{
			{Method: "restic", Reason: "the stack has no repository configured"},
			{Method: "reflink", Reason: "the filesystem does not support reflink copies (needs btrfs, XFS or OCFS2)"},
		}) {
		t.Errorf("default spec of norepo: %+v", spec)
	}
	if repoEnvSet(withDefault.ID) {
		t.Errorf("default norepo update got repository settings")
	}
	e.workerDone(withDefault.ID, jobs.Status{State: jobs.StateSucceeded})
	e.d.Step(ctx)

	norepo, err := e.st.StackByName(ctx, "norepo")
	if err != nil {
		t.Fatal(err)
	}
	withRepo := e.submit("web", jobs.TypeUpdate, store.JobOptions{})
	if err := e.st.SetRollbackMethods(ctx, norepo.ID, []string{"none"}); err != nil {
		t.Fatal(err)
	}
	withNone := e.submit("norepo", jobs.TypeUpdate, store.JobOptions{})
	e.d.Step(ctx)
	for _, tc := range []struct {
		id          string
		wantMethods []string
		wantCarry   string
		wantRepoEnv bool
	}{
		{withRepo.ID, []string{"restic", "tar"}, "data/jobs", true},
		{withNone.ID, []string{"none"}, "", false},
	} {
		if got := e.job(tc.id).State; got != jobs.StateRunning {
			t.Fatalf("job %s: %s", tc.id, got)
		}
		spec := readSpec(tc.id)
		if !reflect.DeepEqual(spec.Methods, tc.wantMethods) || spec.CarryOverJobs != tc.wantCarry {
			t.Errorf("spec of %s: methods %v, carry-over %q", spec.Stack, spec.Methods, spec.CarryOverJobs)
		}
		if got := repoEnvSet(tc.id); got != tc.wantRepoEnv {
			t.Errorf("spec of %s: RESTIC_REPOSITORY set = %v", spec.Stack, got)
		}
	}

	// A rolled-back update keeps its result; a successful one keeps the
	// services whose image changed.
	e.workerDone(withRepo.ID, jobs.Status{State: jobs.StateFailed, Snapshot: "aaaaaaaa11111111",
		RolledBack: true, Error: "update failed and was rolled back"})
	e.workerDone(withNone.ID, jobs.Status{State: jobs.StateSucceeded, ImagesChanged: []string{"app"},
		ReplacedImages: []string{"sha256:" + strings.Repeat("ab", 32)}})
	e.d.Step(ctx)
	if got := e.job(withRepo.ID); !got.Result.RolledBack || got.Snapshot == "" {
		t.Fatalf("rolled-back update: %+v", got)
	}
	if got := e.job(withNone.ID); got.State != jobs.StateSucceeded || !slices.Equal(got.Result.ImagesChanged, []string{"app"}) ||
		len(got.Result.ReplacedImages) != 1 {
		t.Fatalf("successful update: %+v", got)
	}

	// A tar chain runs without a repository.
	if err := e.st.SetRollbackMethods(ctx, norepo.ID, []string{"tar"}); err != nil {
		t.Fatal(err)
	}
	withTar := e.submit("norepo", jobs.TypeUpdate, store.JobOptions{})
	e.d.Step(ctx)
	if got := e.job(withTar.ID).State; got != jobs.StateRunning {
		t.Fatalf("tar update: %+v", e.job(withTar.ID))
	}
	if spec := readSpec(withTar.ID); !reflect.DeepEqual(spec.Methods, []string{"tar"}) {
		t.Errorf("tar spec: %+v", spec)
	}
	if repoEnvSet(withTar.ID) {
		t.Errorf("tar update got repository settings")
	}
}

// Issue #77: continue-without in the list is inert while
// STACKBELAY_ALLOW_NO_BACKUP is unset — chain evaluation drops it and the
// job fails at start with the gate message.
func TestUpdateNoBackupGate(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	norepo, err := e.st.StackByName(ctx, "norepo")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetRollbackMethods(ctx, norepo.ID, []string{"none"}); err != nil {
		t.Fatal(err)
	}
	e.d.AllowNoBackup = false
	j := e.submit("norepo", jobs.TypeUpdate, store.JobOptions{})
	e.d.Step(ctx)
	if got := e.job(j.ID); got.State != jobs.StateFailed || !strings.Contains(got.Error, "STACKBELAY_ALLOW_NO_BACKUP") {
		t.Fatalf("gated update without backup: %+v", got)
	}
}

// Issue #76: the dispatcher hands the worker the chain of entries available
// by configuration (canonical order) plus the dropped entries with their
// reasons; the worker walks the chain at job start.
func TestRollbackMethodSelection(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	readSpec := func(id string) jobs.Spec {
		t.Helper()
		spec, err := jobs.ReadSpec(filepath.Join(e.jobsDir, id))
		if err != nil {
			t.Fatal(err)
		}
		return spec
	}
	done := func(id string) {
		t.Helper()
		e.workerDone(id, jobs.Status{State: jobs.StateSucceeded})
		e.d.Step(ctx)
	}

	// Repository stack, default list ('restic,tar'): the chain is both.
	j := e.submit("web", jobs.TypeUpdate, store.JobOptions{})
	e.d.Step(ctx)
	if got := e.job(j.ID).State; got != jobs.StateRunning {
		t.Fatalf("web update: %+v", e.job(j.ID))
	}
	if spec := readSpec(j.ID); !reflect.DeepEqual(spec.Methods, []string{snapshot.MethodRestic, snapshot.MethodTar}) {
		t.Errorf("web spec: %+v", spec)
	}
	done(j.ID)

	// No-repo stack, default list: restic is dropped (grayed), tar runs,
	// and the spec names the drop.
	j = e.submit("norepo", jobs.TypeUpdate, store.JobOptions{})
	e.d.Step(ctx)
	if got := e.job(j.ID).State; got != jobs.StateRunning {
		t.Fatalf("norepo default: %+v", e.job(j.ID))
	}
	if spec := readSpec(j.ID); !reflect.DeepEqual(spec.Methods, []string{snapshot.MethodTar}) ||
		len(spec.MethodDrops) != 2 || spec.MethodDrops[0].Method != snapshot.MethodRestic || spec.MethodDrops[1].Method != snapshot.MethodReflink {
		t.Errorf("norepo default spec: %+v", spec)
	}
	done(j.ID)

	// A list given out of order is stored and walked canonically: restic
	// before tar.
	web, err := e.st.StackByName(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetRollbackMethods(ctx, web.ID, []string{"tar", "restic"}); err != nil {
		t.Fatal(err)
	}
	j = e.submit("web", jobs.TypeUpdate, store.JobOptions{})
	e.d.Step(ctx)
	if spec := readSpec(j.ID); !reflect.DeepEqual(spec.Methods, []string{snapshot.MethodRestic, snapshot.MethodTar}) {
		t.Errorf("canonical spec: %+v", spec)
	}
	done(j.ID)

	norepo, err := e.st.StackByName(ctx, "norepo")
	if err != nil {
		t.Fatal(err)
	}

	// List [tar] on the no-repo stack: runs without a repository.
	if err := e.st.SetRollbackMethods(ctx, norepo.ID, []string{"tar"}); err != nil {
		t.Fatal(err)
	}
	j = e.submit("norepo", jobs.TypeUpdate, store.JobOptions{})
	e.d.Step(ctx)
	if got := e.job(j.ID).State; got != jobs.StateRunning {
		t.Fatalf("norepo tar update: %+v", e.job(j.ID))
	}
	if spec := readSpec(j.ID); !reflect.DeepEqual(spec.Methods, []string{snapshot.MethodTar}) {
		t.Errorf("norepo tar spec: %+v", spec)
	}
	done(j.ID)

	// List [none] on the no-repo stack, env gate open: runs without.
	if err := e.st.SetRollbackMethods(ctx, norepo.ID, []string{"none"}); err != nil {
		t.Fatal(err)
	}
	j = e.submit("norepo", jobs.TypeUpdate, store.JobOptions{})
	e.d.Step(ctx)
	if got := e.job(j.ID).State; got != jobs.StateRunning {
		t.Fatalf("norepo none update: %+v", e.job(j.ID))
	}
	if spec := readSpec(j.ID); !reflect.DeepEqual(spec.Methods, []string{snapshot.MethodNone}) {
		t.Errorf("norepo none spec: %+v", spec)
	}
	done(j.ID)

	// Env gate closed, list [none]: none is dropped, the chain is empty.
	e.d.AllowNoBackup = false
	j = e.submit("norepo", jobs.TypeUpdate, store.JobOptions{})
	e.d.Step(ctx)
	if got := e.job(j.ID); got.State != jobs.StateFailed || !strings.Contains(got.Error, "STACKBELAY_ALLOW_NO_BACKUP") {
		t.Fatalf("gated none: %+v", got)
	}
}

// A compose-apply job gets its new files in the job directory and the
// checksums in the spec.
func TestComposeApplyHandoff(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	content := []byte("services: {}\n")
	envContent := []byte("TAG=1\n")
	sum := jobs.SHA256Hex(content)
	base := jobs.SHA256Hex([]byte("old"))
	envSum := jobs.SHA256Hex(envContent)
	envBase := jobs.SHA256Hex([]byte("OLD=1\n"))
	j, err := e.d.Submit(ctx, store.Job{StackID: e.web, Type: jobs.TypeComposeApply, Trigger: store.TriggerManual,
		ComposeContent: content, EnvContent: envContent,
		Options: store.JobOptions{ComposeFile: "compose.yml", ComposeSHA256: sum, ComposeBaseSHA256: base,
			EnvSHA256: envSum, EnvBaseSHA256: envBase}})
	if err != nil {
		t.Fatal(err)
	}
	e.d.Step(ctx)
	if got := e.job(j.ID).State; got != jobs.StateRunning {
		t.Fatalf("state %s: %+v", got, e.job(j.ID))
	}
	spec, err := jobs.ReadSpec(filepath.Join(e.jobsDir, j.ID))
	if err != nil {
		t.Fatal(err)
	}
	if spec.ComposeSHA256 != sum || spec.ComposeBaseSHA256 != base ||
		spec.EnvSHA256 != envSum || spec.EnvBaseSHA256 != envBase || spec.NoBackup {
		t.Fatalf("spec %+v", spec)
	}
	got, err := os.ReadFile(filepath.Join(e.jobsDir, j.ID, jobs.ComposeNewFile))
	if err != nil || string(got) != string(content) {
		t.Fatalf("compose.new %q, %v", got, err)
	}
	got, err = os.ReadFile(filepath.Join(e.jobsDir, j.ID, jobs.EnvNewFile))
	if err != nil || string(got) != string(envContent) {
		t.Fatalf("env.new %q, %v", got, err)
	}

	// Without repository and continue-without gated off: the chain is
	// empty — the job fails at start naming the env var (like an update).
	norepo, err := e.st.StackByName(ctx, "norepo")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetRollbackMethods(ctx, norepo.ID, []string{"none"}); err != nil {
		t.Fatal(err)
	}
	e.d.AllowNoBackup = false
	n := e.submit("norepo", jobs.TypeComposeApply, store.JobOptions{ComposeSHA256: sum, ComposeBaseSHA256: base})
	e.d.Step(ctx)
	if got := e.job(n.ID); got.State != jobs.StateFailed || !strings.Contains(got.Error, "STACKBELAY_ALLOW_NO_BACKUP") {
		t.Fatalf("unconfirmed without repository: %+v", got)
	}
}

// Issue #72: workers join all networks of the manager. The first goes on
// the docker run command line, the rest are connected after the start; a
// connect failure ends the job and removes the container.
func TestWorkerJoinsManagerNetworks(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.d.Template.Networks = []string{"stackbelay_default", "backend"}
	j := e.submit("web", jobs.TypeBackup, store.JobOptions{})
	e.d.Step(ctx)
	if got := e.job(j.ID).State; got != jobs.StateRunning {
		t.Fatalf("state %s: %+v", got, e.job(j.ID))
	}
	spec := e.docker.started[0]
	if !slices.Equal(spec.Networks, []string{"stackbelay_default", "backend"}) {
		t.Fatalf("spec networks %v", spec.Networks)
	}
	if !slices.Equal(e.docker.connected, []string{"backend " + spec.Name}) {
		t.Fatalf("connected %v", e.docker.connected)
	}

	e2 := newEnv(t)
	e2.d.Template.Networks = []string{"stackbelay_default", "backend"}
	e2.docker.connectErr = errors.New("no such network")
	j2 := e2.submit("web", jobs.TypeBackup, store.JobOptions{})
	e2.d.Step(ctx)
	got := e2.job(j2.ID)
	if got.State != jobs.StateFailed || !strings.Contains(got.Error, "joining worker network backend") {
		t.Fatalf("job %+v", got)
	}
	if !slices.Equal(e2.docker.removed, []string{e2.docker.started[0].Name}) {
		t.Fatalf("removed %v", e2.docker.removed)
	}
}

// Stop, start and restart run without repository: they get no credentials
// even if the stack has a repository, and they work on stacks without one.
func TestControlJobsGetNoRepository(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.d.MaxRunning = 10
	var ids []string
	for _, tc := range []struct {
		stack string
		typ   jobs.Type
	}{{"web", jobs.TypeStop}, {"norepo", jobs.TypeStart}, {"web", jobs.TypeRestart}} {
		ids = append(ids, e.submit(tc.stack, tc.typ, store.JobOptions{}).ID)
	}
	e.d.Step(ctx)
	// The restart waits for the stop: one job per stack at a time.
	if got := e.job(ids[2]).State; got != jobs.StateQueued {
		t.Fatalf("restart while the stop runs: %s", got)
	}
	e.workerDone(ids[0], jobs.Status{State: jobs.StateSucceeded})
	e.d.Step(ctx)
	e.d.Step(ctx)
	for _, id := range ids {
		if got := e.job(id); got.State == jobs.StateQueued {
			t.Fatalf("job %s still queued", id)
		}
		spec, err := jobs.ReadSpec(filepath.Join(e.jobsDir, id))
		if err != nil || !spec.Type.Control() || spec.NoBackup || spec.CarryOverJobs != "" {
			t.Fatalf("spec: %+v %v", spec, err)
		}
		for _, cs := range e.docker.started {
			if cs.Name != ContainerName(id) {
				continue
			}
			for k := range cs.Env {
				if strings.HasPrefix(k, "RESTIC_") && k != "RESTIC_CACHE_DIR" {
					t.Errorf("job %s (%s) got %s", id, spec.Type, k)
				}
			}
		}
	}
}

// A host cleanup runs alone, gets no repository, and keeps the images
// updates replaced within the minimum age.
func TestCleanupJob(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.d.MaxRunning = 10
	e.d.CleanupImageMinAge = 72 * time.Hour
	recent, old := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)

	// Two finished updates: one replaced an image long ago, one recently
	// (the clock advances a second per call, so "long ago" is set directly).
	for _, tc := range []struct {
		id    string
		image string
		at    time.Time
	}{{"01AAAAAAAAAAAAAAAAAAAAAAA1", old, e.clock.Add(-10 * 24 * time.Hour)}, {"01AAAAAAAAAAAAAAAAAAAAAAA2", recent, e.clock}} {
		if err := e.st.CreateJob(ctx, store.Job{ID: tc.id, StackID: e.web, Type: jobs.TypeUpdate, Trigger: store.TriggerManual,
			QueuedAt: tc.at}); err != nil {
			t.Fatal(err)
		}
		if err := e.st.FinishJob(ctx, tc.id, jobs.StateSucceeded, "", "", store.JobResult{ReplacedImages: []string{tc.image}}, tc.at); err != nil {
			t.Fatal(err)
		}
	}

	backup := e.submit("web", jobs.TypeBackup, store.JobOptions{})
	cleanup, err := e.d.Submit(ctx, store.Job{Type: jobs.TypeCleanup, Trigger: store.TriggerSchedule})
	if err != nil {
		t.Fatal(err)
	}
	e.d.Step(ctx)
	if e.job(backup.ID).State != jobs.StateRunning || e.job(cleanup.ID).State != jobs.StateQueued {
		t.Fatal("the cleanup must wait for the running backup")
	}
	e.workerDone(backup.ID, jobs.Status{State: jobs.StateSucceeded, Snapshot: "snap"})
	e.d.Step(ctx)
	e.d.Step(ctx)
	if got := e.job(cleanup.ID); got.State != jobs.StateRunning || got.StackID != 0 {
		t.Fatalf("cleanup: %+v", got)
	}
	spec, err := jobs.ReadSpec(filepath.Join(e.jobsDir, cleanup.ID))
	if err != nil {
		t.Fatal(err)
	}
	if spec.Stack != "" || spec.ImageMinAgeHours != 72 || len(spec.KeepImages) != 1 || spec.KeepImages[0] != recent ||
		spec.CarryOverJobs != "" || spec.Trigger != store.TriggerSchedule {
		t.Fatalf("spec: %+v", spec)
	}
	for _, cs := range e.docker.started {
		if cs.Name != ContainerName(cleanup.ID) {
			continue
		}
		for k := range cs.Env {
			if strings.HasPrefix(k, "RESTIC_") && k != "RESTIC_CACHE_DIR" {
				t.Errorf("cleanup got %s", k)
			}
		}
	}

	e.workerDone(cleanup.ID, jobs.Status{State: jobs.StateSucceeded, RemovedImages: 3, RemovedContainers: 1, FreedBytes: 1 << 20})
	e.d.Step(ctx)
	got := e.job(cleanup.ID)
	if got.State != jobs.StateSucceeded || got.Result.RemovedImages != 3 || got.Result.RemovedContainers != 1 || got.Result.FreedBytes != 1<<20 {
		t.Fatalf("finished cleanup: %+v", got)
	}

	// A restarted manager that finds the job files of an unknown cleanup
	// imports it as a host job.
	id := "01AAAAAAAAAAAAAAAAAAAAAAA9"
	started := e.clock
	e.writeJobDir(jobs.Spec{ID: id, Type: jobs.TypeCleanup, ImageMinAgeHours: 1, Trigger: "manual"},
		&jobs.Status{State: jobs.StateSucceeded, StartedAt: &started, FinishedAt: &started, RemovedImages: 2})
	e.newDispatcher().Reconcile(ctx)
	if imported := e.job(id); imported.StackID != 0 || imported.Type != jobs.TypeCleanup || imported.Result.RemovedImages != 2 {
		t.Fatalf("imported: %+v", imported)
	}
}

// The first restore of a stack imported from another host: the spec says
// so, carries the download limit, and the stack is marked present once its
// directory exists.
func TestImportRestore(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	root := t.TempDir()
	e.d.Template.StacksRoot = root
	st, err := e.st.CreateImportedStack(ctx, "cloud", "old-host")
	if err != nil {
		t.Fatal(err)
	}
	giveRepo(t, e.st, st.ID, "rest:https://backup.example/cloud", "pw", nil)
	j, err := e.d.Submit(ctx, store.Job{StackID: st.ID, Type: jobs.TypeRestore, Trigger: store.TriggerManual,
		Options: store.JobOptions{SnapshotID: "0123abcd", Import: true, NoStart: true, LimitDownloadKiB: 1024}})
	if err != nil {
		t.Fatal(err)
	}
	e.d.Step(ctx)
	spec, err := jobs.ReadSpec(filepath.Join(e.jobsDir, j.ID))
	if err != nil {
		t.Fatal(err)
	}
	if spec.Stack != "cloud" || !spec.Import || !spec.NoStart || spec.LimitDownloadKiB != 1024 || spec.CarryOverJobs != "" {
		t.Fatalf("spec %+v", spec)
	}
	// The worker created the directory.
	if err := os.MkdirAll(filepath.Join(root, "cloud"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cloud", "compose.yaml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.workerDone(j.ID, jobs.Status{State: jobs.StateSucceeded, Snapshot: "0123abcd99"})
	e.d.Step(ctx)
	if got, _ := e.st.StackByName(ctx, "cloud"); !got.Present {
		t.Fatalf("imported stack not marked present: %+v", got)
	}
}

// Downtime slots (issue #36): the dispatcher grants waiting jobs in queue
// order, at most MaxDowntimes at a time; a slot is free again when its job
// ends.
func TestDowntimeSlots(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.d.MaxDowntimes = 1
	web := e.submit("web", jobs.TypeBackup, store.JobOptions{})
	db := e.submit("db", jobs.TypeBackup, store.JobOptions{})
	e.d.Step(ctx) // both start (MaxRunning 2), neither asked yet
	state := func(id string) (bool, bool) { return jobs.DowntimeState(filepath.Join(e.jobsDir, id)) }
	if _, granted := state(web.ID); granted {
		t.Fatal("granted without a request")
	}
	request := func(id string) {
		if err := os.WriteFile(filepath.Join(e.jobsDir, id, jobs.DowntimeRequestFile), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	request(db.ID) // db asks first, but web is older in the queue
	request(web.ID)
	e.d.Step(ctx)
	if _, g := state(web.ID); !g {
		t.Fatal("oldest waiting job not granted")
	}
	if _, g := state(db.ID); g {
		t.Fatal("second slot granted with MaxDowntimes 1")
	}
	e.d.Step(ctx)
	if _, g := state(db.ID); g {
		t.Fatal("slot granted while web still holds it")
	}
	e.workerDone(web.ID, jobs.Status{State: jobs.StateSucceeded, Snapshot: "aaaaaaaa11111111"})
	e.d.Step(ctx)
	if _, g := state(db.ID); !g {
		t.Fatal("slot not passed on after web ended")
	}
}

// Job directories of jobs that finished before the retention period are
// deleted; newer, running and queued ones stay, and so do all job rows
// (issue #16).
func TestCleanupJobDirs(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.d.LogRetention = 90 * 24 * time.Hour
	now := e.now()
	web, _ := e.st.StackByName(ctx, "web")
	mk := func(id string, state jobs.State, finished time.Time) {
		t.Helper()
		j := store.Job{ID: id, StackID: web.ID, Type: jobs.TypeBackup, Trigger: store.TriggerSchedule, State: state,
			QueuedAt: now.Add(-100 * 24 * time.Hour), StartedAt: now.Add(-100 * 24 * time.Hour), FinishedAt: finished}
		if err := e.st.ImportJob(ctx, j, ""); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(e.jobsDir, id), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(e.jobsDir, id, jobs.LogFile), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mk("01AAAAAAAAAAAAAAAAAAAAAAA1", jobs.StateSucceeded, now.Add(-91*24*time.Hour)) // old: deleted
	mk("01AAAAAAAAAAAAAAAAAAAAAAA2", jobs.StateFailed, now.Add(-95*24*time.Hour))    // old, failed: deleted too
	mk("01AAAAAAAAAAAAAAAAAAAAAAA3", jobs.StateSucceeded, now.Add(-89*24*time.Hour)) // within the period
	mk("01AAAAAAAAAAAAAAAAAAAAAAA4", jobs.StateRunning, time.Time{})                 // running: never
	e.d.CleanupJobDirs(ctx)
	for id, want := range map[string]bool{
		"01AAAAAAAAAAAAAAAAAAAAAAA1": false, "01AAAAAAAAAAAAAAAAAAAAAAA2": false,
		"01AAAAAAAAAAAAAAAAAAAAAAA3": true, "01AAAAAAAAAAAAAAAAAAAAAAA4": true,
	} {
		_, err := os.Stat(filepath.Join(e.jobsDir, id))
		if exists := err == nil; exists != want {
			t.Errorf("%s: directory exists = %v, want %v", id, exists, want)
		}
		if _, err := e.st.JobByID(ctx, id); err != nil {
			t.Errorf("%s: job row gone: %v", id, err)
		}
	}
	// Off: nothing is deleted.
	e.d.LogRetention = 0
	mk("01AAAAAAAAAAAAAAAAAAAAAAA5", jobs.StateSucceeded, now.Add(-400*24*time.Hour))
	e.d.CleanupJobDirs(ctx)
	if _, err := os.Stat(filepath.Join(e.jobsDir, "01AAAAAAAAAAAAAAAAAAAAAAA5")); err != nil {
		t.Errorf("deleted although retention is off: %v", err)
	}
}

// giveRepo creates a repository named after its location and assigns it
// to the stack.
func giveRepo(t *testing.T, st *store.Store, stackID int64, location, password string, env map[string]string) {
	t.Helper()
	ctx := context.Background()
	id, err := st.CreateRepository(ctx, location, location, password, env)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetStackRepository(ctx, stackID, id); err != nil {
		t.Fatal(err)
	}
}

// TestOptionsRoundTrip: the option mapping between the store job and the
// worker spec loses nothing — a job reconciled from its job directory
// keeps every option, including the compose editor's SHA fields (they
// were dropped before, so an imported compose-apply job lost its file
// details). JobOptions.ComposeFile has no spec counterpart and is
// excluded: the editor sets it but nothing reads it.
func TestOptionsRoundTrip(t *testing.T) {
	o := store.JobOptions{
		SnapshotID: "abc123", NoStart: true, PinImages: true, TagFallback: true,
		Import: true, LimitDownloadKiB: 1024,
		ComposeFile: "compose.yml", ComposeBaseSHA256: "base1", ComposeSHA256: "new1",
		EnvBaseSHA256: "base2", EnvSHA256: "new2",
	}
	// The spec start writes for a compose-apply job.
	var spec jobs.Spec
	specOptions(&spec, o)
	spec.ComposeSHA256, spec.ComposeBaseSHA256 = o.ComposeSHA256, o.ComposeBaseSHA256
	spec.EnvSHA256, spec.EnvBaseSHA256 = o.EnvSHA256, o.EnvBaseSHA256

	got := optionsFromSpec(spec)
	want := o
	want.ComposeFile = "" // no spec counterpart, see specOptions
	if !reflect.DeepEqual(got, want) {
		t.Errorf("round trip:\ngot  %+v\nwant %+v", got, want)
	}
}
