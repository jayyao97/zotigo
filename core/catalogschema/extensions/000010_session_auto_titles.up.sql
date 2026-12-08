-- The daemon names sessions itself. auto_title holds the last title it
-- generated: the current title is automatic only while it still equals that
-- text, so a rename by any daemon version (including an older one restored
-- after a failed update, which never writes these columns) is the user's.
-- auto_title_stage: 0 none yet, 1 named from the first message, 2 final
-- (named after the first completed turn, or explicitly set).
ALTER TABLE session_organization ADD COLUMN auto_title TEXT;
ALTER TABLE session_organization ADD COLUMN auto_title_stage INTEGER NOT NULL DEFAULT 0;

-- Existing titles were set by someone and stay. The old Desktop placeholder
-- "New session" is the exception: treat it as generated so the session gets
-- a real name when its next turn ends.
UPDATE session_organization SET auto_title_stage = 2 WHERE title IS NOT NULL AND title <> 'New session';
UPDATE session_organization SET auto_title = title WHERE title = 'New session';
