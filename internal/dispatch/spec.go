package dispatch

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
	"github.com/bit-engineering/stackbelay/internal/jobs"
	"github.com/bit-engineering/stackbelay/internal/restic"
	"github.com/bit-engineering/stackbelay/internal/rollback"
	"github.com/bit-engineering/stackbelay/internal/snapshot"
	"github.com/bit-engineering/stackbelay/internal/stacks"
	"github.com/bit-engineering/stackbelay/internal/store"
)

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
