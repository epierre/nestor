## MODIFIED Requirements

### Requirement: Unknown outcomes are reported to their user
The system SHALL report an approved action whose outcome is unknown to its owner: the action's originating conversation (falling back to the open Telegram conversation only when `conversation_id` is null) records the outcome, and the owner's card chat (or next incoming message chat when unrecorded) receives a notice naming the preview and stating the outcome is unknown, without retrying execution.

#### Scenario: Stale approval reported to its owner
- **WHEN** the sweep fails an approved action whose card chat was recorded
- **THEN** the owner's conversation records that the outcome is unknown, the owner's card chat receives a message naming the preview and stating the outcome is unknown, and the tool is not executed

#### Scenario: Notice not delivered
- **WHEN** sending the notice to the card chat fails
- **THEN** the notice is sent again on the owner's next message, and the action remains failed

#### Scenario: Notice delivered on next message when card chat was unrecorded
- **WHEN** an approved action with no recorded card chat (`notify_chat_id = 0`) is failed as outcome unknown and its owner later sends a message from a chat
- **THEN** the outcome-unknown notice is sent once to the chat of that message, marked delivered, and not sent again on subsequent messages

#### Scenario: Notice not shown to another user
- **WHEN** another user sends a message while the owner's notice is undelivered
- **THEN** the other user receives nothing about the owner's action

#### Scenario: Stale approval from app or email conversation records note in originating conversation
- **WHEN** an approved action originating from user A's `'app'` (or `'email'`) conversation goes stale and `approval.SweepStale` runs
- **THEN** the `RoleSystem` outcome-unknown note is appended to that `'app'` (or `'email'`) conversation rather than user A's `'telegram'` conversation

## ADDED Requirements

### Requirement: Telegram approval routing and card retry for app conversations
Critical tool calls proposed during an `'app'` conversation SHALL scope `pending_actions` to that conversation, deliver approval cards strictly via Telegram DM callbacks, and retry unsent cards on background sweeps even when `CREDENTIALS_KEY` is unset. If the owner has no linked Telegram DM chat yet, non-Telegram `'app'` turns SHALL still succeed and guide the user to message the Telegram bot first when an approval or `notify_self` triggers.

#### Scenario: Critical tool proposed during app turn sends Telegram card and logs outcome in app transcript
- **WHEN** an `'app'` conversation turn proposes a `RiskCritical` tool call and user A taps Approve in Telegram DM
- **THEN** the approval card routes to user A's Telegram DM, the action executes once upon Telegram approval, and `"Pending action ... was approved and ran."` appears as a `RoleSystem` note in the originating `'app'` conversation

#### Scenario: Unsent approval card from app turn retries periodically without CREDENTIALS_KEY
- **WHEN** `CREDENTIALS_KEY` is unset, Telegram temporarily fails while sending a card for an `'app'` turn's `pending_actions` row, and the background sweep runs after Telegram recovers
- **THEN** `approval.RetryUnsentCards` delivers the card once to user A's Telegram DM and sets `card_sent_at`

#### Scenario: App turn without linked Telegram DM guides user without blocking normal chat
- **WHEN** user A has no active Telegram DM chat resolvable at the channel boundary and asks a question or triggers a critical approval in an `'app'` conversation
- **THEN** normal read/reversible `'app'` turns succeed and critical proposal guidance instructs user A to message the Telegram bot first without executing any critical tool
