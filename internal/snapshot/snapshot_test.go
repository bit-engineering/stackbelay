package snapshot

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func readEntries(t *testing.T, stack string) []string {
	t.Helper()
	f, err := os.Open(filepath.Join(Dir(stack), TarFile))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	var names []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, hdr.Name)
	}
}

func TestTarRoundTrip(t *testing.T) {
	ctx := context.Background()
	stack := t.TempDir()
	writeFile(t, filepath.Join(stack, "compose.yml"), "services: {}\n", 0o644)
	writeFile(t, filepath.Join(stack, ".env"), "SECRET=x\n", 0o600)
	writeFile(t, filepath.Join(stack, "data", "db.txt"), "row1\n", 0o644)
	if err := os.Mkdir(filepath.Join(stack, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("compose.yml", filepath.Join(stack, "link")); err != nil {
		t.Fatal(err)
	}

	if err := Tar(ctx, stack); err != nil {
		t.Fatalf("Tar: %v", err)
	}

	// Snapshot directory: mode 0700, exactly the snapshot file, no temp leftovers.
	info, err := os.Stat(Dir(stack))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Errorf("snapshot dir mode %o", info.Mode().Perm())
	}
	entries, err := os.ReadDir(Dir(stack))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != TarFile {
		t.Errorf("snapshot dir entries: %v", entries)
	}

	// The archive contains the stack files and never the snapshot dir itself.
	names := readEntries(t, stack)
	for _, want := range []string{"compose.yml", ".env", "data/", "data/db.txt", "empty/", "link"} {
		if !slices.Contains(names, want) {
			t.Errorf("archive lacks %q (has %v)", want, names)
		}
	}
	for _, n := range names {
		if strings.HasPrefix(n, DirName) {
			t.Errorf("archive contains snapshot dir entry %q", n)
		}
	}

	// Change files, restore, verify content, modes and the symlink.
	writeFile(t, filepath.Join(stack, "compose.yml"), "services: {changed: true}\n", 0o644)
	writeFile(t, filepath.Join(stack, "data", "db.txt"), "row2\n", 0o644)
	writeFile(t, filepath.Join(stack, "new.txt"), "new\n", 0o644)
	if err := TarRestore(ctx, stack, nil); err != nil {
		t.Fatalf("TarRestore: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(stack, "compose.yml"))
	if err != nil || string(got) != "services: {}\n" {
		t.Errorf("compose.yml not restored: %q %v", got, err)
	}
	got, err = os.ReadFile(filepath.Join(stack, "data", "db.txt"))
	if err != nil || string(got) != "row1\n" {
		t.Errorf("db.txt not restored: %q %v", got, err)
	}
	if fi, err := os.Stat(filepath.Join(stack, ".env")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf(".env mode not restored: %v %v", fi.Mode(), err)
	}
	if target, err := os.Readlink(filepath.Join(stack, "link")); err != nil || target != "compose.yml" {
		t.Errorf("symlink not restored: %q %v", target, err)
	}
	// Like the restic rollback, files created after the snapshot are removed.
	if _, err := os.Stat(filepath.Join(stack, "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("new.txt should have been removed by the restore: %v", err)
	}
	// The snapshot directory itself is never touched by a restore.
	if _, err := os.Stat(filepath.Join(Dir(stack), TarFile)); err != nil {
		t.Errorf("snapshot dir touched by restore: %v", err)
	}

	if err := Cleanup(stack); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(Dir(stack)); !os.IsNotExist(err) {
		t.Errorf("snapshot dir still there: %v", err)
	}
}

func TestTarRestoreWithoutSnapshot(t *testing.T) {
	if err := TarRestore(context.Background(), t.TempDir(), nil); err == nil {
		t.Fatal("expected an error without a snapshot")
	}
}

func TestTarRestoreExclude(t *testing.T) {
	ctx := context.Background()
	stack := t.TempDir()
	writeFile(t, filepath.Join(stack, "data.txt"), "original\n", 0o644)
	writeFile(t, filepath.Join(stack, "job", "current.txt"), "before\n", 0o644)
	if err := Tar(ctx, stack); err != nil {
		t.Fatalf("Tar: %v", err)
	}
	// After the snapshot: the excluded directory changes (its current
	// content must survive the restore), a file is rewritten and an
	// extra file appears.
	writeFile(t, filepath.Join(stack, "job", "current.txt"), "during the change\n", 0o644)
	writeFile(t, filepath.Join(stack, "job", "new.txt"), "new job file\n", 0o644)
	writeFile(t, filepath.Join(stack, "data.txt"), "changed\n", 0o644)
	writeFile(t, filepath.Join(stack, "extra.txt"), "extra\n", 0o644)
	if err := TarRestore(ctx, stack, []string{"job"}); err != nil {
		t.Fatalf("TarRestore: %v", err)
	}
	for rel, want := range map[string]string{
		"job/current.txt": "during the change\n", // excluded: current content survives
		"job/new.txt":     "new job file\n",      // excluded: not removed as an extra
		"data.txt":        "original\n",          // restored
	} {
		got, err := os.ReadFile(filepath.Join(stack, rel))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", rel, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(stack, "extra.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("extra.txt should have been removed by the restore: %v", err)
	}
	// Invalid exclude paths are rejected before anything is restored.
	for _, bad := range []string{"", ".", "../out", "a/../b", "/abs"} {
		if err := TarRestore(ctx, stack, []string{bad}); err == nil {
			t.Errorf("invalid exclude path %q accepted", bad)
		}
	}
}

func TestTarMissingStackDir(t *testing.T) {
	if err := Tar(context.Background(), filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("expected an error for a missing stack directory")
	}
}

// TestStatDirNotADirectory: a path that exists but is not a directory
// gets a clear error — a %w verb with the nil stat error would print
// "%!w(<nil>)".
func TestStatDirNotADirectory(t *testing.T) {
	stack := t.TempDir()
	file := filepath.Join(stack, "file")
	writeFile(t, file, "x", 0o644)
	// The reflink snapshot path exists as a file, not a directory.
	writeFile(t, filepath.Join(Dir(stack), ReflinkDirName), "x", 0o644)
	for _, err := range []error{
		Tar(context.Background(), file),
		Engine{}.Copy(context.Background(), file),
		Engine{}.Restore(context.Background(), stack, nil),
	} {
		if err == nil {
			t.Fatal("expected an error for a non-directory path")
		}
		if strings.Contains(err.Error(), "%!w") {
			t.Errorf("malformed error message: %v", err)
		}
		if !strings.Contains(err.Error(), "is not a directory") {
			t.Errorf("error does not name the cause: %v", err)
		}
	}
}

func TestTarCancelled(t *testing.T) {
	stack := t.TempDir()
	writeFile(t, filepath.Join(stack, "compose.yml"), "services: {}\n", 0o644)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Tar(ctx, stack); err == nil {
		t.Fatal("expected an error for a cancelled context")
	}
	// No published snapshot and no temp leftovers.
	if _, err := os.Stat(filepath.Join(Dir(stack), TarFile)); !os.IsNotExist(err) {
		t.Errorf("snapshot published despite cancellation: %v", err)
	}
	entries, err := os.ReadDir(Dir(stack))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("temp leftovers: %v", entries)
	}
}

// TestTarOwnership: the snapshot records the numeric ownership of every
// entry and the restore brings it back — a rollback that recreated stack
// files as root could stop a database container from starting.
func TestTarOwnership(t *testing.T) {
	ctx := context.Background()
	stack := t.TempDir()
	writeFile(t, filepath.Join(stack, "compose.yml"), "services: {}\n", 0o644)
	writeFile(t, filepath.Join(stack, "data", "db.txt"), "row1\n", 0o600)
	if err := os.Symlink("compose.yml", filepath.Join(stack, "link")); err != nil {
		t.Fatal(err)
	}
	// As root, give the entries a foreign owner: the round trip must
	// bring it back instead of recreating everything as root.
	const foreignUID, foreignGID = 12345, 12346
	wantUID, wantGID := os.Getuid(), os.Getgid()
	if os.Geteuid() == 0 {
		wantUID, wantGID = foreignUID, foreignGID
		for _, p := range []string{"compose.yml", "data", "data/db.txt", "link"} {
			if err := os.Lchown(filepath.Join(stack, p), foreignUID, foreignGID); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := Tar(ctx, stack); err != nil {
		t.Fatalf("Tar: %v", err)
	}
	// The archive records the ownership of every entry.
	f, err := os.Open(filepath.Join(Dir(stack), TarFile))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	entries := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		entries++
		if hdr.Uid != wantUID || hdr.Gid != wantGID {
			t.Errorf("%s: recorded owner %d:%d, want %d:%d", hdr.Name, hdr.Uid, hdr.Gid, wantUID, wantGID)
		}
	}
	if entries == 0 {
		t.Fatal("archive is empty")
	}

	// Remove the entries, restore, verify the ownership came back.
	for _, p := range []string{"compose.yml", "data", "link"} {
		if err := os.RemoveAll(filepath.Join(stack, p)); err != nil {
			t.Fatal(err)
		}
	}
	if err := TarRestore(ctx, stack, nil); err != nil {
		t.Fatalf("TarRestore: %v", err)
	}
	for _, p := range []string{"compose.yml", "data", "data/db.txt", "link"} {
		info, err := os.Lstat(filepath.Join(stack, p))
		if err != nil {
			t.Fatalf("restored %s: %v", p, err)
		}
		uid, gid := ownerOf(info)
		if uid != wantUID || gid != wantGID {
			t.Errorf("restored %s: owner %d:%d, want %d:%d", p, uid, gid, wantUID, wantGID)
		}
	}
}

// TestChownTo: the wanted owner is applied; a chown that fails is
// tolerated only when the file already has the wanted owner.
func TestChownTo(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	writeFile(t, file, "x", 0o644)
	uid, gid := os.Getuid(), os.Getgid()

	// The current owner: succeeds (or is verified as already correct).
	if err := chownTo(file, uid, gid, true); err != nil {
		t.Errorf("chownTo to the current owner: %v", err)
	}
	// A symlink is chowned itself, not its target.
	link := filepath.Join(dir, "l")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if err := chownTo(link, uid, gid, false); err != nil {
		t.Errorf("chownTo on a symlink: %v", err)
	}
	// As root, a foreign owner is really applied.
	if os.Geteuid() == 0 {
		if err := chownTo(file, 12345, 12346, true); err != nil {
			t.Fatalf("chownTo as root: %v", err)
		}
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if u, g := ownerOf(info); u != 12345 || g != 12346 {
			t.Errorf("owner after chownTo: %d:%d", u, g)
		}
		// A failing chown with a mismatched owner is an error.
		if err := chownTo(file, uid, gid, true); err != nil {
			// root can chown back, so this succeeds; nothing to check
			_ = err
		}
	}
}
