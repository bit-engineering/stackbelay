# Testing

> **Audience:** anyone running tests — humans and coding agents. The gate commands are **placeholders**: each repo fills them in during setup (the setup agent asks the maintainer or reads the repo's CI config).

**Run all gates before every push.**

## Gates (fill in per repo during setup)

- Unit tests: `<command>`
- Lint: `<command>` — zero warnings required
- Format check: `<command>`
- Integration / e2e suites, if any: `<command>` — never run suites concurrently if they share resources (ports, docker networks)

## This repo (conventions)

Docs and shell scripts only — no test suite. The sync script is tested end-to-end against a scratch project before every change to it (clean apply, conflict warning, advance, no-changes case, `[project]` files untouched). Changes are reviewed in chat and recorded in the decision log (issue #1).
