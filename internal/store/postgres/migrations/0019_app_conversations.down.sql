DROP TRIGGER IF EXISTS messages_sync_conversation_stats_trg ON messages;
DROP FUNCTION IF EXISTS messages_sync_conversation_stats();
DROP TRIGGER IF EXISTS conversations_sync_activity_at_trg ON conversations;
DROP FUNCTION IF EXISTS conversations_sync_activity_at();

ALTER TABLE model_calls
    DROP COLUMN IF EXISTS purpose;

DROP INDEX IF EXISTS conversations_app_client_create_key_uniq;
DROP INDEX IF EXISTS conversations_owner_activity_idx;

-- Preserve child audit rows in messages, model_calls, tool_calls, pending_actions, and briefing_runs
-- by converting 'app' conversations to closed 'telegram' conversations before tightening CHECKs.
UPDATE conversations
SET channel = 'telegram',
    ended_at = COALESCE(ended_at, now()),
    client_create_key = NULL
WHERE channel = 'app';

CREATE INDEX conversations_owner_user_id_idx
    ON conversations (user_id, id DESC)
    WHERE channel IN ('telegram', 'email');

ALTER TABLE conversations
    DROP COLUMN IF EXISTS client_create_key,
    DROP COLUMN IF EXISTS last_turn_error,
    DROP COLUMN IF EXISTS activity_at,
    DROP COLUMN IF EXISTS last_message_at,
    DROP COLUMN IF EXISTS message_count,
    DROP COLUMN IF EXISTS title_source,
    DROP COLUMN IF EXISTS title,
    DROP CONSTRAINT conversations_channel_thread_key_check,
    ADD CONSTRAINT conversations_channel_thread_key_check CHECK (
        (channel = 'telegram' AND thread_key IS NULL)
        OR (channel IN ('email', 'trusted_email') AND thread_key IS NOT NULL AND char_length(thread_key) BETWEEN 1 AND 512)
    ),
    DROP CONSTRAINT conversations_channel_check,
    ADD CONSTRAINT conversations_channel_check
        CHECK (channel IN ('telegram', 'email', 'trusted_email'));
