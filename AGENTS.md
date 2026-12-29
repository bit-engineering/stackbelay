# AGENTS.md — stackbelay

<!-- conventions-sync: a7439691c9c744175a61bc10f6650bdb39d39322 -->
<!-- conventions-version: v0.1.1 -->

Binding: read [docs/CODING-STYLE.md](docs/CODING-STYLE.md) before writing or reviewing code, before committing, before pushing, and before filing or closing issues. Not sure which doc you need? [docs/README.md](docs/README.md) is the router.

workflow: dev-main

## Synced from conventions — [sync] pointers (diffed by scripts/conventions-sync.sh, patch suggested)

- [sync] docs/CODING-STYLE.md
- [sync] docs/TESTING.md
- [sync] docs/RELEASE.md
- [sync] docs/README.md
- [sync] docs/workflows/dev-main.md
- [sync] docs/lang/go.md
- [sync] docs/lang/javascript.md
- [sync] .vibe/skills/
- [sync] scripts/conventions-sync.sh

## Project files — [project] pointers (never touched by the sync script)

- [project] CLAUDE.md — build commands, test gates, repo layout (existing agent doc)
- [project] README.md — project overview
- [project] CHANGELOG.md — release history
- [project] docs/architecture.md — components and data flow
- [project] docs/development.md — developer setup
- [project] docs/security.md — threat model
- [project] docs/configuration.md — configuration reference

Project-specific content lives in the [project] files above — never inside
synced files, so upstream patches stay cleanly applicable. StackBelay's user
documentation (overview, backups, restore, …) also lives in `docs/`, next to
the synced conventions docs; `docs/README.md` routes the conventions docs.
