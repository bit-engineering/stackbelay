package snapshot

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// The reflink engine. The walk and restore logic runs on
// every host with an injected byte-copy clone; the tests
// needing the real FICLONE ioctl skip on hosts without a supporting
// filesystem (ext4) — the CI loopback job covers them on btrfs.

// byteCopy is the injected clone of the engine tests: a plain byte
// copy, so the walk logic runs on filesystems without FICLONE support.
func byteCopy(dst, src *os.File) error {
	_, err := io.Copy(dst, src)
	return err
}

// failClone is the injected clone that always fails, like FICLONE does
// on an unsupported filesystem (EXDEV).
func failClone(dst, src *os.File) error {
	return unix.EXDEV
}

func TestReflinkSupportedFS(t *testing.T) {
	dir := t.TempDir()
	if got := ReflinkSupportedFS(dir); got != reflinkFSSupported(dir) {
		t.Errorf("ReflinkSupportedFS(%s) = %t", dir, got)
	}
	if ReflinkSupportedFS(filepath.Join(dir, "does-not-exist")) {
		t.Error("ReflinkSupportedFS on a missing path = true")
	}
}

// reflinkFSSupported is the test's own view of the host filesystem: the
// magic numbers of btrfs/XFS/OCFS2.
func reflinkFSSupported(dir string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return false
	}
	switch st.Type {
	case fsMagicBtrfs, fsMagicXFS, fsMagicOCFS2:
		return true
	}
	return false
}

func TestReflinkProbe(t *testing.T) {
	dir := t.TempDir()
	err := (Engine{}).Probe(dir)
	if reflinkFSSupported(dir) {
		if err != nil {
			t.Fatalf("Probe on a supporting filesystem: %v", err)
		}
		// The probe leaves nothing behind but the snapshot directory.
		entries, _ := os.ReadDir(Dir(dir))
		if len(entries) != 0 {
			t.Errorf("probe left files behind: %v", entries)
		}
	} else if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("Probe on an unsupported filesystem = %v", err)
	}
}

// TestReflinkProbeInjected runs both probe outcomes on every host.
func TestReflinkProbeInjected(t *testing.T) {
	dir := t.TempDir()
	if err := (Engine{clone: failClone}).Probe(dir); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("Probe with a failing clone = %v", err)
	}
	if err := (Engine{clone: byteCopy}).Probe(dir); err != nil {
		t.Fatalf("Probe with a byte-copy clone: %v", err)
	}
	// The probe leaves nothing behind but the snapshot directory.
	entries, _ := os.ReadDir(Dir(dir))
	if len(entries) != 0 {
		t.Errorf("probe left files behind: %v", entries)
	}
}

// writeStack builds a small stack directory: files, a subdirectory, a
// symlink.
func writeStack(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "data", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"compose.yml":     "services: {}\n",
		"data/db.bin":     "database contents",
		"data/sub/notes":  "notes\n",
		"data/.hidden":    "hidden\n",
		"data/sub/deep":   "deep\n",
		"plain.txt":       "plain\n",
		"data/sub/empty ": "trailing space name\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("plain.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
}

func TestReflinkCopyRestore(t *testing.T) {
	// The walk and restore logic on any filesystem: the clone is an
	// injected byte copy.
	testReflinkCopyRestore(t, Engine{clone: byteCopy})
}

func TestReflinkCopyRestoreFICLONE(t *testing.T) {
	// The real FICLONE ioctl, on supporting hosts only; the CI
	// loopback job runs this on a btrfs image.
	if !reflinkFSSupported(t.TempDir()) {
		t.Skip("host filesystem does not support reflink copies")
	}
	testReflinkCopyRestore(t, Engine{})
}

func testReflinkCopyRestore(t *testing.T, eng Engine) {
	t.Helper()
	dir := t.TempDir()
	stack := filepath.Join(dir, "stack")
	if err := os.Mkdir(stack, 0o755); err != nil {
		t.Fatal(err)
	}
	writeStack(t, stack)
	ctx := context.Background()

	if err := eng.Copy(ctx, stack); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	snap := filepath.Join(Dir(stack), ReflinkDirName)
	if info, err := os.Stat(snap); err != nil || !info.IsDir() {
		t.Fatalf("snapshot directory: %v", err)
	}
	// The snapshot mirrors the stack (spot checks).
	for _, rel := range []string{"compose.yml", "data/db.bin", "data/sub/deep", "link"} {
		if _, err := os.Lstat(filepath.Join(snap, rel)); err != nil {
			t.Errorf("snapshot lacks %s: %v", rel, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(snap, DirName)); !os.IsNotExist(err) {
		t.Error("snapshot contains the snapshot directory itself")
	}
	// Ownership is carried into the snapshot (spot checks).
	for _, rel := range []string{"compose.yml", "data/db.bin", "link"} {
		srcInfo, err1 := os.Lstat(filepath.Join(stack, rel))
		snpInfo, err2 := os.Lstat(filepath.Join(snap, rel))
		if err1 != nil || err2 != nil {
			t.Errorf("stat %s: %v %v", rel, err1, err2)
			continue
		}
		su, sg := ownerOf(srcInfo)
		nu, ng := ownerOf(snpInfo)
		if su != nu || sg != ng {
			t.Errorf("snapshot %s owner %d:%d, source %d:%d", rel, nu, ng, su, sg)
		}
	}
	// No temporary directory is left behind.
	entries, _ := os.ReadDir(Dir(stack))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("temporary directory left behind: %s", e.Name())
		}
	}

	// Change the stack: modify a file, add an extra, remove one, and keep
	// an excluded path.
	if err := os.WriteFile(filepath.Join(stack, "compose.yml"), []byte("services: {changed: {}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stack, "extra.txt"), []byte("extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(stack, "plain.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stack, "carry"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stack, "carry", "job"), []byte("job\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := eng.Restore(ctx, stack, []string{"carry"}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	// The stack matches the snapshot again.
	if got, _ := os.ReadFile(filepath.Join(stack, "compose.yml")); string(got) != "services: {}\n" {
		t.Errorf("compose.yml not restored: %q", got)
	}
	if _, err := os.Lstat(filepath.Join(stack, "plain.txt")); err != nil {
		t.Errorf("plain.txt not restored: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(stack, "extra.txt")); !os.IsNotExist(err) {
		t.Error("extra.txt not removed")
	}
	if got, _ := os.ReadFile(filepath.Join(stack, "carry", "job")); string(got) != "job\n" {
		t.Errorf("excluded carry directory touched: %q", got)
	}
	if target, err := os.Readlink(filepath.Join(stack, "link")); err != nil || target != "plain.txt" {
		t.Errorf("symlink not restored: %q, %v", target, err)
	}
	// The restore brings the recorded ownership back (spot checks).
	for _, rel := range []string{"compose.yml", "plain.txt", "link"} {
		snpInfo, err1 := os.Lstat(filepath.Join(snap, rel))
		gotInfo, err2 := os.Lstat(filepath.Join(stack, rel))
		if err1 != nil || err2 != nil {
			t.Errorf("stat %s: %v %v", rel, err1, err2)
			continue
		}
		wu, wg := ownerOf(snpInfo)
		gu, gg := ownerOf(gotInfo)
		if wu != gu || wg != gg {
			t.Errorf("restored %s owner %d:%d, snapshot %d:%d", rel, gu, gg, wu, wg)
		}
	}
	// The snapshot itself is untouched by the restore.
	if _, err := os.Lstat(filepath.Join(snap, "compose.yml")); err != nil {
		t.Errorf("snapshot damaged by restore: %v", err)
	}

	if err := Cleanup(stack); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Lstat(Dir(stack)); !os.IsNotExist(err) {
		t.Error("snapshot directory still exists after cleanup")
	}
}

func TestReflinkCopyUnsupported(t *testing.T) {
	// The real engine on a host without FICLONE support.
	if reflinkFSSupported(t.TempDir()) {
		t.Skip("host filesystem supports reflink copies")
	}
	testReflinkCopyFails(t, Engine{})
}

// TestReflinkCopyCloneFails runs the copy failure path on every host:
// an injected failing clone.
func TestReflinkCopyCloneFails(t *testing.T) {
	testReflinkCopyFails(t, Engine{clone: failClone})
}

func testReflinkCopyFails(t *testing.T, eng Engine) {
	t.Helper()
	dir := t.TempDir()
	stack := filepath.Join(dir, "stack")
	if err := os.Mkdir(stack, 0o755); err != nil {
		t.Fatal(err)
	}
	writeStack(t, stack)
	err := eng.Copy(context.Background(), stack)
	if err == nil {
		t.Fatal("Copy with a failing clone succeeded")
	}
	// A failed copy publishes nothing and leaves no temporary directory.
	if _, err := os.Lstat(filepath.Join(Dir(stack), ReflinkDirName)); !os.IsNotExist(err) {
		t.Error("failed copy published a snapshot")
	}
	entries, _ := os.ReadDir(Dir(stack))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("temporary directory left behind: %s", e.Name())
		}
	}
}

// TestReflinkCopyBoundary needs a nested mount inside the stack directory;
// it runs only as root and skips when mounting is not permitted.
func TestReflinkCopyBoundary(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("need root to mount a nested filesystem")
	}
	dir := t.TempDir()
	stack := filepath.Join(dir, "stack")
	if err := os.MkdirAll(filepath.Join(stack, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeStack(t, stack)
	nested := filepath.Join(stack, "data", "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("tmpfs", nested, "tmpfs", 0, "size=4k"); err != nil {
		t.Skipf("mounting a nested tmpfs not permitted: %v", err)
	}
	defer func() { _ = unix.Unmount(nested, 0) }()
	if err := os.WriteFile(filepath.Join(nested, "foreign"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The clone is an injected byte copy: the boundary check runs
	// before any clone and needs no FICLONE support.
	err := (Engine{clone: byteCopy}).Copy(context.Background(), stack)
	if err == nil || !strings.Contains(err.Error(), "filesystem boundary") {
		t.Fatalf("Copy across a nested mount = %v, want a boundary error", err)
	}
	if _, err := os.Lstat(filepath.Join(Dir(stack), ReflinkDirName)); !os.IsNotExist(err) {
		t.Error("boundary failure published a snapshot")
	}
}

func TestRetained(t *testing.T) {
	dir := t.TempDir()
	if got := Retained(dir); got != "" {
		t.Fatalf("Retained without a snapshot = %q", got)
	}
	if err := os.MkdirAll(Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(Dir(dir), TarFile), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := Retained(dir); got != filepath.Join(Dir(dir), TarFile) {
		t.Errorf("Retained with a tar file = %q", got)
	}
	if err := os.Remove(filepath.Join(Dir(dir), TarFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(Dir(dir), ReflinkDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := Retained(dir); got != filepath.Join(Dir(dir), ReflinkDirName) {
		t.Errorf("Retained with a reflink directory = %q", got)
	}
}
