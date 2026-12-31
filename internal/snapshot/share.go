package snapshot

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// This file holds the structure both ephemeral snapshot engines share:
// the take-side walk, the exclude-list handling, the seen tracking and
// the remove-extras pass. Transport and metadata stay per engine (tar:
// header fields and a stream copy; reflink: FICLONE and chown at copy
// time) — only the walking skeleton lives here.

// walkStack walks stackDir for a snapshot take and calls take for every
// entry with its path relative to stackDir. The snapshot directory
// itself is skipped ("never snapshot the snapshot"), and the walk stops
// at the first error or context cancellation. boundary (optional,
// reflink) can refuse an entry before take sees it — a filesystem
// boundary during the reflink copy walk fails the copy.
func walkStack(ctx context.Context, stackDir string, boundary func(rel string, info fs.FileInfo) error, take func(rel string, d fs.DirEntry, info fs.FileInfo) error) error {
	dir := Dir(stackDir)
	return filepath.WalkDir(stackDir, func(path string, d fs.DirEntry, err error) error {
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
		if boundary != nil {
			if err := boundary(rel, info); err != nil {
				return err
			}
		}
		return take(rel, d, info)
	})
}

// newExcluder validates the exclude list of a restore (clean relative
// paths inside the stack directory: the incomplete-restore marker, the
// carry-over directory) and returns the predicate naming the excluded
// paths. An excluded path and everything below it is left completely
// alone — neither restored over nor removed.
func newExcluder(exclude []string) (func(rel string) bool, error) {
	for _, rel := range exclude {
		if rel == "" || rel == "." || !filepath.IsLocal(rel) || filepath.Clean(rel) != rel {
			return nil, fmt.Errorf("invalid exclude path %q", rel)
		}
	}
	return func(rel string) bool {
		for _, e := range exclude {
			if rel == e || strings.HasPrefix(rel, e+string(os.PathSeparator)) {
				return true
			}
		}
		return false
	}, nil
}

// markSeen records rel and its parents in seen: the remove-extras pass
// keeps everything the snapshot contains, including the parent
// directories of its entries.
func markSeen(seen map[string]bool, rel string) {
	seen[rel] = true
	for parent := filepath.Dir(rel); parent != "."; parent = filepath.Dir(parent) {
		seen[parent] = true
	}
}

// removeExtras is the second restore pass of both engines: remove what
// is not in the snapshot (deepest directories last), so the stack
// directory matches the snapshot again. The snapshot directory itself
// and the excluded paths are skipped. foreign (optional, reflink)
// reports entries on another filesystem (nested mounts); they are never
// touched — they were never part of the snapshot.
func removeExtras(ctx context.Context, stackDir string, excluded func(rel string) bool, seen map[string]bool, foreign func(info fs.FileInfo) bool) error {
	dir := Dir(stackDir)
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
		if foreign != nil {
			info, err := d.Info()
			if err != nil {
				return err
			}
			if foreign(info) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil // never touch other filesystems (nested mounts)
			}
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
