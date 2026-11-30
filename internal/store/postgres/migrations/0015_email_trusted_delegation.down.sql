DROP TABLE IF EXISTS trusted_contact_send_log;
DROP TABLE IF EXISTS trusted_email_contacts;

UPDATE conversations
SET ended_at = now()
WHERE channel = 'trusted_email' AND ended_at IS NULL;

DROP INDEX IF EXISTS conversations_one_trusted_email_thread_per_user;

DELETE FROM conversations WHERE channel = 'trusted_email';

ALTER TABLE conversations
    DROP CONSTRAINT conversations_channel_thread_key_check,
    ADD CONSTRAINT conversations_channel_thread_key_check CHECK (
        (channel = 'telegram' AND thread_key IS NULL)
        OR (channel = 'email' AND thread_key IS NOT NULL AND char_length(thread_key) BETWEEN 1 AND 512)
    ),
    DROP CONSTRAINT conversations_channel_check,
    ADD CONSTRAINT conversations_channel_check CHECK (channel IN ('telegram', 'email'));
