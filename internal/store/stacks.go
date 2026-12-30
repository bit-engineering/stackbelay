package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bit-engineering/stackbelay/internal/jobs"
	"github.com/bit-engineering/stackbelay/internal/snapshot"
)

// Stack is a stack record. Names come from discovery (internal/stacks) or,
// for an import from another host, from a repository's snapshot paths
// (CreateImportedStack); the database mirrors them so other tables can
// reference a stack.
type Stack struct {
	ID      int64
	Name    string
	Present bool // false = directory missing (vanished, or imported but not restored yet)
	// SeenPresent: the directory existed at some point (issue #27). False
	// only for a stack imported from another host that was never restored
	// here; a stack with SeenPresent and not Present has vanished.
	SeenPresent bool
	// SourceHost is the host whose snapshots the stack lists and restores
	// (restic --host); "" = this host. Backups always use this host's name.
	SourceHost string
	// Backup and Run are the admin's intent for the stack (issue #51);
	// StandbyNote is the admin's note while Run is RunStandby.
	Backup      BackupIntent
	Run         RunIntent
	StandbyNote string
	// RollbackMethods is the ordered rollback-method list (issue #76),
	// comma-separated as stored; Methods parses it. At job start the first
	// available method wins.
	RollbackMethods string
	// Removed: an admin removed the stack ("Remove stack", ForgetStack), or
	// it vanished without ever being set up here (issue #54). See
	// stackRemoved. Such a stack is left out of all stack lists and its
	// pages answer 404; job history and audit log keep its name.
	Removed bool
}

// BackupIntent says whether a stack is expected to be backed up (issue #51).
type BackupIntent string

// Backup intents.
const (
	BackupRequired  BackupIntent = "required"
	BackupNotNeeded BackupIntent = "not_needed"
)

// Valid reports whether b is one of the backup intents.
func (b BackupIntent) Valid() bool { return b == BackupRequired || b == BackupNotNeeded }

// RunIntent says whether a stack is expected to run (issue #51).
type RunIntent string

// Run intents.
const (
	RunAlways   RunIntent = "always"    // expected to run
	RunOnDemand RunIntent = "on_demand" // started when needed; stopped is normal
	RunStandby  RunIntent = "standby"   // here but not live yet (e.g. the target of a move)
)

// Valid reports whether r is one of the run intents.
func (r RunIntent) Valid() bool { return r == RunAlways || r == RunOnDemand || r == RunStandby }

// BackupNotNeeded reports whether the stack is not expected to be backed up.
func (st Stack) BackupNotNeeded() bool { return st.Backup == BackupNotNeeded }

// OnDemand reports whether the stack is only started when needed.
func (st Stack) OnDemand() bool { return st.Run == RunOnDemand }

// Standby reports whether the stack is here but not live yet.
func (st Stack) Standby() bool { return st.Run == RunStandby }

// stackRemoved is an SQL condition on the stacks row s: the state
// ForgetStack leaves (issue #38, #54). No directory, no repository, no
// permissions, no schedules and no queued or running job. A stack that
// vanished without ever being set up here is in this state too: nothing
// of it is worth showing. The record stays for job history and audit log,
// and an import of the name reuses it (StackReusable). It is NULL for a
// missing row (host jobs), so callers wrap it in COALESCE where needed.
const stackRemoved = `(s.present = 0 AND s.repository_id IS NULL
	AND NOT EXISTS (SELECT 1 FROM permissions rp WHERE rp.stack_id = s.id)
	AND NOT EXISTS (SELECT 1 FROM schedules rs WHERE rs.stack_id = s.id)
	AND NOT EXISTS (SELECT 1 FROM jobs rj WHERE rj.stack_id = s.id AND rj.state IN ('` +
	string(jobs.StateQueued) + `', '` + string(jobs.StateRunning) + `')))`

// stackColumns are the columns of a Stack, in the order of scanStack's
// arguments (table alias s).
const stackColumns = `s.id, s.name, s.present, s.seen_present, s.source_host, s.backup_intent, s.run_intent, s.standby_note, ` +
	`s.rollback_methods, ` + stackRemoved

// stackFields returns the scan targets of stackColumns.
func stackFields(st *Stack) []any {
	return []any{&st.ID, &st.Name, &st.Present, &st.SeenPresent, &st.SourceHost, &st.Backup, &st.Run, &st.StandbyNote, &st.RollbackMethods, &st.Removed}
}

// SyncStacks mirrors the result of a discovery run: discovered names are
// inserted or marked present, all other stacks are marked not present.
// Stacks are never deleted here, so their repositories, permissions and job
// history survive a directory that is temporarily missing.
func (s *Store) SyncStacks(ctx context.Context, discovered []string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE stacks SET present = 0`); err != nil {
			return err
		}
		for _, name := range discovered {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO stacks (name, present, seen_present) VALUES (?, 1, 1)
				 ON CONFLICT (name) DO UPDATE SET present = 1, seen_present = 1`, name); err != nil {
				return fmt.Errorf("syncing stack %q: %w", name, err)
			}
		}
		return nil
	})
}

// ListStacks returns all stacks ordered by name, except removed ones
// (Stack.Removed).
func (s *Store) ListStacks(ctx context.Context) ([]Stack, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+stackColumns+` FROM stacks s WHERE NOT `+stackRemoved+` ORDER BY s.name`)
	if err != nil {
		return nil, fmt.Errorf("listing stacks: %w", err)
	}
	// rows must be closed to release the connection (like disposing a
	// DbDataReader); defer guarantees it on every return path.
	defer rows.Close()
	var out []Stack
	for rows.Next() {
		var st Stack
		if err := rows.Scan(stackFields(&st)...); err != nil {
			return nil, fmt.Errorf("listing stacks: %w", err)
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// StackSummary is a stack with overview data for the stack list.
type StackSummary struct {
	Stack
	HasRepository  bool
	RepositoryName string   // "" if the stack has no repository
	LastBackup     JobBrief // newest backup job in any state; zero if there is none
	// LastFinal is the newest job that took a final snapshot (stack
	// stopped, consistent) that is known to be good: a succeeded backup,
	// update or compose apply, or one rolled back to that snapshot. Zero if
	// there is none.
	LastFinal  FinalBackup
	LastUpdate JobBrief // newest update job in any state; zero if there is none
	// LastImageUpdate is the finish of the newest succeeded update or
	// compose apply that changed the image of a running service; zero if
	// there is none.
	LastImageUpdate time.Time
}

// StackSummaries returns all stacks with their overview data, ordered by
// name, except removed ones (Stack.Removed).
func (s *Store) StackSummaries(ctx context.Context) ([]StackSummary, error) {
	lastBackup, err := s.latestJobs(ctx, jobs.TypeBackup)
	if err != nil {
		return nil, err
	}
	lastFinal, err := s.lastFinalSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	lastUpdate, err := s.latestJobs(ctx, jobs.TypeUpdate)
	if err != nil {
		return nil, err
	}
	lastImageUpdate, err := s.lastImageChanges(ctx, jobs.TypeUpdate, jobs.TypeComposeApply)
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT `+stackColumns+`, r.id IS NOT NULL, COALESCE(r.name, '')
		 FROM stacks s
		 LEFT JOIN repositories r ON r.id = s.repository_id
		 WHERE NOT `+stackRemoved+`
		 ORDER BY s.name`)
	if err != nil {
		return nil, fmt.Errorf("listing stacks: %w", err)
	}
	defer rows.Close()
	var out []StackSummary
	for rows.Next() {
		var ss StackSummary
		if err := rows.Scan(append(stackFields(&ss.Stack), &ss.HasRepository, &ss.RepositoryName)...); err != nil {
			return nil, fmt.Errorf("listing stacks: %w", err)
		}
		ss.LastBackup = lastBackup[ss.ID]
		ss.LastFinal = lastFinal[ss.ID]
		ss.LastUpdate, ss.LastImageUpdate = lastUpdate[ss.ID], lastImageUpdate[ss.ID]
		out = append(out, ss)
	}
	return out, rows.Err()
}

// StackByName returns the stack with the given name or ErrNotFound. It
// also finds a removed stack (Stack.Removed): the import reuses its record.
func (s *Store) StackByName(ctx context.Context, name string) (Stack, error) {
	var st Stack
	err := s.db.QueryRowContext(ctx,
		`SELECT `+stackColumns+` FROM stacks s WHERE s.name = ?`, name,
	).Scan(stackFields(&st)...)
	if errors.Is(err, sql.ErrNoRows) {
		return Stack{}, fmt.Errorf("stack %q: %w", name, ErrNotFound)
	}
	if err != nil {
		return Stack{}, fmt.Errorf("loading stack %q: %w", name, err)
	}
	return st, nil
}

// StackByID returns the stack with the given id.
func (s *Store) StackByID(ctx context.Context, id int64) (Stack, error) {
	var st Stack
	err := s.db.QueryRowContext(ctx,
		`SELECT `+stackColumns+` FROM stacks s WHERE s.id = ?`, id,
	).Scan(stackFields(&st)...)
	if errors.Is(err, sql.ErrNoRows) {
		return Stack{}, fmt.Errorf("stack %d: %w", id, ErrNotFound)
	}
	if err != nil {
		return Stack{}, fmt.Errorf("loading stack %d: %w", id, err)
	}
	return st, nil
}

// CreateImportedStack creates the record of a stack imported from a
// repository (restore from another host): not present until its first
// restore (it has no schedules until an admin adds some), listing the
// snapshots of sourceHost. The caller has validated the name
// (stacks.ValidName) and checked that no such directory exists. A record
// of that name is reused if it is unused (see StackReusable, issue #38);
// otherwise it returns ErrConflict.
func (s *Store) CreateImportedStack(ctx context.Context, name, sourceHost string) (Stack, error) {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		_, err := createImportedStackTx(ctx, tx, name, sourceHost)
		return err
	})
	if err != nil {
		return Stack{}, fmt.Errorf("creating stack %q: %w", name, err)
	}
	return s.StackByName(ctx, name)
}

// createImportedStackTx inserts the record of an imported stack inside tx
// (or reuses an unused one, see CreateImportedStack) and returns its id.
func createImportedStackTx(ctx context.Context, tx *sql.Tx, name, sourceHost string) (int64, error) {
	res, err := tx.ExecContext(ctx,
		`INSERT INTO stacks (name, present, seen_present, source_host) VALUES (?, 0, 0, ?) ON CONFLICT (name) DO NOTHING`,
		name, sourceHost)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	var id int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM stacks WHERE name = ?`, name).Scan(&id); err != nil {
		return 0, err
	}
	if n == 0 {
		// The name exists: reuse the record only if it is unused.
		reusable, err := stackReusable(ctx, tx, id)
		if err != nil {
			return 0, err
		}
		if !reusable {
			return 0, fmt.Errorf("stack %q: %w", name, ErrConflict)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE stacks SET seen_present = 0, source_host = ? WHERE id = ?`, sourceHost, id); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// ImportStack creates the record of an imported stack and assigns its
// repository in one transaction: a failure leaves neither a stack
// without its repository nor a repository assignment without a stack.
func (s *Store) ImportStack(ctx context.Context, name, sourceHost string, repoID int64) (Stack, error) {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		id, err := createImportedStackTx(ctx, tx, name, sourceHost)
		if err != nil {
			return err
		}
		return setStackRepositoryTx(ctx, tx, id, repoID)
	})
	if err != nil {
		return Stack{}, fmt.Errorf("importing stack %q: %w", name, err)
	}
	return s.StackByName(ctx, name)
}

// ErrStackBusy is returned by ForgetStack while the stack has a queued or
// running job, or while its directory exists.
var ErrStackBusy = errors.New("the stack has a directory or queued or running jobs")

// ForgetStack resets the record of a stack whose directory is gone (issue
// #38, "Remove stack" in the UI since issue #54): its permissions,
// schedules, repository choice, source host and intent (issue #51) go. The stack is then removed (Stack.Removed), and a
// later "Import stack" of the name starts clean and reuses the record.
// Job history and audit entries stay with it. It refuses with ErrStackBusy
// while the stack is present or has a queued or running job; the caller
// checks the disk as well.
func (s *Store) ForgetStack(ctx context.Context, id int64) error {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var present bool
		err := tx.QueryRowContext(ctx, `SELECT present FROM stacks WHERE id = ?`, id).Scan(&present)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("stack %d: %w", id, ErrNotFound)
		}
		if err != nil {
			return err
		}
		var active int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE stack_id = ? AND state IN (?, ?)`,
			id, jobs.StateQueued, jobs.StateRunning).Scan(&active); err != nil {
			return err
		}
		if present || active > 0 {
			return ErrStackBusy
		}
		for _, q := range []string{
			`DELETE FROM permissions WHERE stack_id = ?`,
			`DELETE FROM schedules WHERE stack_id = ?`,
			`UPDATE stacks SET repository_id = NULL, source_host = '', backup_intent = 'required', run_intent = 'always', standby_note = '', rollback_methods = 'restic,reflink,tar' WHERE id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("forgetting stack %d: %w", id, err)
	}
	return nil
}

// StackReusable reports whether an import may reuse the record of a stack
// (issue #38): not present, and nothing left of its old setup: no
// repository, permissions, schedules, queued or running jobs (the state
// ForgetStack leaves).
func (s *Store) StackReusable(ctx context.Context, id int64) (bool, error) {
	ok, err := stackReusable(ctx, s.db, id)
	if err != nil {
		return false, fmt.Errorf("checking stack %d: %w", id, err)
	}
	return ok, nil
}

func stackReusable(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id int64) (bool, error) {
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT `+stackRemoved+` FROM stacks s WHERE s.id = ?`, id).Scan(&ok)
	return ok, err
}

// SetStackPresent records that a stack's directory exists (after the first
// restore of an imported stack) or not.
func (s *Store) SetStackPresent(ctx context.Context, id int64, present bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE stacks SET present = ?, seen_present = seen_present OR ? WHERE id = ?`,
		present, present, id)
	if err != nil {
		return fmt.Errorf("updating stack %d: %w", id, err)
	}
	return expectOneRow(res, fmt.Sprintf("stack %d", id))
}

// SetStackSourceHost sets the host whose snapshots the stack lists and
// restores ("" = this host).
func (s *Store) SetStackSourceHost(ctx context.Context, id int64, host string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE stacks SET source_host = ? WHERE id = ?`, host, id)
	if err != nil {
		return fmt.Errorf("updating stack %d: %w", id, err)
	}
	return expectOneRow(res, fmt.Sprintf("stack %d", id))
}

// SetStackIntent sets the admin's intent for a stack (issue #51). The note
// is only kept for a stack in standby. The caller validates the values.
func (s *Store) SetStackIntent(ctx context.Context, id int64, backup BackupIntent, run RunIntent, note string) error {
	if run != RunStandby {
		note = ""
	}
	res, err := s.db.ExecContext(ctx, `UPDATE stacks SET backup_intent = ?, run_intent = ?, standby_note = ? WHERE id = ?`,
		backup, run, note, id)
	if err != nil {
		return fmt.Errorf("updating stack %d: %w", id, err)
	}
	return expectOneRow(res, fmt.Sprintf("stack %d", id))
}

// DefaultRollbackMethods is the rollback-method list of a new stack
// (issue #76/#78): restic, reflink and tar. tar works without any setup,
// so every stack has a rollback point from the start; reflink and restic
// are pre-armed (grayed while unsupported or unassigned) and activate
// automatically once their precondition holds — availability, not the
// list, decides what runs. continue-without is only checkable behind
// STACKBELAY_ALLOW_NO_BACKUP (issue #77). Keep in sync with the DEFAULT
// of migration 0025 and the ForgetStack reset above.
const DefaultRollbackMethods = "restic,reflink,tar"

// Methods parses the stack's stored rollback-method list (issue #76).
func (st Stack) Methods() []string { return ParseRollbackMethods(st.RollbackMethods) }

// ParseRollbackMethods splits a stored comma-separated rollback-method list.
func ParseRollbackMethods(csv string) []string {
	if csv == "" {
		return nil
	}
	return strings.Split(csv, ",")
}

// FormatRollbackMethods joins a rollback-method list for storage.
func FormatRollbackMethods(methods []string) string { return strings.Join(methods, ",") }

// rollbackMethodOrder is the canonical order of the rollback methods
// (issue #76): a fallback ladder from the best to the last resort —
// restic (repository snapshot), reflink (copy-on-write copy inside the
// stack directory, issue #78), tar (ephemeral tar.zst copy inside the
// stack directory), none (continue without a rollback point, DANGEROUS).
// The list stores only the checked set; the order is fixed and not user
// data.
var rollbackMethodOrder = []string{snapshot.MethodRestic, snapshot.MethodReflink, snapshot.MethodTar, snapshot.MethodNone}

// CanonicalRollbackMethods returns the given methods in canonical order
// (issue #76): known methods in rollbackMethodOrder, unknown ones
// appended in sorted order (SelectMethods drops them with a reason).
func CanonicalRollbackMethods(methods []string) []string {
	remaining := make(map[string]bool, len(methods))
	for _, m := range methods {
		remaining[m] = true
	}
	var out []string
	for _, m := range rollbackMethodOrder {
		if remaining[m] {
			out = append(out, m)
			delete(remaining, m)
		}
	}
	var unknown []string
	for m := range remaining {
		unknown = append(unknown, m)
	}
	sort.Strings(unknown)
	return append(out, unknown...)
}

// AllRollbackMethods returns every known rollback method in canonical
// order (issue #76): the rows of the settings-UI list editor.
func AllRollbackMethods() []string { return slices.Clone(rollbackMethodOrder) }

// MethodDrop is a rollback-method list entry that is not available by
// configuration (issue #76), with the reason.
type MethodDrop struct {
	Method string
	Reason string
}

// MethodSelection is the configuration-level evaluation of a stack's
// rollback-method list (issue #76): what the dispatcher puts into the job
// spec and what the web gates derive from. The worker re-checks
// availability at job start (repository reachability) — see
// jobs.Pipeline.resolveMethod.
type MethodSelection struct {
	// Chain is the ordered list of entries available by configuration.
	Chain []string
	// WonWithoutSnapshot reports whether continue-without wins the chain
	// even when every runtime check succeeds (no restic and no tar entry
	// before it): the web shows a standing warning for such stacks and
	// confirms when an update schedule is saved (issue #77).
	WonWithoutSnapshot bool
	// Dropped lists the entries not available by configuration; they
	// travel to the worker in the job spec (jobs.Spec.MethodDrops).
	Dropped []MethodDrop
}

// NeedsRepo reports whether the chain needs repository settings: every
// entry is restic (tar and continue-without run without one, issue #76).
func (sel MethodSelection) NeedsRepo() bool {
	if len(sel.Chain) == 0 {
		return false
	}
	for _, m := range sel.Chain {
		if m != snapshot.MethodRestic {
			return false
		}
	}
	return true
}

// SelectMethods evaluates the stack's rollback-method list at
// configuration level (issues #76/#77/#78), walked in canonical order
// (CanonicalRollbackMethods). hasRepo reports whether the stack has a
// repository configured; allowNoBackup is the STACKBELAY_ALLOW_NO_BACKUP
// gate; reflinkOK reports whether the stack's filesystem supports
// reflink copies (snapshot.ReflinkSupportedFS, injected in tests).
// "No repository configured" and "repository unreachable" are the same
// case for restic — the latter is only detectable in the worker at job
// start; reflink availability is re-checked authoritatively there too
// (the walk-time probe). Entries unavailable by configuration land in
// Dropped: the worker skips them (info-logged with their reason, not
// tried and not counted as positions) and names them when no entry wins.
func (st Stack) SelectMethods(hasRepo, allowNoBackup, reflinkOK bool) MethodSelection {
	var sel MethodSelection
	for _, m := range CanonicalRollbackMethods(st.Methods()) {
		switch m {
		case snapshot.MethodRestic:
			if hasRepo {
				sel.Chain = append(sel.Chain, m)
			} else {
				sel.Dropped = append(sel.Dropped, MethodDrop{Method: m, Reason: "the stack has no repository configured"})
			}
		case snapshot.MethodReflink:
			if reflinkOK {
				sel.Chain = append(sel.Chain, m)
			} else {
				sel.Dropped = append(sel.Dropped, MethodDrop{Method: m, Reason: "the filesystem does not support reflink copies (needs btrfs, XFS or OCFS2)"})
			}
		case snapshot.MethodTar:
			sel.Chain = append(sel.Chain, m)
		case snapshot.MethodNone:
			if !allowNoBackup {
				sel.Dropped = append(sel.Dropped, MethodDrop{Method: m, Reason: "STACKBELAY_ALLOW_NO_BACKUP is not set"})
				continue
			}
			if !slices.Contains(sel.Chain, snapshot.MethodTar) &&
				!slices.Contains(sel.Chain, snapshot.MethodReflink) &&
				!slices.Contains(sel.Chain, snapshot.MethodRestic) {
				sel.WonWithoutSnapshot = true
			}
			sel.Chain = append(sel.Chain, m)
		default:
			sel.Dropped = append(sel.Dropped, MethodDrop{Method: m, Reason: "unknown rollback method"})
		}
	}
	return sel
}

// ValidRollbackMethods checks a rollback-method list (issue #76): at least
// one known method (snapshot.MethodRestic, MethodReflink, MethodTar,
// MethodNone), no duplicates. The stored order is canonical
// (CanonicalRollbackMethods); the order given here does not matter.
func ValidRollbackMethods(methods []string) error {
	if len(methods) == 0 {
		return errors.New("at least one rollback method is required")
	}
	seen := make(map[string]bool, len(methods))
	for _, m := range methods {
		switch m {
		case snapshot.MethodRestic, snapshot.MethodReflink, snapshot.MethodTar, snapshot.MethodNone:
		default:
			return fmt.Errorf("unknown rollback method %q", m)
		}
		if seen[m] {
			return fmt.Errorf("duplicate rollback method %q", m)
		}
		seen[m] = true
	}
	return nil
}

// SetRollbackMethods stores the stack's checked rollback methods
// (issue #76) in canonical order. Availability of the methods is decided
// at job start, not here; "none" additionally requires the issue #77
// gate (STACKBELAY_ALLOW_NO_BACKUP) and is hidden while it is unset.
func (s *Store) SetRollbackMethods(ctx context.Context, id int64, methods []string) error {
	if err := ValidRollbackMethods(methods); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE stacks SET rollback_methods = ? WHERE id = ?`,
		FormatRollbackMethods(CanonicalRollbackMethods(methods)), id)
	if err != nil {
		return fmt.Errorf("updating stack %d: %w", id, err)
	}
	return expectOneRow(res, fmt.Sprintf("stack %d", id))
}

// expectOneRow turns "0 rows affected" into ErrNotFound.
func expectOneRow(res sql.Result, what string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%s: %w", what, ErrNotFound)
	}
	return nil
}
