# Release

> **Audience:** maintainers performing a release, and agents executing one. Decisions 1, 4, 6, 7 (log: conventions issue #1).

**Never tag a release before the steps below are complete. `main` only ever moves to a commit that is tagged AND published** — with one narrow exception for docs-only misinformation fixes (last section).

## Steps (feature releases, from `dev`)

1. **Version bump** on `dev` *(if the repo has a version file or CHANGELOG — conventions' version lives in tags only)*. Scheme: see [CODING-STYLE.md](CODING-STYLE.md), "Versioning" — pre-1.0 `0.a.b` with `a` the breaking line; strict semver from 1.0.
2. **Full checks on `dev`:** green CI *if existing*; otherwise the repo's local gates per [TESTING.md](TESTING.md) (conventions: test script + `bash -n`).
3. **Documentation review right before tagging:** read every user-facing doc on `dev` and check every factual claim — config keys, defaults, limits, commands, ports, paths, version numbers — against the code **on the same branch**. Fix misinformation as docs-only commits BEFORE tagging: the tag (and therefore `main`) serves these docs to users.
4. **Tag the `dev` head** (`v*`) and push the tag. CI runs on the tag SHA *if existing*; the release workflow gates (green checks on the tag SHA) → publishes *if the repo publishes artifacts (conventions: nothing to publish)*.
5. **Only after publish is green: fast-forward `main` to the tagged commit** (`git merge --ff-only <tag>`) and push `main`. `main` triggers no workflows — it is a pure pointer to the released state; the identical SHA was already green on `dev` and gate-checked on the tag. If ff is impossible (`main` moved meanwhile): abort, merge `main` into `dev`, re-run the checks, re-tag. Never force-push.

## Bugfix releases

Branch from `main` (the released state), apply the fix, run steps 1–5 on the bugfix branch, then **merge `main` back into `dev`** to propagate the fix — merge, not squash, so the fix keeps identical SHAs on both branches; resolve conflicts in favor of `dev`. See [workflows/dev-main.md](workflows/dev-main.md).

## Exception: docs-only misinformation fixes on `main`

Documentation that misdescribes the RELEASED state is a bug fix, not a feature — anyone reading `main` must not see wrong information about what is released. A **docs-only** commit correcting misinformation about the released state may be committed directly on `main` without a release or tag: it changes no binary, so the tagged release still names exactly what is published. Scope is strict: docs/markdown only. Any code, config or workflow change on `main` still requires the full procedure above.
