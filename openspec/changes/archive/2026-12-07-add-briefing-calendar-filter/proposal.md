# Add per-user morning briefing calendar filtering

## Why

Google's Calendar MCP (`https://calendarmcp.googleapis.com/mcp/v1`) rejects `google-calendar__list_calendars` with `"Cannot complete request because one or more calendars are restricted by DLP or grounding policies"` whenever any calendar in a user's Google Calendar list carries DLP or AI-grounding restrictions. Meanwhile, direct `google-calendar__list_events` calls for specific non-restricted calendars (such as `"primary"` or a family group calendar ID) succeed.

Adding a per-user `calendar_ids` allowlist on the `morning` briefing schedule lets each user choose which calendars appear in their Morning Plan and bypass `list_calendars` cleanly without hardcoding user-specific calendar IDs in code or config.

## What changes

- **Schema & store (`internal/store/postgres/migrations/0017_briefing_calendar_ids.{up,down}.sql`, `internal/store/store.go`, `internal/store/postgres/briefings.go`, `internal/testutil/briefings_fake.go`):**
  - Add `calendar_ids text[] NOT NULL DEFAULT '{}'` to `briefing_schedules` with a `CHECK` constraint enforcing `<= 25` entries, no `NULL` or empty entries, and `cardinality(calendar_ids) = 0` when `kind <> 'morning'`.
  - Add `CalendarIDs []string` to `store.BriefingSchedule`, normalizing whitespace, preserving order, and deduplicating across both PostgreSQL and `FakeStore`.
- **Morning Plan collector (`internal/briefings/morning.go`):**
  - Read the user's `morning` schedule via `GetBriefingSchedule(ctx, user, store.BriefingKindMorning)`.
  - When `CalendarIDs` is non-empty, skip `google-calendar__list_calendars` completely and invoke `google-calendar__list_events` only for the listed IDs, using each response's top-level `summary` as the calendar label when present (falling back to the calendar ID).
  - When `CalendarIDs` is empty or no `morning` schedule row exists, preserve existing `list_calendars` enumeration.
- **Interactive briefing tools (`internal/briefings/tools.go`):**
  - Extend `briefing_configure` with an optional `calendar_ids` parameter (`[]string`, allowed only for `morning`): trims and deduplicates entries while preserving order, rejects blank entries, control characters, `> 25` entries, or non-empty lists on `afternoon`, clears back to empty on `[]`, and preserves the existing list when omitted.
  - Surface `calendar_ids` in `briefing_configure` and `briefing_list` responses.
- **Documentation (`README.md`):**
  - Document `calendar_ids` configuration on morning briefings.

## Capabilities

- `proactive-briefings` (modified)

## Constitution principles touched

- **2. Content from tools is untrusted data:** `briefing_configure` remains excluded from zero-tool synthesis and Tier 2 `maildelegation`; calendar `summary` strings returned by `google-calendar__list_events` remain strictly inside `[data]`-marked `RoleTool` messages during synthesis.
- **5. Everything is observable:** Every `google-calendar__list_events` invocation for configured `calendar_ids` continues to be recorded in `tool_calls` with arguments, status, byte count, and latency.
- **6. User-scoped by design:** `calendar_ids` is stored per user in `briefing_schedules (user_id, kind)` behind `store.RequireUser`, never hardcoded in source or shared across users; `mail_indexer_role` remains denied access to briefing tables.
- **8. Small, reversible steps:** Single additive migration with a matching `down.sql` rollback, default `'{}'` preserving existing behavior, and zero new external dependencies.

## Non-goals

- Hardcoding personal or family calendar IDs in Go code, `config/`, or environment variables.
- Silent fallback to `"primary"` when `google-calendar__list_calendars` fails for users without configured `calendar_ids`.
- Calendar filtering on `afternoon` briefings.
- Exclusion lists (`exclude_calendar_ids`) or custom per-calendar display aliases.
- Modifying Google Workspace DLP/grounding policies or remote MCP server behavior.

## Impact

- Files touched:
  - `internal/store/postgres/migrations/0017_briefing_calendar_ids.up.sql`
  - `internal/store/postgres/migrations/0017_briefing_calendar_ids.down.sql`
  - `internal/store/store.go`
  - `internal/store/postgres/briefings.go`
  - `internal/store/postgres/briefings_test.go`
  - `internal/testutil/briefings_fake.go`
  - `internal/briefings/morning.go`
  - `internal/briefings/morning_test.go`
  - `internal/briefings/tools.go`
  - `internal/briefings/tools_test.go`
  - `README.md`
- External dependencies: none (`go.mod` unchanged).
- Database migrations: one additive migration (`0017_briefing_calendar_ids`).
