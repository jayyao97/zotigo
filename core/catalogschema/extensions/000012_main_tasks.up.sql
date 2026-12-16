CREATE TABLE IF NOT EXISTS main_tasks (
  session_id TEXT NOT NULL,
  id TEXT NOT NULL,
  version INTEGER NOT NULL,
  payload TEXT NOT NULL,
  PRIMARY KEY(session_id, id, version)
);
CREATE INDEX IF NOT EXISTS idx_trigger_task ON triggers(session_id,json_extract(payload,'$.review.task_id')) WHERE kind<>'schedule';
