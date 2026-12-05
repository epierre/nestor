ALTER TABLE briefing_schedules
    ADD COLUMN calendar_ids text[] NOT NULL DEFAULT '{}',
    ADD CONSTRAINT briefing_schedules_calendar_ids_check CHECK (
        cardinality(calendar_ids) <= 25
        AND array_position(calendar_ids, NULL) IS NULL
        AND array_position(calendar_ids, '') IS NULL
        AND (kind = 'morning' OR cardinality(calendar_ids) = 0)
    );
