package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/jobs"
	"github.com/bit-engineering/stackbelay/internal/store"
)

// fakeValidator rejects files that contain "invalid" and records what it
// was called with.
type fakeValidator struct {
	mu       sync.Mutex
	calls    []string // "dir name"
	contents [][]byte // the compose content of each call (nil = from disk)
	envs     [][]byte // the env content of each call (nil = from disk)
}

func (f *fakeValidator) ValidateCompose(_ context.Context, dir, name string, content, env []byte) error {
	f.mu.Lock()
	f.calls = append(f.calls, dir+" "+name)
	f.contents = append(f.contents, content)
	f.envs = append(f.envs, env)
	f.mu.Unlock()
	if strings.Contains(string(content), "invalid") || strings.Contains(string(env), "invalid") {
		return fmt.Errorf("%w: validating %s: services.app.imagee false schema", docker.ErrInvalidCompose, name)
	}
	return nil
}

const oldCompose = "\nservices:\n  app:\n    image: nginx:1.26\n" // leading empty line on purpose

func TestComposeEditor(t *testing.T) {
	e, alice, _ := setupJobsEnv(t) // web has a repository; alice may back up web
	e.setupLogs()                  // stack directories for web and db
	v := &fakeValidator{}
	e.server.Compose = v
	webFile := filepath.Join(e.server.StacksRoot, "web", "compose.yaml")
	if err := os.WriteFile(webFile, []byte(oldCompose), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Admins only: no tab and no access for other users.
	if r := e.do(alice, http.MethodGet, "/stacks/web", nil, nil); strings.Contains(r.body, `/stacks/web/compose"`) {
		t.Fatal("Compose tab shown to a non-admin")
	}
	expect(t, e.do(alice, http.MethodGet, "/stacks/web/compose", nil, nil), http.StatusForbidden, "")
	aliceToken := csrfOf(e, alice, "/stacks/web")
	expect(t, e.do(alice, http.MethodPost, "/stacks/web/compose",
		url.Values{"csrf_token": {aliceToken}, "content_compose": {"services: {}\n"}}, nil), http.StatusForbidden, "")

	// The editor shows both files (the leading empty line survives); the
	// .env does not exist yet and invites creating it.
	r := e.get("/stacks/web/compose")
	expect(t, r, http.StatusOK, "")
	base := jobs.SHA256Hex([]byte(oldCompose))
	if !strings.Contains(r.body, "rows=\"30\">\n\nservices:") || !strings.Contains(r.body, `name="base_compose" value="`+base+`"`) ||
		!strings.Contains(r.body, `data-file-tab="compose">compose.yaml`) || !strings.Contains(r.body, `data-file-tab="env">.env`) ||
		!strings.Contains(r.body, `name="content_env"`) || !strings.Contains(r.body, "placeholder=\"# not existing yet") ||
		!strings.Contains(r.body, `aria-current="page">Compose`) {
		t.Fatalf("editor page:\n%s", r.body)
	}
	token := e.csrf("/stacks/web/compose")
	form := func(pairs ...string) url.Values {
		v := url.Values{"csrf_token": {token}}
		for i := 0; i < len(pairs); i += 2 {
			v.Set(pairs[i], pairs[i+1])
		}
		return v
	}
	post := func(stack string, f url.Values) response { return e.post("/stacks/"+stack+"/compose", f) }
	// The fake queue never runs jobs; finish each one so the next job of
	// the stack can be queued.
	finish := func(id string) {
		t.Helper()
		if err := e.st.FinishJob(ctx, id, jobs.StateSucceeded, "snap", "", store.JobResult{}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}

	// Rejected by compose: message shown, text kept, no job.
	r = post("web", form("content_compose", "services:\n  app:\n    imagee: invalid\n", "base_compose", base))
	if r.status != http.StatusUnprocessableEntity || !strings.Contains(r.body, "docker compose rejected the files: validating compose.yaml") ||
		!strings.Contains(r.body, "imagee: invalid") {
		t.Fatalf("invalid: %d\n%s", r.status, r.body)
	}
	// Unchanged content (sent with CRLF like a browser) is not applied.
	if r = post("web", form("content_compose", strings.ReplaceAll(oldCompose, "\n", "\r\n"), "base_compose", base)); !strings.Contains(r.body, "There are no changes.") {
		t.Fatalf("no changes: %d", r.status)
	}

	// Valid change: CRLF normalized, job with content and checksums.
	newContent := "services:\n  app:\n    image: nginx:1.27\n"
	r = post("web", form("content_compose", strings.ReplaceAll(newContent, "\n", "\r\n"), "base_compose", base))
	if r.status != http.StatusSeeOther || !strings.HasPrefix(r.location, jobLocation) {
		t.Fatalf("apply: %d %s", r.status, r.body)
	}
	id := strings.TrimPrefix(r.location, jobLocation)
	j, err := e.st.JobByID(ctx, id)
	if err != nil || j.Type != jobs.TypeComposeApply || j.Options.ComposeFile != "compose.yaml" ||
		j.Options.ComposeBaseSHA256 != base || j.Options.ComposeSHA256 != jobs.SHA256Hex([]byte(newContent)) ||
		j.Options.EnvSHA256 != "" {
		t.Fatalf("job %+v, %v", j, err)
	}
	if content, err := e.st.JobFileContent(ctx, id, store.JobFileCompose); err != nil || string(content) != newContent {
		t.Fatalf("job content %q, %v", content, err)
	}
	if got, _ := os.ReadFile(webFile); string(got) != oldCompose {
		t.Fatal("the manager changed the compose file itself")
	}
	if len(v.calls) != 2 || v.calls[1] != filepath.Join(e.server.StacksRoot, "web")+" compose.yaml" ||
		string(v.contents[1]) != newContent || v.envs[1] != nil {
		t.Fatalf("validator calls %v", v.calls)
	}
	// Job page: admin may cancel, alice may view only.
	r = e.get("/jobs/" + id)
	if !strings.Contains(r.body, "<h1>Compose change of") || !strings.Contains(r.body, "/cancel") ||
		!strings.Contains(r.body, "compose.previous") {
		t.Fatalf("job page:\n%s", r.body)
	}
	if r := e.do(alice, http.MethodGet, "/jobs/"+id, nil, nil); r.status != http.StatusOK || strings.Contains(r.body, "/cancel") {
		t.Fatalf("alice on the job page: %d", r.status)
	}
	expect(t, e.do(alice, http.MethodPost, "/jobs/"+id+"/cancel", url.Values{"csrf_token": {aliceToken}}, nil), http.StatusForbidden, "")
	finish(id)

	// The file changed on disk since the editor was opened: refused, text kept.
	if err := os.WriteFile(webFile, []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r = post("web", form("content_compose", "services:\n  mine: {}\n", "base_compose", base))
	if r.status != http.StatusConflict || !strings.Contains(r.body, "was changed after you opened it") ||
		!strings.Contains(r.body, "mine: {}") || !strings.Contains(r.body, `name="base_compose" value="`+base+`"`) {
		t.Fatalf("conflict: %d\n%s", r.status, r.body)
	}
	curBase := jobs.SHA256Hex([]byte("services: {}\n"))

	// Without repository (db) and only restic in the list: the chain is
	// empty — the editor shows the gate message and applying is refused.
	db, _ := e.st.StackByName(ctx, "db")
	if err := e.st.SetRollbackMethods(ctx, db.ID, []string{"restic"}); err != nil {
		t.Fatal(err)
	}
	dbBase := jobs.SHA256Hex([]byte("services: {}\n"))
	r = e.get("/stacks/db/compose")
	if !strings.Contains(r.body, "no rollback method available") {
		t.Fatalf("db editor:\n%s", r.body)
	}
	if r = post("db", form("content_compose", "services:\n  x: {}\n", "base_compose", dbBase)); r.status != http.StatusBadRequest {
		t.Fatalf("gated apply: %d", r.status)
	}
	// With continue-without in the list (env gate open): the editor warns
	// standing and applying runs.
	if err := e.st.SetRollbackMethods(ctx, db.ID, []string{"none"}); err != nil {
		t.Fatal(err)
	}
	r = e.get("/stacks/db/compose")
	if !strings.Contains(r.body, "without a rollback point") {
		t.Fatalf("db editor with continue-without:\n%s", r.body)
	}
	r = post("db", form("content_compose", "services:\n  x: {}\n", "base_compose", dbBase))
	if r.status != http.StatusSeeOther {
		t.Fatalf("apply with continue-without: %d %s", r.status, r.body)
	}

	// Size and text checks.
	if r = post("web", form("content_compose", "services: {}\n"+strings.Repeat("#", jobs.MaxComposeBytes), "base_compose", curBase)); r.status != http.StatusUnprocessableEntity {
		t.Fatalf("too large: %d", r.status)
	}
	if r = post("web", form("content_compose", "  \n", "base_compose", curBase)); r.status != http.StatusUnprocessableEntity {
		t.Fatalf("empty: %d", r.status)
	}
	// Beyond the editor's form limit: a clear answer, not a CSRF error.
	if r = post("web", form("content_compose", strings.Repeat("x", 1<<20), "base_compose", "x")); r.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("huge post: %d", r.status)
	}

	// --- The .env (issue #71) ---

	// An existing .env is shown with its content and base checksum.
	envFile := filepath.Join(e.server.StacksRoot, "web", ".env")
	if err := os.WriteFile(envFile, []byte("TAG=old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	envBase := jobs.SHA256Hex([]byte("TAG=old\n"))
	r = e.get("/stacks/web/compose")
	if !strings.Contains(r.body, `name="base_env" value="`+envBase+`"`) || !strings.Contains(r.body, "TAG=old") ||
		strings.Contains(r.body, "not existing yet") {
		t.Fatalf("editor with .env:\n%s", r.body)
	}

	// An env-only change: one job with the .env content, the compose file
	// untouched; the validator sees the new .env and the compose file
	// from disk.
	r = post("web", form("content_compose", "services: {}\n", "base_compose", curBase,
		"content_env", "TAG=new\n", "base_env", envBase))
	if r.status != http.StatusSeeOther {
		t.Fatalf("env apply: %d\n%s", r.status, r.body)
	}
	id = strings.TrimPrefix(r.location, jobLocation)
	j, err = e.st.JobByID(ctx, id)
	if err != nil || j.Options.EnvSHA256 != jobs.SHA256Hex([]byte("TAG=new\n")) || j.Options.EnvBaseSHA256 != envBase ||
		j.Options.ComposeSHA256 != "" || j.Options.ComposeFile != "" {
		t.Fatalf("env job %+v, %v", j, err)
	}
	if content, err := e.st.JobFileContent(ctx, id, store.JobFileEnv); err != nil || string(content) != "TAG=new\n" {
		t.Fatalf("job env content %q, %v", content, err)
	}
	if _, err := e.st.JobFileContent(ctx, id, store.JobFileCompose); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("compose content of an env-only job: %v", err)
	}
	last := len(v.calls) - 1
	if v.contents[last] != nil || string(v.envs[last]) != "TAG=new\n" {
		t.Fatalf("validator saw content %q, env %q", v.contents[last], v.envs[last])
	}
	r = e.get("/jobs/" + id)
	if !strings.Contains(r.body, "<th>.env</th>") || !strings.Contains(r.body, "env.previous") {
		t.Fatalf("env job page:\n%s", r.body)
	}
	finish(id)

	// The .env changed on disk since the editor was opened: refused.
	if err := os.WriteFile(envFile, []byte("TAG=other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r = post("web", form("content_compose", "services: {}\n", "base_compose", curBase,
		"content_env", "TAG=mine\n", "base_env", envBase))
	if r.status != http.StatusConflict || !strings.Contains(r.body, ".env was changed after you opened it") ||
		!strings.Contains(r.body, "TAG=mine") {
		t.Fatalf("env conflict: %d\n%s", r.status, r.body)
	}

	// A conflict outranks an invalid file; both problems are shown.
	r = post("web", form("content_compose", "", "base_compose", curBase,
		"content_env", "TAG=mine\n", "base_env", envBase))
	if r.status != http.StatusConflict || !strings.Contains(r.body, "compose.yaml must not be empty") ||
		!strings.Contains(r.body, ".env was changed after you opened it") {
		t.Fatalf("conflict outranks invalid: %d\n%s", r.status, r.body)
	}

	// A missing .env left empty is no change; typed content creates it.
	if err := os.Remove(envFile); err != nil {
		t.Fatal(err)
	}
	r = post("web", form("content_compose", "services: {}\n", "base_compose", curBase, "content_env", "", "base_env", ""))
	if !strings.Contains(r.body, "There are no changes.") {
		t.Fatalf("empty env: %d", r.status)
	}
	r = post("web", form("content_compose", "services: {}\n", "base_compose", curBase,
		"content_env", "A=1\n", "base_env", ""))
	if r.status != http.StatusSeeOther {
		t.Fatalf("env create: %d\n%s", r.status, r.body)
	}
	id = strings.TrimPrefix(r.location, jobLocation)
	j, err = e.st.JobByID(ctx, id)
	if err != nil || j.Options.EnvBaseSHA256 != "" || j.Options.EnvSHA256 != jobs.SHA256Hex([]byte("A=1\n")) {
		t.Fatalf("create job %+v, %v", j, err)
	}
	r = e.get("/jobs/" + id)
	if !strings.Contains(r.body, "the file did not exist and was created") {
		t.Fatalf("create job page:\n%s", r.body)
	}
	finish(id)

	// A .env created on disk after the editor was opened: refused.
	r = e.get("/stacks/web/compose") // editor sees no .env again
	if err := os.WriteFile(envFile, []byte("A=2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r = post("web", form("content_compose", "services: {}\n", "base_compose", curBase,
		"content_env", "A=3\n", "base_env", ""))
	if r.status != http.StatusConflict || !strings.Contains(r.body, ".env was created after you opened it") {
		t.Fatalf("env created conflict: %d\n%s", r.status, r.body)
	}

	// The validator rejects a bad new .env.
	envBase = jobs.SHA256Hex([]byte("A=2\n"))
	r = post("web", form("content_compose", "services: {}\n", "base_compose", curBase,
		"content_env", "bad: invalid\n", "base_env", envBase))
	if r.status != http.StatusUnprocessableEntity || !strings.Contains(r.body, "docker compose rejected the files") {
		t.Fatalf("invalid env: %d\n%s", r.status, r.body)
	}

	// Both files changed: one job with both contents.
	r = post("web", form("content_compose", "services:\n  app: {}\n", "base_compose", curBase,
		"content_env", "A=4\n", "base_env", envBase))
	if r.status != http.StatusSeeOther {
		t.Fatalf("both: %d\n%s", r.status, r.body)
	}
	id = strings.TrimPrefix(r.location, jobLocation)
	j, err = e.st.JobByID(ctx, id)
	if err != nil || j.Options.ComposeSHA256 == "" || j.Options.EnvSHA256 == "" {
		t.Fatalf("both job %+v, %v", j, err)
	}
	if c, _ := e.st.JobFileContent(ctx, id, store.JobFileCompose); string(c) != "services:\n  app: {}\n" {
		t.Fatalf("both job compose %q", c)
	}
	if c, _ := e.st.JobFileContent(ctx, id, store.JobFileEnv); string(c) != "A=4\n" {
		t.Fatalf("both job env %q", c)
	}
	finish(id)

	actions := auditActions(t, e.st)
	if actions["job.create"] != 5 {
		t.Fatalf("audit %v", actions)
	}
	entries, _ := e.st.ListAuditBefore(ctx, 0, 100)
	for _, en := range entries {
		if strings.Contains(en.Detail, "nginx") || strings.Contains(en.Detail, "TAG=") {
			t.Fatal("audit contains the file content")
		}
	}
}

func TestComposeEditorUnavailable(t *testing.T) {
	e := newEnv(t, true, true)
	e.setupStacks()
	e.setupLogs()
	e.loginAdmin()
	// web has no repository in this env: give it a tar chain so applies run.
	web, _ := e.st.StackByName(context.Background(), "web")
	if err := e.st.SetRollbackMethods(context.Background(), web.ID, []string{"tar"}); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(e.server.StacksRoot, "web", "compose.yaml")
	if err := os.WriteFile(big, []byte(strings.Repeat("#", jobs.MaxComposeBytes+1)), 0o644); err != nil {
		t.Fatal(err)
	}
	r := e.get("/stacks/web/compose")
	// The compose file is not editable, but the .env editor still is.
	if !strings.Contains(r.body, "larger than 256 KiB") || strings.Contains(r.body, `name="content_compose"`) ||
		!strings.Contains(r.body, `name="content_env"`) {
		t.Fatalf("large file:\n%s", r.body)
	}
	// An env-only change still applies while the compose file is too
	// large to edit.
	v := &fakeValidator{}
	e.server.Compose = v
	token := e.csrf("/stacks/web/compose")
	r = e.post("/stacks/web/compose", url.Values{
		"csrf_token": {token}, "content_env": {"A=1\n"}, "base_env": {""},
	})
	if r.status != http.StatusSeeOther {
		t.Fatalf("env-only apply with large compose file: %d\n%s", r.status, r.body)
	}
	id := strings.TrimPrefix(r.location, jobLocation)
	j, err := e.st.JobByID(context.Background(), id)
	if err != nil || j.Options.EnvSHA256 == "" || j.Options.ComposeSHA256 != "" {
		t.Fatalf("job %+v, %v", j, err)
	}
	if content, err := e.st.JobFileContent(context.Background(), id, store.JobFileEnv); err != nil || string(content) != "A=1\n" {
		t.Fatalf("env content %q, %v", content, err)
	}
	// The validator saw the new .env and the compose file from disk.
	if len(v.calls) != 1 || v.contents[0] != nil || string(v.envs[0]) != "A=1\n" {
		t.Fatalf("validator calls %v", v.calls)
	}

	if err := os.RemoveAll(filepath.Join(e.server.StacksRoot, "db")); err != nil {
		t.Fatal(err)
	}
	if r := e.get("/stacks/db/compose"); !strings.Contains(r.body, "The stack directory is missing.") {
		t.Fatalf("missing dir:\n%s", r.body)
	}
	if !regexp.MustCompile(`href="/stacks/web/compose"`).MatchString(e.get("/stacks/web").body) {
		t.Fatal("Compose tab missing for admins")
	}
	_ = store.Job{}
}

// mergeSubmission: the pure per-file merge of the compose editor
// (conflicts outrank invalid content; the typed text is always kept).
func TestMergeSubmission(t *testing.T) {
	base := composeFile{Key: fieldCompose, Name: "compose.yml", Content: "old", BaseSHA256: "aaa"}

	t.Run("unchanged", func(t *testing.T) {
		res := mergeSubmission(base, "old", "aaa")
		if res.problem != 0 || res.file.Changed || res.file.Problem != "" {
			t.Errorf("unchanged: %+v", res)
		}
	})
	t.Run("changed clean", func(t *testing.T) {
		res := mergeSubmission(base, "new", "aaa")
		if res.problem != 0 || !res.file.Changed || res.file.Content != "new" || res.file.BaseSHA256 != "aaa" {
			t.Errorf("changed: %+v", res)
		}
	})
	t.Run("conflict changed outranks", func(t *testing.T) {
		res := mergeSubmission(base, "new", "bbb")
		if res.problem != 2 || !strings.Contains(res.file.Problem, "was changed") {
			t.Errorf("conflict: %+v", res)
		}
		if res.file.Content != "new" {
			t.Error("typed text not kept")
		}
	})
	t.Run("conflict created", func(t *testing.T) {
		res := mergeSubmission(base, "new", "")
		if res.problem != 2 || !strings.Contains(res.file.Problem, "was created") {
			t.Errorf("created: %+v", res)
		}
	})
	t.Run("conflict removed", func(t *testing.T) {
		missing := composeFile{Key: fieldEnv, Name: ".env", Content: "", BaseSHA256: ""}
		res := mergeSubmission(missing, "new", "aaa")
		if res.problem != 2 || !strings.Contains(res.file.Problem, "was removed") {
			t.Errorf("removed: %+v", res)
		}
	})
	t.Run("missing env left empty is unchanged", func(t *testing.T) {
		missing := composeFile{Key: fieldEnv, Name: ".env", Content: "", BaseSHA256: ""}
		res := mergeSubmission(missing, "", "")
		if res.problem != 0 || res.file.Changed {
			t.Errorf("empty missing env: %+v", res)
		}
	})
	t.Run("empty content invalid", func(t *testing.T) {
		res := mergeSubmission(base, "   ", "aaa")
		if res.problem != 1 || !strings.Contains(res.file.Problem, "must not be empty") {
			t.Errorf("empty: %+v", res)
		}
		if !res.file.Changed {
			t.Error("changed file with a validation problem still counts as changed")
		}
	})
	t.Run("too large invalid", func(t *testing.T) {
		big := strings.Repeat("x", jobs.MaxComposeBytes+1)
		res := mergeSubmission(base, big, "aaa")
		if res.problem != 1 || !strings.Contains(res.file.Problem, "must not be larger") {
			t.Errorf("too large: %+v", res)
		}
	})
	t.Run("non-UTF8 invalid", func(t *testing.T) {
		res := mergeSubmission(base, "a\xffb", "aaa")
		if res.problem != 1 || !strings.Contains(res.file.Problem, "must be UTF-8") {
			t.Errorf("non-UTF8: %+v", res)
		}
	})
	t.Run("conflict skips validation", func(t *testing.T) {
		// A conflicted file is not also judged for its content.
		res := mergeSubmission(base, "", "bbb")
		if res.problem != 2 || !strings.Contains(res.file.Problem, "was changed") {
			t.Errorf("conflict+empty: %+v", res)
		}
	})
}
