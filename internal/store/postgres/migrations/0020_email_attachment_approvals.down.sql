ALTER TABLE email_attachments
    DROP COLUMN IF EXISTS text_truncated,
    DROP COLUMN IF EXISTS content_sha256;

ALTER TABLE pending_actions
    DROP COLUMN IF EXISTS bound_json;
