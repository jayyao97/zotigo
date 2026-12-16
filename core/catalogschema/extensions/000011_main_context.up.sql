CREATE TABLE IF NOT EXISTS main_context_runs (
  session_id TEXT NOT NULL,
  sequence INTEGER NOT NULL,
  started_at INTEGER NOT NULL,
  finished_at INTEGER,
  summary TEXT NOT NULL DEFAULT '',
  receipt TEXT NOT NULL DEFAULT '{}',
  PRIMARY KEY(session_id, sequence)
);
CREATE INDEX IF NOT EXISTS idx_main_context_finished ON main_context_runs(finished_at);
