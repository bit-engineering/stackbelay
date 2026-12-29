# Admin tools

All of these are admin-only: a compose file or a shell in a container is
as powerful as root on the host.

## Compose editor

The stack's **Compose** tab edits its files: the main compose file (not
overrides) and the `.env` next to it, which `docker compose` reads for
variable interpolation (issue #71). One tab per file; **Validate and
apply** applies all changed files in one job:

1. validates the result with `docker compose config` before anything
   changes — a new `.env` is passed as `--env-file`, so `${VAR}`
   interpolation is checked against what will be applied, not against the
   old file on disk;
2. backs up the stack (with a repository), stops it, writes the files and
   starts the services again;
3. rolls back to the backup if they do not come up (the snapshot covers
   the whole stack directory, `.env` included).

A `.env` that does not exist yet can be created: type its content and
apply (the file is created with mode 0600); leaving its editor empty
changes nothing. If someone changed a file since you opened it, the apply
is refused and your text is kept. Without a repository the change needs
the confirmation "no backup and no rollback".

## Container shell

Off by default. With `STACKBELAY_ENABLE_SHELL=true` admins get a **Shell**
link per running container on the Status tab: a terminal in the browser
(`docker exec` with `/bin/bash` or `/bin/sh`). Start and end are written to
the audit log, keystrokes are not recorded.

## Host cleanup

![Host cleanup preview](images/host-cleanup.png)

Updates and compose changes leave stopped orphan containers and old
images behind. **Admin** -> **Host** shows what would be removed (**Show
what would be removed**) and removes it (**Clean up now**, or on a
schedule):

- stopped containers of services no longer in a compose file;
- unused untagged images, except those replaced by an update less than
  `STACKBELAY_CLEANUP_IMAGE_MIN_AGE` ago (a rollback may still need them).

Never volumes, never running containers, never `docker ... prune`.

## Configuration

| Variable | Meaning |
|---|---|
| `STACKBELAY_ENABLE_SHELL` | `true` enables the container shell, default `false` |
| `STACKBELAY_CLEANUP_IMAGE_MIN_AGE` | keep replaced images this long, whole hours, default `168h` |

Internals: [Architecture](architecture.md#compose-editor).
