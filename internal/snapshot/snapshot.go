// Package snapshot implements the ephemeral change-rollback points of
// issue #76: a snapshot taken only while a change job (update, compose
// apply) runs and deleted after success or revert. It is not a backup.
//
// The snapshot lives inside the stack directory under a hidden name,
// which guarantees the same filesystem as the stack's files — required
// by the reflink method (issue #78) — and is invisible to stack discovery
// (which scans the top level of STACKS_ROOT). It is excluded from restic
// backups and from the stack size calculation, so a retained snapshot
// never backs up or measures itself.
package snapshot

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/klauspost/compress/zstd"
)

// DirName is the hidden directory inside the stack directory holding the
// ephemeral snapshot (issue #76).
const DirName = ".stackbelay-snapshot"

// TarFile is the tar.zst snapshot file name inside DirName.
const TarFile = "snapshot.tar.zst"

// Rollback methods of the ordered list (issue #76): at job start the first
// checked and available method wins.
const (
	MethodRestic  = "restic"  // restic snapshot of the configured repository
	MethodReflink = "reflink" // FICLONE copy inside the stack directory (issue #78)
	MethodTar     = "tar"     // tar.zst copy inside the stack directory
	MethodNone    = "none"    // continue without (DANGEROUS, gated by issue #77)
)

// Dir returns the snapshot directory inside the stack directory.
func Dir(stackDir string) string { return filepath.Join(stackDir, DirName) }

// statDir stats path and requires a directory. The two failure cases
// get distinct errors: formatting a nil error with %w would print
// "%!w(<nil>)".
func statDir(path, what string) (fs.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", what, path, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s %s is not a directory", what, path)
	}
	return info, nil
}

// ownerOf returns the numeric owner (uid, gid) of info. Stack files are
// often owned by container uids, and the worker runs as root by design —
// a rollback that recreates them as root can stop a database container
// from starting, so both engines record and restore the ownership.
func ownerOf(info fs.FileInfo) (uid, gid int) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid), int(st.Gid)
	}
	return 0, 0 // not a Unix stat: no ownership to record
}

// chownTo applies the recorded ownership to path (Lchown when follow is
// false, for symlinks). The chown normally succeeds — the worker runs as
// root. A non-root worker gets EPERM; that is tolerated only when the
// file already has the wanted owner (its own files), because otherwise
// the ownership loss would pass silently.
func chownTo(path string, uid, gid int, follow bool) error {
	var err error
	if follow {
		err = os.Chown(path, uid, gid)
	} else {
		err = os.Lchown(path, uid, gid)
	}
	if err == nil {
		return nil
	}
	info, sterr := os.Lstat(path)
	if sterr != nil {
		return err
	}
	curUid, curGid := ownerOf(info)
	if curUid == uid && curGid == gid {
		return nil // already the wanted owner
	}
	return err
}

// Tar writes a tar.zst snapshot of stackDir into Dir(stackDir). The file
// is written under a temporary name and renamed into place only when the
// whole walk completed, so a partial snapshot is never visible (atomic
// publish, issue #76). The snapshot directory itself is excluded from the
// walk. Filesystem boundaries are crossed — a tar copy pays full size for
// mounted data; the reflink method (issue #78) fails at boundaries instead.
func Tar(ctx context.Context, stackDir string) error {
	if _, err := statDir(stackDir, "stack directory"); err != nil {
		return err
	}
	dir := Dir(stackDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating snapshot directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*.tar.zst")
	if err != nil {
		return fmt.Errorf("creating temporary snapshot: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // no-op after the rename

	zw, err := zstd.NewWriter(tmp)
	if err != nil {
		_ = tmp.Close()
		return fmt.Errorf("creating zstd writer: %w", err)
	}
	tw := tar.NewWriter(zw)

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
		uid, gid := ownerOf(info)
		hdr := &tar.Header{Name: filepath.ToSlash(rel), Mode: int64(info.Mode()) & 0o7777, ModTime: info.ModTime(),
			Uid: uid, Gid: gid}
		switch {
		case d.IsDir():
			hdr.Typeflag = tar.TypeDir
			hdr.Name += "/"
			return tw.WriteHeader(hdr)
		case d.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = target
			return tw.WriteHeader(hdr)
		case d.Type().IsRegular():
			hdr.Typeflag = tar.TypeReg
			hdr.Size = info.Size()
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			f, err := os.Open(path) //nolint:gosec // G304: path comes from walking the stack directory itself
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(tw, f)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			return closeErr
		default:
			return nil // sockets, devices, ...: skipped
		}
	})
	if walkErr != nil {
		_ = tw.Close()
		_ = zw.Close()
		_ = tmp.Close()
		return fmt.Errorf("walking the stack directory: %w", walkErr)
	}
	if err := tw.Close(); err != nil {
		_ = zw.Close()
		_ = tmp.Close()
		return fmt.Errorf("finishing the tar archive: %w", err)
	}
	if err := zw.Close(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("finishing the zstd stream: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing the snapshot file: %w", err)
	}
	if err := os.Rename(tmpName, filepath.Join(dir, TarFile)); err != nil {
		return fmt.Errorf("publishing the snapshot: %w", err)
	}
	return nil
}

// TarRestore extracts the tar.zst snapshot back over stackDir so the
// directory matches the snapshot again: every entry is rewritten with its
// recorded mode and ownership, and entries not in the snapshot are
// removed — the same in-place semantics as the restic rollback. The
// snapshot directory itself is never touched. exclude lists clean
// relative paths inside stackDir that are left completely alone (neither
// restored over nor removed): the incomplete-restore marker and the
// carry-over directory of a rollback, mirroring the restic restore's
// exclude list.
func TarRestore(ctx context.Context, stackDir string, exclude []string) error {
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
	f, err := os.Open(filepath.Join(Dir(stackDir), TarFile))
	if err != nil {
		return fmt.Errorf("opening the snapshot: %w", err)
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		return fmt.Errorf("creating zstd reader: %w", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	seen := map[string]bool{}
	dir := Dir(stackDir)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("reading the snapshot: %w", err)
		}
		name := strings.TrimSuffix(filepath.FromSlash(hdr.Name), string(os.PathSeparator))
		if name == "" || filepath.IsAbs(name) || name == ".." ||
			strings.HasPrefix(name, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("unsafe path in snapshot: %q", hdr.Name)
		}
		if excluded(name) {
			continue // tr.Next discards the entry's data
		}
		seen[name] = true
		for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
			seen[parent] = true
		}
		target := filepath.Join(stackDir, name)
		// Mask in int64 before the conversion: the mode is bounded to 12
		// bits, so the int64 -> uint32 conversion cannot overflow.
		mode := os.FileMode(hdr.Mode & 0o7777)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, mode); err != nil {
				return err
			}
			// Chown before Chmod: the chown can clear setuid/setgid bits.
			if err := chownTo(target, hdr.Uid, hdr.Gid, true); err != nil {
				return err
			}
			if err := os.Chmod(target, mode); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil { //nolint:gosec // G301: parent directories stay traversable for the stack's containers
				return err
			}
			if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				return err
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
			if err := chownTo(target, hdr.Uid, hdr.Gid, false); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil { //nolint:gosec // G301: parent directories stay traversable for the stack's containers
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode) //nolint:gosec // G304: target is built from the snapshot entry names, validated above
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, tr) //nolint:gosec // G110: tr reads only our own snapshot files (written by Tar), not attacker input
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			if err := chownTo(target, hdr.Uid, hdr.Gid, true); err != nil {
				return err
			}
			if err := os.Chmod(target, mode); err != nil {
				return err
			}
		}
	}

	// Second pass: remove what is not in the snapshot (deepest directories
	// last), so the stack directory matches the snapshot again. The
	// snapshot directory itself is skipped.
	var extraDirs []string
	walkErr := filepath.WalkDir(stackDir, func(path string, d fs.DirEntry, err error) error {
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

// Cleanup removes the snapshot directory (after success or revert, issue #76).
func Cleanup(stackDir string) error {
	if err := os.RemoveAll(Dir(stackDir)); err != nil {
		return fmt.Errorf("removing the snapshot: %w", err)
	}
	return nil
}
