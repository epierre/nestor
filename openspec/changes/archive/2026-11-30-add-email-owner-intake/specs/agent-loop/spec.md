# agent-loop Delta Specification

## ADDED Requirements

### Requirement: Per-thread email conversations
The system SHALL scope `conversations` by `channel` (`'telegram'` or `'email'`) and `thread_key` (`NULL` for `'telegram'`, normalized root `Message-ID` thread key for `'email'`), keeping each user's email threads isolated from one another and from the user's active Telegram conversation.

#### Scenario: Email threads are isolated per root Message-ID and separate from Telegram active conversation
- **WHEN** user A discusses topic X in Telegram, sends an email starting thread `<t1@example.com>` to `nestor@`, and sends another email starting thread `<t2@example.com>` to `nestor@`
- **THEN** each email thread maps to its own `(user_id, 'email', thread_key)` conversation, replies in `<t1@example.com>` see only `<t1@example.com>` history, and Telegram continues using user A's open `'telegram'` conversation without mixing histories

#### Scenario: Telegram /new command closes only Telegram conversation and leaves email threads intact
- **WHEN** user A has an active email thread conversation `<t1@example.com>` and sends `/new` in Telegram
- **THEN** only user A's open `'telegram'` conversation is closed, while subsequent emails in `<t1@example.com>` retain their thread history

#### Scenario: Two users sharing a thread key remain strictly isolated
- **WHEN** user A and user B each have an `'email'` conversation with the same `thread_key`
- **THEN** `EmailThreadConversation` returns distinct conversation IDs for user A and user B and neither model request includes messages from the other user

### Requirement: Tool-role data history reconstruction
When reconstructing stored `RoleTool` messages from conversation history into model requests, the system SHALL pair each stored `RoleTool` message with a preceding synthetic `RoleAssistant` tool call so untrusted data payloads remain strictly in `RoleTool` across multi-turn conversations.

#### Scenario: Stored tool-role email payload reconstructs as paired assistant tool call and data-marked tool message
- **WHEN** an email thread conversation has a stored `RoleUser` message followed by a stored `[data]`-marked `RoleTool` message from a prior turn and a follow-up `RoleUser` reply arrives in the same thread
- **THEN** the model request reconstructs a valid `RoleAssistant` tool-call + `RoleTool` pair for the stored payload without placing forwarded or attachment text into `RoleSystem` or `RoleUser`
