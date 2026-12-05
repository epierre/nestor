CREATE TABLE mail_accounts (
    user_id            bigint NOT NULL REFERENCES users (id),
    account            text NOT NULL CHECK (char_length(account) BETWEEN 1 AND 32 AND account ~ '^[a-z0-9][a-z0-9_-]*$'),
    role               text NOT NULL CHECK (role IN ('personal', 'assistant')),
    address            text NOT NULL CHECK (char_length(address) BETWEEN 3 AND 254),
    display_name       text NOT NULL DEFAULT '' CHECK (char_length(display_name) <= 200),
    provider           text NOT NULL DEFAULT 'imap_smtp' CHECK (provider IN ('imap_smtp')),
    imap_host          text NOT NULL CHECK (char_length(imap_host) BETWEEN 1 AND 253),
    imap_port          integer NOT NULL CHECK (imap_port BETWEEN 1 AND 65535),
    imap_username      text NOT NULL CHECK (char_length(imap_username) BETWEEN 1 AND 254),
    smtp_host          text NOT NULL DEFAULT '' CHECK (char_length(smtp_host) <= 253),
    smtp_port          integer NOT NULL DEFAULT 465 CHECK (smtp_port BETWEEN 1 AND 65535),
    smtp_tls           text NOT NULL DEFAULT 'implicit' CHECK (smtp_tls IN ('implicit', 'starttls')),
    smtp_username      text NOT NULL DEFAULT '' CHECK (char_length(smtp_username) <= 254),
    max_sends_per_hour integer NOT NULL DEFAULT 10 CHECK (max_sends_per_hour BETWEEN 1 AND 1000),
    max_sends_per_day  integer NOT NULL DEFAULT 20 CHECK (max_sends_per_day BETWEEN 1 AND 10000),
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, account)
);

CREATE TABLE mail_send_log (
    id      bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id bigint NOT NULL,
    account text NOT NULL,
    sent_at timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (user_id, account) REFERENCES mail_accounts (user_id, account) ON DELETE CASCADE
);

CREATE INDEX mail_send_log_user_account_sent_at ON mail_send_log (user_id, account, sent_at DESC);
