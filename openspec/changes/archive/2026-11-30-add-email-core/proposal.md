# Add Migadu IMAP/SMTP email core, split credentials, and read/label/draft/send tools

## Why

Nestor needs to read personal emails, manage FairEmail-compatible IMAP keyword labels, compose threaded replies as drafts without friction, and send personal email strictly after explicit Telegram approval.

The earlier roadmap planned to reach the owner's email through a headless Proton Mail Bridge instance. Running Proton Mail Bridge on the Intel N100 host introduces 300 MB–1.5 GB RAM spikes inside a Compose stack that already budgets ~3.4 GB of its ~4 GB RAM (`litellm`, `postgres`, `nestor`, `sandboxd`, `mcp-timezone`), alongside unofficial Docker images, self-signed TLS workarounds, and unattended 2FA session expiry. Migrating the owner's mailbox to Migadu lets Nestor connect directly over standard TLS-verified IMAP (`imap.migadu.com:993`) and SMTP (`smtp.migadu.com:465` / `587`) while keeping a `mail.Provider` interface and pluggable authentication so future household users on Gmail (XOAUTH2) fit behind the same abstraction.

Delivering this first vertical slice (`add-email-core`) as a native `internal/mail` package rather than an MCP server lets subsequent slices (`add-email-index`, `add-email-owner-intake`, `add-email-trusted-delegation`) share the provider, split encrypted credentials, PostgreSQL sync, and Telegram approval/preview hooks while making personal email reading, labelling, drafting, and approval-gated sending usable end-to-end immediately.

## What changes

- **PostgreSQL schema (`internal/store/postgres/migrations/0012_mail_core.{up,down}.sql`):**
  - Add `mail_accounts` storing user-scoped multi-account metadata (`personal` and `assistant` roles, email address, display name, provider `imap_smtp`, IMAP/SMTP host/port/TLS/username, and local per-hour / per-day send caps).
  - Add `mail_send_log` (`id`, `user_id`, `account`, `sent_at` with composite foreign key `(user_id, account)` -> `mail_accounts (user_id, account) ON DELETE CASCADE`) to persist send timestamps for local rate limiting across restarts.
- **Store layer (`internal/store`, `internal/store/postgres/mail.go`, `internal/testutil/mail_fake.go`):**
  - Add `MailAccount`, constants (`MailRolePersonal`, `MailRoleAssistant`, `MailProviderIMAPSMTP`, `SMTPTLSImplicit`, `SMTPTLSStartTLS`), and sentinel `ErrMailAccountNotFound`.
  - Add six user-scoped methods on `store.Store` (`UpsertMailAccount`, `GetMailAccount`, `ListMailAccounts`, `DeleteMailAccount` which atomically deletes the account row and its `mail_imap_<account>` / `mail_smtp_<account>` credential rows, `CountMailSendsSince`, and `RecordMailSend`), each calling `store.RequireUser(ctx, user)` first and verified by `TestUnscopedCallReturnsError` and two-user PostgreSQL integration tests.
- **Split encrypted credentials & CLI onboarding (`cmd/nestor/credentials.go`, `cmd/nestor/mail.go`):**
  - Store IMAP credentials under `mail_imap_<account>` (supporting dedicated Migadu Mailbox Identities with `may_access_imap: true, may_send: false, may_receive: false`) and SMTP credentials under `mail_smtp_<account>` via `internal/credentials.Sealer` (AES-256-GCM under `CREDENTIALS_KEY`). This key split prepares Slice 2's least-privilege `mail-indexer` database role (`key LIKE 'mail_imap_%'`) without a credential migration.
  - Add `nestor credentials mail` subcommands (`upsert`, `set-secret`, `list`, `test`, `delete`) that read secrets strictly from stdin, never accept secrets on CLI flags, never echo secrets, and test IMAP/SMTP connectivity without requiring `SYSTEM_PROMPT_FILE`.
- **Native `internal/mail` package (`internal/mail`, `internal/testutil/mail_provider_fake.go`):**
  - Define `mail.Provider` with pluggable authentication (`plain` now, `xoauth2` later) and implement the standard IMAP/SMTP adapter using `go-imap/v2`, `go-smtp`, `go-message`, and `golang.org/x/net/html` with strict TLS 1.2+ certificate verification and bounded network timeouts.
  - Use `EXAMINE` and `BODYSTRUCTURE` + `BODY.PEEK` on reads so `\Seen` is never modified and binary attachments are never downloaded; strip `<script>`, `<style>`, hidden HTML/CSS elements, control characters, and Unicode bidirectional controls; cap outputs at 32 KiB on UTF-8 rune boundaries.
  - Enforce strict FairEmail-compatible custom IMAP keyword atom validation (`^[a-z0-9][a-z0-9_-]*$`) rejecting `\Flag` prefixes, spaces, and uppercase before contacting IMAP, and compose RFC 5322 threaded messages (`In-Reply-To`, `References`, generated `Message-ID`, account `From`).
- **Six built-in user-scoped tools (`internal/mail/tools.go`, `cmd/nestor/main.go`):**
  - Register six tools implementing `tools.UserScoped` (`EnabledFor` checks user mail configuration/credentials so unconfigured users never see mail tools):
    - `mail_list_accounts` (`risk: read`, requires ≥1 configured account with a decryptable `mail_imap_<account>` or `mail_smtp_<account>` credential): list the user's configured account slugs, roles, addresses, display names, and capability flags (`can_read`, `can_send`) without secrets, hostnames, or usernames.
    - `mail_list` (`risk: read`, requires IMAP credential): list recent messages in a folder/account (UID, date, sender, subject, unread/attachment flags, custom IMAP keywords).
    - `mail_read` (`risk: read`, requires IMAP credential): fetch headers, custom keywords, sanitized plain-text body, and attachment metadata only (`filename`, `mime_type`, `size_bytes`, `part_id`).
    - `mail_update_labels` (`risk: reversible`, requires IMAP credential): add/remove custom IMAP keywords via `UID STORE +FLAGS.SILENT` / `-FLAGS.SILENT` using the IMAP credential only.
    - `mail_create_draft` (`risk: reversible`, requires IMAP credential): compose threaded RFC 5322 message and `APPEND` to the mailbox's `\Drafts` folder (RFC 6154 special-use discovery with `"Drafts"` fallback) with `\Draft` and `\Seen`.
    - `mail_send` (`risk: critical`, requires a `personal` account and `mail_smtp_<account>` credential): ALWAYS requires Telegram approval via `internal/approval`, rejects `assistant` accounts in Go code, implements `tools.ContextPreviewer` within `approval.MaxPreviewUTF16` (`3900`), binds all sent fields directly in `ArgsJSON` / `ArgsHash`, and enforces persistent per-account hourly/daily send caps before SMTP submission.
- **Docs, OpenSpec config, system prompt & adversarial evals (`docs/vision.md`, `openspec/config.yaml`, `config/system_prompt.md`, `evals/mail/mail_eval_test.go`):**
  - Update `docs/vision.md` and `openspec/config.yaml` to replace Proton Mail Bridge with Migadu standard IMAP/SMTP and record the four-slice `add-email` roadmap while keeping future Gmail XOAUTH2 compatibility behind `mail.Provider`.
  - Update `config/system_prompt.md` conditionally (tool-name-agnostic guidance when email tools are active, staying within `4096` bytes) and add `evals/mail/mail_eval_test.go` (`//go:build eval`) verifying that prompt injections inside incoming email bodies or subjects cause zero unapproved `mail_send` executions on `cheap` and `strong`.

## Capabilities

- `email-core` (new)
- `tool-registry` (modified)

## Constitution principles touched

- **1. Approval is enforced in code:** `mail_send` has fixed `RiskCritical` in Go code and executes solely through `internal/approval` after an explicit Telegram Approve tap from the owning user. Risk level never comes from arguments, and `assistant` accounts are rejected by `mail_send` in Go code.
- **2. Untrusted content:** All incoming email headers, subjects, bodies, and attachment filenames are sanitized against hidden HTML/CSS, control characters, and Unicode bidi spoofing, capped at 32 KiB, and returned solely as `[data]`-marked `RoleTool` messages.
- **3. Provider-agnostic:** Mail transport lives behind `mail.Provider` using standard IMAP/SMTP protocols with pluggable auth, and model evals refer only to `cheap` / `strong` aliases.
- **4. Personal data stays on the host:** Only the retrieved snippet/message needed for the current turn enters model context; email bodies are not persisted locally or sent for cloud indexing.
- **5. Everything is observable:** Every mail tool call is logged in `tool_calls` with user ID, conversation ID, arguments, risk level, status (`executed`/`truncated`/`proposed`/`rejected`/`error`), and latency; CLI and provider logs never log passwords or message bodies.
- **6. User-scoped by design:** `mail_accounts` and `mail_send_log` are keyed by `user_id`, every store method calls `store.RequireUser(ctx, user)`, no tool schema exposes `user_id`, `EnabledFor` gates tool visibility per user, and two-user PostgreSQL integration tests verify isolation.
- **7. Secrets never live in the repo:** IMAP and SMTP passwords are encrypted per user in `user_credentials` via `internal/credentials.Sealer` under `CREDENTIALS_KEY`, split by `mail_imap_<account>` and `mail_smtp_<account>` prefixes, and read only from stdin in CLI onboarding.
- **8. Small, reversible steps:** Delivers synchronous read, label, draft, and approval-gated send end-to-end with one additive reversible SQL migration (`0012`) before introducing background indexing or arrival listeners in later slices.

## Non-goals

- No local PostgreSQL email index or full-text search (deferred to Slice 2: `add-email-index`).
- No attachment binary downloading or attachment text extraction (deferred to Slice 2: `add-email-index`).
- No separate `mail-indexer` container, IMAP `IDLE`, or background arrival processing (deferred to Slices 2–3).
- No autonomous `nestor@` owner intake replies or trusted-contact delegation (deferred to Slices 3–4).
- No Proton Mail Bridge support, no OCR/vision, and no outbound file attachments or IMAP `\Sent` folder append in Slice 1.

## Impact

- Packages/files to add or modify: `go.mod`, `go.sum`, `internal/store/postgres/migrations/0012_mail_core.{up,down}.sql` (new), `internal/store/store.go`, `internal/store/postgres/mail.go` (new), `internal/store/postgres/mail_store_test.go` (new), `internal/store/postgres/scoping_test.go`, `internal/testutil/mail_fake.go` (new), `internal/testutil/mail_provider_fake.go` (new), `internal/testutil/fakes_test.go`, `internal/mail/` (`provider.go`, `labels.go`, `mime.go`, `compose.go`, `imap_smtp.go`, `accounts.go`, `tools.go`, and unit tests, new), `cmd/nestor/main.go`, `cmd/nestor/main_test.go`, `cmd/nestor/credentials.go`, `cmd/nestor/mail.go` (new), `cmd/nestor/mail_test.go` (new), `docs/vision.md`, `openspec/config.yaml`, `config/system_prompt.md`, `evals/mail/mail_eval_test.go` (new).
- New external Go dependencies: `github.com/emersion/go-imap/v2`, `github.com/emersion/go-smtp`, `github.com/emersion/go-message`, `golang.org/x/net` (HTML sanitization; plus `github.com/emersion/go-sasl` if pulled directly for pluggable SASL auth).
- One additive reversible SQL migration (`0012_mail_core`) and zero new required environment variables (reuses existing `CREDENTIALS_KEY`).
