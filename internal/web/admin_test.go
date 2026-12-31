package web

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bit-engineering/stackbelay/internal/jobs"
	"github.com/bit-engineering/stackbelay/internal/store"
)

func TestAdminJobs(t *testing.T) {
	e := newEnv(t, true, true)
	web, db := e.setupStacks()
	ctx := context.Background()
	add := func(id string, stack int64, typ jobs.Type) {
		t.Helper()
		if err := e.st.CreateJob(ctx, store.Job{ID: id, StackID: stack, Type: typ, Trigger: store.TriggerSchedule,
			QueuedAt: e.clock()}); err != nil {
			t.Fatal(err)
		}
	}
	add("job-1", web, jobs.TypeBackup)
	add("job-2", db, jobs.TypeBackup)
	add("job-3", web, jobs.TypeUpdate)
	// job-1 runs; job-2 and job-3 wait.
	if _, ok, err := e.st.ClaimNextJob(ctx, 1, e.clock().Add(time.Second)); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}

	e.loginAdmin()
	r := e.get("/")
	if !strings.Contains(r.body, `<a href="/admin/users">Admin</a>`) {
		t.Errorf("no Admin link in the header:\n%s", r.body)
	}
	r = e.get("/admin/users")
	if !strings.Contains(r.body, `<a href="/admin/users" aria-current="page">Users</a>`) ||
		!strings.Contains(r.body, `<a href="/admin/jobs">Jobs</a>`) {
		t.Errorf("admin tabs missing on the users page:\n%s", r.body)
	}

	for _, path := range []string{"/admin/jobs", "/admin/jobs/live"} {
		r = e.get(path)
		expect(t, r, http.StatusOK, "")
		queue, recent, ok := strings.Cut(r.body, "<h2>Recent jobs</h2>")
		if !ok {
			t.Fatalf("%s: no recent jobs:\n%s", path, r.body)
		}
		// Running first, then the queued jobs, oldest first.
		i1, i2, i3 := strings.Index(queue, "/jobs/job-1"), strings.Index(queue, "/jobs/job-2"), strings.Index(queue, "/jobs/job-3")
		if i1 < 0 || i2 < i1 || i3 < i2 {
			t.Errorf("%s: queue order wrong (%d, %d, %d):\n%s", path, i1, i2, i3, queue)
		}
		if !strings.Contains(queue, `<a href="/stacks/db">db</a>`) || strings.Count(queue, "waiting") != 2 {
			t.Errorf("%s: queue rows wrong:\n%s", path, queue)
		}
		if strings.Count(recent, "/jobs/job-") != 3 {
			t.Errorf("%s: recent jobs wrong:\n%s", path, recent)
		}
	}
	if r := e.get("/admin/jobs/live"); strings.Contains(r.body, "<html") || !strings.Contains(r.body, `id="admin-jobs-live"`) {
		t.Errorf("live answer is not the fragment:\n%s", r.body)
	}

	// Not for other users, and not in their header.
	alice, _ := e.createUser("alice")
	for _, path := range []string{"/admin/jobs", "/admin/jobs/live"} {
		expect(t, e.do(alice, http.MethodGet, path, nil, nil), http.StatusForbidden, "")
	}
	if r := e.do(alice, http.MethodGet, "/", nil, nil); strings.Contains(r.body, "/admin/") {
		t.Errorf("admin link shown to a user:\n%s", r.body)
	}
}

func TestAdminAudit(t *testing.T) {
	e := newEnv(t, true, true)
	web, _ := e.setupStacks()
	ctx := context.Background()
	e.loginAdmin()
	admin, err := e.st.UserByUsername(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddAudit(ctx, store.AuditEntry{UserID: admin.ID, Action: "test.stack", StackID: web,
		Detail: "<b>detail</b>"}); err != nil {
		t.Fatal(err)
	}
	r := e.get("/admin/audit")
	expect(t, r, http.StatusOK, "")
	for _, want := range []string{
		`aria-current="page">Audit log</a>`,
		`<span class="avatar">A</span>admin`,
		`<span class="pill muted"><span class="dot"></span>test.stack</span>`,
		`<a href="/stacks/web"><code class="chip">web</code></a>`,
		"&lt;b&gt;detail&lt;/b&gt;",
		`<span class="pill muted"><span class="dot"></span>login.success</span>`,
		"Audit log", "latest",
	} {
		if !strings.Contains(r.body, want) {
			t.Errorf("audit page lacks %q:\n%s", want, r.body)
		}
	}
	if strings.Contains(r.body, "Older entries") || strings.Contains(r.body, "Newest entries") {
		t.Errorf("paging links on a single page:\n%s", r.body)
	}

	// Pages of 100: fill up, then follow "Older entries" to the end.
	for i := range auditPageSize + 10 {
		if err := e.st.AddAudit(ctx, store.AuditEntry{Action: "test.fill", Detail: "fill " + itoa(int64(i))}); err != nil {
			t.Fatal(err)
		}
	}
	total, _ := e.st.ListAuditBefore(ctx, 0, 10000)
	seen, path := 0, "/admin/audit"
	for pages := 0; path != ""; pages++ {
		if pages > 5 {
			t.Fatal("paging does not end")
		}
		r := e.get(path)
		expect(t, r, http.StatusOK, "")
		seen += strings.Count(r.body, "<tr>") - 1 // header row
		if pages > 0 && !strings.Contains(r.body, `<a href="/admin/audit">Newest entries</a>`) {
			t.Errorf("%s: no link to the newest entries", path)
		}
		path = ""
		if m := olderLink.FindStringSubmatch(r.body); m != nil {
			path = m[1]
		}
	}
	if seen != len(total) {
		t.Errorf("paged through %d entries, want %d", seen, len(total))
	}
	expect(t, e.get("/admin/audit?before=x"), http.StatusBadRequest, "")

	alice, _ := e.createUser("alice")
	expect(t, e.do(alice, http.MethodGet, "/admin/audit", nil, nil), http.StatusForbidden, "")
}

var olderLink = regexp.MustCompile(`<a href="(/admin/audit\?before=\d+)">Older entries</a>`)

// The audit log rows: action pill tones, avatar chips (including the system
// row), stack chips, relative + absolute time, and job id abbreviation in
// the detail.
func TestAdminAuditRows(t *testing.T) {
	e := newEnv(t, true, true)
	web, _ := e.setupStacks()
	ctx := context.Background()
	e.loginAdmin()
	admin, err := e.st.UserByUsername(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	e.server.Hostname = "testhost"
	now := e.now
	ulid := func(c string) string { return "01" + strings.Repeat(c, 24) } // 26 chars, valid ULID alphabet
	add := func(at time.Time, userID int64, action, detail string, stackID int64) {
		t.Helper()
		if err := e.st.AddAudit(ctx, store.AuditEntry{At: at, UserID: userID, Action: action, Detail: detail, StackID: stackID}); err != nil {
			t.Fatal(err)
		}
	}
	idCreate := ulid("A")
	idOk := ulid("B")
	idErr := ulid("C")
	idCancel := ulid("D")
	idDone := ulid("E")
	add(now.Add(-12*time.Minute), admin.ID, "job.create", "job "+idCreate+": host cleanup", 0)
	add(now.Add(-2*time.Hour), admin.ID, "job.finish", "job "+idOk+" (update): succeeded", web)
	add(now.Add(-26*time.Hour), admin.ID, "job.finish", "job "+idErr+" (backup): failed", web)
	add(now.Add(-30*time.Second), admin.ID, "job.finish", "job "+idDone+" (restore): cancelled", 0)
	add(now.Add(-3*time.Hour), admin.ID, "job.cancel", "job "+idCancel, web)
	add(now.Add(-4*time.Hour), 0, "login.failure", `username "ghost"`, 0) // system row
	// Long unbreakable content: a compose-apply detail with a sha256 digest
	// and a long file name (the layout must truncate these in the Detail
	// column only, full text in the title attribute).
	hex := "08687521cf429a6e63a988231f93f991fa06dda3f9131547aa6d92a83522abcd" // 64 hex chars
	longDetail := "compose-apply of docker-compose.yml: sha256 " + hex + ", 4213 bytes, backup: true"
	add(now.Add(-5*time.Hour), admin.ID, "job.create", longDetail, web)
	longName := "compose-apply of a-very-long-compose-file-name-that-exceeds-thirtytwo.yml: sha256 " + hex + ", 1 bytes, backup: false"
	add(now.Add(-6*time.Hour), admin.ID, "job.create", longName, web)

	r := e.get("/admin/audit")
	expect(t, r, http.StatusOK, "")
	for _, want := range []string{
		// Panel header with host and event count.
		"testhost · latest",
		// Time cells: relative primary, absolute muted secondary.
		`<span class="time-rel">12 min ago</span>`,
		`<span class="time-rel">2 h ago</span>`,
		`<span class="time-rel">yesterday</span>`,
		`<span class="time-rel">just now</span>`,
		`<span class="sub">2026-11-14 09:48 UTC</span>`,
		`<span class="sub">2026-11-13 08:00 UTC</span>`,
		// Action pills by tone.
		`<span class="pill info"><span class="dot"></span>job.create</span>`,
		`<span class="pill ok"><span class="dot"></span>job.finish</span>`,
		`<span class="pill err"><span class="dot"></span>job.finish</span>`,
		`<span class="pill warn"><span class="dot"></span>job.finish</span>`,
		`<span class="pill warn"><span class="dot"></span>job.cancel</span>`,
		`<span class="pill muted"><span class="dot"></span>login.failure</span>`,
		// Avatars: admin initial and the system row.
		`<span class="avatar">A</span>admin`,
		`<span class="avatar">S</span><span class="muted">system</span>`,
		// Stack chips: linked, and "—" without a stack.
		`<a href="/stacks/web"><code class="chip">web</code></a>`,
		`<span class="muted">—</span>`,
		// Job id abbreviated in the detail, full id in the title.
		`<code class="job-id" title="` + idCreate + `">01AAAAAA…</code>`,
		`<code class="job-id" title="` + idErr + `">01CCCCCC…</code> (backup): failed`,
		"job <code", // detail sentence kept around the id
		// Fixed layout: explicit widths on the narrow columns, Detail flexes.
		`<th class="c-time">Time</th>`, `<th class="c-user">User</th>`,
		`<th class="c-action">Action</th>`, `<th class="c-stack">Stack</th>`, `<th>Detail</th>`,
		// Long tokens shortened in the rendered text, full detail in the title.
		"sha256:08687521…",
		"a-very-long-compose-file…",
		`<td class="detail" title="` + longDetail + `">`,
	} {
		if !strings.Contains(r.body, want) {
			t.Errorf("audit page lacks %q:\n%s", want, r.body)
		}
	}
	// The full job id and the full digest appear only in title attributes,
	// never as rendered text.
	if strings.Contains(r.body, ">"+idCreate+"<") {
		t.Errorf("full job id rendered as text:\n%s", r.body)
	}
	if n := strings.Count(r.body, hex); n != 2 { // once per title attribute of the two long entries
		t.Errorf("full digest appears %d times, want 2 (title attributes only)", n)
	}
}
