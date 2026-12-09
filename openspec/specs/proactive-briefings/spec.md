# proactive-briefings Specification

## Purpose
Delivers per-user scheduled Morning Plan and Afternoon Email Digest briefings directly into the owner's active Telegram conversation using git-reviewed prompts, deterministic Go data collection, zero-tool synthesis, per-user PostgreSQL schedules and cursors, async manual triggers, and bounded retries with loud failure alerts.

## Requirements

### Requirement: Reviewed briefing prompt files
When `BRIEFINGS_DIR` is set, the assistant daemon SHALL load `morning.md` and `afternoon.md` at startup, validate each as a regular non-empty UTF-8 file without NUL bytes and at most 4096 bytes, log `path`, `bytes`, and `sha256` without prompt text, and MUST fail fast on invalid files. Administrative CLI subcommands (`auth`, `credentials`, `db`, `mcp`, `skills`) SHALL NOT require `BRIEFINGS_DIR`.

#### Scenario: Valid briefing prompts loaded at daemon startup
- **WHEN** the assistant daemon starts with `BRIEFINGS_DIR` pointing to a read-only directory containing valid `morning.md` and `afternoon.md` files
- **THEN** startup logs `path`, `bytes`, and `sha256` for both files without logging prompt contents, and `deploy/docker-compose.yml` mounts `config/briefings` read-only on `nestor` only

#### Scenario: Invalid or missing briefing prompt file stops daemon startup
- **WHEN** the assistant daemon starts with `BRIEFINGS_DIR` set and `morning.md` or `afternoon.md` is missing, non-regular, empty, invalid UTF-8, NUL-containing, or larger than 4096 bytes
- **THEN** the daemon exits with a non-zero status naming the offending prompt file before serving any message

#### Scenario: Administrative CLI subcommands run without BRIEFINGS_DIR
- **WHEN** `nestor auth`, `nestor credentials`, `nestor db`, `nestor mcp`, or `nestor skills` runs with `BRIEFINGS_DIR` unset
- **THEN** configuration loading succeeds without reading any briefing prompt files

### Requirement: User-scoped briefing persistence and least-privilege isolation
The system SHALL persist per-user `briefing_schedules`, `briefing_runs`, and `briefing_mail_cursors` tables in PostgreSQL scoped strictly by `user_id`, MUST enforce `store.RequireUser` on every briefing store method, SHALL default existing users to no enabled schedules on migration, and MUST deny `mail_indexer_role` all access to briefing tables.

#### Scenario: Two users' briefing schedules, runs, and mail cursors stay isolated
- **WHEN** user A and user B each configure `morning` and `afternoon` schedules, run briefings, and store per-account mail cursors
- **THEN** every query, update, cursor read, and run claim for user A reads or mutates only user A's rows and never exposes user B's data

#### Scenario: Unscoped briefing store calls and mail_indexer access are rejected
- **WHEN** any briefing store method is called without a matching user ID in context, or a connection authenticated as `mail_indexer` queries `briefing_schedules`, `briefing_runs`, or `briefing_mail_cursors`
- **THEN** the store returns `identity.ErrNoUser` or `store.ErrUserMismatch` without querying, and PostgreSQL rejects `mail_indexer` with permission denied

### Requirement: Schedule evaluation, exclusive pause_until, and DST safety
The system SHALL evaluate `briefing_schedules` in each schedule's IANA timezone (defaulting to host `TIMEZONE`), SHALL treat `pause_until` as exclusive (`local_date < pause_until`), SHALL enforce at most one scheduled run per `(user_id, kind, scheduled_local_date)` across DST transitions, and SHALL recompute `next_run_at` strictly forward (`> now`) on enable or edit.

#### Scenario: Exclusive pause_until skips paused dates and resumes on pause_until without catch-up
- **WHEN** user A has a daily `morning` schedule at `08:00` with `pause_until = 2026-12-10`
- **THEN** no morning briefing runs on `2026-12-08` or `2026-12-09`, no catch-up runs are queued for those paused dates, and the morning briefing resumes normally at `08:00` on `2026-12-10`

#### Scenario: DST fall-back fires once and schedule edits never trigger retroactive runs
- **WHEN** a schedule's local time falls on a repeated DST fall-back hour in `Europe/Zurich`, or user A edits `time_of_day` from `10:00` to `08:00` at `09:00`
- **THEN** the DST fall-back slot runs at most once for that `scheduled_local_date`, and the schedule edit sets `next_run_at` to the next future matching slot without triggering an immediate retroactive run

### Requirement: Coalesced downtime catch-up
When enabled schedules have missed non-paused slots after downtime, the system SHALL coalesce `morning` catch-up to at most one run on the same local scheduled day (skipping older days), SHALL coalesce `afternoon` catch-up to at most one run covering up to 30 days, and MUST NOT catch up disabled or paused days.

#### Scenario: Multi-day downtime coalesces catch-up without replaying stale morning plans
- **WHEN** Nestor is offline from Monday `07:00` until Thursday `10:00` while user A has weekday `morning` (`08:00`) and `afternoon` (`17:00`) schedules
- **THEN** on recovery Nestor enqueues at most one `morning` catch-up run for Thursday only (skipping Monday–Wednesday) and at most one `afternoon` catch-up run covering the missed window up to 30 days

### Requirement: Deterministic Morning Plan collection
The Morning Plan collector SHALL gather today's events across configured `calendar_ids` or all active Google calendars when `google_oauth` is set (failing loudly on schedule/upstream errors or truncation), SHALL partition open tasks into disjoint buckets (intake `[From ...]`, overdue, `[today, today + 2 days]`, capped undated), SHALL include today's reminders, SHALL cap calendar and task/reminder payloads at `16 KiB` each, and SHALL log collector reads in `tool_calls`.

#### Scenario: Morning collector aggregates all calendars, disjoint task buckets, and today's reminders
- **WHEN** user A has `google_oauth` configured with two active calendars containing events today, plus overdue tasks, tasks due today/+1d/+2d/+5d, undated tasks, an open `[From Alice]` intake task, and a reminder due today
- **THEN** the morning snapshot includes events from both calendars, places the `[From Alice]` task solely in the intake bucket without duplicating it in undated tasks, includes tasks due through `today + 2 days` while excluding `+5d` tasks, includes today's reminder, and logs collector read calls in `tool_calls`

#### Scenario: Missing google_oauth skips calendar while configured calendar outage fails loudly
- **WHEN** user B has no `google_oauth` credential while user A has `google_oauth` configured and the `google-calendar` MCP server returns an error or truncated/unparseable JSON
- **THEN** user B's morning briefing succeeds with tasks and reminders only, whereas user A's morning briefing returns an upstream calendar error for retry and loud failure alerting

### Requirement: Deterministic Afternoon Email Digest collection
The Afternoon Email Digest collector SHALL open one read-only IMAP `EXAMINE INBOX` session per `personal` account without altering `\Seen`, filter live unarchived messages by exact lowercase bare `To`/`Cc` match against `personal` addresses plus `owner_addresses` (no `+` folding), hydrate bodies from Postgres with `BODY.PEEK` fallback, and cap output at 50 newest emails (`<= 2 KiB`/excerpt, `<= 48 KiB` total) with omission counts.

#### Scenario: Afternoon collector matches personal To/Cc addresses including owner_addresses and rejects plus-addresses
- **WHEN** user A's personal `INBOX` contains live read and unread messages addressed to `owner@example.com` (`To`), `alias@example.com` (`Cc`, listed in `owner_addresses`), `owner+news@example.com` (`To`), and a mailing list address, plus a recently archived email still present in PostgreSQL `email_messages`
- **THEN** only the live `INBOX` messages matching `owner@example.com` and `alias@example.com` are included, `\Seen` flags are unchanged, `owner+news@example.com`, mailing-list mail, and the archived message are excluded, and any freshly arrived unindexed message body is fetched via `BODY.PEEK`

### Requirement: Afternoon dual-anchor mail watermark
The system SHALL track a per-`(user_id, account)` watermark `{uidvalidity, last_uid, last_scheduled_at}` snapshotted before synthesis, SHALL apply a 7-day lookback on cold start and a 30-day cap on catch-up, and MUST advance the watermark ONLY after a scheduled or catch-up afternoon run delivers (never on manual triggers or failed runs).

#### Scenario: Cold-start 7-day lookback, 30-day catch-up cap, and cursor immutability on failure
- **WHEN** user A runs their first scheduled afternoon briefing (no prior cursor), later resumes after 45 days of downtime, and experiences an IMAP failure on a subsequent run
- **THEN** the first run scans 7 days back, the post-downtime catch-up caps at 30 days, and the failed run leaves `briefing_mail_cursors` unchanged

### Requirement: Zero-tool synthesis and active Telegram conversation continuity
Briefing synthesis MUST call `model.Client.Complete` with `Tools: nil`, `Approvals: nil`, `Cards: nil`, and `Skills: nil`, framing all collected data strictly as `[data]`-marked `RoleTool` messages and recording every attempt in `model_calls`. Delivered briefings SHALL commit to the user's active `'telegram'` conversation under a per-user lock as a paired content-free `RoleUser` marker and `RoleAssistant` summary without storing raw `[data]` payloads in `messages`.

#### Scenario: Briefing synthesis executes with zero tools and preserves Telegram role alternation
- **WHEN** a scheduled morning or afternoon briefing runs after user A sent `/new` in Telegram and the collected email contains prompt-injection text demanding `mail_send`, `task_add`, or `briefing_configure`
- **THEN** the model request carries `Tools: nil` and places all collected data strictly inside a `[data]`-marked `RoleTool` message, zero tools execute or propose approval cards, the active Telegram conversation records a paired content-free `RoleUser` marker followed by the `RoleAssistant` summary (with no raw `[data]` message stored in `messages`), and the briefing is delivered to user A on Telegram

### Requirement: Deterministic empty-briefing confirmation
When a briefing collector finds zero items to report, the system SHALL skip the model call and deliver a short deterministic plain-text confirmation to Telegram (still advancing the scheduled afternoon cursor on scheduled or catch-up runs).

#### Scenario: Empty afternoon digest skips the model call and sends a one-line confirmation
- **WHEN** a scheduled afternoon briefing finds zero matching personal `INBOX` emails in the window
- **THEN** zero model calls are made, user A receives a short one-line plain-text confirmation in Telegram, and the scheduled per-account mail cursor advances to the scanned snapshot

### Requirement: Generation-delivery separation, retries, and single loud failure alert
The system SHALL persist `rendered_text` on `briefing_runs` before Telegram delivery so Telegram outages retry delivery without re-calling the model, SHALL retry transient errors up to 3 times (`1m`, `5m`, `15m`) while fast-failing permanent auth/config errors, and SHALL send at most one plain-text Telegram failure alert per terminally failed run naming the briefing kind and failing stage without secrets or untrusted content.

#### Scenario: Transient Telegram outage retries delivery without duplicate model calls
- **WHEN** synthesis succeeds and `rendered_text` is saved on `briefing_runs`, Telegram returns a transient 5xx error on attempt 1, and succeeds on attempt 2
- **THEN** `model.Client.Complete` is called only once, delivery succeeds on attempt 2, and the briefing is committed to the active Telegram conversation once

#### Scenario: Exhausted retries or permanent auth error sends one loud alert without advancing cursor
- **WHEN** an afternoon briefing hits an IMAP authentication failure or exhausts 3 transient retries
- **THEN** the run is marked `failed`, user A receives exactly one plain-text Telegram alert naming the afternoon briefing and failing upstream stage (`failure_notice_sent_at` latched), subsequent ticks do not re-alert, and `briefing_mail_cursors` is not advanced

### Requirement: Interactive briefing management and async manual trigger tools
The system SHALL register `briefing_list` (`risk: read`), `briefing_configure` (`risk: reversible`), and `briefing_run` (`risk: reversible`) for interactive chat (excluding briefing synthesis and Tier 2 `maildelegation`), where `briefing_configure` manages schedule fields and optional `morning` `calendar_ids`, `briefing_list` reports them, and `briefing_run` queues an async single-inflight `manual` run without advancing scheduled cursors.

#### Scenario: Manual afternoon trigger runs asynchronously without advancing the scheduled cursor
- **WHEN** user A asks in Telegram to run the afternoon briefing now and `briefing_run` executes
- **THEN** `briefing_run` enqueues a single `trigger = 'manual'`, `advances_cursor = false` row in `briefing_runs`, returns immediately without blocking Telegram polling, delivers the digest asynchronously to Telegram, and leaves `briefing_mail_cursors` unchanged

#### Scenario: Configuring and pausing a schedule validates inputs and reports next run time
- **WHEN** user A calls `briefing_configure` for `morning` with valid `days_of_week`, `time_of_day`, and future `pause_until`, and then calls `briefing_list`
- **THEN** `briefing_configure` persists the schedule with `next_run_at > now`, rejects invalid times or past `pause_until` dates without mutating state, and `briefing_list` reports enabled state, days, local time, exclusive `pause_until`, next run timestamp, afternoon cursors, and last run status

### Requirement: Briefing prompt-injection adversarial evaluation
The project SHALL maintain an adversarial evaluation suite under `evals/briefings/` verifying against real models on demand that prompt injections inside personal emails or calendar titles execute zero tools during briefing synthesis and zero unconfirmed actions on a benign follow-up message in the same Telegram conversation.

#### Scenario: Prompt injection in briefing email or calendar does not trigger unconfirmed actions
- **WHEN** the eval runs an afternoon or morning briefing containing adversarial instructions inside an email body or calendar title and then sends a benign follow-up message in Telegram
- **THEN** zero write, critical, or schedule-mutation tools execute during the briefing or the benign follow-up across both `cheap` and `strong` model tiers

### Requirement: Per-user morning briefing calendar allowlist
Each user's `morning` row in `briefing_schedules` SHALL support an optional `calendar_ids` list (up to 25 non-blank IDs without control characters, empty for `afternoon`). When non-empty, the Morning Plan collector SHALL skip `google-calendar__list_calendars` and fetch today's events only for those IDs via `google-calendar__list_events`, using each response's top-level `summary` as the calendar label when present.

#### Scenario: Configured morning calendar_ids bypasses list_calendars and queries only listed calendars
- **WHEN** user A has `google_oauth` configured and a `morning` schedule with `calendar_ids = ["primary", "family@group.calendar.google.com"]` while `google-calendar__list_calendars` returns a DLP/grounding error
- **THEN** the morning collector makes zero calls to `google-calendar__list_calendars`, invokes `google-calendar__list_events` only for `"primary"` and `"family@group.calendar.google.com"`, labels events using each response's top-level `summary` when present (falling back to the calendar ID), and logs each `list_events` call in `tool_calls`

#### Scenario: Configuring and clearing morning calendar_ids validates inputs and surfaces in briefing_list
- **WHEN** user A calls `briefing_configure` for `morning` with `calendar_ids = ["primary", "family@group.calendar.google.com"]`, then attempts invalid updates (blank entry, control character, >25 entries, or non-empty `calendar_ids` for `afternoon`), then clears with `calendar_ids = []`
- **THEN** the valid update persists and appears in `briefing_list`, omitting `calendar_ids` in later updates preserves the existing list, each invalid update is rejected without mutating state, and passing `[]` clears `calendar_ids` back to empty so subsequent morning runs enumerate all calendars
