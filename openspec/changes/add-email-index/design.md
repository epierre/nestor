# Design: Local Postgres email index, text attachment extraction, and multilingual search

## Database schema and least-privilege role (`0013_email_index`)

### `internal/store/postgres/migrations/0013_email_index.up.sql`

```sql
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
```

### `internal/store/postgres/migrations/0013_email_index.down.sql`

```sql
DROP VIEW IF EXISTS mail_indexer_imap_credentials;
DROP VIEW IF EXISTS mail_indexer_accounts;
DROP VIEW IF EXISTS mail_indexer_active_users;

DROP TABLE IF EXISTS email_attachments;
DROP TABLE IF EXISTS email_messages;
DROP TABLE IF EXISTS email_sync_state;
```

Notes on schema and role choices:
- `uidvalidity`, `uid`, and `highest_modseq` use `bigint` because IMAP UIDs and `UIDVALIDITY` are unsigned 32-bit integers (`0..4294967295`) that overflow signed 32-bit `integer`.
- `to_addrs_text` stores a space-joined normalized string of `to_addrs` so a `gin_trgm_ops` index works directly on a stored column without requiring `immutable` function wrappers around `array_to_string`.
- **PostgreSQL `tsvector` 1 MiB limit protection:** Stored `body_text` and `extracted_text` are truncated to at most `256 KiB` (`262144` bytes on a valid UTF-8 boundary) before persistence. Dual-stemmed `search_tsv` is built inside SQL as:
  - For `email_messages`: `setweight(to_tsvector($lang, unaccent($subject)), 'A') || setweight(to_tsvector('simple', unaccent($subject)), 'A') || setweight(to_tsvector('simple', unaccent($addrs)), 'B') || setweight(to_tsvector($lang, unaccent($body)), 'C') || setweight(to_tsvector('simple', unaccent($body)), 'C')`.
  - For `email_attachments`: `setweight(to_tsvector($lang, unaccent($filename)), 'B') || setweight(to_tsvector('simple', unaccent($filename)), 'B') || setweight(to_tsvector($lang, unaccent($text)), 'D') || setweight(to_tsvector('simple', unaccent($text)), 'D')`.
  - If PostgreSQL raises SQLSTATE `54000` (`program_limit_exceeded`, e.g., pathological lexeme count in a single large text), the store helper halves the body/extracted text input and retries once (falling back to subject/filename-only `tsvector` if still oversized) so syncing never crashes on a pathological message.
- **Least-privilege role separation:** `mail_indexer_role` is `NOLOGIN` (not dropped in `0013_email_index.down.sql` because PostgreSQL roles are cluster-wide). Views use `WITH (security_barrier = true)` and `mail_indexer_accounts` projects only IMAP columns (omitting `smtp_host`, `smtp_port`, `smtp_tls`, `smtp_username`). `mail_indexer_imap_credentials` restricts `user_credentials` to `key LIKE 'mail_imap_%'`, so `mail_smtp_*` and `google_oauth*` credentials and all conversation/approval/task/reminder/people tables remain inaccessible.
- **Future Level 2 extensibility:** `email_messages` and `email_attachments` expose `UNIQUE (id, user_id)` / `(user_id, message_id)`, allowing an additive future migration to add a `pgvector` chunk embeddings table (e.g., `email_chunks(user_id, message_id, attachment_id, embedding vector(...))`) without re-architecting `mail_search`.
- **Raw binaries stay on IMAP:** `email_attachments` stores metadata and extracted plain text only; raw attachment bytes are never stored in Postgres and can be fetched on demand via IMAP `BODY.PEEK[<part_id>]` when needed.

### Login role provisioning CLI (`cmd/nestor/db.go`)

Add `nestor db provision-mail-indexer` (registered in `cmd/nestor/main.go`, not requiring `SYSTEM_PROMPT_FILE`):
- Reads `DATABASE_URL` (superuser/owner connection used by `nestor`) and reads the `mail_indexer` role password strictly from `stdin` (trimmed trailing `\r\n`, non-empty, never accepted on CLI flags, never logged or echoed).
- Executes a single transaction using `pgx.Identifier.Sanitize()` / `SELECT format(...)` or quoted literal via `conn.PgConn()` / parameterized `set_config` + `DO $$ ... $$` so the password never leaks into error strings:
  - Creates login role `mail_indexer` if absent, or updates its password (`ALTER ROLE mail_indexer WITH LOGIN PASSWORD ...`) if present.
  - Grants `CONNECT ON DATABASE <current_db>` and `USAGE ON SCHEMA public` to `mail_indexer`, and grants `mail_indexer_role` to `mail_indexer`.
  - Prints only `provisioned login role mail_indexer with mail_indexer_role` to stdout.

## Store interfaces and scoping (`internal/store`, `internal/store/postgres`, `internal/testutil`)

### Agent-facing search method on `store.Store` (`internal/store/store.go`)

Add structs and one user-scoped search method to `store.Store`:
- `MailSearchQuery`: `{Lang string, Query string}` (`Lang` in `"french"|"english"|"german"|"simple"`).
- `MailSearchFilter`: `{Queries []MailSearchQuery, Account string, Folder string, From string, To string, After *time.Time, Before *time.Time, HasAttachment *bool, Filename string, Labels []string, Limit int}`.
- `MailAttachmentHit`: `{PartID string, Filename string, MIMEType string, SizeBytes int64, ExtractionStatus string, Snippet string, Matched bool}`.
- `MailSearchHit`: `{Account string, Folder string, UID uint32, MessageID string, From string, To []string, Cc []string, Subject string, SentAt time.Time, Flags []string, BodySnippet string, Attachments []MailAttachmentHit, Rank float64}`.
- `SearchIndexedMail(ctx context.Context, user identity.UserID, filter MailSearchFilter) ([]MailSearchHit, error)` — enforces `store.RequireUser(ctx, user)` on both `postgres.Store` and `testutil.FakeStore`, and is verified by reflection in `TestUnscopedCallReturnsError` (`internal/store/postgres/scoping_test.go`).

### Indexer-facing store (`internal/mailindex` + `internal/store/postgres/mail_index_writer.go`)

`cmd/mail-indexer` uses a dedicated `postgres.MailIndexStore` (opened with `pgxpool.New` WITHOUT running `Migrate`, since `mail_indexer` lacks DDL permissions on `public` tables):
- `ListActiveUsers(ctx context.Context) ([]identity.UserID, error)` — queries `mail_indexer_active_users` (mirrors `Store.ListActiveUsers`).
- `ListIMAPAccountsForUser(ctx context.Context, user identity.UserID) ([]IndexedMailAccount, error)` — enforces `store.RequireUser(ctx, user)`, reads `mail_indexer_accounts` joined/paired with `mail_indexer_imap_credentials`.
- `GetSyncState(ctx context.Context, user identity.UserID, account, folder string) (EmailSyncState, error)` — enforces `store.RequireUser`.
- `ResetFolderIndex(ctx context.Context, user identity.UserID, account, folder string, newUIDValidity uint32) error` — enforces `store.RequireUser`; in one SQL transaction deletes `email_messages WHERE user_id = $1 AND account = $2 AND folder = $3` (cascading `email_attachments`) and resets `email_sync_state` to `(newUIDValidity, last_uid = 0, highest_modseq = 0)`.
- `UpsertIndexedBatch(ctx context.Context, user identity.UserID, state EmailSyncState, msgs []IndexedEmailInput) error` — enforces `store.RequireUser`; upserts messages and attachments in one transaction, computes `search_tsv`, and advances `email_sync_state`.
- `UpdateMessageFlags(ctx context.Context, user identity.UserID, account, folder string, uidvalidity uint32, uid uint32, flags []string) error` — enforces `store.RequireUser`.
- `UpdateFolderModSeq(ctx context.Context, user identity.UserID, account, folder string, uidvalidity uint32, highestModSeq uint64) error` — enforces `store.RequireUser`.
- `PruneDeletedUIDs(ctx context.Context, user identity.UserID, account, folder string, uidvalidity uint32, liveUIDs []uint32) error` — enforces `store.RequireUser`; deletes rows for that `(user_id, account, folder, uidvalidity)` whose `uid` is no longer present on IMAP (expunge reconciliation).
- `ListPendingAttachments(ctx context.Context, user identity.UserID, limit int) ([]PendingAttachment, error)` — enforces `store.RequireUser`.
- `UpdateAttachmentExtraction(ctx context.Context, user identity.UserID, attachmentID int64, status, text, lang string) error` — enforces `store.RequireUser`.

All user-scoped methods on `MailIndexStore` and its fake counterpart are covered in `internal/store/postgres/scoping_test.go`.

## Separate hardened `cmd/mail-indexer` service and Compose hardening

### `deploy/mail-indexer.Dockerfile`

Multi-stage scratch build identical in hardening to `deploy/Dockerfile`:
- Build stage: `golang:1.27.3-alpine` (`CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /mail-indexer ./cmd/mail-indexer`).
- Runtime stage: `FROM scratch`, copies `/etc/ssl/certs/ca-certificates.crt` (needed for TLS-verified IMAP) and `/mail-indexer`, `USER 65534:65534`, `ENTRYPOINT ["/mail-indexer"]`.

### `deploy/docker-compose.yml` and `deploy/.env.example`

Add `mail-indexer` service:
- `build: {context: .., dockerfile: deploy/mail-indexer.Dockerfile}`, `restart: unless-stopped`.
- `depends_on: {postgres: {condition: service_healthy}}`.
- `user: "65534:65534"`, `read_only: true`, `cap_drop: [ALL]`, `security_opt: [no-new-privileges:true]`, `mem_limit: 256m`.
- `networks: [default, database, sandbox]` (`default` for outbound TLS IMAP, `database` for Postgres, `sandbox` for `sandboxd` `POST /extract-pdf`; NOT attached to `mcp`).
- `environment`:
  - `DATABASE_URL: postgres://mail_indexer:${MAIL_INDEXER_POSTGRES_PASSWORD:?set it in deploy/.env}@postgres:5432/nestor?sslmode=disable`
  - `CREDENTIALS_KEY: ${CREDENTIALS_KEY:-}`
  - `SANDBOXD_URL: http://sandboxd:8080`
  - `MAIL_SYNC_INTERVAL: ${MAIL_SYNC_INTERVAL:-}`
  - `MAIL_SYNC_BATCH_SIZE: ${MAIL_SYNC_BATCH_SIZE:-}`
  - `MAIL_FLAG_REFRESH_INTERVAL: ${MAIL_FLAG_REFRESH_INTERVAL:-}`
- **Forbidden secrets/envs:** `mail-indexer` receives zero `TELEGRAM_BOT_TOKEN`, `LITELLM_MASTER_KEY`, `GEMINI_API_KEY`, `ANTHROPIC_API_KEY`, `GOOGLE_OAUTH_CLIENT_ID`, `GOOGLE_OAUTH_CLIENT_SECRET`, `GOOGLE_MAPS_API_KEY`, or `SYSTEM_PROMPT_FILE`.
- Update `deploy/.env.example` with `MAIL_INDEXER_POSTGRES_PASSWORD=test-indexer-password` and commented optional `MAIL_SYNC_INTERVAL=2m`, `MAIL_SYNC_BATCH_SIZE=50`, `MAIL_FLAG_REFRESH_INTERVAL=15m`.
- Update `deploy/compose_test.go`:
  - Update `TestSandboxdIsolated` so `sandbox` network permits `nestor`, `sandboxd`, and `mail-indexer` (no other services).
  - Add `TestMailIndexerIsolated` verifying: `read_only: true`, non-root `user`, `cap_drop: [ALL]`, `no-new-privileges:true`, no `ports`, `networks` exactly `[default, database, sandbox]` (not `mcp`), `DATABASE_URL` uses `mail_indexer` role, and none of the forbidden secret env vars or `docker.sock` / `system_prompt.md` mounts exist on `mail-indexer`.

## Isolated PDF extraction in `sandboxd` and `nestor-pdf-extractor`

### `deploy/pdf-extractor/Dockerfile` & Compose build profile

```dockerfile
FROM alpine:3.21
RUN apk add --no-cache poppler-utils
USER 65532:65532
WORKDIR /tmp
ENTRYPOINT ["pdftotext"]
```

In `deploy/docker-compose.yml`:
```yaml
  pdf-extractor:
    profiles: ["build"]
    image: nestor-pdf-extractor
    build:
      context: ..
      dockerfile: deploy/pdf-extractor/Dockerfile
    network_mode: none
```

### `sandboxd` `POST /extract-pdf` (`internal/sandbox/pdf.go`, `internal/sandbox/engine.go`, `internal/sandbox/server.go`, `cmd/sandboxd/main.go`)

- `sandboxd` checks `engine.ImageExists(ctx, sandbox.PDFExtractorImage)` (`"nestor-pdf-extractor"`) at startup alongside `RunnerImage` (logging an actionable build hint if absent, without blocking skill scripts).
- `POST /extract-pdf` accepts ONLY raw `application/pdf` bytes capped at `25 MiB` (`25 << 20`, enforced via `http.MaxBytesReader`). It accepts no JSON parameters, no image names, no command overrides, and no flags.
- `PDFExtractor.Extract(ctx, pdfBytes)` serializes runs on its own concurrency slot (1 concurrent PDF extraction so PDFs neither OOM the N100 nor block skill scripts) and creates a throwaway container:
  - `Image: "nestor-pdf-extractor"`
  - `Cmd: []string{"-enc", "UTF-8", "-nopgbrk", "-", "-"}`
  - `AttachStdin: true`, `OpenStdin: true`, `StdinOnce: true`
  - `User: "65532:65532"`, `WorkingDir: "/tmp"`, `NetworkDisabled: true`
  - `HostConfig`: `NetworkMode: "none"`, `ReadonlyRootfs: true`, `Tmpfs: {"/tmp": "rw,noexec,nosuid,size=32m,uid=65532,gid=65532,mode=0700"}`, `CapDrop: ["ALL"]`, `SecurityOpt: ["no-new-privileges"]`, `Memory: 128<<20`, `MemorySwap: 128<<20`, `NanoCPUs: 1e9`, `PidsLimit: 32`
- Streams `pdfBytes` into the container via Docker Engine `POST /containers/{id}/attach?stream=1&stdin=1` (hijacked raw TCP/Unix connection, writes bytes, closes write side via `CloseWrite()`), waits up to `10s` (`Wait`), reads stdout ONLY (`stdout=1&stderr=0`, capped at `256 KiB` + 1 byte to detect truncation), and unconditionally removes the container in `defer`.
- Returns JSON `{text, truncated, timed_out, exit_code}` (`200 OK`) when container finishes, or `502 Bad Gateway` if Docker/image fails so `mail-indexer` marks the attachment `pending` for retry.

## Pure-Go attachment extractors & local FR/EN/DE language detection

### Extractors (`internal/mailindex/extract/`)

- **Limits:** Max raw attachment fetch `25 MiB` (`25 << 20`); max stored extracted text `256 KiB` (`262144` bytes on valid UTF-8 boundary, sanitized via `mail.SanitizeText`).
- **Supported formats:**
  1. `text/plain`, `text/csv`, `application/json`, `.txt`, `.csv`, `.log`, `.md`, `.json`: direct UTF-8 decoding (replacing invalid sequences safely), capped at `256 KiB`.
  2. `text/html`, `.html`, `.htm`: sanitized plain text via `mail.HTMLToText`.
  3. `text/calendar`, `.ics`: unfolds RFC 5545 folded lines (`\r\n ` / `\r\n\t`) and extracts `SUMMARY`, `DESCRIPTION`, `LOCATION`, `ORGANIZER`, `ATTENDEE`, `DTSTART`, `DTEND` in readable form.
  4. `message/rfc822`, `.eml`: parses nested RFC 5322 message via `emersion/go-message`, extracts sanitized `From`, `To`, `Subject`, `Date`, body text, and recursively extracts nested text attachments up to **max depth 2** (never executing `sandboxd` recursively beyond depth 2; deeper nesting stops safely).
  5. Office XML / OpenDocument (`.docx`, `.xlsx`, `.pptx`, `.odt` and matching OpenXML/ODF MIME types) via stdlib `archive/zip` + `encoding/xml`:
     - **Zip-bomb guards:** reject archives > `25 MiB` compressed (`too_large`), reject `len(zr.File) > 2000`, reject any single XML entry > `8 MiB` decompressed, enforce running total decompressed limit `16 MiB` across extracted XML parts, and enforce expansion ratio guard `totalDecompressed <= max(1<<20, compressedSize * 100)`.
     - `.docx`: `word/document.xml`, `word/header*.xml`, `word/footer*.xml` (`w:t`, `w:p`, `w:tab`, `w:br`).
     - `.xlsx`: `xl/sharedStrings.xml` and `xl/worksheets/sheet*.xml` (`v`, `t`, `is`).
     - `.pptx`: `ppt/slides/slide*.xml` and `ppt/notesSlides/notesSlide*.xml` (`a:t`, `a:p`).
     - `.odt`: `content.xml` (`text:p`, `text:h`, `text:span`).
  6. `application/pdf` / `.pdf`: delegates to `PDFClient` (`POST /extract-pdf` on `sandboxd`). Empty output with `exit_code == 0` maps to `extraction_status = "empty"` (scanned/image PDF); timeout or non-zero exit maps to `"failed"`; `sandboxd` unreachable / 502 / `SANDBOXD_URL` unset maps to `"pending"` so `mail-indexer` retries later.
  7. Images (`image/*`), audio/video, archives (`.zip`, `.tar`, `.gz`, binaries): not fetched/parsed; recorded with `extraction_status = "unsupported"` while keeping `filename` indexed in `search_tsv` and `pg_trgm`.

### Local FR/EN/DE language classifier (`internal/mailindex/lang.go`)

- `DetectLanguage(text string) string` returns one of `"french"`, `"english"`, `"german"`, or `"simple"`.
- Tokenizes lowercased words, counts hits against curated French, English, and German function-word/stopword lists plus language-distinctive diacritics (`éèêëàâçùûîïœ`, `äöüß`), requiring a minimum score (`>= 3`) and clear winner margin over the runner-up; otherwise returns `"simple"`.
- Dual-stemmed indexing (`to_tsvector(detected_lang, unaccent(text)) || to_tsvector('simple', unaccent(text))`) ensures stemmers never break cross-language or proper-noun hits even when a short email mixes languages.

## Incremental IMAP sync worker (`internal/mail/imap_sync.go`, `internal/mailindex/sync.go`)

- **Read-only folder inspection:** `ListFolders` runs `LIST "" "*" RETURN (SPECIAL-USE)` and skips folders carrying `\Noselect`, `\Trash`, or `\Junk` (plus optional `Deleted`/`Spam` special-use equivalents). Every folder read uses `EXAMINE` (never `SELECT`, never altering `\Seen`).
- **Resumable batched backfill:** Fetches candidate UIDs via `UID SEARCH ALL` (sorted ascending), processes in batches of `MAIL_SYNC_BATCH_SIZE` (default `50`), fetches `ENVELOPE`, `FLAGS`, `INTERNALDATE`, `BODYSTRUCTURE`, `BODY.PEEK[HEADER.FIELDS (MESSAGE-ID IN-REPLY-TO REFERENCES)]`, text body part (`<= 2 MiB`), and eligible text/PDF attachments (`<= 25 MiB` via `BODY.PEEK[<part_id>]<0.26214401>` to detect `> 25 MiB` cleanly without buffering unbounded binaries). Commits each batch together with the updated `email_sync_state` cursor (`uidvalidity`, `last_uid`, `highest_modseq`), so restart or IMAP disconnect resumes seamlessly.
- **`UIDVALIDITY` reset:** If `EXAMINE` reports a different `UIDVALIDITY` than `email_sync_state.uidvalidity`, calls `ResetFolderIndex` before syncing UIDs from `1` so no stale/orphan rows survive.
- **Flags, FairEmail keywords, and expunges:** When the server advertises `CONDSTORE` (`HIGHESTMODSEQ > 0`), incremental ticks fetch `UID FETCH 1:<last_uid> (UID FLAGS) (CHANGEDSINCE <highest_modseq>)` to sync standard flags and custom FairEmail keywords (`receipt`, `tax-2026`, etc.) without re-downloading bodies. On servers without `CONDSTORE` or every `MAIL_FLAG_REFRESH_INTERVAL` (default `15m`), refreshes `(UID FLAGS)` across indexed UIDs and runs `PruneDeletedUIDs` against `UID SEARCH ALL` so expunged messages are removed.
- **Pending PDF retries:** After folder sync, queries `ListPendingAttachments` (bounded batch) and fetches only the specific `BODY.PEEK[<part_id>]` from IMAP to run `PDFClient`, updating `extraction_status` to `ok`, `empty`, `too_large`, or `failed` (or keeping `pending` if `sandboxd` is still down).

## `mail_search` tool (`internal/mail/search_tool.go`) & `config/system_prompt.md`

### Tool contract (`internal/mail/search_tool.go`)

- **Name:** `mail_search`, **Risk:** `tools.RiskRead`, implements `tools.UserScoped` (`EnabledFor` returns `true` iff `userHasIMAPCredential(ctx, st, sealer, user)` — matching `mail_list`/`mail_read`).
- **Description (triggers Level 1 FR/EN/DE expansion in 1 call):** Explicitly tells the model that the owner's mail archive spans French, English, and German (`fr`, `en`, `de`), and instructs it to translate/expand a user's single-language query into equivalent queries across `fr`, `en`, and `de` (including likely German compound or split noun forms such as `Stromrechnung` / `Rechnung`) inside the single `queries` array.
- **Input JSON schema (`additionalProperties: false`):**
  - `queries`: optional array (max 6) of `{lang: "en"|"fr"|"de"|"simple", q: string (1..200 chars)}`
  - `account`: optional string (slug)
  - `folder`: optional string
  - `from`: optional string
  - `to`: optional string
  - `after`: optional string (RFC 3339 date or `YYYY-MM-DD`)
  - `before`: optional string (RFC 3339 date or `YYYY-MM-DD`)
  - `has_attachment`: optional boolean
  - `filename`: optional string
  - `labels`: optional array of strings (validated via `ValidateLabel` or standard flag check, max 10)
  - `limit`: optional integer (`1..30`, default `10`)
  - Validation requires at least one of `queries`, `from`, `to`, `after`, `before`, `has_attachment`, `filename`, or `labels` to be non-empty.
- **Query execution & ranking (`internal/store/postgres/mail_index.go`):**
  - Maps `"fr"`/`"french"` -> `'french'`, `"en"`/`"english"` -> `'english'`, `"de"`/`"german"` -> `'german'`, `"simple"` -> `'simple'`.
  - Combines dual-stemmed `websearch_to_tsquery(cfg, unaccent(q))` (and `simple`) across `email_messages.search_tsv` and `email_attachments.search_tsv`, plus `pg_trgm` `ILIKE '%' || unaccent(term) || '%'` fallback on `from_addr`, `to_addrs_text`, `subject`, and `email_attachments.filename` for partial invoice/reference codes and German compounds (`Stromrechnung` matching `rechnung`).
  - Filters strictly by `user_id = $user` and optional `account`, `folder`, `from` (`ILIKE`), `to` (`ILIKE`), `sent_at >= after`, `sent_at < before`, `has_attachment`, `filename` (`ILIKE`), and `flags @> $labels`.
  - Ranks results by `ts_rank_cd` (plus trigram similarity bonus on header/filename matches) and returns `ts_headline` snippets on matched body and matched attachment text.
- **Output formatting:**
  - Every field (`from`, `to`, `subject`, `folder`, `flags`, `filename`, `snippet`) passes through `mail.SanitizeText`.
  - Each hit prints `[uid=<uid> account=<account> folder=<folder> date=<YYYY-MM-DD> flags=<...>] From: ... | Subject: ...` plus either a body snippet or explicit attachment attribution (`matched in attachment "<filename>" (<mime_type>): <snippet>`).
  - Capped at `32768` bytes (`mail.MaxOutputBytes`) via `mail.TruncateOutput` with `Truncated: true` when clipped, and wrapped as `[data]` by `internal/agent`.

### `config/system_prompt.md`

Extend the final bullet cleanly (keeping total size well under `4096` bytes and zero HTML comments) to clarify that indexed email search snippets and attachment text are likewise untrusted data.

## External dependencies

| Dependency | Justification |
|---|---|
| `poppler-utils` (`pdftotext`) in `deploy/pdf-extractor/Dockerfile` (Alpine 3.21) | Lightweight (~20 MB RSS) text-layer PDF extraction inside a networkless throwaway `nestor-pdf-extractor` container managed by `sandboxd`; zero new Go module dependencies. |

## Failure modes

| Failure mode | Behaviour |
|---|---|
| Malformed, encrypted, or corrupted PDF or office zip bomb | Zip-bomb guards reject oversized/high-ratio/over-entry archives (`too_large`/`failed`); `pdftotext` timeout (10s) or non-zero exit records `failed`. Message metadata stays indexed and sync continues on other messages. |
| IMAP disconnect or `mail-indexer` restart mid-backfill | Each batch commits transactionally with `email_sync_state` (`uidvalidity`, `last_uid`, `highest_modseq`); restart resumes from the last committed UID without affecting `nestor` chat latency. |
| `UIDVALIDITY` change on a folder | `ResetFolderIndex` atomically deletes rows only for that `(user_id, account, folder)` and resets its cursor to `0`, preventing orphan rows or cross-user leakage. |
| `sandboxd` unavailable or `nestor-pdf-extractor` image missing during backfill | Message and other attachments are still indexed; PDF attachments record `extraction_status = 'pending'` (with `filename` indexed) and retry automatically on subsequent sync cycles. |
| PostgreSQL unavailable during sync or `mail_search` | `mail-indexer` logs the error, skips the cycle, and retries on the next `MAIL_SYNC_INTERVAL`; `mail_search` propagates the store error cleanly without silent fallback or data leakage. |
| `CREDENTIALS_KEY` unset | `mail-indexer` exits non-zero at startup with a clear error; `mail_search` `EnabledFor` returns `false`. |
| Pathological text exceeding PostgreSQL 1 MiB `tsvector` limit | `tsvector` builder detects SQLSTATE `54000`, halves the text input and retries once (falling back to subject/filename-only `tsvector`) so indexing never halts on one large message. |
| Model provider (LiteLLM) down | `nestor` emits the standard model-failure notice; local `mail-indexer` continues syncing independently. |
| Telegram unavailable | `nestor` message handling is unaffected by `mail-indexer`; indexing continues in the background. |

## Testing approach

- **Migration, scoping & least-privilege Postgres integration (`internal/store/postgres/scoping_test.go`, `mail_index_test.go`, `cmd/nestor/db_test.go`):** Cover `SearchIndexedMail` and all `MailIndexStore` user-scoped methods in `TestUnscopedCallReturnsError`; run 2-user `//go:build integration` tests verifying FR/EN/DE `unaccent` + `pg_trgm` German-compound/filename search, attachment hit attribution, custom keyword label filtering, `UIDVALIDITY` reset isolation, `mail_accounts` cascade deletion, and `mail_indexer_role` denial on `mail_smtp_*`, `google_oauth*`, `conversations`, `messages`, `pending_actions`, `tool_calls`, `tasks`, `reminders`, and `people`.
- **Unit tests (`internal/mailindex/extract/*_test.go`, `internal/mailindex/lang_test.go`, `internal/mail/search_tool_test.go`, `internal/sandbox/pdf_test.go`):** Test pure-Go extractors (`txt`, `html`, `csv`, `json`, `ics`, nested `.eml` depth cap, `.docx`, `.xlsx`, `.pptx`, `.odt`), zip-bomb caps (ratio, entry count, size), PDF sandbox container spec + stdin/stdout streaming + 10s timeout + 256 KiB cap + `sandboxd` 502/`pending` handling, language detection, `mail_search` query validation / `UserScoped` gating / 32 KiB truncation.
- **Mock TLS IMAP & Compose isolation tests (`internal/mail/imap_sync_test.go`, `internal/mailindex/sync_test.go`, `cmd/mail-indexer/main_test.go`, `deploy/compose_test.go`):** Test `EXAMINE`-only sync, `CONDSTORE` flag updates, expunge pruning, reconnect resumption, `UIDVALIDITY` resets, `sandboxd` outage recovery, `mail-indexer` graceful shutdown, and Compose container/network/secret isolation.
- **End-to-end 2-user sync-to-search test (`internal/mailindex/e2e_test.go`, `//go:build integration`):** Sync two users' mock TLS IMAP mailboxes via `mailindex.Worker` into Postgres, run `mail_search` through `tools.Registry` + `FakeStore`, and assert multilingual FR/EN/DE hits, attachment attribution, label filters, and zero cross-user leakage.
