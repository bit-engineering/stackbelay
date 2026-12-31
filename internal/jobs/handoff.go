package jobs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/restic"
	"github.com/bit-engineering/stackbelay/internal/rollback"
	"github.com/bit-engineering/stackbelay/internal/stacks"
)

// Files in a job directory (/data/jobs/<id> in the manager, /job in the
// worker). The manager writes the spec, the worker writes status and log.
// Files rather than the database are the handoff channel because the
// manager may be stopped while the job runs (self-backup).
const (
	SpecFile   = "spec.json"
	StatusFile = "status.json"
	LogFile    = "log.txt"
	// ContainerLogsFile holds the live container logs of the stack during
	// the job (docker compose logs --follow), started before the first
	// state-changing Docker operation (issue #61).
	ContainerLogsFile = "container-logs.txt"
	// ComposeNewFile is the new compose file of a compose-apply job
	// (written by the manager); ComposePreviousFile the replaced one
	// (written by the worker, for a manual revert). EnvNewFile and
	// EnvPreviousFile are the same for the stack's .env (issue #71), which
	// the editor can also change or create.
	ComposeNewFile      = "compose.new"
	ComposePreviousFile = "compose.previous"
	EnvNewFile          = "env.new"
	EnvPreviousFile     = "env.previous"
)

// Limits of the cleanup options in a spec (it is at most maxSpecBytes).
const (
	MaxImageMinAgeHours = 24 * 3650
	MaxKeepImages       = 500
)

const (
	handoffVersion = 1
	maxSpecBytes   = 64 << 10
	maxStatusBytes = 1 << 20
)

// Type is the kind of job.
type Type string

// Job types.
const (
	TypeBackup  Type = "backup"
	TypeRestore Type = "restore"
	TypeUpdate  Type = "update"
	// TypeComposeApply applies an edited compose file (compose editor).
	TypeComposeApply Type = "compose-apply"
	// TypeStop, TypeStart and TypeRestart stop, start or restart a stack
	// without backup (see Pipeline.Stop, Start, Restart).
	TypeStop    Type = "stop"
	TypeStart   Type = "start"
	TypeRestart Type = "restart"
	// TypeUp ("docker compose up --detach") and TypeDown ("docker compose
	// down", volumes kept) create or remove the stack's containers without
	// backup (see Pipeline.Up, Down).
	TypeUp   Type = "up"
	TypeDown Type = "down"
)

// TypeCleanup removes stopped orphan containers of the discovered stacks
// and old dangling images (issue #19). It is a host job: it belongs to no
// stack and runs alone.
const TypeCleanup Type = "cleanup"

// Host reports whether t is a host job, not tied to a stack.
func (t Type) Host() bool { return t == TypeCleanup }

// Control reports whether t only stops and/or starts the stack, without
// backup and without repository.
func (t Type) Control() bool {
	return t == TypeStop || t == TypeStart || t == TypeRestart || t == TypeUp || t == TypeDown
}

// Restarts reports whether a job of type t stops a running stack and
// starts it again — the types that can leave a stack down that ran
// before (the worker checks those for services left down, the
// notifications name them). A restore restarts only when it starts the
// stack (noStart false).
func (t Type) Restarts(noStart bool) bool {
	switch t {
	case TypeBackup, TypeUpdate, TypeComposeApply:
		return true
	case TypeRestore:
		return !noStart
	}
	return false
}

// State is the state of a job.
type State string

// Job states: queued -> running -> succeeded | failed | cancelled.
const (
	StateQueued    State = "queued"
	StateRunning   State = "running"
	StateSucceeded State = "succeeded"
	StateFailed    State = "failed"
	StateCancelled State = "cancelled"
)

// Final reports whether no further state change will happen.
func (s State) Final() bool {
	return s == StateSucceeded || s == StateFailed || s == StateCancelled
}

// jobIDPattern matches a ULID (Crockford base32, 26 characters).
var jobIDPattern = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)

// ValidJobID reports whether id is a well-formed job id.
func ValidJobID(id string) bool { return jobIDPattern.MatchString(id) }

// Spec describes one job. It contains no credentials: those reach the
// worker as environment variables of its container.
type Spec struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
	Type    Type   `json:"type"`
	Stack   string `json:"stack"`

	// Restore options.
	SnapshotID string `json:"snapshot_id,omitempty"`
	NoStart    bool   `json:"no_start,omitempty"`
	PinImages  bool   `json:"pin_images,omitempty"` // see RestoreOptions.PinImages
	// TagFallback (restore with PinImages): see RestoreOptions.TagFallback.
	TagFallback bool `json:"tag_fallback,omitempty"`
	// Import: the first restore of a stack from another host; its
	// directory does not exist yet, or is left by an incomplete import
	// (Pipeline.Import).
	Import bool `json:"import,omitempty"`
	// LimitDownloadKiB (restore): restic --limit-download, KiB/s; 0 = none.
	LimitDownloadKiB int `json:"limit_download_kib,omitempty"`
	// CarryOverJobs is set when the manager restores (or updates, for the
	// rollback) its own stack: the manager's jobs directory, relative to
	// the stack directory (e.g. "data/jobs"). See RestoreOptions.CarryOver.
	CarryOverJobs string `json:"carry_over_jobs,omitempty"`

	// NoBackup is obsolete (issue #76/#77): the per-job no-backup
	// confirmation was replaced by the stack's rollback-method list. The
	// field is still accepted so job directories written by older versions
	// can be read (strict decoding); it is only used to derive the chain
	// of specs written before issue #76 (empty Methods).
	NoBackup bool `json:"no_backup,omitempty"`
	// Methods is the ordered rollback-method chain (issue #76): the
	// manager's configuration-level selection from the stack's list
	// (rollback.MethodRestic, MethodTar, MethodNone), in canonical order.
	// The worker walks it at job start and re-checks availability itself
	// (repository reachability for restic). Empty means a single restic
	// entry, or none when NoBackup is set (specs written before issue #76).
	Methods []string `json:"methods,omitempty"`
	// MethodDrops lists the entries of the stack's rollback-method list
	// that are unavailable by configuration (issue #76/#77). The worker
	// skips them in the walk — info-logged with their reason, not tried
	// and not counted as positions — and names them in the error when no
	// entry wins.
	MethodDrops []rollback.Drop `json:"method_drops,omitempty"`
	// ObsoleteOnlyIfNew is ignored: every update skips when there is no
	// new image (issue #41). It is still accepted so that job directories
	// written by older versions can be read (strict decoding) when the
	// manager rebuilds its job list after restoring its own stack.
	ObsoleteOnlyIfNew bool `json:"only_if_new,omitempty"`

	// Cleanup options (host job, Stack is empty): see CleanupOptions.
	ImageMinAgeHours int      `json:"image_min_age_hours,omitempty"`
	KeepImages       []string `json:"keep_images,omitempty"`

	// Compose-apply options: SHA-256 (hex) of the new content (in
	// ComposeNewFile / EnvNewFile) and of the file the editor started
	// from. The .env is optional; an empty EnvBaseSHA256 means it did not
	// exist when the editor opened (the job creates it). At least one of
	// the two files is part of the job.
	ComposeSHA256     string `json:"compose_sha256,omitempty"`
	ComposeBaseSHA256 string `json:"compose_base_sha256,omitempty"`
	EnvSHA256         string `json:"env_sha256,omitempty"`
	EnvBaseSHA256     string `json:"env_base_sha256,omitempty"`

	// Informational, for a manager that has to rebuild its job list from
	// the job directories (after restoring its own stack). The worker
	// ignores them.
	Trigger   string `json:"trigger,omitempty"`   // "manual" or "schedule"
	Requester string `json:"requester,omitempty"` // username, "" for scheduled jobs
}

// specOptionFields lists the option fields of Spec outside the common
// ones (version, id, type, stack, trigger, requester), each with the job
// types that may carry it. Validate checks every set field against this
// table once — a new option is added here, not excluded by hand in
// several cases. The table is per field rather than per option group
// because CarryOverJobs may be carried by restore and change jobs alike.
var specOptionFields = []struct {
	name    string
	set     func(Spec) bool
	allowed []Type
}{
	{"image minimum age", func(s Spec) bool { return s.ImageMinAgeHours != 0 }, []Type{TypeCleanup}},
	{"kept images", func(s Spec) bool { return len(s.KeepImages) > 0 }, []Type{TypeCleanup}},
	{"snapshot id", func(s Spec) bool { return s.SnapshotID != "" }, []Type{TypeRestore}},
	{"no-start", func(s Spec) bool { return s.NoStart }, []Type{TypeRestore}},
	{"pin-images", func(s Spec) bool { return s.PinImages }, []Type{TypeRestore}},
	{"tag fallback", func(s Spec) bool { return s.TagFallback }, []Type{TypeRestore}},
	{"import", func(s Spec) bool { return s.Import }, []Type{TypeRestore}},
	{"download limit", func(s Spec) bool { return s.LimitDownloadKiB != 0 }, []Type{TypeRestore}},
	{"carry-over", func(s Spec) bool { return s.CarryOverJobs != "" }, []Type{TypeRestore, TypeUpdate, TypeComposeApply}},
	{"no-backup", func(s Spec) bool { return s.NoBackup }, []Type{TypeUpdate, TypeComposeApply}},
	{"rollback methods", func(s Spec) bool { return len(s.Methods) > 0 }, []Type{TypeUpdate, TypeComposeApply}},
	{"rollback method drops", func(s Spec) bool { return len(s.MethodDrops) > 0 }, []Type{TypeUpdate, TypeComposeApply}},
	{"compose checksums", func(s Spec) bool {
		return s.ComposeSHA256 != "" || s.ComposeBaseSHA256 != "" || s.EnvSHA256 != "" || s.EnvBaseSHA256 != ""
	}, []Type{TypeComposeApply}},
}

// Validate checks all fields. The worker calls it on every spec it reads.
func (s Spec) Validate() error {
	switch {
	case s.Version != handoffVersion:
		return fmt.Errorf("unsupported spec version %d", s.Version)
	case !ValidJobID(s.ID):
		return fmt.Errorf("invalid job id %q", truncate(s.ID))
	case s.Type.Host() && s.Stack != "":
		return errors.New("a host job has no stack")
	case !s.Type.Host() && !stacks.ValidName(s.Stack):
		return fmt.Errorf("invalid stack name %q", truncate(s.Stack))
	}
	for _, m := range s.Methods {
		if !rollback.Known(rollback.Method(m)) {
			return fmt.Errorf("invalid rollback method %q", truncate(m))
		}
	}
	inChain := make(map[string]bool, len(s.Methods))
	for _, m := range s.Methods {
		inChain[m] = true
	}
	for _, d := range s.MethodDrops {
		if d.Method == "" || d.Reason == "" {
			return errors.New("rollback method drop without method or reason")
		}
		if inChain[string(d.Method)] {
			return fmt.Errorf("rollback method %q both in the chain and dropped", truncate(string(d.Method)))
		}
	}
	// Every option field may be carried only by the job types listed for
	// it in specOptionFields.
	for _, f := range specOptionFields {
		if f.set(s) && !slices.Contains(f.allowed, s.Type) {
			return fmt.Errorf("%s set on a job of type %s", f.name, s.Type)
		}
	}
	if s.LimitDownloadKiB < 0 || s.LimitDownloadKiB > restic.MaxLimitKiB {
		return fmt.Errorf("invalid download limit %d KiB/s", s.LimitDownloadKiB)
	}
	if s.Import && s.CarryOverJobs != "" {
		return errors.New("an import restores into a new directory: no carry-over option")
	}
	switch {
	case s.Trigger != "" && s.Trigger != "manual" && s.Trigger != "schedule":
		return fmt.Errorf("invalid trigger %q", truncate(s.Trigger))
	case len(s.Requester) > 64 || strings.ContainsFunc(s.Requester, func(r rune) bool { return r < ' ' }):
		return errors.New("invalid requester")
	}
	if s.TagFallback && !s.PinImages {
		return errors.New("the tag fallback needs a restore with pinned image versions")
	}
	switch s.Type {
	case TypeRestore:
		if !restic.SnapshotIDPattern.MatchString(s.SnapshotID) {
			return fmt.Errorf("invalid snapshot id %q", truncate(s.SnapshotID))
		}
		if s.CarryOverJobs != "" && !ValidCarryOver(s.CarryOverJobs) {
			return fmt.Errorf("invalid carry-over directory %q", truncate(s.CarryOverJobs))
		}
	case TypeUpdate, TypeComposeApply:
		// The pre-stop snapshot is always taken (with a repository).
		if s.CarryOverJobs != "" && !ValidCarryOver(s.CarryOverJobs) {
			return fmt.Errorf("invalid carry-over directory %q", truncate(s.CarryOverJobs))
		}
		if s.Type == TypeComposeApply {
			if err := validateComposeApplyFiles(s); err != nil {
				return err
			}
		}
	case TypeCleanup:
		if s.ImageMinAgeHours < 0 || s.ImageMinAgeHours > MaxImageMinAgeHours {
			return fmt.Errorf("invalid image minimum age %d h", s.ImageMinAgeHours)
		}
		if len(s.KeepImages) > MaxKeepImages {
			return fmt.Errorf("too many images to keep (%d, at most %d)", len(s.KeepImages), MaxKeepImages)
		}
		for _, id := range s.KeepImages {
			if !docker.ValidImageID(id) {
				return fmt.Errorf("invalid image id %q", truncate(id))
			}
		}
	case TypeBackup, TypeStop, TypeStart, TypeRestart, TypeUp, TypeDown:
		// No per-type validation beyond the option field table.
	default:
		return fmt.Errorf("unknown job type %q", truncate(string(s.Type)))
	}
	return nil
}

// validateComposeApplyFiles checks the file checksums of a compose-apply
// spec: the main compose file and/or the stack's .env, each with the
// SHA-256 of the new content and of the content the editor started from.
// An empty EnvBaseSHA256 means the .env did not exist when the editor
// opened (the job creates it); the compose file always exists.
func validateComposeApplyFiles(s Spec) error {
	compose := s.ComposeSHA256 != "" || s.ComposeBaseSHA256 != ""
	env := s.EnvSHA256 != "" || s.EnvBaseSHA256 != ""
	switch {
	case !compose && !env:
		return errors.New("a compose-apply without any file")
	case compose && (!sha256HexPattern.MatchString(s.ComposeSHA256) || !sha256HexPattern.MatchString(s.ComposeBaseSHA256)):
		return errors.New("invalid compose checksums")
	case env && !sha256HexPattern.MatchString(s.EnvSHA256):
		return errors.New("invalid env checksum")
	case env && s.EnvBaseSHA256 != "" && !sha256HexPattern.MatchString(s.EnvBaseSHA256):
		return errors.New("invalid env base checksum")
	}
	return nil
}

// Status is written by the worker on every state change.
type Status struct {
	Version    int        `json:"version"`
	ID         string     `json:"id"`
	State      State      `json:"state"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Error      string     `json:"error,omitempty"`
	// Code classifies the failure for the notifications (see
	// FailureCode); empty for old workers and uncoded failures.
	Code FailureCode `json:"code,omitempty"`

	Snapshot        string `json:"snapshot,omitempty"`          // backup, update: final snapshot; restore: restored snapshot
	PreStopSnapshot string `json:"pre_stop_snapshot,omitempty"` // backup, update
	SafetySnapshot  string `json:"safety_snapshot,omitempty"`   // restore
	RolledBack      bool   `json:"rolled_back,omitempty"`       // update: failed and restored to Snapshot
	Unchanged       bool   `json:"unchanged,omitempty"`         // update "only if new": no new image, nothing done
	// ImagesChanged: update, compose apply: services whose running image
	// (image id) differs after the change. ReplacedImages: the image ids
	// they ran before.
	ImagesChanged  []string `json:"images_changed,omitempty"`
	ReplacedImages []string `json:"replaced_images,omitempty"`
	// Unpinned: restore with TagFallback: services that started with their
	// tag because their recorded image version was gone (issue #12).
	Unpinned []string `json:"unpinned,omitempty"`
	// Cleanup: what was removed (FreedBytes: sizes of the removed images).
	RemovedContainers int   `json:"removed_containers,omitempty"`
	RemovedImages     int   `json:"removed_images,omitempty"`
	FreedBytes        int64 `json:"freed_bytes,omitempty"`
	// ServicesDown: a failed backup, update, compose apply or restore:
	// services that ran before the job and do not run after it, i.e. the
	// job left the stack (partly) down (notifications, issue #47).
	ServicesDown []string `json:"services_down,omitempty"`
	// StackStoppedAt / StackStartedAt: when the job stopped the running
	// stack and started it again (Pipeline.StackDowntime; issue #48).
	StackStoppedAt *time.Time `json:"stack_stopped_at,omitempty"`
	StackStartedAt *time.Time `json:"stack_started_at,omitempty"`
}

// WriteSpec writes spec.json into dir (manager side).
func WriteSpec(dir string, s Spec) error {
	s.Version = handoffVersion
	if err := s.Validate(); err != nil {
		return fmt.Errorf("invalid job spec: %w", err)
	}
	return writeJSONAtomic(filepath.Join(dir, SpecFile), s)
}

// ReadSpec reads and validates spec.json from dir. Unknown fields are
// rejected so that a newer manager cannot silently pass options an older
// worker would ignore.
func ReadSpec(dir string) (Spec, error) {
	var s Spec
	if err := readJSON(filepath.Join(dir, SpecFile), maxSpecBytes, true, &s); err != nil {
		return Spec{}, fmt.Errorf("reading job spec: %w", err)
	}
	if err := s.Validate(); err != nil {
		return Spec{}, fmt.Errorf("invalid job spec: %w", err)
	}
	return s, nil
}

// WriteStatus atomically replaces status.json in dir (worker side).
func WriteStatus(dir string, s Status) error {
	s.Version = handoffVersion
	return writeJSONAtomic(filepath.Join(dir, StatusFile), s)
}

// ReadStatus reads status.json from dir (manager side). It returns an error
// wrapping fs.ErrNotExist if the worker has not written it yet.
func ReadStatus(dir string) (Status, error) {
	var s Status
	if err := readJSON(filepath.Join(dir, StatusFile), maxStatusBytes, false, &s); err != nil {
		return Status{}, fmt.Errorf("reading job status: %w", err)
	}
	if s.Version != handoffVersion {
		return Status{}, fmt.Errorf("unsupported status version %d", s.Version)
	}
	return s, nil
}

// writeJSONAtomic writes v to a temporary file and renames it over path, so
// readers never see a partially written file.
func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := MatchDirOwner(tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// MatchDirOwner gives path the owner and group of its directory. The
// worker runs as root, the manager possibly not; the manager created the
// job directory, so files the worker writes there must belong to the
// manager's user to be readable (they are mode 0600). Without permission
// to change the owner (worker not root) it does nothing.
func MatchDirOwner(path string) error {
	dir, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return err
	}
	st, ok := dir.Sys().(*syscall.Stat_t)
	if !ok || os.Geteuid() != 0 {
		return nil
	}
	if err := os.Lchown(path, int(st.Uid), int(st.Gid)); err != nil {
		return fmt.Errorf("changing owner of %s: %w", filepath.Base(path), err)
	}
	return nil
}

func readJSON(path string, limit int64, strict bool, v any) error {
	f, err := os.Open(path) //nolint:gosec // G304: path is inside the job directory
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > limit {
		return fmt.Errorf("%s is too large", filepath.Base(path))
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("parsing %s: %w", filepath.Base(path), err)
	}
	return nil
}

// RedactingWriter replaces secret values in everything written through it.
// It is used for job logs; slog writes one record per Write call, so a
// secret cannot be split across calls.
type RedactingWriter struct {
	w       io.Writer
	secrets []string
}

// NewRedactingWriter returns a writer that replaces each of secrets
// with "[REDACTED]" (the marker and the 4-byte minimum live in
// restic.Redact, so every output path redacts the same way).
func NewRedactingWriter(w io.Writer, secrets []string) *RedactingWriter {
	return &RedactingWriter{w: w, secrets: secrets}
}

// Write implements io.Writer. It reports len(p) on success even if the
// redacted output has a different length.
func (r *RedactingWriter) Write(p []byte) (int, error) {
	s := restic.Redact(string(p), r.secrets)
	if _, err := io.WriteString(r.w, s); err != nil {
		return 0, err
	}
	return len(p), nil
}
