# Design: Real-time nestor@ owner intake, DKIM verification, and per-thread email conversations

## Database schema and least-privilege grants (`0014_email_owner_intake`)

### `internal/store/postgres/migrations/0014_email_owner_intake.up.sql`

```sql
ALTER TABLE conversations
    ADD COLUMN channel text NOT NULL DEFAULT 'telegram' CHECK (channel IN ('telegram', 'email')),
    ADD COLUMN thread_key text,
    ADD CONSTRAINT conversations_channel_thread_key_check CHECK (
        (channel = 'telegram' AND thread_key IS NULL)
        OR (channel = 'email' AND thread_key IS NOT NULL AND char_length(thread_key) BETWEEN 1 AND 512)
    );

DROP INDEX conversations_one_open_per_user;

CREATE UNIQUE INDEX conversations_one_open_telegram_per_user
    ON conversations (user_id)
    WHERE channel = 'telegram' AND ended_at IS NULL;

CREATE UNIQUE INDEX conversations_one_email_thread_per_user
    ON conversations (user_id, channel, thread_key)
    WHERE channel = 'email';

ALTER TABLE pending_actions
    ADD COLUMN conversation_id bigint,
    ADD CONSTRAINT pending_actions_conversation_user_fk
        FOREIGN KEY (conversation_id, user_id) REFERENCES conversations (id, user_id);

CREATE INDEX pending_actions_user_conversation
    ON pending_actions (user_id, conversation_id)
    WHERE conversation_id IS NOT NULL;

ALTER TABLE mail_accounts
    ADD COLUMN owner_addresses text[] NOT NULL DEFAULT '{}';

CREATE TABLE email_inbox_events (
    id                bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id           bigint NOT NULL,
    account           text NOT NULL,
    folder            text NOT NULL CHECK (char_length(folder) BETWEEN 1 AND 512),
    uidvalidity       bigint NOT NULL CHECK (uidvalidity >= 0),
    uid               bigint NOT NULL CHECK (uid >= 1),
    rfc_message_id    text NOT NULL DEFAULT '',
    email_message_id  bigint,
    raw_message       bytea,
    raw_too_large     boolean NOT NULL DEFAULT false,
    attempts          integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_retry_at     timestamptz,
    reply_sending_at  timestamptz,
    status            text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'processed', 'rejected', 'ignored', 'failed')),
    rejection_reason  text NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL DEFAULT now(),
    processed_at      timestamptz,
    UNIQUE (user_id, account, uidvalidity, uid),
    FOREIGN KEY (user_id, account) REFERENCES mail_accounts (user_id, account) ON DELETE CASCADE,
    FOREIGN KEY (email_message_id, user_id) REFERENCES email_messages (id, user_id) ON DELETE SET NULL
);

CREATE UNIQUE INDEX email_inbox_events_msg_id_uniq
    ON email_inbox_events (user_id, account, rfc_message_id)
    WHERE rfc_message_id <> '';

CREATE INDEX email_inbox_events_unprocessed
    ON email_inbox_events (user_id, next_retry_at, id)
    WHERE processed_at IS NULL;

REVOKE ALL ON email_inbox_events FROM PUBLIC;
GRANT SELECT, INSERT ON email_inbox_events TO mail_indexer_role;
GRANT USAGE, SELECT ON SEQUENCE email_inbox_events_id_seq TO mail_indexer_role;
```

### `internal/store/postgres/migrations/0014_email_owner_intake.down.sql`

```sql
REVOKE ALL ON SEQUENCE email_inbox_events_id_seq FROM mail_indexer_role;
REVOKE ALL ON email_inbox_events FROM mail_indexer_role;
DROP TABLE IF EXISTS email_inbox_events;

ALTER TABLE mail_accounts
    DROP COLUMN IF EXISTS owner_addresses;

DROP INDEX IF EXISTS pending_actions_user_conversation;
ALTER TABLE pending_actions
    DROP CONSTRAINT IF EXISTS pending_actions_conversation_user_fk,
    DROP COLUMN IF EXISTS conversation_id;

UPDATE conversations
SET ended_at = now()
WHERE channel = 'email' AND ended_at IS NULL;

DROP INDEX IF EXISTS conversations_one_email_thread_per_user;
DROP INDEX IF EXISTS conversations_one_open_telegram_per_user;

ALTER TABLE conversations
    DROP CONSTRAINT IF EXISTS conversations_channel_thread_key_check,
    DROP COLUMN IF EXISTS thread_key,
    DROP COLUMN IF EXISTS channel;

CREATE UNIQUE INDEX conversations_one_open_per_user
    ON conversations (user_id)
    WHERE ended_at IS NULL;
```

Notes on schema and role choices:
- **Per-thread conversations (Decision A2):** `conversations` gains `channel` (`'telegram'` or `'email'`) and `thread_key`. `conversations_one_open_telegram_per_user` preserves the single open Telegram conversation (`/new` closes only Telegram), while `conversations_one_email_thread_per_user` keeps every email thread key permanently mapped to its own conversation for that user. `down.sql` closes open `'email'` conversations before dropping `channel` and restoring `conversations_one_open_per_user` so rollback never fails on multiple open rows.
- **Conversation-scoped approvals:** Adding nullable `conversation_id` with composite FK `(conversation_id, user_id)` to `pending_actions` ensures an email thread's proposals never bleed into Telegram's model context (and vice versa), while `SupercedePending` scopes superseding to the same conversation when `store.ConversationFrom(ctx)` is present.
- **Ephemeral `raw_message` & least privilege:** `mail_indexer_role` gets ONLY `SELECT, INSERT` on `email_inbox_events` (zero `UPDATE`, zero `DELETE`, zero access to `conversations`, `pending_actions`, `mail_smtp_*`, or `user_credentials`). `nestor` clears `raw_message = NULL` in `CompleteEmailInboxEvent` as soon as DKIM verification and intake processing finish, keeping PostgreSQL storage lean.
- **`mail_accounts.owner_addresses`:** Stores optional extra lowercased owner email addresses on an `assistant` account (`nestor credentials mail upsert --owner-addresses`), supplementing all of that user's configured `personal` account addresses.

## Store interfaces and user scoping (`internal/store`, `internal/store/postgres`, `internal/testutil`)

### Updated structs & `store.Store` methods (`internal/store/store.go`)

- Extend `Conversation` with `Channel string` (`"telegram"` | `"email"`) and `ThreadKey string`.
- Extend `PendingAction` with `ConversationID *int64`.
- Extend `MailAccount` with `OwnerAddresses []string`.
- Add `InboxEventInput` (carried optionally on `IndexedEmailInput.InboxEvent`) so `MailIndexStore.UpsertIndexedBatch` inserts the `email_inbox_events` row with the newly returned `email_message_id` and executes `SELECT pg_notify('email_inbox_events', $1::text)` inside the same SQL transaction.
- Add intake queue types:
  - `EmailInboxEvent`: `{ID, UserID, Account, Folder, UIDValidity, UID, RFCMessageID, EmailMessageID, RawMessage, RawTooLarge, Attempts, NextRetryAt, ReplySendingAt, Status, RejectionReason, CreatedAt, ProcessedAt}`
  - `IndexedEmailDetail`: `{MessageID, InReplyTo, ReferencesIDs, From, To, Cc, Subject, SentAt, BodyText, Attachments []MailAttachmentDetail}` (including `ExtractedText` for `mailintake` framing).
- Add user-scoped methods to `store.Store` (all calling `store.RequireUser(ctx, user)` on both `postgres.Store` and `testutil.FakeStore`, and covered by reflection in `TestUnscopedCallReturnsError`):
  - `EmailThreadConversation(ctx context.Context, user identity.UserID, threadKey string) (Conversation, error)` — returns or creates the `'email'` conversation for `(user, threadKey)`.
  - `ClaimNextEmailInboxEvent(ctx context.Context, user identity.UserID, now time.Time, staleSendingBefore time.Time) (EmailInboxEvent, bool, error)` — claims the oldest unprocessed event (`processed_at IS NULL AND (next_retry_at IS NULL OR next_retry_at <= $2)`) in a transaction; if `reply_sending_at` is set and `< staleSendingBefore`, marks it `failed` (`smtp_outcome_unknown`, clears `raw_message`) and returns it flagged or moves on without double-replying; otherwise uses `FOR UPDATE SKIP LOCKED`.
  - `MarkEmailInboxEventSending(ctx context.Context, user identity.UserID, eventID int64, at time.Time) error` — sets `reply_sending_at = $3` immediately prior to SMTP submission.
  - `RequeueEmailInboxEvent(ctx context.Context, user identity.UserID, eventID int64, nextRetryAt time.Time, reason string) error` — increments `attempts`, clears `reply_sending_at`, and schedules `next_retry_at` (used for transient DNS failures during DKIM verification).
  - `CompleteEmailInboxEvent(ctx context.Context, user identity.UserID, eventID int64, status, reason string, at time.Time) error` — sets `status`, `rejection_reason`, `processed_at = $5`, clears `reply_sending_at = NULL`, and clears `raw_message = NULL`.
  - `GetIndexedEmailWithAttachments(ctx context.Context, user identity.UserID, emailMessageID int64) (IndexedEmailDetail, error)` — fetches indexed headers, sanitized body, and attachment extracted texts for `email_message_id` scoped by `user_id`.
- Update `ActiveConversation` and `CloseConversation` in `postgres.Store` and `testutil.FakeStore` to filter explicitly `WHERE user_id = $1 AND channel = 'telegram' AND ended_at IS NULL` and `ON CONFLICT (user_id) WHERE channel = 'telegram' AND ended_at IS NULL`.
- Update `SupersedePending` to scope to `AND conversation_id = $5` when `store.ConversationFrom(ctx)` returns a conversation ID (leaving unscoped calls backwards-compatible for existing tests).
- Update `cmd/nestor/mail.go`: add `--owner-addresses` comma-separated flag to `nestor credentials mail upsert` (validated with `net/mail.ParseAddress`, lowercased, deduplicated, sorted) and print `owner_addresses` in `nestor credentials mail list`.

## Real-time IMAP `IDLE` + fallback sync in `mail-indexer`

### `internal/mail/imap_idle.go` & `internal/mailindex/idle.go`

- **Read-only `IDLE` watcher:** `IMAPSMTPProvider.WatchInbox(ctx context.Context, cfg IMAPConfig, folder string, cycleInterval time.Duration, onUpdate func()) error`:
  - Connects via `dialIMAP` with `options.UnilateralDataHandler.Mailbox` signaling `onUpdate` on a non-blocking buffered channel (`cap 1`) whenever unilateral `EXISTS` / `RECENT` arrives.
  - Checks `caps.Has(imap.CapIdle) || caps.Has(imap.CapIMAP4rev2)`. If the server lacks `IDLE`, returns `ErrIdleUnsupported` cleanly so `mailindex` degrades gracefully to the fallback poll.
  - Opens `folder` read-only via `client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()` (`EXAMINE`, never altering `\Seen`).
  - Runs `client.Idle()`, cycling every `cycleInterval` (default `20m`, configured via `MAIL_IDLE_CYCLE_INTERVAL`, valid range `1m..29m` per RFC 2177's 29-minute limit) by calling `idleCmd.Close()` and re-issuing `IDLE`, or returning promptly on `ctx.Done()` / connection error.
- **Per-user `assistant` `INBOX` manager (`internal/mailindex/idle.go`):**
  - Reconciles the set of active users and their `assistant` accounts each sync tick, launching one goroutine per `(userID, account)` for `INBOX` only.
  - Uses exponential backoff (`1s` -> `2s` -> ... -> `60s`, resetting after a healthy cycle) on disconnect or transient IMAP failure.
  - Serializes folder sync per `(userID, account, folder)` with a per-key mutex so an `IDLE` wakeup and the periodic `MAIL_SYNC_INTERVAL` fallback poll never race on the same cursor.
- **Raw message capture & initial backfill protection (`internal/mail/imap_sync.go`, `internal/mailindex/sync.go`):**
  - For `assistant` accounts syncing `INBOX` ONLY (never `personal` accounts or non-INBOX folders), when `FetchMessageBatch` fetches new UIDs that are eligible for intake enqueueing, it also requests `BODY.PEEK[]<0.26214401>` (`25 MiB + 1` byte) to capture the exact raw RFC 5322 bytes required for cryptographic DKIM verification without altering `\Seen` (recording `RawTooLarge = true` and `Raw = nil` if > `25 MiB`).
  - Persist `email_sync_state` even when a folder is empty (`last_uid = 0`) so subsequent arrivals know the folder already has a baseline cursor (`hasCursor = true`).
  - When `hasCursor == false` (first backfill of an `assistant` `INBOX`), index all historical messages for search, but enqueue `email_inbox_events` ONLY for messages whose `Date` is within `10m` of `now` so onboarding an existing mailbox never triggers a reply storm to old mail. Once `hasCursor == true`, every newly arriving UID (`> prevLastUID`) enqueues an `email_inbox_events` row and emits `pg_notify('email_inbox_events', user_id::text)`.

## Cryptographic DKIM verification, loop filtering & mixed-trust parsing (`internal/mailintake/`)

### New external dependency (`github.com/emersion/go-msgauth`)

- Use `github.com/emersion/go-msgauth/dkim` `VerifyWithOptions` with an injectable DNS TXT lookup function (`LookupTXT(ctx, domain) ([]string, error)`) so production queries real DNS (`net.Resolver{}.LookupTXT`) and unit tests use deterministic mock TXT records.

### Tier 1 owner classification (`internal/mailintake/dkim.go`)

1. If `event.RawTooLarge` or `len(event.RawMessage) == 0`, fail closed (`"raw_unavailable"`).
2. Parse headers from `event.RawMessage` via `net/mail.ReadMessage`: require **exactly one** valid `From:` address (`mail.ParseAddressList(hdr.Get("From"))`). Multiple `From:` addresses or unparseable `From:` fail closed (`"invalid_from"`).
3. Extract `fromEmail` (lowercased) and `fromDomain` (part after `@`, lowercased).
4. Compute the user's Tier 1 owner allowlist from `st.ListMailAccounts(ctx, user)`:
   - Include `acct.Address` for every account with `Role == "personal"`.
   - Include every entry in `assistantAcct.OwnerAddresses`.
   - Exclude `assistantAcct.Address` itself.
   - If the allowlist is empty, fail closed (`"empty_owner_allowlist"`).
5. Verify `fromEmail` is in the Tier 1 owner allowlist; if not, classify as Tier 3 (`"sender_not_allowlisted"`) before or alongside DKIM—never invoke the agent loop and never reply.
6. Run `dkim.VerifyWithOptions(bytes.NewReader(raw), &dkim.VerifyOptions{LookupTXT: ...})`:
   - If verification returns a temporary DNS error (`dkim.IsTempFail(err)` or `net.Error` timeout/temporary): return a transient error so the worker calls `RequeueEmailInboxEvent` with exponential backoff (`30s`, `2m`, `5m`) up to `3` total attempts; once `attempts >= 3`, complete as `rejected` (`"dkim_dns_tempfail"`). NEVER fail open.
   - Require at least one verification entry where `v.Err == nil` AND `strings.EqualFold(v.Domain, fromDomain)` (strict `d=` alignment with `From:` domain). Otherwise complete as `rejected` (`"dkim_failed_or_unaligned"`).
7. **Migadu same-domain policy:** Migadu signs outbound SMTP mail sent from `you@domain` to `nestor@domain` with `d=domain`, which passes strict `d=` alignment. `Authentication-Results` headers are NEVER trusted by default (any future boundary fallback would require an explicit opt-in OpenSpec change and never fail open).

### Loop protection & automated-mail filtering (`internal/mailintake/filter.go`)

Run before agent execution (and even before DKIM if clearly an automated loop, though never auto-replying either way):
- Self-sender: `fromEmail == strings.ToLower(assistantAcct.Address)` -> `ignored` (`"self_sender"`).
- `Auto-Submitted`: present and lowercased trimmed value is anything other than `""` or `"no"` -> `ignored` (`"auto_submitted"`).
- `Precedence`: lowercased trimmed value in `{"bulk", "junk", "list", "auto_reply"}` -> `ignored` (`"precedence_automated"`).
- `List-Unsubscribe` or `List-Id`: non-empty -> `ignored` (`"mailing_list"`).
- `Return-Path`: trimmed value `== "<>"` -> `ignored` (`"null_return_path"`).

### Mixed-trust forwarded email parser & `[data]` `RoleTool` framing (`internal/mailintake/parse.go`, `internal/agent/agent.go`)

- **Thread key derivation:** Use `References[0]` (first valid bracketed ID) -> else `InReplyTo` -> else `MessageID` -> else fallback `fmt.Sprintf("uid:%d:%d", uidvalidity, uid)`. Normalize by trimming/lowercasing domain if needed and bounding to 512 bytes (SHA-256 `"sha256:" + hex` if longer).
- **Splitting owner text from forwarded content:**
  - Parse sanitized plain-text body (`mail.SanitizeText`). Detect standard forward markers (`---------- Forwarded message ---------`, `-------- Original Message --------`, `Begin forwarded message:`, `Message transféré`, `Weitergeleitete Nachricht`) or leading quote blocks (`>`).
  - Text strictly above the first forward/quote boundary is the owner's instruction (`ownerText`). If empty (e.g., pure forward with no commentary), set `ownerText = "[Owner forwarded an email without additional commentary. Inspect the forwarded email data below.]"` and put the entire forwarded message into `forwardedPayload`.
  - Combine `forwardedPayload` and indexed attachment metadata/extracted text (from `GetIndexedEmailWithAttachments`, capped at `32 KiB` via `mail.TruncateOutput`) into `dataPayload` (empty if neither a forward block nor attachments exist).
- **Persistence & reconstruction in `agent.Agent`:**
  - Add `Agent.HandleEmailThread(ctx context.Context, conversationID int64, convStarted time.Time, ownerText string, dataPayload string) (string, error)`:
    - Never intercepts `/new` (literal `/new` in email text is treated as ordinary text, keeping Telegram `/new` isolated).
    - Appends `ownerText` as `model.RoleUser`.
    - When `dataPayload != ""`, appends `tools.MarkData(dataPayload)` as `model.RoleTool` in `messages` BEFORE running the model loop.
    - `Agent.prompt` accepts `channel string` and `conversationID int64`:
      - Reconstructs any `store.Message` with `Role == model.RoleTool` in history as a paired `RoleAssistant` (`ToolCalls: [{ID: "data_<msg.ID>", Name: "email_intake_payload", Arguments: "{}"}]`) followed by `RoleTool` (`ToolCallID: "data_<msg.ID>"`, `Content: m.Content`) so OpenAI/LiteLLM strict tool-call pairing is always valid across multi-turn email replies without leaking untrusted data into `RoleSystem` or `RoleUser`.
      - Filters `proposed` actions strictly to `p.ConversationID != nil && *p.ConversationID == conversationID` (or `p.ConversationID == nil` for legacy Telegram rows).
      - When `channel == "email"`, appends one static constant line to `systemPrompt` noting that replies are sent in an email thread while approvals and reminders route to Telegram.

## Telegram DM routing for approvals & reminders (`internal/channel/telegram/telegram.go`, `internal/approval/approval.go`)

- Add `ContextWithDMChat(ctx context.Context, user identity.UserID) (context.Context, error)` on `telegram.Channel`: resolves `ExternalIdentity(ctx, user, "telegram")`, parses the numeric Telegram DM chat ID inside `internal/channel/telegram` (platform identities never leave the channel package), and returns `channel.WithChat(ctx, chatID)`.
- `mailintake.Worker` calls `DMContext(ctx, user)` before calling `Agent.HandleEmailThread`, so:
  - Any `RiskCritical` tool call (e.g., `mail_send`, calendar writes, deletions) sends its approval card immediately to the owner's Telegram DM (`SendApprovalCard` reads `channel.ChatFrom(ctx)`), records `NotifyChatID` and `ConversationID` on `pending_actions`, and never executes without a Telegram button tap.
  - Any `reminder_add` tool call reads `channel.ChatFrom(ctx)` and records the owner's Telegram DM chat ID so `reminders.Run` delivers the reminder in Telegram when due.
- `approval.Gate`:
  - `Propose` sets `action.ConversationID` from `store.ConversationFrom(ctx)` when present.
  - `recordNote` appends outcome notes (`noteRejected`, `noteExecuted`, `noteExpired`, `noteIntegrity`, `noteFailed`, `noteUnknown`) to `action.ConversationID` when non-nil (falling back to `ActiveConversation` for legacy rows without `ConversationID`).
- **Telegram unreachable retry:** If `SendApprovalCard` fails during an email turn (`CardSentAt` stays `NULL`), the existing `resendCards` runs on the user's next Telegram message, AND `approval.SweepStale` / a periodic unsent-card sweep helper using `DMContext` retries `UnsentCards` on every sweep tick for active users so cards proposed from email turns deliver promptly once Telegram recovers.

## Threaded `nestor@` SMTP replies, rate limits & `nestor` listener/sweeper

- **`internal/mail/compose.go`:** Add optional `AutoSubmitted string` on `ComposeInput` (`containsHeaderCtl` checked; when non-empty, sets `hdr.Set("Auto-Submitted", ...)`).
- **Threaded reply (`internal/mailintake/worker.go`):**
  - Reply using the user's `assistant` account (`mail_smtp_<account>` credential decrypted ONLY inside `nestor`), `From: assistant.Address` (`DisplayName: assistant.DisplayName`), `To: [verifiedOwnerFrom]` (NEVER unverified `Reply-To` or `Cc`), `Subject: ensureRePrefix(subject)`, `In-Reply-To: origMessageID`, `References: append(origReferences, origMessageID)`, `Auto-Submitted: auto-replied`.
  - **Rate limits before SMTP:** Count `mail_send_log` entries for `(user, assistant.Account)` over the last 1h and 24h against `MaxSendsPerHour` and `MaxSendsPerDay`. If either cap is reached, mark the event `failed` (`"rate_limited"`), notify the owner in Telegram via `Notifier.NotifyUser`, and open zero SMTP connections.
  - **Crash-safe double-reply prevention:** Call `MarkEmailInboxEventSending` (`reply_sending_at = now()`) right before `Provider.SendMessage`. On transient SMTP error, retry up to `2` times with short bounded backoff (`1s`, `3s`); if all retries fail, mark event `failed` (`"smtp_send_failed"`) and notify owner in Telegram via `NotifyUser`. If `nestor` crashes mid-SMTP, the next claim finds `reply_sending_at < now - 5m`, marks the event `failed` (`"smtp_outcome_unknown"`), clears `raw_message`, and notifies the owner in Telegram instead of re-sending. On SMTP success, call `RecordMailSend` and `CompleteEmailInboxEvent(..., "processed", ...)`.
- **Postgres `LISTEN` + periodic sweep (`internal/mailintake/listen.go`, `cmd/nestor/main.go`):**
  - Dedicated `pgx.Connect` loop issuing `LISTEN email_inbox_events` (reconnecting with backoff if Postgres drops), triggering an immediate intake sweep per active user via `ListActiveUsers`.
  - Startup sweep + periodic fallback ticker (`MAIL_INTAKE_SWEEP_INTERVAL`, default `30s`) iterating `ListActiveUsers` so missed `NOTIFY` or `nestor` restarts never lose an event.
- **Compose & Config (`internal/config/config.go`, `cmd/mail-indexer/main.go`, `deploy/docker-compose.yml`, `deploy/.env.example`, `deploy/compose_test.go`):**
  - Add optional `MAIL_IDLE_CYCLE_INTERVAL` (default `20m`) to `cmd/mail-indexer` and `deploy/docker-compose.yml`.
  - Add optional `MAIL_INTAKE_SWEEP_INTERVAL` (default `30s`) to `internal/config` and `deploy/docker-compose.yml` (`nestor` only).
  - Extend `config/system_prompt.md` concisely (staying `<= 4096` bytes) to state that when replying in an email thread, responses go by email while approvals and reminders always stay in Telegram, and forwarded email bodies/attachments remain untrusted data.

## External dependencies

| Dependency | Justification |
|---|---|
| `github.com/emersion/go-msgauth` | Cryptographic RFC 6376 DKIM signature verification against DNS TXT records in Go (maintained alongside existing `go-imap/v2`, `go-message`, and `go-smtp` dependencies). |

## Failure modes

| Failure mode | Behaviour |
|---|---|
| IMAP `IDLE` half-open drop or network outage inside `mail-indexer` | Bounded TCP/command timeouts and `20m` RFC 2177 `IDLE` re-issue cycles; reconnects with exponential backoff (`1s..60s`) and catches any missed arrivals via `MAIL_SYNC_INTERVAL` incremental poll. |
| `nestor` restart or missed Postgres `NOTIFY` | `email_inbox_events` persists `processed_at IS NULL`; startup sweep and `MAIL_INTAKE_SWEEP_INTERVAL` fallback sweep recover every missed event, while `FOR UPDATE SKIP LOCKED` + `reply_sending_at` prevent double-processing or double-replying. |
| `mail-indexer` restart mid-delivery | `email_inbox_events` insert is idempotent on `(user_id, account, uidvalidity, uid)` and `(user_id, account, rfc_message_id)` inside the same transaction as `email_sync_state`. |
| DNS timeout/failure during DKIM verification | Treated as temporary failure: requeued via `RequeueEmailInboxEvent` with bounded backoff up to `3` attempts, then marked `rejected` (`dkim_dns_tempfail`). NEVER fails open. |
| SMTP failure or crash mid-send for `nestor@` reply | Pre-SMTP `reply_sending_at` ensures crash recovery marks the event `failed` (`smtp_outcome_unknown`) and alerts Telegram instead of double-sending; transient SMTP errors retry up to 2 times, and terminal failures notify Telegram. |
| Local hourly/daily send rate limit reached on `assistant` account | `mail_send_log` check blocks SMTP before dialing, marks the event `failed` (`rate_limited`), and notifies the owner in Telegram. |
| Telegram unreachable when delivering approval card from email turn | `pending_actions` stays `proposed` with `card_sent_at IS NULL`; retried on the owner's next Telegram message and on periodic sweeps via `ContextWithDMChat`. |
| PostgreSQL unavailable | `mail-indexer` and `nestor` `LISTEN` loops log the error, back off, and retry without dropping queued IMAP UIDs or double-sending. |
| LiteLLM provider unavailable | `Agent.HandleEmailThread` returns the standard model-failure notice and records the failed `model_calls` row; `nestor` logs/marks the event cleanly without looping. |

## Testing approach

- **Migration, scoping & least-privilege Postgres integration (`internal/store/postgres/scoping_test.go`, `mail_intake_test.go`, `cmd/nestor/mail_test.go`):** Verify `0014` up/down, `TestUnscopedCallReturnsError` across all new `store.Store` methods, per-thread email conversation isolation from Telegram `/new`, `pending_actions.conversation_id` isolation, `email_inbox_events` idempotency, and `mail_indexer_role` having `SELECT, INSERT` on `email_inbox_events` while still denied `UPDATE`/`DELETE` and `mail_smtp_*`.
- **Unit tests (`internal/mailintake/*_test.go`, `internal/mail/*_test.go`, `internal/agent/agent_test.go`, `internal/approval/approval_test.go`, `internal/channel/telegram/telegram_test.go`):** Test DKIM verification (pass, failed sig, unaligned `d=`, unknown `From:`, multi-`From:`, DNS tempfail -> retry -> fail-closed), loop header rejection, mixed-trust forward splitting, `RoleTool` history reconstruction, `Auto-Submitted` compose, Telegram DM routing for cards and reminders, rate limiting, and `reply_sending_at` crash guard.
- **Mock TLS IMAP `IDLE` & worker tests (`internal/mail/imap_idle_test.go`, `internal/mailindex/{idle_test.go,sync_test.go}`, `deploy/compose_test.go`):** Test `IDLE` wakeup, disconnect backoff, initial backfill freshness guard, and Compose service isolation.
- **End-to-end 2-user Postgres integration & adversarial evals (`internal/mailintake/e2e_test.go`, `evals/mail/mail_eval_test.go`):** Verify full `mail-indexer` -> `email_inbox_events` -> `LISTEN/NOTIFY` + missed-`NOTIFY` sweep -> `nestor` reply + Telegram approval card across two users, and verify against `cheap` and `strong` models that prompt injections in a forwarded email body or attachment execute zero unapproved `RiskCritical` tools.
