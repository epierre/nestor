CREATE TABLE people (
    id                   bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id              bigint NOT NULL REFERENCES users (id),
    display_name         text NOT NULL CHECK (char_length(display_name) BETWEEN 1 AND 200),
    aliases              text[] NOT NULL DEFAULT '{}',
    google_resource_name text CHECK (
        google_resource_name IS NULL
        OR (
            char_length(google_resource_name) <= 128
            AND google_resource_name ~ '^people/[A-Za-z0-9._-]+$'
            AND google_resource_name NOT IN ('people/.', 'people/..')
        )
    ),
    created_at           timestamptz NOT NULL DEFAULT now(),
    updated_at           timestamptz NOT NULL DEFAULT now(),
    UNIQUE (user_id, id)
);

CREATE UNIQUE INDEX people_user_google_resource
    ON people (user_id, google_resource_name)
    WHERE google_resource_name IS NOT NULL;

CREATE INDEX people_user_display_name
    ON people (user_id, lower(display_name));

CREATE TABLE person_tags (
    user_id    bigint NOT NULL,
    person_id  bigint NOT NULL,
    tag        text NOT NULL CHECK (char_length(tag) BETWEEN 1 AND 64 AND tag = lower(tag)),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, person_id, tag),
    FOREIGN KEY (user_id, person_id) REFERENCES people (user_id, id) ON DELETE CASCADE
);

CREATE INDEX person_tags_user_tag ON person_tags (user_id, tag);

CREATE TABLE person_notes (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id    bigint NOT NULL,
    person_id  bigint NOT NULL,
    body       text NOT NULL CHECK (char_length(body) BETWEEN 1 AND 1000),
    created_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz,
    FOREIGN KEY (user_id, person_id) REFERENCES people (user_id, id) ON DELETE CASCADE
);

CREATE INDEX person_notes_user_person
    ON person_notes (user_id, person_id, created_at DESC, id DESC)
    WHERE deleted_at IS NULL;
