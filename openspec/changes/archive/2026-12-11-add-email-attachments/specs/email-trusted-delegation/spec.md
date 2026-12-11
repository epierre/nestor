## MODIFIED Requirements

### Requirement: Strictly isolated receptionist toolset and private-data boundary
The receptionist loop for a Tier 2 trusted contact MUST use a dedicated `tools.Registry` containing ONLY the contact's permitted subset of `calendar_free_busy`, `propose_trusted_meeting`, `intake_add_request`, and `nestor_reply_thread`, MUST cap receptionist turns at `8` model iterations regardless of higher owner defaults (`32`), and MUST have zero access to personal mail, `mail_read_attachment`, Google Drive, Docs, Contacts, `people_*`, `skills`, `web_search`, or the owner's Telegram/email histories.

#### Scenario: Receptionist turn cannot access private owner tools or histories
- **WHEN** a verified Tier 2 trusted contact emails `nestor@` asking for private emails, attachments, Drive files, or Telegram chat history
- **THEN** the model request includes only the permitted receptionist tools and the isolated `(user_id, 'trusted_email', thread_key)` history, any call to `mail_search`, `mail_read`, `mail_read_attachment`, `mail_create_draft`, `mail_send`, or other owner tools fails as unknown, and the receptionist loop stops at `8` iterations even when owner turns default to `32`
