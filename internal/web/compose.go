package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bit-engineering/stackbelay/internal/auth"
	"github.com/bit-engineering/stackbelay/internal/docker"
	"github.com/bit-engineering/stackbelay/internal/jobs"
	"github.com/bit-engineering/stackbelay/internal/rollback"
	"github.com/bit-engineering/stackbelay/internal/stacks"
	"github.com/bit-engineering/stackbelay/internal/store"
)

// ComposeValidator checks an edited set of stack files without changing
// the stack (*docker.CLI: "docker compose config --quiet" on temporary
// copies).
type ComposeValidator interface {
	ValidateCompose(ctx context.Context, dir, name string, content, env []byte) error
}

// composeValidateTimeout bounds the validation of edited stack files.
const composeValidateTimeout = 30 * time.Second

// Form field keys of the two editable files (issue #71): the main compose
// file and the stack's .env. The fields are content_<key>, base_<key>.
const (
	fieldCompose = "compose"
	fieldEnv     = "env"
)

// composeFile is one editable file of the compose tab.
type composeFile struct {
	Key        string // form field suffix: fieldCompose or fieldEnv
	Name       string // base name shown on the tab
	Content    string // the editor's text
	BaseSHA256 string // SHA-256 of the file the editor started from; "" for a .env that did not exist
	Exists     bool   // whether the file exists on disk
	Changed    bool   // the text differs from the file on disk (dirty dot, re-render after an error)
	Problem    string // a conflict or validation error of this file
	// Unavailable says why the file cannot be edited here; its editor is
	// then not shown and the file counts as unchanged.
	Unavailable string
}

// composeTab is the data of the admin-only "Compose" tab.
type composeTab struct {
	stackHeader
	CSRF string
	// Compose and Env are the editable files: the main compose file and
	// the stack's .env.
	Compose composeFile
	Env     composeFile
	Active  string // the Key of the tab shown after a re-render
	HasRepo bool
	// WithoutRollback says continue-without wins the stack's method
	// chain: changes run without a rollback point (standing warning,
	// issue #76/#77).
	WithoutRollback bool
	// RollbackChain is the stack's method chain as available by
	// configuration, joined for the audit log; the worker re-resolves
	// it at job start.
	RollbackChain string
	// NeedsRepo says the method chain needs the stack's repository.
	NeedsRepo bool
	// NoBackupMessage is the gate message when the method chain has no
	// entry available by configuration (issues #76/#77); empty otherwise.
	NoBackupMessage string
	// Unavailable says why the files cannot be edited here; the editor is
	// then not shown.
	Unavailable string
	// JobsUnavailable says why nothing can be applied right now.
	JobsUnavailable string
	// Problem is a validation error that belongs to no single file.
	Problem string
}

// Files returns the editable files in tab order (compose, then .env) for
// the template, which ranges over them.
func (p composeTab) Files() []composeFile { return []composeFile{p.Compose, p.Env} }

// loadComposeTab reads the stack's editable files for the editor. The
// files come from discovery (stacks.Lookup) and the stack directory,
// never from the request.
func (s *Server) loadComposeTab(r *http.Request, st store.Stack) (composeTab, stacks.Stack, error) {
	a := authFrom(r.Context())
	page := composeTab{
		stackHeader:     s.newStackHeader(a.User, store.Permission{}, st, tabCompose), // admin-only tab
		CSRF:            a.Session.CSRFToken,
		JobsUnavailable: s.jobsUnavailable(),
		Active:          fieldCompose,
	}
	_, err := s.Store.RepositoryInfoForStack(r.Context(), st.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return page, stacks.Stack{}, err
	}
	page.HasRepo = err == nil
	sel := rollback.Select(rollback.FromStrings(st.Methods()), page.HasRepo, s.AllowNoBackup, s.reflinkOK(st))
	page.WithoutRollback = sel.WonWithoutSnapshot
	page.RollbackChain = strings.Join(rollback.ToStrings(sel.Chain), ",")
	page.NeedsRepo = sel.NeedsRepo()
	if len(sel.Chain) == 0 {
		page.NoBackupMessage = gateMessage(sel)
	}

	found, err := stacks.Lookup(s.StacksRoot, st.Name)
	if s.StacksRoot == "" || err != nil {
		page.Unavailable = "The stack directory is missing."
		return page, stacks.Stack{}, nil
	}
	compose, err := loadEditableFile(found.ComposeFile, fieldCompose, false)
	if err != nil {
		return page, found, err
	}
	env, err := loadEditableFile(filepath.Join(found.Dir, ".env"), fieldEnv, true)
	if err != nil {
		return page, found, err
	}
	page.Compose, page.Env = compose, env
	return page, found, nil
}

// loadEditableFile reads one editable file of the compose tab. mayMiss
// allows a missing file (the .env): it gets an empty editor, and applying
// typed content creates it. A file that is not a regular UTF-8 text file
// of at most jobs.MaxComposeBytes gets Unavailable instead.
func loadEditableFile(path, key string, mayMiss bool) (composeFile, error) {
	f := composeFile{Key: key, Name: filepath.Base(path)}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		if mayMiss {
			return f, nil
		}
		return f, err
	}
	if err != nil {
		return f, err
	}
	f.Exists = true
	if !info.Mode().IsRegular() {
		f.Unavailable = f.Name + " is not a regular file and cannot be edited here."
		return f, nil
	}
	current, err := readEditorFile(path)
	switch {
	case errors.Is(err, errComposeTooLarge):
		f.Unavailable = fmt.Sprintf("%s is larger than %d KiB and cannot be edited here.", f.Name, jobs.MaxComposeBytes>>10)
	case err != nil:
		return f, err
	case !utf8.Valid(current) || bytes.IndexByte(current, 0) >= 0:
		f.Unavailable = f.Name + " is not a text file in UTF-8 and cannot be edited here."
	default:
		f.Content = string(current)
		f.BaseSHA256 = jobs.SHA256Hex(current)
	}
	return f, nil
}

var errComposeTooLarge = errors.New("file too large")

// readEditorFile reads at most jobs.MaxComposeBytes of an editable file.
func readEditorFile(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // G304: files from stack discovery, never from the request
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, jobs.MaxComposeBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > jobs.MaxComposeBytes {
		return nil, errComposeTooLarge
	}
	return b, nil
}

// stackCompose shows the compose editor (admin only).
func (s *Server) stackCompose(w http.ResponseWriter, r *http.Request) {
	st, _, ok := s.loadStack(w, r, auth.ActionView) // the route requires an admin
	if !ok {
		return
	}
	page, _, err := s.loadComposeTab(r, st)
	if err != nil {
		s.internalError(w, r, "reading compose file", err)
		return
	}
	s.renderCompose(w, r, http.StatusOK, page)
}

func (s *Server) renderCompose(w http.ResponseWriter, r *http.Request, status int, page composeTab) {
	s.render(w, r, status, "stack_compose.html", pageData{Title: page.Stack.Name + " compose files", Data: page, Wide: true})
}

// submissionResult is what mergeSubmission decides for one file.
type submissionResult struct {
	file    composeFile // the merged file: text, base, changed and problem
	problem int         // 0 none, 1 invalid content, 2 conflict (outranks 1)
}

// mergeSubmission merges one file's submitted text and base checksum into
// its current state. The submitted text and base stay in the file, so a
// re-render keeps what was typed and a conflict stays a conflict until
// reload. Changed is recomputed against the current content; a conflict
// (the file was created, removed or changed after the editor opened it)
// outranks an invalid content problem. Pure: no form, no I/O.
func mergeSubmission(f composeFile, submitted, base string) submissionResult {
	curContent, curBase := f.Content, f.BaseSHA256
	f.Content, f.BaseSHA256 = submitted, base
	f.Changed = submitted != curContent
	if curBase == "" && submitted == "" {
		// A missing .env left empty is unchanged: the placeholder
		// invites typing, not creating an empty file.
		f.Changed = false
	}
	res := submissionResult{file: f}
	conflict := func(what string) {
		res.file.Problem = what + " after you opened it. Your text is kept below; " +
			"copy what you need and reload the page to edit the current version."
		res.problem = 2
	}
	switch {
	case base == curBase:
		// the file is as the editor saw it
	case base == "":
		conflict(f.Name + " was created")
	case curBase == "":
		conflict(f.Name + " was removed")
	default:
		conflict(f.Name + " was changed")
	}
	if res.file.Problem != "" || !res.file.Changed {
		return res
	}
	switch {
	case strings.TrimSpace(submitted) == "":
		res.file.Problem = f.Name + " must not be empty."
	case len(submitted) > jobs.MaxComposeBytes:
		res.file.Problem = fmt.Sprintf("%s must not be larger than %d KiB.", f.Name, jobs.MaxComposeBytes>>10)
	case !utf8.ValidString(submitted) || strings.ContainsRune(submitted, 0):
		res.file.Problem = f.Name + " must be UTF-8 text."
	}
	if res.file.Problem != "" {
		res.problem = 1
	}
	return res
}

// applyCompose validates the edited files and queues a compose-apply job
// (admin only). The editors' texts are kept on every error, so nothing
// typed is lost.
func (s *Server) applyCompose(w http.ResponseWriter, r *http.Request) {
	st, _, ok := s.loadStack(w, r, auth.ActionView) // the route requires an admin
	if !ok {
		return
	}
	page, found, err := s.loadComposeTab(r, st)
	if err != nil {
		s.internalError(w, r, "reading compose file", err)
		return
	}
	if page.Unavailable != "" {
		s.renderCompose(w, r, http.StatusConflict, page)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "Invalid form.")
		return
	}
	if active := r.PostFormValue("active_tab"); active == fieldCompose || active == fieldEnv {
		page.Active = active
	}

	// Each file's submission is merged into its current state by
	// mergeSubmission; the submitted text and base checksum stay in the
	// file, so a re-render keeps what was typed and a conflict stays a
	// conflict until reload. A file without an editor (Unavailable, no
	// fields sent) is unchanged. problem ranks the answer: a conflict
	// (409) outranks an invalid file (422), which outranks no problem (0).
	problem := 0
	anyChanged := false
	for _, f := range []*composeFile{&page.Compose, &page.Env} {
		values, sent := r.PostForm["content_"+f.Key]
		if f.Unavailable != "" || !sent || len(values) == 0 {
			continue
		}
		// Browsers send textarea line breaks as CRLF.
		submitted := strings.ReplaceAll(values[0], "\r\n", "\n")
		res := mergeSubmission(*f, submitted, r.PostFormValue("base_"+f.Key))
		*f = res.file
		if res.problem > problem {
			problem = res.problem
		}
		if res.file.Changed && res.problem < 2 {
			anyChanged = true
		}
	}
	status := 0
	switch problem {
	case 2:
		status = http.StatusConflict
	case 1:
		status = http.StatusUnprocessableEntity
	}
	if status == 0 && !anyChanged {
		page.Problem = "There are no changes."
		status = http.StatusOK
	}
	if status != 0 {
		s.renderCompose(w, r, status, page)
		return
	}
	if s.Compose == nil {
		page.Problem = "Compose files cannot be validated in this installation."
		s.renderCompose(w, r, http.StatusServiceUnavailable, page)
		return
	}
	// Validate the new pair: a changed file goes in as its new content, an
	// unchanged one is read from the stack directory as it is. The .env
	// goes as --env-file, so variable interpolation is checked against
	// what will be applied, not against the old file on disk.
	var vContent, vEnv []byte
	if page.Compose.Changed {
		vContent = []byte(page.Compose.Content)
	}
	if page.Env.Changed {
		vEnv = []byte(page.Env.Content)
	}
	vctx, cancel := context.WithTimeout(r.Context(), composeValidateTimeout)
	err = s.Compose.ValidateCompose(vctx, found.Dir, page.Compose.Name, vContent, vEnv)
	cancel()
	if err != nil {
		msg := err.Error()
		if errors.Is(err, docker.ErrInvalidCompose) {
			msg = strings.TrimPrefix(msg, docker.ErrInvalidCompose.Error()+": ")
		}
		page.Problem = "docker compose rejected the files: " + msg
		s.renderCompose(w, r, http.StatusUnprocessableEntity, page)
		return
	}

	if page.NoBackupMessage != "" {
		page.Problem = page.NoBackupMessage
		s.renderCompose(w, r, http.StatusBadRequest, page)
		return
	}

	// One job for all changed files: it checks every base checksum, writes
	// every file, and starts the stack once (backup and rollback cover the
	// whole stack directory, .env included).
	job := store.Job{Type: jobs.TypeComposeApply}
	var details []string
	if page.Compose.Changed {
		f := page.Compose
		sum := jobs.SHA256Hex([]byte(f.Content))
		job.ComposeContent = []byte(f.Content)
		job.Options.ComposeFile = f.Name
		job.Options.ComposeBaseSHA256 = f.BaseSHA256
		job.Options.ComposeSHA256 = sum
		details = append(details, fmt.Sprintf("%s: sha256 %s, %d bytes", f.Name, sum, len(f.Content)))
	}
	if page.Env.Changed {
		f := page.Env
		sum := jobs.SHA256Hex([]byte(f.Content))
		job.EnvContent = []byte(f.Content)
		job.Options.EnvBaseSHA256 = f.BaseSHA256
		job.Options.EnvSHA256 = sum
		details = append(details, fmt.Sprintf(".env: sha256 %s, %d bytes", sum, len(f.Content)))
	}
	s.submitJob(w, r, st, job, fmt.Sprintf("compose-apply of %s, rollback chain: %s",
		strings.Join(details, ", "), page.RollbackChain), page.NeedsRepo)
}
