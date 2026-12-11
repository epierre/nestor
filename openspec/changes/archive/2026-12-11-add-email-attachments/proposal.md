# Add on-demand email attachment reading and multipart re-attachment

## Why

Nestor already extracts up to 256 KiB of text from email attachments during background `mail-indexer` sync and owner-forwarded `nestor@` intake, yet interactive turns in Telegram and the Web UI (`'telegram'` and `'app'`) cannot access full attachment text on demand: `mail_search` returns at most two 25-word highlight fragments when a search term matches, and `mail_read` outputs only attachment metadata (`part_id`, `filename`, `mime_type`, `size_bytes`). Meanwhile, `ComposeMessage`, `mail_create_draft`, and `mail_send` emit single-part `text/plain` messages only, preventing Nestor from attaching existing email MIME parts to drafts or approved emails.

Delivering both capabilities end to end without violating memory, timeout, approval, or loop boundaries also requires four architectural fixes: streaming `sandboxd` `POST /extract-pdf` after slot acquisition (eliminating pre-slot `io.ReadAll` OOM spikes alongside increased `nestor` and `sandboxd` memory limits), proposal-time `bound_json` attachment identity binding in `internal/approval`, asynchronous `mail_send` execution outside Telegram's single-threaded `getUpdates` poll loop, and raising `defaultMaxLoopIterations` from `8` to `32` for owner turns while keeping Tier 2 external delegation capped at `8`.

## What changes

- **PostgreSQL schema & store (`internal/store/postgres/migrations/0020_email_attachment_approvals.{up,down}.sql`, `internal/store/store.go`, `internal/store/postgres/{store,mail_index,mail_index_writer,mail_intake}.go`, `internal/store/postgres/{store,scoping,mail_index}_test.go`, `internal/testutil/fakes.go`):**
  - Add nullable `bound_json json` to `pending_actions` so proposal-time server-resolved attachment identity bytes are preserved verbatim for `ArgsHash` without altering `args_json` or breaking pre-upgrade `bound_json IS NULL` rows.
  - Add `content_sha256 text NOT NULL DEFAULT ''` and `text_truncated boolean NOT NULL DEFAULT false` to `email_attachments` (preserving all `mail_indexer_role` grants and providing a reversible `down.sql`).
  - Expose `UIDValidity` on `MailSearchHit` and `IndexedEmailDetail` / `SearchIndexedMail`, add `store.RequireUser`-enforced `GetIndexedAttachment` and `GetIndexedMessageAttachmentMeta` read helpers, update `UpsertIndexedBatch` / `UpdateAttachmentExtraction` to store `content_sha256` and `text_truncated`, and cover all new store methods in `TestUnscopedCallReturnsError` and `FakeStore`.
- **Leaf `internal/mailtext` & streaming `sandboxd` PDF extraction (`internal/mailtext/`, `internal/mail/mime.go`, `internal/mailindex/extract/`, `internal/mailindex/`, `internal/sandbox/`, `cmd/sandboxd/main.go`, `cmd/mail-indexer/main.go`):**
  - Extract `SanitizeText`, `HTMLToText`, and `TruncateOutput` into dependency-free leaf package `internal/mailtext` (re-exporting aliases in `internal/mail/mime.go`) so `internal/mail` and `internal/mailindex/extract` share extractors without a Go import cycle.
  - Update `sandboxd` `POST /extract-pdf` (`internal/sandbox/{server,pdf}.go`) to acquire `PDFExtractor.slot` before streaming `http.MaxBytesReader(..., MaxPDFBytes)` directly into Docker `AttachStdin` (removing pre-slot full-body `io.ReadAll` buffering), return `400` on empty PDFs and `413` over `25 MiB`, propagate `X-Request-Id` and `X-Caller`, enable `obs.NewHandler` in `cmd/sandboxd` and `cmd/mail-indexer`, and log content-free `queue_wait_ms`, `input_bytes`, and `oom_killed` (`exit_code == 137`) telemetry.
  - Fix `extract.ShouldFetch` to evaluate encoded `BODYSTRUCTURE` size against an encoding-aware wire hint (`<= 38 MiB` wire hint, enforcing `25 MiB` strictly on decoded bytes), compute SHA-256 digests on fetched attachment payloads in `mailindex.Worker`, and record `text_truncated` when `extracted_text` hits `256 KiB`.
- **Unified IMAP `BODYSTRUCTURE`, `wireCap` fix, `2m` transfer deadlines & locator outputs (`internal/mail/{provider,imap_smtp,imap_sync,tools,search_tool}.go`, `internal/mailintake/parse.go`, `internal/testutil/fakes.go`):**
  - Unify `inspectBodyStructure` and `inspectSyncBodyStructure` into one attachment walker (consistently classifying `message/rfc822`, named attachments, and inline non-body named parts).
  - Add `FetchAttachment` (and folder-batched fetch) plus `MessageDetail.UIDValidity` on `mail.Provider`, validating that `part_id` belongs to an attachment part (`ErrAttachmentNotFound`), verifying optional `UIDValidity`, fixing `fetchPartOnClient` `wireCap` for RFC 2045 base64 CRLFs (~35–38 MiB) and `quoted-printable` (`<= 3x`) up to `25 MiB` decoded raw bytes, and splitting `20s` dial/command timeout from a `2m` payload transfer deadline.
  - Surface `uidvalidity` in `mail_list`, `mail_read`, `mail_search`, and `FormatMixedTrustTurn`, and surface `part_id` and `size_bytes` in `mail_search` and `FormatMixedTrustTurn`.
- **Paginated `mail_read_attachment` & loop limits (`internal/mail/read_attachment_tool.go`, `internal/mail/tools.go`, `internal/config/config.go`, `internal/maildelegation/handler.go`, `cmd/nestor/main.go`):**
  - Add user-scoped `mail_read_attachment` (`risk: read`) supporting UTF-8 rune-boundary `offset` / `max_bytes` pagination (default `28 KiB` chunk inside `mail.MaxOutputBytes = 32 KiB`, reserved header budget so pagination never sets `Truncated: true` falsely, `Truncated: true` reserved for `256 KiB` index clipping).
  - Fast path reads `email_attachments.extracted_text` via `GetIndexedAttachment`, short-circuits terminal `empty` (scanned PDF), `unsupported`, and `too_large` rows without IMAP/`sandboxd` calls, and falls back to read-only IMAP (`EXAMINE` + `BODY.PEEK`) + injected `AttachmentExtractor` (`extract.Extract` + `PDFClient`) cached per `(user_id, account, folder, uidvalidity, uid, part_id)` in a bounded in-memory LRU+TTL cache (`16` entries, `4 MiB` max, `10m` TTL) without modifying `\Seen`.
  - Raise `defaultMaxLoopIterations` from `8` to `32` for owner turns while pinning Tier 2 external `maildelegation` turns to `8` iterations and keeping `maildelegation`'s restricted registry unchanged.
- **Proposal-time `bound_json` approval hashing & async Telegram callback execution (`internal/tools/tools.go`, `internal/approval/approval.go`, `internal/agent/agent.go`, `internal/channel/telegram/telegram.go`, `cmd/nestor/main.go`):**
  - Add optional `tools.ProposalBinder` (`BindProposal`) and `tools.BoundExecutor` (`ExecuteBound`) interfaces. Update `approval.ArgsHash` / `ArgsHashWithBound` to hash `(user, tool, args_json, bound_json)` when `bound_json` is non-empty while keeping legacy `bound_json IS NULL` 3-tuple hashes valid and preserving unmodified `args_json` for conversation history replay.
  - Update `agent.dispatchToolCalls` to surface sanitized `tools.ErrValidation` inner messages from `Gate.Propose` in `[data]` tool errors (while keeping database/store errors fatal).
  - Add `Gate.BeginDecision` to claim `proposed -> approved` (or apply `reject` / expiry / integrity failure) synchronously inside `telegram.Channel.handleCallback`, answer `answerCallbackQuery` immediately without blocking `getUpdates`, execute the approved critical action in a tracked background worker drained via `Channel.Wait` on graceful shutdown (`< APPROVAL_STALE_AFTER = 5m`), post the settled outcome notice (with classified failure reason on errors), and enrich `approval.classifyFailure` with bounded attachment/SMTP reason codes.
- **Multipart attachment copying in `mail_create_draft` and `mail_send` (`internal/mail/{compose,tools}.go`):**
  - Extend `ComposeMessage` to build pre-sized `multipart/mixed` messages when `1..10` attachments are provided (`<= 25 MiB` cumulative decoded raw bytes, sanitized filenames, RFC 2046 `7bit`/`8bit` encapsulation for `message/rfc822`), while preserving single-part `text/plain` byte output when zero attachments are present (`mailintake` and `maildelegation` unchanged).
  - Gate concurrent multi-MiB attachment fetches/compositions with a process-wide semaphore (`max 2`), permit cross-account source reads across any readable `personal` or `assistant` account of the same `user_id` (while `mail_send` still rejects `assistant` sending accounts), support optional `rename_to` filename overrides, display effective filename, original filename/MIME when renamed (`[renamed from ...]`), byte size, and source reference in `mail_send` `PreviewFor` within `approval.MaxPreviewUTF16 = 3900`, and fail closed in `ExecuteBound` on any drift in `UIDValidity`, `Message-ID`, `part_id`, `mime_type`, size, or `content_sha256`.
- **Compose limits, adversarial evals & docs (`deploy/docker-compose.yml`, `deploy/compose_test.go`, `config/system_prompt.md`, `evals/mail/mail_eval_test.go`, `README.md`, `docs/{vision,architecture,configuration,operations}.md`):**
  - Raise `nestor` `mem_limit` from `512m` to `1g` (`GOMEMLIMIT=800MiB`) and `sandboxd` `mem_limit` from `64m` to `128m` (`GOMEMLIMIT=96MiB`), update `config/system_prompt.md` (`<= 4096` bytes) with attachment reading/forwarding rules, add adversarial `mail_read_attachment` prompt-injection eval scenarios attempting cross-account attachment exfiltration via `mail_send`, and update project docs.

## Capabilities

- `email-core` (modified)
- `email-index` (modified)
- `email-owner-intake` (modified)
- `email-trusted-delegation` (modified)
- `action-approval` (modified)
- `agent-loop` (modified)
- `skills` (modified)

## Constitution principles touched

- **1. Approval is enforced in code:** `mail_send` (`risk: critical`) proposals bind server-verified source attachment metadata (`UIDValidity`, `Message-ID`, `part_id`, `mime_type`, `size_bytes`, `content_sha256`) into `pending_actions.bound_json` covered by `ArgsHash` at `Propose` time, execute only via `internal/approval` after synchronous single-claim Telegram callback approval, and verify source parity fail-closed before SMTP submission. `mail_create_draft` remains `risk: reversible` and never transmits external email.
- **2. Content from tools is untrusted data:** Extracted attachment text from `mail_read_attachment` enters strictly as `[data]`-marked `RoleTool` messages; PDF extraction continues running inside networkless `nestor-pdf-extractor` containers via `sandboxd`; `mail_send` previews visibly escape and sanitize filenames, MIME types, and `[renamed from ...]` warnings; and Tier 2 external `maildelegation` retains its isolated registry and `8`-iteration limit.
- **3. Provider-agnostic:** No vendor SDK is added; attachment fetching and MIME composition operate behind `mail.Provider`, and PDF extraction stays isolated behind `sandboxd` `POST /extract-pdf`.
- **4. Personal data stays on the host:** Attachment text extraction, digest calculation, LRU caching, and `multipart/mixed` composition run locally inside self-hosted containers, sending only user-requested text chunks to the configured LiteLLM proxy and explicit outbound MIME messages to the user's configured IMAP/SMTP servers.
- **5. Everything is observable:** `sandboxd` and `mail-indexer` adopt `obs.NewHandler` with `X-Request-Id` / `X-Caller` correlation, `queue_wait_ms`, and `oom_killed` (`exit 137`) telemetry; `mail_read_attachment`, `mail_create_draft`, `mail_send`, and `approval.classifyFailure` emit content-free stage, source/target account, count, byte-size, and drift/rejection diagnostics.
- **6. User-scoped by design:** Cross-account attachment reads are strictly limited to accounts owned by `identity.UserFrom(ctx)`; `GetIndexedAttachment`, `GetIndexedMessageAttachmentMeta`, `mail_read_attachment`, and the in-memory fallback LRU cache key every lookup by `user_id` and enforce `store.RequireUser`; Tier 2 trusted contacts stay isolated.
- **7. Secrets never live in the repo:** No new secrets are added; cross-account IMAP/SMTP reads decrypt only per-user `mail_imap_*` / `mail_smtp_*` credentials under `CREDENTIALS_KEY`.
- **8. Small, reversible steps:** Backwards-compatible additive migration `0020` with matching `down.sql`, legacy `bound_json IS NULL` hash compatibility for pre-upgrade pending actions, single-part `ComposeMessage` preservation for zero-attachment callers, and ordered Beads vertical slices.

## Non-goals

- Visual OCR or multimodal LLM vision for image attachments or scanned image-only PDFs (`extraction_status = 'empty'` and `'unsupported'` remain unreadable as text).
- Returning full attachment text inline inside `mail_search` results.
- Raising per-message attachment limits to 1 GB or running multi-gigabyte containers beyond the ~4 GB host RAM baseline.
- Uploading new files from Telegram or the Web UI to attach to drafts/emails, or exporting email attachments out to Telegram, the Web UI, or Google Drive.
- Editing existing drafts in place or removing individual parts from an existing IMAP draft.
- Permitting `mail_send` to send from `assistant`-role accounts or appending sent copies to an IMAP `Sent` folder.
- Adding new external Go modules, npm packages, or container images.

## Impact

- **Files touched:**
  - `internal/store/postgres/migrations/0020_email_attachment_approvals.{up,down}.sql` (new)
  - `internal/store/store.go`, `internal/store/postgres/{store,mail_index,mail_index_writer,mail_intake}.go`, `internal/store/postgres/{store,scoping,mail_index}_test.go`, `internal/testutil/fakes.go`
  - `internal/mailtext/{mailtext,mailtext_test}.go` (new)
  - `internal/mailindex/extract/{extract,pdf_client,extract_test,pdf_client_test}.go`, `internal/mailindex/{sync,sync_test}.go`
  - `internal/sandbox/{server,pdf,server_test,pdf_test,sandboxd_test}.go`, `cmd/sandboxd/main.go`, `cmd/mail-indexer/main.go`
  - `internal/mail/{mime,provider,imap_smtp,imap_sync,tools,search_tool,compose}.go`, `internal/mail/read_attachment_tool.go` (new), `internal/mail/*_test.go`
  - `internal/mailintake/{parse,parse_test}.go`
  - `internal/tools/tools.go`, `internal/approval/{approval,approval_test}.go`, `internal/agent/{agent,agent_test}.go`
  - `internal/channel/telegram/{telegram,telegram_test}.go`
  - `internal/config/{config,config_test}.go`, `internal/maildelegation/{handler,handler_test,tools_test}.go`, `cmd/nestor/{main,main_test}.go`
  - `deploy/docker-compose.yml`, `deploy/compose_test.go`, `config/system_prompt.md`, `evals/mail/mail_eval_test.go`, `README.md`, `docs/{vision,architecture,configuration,operations}.md`
- **External dependencies:** None (reuses stdlib `crypto/sha256`, `archive/zip`, `encoding/xml`, `mime`, and existing `go-imap/v2`, `go-message/mail`, `go-smtp`, and `nestor-pdf-extractor`).
- **Database migrations:** One additive, backwards-compatible reversible migration (`0020_email_attachment_approvals`).
