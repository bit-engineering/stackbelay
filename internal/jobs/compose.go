package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/snapshot"
	"github.com/bit-engineering/stackbelay/internal/stacks"
)

// MaxComposeBytes is the largest file the compose editor accepts.
const MaxComposeBytes = 256 << 10

// ComposeApplyOptions control a compose-apply job (compose editor).
type ComposeApplyOptions struct {
	// Content is the new main compose file; nil when the editor left it
	// unchanged. BaseSHA256 is the SHA-256 (hex) of the file the editor
	// started from. If the file changed since, the job fails before
	// anything happens.
	Content    []byte
	BaseSHA256 string
	// EnvContent is the new .env of the stack (in its directory); nil
	// when the editor left it unchanged. EnvBaseSHA256 is the SHA-256
	// (hex) of the file the editor started from, or "" when the .env did
	// not exist then: the job creates it and fails if it exists by now.
	EnvContent    []byte
	EnvBaseSHA256 string
	// Backup, NoBackup, Methods and CarryOver: see UpdateOptions.
	Backup    bool
	NoBackup  bool
	Methods   []string
	CarryOver string
	// PreviousCopy, if set, is where the current compose file is saved
	// before it is replaced (the job directory), for a manual revert.
	PreviousCopy string
	// EnvPreviousCopy, if set, is where the current .env is saved before
	// it is replaced (the job directory), for a manual revert; only when
	// the .env existed.
	EnvPreviousCopy string
}

// methods returns the rollback-method chain and the no-backup
// confirmation, deriving a single-entry chain from Backup when Methods is
// empty (issue #76); see UpdateOptions.methods.
func (o ComposeApplyOptions) methods() ([]string, bool) {
	if len(o.Methods) > 0 {
		return o.Methods, o.NoBackup
	}
	if o.Backup {
		return []string{snapshot.MethodRestic}, false
	}
	return []string{snapshot.MethodNone}, true
}

// SHA256Hex returns the SHA-256 of b as lowercase hex.
func SHA256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ComposeApply replaces the stack's edited files (the main compose file
// and/or its .env) with the new content and brings the stack up with
// them, like an update (see runChange): back up, write the files, start,
// verify, roll back if it does not come up. All files are checked and
// written together: a failed write restores the files already written,
// so the stack never keeps a mix of old and new files.
//
// Started are the services that ran before and are still defined, plus
// services the new compose file adds or that have no container yet; waited
// for are those that ran before. A stack that was stopped only gets the
// new files. Containers of services the new compose file removes are left
// stopped (orphans).
func (p *Pipeline) ComposeApply(ctx context.Context, stack stacks.Stack, opts ComposeApplyOptions) (ChangeResult, error) {
	log := p.logger().With("stack", stack.Name, "job", "compose-apply")
	if len(opts.Content) == 0 && len(opts.EnvContent) == 0 {
		return ChangeResult{}, errors.New("compose-apply without any file content")
	}
	if len(opts.Content) > MaxComposeBytes || len(opts.EnvContent) > MaxComposeBytes {
		return ChangeResult{}, fmt.Errorf("new file content has an invalid size (%d and %d bytes)",
			len(opts.Content), len(opts.EnvContent))
	}
	envPath := filepath.Join(stack.Dir, ".env")
	// The current content of the files, read in prepare and used in apply
	// to restore them when a write fails.
	var curCompose, curEnv []byte
	var envExisted bool
	methods, noBackup := opts.methods()
	return p.runChange(ctx, stack, change{
		name: "compose-apply", methods: methods, noBackup: noBackup, carryOver: opts.CarryOver,
		prepare: func(context.Context, []docker.ServiceState, []string) error {
			if opts.Content != nil {
				current, err := os.ReadFile(stack.ComposeFile)
				if err != nil {
					return fmt.Errorf("reading %s: %w", filepath.Base(stack.ComposeFile), err)
				}
				if SHA256Hex(current) != opts.BaseSHA256 {
					return fmt.Errorf("%s was changed after it was opened in the editor; nothing was applied, "+
						"edit the current version", filepath.Base(stack.ComposeFile))
				}
				curCompose = current
				if opts.PreviousCopy != "" {
					if err := os.WriteFile(opts.PreviousCopy, current, 0o600); err != nil { //nolint:gosec // G703: job directory + fixed name, set by the worker
						return fmt.Errorf("saving the previous compose file: %w", err)
					}
				}
			}
			if opts.EnvContent != nil {
				current, existed, err := readStackEnv(envPath)
				if err != nil {
					return err
				}
				switch {
				case opts.EnvBaseSHA256 == "" && existed:
					return errors.New(".env was created after it was opened in the editor; nothing was applied, " +
						"edit the current version")
				case opts.EnvBaseSHA256 != "" && (!existed || SHA256Hex(current) != opts.EnvBaseSHA256):
					return errors.New(".env was changed after it was opened in the editor; nothing was applied, " +
						"edit the current version")
				}
				curEnv, envExisted = current, existed
				if existed && opts.EnvPreviousCopy != "" {
					if err := os.WriteFile(opts.EnvPreviousCopy, current, 0o600); err != nil { //nolint:gosec // G703: job directory + fixed name, set by the worker
						return fmt.Errorf("saving the previous .env: %w", err)
					}
				}
			}
			return nil
		},
		apply: func(ctx context.Context, before []docker.ServiceState, running []string) ([]string, []string, bool, error) {
			// written lists the files replaced so far, oldest first.
			var written []writtenFile
			// fail restores the files written so far. A successful restore
			// means nothing changed (the old containers start again); a
			// failed restore leaves the stack changed, so runChange rolls
			// back to the final snapshot (with a repository).
			fail := func(err error) ([]string, []string, bool, error) {
				if rerr := restoreWrittenFiles(written); rerr != nil {
					return nil, nil, true, errors.Join(err, fmt.Errorf("restoring the previous files: %w", rerr))
				}
				return nil, nil, false, err
			}
			if opts.Content != nil {
				log.Info("writing the new compose file", "file", filepath.Base(stack.ComposeFile), "bytes", len(opts.Content))
				p.phase("writing the files")
				if err := replaceFile(stack.ComposeFile, opts.Content); err != nil {
					return fail(fmt.Errorf("writing %s: %w", filepath.Base(stack.ComposeFile), err))
				}
				written = append(written, writtenFile{stack.ComposeFile, curCompose, true})
			}
			if opts.EnvContent != nil {
				log.Info("writing the new .env", "bytes", len(opts.EnvContent), "created", !envExisted)
				p.phase("writing the files")
				if err := writeStackEnv(envPath, opts.EnvContent, envExisted); err != nil {
					return fail(fmt.Errorf("writing .env: %w", err))
				}
				written = append(written, writtenFile{envPath, curEnv, envExisted})
			}
			if len(running) == 0 {
				log.Info("the stack was not running; it stays stopped with the new files")
				return nil, nil, true, nil
			}
			after, err := p.services(ctx, log, stack.Dir)
			if err != nil {
				return nil, nil, true, fmt.Errorf("reading the services of the new compose file: %w", err)
			}
			start, verify := servicesAfterEdit(before, after, running)
			for _, s := range before {
				if !slices.ContainsFunc(after, func(a docker.ServiceState) bool { return a.Name == s.Name }) && s.ContainerID != "" {
					log.Warn("service removed from the compose file; its container is left stopped "+
						"(remove it with: docker compose up --remove-orphans)", "service", s.Name)
				}
			}
			return start, verify, true, nil
		},
	})
}

// writtenFile is a file a compose-apply replaced, with its previous
// content; existed=false means the file did not exist and is removed
// again on a restore.
type writtenFile struct {
	path     string
	previous []byte
	existed  bool
}

// restoreWrittenFiles undoes the writes of a failed compose-apply: every
// file gets its previous content back (or is removed when it did not
// exist), so the stack never keeps a mix of old and new files.
func restoreWrittenFiles(written []writtenFile) error {
	var errs []error
	for _, f := range written {
		if !f.existed {
			if err := os.Remove(f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, fmt.Errorf("removing %s: %w", filepath.Base(f.path), err))
			}
			continue
		}
		if err := replaceFile(f.path, f.previous); err != nil {
			errs = append(errs, fmt.Errorf("restoring %s: %w", filepath.Base(f.path), err))
		}
	}
	return errors.Join(errs...)
}

// readStackEnv reads the stack's .env for the base checksum check of a
// compose-apply. existed reports whether the path exists; a non-regular
// file (e.g. a symlink) or one larger than MaxComposeBytes counts as
// existing but yields no content, so the checksum comparison fails and
// the job refuses it.
func readStackEnv(path string) (content []byte, existed bool, err error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("checking .env: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > MaxComposeBytes {
		return nil, true, nil
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: the stack's .env, the path comes from discovery
	if err != nil {
		return nil, true, fmt.Errorf("reading .env: %w", err)
	}
	return b, true, nil
}

// writeStackEnv writes content to the stack's .env: an existing regular
// file is replaced atomically like replaceFile (same mode and owner), a
// missing one is created with mode 0600. A path that exists but is not a
// regular file (e.g. a symlink) is refused, as is a create when the path
// has appeared in the meantime (O_EXCL).
func writeStackEnv(path string, content []byte, existed bool) error {
	if existed {
		return replaceFile(path, content)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: the stack's .env, the path comes from discovery
	if err != nil {
		return err
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// servicesAfterEdit returns the services to start after a compose file
// change (running before and still defined, plus new ones) and those to
// verify (running before and still defined). New means: not in the file
// before, or defined but without any container yet (added while the stack
// was stopped, or by hand). A service with a stopped container stays
// stopped; that was a choice. New services are started but not waited for:
// they may be one-shot tasks.
func servicesAfterEdit(before, after []docker.ServiceState, running []string) (start, verify []string) {
	known := map[string]bool{}
	for _, s := range before {
		known[s.Name] = s.ContainerID != ""
	}
	for _, s := range after {
		switch {
		case slices.Contains(running, s.Name):
			start = append(start, s.Name)
			verify = append(verify, s.Name)
		case !known[s.Name]:
			start = append(start, s.Name)
		}
	}
	return start, verify
}

// replaceFile atomically replaces the regular file path with content,
// keeping its mode and (as root) its owner: the content goes to a
// temporary file in the same directory, which is synced and renamed over
// path.
func replaceFile(path string, content []byte) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".stackbelay-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		_ = tmp.Close()
		return err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
		if err := tmp.Chown(int(st.Uid), int(st.Gid)); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
