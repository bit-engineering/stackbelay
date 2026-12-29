-- The new content of the files a compose-apply job applies (compose
-- editor, issue #71): the main compose file and the stack's .env. One row
-- per file, so more editable files can be added without a new table each.
-- Replaces job_compose (migration 0007), whose rows become "compose".
CREATE TABLE job_files (
  job_id  TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
  name    TEXT NOT NULL,              -- "compose" (main compose file) or "env" (.env)
  content BLOB NOT NULL,
  PRIMARY KEY (job_id, name)
) STRICT;

INSERT INTO job_files (job_id, name, content) SELECT job_id, 'compose', content FROM job_compose;

DROP TABLE job_compose;
