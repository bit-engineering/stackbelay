# Testing

> **Audience:** anyone running tests — humans and coding agents. The gate commands below are filled in for this repo from its CI config (`.github/workflows/ci.yml`); the template's placeholders are filled in during setup (the setup agent asks the maintainer or reads the repo's CI config).

**Run all gates before every push.**

## Gates

- Unit tests: `go test ./... -count=1` (CI runs `go test -race ./...`)
- Lint: `golangci-lint run ./...` — zero issues required (CI pins v2.15.0)
- Format check: `gofmt -l internal/ cmd/` — empty output required; `go vet ./...` clean
- Integration / e2e suites, if any: `go test -tags integration ./... -count=1` (CI runs `go test -race -tags integration ./internal/restic/`, needs restic installed) — never run suites concurrently if they share resources (ports, docker networks)

## This repo (stackbelay)

Go service (manager + worker) with a web UI. Gates before every push, the same commands as CI: `go vet ./...`, `go test -race ./...`, `go test -race -tags integration ./internal/restic/` (restic installed), `golangci-lint run ./...` — plus the release image keeps building (`docker build -f deploy/Dockerfile .`). The e2e scripts in `scripts/e2e-*.sh` run against docker and share docker networks, so never run them concurrently; they source their shared helpers from `scripts/lib/e2e.sh`. CI runs `scripts/e2e-local.sh`, `scripts/e2e-update.sh` and `scripts/e2e-migrate.sh` (worker-only, restic from the official release binary); the manager-based scripts (dispatch, self) run manually. The reflink walk/restore tests run on any filesystem (injected clone); the real FICLONE ioctl test skips without a supporting filesystem — CI covers it on a loopback btrfs image (the `reflink` job).
