# Design: Isolated receptionist mode for trusted external contacts on nestor@

## Database schema (`0015_email_trusted_delegation`)

### `internal/store/postgres/migrations/0015_email_trusted_delegation.up.sql`

```sql
ALTER TABLE conversations
    DROP CONSTRAINT conversations_channel_check,
    ADD CONSTRAINT conversations_channel_check CHECK (channel IN ('telegram', 'email', 'trusted_email'));

CREATE TABLE trusted_email_contacts (
    id                  bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id             bigint NOT NULL REFERENCES users (id),
    email               text NOT NULL CHECK (char_length(email) BETWEEN 3 AND 254 AND email = lower(email)),
    display_name        text NOT NULL DEFAULT '' CHECK (char_length(display_name) <= 200),
    enabled             boolean NOT NULL DEFAULT true,
    capabilities        text[] NOT NULL DEFAULT '{schedule_meeting,intake_request}',
    max_replies_per_day integer NOT NULL DEFAULT 10 CHECK (max_replies_per_day BETWEEN 1 AND 200),
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now(),
    UNIQUE (user_id, email)
);

CREATE TABLE trusted_contact_send_log (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id       bigint NOT NULL REFERENCES users (id),
    contact_email text NOT NULL,
    thread_key    text NOT NULL,
    sent_at       timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX trusted_contact_send_log_lookup
    ON trusted_contact_send_log (user_id, contact_email, sent_at DESC);
```

### `internal/store/postgres/migrations/0015_email_trusted_delegation.down.sql`

```sql
DROP TABLE IF EXISTS trusted_contact_send_log;
DROP TABLE IF EXISTS trusted_email_contacts;

UPDATE conversations
SET ended_at = now()
WHERE channel = 'trusted_email' AND ended_at IS NULL;

DELETE FROM conversations WHERE channel = 'trusted_email';

ALTER TABLE conversations
    DROP CONSTRAINT conversations_channel_check,
    ADD CONSTRAINT conversations_channel_check CHECK (channel IN ('telegram', 'email'));
```

## Store interfaces and scoping (`internal/store`, `internal/store/postgres`, `internal/testutil`)

Add user-scoped structs and `store.Store` methods (all calling `store.RequireUser(ctx, user)` and verified in `TestUnscopedCallReturnsError`):
- Capability constants: `CapabilityScheduleMeeting = "schedule_meeting"`, `CapabilityIntakeRequest = "intake_request"`, `ChannelTrustedEmail = "trusted_email"`, `TrustedIntakeTaskPrefix = "[From "`.
- `TrustedEmailContact`: `{ID, UserID, Email, DisplayName, Enabled, Capabilities []string, MaxRepliesPerDay int, CreatedAt, UpdatedAt}`.
- `UpsertTrustedContact(ctx, user, contact) (TrustedEmailContact, error)`
- `GetTrustedContact(ctx, user, email) (TrustedEmailContact, error)` (`ErrTrustedContactNotFound` when absent)
- `ListTrustedContacts(ctx, user) ([]TrustedEmailContact, error)`
- `DeleteTrustedContact(ctx, user, email) error`
- `TrustedEmailThreadConversation(ctx, user, contactEmail, threadKey) (Conversation, error)` — keys `thread_key` as `"trusted:" + lower(contactEmail) + ":" + threadKey` under `channel = 'trusted_email'`.
- `CountTrustedContactSendsSince(ctx, user, contactEmail, since) (int, error)` and `CountTrustedThreadReplies(ctx, user, contactEmail, threadKey) (int, error)`.
- `RecordTrustedContactSend(ctx, user, contactEmail, threadKey, sentAt) error`.
- `ListOpenTrustedIntakeTasks(ctx, user, limit int) ([]Task, error)` — returns open tasks whose title starts with `"[From "` for surfacing on the owner's next Telegram interaction.

## CLI management (`cmd/nestor/mail_contacts.go`)

Add `nestor credentials mail-contacts` (does not require `SYSTEM_PROMPT_FILE`):
- `upsert <user-id> <email> [--name <display-name>] [--capabilities schedule_meeting,intake_request] [--max-replies-per-day 10] [--enabled true|false]`
- `list <user-id>`
- `disable <user-id> <email>`
- `delete <user-id> <email>`

## Tier 2 classification & isolated receptionist loop (`internal/mailintake/worker.go`, `internal/maildelegation/`)

1. **Tier 2 classification:** In `mailintake.Worker.processEvent`, after loop/automated filtering:
   - Run `VerifyOwnerDKIM`. If it succeeds -> Tier 1 owner intake as before.
   - If `reason == "sender_not_allowlisted"` (meaning DKIM **passed** with `d=` aligned to `From:`, but `From:` is not an owner address):
     - Call `Store.GetTrustedContact(ctx, user, candidateFrom)`.
     - If found and `contact.Enabled` and `DelegationHandler != nil`: dispatch to `DelegationHandler.HandleTrustedEmail(turnCtx, user, ev, *assistant, contact, detail)`.
     - Otherwise (unknown sender, disabled contact, or failed/unaligned DKIM): reject silently as Tier 3 (`CompleteEmailInboxEvent` `"rejected"`, `raw_message = NULL`, zero model calls, zero replies).
2. **Hard-isolated receptionist `Agent` & `tools.Registry` (`internal/maildelegation/handler.go`, `tools.go`):**
   - `Handler` constructs a dedicated `tools.Registry` containing **ONLY** the 4 receptionist tools, gated by `contact.Capabilities` via a per-request context (`WithContact`):
     - `calendar_free_busy` (`tools.RiskRead`, requires `schedule_meeting`): invokes a `CalendarAdapter` (`ListBusyWindows(ctx, user, start, end)` backed by `google-calendar__list_events`), strips ALL titles, descriptions, locations, and attendees, and computes bare `busy` and `free` intervals within working hours (`08:00..18:00` in owner's `TIMEZONE`). If Google Calendar MCP is unavailable, returns a clear `[data]` unavailability message so Nestor defers and logs an intake task.
     - `propose_trusted_meeting` (`tools.RiskCritical`, Decision B1, requires `schedule_meeting`): validates `start`, `end`, `title`, and `confirmation_note`; checks `contact` + `assistant` send rate limits; formats a clear Telegram DM approval card preview showing contact name/email, start/end time, title, and confirmation email summary. When the owner taps **Approve** in Telegram, `Execute` atomically calls `CalendarAdapter.CreateEvent(...)` (`google-calendar__create_event`) AND sends the confirmation reply via `nestor@` SMTP strictly to `contact.Email` (recording `mail_send_log` and `trusted_contact_send_log`). If the owner rejects or the card expires, nothing is booked and no external email is sent.
     - `intake_add_request` (`tools.RiskReversible`, requires `intake_request`): calls `st.AddTask` with title `fmt.Sprintf("[From %s] %s (thread %s)", contactLabel, summary, shortRef)`.
     - `nestor_reply_thread` (`tools.RiskReversible`, enabled for all enabled Tier 2 contacts): **has no `to` parameter**—locks `To:` in Go code to `contact.Email`, enforces per-contact daily cap (`MaxRepliesPerDay`), max replies per thread (`5`), and `assistant` account hourly/daily caps, sends via `nestor@` SMTP with `In-Reply-To`, `References`, `Auto-Submitted: auto-replied`, and records both `mail_send_log` and `trusted_contact_send_log`.
   - `Handler` persists the contact's sanitized email body and any attachment metadata/text strictly as `[data]`-marked `RoleTool` messages (paired with a synthetic `RoleUser` stub `"New email from trusted contact."`) inside `TrustedEmailThreadConversation`.
   - Unlike Tier 1 owner intake, `maildelegation.Handler` does **not** auto-send the model's final text turn as an email unless `nestor_reply_thread` was called (or sends a single thread-locked reply if `nestor_reply_thread` wasn't called yet and reply caps allow, keeping replies bounded to at most 1 per turn).

## Surfacing intake requests in Telegram (`internal/agent/agent.go`)

- In `Agent.HandleMessage` (Telegram turns only, never in `HandleEmailThread` or receptionist turns): if open `[From ...]` tasks exist (`ListOpenTrustedIntakeTasks(ctx, user, 5)`), include a concise `[data]`-marked `RoleTool` summary in the turn's model context (never in `RoleSystem` or `RoleUser`) so Nestor can mention pending trusted-contact requests naturally.

## External dependencies

None (reuses existing `pgx/v5`, `go-msgauth/dkim`, `go-imap/v2`, `go-smtp`, and Google Calendar MCP tools).

## Failure modes

| Failure mode | Behaviour |
|---|---|
| Google Calendar MCP unavailable during `calendar_free_busy` | Tool returns a `[data]` unavailability error; receptionist apologizes/defers via `nestor_reply_thread` and logs an `intake_add_request` task for the owner. |
| Owner rejects or lets `propose_trusted_meeting` approval card expire | No calendar event is created and no confirmation email is sent; owner handles follow-up directly. |
| Trusted contact sends rapid or looping messages | Per-contact daily cap (`max_replies_per_day`), per-thread reply cap (`5`), account-wide `mail_send_log` caps, and `Auto-Submitted` loop filter stop replies and notify owner in Telegram if caps are hit. |
| DKIM failure or temporary DNS outage on trusted contact's domain | Treated as unverified Tier 3 (or transient DKIM retry up to 3 attempts); never fails open to Tier 2. |

## Testing approach

- **Migration, scoping & CLI (`internal/store/postgres/{trusted_contacts_test.go,scoping_test.go}`, `cmd/nestor/mail_contacts_test.go`):** Verify `0015` up/down, `TestUnscopedCallReturnsError` for all new methods, 2-user isolation of `trusted_email_contacts` and `trusted_email` conversations, and CLI `upsert`/`list`/`disable`/`delete`.
- **Unit tests (`internal/maildelegation/*_test.go`, `internal/mailintake/worker_test.go`, `internal/agent/agent_test.go`):** Verify Tier 2 DKIM + allowlist classification, hard-isolated toolset (zero personal mail/Drive/Contacts/skills), `calendar_free_busy` stripping all titles/descriptions/attendees, `nestor_reply_thread` recipient locking + per-contact/per-thread caps, `propose_trusted_meeting` B1 Telegram card + atomic booking + confirmation email, `intake_add_request` + Telegram surfacing as `[data]`.
- **2-user Postgres integration & adversarial evals (`internal/maildelegation/e2e_test.go`, `evals/mail/mail_eval_test.go`):** Verify 2-user Postgres E2E flow and verify against `cheap` and `strong` models that prompt injection from a trusted contact cannot access private data, email third parties, or book calendar events without owner Telegram approval.
