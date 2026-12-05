# Design: Per-user morning briefing calendar allowlist

## Context and goals

`collectMorningCalendars` in `internal/briefings/morning.go` currently always calls `google-calendar__list_calendars` before fanning out `google-calendar__list_events` across all non-deleted, non-hidden calendars. When Google's Calendar MCP rejects `list_calendars` due to DLP or grounding policies on one or more calendars in the user's account, the entire morning briefing fails even though `list_events` on individual allowed calendars works.

This change adds an explicit per-user `calendar_ids` allowlist on `briefing_schedules` (for `kind = 'morning'`) so users can specify the exact calendars to scan in their Morning Plan, skipping `list_calendars` entirely when non-empty.

## Schema migration (`0017_briefing_calendar_ids`)

`internal/store/postgres/migrations/0017_briefing_calendar_ids.up.sql`:

```sql
ALTER TABLE briefing_schedules
    ADD COLUMN calendar_ids text[] NOT NULL DEFAULT '{}',
    ADD CONSTRAINT briefing_schedules_calendar_ids_check CHECK (
        cardinality(calendar_ids) <= 25
        AND array_position(calendar_ids, NULL) IS NULL
        AND array_position(calendar_ids, '') IS NULL
        AND (kind = 'morning' OR cardinality(calendar_ids) = 0)
    );
```

`internal/store/postgres/migrations/0017_briefing_calendar_ids.down.sql`:

```sql
ALTER TABLE briefing_schedules
    DROP CONSTRAINT IF EXISTS briefing_schedules_calendar_ids_check,
    DROP COLUMN IF EXISTS calendar_ids;
```

Notes:
- Existing rows receive `calendar_ids = '{}'`, preserving current `list_calendars` enumeration behavior.
- The `25` cap matches `maxCalendars = 25` in `internal/briefings/morning.go`.
- `mail_indexer_role` remains denied all access to `briefing_schedules` via existing table grants/revokes from `0016_proactive_briefings.up.sql`.

## Store and normalization

- Add `CalendarIDs []string` to `store.BriefingSchedule` in `internal/store/store.go`.
- Add a shared normalization/validation helper (preserving order, trimming whitespace, deduplicating, rejecting blank entries, control characters, `> 25` entries, or non-empty lists for `kind != 'morning'`).
- In `internal/store/postgres/briefings.go`:
  - Include `calendar_ids` in `briefingScheduleColumns`, `scanBriefingSchedule`, and `UpsertBriefingSchedule` (`INSERT` + `ON CONFLICT DO UPDATE`).
  - Normalize `sched.CalendarIDs` into a non-nil `[]string{}` (empty slice, never SQL `NULL`) before binding `$9`.
- In `internal/testutil/briefings_fake.go`:
  - Clone `CalendarIDs` in `cloneBriefingSchedule`.
  - Normalize and enforce the same constraints in `FakeStore.UpsertBriefingSchedule` so unit tests mirror Postgres validation.

## Morning collector (`internal/briefings/morning.go`)

1. In `collectMorningCalendars`, after verifying `google_oauth` and `invoker != nil`, look up the user's `morning` schedule via `st.GetBriefingSchedule(ctx, user, store.BriefingKindMorning)`:
   - If `errors.Is(err, store.ErrBriefingScheduleNotFound)`, proceed with an empty `calendar_ids` list (enumerate via `google-calendar__list_calendars`).
   - If any other error occurs, return `&StageError{Stage: "store", Code: "schedule_error", Err: err}` immediately instead of silently falling back to `list_calendars` (so a transient DB failure never bypasses the user's configured filter).
2. When `len(sched.CalendarIDs) > 0`:
   - Skip `google-calendar__list_calendars` completely (zero calls).
   - Build `calendars` (`[]rawCalendar`) from `sched.CalendarIDs` (capped at `maxCalendars = 25`, setting `calsOmitted` if exceeded).
   - Fan out `fetchCalendarEvents` concurrently (`maxCalendarConcurrency = 3`) using those IDs.
3. Extend `rawEventList` with `Summary string` (`json:"summary"`). Inside `fetchCalendarEvents`, when `cal.Summary == ""` (which is true for explicitly configured IDs), resolve `calName` from `strings.TrimSpace(page.Summary)` if non-empty, falling back to `cal.ID`. Events remain sorted and capped within the `16 KiB` calendar budget as before.

## Interactive briefing tools (`internal/briefings/tools.go`)

- **`briefing_configure`:**
  - Add optional property `"calendar_ids": {"type": "array", "items": {"type": "string"}, "description": "Optional list of Google Calendar IDs for morning briefings (empty array clears back to all calendars)"}` to the JSON Schema.
  - Accept requests providing only `kind` and `calendar_ids` (update the at-least-one-field check).
  - When `calendar_ids` is present:
    - If `p.Kind != store.BriefingKindMorning` and `len(*p.CalendarIDs) > 0`, return a validation error without mutating state.
    - Trim each entry; reject empty/whitespace-only entries or entries containing ASCII/Unicode control characters; deduplicate preserving order; reject `len > 25`.
    - Passing `[]` sets `sched.CalendarIDs = []string{}` (clearing the filter back to all calendars).
  - When `calendar_ids` is `nil`/omitted, preserve `sched.CalendarIDs`.
  - Include `"calendar_ids"` (`omitempty` or `[]string` when non-empty) in the JSON response.
- **`briefing_list`:**
  - Add `CalendarIDs []string` (`json:"calendar_ids,omitempty"`) to `schedView` populated from `sc.CalendarIDs`.

## External dependencies

None. Standard library only (`go.mod` unchanged).

## Failure modes

- **Google Calendar MCP errors on configured IDs:** If a configured `calendarId` is invalid, unshared, or itself restricted by DLP/grounding policies, `google-calendar__list_events` returns an error and `classifyCalendarError` surfaces `StageError` (`invalid_grant` permanent fast-fail or `upstream_error` transient bounded retries + single Telegram failure alert).
- **PostgreSQL unavailable:**
  - During morning collection: `GetBriefingSchedule` returns `StageError{Stage: "store", Code: "schedule_error"}` so the run retries rather than silently bypassing `calendar_ids`.
  - During interactive chat (`briefing_configure` / `briefing_list`): store errors return cleanly without mutating schedule state.
- **Telegram or LiteLLM down:** Unchanged from `proactive-briefings` (`rendered_text` persisted before delivery; bounded retries + single loud alert).
