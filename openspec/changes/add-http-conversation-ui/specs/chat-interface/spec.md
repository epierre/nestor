## MODIFIED Requirements

### Requirement: Allowlisted access
The system SHALL process inbound messages and run background outbound deliveries only for identities active on the configured allowlist, SHALL ignore messages from any other sender, and on startup allowlist synchronization SHALL mark `users.disabled_at` (and delete active `http_sessions`) for any user with no remaining enabled platform identity while clearing `users.disabled_at` when an identity is re-enabled on the allowlist.

#### Scenario: Message from an allowlisted user
- **WHEN** an allowlisted user sends "hello" to the bot
- **THEN** the message is passed to the agent under that user's ID and a reply is sent to that user's chat

#### Scenario: Message from a stranger
- **WHEN** a Telegram user who is not on the allowlist sends a message
- **THEN** no reply is sent, no model call is made, and a warning with the sender ID is logged

#### Scenario: Identity removed from the allowlist
- **WHEN** an identity is removed from the allowlist and the process restarts, then that identity sends a message
- **THEN** the message is ignored, the user's `users.disabled_at` timestamp is set, any active `http_sessions` rows for that user are deleted, and the user's stored data is kept

#### Scenario: Disabled identity receives no background deliveries
- **WHEN** a user has a due reminder or stalled approval, their identity is removed from the allowlist and synced, and background sweeps run
- **THEN** no reminder or outcome notice is sent to that user's chat and their stored rows remain intact

#### Scenario: Re-allowlisted identity restores active user status
- **WHEN** a previously removed identity is added back to `ALLOWED_TELEGRAM_USERS` and `SyncAllowlist` runs at startup
- **THEN** the platform identity and `users.disabled_at` are both cleared back to `NULL` for that user
