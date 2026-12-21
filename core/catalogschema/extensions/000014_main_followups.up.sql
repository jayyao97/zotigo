-- Marking a conversation unread increments version. Remember the version
-- of the actual completion so this cannot resurrect a seen notification.
ALTER TABLE session_read_state ADD COLUMN completed_version INTEGER NOT NULL DEFAULT 0;
CREATE TABLE IF NOT EXISTS main_followup_runs (
  trigger_id TEXT NOT NULL,
  through INTEGER NOT NULL,
  id TEXT NOT NULL,
  started_at INTEGER NOT NULL,
  finished_at INTEGER,
  receipt TEXT,
  applied INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(trigger_id, through)
);
CREATE INDEX IF NOT EXISTS idx_main_followup_finished ON main_followup_runs(finished_at);

-- Mark existing history as observed without reopening any task, issuing a
-- claim or creating a review charge. New dialogue can still follow this watch.
INSERT OR IGNORE INTO main_followup_runs(trigger_id,through,id,started_at,finished_at)
 SELECT tr.id,r.completed_sequence,'',0,0 FROM triggers tr
 JOIN session_read_state r ON r.session_id=json_extract(tr.payload,'$.watch_session_id')
 WHERE tr.kind='session_watch' AND json_extract(tr.payload,'$.review.delegated')=1 AND r.completed_sequence>0;
