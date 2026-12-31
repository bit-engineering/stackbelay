package jobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/restic"
)

var errBoom = errors.New("boom")

// calls is a shared, ordered record of all fake calls, so tests can assert
// the sequence across docker and restic.
type calls struct {
	mu  sync.Mutex
	log []string
}

func (c *calls) add(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.log = append(c.log, fmt.Sprintf(format, args...))
}

func (c *calls) list() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.log...)
}

type fakeDocker struct {
	calls    *calls
	services []docker.ServiceState
	// Typed failure fields: a typo'd map key silently disabled the
	// intended failure and the test passed for the wrong reason.
	failConfiguredImages error
	failServices         error
	failPull             error
	failStop             error
	failStart            error
	failUp               error
	failUpAll            error
	failDown             error
	failEnsureImage      error
	failImageExists      error
	failWaitHealthy      error
	// startCtxErr records ctx.Err() seen by Start/Up, to verify that the
	// restart is not affected by job cancellation.
	startCtxErr error
	onUp        func() // called by Up, to inspect the stack directory at start
	// upFiles and upOverride record the compose files of the last Up and
	// the content of its last file (the generated override is removed
	// after the job).
	upFiles    []string
	upOverride string
	// orphans are services Services reports as not in the compose file;
	// orphansAfter join orphans when the after-state is promoted (a
	// compose change removed them).
	orphans, orphansAfter []string
	// missingImages are references ImageExists reports as absent.
	missingImages []string
	// goneImages are references the "registry" no longer has: EnsureImage
	// fails with docker's "manifest unknown" error (issue #12).
	goneImages []string
	// upFailures makes the next n Up calls fail with errBoom (in addition to failUp).
	upFailures int
	// servicesAfter, if set, becomes the current state once the change
	// that caused it is observed: Services promotes it when the compose
	// file on disk changed since the previous call (ComposeApply writes
	// the new file mid-job, and the real CLI reads the file currently on
	// disk), and Up promotes it on success (an update brought the new
	// state up). Until then Services keeps returning the old state.
	servicesAfter []docker.ServiceState
	// composeFile and lastCompose let Services observe mid-job edits of
	// the compose file (see servicesAfter).
	composeFile string
	lastCompose []byte
	// failServicesAfterUp, if set, fails every Services call after a
	// successful Up: the state reads that follow the change.
	failServicesAfterUp error
	upSucceeded         bool
	// afterUp, if set, replaces the services after a successful Up: the
	// state the stack is really in once the change started. Issue #70
	// tests model new and pre-existing problems with it (the state-delta
	// capture, imagesChanged and the restore all see it).
	afterUp []docker.ServiceState
	// waitHealthyKill, if set, makes the next WaitHealthy call block
	// until its context ends and then return this error — like a
	// "compose ps" killed at the health-wait deadline, which reports
	// only "signal: killed" and wraps no context error.
	// One-shot: the rollback's restart wait runs with a fresh context
	// and must succeed.
	waitHealthyKill error
	// images is returned by ConfiguredImages.
	images map[string]docker.ConfiguredImage
}

func (f *fakeDocker) ConfiguredImages(ctx context.Context, dir string, services []string) (map[string]docker.ConfiguredImage, error) {
	f.calls.add("docker.ConfiguredImages %s", strings.Join(services, ","))
	return f.images, f.failConfiguredImages
}

func (f *fakeDocker) Services(ctx context.Context, dir string) ([]docker.ServiceState, error) {
	f.calls.add("docker.Services")
	f.observeComposeEdit()
	if f.failServicesAfterUp != nil && f.upSucceeded {
		return nil, f.failServicesAfterUp
	}
	return defined(f.services, f.orphans), f.failServices
}

// observeComposeEdit promotes the after-state when the compose file on
// disk changed since the previous Services call: ComposeApply writes the
// new file mid-job, and the real CLI derives the defined services from
// the file currently on disk.
func (f *fakeDocker) observeComposeEdit() {
	if f.composeFile == "" {
		return
	}
	b, err := os.ReadFile(f.composeFile)
	if err != nil {
		return
	}
	if f.lastCompose == nil {
		f.lastCompose = b
		return
	}
	if bytes.Equal(b, f.lastCompose) {
		return
	}
	f.lastCompose = b
	f.promoteAfter()
}

// promoteAfter makes the after-state current: the change that caused it
// (a compose edit or a successful up) has happened.
func (f *fakeDocker) promoteAfter() {
	if f.servicesAfter == nil {
		return
	}
	f.services = f.servicesAfter
	f.servicesAfter = nil
	f.orphans = append(f.orphans, f.orphansAfter...)
	f.orphansAfter = nil
}

// defined marks every service as in the compose file, except the orphans
// (containers of services removed from the file), like docker.CLI.Services.
func defined(list []docker.ServiceState, orphans []string) []docker.ServiceState {
	out := make([]docker.ServiceState, len(list))
	for i, s := range list {
		s.Defined = !slices.Contains(orphans, s.Name)
		out[i] = s
	}
	return out
}

func (f *fakeDocker) Pull(ctx context.Context, dir string, services []string) error {
	f.calls.add("docker.Pull %s", strings.Join(services, ","))
	return f.failPull
}

func (f *fakeDocker) Stop(ctx context.Context, dir string) error {
	f.calls.add("docker.Stop")
	return f.failStop
}

func (f *fakeDocker) Start(ctx context.Context, dir string, services []string) error {
	f.calls.add("docker.Start %s", strings.Join(services, ","))
	f.startCtxErr = ctx.Err()
	return f.failStart
}

func (f *fakeDocker) Up(ctx context.Context, dir string, composeFiles, services []string) error {
	f.upFiles = composeFiles
	if len(composeFiles) > 0 {
		b, _ := os.ReadFile(composeFiles[len(composeFiles)-1])
		f.upOverride = string(b)
	}
	if services == nil {
		f.calls.add("docker.Up <all>")
	} else {
		f.calls.add("docker.Up %s", strings.Join(services, ","))
	}
	f.startCtxErr = ctx.Err()
	if f.onUp != nil {
		f.onUp()
	}
	if f.upFailures > 0 {
		f.upFailures--
		return errBoom
	}
	if err := f.failUp; err != nil {
		return err
	}
	// Model the up's effect on the state (issue #70 tests read the state
	// after the change): the started services run now. afterUp, if set,
	// is the authoritative post-up state and supersedes this.
	markRunning := func(list []docker.ServiceState) {
		for i := range list {
			if services == nil || slices.Contains(services, list[i].Name) {
				if list[i].State == "" || list[i].State == "exited" {
					list[i].State = "running"
				}
			}
		}
	}
	markRunning(f.services)
	markRunning(f.servicesAfter)
	if f.afterUp != nil {
		f.services = f.afterUp
		f.servicesAfter = nil
	} else {
		f.promoteAfter()
	}
	f.upSucceeded = true
	return nil
}

func (f *fakeDocker) EnsureImage(ctx context.Context, ref string) (bool, error) {
	f.calls.add("docker.EnsureImage %s", ref)
	if slices.Contains(f.goneImages, ref) {
		return false, fmt.Errorf("docker pull: exit status 1: manifest for %s not found: manifest unknown: manifest unknown", ref)
	}
	return true, f.failEnsureImage
}

func (f *fakeDocker) UpAll(ctx context.Context, dir string) error {
	f.calls.add("docker.UpAll")
	return f.failUpAll
}

func (f *fakeDocker) Down(ctx context.Context, dir string) error {
	f.calls.add("docker.Down")
	return f.failDown
}

func (f *fakeDocker) ImageExists(ctx context.Context, ref string) (bool, error) {
	f.calls.add("docker.ImageExists %s", ref)
	return !slices.Contains(f.missingImages, ref), f.failImageExists
}

func (f *fakeDocker) WaitHealthy(ctx context.Context, dir string, services []string) error {
	f.calls.add("docker.WaitHealthy")
	if f.waitHealthyKill != nil {
		err := f.waitHealthyKill
		f.waitHealthyKill = nil // one-shot, see the field comment
		<-ctx.Done()
		return err
	}
	return f.failWaitHealthy
}

func (f *fakeDocker) FollowLogs(ctx context.Context, dir string, tailLines int, since time.Time, fn func(docker.LogLine) error) error {
	f.calls.add("docker.FollowLogs")
	// Block until the context is done, like the real FollowLogs.
	<-ctx.Done()
	return ctx.Err()
}

type fakeRestic struct {
	calls *calls
	// Typed failure fields, like fakeDocker's.
	failCheckRepo        error
	failBackupPreStop    error
	failBackupFinal      error
	failBackupPreRestore error
	failRestore          error
	failSnapshots        error
	failNode             error
	snapshots            []restic.Snapshot
	// files written into the restore target by Restore (name -> content).
	restoreFiles map[string]string
	// node is returned by Node (metadata of the stack directory).
	node restic.Node
	// cancel, if set, is called during the final backup to simulate a
	// cancelled job.
	cancelOnFinal context.CancelFunc
	// ids overrides the snapshot id returned by Backup per tag (default
	// "snap-<tag>").
	ids map[string]string
	// restoreVisit, if set, is called by Restore with the target.
	restoreVisit func(target string)
	// blockFinal makes the final backup wait until its context ends (to
	// test the downtime timeout).
	blockFinal bool
}

func (f *fakeRestic) CheckRepo(ctx context.Context, repo restic.Repo) error {
	f.calls.add("restic.CheckRepo")
	return f.failCheckRepo
}

func (f *fakeRestic) Backup(ctx context.Context, repo restic.Repo, path string, opts restic.BackupOptions) (string, error) {
	tag := strings.Join(opts.Tags, ",")
	f.calls.add("restic.Backup tag=%s parent=%s host=%s", tag, opts.Parent, opts.Host)
	if tag == TagFinal && f.blockFinal {
		<-ctx.Done()
		return "", ctx.Err()
	}
	if tag == TagFinal && f.cancelOnFinal != nil {
		f.cancelOnFinal()
		return "", context.Canceled
	}
	var fail error
	switch tag {
	case TagPreStop:
		fail = f.failBackupPreStop
	case TagFinal:
		fail = f.failBackupFinal
	case TagPreRestore:
		fail = f.failBackupPreRestore
	}
	if fail != nil {
		return "", fail
	}
	if id, ok := f.ids[tag]; ok {
		return id, nil
	}
	return "snap-" + tag, nil
}

func (f *fakeRestic) Snapshots(ctx context.Context, repo restic.Repo, ids ...string) ([]restic.Snapshot, error) {
	f.calls.add("restic.Snapshots %s", strings.Join(ids, ","))
	return f.snapshots, f.failSnapshots
}

// Restore works like "restic restore --delete" over target: it creates
// target if missing, removes top-level entries that are neither restored
// nor excluded and writes restoreFiles (also when it then fails, like a
// restore that stops half-way).
func (f *fakeRestic) Restore(ctx context.Context, repo restic.Repo, id, subpath, target string, exclude []string) error {
	f.calls.add("restic.Restore %s:%s exclude=%s", id, subpath, strings.Join(exclude, ","))
	if f.restoreVisit != nil {
		f.restoreVisit(target)
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if _, ok := f.restoreFiles[e.Name()]; ok || slices.ContainsFunc(exclude, func(x string) bool {
			return strings.SplitN(x, "/", 2)[0] == e.Name()
		}) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(target, e.Name())); err != nil {
			return err
		}
	}
	for name, content := range f.restoreFiles {
		if err := os.WriteFile(filepath.Join(target, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	return f.failRestore
}

func (f *fakeRestic) Node(ctx context.Context, repo restic.Repo, id, path string) (restic.Node, error) {
	f.calls.add("restic.Node %s:%s", id, path)
	n := f.node
	n.Path = path
	return n, f.failNode
}

// fakeReflink is a fake snapshot.Reflinker: the probe, copy and restore
// errors are configurable, every call is recorded.
type fakeReflink struct {
	calls             *calls
	probeErr, copyErr error
	// copyKill, if set, makes Copy block until its context ends and
	// then return this error — like a reflink copy killed at the
	// downtime deadline, which reports only "signal: killed" and wraps
	// no context error.
	copyKill         error
	restoreErr       error
	copied, restored bool
	restoreExclude   []string
}

func (f *fakeReflink) Probe(stackDir string) error {
	f.calls.add("reflink.Probe")
	return f.probeErr
}

func (f *fakeReflink) Copy(ctx context.Context, stackDir string) error {
	f.calls.add("reflink.Copy")
	if f.copyKill != nil {
		<-ctx.Done()
		return f.copyKill
	}
	if f.copyErr != nil {
		return f.copyErr
	}
	f.copied = true
	return nil
}

func (f *fakeReflink) Restore(ctx context.Context, stackDir string, exclude []string) error {
	f.calls.add("reflink.Restore")
	f.restoreExclude = exclude
	if f.restoreErr != nil {
		return f.restoreErr
	}
	f.restored = true
	return nil
}
