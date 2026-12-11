# Design: On-demand email attachment reading and multipart re-attachment (`add-email-attachments`)

## Context and architecture overview

Two architectural gaps currently prevent Nestor from fulfilling interactive attachment workflows ("read this PDF attachment and tell me what it says" and "draft/send an email attaching the document from yesterday"):

1. Interactive chat turns (`'telegram'` and `'app'`) see only `mail_search`'s two 25-word highlight snippets and `mail_read`'s attachment metadata (`part_id`, `filename`, `mime_type`, `size_bytes`), even though `email_attachments.extracted_text` already stores up to 256 KiB of extracted text in PostgreSQL and `sandboxd` exposes `POST /extract-pdf`.
2. `ComposeMessage` (`internal/mail/compose.go`), `mail_create_draft`, and `mail_send` build single-part `text/plain` messages only and cannot fetch raw MIME attachments or assemble `multipart/mixed` messages.

The change connects those pieces behind clean package and memory boundaries:

```text
  Owner turn (MAX_LOOP_ITERATIONS default 32; Tier 2 maildelegation pinned at 8)
    ├── mail_search / mail_read / mailintake ──► expose uidvalidity, part_id, size_bytes
    ├── mail_read_attachment (risk: read, <= 32 KiB/call, UTF-8 rune pagination)
    │     ├── Fast path: store.GetIndexedAttachment (PostgreSQL email_attachments)
    │     │     └── Short-circuits terminal empty / unsupported / too_large rows
    │     └── Fallback (missing / pending / failed): user-scoped LRU+TTL cache (16 / 4 MiB / 10m)
    │           └── miss -> read-only IMAP (EXAMINE+BODY.PEEK) -> internal/mailindex/extract
    │                         └── PDF -> sandboxd POST /extract-pdf (slot-first streaming, 128m)
    ├── mail_create_draft (risk: reversible) ──► FetchAttachment (<= 25 MiB raw, <= 10 parts)
    │                                              └── pre-sized multipart/mixed -> IMAP APPEND (2m)
    └── mail_send (risk: critical)
          ├── Propose: ProposalBinder.BindProposal -> server-resolved bound_json + preview (<= 3900 UTF-16)
          │     └── ArgsHash(user, tool, args_json, bound_json) -> pending_actions
          └── Telegram Approve: Gate.BeginDecision (sync proposed->approved + answerCallbackQuery)
                └── tracked worker (outside getUpdates, drained on SIGTERM)
                      └── BoundExecutor.ExecuteBound -> FetchAttachment + parity/SHA-256 verify
                            └── pre-sized multipart/mixed -> SMTP DATA (2m) -> outcome notice
```

Key structural decisions:

1. **Leaf `internal/mailtext` breaks the compile cycle:** `internal/mailindex/extract` already imports `internal/mail` for `SanitizeText` and `HTMLToText`. Moving text sanitization, HTML stripping, and UTF-8 byte truncation into a dependency-free leaf package `internal/mailtext` (with re-exported wrappers in `internal/mail/mime.go` and an injected `AttachmentExtractor` interface in `internal/mail`) avoids circular imports while keeping `internal/mail` testable without Docker or HTTP.
2. **Single `BODYSTRUCTURE` walker and encoding-aware `wireCap`:** `imap_smtp.go` (`mail_read`) and `imap_sync.go` (`mail-indexer`) merge onto one shared walker so `message/rfc822` parts, named attachments, and inline non-body named files produce identical `part_id` inventories across all tools.
3. **Zero attachment bytes stored in `pending_actions` or `messages`:** `pending_actions.bound_json` binds server-verified attachment identifiers, sizes, and digests (~1–3 KiB JSON), never raw payloads; `ExecuteBound` re-fetches and verifies parity from IMAP at send time.

## Database schema (`0020_email_attachment_approvals`)

### `internal/store/postgres/migrations/0020_email_attachment_approvals.up.sql`

```sql
ALTER TABLE pending_actions
    -- json rather than jsonb: ArgsHash covers exact serialized bytes, and jsonb would reformat them.
    ADD COLUMN bound_json json;

ALTER TABLE email_attachments
    ADD COLUMN content_sha256 text NOT NULL DEFAULT '',
    ADD COLUMN text_truncated boolean NOT NULL DEFAULT false;
```

### `internal/store/postgres/migrations/0020_email_attachment_approvals.down.sql`

```sql
ALTER TABLE email_attachments
    DROP COLUMN IF EXISTS text_truncated,
    DROP COLUMN IF EXISTS content_sha256;

ALTER TABLE pending_actions
    DROP COLUMN IF EXISTS bound_json;
```

### Store contracts and compatibility

- **Backward-compatible `ArgsHash`:** When `bound_json` is empty (`NULL`), `ArgsHash(user, tool, args)` keeps its existing 3-tuple digest (`%d\x00%d\x00%s\x00` + `args`) so any pre-upgrade `pending_actions` row remains valid across deploy. When `bound_json` is non-empty, `ArgsHashWithBound(user, tool, args, bound)` appends a length-prefixed `\x00%d\x00` + `bound` segment so `ArgsJSON` and `BoundJSON` cannot collide across boundaries.
- **Unmodified `mail_indexer_role` least privilege:** `0013_email_index.up.sql` grants `SELECT, INSERT, UPDATE, DELETE ON email_attachments TO mail_indexer_role` and grants zero privileges on `pending_actions`. `mail-indexer` populates `content_sha256` (lowercased hex SHA-256 of decoded attachment bytes when fetched) and `text_truncated` (`len(rawExtracted) > maxIndexedTextBytes || pdfResult.Truncated`) on `UpsertIndexedBatch` and `UpdateAttachmentExtraction`.
- **New `store.Store` user-scoped read helpers:**
  - `GetIndexedAttachment(ctx, user, account, folder string, uidvalidity, uid uint32, partID string) (IndexedAttachmentRecord, error)` (`uidvalidity == 0` matches unambiguous latest indexed row for `(user, account, folder, uid)` and returns `UIDValidity` alongside `MessageID`, `PartID`, `Filename`, `MIMEType`, `SizeBytes`, `ContentSHA256`, `ExtractionStatus`, `ExtractedText`, `TextTruncated`).
  - `GetIndexedMessageAttachmentMeta(ctx, user, account, folder string, uidvalidity, uid uint32) (IndexedMessageMeta, error)` returns `(UIDValidity, RFCMessageID, Subject, []IndexedAttachmentMeta)` for `ProposalBinder` without loading `extracted_text` blobs.
  - `SearchIndexedMail` adds `m.uidvalidity` to its `SELECT` list, populating `MailSearchHit.UIDValidity`.
  - Both `postgres.Store` and `testutil.FakeStore` enforce `store.RequireUser`, and `TestUnscopedCallReturnsError` (`internal/store/postgres/scoping_test.go`) covers every added method.

## Package boundaries and streaming `sandboxd` extraction

- **`internal/mailtext`:** Owns `SanitizeText`, `HTMLToText`, `TruncateOutput`, and `MaxOutputBytes` (`32 * 1024`). `internal/mail`, `internal/mailindex/extract`, `internal/mailintake`, and `internal/maildelegation` import `internal/mailtext` (with package-level wrappers preserved on `internal/mail` for existing callers).
- **Streaming `sandboxd` `POST /extract-pdf`:**
  - `deploy/docker-compose.yml` raises `sandboxd` from `mem_limit: 64m` to `128m` (`GOMEMLIMIT=96MiB`) and `nestor` from `mem_limit: 512m` to `1g` (`GOMEMLIMIT=800MiB`) within the ~4 GB host baseline (paired with bounded concurrency below).
  - Inside `internal/sandbox/server.go` + `pdf.go`, `POST /extract-pdf` checks `Content-Type: application/pdf`, immediately acquires `PDFExtractor.slot` (respecting `req.Context()` cancellation so timed-out callers do not hold slots), wraps `req.Body` with `http.MaxBytesReader(w, req.Body, MaxPDFBytes)`, verifies non-empty payload by reading at least 1 byte before container creation (returning `400` on empty, `413` on `*http.MaxBytesError`), and streams chunks via `io.CopyBuffer` (32 KiB buffer) directly into Docker `AttachStdin`—eliminating `io.ReadAll` 25–48 MiB heap spikes inside `sandboxd`.
  - `PDFClient` sets `X-Request-Id` (from `obs.RequestIDFrom`) and `X-Caller` (`"nestor"` or `"mail-indexer"`) on `POST /extract-pdf`; `cmd/sandboxd/main.go` and `cmd/mail-indexer/main.go` adopt `obs.NewHandler` so logs include `request_id`, `caller`, `queue_wait_ms`, `input_bytes`, `exit_code`, `timed_out`, `truncated`, and `oom_killed` (`exit_code == 137`), with zero payload content logged.
  - `extract.ShouldFetch` checks encoded `BODYSTRUCTURE` `sizeBytes` against an encoding-aware wire hint (`<= 38 << 20`, safely covering `25 MiB` base64 + CRLFs) rather than `25 << 20`, leaving strict `25 MiB` decoded enforcement to `fetchPartOnClient` / `ExtractPDF`.

## Unified IMAP `BODYSTRUCTURE`, `wireCap` fix, and transfer deadlines

- **Unified walker (`internal/mail/bodystructure.go`):** Replaces both `inspectBodyStructure` (`imap_smtp.go`) and `inspectSyncBodyStructure` (`imap_sync.go`). A MIME single part is classified as an attachment when `Content-Disposition` is `"attachment"`, `mimeType == "message/rfc822"`, or `filename != ""` for non-body parts (or non-primary `inline` named parts after primary `text/plain`/`text/html` selection). `PartID` paths, `Filename` (sanitized), `MIMEType` (normalized media type), `SizeBytes` (encoded octet size from `sp.Size`), and transfer `Encoding` match across `mail_read`, `mail_search`, `mail-indexer`, `mail_read_attachment`, `mail_create_draft`, and `mail_send`.
- **Encoding-aware `wireCap` and strict part validation:**
  - `fetchPartOnClient` sizes IMAP `SectionPartial` based on `Content-Transfer-Encoding`:
    - `base64`: `maxBytes*4/3 + (maxBytes/57)*2 + 128*1024` (~35.1 MiB for `25 MiB`, accounting for 76-col CRLFs).
    - `quoted-printable`: `maxBytes*3 + 64*1024` (~75.1 MiB).
    - `7bit` / `8bit` / `binary` / empty: `maxBytes + 64*1024`.
  - `decodeBinaryPart` wraps `io.LimitReader(..., maxBytes+1)` and reports `tooLarge = true` only when decoded output exceeds `maxBytes`.
  - `FetchAttachment` / `FetchAttachmentPart` validates that `partID` resolves to a discovered attachment part (`ErrAttachmentNotFound` wrapping `tools.ErrValidation` if missing or targeting a message body/multipart container) and checks `expectedUIDValidity == sel.UIDValidity` when non-zero (`ErrUIDValidityMismatch` wrapping `tools.ErrValidation`).
  - `FetchAttachments` batches downloads per `(account, folder)` connection so N attachments from one folder use a single TLS/IMAP login.
- **Split socket deadlines (`internal/mail/imap_smtp.go`):** Dial, greeting, `Login`/`Authenticate`, `ListMessages`, `ReadMessage`, `UpdateLabels`, `TestIMAP`, and `TestSMTP` keep `defaultProviderTimeout = 20s`. Bulk operations (`FetchAttachment`, `FetchAttachments`, `AppendDraft`, `SendMessage`) use `TransferTimeout` (default `2 * time.Minute`, strictly below `APPROVAL_STALE_AFTER = 5m`) applied before payload transfer (`cmdTimeout` + `conn.SetDeadline` refresh after auth), ensuring ~35 MiB uploads succeed on modest home uplinks.
- **Surfacing locators:** `mail_list` header (`UIDValidity: <n>`), `mail_read` (`UIDValidity: <n>`), `mail_search` (`[uid=... uidvalidity=... account=... folder=...]` and `part_id=<id> size_bytes=<n>` on each attachment line), and `mailintake.FormatMixedTrustTurn` (`[source: account=... folder=... uidvalidity=... uid=...]` and `part_id=<id>`) all expose complete coordinates for single-hop follow-up calls.

## Paginated `mail_read_attachment` and loop iteration bounds

- **`mail_read_attachment` contract (`risk: read`, `tools.UserScoped`):**
  - Enabled whenever `userHasIMAPCredential(ctx, st, sealer, user)` is true (identical scope to `mail_read`).
  - Input schema (`additionalProperties: false`): `account` (optional `string`, resolved via `resolveAccount`, allowing both `personal` and `assistant` accounts when explicitly named), `folder` (optional `string`, default `"INBOX"`), `uidvalidity` (optional `integer >= 1`), `uid` (required `integer >= 1`), `part_id` (required `string`, `1..128`), `offset` (optional `integer >= 0`, default `0`, UTF-8 byte offset), `max_bytes` (optional `integer`, `1..28672`, default `28672` = `28 KiB`).
  - **Execution path:**
    1. Call `st.GetIndexedAttachment(ctx, user, acct.Account, folder, a.UIDValidity, a.UID, a.PartID)`.
    2. If indexed and `extraction_status` is terminal non-readable (`empty`, `unsupported`, `too_large`), return immediately as `[data]` without contacting IMAP or `sandboxd` (stating why text is absent: e.g., scanned/image-only PDF where visual OCR is unsupported, unsupported binary/image format, or exceeds 25 MiB extraction cap).
    3. If indexed and `extraction_status == 'ok'`, slice `extracted_text` from `offset`.
    4. Otherwise (unindexed, `pending`, or `failed`), check the bounded per-process fallback cache keyed by `(user_id, account, folder, uidvalidity, uid, part_id)` (`16` entries max, `4 MiB` total byte cap, `10m` TTL). On miss, acquire the heavy-mail semaphore (`max 2`), fetch the attachment part via read-only `EXAMINE` + `BODY.PEEK` (`FetchAttachment`, preserving `\Seen`), verify decoded size `<= 25 MiB`, run injected `AttachmentExtractor` (note: if PDF and `SANDBOXD_URL` is unset or `sandboxd` fails, return a clear `[data]` diagnostic explaining `sandboxd` unavailability rather than raw `"pending"`), and cache the normalized text + `text_truncated` status.
  - **UTF-8 rune-boundary pagination:** Snap `offset` forward to the next rune start (or reject `< 0` via validation), slice up to `max_bytes` ending cleanly on a rune boundary (`end_offset`), compute `next_offset`, `has_more`, `total_bytes`, and `index_text_truncated`. Header + chunk always fit within `mail.MaxOutputBytes` (`32 KiB`) without triggering `TruncateOutput`. `tools.Result.Truncated` is set to `true` **only** when the underlying extraction hit the `256 KiB` cap (`text_truncated == true` and `end_offset == len(text)`), keeping `tool_calls.status = 'truncated'` meaningful.
  - Tool description explicitly guides the model to prefer targeted `mail_search` queries over sequentially paging entire long documents unless full reading is required.
- **Loop limits:**
  - `internal/config/config.go` raises `defaultMaxLoopIterations` from `8` to `32` (used by Telegram, `'app'`, and owner `'email'` agent turns).
  - `internal/maildelegation/handler.go` + `cmd/nestor/main.go` cap Tier 2 external receptionist turns at `maxReceptionistIterations = 8` (`min(cfg.MaxLoopIterations, 8)`), and `NewReceptionistRegistry` continues excluding `mail_read_attachment` and all owner mail tools.

## Multipart composition, `ProposalBinder`, and async Telegram callback execution

### Multipart composition (`internal/mail/compose.go`, `internal/mail/tools.go`)

- Schema extension on both `mail_create_draft` and `mail_send`: optional `attachments` array (`maxItems: 10`) where each item has `additionalProperties: false` and:
  - `source_account` (optional string `1..32`; defaults to target `account` when omitted, otherwise resolved across any readable `personal` or `assistant` account of the requesting `user_id` via `OpenIMAPConfig`),
  - `source_folder` (required non-empty normalized folder string),
  - `uidvalidity` (optional integer `>= 1` on `mail_create_draft` and `mail_send`—if omitted on `mail_send`, `BindProposal` resolves and freezes `uidvalidity` into `bound_json`),
  - `uid` (required integer `>= 1`),
  - `part_id` (required non-empty string `1..128`),
  - `rename_to` (optional string `1..255`).
- **Filename & MIME hygiene:**
  - When `rename_to` is omitted, use sanitized source `Filename`, or synthesize `attachment-<part_id><ext>` when the source part was unnamed (`mime.ExtensionsByType` fallback `.bin`).
  - Sanitize filenames with `mailtext.SanitizeText`, replace `/` and `\`, reject `".."`, leading `.` if it collapses empty, `"\r"`, `"\n"`, `"\x00"`, quotes, and enforce `<= 255` UTF-8 bytes.
  - Never allow model arguments to override MIME type; parse source `MIMEType` with `mime.ParseMediaType` (fallback `"application/octet-stream"`, rejecting `multipart/*` inner re-wrapping as `"application/octet-stream"` if ever malformed).
  - For `message/rfc822` parts, emit RFC 2046 compliant encapsulation (`7bit`/`8bit` transfer encoding when valid or `AttachmentHeader` compliant header without forcing `base64` on `message/rfc822`).
- **Pre-sized single-buffer composition (`512m -> 1g` RAM discipline):**
  - Acquire the package-wide heavy-mail semaphore (`maxConcurrentAttachmentJobs = 2`, preventing concurrent 25 MiB jobs from compounding).
  - If `len(attachments) == 0`, `ComposeMessage` uses the existing `gomail.CreateSingleInlineWriter` path so `mailintake` and `maildelegation` wire output is byte-identical.
  - If `len(attachments) > 0`, fetch attachments grouped per `(source_account, source_folder)`, tracking cumulative decoded bytes (`<= 25 << 20`; failing before exceeding `25 MiB`), compute deterministic total MIME size before allocating `var buf bytes.Buffer; buf.Grow(estimatedBytes)` so `bytes.Buffer` avoids doubling reallocations, encode via `gomail.CreateWriter` (`CreateSingleInline` for UTF-8 `text/plain` body + `CreateAttachment` per part), and drop raw attachment slices immediately after writing each part.

### `ProposalBinder` & `BoundExecutor` (`internal/tools`, `internal/approval`, `internal/agent`)

- Interfaces in `internal/tools/tools.go`:
  ```go
  type ProposalBinding struct {
      Preview   string
      BoundJSON json.RawMessage
  }
  type ProposalBinder interface {
      BindProposal(ctx context.Context, args json.RawMessage) (ProposalBinding, error)
  }
  type BoundExecutor interface {
      ExecuteBound(ctx context.Context, args json.RawMessage, bound json.RawMessage) (Result, error)
  }
  ```
- **In `Gate.Propose` (`internal/approval/approval.go`):**
  - If `tool` implements `ProposalBinder`, call `BindProposal(ctx, args)` (`args` stays the unmodified model argument JSON persisted in `pending_actions.args_json` and `tool_calls.args_json`).
  - Store `BoundJSON: binding.BoundJSON` and compute `ArgsHashWithBound(user, tool.Name(), args, binding.BoundJSON)`.
  - Escape `binding.Preview` and enforce `MaxPreviewUTF16 = 3900` as today.
- **In `agent.dispatchToolCalls` (`internal/agent/agent.go`):**
  - When `Gate.Propose` returns `tools.ErrValidation`, include the sanitized error reason (passed through `mailtext.SanitizeText`, bounded to 512 bytes) inside the `[data]` error returned to the model instead of discarding it behind `"error: invalid arguments for approval preview"`, while keeping database/store failures fatal (`fmt.Errorf("propose action: %w", proposeErr)`).
- **In `mail_send.BindProposal`:**
  - Validate target `personal` SMTP account (`OpenSMTPConfig`) and compose headers/body (`ValidateComposeInput`).
  - For each attachment ref, check `st.GetIndexedMessageAttachmentMeta` first (fast 1 ms Postgres lookup); if missing or `content_sha256 == ""`, fall back to lightweight read-only IMAP `EXAMINE` + `BODYSTRUCTURE` (wrapping missing account/folder/message/`part_id`/UIDVALIDITY/IMAP connectivity errors in `tools.ErrValidation` so `agent.go` returns a recoverable `[data]` error rather than aborting the turn).
  - Verify encoded upper bound (cannot obviously exceed `25 MiB` decoded), record canonical `boundAttachment`: `{source_account, source_folder, uidvalidity, uid, part_id, message_id, orig_filename, mime_type, encoded_size_bytes, content_sha256, rename_to, effective_filename}`, serialize as `bound_json`, and render each attachment on the Telegram preview card:
    - Normal: `- <effective_filename> (<mime_type>, <human_size>, from <source_account>/<source_folder> uid=<uid> uv=<uidvalidity> part=<part_id>)`
    - Renamed: `- <effective_filename> [renamed from <orig_filename>] (<mime_type>, ...)`
  - Never truncate the attachment list or body in `PreviewFor`: if the full card exceeds `3900` UTF-16 code units, `Gate.Propose` rejects with `PreviewTooLongError` (without superseding prior proposals).
- **In `Gate.BeginDecision` / `Gate.FinishExecution` & `mail_send.ExecuteBound`:**
  - `mail_send.ExecuteBound` deserializes `bound_json`, fetches each part via `FetchAttachments` (`2m` transfer timeout), checks `sel.UIDValidity == b.UIDValidity` (and `MessageID == b.MessageID` when recorded), `part_id`, `MIMEType`, decoded size (`<= 25 MiB` cumulative), and `sha256(raw) == b.ContentSHA256` (when `b.ContentSHA256 != ""`, i.e., pre-indexed or bound). Any drift fails closed with typed sentinel errors (`ErrUIDValidityMismatch`, `ErrSourceNotFound`, `ErrSourceIntegrityMismatch`, `ErrAttachmentTooLarge`, `ErrSMTPReplyTooLarge`) mapped by `approval.classifyFailure` into content-free `slog` `reason` tags and concise user outcome text without sending SMTP.
  - Zero-attachment `mail_send` proposals (both pre-upgrade `bound_json == nil` rows and new zero-attachment sends) validate empty `bound_json` and submit single-part `text/plain` as before.

### Asynchronous Telegram callback execution (`internal/approval`, `internal/channel/telegram`, `cmd/nestor`)

- **Split `Gate.Decide` into two composable steps (`Gate.Decide` remains intact for existing synchronous callers/tests):**
  1. `Gate.BeginDecision(ctx, user, actionID, decision) (store.PendingAction, bool, error)`: loads action, checks `State == PendingProposed` (returning `ErrNoPendingAction` on duplicate taps), checks expiry, checks `ArgsHashWithBound(user, action.ToolName, action.ArgsJSON, action.BoundJSON) == action.ArgsHash`, handles `Reject` terminally, or atomically updates `proposed -> approved` via `g.move`. Returns `(claimedAction, needsExecution, nil)`.
  2. `Gate.CompleteApproved(ctx, user, claimedAction) (store.PendingAction, error)`: runs `BoundExecutor.ExecuteBound` (or `tool.Execute`), updates `approved -> executed|failed`, updates `tool_calls`, emits structured telemetry, and records the `RoleSystem` outcome note in the originating conversation.
- **In `telegram.Channel.handleCallback`:**
  - Calls `c.decider.BeginDecision(ctx, user, actionID, decision)` synchronously inside `getUpdates`.
  - Immediately calls `c.answer(ctx, q.ID, ...)` (`"Approved, running..."` for `needsExecution == true`, or immediate `"Rejected"`/`"Expired"`/`"This action is no longer pending"`).
  - When `needsExecution` is true, spawns a tracked goroutine (`c.wg.Add(1)`) bounded by a detached `context.WithoutCancel` + `3m` execution timeout (`< APPROVAL_STALE_AFTER = 5m`), preserving `obs.RequestID`, `identity.UserID`, and `channel.ChatID`. Upon completion, posts `outcomeMessage(settledAction, execErr)` to `q.Message.Chat.ID`.
  - `telegram.Channel.Wait(ctx)` drains active execution goroutines on `SIGTERM` in `cmd/nestor/main.go` before closing `st` (`defer st.Close()`).

## External dependencies

None. Zero new external Go modules, npm packages, or Docker images are added; all features reuse the Go standard library (`crypto/sha256`, `mime`, `archive/zip`, `encoding/xml`) alongside existing `go-imap/v2`, `go-message/mail`, `go-smtp`, and `nestor-pdf-extractor`.

## Failure modes

- **Model provider / LiteLLM down or slow:** `mail_read_attachment` errors or loops record `model_calls` `status = 'error'` as today; `Agent.runConversation` stops cleanly with `noticeModelFailure` without creating drafts or critical proposals.
- **PostgreSQL down:**
  - `mail_read_attachment` returns a store error (never falling back silently across unknown DB state unless specifically missing row `ErrIndexedEmailNotFound`).
  - `Gate.Propose` / `Gate.BeginDecision` fail closed without sending cards or executing `mail_send`; `CompleteApproved` relies on `approval.SweepStale` (`APPROVAL_STALE_AFTER = 5m`) to mark orphaned `approved` sends `failed` (`outcome_unknown`) without ever retrying SMTP.
- **Active channel / Telegram API unreachable:**
  - Proposal card delivery failure leaves `card_sent_at IS NULL` for `approval.RetryUnsentCards`.
  - If `answerCallbackQuery` or final `c.Send` fails after async `CompleteApproved` succeeds/fails, the `RoleSystem` outcome note is already persisted in the originating conversation and errors are logged with `request_id` and `action_id` (never retrying SMTP).
- **Source IMAP / target SMTP down, slow, `552` rejected, or source drifted during `24h` `APPROVAL_TTL`:**
  - During `Propose` (`BindProposal`): missing/unreadable source account, missing UID/`part_id`, or IMAP error wraps `tools.ErrValidation` so `agent.go` returns a sanitized `[data]` explanation to the model without crashing the turn.
  - During `ExecuteBound` (after Approve): source `UIDVALIDITY` reset, message expunged, `Message-ID`/`part_id`/`mime_type`/`size`/`content_sha256` drift, `> 25 MiB` cap breach, or SMTP `552` size rejection fails closed before or at SMTP, marks `pending_actions` `failed` with a bounded `classifyFailure` reason (`source_uidvalidity_mismatch`, `source_not_found`, `source_integrity_mismatch`, `attachment_cap_exceeded`, `target_smtp_rejected`, `source_imap_error`), and notifies the owner in Telegram without ever sending mismatched attachments.
- **`sandboxd` unreachable, `SANDBOXD_URL` unset, timed out, or OOM-killed (`exit 137`):**
  - `mail-indexer` keeps attachments `pending` for retry as today while logging structured `PDFClient` errors with `request_id`.
  - Interactive `mail_read_attachment` fallback surfaces an explicit `[data]` notice stating that PDF text extraction is currently unavailable (or timed out / exceeded sandbox limits) rather than silently returning `"pending"` or empty text.
- **Daemon `SIGTERM` / restart or binary rollback with open attachment proposals:**
  - Graceful `SIGTERM` stops `getUpdates`, calls `telegram.Channel.Wait(drainCtx)` to finish in-flight async `mail_send` runs before closing `st`; hard crashes after `approved` are recovered as `outcome_unknown` by `SweepStale` without double-sending.
  - Pre-upgrade `mail_send` proposals (`bound_json IS NULL`) verify via the 3-tuple `ArgsHash` and execute cleanly after upgrade; rolling back to a pre-feature binary while attachment-bearing `mail_send` proposals exist fails closed on `DisallowUnknownFields()`.
