package jobs

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bit-engineering/stackbelay/internal/docker"
)

// fakeFollowDocker is a docker.Client that emits a fixed set of log lines
// and then blocks until the context is done.
type fakeFollowDocker struct {
	*fakeDocker
	lines []docker.LogLine
}

func (f *fakeFollowDocker) FollowLogs(ctx context.Context, dir string, tailLines int, since time.Time, fn func(docker.LogLine) error) error {
	f.calls.add("docker.FollowLogs")
	for _, l := range f.lines {
		if err := fn(l); err != nil {
			return err
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestFileLogPiper(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, ContainerLogsFile)

	calls := &calls{}
	fd := &fakeFollowDocker{
		fakeDocker: &fakeDocker{calls: calls},
		lines: []docker.LogLine{
			{Container: "app-1", Text: "2026-01-01T00:00:00Z starting"},
			{Container: "app-1", Text: "2026-01-01T00:00:01Z ready"},
			// A line with its compose timestamp (--timestamps): the
			// piper writes it back so the job page can show it.
			{Container: "app-1", Time: time.Date(2026, 1, 1, 0, 0, 2, 0, time.UTC), Text: "with time"},
			{Container: "", Text: "compose message"},
		},
	}

	p := &FileLogPiper{Docker: fd, Path: path}
	ctx, cancel := context.WithCancel(context.Background())
	p.Start(ctx, "/stack")

	// Second Start is a no-op.
	p.Start(ctx, "/stack")

	// Give the goroutine time to write the lines.
	time.Sleep(50 * time.Millisecond)
	p.Stop()
	cancel()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading log file: %v", err)
	}
	got := string(data)
	want := "app-1 | 2026-01-01T00:00:00Z starting\n" +
		"app-1 | 2026-01-01T00:00:01Z ready\n" +
		"app-1 | 2026-01-01T00:00:02Z with time\n" +
		"compose message\n"
	if got != want {
		t.Errorf("log file content:\n got: %q\nwant: %q", got, want)
	}

	// FollowLogs must have been called exactly once (second Start was a no-op).
	n := 0
	for _, c := range calls.list() {
		if c == "docker.FollowLogs" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("FollowLogs called %d times, want 1", n)
	}
}

func TestFileLogPiperStopWithoutStart(t *testing.T) {
	t.Parallel()

	p := &FileLogPiper{Path: filepath.Join(t.TempDir(), ContainerLogsFile)}
	// Stop without Start must not panic or block.
	p.Stop()
}
