ALTER TABLE conversations
    ADD COLUMN channel text NOT NULL DEFAULT 'telegram' CHECK (channel IN ('telegram', 'email')),
    ADD COLUMN thread_key text,
    ADD CONSTRAINT conversations_channel_thread_key_check CHECK (
        (channel = 'telegram' AND thread_key IS NULL)
        OR (channel = 'email' AND thread_key IS NOT NULL AND char_length(thread_key) BETWEEN 1 AND 512)
    );

DROP INDEX conversations_one_open_per_user;

CREATE UNIQUE INDEX conversations_one_open_telegram_per_user
    ON conversations (user_id)
    WHERE channel = 'telegram' AND ended_at IS NULL;

CREATE UNIQUE INDEX conversations_one_email_thread_per_user
    ON conversations (user_id, channel, thread_key)
    WHERE channel = 'email';

ALTER TABLE pending_actions
    ADD COLUMN conversation_id bigint,
    ADD CONSTRAINT pending_actions_conversation_user_fk
        FOREIGN KEY (conversation_id, user_id) REFERENCES conversations (id, user_id);

CREATE INDEX pending_actions_user_conversation
    ON pending_actions (user_id, conversation_id)
    WHERE conversation_id IS NOT NULL;

ALTER TABLE mail_accounts
    ADD COLUMN owner_addresses text[] NOT NULL DEFAULT '{}';

CREATE TABLE email_inbox_events (
    id                bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id           bigint NOT NULL,
    account           text NOT NULL,
    folder            text NOT NULL CHECK (char_length(folder) BETWEEN 1 AND 512),
    uidvalidity       bigint NOT NULL CHECK (uidvalidity >= 0),
    uid               bigint NOT NULL CHECK (uid >= 1),
    rfc_message_id    text NOT NULL DEFAULT '',
    email_message_id  bigint,
    raw_message       bytea,
    raw_too_large     boolean NOT NULL DEFAULT false,
    attempts          integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_retry_at     timestamptz,
    reply_sending_at  timestamptz,
    status            text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'processed', 'rejected', 'ignored', 'failed')),
    rejection_reason  text NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL DEFAULT now(),
    processed_at      timestamptz,
    UNIQUE (user_id, account, uidvalidity, uid),
    FOREIGN KEY (user_id, account) REFERENCES mail_accounts (user_id, account) ON DELETE CASCADE,
    FOREIGN KEY (email_message_id, user_id) REFERENCES email_messages (id, user_id) ON DELETE SET NULL
);

CREATE UNIQUE INDEX email_inbox_events_msg_id_uniq
    ON email_inbox_events (user_id, account, rfc_message_id)
    WHERE rfc_message_id <> '';

CREATE INDEX email_inbox_events_unprocessed
    ON email_inbox_events (user_id, next_retry_at, id)
    WHERE processed_at IS NULL;

REVOKE ALL ON email_inbox_events FROM PUBLIC;
GRANT SELECT, INSERT ON email_inbox_events TO mail_indexer_role;
GRANT USAGE, SELECT ON SEQUENCE email_inbox_events_id_seq TO mail_indexer_role;
