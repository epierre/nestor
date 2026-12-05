ALTER TABLE conversations
    DROP CONSTRAINT conversations_channel_check,
    ADD CONSTRAINT conversations_channel_check CHECK (channel IN ('telegram', 'email', 'trusted_email')),
    DROP CONSTRAINT conversations_channel_thread_key_check,
    ADD CONSTRAINT conversations_channel_thread_key_check CHECK (
        (channel = 'telegram' AND thread_key IS NULL)
        OR (channel IN ('email', 'trusted_email') AND thread_key IS NOT NULL AND char_length(thread_key) BETWEEN 1 AND 512)
    );

CREATE UNIQUE INDEX conversations_one_trusted_email_thread_per_user
    ON conversations (user_id, channel, thread_key)
    WHERE channel = 'trusted_email';

CREATE TABLE trusted_email_contacts (
    id                  bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id             bigint NOT NULL REFERENCES users (id),
    email               text NOT NULL CHECK (char_length(email) BETWEEN 3 AND 254 AND email = lower(email)),
    display_name        text NOT NULL DEFAULT '' CHECK (char_length(display_name) <= 200),
    enabled             boolean NOT NULL DEFAULT true,
    capabilities        text[] NOT NULL DEFAULT '{schedule_meeting,intake_request}',
    max_replies_per_day integer NOT NULL DEFAULT 10 CHECK (max_replies_per_day BETWEEN 1 AND 200),
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),
    UNIQUE (user_id, email)
);

CREATE TABLE trusted_contact_send_log (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id       bigint NOT NULL REFERENCES users (id),
    contact_email text NOT NULL,
    thread_key    text NOT NULL,
    sent_at       timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX trusted_contact_send_log_lookup
    ON trusted_contact_send_log (user_id, contact_email, sent_at DESC);
