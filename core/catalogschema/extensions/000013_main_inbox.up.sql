CREATE TABLE IF NOT EXISTS main_inbox (
  session_id TEXT PRIMARY KEY,
  sequence INTEGER NOT NULL DEFAULT 0,
  observed INTEGER NOT NULL DEFAULT 0,
  claimed INTEGER NOT NULL DEFAULT 0,
  attention INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS main_inbox_batches (
  sequence INTEGER PRIMARY KEY AUTOINCREMENT,
  id TEXT NOT NULL UNIQUE,
  entries TEXT NOT NULL,
  started_at INTEGER NOT NULL,
  finished_at INTEGER,
  receipt TEXT NOT NULL DEFAULT '{}',
  state TEXT NOT NULL CHECK(state IN ('running','pending','delivered','suppressed','interrupted','failed','silent')),
  message TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_main_inbox_batches_finished ON main_inbox_batches(finished_at);
CREATE INDEX IF NOT EXISTS idx_main_inbox_batches_state ON main_inbox_batches(state,sequence);
CREATE INDEX IF NOT EXISTS idx_main_watch_history ON triggers(session_id,json_extract(payload,'$.watch_session_id')) WHERE kind='session_watch';
