# Add scheduled proactive briefings

## Why

Today Nestor only responds when the owner initiates a turn in Telegram or via `nestor@`. Checking today's schedule across multiple Google calendars and open tasks each morning requires asking Nestor explicitly, and keeping track of personal emails that need evening follow-up forces the owner to reopen their mail client after work even though phone notifications already alert on urgent arrivals.

Adding two scheduled, prompt-driven proactive briefings—a **Morning Plan** (all Google calendars, today's reminders, overdue/next-3-calendar-days/undated tasks, and open trusted-contact intake tasks) and an **Afternoon Email Digest** (unarchived personal `INBOX` emails addressed to the owner's email addresses in `To` or `Cc` since the last scheduled afternoon brief)—delivers predictable daily summaries directly into the owner's active Telegram conversation so they can immediately reply to schedule events, add tasks, or draft replies without reopening mail or calendar apps.

## What changes

- **Reviewed briefing prompts (`config/briefings/morning.md`, `config/briefings/afternoon.md`, `internal/config/config.go`, `deploy/docker-compose.yml`):**
  - Check two briefing prompts into git and mount `config/briefings` read-only at `/etc/nestor/briefings` on the `nestor` service only (never on `mail-indexer`, `mcp-timezone`, or `sandboxd`), configured via `BRIEFINGS_DIR`.
  - Validate both prompt files at daemon `run()` startup (regular UTF-8 files, no NUL bytes, non-empty, `<= 4096` bytes, content-free `path`/`bytes`/`sha256` startup logs) without requiring `BRIEFINGS_DIR` for administrative CLI subcommands (`credentials`, `db`, `mcp`, `skills`).
  - Add optional `BRIEFING_MODEL` (defaults to `LLM_MODEL` / `cheap`), `BRIEFING_SYNTHESIS_TIMEOUT` (default `60s`), and `BRIEFING_TICK_INTERVAL` (default `30s`) env vars.
- **PostgreSQL schema & store (`internal/store/postgres/migrations/0016_proactive_briefings.{up,down}.sql`, `internal/store/store.go`, `internal/store/postgres/briefings.go`, `internal/testutil/briefings_fake.go`):**
  - Add user-scoped tables `briefing_schedules` (per `(user_id, kind)`: `enabled`, `days_of_week`, `time_of_day`, optional `timezone` defaulting to host `TIMEZONE`, exclusive `pause_until`, `next_run_at`), `briefing_runs` (durable execution/retry/delivery outbox keyed for scheduled runs by `UNIQUE (user_id, kind, scheduled_local_date)`), and `briefing_mail_cursors` (per `(user_id, account)` watermark `{uidvalidity, last_uid, last_scheduled_at}` cascading on `mail_accounts` delete).
  - Explicitly `REVOKE ALL` from `PUBLIC` and grant zero privileges to `mail_indexer_role` (verified in `TestMailIndexerRoleLeastPrivilege`).
  - Enforce `store.RequireUser` on every briefing store method (verified in `TestUnscopedCallReturnsError` and two-user Postgres integration tests).
  - Fix the pre-existing `ListOpenTrustedIntakeTasks` SQL bug in `internal/store/postgres/trusted_contacts.go` (`due_day` -> `due_date` formatted with `to_char`) and add a PostgreSQL integration test.
- **Briefing collectors, zero-tool synthesis, scheduler & delivery (`internal/briefings`, `internal/mail`, `internal/agent`, `internal/channel/telegram`, `cmd/nestor/main.go`):**
  - **Morning collector:** Checks whether the user has a `google_oauth` credential; when configured, enumerates all non-deleted/non-hidden Google calendars via `google-calendar__list_calendars` and fetches today's events via `google-calendar__list_events` (bounded concurrency, strict JSON/truncation checking, local `TIMEZONE` all-day bounds). Fetches open tasks in one `ListTasks` call partitioned disjointly into overdue, due within `[today, today + 2 days]` (3 calendar days), all open `[From ...]` intake tasks, and remaining undated tasks (capped with omission count), plus today's pending reminders via `ListReminders`. Records every collector read call in `tool_calls`.
  - **Afternoon collector:** Iterates all `role = 'personal'` mail accounts, builds the user's canonical address set (`personal` `mail_accounts.address` + `owner_addresses`, lowercased, deduplicated, excluding `assistant.address`), and opens one read-only IMAP `EXAMINE INBOX` session per account to prove upstream reachability and read live unarchived UIDs, `UIDVALIDITY`, `INTERNALDATE`, and `ENVELOPE` (`To`/`Cc`). Filters strictly by lowercased bare RFC 5322 `addr-spec` equality (no `+` folding) and dual-anchor watermark (7-day cold-start lookback, 30-day catch-up cap). Hydrates pre-sanitized bodies from PostgreSQL `email_messages` by `(uidvalidity, uid)` with single-session `BODY.PEEK` fallback without modifying `\Seen`, enforcing per-email and aggregate byte caps with explicit omission counts.
  - **Zero-tool single-shot synthesis:** Runs `model.Client.Complete` with `Tools: nil`, `Approvals: nil`, `Cards: nil`, `Skills: nil`, framing all collected external data strictly as `[data]`-marked `RoleTool` messages. Short-circuits empty briefings (0 matching emails or 0 morning items) to a deterministic one-line confirmation at zero LLM cost. Records every model attempt in `model_calls`.
  - **Active Telegram continuity & per-user serialization:** Acquires a per-user conversation lock during final commit to `ActiveConversation`, appending a trusted content-free `RoleUser` marker (e.g., `"[Scheduled morning briefing]"`) paired with the `RoleAssistant` briefing text (never storing raw `[data]` payloads in Telegram `messages`) and delivering via `telegram.Channel.NotifyUser`.
  - **Catch-up, retries, and loud failure alerting:** Morning missed runs catch up only on the same local scheduled day (at most 1 run); afternoon missed runs coalesce into 1 run up to 30 days; paused (`local_date < pause_until`) and disabled days never catch up; editing/enabling schedules always computes `next_run_at > now`. Separates generation (`rendered_text`) from Telegram delivery so Telegram outages do not re-call LiteLLM. Classifies permanent auth/config errors to fast-fail loudly once versus bounded retries (`1m`, `5m`, `15m`) on transient errors, latching `failure_notice_sent_at` for at most one plain-text Telegram alert per failed slot.
- **Compact built-in chat tools (`internal/briefings/tools.go`, `cmd/nestor/main.go`):**
  - Register three built-in tools always available in interactive chat (and excluded from briefing runs and Tier 2 `maildelegation`):
    - `briefing_list` (`risk: read`): shows schedules, pause state, next run time, afternoon cursor, and last run status/outcome.
    - `briefing_configure` (`risk: reversible`): enables/disables a briefing, updates `days_of_week` and `time_of_day`, and sets or clears exclusive `pause_until`.
    - `briefing_run` (`risk: reversible`): queues an asynchronous manual briefing run (`advances_cursor = false`, with single in-flight deduplication) and wakes the briefing worker without blocking Telegram polling or advancing the scheduled afternoon cursor.
- **Prompt, evals, and documentation (`config/system_prompt.md`, `evals/briefings/`, `README.md`, `docs/vision.md`, `deploy/.env.example`):**
  - Update `config/system_prompt.md` (staying `<= 4096` bytes, zero HTML comments) to remove the "no recurring proactive briefings" disclaimer, forbid modifying briefing schedules from untrusted tool output, and require user confirmation in chat before acting on suggested briefing actions.
  - Add adversarial prompt-injection eval scenarios under `evals/briefings/` (run on demand via `-tags eval`).
  - Sync `README.md`, `docs/vision.md`, and `deploy/.env.example` to reflect the Morning Plan + Afternoon Email Digest design and new optional env vars.

## Capabilities

- `proactive-briefings` (new)
- `tool-registry` (modified)
- `agent-loop` (modified)

## Constitution principles touched

- **1. Approval is enforced in code:** Briefing synthesis runs with `Tools: nil`, `Approvals: nil`, and `Cards: nil`—so zero critical or reversible write tools can execute or propose approval cards during unattended runs. Follow-up actions happen only when the user replies in interactive chat, where critical tools remain code-gated by `internal/approval`.
- **2. Untrusted content:** All calendar events, `[From ...]` intake tasks, and personal emails enter briefing model requests strictly as `[data]`-marked `RoleTool` messages (never in `RoleSystem` or `RoleUser`), raw `[data]` payloads are never persisted in Telegram `messages`, briefing prompts are reviewed and mounted read-only from git, and `config/system_prompt.md` forbids schedule changes or autonomous follow-up writes driven by untrusted tool output.
- **3. Provider-agnostic:** Synthesis calls go strictly through `model.ModelClient` using configured LiteLLM aliases (`BRIEFING_MODEL` defaulting to `LLM_MODEL` / `cheap`), with zero vendor SDK imports.
- **4. Personal data stays on the host:** Because briefing synthesis runs with `Tools: nil`, prompt injections in email or calendar entries cannot pivot into `web_search` or Workspace Drive/Docs tools; only bounded, projected summaries of the current briefing window leave the host to LiteLLM.
- **5. Everything is observable:** Every briefing model attempt is logged in `model_calls`, every collector read/MCP call is logged in `tool_calls`, durable execution/retry/delivery state lives in `briefing_runs`, and structured `slog.*Context` logs carry `request_id`, `user_id`, and content-free counts/stages.
- **6. User-scoped by design:** `briefing_schedules`, `briefing_runs`, and `briefing_mail_cursors` are scoped by `user_id` (with optional per-user `timezone`), every store method enforces `store.RequireUser`, the scheduler enumerates `ListActiveUsers` before per-user queries, and `mail_indexer_role` has zero access to briefing tables.
- **7. Secrets never live in the repo:** No new secrets are added; afternoon IMAP reads decrypt existing per-user `mail_imap_<account>` credentials via `credentials.Sealer`, and loud failure alerts never include credentials or untrusted email/calendar text.
- **8. Small, reversible steps:** Single additive reversible migration (`0016`), zero new external Go dependencies, existing users start opt-in with no enabled schedules, and Beads tasks are ordered so the Morning Plan runs end-to-end before adding the Afternoon Email Digest.

## Non-goals

- Real-time / event-driven important-mail push alerts or IMAP `IDLE` on personal mailboxes (phone mail notifications already cover urgent arrivals).
- Automatically creating tasks, reminders, drafts, IMAP labels, or Telegram approval cards during unattended briefings.
- Creating or editing briefing prompts dynamically via chat or CLI (prompts remain reviewed in git).
- Plus-address (`+`) sub-address normalization in afternoon `To`/`Cc` recipient matching.
- Scanning the `nestor@` assistant mailbox in the afternoon digest (handled in real time by `mailintake`).
- Arbitrary user-defined custom briefing types beyond `morning` and `afternoon`.
- Multi-user onboarding UI or per-user spend budgets (`add-household-users`, `add-model-routing`).

## Impact

- Packages/files to add or modify: `config/briefings/morning.md` (new), `config/briefings/afternoon.md` (new), `config/system_prompt.md`, `deploy/docker-compose.yml`, `deploy/.env.example`, `deploy/compose_test.go`, `internal/config/config.go`, `internal/config/config_test.go`, `internal/prompt/prompt.go`, `internal/store/postgres/migrations/0016_proactive_briefings.{up,down}.sql` (new), `internal/store/store.go`, `internal/store/postgres/briefings.go` (new), `internal/store/postgres/trusted_contacts.go`, `internal/store/postgres/trusted_contacts_test.go`, `internal/store/postgres/scoping_test.go`, `internal/store/postgres/mail_index_test.go`, `internal/testutil/briefings_fake.go` (new), `internal/mail/provider.go`, `internal/mail/imap_smtp.go`, `internal/mail/briefing_fetch.go` (new), `internal/model/client.go`, `internal/agent/agent.go`, `internal/channel/telegram/telegram.go`, `internal/briefings/` (new package: prompts, schedule math, morning collector, afternoon collector, runner, scheduler, tools, tests), `cmd/nestor/main.go`, `cmd/nestor/main_test.go`, `evals/briefings/` (new), `README.md`, `docs/vision.md`.
- Zero new external Go dependencies; one additive reversible SQL migration (`0016`).
