CREATE TABLE schema_meta (
  singleton INTEGER PRIMARY KEY CHECK(singleton = 1),
  version INTEGER NOT NULL CHECK(version > 0)
);

CREATE TABLE projects (
  position INTEGER,
  pinned_at INTEGER,
  pinned_position INTEGER,
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL CHECK(length(trim(name)) BETWEEN 1 AND 200),
  storage_name TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'active'
    CHECK(status IN ('active', 'archiving', 'archived', 'deleting')),
  archived_at INTEGER,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);

CREATE TABLE sources (
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
  kind TEXT NOT NULL CHECK(kind IN ('git', 'folder')),
  canonical_path TEXT NOT NULL,
  git_common_dir TEXT,
  git_object_format TEXT,
  folder_mode TEXT,
  source_key TEXT NOT NULL,
  registered INTEGER NOT NULL DEFAULT 1 CHECK(registered IN (0, 1)),
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,

  CHECK(
    (kind = 'git' AND git_common_dir IS NOT NULL
     AND git_object_format IN ('sha1', 'sha256') AND folder_mode IS NULL)
    OR
    (kind = 'folder' AND git_common_dir IS NULL
     AND git_object_format IS NULL
     AND folder_mode IN ('direct', 'reference', 'copy'))
  )
);

CREATE UNIQUE INDEX sources_project_git_common_dir
  ON sources(project_id, git_common_dir) WHERE git_common_dir IS NOT NULL;

CREATE TABLE workspaces (
  position INTEGER,
  pinned_at INTEGER,
  pinned_position INTEGER,
  id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
  title TEXT NOT NULL CHECK(length(trim(title)) BETWEEN 1 AND 200),
  storage_name TEXT NOT NULL,
  root_path TEXT NOT NULL,
  owner_nonce TEXT NOT NULL,
  status TEXT NOT NULL CHECK(status IN
    ('provisioning', 'ready', 'error', 'archiving', 'archived', 'deleting', 'deleted')),
  error TEXT,
  archived_at INTEGER,
  deleted_at INTEGER,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  CHECK((status = 'error') = (error IS NOT NULL)),
  CHECK((status = 'deleted') = (deleted_at IS NOT NULL))
);

CREATE TABLE workspace_checkouts (
  workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
  source_id TEXT NOT NULL REFERENCES sources(id) ON DELETE RESTRICT,
  worktree_path TEXT NOT NULL,
  base_ref TEXT NOT NULL,
  base_commit TEXT NOT NULL,
  branch_name TEXT NOT NULL,
  owned_head TEXT NOT NULL,
  used_cached_base INTEGER NOT NULL DEFAULT 0,
  base_synced_at INTEGER,
  status TEXT NOT NULL CHECK(status IN ('planned', 'ready', 'error', 'archived')),
  error TEXT,
  PRIMARY KEY(workspace_id, source_id),
  CHECK((status = 'error') = (error IS NOT NULL))
);

CREATE TABLE workspace_folders (
  workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
  source_id TEXT NOT NULL REFERENCES sources(id) ON DELETE RESTRICT,
  mode TEXT NOT NULL CHECK(mode IN ('direct', 'reference', 'copy')),
  target_path TEXT NOT NULL,
  direct_canonical_path TEXT,
  status TEXT NOT NULL CHECK(status IN ('planned', 'ready', 'error')),
  error TEXT,
  PRIMARY KEY(workspace_id, source_id),
  CHECK((status = 'error') = (error IS NOT NULL)),
  CHECK((mode = 'direct') = (direct_canonical_path IS NOT NULL))
);

CREATE UNIQUE INDEX workspace_folders_one_direct_source
  ON workspace_folders(direct_canonical_path) WHERE direct_canonical_path IS NOT NULL;

CREATE TABLE session_organization (
  session_id TEXT PRIMARY KEY,
  project_id TEXT REFERENCES projects(id) ON DELETE RESTRICT,
  workspace_id TEXT REFERENCES workspaces(id) ON DELETE RESTRICT,
  title TEXT,
  pinned_at INTEGER,
  pinned_position INTEGER,
  workspace_position INTEGER,
  self_archived_at INTEGER,
  workspace_archived_at INTEGER,
  revision INTEGER NOT NULL DEFAULT 1 CHECK(revision > 0),
  created_at INTEGER NOT NULL,
  activity_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  deleted_workspace_id TEXT,
  auto_title TEXT,
  auto_title_stage INTEGER NOT NULL DEFAULT 0,
  CHECK((project_id IS NULL) = (workspace_id IS NULL)),
  CHECK((pinned_at IS NULL) = (pinned_position IS NULL))
);

CREATE TRIGGER record_deleted_session_workspace AFTER UPDATE OF workspace_id ON session_organization
WHEN NEW.workspace_id IS NULL AND NEW.self_archived_at IS NOT NULL
  AND EXISTS (SELECT 1 FROM workspaces WHERE id = OLD.workspace_id AND status = 'deleting')
BEGIN
  UPDATE session_organization SET deleted_workspace_id = OLD.workspace_id WHERE session_id = NEW.session_id;
END;

CREATE TABLE runtime_workspace_bindings (
  workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
  agent TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('creating', 'bound')),
  external_id TEXT,
  create_key TEXT,
  create_name TEXT,
  create_root TEXT,
  revision INTEGER NOT NULL CHECK(revision > 0),
  backend_version TEXT,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY(workspace_id, agent),
  CHECK(
    (state = 'creating' AND external_id IS NULL AND create_key IS NOT NULL
     AND create_name IS NOT NULL AND create_root IS NOT NULL)
    OR
    (state = 'bound' AND external_id IS NOT NULL)
  )
);
CREATE UNIQUE INDEX projects_storage_name ON projects(storage_name);
CREATE UNIQUE INDEX sources_project_id_canonical_path ON sources(project_id, canonical_path);
CREATE UNIQUE INDEX sources_project_id_source_key ON sources(project_id, source_key);
CREATE UNIQUE INDEX workspaces_root_path ON workspaces(root_path);
CREATE UNIQUE INDEX workspace_checkouts_worktree_path ON workspace_checkouts(worktree_path);
CREATE UNIQUE INDEX workspace_folders_target_path ON workspace_folders(target_path);
CREATE TABLE navigation_migration (singleton INTEGER PRIMARY KEY CHECK(singleton = 1));

CREATE TABLE sessions (
  id TEXT PRIMARY KEY,
  working_directory TEXT NOT NULL,
  agent TEXT NOT NULL DEFAULT 'zotigo',
  profile_name TEXT NOT NULL DEFAULT '',
  model TEXT NOT NULL DEFAULT '',
  reasoning_effort TEXT NOT NULL DEFAULT '',
  conversation_id TEXT NOT NULL DEFAULT '',
  backend_version TEXT NOT NULL DEFAULT '',
  backend_updated_at INTEGER NOT NULL DEFAULT 0,
  backend_sync_version INTEGER NOT NULL DEFAULT 0,
  approval_policy TEXT NOT NULL DEFAULT 'auto',
  prompt_config TEXT NOT NULL DEFAULT '{}',
  capabilities TEXT NOT NULL DEFAULT '{}',
  last_prompt TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  dialogue_updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_sessions_updated_at ON sessions(updated_at);
CREATE INDEX idx_sessions_working_directory_updated_at ON sessions(working_directory, updated_at);

CREATE TABLE session_images (
  session_id TEXT NOT NULL,
  name TEXT NOT NULL,
  blob_path TEXT NOT NULL,
  mime_type TEXT NOT NULL,
  size_bytes INTEGER NOT NULL,
  width INTEGER NOT NULL,
  height INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY(session_id, name)
);
CREATE INDEX idx_session_images_session_id ON session_images(session_id);
CREATE TABLE metadata (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE display_items (
  session_id TEXT NOT NULL,
  sequence INTEGER NOT NULL,
  message_at INTEGER NOT NULL,
  dialogue INTEGER NOT NULL,
  offset INTEGER NOT NULL,
  length INTEGER NOT NULL,
  content_kind TEXT NOT NULL DEFAULT 'unknown' CHECK (content_kind IN ('unknown', 'conversation', 'tool', 'event')),
  item_id TEXT NOT NULL DEFAULT '',
  search_text TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(session_id, sequence)
);
CREATE INDEX idx_display_item_id ON display_items(session_id, item_id);
CREATE INDEX idx_display_time ON display_items(session_id, message_at, sequence);
CREATE INDEX idx_display_dialogue_time ON display_items(session_id, dialogue, message_at);
CREATE INDEX idx_display_content_sequence ON display_items(session_id, content_kind, sequence, message_at);
CREATE TABLE display_index_files (
  session_id TEXT PRIMARY KEY,
  size INTEGER NOT NULL,
  mtime INTEGER NOT NULL,
  observed_size INTEGER NOT NULL DEFAULT -1
);

CREATE TABLE session_read_state (
  session_id TEXT PRIMARY KEY,
  version INTEGER NOT NULL DEFAULT 0,
  read_version INTEGER NOT NULL DEFAULT 0,
  completed_sequence INTEGER NOT NULL DEFAULT 0,
  completed_version INTEGER NOT NULL DEFAULT 0,
  CHECK (read_version >= 0 AND version >= read_version AND completed_sequence >= 0)
);

CREATE TABLE session_input_queue (
  sequence INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id TEXT NOT NULL,
  id TEXT NOT NULL,
  payload TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('queued', 'paused', 'sending', 'sent', 'cancelled', 'completion_queued', 'completion_paused', 'completion_sending', 'completion_sent', 'completion_cancelled', 'trigger_queued', 'trigger_paused', 'trigger_sending', 'trigger_sent', 'trigger_cancelled', 'delegated_queued', 'delegated_paused', 'delegated_sending', 'delegated_sent', 'delegated_cancelled')),
  batch_id TEXT NOT NULL DEFAULT '',
  revision INTEGER NOT NULL DEFAULT 1,
  UNIQUE(session_id, id)
);
CREATE INDEX idx_session_input_queue ON session_input_queue(session_id, state, sequence);

-- Emptied by extension 9 and retained for older daemons; see 000009_triggers.up.sql.
CREATE TABLE completion_triggers (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, payload TEXT NOT NULL, expires_at INTEGER NOT NULL, state TEXT NOT NULL CHECK(state IN ('pending','fired','cancelled')));
CREATE INDEX completion_triggers_session ON completion_triggers(session_id,state,expires_at);
CREATE INDEX completion_triggers_watch ON completion_triggers(json_extract(payload,'$.watch_session_id'),expires_at) WHERE state='pending' AND json_extract(payload,'$.watch_session_id') IS NOT NULL;
CREATE TABLE triggers (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('callback','session_watch','schedule')), payload TEXT NOT NULL, expires_at INTEGER NOT NULL, state TEXT NOT NULL CHECK(state IN ('pending','fired','cancelled')));
CREATE INDEX triggers_session ON triggers(session_id,state,expires_at);
CREATE INDEX triggers_watch ON triggers(json_extract(payload,'$.watch_session_id'),expires_at) WHERE state='pending' AND kind='session_watch';
CREATE TABLE schedules (id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL, session_id TEXT NOT NULL DEFAULT '', payload TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('active','paused','completed')), next_run_at INTEGER NOT NULL DEFAULT 0);
CREATE INDEX schedules_due ON schedules(next_run_at) WHERE state='active';
CREATE INDEX schedules_workspace ON schedules(workspace_id,session_id);
CREATE INDEX schedules_session ON schedules(session_id) WHERE session_id<>'';

CREATE TABLE turn_usage (
  session_id TEXT NOT NULL,
  turn_id TEXT NOT NULL,
  runtime TEXT NOT NULL,
  model TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL,
  is_channel INTEGER NOT NULL DEFAULT 0,
  completed_at INTEGER NOT NULL,
  input_tokens INTEGER NOT NULL,
  cache_read_tokens INTEGER NOT NULL,
  cache_write_tokens INTEGER NOT NULL,
  output_tokens INTEGER NOT NULL,
  total_tokens INTEGER NOT NULL,
  profile_name TEXT,
  PRIMARY KEY (session_id, turn_id)
);
CREATE INDEX turn_usage_completed_at ON turn_usage(completed_at);
CREATE TABLE turn_usage_buckets (
  bucket INTEGER NOT NULL,
  model TEXT NOT NULL,
  runtime TEXT NOT NULL,
  is_channel INTEGER NOT NULL,
  turns INTEGER NOT NULL,
  input_tokens INTEGER NOT NULL,
  cache_read_tokens INTEGER NOT NULL,
  cache_write_tokens INTEGER NOT NULL,
  output_tokens INTEGER NOT NULL,
  total_tokens INTEGER NOT NULL,
  PRIMARY KEY (bucket, model, runtime, is_channel)
) WITHOUT ROWID;

CREATE TABLE repositories (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  remote_url TEXT NOT NULL,
  canonical_path TEXT NOT NULL,
  default_branch TEXT NOT NULL DEFAULT '',
  default_commit TEXT NOT NULL DEFAULT '',
  clone_failure_count INTEGER NOT NULL DEFAULT 0,
  clone_next_attempt_at INTEGER NOT NULL DEFAULT 0,
  last_synced_at INTEGER,
  last_sync_error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX repositories_remote_url ON repositories(remote_url);
CREATE UNIQUE INDEX repositories_canonical_path ON repositories(canonical_path);
CREATE TABLE repository_preparations (
  repository_id TEXT PRIMARY KEY REFERENCES repositories(id) ON DELETE CASCADE,
  next_attempt_at INTEGER NOT NULL DEFAULT 0,
  failure_count INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE source_repositories (
  source_id TEXT PRIMARY KEY REFERENCES sources(id) ON DELETE CASCADE,
  repository_id TEXT NOT NULL REFERENCES repositories(id) ON DELETE RESTRICT,
  replacement_source_id TEXT REFERENCES sources(id) ON DELETE SET NULL
);

CREATE TABLE source_repository_migrations (
  source_id TEXT PRIMARY KEY REFERENCES sources(id) ON DELETE CASCADE,
  repository_id TEXT REFERENCES repositories(id) ON DELETE RESTRICT,
  status TEXT NOT NULL CHECK(status IN ('local','pending','retry','complete')),
  last_error TEXT NOT NULL DEFAULT '',
  next_attempt_at INTEGER NOT NULL DEFAULT 0,
  failure_count INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX idx_sessions_activity_page ON sessions(updated_at DESC, id ASC);
CREATE INDEX idx_session_organization_workspace_page ON session_organization(workspace_id, workspace_position, session_id);
CREATE INDEX idx_session_read_state_unread ON session_read_state(session_id) WHERE version > read_version;
CREATE INDEX idx_session_organization_workspace_seek ON session_organization(workspace_id, session_id);

CREATE TABLE main_context_runs (
  session_id TEXT NOT NULL,
  sequence INTEGER NOT NULL,
  started_at INTEGER NOT NULL,
  finished_at INTEGER,
  summary TEXT NOT NULL DEFAULT '',
  receipt TEXT NOT NULL DEFAULT '{}',
  PRIMARY KEY(session_id, sequence)
);
CREATE INDEX idx_main_context_finished ON main_context_runs(finished_at);

CREATE TABLE main_tasks (
  session_id TEXT NOT NULL,
  id TEXT NOT NULL,
  version INTEGER NOT NULL,
  payload TEXT NOT NULL,
  PRIMARY KEY(session_id, id, version)
);
CREATE INDEX idx_trigger_task ON triggers(session_id,json_extract(payload,'$.review.task_id')) WHERE kind<>'schedule';

CREATE TABLE main_inbox (
  session_id TEXT PRIMARY KEY,
  sequence INTEGER NOT NULL DEFAULT 0,
  observed INTEGER NOT NULL DEFAULT 0,
  claimed INTEGER NOT NULL DEFAULT 0,
  attention INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE main_inbox_batches (
  sequence INTEGER PRIMARY KEY AUTOINCREMENT,
  id TEXT NOT NULL UNIQUE,
  entries TEXT NOT NULL,
  started_at INTEGER NOT NULL,
  finished_at INTEGER,
  receipt TEXT NOT NULL DEFAULT '{}',
  state TEXT NOT NULL CHECK(state IN ('running','pending','delivered','suppressed','interrupted','failed','silent')),
  message TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_main_inbox_batches_finished ON main_inbox_batches(finished_at);
CREATE INDEX idx_main_inbox_batches_state ON main_inbox_batches(state,sequence);
CREATE INDEX idx_main_watch_history ON triggers(session_id,json_extract(payload,'$.watch_session_id')) WHERE kind='session_watch';

CREATE TABLE main_followup_runs (
  trigger_id TEXT NOT NULL,
  through INTEGER NOT NULL,
  id TEXT NOT NULL,
  started_at INTEGER NOT NULL,
  finished_at INTEGER,
  receipt TEXT,
  applied INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(trigger_id, through)
);
CREATE INDEX idx_main_followup_finished ON main_followup_runs(finished_at);
-- Keep the original model rollup and its conflict key writable by older binaries.
-- The attributed subset is sparse. Missing spend is the difference from the
-- original rollup, so adding this extension never visits historical rows.
-- source_key is the stable Zotigo profile name or the Codex model ID.
CREATE TABLE turn_usage_profiles (
  session_id TEXT NOT NULL,
  turn_id TEXT NOT NULL,
  runtime TEXT NOT NULL,
  source_key TEXT NOT NULL,
  turns INTEGER NOT NULL,
  input_tokens INTEGER NOT NULL,
  cache_read_tokens INTEGER NOT NULL,
  cache_write_tokens INTEGER NOT NULL,
  output_tokens INTEGER NOT NULL,
  total_tokens INTEGER NOT NULL,
  PRIMARY KEY(session_id, turn_id, runtime, source_key)
) WITHOUT ROWID;
CREATE TABLE turn_usage_profile_buckets (
  bucket INTEGER NOT NULL,
  model TEXT NOT NULL,
  runtime TEXT NOT NULL,
  is_channel INTEGER NOT NULL,
  profile_runtime TEXT NOT NULL,
  source_key TEXT NOT NULL,
  turns INTEGER NOT NULL,
  input_tokens INTEGER NOT NULL,
  cache_read_tokens INTEGER NOT NULL,
  cache_write_tokens INTEGER NOT NULL,
  output_tokens INTEGER NOT NULL,
  total_tokens INTEGER NOT NULL,
  PRIMARY KEY(bucket, model, runtime, is_channel, profile_runtime, source_key)
) WITHOUT ROWID;

-- Invalidate the previous breakdown even when a pre-extension writer retries.
CREATE TRIGGER usage_profile_retry BEFORE UPDATE OF total_tokens ON turn_usage
BEGIN
  DELETE FROM turn_usage_profiles WHERE session_id = OLD.session_id AND turn_id = OLD.turn_id;
END;
CREATE TRIGGER usage_profile_clear AFTER UPDATE OF total_tokens ON turn_usage
WHEN OLD.profile_name IS NOT NULL
BEGIN
  UPDATE turn_usage SET profile_name = NULL WHERE session_id = OLD.session_id AND turn_id = OLD.turn_id;
END;
CREATE TRIGGER usage_profile_remove BEFORE DELETE ON turn_usage
BEGIN
  DELETE FROM turn_usage_profiles WHERE session_id = OLD.session_id AND turn_id = OLD.turn_id;
END;
CREATE TRIGGER usage_profile_add AFTER INSERT ON turn_usage_profiles
BEGIN
  INSERT INTO turn_usage_profile_buckets
  SELECT completed_at / 900000000000, model, runtime, is_channel, NEW.runtime, NEW.source_key,
    NEW.turns, NEW.input_tokens, NEW.cache_read_tokens, NEW.cache_write_tokens, NEW.output_tokens, NEW.total_tokens
  FROM turn_usage WHERE session_id = NEW.session_id AND turn_id = NEW.turn_id
  ON CONFLICT(bucket, model, runtime, is_channel, profile_runtime, source_key)
  DO UPDATE SET turns = turns + excluded.turns, input_tokens = input_tokens + excluded.input_tokens,
    cache_read_tokens = cache_read_tokens + excluded.cache_read_tokens,
    cache_write_tokens = cache_write_tokens + excluded.cache_write_tokens,
    output_tokens = output_tokens + excluded.output_tokens, total_tokens = total_tokens + excluded.total_tokens;
END;
CREATE TRIGGER usage_profile_subtract AFTER DELETE ON turn_usage_profiles
BEGIN
  UPDATE turn_usage_profile_buckets SET turns = turns - OLD.turns, input_tokens = input_tokens - OLD.input_tokens,
    cache_read_tokens = cache_read_tokens - OLD.cache_read_tokens, cache_write_tokens = cache_write_tokens - OLD.cache_write_tokens,
    output_tokens = output_tokens - OLD.output_tokens, total_tokens = total_tokens - OLD.total_tokens
  WHERE (bucket, model, runtime, is_channel) = (SELECT completed_at / 900000000000, model, runtime, is_channel
    FROM turn_usage WHERE session_id = OLD.session_id AND turn_id = OLD.turn_id)
    AND profile_runtime = OLD.runtime AND source_key = OLD.source_key;
  DELETE FROM turn_usage_profile_buckets
  WHERE (bucket, model, runtime, is_channel) = (SELECT completed_at / 900000000000, model, runtime, is_channel
    FROM turn_usage WHERE session_id = OLD.session_id AND turn_id = OLD.turn_id)
    AND profile_runtime = OLD.runtime AND source_key = OLD.source_key AND turns = 0
    AND total_tokens = 0 AND input_tokens = 0 AND cache_read_tokens = 0 AND cache_write_tokens = 0 AND output_tokens = 0;
END;
