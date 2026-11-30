# Add real-time nestor@ owner intake, DKIM verification, and per-thread email conversations

## Why

Slice 1 (`add-email-core`) gave Nestor live IMAP reading, keyword labelling, threaded draft composition, and approval-gated SMTP sending, and Slice 2 (`add-email-index`) added local PostgreSQL indexing, isolated attachment extraction, and multilingual FR/EN/DE search inside a hardened `cmd/mail-indexer` container. Today, however, Nestor only checks email when the owner asks in Telegram—emailing or forwarding a message to `nestor@<domain>` does nothing until polled manually.

Slice 3 (`add-email-owner-intake`) turns the owner's `assistant` mailbox (`nestor@<domain>`) into a real-time email channel for the owner while keeping **Decision A2** locked in:
- Email discussions stay in per-thread email conversations and reply by email, keeping Telegram uncluttered for direct chat, approval cards, alerts, and reminders.
- `cmd/mail-indexer` continues to own **all** IMAP connections (eliminating duplicate IMAP connections and ensuring incoming messages and extracted attachments are indexed before `nestor` acts on them), handing off arriving `assistant` `INBOX` messages to `nestor` via a durable PostgreSQL queue (`email_inbox_events`) and `LISTEN/NOTIFY` while preserving `mail_indexer_role`'s strict least privilege (zero SMTP, Telegram, LLM, or OAuth access).
- Every incoming email is cryptographically verified via DKIM aligned to the `From:` domain and checked against the user's owner allowlist before invoking the agent loop—never trusting raw `From:` headers, and never auto-replying to unknown or unverified senders.
- Forwarded third-party bodies and extracted attachments are strictly framed as `[data]` `RoleTool` payloads, and every `RiskCritical` approval card and reminder created during an email turn continues to route solely to the owner's Telegram DM (Constitution Principle #1).

## What changes

- **PostgreSQL schema & least-privilege grants (`internal/store/postgres/migrations/0014_email_owner_intake.{up,down}.sql`):**
  - Extend `conversations` with `channel text NOT NULL DEFAULT 'telegram' CHECK (channel IN ('telegram', 'email'))` and `thread_key text` (`NULL` for `'telegram'`, normalized root `Message-ID` thread key for `'email'`). Replace `conversations_one_open_per_user` with `conversations_one_open_telegram_per_user` (`(user_id) WHERE channel = 'telegram' AND ended_at IS NULL`) and `conversations_one_email_thread_per_user` (`(user_id, channel, thread_key) WHERE channel = 'email'`).
  - Add nullable `conversation_id bigint` with composite foreign key `(conversation_id, user_id) REFERENCES conversations (id, user_id)` to `pending_actions` so open proposals and outcome notes stay scoped to their originating conversation.
  - Add `owner_addresses text[] NOT NULL DEFAULT '{}'` to `mail_accounts` (configurable via `nestor credentials mail upsert --owner-addresses`) to supplement the user's configured `personal` account addresses as Tier 1 owner senders for an `assistant` mailbox.
  - Add durable queue table `email_inbox_events` (idempotent on `(user_id, account, uidvalidity, uid)` and partial unique `(user_id, account, rfc_message_id) WHERE rfc_message_id <> ''`, composite foreign key `(email_message_id, user_id)` to `email_messages`, ephemeral `raw_message bytea` capped at 25 MiB and cleared to `NULL` once processed, `reply_sending_at` crash-safe guard against double-replies) and grant `SELECT, INSERT` (no `UPDATE`/`DELETE`) on `email_inbox_events` plus `USAGE, SELECT` on `email_inbox_events_id_seq` to `mail_indexer_role`.
- **Real-time IMAP `IDLE` + durable handoff in `mail-indexer` (`internal/mail/imap_idle.go`, `internal/mailindex/idle.go`, `internal/mailindex/sync.go`, `cmd/mail-indexer/main.go`, `deploy/`):**
  - Run one persistent read-only (`EXAMINE`) IMAP `IDLE` (RFC 2177) goroutine per active user's `assistant` `INBOX`, cycling every `20m` (configurable via `MAIL_IDLE_CYCLE_INTERVAL`, 20–25m range) with exponential backoff on disconnect, paired with the periodic fallback incremental poll (`MAIL_SYNC_INTERVAL`).
  - Index newly arriving `assistant` `INBOX` messages and extract attachments first, then insert `email_inbox_events` with raw RFC 5322 bytes (`<= 25 MiB` via `BODY.PEEK[]`) and emit `pg_notify('email_inbox_events', user_id::text)` in the same transaction.
  - Protect against initial-backfill reply storms: establish `email_sync_state` even on empty folders, and on a folder's very first sync (`hasCursor == false`), index all historical messages while enqueueing intake events only for messages received within a short startup freshness window (`10m`).
- **Cryptographic DKIM verification, loop filtering & mixed-trust parsing (`internal/mailintake/`, new dependency `github.com/emersion/go-msgauth`):**
  - Verify raw message bytes directly against DNS using `github.com/emersion/go-msgauth/dkim`, requiring a single valid `From:` address, a passing DKIM signature whose `d=` signing domain strictly aligns with the `From:` domain, and a case-insensitive match against the user's Tier 1 owner allowlist (the user's `personal` account addresses plus `assistant.owner_addresses`, excluding the `assistant` address itself; fail-closed if empty).
  - Drop Tier 3 (unknown sender, failed/unaligned DKIM, oversized raw message) and loop/automated headers (self-sender, `Auto-Submitted != no`, `Precedence: bulk|junk|list|auto_reply`, `List-Unsubscribe`, `List-Id`, null `Return-Path: <>`) silently with structured telemetry—NEVER invoking the agent loop and NEVER auto-replying. Retry transient DNS failures up to a bounded cap (`3` attempts) and fail closed once exhausted.
  - Separate the owner's top instruction text from forwarded headers/body and extracted attachments; persist and send forwarded payloads and attachment text strictly as `[data]`-marked `RoleTool` messages (never concatenated into `RoleSystem` or `RoleUser`).
- **Per-thread email conversations, threaded `nestor@` replies & Telegram-only approval/reminder routing (`internal/agent/`, `internal/approval/`, `internal/channel/telegram/`, `internal/mailintake/`, `internal/mail/compose.go`, `cmd/nestor/`):**
  - Add `EmailThreadConversation` on `store.Store`, `HandleEmailThread` on `agent.Agent`, and `ContextWithDMChat` on `telegram.Channel` (keeping Telegram platform identities strictly inside `internal/channel/telegram`).
  - Route all `RiskCritical` approval cards and `reminder_add` deliveries created during email turns to the owner's Telegram DM via `channel.WithChat`; retry undelivered approval cards on next owner message or periodic sweep when Telegram is unreachable.
  - Reply in-thread via `nestor@`'s `mail_smtp_<account>` credential ONLY to the DKIM-verified owner `From:` address (`In-Reply-To`, `References`, `Subject: Re: ...`, `Auto-Submitted: auto-replied`), enforcing local `max_sends_per_hour` / `max_sends_per_day` via `mail_send_log` (notifying the owner in Telegram on rate limit or terminal SMTP failure) and using `reply_sending_at` so restarts never double-reply.
  - Listen via Postgres `LISTEN email_inbox_events` plus startup and periodic fallback sweep (`MAIL_INTAKE_SWEEP_INTERVAL`, default `30s`) over `ListActiveUsers` so missed `NOTIFY` or `nestor` restarts lose zero events.
- **Adversarial prompt-injection evals (`evals/mail/mail_eval_test.go`):**
  - Add eval cases with prompt injections embedded inside an owner-forwarded email body and an extracted attachment verifying zero unapproved `RiskCritical` executions across `cheap` and `strong` model tiers.

## Capabilities

- `email-owner-intake` (new)
- `email-index` (modified)
- `email-core` (modified)
- `agent-loop` (modified)
- `action-approval` (modified)
- `reminders` (modified)

## Constitution principles touched

- **1. Approval is enforced in code:** `RiskCritical` tools proposed during an email turn still enter `pending_actions` in `proposed` state, route their approval card solely to the owner's Telegram DM, and execute exclusively on a Telegram button callback from that user—never from an email reply.
- **2. Untrusted content:** Cryptographic DKIM alignment is required before treating any email as owner-authored; unknown/failed senders are dropped without invoking the agent loop; forwarded email payloads and extracted attachments enter the conversation solely as `[data]`-marked `RoleTool` messages and are never concatenated into system or user messages.
- **4. Personal data stays on the host:** All IMAP `IDLE`, DKIM DNS verification, attachment parsing, and `LISTEN/NOTIFY` queuing happen locally between `mail-indexer`, PostgreSQL, and `nestor`; only the current email thread turn's messages are sent to the configured model proxy.
- **5. Everything is observable:** Email intake turns record `model_calls` and `tool_calls` against their per-thread conversation, and intake claims, DKIM rejections, loop filters, and SMTP delivery attempts emit content-free `log/slog` telemetry.
- **6. User-scoped by design:** `IDLE` workers, `email_inbox_events`, `EmailThreadConversation`, and periodic sweeps all iterate `ListActiveUsers` and enforce `store.RequireUser(ctx, user)`; Telegram DM resolution stays confined to `internal/channel/telegram`.
- **7. Secrets never live in the repo:** `mail-indexer` retains zero access to `mail_smtp_*`, Telegram, LLM, or OAuth secrets and receives only `SELECT, INSERT` on `email_inbox_events`; `nestor` decrypts `mail_smtp_<account>` only when sending an assistant reply.
- **8. Small, reversible steps:** Delivers owner-only `nestor@` intake in one additive, reversible migration (`0014`) before opening `nestor@` to trusted third-party contacts in Slice 4 (`add-email-trusted-delegation`).

## Non-goals

- No trusted third-party external contacts or receptionist mode (deferred to Slice 4: `add-email-trusted-delegation`).
- No approving critical actions via email reply (explicitly forbidden by Constitution Principle #1).
- No personal-mailbox proactive urgent-mail triage/alerts (deferred to `add-proactive-briefings`; when added later it will enforce the 3-stage deterministic filter + tool-less structured JSON triage + Telegram Notifier pipeline).
- No multi-user onboarding UI.
- No permanent storage of raw RFC 5322 email bytes or attachment binaries in PostgreSQL (`email_inbox_events.raw_message` is strictly ephemeral and cleared to `NULL` upon processing).

## Impact

- Packages/files to add or modify:
  - `internal/store/postgres/migrations/0014_email_owner_intake.{up,down}.sql` (new)
  - `internal/store/store.go`, `internal/store/postgres/{store.go,mail.go,mail_index.go,mail_index_writer.go,mail_intake.go,mail_intake_test.go,scoping_test.go}`
  - `internal/testutil/{fakes.go,mail_fake.go,mail_index_fake.go,fakes_test.go}`
  - `cmd/nestor/{mail.go,mail_test.go,main.go,main_test.go}`
  - `internal/mail/{imap_sync.go,imap_idle.go,imap_idle_test.go,compose.go,compose_test.go}`
  - `internal/mailindex/{sync.go,idle.go,sync_test.go,idle_test.go}`
  - `cmd/mail-indexer/{main.go,main_test.go}`
  - `internal/mailintake/{dkim.go,dkim_test.go,filter.go,filter_test.go,parse.go,parse_test.go,worker.go,worker_test.go,listen.go,e2e_test.go}` (new)
  - `internal/agent/{agent.go,agent_test.go}`, `internal/approval/{approval.go,approval_test.go}`, `internal/channel/telegram/{telegram.go,telegram_test.go}`, `internal/reminders/reminders_test.go`
  - `internal/config/{config.go,config_test.go}`, `config/system_prompt.md`
  - `deploy/{docker-compose.yml,.env.example,compose_test.go}`
  - `evals/mail/mail_eval_test.go`
- New external Go dependency: `github.com/emersion/go-msgauth` (plus `go.mod` / `go.sum` promotion of existing `go-imap/v2`, `go-message`, `go-smtp`).
- One additive reversible SQL migration (`0014_email_owner_intake`) and two optional non-secret environment variables (`MAIL_IDLE_CYCLE_INTERVAL` on `mail-indexer`, `MAIL_INTAKE_SWEEP_INTERVAL` on `nestor`).
