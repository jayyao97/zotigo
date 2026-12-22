-- atlas:delimiter \n\n

-- NULL is intentional for pre-extension turns and for mixed turns.
ALTER TABLE turn_usage ADD COLUMN profile_name TEXT;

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
