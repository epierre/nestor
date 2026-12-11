# email-index Specification

## Purpose
Enables Nestor to sync personal and assistant IMAP mailboxes incrementally into a user-scoped PostgreSQL full-text index with isolated text-only attachment extraction and local French/English/German search via `mail_search`, without cloud embeddings or sacrificing `nestor`'s latency and RAM budget.

## Requirements

### Requirement: User-scoped local email index schema and extensions
The system SHALL enable PostgreSQL `unaccent` and `pg_trgm` extensions and store indexed sync cursors (`email_sync_state`), messages (`email_messages`), and text-only attachment metadata and extracted text (`email_attachments`) scoped strictly by `user_id` with composite foreign keys `(message_id, user_id)`, SHALL reject any index store call lacking a matching user context via `store.RequireUser`, and SHALL cascade deletions when a `mail_accounts` row is deleted.

#### Scenario: Two users' indexed emails and attachments stay isolated
- **WHEN** user A and user B each have indexed messages and attachments in Postgres under account `"primary"` with matching subjects or filenames
- **THEN** any search, sync-state read, or pending-attachment query for user A returns only user A's rows and never leaks user B's messages, flags, or attachment snippets

#### Scenario: Unscoped email index store calls are rejected
- **WHEN** any user-scoped index or search method on `postgres.Store`, `postgres.MailIndexStore`, or test fakes is called with an empty context or a context carrying a different user ID than the `user` argument
- **THEN** it returns `identity.ErrNoUser` or `store.ErrUserMismatch` without executing any database query or mutation

#### Scenario: Deleting a mail account cascades its indexed email rows
- **WHEN** `DeleteMailAccount` removes user A's account `"primary"`
- **THEN** user A's `email_sync_state`, `email_messages`, and `email_attachments` rows for `"primary"` are deleted automatically while user B's rows remain intact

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

### Requirement: Hardened mail-indexer Compose service
The system SHALL run `cmd/mail-indexer` in its own Compose service configured with `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`, a non-root user, bounded memory, and ONLY `DATABASE_URL` (for `mail_indexer`), `CREDENTIALS_KEY`, `SANDBOXD_URL`, and non-secret sync tuning environment variables, on the `default`, `database`, and `sandbox` networks without attaching to `mcp` or mounting the Docker socket or `system_prompt.md`.

#### Scenario: Hardened mail-indexer receives no chat, LLM, OAuth, or SMTP secrets
- **WHEN** `deploy/docker-compose.yml` is inspected and validated with `docker compose --env-file deploy/.env.example -f deploy/docker-compose.yml config`
- **THEN** `mail-indexer` has `read_only: true`, non-root `user`, `cap_drop: [ALL]`, `no-new-privileges:true`, no published ports, networks `[default, database, sandbox]` (not `mcp`), `DATABASE_URL` using the `mail_indexer` role, and zero `TELEGRAM_BOT_TOKEN`, `LITELLM_MASTER_KEY`, `GEMINI_API_KEY`, `ANTHROPIC_API_KEY`, `GOOGLE_OAUTH_CLIENT_*`, `GOOGLE_MAPS_API_KEY`, or `SYSTEM_PROMPT_FILE` environment variables

### Requirement: Incremental IMAP sync with flag tracking and UIDVALIDITY recovery
The system SHALL discover folders via `EXAMINE` (skipping `\Noselect`, `\Trash`, and `\Junk` without altering `\Seen`), persist `(user_id, account, folder)` cursors per batch for resumable backfill, handle `UIDVALIDITY` resets atomically without orphan rows, and synchronize flags, FairEmail keywords, and expunges via `CONDSTORE` or periodic refresh.

#### Scenario: Batched initial backfill resumes cleanly without modifying Seen
- **WHEN** `mail-indexer` syncs a folder containing unread messages and stops or disconnects after committing batch 1, then runs again
- **THEN** all unread messages keep `\Seen` unset on IMAP, and the second run resumes strictly from `last_uid + 1` without duplicating already indexed messages

#### Scenario: UIDVALIDITY change re-indexes only the affected folder cleanly
- **WHEN** an IMAP folder's `UIDVALIDITY` changes between sync cycles for user A's `"INBOX"`
- **THEN** `mail-indexer` atomically removes user A's prior indexed messages and attachments for that account and folder, resets the cursor to the new `UIDVALIDITY`, and re-indexes the folder without affecting other folders, accounts, or user B

#### Scenario: Custom IMAP keywords and expunged messages stay synchronized
- **WHEN** a custom FairEmail keyword such as `tax-2026` is added or removed on an indexed UID or a message is expunged from the folder
- **THEN** the next `CONDSTORE` or periodic flag refresh updates `email_messages.flags` in PostgreSQL and prunes the expunged UID's row

### Requirement: Safe text-only attachment extraction
The system SHALL keep raw attachment binaries on IMAP, SHALL extract text in pure Go for text, HTML, CSV, JSON, ICS, nested EML (max depth 2), and Office XML/ODT formats with zip-bomb guards using encoding-aware `BODYSTRUCTURE` size checks (`<= 38 MiB` wire hint, enforcing `<= 25 MiB` strictly on decoded binary bytes with encoding-aware IMAP `wireCap` bounds), SHALL extract text-layer PDFs (`<= 25 MiB` decoded) exclusively via `sandboxd`'s isolated `pdftotext` endpoint with `X-Request-Id` and `X-Caller` telemetry, SHALL record `content_sha256` and `text_truncated` on `email_attachments`, and SHALL record `empty` or `unsupported` for scanned PDFs and binary attachments with filenames indexed.

#### Scenario: Pure-Go extractors index text and Office/ICS/EML attachments without storing binaries
- **WHEN** `mail-indexer` syncs an email with `.txt`, `.html`, `.csv`, `.json`, `.ics`, nested `.eml`, `.docx`, `.xlsx`, `.pptx`, and `.odt` attachments
- **THEN** extracted sanitized plain text (capped at 256 KiB per attachment, with `text_truncated` set when clipped) and decoded-payload `content_sha256` are indexed in `email_attachments`, raw attachment bytes are not stored in PostgreSQL, and nested `.eml` recursion stops at depth 2

#### Scenario: Zip bombs, oversized files, malformed payloads, and unsupported binaries do not halt sync
- **WHEN** a message includes an Office zip bomb exceeding the entry-count or compression-ratio guard, a corrupted archive, an attachment larger than 25 MiB decoded, or a PNG image attachment
- **THEN** the attachment records `too_large`, `failed`, or `unsupported` with its `filename` still indexed, and `mail-indexer` continues syncing the remaining attachments and messages

#### Scenario: Text-layer PDF uses isolated sandboxd and retries when sandboxd is unavailable
- **WHEN** `mail-indexer` encounters a text-layer PDF attachment while `sandboxd` is temporarily unreachable, and `sandboxd` recovers on a later cycle
- **THEN** the attachment is first saved as `extraction_status = 'pending'` (with `filename` indexed) without failing message sync, and on the subsequent cycle `mail-indexer` extracts the PDF text via `sandboxd` `POST /extract-pdf` (sending `X-Request-Id` and `X-Caller: mail-indexer`) and updates `extraction_status = 'ok'`

#### Scenario: Scanned PDF with zero text records empty with filename indexed
- **WHEN** `sandboxd` returns exit code 0 and empty stdout text for a scanned image-only PDF named `scan_reçu_2026.pdf`
- **THEN** `email_attachments` stores `extraction_status = 'empty'` and `filename = 'scan_reçu_2026.pdf'` remains searchable via `search_tsv` and `pg_trgm`

#### Scenario: Near-25 MiB base64 PDF is extracted rather than prematurely rejected or truncated
- **WHEN** a message carries a `24.5 MiB` decoded PDF whose RFC 2045 base64 `BODYSTRUCTURE` size is `~33.5 MiB`
- **THEN** `ShouldFetch` permits fetching, `fetchPartOnClient` fetches the full base64 payload without mid-stream `wireCap` clipping, and `mail-indexer` records `content_sha256` and extracts its text via `sandboxd`

### Requirement: Multilingual FR/EN/DE local mail search tool
The system SHALL register a read-only (`risk: read`) `tools.UserScoped` `mail_search` tool enabled only for users with a decryptable `mail_imap_*` credential, supporting multi-language `queries` (`fr`, `en`, `de`, `simple`) and structured filters over local PostgreSQL `tsvector` (`unaccent` + dual stemming), `pg_trgm`, and `flags`, returning sanitized snippets with `uidvalidity` and per-attachment `part_id`, `size_bytes`, and attribution capped at 32 KiB as `[data]`.

#### Scenario: mail_search is user-scoped and hidden from unconfigured users
- **WHEN** user A has a configured `mail_imap_primary` credential and user B has no mail credentials
- **THEN** `mail_search.EnabledFor` returns `true` for user A and `false` for user B, and calling `mail_search` for user A never returns user B's indexed messages

#### Scenario: Multilingual FR/EN/DE search matches accents, German compounds, and attachments in one call
- **WHEN** user A's archive contains a French email mentioning `"électricité"`, an English email with a `.docx` attachment mentioning `"electricity invoice"`, and a German PDF attachment named `"Stromrechnung_2025.pdf"` containing `"Jahresabrechnung"`, and `mail_search` is called with `queries` covering `fr`, `en`, and `de` terms (e.g. `electricite`, `electricity`, `strom`, `rechnung`)
- **THEN** `mail_search` returns ranked matches across all three languages via `unaccent` and `pg_trgm`, includes `uidvalidity`, `part_id`, and `size_bytes`, attributes the attachment hits explicitly as `matched in attachment "<filename>"`, and caps the sanitized `[data]` output at 32 KiB on a UTF-8 rune boundary

#### Scenario: Filtering by custom IMAP keyword labels and structured filters
- **WHEN** `mail_search` is called with `labels: ["tax-2026"]`, `has_attachment: true`, and a date window `after` / `before`
- **THEN** only user A's indexed messages carrying all requested labels, matching the date window, and having attachments are returned
