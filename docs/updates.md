# Updates with rollback

![Update page](images/update.png)

An update pulls newer images and recreates the services, with a backup
right before and an automatic rollback if the new versions do not come
up. Needs the update right on the stack.

## Update check

**Check for updates** on the Status tab (or **Check now** on the overview
for every stack) asks the registries which digest each tag points to now.
Nothing is pulled. Each service is shown as *up to date*, *update
available*, *unknown*, *not checked* (built locally or pinned in the
compose file) or *pinned* (started by digest after a pinned restore).

## What an update does

1. Pull the images of the running services while the stack keeps running.
   If no image changed, the job ends here: nothing is stopped or backed
   up.
2. Take the rollback point of the stack's rollback-method chain (see
   below): with `restic`, a snapshot while running, then stop and the
   final snapshot; with `tar`, stop and a tar.zst snapshot inside the
   stack directory.
3. `docker compose up --force-recreate` with the new images, then wait
   until every service runs and is healthy (5 minutes).
4. **Rollback by state delta** (issue #70): the stack's problem set (per
   service and kind — not running / exited / restarting / unhealthy) is
   captured before the change and again after it settled. The change rolls
   back — a restore of the rollback point from step 2 with the previous
   image versions pinned — iff a problem appears that was **not there
   before**, over the whole stack, not only the changed services. A stack
   that was degraded before and is degraded the same way after is
   **accepted with a note** in the job log: updating or editing a degraded
   stack stays possible, and reverting a pre-existing problem (e.g. an
   expired certificate on a host mount) would be pointless. `starting`
   (healthcheck start period) is a wait, not a problem; a settle timeout
   on a service that was fine before counts as a new problem.

## Rollback methods

Every stack has a rollback-method list (default `restic,reflink,tar`): the
**checked** methods, in the fixed canonical order `restic → reflink → tar → none`
(the order is not editable — it is a fallback ladder from the best to the
last resort). At job start the worker walks the entries **available** by
configuration and runtime; the first **tried** entry wins:

- `restic` — available when the stack has a repository assigned and it is
  reachable. While no repository is assigned the entry is grayed
  (pre-armed): it activates automatically as soon as one is. "No
  repository configured" and "repository unreachable" are the same case:
  the entry is skipped and the next one wins.
- `reflink` — a copy-on-write (FICLONE) copy inside the stack directory
  (`.stackbelay-snapshot/reflink/`): seconds instead of minutes and almost
  no extra disk space (shared extents). Only on btrfs, XFS and OCFS2 —
  grayed elsewhere, and re-checked at job start with a probe. A nested
  mount (filesystem boundary) during the copy fails the entry and the
  list continues with the next one, loud. Deleted after a success or a
  completed rollback; retained as the manual recovery point after a
  failure, like tar.
- `tar` — always available: a tar.zst snapshot inside the stack directory
  (`.stackbelay-snapshot/`), deleted after a success or a completed
  rollback. After a failed change without rollback, a cancellation or a
  timeout it is **retained as the manual recovery point** — and refuses
  further changes until it is recovered or removed.
- `none` — continue without a rollback point. Only checkable behind
  `STACKBELAY_ALLOW_NO_BACKUP` (issue #77); while the env is unset the
  entry is hidden (or grayed when checked) and dropped from the chain.

Logging follows the tried position (issue #76): the first tried entry
winning is the standing configuration — recorded in the job log at info,
no alarm. A later tried entry winning means an earlier tried entry failed
at runtime (e.g. the repository unreachable) — exactly **one warning**
with the reasons. Entries unavailable by configuration (grayed) are not
tried and do not count: they are info-logged with their reason. When no
entry wins, the job fails before anything changes — error log and
notification, naming every reason including the grayed entries.

A change job whose chain has no available entry fails before anything
changes — check a method in the stack's settings. If the new version
fails and the chain ran `none`, the stack stays as it is: starting the
old images could be wrong after the new version migrated its data.

Upgrade from 0.1: every stack gets the default list `restic,reflink,tar` —
a tar snapshot from the start, reflink automatically on supporting
filesystems, restic automatically once a repository is assigned. Schedules
that ran without backup under 0.1 get that default too (safer, but the
tar snapshot costs space and downtime); admins who want to continue
without a rollback point set `STACKBELAY_ALLOW_NO_BACKUP` and check `none`
themselves.

The list is edited on the stack's Settings tab ("Rollback methods"):
checkboxes in the fixed order, each with its availability (grayed entries
show the reason). continue-without is confirmed once, when it is checked;
while `STACKBELAY_ALLOW_NO_BACKUP` is unset the row is hidden (or grayed
when already checked).

Locally built images are not rebuilt.

## Schedules

Update schedules are set on the stack's Settings tab, next to the backup
schedules. They use the stack's rollback-method list like a manual
update; when continue-without wins the chain the form warns standing.

## Private registries

The update check, updates and pinned restores need the registry
credentials: see [Configuration](configuration.md#private-registries).

Internals: [Architecture](architecture.md#update-pipeline).
