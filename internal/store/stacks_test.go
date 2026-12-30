package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSyncStacks(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	steps := []struct {
		discovered []string
		want       map[string]bool // name -> present
	}{
		{[]string{"web", "db"}, map[string]bool{"db": true, "web": true}},
		{[]string{"web"}, map[string]bool{"db": false, "web": true}},                          // db vanished: kept, not present
		{[]string{"web", "db", "new"}, map[string]bool{"db": true, "new": true, "web": true}}, // db is back
		{nil, map[string]bool{"db": false, "new": false, "web": false}},
	}
	// StackByName, not ListStacks: a vanished stack that was never set up
	// is removed and left out of the list (issue #54), but its record stays.
	ids := map[string]int64{}
	for i, step := range steps {
		if err := s.SyncStacks(ctx, step.discovered); err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, name := range []string{"web", "db", "new"} {
			st, err := s.StackByName(ctx, name)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			got[st.Name] = st.Present
			if id, ok := ids[st.Name]; ok && id != st.ID {
				t.Errorf("step %d: id of %s changed from %d to %d", i, st.Name, id, st.ID)
			}
			ids[st.Name] = st.ID
		}
		if !reflect.DeepEqual(got, step.want) {
			t.Fatalf("step %d: got %v, want %v", i, got, step.want)
		}
	}
}

func TestRollbackMethods(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.SyncStacks(ctx, []string{"web"}); err != nil {
		t.Fatal(err)
	}
	st, err := s.StackByName(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	// The default (issue #76/#78): restic, reflink and tar — tar works
	// without any setup, reflink and restic are pre-armed until their
	// precondition holds (a supporting filesystem, an assigned repository).
	if st.RollbackMethods != DefaultRollbackMethods || !reflect.DeepEqual(st.Methods(), []string{"restic", "reflink", "tar"}) {
		t.Fatalf("default rollback methods: %+v", st)
	}

	// A custom list is stored in canonical order, read back, and kept
	// across a re-sync.
	if err := s.SetRollbackMethods(ctx, st.ID, []string{"none", "tar"}); err != nil {
		t.Fatal(err)
	}
	st, err = s.StackByName(ctx, "web")
	if err != nil || st.RollbackMethods != "tar,none" || !reflect.DeepEqual(st.Methods(), []string{"tar", "none"}) {
		t.Fatalf("stored rollback methods: %+v, %v", st, err)
	}
	if err := s.SyncStacks(ctx, []string{"web"}); err != nil {
		t.Fatal(err)
	}
	if st, err = s.StackByName(ctx, "web"); err != nil || !reflect.DeepEqual(st.Methods(), []string{"tar", "none"}) {
		t.Fatalf("rollback methods lost on re-sync: %+v, %v", st, err)
	}

	// Invalid lists are rejected.
	for _, methods := range [][]string{nil, {}, {"bogus"}, {"tar", "tar"}} {
		if err := s.SetRollbackMethods(ctx, st.ID, methods); err == nil {
			t.Errorf("SetRollbackMethods(%v) succeeded", methods)
		}
	}
	if err := s.SetRollbackMethods(ctx, 999999, []string{"tar"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetRollbackMethods on unknown stack: %v", err)
	}

	// Parse/format round trip.
	if got := ParseRollbackMethods(FormatRollbackMethods([]string{"restic", "tar"})); !reflect.DeepEqual(got, []string{"restic", "tar"}) {
		t.Errorf("parse/format round trip: %v", got)
	}
	if got := ParseRollbackMethods(""); got != nil {
		t.Errorf("ParseRollbackMethods(\"\") = %v", got)
	}
}

func TestStackByName(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.SyncStacks(ctx, []string{"web"}); err != nil {
		t.Fatal(err)
	}
	if st, err := s.StackByName(ctx, "web"); err != nil || st.Name != "web" || !st.Present {
		t.Fatalf("StackByName = %+v, %v", st, err)
	}
	if _, err := s.StackByName(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

// Migration 0016 (issue #37) drops the stack-level enabled flag: the
// schedules of a disabled stack are disabled, the others are unchanged.
func TestScheduleEnabledMigration(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	raw, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := raw.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL) STRICT`)
	for _, m := range ms {
		if m.version > 15 {
			break
		}
		exec(m.sql)
		exec(`INSERT INTO schema_migrations VALUES (?, ?, '2026-11-01T00:00:00Z')`, m.version, m.name)
	}
	exec(`INSERT INTO stacks (id, name, enabled) VALUES (1, 'on', 1), (2, 'off', 0)`)
	exec(`INSERT INTO schedules (id, stack_id, cron_expr, job_type, enabled) VALUES
	      (1, 1, '@daily', 'backup', 1), (2, 1, '@weekly', 'update', 0), (3, 2, '@daily', 'backup', 1)`)
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, dbPath, testBox(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for id, want := range map[int64]bool{1: true, 2: false, 3: false} {
		if sc, err := s.ScheduleByID(ctx, id); err != nil || sc.Enabled != want {
			t.Errorf("schedule %d: %+v, %v; want enabled=%v", id, sc, err, want)
		}
	}
}

// SeenPresent (issue #27): false only for an imported stack that was never
// on disk; once present, it stays true when the directory vanishes.
func TestStackSeenPresent(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.SyncStacks(ctx, []string{"web"}); err != nil {
		t.Fatal(err)
	}
	cloud, err := s.CreateImportedStack(ctx, "cloud", "old-host")
	if err != nil || cloud.SeenPresent || cloud.Present {
		t.Fatalf("imported: %+v, %v", cloud, err)
	}
	if err := s.SetStackPresent(ctx, cloud.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncStacks(ctx, nil); err != nil { // both vanish
		t.Fatal(err)
	}
	for _, name := range []string{"web", "cloud"} {
		if st, _ := s.StackByName(ctx, name); st.Present || !st.SeenPresent {
			t.Errorf("%s after vanishing: %+v", name, st)
		}
	}
}

// Migration 0017 marks existing records as seen, except imported stacks
// that are not present and were never restored successfully.
func TestSeenPresentMigration(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	raw, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := raw.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL) STRICT`)
	for _, m := range ms {
		if m.version > 16 {
			break
		}
		exec(m.sql)
		exec(`INSERT INTO schema_migrations VALUES (?, ?, '2026-11-01T00:00:00Z')`, m.version, m.name)
	}
	exec(`INSERT INTO stacks (id, name, present, source_host) VALUES
	      (1, 'here', 1, ''), (2, 'vanished', 0, ''), (3, 'imported', 0, 'old-host'), (4, 'moved-and-gone', 0, 'old-host')`)
	exec(`INSERT INTO jobs (id, stack_id, type, trigger, state, options, queued_at, finished_at, result)
	      VALUES ('01AAAAAAAAAAAAAAAAAAAAAAA1', 4, 'restore', 'manual', 'succeeded', '{}', '2026-11-01T10:00:00Z', '2026-11-01T11:00:00Z', '{}')`)
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, dbPath, testBox(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for name, want := range map[string]bool{"here": true, "vanished": true, "imported": false, "moved-and-gone": true} {
		if st, err := s.StackByName(ctx, name); err != nil || st.SeenPresent != want {
			t.Errorf("%s: %+v, %v; want seen_present=%v", name, st, err, want)
		}
	}
}

func TestSetStackIntent(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.SyncStacks(ctx, []string{"web"}); err != nil {
		t.Fatal(err)
	}
	st, err := s.StackByName(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	if st.Backup != BackupRequired || st.Run != RunAlways || st.StandbyNote != "" {
		t.Fatalf("defaults: %+v", st)
	}

	steps := []struct {
		backup   BackupIntent
		run      RunIntent
		note     string
		wantNote string
	}{
		{BackupNotNeeded, RunStandby, "moving from nas01", "moving from nas01"},
		{BackupRequired, RunOnDemand, "dropped", ""}, // a note only stays with standby
	}
	for i, step := range steps {
		if err := s.SetStackIntent(ctx, st.ID, step.backup, step.run, step.note); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		list, err := s.StackSummaries(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := list[0].Stack
		if got.Backup != step.backup || got.Run != step.run || got.StandbyNote != step.wantNote {
			t.Errorf("step %d: got %+v", i, got)
		}
	}

	if err := s.SetStackIntent(ctx, st.ID, "bogus", RunAlways, ""); err == nil {
		t.Error("an invalid intent was stored")
	}
	if err := s.SetStackIntent(ctx, 999, BackupRequired, RunAlways, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown stack: %v", err)
	}
}

func TestSelectMethods(t *testing.T) {
	// Issue #76/#77: the configuration-level evaluation of the method
	// list — the chain the dispatcher hands to the worker and the web
	// gates derive from.
	for _, tc := range []struct {
		name          string
		list          string
		hasRepo       bool
		allowNoBackup bool
		reflinkOK     bool
		wantChain     []string
		wantWon       bool
		wantNeedsRepo bool
		wantDrops     int
	}{
		{"restic only, repo", "restic", true, false, false, []string{"restic"}, false, true, 0},
		{"restic only, no repo", "restic", false, false, false, nil, false, false, 1},
		{"default list, repo, reflink ok", "restic,reflink,tar", true, false, true, []string{"restic", "reflink", "tar"}, false, false, 0},
		{"default list, repo, no reflink", "restic,reflink,tar", true, false, false, []string{"restic", "tar"}, false, false, 1},
		{"default list, no repo, reflink ok", "restic,reflink,tar", false, false, true, []string{"reflink", "tar"}, false, false, 1},
		{"default list, no repo, no reflink", "restic,reflink,tar", false, false, false, []string{"tar"}, false, false, 2},
		{"restic+none, repo, gate open", "restic,none", true, true, false, []string{"restic", "none"}, false, false, 0},
		{"restic+none, repo, gate closed", "restic,none", true, false, false, []string{"restic"}, false, true, 1},
		{"restic+none, no repo, gate open", "restic,none", false, true, false, []string{"none"}, true, false, 1},
		{"restic+none, no repo, gate closed", "restic,none", false, false, false, nil, false, false, 2},
		{"reflink+none, reflink ok, gate open", "reflink,none", false, true, true, []string{"reflink", "none"}, false, false, 0},
		{"reflink+none, no reflink, gate open", "reflink,none", false, true, false, []string{"none"}, true, false, 1},
		{"tar only, no repo", "tar", false, false, false, []string{"tar"}, false, false, 0},
		{"tar before none", "tar,none", false, true, false, []string{"tar", "none"}, false, false, 0},
		{"stored non-canonically: none,tar", "none,tar", false, true, false, []string{"tar", "none"}, false, false, 0},
		{"stored non-canonically: tar,restic", "tar,restic", true, false, false, []string{"restic", "tar"}, false, false, 0},
		{"reflink before restic stored non-canonically", "tar,reflink,restic", true, false, true, []string{"restic", "reflink", "tar"}, false, false, 0},
		{"none only, gate open", "none", false, true, false, []string{"none"}, true, false, 0},
		{"none only, gate closed", "none", true, false, false, nil, false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := Stack{RollbackMethods: tc.list}
			sel := st.SelectMethods(tc.hasRepo, tc.allowNoBackup, tc.reflinkOK)
			if !reflect.DeepEqual(sel.Chain, tc.wantChain) {
				t.Errorf("chain = %v, want %v", sel.Chain, tc.wantChain)
			}
			if sel.WonWithoutSnapshot != tc.wantWon {
				t.Errorf("WonWithoutSnapshot = %t, want %t", sel.WonWithoutSnapshot, tc.wantWon)
			}
			if sel.NeedsRepo() != tc.wantNeedsRepo {
				t.Errorf("NeedsRepo = %t, want %t", sel.NeedsRepo(), tc.wantNeedsRepo)
			}
			if len(sel.Dropped) != tc.wantDrops {
				t.Errorf("dropped = %v, want %d entries", sel.Dropped, tc.wantDrops)
			}
		})
	}
}

// Migration 0025 (issue #76/#77/#78) adds the rollback-method list with
// the default 'restic,reflink,tar' — no backfill: schedules that ran
// without backup under 0.1 get the default list (a tar snapshot, reflink
// on supporting filesystems, restic once a repository is assigned), and
// admins re-enable continue-without themselves behind
// STACKBELAY_ALLOW_NO_BACKUP. The schedules.no_backup column is dropped.
func TestRollbackMethodsMigration(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	raw, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	ms, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := raw.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL) STRICT`)
	for _, m := range ms {
		if m.version > 24 {
			break
		}
		exec(m.sql)
		exec(`INSERT INTO schema_migrations VALUES (?, ?, '2026-11-01T00:00:00Z')`, m.version, m.name)
	}
	exec(`INSERT INTO stacks (id, name) VALUES (1, 'web'), (2, 'db'), (3, 'plain')`)
	// db opted in under 0.1 (no-backup update schedule), web has a plain
	// update schedule, plain has no schedule.
	exec(`INSERT INTO schedules (id, stack_id, cron_expr, job_type, no_backup, enabled) VALUES
	      (1, 2, '@daily', 'update', 1, 1), (2, 1, '@daily', 'update', 0, 1)`)
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, dbPath, testBox(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for name, want := range map[string]string{"db": "restic,reflink,tar", "web": "restic,reflink,tar", "plain": "restic,reflink,tar"} {
		st, err := s.StackByName(ctx, name)
		if err != nil || st.RollbackMethods != want {
			t.Errorf("stack %s: rollback_methods = %q, %v; want %q", name, st.RollbackMethods, err, want)
		}
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('schedules') WHERE name = 'no_backup'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("schedules.no_backup column still present")
	}
}
