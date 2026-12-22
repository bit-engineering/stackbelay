package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/bit-engineering/stackbelay/internal/docker"
)

// FileLogPiper pipes the live container logs of a stack to a file in the
// job directory (issue #61). It runs "docker compose logs --follow
// --tail 20" in a goroutine, reconnecting when the stream ends (e.g.,
// containers are stopped and recreated mid-job).
type FileLogPiper struct {
	Docker docker.Client
	Path   string // full path to container-logs.txt in the job directory
	Logger *slog.Logger

	mu      sync.Mutex
	cancel  context.CancelFunc
	done    chan struct{}
	started bool
}

// Start implements ContainerLogPiper. It begins piping logs from the stack
// in dir to the file, in a goroutine. A second call is a no-op.
func (p *FileLogPiper) Start(ctx context.Context, dir string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started {
		return
	}
	p.started = true

	ctx, p.cancel = context.WithCancel(ctx)
	p.done = make(chan struct{})
	go p.run(ctx, dir)
}

// Stop implements ContainerLogPiper. It cancels the piping and waits for
// the goroutine to finish.
func (p *FileLogPiper) Stop() {
	p.mu.Lock()
	cancel, done := p.cancel, p.done
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// run is the goroutine that pipes logs to the file, reconnecting when the
// stream ends. It appends to the file so that reconnections continue where
// the previous stream left off.
func (p *FileLogPiper) run(ctx context.Context, dir string) {
	defer close(p.done)

	log := p.Logger
	if log == nil {
		log = slog.Default()
	}

	f, err := os.OpenFile(p.Path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		log.Error("opening container logs file", "path", p.Path, "error", err)
		return
	}
	defer f.Close()
	if err := MatchDirOwner(p.Path); err != nil {
		log.Warn("setting owner of container logs file", "error", err)
	}

	for ctx.Err() == nil {
		err := p.Docker.FollowLogs(ctx, dir, 20, time.Time{}, func(line docker.LogLine) error {
			// Write the compose log line as "docker compose logs
			// --timestamps" prints it: "container | <time> text", so the
			// job page can parse it like the live view (docker.ParseLogLine).
			// Lines without a container (compose's own messages) are
			// written as-is.
			if line.Container != "" {
				if !line.Time.IsZero() {
					_, err := fmt.Fprintf(f, "%s | %s %s\n", line.Container, line.Time.UTC().Format(time.RFC3339Nano), line.Text)
					return err
				}
				_, err := fmt.Fprintf(f, "%s | %s\n", line.Container, line.Text)
				return err
			}
			_, err := fmt.Fprintf(f, "%s\n", line.Text)
			return err
		})
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			log.Warn("container log pipe ended; reconnecting", "error", err)
		}
		// Brief pause before reconnecting, so a tight error loop does not
		// spin.
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}
