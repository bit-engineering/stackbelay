-- Per-stack rollback-method list (issue #76): the checked rollback
-- methods a change job (update, compose apply) tries for its ephemeral
-- rollback point, in the fixed canonical order restic -> reflink -> tar
-- -> none (issue #78). At job start the worker walks the entries
-- available by configuration and runtime; the first tried entry wins
-- (Pipeline.resolveMethod in internal/jobs).
--
-- Comma-separated method names: 'restic' (snapshot of the configured
-- repository; grayed while no repository is assigned, then automatically
-- active), 'reflink' (copy-on-write FICLONE copy inside the stack
-- directory, issue #78; grayed on filesystems without reflink support —
-- btrfs, XFS and OCFS2 only), 'tar' (tar.zst copy inside the stack
-- directory, engine in internal/snapshot), 'none' (continue without a
-- rollback point, DANGEROUS: only checkable behind
-- STACKBELAY_ALLOW_NO_BACKUP, issue #77, and hidden while it is unset).
--
-- The default 'restic,reflink,tar' gives every stack a rollback point
-- from the start: tar works without any setup, reflink and restic are
-- pre-armed and activate as soon as their precondition holds (a
-- supporting filesystem, an assigned repository). Keep in sync with
-- store.DefaultRollbackMethods and the ForgetStack reset in stacks.go.
ALTER TABLE stacks ADD COLUMN rollback_methods TEXT NOT NULL DEFAULT 'restic,reflink,tar';

-- The opt-in now lives in the rollback-method list; the column is
-- obsolete. Schedules that ran without backup under 0.1 get the default
-- list (a tar snapshot, restic once a repository is assigned) — admins
-- re-enable continue-without themselves behind STACKBELAY_ALLOW_NO_BACKUP
-- (see the CHANGELOG upgrade notes).
ALTER TABLE schedules DROP COLUMN no_backup;
