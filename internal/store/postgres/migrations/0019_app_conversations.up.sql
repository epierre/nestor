ALTER TABLE conversations
    DROP CONSTRAINT conversations_channel_check,
    ADD CONSTRAINT conversations_channel_check
        CHECK (channel IN ('telegram', 'email', 'trusted_email', 'app')),
    DROP CONSTRAINT conversations_channel_thread_key_check,
    ADD CONSTRAINT conversations_channel_thread_key_check CHECK (
        (channel IN ('telegram', 'app') AND thread_key IS NULL)
        OR (channel IN ('email', 'trusted_email') AND thread_key IS NOT NULL AND char_length(thread_key) BETWEEN 1 AND 512)
    ),
    ADD COLUMN title text NOT NULL DEFAULT '' CHECK (char_length(title) <= 200),
    ADD COLUMN title_source text NOT NULL DEFAULT 'none'
        CHECK (title_source IN ('none', 'fallback', 'auto', 'manual')),
    ADD COLUMN message_count integer NOT NULL DEFAULT 0 CHECK (message_count >= 0),
    ADD COLUMN last_message_at timestamptz,
    ADD COLUMN activity_at timestamptz NOT NULL DEFAULT now(),
    ADD COLUMN last_turn_error text NOT NULL DEFAULT '',
    ADD COLUMN client_create_key text
        CHECK (client_create_key IS NULL OR char_length(client_create_key) BETWEEN 1 AND 128);

UPDATE conversations c
SET message_count = COALESCE(agg.message_count, 0),
    last_message_at = agg.last_message_at,
    activity_at = COALESCE(agg.last_message_at, c.started_at)
FROM (
    SELECT m.user_id,
           m.conversation_id,
           count(*)::integer AS message_count,
           max(m.created_at) AS last_message_at
    FROM messages m
    WHERE m.role IN ('user', 'assistant', 'system', 'tool')
    GROUP BY m.user_id, m.conversation_id
) agg
WHERE agg.user_id = c.user_id AND agg.conversation_id = c.id;

UPDATE conversations
SET activity_at = started_at
WHERE last_message_at IS NULL;

CREATE FUNCTION conversations_sync_activity_at() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    NEW.activity_at := COALESCE(NEW.last_message_at, NEW.started_at);
    RETURN NEW;
END;
$$;

CREATE TRIGGER conversations_sync_activity_at_trg
    BEFORE INSERT OR UPDATE OF started_at, last_message_at ON conversations
    FOR EACH ROW
    EXECUTE FUNCTION conversations_sync_activity_at();

CREATE FUNCTION messages_sync_conversation_stats() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    target_user_id bigint;
    target_conv_id bigint;
    agg_count      integer;
    agg_last_at    timestamptz;
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.role IN ('user', 'assistant', 'system', 'tool') THEN
            UPDATE conversations
            SET message_count = message_count + 1,
                last_message_at = GREATEST(COALESCE(last_message_at, NEW.created_at), NEW.created_at)
            WHERE user_id = NEW.user_id AND id = NEW.conversation_id;
        END IF;
        RETURN NULL;
    END IF;

    IF TG_OP = 'DELETE' THEN
        target_user_id := OLD.user_id;
        target_conv_id := OLD.conversation_id;
    ELSE
        target_user_id := NEW.user_id;
        target_conv_id := NEW.conversation_id;
    END IF;

    SELECT count(*)::integer, max(created_at)
    INTO agg_count, agg_last_at
    FROM messages
    WHERE user_id = target_user_id
      AND conversation_id = target_conv_id
      AND role IN ('user', 'assistant', 'system', 'tool');

    UPDATE conversations
    SET message_count = COALESCE(agg_count, 0),
        last_message_at = agg_last_at
    WHERE user_id = target_user_id AND id = target_conv_id;

    RETURN NULL;
END;
$$;

CREATE TRIGGER messages_sync_conversation_stats_trg
    AFTER INSERT OR UPDATE OF created_at, role OR DELETE ON messages
    FOR EACH ROW
    EXECUTE FUNCTION messages_sync_conversation_stats();

REVOKE ALL ON FUNCTION conversations_sync_activity_at(), messages_sync_conversation_stats() FROM PUBLIC;

DROP INDEX IF EXISTS conversations_owner_user_id_idx;
CREATE INDEX conversations_owner_activity_idx
    ON conversations (user_id, activity_at DESC, id DESC)
    WHERE channel IN ('telegram', 'email', 'app');

CREATE UNIQUE INDEX conversations_app_client_create_key_uniq
    ON conversations (user_id, client_create_key)
    WHERE channel = 'app' AND client_create_key IS NOT NULL;

ALTER TABLE model_calls
    ADD COLUMN purpose text NOT NULL DEFAULT 'chat'
        CHECK (purpose IN ('chat', 'web_search', 'briefing', 'title'));
