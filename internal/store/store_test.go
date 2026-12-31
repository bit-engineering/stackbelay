package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bit-engineering/stackbelay/internal/secrets"
)

// testBox returns a secrets box with a fixed test key.
func testBox(t *testing.T) *secrets.Box {
	t.Helper()
	b, err := secrets.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// openTest opens a fresh database in a temp directory.
func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "test.db"), testBox(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestOpenAppliesMigrationsOnce(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	for i := 0; i < 2; i++ { // second open must not re-apply
		s, err := Open(ctx, dbPath, testBox(t))
		if err != nil {
			t.Fatalf("open #%d: %v", i+1, err)
		}
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		ms, _ := loadMigrations()
		if n != len(ms) {
			t.Fatalf("open #%d: %d migrations recorded, want %d", i+1, n, len(ms))
		}
		_ = s.Close()
	}
}

func TestPragmas(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	var fk int
	var mode string
	if err := s.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if fk != 1 || mode != "wal" {
		t.Fatalf("foreign_keys=%d journal_mode=%s", fk, mode)
	}
	// Foreign keys are actually enforced.
	_, err := s.db.ExecContext(ctx, `INSERT INTO snapshots (repo_id, snapshot_id, short_id, time, hostname, paths) VALUES (999, 'x', 'x', 't', 'h', '[]')`)
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("expected foreign key error, got %v", err)
	}
}

func TestNewerSchemaIsRejected(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(ctx, dbPath, testBox(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (9999, '9999_future.sql', '2030-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if _, err := Open(ctx, dbPath, testBox(t)); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("expected newer-schema error, got %v", err)
	}
}

func TestOpenRejectsBadPath(t *testing.T) {
	for _, p := range []string{"", "/tmp/x.db?_pragma=foreign_keys(0)"} {
		if _, err := Open(context.Background(), p, testBox(t)); err == nil {
			t.Errorf("Open(%q): expected error", p)
		}
	}
}

func TestDatabaseFileIsPrivate(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(context.Background(), dbPath, testBox(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, p := range []string{dbPath, dbPath + "-wal"} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v, want 0600", filepath.Base(p), fi.Mode().Perm())
		}
	}
}

// The constraint classifiers use the driver's typed extended codes, not
// error-string matching.
func TestConstraintClassification(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	insertUser := `INSERT INTO users (id, username, password_hash, created_at) VALUES (?, ?, 'h', '2026-01-01T00:00:00Z')`

	// UNIQUE: duplicate username.
	if _, err := s.db.ExecContext(ctx, insertUser, nil, "u1"); err != nil {
		t.Fatal(err)
	}
	_, err := s.db.ExecContext(ctx, insertUser, nil, "u1")
	if !isUniqueViolation(err) {
		t.Errorf("UNIQUE violation not detected: %v", err)
	}
	if isForeignKeyError(err) {
		t.Errorf("UNIQUE violation misclassified as FK: %v", err)
	}

	// PRIMARY KEY: duplicate explicit id. SQLite prints "UNIQUE constraint
	// failed" for this too — the old string match could not tell the two
	// apart, the typed codes can.
	if _, err := s.db.ExecContext(ctx, insertUser, 100, "u2"); err != nil {
		t.Fatal(err)
	}
	_, err = s.db.ExecContext(ctx, insertUser, 100, "u3")
	if !isUniqueViolation(err) {
		t.Errorf("PRIMARY KEY violation not detected: %v", err)
	}

	// FOREIGN KEY: a session for a nonexistent user.
	_, err = s.db.ExecContext(ctx, `INSERT INTO sessions (id, user_id, csrf_token, expires_at) VALUES ('x', 999, 'c', '2026-01-01T00:00:00Z')`)
	if !isForeignKeyError(err) {
		t.Errorf("FK violation not detected: %v", err)
	}
	if isUniqueViolation(err) {
		t.Errorf("FK violation misclassified as UNIQUE: %v", err)
	}

	// A non-constraint error is neither.
	if isUniqueViolation(errors.New("boom")) || isForeignKeyError(errors.New("boom")) {
		t.Error("plain error classified as constraint violation")
	}
}
