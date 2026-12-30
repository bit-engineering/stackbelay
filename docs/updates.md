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
4. If they do not come up: **automatic rollback**, a restore of the
   rollback point from step 2 with the previous image versions pinned.

## Rollback methods

Every stack has an ordered rollback-method list (default `restic,none`).
At job start the worker walks the chain and the first **available** entry
wins — availability is re-checked at job start, not only when the list
was edited:

- `restic` — available when the stack's repository is reachable. "No
  repository configured" and "repository unreachable" are the same case:
  the entry is skipped and the next one wins, loudly logged in the job.
- `tar` — always available: a tar.zst snapshot inside the stack directory
  (`.stackbelay-snapshot/`), deleted after a success or a completed
  rollback. After a failed change without rollback, a cancellation or a
  timeout it is **retained as the manual recovery point** — and refuses
  further changes until it is recovered or removed.
- `none` — continue without a rollback point. Only behind
  `STACKBELAY_ALLOW_NO_BACKUP` (issue #77); when it wins the chain, the
  explicit confirmation "no backup and no rollback" is required per job
  (or when a schedule is created). Reached after an earlier entry failed
  at runtime, it continues without that confirmation — loudly logged.

A change job whose chain has no available entry fails before anything
changes. If the new version fails and the chain ran `none`, the stack
stays as it is: starting the old images could be wrong after the new
version migrated its data.

Locally built images are not rebuilt.

## Schedules

Update schedules are set on the stack's Settings tab, next to the backup
schedules. When continue-without wins the stack's method chain, the
confirmation "no backup and no rollback" is given when the schedule is
created (and requires `STACKBELAY_ALLOW_NO_BACKUP`, issue #77).

## Private registries

The update check, updates and pinned restores need the registry
credentials: see [Configuration](configuration.md#private-registries).

Internals: [Architecture](architecture.md#update-pipeline).
