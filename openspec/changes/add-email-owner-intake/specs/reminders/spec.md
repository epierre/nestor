# reminders Delta Specification

## ADDED Requirements

### Requirement: Reminders created during email turns deliver to Telegram DM
When `reminder_add` executes during an `'email'` channel turn, it SHALL record the owning user's Telegram DM chat ID resolved at the Telegram channel boundary so the scheduler delivers the reminder to Telegram when due.

#### Scenario: Reminder created in an email thread records owner Telegram DM chat and delivers in Telegram when due
- **WHEN** user A asks by email on `nestor@` to be reminded of an appointment at `15:00` and the due time arrives
- **THEN** `reminder_add` stores user A's Telegram DM `chat_id` without exposing the Telegram ID to the agent or model, and `reminders.Run` delivers the reminder in Telegram
