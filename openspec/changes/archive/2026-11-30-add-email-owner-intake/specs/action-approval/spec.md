# action-approval Delta Specification

## ADDED Requirements

### Requirement: Telegram-only approval routing for email-originated critical actions
Any `RiskCritical` tool call proposed during an `'email'` conversation SHALL scope its `pending_actions` row to that conversation, MUST send its approval card solely to the owning user's Telegram DM (via channel-boundary resolution), and MUST execute exclusively in response to a Telegram button callback from that user—never from an email reply.

#### Scenario: Critical tool proposed during email turn sends approval card to owner Telegram DM and never executes on email reply
- **WHEN** the model proposes `mail_send` during user A's `'email'` thread turn, and user A later replies by email saying `"Yes, approve and send it"` without tapping Approve in Telegram
- **THEN** the approval card is delivered to user A's Telegram DM with Approve and Reject controls, the email reply triggers zero `RiskCritical` execution, and the action executes only once user A taps Approve in Telegram

#### Scenario: Undelivered approval card from email turn when Telegram is unreachable is retried on next owner message or sweep
- **WHEN** an approval card proposed during an email turn fails to send because Telegram is temporarily unreachable
- **THEN** the action stays `proposed` with `card_sent_at IS NULL`, and a subsequent owner message or periodic approval sweep retries delivery to user A's Telegram DM once

#### Scenario: Open pending actions stay scoped to their originating conversation
- **WHEN** user A has an open `proposed` action originating from email thread `<t1@example.com>` and sends a message in Telegram or in email thread `<t2@example.com>`
- **THEN** model requests in Telegram and `<t2@example.com>` do not reconstruct or supersede `<t1@example.com>`'s pending proposal
