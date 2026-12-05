CREATE TABLE briefing_schedules (
    user_id      bigint NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    kind         text NOT NULL CHECK (kind IN ('morning', 'afternoon')),
    enabled      boolean NOT NULL DEFAULT false,
    days_of_week smallint[] NOT NULL DEFAULT '{1,2,3,4,5}'
                 CHECK (
                     cardinality(days_of_week) >= 1
                     AND days_of_week <@ ARRAY[0,1,2,3,4,5,6]::smallint[]
                 ),
    time_of_day  text NOT NULL CHECK (time_of_day ~ '^([01][0-9]|2[0-3]):[0-5][0-9]$'),
    timezone     text NOT NULL DEFAULT '',
    pause_until  date,
    next_run_at  timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, kind)
);

CREATE TABLE briefing_runs (
    id                     bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id                bigint NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    kind                   text NOT NULL CHECK (kind IN ('morning', 'afternoon')),
    trigger                text NOT NULL CHECK (trigger IN ('scheduled', 'catchup', 'manual')),
    scheduled_local_date   date,
    scheduled_at           timestamptz,
    advances_cursor        boolean NOT NULL DEFAULT false,
    status                 text NOT NULL CHECK (status IN ('pending', 'running', 'retrying', 'generated', 'delivered', 'failed', 'skipped_stale')),
    attempts               integer NOT NULL DEFAULT 0,
    next_retry_at          timestamptz,
    started_at             timestamptz,
    window_start           timestamptz,
    window_end             timestamptz,
    rendered_text          text NOT NULL DEFAULT '',
    conversation_id        bigint,
    items_scanned          integer NOT NULL DEFAULT 0,
    items_included         integer NOT NULL DEFAULT 0,
    truncated              boolean NOT NULL DEFAULT false,
    failure_stage          text NOT NULL DEFAULT '',
    error_code             text NOT NULL DEFAULT '',
    created_at             timestamptz NOT NULL DEFAULT now(),
    delivered_at           timestamptz,
    failure_notice_sent_at timestamptz,
    FOREIGN KEY (conversation_id, user_id) REFERENCES conversations (id, user_id)
);

-- At most one scheduled/catch-up run per (user, kind, local date); prevents DST fall-back duplicates.
CREATE UNIQUE INDEX briefing_runs_scheduled_slot
    ON briefing_runs (user_id, kind, scheduled_local_date)
    WHERE trigger IN ('scheduled', 'catchup') AND scheduled_local_date IS NOT NULL;

-- At most one in-flight manual trigger per (user, kind) to prevent spam loops.
CREATE UNIQUE INDEX briefing_runs_manual_inflight
    ON briefing_runs (user_id, kind)
    WHERE trigger = 'manual' AND status IN ('pending', 'running', 'retrying', 'generated');

CREATE INDEX briefing_runs_user_status_retry
    ON briefing_runs (user_id, status, next_retry_at);

CREATE TABLE briefing_mail_cursors (
    user_id           bigint NOT NULL,
    account           text NOT NULL,
    uidvalidity       bigint NOT NULL DEFAULT 0,
    last_uid          bigint NOT NULL DEFAULT 0,
    last_scheduled_at timestamptz NOT NULL,
    updated_at        timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, account),
    FOREIGN KEY (user_id, account) REFERENCES mail_accounts (user_id, account) ON DELETE CASCADE
);

REVOKE ALL ON TABLE briefing_schedules, briefing_runs, briefing_mail_cursors FROM PUBLIC;
