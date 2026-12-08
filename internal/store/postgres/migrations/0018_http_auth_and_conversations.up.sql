CREATE TABLE web_credentials (
    user_id       bigint PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    login_name    text NOT NULL
                  CHECK (login_name ~ '^[a-z0-9._-]{3,64}$'),
    password_hash text NOT NULL
                  CHECK (char_length(password_hash) BETWEEN 32 AND 512),
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    disabled_at   timestamptz,
    UNIQUE (login_name)
);

CREATE TABLE http_sessions (
    token_hash   bytea PRIMARY KEY CHECK (octet_length(token_hash) = 32),
    user_id      bigint NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    last_seen_at timestamptz NOT NULL DEFAULT now()
);

-- Foreign-key and expiry indexes for CASCADE/revocation and background sweeps.
CREATE INDEX http_sessions_user_id_idx ON http_sessions (user_id);
CREATE INDEX http_sessions_expires_at_idx ON http_sessions (expires_at);

-- Partial index covering owner conversation listing across open and closed Telegram + email rows.
CREATE INDEX conversations_owner_user_id_idx
    ON conversations (user_id, id DESC)
    WHERE channel IN ('telegram', 'email');

-- Partial indexes supporting read-time email thread subject lookup by thread_key.
CREATE INDEX email_messages_user_msg_id_idx
    ON email_messages (user_id, message_id)
    WHERE message_id <> '';

CREATE INDEX email_messages_user_in_reply_to_idx
    ON email_messages (user_id, in_reply_to)
    WHERE in_reply_to <> '';

REVOKE ALL ON TABLE web_credentials, http_sessions FROM PUBLIC;
