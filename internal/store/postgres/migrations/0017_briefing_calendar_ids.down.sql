ALTER TABLE briefing_schedules
    DROP CONSTRAINT IF EXISTS briefing_schedules_calendar_ids_check,
    DROP COLUMN IF EXISTS calendar_ids;
