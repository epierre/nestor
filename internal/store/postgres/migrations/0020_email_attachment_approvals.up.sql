ALTER TABLE pending_actions
    -- json rather than jsonb: ArgsHash covers exact serialized bytes, and jsonb would reformat them.
    ADD COLUMN bound_json json;

ALTER TABLE email_attachments
    ADD COLUMN content_sha256 text NOT NULL DEFAULT '',
    ADD COLUMN text_truncated boolean NOT NULL DEFAULT false;
