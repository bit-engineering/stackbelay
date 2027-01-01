# AGENTS.md — stackbelay

<!-- conventions-sync: 435db4d16f60b6a05881d52a632ab28c6ad089a7 -->
<!-- conventions-version: v0.1.4 -->

Binding: read [docs/CODING-STYLE.md](docs/CODING-STYLE.md) before writing or reviewing code or docs, before committing, before pushing, and before filing or closing issues. Not sure which doc you need? [docs/README.md](docs/README.md) is the router.

## External posting rule (standing)

Before posting, commenting, filing issues/PRs, or changing anything in any project or service outside the repository currently being worked in, always: 1. Ask first. 2. Display the FULL text to be posted or changed. 3. Wait for explicit confirmation. Reading, searching, and drafting need no confirmation.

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

## Template sync — [template] pointers (3-way merge suggested into the target, never applied)

- [template] docs/AGENTS.template.md → AGENTS.md

## Project files — [project] pointers (never touched by the sync script)

- [project] CLAUDE.md — build commands, test gates, repo layout (existing agent doc)
- [project] README.md — project overview
- [project] CHANGELOG.md — release history
- [project] docs/architecture.md — components and data flow
- [project] docs/development.md — developer setup
- [project] docs/security.md — threat model
- [project] docs/configuration.md — configuration reference

Project-specific content (build commands, layout, architecture) lives in the
[project] files above — prefer these. Local modifications of synced files are
allowed when they stay diff-friendly (additive; no rewrites of upstream lines);
the sync script flags patches that no longer apply cleanly for hand-merging.
StackBelay's user documentation (overview, backups, restore, …) also lives in
`docs/`, next to the synced conventions docs; `docs/README.md` routes the
conventions docs.
