## ADDED Requirements

### Requirement: Per-user morning briefing calendar allowlist
Each user's `morning` row in `briefing_schedules` SHALL support an optional `calendar_ids` list (up to 25 non-blank IDs without control characters, empty for `afternoon`). When non-empty, the Morning Plan collector SHALL skip `google-calendar__list_calendars` and fetch today's events only for those IDs via `google-calendar__list_events`, using each response's top-level `summary` as the calendar label when present.

#### Scenario: Configured morning calendar_ids bypasses list_calendars and queries only listed calendars
- **WHEN** user A has `google_oauth` configured and a `morning` schedule with `calendar_ids = ["primary", "family@group.calendar.google.com"]` while `google-calendar__list_calendars` returns a DLP/grounding error
- **THEN** the morning collector makes zero calls to `google-calendar__list_calendars`, invokes `google-calendar__list_events` only for `"primary"` and `"family@group.calendar.google.com"`, labels events using each response's top-level `summary` when present (falling back to the calendar ID), and logs each `list_events` call in `tool_calls`

#### Scenario: Configuring and clearing morning calendar_ids validates inputs and surfaces in briefing_list
- **WHEN** user A calls `briefing_configure` for `morning` with `calendar_ids = ["primary", "family@group.calendar.google.com"]`, then attempts invalid updates (blank entry, control character, >25 entries, or non-empty `calendar_ids` for `afternoon`), then clears with `calendar_ids = []`
- **THEN** the valid update persists and appears in `briefing_list`, omitting `calendar_ids` in later updates preserves the existing list, each invalid update is rejected without mutating state, and passing `[]` clears `calendar_ids` back to empty so subsequent morning runs enumerate all calendars

## MODIFIED Requirements

### Requirement: Deterministic Morning Plan collection
The Morning Plan collector SHALL gather today's events across configured `calendar_ids` or all active Google calendars when `google_oauth` is set (failing loudly on schedule/upstream errors or truncation), SHALL partition open tasks into disjoint buckets (intake `[From ...]`, overdue, `[today, today + 2 days]`, capped undated), SHALL include today's reminders, SHALL cap calendar and task/reminder payloads at `16 KiB` each, and SHALL log collector reads in `tool_calls`.

#### Scenario: Morning collector aggregates all calendars, disjoint task buckets, and today's reminders
- **WHEN** user A has `google_oauth` configured with two active calendars containing events today, plus overdue tasks, tasks due today/+1d/+2d/+5d, undated tasks, an open `[From Alice]` intake task, and a reminder due today
- **THEN** the morning snapshot includes events from both calendars, places the `[From Alice]` task solely in the intake bucket without duplicating it in undated tasks, includes tasks due through `today + 2 days` while excluding `+5d` tasks, includes today's reminder, and logs collector read calls in `tool_calls`

#### Scenario: Missing google_oauth skips calendar while configured calendar outage fails loudly
- **WHEN** user B has no `google_oauth` credential while user A has `google_oauth` configured and the `google-calendar` MCP server returns an error or truncated/unparseable JSON
- **THEN** user B's morning briefing succeeds with tasks and reminders only, whereas user A's morning briefing returns an upstream calendar error for retry and loud failure alerting

### Requirement: Interactive briefing management and async manual trigger tools
The system SHALL register `briefing_list` (`risk: read`), `briefing_configure` (`risk: reversible`), and `briefing_run` (`risk: reversible`) for interactive chat (excluding briefing synthesis and Tier 2 `maildelegation`), where `briefing_configure` manages schedule fields and optional `morning` `calendar_ids`, `briefing_list` reports them, and `briefing_run` queues an async single-inflight `manual` run without advancing scheduled cursors.

#### Scenario: Manual afternoon trigger runs asynchronously without advancing the scheduled cursor
- **WHEN** user A asks in Telegram to run the afternoon briefing now and `briefing_run` executes
- **THEN** `briefing_run` enqueues a single `trigger = 'manual'`, `advances_cursor = false` row in `briefing_runs`, returns immediately without blocking Telegram polling, delivers the digest asynchronously to Telegram, and leaves `briefing_mail_cursors` unchanged

#### Scenario: Configuring and pausing a schedule validates inputs and reports next run time
- **WHEN** user A calls `briefing_configure` for `morning` with valid `days_of_week`, `time_of_day`, and future `pause_until`, and then calls `briefing_list`
- **THEN** `briefing_configure` persists the schedule with `next_run_at > now`, rejects invalid times or past `pause_until` dates without mutating state, and `briefing_list` reports enabled state, days, local time, exclusive `pause_until`, next run timestamp, afternoon cursors, and last run status
