-- Triggers replace completion triggers. Pending callbacks and watches are
-- one-shot notifications, so they and their queued deliveries are dropped
-- rather than migrated. The emptied table and the completion_ queue states
-- remain only so an automatically restored older daemon keeps working;
-- current code never reads or dispatches them.
DELETE FROM completion_triggers;
DELETE FROM metadata WHERE key='completion_trigger_key';
CREATE TABLE triggers (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('callback','session_watch','schedule')), payload TEXT NOT NULL, expires_at INTEGER NOT NULL, state TEXT NOT NULL CHECK(state IN ('pending','fired','cancelled')));
CREATE INDEX triggers_session ON triggers(session_id,state,expires_at);
CREATE INDEX triggers_watch ON triggers(json_extract(payload,'$.watch_session_id'),expires_at) WHERE state='pending' AND kind='session_watch';
-- Schedules are owned by a workspace, or by one session when they deliver
-- into it. Runs into a session reuse trigger receipts of kind schedule.
CREATE TABLE schedules (id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL, session_id TEXT NOT NULL DEFAULT '', payload TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('active','paused','completed')), next_run_at INTEGER NOT NULL DEFAULT 0);
CREATE INDEX schedules_due ON schedules(next_run_at) WHERE state='active';
CREATE INDEX schedules_workspace ON schedules(workspace_id,session_id);
CREATE INDEX schedules_session ON schedules(session_id) WHERE session_id<>'';
CREATE TABLE session_input_queue_extended (
  sequence INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id TEXT NOT NULL,
  id TEXT NOT NULL,
  payload TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('queued', 'paused', 'sending', 'sent', 'cancelled', 'completion_queued', 'completion_paused', 'completion_sending', 'completion_sent', 'completion_cancelled', 'trigger_queued', 'trigger_paused', 'trigger_sending', 'trigger_sent', 'trigger_cancelled', 'delegated_queued', 'delegated_paused', 'delegated_sending', 'delegated_sent', 'delegated_cancelled')),
  batch_id TEXT NOT NULL DEFAULT '',
  revision INTEGER NOT NULL DEFAULT 1
);
INSERT INTO session_input_queue_extended SELECT * FROM session_input_queue WHERE state NOT GLOB 'completion_*';
INSERT INTO sqlite_sequence(name,seq) SELECT 'session_input_queue_extended',seq FROM sqlite_sequence WHERE name='session_input_queue' AND NOT EXISTS(SELECT 1 FROM sqlite_sequence WHERE name='session_input_queue_extended');
UPDATE sqlite_sequence SET seq=MAX(seq, COALESCE((SELECT seq FROM sqlite_sequence WHERE name='session_input_queue'),0)) WHERE name='session_input_queue_extended';
-- No trigger notification exists yet, so pending trigger:-prefixed rows were
-- submitted by clients under that ID. Cancel them rather than let them pass
-- as host-created input.
UPDATE session_input_queue_extended SET state='cancelled',revision=revision+1 WHERE id GLOB 'trigger:*' AND state IN ('queued','paused','sending');
DROP TABLE session_input_queue;
ALTER TABLE session_input_queue_extended RENAME TO session_input_queue;
CREATE UNIQUE INDEX session_input_queue_session_id_id ON session_input_queue(session_id,id);
CREATE INDEX idx_session_input_queue ON session_input_queue(session_id,state,sequence);
