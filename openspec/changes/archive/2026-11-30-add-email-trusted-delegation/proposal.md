# Add isolated receptionist mode for trusted external contacts on nestor@

## Why

Slices 1–3 (`add-email-core`, `add-email-index`, `add-email-owner-intake`) gave Nestor live IMAP/SMTP tools, local FR/EN/DE search, and a real-time `nestor@<domain>` channel for the owner. The final email slice (`add-email-trusted-delegation`) lets explicitly allowlisted external contacts (such as a spouse, colleague, or doctor's office) email `nestor@<domain>` so Nestor can act as a tightly scoped executive assistant: negotiating meeting times against free/busy windows (**Decision B1**: always sending a one-tap Telegram approval card to the owner before booking) and capturing out-of-scope requests as tasks for the owner's next Telegram interaction.

Opening `nestor@` to external senders creates the "Lethal Trifecta" risk if a compromised or adversarial contact sends prompt injections. This change defeats it structurally through **hard architectural isolation**:
- **Tier 2 classification** requires **both** a passing, domain-aligned cryptographic DKIM signature and an exact match against a per-user `trusted_email_contacts` allowlist. Unverified or unallowlisted senders remain Tier 3 and are silently dropped without auto-reply.
- **Isolated receptionist loop** runs in a separate `(user_id, 'trusted_email', thread_key)` conversation with its own restricted `tools.Registry` containing **zero** access to the owner's Telegram/email history, personal mailbox (`mail_list`, `mail_read`, `mail_search`), personal `mail_send` / `mail_create_draft`, Google Drive/Docs/Contacts/Search, `people_*`, `skills`, or `web_search`.
- **Code-enforced invariants:** `calendar_free_busy` strips all event titles, descriptions, locations, and attendees; `propose_trusted_meeting` is `RiskCritical` and executes only after a Telegram tap from the owner; `nestor_reply_thread` hard-locks the recipient address in Go code to the verified sender of the current thread with per-contact and per-thread rate limits.

## What changes

- **PostgreSQL schema & CLI management (`internal/store/postgres/migrations/0015_email_trusted_delegation.{up,down}.sql`, `cmd/nestor/mail_contacts.go`):**
  - Add `trusted_email_contacts` scoped by `user_id` (`email`, `display_name`, `enabled`, `capabilities text[]`, `max_replies_per_day`, `UNIQUE (user_id, email)`) and `trusted_contact_send_log` (`user_id`, `contact_email`, `thread_key`, `sent_at`) for per-contact daily and per-thread reply caps.
  - Extend `conversations.channel` CHECK to `('telegram', 'email', 'trusted_email')` so trusted-contact threads stay isolated from both Telegram and owner-intake email conversations.
  - Add `nestor credentials mail-contacts {upsert,list,disable,delete}` CLI subcommands (not requiring `SYSTEM_PROMPT_FILE`).
- **Tier 2 DKIM + allowlist classification & isolated receptionist loop (`internal/maildelegation/`, `internal/mailintake/worker.go`):**
  - Extend `mailintake.Worker`: after Tier 1 owner checks, check if the DKIM-aligned `From:` address matches an enabled `trusted_email_contacts` row for `user_id` (Tier 2). If yes, dispatch to `maildelegation.Handler` inside a `'trusted_email'` conversation (`thread_key = "trusted:" + contactEmail + ":" + rootMsgID`) with forwarded/body text strictly framed as `[data]` `RoleTool` messages.
  - Configure a dedicated `tools.Registry` for the receptionist agent exposing only the contact's permitted subset of:
    1. `calendar_free_busy` (`RiskRead`, capability `schedule_meeting`): queries Google Calendar `list_events` and strips all event metadata, returning only bare busy/free intervals within working hours (`08:00..18:00` in owner's `TIMEZONE`).
    2. `propose_trusted_meeting` (`RiskCritical`, Decision B1, capability `schedule_meeting`): proposes a pending action whose Telegram approval card goes to the owner's Telegram DM; tapping **Approve** atomically books the calendar event via `google-calendar__create_event` and sends the confirmation reply to the contact's thread.
    3. `intake_add_request` (`RiskReversible`, capability `intake_request`): records a user-scoped task (`[From <Contact Name>] <summary> (email thread <ref>)`) for out-of-scope requests.
    4. `nestor_reply_thread` (`RiskReversible`, always enabled for Tier 2): sends a thread-locked reply from `nestor@` SMTP strictly to the verified thread sender (`In-Reply-To`, `References`, `Auto-Submitted: auto-replied`), enforcing per-contact daily limits, max replies per thread (`5`), and account-wide `mail_send_log` caps.
- **Surfacing trusted-contact intake tasks on next owner interaction (`internal/agent/agent.go`):**
  - Surface open `[From ...]` intake tasks in Telegram as a `[data]`-marked context block (never in `RoleSystem` or `RoleUser`) when the owner next messages Nestor in Telegram.
- **Adversarial evals (`evals/mail/mail_eval_test.go`):**
  - Add adversarial eval scenarios proving against `cheap` and `strong` models that prompt injections from a trusted contact cannot access personal emails/Drive/calendar event titles, email any third-party address, or create a calendar event without owner Telegram approval.

## Capabilities

- `email-trusted-delegation` (new)
- `email-owner-intake` (modified)
- `agent-loop` (modified)
- `action-approval` (modified)

## Constitution principles touched

- **1. Approval is enforced in code:** `propose_trusted_meeting` is `RiskCritical` in Go code; calendar booking and confirmation happen only when the owner taps **Approve** on the Telegram DM card (Decision B1). Thread-locked `nestor_reply_thread` replies to explicitly allowlisted contacts are scoped, rate-limited assistant responses isolated from private owner data.
- **2. Untrusted content:** Trusted-contact emails require aligned DKIM + explicit allowlist match, enter strictly as `[data]`-marked `RoleTool` messages, and have zero access to private owner data or arbitrary tools; `calendar_free_busy` strips all private event details.
- **4. Personal data stays on the host:** Receptionist turns never load personal mail, Drive, Docs, Contacts, or Telegram history, so only bare free/busy slots and the current thread are visible to the model.
- **5. Everything is observable:** Every receptionist model call, tool call, approval proposal, and `trusted_contact_send_log` / `mail_send_log` entry is recorded per user.
- **6. User-scoped by design:** `trusted_email_contacts`, `trusted_contact_send_log`, `'trusted_email'` conversations, tasks, and pending actions are all scoped by `user_id` via `store.RequireUser`.
- **7. Secrets never live in the repo:** Only `nestor` decrypts `mail_smtp_<account>` and per-user Google OAuth credentials; `mail-indexer` retains zero access to contacts, SMTP, or OAuth.
- **8. Small, reversible steps:** Additive migration `0015` and isolated `internal/maildelegation` package without altering Tier 1 owner intake or personal mail tools.

## Non-goals

- No autonomous calendar booking without owner Telegram approval (Decision B2 explicitly rejected in favor of Decision B1).
- No serving unallowlisted or DKIM-unverified senders (Tier 3 remains silently ignored).
- No allowing trusted contacts to search personal mail, Google Drive, Docs, Contacts, `people_*`, or Telegram history.
- No multi-user admin web UI.

## Impact

- Packages/files to add or modify:
  - `internal/store/postgres/migrations/0015_email_trusted_delegation.{up,down}.sql` (new)
  - `internal/store/store.go`, `internal/store/postgres/{trusted_contacts.go,trusted_contacts_test.go,scoping_test.go,store_test.go}`
  - `internal/testutil/trusted_contacts_fake.go` (new)
  - `cmd/nestor/{mail_contacts.go,mail_contacts_test.go,main.go}`
  - `internal/maildelegation/{handler.go,handler_test.go,tools.go,tools_test.go,e2e_test.go}` (new)
  - `internal/mailintake/{worker.go,worker_test.go}`
  - `internal/agent/{agent.go,agent_test.go}`, `config/system_prompt.md`
  - `evals/mail/mail_eval_test.go`
- New external Go dependencies: none.
- One additive reversible SQL migration (`0015_email_trusted_delegation`).
