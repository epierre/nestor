CREATE EXTENSION IF NOT EXISTS unaccent;
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE TABLE email_sync_state (
    user_id        bigint NOT NULL REFERENCES users (id),
    account        text NOT NULL,
    folder         text NOT NULL CHECK (char_length(folder) BETWEEN 1 AND 512),
    uidvalidity    bigint NOT NULL CHECK (uidvalidity >= 0),
    last_uid       bigint NOT NULL DEFAULT 0 CHECK (last_uid >= 0),
    highest_modseq bigint NOT NULL DEFAULT 0 CHECK (highest_modseq >= 0),
    last_synced_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, account, folder),
    FOREIGN KEY (user_id, account) REFERENCES mail_accounts (user_id, account) ON DELETE CASCADE
);

CREATE TABLE email_messages (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id        bigint NOT NULL,
    account        text NOT NULL,
    folder         text NOT NULL CHECK (char_length(folder) BETWEEN 1 AND 512),
    uidvalidity    bigint NOT NULL CHECK (uidvalidity >= 0),
    uid            bigint NOT NULL CHECK (uid >= 1),
    message_id     text NOT NULL DEFAULT '',
    in_reply_to    text NOT NULL DEFAULT '',
    references_ids text[] NOT NULL DEFAULT '{}',
    from_addr      text NOT NULL DEFAULT '',
    to_addrs       text[] NOT NULL DEFAULT '{}',
    to_addrs_text  text NOT NULL DEFAULT '',
    cc_addrs       text[] NOT NULL DEFAULT '{}',
    subject        text NOT NULL DEFAULT '',
    sent_at        timestamptz NOT NULL,
    flags          text[] NOT NULL DEFAULT '{}',
    body_text      text NOT NULL DEFAULT '',
    detected_lang  text NOT NULL DEFAULT 'simple' CHECK (detected_lang IN ('french', 'english', 'german', 'simple')),
    search_tsv     tsvector NOT NULL DEFAULT ''::tsvector,
    indexed_at     timestamptz NOT NULL DEFAULT now(),
    UNIQUE (id, user_id),
    UNIQUE (user_id, account, folder, uidvalidity, uid),
    FOREIGN KEY (user_id, account) REFERENCES mail_accounts (user_id, account) ON DELETE CASCADE
);

CREATE INDEX email_messages_user_sent_at ON email_messages (user_id, sent_at DESC, id DESC);
CREATE INDEX email_messages_flags_gin ON email_messages USING gin (flags);
CREATE INDEX email_messages_search_tsv_gin ON email_messages USING gin (search_tsv);
CREATE INDEX email_messages_from_trgm ON email_messages USING gin (from_addr gin_trgm_ops);
CREATE INDEX email_messages_to_trgm ON email_messages USING gin (to_addrs_text gin_trgm_ops);
CREATE INDEX email_messages_subject_trgm ON email_messages USING gin (subject gin_trgm_ops);

CREATE TABLE email_attachments (
    id                bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id           bigint NOT NULL,
    message_id        bigint NOT NULL,
    part_id           text NOT NULL CHECK (char_length(part_id) BETWEEN 1 AND 128),
    filename          text NOT NULL DEFAULT '',
    mime_type         text NOT NULL DEFAULT '',
    size_bytes        bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    extraction_status text NOT NULL CHECK (extraction_status IN ('pending', 'ok', 'empty', 'unsupported', 'too_large', 'failed')),
    extracted_text    text NOT NULL DEFAULT '',
    detected_lang     text NOT NULL DEFAULT 'simple' CHECK (detected_lang IN ('french', 'english', 'german', 'simple')),
    search_tsv        tsvector NOT NULL DEFAULT ''::tsvector,
    updated_at        timestamptz NOT NULL DEFAULT now(),
    UNIQUE (user_id, message_id, part_id),
    FOREIGN KEY (message_id, user_id) REFERENCES email_messages (id, user_id) ON DELETE CASCADE
);

CREATE INDEX email_attachments_user_message ON email_attachments (user_id, message_id);
CREATE INDEX email_attachments_search_tsv_gin ON email_attachments USING gin (search_tsv);
CREATE INDEX email_attachments_filename_trgm ON email_attachments USING gin (filename gin_trgm_ops);
CREATE INDEX email_attachments_pending_idx ON email_attachments (user_id, id) WHERE extraction_status = 'pending';

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mail_indexer_role') THEN
        CREATE ROLE mail_indexer_role NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT;
    END IF;
END
$$;

CREATE VIEW mail_indexer_active_users WITH (security_barrier = true) AS
SELECT u.id AS user_id
FROM users u
WHERE u.disabled_at IS NULL
  AND EXISTS (
      SELECT 1 FROM user_identities i
      WHERE i.user_id = u.id AND i.disabled_at IS NULL
  );

CREATE VIEW mail_indexer_accounts WITH (security_barrier = true) AS
SELECT user_id, account, role, address, display_name, provider, imap_host, imap_port, imap_username
FROM mail_accounts;

CREATE VIEW mail_indexer_imap_credentials WITH (security_barrier = true) AS
SELECT user_id, key, ciphertext, nonce, updated_at
FROM user_credentials
WHERE key LIKE 'mail_imap_%';

REVOKE ALL ON mail_indexer_active_users, mail_indexer_accounts, mail_indexer_imap_credentials FROM PUBLIC;
REVOKE ALL ON email_sync_state, email_messages, email_attachments FROM PUBLIC;

GRANT SELECT ON mail_indexer_active_users, mail_indexer_accounts, mail_indexer_imap_credentials TO mail_indexer_role;
GRANT SELECT, INSERT, UPDATE, DELETE ON email_sync_state, email_messages, email_attachments TO mail_indexer_role;
GRANT USAGE, SELECT ON SEQUENCE email_messages_id_seq, email_attachments_id_seq TO mail_indexer_role;
