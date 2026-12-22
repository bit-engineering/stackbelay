package web

import (
	"html/template"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bit-engineering/stackbelay/internal/jobs"
	"github.com/bit-engineering/stackbelay/internal/store"
)

// adminRecentJobs is the number of jobs of all stacks on the admin Jobs tab.
const adminRecentJobs = 50

// adminJobsLive is the polled part of the admin Jobs tab.
type adminJobsLive struct {
	Active []store.Job // running, then queued, each oldest first
	Recent []store.Job // newest first, all stacks
}

// adminJobs shows the job queue and the recent jobs of all stacks (admin
// only).
func (s *Server) adminJobs(w http.ResponseWriter, r *http.Request) {
	live, err := s.loadAdminJobs(r)
	if err != nil {
		s.internalError(w, r, "listing jobs", err)
		return
	}
	s.render(w, r, http.StatusOK, "admin_jobs.html", pageData{Title: "Jobs", Data: live})
}

// adminJobsLiveFragment answers the HTMX poll of the admin Jobs tab.
func (s *Server) adminJobsLiveFragment(w http.ResponseWriter, r *http.Request) {
	live, err := s.loadAdminJobs(r)
	if err != nil {
		s.internalError(w, r, "listing jobs", err)
		return
	}
	s.renderPartial(w, "admin_jobs.html", "admin-jobs-live", live)
}

func (s *Server) loadAdminJobs(r *http.Request) (adminJobsLive, error) {
	var live adminJobsLive
	var err error
	if live.Active, err = s.Store.ActiveJobs(r.Context()); err != nil {
		return live, err
	}
	live.Recent, err = s.Store.ListJobs(r.Context(), 0, adminRecentJobs)
	return live, err
}

// auditPageSize is the number of audit entries per page.
const auditPageSize = 100

// auditRow is one row of the audit log table: the entry plus its display
// derivation (avatar initial, action pill tone, rendered detail).
type auditRow struct {
	At           time.Time
	User         string // display name; "system" when there is no known user
	Initial      string // avatar letter
	System       bool   // no known user (e.g. a failed login for an unknown name)
	Action       string
	Tone         string // action pill tone: "info", "ok", "err", "warn", "muted"
	StackName    string
	StackRemoved bool
	Detail       template.HTML // escaped, with long tokens shortened
	DetailRaw    string        // the untruncated detail, for the cell's title
}

// auditPage is the admin Audit log tab.
type auditPage struct {
	Entries []auditRow // newest first
	Host    string     // this host, for the panel header
	Before  int64      // this page starts below this id (0 = newest)
	Older   int64      // before of the next page, 0 if there is none
}

// adminAudit shows the audit log, newest first, a page at a time (admin
// only). ?before=<id> shows the entries older than that id.
func (s *Server) adminAudit(w http.ResponseWriter, r *http.Request) {
	var page auditPage
	if v := r.URL.Query().Get("before"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			s.renderError(w, r, http.StatusBadRequest, "Invalid page.")
			return
		}
		page.Before = id
	}
	// One more than shown tells whether there is an older page.
	entries, err := s.Store.ListAuditBefore(r.Context(), page.Before, auditPageSize+1)
	if err != nil {
		s.internalError(w, r, "listing audit log", err)
		return
	}
	if len(entries) > auditPageSize {
		entries = entries[:auditPageSize]
		page.Older = entries[len(entries)-1].ID
	}
	page.Host = s.Hostname
	page.Entries = make([]auditRow, 0, len(entries))
	for _, e := range entries {
		page.Entries = append(page.Entries, newAuditRow(e))
	}
	s.render(w, r, http.StatusOK, "admin_audit.html", pageData{Title: "Audit log", Data: page})
}

// newAuditRow builds the display row of an audit entry.
func newAuditRow(e store.AuditEntry) auditRow {
	row := auditRow{
		At: e.At, Action: e.Action, StackName: e.StackName, StackRemoved: e.StackRemoved,
		Tone: auditTone(e.Action, e.Detail), Detail: auditDetail(e.Detail), DetailRaw: e.Detail,
	}
	switch {
	case e.Username != "":
		row.User = e.Username
		row.Initial = strings.ToUpper(string([]rune(e.Username)[0]))
	case e.UserID != 0: // known user id, name gone (deleted user)
		row.User = "#" + strconv.FormatInt(e.UserID, 10)
		row.Initial = "#"
	default:
		row.User, row.Initial, row.System = "system", "S", true
	}
	return row
}

// auditTone returns the pill tone of an audit action: job.create blue,
// job.finish green/red/amber by the resulting state, job.cancel amber,
// everything else neutral gray.
func auditTone(action, detail string) string {
	switch action {
	case "job.create":
		return "info"
	case "job.finish":
		switch {
		case strings.HasSuffix(detail, ": "+string(jobs.StateSucceeded)):
			return "ok"
		case strings.HasSuffix(detail, ": "+string(jobs.StateFailed)):
			return "err"
		case strings.HasSuffix(detail, ": "+string(jobs.StateCancelled)):
			return "warn"
		}
	case "job.cancel":
		return "warn"
	}
	return "muted"
}

// ulidInText matches a job id (ULID, see jobs.jobIDPattern) inside an audit
// detail sentence.
var ulidInText = regexp.MustCompile(`\b[0-9A-HJKMNP-TV-Z]{26}\b`)

// sha256InText matches a sha256 digest with its optional "sha256" prefix, as
// in the compose-apply detail ("sha256 <64 hex>").
var sha256InText = regexp.MustCompile(`sha256:? ?[0-9a-f]{64}`)

// longToken matches any other unbreakable token of 33+ characters (long file
// names, host names, bare hex ids, ...).
var longToken = regexp.MustCompile(`\S{33,}`)

// auditDetail renders an audit detail as HTML: everything escaped, job ids
// (ULIDs) abbreviated to their first 8 characters with the full id in the
// title, sha256 digests shortened to "sha256:<first 8>…", and any other token
// longer than 32 characters cut to a 24-character prefix plus an ellipsis.
// The full untruncated detail goes to the cell's title attribute (DetailRaw).
func auditDetail(detail string) template.HTML {
	var b strings.Builder
	last := 0
	for _, m := range ulidInText.FindAllStringIndex(detail, -1) {
		b.WriteString(template.HTMLEscapeString(shortenTokens(detail[last:m[0]])))
		id := detail[m[0]:m[1]]
		b.WriteString(`<code class="job-id" title="`)
		b.WriteString(template.HTMLEscapeString(id))
		b.WriteString(`">`)
		b.WriteString(template.HTMLEscapeString(id[:8]))
		b.WriteString("…</code>")
		last = m[1]
	}
	b.WriteString(template.HTMLEscapeString(shortenTokens(detail[last:])))
	return template.HTML(b.String()) //nolint:gosec // G203: every piece is escaped above; only fixed tags are added
}

// shortenTokens shortens the long unbreakable tokens of a detail text segment
// (no HTML in it): sha256 digests and any other token of 33+ characters.
func shortenTokens(s string) string {
	s = sha256InText.ReplaceAllStringFunc(s, func(m string) string {
		hex := m[len(m)-64:] // the digest is the last 64 characters of the match
		return "sha256:" + hex[:8] + "…"
	})
	return longToken.ReplaceAllStringFunc(s, func(tok string) string {
		r := []rune(tok)
		return string(r[:24]) + "…"
	})
}
