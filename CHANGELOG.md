# Changelog

All notable changes to StackBelay. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), versions follow
[Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.2.0] - 2026-12-29

### Breaking

- **Changes without a rollback point are gated** (#77): updating or
  applying compose changes now fails when the stack's rollback-method
  chain (issue #76) has no available entry. **Action required:** stacks
  that should change without a rollback point need `none` checked in
  their rollback-method list (Settings tab) and
  `STACKBELAY_ALLOW_NO_BACKUP=true` in the manager's environment.
  Stacks whose update schedules ran without backup under 0.1 do **not**
  keep that opt-in: they get the default list `restic,reflink,tar` (a tar
  snapshot, reflink on supporting filesystems — safer, but it costs space
  and downtime). To continue without a rollback point, set the env var
  and check `none` yourself.

- **Image path renamed with the GitHub org move** (5dace7d): new images
  are published to `ghcr.io/bit-engineering/stackbelay` instead of
  `ghcr.io/mb512/stackbelay`; the old path receives no new images. The Go
  module moved to `github.com/bit-engineering/stackbelay` as well.
  **Action required:** update the `image:` lines in your compose files to
  the new path (see `deploy/compose.example.yml`).

### Changed

- **Rollback by state delta** (#70): a change job (update, compose apply)
  captures the stack's problem set (per service and kind: not running /
  exited / restarting / unhealthy) at job start and again after the change
  settled, and rolls back iff a problem appears that was **not there
  before** — over the whole stack, not only the changed services. A stack
  that was degraded before and is degraded the same way after is accepted
  with a note in the job log: updating or editing a degraded stack stays
  possible. `starting` (healthcheck start period) is a wait, not a
  problem; a settle timeout on a service that was fine before counts as a
  new problem.

- **Conventions adopted** (#75): process docs, shared skills and the sync
  tool copied from bit-engineering/conventions (v0.1.0, since updated to
  v0.1.1); `AGENTS.md` manifest added; workflow migrated to dev-main
  (`main` + `dev` branches, CI on dev pushes).

- **Restores start the image versions from backup time by default**: the
  restore page now preselects the pinned versions for every restore, not
  only for snapshots of another host. Starting with the tags from
  `compose.yml` is still available. If a recorded image can no longer be
  pulled, the stack stays stopped after the restore.

- **Admin tables redesigned** (#67, #68, #69): the cleanup preview's
  unused-images table and the admin audit log become panels with status
  pills, relative times (absolute timestamp as secondary text) and a fixed
  column layout, so long detail content no longer squeezes the other
  columns.

### Fixed

- **Stacks added or removed while the manager runs** (#53) are picked up
  within a minute instead of at the next restart: a removed stack is
  hidden like other vanished stacks and no longer listed as needing
  attention.

- **Repository locks of maintenance** (#46): backups, restores and
  updates no longer fail at once while the repository owner's `prune`,
  `forget` or `check` (e.g. BelayPoint) holds an exclusive lock. restic
  waits up to `STACKBELAY_LOCK_WAIT` (default 30 min, `0` = as before) and
  says so in the job log. A backup or update that still finds the
  repository locked ends before stopping the stack, with a clear error.

- **Login rate limit no longer locks out legitimate users** (#63): the
  limiter is now keyed on username + client IP instead of username alone,
  so an attacker spamming failed logins only locks out their own IP. Without
  trusted PROXY protocol (#62) all clients share the reverse proxy's IP —
  set `STACKBELAY_PROXY_TRUSTED_IPS` when running behind a proxy.

- **Stopped orphan containers no longer mark a stack degraded** (397429f):
  a stopped container of a service that is not in the compose file (left
  behind by a compose change or an inactive profile) no longer counts as
  not running; only configured services must run. A running container of
  another service still counts, an unhealthy or restarting one is still a
  problem.

- **Overview page widened** (422e2b4): the page uses up to 80rem so the
  stack list's last column (update badge, standby note) stays visible;
  narrow screens keep the horizontal scroll.

### Added

- **SFTP and local repositories** (#58): workers inherit the manager's own
  mounts at the same path and with the same read-only flag, so SSH keys,
  `known_hosts` and local repository directories are mounted into the
  manager once and reach every worker. Not inherited: anonymous volumes,
  the data directory, the mount of `STACKBELAY_SECRET_KEY_FILE` (workers
  never receive the key), and mounts colliding with the standard worker
  mounts (skipped, logged as a warning). SFTP uses strict host-key
  verification (admin-provided `known_hosts`, key-based auth only); the
  image now ships `openssh-client` explicitly. A local repository path
  must lie inside a mounted directory — the repository form refuses paths
  elsewhere (a local repository in a worker container's own filesystem
  would be lost with it).

- **Ephemeral rollback methods for change jobs** (#76): updates and
  compose applies no longer depend on the restic repository alone. Every
  stack has a rollback-method list (default `restic,reflink,tar`) — the
  checked methods in the fixed canonical order `restic → reflink → tar →
  none`. At job start the worker walks the entries available by
  configuration and runtime; the first tried entry wins: `restic`
  (repository assigned and reachable; grayed and pre-armed while no
  repository is assigned, then automatically active), `reflink` (a
  copy-on-write FICLONE copy inside the stack directory, issue #78;
  grayed on filesystems without reflink support), `tar` (a tar.zst
  snapshot inside the stack directory, deleted after success or a
  completed rollback), or `none` (continue without — only checkable
  behind `STACKBELAY_ALLOW_NO_BACKUP`). A repository unreachable at job
  start no longer fails the change by itself: the next entry wins, with
  exactly one warning in the job log; the first tried entry winning stays
  quiet, and entries unavailable by configuration (grayed) are skipped
  with an info reason. After a failed change without rollback, a
  cancellation or a timeout the ephemeral snapshot is retained as the
  manual recovery point and refuses further changes until it is recovered
  or removed.

- **Reflink rollback copies** (#78): the `reflink` list entry takes a
  copy-on-write (FICLONE) snapshot inside the stack directory — seconds
  instead of minutes and almost no extra disk space (shared extents), the
  cheap full-data rollback point for large stacks. Only on btrfs, XFS and
  OCFS2: the entry is grayed with the reason on other filesystems (ext4)
  and re-checked at job start with a probe. A nested mount (filesystem
  boundary) during the copy fails the entry and the list continues with
  the next one, loud. In the default list since before the first 0.2
  release, so it is pre-armed everywhere and activates automatically on
  supporting filesystems.

- **Workers join the manager's networks** (#72): worker containers
  automatically join all networks of the manager container, so repository
  URLs can use the service names of the same compose project (e.g.
  `rest:http://restserver:8000/...` when the rest server runs as a compose
  service). A manager running as a host binary (development) leaves workers
  on the default bridge.

- **Compose editor: the stack's `.env`** (#71): the Compose tab now edits
  the main compose file and the `.env` next to it, one tab per file, and
  applies all changed files in one job (one backup, one start, one
  rollback). A `.env` that does not exist yet is created on apply (mode
  0600); leaving its editor empty changes nothing. Validation runs
  `docker compose config` against the new pair (the new `.env` as
  `--env-file`), so `${VAR}` interpolation is checked against what will be
  applied. Conflicts are reported per file, and a failed write restores
  the files already written.

- **Overview** (#52): the start page is now called Overview and shows
  what needs attention at the top (failed or stale backups, no repository
  or schedule, degraded or stopped stacks, incomplete restores, available
  updates), only for the stacks the user may view, each item linked to
  where it is fixed. "Check now" checks every running stack the user may
  update for new images. A backup counts as stale after
  `STACKBELAY_BACKUP_MAX_AGE` (default 48h).

- **Stack intent** (#51): on a stack's Settings tab admins record that a
  stack needs no backup, runs only on demand, or is in standby (e.g.
  restored from another host and waiting for the switch). The overview
  then leaves out what is intended and lists standby stacks separately.
  The stack list shows the intent.

- **Notifications of failed jobs** through ntfy (#47, #56): a message for
  every failed job, saying whether it was rolled back, and an urgent one
  when it left services down that ran before it. Jobs that fail together
  are sent as one message. Configured with `STACKBELAY_NTFY_URL` (the
  topic's URL) and `STACKBELAY_NTFY_TOKEN`; `manager notify-test` sends a
  test message.

- **Heartbeat** (#57): with `STACKBELAY_HEARTBEAT_URL` the manager
  requests that URL once a minute while it works, so a dead man's switch
  such as Healthchecks.io reports a manager that is down.

- **Container logs of jobs** (#61, #64, #65, #66): every job captures its
  containers' logs while it runs, and the job page renders them like the
  live log view — with container filter checkboxes, a text filter and a
  download link for the raw, complete log.

- **PROXY protocol v1/v2/v2-ssl** (#62): with `STACKBELAY_PROXY_TRUSTED_IPS`
  set to the reverse proxy's addresses (comma-separated IPs/CIDRs), the
  manager trusts PROXY protocol headers from those peers and sees the real
  client IPs; empty (default) ignores PROXY headers. Needed behind
  Traefik/HAProxy/nginx with PROXY protocol enabled, and so the login rate
  limit (#63) can tell clients apart.

## [0.1.0] - 2026-11-24

First release. StackBelay backs up Docker Compose stacks to
[restic](https://restic.net) repositories, restores them and updates them
with a backup and automatic rollback. See the README for the setup.

### Added

- **Backups per stack**: `metadata.txt` (image digests, service states),
  a snapshot while the stack runs, `compose stop`, the final snapshot,
  `compose start`. The stack is started again in every case. Only one
  stack is stopped at a time (downtime slots); backups of several stacks
  run side by side.
- **Repositories** managed by admins in one place and shared by stacks
  (#39): a change applies to every stack that uses it; "Initialize
  repository" for a new location, e.g. per year. The form has a type
  (REST server, S3, other) with its own fields, shows values that are not
  secret and masks stored secrets (#45).
- **Restores** in place after a safety snapshot; an interrupted restore
  continues where it stopped. Optionally with the image versions from
  backup time (pinned by digest), and optionally with the tag for a
  service whose version the registry no longer has (#12).
- **Moving stacks between hosts** through their repository (Import
  stack); the setup of a stack whose directory is gone can be forgotten
  so its name can be imported cleanly (#38).
- **Updates** with backup and automatic rollback, an update check without
  pulling, and no changes at all when no image is new. Image references
  are compared the way Docker does (#40).
- **Schedules** (cron) for backups, updates and host cleanups, a job queue
  with one job per stack at a time, manual runs.
- **Job progress**: phases, restic transfer, image pulls, the steps of
  `compose up` (#28), restic's own messages in the job log.
- **Stack list, status page, live container logs** (per stack and
  global), up/start/restart/stop/down, compose editor, opt-in container
  shell for admins, host cleanup with preview.
- **Users** with per-stack rights (backup, restore, update, operate,
  logs), audit log, admin pages for jobs, repositories and the host.
- Workers in separate containers, so StackBelay backs up, restores and
  updates its own stack.
- Only creating and reading restic operations: works with an append-only
  rest-server. Retention is left to the repository owner, e.g. with
  [BelayPoint](https://github.com/bit-engineering/belaypoint).

[Unreleased]: https://github.com/bit-engineering/stackbelay/compare/v0.2.0...HEAD
[0.2.0]: https://github.com/bit-engineering/stackbelay/releases/tag/v0.2.0
[0.1.0]: https://github.com/bit-engineering/stackbelay/releases/tag/v0.1.0
