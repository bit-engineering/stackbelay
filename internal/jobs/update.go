package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/snapshot"
	"github.com/bit-engineering/stackbelay/internal/stacks"
)

// UpdateOptions control an update job.
type UpdateOptions struct {
	// Methods is the ordered rollback-method chain (issue #76): the
	// manager's configuration-level selection from the stack's list,
	// walked by the worker at job start (see Pipeline.resolveMethod).
	// Empty derives a single-entry chain from Backup — compatibility for
	// callers that only know the backup flag (the manual worker commands).
	Methods []string
	// NoBackup is the explicit confirmation that the job may run without
	// a rollback point when continue-without wins the chain (issue #77):
	// set only behind STACKBELAY_ALLOW_NO_BACKUP and the per-job
	// confirmation. Reached after an earlier entry failed at runtime,
	// continue-without runs without it — loudly.
	NoBackup bool
	// Backup derives the chain when Methods is empty: true means restic,
	// false means none — and the manual command is itself the explicit
	// confirmation.
	Backup bool
	// CarryOver is passed to the rollback restore (see
	// RestoreOptions.CarryOver).
	CarryOver string
}

// methods returns the rollback-method chain and the no-backup
// confirmation, deriving a single-entry chain from Backup when Methods is
// empty (issue #76).
func (o UpdateOptions) methods() ([]string, bool) {
	if len(o.Methods) > 0 {
		return o.Methods, o.NoBackup
	}
	if o.Backup {
		return []string{snapshot.MethodRestic}, false
	}
	return []string{snapshot.MethodNone}, true
}

// Update runs the update pipeline for a running stack (see "Update
// pipeline" in docs/architecture.md): pull the images while the stack
// runs, back up, recreate the running services and wait until they run
// and are healthy; if they do not, roll back to the final snapshot. If no
// running service gets another image (see Pipeline.newImages), the job
// ends after the pull, without snapshots and without stopping anything.
func (p *Pipeline) Update(ctx context.Context, stack stacks.Stack, opts UpdateOptions) (ChangeResult, error) {
	log := p.logger().With("stack", stack.Name, "job", "update")
	methods, noBackup := opts.methods()
	return p.runChange(ctx, stack, change{
		name: "update", methods: methods, noBackup: noBackup, carryOver: opts.CarryOver, requireRunning: true,
		prepare: func(ctx context.Context, services []docker.ServiceState, running []string) error {
			log.Info("pulling images", "services", running)
			p.phase("pulling images")
			if err := p.Docker.Pull(ctx, stack.Dir, running); err != nil {
				return fmt.Errorf("pulling images (the stack was not changed): %w", err)
			}
			changed, err := p.newImages(ctx, log, stack, services, running)
			if err != nil {
				return fmt.Errorf("comparing images (the stack was not changed): %w", err)
			}
			if len(changed) == 0 {
				log.Info("no new images: every running service already runs the image of its tag")
				return errUnchanged
			}
			log.Info("services to update", "services", changed)
			return nil
		},
		// The change is in the pulled images: "up" recreates the running
		// services with them.
		apply: func(_ context.Context, _ []docker.ServiceState, running []string) ([]string, []string, bool, error) {
			return running, running, true, nil
		},
	})
}

// newImages returns the running services that "up" would change: their
// container runs another image than the local image their compose file
// names now (after the pull), or runs another reference than the compose
// file names, e.g. a version pinned by digest by a restore or rollback
// (recreating it switches back to the tag). Services without an image in
// the compose file (built locally) do not count.
func (p *Pipeline) newImages(ctx context.Context, log *slog.Logger, stack stacks.Stack, services []docker.ServiceState,
	running []string) ([]string, error) {
	images, err := p.Docker.ConfiguredImages(ctx, stack.Dir, running)
	if err != nil {
		return nil, err
	}
	var changed []string
	for _, s := range services {
		img := images[s.Name]
		if !slices.Contains(running, s.Name) || img.Ref == "" {
			continue
		}
		switch {
		case img.ID != "" && img.ID != s.ImageID:
			log.Info("new image", "service", s.Name, "image", img.Ref)
		case s.ImageRef != "" && !docker.SameRef(s.ImageRef, img.Ref): // "nginx" = "nginx:latest" (issue #40)
			log.Info("the container runs another image reference than the compose file names (pinned by a restore?)",
				"service", s.Name, "container_image", s.ImageRef, "compose_image", img.Ref)
		default:
			continue
		}
		changed = append(changed, s.Name)
	}
	return changed, nil
}
