# agent-loop Delta Specification

## ADDED Requirements

### Requirement: Isolated trusted-contact email conversations
The system SHALL support `channel = 'trusted_email'` on `conversations`, keyed per `(user_id, 'trusted_email', 'trusted:' || contact_email || ':' || root_msg_id)`, keeping every trusted-contact thread strictly isolated from the owner's Telegram and `'email'` conversations and framing all trusted-contact email bodies and attachments strictly as `[data]`-marked `RoleTool` messages.

#### Scenario: Trusted-contact thread is isolated from owner Telegram and owner email threads
- **WHEN** user A chats in Telegram, emails `nestor@` in an `'email'` thread, and receives an email from a trusted contact in a `'trusted_email'` thread
- **THEN** each uses a distinct conversation row and neither the trusted-contact model request nor the owner's conversations see each other's messages

### Requirement: Surfacing pending trusted-contact intake requests in Telegram
When the owner sends a message in Telegram while open `[From ...]` trusted-contact intake tasks exist for that user, the system SHALL include a concise `[data]`-marked summary of those open intake tasks in the turn's model context without placing untrusted contact text into `RoleSystem` or `RoleUser`.

#### Scenario: Open trusted-contact intake tasks are surfaced as data in Telegram
- **WHEN** user A has an open task `"[From Alice] Review contract (thread <m1>)"` created by `intake_add_request` and sends a message in Telegram
- **THEN** the Telegram model request includes that open task summary strictly as a `[data]`-marked `RoleTool` message
