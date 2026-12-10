## ADDED Requirements

### Requirement: Reminders created during app turns deliver to Telegram DM
When `reminder_add` executes during an `'app'` channel turn, it SHALL resolve the owning user's Telegram DM chat ID at the channel boundary so the scheduler delivers due reminders in Telegram, and SHALL return an error instructing the user to message the Telegram bot first when no Telegram DM chat is available.

#### Scenario: Reminder created in app conversation records owner Telegram DM chat and delivers in Telegram
- **WHEN** user A asks in an `'app'` conversation to be reminded at `15:00` and the due time arrives
- **THEN** `reminder_add` stores user A's Telegram DM `chat_id` without exposing the Telegram ID to the agent or model, and `reminders.Run` delivers the reminder in Telegram

#### Scenario: Reminder in app turn without linked Telegram DM instructs user to message bot first
- **WHEN** user A invokes `reminder_add` during an `'app'` conversation while no Telegram DM chat can be resolved for user A
- **THEN** `reminder_add` creates no reminder row and returns a tool error instructing user A to message the Telegram bot first
