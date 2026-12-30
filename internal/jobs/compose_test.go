package jobs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bit-engineering/stackbelay/internal/docker"
)

const newCompose = "services:\n  app:\n    image: nginx:1.27\n"

// composeOpts returns options that apply newCompose to e's stack.
func composeOpts(t *testing.T, e *env, backup bool) ComposeApplyOptions {
	t.Helper()
	current, err := os.ReadFile(e.stack.ComposeFile)
	if err != nil {
		t.Fatal(err)
	}
	return ComposeApplyOptions{Content: []byte(newCompose), BaseSHA256: SHA256Hex(current), Backup: backup,
		PreviousCopy: filepath.Join(t.TempDir(), "compose.previous")}
}

func readCompose(t *testing.T, e *env) string {
	t.Helper()
	b, err := os.ReadFile(e.stack.ComposeFile)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestComposeApply(t *testing.T) {
	e := newEnv(t)
	if err := os.Chmod(e.stack.ComposeFile, 0o640); err != nil {
		t.Fatal(err)
	}
	original := readCompose(t, e)
	// The new file keeps app and db, drops "tool" and adds "worker"; "never"
	// was already defined but has no container (added while the stack was
	// stopped), so it is started too.
	e.docker.servicesAfter = []docker.ServiceState{{Name: "app"}, {Name: "db"}, {Name: "never"}, {Name: "worker"}}
	opts := composeOpts(t, e, true)
	res, err := e.p.ComposeApply(context.Background(), e.stack, opts)
	if err != nil {
		t.Fatal(err)
	}
	assertCalls(t, e.calls.list(), []string{
		"restic.CheckRepo", "docker.Services",
		"restic.Backup tag=pre-stop parent= host=host-a", "docker.Stop",
		"restic.Backup tag=final parent=snap-pre-stop host=host-a",
		"docker.Services", // services of the new file
		"docker.Up app,db,never,worker",
		"docker.WaitHealthy",
		"docker.Services", // state-delta capture (issue #70)
		"docker.Services", // images after the change
	})
	if res.Snapshot != "snap-final" || res.RolledBack {
		t.Fatalf("result %+v", res)
	}
	if got := readCompose(t, e); got != newCompose {
		t.Fatalf("compose file %q", got)
	}
	if info, _ := os.Stat(e.stack.ComposeFile); info.Mode().Perm() != 0o640 {
		t.Errorf("mode %v, want 0640", info.Mode().Perm())
	}
	if prev, _ := os.ReadFile(opts.PreviousCopy); string(prev) != original {
		t.Errorf("previous copy %q", prev)
	}
	entries, _ := os.ReadDir(e.stack.Dir)
	for _, en := range entries {
		if strings.Contains(en.Name(), ".stackbelay-") {
			t.Errorf("temporary file left: %s", en.Name())
		}
	}
}

func TestComposeApplyRefusesChangedFile(t *testing.T) {
	e := newEnv(t)
	opts := composeOpts(t, e, true)
	if err := os.WriteFile(e.stack.ComposeFile, []byte("services: {changed: {}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := e.p.ComposeApply(context.Background(), e.stack, opts)
	if err == nil || !strings.Contains(err.Error(), "was changed after it was opened") {
		t.Fatalf("err = %v", err)
	}
	assertCalls(t, e.calls.list(), []string{"restic.CheckRepo", "docker.Services"})
	if got := readCompose(t, e); got != "services: {changed: {}}\n" {
		t.Fatalf("compose file %q", got)
	}
}

func TestComposeApplyStoppedStack(t *testing.T) {
	e := newEnv(t)
	e.docker.services = []docker.ServiceState{{Name: "app", State: "exited", ContainerID: "c1"}}
	_, err := e.p.ComposeApply(context.Background(), e.stack, composeOpts(t, e, true))
	if err != nil {
		t.Fatal(err)
	}
	// One snapshot of the stopped stack, the new file, nothing started.
	assertCalls(t, e.calls.list(), []string{"restic.CheckRepo", "docker.Services",
		"restic.Backup tag=final parent= host=host-a"})
	if got := readCompose(t, e); got != newCompose {
		t.Fatalf("compose file %q", got)
	}
}

func TestComposeApplyRollback(t *testing.T) {
	e := rollbackEnv(t)
	e.docker.upFailures = 1
	res, err := e.p.ComposeApply(context.Background(), e.stack, composeOpts(t, e, true))
	if err == nil || !res.RolledBack || !strings.Contains(err.Error(), "compose-apply failed and was rolled back") {
		t.Fatalf("result %+v, err %v", res, err)
	}
	// The restored snapshot brings back the compose file of the backup.
	if got := readCompose(t, e); got != "services:\n  app: {}\n" {
		t.Fatalf("compose file after rollback %q", got)
	}
	assertNoSideDirs(t, e)
}

func TestComposeApplyWithoutBackup(t *testing.T) {
	tests := []struct {
		name      string
		setup     func(e *env)
		wantErr   string
		wantCalls []string
		wantFile  string
	}{
		{"success", nil, "", []string{"docker.Services", "docker.Stop", "docker.Services", "docker.Up app,db,never", "docker.WaitHealthy",
			"docker.Services", "docker.Services"}, newCompose},
		// Issue #70: the health wait fails and a new problem appears
		// (app unhealthy after, fine before) — continue-without has no
		// rollback point: loud failure.
		{"unhealthy: not rolled back", func(e *env) {
			e.docker.failOn["WaitHealthy"] = errBoom
			e.docker.afterUp = append([]docker.ServiceState(nil), e.docker.services...)
			e.docker.afterUp[0].Health = "unhealthy"
		}, "not rolled back (continue-without)",
			[]string{"docker.Services", "docker.Stop", "docker.Services", "docker.Up app,db,never", "docker.WaitHealthy",
				"docker.Services"}, newCompose},
		{"stop fails: old containers restart, file unchanged", func(e *env) { e.docker.failOn["Stop"] = errBoom }, "stopping stack",
			[]string{"docker.Services", "docker.Stop", "docker.Start app,db", "docker.WaitHealthy"}, "services:\n  app: {}\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			if tt.setup != nil {
				tt.setup(e)
			}
			_, err := e.p.ComposeApply(context.Background(), e.stack, composeOpts(t, e, false))
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatal(err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			assertCalls(t, e.calls.list(), tt.wantCalls)
			if got := readCompose(t, e); got != tt.wantFile {
				t.Fatalf("compose file %q", got)
			}
		})
	}
}

func TestServicesAfterEdit(t *testing.T) {
	// withContainer: the service has a container (running or not).
	svc := func(name string, withContainer bool) docker.ServiceState {
		s := docker.ServiceState{Name: name}
		if withContainer {
			s.ContainerID = "c-" + name
		}
		return s
	}
	tests := []struct {
		name          string
		before, after []docker.ServiceState
		running       []string
		start, verify []string
	}{
		{
			name:    "kept, removed, new; a stopped container stays stopped",
			before:  []docker.ServiceState{svc("app", true), svc("db", true), svc("job", true)},
			after:   []docker.ServiceState{svc("app", true), svc("job", true), svc("cache", false)},
			running: []string{"app", "db"},
			start:   []string{"app", "cache"}, verify: []string{"app"},
		},
		{
			// Added to the file while the stack was stopped: defined, but
			// no container yet. Must be started with the next apply.
			name:    "defined without a container counts as new",
			before:  []docker.ServiceState{svc("db", true), svc("frontend", true), svc("frpc", false), svc("caddy", false)},
			after:   []docker.ServiceState{svc("db", true), svc("frontend", true), svc("frpc", false), svc("caddy", false)},
			running: []string{"db", "frontend"},
			start:   []string{"db", "frontend", "frpc", "caddy"}, verify: []string{"db", "frontend"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, verify := servicesAfterEdit(tt.before, tt.after, tt.running)
			if !reflect.DeepEqual(start, tt.start) || !reflect.DeepEqual(verify, tt.verify) {
				t.Fatalf("start %v, verify %v; want %v, %v", start, verify, tt.start, tt.verify)
			}
		})
	}
}

func TestComposeApplyRejectsBadSize(t *testing.T) {
	e := newEnv(t)
	for _, opts := range []ComposeApplyOptions{
		{Content: nil},
		{Content: make([]byte, MaxComposeBytes+1)},
		{EnvContent: make([]byte, MaxComposeBytes+1)},
	} {
		if _, err := e.p.ComposeApply(context.Background(), e.stack, opts); err == nil {
			t.Errorf("options %+v accepted", opts)
		}
	}
	if len(e.calls.list()) != 0 {
		t.Fatal("stack touched")
	}
}

// envOpts returns options that apply only a new .env to e's stack; the
// base checksum is that of the current .env, or "" when there is none.
func envOpts(t *testing.T, e *env, content string, backup bool) ComposeApplyOptions {
	t.Helper()
	current, existed, err := readStackEnv(filepath.Join(e.stack.Dir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	var base string
	if existed {
		base = SHA256Hex(current)
	}
	return ComposeApplyOptions{EnvContent: []byte(content), EnvBaseSHA256: base, Backup: backup,
		EnvPreviousCopy: filepath.Join(t.TempDir(), "env.previous")}
}

func readEnv(t *testing.T, e *env) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.stack.Dir, ".env"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

// Only the .env changes (issue #71): the compose file stays untouched and
// the running services are recreated with the new environment.
func TestComposeApplyEnvOnly(t *testing.T) {
	e := newEnv(t)
	if err := os.WriteFile(filepath.Join(e.stack.Dir, ".env"), []byte("TAG=old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	original := readCompose(t, e)
	opts := envOpts(t, e, "TAG=new\n", true)
	res, err := e.p.ComposeApply(context.Background(), e.stack, opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Snapshot != "snap-final" || res.RolledBack {
		t.Fatalf("result %+v", res)
	}
	if got := readCompose(t, e); got != original {
		t.Fatalf("compose file changed: %q", got)
	}
	if got, ok := readEnv(t, e); !ok || got != "TAG=new\n" {
		t.Fatalf(".env %q, %v", got, ok)
	}
	if prev, _ := os.ReadFile(opts.EnvPreviousCopy); string(prev) != "TAG=old\n" {
		t.Errorf("previous env copy %q", prev)
	}
	assertCalls(t, e.calls.list(), []string{
		"restic.CheckRepo", "docker.Services",
		"restic.Backup tag=pre-stop parent= host=host-a", "docker.Stop",
		"restic.Backup tag=final parent=snap-pre-stop host=host-a",
		"docker.Services", // services of the new files
		"docker.Up app,db,never",
		"docker.WaitHealthy",
		"docker.Services", // state-delta capture (issue #70)
		"docker.Services", // images after the change
	})
}

// A .env that did not exist when the editor opened (base "") is created
// with mode 0600.
func TestComposeApplyCreateEnv(t *testing.T) {
	e := newEnv(t)
	if _, err := e.p.ComposeApply(context.Background(), e.stack,
		ComposeApplyOptions{EnvContent: []byte("TAG=new\n"), Backup: true}); err != nil {
		t.Fatal(err)
	}
	if got, ok := readEnv(t, e); !ok || got != "TAG=new\n" {
		t.Fatalf(".env %q, %v", got, ok)
	}
	if info, _ := os.Stat(filepath.Join(e.stack.Dir, ".env")); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", info.Mode().Perm())
	}
}

func TestComposeApplyRefusesCreatedEnv(t *testing.T) {
	e := newEnv(t)
	// The editor saw no .env (base ""), but one exists by now.
	if err := os.WriteFile(filepath.Join(e.stack.Dir, ".env"), []byte("TAG=other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := e.p.ComposeApply(context.Background(), e.stack,
		ComposeApplyOptions{EnvContent: []byte("TAG=new\n"), Backup: true})
	if err == nil || !strings.Contains(err.Error(), ".env was created after it was opened") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := readEnv(t, e); got != "TAG=other\n" {
		t.Fatalf(".env %q", got)
	}
	assertCalls(t, e.calls.list(), []string{"restic.CheckRepo", "docker.Services"})
}

func TestComposeApplyRefusesChangedEnv(t *testing.T) {
	e := newEnv(t)
	if err := os.WriteFile(filepath.Join(e.stack.Dir, ".env"), []byte("TAG=old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	opts := envOpts(t, e, "TAG=new\n", true)
	if err := os.WriteFile(filepath.Join(e.stack.Dir, ".env"), []byte("TAG=other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := e.p.ComposeApply(context.Background(), e.stack, opts)
	if err == nil || !strings.Contains(err.Error(), ".env was changed after it was opened") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := readEnv(t, e); got != "TAG=other\n" {
		t.Fatalf(".env %q", got)
	}
}

// Both files change together: one job writes both and starts the stack
// once.
func TestComposeApplyBothFiles(t *testing.T) {
	e := newEnv(t)
	if err := os.WriteFile(filepath.Join(e.stack.Dir, ".env"), []byte("TAG=old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	composeCurrent, _ := os.ReadFile(e.stack.ComposeFile)
	opts := envOpts(t, e, "TAG=new\n", true)
	opts.Content = []byte(newCompose)
	opts.BaseSHA256 = SHA256Hex(composeCurrent)
	if _, err := e.p.ComposeApply(context.Background(), e.stack, opts); err != nil {
		t.Fatal(err)
	}
	if got := readCompose(t, e); got != newCompose {
		t.Fatalf("compose file %q", got)
	}
	if got, ok := readEnv(t, e); !ok || got != "TAG=new\n" {
		t.Fatalf(".env %q, %v", got, ok)
	}
}

func TestReadStackEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	// Missing.
	if c, existed, err := readStackEnv(path); err != nil || existed || c != nil {
		t.Fatalf("missing: %q %v %v", c, existed, err)
	}
	// Regular file.
	if err := os.WriteFile(path, []byte("A=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if c, existed, err := readStackEnv(path); err != nil || !existed || string(c) != "A=1\n" {
		t.Fatalf("regular: %q %v %v", c, existed, err)
	}
	// A symlink counts as existing without content, so the checksum
	// comparison fails and the job refuses it.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "elsewhere"), path); err != nil {
		t.Fatal(err)
	}
	if c, existed, err := readStackEnv(path); err != nil || !existed || c != nil {
		t.Fatalf("symlink: %q %v %v", c, existed, err)
	}
}

func TestWriteStackEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	// Create a missing file with mode 0600.
	if err := writeStackEnv(path, []byte("A=1\n"), false); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "A=1\n" {
		t.Fatalf("content %q", b)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", info.Mode().Perm())
	}
	// A create refuses a path that appeared in the meantime (O_EXCL).
	if err := writeStackEnv(path, []byte("B=2\n"), false); err == nil {
		t.Fatal("create over an existing file accepted")
	}
	// A replace keeps the mode.
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := writeStackEnv(path, []byte("B=2\n"), true); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "B=2\n" {
		t.Fatalf("content %q", b)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o640 {
		t.Errorf("mode %v, want 0640", info.Mode().Perm())
	}
	// A symlink is refused, for a replace and for a create.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "elsewhere"), path); err != nil {
		t.Fatal(err)
	}
	if err := writeStackEnv(path, []byte("C=3\n"), true); err == nil {
		t.Fatal("replace of a symlink accepted")
	}
	if err := writeStackEnv(path, []byte("C=3\n"), false); err == nil {
		t.Fatal("create over a symlink accepted")
	}
}

// A failed apply restores the files it already wrote: the replaced file
// gets its old content back, a created file is removed.
func TestRestoreWrittenFiles(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "compose.yml")
	created := filepath.Join(dir, ".env")
	if err := os.WriteFile(existing, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := replaceFile(existing, []byte("new\n")); err != nil {
		t.Fatal(err)
	}
	if err := writeStackEnv(created, []byte("A=1\n"), false); err != nil {
		t.Fatal(err)
	}
	written := []writtenFile{{existing, []byte("old\n"), true}, {created, nil, false}}
	if err := restoreWrittenFiles(written); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(existing); string(b) != "old\n" {
		t.Fatalf("compose file %q", b)
	}
	if _, err := os.Lstat(created); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf(".env still exists: %v", err)
	}
}
