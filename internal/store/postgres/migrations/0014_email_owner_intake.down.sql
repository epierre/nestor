REVOKE ALL ON SEQUENCE email_inbox_events_id_seq FROM mail_indexer_role;
REVOKE ALL ON email_inbox_events FROM mail_indexer_role;
DROP TABLE IF EXISTS email_inbox_events;

ALTER TABLE mail_accounts
    DROP COLUMN IF EXISTS owner_addresses;

DROP INDEX IF EXISTS pending_actions_user_conversation;
ALTER TABLE pending_actions
    DROP CONSTRAINT IF EXISTS pending_actions_conversation_user_fk,
    DROP COLUMN IF EXISTS conversation_id;

UPDATE conversations
SET ended_at = now()
WHERE channel = 'email' AND ended_at IS NULL;

DROP INDEX IF EXISTS conversations_one_email_thread_per_user;
DROP INDEX IF EXISTS conversations_one_open_telegram_per_user;

ALTER TABLE conversations
    DROP CONSTRAINT IF EXISTS conversations_channel_thread_key_check,
    DROP COLUMN IF EXISTS thread_key,
    DROP COLUMN IF EXISTS channel;

CREATE UNIQUE INDEX conversations_one_open_per_user
    ON conversations (user_id)
    WHERE ended_at IS NULL;
