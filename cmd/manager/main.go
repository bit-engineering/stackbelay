// Command manager runs the StackBelay web UI, the scheduler and job
// creation. It never runs backups itself; it starts worker containers.
//
// Configuration is read from the environment (see internal/config).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // embeds the time zone database: TZ (schedules) works without /usr/share/zoneinfo

	"github.com/pires/go-proxyproto"

	"github.com/bit-engineering/stackbelay/internal/auth"
	"github.com/bit-engineering/stackbelay/internal/buildinfo"
	"github.com/bit-engineering/stackbelay/internal/config"
	"github.com/bit-engineering/stackbelay/internal/dispatch"
	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/notify"
	"github.com/bit-engineering/stackbelay/internal/restic"
	"github.com/bit-engineering/stackbelay/internal/scheduler"
	"github.com/bit-engineering/stackbelay/internal/secrets"
	"github.com/bit-engineering/stackbelay/internal/snapshots"
	"github.com/bit-engineering/stackbelay/internal/stacks"
	"github.com/bit-engineering/stackbelay/internal/store"
	"github.com/bit-engineering/stackbelay/internal/web"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		// Used by the image's HEALTHCHECK; see healthcheck.go.
		os.Exit(healthcheck(context.Background(), os.Getenv, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "notify-test" {
		// Sends a test notification; see notifytest.go.
		os.Exit(notifyTest(context.Background(), os.Getenv, os.ReadFile, &notify.NTFY{}, os.Stdout))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	code := run(ctx, os.Getenv, os.ReadFile, os.Stderr, nil)
	stop()
	os.Exit(code)
}

// shutdownTimeout bounds how long in-flight requests may take after
// SIGTERM. Docker's default stop timeout is 10s.
const shutdownTimeout = 8 * time.Second

// run starts the manager and blocks until ctx is cancelled or the server
// fails. ready, if not nil, is called with the listen address once the
// server accepts connections (used by tests).
func run(ctx context.Context, getenv func(string) string, readFile func(string) ([]byte, error),
	stderr io.Writer, ready func(addr string)) int {
	cfg, err := config.LoadManager(getenv, readFile)
	if err != nil {
		fmt.Fprintf(stderr, "configuration error:\n%v\n", err)
		return 2
	}
	log := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))

	st, err := openStore(ctx, cfg, log)
	if err != nil {
		log.Error("starting manager", "error", err)
		return 1
	}
	defer st.Close()

	// All background loops run under one WaitGroup and a derived
	// context. Every return path cancels them and waits for them
	// (bounded) before the deferred st.Close() — this defer is
	// registered after it, so it runs first — so no loop writes to a
	// closed store, on the shutdown path and on a server failure.
	var loops sync.WaitGroup
	loopCtx, stopLoops := context.WithCancel(ctx)
	defer func() {
		stopLoops()
		done := make(chan struct{})
		go func() { loops.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(shutdownTimeout):
			log.Warn("background loops still running after the shutdown timeout; closing the store anyway")
		}
	}()

	if err := auth.EnsureInitialAdmin(ctx, st, stderr, log); err != nil {
		log.Error("starting manager: initial admin", "error", err)
		return 1
	}
	discovered, err := syncStacks(ctx, cfg.StacksRoot, st)
	if err != nil {
		log.Error("starting manager", "error", err)
		return 1
	}
	log.Info("stacks discovered", "count", len(discovered), "stacks", discovered)

	resticCLI := &restic.CLI{Logger: log}
	snapCache := &snapshots.Cache{Store: st, Restic: resticCLI}
	disp, jobsErr := newDispatcher(ctx, cfg, st, snapCache, log)
	if jobsErr != nil {
		// The UI still works (stacks, repositories, users); jobs are
		// shown as unavailable with this reason.
		log.Error("backups and restores are unavailable", "error", jobsErr)
	}
	srv := &web.Server{
		Store: st, Logger: log, SessionTTL: cfg.SessionTTL, SecureCookies: !cfg.AllowInsecureHTTP,
		AllowNoBackup: cfg.AllowNoBackup,
		// The manager runs only read-only restic commands itself, plus
		// "restic init" on an explicit admin action.
		Snapshots: snapCache,
		Repos:     resticCLI,
		// "Import stack": read-only "restic snapshots" of a repository
		// entered by an admin, before it is saved.
		RepoSnapshots: resticCLI,
		JobsDir:       cfg.JobsDir(),
		// Job directories are deleted by the dispatcher after this.
		JobLogRetention: cfg.JobLogRetention,
		// Container logs: read-only "docker compose logs/ps" for
		// discovered stacks (see docs/security.md, rule 3).
		StacksRoot: cfg.StacksRoot,
		Logs:       &docker.CLI{},
		// Status tab: read-only "docker compose ps".
		Containers: &docker.CLI{},
		// Compose editor: "docker compose config --quiet" on a temporary
		// copy; applying runs in a worker job.
		Compose: &docker.CLI{},
		// Container shells (admins, opt-in): "docker exec -it" in a
		// pseudo-terminal, see docs/security.md.
		EnableShell: cfg.EnableShell,
		// Update checks: read-only "docker buildx imagetools inspect"
		// (asks the registry, pulls nothing) and "docker image inspect".
		Updates: &docker.CLI{},
		// Host cleanup preview: read-only listing of dangling images and
		// orphan containers; removing runs in a worker job.
		Cleanup:            &docker.CLI{},
		CleanupImageMinAge: cfg.CleanupImageMinAge,
		Shells:             &docker.CLI{},
		Hostname:           cfg.Hostname,
		// Overview: a stack whose last good backup is older needs attention.
		BackupMaxAge: cfg.BackupMaxAge,
		// All times in the UI are shown in the manager's time zone (TZ).
		Location: cfg.TimeZone,
		// On SIGTERM open live streams end at once (clients reconnect)
		// instead of holding up the graceful shutdown.
		Stopping: ctx.Done(),
	}
	var sched *scheduler.Scheduler
	if disp != nil {
		srv.Jobs = disp
		srv.MaxJobs = cfg.MaxJobs
		// Local repository paths must lie where the workers see them:
		// the stacks root and the inherited mount targets (issue #58).
		srv.RepoLocalRoots = disp.Template.RepoLocalRoots()
		// The manager's own stack gets no Stop button (nobody could start
		// it again from the UI).
		srv.OwnStack = disp.Template.OwnStack
		if disp.Template.OwnStack != "" {
			log.Info("the manager belongs to stack", "stack", disp.Template.OwnStack)
		}
		sched = &scheduler.Scheduler{Store: st, Queue: disp, Logger: log, Location: cfg.TimeZone}
		srv.Schedules = sched
	} else {
		srv.JobsDisabledReason = "Backups and restores are unavailable: " + jobsErr.Error()
		srv.RepoLocalRoots = []string{cfg.StacksRoot}
	}
	handler, err := srv.Handler()
	if err != nil {
		log.Error("starting manager", "error", err)
		return 1
	}
	httpSrv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No WriteTimeout: live log streams (SSE) stay open for long.
		// Store the connection in the request context for the PROXY
		// protocol middleware (issue #62).
		ConnContext: web.ConnContext,
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.ListenAddr)
	if err != nil {
		log.Error("starting manager", "error", err)
		return 1
	}
	// Wrap the listener for PROXY protocol auto-detection (issue #62).
	// Connections from trusted IPs may send PROXY headers (v1/v2/v2-ssl);
	// all others are accepted but their PROXY headers are ignored.
	ln = &proxyproto.Listener{
		Listener:   ln,
		ConnPolicy: proxyPolicy(cfg.ProxyTrustedIPs, log),
	}
	log.Info("manager listening", "version", buildinfo.Version, "addr", ln.Addr().String(), "stacks_root", cfg.StacksRoot, "data_dir", cfg.DataDir)
	if len(cfg.ProxyTrustedIPs) > 0 {
		log.Info("PROXY protocol trusted IPs configured", "count", len(cfg.ProxyTrustedIPs))
	}
	if cfg.AllowInsecureHTTP {
		log.Warn("STACKBELAY_ALLOW_INSECURE_HTTP is set: logins over plain HTTP are accepted; use a TLS reverse proxy in production")
	}

	// Serve in a goroutine (a lightweight thread, like Task.Run in C#) and
	// report its result through a channel, so the main goroutine can wait
	// for either the server failing or a shutdown signal (like
	// Task.WhenAny).
	serveErr := make(chan error, 1)
	go func() { serveErr <- httpSrv.Serve(ln) }()
	if ready != nil {
		ready(ln.Addr().String())
	}

	// startLoop runs a background loop under the WaitGroup above.
	startLoop := func(f func()) {
		loops.Add(1)
		go func() {
			defer loops.Done()
			f()
		}()
	}

	startLoop(func() { cleanupSessions(loopCtx, st, log) })
	startLoop(func() { rediscoverStacks(loopCtx, cfg.StacksRoot, st, log, discovered) })
	if disp != nil {
		startLoop(func() { disp.Run(loopCtx) })
	}
	if sched != nil {
		log.Info("scheduler started", "time_zone", time.Now().Format("MST -07:00"))
		startLoop(func() { sched.Run(loopCtx) })
	}
	// Notifications of failed jobs (issues #47, #56): sends the outbox the
	// job results fill. It runs even while notifications are off, to drain
	// the outbox.
	notifier := &notify.Notifier{Store: st, Sender: &notify.NTFY{}, Host: notify.ShortHost(cfg.Hostname),
		Target: notify.Target{ServerURL: cfg.NtfyServer, Topic: cfg.NtfyTopic, Token: cfg.NtfyToken},
		Logger: log, Location: cfg.TimeZone}
	if cfg.NtfyTopic != "" {
		// The topic is not logged: on a public server it is the only secret.
		log.Info("notifications of failed jobs on", "server", cfg.NtfyServer)
	}
	startLoop(func() { notifier.Run(loopCtx) })
	// Heartbeat (issue #57): GET of a dead man's switch URL once a minute
	// while the database answers. The URL is a secret, so it is not logged.
	if cfg.HeartbeatURL != "" {
		hb := &heartbeat{URL: cfg.HeartbeatURL, Check: st.Ping, Logger: log}
		log.Info("heartbeat on", "interval", heartbeatInterval.String())
		startLoop(func() { hb.run(loopCtx, heartbeatInterval) })
	}

	select {
	case err := <-serveErr:
		log.Error("http server failed", "error", err)
		return 1
	case <-ctx.Done():
	}

	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Warn("graceful shutdown incomplete", "error", err)
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		log.Error("http server failed", "error", err)
		return 1
	}
	return 0
}

// openStore creates the data directories, loads the secret key and opens
// the database.
func openStore(ctx context.Context, cfg config.Manager, log *slog.Logger) (*store.Store, error) {
	if err := os.MkdirAll(cfg.JobsDir(), 0o700); err != nil {
		return nil, fmt.Errorf("creating data directories: %w", err)
	}
	key, err := secretKey(cfg, log)
	if err != nil {
		return nil, err
	}
	box, err := secrets.New(key)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(ctx, cfg.DBPath(), box)
	if errors.Is(err, store.ErrKeyMismatch) {
		return nil, fmt.Errorf("opening database %s: %w (key from %s)", cfg.DBPath(), err, keySourceName(cfg))
	}
	if err != nil {
		return nil, fmt.Errorf("opening database %s: %w", cfg.DBPath(), err)
	}
	return st, nil
}

// secretKey returns the key that encrypts repository credentials: from
// STACKBELAY_SECRET_KEY or STACKBELAY_SECRET_KEY_FILE if set, otherwise
// from the key file in the data directory. That file is created only on a
// fresh install (no database yet), never next to data that was encrypted
// with another key.
func secretKey(cfg config.Manager, log *slog.Logger) ([]byte, error) {
	keyPath := cfg.SecretKeyPath()
	if cfg.SecretKey != nil {
		if _, err := os.Lstat(keyPath); err == nil {
			log.Warn("ignoring the key file in the data directory: STACKBELAY_SECRET_KEY or STACKBELAY_SECRET_KEY_FILE is set",
				"path", keyPath)
		}
		return cfg.SecretKey, nil
	}

	_, err := os.Stat(cfg.DBPath())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("checking database: %w", err)
	}
	freshInstall := err != nil
	key, _, err := secrets.LoadOrCreateKeyFile(keyPath, freshInstall, log)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("no secret key: %s does not exist, but the database %s does; "+
			"restore the key file or set STACKBELAY_SECRET_KEY_FILE (a new key could not decrypt the stored credentials)",
			keyPath, cfg.DBPath())
	}
	if err != nil {
		return nil, err
	}
	return key, nil
}

// keySourceName names where the secret key came from, for error messages.
func keySourceName(cfg config.Manager) string {
	if cfg.SecretKey != nil {
		return "STACKBELAY_SECRET_KEY / STACKBELAY_SECRET_KEY_FILE"
	}
	return cfg.SecretKeyPath()
}

// syncStacks mirrors the discovered stacks into the database and returns
// their names, sorted.
func syncStacks(ctx context.Context, root string, st *store.Store) ([]string, error) {
	found, err := stacks.Discover(root)
	if err != nil {
		return nil, fmt.Errorf("discovering stacks: %w", err)
	}
	names := make([]string, 0, len(found))
	for _, s := range found {
		names = append(names, s.Name)
	}
	slices.Sort(names)
	if err := st.SyncStacks(ctx, names); err != nil {
		return nil, err
	}
	return names, nil
}

// rediscoverInterval is how often the manager repeats stack discovery.
const rediscoverInterval = time.Minute

// rediscoverStacks repeats discovery until ctx is done (issue #53), so
// stack directories added or removed while the manager runs show up
// without a restart. last is the result of the previous discovery.
func rediscoverStacks(ctx context.Context, root string, st *store.Store, log *slog.Logger, last []string) {
	ticker := time.NewTicker(rediscoverInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			last = rediscoverOnce(ctx, root, st, log, last)
		}
	}
}

// rediscoverOnce runs one discovery and logs what changed since last. A
// failed scan changes nothing, so an unreadable STACKS_ROOT does not mark
// every stack missing.
func rediscoverOnce(ctx context.Context, root string, st *store.Store, log *slog.Logger, last []string) []string {
	names, err := syncStacks(ctx, root, st)
	if err != nil {
		log.Warn("rediscovering stacks", "error", err)
		return last
	}
	added := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return slices.Contains(last, n) })
	removed := slices.DeleteFunc(slices.Clone(last), func(n string) bool { return slices.Contains(names, n) })
	if len(added) > 0 || len(removed) > 0 {
		log.Info("stacks changed", "added", added, "removed", removed)
	}
	return names
}

// cleanupSessions deletes expired sessions once an hour until ctx is done.
func cleanupSessions(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := st.DeleteExpiredSessions(ctx, time.Now())
			if err != nil && ctx.Err() == nil {
				log.Warn("deleting expired sessions", "error", err)
			} else if n > 0 {
				log.Info("deleted expired sessions", "count", n)
			}
		}
	}
}

// proxyPolicy returns a ConnPolicyFunc for the PROXY protocol listener
// (issue #62). Connections from trusted IPs may send PROXY headers (USE:
// parsed if present, not required); all other connections are accepted but
// their PROXY headers are ignored (IGNORE). An empty trusted list ignores
// PROXY headers from everyone.
func proxyPolicy(trusted []net.IPNet, log *slog.Logger) proxyproto.ConnPolicyFunc {
	return func(opts proxyproto.ConnPolicyOptions) (proxyproto.Policy, error) {
		upstream, ok := opts.Upstream.(*net.TCPAddr)
		if !ok {
			return proxyproto.IGNORE, nil
		}
		for _, ipnet := range trusted {
			if ipnet.Contains(upstream.IP) {
				return proxyproto.USE, nil
			}
		}
		return proxyproto.IGNORE, nil
	}
}

// newDispatcher builds the job dispatcher. It inspects the manager's own
// container (if it runs in one) to find the host side of its mounts.
func newDispatcher(ctx context.Context, cfg config.Manager, st *store.Store, snaps dispatch.SnapshotRefresher,
	log *slog.Logger) (*dispatch.Dispatcher, error) {
	cli := &docker.CLI{}
	var self *docker.SelfInfo
	if mountinfo, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
		if id := docker.OwnContainerID(mountinfo); id != "" {
			ictx, cancel := context.WithTimeout(ctx, 10*time.Second)
			info, err := cli.InspectSelf(ictx, id)
			cancel()
			if err != nil {
				return nil, fmt.Errorf("inspecting the manager container (is the Docker socket mounted?): %w", err)
			}
			self = &info
		}
	}
	tpl, err := dispatch.NewTemplate(dispatch.TemplateConfig{
		WorkerImage: cfg.WorkerImage, StacksRoot: cfg.StacksRoot, JobsDir: cfg.JobsDir(),
		DataDir: cfg.DataDir, SecretKeyFile: cfg.SecretKeyFile,
		Hostname: cfg.Hostname, LogLevel: cfg.LogLevel.String(), JobTimeout: cfg.JobTimeout,
		DowntimeTimeout: cfg.DowntimeTimeout, LockWait: cfg.LockWait.String(),
	}, self)
	if err != nil {
		return nil, err
	}
	for _, c := range tpl.InheritCollisions {
		log.Warn("manager mount not inherited by workers (collides with a standard worker mount)", "mount", c)
	}
	log.Info("worker template", "image", tpl.Image, "jobs_mount", tpl.Jobs.Type+":"+tpl.Jobs.Source+"/"+tpl.Jobs.SubPath,
		"docker_socket", tpl.Socket, "inherited_mounts", len(tpl.Inherited), "max_jobs", cfg.MaxJobs, "max_downtimes", cfg.MaxDowntimes, "job_timeout", cfg.JobTimeout.String(),
		"downtime_timeout", cfg.DowntimeTimeout.String(), "lock_wait", cfg.LockWait.String())
	return &dispatch.Dispatcher{
		Store: st, Docker: cli, Template: tpl, JobsDir: cfg.JobsDir(), Snapshots: snaps,
		Logger: log, MaxRunning: cfg.MaxJobs, MaxDowntimes: cfg.MaxDowntimes, CleanupImageMinAge: cfg.CleanupImageMinAge,
		LogRetention:  cfg.JobLogRetention,
		AllowNoBackup: cfg.AllowNoBackup,
	}, nil
}
