# JavaScript style (browser, no build step)

> **Audience:** everyone writing or reviewing hand-written browser JS in a repo that points to this file via a `[sync]` pointer. Verified against stackbelay's `internal/web/static/` (2026-12-29) — adapt per repo.

**Plain script, no build step. Progressive enhancement only: without JavaScript everything must still work — the server checks everything.**

## Language level (verified: stackbelay's static/*.js)

- One IIFE per file: `(function () { "use strict"; … })();`
- ES5 style: `var` only (no `let`/`const` in hand-written files), `Array.prototype.slice.call(...)` for NodeLists — maximum browser compatibility.
- Tabs for indentation, double quotes for strings.
- A header comment block per file states the behavior and the invariants (what the server guarantees without JS).

## Conventions (verified)

- Behavior lives in `data-*` attributes (`data-confirm`, `data-confirm-when`, `data-enable-when`, `data-busy`, `data-file-tab`), not in per-page inline scripts.
- The server always re-validates; client-side checks are convenience only (e.g. the compose editor's dirty dot compares against `textarea.defaultValue`, the apply re-compares on the server).
- Vendored libraries ship as versioned minified files (`htmx-2.0.11.min.js`, `xterm-6.0.0.js`) — never edit them; upgrade by replacing the file.
