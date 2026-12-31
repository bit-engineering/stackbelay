package jobs

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bit-engineering/stackbelay/internal/rollback"
)

const testJobID = "01JCZ8G3T4S5V6W7X8Y9Z0ABCD"

func TestSpecRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := Spec{ID: testJobID, Type: TypeRestore, Stack: "web", SnapshotID: "0123abcd", NoStart: true, PinImages: true,
		CarryOverJobs: "data/jobs", Trigger: "manual", Requester: "alice"}
	if err := WriteSpec(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadSpec(dir)
	if err != nil {
		t.Fatal(err)
	}
	want.Version = 1
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestUpdateSpecRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := Spec{ID: testJobID, Type: TypeUpdate, Stack: "web", CarryOverJobs: "data/jobs", Trigger: "manual"}
	if err := WriteSpec(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadSpec(dir)
	if err != nil {
		t.Fatal(err)
	}
	want.Version = 1
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// Issue #76: a change spec carries the rollback-method chain and the
// entries dropped by configuration.
func TestUpdateSpecChainRoundTrip(t *testing.T) {
	for _, want := range []Spec{
		{ID: testJobID, Type: TypeUpdate, Stack: "web", Methods: []string{"restic", "reflink", "tar", "none"}},
		{ID: testJobID, Type: TypeUpdate, Stack: "web", Methods: []string{"tar"},
			MethodDrops: []rollback.Drop{{Method: rollback.MethodRestic, Reason: "the stack has no repository configured"}}},
		{ID: testJobID, Type: TypeComposeApply, Stack: "web", Methods: []string{"none"}, NoBackup: true,
			ComposeSHA256: strings.Repeat("a", 64), ComposeBaseSHA256: strings.Repeat("b", 64)},
		{ID: testJobID, Type: TypeUpdate, Stack: "web", Methods: []string{"none"}},
	} {
		dir := t.TempDir()
		if err := WriteSpec(dir, want); err != nil {
			t.Fatalf("WriteSpec(%+v): %v", want, err)
		}
		got, err := ReadSpec(dir)
		if err != nil {
			t.Fatalf("ReadSpec(%+v): %v", want, err)
		}
		want.Version = 1
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	}
}

// Job directories written before issue #41 may carry only_if_new; it is
// accepted (the manager reads them when it rebuilds its job list) and
// ignored.
func TestReadSpecObsoleteOnlyIfNew(t *testing.T) {
	dir := t.TempDir()
	data := `{"version":1,"id":"` + testJobID + `","type":"update","stack":"web","only_if_new":true}`
	if err := os.WriteFile(filepath.Join(dir, SpecFile), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSpec(dir); err != nil {
		t.Fatal(err)
	}
}

func TestComposeApplySpecRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := Spec{ID: testJobID, Type: TypeComposeApply, Stack: "web", ComposeSHA256: strings.Repeat("a", 64),
		ComposeBaseSHA256: strings.Repeat("b", 64), EnvSHA256: strings.Repeat("c", 64),
		EnvBaseSHA256: strings.Repeat("d", 64), NoBackup: true}
	if err := WriteSpec(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadSpec(dir)
	if err != nil {
		t.Fatal(err)
	}
	want.Version = 1
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// Only the .env changed (issue #71); an empty EnvBaseSHA256 means the file
// did not exist when the editor opened and is created by the job.
func TestComposeApplyEnvOnlySpecRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := Spec{ID: testJobID, Type: TypeComposeApply, Stack: "web", EnvSHA256: strings.Repeat("c", 64)}
	if err := WriteSpec(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadSpec(dir)
	if err != nil {
		t.Fatal(err)
	}
	want.Version = 1
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestControlSpecRoundTrip(t *testing.T) {
	for _, typ := range []Type{TypeStop, TypeStart, TypeRestart} {
		dir := t.TempDir()
		want := Spec{ID: testJobID, Type: typ, Stack: "web", Trigger: "manual", Requester: "carol"}
		if err := WriteSpec(dir, want); err != nil {
			t.Fatal(err)
		}
		got, err := ReadSpec(dir)
		if err != nil {
			t.Fatal(err)
		}
		want.Version = 1
		if !reflect.DeepEqual(got, want) || !got.Type.Control() {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	}
	if TypeBackup.Control() || TypeUpdate.Control() {
		t.Fatal("Control() true for a job with backup")
	}
}

func TestReadSpecRejects(t *testing.T) {
	tests := []struct {
		name string
		json string
	}{
		{"not json", `{`},
		{"unknown field", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"web","command":"rm -rf /"}`},
		{"wrong version", `{"version":2,"id":"` + testJobID + `","type":"backup","stack":"web"}`},
		{"bad id", `{"version":1,"id":"../x","type":"backup","stack":"web"}`},
		{"bad type", `{"version":1,"id":"` + testJobID + `","type":"prune","stack":"web"}`},
		{"stack path", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"../etc"}`},
		{"invalid stack name", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"-web"}`},
		{"restore without snapshot", `{"version":1,"id":"` + testJobID + `","type":"restore","stack":"web"}`},
		{"restore with flag-like snapshot", `{"version":1,"id":"` + testJobID + `","type":"restore","stack":"web","snapshot_id":"--help"}`},
		{"backup with restore option", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"web","no_start":true}`},
		{"backup with pinned images", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"web","pin_images":true}`},
		{"tag fallback without pinning", `{"version":1,"id":"` + testJobID + `","type":"restore","stack":"web","snapshot_id":"0123abcd","tag_fallback":true}`},
		{"tag fallback on a backup", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"web","tag_fallback":true}`},
		{"removed option no_pre_stop (#34)", `{"version":1,"id":"` + testJobID + `","type":"update","stack":"web","no_pre_stop":true}`},
		{"removed option pre_stop (#34)", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"web","pre_stop":true}`},
		{"carry-over outside the stack", `{"version":1,"id":"` + testJobID + `","type":"restore","stack":"web","snapshot_id":"0123abcd","carry_over_jobs":"../manager/data"}`},
		{"absolute carry-over", `{"version":1,"id":"` + testJobID + `","type":"restore","stack":"web","snapshot_id":"0123abcd","carry_over_jobs":"/data/jobs"}`},
		{"update with snapshot", `{"version":1,"id":"` + testJobID + `","type":"update","stack":"web","snapshot_id":"0123abcd"}`},
		{"update with bad carry-over", `{"version":1,"id":"` + testJobID + `","type":"update","stack":"web","carry_over_jobs":"../x"}`},
		{"no-backup on a backup", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"web","no_backup":true}`},
		{"no-backup on a restore", `{"version":1,"id":"` + testJobID + `","type":"restore","stack":"web","snapshot_id":"0123abcd","no_backup":true}`},
		{"compose-apply without checksums", `{"version":1,"id":"` + testJobID + `","type":"compose-apply","stack":"web"}`},
		{"compose checksum on an update", `{"version":1,"id":"` + testJobID + `","type":"update","stack":"web","compose_sha256":"` + strings.Repeat("a", 64) + `"}`},
		{"env checksum on an update", `{"version":1,"id":"` + testJobID + `","type":"update","stack":"web","env_sha256":"` + strings.Repeat("a", 64) + `"}`},
		{"compose-apply with bad checksum", `{"version":1,"id":"` + testJobID + `","type":"compose-apply","stack":"web","compose_sha256":"../x","compose_base_sha256":"` + strings.Repeat("a", 64) + `"}`},
		{"compose-apply with bad env checksum", `{"version":1,"id":"` + testJobID + `","type":"compose-apply","stack":"web","env_sha256":"../x"}`},
		{"compose-apply with env base but no env checksum", `{"version":1,"id":"` + testJobID + `","type":"compose-apply","stack":"web","env_base_sha256":"` + strings.Repeat("a", 64) + `"}`},
		{"compose-apply with bad env base checksum", `{"version":1,"id":"` + testJobID + `","type":"compose-apply","stack":"web","env_sha256":"` + strings.Repeat("a", 64) + `","env_base_sha256":"../x"}`},
		{"carry-over on a backup", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"web","carry_over_jobs":"data/jobs"}`},
		{"start with snapshot", `{"version":1,"id":"` + testJobID + `","type":"start","stack":"web","snapshot_id":"0123abcd"}`},
		{"restart with carry-over", `{"version":1,"id":"` + testJobID + `","type":"restart","stack":"web","carry_over_jobs":"data/jobs"}`},
		{"restart without backup flag", `{"version":1,"id":"` + testJobID + `","type":"restart","stack":"web","no_backup":true}`},
		{"start with compose checksum", `{"version":1,"id":"` + testJobID + `","type":"start","stack":"web","compose_sha256":"` + strings.Repeat("a", 64) + `"}`},
		{"start with env checksum", `{"version":1,"id":"` + testJobID + `","type":"start","stack":"web","env_sha256":"` + strings.Repeat("a", 64) + `"}`},
		{"cleanup with a stack", `{"version":1,"id":"` + testJobID + `","type":"cleanup","stack":"web"}`},
		{"cleanup with negative age", `{"version":1,"id":"` + testJobID + `","type":"cleanup","image_min_age_hours":-1}`},
		{"cleanup keeping a bad id", `{"version":1,"id":"` + testJobID + `","type":"cleanup","keep_images":["--force"]}`},
		{"cleanup options on a backup", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"web","image_min_age_hours":5}`},
		{"stack job without stack", `{"version":1,"id":"` + testJobID + `","type":"backup"}`},
		{"import on a backup", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"web","import":true}`},
		{"removed option in_place (#33)", `{"version":1,"id":"` + testJobID + `","type":"restore","stack":"web","snapshot_id":"0123abcd","in_place":true}`},
		{"removed option skip_safety_snapshot (#33)", `{"version":1,"id":"` + testJobID + `","type":"restore","stack":"web","snapshot_id":"0123abcd","skip_safety_snapshot":true}`},
		{"negative download limit", `{"version":1,"id":"` + testJobID + `","type":"restore","stack":"web","snapshot_id":"0123abcd","limit_download_kib":-5}`},
		{"download limit on an update", `{"version":1,"id":"` + testJobID + `","type":"update","stack":"web","limit_download_kib":5}`},
		{"bad trigger", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"web","trigger":"cron"}`},
		{"control chars in requester", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"web","requester":"a\nb"}`},
		{"invalid rollback method", `{"version":1,"id":"` + testJobID + `","type":"update","stack":"web","methods":["restic","bogus"]}`},
		{"rollback methods on a backup", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"web","methods":["restic"]}`},
		{"method both chained and dropped", `{"version":1,"id":"` + testJobID + `","type":"update","stack":"web","methods":["restic"],"method_drops":[{"method":"restic","reason":"x"}]}`},
		{"drop without reason", `{"version":1,"id":"` + testJobID + `","type":"update","stack":"web","methods":["tar"],"method_drops":[{"method":"restic"}]}`},
		{"method drops on a backup", `{"version":1,"id":"` + testJobID + `","type":"backup","stack":"web","method_drops":[{"method":"restic","reason":"x"}]}`},
		{"too large", `{"version":1,"x":"` + strings.Repeat("a", 70<<10) + `"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, SpecFile), []byte(tt.json), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadSpec(dir); err == nil {
				t.Fatal("expected error")
			}
		})
	}
	if _, err := ReadSpec(t.TempDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing spec: want ErrNotExist, got %v", err)
	}
}

func TestStatusRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if _, err := ReadStatus(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("want ErrNotExist before first write, got %v", err)
	}
	started := time.Date(2026, 11, 14, 8, 0, 0, 0, time.UTC)
	want := Status{ID: testJobID, State: StateFailed, StartedAt: &started, FinishedAt: &started, Error: "boom", Snapshot: "abc"}
	if err := WriteStatus(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadStatus(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateFailed || got.Error != "boom" || !got.StartedAt.Equal(started) || got.Version != 1 {
		t.Fatalf("got %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, StatusFile+".tmp")); !os.IsNotExist(err) {
		t.Fatal("temporary file left behind")
	}
}

func TestRedactingWriter(t *testing.T) {
	var buf bytes.Buffer
	w := NewRedactingWriter(&buf, []string{"s3cret-pw", "ab", ""})
	n, err := w.Write([]byte("password s3cret-pw, short ab\n"))
	if err != nil || n != 29 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if got := buf.String(); got != "password [REDACTED], short ab\n" {
		t.Fatalf("got %q", got)
	}
}

func TestStateFinal(t *testing.T) {
	for s, want := range map[State]bool{StateQueued: false, StateRunning: false, StateSucceeded: true, StateFailed: true, StateCancelled: true} {
		if s.Final() != want {
			t.Errorf("%s.Final() = %v", s, !want)
		}
	}
}

func TestCleanupSpecRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := Spec{ID: testJobID, Type: TypeCleanup, ImageMinAgeHours: 168,
		KeepImages: []string{"sha256:" + strings.Repeat("a", 64)}, Trigger: "schedule"}
	if err := WriteSpec(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadSpec(dir)
	want.Version = handoffVersion
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if !got.Type.Host() || TypeBackup.Host() {
		t.Fatal("Host wrong")
	}
	tooMany := want
	tooMany.KeepImages = make([]string, MaxKeepImages+1)
	for i := range tooMany.KeepImages {
		tooMany.KeepImages[i] = want.KeepImages[0]
	}
	if err := WriteSpec(t.TempDir(), tooMany); err == nil {
		t.Fatal("too many images to keep accepted")
	}
}

// TestSpecValidateOptionFields pins the option field table: which job
// type may carry which option, and the unified membership message.
func TestSpecValidateOptionFields(t *testing.T) {
	spec := func(t Type) Spec {
		return Spec{Version: handoffVersion, ID: testJobID, Type: t, Stack: "web"}
	}
	for _, tt := range []struct {
		name    string
		mutate  func(*Spec)
		typ     Type
		wantErr string
	}{
		{"no-start on a backup", func(s *Spec) { s.NoStart = true }, TypeBackup, "no-start set on a job of type backup"},
		{"snapshot id on an update", func(s *Spec) { s.SnapshotID = "0123abcd" }, TypeUpdate, "snapshot id set on a job of type update"},
		{"methods on a restore", func(s *Spec) { s.Methods = []string{"restic"} }, TypeRestore, "rollback methods set on a job of type restore"},
		{"no-backup on a cleanup", func(s *Spec) { s.NoBackup = true; s.Stack = "" }, TypeCleanup, "no-backup set on a job of type cleanup"},
		{"compose checksums on an update", func(s *Spec) { s.ComposeSHA256 = strings.Repeat("a", 64) }, TypeUpdate, "compose checksums set on a job of type update"},
		{"kept images on a backup", func(s *Spec) { s.KeepImages = []string{"sha256:ab"} }, TypeBackup, "kept images set on a job of type backup"},
		{"carry-over on a backup", func(s *Spec) { s.CarryOverJobs = "data/jobs" }, TypeBackup, "carry-over set on a job of type backup"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := spec(tt.typ)
			tt.mutate(&s)
			err := s.Validate()
			if err == nil || err.Error() != tt.wantErr {
				t.Errorf("Validate() = %v, want %q", err, tt.wantErr)
			}
		})
	}
	// Carry-over is allowed on restore and change jobs alike.
	for _, typ := range []Type{TypeRestore, TypeUpdate, TypeComposeApply} {
		s := spec(typ)
		s.CarryOverJobs = "data/jobs"
		if typ == TypeRestore {
			s.SnapshotID = "0123abcd"
		}
		if typ == TypeComposeApply {
			s.ComposeSHA256 = strings.Repeat("a", 64)
			s.ComposeBaseSHA256 = strings.Repeat("b", 64)
		}
		if err := s.Validate(); err != nil {
			t.Errorf("carry-over on %s: %v", typ, err)
		}
	}
}
