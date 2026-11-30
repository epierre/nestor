# Add local Postgres email index, text attachment extraction, and multilingual search

## Why

Slice 1 (`add-email-core`) gave Nestor live IMAP reading, keyword labelling, threaded draft composition, and approval-gated SMTP sending, but `mail_list` and `mail_read` only inspect recent headers or one UID at a time on the remote IMAP server. Searching across an owner's ~3 GB Migadu archive (messages and text-bearing attachments across French, English, and German) directly over IMAP is slow, misses text inside PDFs and Office/calendar/nested email attachments, and cannot rank multilingual hits across subjects, headers, bodies, and attachments in a single tool call.

To keep personal data strictly on the host (Constitution Principle #4) while respecting the Intel N100 Compose host's ~4 GB RAM budget and protecting `nestor`'s 256 MB RAM and <10s Telegram reply latency:
- Indexing runs 100% locally inside the existing `pgvector/pgvector:0.8.6-pg17` PostgreSQL container (Level 1: LLM single-call FR/EN/DE query expansion + PostgreSQL `tsvector` + `unaccent` + `pg_trgm`), with zero cloud embedding calls and no Java/Apache Tika or Proton Mail Bridge containers.
- Untrusted MIME/Office/PDF parsing and incremental IMAP backfill run inside a dedicated, hardened `cmd/mail-indexer` Go service (~20–30 MB idle RSS) with a least-privilege PostgreSQL role that has zero access to Telegram, LLM, Google OAuth, or SMTP secrets, and delegates PDF `pdftotext` extraction to an isolated networkless throwaway container via `sandboxd`.

## What changes

- **PostgreSQL schema & least-privilege role (`internal/store/postgres/migrations/0013_email_index.{up,down}.sql`, `cmd/nestor/db.go`):**
  - Enable PostgreSQL built-in extensions `unaccent` and `pg_trgm`.
  - Add user-scoped `email_sync_state` (`(user_id, account, folder)` primary key, `uidvalidity`, `last_uid`, `highest_modseq`, `last_synced_at`), `email_messages` (with `UNIQUE (id, user_id)` for composite child FKs, `UNIQUE (user_id, account, folder, uidvalidity, uid)`, `flags text[]` GIN index, dual-stemmed `search_tsv` GIN index, and `pg_trgm` GIN indexes on `from_addr`, `to_addrs_text`, `subject`), and `email_attachments` (composite FK `(message_id, user_id)` referencing `email_messages` `ON DELETE CASCADE`, `extraction_status` in `pending|ok|empty|unsupported|too_large|failed`, `search_tsv` GIN index, `filename` `pg_trgm` GIN index, and partial `pending` index).
  - Create NOLOGIN role `mail_indexer_role` with security-barrier views (`mail_indexer_active_users`, `mail_indexer_accounts`, `mail_indexer_imap_credentials` filtering `key LIKE 'mail_imap_%'`) and read/write grants strictly on `email_sync_state`, `email_messages`, and `email_attachments` (zero access to `conversations`, `messages`, `pending_actions`, `tool_calls`, `tasks`, `reminders`, `people`, `mail_send_log`, `mail_smtp_*`, or `google_oauth*`).
  - Add `nestor db provision-mail-indexer` CLI subcommand reading the role password from stdin (never flags or logs) to create/update login role `mail_indexer` inheriting `mail_indexer_role`.
- **Separate hardened `cmd/mail-indexer` service (`cmd/mail-indexer/`, `deploy/mail-indexer.Dockerfile`, `deploy/docker-compose.yml`, `deploy/.env.example`, `deploy/compose_test.go`):**
  - Run incremental IMAP sync and attachment extraction in a dedicated scratch Go container (`read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`, `user: "65534:65534"`, `mem_limit: 256m`, attached to `default`, `database`, and `sandbox` networks; NOT attached to `mcp`).
  - Pass ONLY `DATABASE_URL` (for the least-privilege `mail_indexer` role), `CREDENTIALS_KEY`, `SANDBOXD_URL`, and non-secret sync tuning environment variables (`MAIL_SYNC_INTERVAL`, `MAIL_SYNC_BATCH_SIZE`, `MAIL_FLAG_REFRESH_INTERVAL`), with zero `TELEGRAM_BOT_TOKEN`, `LITELLM_MASTER_KEY`, `GOOGLE_OAUTH_CLIENT_*`, `GOOGLE_MAPS_API_KEY`, or SMTP credentials.
- **Incremental IMAP sync worker (`internal/mail/imap_sync.go`, `internal/mailindex/sync.go`):**
  - Enumerate active users via `mail_indexer_active_users`, discover folders skipping `\Noselect`, `\Trash`, and `\Junk`, open folders read-only (`EXAMINE`, never modifying `\Seen`), and persist `(user_id, account, folder)` cursors (`uidvalidity`, `last_uid`, `highest_modseq`) per batch for resumable ~3 GB backfill.
  - Handle `UIDVALIDITY` resets transactionally per `(user_id, account, folder)` without leaving orphan rows or leaking across users, keep standard flags and FairEmail custom keywords synced via `CONDSTORE` (`CHANGEDSINCE`) or periodic flag/expunge refresh, and retry `pending` PDF extractions.
- **Safe text-only attachment extraction & isolated PDF sandbox (`internal/mailindex/extract/`, `internal/sandbox/pdf.go`, `cmd/sandboxd/main.go`, `deploy/pdf-extractor/Dockerfile`):**
  - Keep raw attachment binaries on IMAP (never stored in Postgres; fetched via `BODY.PEEK[<part_id>]` during sync).
  - Pure-Go extractors inside `mail-indexer` handle `text/plain`, `text/html` (via `mail.HTMLToText`), `text/csv`, `application/json`, `text/calendar` (`.ics`), nested `message/rfc822` (`.eml`, bounded recursion depth 2), and Office XML / OpenDocument (`.docx`, `.xlsx`, `.pptx`, `.odt` via stdlib `archive/zip` + `encoding/xml` with strict compressed-size, entry-count, decompressed-size, and compression-ratio zip-bomb guards).
  - Text-layer PDFs (`<= 25 MiB`) run `pdftotext` inside a networkless throwaway `nestor-pdf-extractor` container via a fixed `POST /extract-pdf` endpoint on `sandboxd` (stdin streaming, stdout-only capture, 10s timeout, 128 MiB memory cap, 256 KiB output cap). Scanned/image PDFs with zero text and unsupported binary types record `empty` or `unsupported` while keeping their filenames indexed.
- **Local FR/EN/DE language detection & `mail_search` tool (`internal/mailindex/lang.go`, `internal/mail/search_tool.go`, `internal/store/postgres/mail_index.go`, `cmd/nestor/main.go`, `config/system_prompt.md`):**
  - Classify message and attachment text locally (`french`, `english`, `german`, or `simple` fallback) and store dual-stemmed `tsvector` (`to_tsvector(detected_lang, unaccent(text)) || to_tsvector('simple', unaccent(text))`).
  - Register a read-only (`risk: read`) `UserScoped` `mail_search` tool in `nestor` whose description informs the model of the user's FR/EN/DE mail languages so the model expands single-language queries into multilingual terms (including common German compound variants) in one tool call.
  - Support `queries: [{lang, q}]` plus structured filters (`account`, `folder`, `from`, `to`, `after`, `before`, `has_attachment`, `filename`, `labels`, `limit`), rank via `ts_rank_cd` + `pg_trgm`, sanitize all fields and `ts_headline` snippets, attribute attachment hits explicitly (`matched in attachment "<filename>"`), cap output at 32 KiB on a UTF-8 rune boundary, and return results strictly as `[data]`.
  - Update `config/system_prompt.md` concisely to cover indexed email and attachment snippets under untrusted email data (staying `<= 4096` bytes).

## Capabilities

- `email-index` (new)
- `tool-registry` (modified)
- `skills` (modified)

## Constitution principles touched

- **2. Untrusted content:** Untrusted MIME/Office/PDF parsing is isolated in `mail-indexer` and networkless `nestor-pdf-extractor` throwaway containers, and indexed snippets/filenames returned by `mail_search` are sanitized and delivered to the model solely as `[data]`-marked `RoleTool` messages.
- **4. Personal data stays on the host:** Zero cloud embedding or external indexing APIs are called; language detection, `tsvector` stemming, `unaccent`, `pg_trgm`, and `mail_search` run 100% locally in PostgreSQL on the host.
- **5. Everything is observable:** Every `mail_search` tool call is logged in `tool_calls` with user ID, conversation ID, arguments, risk level, status, and latency, and `mail-indexer` emits structured `log/slog` logs for sync progress, cursor updates, and extraction failures without logging secrets or message bodies.
- **6. User-scoped by design:** All `email_sync_state`, `email_messages`, and `email_attachments` rows are scoped by `user_id` with composite foreign keys `(message_id, user_id)`, every store method enforces `store.RequireUser(ctx, user)`, `mail_search` implements `tools.UserScoped` without accepting `user_id` in arguments, and two-user PostgreSQL integration tests verify strict isolation.
- **7. Secrets never live in the repo:** `mail-indexer` connects with a least-privilege PostgreSQL role (`mail_indexer_role`) restricted to `mail_imap_*` credentials and `email_*` tables, receives zero Telegram/LLM/OAuth/SMTP secrets, and `nestor db provision-mail-indexer` reads the role password strictly from stdin.
- **8. Small, reversible steps:** Delivers local sync, text attachment extraction, and FR/EN/DE search in one additive, reversible SQL migration (`0013`) and separate worker service without altering live IMAP/SMTP behaviour or adding real-time `IDLE`/auto-reply loops.

## Non-goals

- No OCR or vision-based extraction of scanned PDFs or image attachments.
- No `pgvector` chunk embeddings in this slice (Level 2 semantic recall is deferred unless needed later; the schema allows additive embedding tables/columns later without re-architecting `mail_search`).
- No cloud embedding API calls (violates Constitution Principle #4).
- No Apache Tika/JVM or Proton Mail Bridge container (only the lightweight hardened Go `mail-indexer` service, ~20–30 MB idle RSS, plus Alpine `poppler-utils` inside throwaway `nestor-pdf-extractor` containers).
- No IMAP `IDLE` real-time push, `nestor@` owner intake loop, or trusted-contact delegation (deferred to Slices 3–4: `add-email-owner-intake` and `add-email-trusted-delegation`).
- No storing raw attachment binaries in PostgreSQL (raw binaries remain on IMAP and are never mirrored in DB).

## Impact

- Packages/files to add or modify:
  - `internal/store/postgres/migrations/0013_email_index.{up,down}.sql` (new)
  - `internal/store/store.go`, `internal/store/postgres/mail_index.go` (new), `internal/store/postgres/mail_index_writer.go` (new), `internal/store/postgres/mail_index_test.go` (new), `internal/store/postgres/scoping_test.go`
  - `internal/testutil/mail_index_fake.go` (new), `internal/testutil/fakes_test.go`
  - `cmd/nestor/db.go` (new), `cmd/nestor/db_test.go` (new), `cmd/nestor/main.go`, `cmd/nestor/main_test.go`
  - `internal/mail/imap_sync.go` (new), `internal/mail/imap_sync_test.go` (new), `internal/mail/search_tool.go` (new), `internal/mail/search_tool_test.go` (new), `internal/mail/tools.go`
  - `internal/mailindex/` (`lang.go`, `lang_test.go`, `sync.go`, `sync_test.go`, `e2e_test.go`, `extract/{extract.go,office.go,ics_eml.go,pdf_client.go,extract_test.go,pdf_client_test.go}`, new)
  - `internal/sandbox/` (`engine.go`, `pdf.go` new, `pdf_test.go` new, `server.go`, `server_test.go`), `cmd/sandboxd/main.go`
  - `cmd/mail-indexer/` (`main.go`, `main_test.go`, new)
  - `deploy/mail-indexer.Dockerfile` (new), `deploy/pdf-extractor/Dockerfile` (new), `deploy/docker-compose.yml`, `deploy/.env.example`, `deploy/compose_test.go`
  - `config/system_prompt.md`
- New external Go dependencies: none (reuses `go-imap/v2`, `go-message`, `golang.org/x/net`, `pgx/v5`, and Go stdlib).
- New container image dependency: Alpine `poppler-utils` (`pdftotext`) inside the `build`-profile `nestor-pdf-extractor` image started solely by `sandboxd` with `network_mode: none`.
- One additive reversible SQL migration (`0013_email_index`) and one new required Compose variable (`MAIL_INDEXER_POSTGRES_PASSWORD`) plus optional non-secret sync tuning variables (`MAIL_SYNC_INTERVAL`, `MAIL_SYNC_BATCH_SIZE`, `MAIL_FLAG_REFRESH_INTERVAL`).
