# Go style

> **Audience:** everyone writing or reviewing Go code in a repo that points to this file via a `[sync]` pointer. Verified against stackbelay's `ci.yml` and `.golangci.yml` (2026-12-29) — adapt per repo in `docs/TESTING.md`.

**Format individual files only: `gofmt -w <file>` (plus `goimports` for imports). Formatting is enforced in CI via golangci-lint's formatters.**

## Gates (verified: stackbelay's ci.yml + .golangci.yml)

- `go vet ./...`
- `go test -race ./...`
- `go test -race -tags integration ./internal/restic/` — integration tests (restic installed in CI)
- `golangci-lint run` (v2, config `.golangci.yml`):
  - linters: standard (errcheck, govet, ineffassign, staticcheck, unused) + gosec, errorlint, bodyclose, noctx, misspell, unconvert, copyloopvar, revive
  - formatters: gofmt + goimports (local-prefixes = the repo's module path)
- The Docker image must keep building (`deploy/Dockerfile`).

## Conventions (verified: the enabled linters encode them)

- Wrap errors with `%w` (errorlint); compare with `errors.Is`/`errors.As`, never `==` on errors.
- HTTP requests and exec carry a context (noctx); HTTP response bodies are closed (bodyclose).
- Error strings lowercase without trailing punctuation (revive error-strings); sentinel errors named `ErrFoo` (error-naming); context as first argument (context-as-argument).
- Indent error flow: handle errors early, keep the happy path unindented (revive indent-error-flow).
- gosec G204 (subprocess with variable args) is excluded by design in stackbelay: docker/restic run with argument lists, never a shell; inputs are validated first (docs/security.md). gosec is excluded for `_test.go` (relaxed permissions/paths in tests).
- errcheck excludes `fmt.Fprint*` to stderr/stdout (nothing sensible to do on failure).
