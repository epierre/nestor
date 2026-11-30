# email-index Delta Specification

## MODIFIED Requirements

### Requirement: Least-privilege mail-indexer database role
The system SHALL define a non-login role `mail_indexer_role` granted read-only access solely to security-barrier views (`mail_indexer_active_users`, `mail_indexer_accounts`, `mail_indexer_imap_credentials` filtering `key LIKE 'mail_imap_%'`), read/write access to `email_sync_state`, `email_messages`, and `email_attachments`, and `SELECT, INSERT` access (without `UPDATE` or `DELETE`) to `email_inbox_events`, and SHALL provide `nestor db provision-mail-indexer` reading the password from stdin.

#### Scenario: Indexer role reads only mail_imap_* credentials and writes only email index tables
- **WHEN** a connection authenticated as the provisioned `mail_indexer` login role queries `mail_indexer_active_users`, `mail_indexer_accounts`, and `mail_indexer_imap_credentials`, inserts or updates `email_sync_state`, `email_messages`, and `email_attachments`, and inserts into `email_inbox_events`
- **THEN** all operations succeed and `mail_indexer_imap_credentials` returns only `mail_imap_*` rows while hiding `mail_smtp_*` and `google_oauth*` credentials

#### Scenario: Indexer role is denied access to non-index tables and non-IMAP secrets
- **WHEN** a connection authenticated as `mail_indexer` attempts to `SELECT` from `user_credentials`, `mail_accounts`, `mail_send_log`, `conversations`, `messages`, `pending_actions`, `tool_calls`, `tasks`, `reminders`, or `people`
- **THEN** PostgreSQL rejects every query with a permission-denied error

#### Scenario: Indexer role is denied UPDATE or DELETE on email_inbox_events
- **WHEN** a connection authenticated as `mail_indexer` attempts to `UPDATE` or `DELETE` rows in `email_inbox_events`
- **THEN** PostgreSQL rejects the statement with a permission-denied error

#### Scenario: CLI provisions mail_indexer login role from stdin without echoing secrets
- **WHEN** an administrator pipes a password on stdin to `nestor db provision-mail-indexer` with `SYSTEM_PROMPT_FILE` unset
- **THEN** the `mail_indexer` login role is created or updated with `mail_indexer_role`, `CONNECT`, and schema `USAGE`, and neither stdout nor logs echo the password
