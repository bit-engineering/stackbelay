package snapshot

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// ReflinkDirName is the directory inside DirName holding the reflink
// snapshot (issue #78): a FICLONE copy of the stack directory.
const ReflinkDirName = "reflink"

// Filesystem magic numbers of the filesystems supporting FICLONE
// (issue #78): btrfs, XFS, OCFS2. ext4 does not support reflink copies.
const (
	fsMagicBtrfs = 0x9123683E
	fsMagicXFS   = 0x58465342
	fsMagicOCFS2 = 0x7461636f
)

// Reflinker is the reflink snapshot engine (issue #78): copy-on-write
// copies inside the stack directory, requiring a filesystem with FICLONE
// support (btrfs, XFS, OCFS2). *Engine implements it; the jobs pipeline
// takes it as an interface (a fake in tests, the real *Engine in the
// worker), so tests do not depend on the host filesystem.
type Reflinker interface {
	// Probe re-checks availability at job start (the walk-time check of
	// the method chain): a tiny FICLONE clone inside the snapshot
	// directory. Unsupported filesystems fail here.
	Probe(stackDir string) error
	// Copy takes the full snapshot after the stack stopped, published
	// atomically (temporary directory, renamed into place when the walk
	// completed). A filesystem boundary during the walk (a nested mount)
	// fails the copy: the entry is unavailable and the chain continues.
	Copy(ctx context.Context, stackDir string) error
	// Restore copies the snapshot back over stackDir so the directory
	// matches the snapshot again (delete-extras semantics like
	// TarRestore). Entries on other filesystems (nested mounts) are
	// never touched.
	Restore(ctx context.Context, stackDir string, exclude []string) error
}

// Engine is the real reflink snapshot engine (issue #78).
type Engine struct{}

// ReflinkSupportedFS reports whether the filesystem holding dir supports
// FICLONE copies, by its magic number (btrfs, XFS, OCFS2). Read-only; the
// manager uses it to gray out the reflink entry in the UI and to drop it
// from method chains. It is a heuristic (an XFS filesystem formatted
// without the reflink feature passes the magic check but fails the
// worker's authoritative probe at job start); errors count as
// unsupported.
func ReflinkSupportedFS(dir string) bool {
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

// ficlone clones the extents of src into dst (FICLONE ioctl, issue #78).
// The source fd is passed by value as the ioctl argument (ioctl_ficlone(2):
// "int ioctl(int dest_fd, FICLONE, int src_fd)"); only FICLONERANGE takes a
// pointer. Both files must be on the same filesystem; cross-filesystem
// clones fail with EXDEV.
func ficlone(dst, src *os.File) error {
	return unix.IoctlSetInt(int(dst.Fd()), unix.FICLONE, int(src.Fd()))
}

// devOf returns the device id of the filesystem holding path.
func devOf(info fs.FileInfo) (uint64, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("no stat information for %s", info.Name())
	}
	return st.Dev, nil
}

// Probe implements Reflinker.Probe: a tiny FICLONE clone inside the
// snapshot directory, removed again. It is the authoritative availability
// check at job start — unlike the manager's magic-number heuristic it
// catches filesystems that merely look supportive (XFS without the
// reflink feature).
func (Engine) Probe(stackDir string) error {
	dir := Dir(stackDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating snapshot directory: %w", err)
	}
	src, err := os.CreateTemp(dir, ".probe-src-*")
	if err != nil {
		return fmt.Errorf("creating probe file: %w", err)
	}
	defer os.Remove(src.Name())
	if _, err := src.WriteString("stackbelay reflink probe"); err != nil {
		_ = src.Close()
		return fmt.Errorf("writing probe file: %w", err)
	}
	dst, err := os.CreateTemp(dir, ".probe-dst-*")
	if err != nil {
		_ = src.Close()
		return fmt.Errorf("creating probe target: %w", err)
	}
	defer os.Remove(dst.Name())
	// Both files stay open through the clone: the ioctl needs both fds.
	cloneErr := ficlone(dst, src)
	dstCloseErr := dst.Close()
	srcCloseErr := src.Close()
	if cloneErr != nil {
		return fmt.Errorf("reflink copy not supported on this filesystem: %w", cloneErr)
	}
	if dstCloseErr != nil {
		return fmt.Errorf("closing probe target: %w", dstCloseErr)
	}
	if srcCloseErr != nil {
		return fmt.Errorf("closing probe file: %w", srcCloseErr)
	}
	return nil
}

// Copy implements Reflinker.Copy: a FICLONE copy of stackDir into a
// temporary directory inside the snapshot directory, renamed to
// ReflinkDirName when the whole walk completed (atomic publish, issue
// #76/#78). Every entry keeps its mode, mtime and ownership, so the
// restore can bring them back. The snapshot directory itself is excluded
// from the walk. A entry on another filesystem than the stack directory
// (a nested mount) fails the copy with a boundary error — the reflink
// entry is unavailable and the method chain continues.
func (Engine) Copy(ctx context.Context, stackDir string) error {
	rootInfo, err := statDir(stackDir, "stack directory")
	if err != nil {
		return err
	}
	rootDev, err := devOf(rootInfo)
	if err != nil {
		return err
	}
	dir := Dir(stackDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating snapshot directory: %w", err)
	}
	tmp, err := os.MkdirTemp(dir, ".tmp-reflink-*")
	if err != nil {
		return fmt.Errorf("creating temporary snapshot directory: %w", err)
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(tmp) // best-effort cleanup of the unpublished copy
		}
	}()

	walkErr := filepath.WalkDir(stackDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() && path == dir {
			return filepath.SkipDir // never snapshot the snapshot
		}
		rel, err := filepath.Rel(stackDir, path)
		if err != nil || rel == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		dev, err := devOf(info)
		if err != nil {
			return err
		}
		if dev != rootDev {
			return fmt.Errorf("filesystem boundary at %s (nested mount): reflink copies stay on one filesystem", rel)
		}
		dest := filepath.Join(tmp, rel)
		mode := info.Mode() & 0o7777
		uid, gid := ownerOf(info)
		switch {
		case d.IsDir():
			if err := os.MkdirAll(dest, mode); err != nil {
				return err
			}
			// Chown before Chmod: the chown can clear setuid/setgid bits.
			if err := chownTo(dest, uid, gid, true); err != nil {
				return err
			}
			return os.Chmod(dest, mode)
		case d.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil { //nolint:gosec // G301: parent directories stay traversable like in TarRestore
				return err
			}
			if err := os.Symlink(target, dest); err != nil { //nolint:gosec // G122: dest is built from the walked stack directory, not from request input
				return err
			}
			return chownTo(dest, uid, gid, false)
		case d.Type().IsRegular():
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil { //nolint:gosec // G301: parent directories stay traversable like in TarRestore
				return err
			}
			src, err := os.Open(path) //nolint:gosec // G304: path comes from walking the stack directory itself
			if err != nil {
				return err
			}
			out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode) //nolint:gosec // G304: dest is built from the walked stack directory, not from request input
			if err != nil {
				_ = src.Close()
				return err
			}
			copyErr := ficlone(out, src)
			outCloseErr := out.Close()
			srcCloseErr := src.Close()
			if copyErr != nil {
				return fmt.Errorf("reflink copy of %s: %w", rel, copyErr)
			}
			if outCloseErr != nil {
				return outCloseErr
			}
			if srcCloseErr != nil {
				return srcCloseErr
			}
			if err := chownTo(dest, uid, gid, true); err != nil {
				return err
			}
			if err := os.Chmod(dest, mode); err != nil {
				return err
			}
			return os.Chtimes(dest, info.ModTime(), info.ModTime())
		default:
			return nil // sockets, devices, ...: skipped
		}
	})
	if walkErr != nil {
		return fmt.Errorf("walking the stack directory: %w", walkErr)
	}
	if err := os.Rename(tmp, filepath.Join(dir, ReflinkDirName)); err != nil {
		return fmt.Errorf("publishing the snapshot: %w", err)
	}
	published = true
	return nil
}

// Restore implements Reflinker.Restore: the reflink snapshot is copied
// back over stackDir (FICLONE again — same filesystem by construction),
// and entries not in the snapshot are removed, so the directory matches
// the snapshot again (the same in-place semantics as TarRestore and the
// restic rollback). The snapshot directory itself and the exclude list
// (clean relative paths: the incomplete-restore marker, the carry-over
// directory) are left completely alone. Entries on other filesystems
// than the stack directory (nested mounts) are never touched — they were
// never part of the snapshot.
func (Engine) Restore(ctx context.Context, stackDir string, exclude []string) error {
	for _, rel := range exclude {
		if rel == "" || rel == "." || !filepath.IsLocal(rel) || filepath.Clean(rel) != rel {
			return fmt.Errorf("invalid exclude path %q", rel)
		}
	}
	excluded := func(rel string) bool {
		for _, e := range exclude {
			if rel == e || strings.HasPrefix(rel, e+string(os.PathSeparator)) {
				return true
			}
		}
		return false
	}
	rootInfo, err := os.Stat(stackDir)
	if err != nil {
		return fmt.Errorf("stack directory %s: %w", stackDir, err)
	}
	rootDev, err := devOf(rootInfo)
	if err != nil {
		return err
	}
	src := filepath.Join(Dir(stackDir), ReflinkDirName)
	if _, err := statDir(src, "reflink snapshot"); err != nil {
		return err
	}
	dir := Dir(stackDir)
	seen := map[string]bool{}

	// First pass: copy every snapshot entry back over the stack directory.
	walkErr := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		if excluded(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		seen[rel] = true
		for parent := filepath.Dir(rel); parent != "."; parent = filepath.Dir(parent) {
			seen[parent] = true
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		dest := filepath.Join(stackDir, rel)
		if destInfo, err := os.Lstat(dest); err == nil {
			if dev, derr := devOf(destInfo); derr == nil && dev != rootDev {
				return nil // never touch other filesystems (nested mounts)
			}
		}
		mode := info.Mode() & 0o7777
		uid, gid := ownerOf(info)
		switch {
		case d.IsDir():
			if err := os.MkdirAll(dest, mode); err != nil {
				return err
			}
			// Chown before Chmod: the chown can clear setuid/setgid bits.
			if err := chownTo(dest, uid, gid, true); err != nil {
				return err
			}
			return os.Chmod(dest, mode)
		case d.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil { //nolint:gosec // G301: parent directories stay traversable like in TarRestore
				return err
			}
			if err := os.Remove(dest); err != nil && !os.IsNotExist(err) {
				return err
			}
			if err := os.Symlink(target, dest); err != nil { //nolint:gosec // G122: dest is built from the snapshot directory, not from request input
				return err
			}
			return chownTo(dest, uid, gid, false)
		case d.Type().IsRegular():
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil { //nolint:gosec // G301: parent directories stay traversable like in TarRestore
				return err
			}
			if err := os.Remove(dest); err != nil && !os.IsNotExist(err) {
				return err
			}
			in, err := os.Open(path) //nolint:gosec // G304: path comes from walking the snapshot directory itself
			if err != nil {
				return err
			}
			out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode) //nolint:gosec // G304: dest is built from the snapshot directory, not from request input
			if err != nil {
				_ = in.Close()
				return err
			}
			copyErr := ficlone(out, in)
			outCloseErr := out.Close()
			inCloseErr := in.Close()
			if copyErr != nil {
				return fmt.Errorf("reflink restore of %s: %w", rel, copyErr)
			}
			if outCloseErr != nil {
				return outCloseErr
			}
			if inCloseErr != nil {
				return inCloseErr
			}
			if err := chownTo(dest, uid, gid, true); err != nil {
				return err
			}
			if err := os.Chmod(dest, mode); err != nil {
				return err
			}
			return os.Chtimes(dest, info.ModTime(), info.ModTime())
		default:
			return nil
		}
	})
	if walkErr != nil {
		return fmt.Errorf("restoring the reflink snapshot: %w", walkErr)
	}

	// Second pass: remove what is not in the snapshot (deepest directories
	// last). The snapshot directory itself and other filesystems are
	// skipped.
	var extraDirs []string
	walkErr = filepath.WalkDir(stackDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == dir {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(stackDir, path)
		if err != nil || rel == "." {
			return err
		}
		if excluded(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if dev, derr := devOf(info); derr == nil && dev != rootDev {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil // never touch other filesystems (nested mounts)
		}
		if seen[rel] {
			return nil
		}
		if d.IsDir() {
			extraDirs = append(extraDirs, path)
			return nil
		}
		return os.Remove(path) //nolint:gosec // G122: path comes from walking the stack directory itself
	})
	if walkErr != nil {
		return fmt.Errorf("removing entries not in the snapshot: %w", walkErr)
	}
	slices.SortFunc(extraDirs, func(a, b string) int { return len(b) - len(a) })
	for _, d := range extraDirs {
		if err := os.Remove(d); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("removing directory not in the snapshot: %w", err)
		}
	}
	return nil
}

// Retained returns the path of a retained recovery point inside the
// snapshot directory (the tar file or the reflink directory) left by a
// previous failed change, or "" when there is none. The preflight of a
// change job refuses while one exists (manual recovery first, issue #76).
func Retained(stackDir string) string {
	for _, name := range []string{TarFile, ReflinkDirName} {
		p := filepath.Join(Dir(stackDir), name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}
