---
name: docs-screenshots
description: Regenerate the documentation screenshots in docs/images/ from a seeded demo instance. Load when docs images look stale, after UI changes, or when asked to update, retake or refresh screenshots.
---

# Docs screenshots

Regenerate the 14 documentation screenshots (`docs/images/*.png`) from a real,
seeded demo instance. This is a local, on-demand procedure — there is no CI
workflow for it.

## Procedure

1. **Start and seed the demo instance** (a few minutes):

   ```bash
   scripts/demo-up.sh
   ```

   Builds the manager/worker image, starts one compose project (manager +
   restserver + ntfy on a shared network) and seeds real demo data through the
   web UI: stacks, repositories with service-name URLs
   (`rest:http://restserver:8000/...`), backups, schedules, users, a failed job
   with its ntfy notification, an orphan container, a dangling image and an
   available update. Prints the WORK dir and writes `$WORK/shots.json`.
   Run it as a managed background process (`tools.process.start`), not with
   `nohup ... &` — unmanaged children get killed on session interrupts.

2. **Take the screenshots**:

   ```bash
   scripts/shots/run-shots.sh            # newest demo WORK dir
   scripts/shots/run-shots.sh <WORK>     # or pass the WORK dir explicitly
   ONLY=overview,logs scripts/shots/run-shots.sh   # retake single shots
   ```

   Runs the official playwright container on the demo network; shots land in
   `$WORK/shots/`. The first run installs the playwright npm package into a
   cached docker volume (the image bundles only the browsers).

3. **Review every shot visually** (`read_file` on the PNGs) before replacing
   anything in `docs/images/` — check framing, demo data and that no warning
   in the run log points at a broken shot.

4. **Copy the changed shots** into `docs/images/` and commit them with the
   issue reference. `compose-editor-env.png` is an extra variant of the
   multi-file compose editor (#71); keep it only if a doc references it.

5. **Tear down**:

   ```bash
   scripts/demo-down.sh <WORK>
   ```

## Gotchas

- The demo scripts remove containers only by compose `working_dir` label under
  their own `$WORK` — never remove containers by project name (other projects
  on the host may share names like `website`). Never touch another session's
  containers (e.g. `jumar-e2e-*`).
- Repository URLs intentionally use compose service names
  (`rest:http://restserver:8000/...`) so screenshots do not show IPs; this
  relies on workers joining the manager's network (#72).
- The ntfy web app crashes in the container without a valid Intl locale;
  `shoot.cjs` sets `locale`/`timezoneId` on the phone context — do not remove
  that when editing the shooter.
- Demo credentials: admin / `demo-admin-password`; manager on
  `http://127.0.0.1:18090` while the demo runs.
