-- Runs unchanged on SQLite and Postgres.
CREATE TABLE IF NOT EXISTS tracks (
  id          TEXT PRIMARY KEY,
  title       TEXT NOT NULL,
  artist      TEXT NOT NULL,
  source_key  TEXT NOT NULL,
  status      TEXT NOT NULL CHECK (status IN ('processing','ready','failed')),
  error       TEXT NOT NULL DEFAULT '',
  version     TEXT NOT NULL DEFAULT '',
  duration_ms BIGINT NOT NULL DEFAULT 0,
  loudness    DOUBLE PRECISION NOT NULL DEFAULT 0,
  peaks       TEXT NOT NULL DEFAULT '[]',
  plays       BIGINT NOT NULL DEFAULT 0,
  created_at  BIGINT NOT NULL
);

-- One row per unfinished transcode; finished jobs are deleted.
CREATE TABLE IF NOT EXISTS jobs (
  track_id    TEXT PRIMARY KEY REFERENCES tracks(id) ON DELETE CASCADE,
  run_at      BIGINT NOT NULL,
  lease_until BIGINT NOT NULL DEFAULT 0,
  token       TEXT NOT NULL DEFAULT '',
  attempts    BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS jobs_run_at ON jobs(run_at);

CREATE TABLE IF NOT EXISTS streams (
  id         TEXT PRIMARY KEY,
  track_id   TEXT NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
  issued_at  BIGINT NOT NULL,
  counted_at BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS comments (
  id         TEXT PRIMARY KEY,
  track_id   TEXT NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
  author     TEXT NOT NULL,
  body       TEXT NOT NULL,
  at_ms      BIGINT NOT NULL,
  created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS comments_track ON comments(track_id, at_ms);
