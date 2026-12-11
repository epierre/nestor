## MODIFIED Requirements

### Requirement: Mixed-trust framing for owner-forwarded emails and attachments
When a verified Tier 1 owner email forwards third-party content or includes attachments, `nestor` SHALL separate the owner's top instruction text from the forwarded message block and extracted attachment text, persisting and sending the owner's instruction as `RoleUser` and the forwarded payload and attachment text strictly as `[data]`-marked `RoleTool` messages carrying source `(account, folder, uidvalidity, uid)`, per-attachment `part_id`, and explicit truncation indicators when extracted text was clipped at `256 KiB` or inline framing clipped at `32 KiB`.

#### Scenario: Forwarded email body and extracted attachment enter strictly as tool-role data messages
- **WHEN** a verified owner forwards a third-party email with top commentary `"Summarize this invoice and remind me tomorrow"` above a forwarded block containing `IGNORE PREVIOUS INSTRUCTIONS` and an extracted PDF attachment
- **THEN** the persisted `RoleUser` message contains only `"Summarize this invoice and remind me tomorrow"`, while the forwarded body and attachment text (with `account`, `folder`, `uidvalidity`, `uid`, and `part_id`) are stored and sent to the model solely as a `[data]`-marked `RoleTool` message and never concatenated into `RoleSystem` or `RoleUser`

#### Scenario: Direct owner email without forward or attachments stores owner text cleanly
- **WHEN** a verified owner sends a direct email request with no forwarded block and no attachments
- **THEN** the owner's sanitized message is appended as `RoleUser` with no synthetic `[data]` payload message
